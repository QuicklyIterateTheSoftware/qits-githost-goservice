// Package follow copies qits-projects' repository rows into this host's
// repository table (qits-3384, epic qits-3368). Until the cutover
// (qits-3388) qits-projects is the only writer of the rows and this host
// follows it. The cutover turns the follow off by its setting first and
// removes this package next.
//
// One reconcile reads every project and each project's repositories from
// qits-projects, writes each row that is new or changed through the code the
// row write API uses, deletes the rows qits-projects no longer has, and then
// gives each row without a short slug one (shortslug.Assign). It runs at
// start, every interval, at once on a qits-projects event about a repository
// or a project (the listener), and shortly after qits-projects creates,
// renames or deletes a repository on this host (Nudge).
//
// What this host owns, the follow never writes: the short slug once set
// and the configuration warning.
package follow

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/shortslug"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
)

// ListenerID is the durable listener's consumer id. It is storage: never
// change it.
const ListenerID = "qits-githost-goservice.repository-follow"

// The qits-projects events that change repository rows. qits-projects
// publishes no event for a repository's create: Nudge and the
// interval cover that.
const (
	RepositoryRenamed    = "RepositoryRenamed"
	RepositoryArchived   = "RepositoryArchived"
	RepositoryUnarchived = "RepositoryUnarchived"
	RepositoryDeleted    = "RepositoryDeleted"
	ProjectCreated       = "ProjectCreated"
	ProjectChanged       = "ProjectChanged"
	ProjectDeleted       = "ProjectDeleted"
)

// Events are the event names the listener takes.
var Events = []string{
	RepositoryRenamed, RepositoryArchived, RepositoryUnarchived, RepositoryDeleted,
	ProjectCreated, ProjectChanged, ProjectDeleted,
}

// Follower keeps the repository rows equal to qits-projects'.
type Follower struct {
	Source Source
	Rows   *repositories.Rows
	// Interval is how often a reconcile runs without a cause.
	Interval time.Duration
	// NudgeDelays are when a reconcile runs after a Nudge. Empty: 1s and 5s.
	NudgeDelays []time.Duration
	// Timeout bounds one reconcile. Zero: 2 minutes.
	Timeout time.Duration
	Log     *slog.Logger

	once   sync.Once
	kick   chan struct{}
	mu     sync.Mutex
	status Status
}

// Counts are what one reconcile did.
type Counts struct {
	Created    int `json:"created"`
	Changed    int `json:"changed"`
	Deleted    int `json:"deleted"`
	Unchanged  int `json:"unchanged"`
	ShortSlugs int `json:"shortSlugs"`
}

// Status is the follow's state, for the status API and the metrics.
type Status struct {
	// LastSuccess is when the last reconcile that went through ended.
	LastSuccess time.Time
	// LastAttempt is when the last reconcile ended, whatever its outcome.
	LastAttempt time.Time
	// LastError is the last reconcile's error; "" after a success.
	LastError string
	// Last is what the last successful reconcile did.
	Last Counts
}

// lockKey names the advisory lock that lets one reconcile run at a time
// across the processes of a start-first deploy.
const lockKey = "qits-githost-goservice:follow"

func (f *Follower) init() {
	f.once.Do(func() { f.kick = make(chan struct{}, 1) })
}

// Trigger asks for a reconcile now. Calls while one is owed collapse into
// it. Safe on a nil Follower (the follow is off).
func (f *Follower) Trigger() {
	if f == nil {
		return
	}
	f.init()
	select {
	case f.kick <- struct{}{}:
	default:
	}
}

// Nudge asks for a reconcile shortly: qits-projects just created, renamed
// or deleted a repository on this host, and may not have committed its row
// yet. Safe on a nil Follower.
func (f *Follower) Nudge() {
	if f == nil {
		return
	}
	delays := f.NudgeDelays
	if len(delays) == 0 {
		delays = []time.Duration{time.Second, 5 * time.Second}
	}
	for _, d := range delays {
		time.AfterFunc(d, f.Trigger)
	}
}

// Listener is the durable listener on qits-projects' events: each one asks
// for a reconcile. A missed event is repaired by the next interval.
func (f *Follower) Listener() eventstream.Listener {
	return eventstream.Listener{
		ConsumerID: ListenerID,
		Names:      Events,
		Handle: func(context.Context, pgx.Tx, eventstream.Frame) error {
			f.Trigger()
			return nil
		},
	}
}

// Run reconciles at once, then every Interval and on each Trigger, until
// ctx ends.
func (f *Follower) Run(ctx context.Context) {
	f.init()
	t := time.NewTicker(f.Interval)
	defer t.Stop()
	for {
		f.runOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-f.kick:
		}
	}
}

func (f *Follower) runOnce(ctx context.Context) {
	timeout := f.Timeout
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	c, err := f.Reconcile(rctx)
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		f.log().Warn("repository follow: the reconcile failed; the rows stay as they are", "error", err)
		return
	}
	f.log().Info("repository follow: reconciled", "created", c.Created, "changed", c.Changed,
		"deleted", c.Deleted, "unchanged", c.Unchanged, "shortSlugs", c.ShortSlugs, "took", time.Since(start))
}

// Status returns the follow's state. A nil Follower has never run.
func (f *Follower) Status() Status {
	if f == nil {
		return Status{}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *Follower) record(c Counts, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := time.Now()
	f.status.LastAttempt = now
	if err != nil {
		f.status.LastError = err.Error()
		return
	}
	f.status.LastSuccess, f.status.LastError, f.status.Last = now, "", c
}

func (f *Follower) log() *slog.Logger {
	if f.Log != nil {
		return f.Log
	}
	return slog.Default()
}

// Reconcile makes the rows equal to qits-projects' once. When qits-projects
// cannot be read in full, no row changes.
func (f *Follower) Reconcile(ctx context.Context) (c Counts, err error) {
	defer func() { f.record(c, err) }()
	unlock, err := f.lock(ctx)
	if err != nil {
		return c, fmt.Errorf("take the follow lock: %w", err)
	}
	defer unlock()

	want, err := f.read(ctx)
	if err != nil {
		return c, err
	}
	q := store.New(f.Rows.DB)
	held, err := q.ListRepositories(ctx)
	if err != nil {
		return c, err
	}
	have := map[string]store.ListRepositoriesRow{}
	for _, r := range held {
		have[r.ID] = r
	}
	for _, w := range want.rows {
		old, ok := have[w.id]
		in := w.input
		if ok {
			// What this host owns stays as it is.
			in.ConfigWarning = text(old.ConfigWarning)
			if same(old, in) {
				c.Unchanged++
				continue
			}
		}
		if _, err := f.Rows.Upsert(ctx, w.id, in); err != nil {
			return c, fmt.Errorf("write repository %s: %w", w.id, err)
		}
		if ok {
			c.Changed++
		} else {
			c.Created++
		}
	}
	gone := []string{}
	for id := range have {
		if _, ok := want.byID[id]; !ok {
			gone = append(gone, id)
		}
	}
	slices.Sort(gone)
	switch {
	case len(want.rows) == 0 && len(gone) > 0:
		// A qits-projects with no repository at all is a wrong address or
		// an empty database, never the platform: keep the rows and their
		// short slugs.
		f.log().Warn("repository follow: qits-projects lists no repository; deleting none", "held", len(gone))
	default:
		for _, id := range gone {
			if err := f.Rows.Delete(ctx, id); err != nil && !errors.Is(err, repositories.ErrNotFound) {
				return c, fmt.Errorf("delete repository %s: %w", id, err)
			}
			c.Deleted++
		}
	}
	c.ShortSlugs, err = f.assignShortSlugs(ctx, want)
	return c, err
}

// lock takes the advisory lock in a transaction of its own and returns its
// release. A second process waits for the first.
func (f *Follower) lock(ctx context.Context) (func(), error) {
	tx, err := f.Rows.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(ctx, "select pg_advisory_xact_lock(hashtext($1))", lockKey); err != nil {
		_ = tx.Rollback(context.Background())
		return nil, err
	}
	return func() { _ = tx.Rollback(context.Background()) }, nil
}

// wanted is qits-projects' state: every row, by id.
type wanted struct {
	rows []row
	byID map[string]row
	// projects are the projects by slug order.
	projects []Project
}

type row struct {
	id       string
	slug     string // the project's slug
	declared bool
	input    repositories.Input
}

// read lists every project's repositories. Any failure fails the whole read.
func (f *Follower) read(ctx context.Context) (wanted, error) {
	w := wanted{byID: map[string]row{}}
	projects, err := f.Source.Projects(ctx)
	if err != nil {
		return w, err
	}
	slices.SortFunc(projects, func(a, b Project) int {
		return cmp.Or(cmp.Compare(a.Slug, b.Slug), cmp.Compare(a.ID, b.ID))
	})
	w.projects = projects
	for _, p := range projects {
		entries, err := f.Source.Repositories(ctx, p.ID)
		if err != nil {
			return w, err
		}
		for _, e := range entries {
			r := e.Repository
			if !gitrepo.ValidID(r.ID) {
				f.log().Warn("repository follow: qits-projects lists a repository whose id this host cannot store; skipped", "id", r.ID)
				continue
			}
			if _, dup := w.byID[r.ID]; dup {
				return w, fmt.Errorf("qits-projects lists repository %s twice", r.ID)
			}
			in := repositories.Input{
				ProjectID: p.ID, ProjectSlug: p.Slug, Name: r.Name, MainBranch: r.MainBranch,
				Archetype: r.Archetype, Component: r.Component, BackupURL: r.BackupURL, Archived: r.Archived,
			}
			if in.Archetype != nil && !repositories.ValidArchetype(*in.Archetype) {
				f.log().Warn("repository follow: an unknown archetype is stored as none", "id", r.ID, "archetype", *in.Archetype)
				in.Archetype = nil
			}
			if b := r.LastBackup; b != nil && repositories.ValidBackupOutcome(b.Outcome) {
				in.LastBackup = &repositories.BackupInput{Outcome: b.Outcome, At: micros(b.At), Detail: b.Detail}
			}
			x := row{id: r.ID, slug: p.Slug, declared: e.Declared, input: in}
			w.rows = append(w.rows, x)
			w.byID[r.ID] = x
		}
	}
	return w, nil
}

// micros is t to Postgres' precision, so a stored time compares equal.
func micros(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := t.Truncate(time.Microsecond).UTC()
	return &v
}

// same reports whether the held row already says what in says.
func same(old store.ListRepositoriesRow, in repositories.Input) bool {
	eq := func(a pgtype.Text, b *string) bool {
		if !a.Valid || b == nil {
			return !a.Valid && b == nil
		}
		return a.String == *b
	}
	backup := false
	switch b := in.LastBackup; {
	case b == nil:
		backup = !old.LastBackupOutcome.Valid && !old.LastBackupAt.Valid && !old.LastBackupDetail.Valid
	default:
		at := !old.LastBackupAt.Valid && b.At == nil ||
			old.LastBackupAt.Valid && b.At != nil && old.LastBackupAt.Time.Equal(*b.At)
		backup = old.LastBackupOutcome.Valid && old.LastBackupOutcome.String == b.Outcome && at && eq(old.LastBackupDetail, b.Detail)
	}
	return old.ProjectID == in.ProjectID && eq(old.ProjectSlug, &in.ProjectSlug) && eq(old.Name, in.Name) &&
		eq(old.MainBranch, in.MainBranch) && eq(old.Archetype, in.Archetype) && eq(old.Component, in.Component) &&
		eq(old.BackupUrl, in.BackupURL) && old.Archived == in.Archived && backup
}

// assignShortSlugs gives each row without a short slug one. A project's
// rows its wrapper declares come first, then the others; projects go by
// slug. A slug once set is never changed here.
func (f *Follower) assignShortSlugs(ctx context.Context, want wanted) (int, error) {
	held, err := store.New(f.Rows.DB).ListRepositories(ctx)
	if err != nil {
		return 0, err
	}
	taken := map[string]bool{}
	missing := map[string]map[bool]map[string]string{} // project slug -> declared -> name -> id
	for _, r := range held {
		if r.ShortSlug.Valid {
			taken[r.ShortSlug.String] = true
			continue
		}
		w, ok := want.byID[r.ID]
		if !ok || !r.Name.Valid || r.Name.String == "" {
			continue
		}
		if missing[w.slug] == nil {
			missing[w.slug] = map[bool]map[string]string{true: {}, false: {}}
		}
		missing[w.slug][w.declared][r.Name.String] = r.ID
	}
	n := 0
	for _, p := range want.projects {
		for _, declared := range []bool{true, false} {
			ids := missing[p.Slug][declared]
			if len(ids) == 0 {
				continue
			}
			for name, slug := range shortslug.Assign(p.Slug, slices.Sorted(maps.Keys(ids)), taken) {
				err := f.Rows.SetShortSlug(ctx, ids[name], slug)
				switch {
				case errors.Is(err, repositories.ErrSlugTaken):
					f.log().Warn("repository follow: a short slug was taken meanwhile; the next reconcile tries again", "repository", name, "shortSlug", slug)
					continue
				case err != nil:
					return n, fmt.Errorf("set the short slug of %s: %w", ids[name], err)
				}
				taken[slug] = true
				n++
			}
		}
	}
	return n, nil
}

func text(t pgtype.Text) *string {
	if !t.Valid {
		return nil
	}
	return &t.String
}
