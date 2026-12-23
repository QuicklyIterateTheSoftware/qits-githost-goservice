package browse

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

func TestChangeTypes(t *testing.T) {
	for code, want := range map[byte]string{'A': "ADDED", 'D': "DELETED", 'R': "RENAMED", 'C': "COPIED", 'T': "TYPE_CHANGED", 'M': "MODIFIED", 'X': "MODIFIED"} {
		if got := changeType(code); got.String() != want {
			t.Errorf("%c: %s, want %s", code, got, want)
		}
	}
	for patch, want := range map[string]string{
		"":                             "MODIFIED",
		"new file mode 100644\n":       "ADDED",
		"deleted file mode 100644\n":   "DELETED",
		"rename from a\nrename to b\n": "RENAMED",
		"copy from a\ncopy to b\n":     "COPIED",
		"@@ -1 +1 @@\n-a\n+b\n":        "MODIFIED",
	} {
		if got := patchChangeType(patch); got.String() != want {
			t.Errorf("patch %q: %s, want %s", patch, got, want)
		}
	}
	for summary, want := range map[string]string{
		" create mode 100644 a\n":    "ADDED",
		" delete mode 100644 a\n":    "DELETED",
		" rename a => b (100%)\n":    "RENAMED",
		" copy a => b (90%)\n":       "COPIED",
		" mode change 100644 => 1\n": "MODIFIED",
	} {
		if got := summaryChangeType(summary); got.String() != want {
			t.Errorf("summary %q: %s, want %s", summary, got, want)
		}
	}
}

func TestQualifiedIDs(t *testing.T) {
	for subject, want := range map[string][]string{
		"feat(qits-1): x":                   {"qits-1"},
		"feat(qits-01, qits-1,a-2)!: x":     {"qits-1", "a-2"},
		"tidy up":                           nil,
		"feat(qits-1,): x":                  nil,
		"feat(qits): x":                     nil,
		"feat(qits-1234567890123456789): x": nil,
	} {
		if got := qualifiedIDs(subject); !reflect.DeepEqual(got, want) {
			t.Errorf("%q: %v, want %v", subject, got, want)
		}
	}
}

func TestSubmoduleNames(t *testing.T) {
	for s, want := range map[gitmodulesSection]string{
		{path: "a/b", url: "../x.git"}:      "x",
		{path: "a/b", url: "https://h/p/y"}: "y",
		{path: "a/b", url: "../.git"}:       "b",
		{path: "a/b", url: ""}:              "b",
		{path: "lone", url: " "}:            "lone",
		{path: "a/", url: ""}:               "",
	} {
		if got := submoduleName(s); got != want {
			t.Errorf("%v: %q, want %q", s, got, want)
		}
	}
	if short("abc") != "abc" || short(strings.Repeat("a", 40)) != strings.Repeat("a", 10) {
		t.Error("short")
	}
	if join("", "b") != "b" || join("a", "b") != "a. b" {
		t.Error("join")
	}
}

func TestParsersSkipWhatTheyCannotRead(t *testing.T) {
	raw := "garbage\x00:100644 100644\x00a\x00:000000 100644 " + strings.Repeat("0", 40) + " " + strings.Repeat("1", 40) +
		" A\x00new\x00:100644 100644 " + strings.Repeat("1", 40) + " " + strings.Repeat("1", 40) + " R100\x00only-one"
	got := parseRaw(raw)
	if len(got) != 1 || got[0].Path != "new" || got[0].OldMode != nil || got[0].OldSha != nil || *got[0].NewMode != "100644" {
		t.Fatalf("raw: %+v", got)
	}
	logs := parseLog("\x1e\n\x1eonly\x1ftwo fields\n\x1eh\x1fs\x1f\x1fa\x1fe\x1fd\x1fm\n\nf\n")
	if len(logs) != 1 || logs[0].Hash != "h" || len(logs[0].Parents) != 0 || !reflect.DeepEqual(logs[0].Files, []string{"f"}) {
		t.Fatalf("log: %+v", logs)
	}
}

// gitmodules writes a .gitmodules of content as a root commit.
func gitmodules(t *testing.T, repo *gitrepo.Repo, content string) string {
	t.Helper()
	ctx := context.Background()
	env := []string{"GIT_INDEX_FILE=" + t.TempDir() + "/index", "GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@x"}
	run := func(stdin string, args ...string) string {
		out, err := repo.RunEnv(ctx, env, strings.NewReader(stdin), args...)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	blob := run(content, "hash-object", "-w", "--stdin")
	run("", "update-index", "--add", "--cacheinfo", "100644,"+blob+",.gitmodules")
	return run("", "commit-tree", run("", "write-tree"), "-m", "x")
}

func TestGitmodulesAt(t *testing.T) {
	ctx := context.Background()
	s, err := gitrepo.NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := s.Create(ctx, "r", "main")
	if err != nil {
		t.Fatal(err)
	}
	c := gitmodules(t, repo, "[submodule \"a\"]\n\tpath = p\n\turl = ../a.git\n[submodule \"b\"]\n\tpath = p\n\turl = ../b.git\n"+
		"[submodule \"c\"]\n\turl = ../c.git\n[submodule \"d.e\"]\n\tpath = q\n")
	got, err := gitmodulesAt(ctx, repo, c)
	want := map[string]gitmodulesSection{"p": {path: "p", url: "../a.git"}, "q": {path: "q"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("declared: %v %v", got, err)
	}
	for name, content := range map[string]string{
		"not a config": "[[[ nonsense",
		"no submodule": "[core]\n\tbare = true\n",
		"too large":    "#" + strings.Repeat("x", maxGitmodulesBytes) + "\n",
	} {
		got, err := gitmodulesAt(ctx, repo, gitmodules(t, repo, content))
		if err != nil || len(got) != 0 {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
	broken := &gitrepo.Repo{ID: "r", Dir: repo.Dir}
	if _, err := gitmodulesAt(ctx, broken, c); err == nil {
		t.Error("a git that cannot run")
	}
}
