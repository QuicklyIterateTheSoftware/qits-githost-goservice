package transport

import (
	"os"
	"path/filepath"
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
