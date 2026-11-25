package audit

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/gowebpki/jcs"
)

// canonicalRecord 将任意 JSON 可序列化值规范为 RFC 8785 (JCS) 字节流：
// 键按 UTF-16 码单元升序、字符串最小转义、数字按 ES6 双精度语义。
// 负载必须满足 I-JSON（数值在 IEEE-754 精确域内），否则返回错误。
func canonicalRecord(v map[string]any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	canonical, err := jcs.Transform(raw)
	if err != nil {
		return nil, err
	}
	// 稳定性复验：重新解析再规范化必须字节一致；不一致说明负载不是 I-JSON，
	// 该记录的哈希在复验端不可重现，必须在落盘前拒绝（Fail-Closed）。
	var roundTripped map[string]any
	if err := json.Unmarshal(canonical, &roundTripped); err != nil {
		return nil, err
	}
	raw2, err := json.Marshal(roundTripped)
	if err != nil {
		return nil, err
	}
	canonical2, err := jcs.Transform(raw2)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(canonical, canonical2) {
		return nil, fmt.Errorf("value is not canonicalizable (I-JSON violation)")
	}
	return canonical2, nil
}

func newByteReader(b []byte) *bytes.Reader { return bytes.NewReader(b) }
