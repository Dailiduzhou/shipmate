package main

// strictjson_test.go — 严格解码契约（internal/schema 镜像向量）：重复键、未知字段、
// 尾随垃圾、嵌套重复键与体积上限。

import (
	"errors"
	"strings"
	"testing"
)

type strictTarget struct {
	A string `json:"a"`
	B int    `json:"b"`
	C *struct {
		D string `json:"d"`
	} `json:"c,omitempty"`
}

func TestScanDuplicateKeysTopLevel(t *testing.T) {
	if err := ScanDuplicateKeys([]byte(`{"a":1,"a":2}`)); err == nil {
		t.Fatal("top-level duplicate must fail")
	}
	if err := ScanDuplicateKeys([]byte(`{"a":1,"b":2}`)); err != nil {
		t.Fatalf("valid object rejected: %v", err)
	}
}

func TestScanDuplicateKeysNested(t *testing.T) {
	if err := ScanDuplicateKeys([]byte(`{"a":1,"c":{"d":"x","d":"y"}}`)); err == nil {
		t.Fatal("nested duplicate must fail")
	}
	if err := ScanDuplicateKeys([]byte(`{"a":1,"c":{"d":"x","e":{"f":1,"f":2}}}`)); err == nil {
		t.Fatal("deep nested duplicate must fail")
	}
	// 不同层级的同名键合法。
	if err := ScanDuplicateKeys([]byte(`{"a":1,"c":{"a":"x"}}`)); err != nil {
		t.Fatalf("scoped keys must be allowed: %v", err)
	}
}

func TestScanDuplicateKeysInArrays(t *testing.T) {
	if err := ScanDuplicateKeys([]byte(`[{"x":1},{"x":1,"x":2}]`)); err == nil {
		t.Fatal("duplicate inside array element must fail")
	}
}

func TestDecodeStrictUnknownField(t *testing.T) {
	var dst strictTarget
	if err := DecodeStrict([]byte(`{"a":"x","b":1,"zzz":true}`), &dst); err == nil {
		t.Fatal("unknown field must be rejected")
	}
}

func TestDecodeStrictTrailingData(t *testing.T) {
	var dst strictTarget
	if err := DecodeStrict([]byte(`{"a":"x","b":1} {"a":"y"}`), &dst); err == nil {
		t.Fatal("trailing object must be rejected")
	}
	if err := DecodeStrict([]byte(`{"a":"x","b":1}]`), &dst); err == nil {
		t.Fatal("trailing bracket must be rejected")
	}
}

func TestDecodeStrictValid(t *testing.T) {
	var dst strictTarget
	if err := DecodeStrict([]byte(`{"a":"x","b":2,"c":{"d":"deep"}}`), &dst); err != nil {
		t.Fatal(err)
	}
	if dst.A != "x" || dst.B != 2 || dst.C.D != "deep" {
		t.Fatalf("dst = %+v", dst)
	}
}

func TestDecodeStrictLimitedSize(t *testing.T) {
	var dst map[string]any
	big := `{"pad":"` + strings.Repeat("x", 256) + `"}`
	err := DecodeStrictLimited(strings.NewReader(big), 128, &dst)
	if !errors.Is(err, ErrPayloadTooLarge) {
		t.Fatalf("err = %v want ErrPayloadTooLarge", err)
	}
	err = DecodeStrictLimited(strings.NewReader(big), 512, &dst)
	if err != nil {
		t.Fatal(err)
	}
}
