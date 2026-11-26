package statemachine

import (
	"os"

	"github.com/Dailiduzhou/shipmate/internal/atomicfile"
)

// AtomicWriteFile 保留包内符号（journal/state/测试沿用），统一委托
// internal/atomicfile；WAL 路径允许自动创建父目录。
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	return atomicfile.WriteEnsureDir(path, data, perm)
}
