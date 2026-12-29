package archive_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/archive"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

func TestMain(m *testing.M) { testkit.Main(m) }

type fakeDeployments struct {
	res   archive.DeploymentActiveResult
	err   error
	asked []string // <project slug>/<repository>
}

func (f *fakeDeployments) Check(_ context.Context, project, repository string) (archive.DeploymentActiveResult, error) {
	f.asked = append(f.asked, project+"/"+repository)
	return f.res, f.err
}

// fakeReleases answers like qits-release for the archive flow. reqs and
// listErr answer every repository; OpenRequest records each branch into one
// open request per repository (state settable with setState, PENDING by
// default), which ListRequests answers for that repository alone, with the
// branches as BRANCH sources. listErrFor fails the listing of one repository.
type fakeReleases struct {
	mu         sync.Mutex
	reqs       []archive.ReleaseRequestSummary
	listErr    error
	listErrFor map[string]error
	opened     archive.OpenedReleaseRequest
	openErr    error
	openCalls  []string
	listed     []string // the repositories ListRequests was asked for
	recorded   map[string]*archive.ReleaseRequestSummary
}

func (f *fakeReleases) ListRequests(_ context.Context, repoID string) ([]archive.ReleaseRequestSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listed = append(f.listed, repoID)
	if f.listErr != nil {
		return nil, f.listErr
	}
	if err := f.listErrFor[repoID]; err != nil {
		return nil, err
	}
	out := slices.Clone(f.reqs)
	if r := f.recorded[repoID]; r != nil {
		c := *r
		c.Sources = slices.Clone(r.Sources)
		out = append(out, c)
	}
	return out, nil
}

func (f *fakeReleases) OpenRequest(_ context.Context, repoID, branch string) (archive.OpenedReleaseRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.openCalls = append(f.openCalls, repoID+":"+branch)
	if f.openErr != nil {
		return archive.OpenedReleaseRequest{}, f.openErr
	}
	opened := f.opened
	if opened.QualifiedID == "" {
		opened = archive.OpenedReleaseRequest{QualifiedID: "qqit-rr-1"}
	}
	if f.recorded == nil {
		f.recorded = map[string]*archive.ReleaseRequestSummary{}
	}
	r := f.recorded[repoID]
	if r == nil {
		r = &archive.ReleaseRequestSummary{QualifiedID: opened.QualifiedID, State: "PENDING"}
		f.recorded[repoID] = r
	}
	src := archive.ReleaseRequestSource{Kind: "BRANCH", Name: branch}
	if !slices.Contains(r.Sources, src) {
		r.Sources = append(r.Sources, src)
	}
	return opened, nil
}

// record seeds the open request of repoID, as if opened before the test.
func (f *fakeReleases) record(repoID string, r archive.ReleaseRequestSummary) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.recorded == nil {
		f.recorded = map[string]*archive.ReleaseRequestSummary{}
	}
	f.recorded[repoID] = &r
}

func (f *fakeReleases) setState(repoID, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.recorded[repoID].State = state
}

type fakeBlockers struct {
	res archive.ArchiveBlockersResult
	err error
}

func (f *fakeBlockers) Check(context.Context, string) (archive.ArchiveBlockersResult, error) {
	return f.res, f.err
}

type fakeArtifacts struct {
	removed int
	err     error
	calls   []string
}

func (f *fakeArtifacts) Purge(_ context.Context, app, project, repo string) (int, error) {
	f.calls = append(f.calls, app+"/"+project+"/"+repo)
	return f.removed, f.err
}

type fakeRenamer struct {
	err   error
	calls []string
}

func (f *fakeRenamer) Rename(_ context.Context, _, currentURL, newName string) (string, error) {
	f.calls = append(f.calls, currentURL+"->"+newName)
	if f.err != nil {
		return "", f.err
	}
	owner, _, hasGit, ok := archive.ParseGitHubHTTPS(currentURL)
	if !ok {
		return currentURL, nil
	}
	suffix := ""
	if hasGit {
		suffix = ".git"
	}
	return "https://github.com/" + owner + "/" + newName + suffix, nil
}

type harness struct {
	t           *testing.T
	rows        *repositories.Rows
	names       *names.Index
	repos       *gitrepo.Store
	bus         *testkit.Bus
	deployments *fakeDeployments
	releases    *fakeReleases
	blockers    *fakeBlockers
	artifacts   *fakeArtifacts
	renamer     *fakeRenamer
	svc         *archive.Service
	now         time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	pool := testkit.Database(t)
	repos, err := gitrepo.NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	bus := &testkit.Bus{}
	idx := &names.Index{DB: pool}
	rows := &repositories.Rows{DB: pool, PublicURL: "https://githost.test"}
	ann := &events.Announcer{Bus: bus, Slugs: idx}
	h := &harness{
		t:           t,
		rows:        rows,
		names:       idx,
		repos:       repos,
		bus:         bus,
		deployments: &fakeDeployments{},
		releases:    &fakeReleases{},
		blockers:    &fakeBlockers{},
		artifacts:   &fakeArtifacts{removed: 3},
		renamer:     &fakeRenamer{},
		now:         time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC),
	}
	h.svc = &archive.Service{
		Rows:          rows,
		Names:         idx,
		Repos:         repos,
		Writer:        &wrapper.Writer{Ident: wrapper.Ident{Name: "qits", Email: "qits@local"}, Announcer: ann},
		Announcer:     ann,
		Deployments:   h.deployments,
		Releases:      h.releases,
		Blockers:      h.blockers,
		Artifacts:     h.artifacts,
		BackupRenamer: h.renamer,
		Now:           func() time.Time { return h.now },
	}
	return h
}

func (h *harness) seedRepo(id, projectID, slug, name, archetype string, files map[string]string, backupURL *string) repositories.Repository {
	h.t.Helper()
	ctx := context.Background()
	r, err := h.repos.Create(ctx, id, "main")
	if err != nil {
		h.t.Fatal(err)
	}
	if len(files) == 0 {
		files = map[string]string{"README.md": "# " + name + "\n"}
	}
	c := testkit.Commit(h.t, r, "", testkit.Text(files), nil, "chore(platform): seed\n")
	testkit.SetRef(h.t, r, "refs/heads/main", c)
	in := repositories.Input{
		ProjectID:     projectID,
		ProjectSlug:   slug,
		Name:          ptr(name),
		MainBranch:    ptr("main"),
		Archetype:     ptr(archetype),
		BackupURL:     backupURL,
		Names:         []string{name},
		NamesRevision: 1,
	}
	if _, err := h.rows.Upsert(ctx, id, in); err != nil {
		h.t.Fatal(err)
	}
	row, err := h.rows.Get(ctx, id)
	if err != nil {
		h.t.Fatal(err)
	}
	return row
}

func (h *harness) seedWrapper(id, projectID, slug, name, gitmodules string, gitlinks map[string]string) repositories.Repository {
	h.t.Helper()
	ctx := context.Background()
	r, err := h.repos.Create(ctx, id, "main")
	if err != nil {
		h.t.Fatal(err)
	}
	c := testkit.Commit(h.t, r, "", testkit.Text(map[string]string{".gitmodules": gitmodules}), gitlinks, "chore(platform): seed wrapper\n")
	testkit.SetRef(h.t, r, "refs/heads/main", c)
	in := repositories.Input{
		ProjectID:     projectID,
		ProjectSlug:   slug,
		Name:          ptr(name),
		MainBranch:    ptr("main"),
		Archetype:     ptr(apigen.RepositoryArchetypeProject.String()),
		Names:         []string{name},
		NamesRevision: 1,
	}
	if _, err := h.rows.Upsert(ctx, id, in); err != nil {
		h.t.Fatal(err)
	}
	row, err := h.rows.Get(ctx, id)
	if err != nil {
		h.t.Fatal(err)
	}
	return row
}

func ptr(s string) *string { return &s }

// The repository of the retired archetype AGENT_CONFIG is archived like any
// other, and the archive can be undone under its old name (qits-5845).
func TestArchiveAndUnarchiveTheAgentConfigRepository(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	const name = "qits-agent-config"
	h.seedWrapper("w1", "p1", "qits", "qits-qits", "", nil)
	repo := h.seedRepo("ac1", "p1", "qits", name, apigen.RepositoryArchetypeAgentConfig.String(), map[string]string{"memory/MEMORY.md": "# notes\n"}, nil)
	tip, err := testkit.Repo(t, h.repos, "ac1").RefSHA(ctx, "refs/heads/main")
	if err != nil || tip == "" {
		t.Fatalf("%q %v", tip, err)
	}

	ans, err := h.svc.Archive(ctx, repo, false)
	if err != nil || ans.Outcome != apigen.RepositoryArchiveOutcomeArchived || *ans.Name != "archived_"+name || ans.Branch != nil {
		t.Fatalf("archive: %+v %v", ans, err)
	}
	archived, err := h.rows.Get(ctx, "ac1")
	if err != nil || !archived.Archived || *archived.Archetype != "AGENT_CONFIG" {
		t.Fatalf("%+v %v", archived, err)
	}
	if len(h.releases.openCalls) != 0 {
		t.Fatalf("the wrapper does not declare it: %v", h.releases.openCalls)
	}
	if now, err := testkit.Repo(t, h.repos, "ac1").RefSHA(ctx, "refs/heads/main"); err != nil || now != tip {
		t.Fatalf("the commits stay: %q %v", now, err)
	}

	ans, err = h.svc.Unarchive(ctx, archived)
	if err != nil || ans.Outcome != apigen.RepositoryArchiveOutcomeUnarchived || *ans.Name != name {
		t.Fatalf("unarchive: %+v %v", ans, err)
	}
	if id, ok, _ := h.names.Resolve(ctx, "p1", name); !ok || id != "ac1" {
		t.Fatalf("the old name leads to %q %v", id, ok)
	}
}

func TestArchiveHappyPathAndUnarchive(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	const projectID = "p1"
	const repoID = "r1"
	const wrapperID = "w1"
	const subPath = "components/qits-foo/qits-foo-service"

	repo := h.seedRepo(repoID, projectID, "qits", "qits-foo-service", "SERVICE",
		map[string]string{".config/qits/deployments.yml": "host: foo\n"},
		ptr("https://github.com/org/qits-foo-service.git"))
	repoTip, _ := testkit.Repo(t, h.repos, repoID).RefSHA(ctx, "refs/heads/main")
	gm := "[submodule \"qits-foo-service\"]\n\tpath = " + subPath + "\n\turl = ../qits-foo-service.git\n\tbranch = main\n"
	h.seedWrapper(wrapperID, projectID, "qits", "qits-qits", gm, map[string]string{subPath: repoTip})
	h.bus.Take()

	ans, err := h.svc.Archive(ctx, repo, true)
	if err != nil {
		t.Fatalf("Archive failed: %v", err)
	}
	if !slices.Equal(h.deployments.asked, []string{"qits/qits-foo-service"}) {
		t.Fatalf("the deployments are asked for the project's repository: %v", h.deployments.asked)
	}
	if ans.Outcome != apigen.RepositoryArchiveOutcomeArchived || !ans.Archived || *ans.PreviousName != "qits-foo-service" || *ans.Name != "archived_qits-foo-service" ||
		!ans.Purged || ans.RemovedPackages == nil || *ans.RemovedPackages != 3 ||
		ans.Branch == nil || *ans.Branch != "archive/qits-foo-service" || ans.Commit == nil || *ans.Commit == "" ||
		ans.QualifiedID == nil || *ans.QualifiedID != "qqit-rr-1" {
		t.Fatalf("unexpected answer: %+v", ans)
	}
	if !slices.Equal(h.artifacts.calls, []string{"qits-foo/qits/qits-foo-service"}) {
		t.Fatalf("artifacts calls: %v", h.artifacts.calls)
	}
	if !slices.Equal(h.renamer.calls, []string{"https://github.com/org/qits-foo-service.git->archived_qits-foo-service"}) {
		t.Fatalf("renamer calls: %v", h.renamer.calls)
	}
	if !slices.Equal(h.releases.openCalls, []string{wrapperID + ":archive/qits-foo-service"}) {
		t.Fatalf("release open calls: %v", h.releases.openCalls)
	}

	// Verify DB row and name index immediately updated.
	updated, err := h.rows.Get(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	if !updated.Archived || updated.ArchivedAt == nil || *updated.ArchivedAt != "2026-12-12T10:00:00Z" ||
		*updated.Name != "archived_qits-foo-service" || !slices.Equal(updated.Names, []string{"archived_qits-foo-service"}) ||
		*updated.BackupURL != "https://github.com/org/archived_qits-foo-service.git" {
		t.Fatalf("updated row: %+v", updated)
	}
	if _, ok, _ := h.names.Resolve(ctx, projectID, "qits-foo-service"); ok {
		t.Fatal("old name still resolves after archive")
	}
	if id, ok, _ := h.names.Resolve(ctx, projectID, "archived_qits-foo-service"); !ok || id != repoID {
		t.Fatalf("archived name resolve: %q %v", id, ok)
	}

	// Verify wrapper branch removed both .gitmodules section and gitlink.
	wRepo := testkit.Repo(t, h.repos, wrapperID)
	onBranch, _, err := wrapper.Gitmodules(ctx, wRepo, "archive/qits-foo-service")
	if err != nil || strings.Contains(onBranch, "qits-foo-service") {
		t.Fatalf("wrapper .gitmodules on branch: %q %v", onBranch, err)
	}
	if gl, _ := wrapper.GitlinkAt(ctx, wRepo, *ans.Commit, subPath); gl != "" {
		t.Fatalf("gitlink still present: %s", gl)
	}

	// Verify RepositoryArchived and RepositoryRenamed events were published.
	evs := h.bus.Take()
	byName := map[string]map[string]any{}
	for _, e := range evs {
		raw, _ := json.Marshal(e.Payload)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		byName[e.Name] = m
	}
	archEv := byName[archive.ArchivedEvent]
	if archEv["projectId"] != "qits" || archEv["repositoryId"] != repoID ||
		archEv["oldName"] != "qits-foo-service" || archEv["newName"] != "archived_qits-foo-service" ||
		archEv["archivedAt"] != "2026-12-12T10:00:00Z" {
		t.Fatalf("RepositoryArchived payload: %+v", archEv)
	}
	renEv := byName[archive.RenamedEvent]
	if renEv["projectId"] != "qits" || renEv["repositoryId"] != repoID ||
		renEv["oldName"] != "qits-foo-service" || renEv["newName"] != "archived_qits-foo-service" ||
		renEv["renamedAt"] != "2026-12-12T10:00:00Z" {
		t.Fatalf("RepositoryRenamed payload: %+v", renEv)
	}

	// Idempotent archive without purge -> Unchanged; with purge -> 409.
	unchanged, err := h.svc.Archive(ctx, updated, false)
	if err != nil || unchanged.Outcome != apigen.RepositoryArchiveOutcomeUnchanged || !unchanged.Archived {
		t.Fatalf("unchanged archive: %+v %v", unchanged, err)
	}
	if _, err := h.svc.Archive(ctx, updated, true); statusOf(err) != http.StatusConflict {
		t.Fatalf("purge on already archived: %v", err)
	}

	// Unarchive restores original name, clears archived/archivedAt, renames twin back, and announces events.
	h.now = h.now.Add(time.Hour)
	unAns, err := h.svc.Unarchive(ctx, updated)
	if err != nil {
		t.Fatalf("Unarchive failed: %v", err)
	}
	if unAns.Outcome != apigen.RepositoryArchiveOutcomeUnarchived || unAns.Archived || *unAns.PreviousName != "archived_qits-foo-service" ||
		*unAns.Name != "qits-foo-service" || unAns.Branch != nil {
		t.Fatalf("unexpected unarchive answer: %+v", unAns)
	}
	restored, err := h.rows.Get(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	if restored.Archived || restored.ArchivedAt != nil || *restored.Name != "qits-foo-service" ||
		*restored.BackupURL != "https://github.com/org/qits-foo-service.git" {
		t.Fatalf("restored row: %+v", restored)
	}
	if id, ok, _ := h.names.Resolve(ctx, projectID, "qits-foo-service"); !ok || id != repoID {
		t.Fatalf("restored name resolve: %q %v", id, ok)
	}
	if _, ok, _ := h.names.Resolve(ctx, projectID, "archived_qits-foo-service"); ok {
		t.Fatal("archived name still resolves after unarchive")
	}
	unEvs := h.bus.Take()
	unByName := map[string]map[string]any{}
	for _, e := range unEvs {
		raw, _ := json.Marshal(e.Payload)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		unByName[e.Name] = m
	}
	unarchEv := unByName[archive.UnarchivedEvent]
	if unarchEv["projectId"] != "qits" || unarchEv["repositoryId"] != repoID ||
		unarchEv["oldName"] != "archived_qits-foo-service" || unarchEv["newName"] != "qits-foo-service" ||
		unarchEv["unarchivedAt"] != "2026-12-12T11:00:00Z" {
		t.Fatalf("RepositoryUnarchived payload: %+v", unarchEv)
	}
	if unByName[archive.RenamedEvent]["newName"] != "qits-foo-service" {
		t.Fatalf("RepositoryRenamed after unarchive: %+v", unByName[archive.RenamedEvent])
	}

	// Idempotent unarchive on active repo -> Unchanged.
	unUnchanged, err := h.svc.Unarchive(ctx, restored)
	if err != nil || unUnchanged.Outcome != apigen.RepositoryArchiveOutcomeUnchanged || unUnchanged.Archived {
		t.Fatalf("unchanged unarchive: %+v %v", unUnchanged, err)
	}
}

func TestArchiveCollectsAllBlockersBeforeRefusing(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	repo := h.seedRepo("r1", "p1", "qits", "qits-bar-service", "SERVICE", nil, nil)
	// Occupy target name archived_qits-bar-service with another repo.
	h.seedRepo("r2", "p1", "qits", "archived_qits-bar-service", "SERVICE", nil, nil)

	h.deployments.res = archive.DeploymentActiveResult{
		Active: true,
		Applications: []archive.ActiveApplication{
			{ApplicationName: "qits-bar", EnvironmentName: "dev", Status: "ACTIVE"},
		},
		PendingRequests: []archive.PendingDeploymentRequest{
			{ID: "dr-1", ApplicationName: "qits-bar", EnvironmentName: "prod", Status: "PENDING"},
		},
	}
	h.releases.reqs = []archive.ReleaseRequestSummary{
		{QualifiedID: "qbar-rr-1", State: "FINALIZED"},
		{QualifiedID: "qbar-rr-2", State: "PENDING"},
		{State: "FOLDED"},
	}
	h.blockers.res = archive.ArchiveBlockersResult{
		Blocked: true,
		Blockers: []archive.DependentBlocker{
			{Repository: "qits-consumer", Pacts: true, Pins: []string{"eu.wohlben.qits:bar-client"}},
		},
	}

	_, err := h.svc.Archive(ctx, repo, false)
	if statusOf(err) != http.StatusConflict {
		t.Fatalf("want 409, got %v", err)
	}
	msg := err.Error()
	for _, want := range []string{
		"archived_qits-bar-service",
		"active deployment: qits-bar in dev [ACTIVE]",
		"pending deployment request: qits-bar in prod [PENDING]",
		"open release request: qbar-rr-2 (PENDING)",
		"open release request: one without a qualified id (FOLDED)",
		"dependent repository qits-consumer declares a pact and pins eu.wohlben.qits:bar-client",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("blocker message missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "qbar-rr-1") {
		t.Errorf("closed release request should not block: %s", msg)
	}
}

func TestArchiveNamesNoProjectWhoseSlugItDoesNotHave(t *testing.T) {
	h := newHarness(t)
	repo := h.seedRepo("r1", "p1", "qits", "qits-a-service", "SERVICE", nil, nil)
	repo.ProjectSlug = nil
	h.deployments.res = archive.DeploymentActiveResult{Active: true}
	if statusOf(errOnly(h.svc.Archive(context.Background(), repo, false))) != http.StatusConflict {
		t.Fatal("an active deployment refuses the archive without a slug too")
	}
	if !slices.Equal(h.deployments.asked, []string{"/qits-a-service"}) {
		t.Fatalf("asked %v", h.deployments.asked)
	}
}

func TestArchiveRefusesTheWrapperAndFailsClosed(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	wr := h.seedRepo("w1", "p1", "qits", "qits-qits", apigen.RepositoryArchetypeProject.String(), nil, nil)
	if statusOf(errOnly(h.svc.Archive(ctx, wr, false))) != http.StatusConflict {
		t.Fatal("wrapper should be refused with 409")
	}

	svcRepo := h.seedRepo("r1", "p1", "qits", "qits-a-service", "SERVICE", nil, nil)
	// Unconfigured peer -> 503
	h.deployments.err = archive.ErrUnconfigured
	if statusOf(errOnly(h.svc.Archive(ctx, svcRepo, false))) != http.StatusServiceUnavailable {
		t.Fatal("unconfigured deployments should return 503")
	}
	// Upstream error -> 502
	h.deployments.err = errors.New("connection refused")
	if statusOf(errOnly(h.svc.Archive(ctx, svcRepo, false))) != http.StatusBadGateway {
		t.Fatal("deployments error should return 502")
	}
	h.deployments.err = nil

	h.releases.listErr = errors.New("500")
	if statusOf(errOnly(h.svc.Archive(ctx, svcRepo, false))) != http.StatusBadGateway {
		t.Fatal("releases error should return 502")
	}
	h.releases.listErr = nil

	h.blockers.err = archive.ErrUnconfigured
	if statusOf(errOnly(h.svc.Archive(ctx, svcRepo, false))) != http.StatusServiceUnavailable {
		t.Fatal("unconfigured blockers should return 503")
	}
	h.blockers.err = nil

	h.svc.Artifacts = nil
	if statusOf(errOnly(h.svc.Archive(ctx, svcRepo, true))) != http.StatusServiceUnavailable {
		t.Fatal("nil artifacts with purge=true should return 503")
	}
}

func TestArchiveApplicationNameDerivationAndUndeclaredWrapper(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name    string
		files   map[string]string
		wantApp string
	}{
		{"deployments-application", map[string]string{".config/qits/deployments.yml": "application: custom-app\nhost: ignored\n"}, "custom-app"},
		{"deployments-host", map[string]string{".config/qits/deployments.yml": "host: widget\n"}, "qits-widget"},
		{"release-contracts", map[string]string{".config/qits/release.yml": "contracts:\n  application: qits-lib\n"}, "qits-lib"},
		{"fallback", map[string]string{"README.md": "# plain\n"}, "qits-plain-service"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			repo := h.seedRepo("r-"+tc.name, "p1", "qits", "qits-plain-service", "SERVICE", tc.files, nil)
			ans, err := h.svc.Archive(ctx, repo, true)
			if err != nil {
				t.Fatalf("Archive: %v", err)
			}
			if ans.Branch != nil || ans.Commit != nil || ans.QualifiedID != nil {
				t.Fatalf("expected nil wrapper fields when undeclared: %+v", ans)
			}
			if !slices.Equal(h.artifacts.calls, []string{tc.wantApp + "/qits/qits-plain-service"}) {
				t.Fatalf("got calls %v, want %s/qits/qits-plain-service", h.artifacts.calls, tc.wantApp)
			}
		})
	}
}

func TestArchiveAnnouncesEventsEvenWhenWrapperBranchDiverged(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	repo := h.seedRepo("r1", "p1", "qits", "qits-div-service", "SERVICE", nil, nil)
	tip, _ := testkit.Repo(t, h.repos, "r1").RefSHA(ctx, "refs/heads/main")
	const subPath = "components/qits-div/qits-div-service"
	gm := "[submodule \"qits-div-service\"]\n\tpath = " + subPath + "\n\turl = ../qits-div-service.git\n"
	h.seedWrapper("w1", "p1", "qits", "qits-qits", gm, map[string]string{subPath: tip})

	// Diverge archive/qits-div-service from main on the wrapper.
	wRepo := testkit.Repo(t, h.repos, "w1")
	wMain, _ := wRepo.RefSHA(ctx, "refs/heads/main")
	nextMain := testkit.Commit(t, wRepo, wMain, testkit.Text(map[string]string{"A": "1\n"}), nil, "chore(platform): main\n")
	testkit.SetRef(t, wRepo, "refs/heads/main", nextMain)
	divBranch := testkit.Commit(t, wRepo, wMain, testkit.Text(map[string]string{"B": "2\n"}), nil, "chore(platform): branch\n")
	testkit.SetRef(t, wRepo, "refs/heads/archive/qits-div-service", divBranch)
	h.bus.Take()

	if statusOf(errOnly(h.svc.Archive(ctx, repo, false))) != http.StatusConflict {
		t.Fatal("diverged wrapper branch should return 409")
	}
	// DB committed, so both events must still have been announced.
	evs := h.bus.Take()
	var namesSeen []string
	for _, e := range evs {
		namesSeen = append(namesSeen, e.Name)
	}
	if !slices.Contains(namesSeen, archive.ArchivedEvent) || !slices.Contains(namesSeen, archive.RenamedEvent) {
		t.Fatalf("expected archived+renamed events after DB commit, got %v", namesSeen)
	}
}

func TestUnarchiveRefusesTakenName(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	repo := h.seedRepo("r1", "p1", "qits", "qits-taken-service", "SERVICE", nil, nil)
	if _, err := h.svc.Archive(ctx, repo, false); err != nil {
		t.Fatal(err)
	}
	archivedRow, _ := h.rows.Get(ctx, "r1")
	// Another repo claims the freed name.
	h.seedRepo("r2", "p1", "qits", "qits-taken-service", "SERVICE", nil, nil)
	if statusOf(errOnly(h.svc.Unarchive(ctx, archivedRow))) != http.StatusConflict {
		t.Fatal("expected 409 when original name is taken")
	}
}

func errOnly(_ archive.Answer, err error) error { return err }

func statusOf(err error) int {
	var f *archive.Failure
	if errors.As(err, &f) {
		return f.Status
	}
	return 0
}

// A bare that cannot be read stops the archive before anything changes: the
// purge needs the repository, the last step the project's wrapper.
func TestArchiveChangesNothingWhenABareCannotBeRead(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	repo := h.seedRepo("r1", "p1", "qits", "qits-foo-service", "SERVICE", map[string]string{"x": "x\n"}, nil)
	h.seedWrapper("w1", "p1", "qits", "qits-qits", "", nil)
	h.bus.Take()
	for _, id := range []string{"r1", "w1"} {
		restore := testkit.Unreadable(t, h.repos, id)
		if _, err := h.svc.Archive(ctx, repo, true); !errors.Is(err, gitrepo.ErrUnreadable) {
			t.Fatalf("%s: %v", id, err)
		}
		restore()
		if row, err := h.rows.Get(ctx, "r1"); err != nil || row.Archived {
			t.Fatalf("%s: %+v %v", id, row, err)
		}
		if got := h.bus.Take(); len(got) != 0 {
			t.Fatalf("%s: published %+v", id, got)
		}
	}
}

// The purge names the project by its slug. Without one, a purge is refused
// before anything changes, and an archive without purge works as before.
func TestArchivePurgeNeedsTheProjectSlug(t *testing.T) {
	ctx := context.Background()
	empty := ""
	for name, slug := range map[string]*string{"no slug": nil, "an empty slug": &empty} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			repo := h.seedRepo("r1", "p1", "qits", "qits-foo-service", "SERVICE", nil,
				ptr("https://github.com/org/qits-foo-service.git"))
			repo.ProjectSlug = slug
			h.bus.Take()

			_, err := h.svc.Archive(ctx, repo, true)
			var f *archive.Failure
			if !errors.As(err, &f) || f.Status != http.StatusConflict || f.Code != "project-slug-unknown" ||
				!strings.Contains(f.Detail, "Nothing was archived or purged.") {
				t.Fatalf("Archive with purge: %v", err)
			}
			if len(h.artifacts.calls) != 0 || len(h.renamer.calls) != 0 {
				t.Fatalf("called %v %v", h.artifacts.calls, h.renamer.calls)
			}
			if row, err := h.rows.Get(ctx, "r1"); err != nil || row.Archived || *row.Name != "qits-foo-service" {
				t.Fatalf("row changed: %+v %v", row, err)
			}
			if got := h.bus.Take(); len(got) != 0 {
				t.Fatalf("published %+v", got)
			}

			ans, err := h.svc.Archive(ctx, repo, false)
			if err != nil || ans.Outcome != apigen.RepositoryArchiveOutcomeArchived || len(h.artifacts.calls) != 0 {
				t.Fatalf("Archive without purge: %+v %v %v", ans, err, h.artifacts.calls)
			}
		})
	}
}

// --- stacked archive branches (qits-5042) -----------------------------------

// seedAdjacent seeds one wrapper w1 whose .gitmodules declares one section per
// name, adjacent and in that order, each with its gitlink, and the component
// repositories r-<name>. It answers the rows by name and the component paths.
func (h *harness) seedAdjacent(names ...string) (map[string]repositories.Repository, map[string]string) {
	h.t.Helper()
	ctx := context.Background()
	rows := map[string]repositories.Repository{}
	paths := map[string]string{}
	gitlinks := map[string]string{}
	var gm strings.Builder
	for _, n := range names {
		rows[n] = h.seedRepo("r-"+n, "p1", "qits", n, "SERVICE", nil, nil)
		tip, err := testkit.Repo(h.t, h.repos, "r-"+n).RefSHA(ctx, "refs/heads/main")
		if err != nil {
			h.t.Fatal(err)
		}
		paths[n] = "components/" + n + "/" + n
		gitlinks[paths[n]] = tip
		gm.WriteString("[submodule \"" + n + "\"]\n\tpath = " + paths[n] + "\n\turl = ../" + n + ".git\n\tbranch = main\n\tignore = all\n\tupdate = merge\n")
	}
	h.seedWrapper("w1", "p1", "qits", "qits-qits", gm.String(), gitlinks)
	h.bus.Take()
	return rows, paths
}

func (h *harness) archiveOK(row repositories.Repository) archive.Answer {
	h.t.Helper()
	ans, err := h.svc.Archive(context.Background(), row, false)
	if err != nil {
		h.t.Fatalf("Archive %s: %v", label(row), err)
	}
	if ans.Branch == nil || ans.Commit == nil {
		h.t.Fatalf("Archive %s opened no wrapper removal: %+v", label(row), ans)
	}
	return ans
}

func label(row repositories.Repository) string { return *row.Name }

func isAncestor(t *testing.T, repo *gitrepo.Repo, a, b string) bool {
	t.Helper()
	_, err := repo.Run(context.Background(), nil, "merge-base", "--is-ancestor", a, b)
	return err == nil
}

func refTip(t *testing.T, repo *gitrepo.Repo, ref string) string {
	t.Helper()
	tip, err := repo.RefSHA(context.Background(), ref)
	if err != nil || tip == "" {
		t.Fatalf("%s: %q %v", ref, tip, err)
	}
	return tip
}

// fold merges commits in order the way qits-release folds a request: each
// step is a real 3-way merge (merge-tree --write-tree) of the fold so far with
// the next source, recorded as a merge commit. A conflict fails the test.
func fold(t *testing.T, repo *gitrepo.Repo, commits ...string) string {
	t.Helper()
	ctx := context.Background()
	ident := []string{"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@local", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@local"}
	acc := commits[0]
	for _, next := range commits[1:] {
		out, err := repo.Run(ctx, nil, "merge-tree", "--write-tree", "--name-only", acc, next)
		if err != nil {
			t.Fatalf("fold of %s and %s conflicts: %v\n%s", acc, next, err, out)
		}
		tree := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
		c, err := repo.RunEnv(ctx, ident, nil, "commit-tree", tree, "-p", acc, "-p", next, "-m", "fold")
		if err != nil {
			t.Fatalf("commit-tree: %v", err)
		}
		acc = strings.TrimSpace(string(c))
	}
	return acc
}

// assertRemoved fails unless commit declares none of names in .gitmodules and
// holds none of their gitlinks.
func assertRemoved(t *testing.T, repo *gitrepo.Repo, commit string, paths map[string]string, names ...string) {
	t.Helper()
	ctx := context.Background()
	raw, _, err := wrapper.ReadFile(ctx, repo, commit, wrapper.GitmodulesPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		if strings.Contains(string(raw), "\""+n+"\"") || strings.Contains(string(raw), paths[n]) {
			t.Errorf("%s: .gitmodules still declares %s:\n%s", commit, n, raw)
		}
		if gl, err := wrapper.GitlinkAt(ctx, repo, commit, paths[n]); err != nil || gl != "" {
			t.Errorf("%s: gitlink %s still present: %q %v", commit, paths[n], gl, err)
		}
	}
}

// Two archives of adjacent .gitmodules sections stack: the second branch is
// cut from the first's tip, and main + both fold cleanly in either order.
func TestArchiveStacksAdjacentRemovalsSoTheyFold(t *testing.T) {
	h := newHarness(t)
	rows, paths := h.seedAdjacent("qits-a-service", "qits-b-service")
	wRepo := testkit.Repo(t, h.repos, "w1")
	mainTip := refTip(t, wRepo, "refs/heads/main")

	first := h.archiveOK(rows["qits-a-service"])
	second := h.archiveOK(rows["qits-b-service"])
	b1 := refTip(t, wRepo, "refs/heads/"+*first.Branch)
	b2 := refTip(t, wRepo, "refs/heads/"+*second.Branch)
	if b1 != *first.Commit || b2 != *second.Commit {
		t.Fatalf("branch tips %s %s, answered commits %s %s", b1, b2, *first.Commit, *second.Commit)
	}
	if !isAncestor(t, wRepo, b1, b2) {
		t.Fatalf("%s does not descend from %s", *second.Branch, *first.Branch)
	}
	if !slices.Equal(h.releases.openCalls, []string{"w1:archive/qits-a-service", "w1:archive/qits-b-service"}) {
		t.Fatalf("open calls: %v", h.releases.openCalls)
	}
	all := []string{"qits-a-service", "qits-b-service"}
	assertRemoved(t, wRepo, b2, paths, all...)
	for _, order := range [][]string{{mainTip, b1, b2}, {mainTip, b2, b1}} {
		assertRemoved(t, wRepo, fold(t, wRepo, order...), paths, all...)
	}
}

func TestArchiveStacksThreeAdjacentRemovalsInAChain(t *testing.T) {
	h := newHarness(t)
	all := []string{"qits-a-service", "qits-b-service", "qits-c-service"}
	rows, paths := h.seedAdjacent(all...)
	wRepo := testkit.Repo(t, h.repos, "w1")
	mainTip := refTip(t, wRepo, "refs/heads/main")

	var tips []string
	for _, n := range all {
		ans := h.archiveOK(rows[n])
		tips = append(tips, refTip(t, wRepo, "refs/heads/"+*ans.Branch))
	}
	if !isAncestor(t, wRepo, tips[0], tips[1]) || !isAncestor(t, wRepo, tips[1], tips[2]) {
		t.Fatalf("branches do not chain: %v", tips)
	}
	assertRemoved(t, wRepo, tips[2], paths, all...)
	assertRemoved(t, wRepo, fold(t, wRepo, mainTip, tips[2], tips[0], tips[1]), paths, all...)
}

// Archives started at once serialise on the wrapper and still stack.
func TestArchiveStacksConcurrentRemovals(t *testing.T) {
	h := newHarness(t)
	all := []string{"qits-a-service", "qits-b-service"}
	rows, paths := h.seedAdjacent(all...)
	wRepo := testkit.Repo(t, h.repos, "w1")
	mainTip := refTip(t, wRepo, "refs/heads/main")

	var wg sync.WaitGroup
	errs := make([]error, len(all))
	for i, n := range all {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = h.svc.Archive(context.Background(), rows[n], false)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("Archive %s: %v", all[i], err)
		}
	}
	a := refTip(t, wRepo, "refs/heads/archive/qits-a-service")
	b := refTip(t, wRepo, "refs/heads/archive/qits-b-service")
	head := b
	switch {
	case isAncestor(t, wRepo, a, b):
	case isAncestor(t, wRepo, b, a):
		head = a
	default:
		t.Fatalf("concurrent archive branches do not chain: %s %s", a, b)
	}
	assertRemoved(t, wRepo, head, paths, all...)
	assertRemoved(t, wRepo, fold(t, wRepo, mainTip, a, b), paths, all...)
}

// A withdrawn request no longer folds its branch: the next archive is cut
// from main again.
func TestArchiveCutsFromMainWhenTheRequestIsWithdrawn(t *testing.T) {
	h := newHarness(t)
	rows, _ := h.seedAdjacent("qits-a-service", "qits-b-service")
	wRepo := testkit.Repo(t, h.repos, "w1")
	mainTip := refTip(t, wRepo, "refs/heads/main")

	first := h.archiveOK(rows["qits-a-service"])
	h.releases.setState("w1", "WITHDRAWN")
	second := h.archiveOK(rows["qits-b-service"])
	b1 := refTip(t, wRepo, "refs/heads/"+*first.Branch)
	b2 := refTip(t, wRepo, "refs/heads/"+*second.Branch)
	if isAncestor(t, wRepo, b1, b2) {
		t.Fatalf("%s was cut from withdrawn %s", *second.Branch, *first.Branch)
	}
	if parent := strings.TrimSpace(string(must(wRepo.Run(context.Background(), nil, "rev-parse", b2+"^")))); parent != mainTip {
		t.Fatalf("%s parent %s, want main %s", *second.Branch, parent, mainTip)
	}
}

// An open request carrying no archive branch — another branch, or a non-BRANCH
// source named like one — leaves the archive branch cut from main, as does a
// wrapper listing qits-release cannot answer.
func TestArchiveCutsFromMainWithoutAnOpenArchiveBranch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		listErr error
	}{{"no-archive-branch", nil}, {"listing-fails", errors.New("qits-release answered 500")}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			h := newHarness(t)
			rows, paths := h.seedAdjacent("qits-a-service", "qits-b-service")
			wRepo := testkit.Repo(t, h.repos, "w1")
			mainTip := refTip(t, wRepo, "refs/heads/main")
			// Branches ahead of main that the request names, but not as an archive BRANCH.
			ahead := testkit.Commit(t, wRepo, mainTip, testkit.Text(map[string]string{"X": "x\n"}), nil, "chore(platform): x\n")
			testkit.SetRef(t, wRepo, "refs/heads/ticket/qits-1", ahead)
			testkit.SetRef(t, wRepo, "refs/heads/archive/qits-other", ahead)
			h.releases.record("w1", archive.ReleaseRequestSummary{QualifiedID: "w1-rr-1", State: "PENDING", Sources: []archive.ReleaseRequestSource{
				{Kind: "BRANCH", Name: "ticket/qits-1"},
				{Kind: "VERSION", Name: "archive/qits-other"},
			}})
			if tc.listErr != nil {
				h.releases.listErrFor = map[string]error{"w1": tc.listErr}
			}

			ans := h.archiveOK(rows["qits-a-service"])
			tip := refTip(t, wRepo, "refs/heads/"+*ans.Branch)
			if parent := strings.TrimSpace(string(must(wRepo.Run(ctx, nil, "rev-parse", tip+"^")))); parent != mainTip {
				t.Fatalf("%s parent %s, want main %s", *ans.Branch, parent, mainTip)
			}
			assertRemoved(t, wRepo, tip, paths, "qits-a-service")
		})
	}
}

func must(out []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return out
}
