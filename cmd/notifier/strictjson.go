package main

// strictjson.go — notifier 跨信任边界严格 JSON 解码入口。
//
// 配置文件与本地控制面统一委托 internal/schema：体积上限、同层级重复键拒绝、
// 未知字段拒绝与尾随垃圾拒绝。notifier 自有结构不在全局命名 Schema 注册表中，
// 因此 schemaName 传空，仅使用强类型严格解码管线。
//
// GitHub Webhook 载荷经 HMAC 验签，字段随平台演进；webhook.go 仅调用
// ScanDuplicateKeys 做歧义防御，字段提取保持宽容。
//
// 收敛计划（follow-up F-1）：待 internal/schema 注册 alert-intake 与 session 两个
// Schema 嵌件（additionalProperties:false 同构）后，本镜像收敛为单点转调并删除；
// 行为差异基线由 mirror_consistency_test.go 固化（foundation 归口，本轮不动 internal/*）。

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/Dailiduzhou/shipmate/internal/schema"
)

// ErrPayloadTooLarge 入口载荷超出体积上限（调用方应映射 413）。
var ErrPayloadTooLarge = errors.New("payload exceeds size limit")

// ScanDuplicateKeys 使用公共严格解码管线扫描完整 JSON 文档；任一同层级重复键、
// 非法 JSON 或尾随 Token 均返回错误。json.RawMessage 不在此阶段绑定业务结构。
func ScanDuplicateKeys(data []byte) error {
	_, err := schema.DecodeStrict[json.RawMessage](bytes.NewReader(data), int64(len(data)), "")
	return err
}

// DecodeStrict 将 data 严格解码至 dst。具体强类型由调用点推断。
func DecodeStrict[T any](data []byte, dst *T) error {
	return DecodeStrictLimited(bytes.NewReader(data), int64(len(data)), dst)
}

// DecodeStrictLimited 在公共严格解码入口上保留 notifier 的 413 错误哨兵映射。
func DecodeStrictLimited[T any](r io.Reader, maxBytes int64, dst *T) error {
	out, err := schema.DecodeStrict[T](r, maxBytes, "")
	if err != nil {
		if schema.IsStrictError(err, schema.ReasonSizeLimit) {
			return fmt.Errorf("%w: %w", ErrPayloadTooLarge, err)
		}
		return err
	}
	*dst = out
	return nil
}
