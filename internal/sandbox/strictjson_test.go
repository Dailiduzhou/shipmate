package sandbox

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

type strictTarget struct {
	Name string `json:"name"`
	Num  int    `json:"num"`
}

func TestDecodeStrictAcceptsCanonical(t *testing.T) {
	var v strictTarget
	v, err := DecodeStrict[strictTarget](bytes.NewReader([]byte(`{"name":"x","num":3}`)), 64, "t")
	if err != nil {
		t.Fatal(err)
	}
	if v.Name != "x" || v.Num != 3 {
		t.Fatalf("bad decode: %+v", v)
	}
}

func TestDecodeStrictRejects(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"duplicate top key", `{"name":"a","name":"b","num":1}`},
		{"duplicate nested key", `{"name":"a","num":1,"extra":{"x":1,"x":2}}`},
		{"duplicate in array object", `{"name":"a","num":1,"arr":[{"v":1,"v":2}]}`},
		{"duplicate key after nested", `{"name":"a","e":{"n":1},"name":"b","num":1}`},
		{"unknown field", `{"name":"a","num":1,"zzz":true}`},
		{"trailing junk", `{"name":"a","num":1}garbage`},
		{"trailing second value", `{"name":"a","num":1} {"name":"b","num":2}`},
		{"not object", `"scalar"`},
		{"unterminated", `{"name":"a","num":1`},
	}
	for _, c := range cases {
		_, err := DecodeStrict[strictTarget](bytes.NewReader([]byte(c.raw)), 1024, "t")
		if err == nil || !errors.Is(err, ErrSchemaStrict) {
			t.Errorf("%s: want ErrSchemaStrict, got %v", c.name, err)
		}
	}
}

func TestDecodeStrictSizeCap(t *testing.T) {
	big := `{"name":"` + strings.Repeat("a", 5000) + `","num":1}`
	if _, err := DecodeStrict[strictTarget](bytes.NewReader([]byte(big)), 4096, "t"); !errors.Is(err, ErrSchemaStrict) {
		t.Fatalf("oversize payload must be rejected, got %v", err)
	}
	// 精确上限边界：恰好 maxBytes 允许
	small := `{"name":"a","num":1}`
	if _, err := DecodeStrict[strictTarget](bytes.NewReader([]byte(small)), int64(len(small)), "t"); err != nil {
		t.Fatalf("exact-size payload rejected: %v", err)
	}
}

func TestDecodeStrictNestedShapes(t *testing.T) {
	// 复合嵌套正常体：键值交替未被误判（数组内字符串与嵌套对象均非键）。
	type inner struct {
		V int `json:"v"`
	}
	type outer struct {
		Name string            `json:"name"`
		Num  int               `json:"num"`
		Arr  []inner           `json:"arr"`
		Map  map[string]string `json:"map"`
	}
	raw := `{"name":"x","num":1,"arr":[{"v":1},{"v":2},{"v":3}],"map":{"k1":"s","k2":"t"}}`
	v, err := DecodeStrict[outer](bytes.NewReader([]byte(raw)), 4096, "t")
	if err != nil {
		t.Fatalf("合法复合体被误拒: %v", err)
	}
	if v.Name != "x" || len(v.Arr) != 3 || v.Map["k2"] != "t" {
		t.Fatalf("解析错误: %+v", v)
	}
}
