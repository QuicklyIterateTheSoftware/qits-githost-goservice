package api_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/api"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	projectID = "0190a5b0-0000-7000-8000-0000000000a1"
	repoID    = "0190a5b0-0000-7000-8000-0000000000b1"
	// orphanID has a bare and names, and no row.
	orphanID = "0190a5b0-0000-7000-8000-0000000000b2"
	// oldID is an id that is no UUID; it has a bare and no row.
	oldID = "old-repository"
	sha   = "0123456789abcdef0123456789abcdef01234567"
	code  = "no-such-repository"
)

// door is one request that reads a repository's directory.
type door struct{ method, path, body string }

// The doors that answer no-such-repository for a directory that is not
// there.
var apiDoors = []door{
	{"GET", "/githost/api/repositories/{id}", ""},
	{"GET", "/githost/api/repositories/{id}/tags", ""},
	{"GET", "/githost/api/repositories/{id}/tree", ""},
	{"GET", "/githost/api/repositories/{id}/file?rev=main&path=README.md", ""},
	{"GET", "/githost/api/repositories/{id}/raw?rev=main&path=README.md", ""},
	{"GET", "/githost/api/repositories/{id}/loc", ""},
	{"GET", "/githost/api/repositories/{id}/branches", ""},
	{"GET", "/githost/api/repositories/{id}/commits?branch=main", ""},
	{"GET", "/githost/api/repositories/{id}/commits/" + sha + "/changes", ""},
	{"GET", "/githost/api/repositories/{id}/commits/" + sha + "/diff?path=README.md", ""},
	{"GET", "/githost/api/repositories/{id}/commits/" + sha + "/submodule?path=x", ""},
	{"GET", "/githost/api/repositories/{id}/commits/" + sha + "/submodule/diff?path=x&file=y", ""},
	{"GET", "/githost/api/repositories/{id}/commit-subjects", ""},
	{"GET", "/githost/api/repositories/{id}/introductions?path=pacts/x.json", ""},
	{"POST", "/githost/api/repositories/{id}/merges", `{"target":"refs/heads/main","sources":["` + sha + `"],"expectedTargetSha":"` + sha + `"}`},
	{"POST", "/githost/api/repositories/{id}/tags", `{"name":"v1","sha":"` + sha + `"}`},
	{"POST", "/githost/api/repositories/{id}/commits", `{"ref":"refs/heads/main","message":"fix(qits-1): x","files":{"a":"b"},"expectedOld":"` + sha + `"}`},
	{"GET", "/githost/api/repositories/{id}/branches/main", ""},
	{"DELETE", "/githost/api/repositories/{id}/branches/side", ""},
	{"GET", "/githost/api/repositories/{id}/contains?commit=main&in=main", ""},
}

// The same of the catalogue, which reads the row first.
var rowDoors = []door{
	{"DELETE", "/githost/api/repositories/{id}/branches?branch=side", ""},
	{"PUT", "/githost/api/repositories/{id}/main-branch", `{"branch":"main"}`},
}

var adopt = door{"POST", "/githost/api/projects/" + projectID + "/repositories/adopt", `{"repositoryId":"` + orphanID + `","name":"orphan"}`}

// git's own doors say 404 with no code.
var gitDoors = []door{
	{"GET", "/git/{id}", ""},
	{"HEAD", "/git/{id}", ""},
	{"DELETE", "/git/{id}", ""},
	{"GET", "/git/{id}/names", ""},
	{"PUT", "/git/{id}/names", `{"projectId":"p","projectSlug":"s","names":[],"revision":9}`},
	{"GET", "/git/{id}/info/refs?service=git-upload-pack", ""},
	{"GET", "/git/{id}/info/refs?service=git-receive-pack", ""},
	{"POST", "/git/{id}/git-upload-pack", "0000"},
	{"POST", "/git/{id}/git-receive-pack", "0000"},
	{"GET", "/git/{id}/blob/main/README.md", ""},
	{"GET", "/git/{id}/tree/main", ""},
	{"GET", "/git/contract/app/info/refs?service=git-upload-pack", ""},
	{"GET", "/git/contract/app/info/refs?service=git-receive-pack", ""},
	{"POST", "/git/contract/app/git-upload-pack", "0000"},
	{"POST", "/git/contract/app/git-receive-pack", "0000"},
	{"GET", "/git/contract/app/blob/main/README.md", ""},
	{"GET", "/git/contract/app/tree/main", ""},
}

// Doors that never say that a repository without a directory is missing, and
// still read it: they too answer 500.
var otherDoors = []door{
	{"PUT", "/git/{id}", `{"defaultBranch":"main"}`},
	{"DELETE", "/githost/api/repositories/{id}", ""},
	{"GET", "/githost/api/repositories/{id}/sync-status", ""},
	{"POST", "/githost/api/repositories/{id}/backup-reset", `{"reason":"r"}`},
	{"DELETE", "/githost/api/projects/" + projectID + "/repositories", `{"confirm":"contract"}`},
}

// Doors that answer no-such-repository for a missing row and read no
// directory: the row is there, so they answer as ever.
var recordDoors = []door{
	{"GET", "/githost/api/repository-records/{id}", ""},
	{"GET", "/githost/api/projects/contract/repositories/app", ""},
	{"PUT", "/githost/api/repository-records/{id}/short-slug", `{"shortSlug":"abcd"}`},
	{"POST", "/githost/api/repositories/{id}/backup-sync", ""},
	{"GET", "/githost/api/repositories/{id}/backup-resets", ""},
	{"POST", "/githost/api/repositories/{id}/unarchive", ""},
	{"PATCH", "/githost/api/repositories/{id}", `{"name":"app"}`},
}

type host struct {
	*testkit.Env
	bearer string
	log    *testkit.Log
}

func start(t *testing.T) *host {
	t.Helper()
	env := testkit.Start(t, testkit.Options{Routes: api.Routes})
	// Nothing listens there: no door here comes so far as to ask it.
	url := "http://127.0.0.1:1/org/app.git"
	name, main := "app", "main"
	rows := &repositories.Rows{DB: env.Deps.DB}
	if _, err := rows.Upsert(t.Context(), repoID, repositories.Input{ProjectID: projectID, ProjectSlug: "contract",
		Name: &name, MainBranch: &main, BackupURL: &url, Names: []string{name}, NamesRevision: 1}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := env.Deps.Names.Apply(t.Context(), orphanID, projectID, "contract", []string{"orphan"}, 1); err != nil {
		t.Fatal(err)
	}
	env.Deps.Workspaces = noWorkspaces{}
	bearer := env.Idp.Mint(t, []string{"qits:system", "clients/" + testkit.StorageClient}, nil)
	return &host{env, bearer, env.KeepLog()}
}

type noWorkspaces struct{}

func (noWorkspaces) HasChildren(context.Context, string, string) (bool, error) { return false, nil }
func (noWorkspaces) Cleanable(context.Context, string, string) (bool, error)   { return true, nil }

func (h *host) ask(t *testing.T, d door, id string) (int, string) {
	t.Helper()
	h.log.Take()
	res, body := h.Request(t, d.method, strings.ReplaceAll(d.path, "{id}", id), h.bearer, d.body)
	return res.StatusCode, body
}

// broken holds a door to a 500 that says nothing, and to a log line that
// names the repository and the cause.
func (h *host) broken(t *testing.T, d door, id, cause string) {
	t.Helper()
	status, body := h.ask(t, d, id)
	if status != 500 || body != "" {
		t.Errorf("%s %s: %d %q, want an empty 500", d.method, d.path, status, body)
	}
	if log := h.log.Take(); !strings.Contains(log, "level=ERROR") || !strings.Contains(log, id) || !strings.Contains(log, cause) {
		t.Errorf("%s %s logged %q, want %s and %q", d.method, d.path, log, id, cause)
	}
}

func (h *host) absent(t *testing.T, d door, id, want string) {
	t.Helper()
	if status, body := h.ask(t, d, id); status != 404 || !strings.Contains(body, want) {
		t.Errorf("%s %s: %d %q, want 404 %s", d.method, d.path, status, body, want)
	}
}

func TestADirectoryThatIsNotThere(t *testing.T) {
	h := start(t)
	for _, d := range append(append([]door{}, apiDoors...), rowDoors...) {
		h.absent(t, d, repoID, `"error":"`+code+`"`)
	}
	h.absent(t, adopt, orphanID, `"error":"`+code+`"`)
	for _, d := range gitDoors {
		h.absent(t, d, repoID, "")
	}
}

func TestADirectoryThatCannotBeRead(t *testing.T) {
	h := start(t)
	repos := h.Deps.Repos
	for _, id := range []string{repoID, orphanID, oldID} {
		if _, err := repos.Create(t.Context(), id, "main"); err != nil {
			t.Fatal(err)
		}
	}
	doors := append(append([]door{}, apiDoors...), rowDoors...)
	doors = append(append(doors, gitDoors...), otherDoors...)
	const loop = "too many levels of symbolic links"
	all := func(t *testing.T, cause string) {
		t.Helper()
		for _, d := range doors {
			h.broken(t, d, repoID, cause)
		}
		h.broken(t, adopt, orphanID, cause)
		for _, d := range recordDoors {
			if status, body := h.ask(t, d, repoID); status >= 300 {
				t.Errorf("%s %s: %d %s", d.method, d.path, status, body)
			}
		}
		// A name leads to the id, or to a directory that may be the one meant.
		h.broken(t, door{"GET", "/githost/api/repositories/app/branches?project=contract", ""}, "", cause)
		h.broken(t, door{"GET", "/githost/api/repositories/{id}/branches", ""}, oldID, cause)
	}
	t.Run("an I/O error", func(t *testing.T) {
		for _, id := range []string{repoID, orphanID, oldID} {
			defer testkit.Unreadable(t, repos, id)()
		}
		all(t, loop)
		// A token bound to another repository learns nothing of it.
		bound := h.Idp.Mint(t, []string{"qits:repo-read"}, map[string]any{"project": "contract", "repository": orphanID})
		for _, path := range []string{"/git/contract/app/info/refs?service=git-upload-pack", "/git/contract/app/tree/main"} {
			if res, body := h.Request(t, "GET", path, bound, ""); res.StatusCode != 403 {
				t.Errorf("a bound token on %s: %d %s", path, res.StatusCode, body)
			}
		}
	})
	// The bare is there and git would answer 404 for it.
	t.Run("no repository in the directory", func(t *testing.T) {
		for _, id := range []string{repoID, orphanID, oldID} {
			objects := repos.Path(id) + "/objects"
			if err := os.Rename(objects, objects+".aside"); err != nil {
				t.Fatal(err)
			}
			defer os.Rename(objects+".aside", objects)
		}
		all(t, "no such file or directory")
	})
	// The volume is not mounted: no repository is known to be missing.
	t.Run("no storage root", func(t *testing.T) {
		if err := os.Rename(repos.Root, repos.Root+".aside"); err != nil {
			t.Fatal(err)
		}
		defer os.Rename(repos.Root+".aside", repos.Root)
		all(t, "no such file or directory")
	})
	// Nothing was deleted or written meanwhile.
	for _, d := range []door{{"GET", "/git/{id}", ""}, {"GET", "/githost/api/repositories/{id}/branches", ""}} {
		if status, body := h.ask(t, d, repoID); status != 200 {
			t.Errorf("%s %s afterwards: %d %s", d.method, d.path, status, body)
		}
	}
}

// A repository that cannot be read stays in every listing, marked, and the
// others are listed as ever. The log names it once, however often they are
// asked (qits-4760).
func TestTheListingsKeepWhatCannotBeRead(t *testing.T) {
	h := start(t)
	repos := h.Deps.Repos
	for _, id := range []string{repoID, orphanID, oldID} {
		if _, err := repos.Create(t.Context(), id, "main"); err != nil {
			t.Fatal(err)
		}
	}
	empty := func(id string) string {
		return `{"repositoryId":"` + id + `","repository":null,"projectSlug":null,"commitSha":null,"status":"EMPTY","languages":[]}`
	}
	lists := func(t *testing.T, git, mark, loc string) {
		t.Helper()
		for path, want := range map[string]string{
			"/git": `{"repositories":["` + repoID + `","` + orphanID + `","` + oldID + `"]` + git + `}`,
			"/githost/api/repositories": `{"repositories":[{"id":"` + repoID + `","protectDefaultBranch":false` + mark + `},` +
				`{"id":"` + orphanID + `","protectDefaultBranch":false},{"id":"` + oldID + `","protectDefaultBranch":false}]}`,
			"/githost/api/loc":                        `{"entries":[{"repositoryId":"` + repoID + `","repository":"app","projectSlug":"contract",` + loc + `},` + empty(orphanID) + `,` + empty(oldID) + `]}`,
			"/githost/api/loc?repositoryId=" + repoID: `{"entries":[{"repositoryId":"` + repoID + `","repository":"app","projectSlug":"contract",` + loc + `}]}`,
		} {
			if res, body := h.Request(t, "GET", path, h.bearer, ""); res.StatusCode != 200 || body != want+"\n" {
				t.Errorf("GET %s: %d %s want %s", path, res.StatusCode, body, want)
			}
		}
	}
	readable := func(t *testing.T) { t.Helper(); lists(t, "", "", `"commitSha":null,"status":"EMPTY","languages":[]`) }
	readable(t)
	if log := h.log.Take(); strings.Contains(log, "cannot be read") {
		t.Errorf("logged %s", log)
	}

	restore := testkit.Unreadable(t, repos, repoID)
	git, mark := `,"unreadable":["`+repoID+`"]`, `,"unreadable":true`
	lists(t, git, mark, `"commitSha":null,"status":"UNREADABLE","languages":[]`)
	// The newest stored count is still the best answer.
	languages := `"languages":[{"language":"Go","category":"CODE","mainLines":3,"testLines":0}]`
	if _, err := h.Deps.DB.Exec(t.Context(), "insert into repository_loc (repository_id, commit_sha, payload, computed_at) values ($1, $2, $3, now())",
		repoID, sha, `{"commitSha":"`+sha+`",`+languages+`}`); err != nil {
		t.Fatal(err)
	}
	lists(t, git, mark, `"commitSha":"`+sha+`","status":"UNREADABLE",`+languages)
	log := h.log.Take()
	if strings.Count(log, "level=ERROR") != 1 || !strings.Contains(log, repoID) || !strings.Contains(log, "too many levels of symbolic links") {
		t.Errorf("logged %s", log)
	}

	restore()
	readable(t)
}
