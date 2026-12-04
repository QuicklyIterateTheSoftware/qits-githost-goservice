package server_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/api/browse"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// syncToken is the githost sync credential (qits-3140): a token with no
// roles whose context_kind is githost-sync.
// syncToken is the sync's credential as qits-idp mints it: commissioned by
// the sync client, its own self-role only, no git_refs.
func syncToken(t *testing.T, f *fixture) string {
	return f.Idp.Mint(t, []string{"clients/test-subject"}, map[string]any{"context_kind": "githost-sync", "azp": testkit.SyncClient})
}

func startWithBrowse(t *testing.T, change func(*config.Config)) *fixture {
	t.Helper()
	env := testkit.Start(t, testkit.Options{
		Routes: []server.Routes{browse.Register},
		Config: func(c *config.Config) {
			c.StorageClient = storage
			if change != nil {
				change(c)
			}
		},
	})
	return &fixture{
		Env:     env,
		storage: env.Idp.Mint(t, []string{"qits:system", "clients/" + storage}, nil),
		system:  env.Idp.Mint(t, []string{"qits:system"}, nil),
	}
}

func TestTheSyncReachesTheStorageScheme(t *testing.T) {
	f := startWithBrowse(t, nil)
	sync := syncToken(t, f)
	if res, body := f.Request(t, "PUT", "/git/"+repoID, sync, `{"defaultBranch":"main"}`); res.StatusCode != 201 || body != `{"repoId":"`+repoID+`","defaultBranch":"main"}`+"\n" {
		t.Fatalf("create: %d %s", res.StatusCode, body)
	}
	res, body := f.Request(t, "PUT", "/git/"+repoID+"/names", sync, `{"projectId":"`+projectID+`","projectSlug":"contract","names":["contract-service"],"revision":1}`)
	if res.StatusCode != 200 || body != `{"repoId":"`+repoID+`","projectId":"`+projectID+`","projectSlug":"contract","names":["contract-service"],"revision":1,"applied":true}`+"\n" {
		t.Fatalf("names: %d %s", res.StatusCode, body)
	}
	for path, want := range map[string]string{
		"/git":                      `{"repositories":["` + repoID + `"]}` + "\n",
		"/git/" + repoID:            `{"repoId":"` + repoID + `","defaultBranch":"main"}` + "\n",
		"/git/" + repoID + "/names": `{"repoId":"` + repoID + `","projectId":"` + projectID + `","projectSlug":"contract","names":["contract-service"],"revision":1}` + "\n",
	} {
		if res, body := f.Request(t, "GET", path, sync, ""); res.StatusCode != 200 || body != want {
			t.Errorf("GET %s: %d %s", path, res.StatusCode, body)
		}
	}
	if res, _ := f.Request(t, "HEAD", "/git/"+repoID, sync, ""); res.StatusCode != 200 {
		t.Errorf("HEAD: %d", res.StatusCode)
	}

	// Push and clone on the id-addressed scheme.
	dir := t.TempDir()
	f.MustGit(t, dir, sync, "init", "-q")
	os.WriteFile(filepath.Join(dir, "README.md"), []byte("# x\n"), 0o644)
	f.MustGit(t, dir, sync, "add", ".")
	f.MustGit(t, dir, sync, "commit", "-q", "-m", "not a qits subject")
	f.MustGit(t, dir, sync, "push", "-q", f.URL+"/git/"+repoID+".git", "HEAD:refs/heads/main")
	f.MustGit(t, "", sync, "clone", "-q", "--bare", f.URL+"/git/"+repoID, filepath.Join(t.TempDir(), "c"))

	// Never DELETE, never the content reads, never another REST route.
	if res, _ := f.Request(t, "DELETE", "/git/"+repoID, sync, ""); res.StatusCode != 403 {
		t.Errorf("DELETE: %d", res.StatusCode)
	}
	if res, _ := f.Request(t, "GET", "/git/"+repoID+"/blob/main/README.md", sync, ""); res.StatusCode != 403 {
		t.Errorf("blob: %d", res.StatusCode)
	}
	if res, _ := f.Request(t, "GET", "/githost/api/repositories/"+repoID, sync, ""); res.StatusCode != 403 {
		t.Errorf("REST: %d", res.StatusCode)
	}
	if !f.Deps.Repos.Exists(repoID) {
		t.Fatal("the repository is gone")
	}
}

func TestTheSyncNeverReadsContentByName(t *testing.T) {
	f := startWithBrowse(t, nil)
	f.provision(t)
	f.seed(t)
	sync := syncToken(t, f)
	for _, path := range []string{"/git/contract/contract-service/blob/main/README.md", "/git/contract/contract-service/tree/main"} {
		if res, body := f.Request(t, "GET", path, sync, ""); res.StatusCode != 403 {
			t.Errorf("%s: %d %s", path, res.StatusCode, body)
		}
		if res, _ := f.Request(t, "GET", path, f.system, ""); res.StatusCode != 200 {
			t.Errorf("%s as system: %d", path, res.StatusCode)
		}
	}
}

// A githost-sync token that is not the sync's may do nothing: no door, no
// ref, rather than falling to the ordinary rules.
func TestAnUnboundSyncTokenIsRefusedEverything(t *testing.T) {
	f := startWithBrowse(t, nil)
	f.provision(t)
	f.seed(t)
	sync := func(roles []string, claims map[string]any) string {
		c := map[string]any{"context_kind": "githost-sync", "azp": testkit.SyncClient}
		for k, v := range claims {
			if v == nil {
				delete(c, k)
			} else {
				c[k] = v
			}
		}
		return f.Idp.Mint(t, roles, c)
	}
	unbound := map[string]string{
		"no azp":                 sync(nil, map[string]any{"azp": nil}),
		"another commissioner":   sync(nil, map[string]any{"azp": "dev-qits-projects"}),
		"a role":                 sync([]string{"qits:agent"}, nil),
		"another client's role":  sync([]string{"clients/dev-qits-projects"}, nil),
		"a git_refs claim":       sync(nil, map[string]any{"git_refs": []string{"refs/heads/*"}}),
		"a role and the storage": sync([]string{"qits:system", "clients/" + storage}, nil),
	}
	for name, tok := range unbound {
		for _, req := range [][2]string{
			{"GET", "/git"},
			{"GET", "/git/" + repoID},
			{"GET", "/git/contract/contract-service/info/refs?service=git-upload-pack"},
			{"GET", "/githost/api/repositories/" + repoID},
		} {
			if res, _ := f.Request(t, req[0], req[1], tok, ""); res.StatusCode != 403 {
				t.Errorf("%s: %s %s: %d", name, req[0], req[1], res.StatusCode)
			}
		}
		if out, err := f.Git(t, "", tok, "ls-remote", f.url("contract-service")); err == nil {
			t.Errorf("%s: ls-remote answered %s", name, out)
		}
	}
}

func TestNoSyncClientAdmitsNoSyncToken(t *testing.T) {
	f := startWithBrowse(t, func(c *config.Config) { c.SyncClient = "" })
	if res, _ := f.Request(t, "GET", "/git", syncToken(t, f), ""); res.StatusCode != 403 {
		t.Fatalf("GET /git: %d", res.StatusCode)
	}
}

func TestTheSyncSkipsTheRefRulesButNeverForces(t *testing.T) {
	f := startWithBrowse(t, func(c *config.Config) { c.ProtectDefaultBranch = true })
	f.provision(t)
	f.seed(t)
	sync := syncToken(t, f)
	dir := t.TempDir()
	f.MustGit(t, "", sync, "clone", "-q", f.url("contract-service"), dir)
	git := func(args ...string) (string, error) { return f.Git(t, dir, sync, args...) }

	// The seatbelt, the message check, the scope and the maintenance prefix
	// do not apply.
	f.MustGit(t, dir, sync, "commit", "-q", "--allow-empty", "-m", "no accepted form")
	f.MustGit(t, dir, sync, "push", "-q", "origin", "HEAD:refs/heads/main", "HEAD:refs/heads/maintenance/automations/x",
		"HEAD:refs/heads/external/x", "HEAD:refs/heads/release/17", "HEAD:refs/tags/v1")
	f.MustGit(t, dir, sync, "push", "-q", "origin", ":refs/heads/external/x", ":refs/heads/maintenance/automations/x")

	refused := map[string][]string{
		"is not a fast-forward":                                {"+HEAD~1:refs/heads/main"},
		"tags never move":                                      {"+HEAD~1:refs/tags/v1"},
		"never deletes a protected ref: refs/heads/main":       {":refs/heads/main"},
		"never deletes a protected ref: refs/heads/release/17": {":refs/heads/release/17"},
		"never deletes a protected ref: refs/tags/v1":          {":refs/tags/v1"},
	}
	f.MustGit(t, dir, sync, "push", "-q", "origin", "HEAD:refs/heads/side")
	for want, specs := range refused {
		out, err := git(append([]string{"push", "origin", "HEAD:refs/heads/fresh"}, specs...)...)
		if err == nil || !strings.Contains(out, want) {
			t.Errorf("%s: %v %s", want, err, out)
		}
		// The whole push is refused: the fresh branch did not land.
		if ls := f.MustGit(t, dir, sync, "ls-remote", "origin"); strings.Contains(ls, "refs/heads/fresh") {
			t.Errorf("%s: the rest of the push landed", want)
		}
	}
	f.MustGit(t, dir, sync, "push", "-q", "origin", ":refs/heads/side")
}
