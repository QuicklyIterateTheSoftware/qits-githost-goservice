package server_test

import (
	"os"
	"path/filepath"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/api/browse"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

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

// qits:system may use every API, the storage scheme included (owner ruling).
func TestQitsSystemUsesEveryAPI(t *testing.T) {
	f := startWithBrowse(t, nil)
	sync := f.system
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

	// The content reads, the REST API and DELETE too.
	if res, body := f.Request(t, "GET", "/git/"+repoID+"/blob/main/README.md", sync, ""); res.StatusCode != 200 || body != "# x\n" {
		t.Errorf("blob: %d %q", res.StatusCode, body)
	}
	if res, _ := f.Request(t, "GET", "/git/contract/contract-service/tree/main", sync, ""); res.StatusCode != 200 {
		t.Errorf("tree by name: %d", res.StatusCode)
	}
	if res, _ := f.Request(t, "GET", "/githost/api/repositories/"+repoID, sync, ""); res.StatusCode != 200 {
		t.Errorf("REST: %d", res.StatusCode)
	}
	if res, _ := f.Request(t, "DELETE", "/git/"+repoID, sync, ""); res.StatusCode != 204 {
		t.Errorf("DELETE: %d", res.StatusCode)
	}
	if testkit.Repo(t, f.Deps.Repos, repoID) != nil {
		t.Fatal("the repository is still there")
	}
}

// A made-up token kind opens nothing: roles decide.
func TestAGithostSyncKindWithoutRolesOpensNothing(t *testing.T) {
	f := startWithBrowse(t, nil)
	tok := f.Idp.Mint(t, nil, map[string]any{"context_kind": "githost-sync"})
	for _, path := range []string{"/git", "/git/" + repoID} {
		if res, _ := f.Request(t, "GET", path, tok, ""); res.StatusCode != 403 {
			t.Errorf("%s: %d", path, res.StatusCode)
		}
	}
}
