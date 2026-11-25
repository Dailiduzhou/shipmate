package policy

import (
	"fmt"
	"sort"
	"strings"
)

// TreeEntry 为 Git Tree 条目的内存表示（递归平铺后的 blob 条目）。
type TreeEntry struct {
	Path string
	Mode string // "100644" / "100755" / "120000" / "040000"(树) 等
	SHA  string
}

// IsBlob 判断是否为文件条目。
func (te TreeEntry) IsBlob() bool { return te.Mode != "040000" }

// TreeIndex 为 base_sha 完整树按路径索引的内存视图，由调用方从
// GitHub Git Data API（recursive tree）一次性载入。
type TreeIndex map[string]TreeEntry

// FilterBlobs 过滤出文件条目（剔除子树条目）。
func FilterBlobs(entries []TreeEntry) TreeIndex {
	idx := make(TreeIndex, len(entries))
	for _, e := range entries {
		if e.IsBlob() {
			idx[e.Path] = e
		}
	}
	return idx
}

// BuildCandidateTree 在内存中把落实后的补丁应用到基准树上，产出
// 候选新 Tree 的完整平铺视图，并强制补丁一致性：
// Added 撞已存在路径、Modified/Deleted/Renamed 基准缺失、同一补丁内
// 对同一新路径的两处写入均直接拒绝。
func BuildCandidateTree(base TreeIndex, changes []ResolvedChange) (TreeIndex, *Error) {
	candidate := make(TreeIndex, len(base)+len(changes))
	for p, e := range base {
		candidate[p] = e
	}
	taken := map[string]bool{}
	add := func(p string, e TreeEntry) *Error {
		if taken[p] {
			return patchf("同一补丁对路径 %s 产生两处冲突写入", p)
		}
		taken[p] = true
		candidate[p] = e
		return nil
	}
	for _, rc := range changes {
		switch rc.Kind {
		case KindAdded:
			if _, exists := base[rc.Path]; exists {
				return nil, patchf("新增路径 %s 已存在于基准树", rc.Path)
			}
			if err := add(rc.Path, TreeEntry{Path: rc.Path, Mode: "100644", SHA: BlobSHA(rc.Content)}); err != nil {
				return nil, err
			}
		case KindModified:
			if _, exists := base[rc.Path]; !exists {
				return nil, patchf("修改目标 %s 在基准树中不存在", rc.Path)
			}
			if err := add(rc.Path, TreeEntry{Path: rc.Path, Mode: "100644", SHA: BlobSHA(rc.Content)}); err != nil {
				return nil, err
			}
		case KindDeleted:
			if _, exists := base[rc.DelPath]; !exists {
				return nil, patchf("删除目标 %s 在基准树中不存在", rc.DelPath)
			}
			delete(candidate, rc.DelPath)
		case KindRenamed:
			if _, exists := base[rc.DelPath]; !exists {
				return nil, patchf("改名源 %s 在基准树中不存在", rc.DelPath)
			}
			if _, exists := base[rc.Path]; exists {
				return nil, patchf("改名目标 %s 已存在于基准树", rc.Path)
			}
			delete(candidate, rc.DelPath)
			if err := add(rc.Path, TreeEntry{Path: rc.Path, Mode: "100644", SHA: BlobSHA(rc.Content)}); err != nil {
				return nil, err
			}
		default:
			return nil, requestf("未知补丁形态 %q", rc.Kind)
		}
	}
	return candidate, nil
}

// VerifyTreeDiff 对基准树与候选树做二次全量对比：两端差量（路径与
// mode 位）必须与补丁变更集完全一致，且全部新 mode 为 100644。
// 该复验独立于补丁解析流程，捕获装配/上传过程中的任何偏差。
func VerifyTreeDiff(base TreeIndex, candidate TreeIndex, changes []ResolvedChange) *Error {
	expect := make(map[string]string)
	expectMode := make(map[string]string)
	for _, rc := range changes {
		switch rc.Kind {
		case KindAdded, KindModified, KindRenamed:
			expect[rc.Path] = "upsert"
			expectMode[rc.Path] = "100644"
		case KindDeleted:
			expect[rc.DelPath] = "delete"
		}
		if rc.DelPath != "" && rc.Kind == KindRenamed {
			expect[rc.DelPath] = "delete"
		}
	}

	var changelog []string
	// 先验证期望集合中的每个路径确实发生了预期方向的变化。
	for p, kind := range expect {
		_, inBase := base[p]
		cand, inCand := candidate[p]
		switch kind {
		case "upsert":
			if !inCand {
				return treeDiffErr(changelog, "候选树缺少变更路径 %s", p)
			}
			if !inBase && expect[p] == "upsert" {
				// 新增/改名目标。
			} else if inBase && base[p].SHA == cand.SHA && base[p].Mode == cand.Mode && expectMode[p] == base[p].Mode {
				return treeDiffErr(changelog, "路径 %s 声明为变更但内容未变化", p)
			}
			if cand.Mode != "100644" {
				return treeDiffErr(changelog, "变更路径 %s 的候选 mode 为 %s，仅允许 100644", p, cand.Mode)
			}
		case "delete":
			if inCand {
				return treeDiffErr(changelog, "候选树仍存在应删除路径 %s", p)
			}
			if !inBase {
				return treeDiffErr(changelog, "待删除路径 %s 在基准树中不存在", p)
			}
		}
	}
	// 再全量对比两端，捕获补丁之外的意外差异。
	for p, be := range base {
		ce, ok := candidate[p]
		if !ok {
			if _, wanted := expect[p]; !wanted {
				return treeDiffErr(changelog, "基准路径 %s 在候选树中消失但不在补丁变更集内", p)
			}
			continue
		}
		if be.SHA == ce.SHA && be.Mode == ce.Mode {
			continue
		}
		if _, wanted := expect[p]; !wanted {
			return treeDiffErr(changelog, "路径 %s 发生补丁外变更（%s/%s -> %s/%s）", p, be.Mode, be.SHA, ce.Mode, ce.SHA)
		}
	}
	for p, ce := range candidate {
		if _, inBase := base[p]; !inBase {
			if _, wanted := expect[p]; !wanted {
				return treeDiffErr(changelog, "候选树出现补丁外新增路径 %s（%s/%s）", p, ce.Mode, ce.SHA)
			}
		}
	}
	return nil
}

func treeDiffErr(log []string, format string, args ...any) *Error {
	sort.Strings(log)
	return &Error{ErrCode: ErrCodePatchInvalid, Status: StatusPatchInvalid,
		Detail: fmt.Sprintf("二次 Tree 复验失败: %s", fmt.Sprintf(format, args...))}
}

// DiffSummary 输出两端差量的可读摘要（供审计 detail 与日志使用）。
func DiffSummary(base TreeIndex, candidate TreeIndex) string {
	var paths []string
	for p, be := range base {
		ce, ok := candidate[p]
		if !ok || be != ce {
			paths = append(paths, p)
		}
	}
	for p := range candidate {
		if _, ok := base[p]; !ok {
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	if len(paths) > 20 {
		head := paths[:20]
		return fmt.Sprintf("%d 个路径: [%s] ...", len(paths), strings.Join(head, ", "))
	}
	return fmt.Sprintf("%d 个路径: [%s]", len(paths), strings.Join(paths, ", "))
}
