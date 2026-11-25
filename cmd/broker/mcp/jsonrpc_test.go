package mcp

import (
	"strings"
	"testing"
)

func TestDecodeRequest(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		id   string
		code int
	}{
		{"numeric id", `{"jsonrpc":"2.0","method":"ping","id":0}`, "0", 0},
		{"string id", `{"jsonrpc":"2.0","method":"ping","id":"check"}`, `"check"`, 0},
		{"notification", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, "", 0},
		{"null id", `{"jsonrpc":"2.0","method":"ping","id":null}`, "", -32600},
		{"fractional id", `{"jsonrpc":"2.0","method":"ping","id":1.25}`, "", -32600},
		{"batch", `[{"jsonrpc":"2.0","method":"ping","id":1}]`, "", -32600},
		{"unknown field", `{"jsonrpc":"2.0","method":"ping","Method":"tools/call","id":1}`, "", -32600},
		{"duplicate method", `{"jsonrpc":"2.0","method":"ping","method":"tools/call","id":1}`, "", -32600},
		{"null params", `{"jsonrpc":"2.0","method":"ping","params":null,"id":1}`, "", -32600},
		{"malformed", `{"jsonrpc":`, "", -32700},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, problem := decodeRequest(strings.NewReader(tc.body))
			if tc.code == 0 {
				if problem != nil || string(req.id) != tc.id {
					t.Fatalf("request id=%s problem=%+v", req.id, problem)
				}
			} else if problem == nil || problem.number != tc.code {
				t.Fatalf("problem=%+v, want code %d", problem, tc.code)
			}
		})
	}
}
