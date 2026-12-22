package refs_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/api/refs"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const api = "/githost/api/repositories/"

type fixture struct {
	*testkit.Env
	t      *testing.T
	system string // a platform service's bearer
}

func start(t *testing.T) *fixture {
	t.Helper()
	env := testkit.Start(t, testkit.Options{Routes: []server.Routes{refs.Register}})
	return &fixture{Env: env, t: t, system: env.Idp.Mint(t, []string{"qits:system"}, nil)}
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "r-" + hex.EncodeToString(b)
}

// create makes an empty bare repository whose default branch is main.
func (f *fixture) create() string {
	f.t.Helper()
	id := newID()
	if _, err := f.Deps.Repos.Create(context.Background(), id, "main"); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// work is a working copy whose history is pushed straight onto a bare
// repository's disk, past the hooks.
type work struct {
	f   *fixture
	dir string
}

func (f *fixture) work() *work {
	f.t.Helper()
	w := &work{f: f, dir: f.t.TempDir()}
	w.git("init", "-q", "-b", "main", ".")
	return w
}

func (w *work) git(args ...string) string {
	w.f.t.Helper()
	full := append([]string{"-c", "user.name=qits", "-c", "user.email=qits@local", "-c", "commit.gpgSign=false",
		"-c", "tag.gpgSign=false", "-c", "core.autocrlf=false"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = w.dir
	cmd.Env = append(gitrepo.BaseEnv(), "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		w.f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func (w *work) write(path, content string) {
	w.f.t.Helper()
	full := filepath.Join(w.dir, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		w.f.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		w.f.t.Fatal(err)
	}
}

// commit stages everything and commits it.
func (w *work) commit(message string) {
	w.f.t.Helper()
	w.git("add", "-A")
	w.commitIndex(message)
}

// commitIndex commits what is staged.
func (w *work) commitIndex(message string) {
	w.f.t.Helper()
	w.git("commit", "-q", "--allow-empty", "-m", message)
}

// pin stages a gitlink at path.
func (w *work) pin(path, sha string) {
	w.f.t.Helper()
	w.git("update-index", "--add", "--cacheinfo", "160000,"+sha+","+path)
}

func (w *work) head() string { return strings.TrimSpace(w.git("rev-parse", "HEAD")) }

// push pushes branches (and tags with "--tags") onto repository id.
func (w *work) push(id string, refs ...string) {
	w.f.t.Helper()
	w.git(append([]string{"push", "-q", "-f", w.f.Deps.Repos.Path(id)}, refs...)...)
}

// git runs git in the bare repository itself.
func (f *fixture) git(id string, args ...string) string {
	f.t.Helper()
	out, err := testkit.Repo(f.t, f.Deps.Repos, id).Run(context.Background(), nil, args...)
	if err != nil {
		f.t.Fatalf("git %v: %v", args, err)
	}
	return string(out)
}

// ref is where a ref of repository id points, or "" when it does not exist.
func (f *fixture) ref(id, ref string) string {
	f.t.Helper()
	out := f.git(id, "for-each-ref", "--format=%(objectname) %(refname)", ref)
	for _, line := range strings.Split(out, "\n") {
		sha, name, _ := strings.Cut(line, " ")
		if name == ref {
			return sha
		}
	}
	return ""
}

// call sends a request as a platform service and decodes a JSON answer.
func (f *fixture) call(method, path string, body any) (int, map[string]any) {
	f.t.Helper()
	return f.callAs(f.system, method, path, body)
}

func (f *fixture) callAs(bearer, method, path string, body any) (int, map[string]any) {
	f.t.Helper()
	raw := ""
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			f.t.Fatal(err)
		}
		raw = string(b)
	}
	res, text := f.Request(f.t, method, path, bearer, raw)
	var out map[string]any
	if strings.HasPrefix(res.Header.Get("Content-Type"), "application/json") {
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			f.t.Fatalf("%s %s: %v: %s", method, path, err, text)
		}
	}
	return res.StatusCode, out
}

// expect fails the test unless the call answered status.
func (f *fixture) expect(status int, method, path string, body any) map[string]any {
	f.t.Helper()
	got, out := f.call(method, path, body)
	if got != status {
		f.t.Fatalf("%s %s: status %d, want %d: %v", method, path, got, status, out)
	}
	return out
}

// strs reads a JSON list of strings.
func strs(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, e := range list {
		s, _ := e.(string)
		out = append(out, s)
	}
	return out
}

// field reads one field of every object in a JSON list.
func field(v any, name string) []any {
	list, _ := v.([]any)
	out := make([]any, 0, len(list))
	for _, e := range list {
		m, _ := e.(map[string]any)
		out = append(out, m[name])
	}
	return out
}

func fieldStrs(v any, name string) []string { return strs(field(v, name)) }

func equal(t *testing.T, what string, got, want any) {
	t.Helper()
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	if string(g) != string(w) {
		t.Fatalf("%s: got %s, want %s", what, g, w)
	}
}

// blob is a file's content at rev of repository id.
func (f *fixture) blob(id, rev, path string) string {
	f.t.Helper()
	return f.git(id, "cat-file", "blob", rev+":"+path)
}

// message is a commit's raw message.
func (f *fixture) message(id, sha string) string {
	f.t.Helper()
	_, msg, _ := strings.Cut(f.git(id, "cat-file", "commit", sha), "\n\n")
	return msg
}

// treeEntry is "<mode> <type> <sha>\t<path>" for path at rev.
func (f *fixture) treeEntry(id, rev, path string) string {
	f.t.Helper()
	return strings.TrimSpace(f.git(id, "ls-tree", rev, "--", path))
}

func (f *fixture) parents(id, sha string) []string {
	f.t.Helper()
	fields := strings.Fields(f.git(id, "rev-list", "--parents", "-n", "1", sha))
	return fields[1:]
}

// paths lists every file at rev.
func (f *fixture) paths(id, rev string) []string {
	f.t.Helper()
	return strings.Fields(f.git(id, "ls-tree", "-r", "--name-only", rev))
}

func has(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
