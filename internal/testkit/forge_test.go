package testkit

import (
	"os/exec"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

// The fake forge takes pushes with its credentials only, refuses when told,
// fails fetches when told, and says what it was sent.
func TestForgeTakesPushesWithItsCredential(t *testing.T) {
	f := StartForge(t, "bot", "pw")
	url := f.Create(t, "org/a.git")
	work := t.TempDir()
	git := func(want bool, args ...string) string {
		t.Helper()
		return run(t, work, want, args...)
	}
	authed := strings.Replace(url, "http://", "http://bot:pw@", 1)
	git(true, "init", "-q")
	git(true, "commit", "-q", "--allow-empty", "-m", "one")
	git(false, "push", url, "HEAD:refs/heads/main")
	git(true, "push", authed, "HEAD:refs/heads/main")
	if sha, err := f.Repo(t, "org/a.git").RefSHA(t.Context(), "refs/heads/main"); err != nil || sha == "" {
		t.Fatalf("main %q %v", sha, err)
	}
	f.FailFetches()
	git(true, "ls-remote", authed)
	empty := t.TempDir()
	run(t, empty, true, "init", "-q")
	run(t, empty, false, "fetch", authed, "main")
	f.Refuse(t, "org/a.git")
	git(true, "commit", "-q", "--allow-empty", "-m", "two")
	if out := git(false, "push", authed, "HEAD:refs/heads/main"); !strings.Contains(out, "refuses") {
		t.Fatalf("%s", out)
	}
	if seen := f.Seen(); len(seen) == 0 || seen[0] != "" {
		t.Fatalf("seen %q", seen)
	}
	f.Close()
	git(false, "ls-remote", authed)
	if msg := failsWith(t, func(tb testing.TB) { f.Repo(tb, "org/none.git") }); !strings.Contains(msg, "holds no") {
		t.Fatal(msg)
	}
	if msg := failsWith(t, func(tb testing.TB) { f.Create(tb, "org/a.git/HEAD/x.git") }); msg == "" {
		t.Fatal("made a repository under a file")
	}
}

// run runs git in dir with no helper of the workstation's, and fails the
// test unless it succeeds exactly when want says.
func run(t *testing.T, dir string, want bool, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=T", "-c", "user.email=t@t", "-c", "init.defaultBranch=main"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(gitrepo.BaseEnv(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	if (err == nil) != want {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}
