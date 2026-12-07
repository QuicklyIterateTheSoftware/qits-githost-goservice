package wrapper_test

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

const two = `# the project's components
[core]
	bare = false
[submodule "qits-ci-service"]
	path = components/qits-ci/qits-ci-service
	url = ../qits-ci-service.git
	branch = main
	ignore = all
	update = merge

; the frontend
[submodule "qits-ci-frontend"]
	path = components/qits-ci/qits-ci-frontend
	URL = ../qits-ci-frontend.git
	url = ../qits-ci-frontend-2.git
	flag
`

func TestParseReadsEverySubmoduleSection(t *testing.T) {
	got, err := wrapper.Parse(two)
	if err != nil {
		t.Fatal(err)
	}
	want := []wrapper.Entry{
		{Name: "qits-ci-service", Path: "components/qits-ci/qits-ci-service", URL: "../qits-ci-service.git", Branch: "main"},
		{Name: "qits-ci-frontend", Path: "components/qits-ci/qits-ci-frontend", URL: "../qits-ci-frontend-2.git"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%+v", got)
	}
	if got, err := wrapper.Parse(""); err != nil || len(got) != 0 || got == nil {
		t.Fatalf("empty: %v %v", got, err)
	}
	e, ok, err := wrapper.Find(two, "qits-ci-frontend")
	if err != nil || !ok || e.Path != "components/qits-ci/qits-ci-frontend" {
		t.Fatalf("find: %+v %v %v", e, ok, err)
	}
	if _, ok, err := wrapper.Find(two, "nothing"); ok || err != nil {
		t.Fatal("find nothing")
	}
}

func TestMalformedGitmodulesAreRefused(t *testing.T) {
	for name, content := range map[string]string{
		"unclosed header":  "[submodule \"a\"\n\tpath = components/a/a\n",
		"unquoted name":    "[submodule a]\n\tpath = components/a/a\n",
		"empty name":       "[submodule \"\"]\n",
		"quote in name":    "[submodule \"a\"b\"]\n",
		"backslash":        "[submodule \"a\\b\"]\n",
		"key outside":      "path = components/a/a\n[submodule \"a\"]\n",
		"one name twice":   "[submodule \"a\"]\n\tpath = components/a/a\n[submodule \"a\"]\n\tpath = components/b/a\n",
		"only a quote":     "[submodule \"]\n",
		"no name at all":   "[submodule]\n",
		"open quote alone": "[submodule \"a]\n",
	} {
		for op, f := range map[string]func() error{
			"parse":  func() error { _, err := wrapper.Parse(content); return err },
			"add":    func() error { _, err := wrapper.Add(content, "b", "components/b"); return err },
			"remove": func() error { _, err := wrapper.Remove(content, "a"); return err },
			"rename": func() error { _, err := wrapper.Rename(content, "a", "b", "components/a"); return err },
			"find":   func() error { _, _, err := wrapper.Find(content, "a"); return err },
		} {
			if err := f(); !errors.Is(err, wrapper.ErrMalformed) {
				t.Errorf("%s, %s: %v", name, op, err)
			}
		}
	}
}

func TestAddAppendsTheOneEntryShape(t *testing.T) {
	got, err := wrapper.Add(two, "qits-ci-daemon", "components/qits-ci")
	if err != nil {
		t.Fatal(err)
	}
	want := two + "[submodule \"qits-ci-daemon\"]\n\tpath = components/qits-ci/qits-ci-daemon\n\turl = ../qits-ci-daemon.git\n" +
		"\tbranch = main\n\tignore = all\n\tupdate = merge\n"
	if got != want {
		t.Fatalf("%q", got)
	}
	// The same entry again changes nothing.
	if again, err := wrapper.Add(got, "qits-ci-daemon", "components/qits-ci"); err != nil || again != got {
		t.Fatalf("again: %v", err)
	}
	// A file without a final newline gets one before the entry; none at all
	// is the entry alone.
	if got, _ := wrapper.Add("[core]", "a", "components/a"); !strings.HasPrefix(got, "[core]\n[submodule \"a\"]\n") {
		t.Fatalf("%q", got)
	}
	if got, _ := wrapper.Add("", "a", "components/a"); !strings.HasPrefix(got, "[submodule \"a\"]\n") {
		t.Fatalf("%q", got)
	}
}

func TestAddRefusesATakenNameOrPath(t *testing.T) {
	if _, err := wrapper.Add(two, "qits-ci-service", "components/other"); !errors.Is(err, wrapper.ErrNameTaken) {
		t.Fatalf("name: %v", err)
	}
	// The name is the same, the url is not what this host writes.
	odd := "[submodule \"a\"]\n\tpath = components/a/a\n\turl = https://elsewhere/a.git\n"
	if _, err := wrapper.Add(odd, "a", "components/a"); !errors.Is(err, wrapper.ErrNameTaken) {
		t.Fatalf("url: %v", err)
	}
	clash := "[submodule \"other\"]\n\tpath = components/a/a\n"
	if _, err := wrapper.Add(clash, "a", "components/a"); !errors.Is(err, wrapper.ErrPathTaken) {
		t.Fatalf("path: %v", err)
	}
}

func TestRemoveCutsOneSectionAndKeepsTheRest(t *testing.T) {
	got, err := wrapper.Remove(two, "qits-ci-service")
	if err != nil {
		t.Fatal(err)
	}
	want := "# the project's components\n[core]\n\tbare = false\n\n; the frontend\n[submodule \"qits-ci-frontend\"]\n" +
		"\tpath = components/qits-ci/qits-ci-frontend\n\tURL = ../qits-ci-frontend.git\n\turl = ../qits-ci-frontend-2.git\n\tflag\n"
	if got != want {
		t.Fatalf("%q", got)
	}
	last, _ := wrapper.Remove(two, "qits-ci-frontend")
	if !strings.HasSuffix(last, "update = merge\n\n; the frontend\n") {
		t.Fatalf("last: %q", last)
	}
	if same, err := wrapper.Remove(two, "nothing"); err != nil || same != two {
		t.Fatal("nothing to remove")
	}
	only := "[submodule \"a\"]\n\tpath = components/a/a\n"
	if got, _ := wrapper.Remove(only, "a"); got != "" {
		t.Fatalf("only: %q", got)
	}
}

func TestRenameReplacesTheSectionInPlace(t *testing.T) {
	got, err := wrapper.Rename(two, "qits-ci-service", "qits-ci-goservice", "components/qits-ci")
	if err != nil {
		t.Fatal(err)
	}
	entries, _ := wrapper.Parse(got)
	if len(entries) != 2 || entries[0].Name != "qits-ci-goservice" || entries[0].Path != "components/qits-ci/qits-ci-goservice" ||
		entries[0].URL != "../qits-ci-goservice.git" || entries[1].Name != "qits-ci-frontend" {
		t.Fatalf("%+v", entries)
	}
	if !strings.HasPrefix(got, "# the project's components\n[core]\n\tbare = false\n[submodule \"qits-ci-goservice\"]") ||
		!strings.Contains(got, "update = merge\n\n; the frontend\n") {
		t.Fatalf("%q", got)
	}
	if _, err := wrapper.Rename(two, "qits-ci-service", "qits-ci-frontend", "components/qits-ci"); !errors.Is(err, wrapper.ErrNameTaken) {
		t.Fatalf("name: %v", err)
	}
	clash := "[submodule \"a\"]\n\tpath = components/a/a\n[submodule \"b\"]\n\tpath = components/a/c\n"
	if _, err := wrapper.Rename(clash, "a", "c", "components/a"); !errors.Is(err, wrapper.ErrPathTaken) {
		t.Fatalf("path: %v", err)
	}
	top, _ := wrapper.Rename("[submodule \"a\"]\n\tpath = a\n", "a", "b", "")
	if e, _ := wrapper.Parse(top); e[0].Path != "b" {
		t.Fatalf("top level: %q", top)
	}
	if same, err := wrapper.Rename(two, "nothing", "x", "components/x"); err != nil || same != two {
		t.Fatal("nothing to rename")
	}
}

func TestPaths(t *testing.T) {
	if p, ok := wrapper.ParsePath(" components/qits-ci/qits-ci-service "); !ok || p != (wrapper.Path{Path: "components/qits-ci/qits-ci-service", Component: "qits-ci", Name: "qits-ci-service"}) {
		t.Fatalf("%+v", p)
	}
	for _, bad := range []string{"", "services/x/y", "components/x", "components/a/b/c", "components/x/", "components//x", "x"} {
		if _, ok := wrapper.ParsePath(bad); ok {
			t.Errorf("path %q", bad)
		}
	}
	for s, want := range map[string]bool{"qits-ci": true, "a": true, "--upload-pack": false, "-x": false, "..": false, ".": false,
		"a b": false, "a/b": false, "": false, strings.Repeat("a", 65): false} {
		if wrapper.Segment(s) != want {
			t.Errorf("segment %q", s)
		}
	}
	for p, want := range map[string]bool{"components/a/b": true, "a": true, "": false, "/a": false, "a//b": false, "a/../b": false,
		"a/./b": false, "a\nb": false, "a\x7fb": false} {
		if wrapper.SafePath(p) != want {
			t.Errorf("safe path %q", p)
		}
	}
	for b, want := range map[string]bool{"main": true, "feature/x": true, "": false, " ": false, "-x": false, "/x": false, "x/": false,
		"x.": false, "a..b": false, "a//b": false, "a@{1}": false, "@": false, "a b": false, "a~1": false, "a:b": false,
		".x": false, "a/.x": false, "x.lock": false, "a\x7f": false} {
		if wrapper.BranchName(b) != want {
			t.Errorf("branch %q", b)
		}
	}
	if wrapper.Dir("components/a/b") != "components/a" || wrapper.Dir("b") != "" || wrapper.Base("components/a/b") != "b" ||
		wrapper.Base("b") != "b" || wrapper.Join("", "b") != "b" || wrapper.Join("a", "b") != "a/b" ||
		wrapper.ComponentDir("qits-ci") != "components/qits-ci" {
		t.Fatal("dir, base, join")
	}
}

func TestURLs(t *testing.T) {
	for _, c := range [][3]string{
		{"https://forge.test/org/qits-qits.git", "../qits-ci.git", "https://forge.test/org/qits-ci.git"},
		{"https://forge.test/org/qits-qits.git/", "../qits-ci.git", "https://forge.test/org/qits-ci.git"},
		{"https://forge.test/org/qits-qits.git", "./sub.git", "https://forge.test/org/qits-qits.git/sub.git"},
		{"https://forge.test", "../x.git", "https://forge.test/x.git"},
		{"https://forge.test/a", "../../../x.git", "https://forge.test/x.git"},
		{"git@forge.test:org/qits-qits.git", "../x.git", "git@forge.test:org/x.git"},
		{"/srv/git/qits-qits.git", "../x.git", "/srv/git/x.git"},
		{"/srv/git/qits-qits.git", "https://other/x.git", "https://other/x.git"},
	} {
		if got := wrapper.ResolveURL(c[0], c[1]); got != c[2] {
			t.Errorf("%s + %s = %s, want %s", c[0], c[1], got, c[2])
		}
	}
	for u, want := range map[string]bool{"https://githost.test/git/qits/x": true, "https://h/git": true, "https://h/gitx": false,
		"https://h": false, "git@h:git/x": false, "https://h/org/x.git": false} {
		if wrapper.HostURL(u) != want {
			t.Errorf("host url %q", u)
		}
	}
	for u, want := range map[string]bool{"https://h/x.git": true, "": false, "-u": false, "EXT::sh -c x": false, "https://h/\n": true, "https://h/\nx": false} {
		if wrapper.SafeURL(u) != want {
			t.Errorf("safe url %q", u)
		}
	}
	for _, c := range []struct {
		wrapper, entry, target string
		warned                 bool
	}{
		{"https://forge.test/org/qits-qits.git", "../x.git", "https://forge.test/org/x.git", false},
		{"", "../x.git", "", false},
		{"https://forge.test/org/qits-qits.git", "", "", false},
		{"", "https://forge.test/org/x.git", "https://forge.test/org/x.git", false},
		{"https://githost.test/git/qits/qits-qits", "../x.git", "", true},
		{"", "-x", "", true},
	} {
		target, warning := wrapper.BackupTarget(c.wrapper, c.entry)
		if target != c.target || (warning != "") != c.warned {
			t.Errorf("%+v: %q %q", c, target, warning)
		}
	}
}

func TestTemplateIsQitsProjectsRepositoryTemplate(t *testing.T) {
	files := wrapper.Template()
	if len(files) != 3 || !strings.HasPrefix(string(files["README.md"]), "# This repository\n") ||
		!strings.Contains(string(files[".gitignore"]), "node_modules/") ||
		!strings.Contains(string(files[".config/qits/repository.yml"]), "main-branch: main") {
		t.Fatalf("%v", files)
	}
}
