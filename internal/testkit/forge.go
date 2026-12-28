package testkit

import (
	"bytes"
	"context"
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

	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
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

// ForgeAddress is the forge the tests' platform is configured for. BackUpTo
// leads it to a Forge.
const ForgeAddress = "https://forge.example.test"

// EgressFile is a wrapper's .config/qits/egress.yml whose route leads this
// service to the organisation org of ForgeAddress, which BackUpTo serves.
func EgressFile(org string) string {
	return "version: 1\nroutes:\n  - name: backup-git\n    target: " + ForgeAddress + "/" + org + "\n    secret: GITHUB_BACKUP\n" +
		"    inject: basic:x-access-token\n    methods: [GET, POST]\n    for: " + forge.EgressApplicationPrincipal + "\n"
}

// BackUpTo turns the backups on and makes f the forge at ForgeAddress, for a
// project whose wrapper has EgressFile(org): a stand-in for qits-egress adds
// f's credential. forbid answers a request with 403, nil none. It returns what
// turns all that off again.
func (e *Env) BackUpTo(t testing.TB, f *Forge, org string, forbid func(*http.Request) bool) (restore func()) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, path, ok := strings.Cut(r.URL.Path, "-backup-git/")
		if !ok || r.Header.Get("Authorization") != "Bearer egress-token" || forbid != nil && forbid(r) {
			http.Error(w, "refused", http.StatusForbidden)
			return
		}
		out := r.Clone(r.Context())
		out.URL.Path = "/" + org + "/" + path
		out.SetBasicAuth(f.User, f.Password)
		f.srv.Config.Handler.ServeHTTP(w, out)
	}))
	t.Cleanup(srv.Close)
	d := e.Deps
	egress, git, protocols, enabled := d.Egress, d.Forge.Egress, d.Forge.Protocols, d.Backups.Enabled
	d.Egress = &forge.EgressResolver{BaseURL: srv.URL, DB: d.DB, Repos: d.Repos, Log: d.Log}
	d.Forge.Egress = &forge.EgressConfig{BaseURL: srv.URL, Resolve: d.Egress.Resolve,
		Token: func(context.Context) (string, error) { return "egress-token", nil }}
	d.Forge.Protocols = "https"
	d.Backups.Enabled = true
	return func() {
		d.Backups.Wait()
		d.Egress, d.Forge.Egress, d.Forge.Protocols, d.Backups.Enabled = egress, git, protocols, enabled
	}
}

// SignIn stores a sign-in (a url with user and password), as the sign-in
// terminal has git do.
func SignIn(t testing.TB, g *forge.Git, line string) {
	t.Helper()
	if err := os.WriteFile(g.Credentials, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}
