// Package names is the name index: which repository a project-scoped name
// resolves to. qits-projects owns the names and states each repository's
// whole name set; this host keeps the copy it answers clones from, so the
// public clone url serves whether or not qits-projects is up.
package names

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
)

// MaxNameLength bounds a name.
const MaxNameLength = 255

// ArchivedPrefix is applied to a repository's addressable name when archived
// (epic qits-3743). Ordinary creation and rename reject underscores via
// Adoptable / wrapper.Segment, so only the archive flow assigns this prefix.
const ArchivedPrefix = "archived_"

var adoptablePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]{0,63}$`)

// Adoptable reports whether name fits the ordinary addressable repository
// name grammar: 1 to 64 letters, digits and dashes, starting with a letter
// or digit (no underscore).
func Adoptable(name string) bool { return adoptablePattern.MatchString(name) }

// ArchivedNameFor derives and validates archived_<current> for an active
// repository name.
func ArchivedNameFor(current string) (string, error) {
	if strings.TrimSpace(current) == "" {
		return "", errors.New("repository has no registered name and cannot be archived")
	}
	if strings.HasPrefix(current, ArchivedPrefix) {
		return "", fmt.Errorf("repository name '%s' already starts with '%s'", current, ArchivedPrefix)
	}
	if !Adoptable(current) {
		return "", fmt.Errorf("repository name '%s' is not a valid addressable name to archive", current)
	}
	return ArchivedPrefix + current, nil
}

// RestoredNameFrom strips ArchivedPrefix from an archived repository's name
// and validates that the resulting name fits the ordinary addressable grammar.
func RestoredNameFrom(archived string) (string, error) {
	if !strings.HasPrefix(archived, ArchivedPrefix) {
		return "", fmt.Errorf("archived repository name '%s' does not start with '%s', so its original name cannot be derived", archived, ArchivedPrefix)
	}
	restored := strings.TrimPrefix(archived, ArchivedPrefix)
	if !Adoptable(restored) {
		return "", fmt.Errorf("restored repository name '%s' derived from '%s' is not a valid repository name", restored, archived)
	}
	return restored, nil
}

// Valid reports whether the index takes name: not blank, at most
// MaxNameLength characters, no '/', no whitespace, no .git suffix.
func Valid(name string) bool {
	return strings.TrimSpace(name) != "" && len([]rune(name)) <= MaxNameLength && !strings.Contains(name, "/") &&
		!strings.ContainsFunc(name, func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' || r == '\v' }) &&
		!strings.HasSuffix(name, ".git")
}

// NoRevision is the revision of a repository nobody stated names for.
const NoRevision = -1

// DB is what the index needs of the database: queries and transactions.
type DB interface {
	store.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Index reads and writes the name tables.
type Index struct {
	DB DB
}

// State is a repository's held name set.
type State struct {
	ProjectID   *string  `json:"projectId"`
	ProjectSlug *string  `json:"projectSlug"`
	Names       []string `json:"names"`
	Revision    int64    `json:"revision"`
}

// ErrUnavailable wraps a database failure: the lookup could not be made,
// which is not an answer about the name (a 503, never a 404).
var ErrUnavailable = errors.New("names: the name index could not be read")

func unavailable(err error) error { return errors.Join(ErrUnavailable, err) }

// Apply states repoID's whole name set at revision. A statement not newer
// than the held one changes nothing and reports applied false with the held
// set. A name another repository of the project holds moves to this one; a
// slug another project holds moves to this project.
func (x *Index) Apply(ctx context.Context, repoID, projectID, projectSlug string, set []string, revision int64) (State, bool, error) {
	tx, err := x.DB.Begin(ctx)
	if err != nil {
		return State{}, false, err
	}
	defer tx.Rollback(ctx)
	state, applied, err := ApplyIn(ctx, store.New(tx), repoID, projectID, projectSlug, set, revision)
	if err != nil {
		return State{}, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return State{}, false, err
	}
	return state, applied, nil
}

// ApplyIn is Apply on q, inside the caller's transaction, which it does not
// commit.
func ApplyIn(ctx context.Context, q *store.Queries, repoID, projectID, projectSlug string, set []string, revision int64) (State, bool, error) {
	if err := q.EnsureNamesRevision(ctx, store.EnsureNamesRevisionParams{RepositoryID: repoID, ProjectID: projectID}); err != nil {
		return State{}, false, err
	}
	held, err := q.LockNamesRevision(ctx, repoID)
	if err != nil {
		return State{}, false, err
	}
	if held.Revision >= revision {
		state, err := read(ctx, q, held.ProjectID, held.Revision, repoID)
		if err != nil {
			return State{}, false, err
		}
		return state, false, nil
	}
	sorted := slices.Clone(set)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)
	if err := q.DeleteNamesOfRepository(ctx, repoID); err != nil {
		return State{}, false, err
	}
	if len(sorted) > 0 {
		if err := q.DeleteProjectNames(ctx, store.DeleteProjectNamesParams{ProjectID: projectID, Names: sorted}); err != nil {
			return State{}, false, err
		}
	}
	for _, name := range sorted {
		if err := q.InsertName(ctx, store.InsertNameParams{ProjectID: projectID, Name: name, RepositoryID: repoID}); err != nil {
			return State{}, false, err
		}
	}
	if err := q.SetNamesRevision(ctx, store.SetNamesRevisionParams{RepositoryID: repoID, ProjectID: projectID, Revision: revision}); err != nil {
		return State{}, false, err
	}
	if err := SetProjectSlug(ctx, q, projectID, projectSlug); err != nil {
		return State{}, false, err
	}
	if sorted == nil {
		sorted = []string{}
	}
	return State{ProjectID: &projectID, ProjectSlug: &projectSlug, Names: sorted, Revision: revision}, true, nil
}

// SetProjectSlug records projectID's slug; a slug another project holds
// moves to this one.
func SetProjectSlug(ctx context.Context, q *store.Queries, projectID, projectSlug string) error {
	if err := q.ReleaseSlug(ctx, store.ReleaseSlugParams{Slug: projectSlug, ProjectID: projectID}); err != nil {
		return err
	}
	return q.UpsertProject(ctx, store.UpsertProjectParams{ProjectID: projectID, Slug: projectSlug})
}

func read(ctx context.Context, q *store.Queries, projectID string, revision int64, repoID string) (State, error) {
	list, err := q.NamesOfRepository(ctx, repoID)
	if err != nil {
		return State{}, err
	}
	if list == nil {
		list = []string{}
	}
	state := State{ProjectID: &projectID, Names: list, Revision: revision}
	slug, err := q.ProjectSlug(ctx, projectID)
	switch {
	case err == nil:
		state.ProjectSlug = &slug
	case !errors.Is(err, pgx.ErrNoRows):
		return State{}, err
	}
	return state, nil
}

// Of returns repoID's held name set; a repository nobody stated names for
// has none, at NoRevision, with no project.
func (x *Index) Of(ctx context.Context, repoID string) (State, error) {
	q := store.New(x.DB)
	held, err := q.GetNamesRevision(ctx, repoID)
	if errors.Is(err, pgx.ErrNoRows) {
		return State{Names: []string{}, Revision: NoRevision}, nil
	}
	if err != nil {
		return State{}, err
	}
	return read(ctx, q, held.ProjectID, held.Revision, repoID)
}

// Resolve returns the repository (project, name) names. project is a
// project id or slug; an id match wins. ok is false for a name no
// repository carries; an error wraps ErrUnavailable.
func (x *Index) Resolve(ctx context.Context, project, name string) (string, bool, error) {
	q := store.New(x.DB)
	id, err := q.ResolveByProjectID(ctx, store.ResolveByProjectIDParams{ProjectID: project, Name: name})
	if err == nil {
		return id, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", false, unavailable(err)
	}
	id, err = q.ResolveBySlug(ctx, store.ResolveBySlugParams{Slug: project, Name: name})
	if err == nil {
		return id, true, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", false, unavailable(err)
	}
	return "", false, nil
}

// SlugOf is the slug held for projectID (qits-3499). ok is false for a
// project whose slug nobody stated, and for a segment that is already a slug.
func (x *Index) SlugOf(ctx context.Context, projectID string) (string, bool, error) {
	slug, err := store.New(x.DB).ProjectSlug(ctx, projectID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, unavailable(err)
	}
	return slug, true, nil
}

// Purge forgets repoID's names and revision (the project's slug stays).
func (x *Index) Purge(ctx context.Context, repoID string) error {
	tx, err := x.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := store.New(tx)
	if err := q.DeleteNamesOfRepository(ctx, repoID); err != nil {
		return err
	}
	if err := q.DeleteNamesRevision(ctx, repoID); err != nil {
		return err
	}
	if err := q.DeleteProtection(ctx, repoID); err != nil {
		return err
	}
	if err := q.DeleteLoc(ctx, repoID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
