package main

// runbook_coverage_test.go — 错误码字典与排障手册的覆盖门禁。
// 依据 student-ops/runbooks/README.md：新增错误码必须在同一提交内补齐 <ERR_CODE>.md。

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// notifierErrCodes 返回本包定义的全部全局错误码（与 implementation.md 字典一一对应）。
func notifierErrCodes(t *testing.T) []string {
	t.Helper()
	// 直接从源码抽取常量字面量，避免维护第二份清单。
	src, err := os.ReadFile("errcodes.go")
	if err != nil {
		t.Fatalf("读 errcodes.go: %v", err)
	}
	var codes []string
	for _, line := range strings.Split(string(src), "\n") {
		if !strings.Contains(line, "=") || !strings.Contains(line, "\"") {
			continue
		}
		start := strings.Index(line, "\"")
		end := strings.Index(line[start+1:], "\"")
		if start < 0 || end < 0 {
			continue
		}
		v := line[start+1 : start+1+end]
		if strings.HasPrefix(v, "ERR_") || v == "INITIAL_DEPLOY_FAILED" ||
			v == "ManualRequired" || v == "PRE_CUTOVER_BLOCKED" || v == "AUTO_ROLLBACK_COMPLETED" {
			codes = append(codes, v)
		}
	}
	return codes
}

func TestEveryNotifierErrCodeHasRunbook(t *testing.T) {
	codes := notifierErrCodes(t)
	if len(codes) == 0 {
		t.Fatal("未从 errcodes.go 抽取到任何错误码")
	}
	dir := filepath.Join("..", "..", "student-ops", "runbooks")
	for _, code := range codes {
		if _, err := os.Stat(filepath.Join(dir, code+".md")); err != nil {
			t.Errorf("错误码 %s 缺少排障手册 %s/%s.md", code, dir, code)
		}
	}
}
