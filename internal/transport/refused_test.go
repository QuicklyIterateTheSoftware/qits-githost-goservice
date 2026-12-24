package transport_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/hooks"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
	"qits.wohlben.eu/qits-githost-goservice/internal/transport"
)

// refusedLines are the log's lines of refused pushes.
func (f *fixture) refusedLines() []string {
	var out []string
	for _, line := range strings.Split(f.logs.String(), "\n") {
		if strings.Contains(line, `msg="push refused"`) {
			out = append(out, line)
		}
	}
	return out
}

func commitIn(t *testing.T, dir, message string) string {
	t.Helper()
	if out, err := gitIn(dir, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-q", "--allow-empty", "-m", message); err != nil {
		t.Fatalf("commit: %v %s", err, out)
	}
	sha, _ := gitIn(dir, "rev-parse", "HEAD")
	return strings.TrimSpace(sha)
}

// hookScript replaces a hook's script; body runs before the real hook, or
// instead of it when it exits.
func (f *fixture) hookScript(t *testing.T, name, body string) {
	t.Helper()
	script := "#!/bin/sh\n" + body + "\nexec \"$" + hooks.EnvBin + "\" hook " + name + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(f.backend.HooksDir, name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestARefusedPushIsLoggedOnceWithItsRule(t *testing.T) {
	const secret = "hunter2-the-push-token"
	narrow := refrules.ScopeOf(&refrules.Credential{Claims: map[string]any{"git_refs": []any{"refs/heads/ticket/a"}}})
	for name, c := range map[string]struct {
		scope     refrules.Scope
		protected string
		message   string
		refspec   []string
		script    string
		want      []string
	}{
		"scope": {scope: narrow, message: "feat(qits-1): two", refspec: []string{"HEAD:refs/heads/ticket/b"},
			want: []string{"level=INFO", "branch=ticket/b", `rule=scope`, "outside the push scope: this credential may push only refs/heads/ticket/a"}},
		"protected ref": {scope: service(), protected: "refs/heads/main", message: "feat(qits-1): two",
			refspec: []string{"-o", refrules.TokenOptionPrefix + "wrong-" + secret, "HEAD:refs/heads/main"},
			want:    []string{"level=INFO", "branch=main", `rule="protected ref"`, "does not match this host's push token"}},
		"commit message": {scope: service(), message: "fixed the hush-hush thing", refspec: []string{"HEAD:refs/heads/ticket/b"},
			want: []string{"level=INFO", "branch=ticket/b", `rule="commit message"`, "commits=1", "commit=%HEAD%"}},
		"no verdict": {scope: service(), message: "feat(qits-1): two", refspec: []string{"HEAD:refs/heads/ticket/b"}, script: "exit 0",
			want: []string{"level=WARN", "branch=ticket/b", `rule="no verdict"`}},
		"hook failed": {scope: service(), message: "feat(qits-1): two", refspec: []string{"HEAD:refs/heads/ticket/b"},
			script: `mkdir "$` + hooks.EnvState + `/rejected.json"`,
			want:   []string{"level=WARN", `rule="hook failed"`, "pre-receive: "}},
	} {
		t.Run(name, func(t *testing.T) {
			f := start(t)
			f.backend.PushToken = secret
			f.push = func() *transport.Push {
				return &transport.Push{Scope: service(), Name: "qits-ci-service"}
			}
			dir := f.work(t)
			if out, err := gitIn(dir, "push", "origin", "main"); err != nil {
				t.Fatalf("%v %s", err, out)
			}
			if got := f.refusedLines(); len(got) != 0 {
				t.Fatalf("a push that landed: %q", got)
			}
			f.push = func() *transport.Push {
				return &transport.Push{Scope: c.scope, ProtectedRef: c.protected, Name: "qits-ci-service"}
			}
			if c.script != "" {
				f.hookScript(t, "pre-receive", c.script)
			}
			head := commitIn(t, dir, c.message)
			if out, err := gitIn(dir, append([]string{"push", "origin"}, c.refspec...)...); err == nil || len(f.moved) != 0 {
				t.Fatalf("the push landed: %v %s", f.moved, out)
			}
			got := f.refusedLines()
			if len(got) != 1 {
				t.Fatalf("%d lines: %s", len(got), f.logs.String())
			}
			for _, want := range append(c.want, "repository=qits-ci-service", "subject=tester") {
				if want = strings.ReplaceAll(want, "%HEAD%", head); !strings.Contains(got[0], want) {
					t.Errorf("no %q in %s", want, got[0])
				}
			}
			for _, never := range []string{secret, "hush-hush"} {
				if strings.Contains(f.logs.String(), never) {
					t.Errorf("%q in the log: %s", never, f.logs.String())
				}
			}
		})
	}
}

// The refusal does not depend on its log line.
func TestAPushStaysRefusedWhenTheRefusalCannotBeWritten(t *testing.T) {
	f := start(t)
	f.push = func() *transport.Push { return &transport.Push{Scope: service()} }
	dir := f.work(t)
	if out, err := gitIn(dir, "push", "origin", "main"); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	f.hookScript(t, "pre-receive", `mkdir "$`+hooks.EnvState+`/refused"`)
	commitIn(t, dir, "no form at all")
	out, err := gitIn(dir, "push", "origin", "HEAD:refs/heads/ticket/b")
	if err == nil || !strings.Contains(out, refrules.MessageRejection) || len(f.moved) != 0 {
		t.Fatalf("%v %v %s", err, f.moved, out)
	}
	// Nor does a state directory that is gone let one through, and that is logged.
	f.hookScript(t, "pre-receive", `rm -r "$`+hooks.EnvState+`"; exit 0`)
	commitIn(t, dir, "feat(qits-1): fine")
	out, err = gitIn(dir, "push", "origin", "HEAD:refs/heads/ticket/c")
	if err == nil || !strings.Contains(out, hooks.NoVerdictRefusal) || len(f.moved) != 0 {
		t.Fatalf("%v %v %s", err, f.moved, out)
	}
	if got := f.refusedLines(); len(got) != 1 || !strings.Contains(got[0], `rule="no verdict"`) {
		t.Fatalf("logged %q", got)
	}
}

func TestARefusalOfManyRefsNamesAFew(t *testing.T) {
	f := start(t)
	f.push = func() *transport.Push { return &transport.Push{Scope: refrules.Nothing()} }
	dir := f.work(t)
	args := []string{"push", "origin"}
	for _, b := range []string{"a", "b", "c", "d", "e", "f", "g"} {
		args = append(args, "HEAD:refs/heads/"+b)
	}
	if out, err := gitIn(dir, args...); err == nil {
		t.Fatalf("landed: %s", out)
	}
	if got := f.refusedLines(); len(got) != 1 || !strings.Contains(got[0], `branch="a, b, c, d, e and 2 more"`) ||
		!strings.Contains(got[0], "repository=r1") {
		t.Fatalf("logged %q", got)
	}
}
