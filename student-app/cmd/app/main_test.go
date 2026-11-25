package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestConfigFailureOutputContainsNoConfigValues(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "app.yaml")
	const value = "fixture"
	if err := os.WriteFile(configPath, []byte("db:\n  port: "+value+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("APP_CONFIG_FILE", configPath)

	for _, tc := range []struct {
		name string
		call func() int
		want int
	}{
		{"serve", func() int { return runServe(nil) }, 1},
		{"migrate", func() int {
			return runMigrate([]string{"--migrations-dir=migrations", "--target-version=1", "--release-id=test", "--expected-tree-sha256=" + strings.Repeat("0", 64)})
		}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output, err := os.CreateTemp(dir, "output-")
			if err != nil {
				t.Fatal(err)
			}
			defer output.Close()
			stdout, stderr := os.Stdout, os.Stderr
			os.Stdout, os.Stderr = output, output
			defer func() { os.Stdout, os.Stderr = stdout, stderr }()
			if code := tc.call(); code != tc.want {
				t.Fatalf("exit = %d, want %d", code, tc.want)
			}
			body, err := os.ReadFile(output.Name())
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(body), value) || !strings.Contains(string(body), "config_error") {
				t.Fatal("config failure must be logged without parser input")
			}
		})
	}
}
