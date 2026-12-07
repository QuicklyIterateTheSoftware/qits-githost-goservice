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
// catalog holds to the wrapper's forge (wrapper.BackupTarget). While the
// follow of qits-projects' rows runs, qits-projects makes the backups, and
// both triggers stay idle.
package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

// Service backs repositories up to their twins.
type Service struct {
	Rows  *repositories.Rows
	Repos *gitrepo.Store
	Git   *forge.Git
	// Enabled is the backup switch (QITS_GITHOST_BACKUP_ENABLED).
	Enabled bool
	// Paused reports that the follow runs: qits-projects backs up, not this
	// host. nil is never paused.
	Paused func() bool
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

// Idle reports that no backup runs: backups are off, or the follow runs.
func (s *Service) Idle() bool { return !s.Enabled || s.Paused != nil && s.Paused() }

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

// Sweep backs up every repository with a twin, one after the other. It
// returns how many it tried.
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
	err := s.backup(ctx, id)
	switch {
	case errors.Is(err, errNothing):
		return
	case err == nil:
		s.record(ctx, id, forge.Succeeded, nil)
	default:
		text := err.Error()
		outcome := forge.Classify(text)
		if outcome == forge.AuthRequired {
			s.Log.Warn("a backup was refused for want of credentials; sign in to its remote, which fixes every repository on that host",
				"repository", id, "detail", forge.ShortDetail(text))
		} else {
			s.Log.Warn("a backup failed", "repository", id, "outcome", outcome, "detail", forge.ShortDetail(text))
		}
		detail := forge.ShortDetail(text)
		s.record(ctx, id, outcome, &detail)
	}
}

// backup pushes main and every tag to the twin.
func (s *Service) backup(ctx context.Context, id string) error {
	t, err := s.target(ctx, id)
	if err != nil {
		return err
	}
	_, err = s.Git.Run(ctx, t.repo.Dir, "push", "--end-of-options", t.url,
		"refs/heads/"+t.branch+":refs/heads/"+t.branch, "refs/tags/*:refs/tags/*")
	return err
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
		return t, fmt.Errorf("the backup url %s is not one this host pushes to", t.url)
	}
	if t.repo = s.Repos.Open(id); t.repo == nil {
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
	if !wrapper.BranchName(branch) {
		return "", fmt.Errorf("the main branch %q is not a branch name git takes", branch)
	}
	return branch, nil
}

// record writes how a backup went on the row; a success clears the detail.
func (s *Service) record(ctx context.Context, id, outcome string, detail *string) {
	p := store.RecordBackupOutcomeParams{
		ID:                id,
		LastBackupAt:      pgtype.Timestamptz{Time: time.Now(), Valid: true},
		LastBackupOutcome: pgtype.Text{String: outcome, Valid: true},
	}
	if detail != nil {
		p.LastBackupDetail = pgtype.Text{String: *detail, Valid: true}
	}
	if _, err := store.New(s.Rows.DB).RecordBackupOutcome(ctx, p); err != nil {
		s.Log.Warn("the backup outcome could not be recorded", "repository", id, "outcome", outcome, "error", err)
	}
}
