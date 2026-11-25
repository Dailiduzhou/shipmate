package policy

import (
	"crypto/sha1"
	"fmt"
)

// BlobSHA 计算 Git blob 对象哈希：sha1("blob <size>\x00" || content)。
// 用于本地构造候选 Tree 与远端 CreateBlob 返回值的完整性比对。
func BlobSHA(content []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(content))
	h.Write(content)
	return fmt.Sprintf("%x", h.Sum(nil))
}
