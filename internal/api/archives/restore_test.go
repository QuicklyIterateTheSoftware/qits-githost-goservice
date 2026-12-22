package archives_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/api/archives"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/archive"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

const (
	restoreWrapperID = "0190a5b0-0000-7000-8000-00000000000w"
	forgeHost        = "https://forge.test/"
	wrapperTwin      = forgeHost + "org/qits-qits.git"
	restorePath      = "/githost/api/projects/" + project + "/repositories/restore"
	forgeSecret      = "s3cr3t-forge-token-77"
)

// rewriting is the forge's own TwinSource (archive.ForgeTwins, the real git
// plumbing and credential) with the twin's https://forge.test/ url pointed
// at the test forge, which speaks plain http.
type rewriting struct {
	inner archive.TwinSource
	to    string
	mu    sync.Mutex
	urls  []string
}

func (r *rewriting) local(u string) string {
	r.mu.Lock()
	r.urls = append(r.urls, u)
	r.mu.Unlock()
	return strings.Replace(u, forgeHost, r.to, 1)
}

func (r *rewriting) Probe(ctx context.Context, projectID, u string) (string, []string, error) {
	return r.inner.Probe(ctx, projectID, r.local(u))
}

func (r *rewriting) Fetch(ctx context.Context, projectID, gitDir, u string) error {
	return r.inner.Fetch(ctx, projectID, gitDir, r.local(u))
}

// forgeRenamer renames a twin on the test forge as GitHub renames one: the
// repository moves, and a twin already at the name is left alone.
type forgeRenamer struct {
	forge *testkit.Forge
	calls []string
	fail  error
}

func (r *forgeRenamer) Rename(_ context.Context, _, current, newName string) (string, error) {
	r.calls = append(r.calls, current+" -> "+newName)
	if r.fail != nil {
		return "", r.fail
	}
	dir, base := current[:strings.LastIndexByte(current, '/')+1], wrapper.Base(current)
	renamed := dir + newName + ".git"
	if base == newName+".git" {
		return renamed, nil
	}
	from := filepath.Join(r.forge.Dir, filepath.FromSlash(strings.TrimPrefix(current, forgeHost)))
	to := filepath.Join(r.forge.Dir, filepath.FromSlash(strings.TrimPrefix(renamed, forgeHost)))
	if err := os.Rename(from, to); err != nil {
		return "", err
	}
	return renamed, nil
}

type restoreKit struct {
	env     *testkit.Env
	forge   *testkit.Forge
	twins   *rewriting
	renamer *forgeRenamer
	admin   string
}

func startRestore(t *testing.T, backups bool) *restoreKit {
	t.Helper()
	k := &restoreKit{forge: testkit.StartForge(t, "bot", forgeSecret)}
	k.renamer = &forgeRenamer{forge: k.forge}
	register := func(mux app.Mux, d *app.Deps) {
		k.twins = &rewriting{inner: &archive.ForgeTwins{Git: d.Forge}, to: k.forge.URL + "/"}
		archives.RegisterWith(archive.Peers{
			Deployments: clearDeployments{}, Releases: &clearReleases{}, Blockers: clearBlockers{},
			Artifacts: &fakeArtifacts{}, BackupRenamer: k.renamer, Twins: k.twins,
		})(mux, d)
	}
	k.env = testkit.Start(t, testkit.Options{Routes: []server.Routes{register},
		Config: func(c *config.Config) { c.Backup.Enabled = backups }})
	// The credential the sign-in terminal leaves.
	line := strings.Replace(k.forge.URL, "http://", "http://bot:"+forgeSecret+"@", 1) + "\n"
	if err := os.WriteFile(k.env.Deps.Forge.Credentials, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r, err := k.env.Deps.Repos.Create(ctx, restoreWrapperID, "main")
	if err != nil {
		t.Fatal(err)
	}
	testkit.SetRef(t, r, "refs/heads/main", testkit.Commit(t, r, "", testkit.Text(map[string]string{wrapper.GitmodulesPath: ""}), nil, "chore(platform): start\n"))
	name := "qits-qits"
	if _, err := k.rows().Upsert(ctx, restoreWrapperID, repositories.Input{ProjectID: project, ProjectSlug: "qits",
		Name: &name, MainBranch: ptr("main"), Archetype: ptr("PROJECT"), BackupURL: ptr(wrapperTwin),
		Names: []string{name}, NamesRevision: 1}); err != nil {
		t.Fatal(err)
	}
	k.admin = k.env.Idp.Mint(t, []string{"qits:admin"}, nil)
	return k
}

func ptr(s string) *string { return &s }

func (k *restoreKit) rows() *repositories.Rows {
	return &repositories.Rows{DB: k.env.Deps.DB, PublicURL: testkit.PublicURL}
}

// twin makes a twin on the forge at org/<name>.git: main with two commits,
// a side branch, a release tag, HEAD on head.
func (k *restoreKit) twin(t *testing.T, name, head string) map[string]string {
	t.Helper()
	path := "org/" + name + ".git"
	k.forge.Create(t, path)
	r := k.forge.Repo(t, path)
	c1 := testkit.Commit(t, r, "", testkit.Text(map[string]string{"README.md": "# " + name + "\n"}), nil, "feat(qits-1): one\n")
	c2 := testkit.Commit(t, r, c1, testkit.Text(map[string]string{"README.md": "# " + name + "\n\ntwo\n"}), nil, "no accepted form at all\n")
	side := testkit.Commit(t, r, c1, testkit.Text(map[string]string{"side.txt": "side\n"}), nil, "wip\n")
	refs := map[string]string{"refs/heads/" + head: c2, "refs/heads/feature/side": side, "refs/tags/2026.101.120000": c1}
	for ref, sha := range refs {
		testkit.SetRef(t, r, ref, sha)
	}
	if _, err := r.Run(context.Background(), nil, "symbolic-ref", "HEAD", "refs/heads/"+head); err != nil {
		t.Fatal(err)
	}
	return refs
}

func (k *restoreKit) post(t *testing.T, bearer, body string, want int, code string) restored {
	t.Helper()
	res, raw := k.env.Request(t, "POST", restorePath, bearer, body)
	if res.StatusCode != want {
		t.Fatalf("restore %s: %d, want %d: %s", body, res.StatusCode, want, raw)
	}
	var out restored
	_ = json.Unmarshal([]byte(raw), &out)
	if out.Error != code {
		t.Fatalf("restore %s: error %q, want %q: %s", body, out.Error, code, raw)
	}
	out.raw = raw
	return out
}

type restored struct {
	Repository repositories.Repository `json:"repository"`
	ProjectID  string                  `json:"projectId"`
	Error      string                  `json:"error"`
	Detail     string                  `json:"detail"`
	raw        string
}

// refsOf lists a bare's refs, ref -> sha.
func refsOf(t *testing.T, k *restoreKit, id string) map[string]string {
	t.Helper()
	out, err := testkit.Repo(t, k.env.Deps.Repos, id).ForEachRef(context.Background(), "--format=%(refname) %(objectname)")
	if err != nil {
		t.Fatal(err)
	}
	refs := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if ref, sha, ok := strings.Cut(line, " "); ok {
			refs[ref] = sha
		}
	}
	return refs
}

func (k *restoreKit) bares(t *testing.T) int {
	t.Helper()
	ids, _, err := k.env.Deps.Repos.List()
	if err != nil {
		t.Fatal(err)
	}
	return len(ids)
}

// A deleted repository comes back from its twin as archived_<name>: every
// branch and tag, the twin's HEAD branch as main, the twin renamed, one
// RepositoryArchived and nothing else announced, the wrapper untouched.
func TestRestoreBringsADeletedRepositoryBackIntoTheArchive(t *testing.T) {
	k := startRestore(t, true)
	want := k.twin(t, "qits-maintenance-service", "main")
	wrapperTip, _ := wrapper.Tip(context.Background(), testkit.Repo(t, k.env.Deps.Repos, restoreWrapperID), "main")
	k.env.Bus.Take()

	got := k.post(t, k.admin, `{"name":"qits-maintenance-service","component":"qits-maintenance","archetype":"service"}`, http.StatusCreated, "")
	rep := got.Repository
	if got.ProjectID != project || rep.Name == nil || *rep.Name != "archived_qits-maintenance-service" || !rep.Archived ||
		rep.ArchivedAt == nil || rep.MainBranch == nil || *rep.MainBranch != "main" ||
		rep.Component == nil || *rep.Component != "qits-maintenance" || rep.Archetype == nil || *rep.Archetype != "SERVICE" ||
		rep.BackupURL == nil || *rep.BackupURL != forgeHost+"org/archived_qits-maintenance-service.git" || rep.ID == "" {
		t.Fatalf("restored row: %s", got.raw)
	}
	if refs := refsOf(t, k, rep.ID); len(refs) != len(want) {
		t.Fatalf("refs %v, want %v", refs, want)
	} else {
		for ref, sha := range want {
			if refs[ref] != sha {
				t.Fatalf("%s at %q, want %s", ref, refs[ref], sha)
			}
		}
	}
	if head, _ := testkit.Repo(t, k.env.Deps.Repos, rep.ID).DefaultBranch(context.Background()); head != "main" {
		t.Fatalf("HEAD names %q", head)
	}
	if len(k.renamer.calls) != 1 || k.renamer.calls[0] != forgeHost+"org/qits-maintenance-service.git -> archived_qits-maintenance-service" {
		t.Fatalf("renames: %v", k.renamer.calls)
	}
	evs := k.env.Bus.Take()
	if len(evs) != 1 || evs[0].Name != archive.ArchivedEvent {
		t.Fatalf("events: %+v", evs)
	}
	var payload map[string]any
	raw, _ := json.Marshal(evs[0].Payload)
	_ = json.Unmarshal(raw, &payload)
	if payload["projectId"] != "qits" || payload["repositoryId"] != rep.ID || payload["oldName"] != "qits-maintenance-service" ||
		payload["newName"] != "archived_qits-maintenance-service" || !strings.HasSuffix(payload["archivedAt"].(string), "Z") || len(payload) != 5 {
		t.Fatalf("RepositoryArchived payload: %v", payload)
	}
	if tip, _ := wrapper.Tip(context.Background(), testkit.Repo(t, k.env.Deps.Repos, restoreWrapperID), "main"); tip != wrapperTip {
		t.Fatal("the wrapper moved")
	}
	if id, ok, _ := k.env.Deps.Names.Resolve(context.Background(), project, "archived_qits-maintenance-service"); !ok || id != rep.ID {
		t.Fatalf("the archived name resolves to %q %v", id, ok)
	}

	// Again: the row as it stands, nothing fetched, renamed or announced.
	bares := k.bares(t)
	again := k.post(t, k.admin, `{"name":"qits-maintenance-service"}`, http.StatusOK, "")
	if again.Repository.ID != rep.ID || !again.Repository.Archived || k.bares(t) != bares || len(k.renamer.calls) != 1 || len(k.env.Bus.Take()) != 0 {
		t.Fatalf("a second restore did something: %s", again.raw)
	}
}

// A twin an earlier archive already renamed is found as archived_<name>;
// its HEAD branch becomes main, and the twin is not renamed again.
func TestRestoreFindsATwinAlreadyRenamed(t *testing.T) {
	k := startRestore(t, true)
	k.twin(t, "qits-egress-service", "trunk")
	if err := os.Rename(filepath.Join(k.forge.Dir, "org", "qits-egress-service.git"), filepath.Join(k.forge.Dir, "org", "archived_qits-egress-service.git")); err != nil {
		t.Fatal(err)
	}
	desk := k.env.Idp.Mint(t, []string{"qits:desk", "qits:agent"}, map[string]any{"project": project})
	got := k.post(t, desk, `{"name":"qits-egress-service"}`, http.StatusCreated, "")
	rep := got.Repository
	if *rep.Name != "archived_qits-egress-service" || *rep.MainBranch != "trunk" || rep.Component != nil || rep.Archetype != nil ||
		*rep.BackupURL != forgeHost+"org/archived_qits-egress-service.git" {
		t.Fatalf("restored row: %s", got.raw)
	}
	if head, _ := testkit.Repo(t, k.env.Deps.Repos, rep.ID).DefaultBranch(context.Background()); head != "trunk" {
		t.Fatalf("HEAD names %q", head)
	}
	if len(k.twins.urls) < 2 || k.twins.urls[0] != forgeHost+"org/qits-egress-service.git" || k.twins.urls[1] != forgeHost+"org/archived_qits-egress-service.git" {
		t.Fatalf("tried %v", k.twins.urls)
	}
	if _, err := os.Stat(filepath.Join(k.forge.Dir, "org", "archived_qits-egress-service.git")); err != nil {
		t.Fatal("the twin moved")
	}
}

// A given url is read as adopt reads one: on the wrapper's forge.
func TestRestoreFromAGivenURL(t *testing.T) {
	k := startRestore(t, true)
	k.twin(t, "qits-certificates-legacy", "main")
	got := k.post(t, k.admin, `{"name":"qits-certificates-service","url":"../qits-certificates-legacy.git"}`, http.StatusCreated, "")
	if *got.Repository.Name != "archived_qits-certificates-service" ||
		*got.Repository.BackupURL != forgeHost+"org/archived_qits-certificates-service.git" {
		t.Fatalf("restored row: %s", got.raw)
	}
	k.post(t, k.admin, `{"name":"qits-other-service","url":"https://elsewhere.test/org/qits-other-service.git"}`, http.StatusBadRequest, "backup-url-refused")
	k.post(t, k.admin, `{"name":"qits-other-service","url":"../../climb/qits-other-service.git"}`, http.StatusBadRequest, "backup-url-refused")
}

// The refusals write nothing: no bare, no row, no rename, no event.
func TestRestoreRefusals(t *testing.T) {
	k := startRestore(t, true)
	ctx := context.Background()
	live := "0190a5b0-0000-7000-8000-0000000000c1"
	if _, err := k.rows().Upsert(ctx, live, repositories.Input{ProjectID: project, ProjectSlug: "qits", Name: ptr("qits-ci-service"),
		MainBranch: ptr("main"), Names: []string{"qits-ci-service"}, NamesRevision: 1}); err != nil {
		t.Fatal(err)
	}
	k.twin(t, "qits-ci-service", "main")
	bares := k.bares(t)
	k.env.Bus.Take()

	raw := k.post(t, k.admin, `{"name":"qits-ci-service"}`, http.StatusConflict, "still-present")
	if !strings.Contains(raw.Detail, "archive it instead") {
		t.Fatal(raw.raw)
	}
	nothing := k.post(t, k.admin, `{"name":"qits-nothing-service"}`, http.StatusNotFound, "no-twin")
	for _, u := range []string{forgeHost + "org/qits-nothing-service.git", forgeHost + "org/archived_qits-nothing-service.git"} {
		if !strings.Contains(nothing.Detail, u) {
			t.Fatalf("%s not named: %s", u, nothing.raw)
		}
	}
	for _, body := range []string{``, `[]`, `{bad`, `{}`, `{"name":""}`, `{"name":"archived_qits-ci-service"}`, `{"name":"has_underscore"}`,
		`{"name":"-dash"}`, `{"name":"a/b"}`, `{"name":"qits-x","component":"a/b"}`, `{"name":"qits-x","archetype":"NOPE"}`,
		`{"name":"qits-x","archetype":"PROJECT"}`} {
		k.post(t, k.admin, body, http.StatusBadRequest, "bad-request")
	}
	k.post(t, k.admin, `{"name":"qits-agent-config"}`, http.StatusBadRequest, "reserved-name")
	k.post(t, k.admin, `{"name":"qits-qits"}`, http.StatusBadRequest, "reserved-name")
	if res, raw := k.env.Request(t, "POST", "/githost/api/projects/nobody/repositories/restore", k.admin, `{"name":"qits-x"}`); res.StatusCode != 404 ||
		!strings.Contains(raw, "no-such-project") {
		t.Fatalf("%d %s", res.StatusCode, raw)
	}

	// Who may: the archive's people and qits:system; never an agent, nor a
	// desk of another project.
	for _, bearer := range []string{k.env.Idp.Mint(t, []string{"qits:agent"}, nil), k.env.Idp.Mint(t, []string{"qits:admin-agent-x"}, nil)} {
		k.post(t, bearer, `{"name":"qits-ci-service"}`, http.StatusForbidden, "")
	}
	k.post(t, k.env.Idp.Mint(t, []string{"qits:desk", "qits:agent"}, map[string]any{"project": "another"}), `{"name":"qits-x"}`, http.StatusForbidden, "forbidden")
	k.post(t, "", `{"name":"qits-x"}`, http.StatusUnauthorized, "")
	for _, role := range []string{"qits:system", "qits:admin-agent", "qits:desk-admin"} {
		k.post(t, k.env.Idp.Mint(t, []string{role}, nil), `{"name":"qits-ci-service"}`, http.StatusConflict, "still-present")
	}

	if k.bares(t) != bares || len(k.renamer.calls) != 0 || len(k.env.Bus.Take()) != 0 {
		t.Fatal("a refused restore wrote something")
	}
	if _, ok, _ := k.env.Deps.Names.Resolve(ctx, project, "archived_qits-nothing-service"); ok {
		t.Fatal("a row was written")
	}
}

// A fetch or a rename that fails removes the bare again and writes no row.
func TestRestoreFailuresLeaveNothingBehind(t *testing.T) {
	k := startRestore(t, true)
	k.twin(t, "qits-maintenance-service", "main")
	bares := k.bares(t)

	k.renamer.fail = errors.New("injected: GitHub is down")
	k.post(t, k.admin, `{"name":"qits-maintenance-service"}`, http.StatusBadGateway, "backup-twin-rename-failed")
	k.renamer.fail = nil
	k.forge.FailFetches()
	k.post(t, k.admin, `{"name":"qits-maintenance-service"}`, http.StatusBadGateway, "twin-fetch-failed")

	if k.bares(t) != bares || len(k.env.Bus.Take()) != 0 {
		t.Fatal("a failed restore left a bare or announced")
	}
	if _, ok, _ := k.env.Deps.Names.Resolve(context.Background(), project, "archived_qits-maintenance-service"); ok {
		t.Fatal("a failed restore wrote a row")
	}
	if _, err := os.Stat(filepath.Join(k.forge.Dir, "org", "qits-maintenance-service.git")); err != nil {
		t.Fatal("a failed restore renamed the twin")
	}
}

// With backups off there is no twin to read.
func TestRestoreWithBackupsOff(t *testing.T) {
	k := startRestore(t, false)
	k.twin(t, "qits-maintenance-service", "main")
	k.post(t, k.admin, `{"name":"qits-maintenance-service"}`, http.StatusConflict, "backups-disabled")
}
