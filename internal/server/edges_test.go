package server_test

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestValidPathAndRev(t *testing.T) {
	for path, want := range map[string]bool{
		"":                              true,
		"a/b.txt":                       true,
		"/a":                            false,
		"a//b":                          false,
		"a/./b":                         false,
		"a/../b":                        false,
		"a\tb":                          false,
		"a\x7fb":                        false,
		strings.Repeat("a", 1025):       false,
		strings.Repeat("a/", 511) + "a": true,
	} {
		if got := server.ValidPath(path); got != want {
			t.Errorf("ValidPath(%.20q) = %v", path, got)
		}
	}
	for rev, want := range map[string]bool{"main": true, "feature/x": true, "a..b": false, "-x": false, "": false} {
		if got := server.ValidRev(rev); got != want {
			t.Errorf("ValidRev(%q) = %v", rev, got)
		}
	}
}

// An escaped prefix reaches the handler (the mux decodes it) but is no
// route of it.
func TestAnEscapedPrefixIsNoRoute(t *testing.T) {
	f := start(t, nil)
	if res, _ := f.Request(t, "GET", "/%67it/x", f.system, ""); res.StatusCode != 404 {
		t.Fatalf("%d", res.StatusCode)
	}
	if res, body := f.Request(t, "GET", "/git", f.system, ""); res.StatusCode != 200 || body != `{"repositories":[]}`+"\n" {
		t.Fatalf("empty list: %d %s", res.StatusCode, body)
	}
}

func TestLifecycleRefusals(t *testing.T) {
	f := start(t, nil)
	for _, c := range []struct{ method, path, body string }{
		{"PUT", "/git/-x", `{"defaultBranch":"main"}`},
		{"GET", "/git/-x", ""},
		{"HEAD", "/git/-x", ""},
		{"DELETE", "/git/-x", ""},
		{"PUT", "/git/-x/names", `{}`},
		{"GET", "/git/-x/names", ""},
	} {
		if res, _ := f.Request(t, c.method, c.path, f.storage, c.body); res.StatusCode != 400 {
			t.Errorf("%s %s: %d", c.method, c.path, res.StatusCode)
		}
	}
	for _, c := range []struct{ method, path string }{{"HEAD", "/git/" + repoID}, {"GET", "/git/" + repoID}, {"GET", "/git/" + repoID + "/names"}} {
		if res, _ := f.Request(t, c.method, c.path, f.storage, ""); res.StatusCode != 404 {
			t.Errorf("%s %s: %d", c.method, c.path, res.StatusCode)
		}
	}
	f.provision(t)
	for body, want := range map[string]string{
		``:                  "JSON object",
		`null`:              "JSON object",
		`[1]`:               "JSON object",
		`{}`:                "projectId must be a non-blank string of at most 64 characters",
		`{"projectId":" "}`: "projectId",
		`{"projectId":"p","projectSlug":"` + strings.Repeat("s", 256) + `"}`: "projectSlug must be a non-blank string of at most 255 characters",
		`{"projectId":"p","projectSlug":"s","names":"x"}`:                    "names must be an array",
		`{"projectId":"p","projectSlug":"s","names":[1]}`:                    "every name",
		`{"projectId":"p","projectSlug":"s","names":["a.git"]}`:              "every name",
		`{"projectId":"p","projectSlug":"s","names":[]}`:                     "revision",
		`{"projectId":"p","projectSlug":"s","names":[],"revision":"x"}`:      "revision",
		`{"projectId":"p","projectSlug":"s","names":[],"revision":-1}`:       "revision",
		`{"projectId":"p","projectSlug":"s","names":[],"revision":1.5}`:      "revision",
	} {
		res, got := f.Request(t, "PUT", "/git/"+repoID+"/names", f.storage, body)
		if res.StatusCode != 400 || !strings.Contains(got, want) {
			t.Errorf("%s: %d %s", body, res.StatusCode, got)
		}
	}
}

// When the database is gone, a name cannot be resolved: the public scheme
// answers 503, never 404, and the id scheme's name calls fail.
func TestTheNameIndexUnavailable(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	f.Deps.DB.(interface{ Close() }).Close()
	for _, path := range []string{"/git/contract/contract-service/info/refs?service=git-upload-pack", "/git/contract/contract-service/blob/main/README.md"} {
		if res, body := f.Request(t, "GET", path, f.system, ""); res.StatusCode != 503 || !strings.Contains(body, "not an answer about the name") {
			t.Errorf("%s: %d %s", path, res.StatusCode, body)
		}
	}
	if res, _ := f.Request(t, "GET", "/git/"+repoID+"/names", f.storage, ""); res.StatusCode != 500 {
		t.Errorf("get names: %d", res.StatusCode)
	}
	if res, _ := f.Request(t, "PUT", "/git/"+repoID+"/names", f.storage, `{"projectId":"p","projectSlug":"s","names":[],"revision":2}`); res.StatusCode != 500 {
		t.Errorf("put names: %d", res.StatusCode)
	}
	// The repository goes even when its names cannot be forgotten.
	if res, _ := f.Request(t, "DELETE", "/git/"+repoID, f.storage, ""); res.StatusCode != 204 || testkit.Repo(t, f.Deps.Repos, repoID) != nil {
		t.Errorf("delete: %d", res.StatusCode)
	}
}

// A name the index holds whose repository is gone is 404 on every route.
func TestANameWithoutItsRepository(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	os.RemoveAll(f.Deps.Repos.Path(repoID))
	for _, path := range []string{"/git/contract/contract-service/info/refs?service=git-upload-pack", "/git/contract/contract-service/blob/main/README.md", "/git/contract/contract-service/tree/main"} {
		if res, _ := f.Request(t, "GET", path, f.system, ""); res.StatusCode != 404 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
}

// A repository may be named "blob" or "tree": its clone shape is not a
// content read.
func TestARepositoryNamedBlob(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	sha := f.seed(t)
	if res, body := f.Request(t, "PUT", "/git/"+repoID+"/names", f.storage,
		`{"projectId":"`+projectID+`","projectSlug":"contract","names":["contract-service","blob"],"revision":2}`); res.StatusCode != 200 {
		t.Fatalf("names: %d %s", res.StatusCode, body)
	}
	out := f.MustGit(t, "", f.system, "ls-remote", f.URL+"/git/contract/blob")
	if !strings.Contains(out, sha+"\trefs/heads/main") {
		t.Fatalf("ls-remote: %s", out)
	}
}

func TestContentReadRefusalsAndFaults(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	repo := testkit.Repo(t, f.Deps.Repos, repoID)
	files := map[string][]byte{
		"big.bin":    make([]byte, server.MaxBlobBytes+1),
		"dir/a.txt":  []byte("a\n"),
		"gone.txt":   []byte("this blob goes missing\n"),
		"lost/b.txt": []byte("b\n"),
		"small.txt":  []byte("small\n"),
	}
	pin := strings.Repeat("ab", 20)
	commit := testkit.Commit(t, repo, "", files, map[string]string{"dir/sub": pin}, "feat(qits-1): content")
	testkit.SetRef(t, repo, "refs/heads/main", commit)
	for path, want := range map[string]int{
		"/git/contract/contract-service/blob/main/big.bin":      413,
		"/git/contract/contract-service/blob/nothing/small.txt": 404,
		"/git/contract/contract-service/blob/main/%2E%2E/x":     400,
		"/git/contract/contract-service/tree/a..b":              400,
		"/git/contract/contract-service/tree/main/%2E%2E":       400,
		"/git/contract/contract-service/tree/main/dir":          200,
		"/git/" + repoID + "/tree/a..b":                         400,
		"/git/" + repoID + "/blob/main/%2E%2E/x":                400,
	} {
		if res, body := f.Request(t, "GET", path, f.system, ""); res.StatusCode != want {
			t.Errorf("%s: %d, want %d (%.80s)", path, res.StatusCode, want, body)
		}
	}
	// A gitlink is a commit entry with its pin.
	res, body := f.Request(t, "GET", "/git/contract/contract-service/tree/main/dir", f.system, "")
	if res.StatusCode != 200 || !strings.Contains(body, `{"name":"sub","type":"commit","sha":"`+pin+`","mode":"160000"}`) {
		t.Fatalf("gitlink: %d %s", res.StatusCode, body)
	}
	// Objects a disk fault lost: the reads fail, they never answer 404.
	object := func(path string) string {
		e, ok, err := repo.Lookup(t.Context(), commit, path)
		if err != nil || !ok {
			t.Fatalf("%s: %v", path, err)
		}
		return filepath.Join(repo.Dir, "objects", e.SHA[:2], e.SHA[2:])
	}
	os.Remove(object("gone.txt"))
	os.Remove(object("lost"))
	for _, path := range []string{
		"/git/contract/contract-service/blob/main/gone.txt",
		"/git/contract/contract-service/blob/main/lost/b.txt",
		"/git/contract/contract-service/tree/main/lost",
		"/git/contract/contract-service/tree/main/lost/x",
	} {
		if res, _ := f.Request(t, "GET", path, f.system, ""); res.StatusCode != 500 {
			t.Errorf("%s: %d, want 500", path, res.StatusCode)
		}
	}
	// A rev git cannot resolve for a fault is a 500, never a 404
	// (qits-3358): here the commit object no longer inflates.
	commitFile := filepath.Join(repo.Dir, "objects", commit[:2], commit[2:])
	_ = os.Chmod(commitFile, 0o644)
	if err := os.WriteFile(commitFile, []byte("not zlib"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"/git/contract/contract-service/blob/main/small.txt",
		"/git/contract/contract-service/tree/main",
	} {
		if res, _ := f.Request(t, "GET", path, f.system, ""); res.StatusCode != 500 {
			t.Errorf("%s with a corrupt commit: %d, want 500", path, res.StatusCode)
		}
	}
	if res, _ := f.Request(t, "GET", "/git/contract/contract-service/blob/nothing/small.txt", f.system, ""); res.StatusCode != 404 {
		t.Errorf("a missing rev beside a corrupt commit: %d, want 404", res.StatusCode)
	}
	// git that cannot run fails every read.
	f.Deps.Repos.Git = filepath.Join(t.TempDir(), "no-git")
	for _, path := range []string{"/git/contract/contract-service/blob/main/small.txt", "/git/contract/contract-service/tree/main", "/git/" + repoID} {
		bearer := f.system
		if res, _ := f.Request(t, "GET", path, bearer, ""); res.StatusCode != 500 {
			t.Errorf("%s with no git: %d", path, res.StatusCode)
		}
	}
}

// Disk faults in the lifecycle are 500s.
func TestLifecycleDiskFaults(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	root := f.Deps.Repos.Root
	t.Cleanup(func() { os.Chmod(root, 0o750) })
	os.Chmod(root, 0o500)
	if res, _ := f.Request(t, "PUT", "/git/00000000-0000-4000-8000-000000000009", f.storage, `{"defaultBranch":"main"}`); res.StatusCode != 500 {
		t.Errorf("create: %d", res.StatusCode)
	}
	if res, _ := f.Request(t, "DELETE", "/git/"+repoID, f.storage, ""); res.StatusCode != 500 {
		t.Errorf("delete: %d", res.StatusCode)
	}
	os.Chmod(root, 0o000)
	if res, _ := f.Request(t, "GET", "/git", f.storage, ""); res.StatusCode != 500 {
		t.Errorf("list: %d", res.StatusCode)
	}
}

// A push that cannot get its state directory fails, and nothing is
// announced.
func TestAPushWithNoStateDirectoryFails(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	f.seed(t)
	f.Bus.Take()
	state := f.Deps.Config.StateDir()
	t.Cleanup(func() { os.Chmod(state, 0o750) })
	dir := t.TempDir()
	f.MustGit(t, "", f.system, "clone", "-q", f.url("contract-service"), dir)
	f.MustGit(t, dir, f.system, "commit", "-q", "--allow-empty", "-m", "feat(qits-1): x")
	os.Chmod(state, 0o500)
	if out, err := f.Git(t, dir, f.system, "push", "-q", "origin", "HEAD:refs/heads/side"); err == nil {
		t.Fatalf("pushed: %s", out)
	}
	if evs := f.Bus.Take(); len(evs) != 0 {
		t.Fatalf("announced %+v", evs)
	}
}

func TestTheBootstrapIngress(t *testing.T) {
	const capability = "the-capability"
	sum := sha256.Sum256([]byte(capability))
	f := start(t, func(c *config.Config) {
		c.Bootstrap = config.Bootstrap{
			Enabled: true, SecretHash: hex.EncodeToString(sum[:]), Repository: repoID,
			RefPattern: "refs/heads/external/*", ExpiresAt: time.Now().Add(time.Hour),
		}
	})
	f.provision(t)
	sha := f.seed(t)
	f.Bus.Take()
	request := func(method, path, capability string) int {
		req, _ := http.NewRequest(method, f.URL+path, nil)
		if capability != "" {
			req.Header.Set(server.BootstrapHeader, capability)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	refs := "/bootstrap-git/" + repoID + "/info/refs?service=git-upload-pack"
	for _, c := range []struct {
		method, path, capability string
		want                     int
	}{
		{"GET", "/bootstrap-git/" + repoID, capability, 404},
		{"GET", "/bootstrap-git/" + repoID + "/other", capability, 404},
		{"POST", "/bootstrap-git/" + repoID + "/info", capability, 404},
		{"GET", refs, "", 401},
		{"GET", refs, "wrong", 401},
		{"GET", "/bootstrap-git/00000000-0000-4000-8000-000000000009/info/refs?service=git-upload-pack", capability, 401},
		{"GET", refs, capability, 200},
	} {
		if got := request(c.method, c.path, c.capability); got != c.want {
			t.Errorf("%s %s %q: %d, want %d", c.method, c.path, c.capability, got, c.want)
		}
	}
	// The capability names a repository this host does not hold. A service
	// of its own, so no configuration changes under a running handler.
	absent := start(t, func(c *config.Config) {
		c.Bootstrap = config.Bootstrap{
			Enabled: true, SecretHash: hex.EncodeToString(sum[:]), Repository: "00000000-0000-4000-8000-000000000009",
			RefPattern: "refs/heads/external/*", ExpiresAt: time.Now().Add(time.Hour),
		}
	})
	req, _ := http.NewRequest("GET", absent.URL+"/bootstrap-git/00000000-0000-4000-8000-000000000009/info/refs?service=git-upload-pack", nil)
	req.Header.Set(server.BootstrapHeader, capability)
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 404 {
		t.Errorf("absent repository: %v %v", res, err)
	} else {
		res.Body.Close()
	}

	// Push through the ingress: only the external branches.
	url := f.URL + "/bootstrap-git/" + repoID
	header := "http.extraHeader=" + server.BootstrapHeader + ": " + capability
	dir := t.TempDir()
	f.MustGit(t, "", "", "-c", header, "clone", "-q", url, dir)
	if head := strings.TrimSpace(f.MustGit(t, dir, "", "rev-parse", "HEAD")); head != sha {
		t.Fatalf("clone HEAD %s", head)
	}
	f.MustGit(t, dir, "", "commit", "-q", "--allow-empty", "-m", "feat(qits-1): boot")
	if out, err := f.Git(t, dir, "", "-c", header, "push", "-q", "origin", "HEAD:refs/heads/side"); err == nil {
		t.Fatalf("pushed outside the pattern: %s", out)
	}
	f.MustGit(t, dir, "", "-c", header, "push", "-q", "origin", "HEAD:refs/heads/external/boot")
	evs := f.Bus.Take()
	if len(evs) != 1 || evs[0].Name != events.PublishCommit || !strings.Contains(mustJSON(evs[0].Payload), `"branch":"external/boot"`) {
		t.Fatalf("events %+v", evs)
	}
	// Past its deadline the capability opens nothing.
	expired := start(t, func(c *config.Config) {
		c.Bootstrap = config.Bootstrap{
			Enabled: true, SecretHash: hex.EncodeToString(sum[:]), Repository: repoID,
			RefPattern: "refs/heads/external/*", ExpiresAt: time.Now().Add(-time.Minute),
		}
	})
	expired.provision(t)
	req, _ = http.NewRequest("GET", expired.URL+refs, nil)
	req.Header.Set(server.BootstrapHeader, capability)
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != 401 {
		t.Errorf("expired: %v %v", res, err)
	} else {
		res.Body.Close()
	}
}
