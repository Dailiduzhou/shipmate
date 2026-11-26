package sandbox

import (
	"os"

	"github.com/Dailiduzhou/shipmate/internal/atomicfile"
)

// AtomicWriteFile 保留包内符号（调用方与测试沿用），统一委托 internal/atomicfile。
func AtomicWriteFile(path string, data []byte, perm os.FileMode) error {
	return atomicfile.Write(path, data, perm)
}
