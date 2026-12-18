package git

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain keeps every temporary file of the tests (local git copies, t.TempDir) inside the sandbox's scratch
// directory.
func TestMain(m *testing.M) {
	dir, err := filepath.Abs(filepath.Join("..", "..", "..", "scratch", "m1-tmp"))
	if err == nil && os.MkdirAll(dir, 0o700) == nil {
		_ = os.Setenv("TMPDIR", dir)
	}
	code := m.Run()
	if err == nil {
		_ = os.RemoveAll(dir)
	}
	os.Exit(code)
}
