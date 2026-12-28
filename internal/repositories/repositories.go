// Package repositories is the repository row (qits-3383, epic qits-3368):
// what qits-projects kept about a repository, moved to the githost, now its
// only writer; the row's names are the name index's (internal/names).
package repositories

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/shortslug"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
)

// Archetypes are the kinds a repository may be (qits-projects'
// RepositoryArchetype).
var Archetypes = []string{"PROJECT", "SERVICE", "DAEMON", "LIBRARY", "FRONTEND", "APP", "CLI", "IMAGE",
	"SERVICE_TEMPLATE", "FORK", "AGENT_CONFIG"}

// BackupOutcomes are how a backup can go (qits-projects' BackupOutcome).
var BackupOutcomes = []string{"SUCCEEDED", "AUTH_REQUIRED", "UNREACHABLE", "FAILED"}

// Repository is a row; Row is how the APIs answer it.
type Repository struct {
	ID            string
	Name          *string
	BackupURL     *string
	MainBranch    *string
	Archetype     *string
	Component     *string
	ProjectID     string
	LastBackup    *LastBackup
	CloneURL      *string
	ProjectSlug   *string
	ShortSlug     *string
	Archived      bool
	ArchivedAt    *string
	ConfigWarning *string
	// Names are every name the repository answers to, sorted.
	Names []string
	// NamesRevision orders the name set; -1 when nobody stated one.
	NamesRevision int64
}

// LastBackup is how the last backup went; null on Repository when there
// was none.
type LastBackup struct {
	Outcome string
	At      *string
	Detail  *string
	// SucceededAt is when a backup last succeeded; null when none did.
	SucceededAt *string
	// UnsyncedCommits is how many commits of main the twin misses: 0 after
	// a success, null when no backup succeeded, the count is unknown or
	// there is no twin.
	UnsyncedCommits *int32
}

// Input is a whole row as a writer states it. The short slug is not part of
// it: SetShortSlug sets that.
type Input struct {
	ProjectID     string
	ProjectSlug   string
	Name          *string
	MainBranch    *string
	Archetype     *string
	Component     *string
	BackupURL     *string
	Archived      bool
	ConfigWarning *string
	LastBackup    *BackupInput
	// Names, when not nil, is the whole name set at NamesRevision, applied
	// through the name index in the same transaction.
	Names         []string
	NamesRevision int64
}

// BackupInput is the last backup as a writer states it.
type BackupInput struct {
	Outcome string
	At      *time.Time
	Detail  *string
}

// DB is what the rows need of the database.
type DB interface {
	store.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Rows reads and writes the repository rows.
type Rows struct {
	DB DB
	// PublicURL is the clone URL origin; empty means no clone URL.
	PublicURL string
}

// ErrNotFound is a repository no row holds.
var ErrNotFound = errors.New("repositories: no such repository")

// ErrMalformedSlug is a short slug that does not match shortslug.Pattern.
var ErrMalformedSlug = errors.New("repositories: a short slug is 4 to 6 lowercase letters")

// ErrSlugTaken is a short slug another repository holds.
var ErrSlugTaken = errors.New("repositories: the short slug is taken")

type row = store.GetRepositoryRow

// Get returns one row.
func (x *Rows) Get(ctx context.Context, id string) (Repository, error) {
	q := store.New(x.DB)
	r, err := q.GetRepository(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Repository{}, ErrNotFound
	}
	if err != nil {
		return Repository{}, err
	}
	out, err := x.answer(ctx, q, []row{r})
	if err != nil {
		return Repository{}, err
	}
	return out[0], nil
}

// List returns every row, by project, then name.
func (x *Rows) List(ctx context.Context) ([]Repository, error) {
	q := store.New(x.DB)
	list, err := q.ListRepositories(ctx)
	if err != nil {
		return nil, err
	}
	rows := make([]row, len(list))
	for i, r := range list {
		rows[i] = row(r)
	}
	return x.answer(ctx, q, rows)
}

// ListProject returns a project's rows, by name. project is the project's
// id or slug; an id wins.
func (x *Rows) ListProject(ctx context.Context, project string) ([]Repository, error) {
	q := store.New(x.DB)
	id, err := projectID(ctx, q, project)
	if err != nil {
		return nil, err
	}
	list, err := q.ListProjectRepositories(ctx, id)
	if err != nil {
		return nil, err
	}
	rows := make([]row, len(list))
	for i, r := range list {
		rows[i] = row(r)
	}
	return x.answer(ctx, q, rows)
}

// projectID reads a project id or slug as the project's id: an id the
// index knows, else the project holding that slug, else the value as is.
func projectID(ctx context.Context, q *store.Queries, project string) (string, error) {
	known, err := q.ProjectExists(ctx, project)
	if err != nil || known {
		return project, err
	}
	id, err := q.ProjectIDBySlug(ctx, project)
	if errors.Is(err, pgx.ErrNoRows) {
		return project, nil
	}
	return id, err
}

// answer turns rows into answers, with their names and clone URLs.
func (x *Rows) answer(ctx context.Context, q *store.Queries, rows []row) ([]Repository, error) {
	ids := make([]string, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	held := map[string][]string{}
	if len(ids) > 0 {
		list, err := q.NamesOfRepositories(ctx, ids)
		if err != nil {
			return nil, err
		}
		for _, n := range list {
			held[n.RepositoryID] = append(held[n.RepositoryID], n.Name)
		}
	}
	out := make([]Repository, 0, len(rows))
	for _, r := range rows {
		rep := Repository{
			ID:            r.ID,
			Name:          text(r.Name),
			BackupURL:     text(r.BackupUrl),
			MainBranch:    text(r.MainBranch),
			Archetype:     text(r.Archetype),
			Component:     text(r.Component),
			ProjectID:     r.ProjectID,
			ProjectSlug:   text(r.ProjectSlug),
			ShortSlug:     text(r.ShortSlug),
			Archived:      r.Archived,
			ConfigWarning: text(r.ConfigWarning),
			Names:         held[r.ID],
			NamesRevision: names.NoRevision,
		}
		if r.ArchivedAt.Valid {
			at := events.JavaInstant(r.ArchivedAt.Time)
			rep.ArchivedAt = &at
		}
		if rep.Names == nil {
			rep.Names = []string{}
		}
		if r.NamesRevision.Valid {
			rep.NamesRevision = r.NamesRevision.Int64
		}
		if r.LastBackupOutcome.Valid {
			b := &LastBackup{Outcome: r.LastBackupOutcome.String, Detail: text(r.LastBackupDetail)}
			if r.LastBackupAt.Valid {
				at := events.JavaInstant(r.LastBackupAt.Time)
				b.At = &at
			}
			if r.LastBackupSucceededAt.Valid {
				at := events.JavaInstant(r.LastBackupSucceededAt.Time)
				b.SucceededAt = &at
			}
			if r.LastBackupUnsynced.Valid && rep.BackupURL != nil && *rep.BackupURL != "" {
				n := r.LastBackupUnsynced.Int32
				b.UnsyncedCommits = &n
			}
			rep.LastBackup = b
		}
		rep.CloneURL = CloneURL(x.PublicURL, rep.ProjectSlug, rep.Name)
		out = append(out, rep)
	}
	return out, nil
}

// CloneURL is <origin>/git/<project slug>/<name>, or nil when any part is
// missing (qits-projects' PublicCloneUrls).
func CloneURL(origin string, projectSlug, name *string) *string {
	if origin == "" || projectSlug == nil || *projectSlug == "" || name == nil || *name == "" {
		return nil
	}
	u := origin + "/git/" + *projectSlug + "/" + *name
	return &u
}

func text(t pgtype.Text) *string {
	if !t.Valid {
		return nil
	}
	return &t.String
}

func pgText(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *s, Valid: true}
}

// Resolve returns the row a project-scoped name addresses. project is an id
// or a slug, as on the name index.
func (x *Rows) Resolve(ctx context.Context, index *names.Index, project, name string) (Repository, error) {
	id, ok, err := index.Resolve(ctx, project, name)
	if err != nil {
		return Repository{}, err
	}
	if !ok {
		return Repository{}, ErrNotFound
	}
	return x.Get(ctx, id)
}

// Upsert writes the whole row id. created is true for a new row. A names
// statement older than the held one leaves the names as they are.
func (x *Rows) Upsert(ctx context.Context, id string, in Input) (bool, error) {
	tx, err := x.DB.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	q := store.New(tx)
	p := store.UpsertRepositoryParams{
		ID:            id,
		ProjectID:     in.ProjectID,
		Name:          pgText(in.Name),
		MainBranch:    pgText(in.MainBranch),
		Archetype:     pgText(in.Archetype),
		Component:     pgText(in.Component),
		Archived:      in.Archived,
		ConfigWarning: pgText(in.ConfigWarning),
		BackupUrl:     pgText(in.BackupURL),
	}
	if b := in.LastBackup; b != nil {
		p.LastBackupOutcome = pgtype.Text{String: b.Outcome, Valid: true}
		p.LastBackupDetail = pgText(b.Detail)
		if b.At != nil {
			p.LastBackupAt = pgtype.Timestamptz{Time: *b.At, Valid: true}
		}
	}
	created, err := q.UpsertRepository(ctx, p)
	if err != nil {
		return false, err
	}
	if in.Names != nil {
		if _, _, err := names.ApplyIn(ctx, q, id, in.ProjectID, in.ProjectSlug, in.Names, in.NamesRevision); err != nil {
			return false, err
		}
	} else if err := names.SetProjectSlug(ctx, q, in.ProjectID, in.ProjectSlug); err != nil {
		return false, err
	}
	return created, tx.Commit(ctx)
}

// Delete removes the row id. Its names stay with the name index, which the
// repository's own delete (DELETE /git/<id>) clears.
func (x *Rows) Delete(ctx context.Context, id string) error {
	n, err := store.New(x.DB).DeleteRepository(ctx, id)
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetShortSlug gives the row id the short slug. Setting the slug it holds
// changes nothing; one another row holds is ErrSlugTaken.
func (x *Rows) SetShortSlug(ctx context.Context, id, slug string) error {
	if !shortslug.Valid(slug) {
		return ErrMalformedSlug
	}
	q := store.New(x.DB)
	if _, err := q.GetRepository(ctx, id); errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}
	holder, err := q.ShortSlugHolder(ctx, pgtype.Text{String: slug, Valid: true})
	switch {
	case err == nil && holder != id:
		return ErrSlugTaken
	case err != nil && !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	n, err := q.SetShortSlug(ctx, store.SetShortSlugParams{ID: id, ShortSlug: pgtype.Text{String: slug, Valid: true}})
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ErrSlugTaken // another writer took it between the read and the write
	}
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ValidArchetype reports whether a is a known archetype.
func ValidArchetype(a string) bool { return slices.Contains(Archetypes, a) }

// ValidBackupOutcome reports whether o is a known backup outcome.
func ValidBackupOutcome(o string) bool { return slices.Contains(BackupOutcomes, o) }

// Row is the row as the APIs answer it. An archetype or an outcome that docs/openapi.yml lacks is
// an error: it goes into the document first.
func (r Repository) Row() (apigen.RepositoryRow, error) {
	out := apigen.RepositoryRow{
		ID: r.ID, Name: r.Name, BackupURL: r.BackupURL, MainBranch: r.MainBranch, Component: r.Component,
		CloneURL: r.CloneURL, ProjectSlug: r.ProjectSlug, ShortSlug: r.ShortSlug, Archived: r.Archived, ArchivedAt: instant(r.ArchivedAt),
		ConfigWarning: r.ConfigWarning, Names: r.Names, NamesRevision: r.NamesRevision,
		Archetype: nil, LastBackup: nil,
	}
	if r.Archetype != nil {
		archetype, err := apigen.ParseRepositoryArchetype(*r.Archetype)
		if err != nil {
			return out, err
		}
		out.Archetype = &archetype
	}
	if b := r.LastBackup; b != nil {
		outcome, err := apigen.ParseRepositoryRowLastBackupOutcome(b.Outcome)
		if err != nil {
			return out, err
		}
		out.LastBackup = &apigen.RepositoryRowLastBackup{Outcome: outcome, At: instant(b.At), Detail: b.Detail,
			SucceededAt: instant(b.SucceededAt), UnsyncedCommits: b.UnsyncedCommits}
	}
	return out, nil
}

// Listed is the row in the list of all, with whether its project's wrapper declares it.
func (r Repository) Listed(declared bool) (apigen.RepositoryRowListRepositoriesItem, error) {
	row, err := r.Row()
	return apigen.RepositoryRowListRepositoriesItem{
		ID: row.ID, Name: row.Name, BackupURL: row.BackupURL, MainBranch: row.MainBranch, Archetype: row.Archetype, Component: row.Component,
		LastBackup: row.LastBackup, CloneURL: row.CloneURL, ProjectSlug: row.ProjectSlug, ShortSlug: row.ShortSlug,
		Archived: row.Archived, ArchivedAt: row.ArchivedAt, ConfigWarning: row.ConfigWarning, Names: row.Names, NamesRevision: row.NamesRevision,
		Declared: declared,
	}, err
}

// instant is an instant in the digits it has: a time.Time would drop the zeros at its end.
func instant(at *string) json.RawMessage {
	if at == nil {
		return nil
	}
	return json.RawMessage(`"` + *at + `"`)
}

// HasName reports whether the repository answers to name.
func (r Repository) HasName(name string) bool { return slices.Contains(r.Names, name) }
