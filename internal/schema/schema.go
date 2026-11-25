// Package schema 内嵌全量 JSON Schema 并提供跨信任边界的边界严格 JSON 解码器。
//
// 所有跨信任边界输入（Broker HTTP/MCP 入口、Webhook 入口、Deployer 清单解析、
// 沙箱快照导入）统一且仅此处调用 DecodeStrict 完成一次严格校验后转为强类型结构，
// 调用方在内部链路上不得重复校验。
//
// DecodeStrict 执行多遍校验：
//  1. io.LimitReader 强制体积上限（Broker 默认 2 MiB），超限返回 ERR_SCHEMA_STRICT；
//  2. Token 流状态机递归扫描所有 JSON Object 层级，任一同层级重复键立即拒绝；
//  3. santhosh-tekuri/jsonschema/v6 按 additionalProperties:false 全量 Schema 校验；
//  4. DisallowUnknownFields 强类型解码并校验无尾随垃圾字节（Trailing Tokens）。
package schema

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// ErrCodeSchemaStrict 是本包失败时唯一对外错误码（对齐 implementation.md 错误码字典）。
const ErrCodeSchemaStrict = "ERR_SCHEMA_STRICT"

// DefaultMaxBytes 为 Broker 等默认入参体积上限（2 MiB）。
const DefaultMaxBytes int64 = 2 * 1024 * 1024

// 内嵌 Schema 的注册名（Names() 的合法取值）。
const (
	NameManifest        = "manifest"            // 获批发布清单 manifest.json
	NameCandidate       = "candidate"           // 上游构建候选 candidate.json
	NameRequestsProd    = "requests.prod"       // 发布请求 requests/prod.json
	NameJournal         = "journal"             // Deployer 预写日志 journal.json
	NameDeployerState   = "deployer.state"      // Deployer 状态 state.json（active/previous 双版记账）
	NameHostPolicy      = "host-policy"         // 宿主固定发布策略 host-policy.json
	NameDeployEvent     = "deploy-event"        // deploy-events.jsonl 单行事件
	NameMCPRepoRead     = "mcp.repo.read"       // MCP 动作 repo.read 入参
	NameMCPSandboxBuild = "mcp.sandbox.build"   // MCP 动作 sandbox.build 入参
	NameMCPProposalSub  = "mcp.proposal.submit" // MCP 动作 proposal.submit 入参
	NameMCPCIRead       = "mcp.ci.read"         // MCP 动作 ci.read 入参
)

// Reason 枚举严格解码失败的具体阶段，供调用方写审计/日志定位。
type Reason string

const (
	ReasonSizeLimit       Reason = "size_limit"       // 超过 maxBytes 体积上限
	ReasonMalformed       Reason = "malformed_json"   // JSON 语法非法或空输入
	ReasonDuplicateKey    Reason = "duplicate_key"    // 同层级重复 JSON 键
	ReasonSchemaViolation Reason = "schema_violation" // 违反 JSON Schema 约束
	ReasonUnknownField    Reason = "unknown_field"    // 未知字段（DisallowUnknownFields）
	ReasonTypeMismatch    Reason = "type_mismatch"    // 字段类型不符
	ReasonTrailingToken   Reason = "trailing_token"   // 顶层值结束后存在尾随垃圾字节
	ReasonUnknownSchema   Reason = "unknown_schema"   // schemaName 未注册
)

// Error 是 DecodeStrict/Validate 的失败载体；错误码恒为 ERR_SCHEMA_STRICT。
type Error struct {
	Reason     Reason
	SchemaName string
	Field      string
	Detail     string
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString(ErrCodeSchemaStrict)
	b.WriteString(" (reason=")
	b.WriteString(string(e.Reason))
	if e.SchemaName != "" {
		b.WriteString(", schema=")
		b.WriteString(e.SchemaName)
	}
	if e.Field != "" {
		b.WriteString(", field=")
		b.WriteString(e.Field)
	}
	if e.Detail != "" {
		b.WriteString("): ")
		b.WriteString(e.Detail)
	} else {
		b.WriteString(")")
	}
	return b.String()
}

// MarshalJSON 输出带 code 字段的机器可读错误载荷，供 Broker 直接回写 HTTP 错误体。
func (e *Error) MarshalJSON() ([]byte, error) {
	type wire struct {
		Code   string `json:"code"`
		Reason Reason `json:"reason"`
		Schema string `json:"schema,omitempty"`
		Field  string `json:"field,omitempty"`
		Detail string `json:"detail,omitempty"`
	}
	return json.Marshal(wire{
		Code:   ErrCodeSchemaStrict,
		Reason: e.Reason,
		Schema: e.SchemaName,
		Field:  e.Field,
		Detail: e.Detail,
	})
}

// IsStrictError 判定 err 是否为本包严格解码错误；reason 非空时同时校验失败阶段。
func IsStrictError(err error, reason Reason) bool {
	var se *Error
	if !errors.As(err, &se) {
		return false
	}
	return reason == "" || se.Reason == reason
}

// ReadBounded 以硬上限读取全部输入：超过 maxBytes（<=0 时取 DefaultMaxBytes）
// 返还 size_limit 错误，绝不静默截断。
func ReadBounded(r io.Reader, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, &Error{Reason: ReasonMalformed, Detail: "read: " + err.Error()}
	}
	if int64(len(data)) > maxBytes {
		return nil, &Error{
			Reason: ReasonSizeLimit,
			Detail: fmt.Sprintf("body of %d bytes exceeds limit of %d bytes", len(data), maxBytes),
		}
	}
	return data, nil
}

// DecodeStrict 按“重复键扫描 → Schema 校验 → 强类型未知字段拒绝 → 尾随字节拒绝”
// 四层契约解码输入。schemaName 为空时跳过 Schema 校验（调用方显式选择），其余层不放宽。
func DecodeStrict[T any](r io.Reader, maxBytes int64, schemaName string) (T, error) {
	var zero T
	data, err := ReadBounded(r, maxBytes)
	if err != nil {
		return zero, err
	}
	if len(data) == 0 {
		return zero, &Error{Reason: ReasonMalformed, Detail: "empty body"}
	}
	if err := scanDuplicateKeys(data); err != nil {
		return zero, err
	}
	if schemaName != "" {
		if err := Validate(schemaName, data); err != nil {
			return zero, err
		}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var out T
	if err := dec.Decode(&out); err != nil {
		return zero, typedDecodeError(err)
	}
	if tok, err := dec.Token(); err == nil || tok != nil {
		// 合法顶层值之后仅允许 io.EOF；任何残余 Token 均为尾随垃圾。
		return zero, &Error{Reason: ReasonTrailingToken, Detail: "trailing tokens after top-level value"}
	} else if !errors.Is(err, io.EOF) {
		return zero, &Error{Reason: ReasonMalformed, Detail: err.Error()}
	}
	return out, nil
}

// Validate 以命名 Schema 校验 data（须为完整 JSON 文档），不做强类型解码。
func Validate(schemaName string, data []byte) error {
	prepareRegistry()
	if registryErr != nil {
		return &Error{Reason: ReasonUnknownSchema, Detail: registryErr.Error()}
	}
	sch, ok := compiledSchemas[schemaName]
	if !ok {
		return &Error{
			Reason:     ReasonUnknownSchema,
			SchemaName: schemaName,
			Detail:     "known schemas: " + strings.Join(Names(), ", "),
		}
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		return &Error{Reason: ReasonMalformed, Detail: err.Error()}
	}
	if err := sch.Validate(inst); err != nil {
		return &Error{Reason: ReasonSchemaViolation, SchemaName: schemaName, Detail: err.Error()}
	}
	return nil
}

// Names 返回全部已内嵌 Schema 名（字典序稳定）。
func Names() []string {
	names := make([]string, 0, len(embeddedSchemas))
	for name := range embeddedSchemas {
		names = append(names, name)
	}
	// 插入排序：registry 规模恒定且极小。
	for i := 1; i < len(names); i++ {
		for j := i; j > 0 && names[j] < names[j-1]; j-- {
			names[j], names[j-1] = names[j-1], names[j]
		}
	}
	return names
}

// Raw 返回指定 Schema 的原始 JSON 文本（供证据包与夹具比对）。
func Raw(schemaName string) (string, bool) {
	raw, ok := embeddedSchemas[schemaName]
	return raw, ok
}

// scanDuplicateKeys 用 Token 流状态机递归扫描所有 JSON Object 层级，
// 同层级重复键立即返回 duplicate_key 错误（含点分定位路径）。
// 该遍同时完成 JSON 语法合法性预检与尾随 token 检查。
func scanDuplicateKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()

	type frame struct {
		obj       bool
		expectKey bool
		seen      map[string]struct{}
		curKey    string
	}
	var stack []frame
	// rootDone 表示合法顶层值已完整结束；此后出现的任何 Token 均为尾随垃圾。
	rootDone := false
	seenRoot := false

	dup := func(field string) *Error {
		return &Error{Reason: ReasonDuplicateKey, Field: field, Detail: "duplicate object key \"" + field + "\""}
	}
	keyPath := func(extra string) string {
		if len(stack) == 0 {
			return extra
		}
		parts := make([]string, 0, len(stack))
		// 仅回溯父级对象帧的当前键；内层 curKey 属于被检查帧自身，不计入。
		for _, f := range stack[:len(stack)-1] {
			if f.obj && f.curKey != "" {
				parts = append(parts, f.curKey)
			}
		}
		parts = append(parts, extra)
		return strings.Join(parts, ".")
	}

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return &Error{Reason: ReasonMalformed, Detail: err.Error()}
		}
		if rootDone {
			return &Error{Reason: ReasonTrailingToken, Detail: "trailing tokens after top-level value"}
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{', '[':
				seenRoot = true
				stack = append(stack, frame{
					obj:       t == '{',
					expectKey: t == '{',
					seen:      make(map[string]struct{}),
				})
			case '}', ']':
				if len(stack) == 0 {
					return &Error{Reason: ReasonTrailingToken, Detail: "trailing tokens after top-level value"}
				}
				stack = stack[:len(stack)-1]
				if len(stack) == 0 {
					rootDone = true
				}
				if n := len(stack); n > 0 && stack[n-1].obj {
					stack[n-1].expectKey = true
				}
			}
		case string:
			if !seenRoot {
				seenRoot = true
				rootDone = true // 顶层裸标量文档已完整结束
			}
			n := len(stack)
			if n == 0 {
				continue // 顶层数值后的残余字符串已在 rootDone 检查中拦截
			}
			f := &stack[n-1]
			if !f.obj {
				continue // 数组内字符串值
			}
			if f.expectKey {
				if _, exists := f.seen[t]; exists {
					return dup(keyPath(t))
				}
				f.seen[t] = struct{}{}
				f.curKey = t
				f.expectKey = false
			} else {
				f.expectKey = true
			}
		default: // number / bool / nil
			if !seenRoot {
				seenRoot = true
				rootDone = true
			}
			n := len(stack)
			if n == 0 {
				continue
			}
			if stack[n-1].obj {
				stack[n-1].expectKey = true
			}
		}
	}
	if len(stack) > 0 {
		return &Error{Reason: ReasonMalformed, Detail: "unexpected EOF: unbalanced JSON structure"}
	}
	if !seenRoot {
		return &Error{Reason: ReasonMalformed, Detail: "no top-level JSON value"}
	}
	return nil
}

// typedDecodeError 将 encoding/json 的强类型解码错误归类为严格错误。
func typedDecodeError(err error) error {
	msg := err.Error()
	var te *json.UnmarshalTypeError
	if strings.Contains(msg, "unknown field") {
		field := ""
		if errors.As(err, &te) && te.Field != "" {
			field = te.Field
		} else if i := strings.Index(msg, `"`); i >= 0 {
			if j := strings.Index(msg[i+1:], `"`); j >= 0 {
				field = msg[i+1 : i+1+j]
			}
		}
		return &Error{Reason: ReasonUnknownField, Field: field, Detail: msg}
	}
	if errors.As(err, &te) {
		field := te.Field
		if field == "" && te.Struct != "" {
			field = te.Struct
		}
		return &Error{
			Reason: ReasonTypeMismatch,
			Field:  field,
			Detail: fmt.Sprintf("cannot unmarshal %s into field %q of type %s", te.Value, te.Field, te.Type),
		}
	}
	var se *json.SyntaxError
	if errors.As(err, &se) {
		return &Error{Reason: ReasonMalformed, Detail: msg}
	}
	return &Error{Reason: ReasonMalformed, Detail: msg}
}

// ---------------------------------------------------------------------------
// Schema 注册表：内嵌 Schema 文本经一次编译后全局复用。
// ---------------------------------------------------------------------------

const schemaURLBase = "https://schemas.shipmate.dev/v1/"

var (
	registryOnce    sync.Once
	registryErr     error
	compiledSchemas map[string]*jsonschema.Schema
)

func schemaResourceURL(name string) string {
	return schemaURLBase + name + ".json"
}

func prepareRegistry() {
	registryOnce.Do(func() {
		compiledSchemas = make(map[string]*jsonschema.Schema, len(embeddedSchemas))
		c := jsonschema.NewCompiler()
		c.AssertFormat() // date-time 等格式为断言而非注解
		for name, raw := range embeddedSchemas {
			doc, err := jsonschema.UnmarshalJSON(strings.NewReader(raw))
			if err != nil {
				registryErr = fmt.Errorf("embedded schema %q malformed: %w", name, err)
				return
			}
			if err := c.AddResource(schemaResourceURL(name), doc); err != nil {
				registryErr = fmt.Errorf("register schema %q: %w", name, err)
				return
			}
		}
		for name := range embeddedSchemas {
			sch, err := c.Compile(schemaResourceURL(name))
			if err != nil {
				registryErr = fmt.Errorf("compile schema %q: %w", name, err)
				return
			}
			compiledSchemas[name] = sch
		}
	})
}
