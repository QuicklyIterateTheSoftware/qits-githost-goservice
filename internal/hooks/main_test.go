package hooks

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
)

const zero = "0000000000000000000000000000000000000000"

// bare makes a bare repository, points the hooks' git at it (GIT_DIR, as
// receive-pack does) and returns a function that writes a commit.
func bare(t *testing.T) func(parent, message string) string {
	t.Helper()
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", "--bare", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v %s", err, out)
	}
	t.Setenv("GIT_DIR", dir)
	for _, kv := range []string{"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t"} {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	empty := git(t, nil, "hash-object", "-t", "tree", "-w", "--stdin")
	return func(parent, message string) string {
		args := []string{"commit-tree", empty, "-m", message}
		if parent != "" {
			args = append(args, "-p", parent)
		}
		return git(t, nil, args...)
	}
}

func git(t *testing.T, stdin []byte, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	} else {
		cmd.Stdin = strings.NewReader("")
	}
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// push sets the environment the HTTP handler hands to the hooks and returns
// the state directory.
func push(t *testing.T, scope refrules.Scope, protected string, options ...string) string {
	t.Helper()
	state := t.TempDir()
	raw, _ := json.Marshal(scope)
	t.Setenv(EnvState, state)
	t.Setenv(EnvScope, string(raw))
	t.Setenv(EnvProtectedRef, protected)
	t.Setenv(EnvPushToken, "secret")
	t.Setenv("GIT_PUSH_OPTION_COUNT", strconv.Itoa(len(options)))
	for i, o := range options {
		t.Setenv("GIT_PUSH_OPTION_"+strconv.Itoa(i), o)
	}
	return state
}

func run(name string, stdin string, args ...string) (int, string) {
	var out strings.Builder
	code := Main(name, args, strings.NewReader(stdin), &out)
	return code, out.String()
}

func service() refrules.Scope {
	return refrules.ScopeOf(&refrules.Credential{Roles: []string{refrules.SystemRole}})
}

func verdict(t *testing.T, state string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(state, rejectFile))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMainRefusesAnUnknownHook(t *testing.T) {
	code, out := run("prepare-commit-msg", "")
	if code != 1 || !strings.Contains(out, `no hook "prepare-commit-msg"`) {
		t.Fatalf("%d %q", code, out)
	}
}

func TestTheUpdateHookNeedsARef(t *testing.T) {
	code, out := run("update", "")
	if code != 1 || !strings.Contains(out, "update hook without a ref") {
		t.Fatalf("%d %q", code, out)
	}
}

func TestTheUpdateHookFailsOnAnUnreadableVerdict(t *testing.T) {
	state := t.TempDir()
	t.Setenv(EnvState, state)
	os.WriteFile(filepath.Join(state, rejectFile), []byte("not json"), 0o600)
	if code, out := run("update", "", "refs/heads/main", "a", "b"); code != 1 || !strings.Contains(out, "update hook failed") {
		t.Fatalf("garbage verdict: %d %q", code, out)
	}
	os.Remove(filepath.Join(state, rejectFile))
	os.Mkdir(filepath.Join(state, rejectFile), 0o700) // a directory cannot be read
	if code, out := run("update", "", "refs/heads/main", "a", "b"); code != 1 || !strings.Contains(out, "update hook failed") {
		t.Fatalf("unreadable verdict: %d %q", code, out)
	}
}

// A ref outside the credential's scope refuses the whole push, each refusal
// named once.
func TestPreReceiveRefusesARefOutsideTheScope(t *testing.T) {
	commit := bare(t)
	c := commit("", "feat(qits-1): one")
	person := refrules.ScopeOf(&refrules.Credential{Claims: map[string]any{refrules.CredentialTypeClaim: "cli"}})
	state := push(t, person, "")
	stdin := fmt.Sprintf("%s %s refs/heads/main\n%s %s refs/heads/main\nshort line\n", zero, c, zero, c)
	code, out := run("pre-receive", stdin)
	if code != 1 || strings.Count(out, "refs/heads/main: ") != 1 {
		t.Fatalf("%d %q", code, out)
	}
	if _, err := os.Stat(filepath.Join(state, rejectFile)); !os.IsNotExist(err) {
		t.Fatal("a refused push wrote a verdict")
	}
}

// No scope in the environment, or a scope that does not parse, is no
// identity: nothing may be pushed.
func TestPreReceiveWithoutAScopePushesNothing(t *testing.T) {
	commit := bare(t)
	c := commit("", "feat(qits-1): one")
	for _, raw := range []string{"", "{not json", `{"rule":""}`} {
		push(t, service(), "")
		t.Setenv(EnvScope, raw)
		code, out := run("pre-receive", zero+" "+c+" refs/heads/main\n")
		if code != 1 || !strings.Contains(out, refrules.NoIdentityRefusal) {
			t.Fatalf("scope %q: %d %q", raw, code, out)
		}
	}
}

// The seatbelt writes single-ref refusals for the update hook and lets the
// push through; the update hook then refuses only that ref.
func TestPreReceiveHandsTheSeatbeltToTheUpdateHook(t *testing.T) {
	commit := bare(t)
	base := commit("", "feat(qits-1): base")
	git(t, nil, "update-ref", "refs/heads/main", base)
	next := commit(base, "feat(qits-1): next")
	state := push(t, service(), "refs/heads/main")
	stdin := base + " " + next + " refs/heads/main\n" + zero + " " + next + " refs/heads/side\n"
	if code, out := run("pre-receive", stdin); code != 0 {
		t.Fatalf("%d %q", code, out)
	}
	v := verdict(t, state)
	if _, ok := v["refs/heads/main"]; !ok || len(v) != 1 {
		t.Fatalf("verdict %v", v)
	}
	if code, out := run("update", "", "refs/heads/main", base, next); code != 1 || !strings.Contains(out, "refs/heads/main: ") {
		t.Fatalf("update main: %d %q", code, out)
	}
	if code, _ := run("update", "", "refs/heads/side", zero, next); code != 0 {
		t.Fatal("the update hook refused an unprotected ref")
	}
}

// -o qits.release lets a fast-forward of the protected ref through, asking
// git whether it is one; a rewind stays refused.
func TestPreReceiveLetsAReleaseFastForward(t *testing.T) {
	commit := bare(t)
	base := commit("", "feat(qits-1): base")
	next := commit(base, "feat(qits-1): next")
	git(t, nil, "update-ref", "refs/heads/main", base)
	state := push(t, service(), "refs/heads/main", refrules.ReleaseOption)
	if code, out := run("pre-receive", base+" "+next+" refs/heads/main\n"); code != 0 {
		t.Fatalf("%d %q", code, out)
	}
	if v := verdict(t, state); len(v) != 0 {
		t.Fatalf("a release fast-forward was refused: %v", v)
	}
	git(t, nil, "update-ref", "refs/heads/main", next)
	state = push(t, service(), "refs/heads/main", refrules.ReleaseOption)
	if code, _ := run("pre-receive", next+" "+base+" refs/heads/main\n"); code != 0 {
		t.Fatal("a seatbelt refusal refused the whole push")
	}
	if v := verdict(t, state); v["refs/heads/main"] == "" {
		t.Fatalf("a release rewind was let through: %v", v)
	}
}

// The verdict that cannot be written fails the hook.
func TestPreReceiveFailsWhenTheVerdictCannotBeWritten(t *testing.T) {
	commit := bare(t)
	c := commit("", "feat(qits-1): one")
	push(t, service(), "")
	t.Setenv(EnvState, filepath.Join(t.TempDir(), "gone"))
	if code, out := run("pre-receive", zero+" "+c+" refs/heads/side\n"); code != 1 || !strings.Contains(out, "pre-receive hook failed") {
		t.Fatalf("%d %q", code, out)
	}
}

// A repository with no ref adopts its history unchecked; once it has one,
// every new commit's message must have an accepted form.
func TestPreReceiveChecksNewCommitMessages(t *testing.T) {
	commit := bare(t)
	bad := commit("", "fixed stuff")
	push(t, service(), "")
	if code, out := run("pre-receive", zero+" "+bad+" refs/heads/main\n"); code != 0 {
		t.Fatalf("an empty repository checked its history: %d %q", code, out)
	}
	git(t, nil, "update-ref", "refs/heads/main", bad)

	good := commit(bad, "feat(qits-1): good")
	if code, out := run("pre-receive", bad+" "+good+" refs/heads/main\n"); code != 0 {
		t.Fatalf("a good message was refused: %d %q", code, out)
	}
	worse := commit(good, "more stuff")
	code, out := run("pre-receive", bad+" "+worse+" refs/heads/main\n")
	if code != 1 || !strings.Contains(out, "more stuff") || !strings.Contains(out, "refs/heads/main: "+refrules.MessageRejection) {
		t.Fatalf("a bad message got through: %d %q", code, out)
	}
	if strings.Contains(out, "feat(qits-1): good") {
		t.Fatalf("a good commit was named: %q", out)
	}
}

// Deletes and tags bring no commits to check; a tip that is no commit (a
// tag of a tree) starts no walk.
func TestPreReceiveChecksNoMessagesWithoutNewCommits(t *testing.T) {
	commit := bare(t)
	base := commit("", "feat(qits-1): base")
	git(t, nil, "update-ref", "refs/heads/main", base)
	push(t, service(), "")
	if code, out := run("pre-receive", base+" "+zero+" refs/heads/side\n"); code != 0 {
		t.Fatalf("delete: %d %q", code, out)
	}
	tree := git(t, nil, "hash-object", "-t", "tree", "-w", "--stdin")
	if code, out := run("pre-receive", zero+" "+tree+" refs/tags/tree\n"); code != 0 {
		t.Fatalf("tree tag: %d %q", code, out)
	}
}

// A host that cannot read its repository lets the push through: the host
// is broken, not the push.
func TestPreReceiveLetsThroughWhenTheRepositoryCannotBeRead(t *testing.T) {
	commit := bare(t)
	c := commit("", "fixed stuff")
	push(t, service(), "")
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "missing"))
	if code, out := run("pre-receive", zero+" "+c+" refs/heads/main\n"); code != 0 {
		t.Fatalf("%d %q", code, out)
	}
}

// More new commits than the walk cap refuse the push unchecked.
func TestPreReceiveRefusesPastTheWalkCap(t *testing.T) {
	commit := bare(t)
	base := commit("", "feat(qits-1): base")
	git(t, nil, "update-ref", "refs/heads/main", base)
	var fi strings.Builder
	n := refrules.WalkCap + 1
	for i := 1; i <= n; i++ {
		msg := "feat(qits-1): c" + strconv.Itoa(i)
		fmt.Fprintf(&fi, "commit refs/heads/big\nmark :%d\ncommitter t <t@t> 0 +0000\ndata %d\n%s\n", i, len(msg), msg)
		if i == 1 {
			fmt.Fprintf(&fi, "from %s\n", base)
		}
		fi.WriteString("\n")
	}
	git(t, []byte(fi.String()), "fast-import", "--quiet")
	tip := git(t, nil, "rev-parse", "refs/heads/big")
	git(t, nil, "update-ref", "-d", "refs/heads/big")
	push(t, service(), "")
	code, out := run("pre-receive", zero+" "+tip+" refs/heads/big\n")
	if code != 1 || !strings.Contains(out, "refs/heads/big: "+refrules.CapRejection) {
		t.Fatalf("%d %q", code, out)
	}
}

// post-receive appends what moved to the state directory, which Received
// reads back; without a state directory it does nothing.
func TestPostReceiveWritesWhatMoved(t *testing.T) {
	state := t.TempDir()
	t.Setenv(EnvState, state)
	a := strings.Repeat("a", 40)
	if code, out := run("post-receive", zero+" "+a+" refs/heads/main\n"); code != 0 {
		t.Fatalf("%d %q", code, out)
	}
	if code, _ := run("post-receive", a+" "+zero+" refs/heads/old\n"); code != 0 {
		t.Fatal("second post-receive failed")
	}
	got, err := Received(state)
	if err != nil {
		t.Fatal(err)
	}
	want := []refrules.Command{{Old: zero, New: a, Ref: "refs/heads/main"}, {Old: a, New: zero, Ref: "refs/heads/old"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("received %v", got)
	}

	t.Setenv(EnvState, "")
	if code, _ := run("post-receive", "x"); code != 0 {
		t.Fatal("post-receive without a state failed")
	}
	t.Setenv(EnvState, filepath.Join(state, "gone"))
	if code, out := run("post-receive", "x"); code != 1 || !strings.Contains(out, "post-receive hook failed") {
		t.Fatalf("missing state: %d %q", code, out)
	}
}

func TestReceivedWithoutAFileIsEmptyAndAnUnreadableOneFails(t *testing.T) {
	state := t.TempDir()
	if got, err := Received(state); err != nil || got != nil {
		t.Fatalf("%v %v", got, err)
	}
	os.Mkdir(filepath.Join(state, ReceivedFile), 0o700)
	if _, err := Received(state); err == nil {
		t.Fatal("a directory read as the received file")
	}
	// A line longer than the scanner's limit is an error, not a silent cut.
	long := filepath.Join(t.TempDir(), "s")
	os.Mkdir(long, 0o700)
	os.WriteFile(filepath.Join(long, ReceivedFile), bytes.Repeat([]byte("x"), 2<<20), 0o600)
	if _, err := Received(long); err == nil {
		t.Fatal("an overlong line read")
	}
}

// Install writes executable scripts that exec the hook binary, and can run
// again over its own output.
func TestInstallWritesTheScripts(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "hooks")
	for range 2 {
		if err := Install(dir); err != nil {
			t.Fatal(err)
		}
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != len(Names) {
		t.Fatalf("left %d files, want %d", len(entries), len(Names))
	}
	for _, name := range Names {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o111 == 0 {
			t.Fatalf("%s is not executable", name)
		}
		raw, _ := os.ReadFile(filepath.Join(dir, name))
		if !strings.Contains(string(raw), `exec "$`+EnvBin+`" hook `+name) {
			t.Fatalf("%s: %q", name, raw)
		}
	}
	file := filepath.Join(t.TempDir(), "file")
	os.WriteFile(file, nil, 0o600)
	if err := Install(filepath.Join(file, "hooks")); err == nil {
		t.Fatal("installed below a file")
	}
	ro := filepath.Join(t.TempDir(), "ro")
	os.Mkdir(ro, 0o500)
	if err := Install(ro); err == nil {
		t.Fatal("installed into a read-only directory")
	}
}

// A pushed commit whose parent is missing breaks the walk: the host cannot
// read it, so the push goes through unchecked.
func TestPreReceiveLetsThroughWhenTheWalkFails(t *testing.T) {
	commit := bare(t)
	base := commit("", "feat(qits-1): base")
	git(t, nil, "update-ref", "refs/heads/main", base)
	tree := git(t, nil, "hash-object", "-t", "tree", "-w", "--stdin")
	body := "tree " + tree + "\nparent " + strings.Repeat("1", 40) + "\nauthor t <t@t> 0 +0000\ncommitter t <t@t> 0 +0000\n\nfixed stuff\n"
	broken := git(t, []byte(body), "hash-object", "-t", "commit", "-w", "--literally", "--stdin")
	push(t, service(), "")
	if code, out := run("pre-receive", zero+" "+broken+" refs/heads/side\n"); code != 0 {
		t.Fatalf("%d %q", code, out)
	}
}

// Input git did not write (a line past the scanner's limit) fails the hook.
func TestPreReceiveFailsOnUnreadableInput(t *testing.T) {
	bare(t)
	push(t, service(), "")
	if code, out := run("pre-receive", strings.Repeat("x", 2<<20)); code != 1 || !strings.Contains(out, "pre-receive hook failed") {
		t.Fatalf("%d %.200q", code, out)
	}
}

type failing struct{}

func (failing) Read([]byte) (int, error) { return 0, fmt.Errorf("broken pipe") }

func TestPostReceiveFailsWhenItsInputBreaks(t *testing.T) {
	t.Setenv(EnvState, t.TempDir())
	var out strings.Builder
	if code := Main("post-receive", nil, failing{}, &out); code != 1 || !strings.Contains(out.String(), "broken pipe") {
		t.Fatalf("%d %q", code, out.String())
	}
}

func TestReceivedFailsOnAnUnreadableFile(t *testing.T) {
	state := t.TempDir()
	os.WriteFile(filepath.Join(state, ReceivedFile), nil, 0o000)
	if _, err := Received(state); err == nil {
		t.Fatal("an unreadable file read")
	}
}

// A script that cannot be put in place (a directory holds its name) fails
// Install and leaves no temporary file.
func TestInstallFailsWhenAScriptCannotBeRenamed(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, Names[0], "x"), 0o755)
	if err := Install(dir); err == nil {
		t.Fatal("installed over a directory")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("left %d entries", len(entries))
	}
}
