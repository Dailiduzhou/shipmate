// Package gitops 实现 proposal.submit 的纯 API Git Tree 提交流：
// 读取 base_sha 完整 Tree、在内存中应用补丁生成候选新 Tree、二次全量
// 复验后经 GitHub Git Data API 创建 Blob -> Tree -> Commit -> 引用 ->
// 受管 PR。全程严禁调用本地 git CLI 或检出工作目录（见
// cmd/broker/AGENTS.md §三.4）。
package gitops

import (
	"errors"
	"fmt"
	"net/http"
)

// 错误码（模块内错误码一览见 cmd/broker/README.md）。
const (
	// ErrCodeUpstream 为上游 GitHub API 不可用/异常响应（Fail-Closed）。
	ErrCodeUpstream = "ERR_UPSTREAM_UNAVAILABLE"
	// ErrCodeHeadCAS 为受管分支引用与 expected_head_sha 不一致
	//（CAS 更新失败/并发提交保护）。
	ErrCodeHeadCAS = "ERR_HEAD_CAS_MISMATCH"
)

// ErrNotFound 为上游 404 的类型化标记（由调用方决定语义）。
var ErrNotFound = errors.New("gitops: 上游资源不存在")

// Error 为 gitops 域类型化错误。
type Error struct {
	ErrCode string
	Status  int
	Detail  string
	Unwrap  error
}

func (e *Error) Error() string {
	if e.Unwrap != nil {
		return fmt.Sprintf("%s: %s: %v", e.ErrCode, e.Detail, e.Unwrap)
	}
	return fmt.Sprintf("%s: %s", e.ErrCode, e.Detail)
}

func upstreamErr(format string, args ...any) *Error {
	return &Error{ErrCode: ErrCodeUpstream, Status: http.StatusBadGateway,
		Detail: fmt.Sprintf(format, args...)}
}

func casErr(format string, args ...any) *Error {
	return &Error{ErrCode: ErrCodeHeadCAS, Status: http.StatusConflict,
		Detail: fmt.Sprintf(format, args...)}
}
