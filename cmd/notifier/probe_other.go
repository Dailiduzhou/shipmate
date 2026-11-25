//go:build !unix

package main

// probe_other.go — 非 unix 平台不支持 statfs 巡检（Fail-Closed，不做伪实现）。

import "fmt"

//nolint:revive
func Statfs(path string) (diskPct, inodePct int, err error) {
	return 0, 0, fmt.Errorf("statfs probe unsupported on this platform: %s", path)
}
