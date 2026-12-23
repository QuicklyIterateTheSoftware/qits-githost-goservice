package wrapper_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

// A new project's wrapper states how it is released (qits-5048), and its
// check passes from the first commit on: with no submodule, and with pinned
// ones. A submodule without a pin, or with a url of its own, is red.
func TestANewWrapperIsReleasable(t *testing.T) {
	files := wrapper.Template(wrapper.ProjectTemplate).Files
	var release map[string]any
	if err := yaml.Unmarshal(files[".config/qits/release.yml"], &release); err != nil || files[".config/qits/release.yml"] == nil || len(release) != 0 {
		t.Fatalf("release.yml names nothing: %v %v", release, err)
	}
	var steps struct {
		Build []struct{ Name, Script string }
	}
	if err := yaml.Unmarshal(files[".config/qits/release-steps.yml"], &steps); err != nil || len(steps.Build) != 1 {
		t.Fatalf("%+v %v", steps, err)
	}

	const pin = "160000,1111111111111111111111111111111111111111,"
	entry := func(name, path, url string) string {
		return "[submodule \"" + name + "\"]\n\tpath = " + path + "\n\turl = " + url + "\n"
	}
	for _, tc := range []struct {
		name       string
		gitmodules string // "" is no file
		pins       []string
		ok         bool
		says       string
	}{
		{"no .gitmodules", "", nil, true, "no submodules yet"},
		{"an empty .gitmodules", "\n", nil, true, "every declared submodule"},
		{"one pinned", entry("a", "components/a/a", "../a.git"), []string{"components/a/a"}, true, "every declared submodule"},
		{"two pinned, names and paths with a space", entry("a b", "components/a b", "../a.git") + entry("c", "c", "../c.git"),
			[]string{"components/a b", "c"}, true, "every declared submodule"},
		{"one without a pin", entry("a", "components/a/a", "../a.git"), nil, false, "submodule.a: no commit is pinned at its path: components/a/a"},
		{"the first of two without a pin", entry("a", "a", "../a.git") + entry("b", "b", "../b.git"), []string{"b"}, false, "submodule.a: no commit is pinned"},
		{"a file where the pin belongs", entry("a", "README.md", "../a.git"), nil, false, "submodule.a: no commit is pinned"},
		{"an absolute url", entry("a", "a", "https://forge.test/org/a.git"), []string{"a"}, false, "submodule.a: its url is not relative"},
		{"no path", "[submodule \"a\"]\n\turl = ../a.git\n", nil, false, "submodule.a: no commit is pinned"},
		{"no url", "[submodule \"a\"]\n\tpath = a\n", []string{"a"}, false, "submodule.a: its url is not relative"},
		{"a file git cannot read", "[submodule \"a\"\n", nil, false, "bad config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			run := func(name string, args ...string) (string, error) {
				cmd := exec.Command(name, args...)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
					"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
				out, err := cmd.CombinedOutput()
				return string(out), err
			}
			git := func(args ...string) {
				t.Helper()
				if out, err := run("git", args...); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			write := func(name, content string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			git("init", "-q")
			write("README.md", "# A project\n")
			git("add", "README.md")
			if tc.gitmodules != "" {
				write(".gitmodules", tc.gitmodules)
				git("update-index", "--add", "--cacheinfo", "100644,"+blob(t, run, ".gitmodules")+",.gitmodules")
			}
			for _, path := range tc.pins {
				git("update-index", "--add", "--cacheinfo", pin+path)
			}
			git("commit", "-q", "-m", "x")
			out, err := run("sh", "-c", steps.Build[0].Script)
			if (err == nil) != tc.ok || !strings.Contains(out, tc.says) {
				t.Fatalf("%v, want ok %v saying %q:\n%s", err, tc.ok, tc.says, out)
			}
		})
	}
}

// blob stores a file as it is: git add would read a broken .gitmodules.
func blob(t *testing.T, run func(string, ...string) (string, error), path string) string {
	t.Helper()
	out, err := run("git", "hash-object", "-w", path)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return strings.TrimSpace(out)
}
