package archive_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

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
	res archive.DeploymentActiveResult
	err error
}

func (f *fakeDeployments) Check(context.Context, string) (archive.DeploymentActiveResult, error) {
	return f.res, f.err
}

type fakeReleases struct {
	reqs      []archive.ReleaseRequestSummary
	listErr   error
	opened    archive.OpenedReleaseRequest
	openErr   error
	openCalls []string
}

func (f *fakeReleases) ListRequests(context.Context, string) ([]archive.ReleaseRequestSummary, error) {
	return f.reqs, f.listErr
}

func (f *fakeReleases) OpenRequest(_ context.Context, repoID, branch string) (archive.OpenedReleaseRequest, error) {
	f.openCalls = append(f.openCalls, repoID+":"+branch)
	if f.openErr != nil {
		return archive.OpenedReleaseRequest{}, f.openErr
	}
	if f.opened.ID == "" {
		return archive.OpenedReleaseRequest{ID: "rr-wrapper-1", QualifiedID: "qqit-rr-1"}, nil
	}
	return f.opened, nil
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

func (f *fakeArtifacts) Purge(_ context.Context, app, repo string) (int, error) {
	f.calls = append(f.calls, app+"/"+repo)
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
		Archetype:     ptr(repositories.WrapperArchetype),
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
	if ans.Outcome != archive.Archived || !ans.Archived || *ans.PreviousName != "qits-foo-service" || *ans.Name != "archived_qits-foo-service" ||
		!ans.Purged || ans.RemovedPackages == nil || *ans.RemovedPackages != 3 ||
		ans.Branch == nil || *ans.Branch != "archive/qits-foo-service" || ans.Commit == nil || *ans.Commit == "" ||
		ans.ReleaseRequestID == nil || *ans.ReleaseRequestID != "rr-wrapper-1" || ans.QualifiedID == nil || *ans.QualifiedID != "qqit-rr-1" {
		t.Fatalf("unexpected answer: %+v", ans)
	}
	if !slices.Equal(h.artifacts.calls, []string{"qits-foo/qits-foo-service"}) {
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
	if err != nil || unchanged.Outcome != archive.Unchanged || !unchanged.Archived {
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
	if unAns.Outcome != archive.Unarchived || unAns.Archived || *unAns.PreviousName != "archived_qits-foo-service" ||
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
	if err != nil || unUnchanged.Outcome != archive.Unchanged || unUnchanged.Archived {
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
		{ID: "rr-closed", QualifiedID: "qbar-rr-1", State: "FINALIZED"},
		{ID: "rr-open", QualifiedID: "qbar-rr-2", State: "PENDING"},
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

func TestArchiveRefusesSpecialArchetypesAndFailsClosed(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	wr := h.seedRepo("w1", "p1", "qits", "qits-qits", repositories.WrapperArchetype, nil, nil)
	if statusOf(errOnly(h.svc.Archive(ctx, wr, false))) != http.StatusConflict {
		t.Fatal("wrapper should be refused with 409")
	}
	ac := h.seedRepo("ac1", "p1", "qits", repositories.AgentConfigName, repositories.AgentConfigArchetype, nil, nil)
	if statusOf(errOnly(h.svc.Archive(ctx, ac, false))) != http.StatusConflict {
		t.Fatal("agent-config should be refused with 409")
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
			if ans.Branch != nil || ans.Commit != nil || ans.ReleaseRequestID != nil || ans.QualifiedID != nil {
				t.Fatalf("expected nil wrapper fields when undeclared: %+v", ans)
			}
			if !slices.Equal(h.artifacts.calls, []string{tc.wantApp + "/qits-plain-service"}) {
				t.Fatalf("got calls %v, want %s/qits-plain-service", h.artifacts.calls, tc.wantApp)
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
