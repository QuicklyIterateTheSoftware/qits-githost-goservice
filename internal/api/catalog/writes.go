package catalog

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

// free answers 400 reserved-name and reports false for a name the
// wrapper or the agent configuration holds by right in the project of slug.
func (a *api) free(w http.ResponseWriter, slug, name string) bool {
	if why := repositories.ReservedName(slug, name); why != "" {
		fail(w, http.StatusBadRequest, "reserved-name", why)
		return false
	}
	return true
}

// mainBranch is the branch a new repository starts with.
const mainBranch = "main"

const nameRule = "1 to 64 letters, digits and dashes, starting with a letter or a digit"

// archetype checks a stated archetype: one of the kinds, and one a
// component of a project may be, in any case, and writes it in capitals. It
// answers 400 itself.
func archetype(w http.ResponseWriter, a *string) bool {
	if a == nil {
		return true
	}
	*a = strings.ToUpper(strings.TrimSpace(*a))
	switch {
	case !repositories.ValidArchetype(*a):
		badRequest(w, "archetype must be null or one of "+strings.Join(repositories.Archetypes, ", "))
	case !repositories.Member(a):
		badRequest(w, "Archetype "+*a+" is not a component of a project, so a repository cannot be created or adopted with it.")
	default:
		return true
	}
	return false
}

type createBody struct {
	URL       *string `json:"url"`
	Name      *string `json:"name"`
	Archetype *string `json:"archetype"`
	Component *string `json:"component"`
}

type createResponse struct {
	Repository  repositories.Repository `json:"repository"`
	ProjectID   string                  `json:"projectId"`
	WrapperPath string                  `json:"wrapperPath"`
}

// create makes a blank repository in the project: a bare seeded with the
// repository template, its row with a short slug, and its entry in the
// wrapper at components/<component>/<name>, pinned to the seed commit. When
// the wrapper commit fails, the bare and the row go again.
func (a *api) create(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var body createBody
	if !decode(w, r, &body) {
		return
	}
	if body.URL != nil && strings.TrimSpace(*body.URL) != "" {
		badRequest(w, "This host creates blank repositories only: give 'name' and no 'url'.")
		return
	}
	if body.Name == nil || !wrapper.Segment(strings.TrimSpace(*body.Name)) {
		badRequest(w, "name must be "+nameRule+": it is what ../<name>.git resolves to")
		return
	}
	name := strings.TrimSpace(*body.Name)
	component := name
	if body.Component != nil && strings.TrimSpace(*body.Component) != "" {
		component = strings.TrimSpace(*body.Component)
	}
	if !wrapper.Segment(component) {
		badRequest(w, "component must be "+nameRule)
		return
	}
	if !archetype(w, body.Archetype) {
		return
	}
	p, ok := a.project(w, r)
	if !ok || !a.desk(w, r, p.ID) || !a.free(w, p.Slug, name) {
		return
	}
	rows, err := a.rows.ListProject(ctx, p.ID)
	if err != nil {
		a.d.Fail(w, r, "list a project's repository rows", err)
		return
	}
	c, ok := a.readCatalog(w, r, rows)
	if !ok {
		return
	}
	if c.wrapperRow == nil {
		badRequest(w, "The project has no wrapper repository on this host, so there is nothing to add a component to.")
		return
	}
	dir := wrapper.ComponentDir(component)
	if _, err := wrapper.Add(c.content, name, dir); err != nil {
		a.commitFailed(w, r, err)
		return
	}
	if _, held, err := a.d.Names.Resolve(ctx, p.ID, name); err != nil {
		a.d.Fail(w, r, "resolve a repository name", err)
		return
	} else if held {
		fail(w, http.StatusConflict, "name-taken", "The name '"+name+"' already addresses a repository in this project.")
		return
	}
	twin := ""
	if c.wrapperRow.BackupURL != nil {
		// name is a plain segment, so ../<name>.git is never refused.
		twin, _, _ = wrapper.BackupTarget(*c.wrapperRow.BackupURL, "../"+name+".git")
	}
	if twin != "" {
		if err := a.twins.Admit(ctx, p.ID, twin, name); err != nil {
			fail(w, http.StatusBadRequest, "backup-twin-refused", err.Error())
			return
		}
	}

	id := repositories.NewID()
	repo, err := a.d.Repos.Create(ctx, id, mainBranch)
	if err != nil {
		a.d.Fail(w, r, "create a bare repository", err)
		return
	}
	undo := func() {
		if _, err := a.d.Repos.Delete(id); err != nil {
			a.d.Log.Error("could not remove the bare of a create that failed", "repository", id, "error", err)
		}
	}
	seed, err := a.writer.Seed(ctx, repo, events.Address{RepoID: id, ProjectID: p.ID, RepoName: name}, mainBranch, wrapper.Template(wrapper.RepositoryTemplate), wrapper.SeedMessage)
	if err != nil {
		undo()
		a.d.Fail(w, r, "seed a repository", err)
		return
	}
	in := repositories.Input{ProjectID: p.ID, ProjectSlug: p.Slug, Name: &name, MainBranch: ptr(mainBranch),
		Archetype: body.Archetype, Component: &component}
	if twin != "" {
		in.BackupURL = &twin
	}
	switch err := a.rows.Create(ctx, id, in); {
	case errors.Is(err, repositories.ErrNameTaken):
		undo()
		fail(w, http.StatusConflict, "name-taken", "The name '"+name+"' already addresses a repository in this project.")
		return
	case err != nil:
		undo()
		a.d.Fail(w, r, "write a repository row", err)
		return
	}
	path := dir + "/" + name
	_, _, err = a.writer.Commit(ctx, c.repo, a.address(*c.wrapperRow), c.branch, wrapper.Change{
		Amend:    func(content string) (string, error) { return wrapper.Add(content, name, dir) },
		Gitlinks: map[string]string{path: seed},
		Message:  "chore(platform): add " + path + " to the project",
	})
	if err != nil {
		a.forget(ctx, id)
		undo()
		a.commitFailed(w, r, err)
		return
	}
	rep, err := a.rows.Get(ctx, id)
	if err != nil {
		a.d.Fail(w, r, "read a repository row", err)
		return
	}
	app.JSON(w, http.StatusOK, createResponse{rep, p.ID, path})
}

// forget removes a row and its names, for a write that did not go through.
// The caller may be gone, and the write failed for that: the row would stay
// and hold the name.
func (a *api) forget(ctx context.Context, id string) {
	ctx, done := app.Cleanup(ctx)
	defer done()
	if err := a.rows.Delete(ctx, id); err != nil {
		a.d.Log.Error("could not remove the row of a create that failed", "repository", id, "error", err)
	}
	if err := a.d.Names.Purge(ctx, id); err != nil {
		a.d.Log.Error("could not forget the names of a create that failed", "repository", id, "error", err)
	}
}

// address is the public address of a repository, for the events.
func (a *api) address(r repositories.Repository) events.Address {
	addr := events.Address{RepoID: r.ID, ProjectID: r.ProjectID}
	if r.Name != nil {
		addr.RepoName = *r.Name
	}
	return addr
}

type adoptBody struct {
	RepositoryID *string `json:"repositoryId"`
	Name         *string `json:"name"`
	URL          *string `json:"url"`
	Archetype    *string `json:"archetype"`
}

type adoptResponse struct {
	Repository repositories.Repository `json:"repository"`
	ProjectID  string                  `json:"projectId"`
}

// adopt registers a repository this host already holds as a component of
// the project, under name. A row already at the id answers as it stands.
// The wrapper is not written: an adopted repository is already one of its
// entries.
func (a *api) adopt(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var body adoptBody
	if !decode(w, r, &body) {
		return
	}
	switch {
	case body.RepositoryID == nil || !gitrepo.ValidID(*body.RepositoryID):
		badRequest(w, "repositoryId must match "+gitrepo.IDPattern)
		return
	case body.Name == nil || !wrapper.Segment(*body.Name):
		badRequest(w, "name must be "+nameRule)
		return
	case body.URL != nil && strings.TrimSpace(*body.URL) != "" && !wrapper.SafeURL(*body.URL):
		badRequest(w, "url is not a url git may be given")
		return
	case !archetype(w, body.Archetype):
		return
	}
	p, ok := a.project(w, r)
	if !ok || !a.free(w, p.Slug, *body.Name) {
		return
	}
	backupURL, ok := a.adoptBackupURL(w, r, p.ID, body.URL)
	if !ok {
		return
	}
	if backupURL != "" {
		if err := a.twins.Admit(ctx, p.ID, backupURL, *body.Name); err != nil {
			fail(w, http.StatusBadRequest, "backup-url-refused", "url refused: "+err.Error())
			return
		}
	}
	id := *body.RepositoryID
	answer := func() {
		rep, err := a.rows.Get(ctx, id)
		if err != nil {
			a.d.Fail(w, r, "read a repository row", err)
			return
		}
		app.JSON(w, http.StatusOK, adoptResponse{rep, p.ID})
	}
	if _, err := a.rows.Get(ctx, id); err == nil {
		answer()
		return
	} else if !errors.Is(err, repositories.ErrNotFound) {
		a.d.Fail(w, r, "read a repository row", err)
		return
	}
	repo := a.bare(w, r, id, "This host holds no repository "+id+"; nothing to adopt.")
	if repo == nil {
		return
	}
	head, err := repo.DefaultBranch(ctx)
	if err != nil {
		a.d.Fail(w, r, "read a repository's default branch", err)
		return
	}
	in := repositories.Input{ProjectID: p.ID, ProjectSlug: p.Slug, Name: body.Name, MainBranch: &head, Archetype: body.Archetype}
	if backupURL != "" {
		in.BackupURL = &backupURL
	}
	switch err := a.rows.Create(ctx, id, in); {
	case errors.Is(err, repositories.ErrNameTaken):
		fail(w, http.StatusConflict, "name-taken", "The name '"+*body.Name+"' already addresses another repository in this project.")
		return
	case err != nil && !errors.Is(err, repositories.ErrExists):
		a.d.Fail(w, r, "write a repository row", err)
		return
	}
	answer()
}

// adoptBackupURL is the backup url an adopt request may store: none for a
// blank url, else the url as the wrapper's forge admits it (BackupTarget).
// Anything else answers 400 backup-url-refused, so a caller cannot point a
// repository's backup at a host of its choice. The caller then asks the
// backup twin check (Twins) before it stores the url.
func (a *api) adoptBackupURL(w http.ResponseWriter, r *http.Request, projectID string, u *string) (string, bool) {
	if u == nil || strings.TrimSpace(*u) == "" {
		return "", true
	}
	rows, err := a.rows.ListProject(r.Context(), projectID)
	if err != nil {
		a.d.Fail(w, r, "list a project's repository rows", err)
		return "", false
	}
	wrapperURL := ""
	if wr := wrapper.WrapperOf(rows); wr != nil && wr.BackupURL != nil {
		wrapperURL = *wr.BackupURL
	}
	target, warning, err := wrapper.BackupTarget(wrapperURL, *u)
	switch {
	case err != nil:
		fail(w, http.StatusBadRequest, "backup-url-refused", "url refused: "+err.Error())
		return "", false
	case target == "" && warning != "":
		fail(w, http.StatusBadRequest, "backup-url-refused", "url refused: "+warning)
		return "", false
	case target == "":
		fail(w, http.StatusBadRequest, "backup-url-refused", "url refused: the url is relative and the wrapper has no backup url to fold it against.")
		return "", false
	}
	return target, true
}

type renameBody struct {
	Name *string `json:"name"`
}

type renameResponse struct {
	Repository   repositories.Repository `json:"repository"`
	PreviousName *string                 `json:"previousName"`
	Changed      bool                    `json:"changed"`
}

// RenamedEvent is qits-projects' event for a rename.
const RenamedEvent = "RepositoryRenamed"

// DeletedEvent is qits-projects' event for a repository delete (qits-3727).
const DeletedEvent = "RepositoryDeleted"

// renamedPayload is qits-projects' RepositoryRenamed, field for field; the
// project is its slug when this host knows one.
type renamedPayload struct {
	ProjectID    string  `json:"projectId"`
	RepositoryID string  `json:"repositoryId"`
	OldName      *string `json:"oldName,omitempty"`
	NewName      string  `json:"newName"`
	RenamedAt    string  `json:"renamedAt"`
}

// deletedPayload is qits-projects' RepositoryDeleted, field for field
// (qits-3727); the project is its slug when this host knows one.
type deletedPayload struct {
	ProjectID    string  `json:"projectId"`
	RepositoryID string  `json:"repositoryId"`
	Name         *string `json:"name,omitempty"`
	DeletedAt    string  `json:"deletedAt"`
}

// rename gives a repository a new name: it answers to that name alone, its
// wrapper entry and path follow it in one commit, and RepositoryRenamed
// goes out. The wrapper repository itself is refused.
func (a *api) rename(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rep, ok := a.row(w, r)
	if !ok || !a.desk(w, r, rep.ProjectID) {
		return
	}
	var body renameBody
	if !decode(w, r, &body) {
		return
	}
	if body.Name == nil || !wrapper.Segment(strings.TrimSpace(*body.Name)) {
		badRequest(w, "name must be "+nameRule)
		return
	}
	name := strings.TrimSpace(*body.Name)
	if same(rep.Archetype, ptr(repositories.WrapperArchetype)) {
		badRequest(w, "This is the project's wrapper repository, whose name comes from the project's slug; rename the project instead.")
		return
	}
	if same(rep.Archetype, ptr(repositories.AgentConfigArchetype)) {
		badRequest(w, "This is the project's agent configuration repository, which keeps the name "+repositories.AgentConfigName+".")
		return
	}
	if slug := rep.ProjectSlug; !a.free(w, show(slug), name) {
		return
	}
	rows, err := a.rows.ListProject(ctx, rep.ProjectID)
	if err != nil {
		a.d.Fail(w, r, "list a project's repository rows", err)
		return
	}
	c, ok := a.readCatalog(w, r, rows)
	if !ok {
		return
	}
	entry, declared := c.declaring(rep)
	dir := wrapper.Dir(entry.Path)
	moves := declared && entry.Name != name
	if moves {
		if !wrapper.SafePath(entry.Path) {
			fail(w, http.StatusUnprocessableEntity, "malformed-gitmodules", "The wrapper entry's path '"+entry.Path+"' is not a path this host writes.")
			return
		}
		if _, err := wrapper.Rename(c.content, entry.Name, name, dir); err != nil {
			a.commitFailed(w, r, err)
			return
		}
	}
	renamed, err := a.rows.Rename(ctx, rep.ID, name)
	switch {
	case errors.Is(err, repositories.ErrNameTaken):
		fail(w, http.StatusConflict, "name-taken", "The name '"+name+"' already addresses another repository in this project.")
		return
	case errors.Is(err, repositories.ErrNoProject):
		fail(w, http.StatusNotFound, "no-such-project", "")
		return
	case err != nil:
		a.d.Fail(w, r, "rename a repository", err)
		return
	}
	if renamed.Changed && moves {
		if err := a.moveEntry(ctx, c, entry, name, dir); err != nil {
			// Also when the move failed because the caller left.
			undo, done := app.Cleanup(ctx)
			defer done()
			if rerr := a.rows.Restore(undo, rep.ID, renamed); rerr != nil {
				a.d.Log.Error("could not put back the names of a rename that failed", "repository", rep.ID, "error", rerr)
			}
			a.commitFailed(w, r, err)
			return
		}
	}
	if renamed.Changed {
		a.announceRename(ctx, rep, renamed.Previous, name)
	}
	out, err := a.rows.Get(ctx, rep.ID)
	if err != nil {
		a.d.Fail(w, r, "read a repository row", err)
		return
	}
	app.JSON(w, http.StatusOK, renameResponse{out, renamed.Previous, renamed.Changed})
}

// moveEntry renames the wrapper's entry and moves its gitlink to the new
// path in one commit.
func (a *api) moveEntry(ctx context.Context, c catalogOf, entry wrapper.Entry, name, dir string) error {
	to := wrapper.Join(dir, name)
	tip, err := wrapper.Tip(ctx, c.repo, c.branch)
	if err != nil {
		return err
	}
	links := map[string]string{}
	if tip != "" {
		pinned, err := wrapper.GitlinkAt(ctx, c.repo, tip, entry.Path)
		if err != nil {
			return err
		}
		if pinned != "" {
			links[to] = pinned
		}
	}
	_, _, err = a.writer.Commit(ctx, c.repo, a.address(*c.wrapperRow), c.branch, wrapper.Change{
		Amend:    func(content string) (string, error) { return wrapper.Rename(content, entry.Name, name, dir) },
		Gitlinks: links,
		Removals: []string{entry.Path},
		Message:  "chore(platform): rename " + entry.Path + " to " + to + " in the project",
	})
	return err
}

// announceRename publishes RepositoryRenamed as qits-projects does. The
// event library keeps what it cannot deliver; a failure is logged and never
// fails the rename.
func (a *api) announceRename(ctx context.Context, rep repositories.Repository, previous *string, name string) {
	project := rep.ProjectID
	if rep.ProjectSlug != nil {
		project = *rep.ProjectSlug
	}
	at := time.Now().UTC()
	e := eventstream.Event{Name: RenamedEvent, OccurredAt: at, Payload: renamedPayload{
		ProjectID: project, RepositoryID: rep.ID, OldName: previous, NewName: name, RenamedAt: events.JavaInstant(at),
	}}
	if _, err := a.d.Announcer.Bus.Publish(ctx, e); err != nil {
		a.d.Log.Error("could not publish", "event", RenamedEvent, "repository", rep.ID, "error", err)
	}
}

type mainBranchBody struct {
	Branch *string `json:"branch"`
}

type oneResponse struct {
	Repository repositories.Repository `json:"repository"`
}

// setMainBranch sets the branch a repository's main is; it must exist.
func (a *api) setMainBranch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rep, ok := a.row(w, r)
	if !ok || !a.desk(w, r, rep.ProjectID) {
		return
	}
	var body mainBranchBody
	if !decode(w, r, &body) {
		return
	}
	if body.Branch == nil || !gitrepo.BranchName(*body.Branch) {
		badRequest(w, "branch must be a branch name")
		return
	}
	repo := a.bare(w, r, rep.ID, "This host holds no repository "+rep.ID+".")
	if repo == nil {
		return
	}
	tip, err := wrapper.Tip(ctx, repo, *body.Branch)
	if err != nil {
		a.d.Fail(w, r, "read a branch", err)
		return
	}
	if tip == "" {
		fail(w, http.StatusBadRequest, "unknown-branch", "Unknown branch: "+*body.Branch)
		return
	}
	if err := a.rows.SetMainBranch(ctx, rep.ID, *body.Branch); err != nil {
		a.d.Fail(w, r, "set a main branch", err)
		return
	}
	out, err := a.rows.Get(ctx, rep.ID)
	if err != nil {
		a.d.Fail(w, r, "read a repository row", err)
		return
	}
	app.JSON(w, http.StatusOK, oneResponse{out})
}

type deleteResponse struct {
	Success bool `json:"success"`
}

// delete removes a repository: its row, its names and its bare, as DELETE
// /git/{id} removes a bare. It destroys only what nobody needs to read
// again (qits-4315): an archived repository, or one with no history (a
// blank or failed create, a row without a bare). A repository that is not
// archived and whose bare holds any ref is refused with 409 archive-first
// before anything is read of the wrapper or written: retiring it is the
// archive's job, which keeps it readable as archived_<name>. Of the rest,
// one the wrapper still declares is refused with 409 unless
// removeFromWrapper=true asks to take its entry out of the wrapper first,
// in a commit of its own. The wrapper itself is refused. The project
// teardown (deleteAll) is not bound by the history rule.
func (a *api) delete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	rep, ok := a.row(w, r)
	if !ok {
		return
	}
	if same(rep.Archetype, ptr(repositories.WrapperArchetype)) {
		badRequest(w, "This is the project's wrapper repository, the project root; it goes with the project, not on its own.")
		return
	}
	if !rep.Archived {
		history, err := a.hasHistory(ctx, rep.ID)
		if err != nil {
			a.d.Fail(w, r, "read a repository's refs", err)
			return
		}
		if history {
			name := rep.ID
			if rep.Name != nil && *rep.Name != "" {
				name = *rep.Name
			}
			fail(w, http.StatusConflict, "archive-first", name+" has history. Retire it with archive (qits repositories archive --repository "+
				name+"), which keeps it readable as archived_"+name+"; delete removes only an archived repository or one with no history.")
			return
		}
	}
	if repositories.Member(rep.Archetype) {
		rows, err := a.rows.ListProject(ctx, rep.ProjectID)
		if err != nil {
			a.d.Fail(w, r, "list a project's repository rows", err)
			return
		}
		c, ok := a.readCatalog(w, r, rows)
		if !ok {
			return
		}
		if entry, declared := c.declaring(rep); declared {
			if r.URL.Query().Get("removeFromWrapper") != "true" {
				fail(w, http.StatusConflict, "still-declared", "The wrapper still declares this repository at '"+entry.Path+
					"'. Remove its entry from the wrapper first, or ask with removeFromWrapper=true.")
				return
			}
			if !wrapper.SafePath(entry.Path) {
				fail(w, http.StatusUnprocessableEntity, "malformed-gitmodules", "The wrapper entry's path '"+entry.Path+"' is not a path this host writes.")
				return
			}
			_, _, err := a.writer.Commit(ctx, c.repo, a.address(*c.wrapperRow), c.branch, wrapper.Change{
				Amend:    func(content string) (string, error) { return wrapper.Remove(content, entry.Name) },
				Removals: []string{entry.Path},
				Message:  "chore(platform): remove " + entry.Path + " from the project",
			})
			if err != nil {
				a.commitFailed(w, r, err)
				return
			}
		}
	}
	if _, err := a.d.Repos.Delete(rep.ID); err != nil {
		a.d.Fail(w, r, "delete a bare repository", err)
		return
	}
	if err := a.d.Names.Purge(ctx, rep.ID); err != nil {
		a.d.Fail(w, r, "forget a repository's names", err)
		return
	}
	if err := a.rows.Delete(ctx, rep.ID); err != nil && !errors.Is(err, repositories.ErrNotFound) {
		a.d.Fail(w, r, "delete a repository row", err)
		return
	}
	a.announceDeleted(ctx, rep)
	app.JSON(w, http.StatusOK, deleteResponse{true})
}

// hasHistory reports whether repository id's bare holds at least one ref.
// No bare is no history.
func (a *api) hasHistory(ctx context.Context, id string) (bool, error) {
	repo, err := a.d.Repos.Open(id)
	if err != nil || repo == nil {
		return false, err
	}
	out, err := repo.ForEachRef(ctx, "--count=1", "--format=%(refname)")
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) != "", nil
}

// announceDeleted publishes RepositoryDeleted (qits-3727). A bus failure is
// logged and never fails the delete.
func (a *api) announceDeleted(ctx context.Context, rep repositories.Repository) {
	if a.d.Announcer == nil || a.d.Announcer.Bus == nil {
		return
	}
	project := rep.ProjectID
	if rep.ProjectSlug != nil && *rep.ProjectSlug != "" {
		project = *rep.ProjectSlug
	}
	at := time.Now().UTC()
	e := eventstream.Event{Name: DeletedEvent, OccurredAt: at, Payload: deletedPayload{
		ProjectID: project, RepositoryID: rep.ID, Name: rep.Name, DeletedAt: events.JavaInstant(at),
	}}
	if _, err := a.d.Announcer.Bus.Publish(ctx, e); err != nil {
		a.d.Log.Error("could not publish", "event", DeletedEvent, "repository", rep.ID, "error", err)
	}
}
