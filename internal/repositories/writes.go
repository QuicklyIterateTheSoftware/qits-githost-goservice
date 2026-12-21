package repositories

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/shortslug"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
)

// The writes this host makes as the writer of the rows (qits-3385): create,
// adopt, rename, the main branch and what a reconcile of the wrapper's
// catalog sets.

// WrapperArchetype is the archetype of a project's wrapper repository.
const WrapperArchetype = "PROJECT"

// AgentConfigArchetype is the archetype of a project's qits-agent-config,
// and AgentConfigName the one name it is made under (qits-projects'
// RepositoryService.AGENT_CONFIG_NAME). The platform loads agent
// configuration from it, so no other repository may take either.
const (
	AgentConfigArchetype = "AGENT_CONFIG"
	AgentConfigName      = "qits-agent-config"
)

// WrapperName is the name of the wrapper of the project with slug.
func WrapperName(slug string) string { return slug + "-" + slug }

// ReservedName returns why a repository of the project with slug may not be
// created, adopted or renamed under name, or "" when it may: the wrapper's
// name and the agent configuration's are made by their own APIs alone.
func ReservedName(slug, name string) string {
	switch name {
	case AgentConfigName:
		return "The name '" + name + "' is reserved for the project's agent configuration repository, which only POST …/agent-config-repository makes."
	case WrapperName(slug):
		return "The name '" + name + "' is reserved for the project's wrapper repository, which is made with the project."
	}
	return ""
}

// members are the archetypes that are a component of their project
// (qits-projects' RepositoryArchetype.isComponentOfItsProject).
var members = []string{"SERVICE", "DAEMON", "LIBRARY", "FRONTEND", "APP", "CLI", "IMAGE"}

// Member reports whether a repository of archetype is a component of its
// project, so its wrapper is expected to declare it. No archetype is judged
// a member, as qits-projects' write guard judges it.
func Member(archetype *string) bool { return archetype == nil || slices.Contains(members, *archetype) }

// Project is a project this host knows, by id and slug.
type Project struct {
	ID   string
	Slug string
}

// ErrNoProject is a project this host does not know.
var ErrNoProject = errors.New("repositories: no such project")

// ErrNameTaken is a name another repository of the project answers to.
var ErrNameTaken = errors.New("repositories: another repository of the project answers to the name")

// ErrExists is a row that is already there.
var ErrExists = errors.New("repositories: the row exists")

// Project returns the project project names: an id this host knows, else
// the project holding that slug.
func (x *Rows) Project(ctx context.Context, project string) (Project, error) {
	q := store.New(x.DB)
	id, err := projectID(ctx, q, project)
	if err != nil {
		return Project{}, err
	}
	slug, err := q.ProjectSlug(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Project{}, ErrNoProject
	}
	if err != nil {
		return Project{}, err
	}
	return Project{ID: id, Slug: slug}, nil
}

// Create writes the new row id, named *in.Name (required) and answering to
// that name alone, with a short slug proposed from it when one is free. A
// name another repository of the project answers to is ErrNameTaken; a row
// already at id is ErrExists. in.Names is not read.
func (x *Rows) Create(ctx context.Context, id string, in Input) error {
	return x.inProject(ctx, in.ProjectID, func(q *store.Queries) error { return create(ctx, q, id, in, *in.Name) })
}

// CreateArchived writes the new row id as Create does, archived at at, in
// one transaction: a repository brought back from its backup twin straight
// into the archive (qits-4315). *in.Name is its archived name.
func (x *Rows) CreateArchived(ctx context.Context, id string, in Input, at time.Time) error {
	return x.inProject(ctx, in.ProjectID, func(q *store.Queries) error {
		in.Archived = true
		// The short slug is proposed from the name it had before the archive,
		// as an archived repository keeps the slug it had.
		if err := create(ctx, q, id, in, strings.TrimPrefix(*in.Name, names.ArchivedPrefix)); err != nil {
			return err
		}
		_, err := q.SetRepositoryArchiveState(ctx, store.SetRepositoryArchiveStateParams{
			ID: id, Archived: true, ArchivedAt: pgtype.Timestamptz{Time: at.UTC(), Valid: true},
			Name: pgText(in.Name), BackupUrl: pgText(in.BackupURL),
		})
		return err
	})
}

// create writes the new row id in q, as Create describes, proposing its
// short slug from slugFrom.
func create(ctx context.Context, q *store.Queries, id string, in Input, slugFrom string) error {
	name := *in.Name
	if err := free(ctx, q, in.ProjectID, name, id); err != nil {
		return err
	}
	if _, err := q.GetRepository(ctx, id); err == nil {
		return ErrExists
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	p := store.UpsertRepositoryParams{
		ID: id, ProjectID: in.ProjectID, Name: pgText(in.Name), MainBranch: pgText(in.MainBranch),
		Archetype: pgText(in.Archetype), Component: pgText(in.Component), Archived: in.Archived,
		ConfigWarning: pgText(in.ConfigWarning), BackupUrl: pgText(in.BackupURL),
	}
	if _, err := q.UpsertRepository(ctx, p); err != nil {
		return err
	}
	if err := restate(ctx, q, id, in.ProjectID, in.ProjectSlug, []string{name}); err != nil {
		return err
	}
	taken, err := q.HeldShortSlugs(ctx)
	if err != nil {
		return err
	}
	held := map[string]bool{}
	for _, s := range taken {
		held[s] = true
	}
	slug, err := shortslug.Propose(in.ProjectSlug, slugFrom, held)
	if err != nil {
		return nil // no slug can be proposed; the admin API sets one
	}
	_, err = q.SetShortSlug(ctx, store.SetShortSlugParams{ID: id, ShortSlug: pgtype.Text{String: slug, Valid: true}})
	return err
}

// Renamed is what a rename came to.
type Renamed struct {
	// Previous is the name the row showed before; nil for none.
	Previous *string
	// Names are every name it answered to before.
	Names []string
	// Changed is false when it already answered to the new name alone.
	Changed bool
}

// Rename makes row id answer to newName alone and show it. A name another
// repository of the project answers to is ErrNameTaken.
func (x *Rows) Rename(ctx context.Context, id, newName string) (Renamed, error) {
	r, err := x.Get(ctx, id)
	if err != nil {
		return Renamed{}, err
	}
	if r.ProjectSlug == nil {
		return Renamed{}, ErrNoProject
	}
	out := Renamed{Previous: r.Name, Names: r.Names}
	err = x.inProject(ctx, r.ProjectID, func(q *store.Queries) error {
		if err := free(ctx, q, r.ProjectID, newName, id); err != nil {
			return err
		}
		if r.Name != nil && *r.Name == newName && slices.Equal(r.Names, []string{newName}) {
			return nil
		}
		out.Changed = true
		if err := restate(ctx, q, id, r.ProjectID, *r.ProjectSlug, []string{newName}); err != nil {
			return err
		}
		_, err := q.SetRepositoryName(ctx, store.SetRepositoryNameParams{ID: id, Name: pgtype.Text{String: newName, Valid: true}})
		return err
	})
	return out, err
}

// Restore puts back the name and the names a rename replaced.
func (x *Rows) Restore(ctx context.Context, id string, was Renamed) error {
	r, err := x.Get(ctx, id)
	if err != nil {
		return err
	}
	if r.ProjectSlug == nil {
		return ErrNoProject
	}
	return x.inProject(ctx, r.ProjectID, func(q *store.Queries) error {
		if err := restate(ctx, q, id, r.ProjectID, *r.ProjectSlug, was.Names); err != nil {
			return err
		}
		_, err := q.SetRepositoryName(ctx, store.SetRepositoryNameParams{ID: id, Name: pgText(was.Previous)})
		return err
	})
}

// SetMainBranch sets row id's main branch.
func (x *Rows) SetMainBranch(ctx context.Context, id, branch string) error {
	n, err := store.New(x.DB).SetRepositoryMainBranch(ctx, store.SetRepositoryMainBranchParams{ID: id, MainBranch: pgtype.Text{String: branch, Valid: true}})
	if err == nil && n == 0 {
		err = ErrNotFound
	}
	return err
}

// Catalog is what a reconcile of the wrapper's catalog sets on a row.
type Catalog struct {
	Component     *string
	Archetype     *string
	BackupURL     *string
	ConfigWarning *string
}

// SetCatalog writes c on row id.
func (x *Rows) SetCatalog(ctx context.Context, id string, c Catalog) error {
	n, err := store.New(x.DB).SetRepositoryCatalog(ctx, store.SetRepositoryCatalogParams{
		ID: id, Component: pgText(c.Component), Archetype: pgText(c.Archetype),
		BackupUrl: pgText(c.BackupURL), ConfigWarning: pgText(c.ConfigWarning),
	})
	if err == nil && n == 0 {
		err = ErrNotFound
	}
	return err
}

// Archive atomically marks row id archived at at, renames it to archivedName,
// updates its backup URL, and restates its name index to archivedName alone
// so the old alias is freed immediately (epic qits-3743).
func (x *Rows) Archive(ctx context.Context, id, archivedName string, backupURL *string, at time.Time) error {
	return x.setArchiveState(ctx, id, true, &at, archivedName, backupURL)
}

// Unarchive atomically clears archived and archived_at on row id, restores its
// name to restoredName, updates its backup URL, and restates its name index to
// restoredName alone (epic qits-3743).
func (x *Rows) Unarchive(ctx context.Context, id, restoredName string, backupURL *string) error {
	return x.setArchiveState(ctx, id, false, nil, restoredName, backupURL)
}

func (x *Rows) setArchiveState(ctx context.Context, id string, archived bool, at *time.Time, targetName string, backupURL *string) error {
	r, err := x.Get(ctx, id)
	if err != nil {
		return err
	}
	if r.ProjectSlug == nil {
		return ErrNoProject
	}
	return x.inProject(ctx, r.ProjectID, func(q *store.Queries) error {
		if err := free(ctx, q, r.ProjectID, targetName, id); err != nil {
			return err
		}
		var archivedAt pgtype.Timestamptz
		if at != nil {
			archivedAt = pgtype.Timestamptz{Time: at.UTC(), Valid: true}
		}
		n, err := q.SetRepositoryArchiveState(ctx, store.SetRepositoryArchiveStateParams{
			ID:         id,
			Archived:   archived,
			ArchivedAt: archivedAt,
			Name:       pgtype.Text{String: targetName, Valid: true},
			BackupUrl:  pgText(backupURL),
		})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		return restate(ctx, q, id, r.ProjectID, *r.ProjectSlug, []string{targetName})
	})
}

// inProject runs fn in a transaction that holds the project's writes.
func (x *Rows) inProject(ctx context.Context, projectID string, fn func(q *store.Queries) error) error {
	tx, err := x.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	q := store.New(tx)
	if err := q.LockProjectRepositories(ctx, projectID); err != nil {
		return err
	}
	if err := fn(q); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// free reports ErrNameTaken when a repository other than id answers to name
// in the project.
func free(ctx context.Context, q *store.Queries, projectID, name, id string) error {
	holder, err := q.ResolveByProjectID(ctx, store.ResolveByProjectIDParams{ProjectID: projectID, Name: name})
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil
	case err != nil:
		return err
	case holder != id:
		return ErrNameTaken
	}
	return nil
}

// restate states set as id's whole name set, one revision after the held
// one: this host is the writer now.
func restate(ctx context.Context, q *store.Queries, id, projectID, projectSlug string, set []string) error {
	revision := int64(0)
	held, err := q.GetNamesRevision(ctx, id)
	switch {
	case err == nil:
		revision = held.Revision + 1
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	_, _, err = names.ApplyIn(ctx, q, id, projectID, projectSlug, set, revision)
	return err
}

// NewID mints a row id: a version 7 UUID, as qits-projects mints.
func NewID() string {
	var b [16]byte
	_, _ = rand.Read(b[6:])
	ms := uint64(time.Now().UnixMilli())
	for i := 0; i < 6; i++ {
		b[i] = byte(ms >> (40 - 8*i))
	}
	b[6] = b[6]&0x0f | 0x70
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
