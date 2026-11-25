// Package policy 实现 Broker 第 4 层四动作白名单之上的提案策略检查：
// 纯内存 Unified Diff 补丁形态限制、受保护控制路径硬拦截、数据库迁移
// 追加只读校验（与 scripts/migration-lint.py 保持一致的 SQL 静态门禁），
// 以及面向 Git Data API 的内存 Tree 构造与二次差量复验。
//
// 本包为纯函数库：不进行任何 I/O，不调用本地 git CLI；所有仓库基准
// 数据（base_sha 树、被修改文件内容）由调用方经内存注入。
package policy

import "fmt"

// 全局错误码字典（implementation.md §二.2）中的策略域错误码。
const (
	// ErrCodeProtectedPath 为受保护控制路径/历史迁移/破坏性 SQL 拦截。
	ErrCodeProtectedPath = "ERR_POLICY_PROTECTED_PATH"
)

// 模块内补充错误码（未纳入全局字典，作为 rejected 审计 payload.err_code
// 出现；一览表见 cmd/broker/README.md）。
const (
	// ErrCodePatchInvalid 为补丁形态违例：symlink(120000)/gitlink(160000)/
	// 可执行位(100755)/路径穿越/绝对路径/二进制/非 UTF-8。
	ErrCodePatchInvalid = "ERR_POLICY_PATCH_INVALID"
	// ErrCodeRequestInvalid 为请求语义违例（如 repo.read 越界请求）。
	ErrCodeRequestInvalid = "ERR_REQUEST_INVALID"
)

// HTTP 状态码与错误码的固定映射。
const (
	StatusProtectedPath  = 400
	StatusPatchInvalid   = 400
	StatusRequestInvalid = 400
)

// Error 为策略域类型化错误。
type Error struct {
	ErrCode string
	Status  int
	Detail  string
}

func (e *Error) Error() string {
	return fmt.Sprintf("%s: %s", e.ErrCode, e.Detail)
}

func protectedf(format string, args ...any) *Error {
	return &Error{ErrCode: ErrCodeProtectedPath, Status: StatusProtectedPath, Detail: fmt.Sprintf(format, args...)}
}

func patchf(format string, args ...any) *Error {
	return &Error{ErrCode: ErrCodePatchInvalid, Status: StatusPatchInvalid, Detail: fmt.Sprintf(format, args...)}
}

func requestf(format string, args ...any) *Error {
	return &Error{ErrCode: ErrCodeRequestInvalid, Status: StatusRequestInvalid, Detail: fmt.Sprintf(format, args...)}
}
