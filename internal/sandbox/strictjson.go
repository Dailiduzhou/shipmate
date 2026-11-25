package sandbox

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// ErrSchemaStrict 与全局统一错误码 ERR_SCHEMA_STRICT 对齐：未知字段 / 重复键 /
// 超限 / Schema 违例。
var ErrSchemaStrict = errors.New("ERR_SCHEMA_STRICT")

// DecodeStrict 在跨信任边界完成一次严格 JSON 解码（禁止内部链路重复复查）：
//  1. io.LimitReader(maxBytes+1) 强制体积上限，超限即拒绝；
//  2. 第一遍 Token 流扫描递归发现任意同层级重复键立即拒绝；
//  3. 第二遍开 DisallowUnknownFields 解码至强类型结构；
//  4. 校验无尾随垃圾 Token。
//
// 说明：该函数与 internal/schema.DecodeStrict[T] 契约完全一致（internal/AGENTS.md
// 二.1）；并行开发分支中 foundation 包尚未合入，本模块先落此同语义实现，
// 合并时可整体将调用点切换至 internal/schema。
func DecodeStrict[T any](r io.Reader, maxBytes int64, schemaName string) (T, error) {
	var out T
	if maxBytes <= 0 {
		return out, fmt.Errorf("%w: invalid maxBytes for %s", ErrSchemaStrict, schemaName)
	}
	limited := io.LimitReader(r, maxBytes+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return out, fmt.Errorf("%w: read %s: %v", ErrSchemaStrict, schemaName, err)
	}
	if int64(len(raw)) > maxBytes {
		return out, fmt.Errorf("%w: %s exceeds %d bytes", ErrSchemaStrict, schemaName, maxBytes)
	}
	if err := rejectDuplicateKeys(bytes.NewReader(raw)); err != nil {
		return out, fmt.Errorf("%w: %s: %v", ErrSchemaStrict, schemaName, err)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return out, fmt.Errorf("%w: %s: %v", ErrSchemaStrict, schemaName, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return out, fmt.Errorf("%w: %s: trailing tokens", ErrSchemaStrict, schemaName)
	}
	return out, nil
}

type jsonFrame struct {
	isObject bool
	// expectValue 仅对象帧使用：false=下一个字符串 token 是键，true=它是某键的值。
	expectValue bool
}

// rejectDuplicateKeys 用 Token 流状态机递归扫描所有对象层级，
// 发现任意同层级重复键立即报错（弥补标准库后键覆盖前键的解析歧义）。
func rejectDuplicateKeys(r io.Reader) error {
	dec := json.NewDecoder(r)
	dec.UseNumber()
	var stack []jsonFrame
	var keys []map[string]struct{} // 与对象帧一一对应的“已见键”集合
	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			if len(stack) != 0 {
				return fmt.Errorf("unterminated container")
			}
			return nil
		}
		if err != nil {
			return err
		}
		switch t := tok.(type) {
		case json.Delim:
			switch t {
			case '{':
				stack = append(stack, jsonFrame{isObject: true})
				keys = append(keys, make(map[string]struct{}))
			case '[':
				stack = append(stack, jsonFrame{isObject: false})
			case '}', ']':
				if len(stack) == 0 {
					return fmt.Errorf("unbalanced container")
				}
				top := stack[len(stack)-1]
				if (t == '}' && !top.isObject) || (t == ']' && top.isObject) {
					return fmt.Errorf("mismatched container delim")
				}
				stack = stack[:len(stack)-1]
				if t == '}' {
					keys = keys[:len(keys)-1]
				}
				// 嵌套容器是父对象某键的值：闭合后父对象回到“等待下一个键”。
				if len(stack) > 0 && stack[len(stack)-1].isObject {
					stack[len(stack)-1].expectValue = false
				}
			}
		case string:
			if len(stack) == 0 {
				continue // 顶层裸标量，后续 Decode 会拒绝
			}
			top := &stack[len(stack)-1]
			if !top.isObject {
				continue // 数组元素不是键
			}
			if !top.expectValue {
				seen := keys[len(keys)-1]
				if _, dup := seen[t]; dup {
					return fmt.Errorf("duplicate key %q in object", t)
				}
				seen[t] = struct{}{}
				top.expectValue = true
			} else {
				top.expectValue = false
			}
		default:
			// 数字 / 布尔 / null：对象内必为值，将父对象拨回“等待键”。
			if len(stack) > 0 {
				if top := &stack[len(stack)-1]; top.isObject {
					top.expectValue = false
				}
			}
		}
	}
}
