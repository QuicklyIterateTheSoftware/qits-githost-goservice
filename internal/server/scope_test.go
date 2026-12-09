package server_test

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/browse"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/records"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/refs"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// The repositories of the scope tests: contract-service (repoID) and
// other-service in the project "contract", far-service in "elsewhere".
const (
	otherID      = "00000000-0000-4000-8000-000000000003"
	farID        = "00000000-0000-4000-8000-000000000004"
	farProjectID = "00000000-0000-4000-8000-000000000005"
	// missingID is a repository id nobody created.
	missingID = "00000000-0000-4000-8000-000000000009"
)

// startScoped starts the service with the git routes and the REST reads,
// and makes the three repositories, each with one commit on main.
func startScoped(t *testing.T) *fixture {
	t.Helper()
	env := testkit.Start(t, testkit.Options{
		Routes: []server.Routes{browse.Register, refs.Register, records.Register},
		Config: func(c *config.Config) { c.StorageClient = storage },
	})
	f := &fixture{
		Env:     env,
		storage: env.Idp.Mint(t, []string{"qits:system", "clients/" + storage}, nil),
		system:  env.Idp.Mint(t, []string{"qits:system"}, nil),
	}
	for _, r := range []struct{ id, project, slug, name string }{
		{repoID, projectID, "contract", "contract-service"},
		{otherID, projectID, "contract", "other-service"},
		{farID, farProjectID, "elsewhere", "far-service"},
	} {
		if res, body := f.Request(t, "PUT", "/git/"+r.id, f.storage, `{"defaultBranch":"main"}`); res.StatusCode != 201 {
			t.Fatalf("create %s: %d %s", r.name, res.StatusCode, body)
		}
		if res, body := f.Request(t, "PUT", "/git/"+r.id+"/names", f.storage,
			`{"projectId":"`+r.project+`","projectSlug":"`+r.slug+`","names":["`+r.name+`"],"revision":1}`); res.StatusCode != 200 {
			t.Fatalf("names %s: %d %s", r.name, res.StatusCode, body)
		}
		dir := t.TempDir()
		f.MustGit(t, dir, f.system, "init", "-q")
		os.WriteFile(filepath.Join(dir, "README.md"), []byte("# "+r.name+"\n"), 0o644)
		f.MustGit(t, dir, f.system, "add", ".")
		f.MustGit(t, dir, f.system, "commit", "-q", "-m", "feat(contract-1): seed")
		f.MustGit(t, dir, f.system, "push", "-q", f.URL+"/git/"+r.slug+"/"+r.name, "HEAD:refs/heads/main")
	}
	f.Bus.Take()
	return f
}

// stepToken is a release step's token: qits:ci-run, one ref, and the given
// project and repository claims (nil leaves a claim out).
func (f *fixture) stepToken(t *testing.T, project, repository any) string {
	t.Helper()
	claims := map[string]any{"git_refs": []string{"refs/heads/release/x"}}
	if project != nil {
		claims["project"] = project
	}
	if repository != nil {
		claims["repository"] = repository
	}
	return f.Idp.Mint(t, []string{"qits:ci-run"}, claims)
}

func refused(t *testing.T, what string, code int, body string) {
	t.Helper()
	if code != 403 || body != access.ScopeRefusal {
		t.Errorf("%s: %d %q, want the scope refusal", what, code, body)
	}
}

// A step token bound to one repository clones and fetches it, and pushes its
// commissioned ref, by the project's slug and by its id.
func TestABoundTokenReadsAndPushesItsRepository(t *testing.T) {
	f := startScoped(t)
	for _, project := range []string{projectID, "contract", "*"} {
		tok := f.stepToken(t, project, repoID)
		dir := filepath.Join(t.TempDir(), "c")
		f.MustGit(t, "", tok, "clone", "-q", f.URL+"/git/contract/contract-service.git", dir)
		f.MustGit(t, "", tok, "ls-remote", f.URL+"/git/"+projectID+"/contract-service")
		f.MustGit(t, dir, tok, "commit", "-q", "--allow-empty", "-m", "feat(contract-2): step")
		f.MustGit(t, dir, tok, "push", "-q", "-f", "origin", "HEAD:refs/heads/release/x")
		// The ref scope still holds: the claim narrows, it never widens.
		if out, err := f.Git(t, dir, tok, "push", "origin", "HEAD:refs/heads/main"); err == nil || !strings.Contains(out, "outside the push scope") {
			t.Fatalf("%s: main push: %v %s", project, err, out)
		}
		// The content reads of its own repository.
		if res, body := f.Request(t, "GET", "/git/contract/contract-service/blob/main/README.md", tok, ""); res.StatusCode != 200 || body != "# contract-service\n" {
			t.Errorf("%s: blob %d %q", project, res.StatusCode, body)
		}
		if res, _ := f.Request(t, "GET", "/git/contract/contract-service/tree/main", tok, ""); res.StatusCode != 200 {
			t.Errorf("%s: tree %d", project, res.StatusCode)
		}
	}
}

// Another repository, of the same project or another, is refused on every
// git route with one answer, the same for a name that leads nowhere.
func TestABoundTokenReachesNoOtherRepository(t *testing.T) {
	f := startScoped(t)
	tok := f.stepToken(t, projectID, repoID)
	for _, repo := range []string{"contract/other-service", "elsewhere/far-service", "contract/no-such-service", "elsewhere/contract-service"} {
		for _, c := range []struct{ method, path string }{
			{"GET", "/info/refs?service=git-upload-pack"},
			{"GET", "/info/refs?service=git-receive-pack"},
			{"POST", "/git-upload-pack"},
			{"POST", "/git-receive-pack"},
			{"GET", "/blob/main/README.md"},
			{"GET", "/tree/main"},
		} {
			res, body := f.Request(t, c.method, "/git/"+repo+c.path, tok, "")
			refused(t, repo+c.path, res.StatusCode, body)
		}
		out, err := f.Git(t, "", tok, "ls-remote", f.URL+"/git/"+repo)
		if err == nil || !strings.Contains(out, "403") {
			t.Errorf("%s: ls-remote %v %s", repo, err, out)
		}
	}
	// A push to another repository is refused before git starts.
	dir := t.TempDir()
	f.MustGit(t, dir, f.system, "init", "-q")
	f.MustGit(t, dir, f.system, "commit", "-q", "--allow-empty", "-m", "feat(contract-3): x")
	if out, err := f.Git(t, dir, tok, "push", f.URL+"/git/contract/other-service", "HEAD:refs/heads/release/x"); err == nil || !strings.Contains(out, "403") {
		t.Fatalf("push to another repository: %v %s", err, out)
	}
	if evs := f.Bus.Take(); len(evs) != 0 {
		t.Fatalf("events %v", evs)
	}
	// A name whose repository is gone is refused too, never a 404.
	os.RemoveAll(f.Deps.Repos.Path(otherID))
	res, body := f.Request(t, "GET", "/git/contract/other-service/blob/main/README.md", tok, "")
	refused(t, "a gone repository", res.StatusCode, body)
	// So is a path under /git that is no route.
	res, body = f.Request(t, "GET", "/git/contract/contract-service", tok, "")
	refused(t, "no route", res.StatusCode, body)
}

// The token must cover the repository's project; a claim that is not one
// repository id as a string reaches nothing.
func TestABoundTokenFailsClosed(t *testing.T) {
	f := startScoped(t)
	for name, tok := range map[string]string{
		"another project": f.stepToken(t, farProjectID, repoID),
		"another slug":    f.stepToken(t, "elsewhere", repoID),
		"no project":      f.stepToken(t, nil, repoID),
		"star":            f.stepToken(t, projectID, "*"),
		"empty":           f.stepToken(t, projectID, ""),
		"a name":          f.stepToken(t, projectID, "contract-service"),
		"a list":          f.stepToken(t, projectID, []string{repoID}),
		"a number":        f.stepToken(t, projectID, 2),
		"not a uuid":      f.stepToken(t, "*", farID+"x"),
	} {
		for _, path := range []string{
			"/git/contract/contract-service/info/refs?service=git-upload-pack",
			"/git/contract/contract-service/info/refs?service=git-receive-pack",
			"/git/contract/contract-service/blob/main/README.md",
		} {
			res, body := f.Request(t, "GET", path, tok, "")
			refused(t, name+" "+path, res.StatusCode, body)
		}
	}
}

// A refusal is logged with the token's subject and claims and what it
// asked for, never with the token itself.
func TestABoundTokensRefusalIsLoggedWithoutTheToken(t *testing.T) {
	f := startScoped(t)
	var logged bytes.Buffer
	f.Deps.Log = slog.New(slog.NewTextHandler(&logged, nil))
	tok := f.stepToken(t, projectID, repoID)
	for _, path := range []string{
		"/git/contract/other-service/info/refs?service=git-upload-pack",
		"/git/contract/no-such-service/info/refs?service=git-upload-pack",
	} {
		res, body := f.Request(t, "GET", path, tok, "")
		refused(t, path, res.StatusCode, body)
	}
	out := logged.String()
	if strings.Count(out, "git request refused to a token bound to one repository") != 2 {
		t.Fatalf("want two refusals logged, got %q", out)
	}
	for _, want := range []string{"claimedRepository=" + repoID, "repository=" + otherID, "path=/git/contract/no-such-service/info/refs"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log lacks %q: %q", want, out)
		}
	}
	if strings.Contains(out, tok) || strings.Contains(out, strings.Split(tok, ".")[2]) {
		t.Errorf("the log carries the token: %q", out)
	}
}

// Without the claim nothing changes: the same token reaches every
// repository, and a name that leads nowhere is a 404.
func TestAnUnboundTokenIsUnchanged(t *testing.T) {
	f := startScoped(t)
	tok := f.stepToken(t, projectID, nil)
	for _, repo := range []string{"contract/contract-service", "contract/other-service", "elsewhere/far-service"} {
		f.MustGit(t, "", tok, "ls-remote", f.URL+"/git/"+repo)
	}
	if res, _ := f.Request(t, "GET", "/git/contract/no-such-service/info/refs?service=git-upload-pack", tok, ""); res.StatusCode != 404 {
		t.Errorf("a missing name: %d", res.StatusCode)
	}
	if res, _ := f.Request(t, "GET", "/git/contract/contract-service", tok, ""); res.StatusCode != 404 {
		t.Errorf("no route: %d", res.StatusCode)
	}
}

// On the storage scheme a bound token reaches its own repository's
// transport and content reads; the list, the lifecycle and the names are
// refused to it.
func TestABoundTokenOnTheStorageScheme(t *testing.T) {
	f := startScoped(t)
	tok := f.Idp.Mint(t, []string{"qits:system", "clients/" + storage}, map[string]any{"project": projectID, "repository": repoID})
	if res, _ := f.Request(t, "GET", "/git/"+repoID+"/info/refs?service=git-upload-pack", tok, ""); res.StatusCode != 200 {
		t.Errorf("own info/refs: %d", res.StatusCode)
	}
	if res, body := f.Request(t, "GET", "/git/"+repoID+"/blob/main/README.md", tok, ""); res.StatusCode != 200 || body != "# contract-service\n" {
		t.Errorf("own blob: %d %q", res.StatusCode, body)
	}
	f.MustGit(t, "", tok, "clone", "-q", "--bare", f.URL+"/git/"+repoID+".git", filepath.Join(t.TempDir(), "c"))
	for _, c := range []struct{ method, path string }{
		{"GET", "/git"},
		{"GET", "/git/" + repoID},
		{"HEAD", "/git/" + repoID},
		{"PUT", "/git/" + repoID},
		{"DELETE", "/git/" + repoID},
		{"GET", "/git/" + repoID + "/names"},
		{"PUT", "/git/" + repoID + "/names"},
		{"GET", "/git/" + otherID + "/info/refs?service=git-upload-pack"},
		{"POST", "/git/" + otherID + "/git-receive-pack"},
		{"GET", "/git/" + farID + "/blob/main/README.md"},
		{"GET", "/git/" + missingID + "/tree/main"},
		{"GET", "/git/" + missingID + "/info/refs?service=git-upload-pack"},
	} {
		res, body := f.Request(t, c.method, c.path, tok, "")
		if c.method == "HEAD" {
			if res.StatusCode != 403 {
				t.Errorf("HEAD %s: %d", c.path, res.StatusCode)
			}
			continue
		}
		refused(t, c.method+" "+c.path, res.StatusCode, body)
	}
	if !f.Deps.Repos.Exists(repoID) {
		t.Fatal("the refused DELETE removed the repository")
	}
}

// A bound token whose project cannot be checked now gets a 503, on the git
// routes and the REST APIs alike.
func TestABoundTokenWhenTheIndexIsDown(t *testing.T) {
	f := startScoped(t)
	git := f.Idp.Mint(t, []string{"qits:system", "clients/" + storage}, map[string]any{"project": projectID, "repository": repoID})
	rest := f.Idp.Mint(t, []string{"qits:agent"}, map[string]any{"project": projectID, "repository": repoID})
	f.Deps.DB.(interface{ Close() }).Close()
	if res, body := f.Request(t, "GET", "/git/"+repoID+"/info/refs?service=git-upload-pack", git, ""); res.StatusCode != 503 {
		t.Errorf("git: %d %s", res.StatusCode, body)
	}
	if res, body := f.Request(t, "GET", "/githost/api/repositories/"+repoID, rest, ""); res.StatusCode != 503 {
		t.Errorf("REST: %d %s", res.StatusCode, body)
	}
}

// On the REST APIs a bound token reads its own repository by id; another
// repository, a list and a lookup by name are refused.
func TestABoundTokenOnTheRESTAPIs(t *testing.T) {
	f := startScoped(t)
	tok := f.Idp.Mint(t, []string{"qits:agent"}, map[string]any{"project": "contract", "repository": repoID})
	unbound := f.Idp.Mint(t, []string{"qits:agent"}, map[string]any{"project": "contract"})
	own := "/githost/api/repositories/" + repoID
	for _, path := range []string{
		own, own + "/branches", own + "/tags", own + "/tree", own + "/commits?branch=main",
		own + "/commit-subjects", own + "/branches/main",
		// The catalogue is open to everyone and answers ids only.
		"/githost/api/repositories",
	} {
		if res, body := f.Request(t, "GET", path, tok, ""); res.StatusCode != 200 {
			t.Errorf("%s: %d %s", path, res.StatusCode, body)
		}
	}
	// No row was made for it, but the scope lets the read through to say so.
	if res, body := f.Request(t, "GET", "/githost/api/repository-records/"+repoID, tok, ""); res.StatusCode != 404 {
		t.Errorf("own record: %d %s", res.StatusCode, body)
	}
	for _, path := range []string{
		"/githost/api/repositories/" + otherID, "/githost/api/repositories/" + farID + "/branches",
		"/githost/api/repositories/" + missingID, "/githost/api/repositories/" + otherID + "/branches/main",
		"/githost/api/repository-records/" + otherID,
		"/githost/api/repository-records", "/githost/api/projects/contract/repositories",
		"/githost/api/projects/contract/repositories/contract-service", "/githost/api/loc",
		"/githost/api/repository-follow",
	} {
		res, body := f.Request(t, "GET", path, tok, "")
		if res.StatusCode != 403 || strings.TrimSpace(body) != access.ScopeRefusal {
			t.Errorf("%s: %d %q", path, res.StatusCode, body)
		}
		// Without the claim the same token's roles decide, as before.
		if res, body := f.Request(t, "GET", path, unbound, ""); res.StatusCode == 403 {
			t.Errorf("unbound %s: %d %s", path, res.StatusCode, body)
		}
	}
	for name, bad := range map[string]string{
		"another project": f.Idp.Mint(t, []string{"qits:agent"}, map[string]any{"project": "elsewhere", "repository": repoID}),
		"malformed":       f.Idp.Mint(t, []string{"qits:agent"}, map[string]any{"project": "contract", "repository": "*"}),
	} {
		if res, body := f.Request(t, "GET", own, bad, ""); res.StatusCode != 403 || strings.TrimSpace(body) != access.ScopeRefusal {
			t.Errorf("%s: %d %q", name, res.StatusCode, body)
		}
	}
}

// A bound token writes nothing through the REST APIs, not even to its own
// repository: a write may reach further than one repository (a fold reads
// the submodules' tags, a catalog write moves the wrapper). It pushes
// through git instead.
func TestABoundTokenWritesNothingThroughREST(t *testing.T) {
	f := startScoped(t)
	tok := f.Idp.Mint(t, []string{"qits:system"}, map[string]any{"project": projectID, "repository": repoID})
	own := "/githost/api/repositories/" + repoID
	main := strings.Fields(f.MustGit(t, "", f.system, "ls-remote", f.url("contract-service"), "refs/heads/main"))[0]
	for _, c := range []struct{ method, path, body string }{
		{"POST", own + "/tags", `{"name":"v1","sha":"` + main + `"}`},
		{"POST", own + "/merges", `{"target":"main","sources":["main"]}`},
		{"POST", own + "/commits", `{}`},
		{"DELETE", own + "/branches/main", ""},
		{"PUT", "/githost/api/repository-records/" + repoID, `{}`},
		{"DELETE", "/githost/api/repository-records/" + repoID, ""},
		{"PUT", "/githost/api/repository-records/" + repoID + "/short-slug", `{}`},
	} {
		res, body := f.Request(t, c.method, c.path, tok, c.body)
		if res.StatusCode != 403 || strings.TrimSpace(body) != access.ScopeRefusal {
			t.Errorf("%s %s: %d %q", c.method, c.path, res.StatusCode, body)
		}
	}
	if out := f.MustGit(t, "", f.system, "ls-remote", f.url("contract-service")); strings.Contains(out, "refs/tags/v1") || !strings.Contains(out, "refs/heads/main") {
		t.Fatalf("a refused write moved a ref: %s", out)
	}
	// Its reads stand.
	if res, body := f.Request(t, "GET", own+"/contains?sha="+main+"&ref=main", tok, ""); res.StatusCode == 403 {
		t.Errorf("contains: %d %s", res.StatusCode, body)
	}
}
