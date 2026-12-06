package testkit

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

func TestMain(m *testing.M) { Main(m) }

// fatal stands in for a test and records the first Fatal instead of
// ending the real test.
type fatal struct {
	testing.TB
	msg string
}

func (f *fatal) Fatal(args ...any) { f.msg = fmt.Sprint(args...); panic(f) }

func (f *fatal) Fatalf(format string, args ...any) { f.msg = fmt.Sprintf(format, args...); panic(f) }

// failsWith runs fn with a recording test and returns what it failed with,
// or "" when it did not fail.
func failsWith(t *testing.T, fn func(tb testing.TB)) (msg string) {
	t.Helper()
	f := &fatal{TB: t}
	defer func() {
		if r := recover(); r != nil {
			if r != f {
				panic(r)
			}
			msg = f.msg
		}
	}()
	fn(f)
	return ""
}

func TestSeedHelpersFailTheTest(t *testing.T) {
	s, err := gitrepo.NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := s.Create(context.Background(), "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	commit := Commit(t, repo, "", Text(map[string]string{"a": "a\n"}), nil, "feat(qits-1): a")
	if msg := failsWith(t, func(tb testing.TB) { Commit(tb, repo, strings.Repeat("0", 40), nil, nil, "x") }); !strings.Contains(msg, "read-tree") {
		t.Fatalf("commit on a missing parent: %q", msg)
	}
	if msg := failsWith(t, func(tb testing.TB) { SetRef(tb, repo, "refs/heads/x", strings.Repeat("1", 40)) }); msg == "" {
		t.Fatal("set a ref to a missing commit")
	}
	SetRef(t, repo, "refs/heads/main", commit)
	if got, _ := repo.RefSHA(context.Background(), "refs/heads/main"); got != commit {
		t.Fatalf("main at %s", got)
	}
}

func TestStartFailsTheTestOnABadSetup(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	os.WriteFile(file, nil, 0o600)
	stateFile := t.TempDir()
	os.WriteFile(filepath.Join(stateFile, "state"), nil, 0o600)
	hooksFile := t.TempDir()
	os.MkdirAll(filepath.Join(hooksFile, "state"), 0o750)
	os.WriteFile(filepath.Join(hooksFile, "state", "hooks"), nil, 0o600)
	for name, change := range map[string]func(*config.Config){
		"repositories": func(c *config.Config) { c.DataDir = file },
		"state":        func(c *config.Config) { c.DataDir = stateFile },
		"hooks":        func(c *config.Config) { c.DataDir = hooksFile },
		"git":          func(c *config.Config) { c.Git = "no-such-git" },
	} {
		if msg := failsWith(t, func(tb testing.TB) { Start(tb, Options{Config: change}) }); msg == "" {
			t.Errorf("%s: started", name)
		}
	}
}

func TestRequestAndGitFailTheTest(t *testing.T) {
	env := Start(t, Options{})
	if res, body := env.Request(t, "GET", "/githost/q/health/started", "", ""); res.StatusCode != 200 || !strings.Contains(body, "UP") {
		t.Fatalf("started: %d %s", res.StatusCode, body)
	}
	if msg := failsWith(t, func(tb testing.TB) { env.Request(tb, "BAD METHOD", "/", "", "") }); msg == "" {
		t.Fatal("a bad method went out")
	}
	gone := &Env{URL: "http://127.0.0.1:1"}
	if msg := failsWith(t, func(tb testing.TB) { gone.Request(tb, "GET", "/", "", "") }); msg == "" {
		t.Fatal("reached nothing")
	}
	if msg := failsWith(t, func(tb testing.TB) { env.MustGit(tb, t.TempDir(), "", "no-such-command") }); !strings.Contains(msg, "no-such-command") {
		t.Fatalf("git: %q", msg)
	}
}
