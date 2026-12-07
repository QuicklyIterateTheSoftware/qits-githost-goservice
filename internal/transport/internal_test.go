package transport

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestWriteSyncedWritesOrFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := writeSynced(path, []byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := writeSynced(path, []byte("2")); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != "2" {
		t.Fatalf("%q", raw)
	}
	if err := writeSynced(filepath.Join(t.TempDir(), "gone", "f"), nil); err == nil {
		t.Fatal("wrote into a missing directory")
	}
}

func TestSanitizeNamesTheUser(t *testing.T) {
	for in, want := range map[string]string{"": "anonymous", "ann": "ann", "a\x00n\x7fn\n": "ann", "zoë": "zoë"} {
		if got := sanitize(in); got != want {
			t.Errorf("sanitize(%q) = %q", in, got)
		}
	}
}

// writeSynced reports a write that does not fit and a file that cannot be
// synced, rather than a record that is silently not on disk.
func TestWriteSyncedReportsWriteAndSyncFailures(t *testing.T) {
	// /dev/full refuses every write with ENOSPC.
	if err := writeSynced("/dev/full", []byte("x")); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("write to a full device: %v", err)
	}
	// A pipe takes the write, but cannot be synced.
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	reader, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if err := writeSynced(fifo, []byte("x")); !errors.Is(err, syscall.EINVAL) {
		t.Fatalf("sync of a pipe: %v", err)
	}
}
