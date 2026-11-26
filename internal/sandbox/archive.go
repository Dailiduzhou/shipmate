package sandbox

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ArchiveLimits 为快照打包/再打包的配额。
type ArchiveLimits struct {
	MaxFileBytes  int64 // 单文件上限，超出即剔除
	MaxTotalBytes int64 // 归档总内容字节上限，超出部分按确定性顺序剔除
	MaxFileCount  int64 // 归档文件数上限
}

// DefaultArchiveLimits 返回默认配额（可在 Provider / BuildSpec 配置覆盖）。
func DefaultArchiveLimits() ArchiveLimits {
	return ArchiveLimits{
		MaxFileBytes:  64 << 20,
		MaxTotalBytes: 1 << 30,
		MaxFileCount:  200000,
	}
}

// 归档规范化常量：UID/GID 固定 10001（运行态专用非特权 UID），时间戳固定 epoch，
// 权限位固定 0644/0755，保证同内容树在任意宿主产出完全一致的归档字节流。
const (
	archiveUID   = 10001
	archiveGID   = 10001
	archiveModeF = 0o644
	archiveModeD = 0o755
)

var archiveEpoch = time.Unix(0, 0).UTC()

// maxSkipDetail 为 Skipped 明细留存上限，超出后仅保留聚合计数，防 Skipped 本身爆量。
const maxSkipDetail = 50

var (
	// ErrWorkspaceEmpty 表示工作区没有任何可归档的普通文件。
	ErrWorkspaceEmpty = errors.New("sandbox: workspace has no regular files to snapshot")
	// ErrWorkspaceMutated 表示冻结窗口内文件内容发生变化，立即中止打包。
	ErrWorkspaceMutated = errors.New("sandbox: workspace changed during snapshot freezing")
)

// ArchiveStats 是一次打包/再打包的统计与剔除明细。
type ArchiveStats struct {
	FileCount  int64
	DirCount   int64
	TotalBytes int64
	Skipped    []SkipRecord
	SkippedAgg map[string]int64
	TruncSk    bool // Skipped 明细被截断聚合
}

func (s *ArchiveStats) skip(path, reason string) {
	if s.SkippedAgg == nil {
		s.SkippedAgg = make(map[string]int64, 8)
	}
	s.SkippedAgg[reason]++
	if len(s.Skipped) < maxSkipDetail {
		s.Skipped = append(s.Skipped, SkipRecord{Path: path, Reason: reason})
	} else {
		s.TruncSk = true
	}
}

// normalizedHeader 构造确定性的 tar 头（只有 name/size/typeflag 允许变化）。
func normalizedHeader(name string, size int64, typeflag byte) *tar.Header {
	mode := int64(archiveModeF)
	if typeflag == tar.TypeDir {
		mode = archiveModeD
	}
	return &tar.Header{
		Typeflag: typeflag,
		Name:     name,
		Mode:     mode,
		Uid:      archiveUID,
		Gid:      archiveGID,
		Size:     size,
		ModTime:  archiveEpoch,
		Format:   tar.FormatPAX,
	}
}

func isGitMetadata(rel string) bool {
	for _, component := range strings.Split(filepath.ToSlash(rel), "/") {
		if strings.EqualFold(component, ".git") {
			return true
		}
	}
	return false
}

// WriteDirArchive 遍历 root 工作区并写入确定性归档（流式写入 w）。
// 打包必须与该工作区的写路径互斥（由调用方 Instance 锁保证冻结窗口）；
// 若读取期间文件内容长度发生变化立即中止（ErrWorkspaceMutated）。
// 恒定剔除：任意层级 ".git"；内嵌 git 仓的子目录整棵子树（gitlink/子模块）；
// 符号链接、块/字符设备、FIFO、socket、irregular 文件与路径逃逸；
// 超单文件/超总数/超总量按字典序确定性剔除并记录 Skipped。
func WriteDirArchive(w io.Writer, root string, limits ArchiveLimits) (ArchiveStats, error) {
	var stats ArchiveStats
	if limits.MaxTotalBytes <= 0 {
		limits = DefaultArchiveLimits()
	}
	plan, err := planDirTree(root, limits, &stats)
	if err != nil {
		return stats, err
	}
	if stats.FileCount == 0 {
		return stats, ErrWorkspaceEmpty
	}
	tw := tar.NewWriter(w)
	for _, e := range plan {
		if e.isDir {
			if err := tw.WriteHeader(normalizedHeader(e.rel+"/", 0, tar.TypeDir)); err != nil {
				return stats, err
			}
			continue
		}
		if err := copyPlannedFile(tw, filepath.Join(root, filepath.FromSlash(e.rel)), e.rel, e.size); err != nil {
			return stats, err
		}
	}
	if err := tw.Close(); err != nil {
		return stats, err
	}
	return stats, nil
}

// plannedEntry 为计划阶段确认保留的归档条目（冻结窗口内采集的相对路径与定长）。
type plannedEntry struct {
	rel   string // slash 相对路径（不带尾部 '/'）
	size  int64
	isDir bool
}

// planDirTree 对整树完成校验与剔除决策，产出确定性条目顺序：
// 配额（单文件/总数/总量）按固定遍历顺序扣减，与逐条流式写入语义一致。
// 整棵子树被剔除后仅剩空壳的容器目录一并去除；真正无子项的目录保留。
func planDirTree(root string, limits ArchiveLimits, stats *ArchiveStats) ([]plannedEntry, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return nil, fmt.Errorf("read workspace root: %w", err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var plan []plannedEntry
	for _, e := range entries {
		kept, err := planDirEntry(root, filepath.ToSlash(e.Name()), limits, stats)
		if err != nil {
			return nil, err
		}
		plan = append(plan, kept...)
	}
	return plan, nil
}

// planDirEntry 按剔除规则决策单个入口；目录条目在子项前。
func planDirEntry(root, rel string, limits ArchiveLimits, stats *ArchiveStats) ([]plannedEntry, error) {
	if _, err := ValidateRelPath(rel); err != nil {
		stats.skip(rel, "path-escape")
		return nil, nil
	}
	if isGitMetadata(rel) {
		stats.skip(rel, "vcs-internal")
		return nil, nil
	}
	full := filepath.Join(root, filepath.FromSlash(rel))
	info, err := os.Lstat(full)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			stats.skip(rel, "vanished")
			return nil, nil
		}
		return nil, err
	}
	m := info.Mode()
	switch {
	case m&os.ModeSymlink != 0:
		stats.skip(rel, "symlink")
		return nil, nil
	case m&(os.ModeDevice|os.ModeCharDevice|os.ModeNamedPipe|os.ModeSocket|os.ModeIrregular) != 0:
		stats.skip(rel, "special-file")
		return nil, nil
	}
	if !m.IsDir() {
		if !m.IsRegular() {
			stats.skip(rel, "special-file")
			return nil, nil
		}
		size := info.Size()
		switch {
		case size > limits.MaxFileBytes:
			stats.skip(rel, "oversize-file")
			return nil, nil
		case stats.FileCount >= limits.MaxFileCount:
			stats.skip(rel, "filecount-cap")
			return nil, nil
		case stats.TotalBytes+size > limits.MaxTotalBytes:
			stats.skip(rel, "total-cap")
			return nil, nil
		}
		stats.FileCount++
		stats.TotalBytes += size
		return []plannedEntry{{rel: rel, size: size}}, nil
	}
	embedded, err := hasEmbeddedGit(full)
	if err != nil {
		return nil, err
	}
	if embedded {
		// 工作区根本身不经过 planDirEntry；其它内嵌仓目录整树排除。
		stats.skip(rel, "gitlink-embedded")
		return nil, nil
	}
	children, err := os.ReadDir(full)
	if err != nil {
		return nil, err
	}
	sort.Slice(children, func(i, j int) bool { return children[i].Name() < children[j].Name() })
	var kept []plannedEntry
	for _, c := range children {
		childKept, err := planDirEntry(root, rel+"/"+filepath.ToSlash(c.Name()), limits, stats)
		if err != nil {
			return nil, err
		}
		kept = append(kept, childKept...)
	}
	if len(kept) == 0 && len(children) > 0 {
		// 子项全部因剔除规则出局：空壳容器目录一并去除，
		// 防止归档/解包侧物化仅含被剔除子模块的目录。
		return nil, nil
	}
	stats.DirCount++
	return append([]plannedEntry{{rel: rel, isDir: true}}, kept...), nil
}

func hasEmbeddedGit(dir string) (bool, error) {
	_, err := os.Lstat(filepath.Join(dir, ".git"))
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

// copyPlannedFile 按计划期确定的定长打开并流式拷贝文件；实际字节数与计划
// 不一致（或打开失败）视为冻结窗口被破坏，立即失败。
func copyPlannedFile(tw *tar.Writer, full, rel string, size int64) error {
	f, err := os.Open(full)
	if err != nil {
		return fmt.Errorf("%w: %s: %v", ErrWorkspaceMutated, rel, err)
	}
	defer f.Close()
	if err := tw.WriteHeader(normalizedHeader(rel, size, tar.TypeReg)); err != nil {
		return err
	}
	n, err := io.Copy(tw, io.LimitReader(f, size+1))
	if err != nil {
		return fmt.Errorf("%w: %s: %v", ErrWorkspaceMutated, rel, err)
	}
	if n != size {
		return fmt.Errorf("%w: %s size drifted %d != %d", ErrWorkspaceMutated, rel, n, size)
	}
	return nil
}

// SanitizeTarStream 消费来自不可信工作区后端（KCI export）的 tar 流：
// 逐条校验并只放行普通文件与目录，重写为确定性归档。
// 拒绝：绝对路径 / `..` / Git 元数据 / 符号链接 / 硬链接 / 设备节点等；超限项确定性剔除。
func SanitizeTarStream(dst io.Writer, src io.Reader, limits ArchiveLimits) (ArchiveStats, error) {
	var stats ArchiveStats
	if limits.MaxTotalBytes <= 0 {
		limits = DefaultArchiveLimits()
	}
	tr := tar.NewReader(io.LimitReader(src, limits.MaxTotalBytes+(16<<20)))
	tw := tar.NewWriter(dst)
	emittedDirs := map[string]struct{}{}

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return stats, fmt.Errorf("%w: upstream archive: %v", ErrSnapshotCorrupt, err)
		}
		name := strings.TrimSuffix(filepath.ToSlash(hdr.Name), "/")
		switch {
		case strings.HasPrefix(name, "/"):
			stats.skip(name, "path-escape")
			continue
		case strings.HasPrefix(hdr.Name, "../") || hdr.Name == "..":
			stats.skip(name, "path-escape")
			continue
		}
		clean, perr := ValidateRelPath(name)
		if perr != nil {
			stats.skip(name, "path-escape")
			continue
		}
		name = clean
		if isGitMetadata(name) {
			stats.skip(name, "vcs-internal")
			continue
		}

		switch hdr.Typeflag {
		case tar.TypeReg:
			switch {
			case hdr.Size > limits.MaxFileBytes:
				stats.skip(name, "oversize-file")
				_, _ = io.CopyN(io.Discard, tr, hdr.Size)
				continue
			case stats.FileCount >= limits.MaxFileCount:
				stats.skip(name, "filecount-cap")
				_, _ = io.CopyN(io.Discard, tr, hdr.Size)
				continue
			case stats.TotalBytes+hdr.Size > limits.MaxTotalBytes:
				stats.skip(name, "total-cap")
				_, _ = io.CopyN(io.Discard, tr, hdr.Size)
				continue
			}
			if dir := filepath.Dir(name); dir != "." {
				if err := ensureDirEntries(tw, &stats, emittedDirs, dir); err != nil {
					return stats, err
				}
			}
			if err := tw.WriteHeader(normalizedHeader(name, hdr.Size, tar.TypeReg)); err != nil {
				return stats, err
			}
			n, err := io.Copy(tw, tr)
			if err != nil {
				return stats, fmt.Errorf("%w: copy %s: %v", ErrSnapshotCorrupt, name, err)
			}
			if n != hdr.Size {
				return stats, fmt.Errorf("%w: %s size mismatch %d != %d", ErrSnapshotCorrupt, name, n, hdr.Size)
			}
			stats.FileCount++
			stats.TotalBytes += hdr.Size

		case tar.TypeDir:
			if name == "" {
				continue
			}
			if err := ensureDirEntries(tw, &stats, emittedDirs, name); err != nil {
				return stats, err
			}

		case tar.TypeSymlink, tar.TypeLink, tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			stats.skip(name, "symlink-or-special")
			continue

		case tar.TypeXGlobalHeader, tar.TypeXHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
			continue

		default:
			stats.skip(name, "unknown-type")
			continue
		}
	}
	if err := tw.Close(); err != nil {
		return stats, err
	}
	if stats.FileCount == 0 {
		return stats, ErrWorkspaceEmpty
	}
	return stats, nil
}

// ensureDirEntries 逐级补写目录条目（上游归档可能省略目录条目）。
func ensureDirEntries(tw *tar.Writer, stats *ArchiveStats, emitted map[string]struct{}, slashDir string) error {
	parts := strings.Split(slashDir, "/")
	var built strings.Builder
	for _, p := range parts {
		if built.Len() > 0 {
			built.WriteByte('/')
		}
		built.WriteString(p)
		rel := built.String()
		if _, done := emitted[rel]; done {
			continue
		}
		if err := tw.WriteHeader(normalizedHeader(rel+"/", 0, tar.TypeDir)); err != nil {
			return err
		}
		emitted[rel] = struct{}{}
		stats.DirCount++
	}
	return nil
}

// ExtractSanitizedInto 把归档清洗解包进一个已存在且必须为空的导出目录
// （Provider 新建的工作区即此类目录：目录本身由 Provider 持有，内容必须全新）。
// 剔除语义与 ExtractSanitizedArchive 完全一致；目录内容必须为空这一前置由
// 本入口强制核验（拒绝任何复用），解包失败时同样清空本次物化产物。
func ExtractSanitizedInto(dstDir, archivePath string, limits ArchiveLimits) (ArchiveStats, error) {
	entries, err := os.ReadDir(dstDir)
	if err != nil {
		return ArchiveStats{}, fmt.Errorf("extract: open destination dir: %w", err)
	}
	if len(entries) != 0 {
		return ArchiveStats{}, fmt.Errorf("extract: destination %q is not empty", dstDir)
	}
	return extractSanitized(dstDir, archivePath, limits)
}

// ExtractSanitizedArchive 在调用方持有的私有宿主父目录下创建全新的 0700 dstDir。
// 不复用既有目录；仅物化普通文件和目录，失败时清理本次创建的目录。
func ExtractSanitizedArchive(dstDir, archivePath string, limits ArchiveLimits) (_ ArchiveStats, retErr error) {
	var stats ArchiveStats
	if limits.MaxTotalBytes <= 0 {
		limits = DefaultArchiveLimits()
	}
	if err := os.Mkdir(dstDir, 0o700); err != nil {
		return stats, fmt.Errorf("extract: create private destination: %w", err)
	}
	return extractSanitized(dstDir, archivePath, limits)
}

// extractSanitized 为两种入口共用的清洗解包核心（目标目录必须已存在）。
func extractSanitized(dstDir, archivePath string, limits ArchiveLimits) (_ ArchiveStats, retErr error) {
	var stats ArchiveStats
	if limits.MaxTotalBytes <= 0 {
		limits = DefaultArchiveLimits()
	}
	f, err := os.Open(archivePath)
	if err != nil {
		return stats, err
	}
	defer f.Close()
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, os.RemoveAll(dstDir))
		}
	}()
	tr := tar.NewReader(f)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return stats, fmt.Errorf("extract: %v", err)
		}
		name := strings.TrimSuffix(filepath.ToSlash(hdr.Name), "/")
		clean, perr := ValidateRelPath(name)
		if perr != nil {
			stats.skip(name, "path-escape")
			continue
		}
		if isGitMetadata(clean) {
			stats.skip(name, "vcs-internal")
			continue
		}
		target := SafeJoin(dstDir, clean)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, archiveModeD); err != nil {
				return stats, err
			}
			stats.DirCount++
		case tar.TypeReg:
			if hdr.Size > limits.MaxFileBytes {
				stats.skip(name, "oversize-file")
				continue
			}
			if err := os.MkdirAll(filepath.Dir(target), archiveModeD); err != nil {
				return stats, err
			}
			if err := extractFile(target, tr, hdr.Size); err != nil {
				return stats, err
			}
			stats.FileCount++
			stats.TotalBytes += hdr.Size
		default:
			stats.skip(name, "symlink-or-special")
		}
	}
	return stats, nil
}

func extractFile(target string, r io.Reader, size int64) error {
	tmp, err := os.CreateTemp(filepath.Dir(target), "."+filepath.Base(target)+".x-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	n, err := io.Copy(tmp, io.LimitReader(r, size+1))
	if err != nil {
		tmp.Close()
		return err
	}
	if n != size {
		tmp.Close()
		return fmt.Errorf("extract %s: short read %d != %d", target, n, size)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, archiveModeF); err != nil {
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return err
	}
	return nil
}
