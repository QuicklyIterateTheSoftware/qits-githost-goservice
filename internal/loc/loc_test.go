package loc

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestLanguageOf(t *testing.T) {
	cases := map[string]string{
		"src/main/java/App.java":    "Java",
		"web/thing.tsx":             "TypeScript",
		"deploy/values.yml":         "YAML",
		"README.md":                 "Markdown",
		"App.JAVA":                  "Java", // the extension is case-insensitive
		"db/V1__init.SQL":           "SQL",
		"docker/Dockerfile":         "Dockerfile",
		"docker/Dockerfile.builder": "Dockerfile", // a variant suffix is not an extension
		"Containerfile":             "Dockerfile",
		"Makefile":                  "Makefile",
		"package.json":              "JSON",
		"notes.txt":                 "",
		"src/app/main.lock":         "",
		".gitignore":                "",
		"LICENSE":                   "",
		"trailing.":                 "",
		"package-lock.json":         "", // lockfiles are not named
		"web/pnpm-lock.yaml":        "",
		"npm-shrinkwrap.json":       "",
		"yarn.lock":                 "",
	}
	for path, want := range cases {
		got, ok := LanguageOf(path)
		if got != want || ok != (want != "") {
			t.Errorf("LanguageOf(%q) = %q, %v; want %q", path, got, ok, want)
		}
	}
}

func TestEveryLanguageHasACategory(t *testing.T) {
	for _, m := range []map[string]string{byBasename, byExtension} {
		for _, language := range m {
			CategoryOf(language) // panics for a missing one
		}
	}
	if CategoryOf("JSON") != Data || CategoryOf("Markdown") != Docs || CategoryOf("Java") != Code {
		t.Fatal("wrong categories")
	}
}

func TestIsTest(t *testing.T) {
	tests := []string{
		"src/test/java/AppHelper.java", // a test segment claims everything below it
		"e2e/tests/flow.ts",
		"web/__tests__/util.js",
		"spec/fixtures/data.json",
		"src/app/code/code-page.spec.ts", // a spec or test suffix, wherever it sits
		"src/app/util.test.tsx",
		"scripts/check.test.js",
		"src/other/AppTest.java", // a JVM test class
		"src/other/AppTests.java",
		"src/other/AppIT.java",
		"src/other/AppTest.kt",
		"src/testing/browser/freezes/src/app/layout/page-layout/page-layout.browser.spec.ts/inputs-dark.html",
		"src/app/layout/page-layout/__screenshots__/page-layout.browser.spec.ts/inputs-dark-chromium-linux.png",
		"golden-masters/index.json",
		"pacts/a_b.json",
		"internal/loc/loc_test.go", // a Go test file
		"main_test.go",
		"internal/refrules/testdata/commit-message-vectors.tsv", // Go test fixtures
		"testdata/repo/main.go",
	}
	mains := []string{
		"src/main/java/edit.java", // the JVM suffix is case-sensitive
		"src/main/java/Commit.java",
		"src/main/java/Contest.java",
		"src/app/spec-viewer/page.ts", // a plain testing segment stays main
		"projects/qits-integrations-angular/testing/browser/src/freeze-shot.ts",
		"runner-toolkit/src/main/java/eu/wohlben/qits/runner/toolkit/testing/FakeDocker.java",
		"src/main/java/App.java",
		"web/thing.ts",
		"README.md",
		"src/test", // the segment rule reads directories only
		"internal/loc/language.go",
		"internal/loc/test.go", // only the _test.go suffix is a Go test
		"cmd/testdata.go",      // testdata counts as a directory only
	}
	for _, p := range tests {
		if !IsTest(p) {
			t.Errorf("IsTest(%q) = false", p)
		}
	}
	for _, p := range mains {
		if IsTest(p) {
			t.Errorf("IsTest(%q) = true", p)
		}
	}
}

func TestIsBinaryAndLines(t *testing.T) {
	binary := map[string]bool{
		"plain\n":           false,
		"crlf\r\nlines\r\n": false,
		"nul\x00inside":     true,
		"lone\rcr":          true,
		"ends with cr\r":    true,
		"":                  false,
	}
	for in, want := range binary {
		if got := IsBinary([]byte(in), true); got != want {
			t.Errorf("IsBinary(%q) = %v", in, got)
		}
	}
	// Past the 8 KiB window nothing is looked at.
	big := append([]byte(strings.Repeat("x", binaryWindow)), 0)
	if IsBinary(big, true) {
		t.Error("a NUL past the window counted")
	}
	lines := map[string]int64{"": 0, "a": 1, "a\n": 1, "a\nb": 2, "a\nb\n": 2, "\n\n": 2}
	for in, want := range lines {
		if got := Lines([]byte(in)); got != want {
			t.Errorf("Lines(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestScanSkipsLockfilesAndWhatGitattributesMarks(t *testing.T) {
	got := scan(t, map[string]string{
		".gitattributes":            "src/app/api/** linguist-generated=true\n",
		"src/app/api/client.gen.ts": "a\nb\nc\n",
		"src/app/store.ts":          "a\nb\n",
		"package-lock.json":         "{\n}\n",
		"lib/.gitattributes":        "vendor.js linguist-vendored\n",
		"lib/vendor.js":             "a\n",
		"lib/own.js":                "a\n",
	})
	want := []LanguageLoc{{Language: "TypeScript", Category: Code, MainLines: 2, TestLines: 0}, {Language: "JavaScript", Category: Code, MainLines: 1, TestLines: 0}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestScanCountsAnUnsetOrFalseMark(t *testing.T) {
	got := scan(t, map[string]string{
		".gitattributes": "*.ts linguist-generated\nkeep.ts -linguist-generated\nalso.ts linguist-generated=false\n",
		"gone.ts":        "a\n",
		"keep.ts":        "a\nb\n",
		"also.ts":        "a\n",
	})
	want := []LanguageLoc{{Language: "TypeScript", Category: Code, MainLines: 3, TestLines: 0}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestScanPutsGoldenMastersAndPactsInTheTestColumn(t *testing.T) {
	got := scan(t, map[string]string{
		"golden-masters/index.json": "{\n}\n",
		"pacts/a_b.json":            "{\n}\n",
		"docs/openapi.yml":          "a: 1\n",
		"README.md":                 "# x\n",
	})
	want := []LanguageLoc{{Language: "JSON", Category: Data, MainLines: 0, TestLines: 4}, {Language: "Markdown", Category: Docs, MainLines: 1, TestLines: 0}, {Language: "YAML", Category: Data, MainLines: 1, TestLines: 0}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestScanSkipsBinaryOversizedAndSymlinks(t *testing.T) {
	files := map[string]string{
		"README.md": "# x\n",
		"art.css":   "\x00\x01\x02\xff\x00",
		"big.sql":   strings.Repeat(strings.Repeat("x", 80)+"\n", MaxCountedBlobBytes/81+42),
	}
	got := scan(t, files, func(dir string) {
		if err := os.Symlink("README.md", filepath.Join(dir, "link.md")); err != nil {
			t.Fatal(err)
		}
	})
	want := []LanguageLoc{{Language: "Markdown", Category: Docs, MainLines: 1, TestLines: 0}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

// scan commits files to a fresh bare repository and scans the commit.
func scan(t *testing.T, files map[string]string, extra ...func(dir string)) []LanguageLoc {
	t.Helper()
	ctx := context.Background()
	repos, err := gitrepo.NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := repos.Create(ctx, "scan", "main")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for path, content := range files {
		full := filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range extra {
		f(dir)
	}
	git := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "core.autocrlf=false"}, args...)...)
		cmd.Dir = dir
		cmd.Env = gitrepo.BaseEnv()
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main")
	git("add", ".")
	git("commit", "-q", "-m", "x")
	git("push", "-q", repo.Dir, "main")
	got, err := Scan(ctx, repo, git("rev-parse", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// Scan counts files only, never a gitlink, and orders the languages by their
// lines, most first.
func TestScanSkipsGitlinksAndOrdersByLines(t *testing.T) {
	ctx := context.Background()
	repos, err := gitrepo.NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := repos.Create(ctx, "scan", "main")
	if err != nil {
		t.Fatal(err)
	}
	commit := testkit.Commit(t, repo, "", testkit.Text(map[string]string{
		"a.go":   "1\n",
		"b.sql":  "1\n2\n3\n",
		"c.md":   "1\n2\n3\n4\n5\n",
		"d.java": "1\n2\n3\n4\n",
		"e.ts":   "1\n2\n",
	}), map[string]string{"sub.go": strings.Repeat("ab", 20)}, "feat(qits-1): x")
	got, err := Scan(ctx, repo, commit)
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	var total int64
	for _, l := range got {
		order = append(order, l.Language)
		total += l.MainLines + l.TestLines
	}
	want := []string{"Markdown", "Java", "SQL", "TypeScript", "Go"}
	if !reflect.DeepEqual(order, want) || total != 15 {
		t.Fatalf("got %v (%d lines), want %v", order, total, want)
	}
}
