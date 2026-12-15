package server_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
)

// readToken is qits-idp's repo-read token as the edge hands it on (qits-3509):
// qits:git:read and its self-role, the project and repository claims (nil
// leaves one out), no git_refs, plus extra.
func (f *fixture) readToken(t *testing.T, project, repository any, extra map[string]any) string {
	t.Helper()
	claims := map[string]any{"context_kind": "repo-read", "context_id": "rel-checkout-1"}
	if project != nil {
		claims["project"] = project
	}
	if repository != nil {
		claims["repository"] = repository
	}
	for k, v := range extra {
		claims[k] = v
	}
	return f.Idp.Mint(t, []string{access.ReadRole, "clients/tok-repo-read-rel-checkout-1-x"}, claims)
}

func readOnlyRefused(t *testing.T, what string, code int, body string) {
	t.Helper()
	if code != 403 || body != access.ReadOnlyRefusal {
		t.Errorf("%s: %d %q, want the read-only refusal", what, code, body)
	}
}

// A repo-read token clones and fetches its own repository, by the project's
// slug and by its id.
func TestAReadTokenFetchesItsRepository(t *testing.T) {
	f := startScoped(t)
	for _, project := range []string{projectID, "contract"} {
		tok := f.readToken(t, project, repoID, nil)
		dir := filepath.Join(t.TempDir(), "c")
		f.MustGit(t, "", tok, "clone", "-q", f.URL+"/git/contract/contract-service.git", dir)
		if got, err := os.ReadFile(filepath.Join(dir, "README.md")); err != nil || string(got) != "# contract-service\n" {
			t.Fatalf("%s: cloned README %q %v", project, got, err)
		}
		f.MustGit(t, dir, tok, "fetch", "-q", "origin")
		f.MustGit(t, "", tok, "ls-remote", f.URL+"/git/"+projectID+"/contract-service")
	}
}

// Another repository, of the same project or another, and a name that leads
// nowhere, get the scope refusal on info/refs and upload-pack.
func TestAReadTokenReachesNoOtherRepository(t *testing.T) {
	f := startScoped(t)
	tok := f.readToken(t, projectID, repoID, nil)
	for _, repo := range []string{"contract/other-service", "elsewhere/far-service", "contract/no-such-service", "elsewhere/contract-service"} {
		for _, c := range []struct{ method, path string }{
			{"GET", "/info/refs?service=git-upload-pack"},
			{"POST", "/git-upload-pack"},
		} {
			res, body := f.Request(t, c.method, "/git/"+repo+c.path, tok, "")
			refused(t, repo+c.path, res.StatusCode, body)
		}
		if out, err := f.Git(t, "", tok, "ls-remote", f.URL+"/git/"+repo); err == nil || !strings.Contains(out, "403") {
			t.Errorf("%s: ls-remote %v %s", repo, err, out)
		}
	}
	// Its own repository in a project the claim does not cover.
	far := f.readToken(t, farProjectID, repoID, nil)
	res, body := f.Request(t, "GET", "/git/contract/contract-service/info/refs?service=git-upload-pack", far, "")
	refused(t, "another project's claim", res.StatusCode, body)
	// No repository claim reaches nothing, its project's repositories included.
	unbound := f.readToken(t, projectID, nil, nil)
	res, body = f.Request(t, "GET", "/git/contract/contract-service/info/refs?service=git-upload-pack", unbound, "")
	refused(t, "no repository claim", res.StatusCode, body)
	// Nor the storage scheme's list and lifecycle, nor the REST API.
	for _, c := range []struct{ method, path string }{
		{"GET", "/git"}, {"GET", "/git/" + repoID}, {"DELETE", "/git/" + repoID},
	} {
		if res, _ := f.Request(t, c.method, c.path, tok, ""); res.StatusCode != 403 {
			t.Errorf("%s %s: %d, want 403", c.method, c.path, res.StatusCode)
		}
	}
	if res, _ := f.Request(t, "GET", "/githost/api/repositories/"+repoID, tok, ""); res.StatusCode != 403 {
		t.Errorf("REST read of its own repository: %d, want 403", res.StatusCode)
	}
}

// A repo-read token pushes nothing, not even to its own repository, and is
// refused the receive-pack advertisement too.
func TestAReadTokenPushesNothing(t *testing.T) {
	f := startScoped(t)
	// Even a git_refs claim, which no repo-read token carries, opens no push.
	tok := f.readToken(t, projectID, repoID, map[string]any{"git_refs": []string{"refs/heads/release/x"}})
	for _, path := range []string{"/git/contract/contract-service", "/git/" + repoID} {
		res, body := f.Request(t, "GET", path+"/info/refs?service=git-receive-pack", tok, "")
		readOnlyRefused(t, path+" receive-pack advertisement", res.StatusCode, body)
		res, body = f.Request(t, "POST", path+"/git-receive-pack", tok, "")
		readOnlyRefused(t, path+" receive-pack", res.StatusCode, body)
	}
	for _, c := range []struct{ method, path string }{
		{"PUT", "/git/" + otherID}, {"PUT", "/git/" + repoID + "/names"}, {"POST", "/git/contract/other-service/git-receive-pack"},
	} {
		res, body := f.Request(t, c.method, c.path, tok, "")
		readOnlyRefused(t, c.method+" "+c.path, res.StatusCode, body)
	}
	dir := filepath.Join(t.TempDir(), "c")
	f.MustGit(t, "", tok, "clone", "-q", f.URL+"/git/contract/contract-service.git", dir)
	f.MustGit(t, dir, tok, "commit", "-q", "--allow-empty", "-m", "feat(contract-2): step")
	if out, err := f.Git(t, dir, tok, "push", "origin", "HEAD:refs/heads/release/x"); err == nil || !strings.Contains(out, "403") {
		t.Fatalf("push: %v %s", err, out)
	}
	if out, err := f.Git(t, "", f.system, "ls-remote", f.URL+"/git/contract/contract-service", "refs/heads/release/x"); err != nil || out != "" {
		t.Fatalf("the refused push moved a ref: %v %q", err, out)
	}
}

// A repo-read token whose expiry has passed fetches nothing.
func TestAnExpiredReadTokenFetchesNothing(t *testing.T) {
	f := startScoped(t)
	tok := f.readToken(t, projectID, repoID, map[string]any{"exp": time.Now().Add(-10 * time.Minute).Unix()})
	res, _ := f.Request(t, "GET", "/git/contract/contract-service/info/refs?service=git-upload-pack", tok, "")
	if res.StatusCode != 401 {
		t.Fatalf("an expired token: %d, want 401", res.StatusCode)
	}
}
