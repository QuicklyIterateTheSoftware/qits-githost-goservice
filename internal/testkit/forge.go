package testkit

import (
	"bytes"
	"io"
	"net/http"
	"net/http/cgi"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

// Forge is an outside forge for the backup tests: git http-backend over
// plain HTTP with Basic credentials, its repositories in Dir.
type Forge struct {
	URL      string
	Dir      string
	User     string
	Password string

	srv       *httptest.Server
	mu        sync.Mutex
	seen      []string
	failFetch bool
}

// StartForge runs a forge that admits user and password.
func StartForge(t testing.TB, user, password string) *Forge {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	f := &Forge{Dir: t.TempDir(), User: user, Password: password}
	backend := &cgi.Handler{Path: git, Args: []string{"http-backend"},
		Env: []string{"GIT_PROJECT_ROOT=" + f.Dir, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_NOSYSTEM=1"}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.seen = append(f.seen, r.Header.Get("Authorization"))
		f.mu.Unlock()
		u, p, ok := r.BasicAuth()
		if !ok || u != f.User || p != f.Password {
			w.Header().Set("WWW-Authenticate", `Basic realm="forge"`)
			http.Error(w, "credentials required", http.StatusUnauthorized)
			return
		}
		r.Header.Del("Authorization")
		if f.fetchFails() && r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			if bytes.Contains(body, []byte("command=fetch")) {
				http.Error(w, "the forge fails this fetch", http.StatusInternalServerError)
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	f.URL = f.srv.URL
	return f
}

// FailFetches makes the forge answer every fetch of objects with a 500,
// while it still lists its refs.
func (f *Forge) FailFetches() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failFetch = true
}

func (f *Forge) fetchFails() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.failFetch
}

// Close stops the forge: it answers nothing any more.
func (f *Forge) Close() { f.srv.Close() }

// Seen are the Authorization headers every request carried.
func (f *Forge) Seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.seen...)
}

// Create makes an empty bare at path (org/name.git) that takes pushes and
// returns its url.
func (f *Forge) Create(t testing.TB, path string) string {
	t.Helper()
	dir := filepath.Join(f.Dir, filepath.FromSlash(path))
	f.git(t, "", "init", "--bare", "--quiet", "--initial-branch=main", dir)
	f.git(t, dir, "config", "http.receivepack", "true")
	return f.URL + "/" + path
}

// Repo opens the forge's bare at path.
func (f *Forge) Repo(t testing.TB, path string) *gitrepo.Repo {
	t.Helper()
	dir, name := filepath.Split(filepath.Join(f.Dir, filepath.FromSlash(path)))
	s, err := gitrepo.NewStore(dir, "git")
	if err != nil {
		t.Fatal(err)
	}
	r := Repo(t, s, strings.TrimSuffix(name, ".git"))
	if r == nil {
		t.Fatalf("the forge holds no %s", path)
	}
	return r
}

// Refuse installs a pre-receive hook that refuses every push to path.
func (f *Forge) Refuse(t testing.TB, path string) {
	t.Helper()
	hook := filepath.Join(f.Dir, filepath.FromSlash(path), "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho 'the forge refuses this push' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func (f *Forge) git(t testing.TB, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
		cmd.Env = append(gitrepo.BaseEnv(), "GIT_DIR="+dir)
	} else {
		cmd.Env = gitrepo.BaseEnv()
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}
