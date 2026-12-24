package forge_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

const secret = "s3cr3t-forge-token"

func newGit(t *testing.T) *forge.Git {
	t.Helper()
	g := &forge.Git{Bin: "git", Credentials: filepath.Join(t.TempDir(), "credentials", "git-credentials"), Protocols: "http"}
	if err := g.Prepare(); err != nil {
		t.Fatal(err)
	}
	return g
}

func store(t *testing.T, g *forge.Git, f *testkit.Forge) {
	t.Helper()
	line := strings.Replace(f.URL, "http://", "http://"+f.User+":"+f.Password+"@", 1) + "\n"
	if err := os.WriteFile(g.Credentials, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareMakesAPrivateStore(t *testing.T) {
	g := newGit(t)
	info, err := os.Stat(g.Credentials)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("store: %v %v", info, err)
	}
	dir, _ := os.Stat(filepath.Dir(g.Credentials))
	if dir.Mode().Perm() != 0o700 {
		t.Fatalf("directory mode %v", dir.Mode().Perm())
	}
	// A store widened by hand is narrowed again; its content stays.
	_ = os.WriteFile(g.Credentials, []byte("kept\n"), 0o644)
	_ = os.Chmod(g.Credentials, 0o644)
	if err := g.Prepare(); err != nil {
		t.Fatal(err)
	}
	info, _ = os.Stat(g.Credentials)
	raw, _ := os.ReadFile(g.Credentials)
	if info.Mode().Perm() != 0o600 || string(raw) != "kept\n" {
		t.Fatalf("again: %v %q", info.Mode().Perm(), raw)
	}
}

func TestPrepareFailsWhereNothingCanBeWritten(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	_ = os.WriteFile(file, nil, 0o600)
	for _, path := range []string{filepath.Join(file, "x", "creds"), filepath.Join(file, "creds")} {
		if err := (&forge.Git{Credentials: path}).Prepare(); err == nil {
			t.Fatalf("%s: prepared", path)
		}
	}
	dir := t.TempDir()
	_ = os.Mkdir(filepath.Join(dir, "creds"), 0o700)
	if err := (&forge.Git{Credentials: filepath.Join(dir, "creds")}).Prepare(); err == nil {
		t.Fatal("a directory in the store's place was taken")
	}
}

func TestCheckAdmitsOnlyPlainURLsOnTheAllowedProtocols(t *testing.T) {
	https := &forge.Git{}
	for u, ok := range map[string]bool{
		"https://forge.test/org/a.git":     true,
		"HTTPS://forge.test/org/a.git":     true,
		"http://forge.test/org/a.git":      false,
		"https://user:pw@forge.test/a.git": false,
		"https://forge.test/a.git?x=1":     false,
		"https://forge.test/a.git#f":       false,
		"https:///a.git":                   false,
		"https:opaque":                     false,
		"file:///tmp/a.git":                false,
		"ext::sh -c id":                    false,
		"-uhttps://forge.test/a.git":       false,
		" https://forge.test/a.git":        false,
		"https://forge.test/a\n.git":       false,
		"git@forge.test:org/a.git":         false,
		"https://forge.test/%zz":           false,
		"":                                 false,
	} {
		if got := https.Check(u) == nil; got != ok {
			t.Errorf("Check(%q) admits %v, want %v", u, got, ok)
		}
	}
	if (&forge.Git{Protocols: "http"}).Check("http://forge.test/a.git") != nil {
		t.Error("an allowed http url was refused")
	}
}

func TestEnvClearsEveryOtherHelperAndHoldsNoSecret(t *testing.T) {
	t.Setenv("SSH_ASKPASS", "/bin/askpass")
	t.Setenv("GIT_ASKPASS", "/bin/askpass")
	t.Setenv("LANG", "de_DE.UTF-8")
	g := &forge.Git{Credentials: "/data/credentials/git-credentials"}
	env := strings.Join(g.Env(false), "\n")
	for _, want := range []string{"GIT_CONFIG_COUNT=4", "GIT_CONFIG_KEY_0=credential.helper", "GIT_CONFIG_VALUE_0=\n",
		"GIT_CONFIG_VALUE_1=store --file=/data/credentials/git-credentials", "GIT_CONFIG_KEY_2=http.followRedirects",
		"GIT_CONFIG_VALUE_2=false", "GIT_ALLOW_PROTOCOL=https", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "LC_ALL=C"} {
		if !strings.Contains(env+"\n", want) {
			t.Errorf("env lacks %q", want)
		}
	}
	for _, not := range []string{"SSH_ASKPASS", "GIT_ASKPASS", "LANG="} {
		if strings.Contains(env, not) {
			t.Errorf("env holds %s", not)
		}
	}
	if strings.Contains(strings.Join(g.Env(true), "\n"), "GIT_TERMINAL_PROMPT") {
		t.Error("the interactive env turns prompting off")
	}
}

func TestLsRemoteReadsTheTwinWithTheStoredCredential(t *testing.T) {
	f := testkit.StartForge(t, "bot", secret)
	twin := f.Create(t, "org/a.git")
	g := newGit(t)
	ctx := context.Background()
	if _, err := g.LsRemote(ctx, "", twin); err == nil || forge.Classify(err.Error()) != apigen.RepositoryRowLastBackupOutcomeAuthRequired.String() {
		t.Fatalf("without a credential: %v", err)
	}
	store(t, g, f)
	refs, err := g.LsRemote(ctx, "", twin)
	if err != nil || len(refs) != 0 {
		t.Fatalf("an empty twin: %v %v", refs, err)
	}
	if _, err := g.LsRemote(ctx, "", "http://user:pw@127.0.0.1/a.git"); err != forge.ErrTarget {
		t.Fatalf("a url with credentials: %v", err)
	}
	seen := f.Seen()
	if !strings.HasPrefix(seen[len(seen)-1], "Basic ") {
		t.Fatalf("the forge saw %q", seen)
	}
}

func TestRunNamesAForgeThatDoesNotAnswerInTime(t *testing.T) {
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { time.Sleep(3 * time.Second) }))
	defer hang.Close()
	g := newGit(t)
	g.Timeout = 300 * time.Millisecond
	_, err := g.LsRemote(context.Background(), "", hang.URL+"/a.git")
	if err == nil || !strings.Contains(err.Error(), "did not answer within") || forge.Classify(err.Error()) != apigen.RepositoryRowLastBackupOutcomeUnreachable.String() {
		t.Fatalf("%v", err)
	}
	if _, err := (&forge.Git{Bin: "/no/such/git"}).Run(context.Background(), t.TempDir(), "version"); err == nil {
		t.Fatal("a missing git ran")
	}
}

func TestParseRefs(t *testing.T) {
	got := forge.ParseRefs("abc\trefs/heads/main\n\nbad line\ndef\trefs/tags/v1\n")
	if len(got) != 2 || got["refs/heads/main"] != "abc" || got["refs/tags/v1"] != "def" {
		t.Fatalf("%v", got)
	}
}

func TestClassify(t *testing.T) {
	for text, want := range map[string]string{
		"fatal: could not read Username for 'https://x': terminal prompts disabled":     apigen.RepositoryRowLastBackupOutcomeAuthRequired.String(),
		"fatal: Authentication failed for 'https://x/'":                                 apigen.RepositoryRowLastBackupOutcomeAuthRequired.String(),
		"remote: HTTP Basic: Access denied":                                             apigen.RepositoryRowLastBackupOutcomeAuthRequired.String(),
		"The requested URL returned error: 401":                                         apigen.RepositoryRowLastBackupOutcomeAuthRequired.String(),
		"The requested URL returned error: 403":                                         apigen.RepositoryRowLastBackupOutcomeAuthRequired.String(),
		"The requested URL returned error: 502":                                         apigen.RepositoryRowLastBackupOutcomeFailed.String(),
		"remote: Repository not found.\nfatal: repository 'https://x/a.git/' not found": apigen.RepositoryRowLastBackupOutcomeAuthRequired.String(),
		"fatal: unable to access 'x': Could not resolve host: x":                        apigen.RepositoryRowLastBackupOutcomeUnreachable.String(),
		"Failed to connect to x port 443: Connection refused":                           apigen.RepositoryRowLastBackupOutcomeUnreachable.String(),
		"! [rejected] main -> main (non-fast-forward)":                                  apigen.RepositoryRowLastBackupOutcomeFailed.String(),
		"repository 'x": apigen.RepositoryRowLastBackupOutcomeFailed.String(),
		"":              apigen.RepositoryRowLastBackupOutcomeFailed.String(),
	} {
		if got := forge.Classify(text); got != want {
			t.Errorf("Classify(%q) = %s, want %s", text, got, want)
		}
	}
}

func TestShortDetail(t *testing.T) {
	long := strings.Repeat("a", 990)
	for _, c := range []struct{ in, want string }{
		{"", ""},
		{"   \n  ", ""},
		{"git push failed [1]", "git push failed [1]"},
		{"git push failed [1]\nTo x\nfatal: could not read Username\nfatal: second", "git push failed [1]\nfatal: could not read Username"},
		{"git push failed [1]\nerror: one\nerror: two\nhint: x", "git push failed [1]\nerror: two"},
		{"git push failed [1]\nlast words\n\n", "git push failed [1]\nlast words"},
		{"same\nsame", "same"},
		{long + "bbbbbbbbbbbbbbbbbbbb", long + "bbbbbbbbbb"},
		{long + "\nfatal: twenty-one chars", long[:1000-len("fatal: twenty-one chars")-2] + "…\nfatal: twenty-one chars"},
		{"x\nfatal: " + strings.Repeat("z", 1000), "fatal: " + strings.Repeat("z", 993)},
		{strings.Repeat("ä", 990) + "\nerror: " + strings.Repeat("y", 2), strings.Repeat("ä", 990) + "\nerror: yy"},
		{strings.Repeat("c", 10) + "\nfatal: " + strings.Repeat("y", 992), "\nfatal: " + strings.Repeat("y", 992)},
	} {
		if got := forge.ShortDetail(c.in); got != c.want {
			t.Errorf("ShortDetail(%.40q) = %.60q (%d), want %.60q (%d)", c.in, got, len([]rune(got)), c.want, len([]rune(c.want)))
		}
	}
}

func TestShortDetailSaysWhyTheForgeRefused(t *testing.T) {
	const unblock = "https://github.com/org/a/security/secret-scanning/unblock-secret/abc"
	out := strings.Join([]string{
		"git push failed [1]",
		"remote: error: GH013: Repository rule violations found for refs/heads/main.        ",
		"remote: ",
		"remote: - GITHUB PUSH PROTECTION",
		"remote:   —————————————————————————————————————————",
		"remote:     Resolve the following violations before pushing again",
		"remote:     - Push cannot contain secrets",
		"remote:      (?) Learn how to resolve a blocked push",
		"remote:      https://docs.github.com/code-security/x",
		"remote:       —— GitLab Access Token ————————————————",
		"remote:        locations:",
		"remote:          - commit: 61f9894",
		"remote:            path: a_test.go:38",
		"remote:        " + unblock,
		"remote: \x1b[31mtried with " + "ghp" + "_abc123 at https://bot:" + secret + "@github.com/org/a.git",
		"To https://github.com/org/a.git",
		" ! [remote rejected] main -> main (push declined due to repository rule violations)",
		"error: failed to push some refs to 'https://github.com/org/a.git'",
	}, "\n")
	want := strings.Join([]string{
		"git push failed [1]",
		"error: failed to push some refs to 'https://github.com/org/a.git'",
		"error: GH013: Repository rule violations found for refs/heads/main.",
		"- GITHUB PUSH PROTECTION",
		"- Push cannot contain secrets",
		"GitLab Access Token",
		"- commit: 61f9894",
		"path: a_test.go:38",
		unblock,
		"[31mtried with [redacted] at https[redacted]github.com/org/a.git",
		"! [remote rejected] main -> main (push declined due to repository rule violations)",
	}, "\n")
	if got := forge.ShortDetail(out); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	long := out + strings.Repeat("\nremote: path: b_test.go:1", 100)
	if got := []rune(forge.ShortDetail(long)); len(got) != forge.MaxDetail || got[len(got)-1] != '…' {
		t.Errorf("%d characters, last %q", len(got), got[len(got)-1])
	}
	if got := forge.Said(long, 8000); !strings.HasSuffix(got, "b_test.go:1") {
		t.Errorf("%q", got)
	}
}

func TestFirstErrorLine(t *testing.T) {
	for _, c := range []struct {
		f    forge.Failure
		want string
	}{
		{forge.Failure{Output: "hint\nerror: e\nfatal: f"}, "error: e"},
		{forge.Failure{Output: "\n  some words \n"}, "some words"},
		{forge.Failure{Code: 128}, "exit 128"},
	} {
		if got := forge.FirstErrorLine(&c.f); got != c.want {
			t.Errorf("%q: %q", c.f.Output, got)
		}
	}
	if got := (&forge.Failure{Verb: "push", Code: 1, Output: " out \n"}).Error(); got != "git push failed [1]\nout" {
		t.Errorf("%q", got)
	}
}

func TestTwinCheck(t *testing.T) {
	f := testkit.StartForge(t, "bot", secret)
	twin := f.Create(t, "org/a.git")
	g := newGit(t)
	store(t, g, f)
	ctx := context.Background()
	check := &forge.TwinCheck{Git: g, Enabled: true}
	if err := check.Admit(ctx, "", twin, "a"); err != nil {
		t.Fatalf("an existing twin: %v", err)
	}
	if err := check.Admit(ctx, "", "", "a"); err != nil {
		t.Fatalf("no twin: %v", err)
	}
	err := check.Admit(ctx, "", f.URL+"/org/missing.git", "missing")
	if err == nil || !strings.Contains(err.Error(), "does not answer") || !strings.Contains(err.Error(), "../missing.git") ||
		strings.Contains(err.Error(), secret) {
		t.Fatalf("a missing twin: %v", err)
	}
	if err := check.Admit(ctx, "", "https://user:pw@forge.test/a.git", "a"); err == nil || !strings.Contains(err.Error(), "not one this host pushes to") {
		t.Fatalf("a url with credentials: %v", err)
	}
	if err := (&forge.TwinCheck{Git: g}).Admit(ctx, "", f.URL+"/org/missing.git", "missing"); err != nil {
		t.Fatalf("backups off: %v", err)
	}
	f.Close()
	if err := (&forge.TwinCheck{Git: g, Enabled: true, Timeout: time.Second}).Admit(ctx, "", twin, "a"); err == nil {
		t.Fatal("a forge that is down admitted the twin")
	}
}
