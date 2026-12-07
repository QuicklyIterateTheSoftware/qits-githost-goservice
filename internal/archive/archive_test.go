package archive_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/archive"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	project = "0190a5b0-0000-7000-8000-0000000000aa"
	repoID  = "0190a5b0-0000-7000-8000-0000000000c1"
)

// requests is a fake of qits-projects' release requests.
type requests struct {
	asked []string
	err   error
	down  error
}

func (r *requests) Available(context.Context) error { return r.down }

func (r *requests) Ask(_ context.Context, repoID, branch, requester string) (archive.Request, error) {
	r.asked = append(r.asked, repoID+" "+branch+" "+requester)
	if r.err != nil {
		return archive.Request{}, r.err
	}
	return archive.Request{ID: "rr-id", QualifiedID: "qits-ci-service-rr-7"}, nil
}

type fx struct {
	svc  *archive.Service
	reqs *requests
	repo *gitrepo.Repo
	row  repositories.Repository
	main string
}

func setup(t *testing.T, files map[string]string) *fx {
	t.Helper()
	ctx := context.Background()
	repos, err := gitrepo.NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	f := &fx{reqs: &requests{}}
	f.repo, err = repos.Create(ctx, repoID, "main")
	if err != nil {
		t.Fatal(err)
	}
	f.main = testkit.Commit(t, f.repo, "", testkit.Text(files), nil, "chore(platform): seed\n")
	testkit.SetRef(t, f.repo, "refs/heads/main", f.main)
	rows := &repositories.Rows{DB: testkit.Database(t)}
	name := "qits-ci-service"
	if _, err := rows.Upsert(ctx, repoID, repositories.Input{ProjectID: project, ProjectSlug: "qits", Name: &name, Names: []string{name}, NamesRevision: 1}); err != nil {
		t.Fatal(err)
	}
	if f.row, err = rows.Get(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	f.svc = &archive.Service{Rows: rows, Repos: repos, Requests: f.reqs, Writer: &wrapper.Writer{Ident: wrapper.Ident{Name: "qits", Email: "qits@local"}},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	return f
}

func (f *fx) file(t *testing.T, rev string) string {
	t.Helper()
	raw, _, err := wrapper.ReadFile(context.Background(), f.repo, rev, archive.Path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func (f *fx) ref(t *testing.T, ref string) string {
	t.Helper()
	sha, err := f.repo.RefSHA(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

func wantFailure(t *testing.T, err error, status int, code string) {
	t.Helper()
	var f *archive.Failure
	if !errors.As(err, &f) || f.Status != status || f.Code != code {
		t.Fatalf("got %v, want %d %s", err, status, code)
	}
}

func TestArchiveCommitsOnItsBranchAndAsksForARelease(t *testing.T) {
	f := setup(t, map[string]string{archive.Path: "version: 1\nrepository:\n  archetype: SERVICE # kind\n"})
	ctx := context.Background()
	a, err := f.svc.Apply(ctx, f.row, true, "ada")
	if err != nil || a.Outcome != archive.Requested || !a.Archived || *a.Branch != "archive/qits-ci-service" ||
		*a.ReleaseRequestID != "rr-id" || *a.QualifiedID != "qits-ci-service-rr-7" || !strings.Contains(a.Detail, "source of qits-ci-service-rr-7") {
		t.Fatalf("%+v %v", a, err)
	}
	tip := f.ref(t, "refs/heads/archive/qits-ci-service")
	if tip != *a.Commit || f.ref(t, "refs/heads/main") != f.main {
		t.Fatal("the commit is not the branch's, or main moved")
	}
	if got := f.file(t, tip); got != "version: 1\nrepository:\n  archived: true\n  archetype: SERVICE # kind\n" {
		t.Fatalf("%q", got)
	}
	msg, _ := f.repo.Run(ctx, nil, "log", "-1", "--format=%s%n%P", tip)
	if string(msg) != "chore(platform): archive qits-ci-service\n"+f.main+"\n" {
		t.Fatalf("%q", msg)
	}
	if len(f.reqs.asked) != 1 || f.reqs.asked[0] != repoID+" archive/qits-ci-service ada" {
		t.Fatal(f.reqs.asked)
	}
	// Asked again: the branch already carries the edit; no commit, joined again.
	b, err := f.svc.Apply(ctx, f.row, true, "ada")
	if err != nil || *b.Commit != tip || len(f.reqs.asked) != 2 {
		t.Fatalf("%+v %v", b, err)
	}
}

func TestUnarchiveAndUnchanged(t *testing.T) {
	ctx := context.Background()
	f := setup(t, map[string]string{"README.md": "x\n"})
	a, err := f.svc.Apply(ctx, f.row, false, "ada")
	if err != nil || a.Outcome != archive.Unchanged || a.Branch != nil || !strings.Contains(a.Detail, "does not say") || len(f.reqs.asked) != 0 {
		t.Fatalf("%+v %v", a, err)
	}
	a, err = f.svc.Apply(ctx, f.row, true, "ada")
	if err != nil || !strings.HasPrefix(f.file(t, *a.Commit), "# This repository's qits configuration") {
		t.Fatalf("an absent file is created: %+v %v", a, err)
	}
	g := setup(t, map[string]string{archive.Path: "repository:\n  archived: true\n  archetype: SERVICE\n"})
	a, err = g.svc.Apply(ctx, g.row, true, "ada")
	if err != nil || a.Outcome != archive.Unchanged || !strings.Contains(a.Detail, "says repository.archived: true") {
		t.Fatalf("%+v %v", a, err)
	}
	a, err = g.svc.Apply(ctx, g.row, false, "ada")
	if err != nil || *a.Branch != "unarchive/qits-ci-service" || g.file(t, *a.Commit) != "repository:\n  archetype: SERVICE\n" {
		t.Fatalf("%+v %v", a, err)
	}
}

// An existing branch behind main is brought up to date; one ahead keeps
// its commits; one diverged is refused.
func TestTheBranch(t *testing.T) {
	ctx := context.Background()
	f := setup(t, map[string]string{"README.md": "x\n"})
	const ref = "refs/heads/archive/qits-ci-service"
	testkit.SetRef(t, f.repo, ref, f.main)
	next := testkit.Commit(t, f.repo, f.main, testkit.Text(map[string]string{"b": "b\n"}), nil, "feat(qits-1): b\n")
	testkit.SetRef(t, f.repo, "refs/heads/main", next)
	a, err := f.svc.Apply(ctx, f.row, true, "ada")
	if err != nil || f.file(t, *a.Commit) == "" {
		t.Fatalf("%+v %v", a, err)
	}
	if out, _ := f.repo.Run(ctx, nil, "log", "-1", "--format=%P", *a.Commit); strings.TrimSpace(string(out)) != next {
		t.Fatalf("not on top of main: %s", out)
	}
	// Ahead of main, with a commit of its own: kept, the edit goes on top.
	own := testkit.Commit(t, f.repo, *a.Commit, testkit.Text(map[string]string{"c": "c\n"}), nil, "feat(qits-1): c\n")
	testkit.SetRef(t, f.repo, ref, own)
	b, err := f.svc.Apply(ctx, f.row, true, "ada")
	if err != nil || *b.Commit != own {
		t.Fatalf("%+v %v", b, err)
	}
	// Diverged.
	side := testkit.Commit(t, f.repo, f.main, testkit.Text(map[string]string{"d": "d\n"}), nil, "feat(qits-1): d\n")
	testkit.SetRef(t, f.repo, ref, side)
	_, err = f.svc.Apply(ctx, f.row, true, "ada")
	wantFailure(t, err, 409, "branch-diverged")
}

func TestRefusals(t *testing.T) {
	ctx := context.Background()
	f := setup(t, map[string]string{archive.Path: "repository: {archetype: SERVICE}\n"})
	_, err := f.svc.Apply(ctx, f.row, true, "ada")
	wantFailure(t, err, 422, archive.RefusedCode)
	if f.ref(t, "refs/heads/archive/qits-ci-service") != "" || len(f.reqs.asked) != 0 {
		t.Fatal("a refused edit wrote something")
	}

	g := setup(t, map[string]string{"README.md": "x\n"})
	g.reqs.down = errors.New("down")
	_, err = g.svc.Apply(ctx, g.row, true, "ada")
	wantFailure(t, err, 503, "release-requests-unavailable")
	if g.ref(t, "refs/heads/archive/qits-ci-service") != "" {
		t.Fatal("wrote before asking whether it may")
	}
	g.reqs.down = nil
	g.reqs.err = errors.New("qits-projects answered 500")
	_, err = g.svc.Apply(ctx, g.row, true, "ada")
	wantFailure(t, err, 502, "release-request-failed")

	unnamed := g.row
	unnamed.Name = nil
	_, err = g.svc.Apply(ctx, unnamed, true, "ada")
	wantFailure(t, err, 409, "no-name")
	bad := g.row
	bad.MainBranch = ptr("-x")
	_, err = g.svc.Apply(ctx, bad, true, "ada")
	wantFailure(t, err, 409, "bad-main-branch")
	other := g.row
	other.MainBranch = ptr("trunk")
	_, err = g.svc.Apply(ctx, other, true, "ada")
	wantFailure(t, err, 502, "no-main")
	gone := g.row
	gone.ID = "0190a5b0-0000-7000-8000-00000000dead"
	_, err = g.svc.Apply(ctx, gone, true, "ada")
	wantFailure(t, err, 404, "no-such-repository")

	// A directory where the file should be.
	h := setup(t, map[string]string{archive.Path + "/x": "x\n"})
	_, err = h.svc.Apply(ctx, h.row, true, "ada")
	wantFailure(t, err, 422, archive.RefusedCode)

	// A broken object store is a fault, not a refusal.
	if err := os.RemoveAll(filepath.Join(h.repo.Dir, "objects")); err != nil {
		t.Fatal(err)
	}
	_, err = h.svc.Apply(ctx, h.row, true, "ada")
	var fl *archive.Failure
	if err == nil || errors.As(err, &fl) {
		t.Fatalf("%v", err)
	}
	if (&archive.Failure{Detail: "d"}).Error() != "d" {
		t.Fatal("Error")
	}
}

func TestTheStandIn(t *testing.T) {
	var u archive.Unavailable
	if u.Available(context.Background()) == nil {
		t.Fatal("available")
	}
	if _, err := u.Ask(context.Background(), "", "", ""); !errors.Is(err, archive.ErrNoReleaseRequests) {
		t.Fatal(err)
	}
}

func ptr(s string) *string { return &s }
