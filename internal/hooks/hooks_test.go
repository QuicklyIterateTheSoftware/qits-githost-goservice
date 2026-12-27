package hooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The update hook fails closed: no state, or no verdict, refuses the ref.
func TestTheUpdateHookRefusesWithoutAVerdict(t *testing.T) {
	ref := []string{"refs/heads/main", "a", "b"}
	run := func() (int, string) {
		var out strings.Builder
		code, err := updateHook(ref, &out)
		if err != nil {
			t.Fatal(err)
		}
		return code, out.String()
	}
	t.Setenv(EnvState, "")
	if code, out := run(); code != 1 || !strings.Contains(out, NoVerdictRefusal) {
		t.Fatalf("no state: %d %q", code, out)
	}
	state := t.TempDir()
	t.Setenv(EnvState, filepath.Join(state, "gone"))
	if code, out := run(); code != 1 || !strings.Contains(out, NoVerdictRefusal) {
		t.Fatalf("state removed: %d %q", code, out)
	}
	t.Setenv(EnvState, state)
	if code, out := run(); code != 1 || !strings.Contains(out, NoVerdictRefusal) {
		t.Fatalf("no verdict: %d %q", code, out)
	}
	os.WriteFile(filepath.Join(state, rejectFile), []byte("{}"), 0o600)
	if code, _ := run(); code != 0 {
		t.Fatal("an empty verdict refused")
	}
	os.WriteFile(filepath.Join(state, rejectFile), []byte(`{"refs/heads/main":"protected"}`), 0o600)
	if code, out := run(); code != 1 || !strings.Contains(out, "protected") {
		t.Fatalf("refused ref: %d %q", code, out)
	}
}

// A line that is not read is refused, not skipped: no rule would see it.
func TestThePreReceiveHookReadsEveryRef(t *testing.T) {
	zero, sha := strings.Repeat("0", 40), strings.Repeat("a", 40)
	for _, space := range []string{"\u00a0", "\u0085", "\u2003", "\u3000"} {
		got, unread, err := readCommands(strings.NewReader(zero + " " + sha + " refs/heads/a" + space + "b\n" + sha + " " + zero + " refs/heads/c\n"))
		if err != nil || unread != 0 || len(got) != 2 || got[0].Ref != "refs/heads/a"+space+"b" || got[1].Ref != "refs/heads/c" {
			t.Errorf("%q: %+v, %d not read, %v", space, got, unread, err)
		}
	}
	t.Setenv(EnvState, t.TempDir())
	t.Setenv(EnvScope, `{"rule":"SERVICE_CLIENT"}`)
	for _, line := range []string{zero + " " + sha, sha + "  refs/heads/a", "x"} {
		var out strings.Builder
		if code, err := preReceive(strings.NewReader(line+"\n"), &out); code == 0 || err == nil {
			t.Errorf("%q passed: %q", line, out.String())
		}
	}
}
