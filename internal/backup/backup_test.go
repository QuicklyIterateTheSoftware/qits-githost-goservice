package backup_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/backup"
	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	secret  = "s3cr3t-forge-token-77"
	project = "0190a5b0-0000-7000-8000-0000000000aa"
	repoID  = "0190a5b0-0000-7000-8000-0000000000c1"
	tag     = "2026.1201.120000"
)

var errDown = errors.New("injected: the database is down")

// breakable is the database with the statements whose sql contains broken
// made to fail.
type breakable struct {
	repositories.DB
	broken atomic.Value
}

func (b *breakable) fails(sql string) bool {
	s, _ := b.broken.Load().(string)
	return s != "" && strings.Contains(sql, s)
}

func (b *breakable) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if b.fails(sql) {
		return pgconn.CommandTag{}, errDown
	}
	return b.DB.Exec(ctx, sql, args...)
}

func (b *breakable) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if b.fails(sql) {
		return nil, errDown
	}
	return b.DB.Query(ctx, sql, args...)
}

func (b *breakable) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if b.fails(sql) {
		return downRow{}
	}
	return b.DB.QueryRow(ctx, sql, args...)
}

type downRow struct{}

func (downRow) Scan(...any) error { return errDown }

// syncBuffer is a log sink safe for the backups' goroutines.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type fx struct {
	svc   *backup.Service
	db    *breakable
	rows  *repositories.Rows
	repos *gitrepo.Store
	forge *testkit.Forge
	git   *forge.Git
	twin  string
	log   *syncBuffer
	data  string
}

func setup(t *testing.T) *fx {
	t.Helper()
	pool := testkit.Database(t)
	data := t.TempDir()
	repos, err := gitrepo.NewStore(filepath.Join(data, "repositories"), "git")
	if err != nil {
		t.Fatal(err)
	}
	f := &fx{db: &breakable{DB: pool}, repos: repos, log: &syncBuffer{}, data: data}
	f.rows = &repositories.Rows{DB: f.db}
	f.forge = testkit.StartForge(t, "bot", secret)
	f.twin = f.forge.Create(t, "org/qits-ci-service.git")
	f.git = &forge.Git{Bin: "git", Credentials: filepath.Join(data, "credentials", "git-credentials"), Protocols: "http"}
	if err := f.git.Prepare(); err != nil {
		t.Fatal(err)
	}
	f.signIn(t)
	f.svc = &backup.Service{Rows: f.rows, Repos: repos, Git: f.git, Enabled: true,
		Log: slog.New(slog.NewTextHandler(f.log, nil))}
	return f
}

// signIn stores the forge credential, as the sign-in terminal leaves it.
func (f *fx) signIn(t *testing.T) {
	t.Helper()
	line := strings.Replace(f.forge.URL, "http://", "http://bot:"+secret+"@", 1) + "\n"
	if err := os.WriteFile(f.git.Credentials, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
}

func ptr(s string) *string { return &s }

// row writes the repository's row with backup url twin ("" for none).
func (f *fx) row(t *testing.T, id, twin, main string) {
	t.Helper()
	in := repositories.Input{ProjectID: project, ProjectSlug: "qits", Name: ptr("qits-ci-service"), Names: []string{"qits-ci-service"}, NamesRevision: 1}
	if twin != "" {
		in.BackupURL = &twin
	}
	if main != "" {
		in.MainBranch = &main
	}
	if _, err := f.rows.Upsert(context.Background(), id, in); err != nil {
		t.Fatal(err)
	}
}

// bare makes the repository with main, a release tag and a side branch.
func (f *fx) bare(t *testing.T, id string) (main string) {
	t.Helper()
	r, err := f.repos.Create(context.Background(), id, "main")
	if err != nil {
		t.Fatal(err)
	}
	main = testkit.Commit(t, r, "", testkit.Text(map[string]string{"README.md": "# ci\n"}), nil, "chore(platform): seed\n")
	testkit.SetRef(t, r, "refs/heads/main", main)
	testkit.SetRef(t, r, "refs/tags/"+tag, main)
	side := testkit.Commit(t, r, main, testkit.Text(map[string]string{"side.txt": "x\n"}), nil, "feat(qits-1): side\n")
	testkit.SetRef(t, r, "refs/heads/ticket/qits-1", side)
	return main
}

func (f *fx) repository(t *testing.T) *gitrepo.Repo {
	t.Helper()
	r := testkit.Repo(t, f.repos, repoID)
	if r == nil {
		t.Fatal("no bare")
	}
	return r
}

func (f *fx) lastBackup(t *testing.T) *repositories.LastBackup {
	t.Helper()
	rep, err := f.rows.Get(context.Background(), repoID)
	if err != nil {
		t.Fatal(err)
	}
	return rep.LastBackup
}

func (f *fx) twinRef(t *testing.T, ref string) string {
	t.Helper()
	sha, err := f.forge.Repo(t, "org/qits-ci-service.git").RefSHA(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

func (f *fx) wantOutcome(t *testing.T, outcome, detail string) {
	t.Helper()
	b := f.lastBackup(t)
	if b == nil || b.Outcome != outcome || b.At == nil {
		t.Fatalf("last backup %+v, want %s", b, outcome)
	}
	if detail == "" && b.Detail != nil || detail != "" && (b.Detail == nil || !strings.Contains(*b.Detail, detail)) {
		t.Fatalf("detail %v, want %q", b.Detail, detail)
	}
}

func TestBackupPushesMainAndEveryTagAndNoOtherBranch(t *testing.T) {
	f := setup(t)
	main := f.bare(t, repoID)
	f.row(t, repoID, f.twin, "main")
	f.svc.BackupNow(context.Background(), repoID)
	f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeSucceeded.String(), "")
	if f.twinRef(t, "refs/heads/main") != main || f.twinRef(t, "refs/tags/"+tag) != main || f.twinRef(t, "refs/heads/ticket/qits-1") != "" {
		t.Fatal("the twin does not hold main and the tag alone")
	}
	if f.svc.Completed(repoID) != 1 {
		t.Fatalf("completed %d", f.svc.Completed(repoID))
	}
	// A deleted tag is never deleted on the twin by a backup.
	if _, err := f.repository(t).Run(context.Background(), nil, "update-ref", "-d", "refs/tags/"+tag); err != nil {
		t.Fatal(err)
	}
	f.svc.BackupNow(context.Background(), repoID)
	if f.twinRef(t, "refs/tags/"+tag) != main {
		t.Fatal("the backup deleted a tag on the twin")
	}
}

func TestBackupFollowsHeadWithoutAMainBranchOnTheRow(t *testing.T) {
	f := setup(t)
	main := f.bare(t, repoID)
	f.row(t, repoID, f.twin, "")
	f.svc.BackupNow(context.Background(), repoID)
	f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeSucceeded.String(), "")
	if f.twinRef(t, "refs/heads/main") != main {
		t.Fatal("main is not on the twin")
	}
}

func TestTheCredentialStaysInItsStore(t *testing.T) {
	f := setup(t)
	f.bare(t, repoID)
	f.row(t, repoID, f.twin, "main")
	f.svc.BackupNow(context.Background(), repoID)
	f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeSucceeded.String(), "")
	if seen := f.forge.Seen(); !strings.HasPrefix(seen[len(seen)-1], "Basic ") {
		t.Fatalf("the forge was not sent the credential: %q", seen)
	}
	// Nowhere on the volume but the store: not in the bare's config, refs
	// or logs, not in the push scratch.
	err := filepath.WalkDir(f.data, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || path == f.git.Credentials {
			return err
		}
		raw, err := os.ReadFile(path)
		if err == nil && bytes.Contains(raw, []byte(secret)) {
			t.Errorf("%s holds the credential", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, kv := range f.git.Env(false) {
		if strings.Contains(kv, secret) {
			t.Fatalf("the environment holds the credential: %s", kv)
		}
	}
	// Not in a refused backup's log line or recorded detail either.
	f.forge.Refuse(t, "org/qits-ci-service.git")
	r := f.repository(t)
	next := testkit.Commit(t, r, f.twinRef(t, "refs/heads/main"), testkit.Text(map[string]string{"b": "b\n"}), nil, "feat(qits-1): b\n")
	testkit.SetRef(t, r, "refs/heads/main", next)
	f.svc.BackupNow(context.Background(), repoID)
	f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeFailed.String(), "git push failed")
	if strings.Contains(f.log.String(), secret) || strings.Contains(*f.lastBackup(t).Detail, secret) {
		t.Fatal("the credential reached a log line or the row")
	}
}

func TestBackupFailures(t *testing.T) {
	ctx := context.Background()
	t.Run("no credential", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		_ = os.WriteFile(f.git.Credentials, nil, 0o600)
		f.svc.BackupNow(ctx, repoID)
		f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeAuthRequired.String(), "could not read Username")
		if !strings.Contains(f.log.String(), "sign in to its remote") {
			t.Fatalf("log: %s", f.log.String())
		}
	})
	t.Run("twin down", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		f.forge.Close()
		f.svc.BackupNow(ctx, repoID)
		f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeUnreachable.String(), "git push failed")
	})
	t.Run("push refused", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		f.forge.Refuse(t, "org/qits-ci-service.git")
		f.svc.BackupNow(ctx, repoID)
		f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeFailed.String(), "the forge refuses this push")
	})
	t.Run("locked ref", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		lock := filepath.Join(f.forge.Dir, "org", "qits-ci-service.git", "refs", "heads", "main.lock")
		if err := os.WriteFile(lock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		f.svc.BackupNow(ctx, repoID)
		f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeFailed.String(), "git push failed")
		if f.twinRef(t, "refs/heads/main") != "" {
			t.Fatal("main moved through a lock")
		}
	})
	t.Run("url this host does not push to", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, "file://"+f.forge.Dir+"/org/qits-ci-service.git", "main")
		f.svc.BackupNow(ctx, repoID)
		f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeFailed.String(), "not one this host pushes to")
		if f.twinRef(t, "refs/heads/main") != "" {
			t.Fatal("pushed to a file url")
		}
	})
	t.Run("no bare", func(t *testing.T) {
		f := setup(t)
		f.row(t, repoID, f.twin, "main")
		f.svc.BackupNow(ctx, repoID)
		f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeFailed.String(), "holds no repository")
	})
	t.Run("bad main branch", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "-x")
		f.svc.BackupNow(ctx, repoID)
		f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeFailed.String(), "not a branch name")
	})
	t.Run("unreadable head", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "")
		if err := os.WriteFile(filepath.Join(f.repository(t).Dir, "HEAD"), []byte("garbage\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		f.svc.BackupNow(ctx, repoID)
		if b := f.lastBackup(t); b == nil || b.Outcome != apigen.RepositoryRowLastBackupOutcomeFailed.String() {
			t.Fatalf("%+v", b)
		}
	})
	t.Run("unreadable directory", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		testkit.Unreadable(t, f.repos, repoID)
		f.svc.BackupNow(ctx, repoID)
		f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeFailed.String(), gitrepo.ErrUnreadable.Error())
	})
	t.Run("no twin and no row record nothing", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, "", "main")
		f.svc.BackupNow(ctx, repoID)
		f.svc.BackupNow(ctx, "0190a5b0-0000-7000-8000-00000000dead")
		if b := f.lastBackup(t); b != nil {
			t.Fatalf("recorded %+v", b)
		}
		if f.svc.Completed(repoID) != 1 {
			t.Fatal("not counted")
		}
	})
	t.Run("database fault", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		f.db.broken.Store("from repository r")
		f.svc.BackupNow(ctx, repoID)
		f.db.broken.Store("")
		f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeFailed.String(), "row could not be read")
		f.db.broken.Store("last_backup_succeeded_at = $2")
		f.svc.BackupNow(ctx, repoID)
		if !strings.Contains(f.log.String(), "could not be recorded") {
			t.Fatalf("log: %s", f.log.String())
		}
	})
}

func TestScheduleDebouncesAndFoldsMoves(t *testing.T) {
	f := setup(t)
	main := f.bare(t, repoID)
	f.row(t, repoID, f.twin, "main")
	f.svc.Debounce = 200 * time.Millisecond
	f.svc.Pushed(repoID, []refrules.Command{{Ref: "refs/heads/main"}})
	if !f.svc.Schedule(repoID) {
		t.Fatal("a second move did not fold into the waiting backup")
	}
	f.svc.Wait()
	if f.svc.Completed(repoID) != 1 || f.twinRef(t, "refs/heads/main") != main {
		t.Fatalf("completed %d", f.svc.Completed(repoID))
	}
	if f.svc.Schedule("") {
		t.Fatal("scheduled a backup of no repository")
	}
}

func TestEverythingStaysIdleWhileBackupsAreOff(t *testing.T) {
	f := setup(t)
	f.bare(t, repoID)
	f.row(t, repoID, f.twin, "main")
	f.svc.Enabled = false
	if f.svc.Schedule(repoID) || f.svc.Sweep(context.Background()) != 0 {
		t.Fatal("a backup ran while backups are off")
	}
	f.svc.Wait()
	if f.lastBackup(t) != nil || f.twinRef(t, "refs/heads/main") != "" {
		t.Fatal("something was pushed")
	}
}

func TestSweepBacksUpEveryRepositoryWithATwin(t *testing.T) {
	f := setup(t)
	f.bare(t, repoID)
	f.row(t, repoID, f.twin, "main")
	other := "0190a5b0-0000-7000-8000-0000000000c2"
	f.bare(t, other)
	if _, err := f.rows.Upsert(context.Background(), other, repositories.Input{ProjectID: project, ProjectSlug: "qits"}); err != nil {
		t.Fatal(err)
	}
	archivedID := "0190a5b0-0000-7000-8000-0000000000c3"
	archivedTwin := f.forge.Create(t, "org/qits-foo-service.git")
	f.bare(t, archivedID)
	if _, err := f.rows.Upsert(context.Background(), archivedID, repositories.Input{
		ProjectID: project, ProjectSlug: "qits", Name: ptr("archived_qits-foo-service"),
		MainBranch: ptr("main"), BackupURL: &archivedTwin, Archived: true,
	}); err != nil {
		t.Fatal(err)
	}
	if n := f.svc.Sweep(context.Background()); n != 1 {
		t.Fatalf("swept %d", n)
	}
	f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeSucceeded.String(), "")
	if rep, err := f.rows.Get(context.Background(), archivedID); err != nil || rep.LastBackup != nil {
		t.Fatalf("archived repo was swept: %+v %v", rep.LastBackup, err)
	}
	if sha, err := f.forge.Repo(t, "org/qits-foo-service.git").RefSHA(context.Background(), "refs/heads/main"); err != nil || sha != "" {
		t.Fatalf("archived twin received a push: %q %v", sha, err)
	}
	f.db.broken.Store("backup_url is not null")
	if n := f.svc.Sweep(context.Background()); n != 0 || !strings.Contains(f.log.String(), "could not list") {
		t.Fatalf("swept %d on a fault", n)
	}
}

func TestRunSweepsOnItsInterval(t *testing.T) {
	f := setup(t)
	f.bare(t, repoID)
	f.row(t, repoID, f.twin, "main")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.svc.Run(ctx, 20*time.Millisecond); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for f.svc.Completed(repoID) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
	if f.svc.Completed(repoID) == 0 {
		t.Fatal("no sweep ran")
	}
}

func TestExclusivelyHoldsTheBackupLock(t *testing.T) {
	f := setup(t)
	f.bare(t, repoID)
	f.row(t, repoID, f.twin, "main")
	entered := make(chan struct{})
	release := make(chan struct{})
	go f.svc.Exclusively(repoID, func() { close(entered); <-release })
	<-entered
	finished := make(chan struct{})
	go func() { f.svc.BackupNow(context.Background(), repoID); close(finished) }()
	select {
	case <-finished:
		t.Fatal("a backup ran inside the exclusive section")
	case <-time.After(200 * time.Millisecond):
	}
	close(release)
	<-finished
}

// commit puts n commits on main and answers its new tip.
func (f *fx) commit(t *testing.T, n int) string {
	t.Helper()
	r := f.repository(t)
	tip, err := r.RefSHA(context.Background(), "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		tip = testkit.Commit(t, r, tip, testkit.Text(map[string]string{"n.txt": strings.Repeat("x", i+1) + "\n"}), nil, "feat(qits-1): more\n")
	}
	testkit.SetRef(t, r, "refs/heads/main", tip)
	return tip
}

func unsynced(b *repositories.LastBackup) string {
	if b.UnsyncedCommits == nil {
		return "null"
	}
	return strconv.Itoa(int(*b.UnsyncedCommits))
}

func TestTheLastBackupSaysWhenOneSucceededAndWhatTheTwinMisses(t *testing.T) {
	ctx := context.Background()
	t.Run("never succeeded", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		f.forge.Refuse(t, "org/qits-ci-service.git")
		f.svc.BackupNow(ctx, repoID)
		f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeFailed.String(), "git push failed")
		if b := f.lastBackup(t); b.SucceededAt != nil || b.UnsyncedCommits != nil {
			t.Fatalf("succeededAt %v, unsynced %s", b.SucceededAt, unsynced(b))
		}
	})
	t.Run("success, then a failure counts", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		f.svc.BackupNow(ctx, repoID)
		f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeSucceeded.String(), "")
		ok := f.lastBackup(t)
		if ok.SucceededAt == nil || *ok.SucceededAt != *ok.At || unsynced(ok) != "0" {
			t.Fatalf("after a success: %+v, unsynced %s", ok, unsynced(ok))
		}
		f.commit(t, 3)
		f.forge.Refuse(t, "org/qits-ci-service.git")
		f.svc.BackupNow(ctx, repoID)
		f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeFailed.String(), "git push failed")
		b := f.lastBackup(t)
		if b.SucceededAt == nil || *b.SucceededAt != *ok.SucceededAt || unsynced(b) != "3" {
			t.Fatalf("after a failure: succeededAt %v, unsynced %s", b.SucceededAt, unsynced(b))
		}
		// Without a twin the count says nothing.
		if _, err := f.db.Exec(ctx, "update repository set backup_url = null where id = $1", repoID); err != nil {
			t.Fatal(err)
		}
		if b := f.lastBackup(t); b.SucceededAt == nil || b.UnsyncedCommits != nil {
			t.Fatalf("without a twin: succeededAt %v, unsynced %s", b.SucceededAt, unsynced(b))
		}
	})
	t.Run("a failure that cannot count", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		f.svc.BackupNow(ctx, repoID)
		// main is gone: the bare holds the sha, but there is nothing to count to.
		if _, err := f.repository(t).Run(ctx, nil, "update-ref", "-d", "refs/heads/main"); err != nil {
			t.Fatal(err)
		}
		f.svc.BackupNow(ctx, repoID)
		f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeFailed.String(), "holds no main")
		if b := f.lastBackup(t); b.SucceededAt == nil || b.UnsyncedCommits != nil {
			t.Fatalf("succeededAt %v, unsynced %s", b.SucceededAt, unsynced(b))
		}
	})
	t.Run("a sha the bare no longer holds", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		f.svc.BackupNow(ctx, repoID)
		if _, err := f.db.Exec(ctx, "update repository set last_backup_sha = $1 where id = $2",
			strings.Repeat("ab", 20), repoID); err != nil {
			t.Fatal(err)
		}
		f.commit(t, 1)
		f.forge.Refuse(t, "org/qits-ci-service.git")
		f.svc.BackupNow(ctx, repoID)
		if b := f.lastBackup(t); b.Outcome != apigen.RepositoryRowLastBackupOutcomeFailed.String() || b.UnsyncedCommits != nil {
			t.Fatalf("%+v, unsynced %s", b, unsynced(b))
		}
	})
	t.Run("the sha cannot be read", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		f.svc.BackupNow(ctx, repoID)
		f.commit(t, 1)
		f.forge.Refuse(t, "org/qits-ci-service.git")
		f.db.broken.Store("select last_backup_sha")
		f.svc.BackupNow(ctx, repoID)
		f.db.broken.Store("")
		if b := f.lastBackup(t); b.Outcome != apigen.RepositoryRowLastBackupOutcomeFailed.String() || b.UnsyncedCommits != nil {
			t.Fatalf("%+v, unsynced %s", b, unsynced(b))
		}
	})
	t.Run("the reset records what it pushed", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		f.forge.Refuse(t, "org/qits-ci-service.git")
		f.svc.BackupNow(ctx, repoID)
		if err := os.Remove(filepath.Join(f.forge.Dir, "org", "qits-ci-service.git", "hooks", "pre-receive")); err != nil {
			t.Fatal(err)
		}
		tip := f.commit(t, 2)
		if _, err := f.svc.ResetTwin(ctx, repoID, "why", "me"); err != nil {
			t.Fatal(err)
		}
		b := f.lastBackup(t)
		if b.Outcome != apigen.RepositoryRowLastBackupOutcomeSucceeded.String() || b.SucceededAt == nil || unsynced(b) != "0" || f.twinRef(t, "refs/heads/main") != tip {
			t.Fatalf("%+v, unsynced %s", b, unsynced(b))
		}
	})
}

func TestBackupViaProjectEgressWithoutCredentials(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	main := f.bare(t, repoID)
	// Clear git-credentials so fallback cannot succeed.
	if err := os.WriteFile(f.git.Credentials, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// Seed the project wrapper repository with .config/qits/egress.yml on refs/heads/main.
	const (
		wrapperID    = "0190a5b0-0000-7000-8000-00000000000w"
		serviceToken = "svc-egress-backup-bearer"
		routePrefix  = "/project-" + project + "-github-backup"
	)
	wr, err := f.repos.Create(ctx, wrapperID, "main")
	if err != nil {
		t.Fatal(err)
	}
	egressYML := "version: 1\nroutes:\n  - name: github-backup\n    target: https://github.com/org\n    for: application:qits-githost-goservice\n    methods: [GET, POST]\n"
	wCommit := testkit.Commit(t, wr, "", testkit.Text(map[string]string{forge.EgressConfigPath: egressYML}), nil, "chore: egress\n")
	testkit.SetRef(t, wr, "refs/heads/main", wCommit)
	if _, err := f.rows.Upsert(ctx, wrapperID, repositories.Input{
		ProjectID: project, ProjectSlug: "qits", Name: ptr("qits-qits"), MainBranch: ptr("main"),
		Archetype: ptr(apigen.RepositoryArchetypeProject.String()), Names: []string{"qits-qits"}, NamesRevision: 1,
	}); err != nil {
		t.Fatal(err)
	}

	var proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+serviceToken {
			w.Header().Set("WWW-Authenticate", `Bearer realm="qits-egress"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !strings.HasPrefix(r.URL.Path, routePrefix+"/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		proxyHits.Add(1)
		target := f.forge.URL + "/org" + strings.TrimPrefix(r.URL.Path, routePrefix)
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		body, _ := io.ReadAll(r.Body)
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target, bytes.NewReader(body))
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		req.Header = r.Header.Clone()
		req.Header.Del("Authorization")
		req.Header.Del("Accept-Encoding")
		req.SetBasicAuth(f.forge.User, f.forge.Password)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxy.Close()

	// Default Protocols ("https") + EgressResolver reading the wrapper repo from disk.
	resolver := &forge.EgressResolver{BaseURL: proxy.URL, DB: f.db, Repos: f.repos}
	f.git.Protocols = ""
	f.git.Egress = &forge.EgressConfig{
		BaseURL: proxy.URL,
		Token:   func(context.Context) (string, error) { return serviceToken, nil },
		Resolve: resolver.Resolve,
	}

	f.row(t, repoID, "https://github.com/org/qits-ci-service.git", "main")
	f.svc.BackupNow(ctx, repoID)
	f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeSucceeded.String(), "")
	if proxyHits.Load() == 0 {
		t.Fatal("backup did not route through egress proxy")
	}
	if f.twinRef(t, "refs/heads/main") != main || f.twinRef(t, "refs/tags/"+tag) != main {
		t.Fatal("twin did not receive main and tag via egress")
	}
}
