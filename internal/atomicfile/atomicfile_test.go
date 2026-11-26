package atomicfile

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestWriteReplacesContentAndPerm(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	if err := Write(path, []byte("v1"), 0o600); err != nil {
		t.Fatalf("write v1: %v", err)
	}
	if err := Write(path, []byte("v2"), 0o640); err != nil {
		t.Fatalf("write v2: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(raw) != "v2" {
		t.Fatalf("content = %q, want v2", raw)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if st.Mode().Perm() != 0o640 {
		t.Fatalf("perm = %o, want 640", st.Mode().Perm())
	}
	// no temp residue
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Fatalf("temp residue: %s", e.Name())
		}
	}
}

func TestWriteMissingDirFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "no", "such", "dir", "f")
	if err := Write(path, []byte("x"), 0o600); err == nil {
		t.Fatal("Write must fail when the parent dir is missing")
	}
}

func TestWriteEnsureDirCreatesParent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a", "b", "journal.json")
	if err := WriteEnsureDir(path, []byte("{}"), 0o600); err != nil {
		t.Fatalf("WriteEnsureDir: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("stat: %v", err)
	}
}

func TestWriteEmptyPathFails(t *testing.T) {
	if err := Write("", []byte("x"), 0o600); err == nil {
		t.Fatal("empty path must fail")
	}
}

// Concurrent replacers must never expose a partially written target.
func TestWriteConcurrentReadersNeverSeeTornContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cursor")
	values := []string{strings.Repeat("a", 1024), strings.Repeat("b", 1024)}
	if err := Write(path, []byte(values[0]), 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			if err := Write(path, []byte(values[i%2]), 0o600); err != nil {
				t.Errorf("write: %v", err)
				return
			}
		}
		close(stop)
	}()
	for {
		select {
		case <-stop:
			wg.Wait()
			return
		default:
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if string(raw) != values[0] && string(raw) != values[1] {
			t.Fatalf("torn read: %d bytes", len(raw))
		}
	}
}
