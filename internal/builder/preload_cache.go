package builder

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"
)

func ensurePreloadCacheDir(dir string) error {
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("invalid preload cache directory %s", dir)
	}
	if info.Mode().Perm() != 0o700 {
		return os.Chmod(dir, 0o700)
	}
	return nil
}

func materializeFromCache(path, target, digest string, expectedSize int64) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if info.Mode().IsRegular() && info.Mode().Perm() == 0o400 {
		f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		defer f.Close()
		h := sha256.New()
		n, err := io.Copy(h, f)
		if err != nil {
			return false, err
		}
		if (expectedSize < 0 || n == expectedSize) && fmt.Sprintf("%x", h.Sum(nil)) == digest {
			return true, linkOrCopyPreload(f, target)
		}
	}
	// 并发作业可能已替换失效条目。
	current, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if os.SameFile(info, current) {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
	}
	return false, nil
}

func linkOrCopyPreload(f *os.File, target string) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	err = os.Link(f.Name(), target)
	if err == nil {
		linked, err := os.Lstat(target)
		if err != nil {
			return err
		}
		if os.SameFile(info, linked) {
			return nil
		}
		// 校验后缓存路径被替换，改从已校验的文件描述符复制。
		if err := os.Remove(target); err != nil {
			return err
		}
	} else if !errors.Is(err, syscall.EXDEV) && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return writePreloadFile(target, "", func(tmp *os.File) error {
		_, err := io.CopyN(tmp, io.NewSectionReader(f, 0, info.Size()), info.Size())
		return err
	})
}

// writePreloadFile 将已校验的临时文件链接到作业，再原子发布到共享缓存。
func writePreloadFile(target, cachePath string, fill func(*os.File) error) error {
	dest, pattern := target, ".download-*"
	if cachePath != "" {
		dest, pattern = cachePath, ".cache-*"
	}
	dir := filepath.Dir(dest)
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := fill(tmp); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o400); err != nil {
		tmp.Close()
		return err
	}
	if cachePath != "" {
		if err := tmp.Sync(); err != nil {
			tmp.Close()
			return err
		}
		if err := linkOrCopyPreload(tmp, target); err != nil {
			tmp.Close()
			return err
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), dest); err != nil {
		return err
	}
	if cachePath == "" {
		return nil
	}
	parent, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}
