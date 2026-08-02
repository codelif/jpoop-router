package converge

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Replacing a file through a temporary and a rename creates a new inode owned
// by whoever wrote it. For a configuration read by an unprivileged service
// that silently revokes the service's access to its own configuration — the
// tunnel here failed to start with "permission denied" on a file that was
// valid and present.
func TestWriteFileAtomicPreservesOwnership(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte("before"), 0o640); err != nil {
		t.Fatal(err)
	}

	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	original, ok := before.Sys().(*syscall.Stat_t)
	if !ok {
		t.Skip("no unix stat available")
	}

	if err := writeFileAtomic(path, []byte("after"), 0o640); err != nil {
		t.Fatalf("writeFileAtomic: %v", err)
	}

	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	replaced := after.Sys().(*syscall.Stat_t)

	if replaced.Uid != original.Uid || replaced.Gid != original.Gid {
		t.Errorf("ownership changed: %d:%d → %d:%d",
			original.Uid, original.Gid, replaced.Uid, replaced.Gid)
	}
	if after.Mode().Perm() != 0o640 {
		t.Errorf("mode = %v, want 0640", after.Mode().Perm())
	}
	content, _ := os.ReadFile(path)
	if string(content) != "after" {
		t.Errorf("content = %q, want %q", content, "after")
	}
}

// A file that does not exist yet has no ownership to carry over, and creating
// one must not be turned into an error by the attempt.
func TestWriteFileAtomicCreatesNewFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "config.json")
	if err := writeFileAtomic(path, []byte("new"), 0o600); err != nil {
		t.Fatalf("writeFileAtomic: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", info.Mode().Perm())
	}
}
