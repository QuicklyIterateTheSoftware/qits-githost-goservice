// Package backup keeps every repository's backup twin on its outside forge
// in step with this host (qits-3386, epic qits-3368; qits-projects'
// BackupPushService and RepositoryService.backupToTwin): main and every tag,
// never another branch, never a deletion, never by force.
//
// Two triggers. Every ref move this host announces (a push or a REST
// primitive) schedules a backup of its repository, debounced so one push of
// several refs is one backup. A sweep every interval backs up every
// repository with a twin, which heals a missed trigger, an unreachable forge
// or an expired credential. Runs of one repository are one at a time.
//
// Nothing here pushes anywhere but a row's stored backup url, which the
// catalog holds to the wrapper's forge (wrapper.BackupTarget). With backups
// off (QITS_GITHOST_BACKUP_ENABLED=false) both triggers stay idle.
package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
)

// Service backs repositories up to their twins.
type Service struct {
	Rows  *repositories.Rows
	Repos *gitrepo.Store
	Git   *forge.Git
	// Enabled is the backup switch (QITS_GITHOST_BACKUP_ENABLED).
	Enabled bool
	// Debounce is how long a scheduled backup waits for the rest of a push.
	Debounce time.Duration
	Log      *slog.Logger

	mu    sync.Mutex
	repos map[string]*state
	runs  sync.WaitGroup
}

// state is one repository's debounce flag, run lock and run count.
type state struct {
	scheduled bool
	running   sync.Mutex
	completed atomic.Int64
}

func (s *Service) state(id string) *state {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.repos == nil {
		s.repos = map[string]*state{}
	}
	st := s.repos[id]
	if st == nil {
		st = &state{}
		s.repos[id] = st
	}
	return st
}

// Idle reports that no backup runs: backups are off.
func (s *Service) Idle() bool { return !s.Enabled }

// Completed is how many backup runs of id have finished.
func (s *Service) Completed(id string) int64 { return s.state(id).completed.Load() }

// Wait waits for every scheduled backup to finish.
func (s *Service) Wait() { s.runs.Wait() }

// Pushed schedules a backup of the repository the moves are in. It is an
// events.PushListener and returns at once.
func (s *Service) Pushed(repoID string, _ []refrules.Command) { s.Schedule(repoID) }

var _ events.PushListener = (*Service)(nil)

// Schedule backs id up after Debounce, folding into a backup already
// waiting. It reports whether a backup is waiting now; it returns at once.
func (s *Service) Schedule(id string) bool {
	if s.Idle() || id == "" {
		return false
	}
	st := s.state(id)
	s.mu.Lock()
	if st.scheduled {
		s.mu.Unlock()
		return true
	}
	st.scheduled = true
	s.mu.Unlock()
	s.runs.Add(1)
	go func() {
		defer s.runs.Done()
		time.Sleep(s.Debounce)
		// Cleared before the push: a move that comes during the push may be
		// one the push missed, so it schedules its own.
		s.mu.Lock()
		st.scheduled = false
		s.mu.Unlock()
		s.BackupNow(context.Background(), id)
	}()
	return true
}

// Sweep backs up every active (non-archived) repository with a twin, one
// after the other. It returns how many it tried.
func (s *Service) Sweep(ctx context.Context) int {
	if s.Idle() {
		return 0
	}
	ids, err := store.New(s.Rows.DB).RepositoriesWithBackupTwin(ctx)
	if err != nil {
		s.Log.Warn("the backup sweep could not list the repositories", "error", err)
		return 0
	}
	for _, id := range ids {
		s.BackupNow(ctx, id)
	}
	return len(ids)
}

// Run sweeps every interval until ctx ends.
func (s *Service) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Sweep(ctx)
		}
	}
}

// Exclusively runs fn under id's backup lock, so no backup of id overlaps
// it: a backup that read the tags before fn deleted one would push it back.
func (s *Service) Exclusively(id string, fn func()) {
	st := s.state(id)
	st.running.Lock()
	defer st.running.Unlock()
	fn()
}

// errNothing is a repository with no twin, or no row: nothing to back up,
// and nothing to record.
// maxSaid is how much of a forge's words the log takes: more than the row, for
// a refusal that names many places.
const maxSaid = 8000

var errNothing = errors.New("backup: nothing to back up")

// BackupNow backs id up now, under its lock, and records how it went on the
// row. It never fails: a failure is the row's lastBackup and a log line.
func (s *Service) BackupNow(ctx context.Context, id string) {
	st := s.state(id)
	st.running.Lock()
	defer func() {
		st.completed.Add(1)
		st.running.Unlock()
	}()
	t, sha, err := s.backup(ctx, id)
	switch {
	case errors.Is(err, errNothing):
		return
	case err == nil:
		s.succeeded(ctx, id, sha)
	case errors.Is(err, gitrepo.ErrUnreadable):
		// The row's detail is shown to its readers: the cause is the log's.
		s.Log.Error("a backup could not read the repository", "repository", id, "error", err)
		s.failed(ctx, id, apigen.RepositoryRowLastBackupOutcomeFailed.String(), gitrepo.ErrUnreadable.Error(), nil)
	default:
		text := err.Error()
		outcome := forge.Classify(text)
		if outcome == apigen.RepositoryRowLastBackupOutcomeAuthRequired.String() {
			s.Log.Warn("a backup was refused for want of credentials; sign in to its remote, which fixes every repository on that host",
				"repository", id, "detail", forge.ShortDetail(text))
		} else {
			s.Log.Warn("a backup failed", "repository", id, "outcome", outcome, "detail", forge.ShortDetail(text),
				"forge", forge.Said(text, maxSaid))
		}
		s.failed(ctx, id, outcome, forge.ShortDetail(text), s.unsynced(ctx, id, t))
	}
}

// backup pushes main and every tag to the twin. sha is the main it pushed:
// main is read first and pushed by sha, so the record names exactly what
// the twin got.
func (s *Service) backup(ctx context.Context, id string) (t target, sha string, err error) {
	if t, err = s.target(ctx, id); err != nil {
		return t, "", err
	}
	ref := "refs/heads/" + t.branch
	if sha, err = t.repo.RefSHA(ctx, ref); err != nil {
		return t, "", err
	}
	if sha == "" {
		return t, "", fmt.Errorf("the git host holds no %s; there is nothing to back up", t.branch)
	}
	_, err = s.Git.RunRemote(ctx, t.row.ProjectID, t.repo.Dir, t.url, []string{"push", "--end-of-options"}, sha+":"+ref, "refs/tags/*:refs/tags/*")
	return t, sha, err
}

// unsynced counts the commits of main after the sha the last successful
// backup pushed. nil when it cannot tell: no bare, no main, no success
// recorded, or a sha the bare no longer holds.
func (s *Service) unsynced(ctx context.Context, id string, t target) *int32 {
	if t.repo == nil || t.branch == "" {
		return nil
	}
	last, err := store.New(s.Rows.DB).LastBackupSha(ctx, id)
	if err != nil || !last.Valid {
		return nil
	}
	if _, ok, err := t.repo.ResolveCommit(ctx, last.String); err != nil || !ok {
		return nil
	}
	main, err := t.repo.RefSHA(ctx, "refs/heads/"+t.branch)
	if err != nil || main == "" {
		return nil
	}
	out, err := t.repo.Run(ctx, nil, "rev-list", "--count", last.String+".."+main)
	if err != nil {
		return nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 32)
	if err != nil {
		return nil
	}
	c := int32(n)
	return &c
}

// target is what a push to a repository's twin needs.
type target struct {
	row    repositories.Repository
	repo   *gitrepo.Repo
	url    string
	branch string
}

// target reads id's twin, bare and main branch. A repository with no row
// or no twin is errNothing.
func (s *Service) target(ctx context.Context, id string) (target, error) {
	row, err := s.Rows.Get(ctx, id)
	if errors.Is(err, repositories.ErrNotFound) {
		return target{}, errNothing
	}
	if err != nil {
		return target{}, fmt.Errorf("the repository row could not be read: %w", err)
	}
	if row.BackupURL == nil || *row.BackupURL == "" {
		return target{row: row}, errNothing
	}
	t := target{row: row, url: *row.BackupURL}
	if s.Git.Check(t.url) != nil {
		return t, errors.New("the stored backup url is not one this host pushes to")
	}
	if t.repo, err = s.Repos.Open(id); err != nil {
		return t, err
	}
	if t.repo == nil {
		return t, fmt.Errorf("the git host holds no repository %s", id)
	}
	if t.branch, err = mainBranch(ctx, t.repo, row); err != nil {
		return t, err
	}
	return t, nil
}

// mainBranch is the row's main branch, else the one HEAD names.
func mainBranch(ctx context.Context, repo *gitrepo.Repo, row repositories.Repository) (string, error) {
	branch := ""
	if row.MainBranch != nil {
		branch = strings.TrimSpace(*row.MainBranch)
	}
	if branch == "" {
		b, err := repo.DefaultBranch(ctx)
		if err != nil {
			return "", err
		}
		branch = b
	}
	if !gitrepo.BranchName(branch) {
		return "", fmt.Errorf("the main branch %q is not a branch name git takes", branch)
	}
	return branch, nil
}

// succeeded records a backup that pushed main at sha.
func (s *Service) succeeded(ctx context.Context, id, sha string) {
	p := store.RecordBackupSuccessParams{
		ID:            id,
		LastBackupAt:  pgtype.Timestamptz{Time: time.Now(), Valid: true},
		LastBackupSha: pgtype.Text{String: sha, Valid: true},
	}
	if _, err := store.New(s.Rows.DB).RecordBackupSuccess(ctx, p); err != nil {
		s.Log.Warn("the backup outcome could not be recorded", "repository", id, "outcome", apigen.RepositoryRowLastBackupOutcomeSucceeded.String(), "error", err)
	}
}

// failed records a failed backup and the commits the twin misses (nil:
// unknown). The last success stays.
func (s *Service) failed(ctx context.Context, id, outcome, detail string, unsynced *int32) {
	p := store.RecordBackupFailureParams{
		ID:                id,
		LastBackupAt:      pgtype.Timestamptz{Time: time.Now(), Valid: true},
		LastBackupOutcome: pgtype.Text{String: outcome, Valid: true},
		LastBackupDetail:  pgtype.Text{String: detail, Valid: true},
	}
	if unsynced != nil {
		p.LastBackupUnsynced = pgtype.Int4{Int32: *unsynced, Valid: true}
	}
	if _, err := store.New(s.Rows.DB).RecordBackupFailure(ctx, p); err != nil {
		s.Log.Warn("the backup outcome could not be recorded", "repository", id, "outcome", outcome, "error", err)
	}
}
