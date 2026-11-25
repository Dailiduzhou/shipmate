// Package auth 实现 Broker 第 1–2 层：mTLS 客户端身份提取与短期
// session_token 核验（服务端会话登记表），以及会话级速率与构建配额。
//
// 信任边界单次校验：HTTP 入口经 Server.Athenticate 完成一次身份、会话、
// 速率校验后，其余内部调用链直接消费返回的只读 Session 视图。
package auth

import "fmt"

// ErrCodeAuthInvalid 为全局错误码字典中 Broker 认证域的标准错误码。
const ErrCodeAuthInvalid = "ERR_AUTH_INVALID"

// ErrCodeQuotaExceeded 为会话配额/速率超限错误码（模块内错误码，见
// cmd/broker/README.md 错误码表）。
const ErrCodeQuotaExceeded = "ERR_QUOTA_EXCEEDED"

// AuthError 是认证与配额域的类型化错误；携带面向 HTTP 的状态码与
// 审计 err_code。
type AuthError struct {
	ErrCode string
	Status  int
	Detail  string
}

func (e *AuthError) Error() string {
	return fmt.Sprintf("%s: %s", e.ErrCode, e.Detail)
}

func invalidf(format string, args ...any) *AuthError {
	return &AuthError{ErrCode: ErrCodeAuthInvalid, Status: 403, Detail: fmt.Sprintf(format, args...)}
}

func missingToken(detail string) *AuthError {
	return &AuthError{ErrCode: ErrCodeAuthInvalid, Status: 401, Detail: detail}
}

func quotaf(format string, args ...any) *AuthError {
	return &AuthError{ErrCode: ErrCodeQuotaExceeded, Status: 429, Detail: fmt.Sprintf(format, args...)}
}
