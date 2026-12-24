package backup_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/backup"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func (f *fx) forgeRepo(t *testing.T) *gitrepo.Repo {
	t.Helper()
	return f.forge.Repo(t, "org/qits-ci-service.git")
}

// twinCommit writes a commit on the twin's main.
func (f *fx) twinCommit(t *testing.T, parent, file string) string {
	t.Helper()
	r := f.forgeRepo(t)
	c := testkit.Commit(t, r, parent, testkit.Text(map[string]string{file: file + "\n"}), nil, "chore: "+file+"\n")
	testkit.SetRef(t, r, "refs/heads/main", c)
	return c
}

func wantRefusal(t *testing.T, err error, status int, code string) {
	t.Helper()
	var r *backup.Refusal
	if !errors.As(err, &r) || r.Status != status || r.Code != code {
		t.Fatalf("got %v, want %d %s", err, status, code)
	}
}

func TestResetFastForwardsATwinWithNoMainOrBehind(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	main := f.bare(t, repoID)
	f.row(t, repoID, f.twin, "main")
	r, err := f.svc.ResetTwin(ctx, repoID, " seeded by hand ", "person")
	if err != nil || r.Kind != apigen.RepositoryBackupResetKindFastForward.String() || r.TwinShaBefore != nil || r.PushedSha != main || r.Reason != "seeded by hand" ||
		r.DecidedBy != "person" || f.twinRef(t, "refs/heads/main") != main || f.twinRef(t, "refs/tags/"+tag) != main {
		t.Fatalf("%+v %v", r, err)
	}
	next := testkit.Commit(t, f.repository(t), main, testkit.Text(map[string]string{"n": "n\n"}), nil, "feat(qits-1): n\n")
	testkit.SetRef(t, f.repository(t), "refs/heads/main", next)
	r, err = f.svc.ResetTwin(ctx, repoID, "behind", "person")
	if err != nil || r.Kind != apigen.RepositoryBackupResetKindFastForward.String() || *r.TwinShaBefore != main || f.twinRef(t, "refs/heads/main") != next {
		t.Fatalf("%+v %v", r, err)
	}
	f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeSucceeded.String(), "")
	list, err := f.svc.Resets(ctx, repoID)
	if err != nil || len(list) != 2 || list[0].Reason != "behind" || list[1].TwinShaBefore != nil {
		t.Fatalf("%+v %v", list, err)
	}
}

// leaving is the database of a caller who leaves when the statements whose sql
// contains at are due.
type leaving struct {
	repositories.DB
	at    string
	leave func()
}

func (l *leaving) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if strings.Contains(sql, l.at) {
		l.leave()
	}
	return l.DB.Exec(ctx, sql, args...)
}

// The twin has moved, so that is recorded also when the caller leaves before
// it is (qits-4800).
func TestAResetIsRecordedWhenItsCallerLeaves(t *testing.T) {
	for _, at := range []string{"name: RecordBackupSuccess", "name: InsertBackupReset"} {
		t.Run(at, func(t *testing.T) {
			f := setup(t)
			main := f.bare(t, repoID)
			f.row(t, repoID, f.twin, "main")
			ctx, leave := context.WithCancel(context.Background())
			defer leave()
			f.db.DB = &leaving{f.db.DB, at, leave}
			if _, err := f.svc.ResetTwin(ctx, repoID, "why", "person"); err != nil || ctx.Err() == nil || f.twinRef(t, "refs/heads/main") != main {
				t.Fatalf("err %v, context %v", err, ctx.Err())
			}
			list, err := f.svc.Resets(context.Background(), repoID)
			if err != nil || len(list) != 1 || list[0].PushedSha != main || list[0].DecidedBy != "person" {
				t.Errorf("the reset is not recorded: %+v %v", list, err)
			}
			f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeSucceeded.String(), "")
			if log := f.log.String(); strings.Contains(log, "level=ERROR") || strings.Contains(log, "level=WARN") {
				t.Errorf("log: %s", log)
			}
		})
	}
}

func TestResetReplacesAnUnrelatedSeedUnderALease(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	main := f.bare(t, repoID)
	f.row(t, repoID, f.twin, "main")
	seed := f.twinCommit(t, "", "README-by-the-forge")
	f.svc.BackupNow(ctx, repoID)
	f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeFailed.String(), "git push failed")
	r, err := f.svc.ResetTwin(ctx, repoID, "the forge seeded a README", "desk")
	if err != nil || r.Kind != apigen.RepositoryBackupResetKindUnrelatedReset.String() || *r.TwinShaBefore != seed || f.twinRef(t, "refs/heads/main") != main {
		t.Fatalf("%+v %v", r, err)
	}
	f.wantOutcome(t, apigen.RepositoryRowLastBackupOutcomeSucceeded.String(), "")
	// The bare took nothing of the twin's.
	if _, err := f.repository(t).Run(ctx, nil, "cat-file", "-e", seed); err == nil {
		t.Fatal("the twin's seed reached the bare")
	}
}

func TestResetRefusesATwinThatHoldsWorkOfItsOwn(t *testing.T) {
	ctx := context.Background()
	t.Run("ahead", func(t *testing.T) {
		f := setup(t)
		main := f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		f.svc.BackupNow(ctx, repoID)
		ahead := f.twinCommit(t, main, "extra")
		_, err := f.svc.ResetTwin(ctx, repoID, "why", "person")
		wantRefusal(t, err, 409, "twin-ahead")
		if f.twinRef(t, "refs/heads/main") != ahead {
			t.Fatal("the twin moved")
		}
	})
	t.Run("diverged", func(t *testing.T) {
		f := setup(t)
		main := f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		f.svc.BackupNow(ctx, repoID)
		f.twinCommit(t, main, "theirs")
		ours := testkit.Commit(t, f.repository(t), main, testkit.Text(map[string]string{"ours": "o\n"}), nil, "feat(qits-1): ours\n")
		testkit.SetRef(t, f.repository(t), "refs/heads/main", ours)
		_, err := f.svc.ResetTwin(ctx, repoID, "why", "person")
		wantRefusal(t, err, 409, "twin-diverged")
		if list, _ := f.svc.Resets(ctx, repoID); len(list) != 0 {
			t.Fatal("a refused reset was recorded")
		}
	})
}

func TestResetRefusals(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	_, err := f.svc.ResetTwin(ctx, repoID, "why", "person")
	wantRefusal(t, err, 404, "no-such-repository")
	f.row(t, repoID, "", "main")
	_, err = f.svc.ResetTwin(ctx, repoID, "  ", "person")
	wantRefusal(t, err, 400, "bad-request")
	_, err = f.svc.ResetTwin(ctx, repoID, "why", "person")
	wantRefusal(t, err, 409, "no-backup-twin")
	f.row(t, repoID, f.twin, "main")
	_, err = f.svc.ResetTwin(ctx, repoID, "why", "person")
	wantRefusal(t, err, 409, "no-backup-target")
	if _, err := f.repos.Create(ctx, repoID, "main"); err != nil {
		t.Fatal(err)
	}
	_, err = f.svc.ResetTwin(ctx, repoID, "why", "person")
	wantRefusal(t, err, 409, "no-main")
	if err := (&backup.Refusal{Detail: "d"}).Error(); err != "d" {
		t.Fatal(err)
	}
}

func TestResetFailuresOfTheTwin(t *testing.T) {
	ctx := context.Background()
	t.Run("twin down", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		f.forge.Close()
		_, err := f.svc.ResetTwin(ctx, repoID, "why", "person")
		wantRefusal(t, err, 502, "twin-unreadable")
	})
	t.Run("push refused", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		f.forge.Refuse(t, "org/qits-ci-service.git")
		_, err := f.svc.ResetTwin(ctx, repoID, "why", "person")
		wantRefusal(t, err, 502, "push-failed")
	})
	t.Run("twin moved", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		hook := filepath.Join(f.forge.Dir, "org", "qits-ci-service.git", "hooks", "pre-receive")
		_ = os.WriteFile(hook, []byte("#!/bin/sh\necho 'error: cannot lock ref: stale info' >&2\nexit 1\n"), 0o755)
		_, err := f.svc.ResetTwin(ctx, repoID, "why", "person")
		wantRefusal(t, err, 409, "twin-moved")
	})
	t.Run("twin fetch refused", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		f.twinCommit(t, "", "seed")
		f.forge.FailFetches()
		_, err := f.svc.ResetTwin(ctx, repoID, "why", "person")
		wantRefusal(t, err, 502, "twin-unreadable")
		if !strings.Contains(err.Error(), "could not be fetched") {
			t.Fatalf("%v", err)
		}
	})
	t.Run("record lost", func(t *testing.T) {
		f := setup(t)
		f.bare(t, repoID)
		f.row(t, repoID, f.twin, "main")
		f.db.broken.Store("insert into repository_backup_reset")
		r, err := f.svc.ResetTwin(ctx, repoID, "why", "person")
		if err != nil || r.Kind != apigen.RepositoryBackupResetKindFastForward.String() || !strings.Contains(f.log.String(), "could not be recorded") {
			t.Fatalf("%+v %v", r, err)
		}
	})
}

func TestResetsOfAnUnknownRepositoryAndOnAFault(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	if _, err := f.svc.Resets(ctx, repoID); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	f.row(t, repoID, f.twin, "main")
	f.db.broken.Store("from repository_backup_reset")
	if _, err := f.svc.Resets(ctx, repoID); err == nil {
		t.Fatal("no fault")
	}
	f.db.broken.Store("from repository r")
	var r *backup.Refusal
	if _, err := f.svc.ResetTwin(ctx, repoID, "why", "person"); err == nil || errors.As(err, &r) {
		t.Fatalf("a fault answered %v", err)
	}
}

func TestSyncStatus(t *testing.T) {
	ctx := context.Background()
	f := setup(t)
	if _, err := f.svc.SyncStatus(ctx, repoID); !errors.Is(err, repositories.ErrNotFound) {
		t.Fatalf("%v", err)
	}
	f.row(t, repoID, "", "main")
	if st, err := f.svc.SyncStatus(ctx, repoID); err != nil || st != (backup.Status{RemoteReachable: true}) {
		t.Fatalf("no bare, no twin: %+v %v", st, err)
	}
	main := f.bare(t, repoID)
	if st, err := f.svc.SyncStatus(ctx, repoID); err != nil || st.Branch != "main" || !st.RemoteReachable || st.RemoteExists {
		t.Fatalf("no twin: %+v %v", st, err)
	}
	f.row(t, repoID, f.twin, "main")
	if st, _ := f.svc.SyncStatus(ctx, repoID); !st.RemoteReachable || st.RemoteExists {
		t.Fatalf("an empty twin: %+v", st)
	}
	f.svc.BackupNow(ctx, repoID)
	if st, _ := f.svc.SyncStatus(ctx, repoID); !st.RemoteExists || *st.Ahead != 0 || *st.Behind != 0 {
		t.Fatalf("in step: %+v", st)
	}
	f.twinCommit(t, main, "theirs")
	ours := testkit.Commit(t, f.repository(t), main, testkit.Text(map[string]string{"o": "o\n"}), nil, "feat(qits-1): o\n")
	next := testkit.Commit(t, f.repository(t), ours, testkit.Text(map[string]string{"p": "p\n"}), nil, "feat(qits-1): p\n")
	testkit.SetRef(t, f.repository(t), "refs/heads/main", next)
	if st, _ := f.svc.SyncStatus(ctx, repoID); *st.Ahead != 2 || *st.Behind != 1 {
		t.Fatalf("diverged: %+v", st)
	}
	f.forge.FailFetches()
	if st, _ := f.svc.SyncStatus(ctx, repoID); !st.RemoteExists || st.Ahead != nil || st.Behind != nil {
		t.Fatalf("uncounted: %+v", st)
	}
	f.signOut(t)
	if st, _ := f.svc.SyncStatus(ctx, repoID); st.RemoteReachable || st.RemoteExists {
		t.Fatalf("without a credential: %+v", st)
	}
	f.row(t, repoID, "file:///tmp/x.git", "main")
	if st, _ := f.svc.SyncStatus(ctx, repoID); st.RemoteReachable {
		t.Fatalf("a refused url: %+v", st)
	}
	f.db.broken.Store("from repository r")
	if _, err := f.svc.SyncStatus(ctx, repoID); err == nil {
		t.Fatal("no fault")
	}
}

func TestSyncStatusWithoutMainOnTheHost(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.row(t, repoID, f.twin, "main")
	if _, err := f.repos.Create(ctx, repoID, "main"); err != nil {
		t.Fatal(err)
	}
	if st, err := f.svc.SyncStatus(ctx, repoID); err != nil || !st.RemoteReachable || st.RemoteExists || st.Branch != "main" {
		t.Fatalf("%+v %v", st, err)
	}
}

func (f *fx) signOut(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(f.git.Credentials, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}
