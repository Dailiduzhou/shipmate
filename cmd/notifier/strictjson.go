package main

// strictjson.go — 跨信任边界严格 JSON 解码（internal/schema 契约的进程内镜像）。
//
// 契约（internal/AGENTS.md §二.1）：体积上限 + 同层级重复键拒绝（弥补标准库后键覆盖前键）+
// 未知字段拒绝（DisallowUnknownFields）+ 尾随垃圾字节拒绝。foundation 的 internal/schema
// 落地后，本文件收敛为 schema.DecodeStrict 的单点转调；严格性向量由 strictjson_test.go 固化。
//
// GitHub Webhook 载荷是经 HMAC 验签的 GitHub 一方数据，字段随平台演进，因此 webhook.go 仅对
// 其执行 ScanDuplicateKeys（歧义防御），字段提取保持宽容；本仓库自有的跨进程接口
// （/v1/alerts、/v1/sessions、配置文件）一律走 DecodeStrict 全严格管线。

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

var (
	// ErrDuplicateKey 命中同层级重复 JSON 键。
	errDuplicateKey = errors.New("duplicate json key")
	// ErrTrailingData 解码完成后仍有尾随字节。
	errTrailingData = errors.New("trailing data after json value")
)

// ScanDuplicateKeys 以 Token 流状态机递归扫描所有 Object 层级，发现任意同层级重复键立即报错。
func ScanDuplicateKeys(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := scanValue(dec, 0); err != nil {
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%w: empty json value", err)
		}
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return errTrailingData
		}
		return fmt.Errorf("trailing token: %w", err)
	}
	return nil
}

func scanValue(dec *json.Decoder, depth int) error {
	if depth > 64 {
		return fmt.Errorf("json nesting too deep: %d", depth)
	}
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil // 标量
	}
	switch delim {
	case '{':
		keys := make(map[string]struct{})
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyTok.(string)
			if !ok {
				return fmt.Errorf("object key is not a string")
			}
			if _, dup := keys[key]; dup {
				return fmt.Errorf("%w: %q", errDuplicateKey, key)
			}
			keys[key] = struct{}{}
			if err := scanValue(dec, depth+1); err != nil {
				return err
			}
		}
		_, err = dec.Token() // 消费 '}'                 default:
		return err
	case '[':
		for dec.More() {
			if err := scanValue(dec, depth+1); err != nil {
				return err
			}
		}
		_, err = dec.Token() // 消费 ']'
		return err
	default:
		return fmt.Errorf("unexpected delimiter %q", delim)
	}
}

// DecodeStrict 严格解码：重复键扫描 → DisallowUnknownFields → 尾随字节拒绝。
func DecodeStrict(data []byte, dst any) error {
	if err := ScanDuplicateKeys(data); err != nil {
		return err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err == nil {
			return errTrailingData
		}
		return fmt.Errorf("trailing data: %w", err)
	}
	return nil
}

// ErrPayloadTooLarge 入口载荷超出体积上限（调用方应映射 413）。
var ErrPayloadTooLarge = errors.New("payload exceeds size limit")

// DecodeStrictLimited 在 DecodeStrict 前经 io.LimitReader 强制体积上限（超限报错）。
func DecodeStrictLimited(r io.Reader, maxBytes int64, dst any) error {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return err
	}
	if int64(len(data)) > maxBytes {
		return fmt.Errorf("%w: limit=%d bytes", ErrPayloadTooLarge, maxBytes)
	}
	return DecodeStrict(data, dst)
}
