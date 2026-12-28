package catalog

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/archive"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

// free refuses as reserved-name a name the
// wrapper or the agent configuration holds by right in the project of slug.
func free(slug, name string) error {
	if why := repositories.ReservedName(slug, name); why != "" {
		return app.Refuse(http.StatusBadRequest, "reserved-name", why)
	}
	return nil
}

// mainBranch is the branch a new repository starts with.
const mainBranch = "main"

const nameRule = "1 to 64 letters, digits and dashes, starting with a letter or a digit"

// archetype checks a stated archetype: one of the kinds, and one a
// component of a project may be, in any case, and writes it in capitals.
func archetype(a *string) error {
	if a == nil {
		return nil
	}
	*a = strings.ToUpper(strings.TrimSpace(*a))
	switch {
	case !repositories.ValidArchetype(*a):
		return app.BadRequest("archetype must be null or one of " + strings.Join(repositories.Archetypes, ", "))
	case !repositories.Member(a):
		return app.BadRequest("Archetype " + *a + " is not a component of a project, so a repository cannot be created or adopted with it.")
	}
	return nil
}

// The shapes of the API, as docs/openapi.yml has them.
type (
	createResponse = apigen.ProjectRepositoryCreated
	adoptResponse  = apigen.ProjectRepositoryAdopted
	renameResponse = apigen.ProjectRepositoryRenamed
	deleteResponse = apigen.ProjectRepositoryDeleted
)

// create makes a blank repository in the project: a bare seeded with the
// repository template, its row with a short slug, and its entry in the
// wrapper at components/<component>/<name>, pinned to the seed commit. When
// the wrapper commit fails, the bare and the row go again.
func (a *api) create(ctx context.Context, call apigen.CreateProjectRepositoryCall) (none apigen.CreateProjectRepositoryAnswer, _ error) {
	body, err := app.Object(ctx, call.Body, maxBody, unread)
	if err != nil {
		return none, err
	}
	kind, err := app.AnyCase(body.Archetype, "createBody", "archetype")
	if err != nil {
		return none, err
	}
	if body.URL != nil && strings.TrimSpace(*body.URL) != "" {
		return none, app.BadRequest("This host creates blank repositories only: give 'name' and no 'url'.")
	}
	if !wrapper.Segment(strings.TrimSpace(body.Name)) {
		return none, app.BadRequest("name must be " + nameRule + ": it is what ../<name>.git resolves to")
	}
	name := strings.TrimSpace(body.Name)
	component := name
	if body.Component != nil && strings.TrimSpace(*body.Component) != "" {
		component = strings.TrimSpace(*body.Component)
	}
	if !wrapper.Segment(component) {
		return none, app.BadRequest("component must be " + nameRule)
	}
	if err := archetype(kind); err != nil {
		return none, err
	}
	p, err := a.project(ctx, call.Project())
	if err != nil {
		return none, err
	}
	if err := a.desk(ctx, p.ID); err != nil {
		return none, err
	}
	if err := free(p.Slug, name); err != nil {
		return none, err
	}
	release, err := a.writing(ctx, p.ID)
	if err != nil {
		return none, err
	}
	defer release()
	rows, err := a.rows.ListProject(ctx, p.ID)
	if err != nil {
		return none, app.Fault("list a project's repository rows", err)
	}
	c, err := a.readCatalog(ctx, rows)
	if err != nil {
		return none, err
	}
	if c.wrapperRow == nil {
		return none, app.BadRequest("The project has no wrapper repository on this host, so there is nothing to add a component to.")
	}
	dir := wrapper.ComponentDir(component)
	if _, err := wrapper.Add(c.content, name, dir); err != nil {
		return none, commitFailed(err)
	}
	if _, held, err := a.d.Names.Resolve(ctx, p.ID, name); err != nil {
		return none, app.Fault("resolve a repository name", err)
	} else if held {
		return none, app.Refuse(http.StatusConflict, "name-taken", "The name '"+name+"' already addresses a repository in this project.")
	}
	twin := ""
	if c.wrapperRow.BackupURL != nil {
		// name is a plain segment, so ../<name>.git is never refused.
		twin, _, _ = wrapper.BackupTarget(*c.wrapperRow.BackupURL, "../"+name+".git")
	}
	if twin != "" {
		if err := a.twins.Admit(ctx, p.ID, twin, name); err != nil {
			return none, app.Refuse(http.StatusBadRequest, "backup-twin-refused", err.Error())
		}
	}

	id := repositories.NewID()
	repo, err := a.d.Repos.Create(ctx, id, mainBranch)
	if err != nil {
		return none, app.Fault("create a bare repository", err)
	}
	undo := func() {
		if _, err := a.d.Repos.Delete(id); err != nil {
			a.d.Log.Error("could not remove the bare of a create that failed", "repository", id, "error", err)
		}
	}
	seed, err := a.writer.Seed(ctx, repo, events.Address{RepoID: id, ProjectID: p.ID, RepoName: name}, mainBranch, wrapper.Template(wrapper.RepositoryTemplate), wrapper.SeedMessage)
	if err != nil {
		undo()
		return none, app.Fault("seed a repository", err)
	}
	in := repositories.Input{ProjectID: p.ID, ProjectSlug: p.Slug, Name: &name, MainBranch: ptr(mainBranch),
		Archetype: kind, Component: &component}
	if twin != "" {
		in.BackupURL = &twin
	}
	switch err := a.rows.Create(ctx, id, in); {
	case errors.Is(err, repositories.ErrNameTaken):
		undo()
		return none, app.Refuse(http.StatusConflict, "name-taken", "The name '"+name+"' already addresses a repository in this project.")
	case err != nil:
		undo()
		return none, app.Fault("write a repository row", err)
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
		return none, commitFailed(err)
	}
	rep, err := a.rows.Get(ctx, id)
	if err != nil {
		return none, app.Fault("read a repository row", err)
	}
	row, err := one(rep)
	if err != nil {
		return none, err
	}
	return apigen.CreateProjectRepository200(createResponse{Repository: row, WrapperPath: path}), nil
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

// adopt registers a repository this host already holds as a component of
// the project, under name. A row already at the id answers as it stands.
// The wrapper is not written: an adopted repository is already one of its
// entries.
func (a *api) adopt(ctx context.Context, call apigen.AdoptProjectRepositoryCall) (none apigen.AdoptProjectRepositoryAnswer, _ error) {
	body, err := app.Object(ctx, call.Body, maxBody, unread)
	if err != nil {
		return none, err
	}
	switch {
	case !gitrepo.ValidID(body.RepositoryID):
		return none, app.BadRequest("repositoryId must match " + gitrepo.IDPattern)
	case !wrapper.Segment(body.Name):
		return none, app.BadRequest("name must be " + nameRule)
	case body.URL != nil && strings.TrimSpace(*body.URL) != "" && !wrapper.SafeURL(*body.URL):
		return none, app.BadRequest("url is not a url git may be given")
	}
	if err := archetype(body.Archetype); err != nil {
		return none, err
	}
	p, err := a.project(ctx, call.Project())
	if err != nil {
		return none, err
	}
	if err := free(p.Slug, body.Name); err != nil {
		return none, err
	}
	release, err := a.writing(ctx, p.ID)
	if err != nil {
		return none, err
	}
	defer release()
	backupURL, err := a.adoptBackupURL(ctx, p.ID, body.URL)
	if err != nil {
		return none, err
	}
	if backupURL != "" {
		if err := a.twins.Admit(ctx, p.ID, backupURL, body.Name); err != nil {
			return none, app.Refuse(http.StatusBadRequest, "backup-url-refused", "url refused: "+err.Error())
		}
	}
	id := body.RepositoryID
	answer := func() (none apigen.AdoptProjectRepositoryAnswer, _ error) {
		rep, err := a.rows.Get(ctx, id)
		if err != nil {
			return none, app.Fault("read a repository row", err)
		}
		row, err := one(rep)
		if err != nil {
			return none, err
		}
		return apigen.AdoptProjectRepository200(adoptResponse{Repository: row}), nil
	}

	if _, err := a.rows.Get(ctx, id); err == nil {
		return answer()
	} else if !errors.Is(err, repositories.ErrNotFound) {
		return none, app.Fault("read a repository row", err)
	}
	repo, err := a.bare(id, "This host holds no repository "+id+"; nothing to adopt.")
	if err != nil {
		return none, err
	}
	head, err := repo.DefaultBranch(ctx)
	if err != nil {
		return none, app.Fault("read a repository's default branch", err)
	}
	// A row that was deleted leaves its names, so this may be a rename.
	if err := a.renames.Adopt(ctx, id, body.Name); err != nil {
		return none, archive.Refused("check a rename", err)
	}
	in := repositories.Input{ProjectID: p.ID, ProjectSlug: p.Slug, Name: &body.Name, MainBranch: &head, Archetype: body.Archetype}
	if backupURL != "" {
		in.BackupURL = &backupURL
	}
	switch err := a.rows.Create(ctx, id, in); {
	case errors.Is(err, repositories.ErrNameTaken):
		return none, app.Refuse(http.StatusConflict, "name-taken", "The name '"+body.Name+"' already addresses another repository in this project.")
	case err != nil && !errors.Is(err, repositories.ErrExists):
		return none, app.Fault("write a repository row", err)
	}
	return answer()
}

// adoptBackupURL is the backup url an adopt request may store: none for a
// blank url, else the url as the wrapper's forge admits it (BackupTarget).
// Anything else answers 400 backup-url-refused, so a caller cannot point a
// repository's backup at a host of its choice. The caller then asks the
// backup twin check (Twins) before it stores the url.
func (a *api) adoptBackupURL(ctx context.Context, projectID string, u *string) (string, error) {
	if u == nil || strings.TrimSpace(*u) == "" {
		return "", nil
	}
	rows, err := a.rows.ListProject(ctx, projectID)
	if err != nil {
		return "", app.Fault("list a project's repository rows", err)
	}
	wrapperURL := ""
	if wr := wrapper.WrapperOf(rows); wr != nil && wr.BackupURL != nil {
		wrapperURL = *wr.BackupURL
	}
	target, warning, err := wrapper.BackupTarget(wrapperURL, *u)
	switch {
	case err != nil:
		return "", app.Refuse(http.StatusBadRequest, "backup-url-refused", "url refused: "+err.Error())
	case target == "" && warning != "":
		return "", app.Refuse(http.StatusBadRequest, "backup-url-refused", "url refused: "+warning)
	case target == "":
		return "", app.Refuse(http.StatusBadRequest, "backup-url-refused", "url refused: the url is relative and the wrapper has no backup url to fold it against.")
	}
	return target, nil
}

// RenamedEvent is qits-projects' event for a rename.
const RenamedEvent = events.RepositoryRenamed

// DeletedEvent is qits-projects' event for a repository delete (qits-3727).
const DeletedEvent = events.RepositoryDeleted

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
// goes out. The wrapper repository itself is refused, and so is a rename
// while a release request of the repository is open (archive.RenameCheck).
func (a *api) rename(ctx context.Context, call apigen.RenameProjectRepositoryCall) (none apigen.RenameProjectRepositoryAnswer, _ error) {
	rep, err := a.row(ctx, call.RepoID())
	if err != nil {
		return none, err
	}
	if err := a.desk(ctx, rep.ProjectID); err != nil {
		return none, err
	}
	body, err := app.Object(ctx, call.Body, maxBody, unread)
	if err != nil {
		return none, err
	}
	if !wrapper.Segment(strings.TrimSpace(body.Name)) {
		return none, app.BadRequest("name must be " + nameRule)
	}
	name := strings.TrimSpace(body.Name)
	if same(rep.Archetype, ptr(apigen.RepositoryArchetypeProject.String())) {
		return none, app.BadRequest("This is the project's wrapper repository, whose name comes from the project's slug; rename the project instead.")
	}
	if same(rep.Archetype, ptr(apigen.RepositoryArchetypeAgentConfig.String())) {
		return none, app.BadRequest("This is the project's agent configuration repository, which keeps the name " + repositories.AgentConfigName + ".")
	}
	if err := free(show(rep.ProjectSlug), name); err != nil {
		return none, err
	}
	rows, err := a.rows.ListProject(ctx, rep.ProjectID)
	if err != nil {
		return none, app.Fault("list a project's repository rows", err)
	}
	c, err := a.readCatalog(ctx, rows)
	if err != nil {
		return none, err
	}
	entry, declared := c.declaring(rep)
	dir := wrapper.Dir(entry.Path)
	moves := declared && entry.Name != name
	if moves {
		if !wrapper.SafePath(entry.Path) {
			return none, app.Refuse(http.StatusUnprocessableEntity, "malformed-gitmodules", "The wrapper entry's path '"+entry.Path+"' is not a path this host writes.")
		}
		if _, err := wrapper.Rename(c.content, entry.Name, name, dir); err != nil {
			return none, commitFailed(err)
		}
	}
	if err := a.renames.Rename(ctx, rep, name); err != nil {
		return none, archive.Refused("check a rename", err)
	}
	renamed, err := a.rows.Rename(ctx, rep.ID, name)
	switch {
	case errors.Is(err, repositories.ErrNameTaken):
		return none, app.Refuse(http.StatusConflict, "name-taken", "The name '"+name+"' already addresses another repository in this project.")
	case errors.Is(err, repositories.ErrNoProject):
		return none, app.Refuse(http.StatusNotFound, "no-such-project", "")
	case err != nil:
		return none, app.Fault("rename a repository", err)
	}
	if renamed.Changed && moves {
		if err := a.moveEntry(ctx, c, entry, name, dir); err != nil {
			// Also when the move failed because the caller left.
			undo, done := app.Cleanup(ctx)
			defer done()
			if rerr := a.rows.Restore(undo, rep.ID, renamed); rerr != nil {
				a.d.Log.Error("could not put back the names of a rename that failed", "repository", rep.ID, "error", rerr)
			}
			return none, commitFailed(err)
		}
	}
	if renamed.Changed {
		a.announceRename(ctx, rep, renamed.Previous, name)
	}
	out, err := a.rows.Get(ctx, rep.ID)
	if err != nil {
		return none, app.Fault("read a repository row", err)
	}
	row, err := one(out)
	if err != nil {
		return none, err
	}
	return apigen.RenameProjectRepository200(renameResponse{Repository: row, PreviousName: renamed.Previous, Changed: renamed.Changed}), nil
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
	if _, err := events.Publish(ctx, a.d.Announcer.Bus, e); err != nil {
		a.d.Log.Error("could not publish", "event", RenamedEvent, "repository", rep.ID, "error", err)
	}
}

// setMainBranch sets the branch a repository's main is, in its row and as
// its bare's HEAD (which the push seatbelt protects). The branch must exist.
// Release requests fold onto, diff against and merge into the main branch,
// so a switch may only go to content a release already merged: the new
// branch's tip must be the current main's tip or an ancestor of it, or the
// switch is refused with 409 unreleased-content. The current main is the
// row's main branch, or the branch HEAD names when the row names none; one
// with no tip (an empty repository) allows any switch. HEAD moves first and
// is put back when the row cannot be written, so a failure leaves both as
// they were.
func (a *api) setMainBranch(ctx context.Context, call apigen.SetProjectRepositoryMainBranchCall) (none apigen.SetProjectRepositoryMainBranchAnswer, _ error) {
	rep, err := a.row(ctx, call.RepoID())
	if err != nil {
		return none, err
	}
	if err := a.desk(ctx, rep.ProjectID); err != nil {
		return none, err
	}
	body, err := app.Object(ctx, call.Body, maxBody, unread)
	if err != nil {
		return none, err
	}
	if !gitrepo.BranchName(body.Branch) {
		return none, app.BadRequest("branch must be a branch name")
	}
	repo, err := a.bare(rep.ID, "This host holds no repository "+rep.ID+".")
	if err != nil {
		return none, err
	}
	tip, err := wrapper.Tip(ctx, repo, body.Branch)
	if err != nil {
		return none, app.Fault("read a branch", err)
	}
	if tip == "" {
		return none, app.Refuse(http.StatusBadRequest, "unknown-branch", "Unknown branch: "+body.Branch)
	}
	current, err := a.currentMain(ctx, rep, repo)
	if err != nil {
		return none, err
	}
	if current != body.Branch {
		mainTip := ""
		if current != "" {
			if mainTip, err = wrapper.Tip(ctx, repo, current); err != nil {
				return none, app.Fault("read a branch", err)
			}
		}
		if mainTip != "" && tip != mainTip {
			merged, err := repo.IsAncestor(ctx, tip, mainTip)
			if err != nil {
				return none, app.Fault("compare a branch with the main branch", err)
			}
			if !merged {
				return none, app.Refuse(http.StatusConflict, "unreleased-content",
					"'"+body.Branch+"' holds commits that '"+current+"' does not; a main branch may only be switched to content a release already merged.")
			}
		}
	}
	// symbolic-ref exits 1 for a detached HEAD, which names no branch to put back.
	previous, err := repo.HeadRef(ctx)
	if err != nil && gitrepo.ExitCode(err) != 1 {
		return none, app.Fault("read HEAD", err)
	}
	ref := "refs/heads/" + body.Branch
	moved := previous != ref
	if moved {
		if err := repo.SetHead(ctx, ref); err != nil {
			return none, app.Fault("point HEAD at a branch", err)
		}
	}
	if err := a.rows.SetMainBranch(ctx, rep.ID, body.Branch); err != nil {
		if moved && previous != "" {
			// Also when the write failed because the caller left.
			undo, done := app.Cleanup(ctx)
			defer done()
			if rerr := repo.SetHead(undo, previous); rerr != nil {
				a.d.Log.Error("could not put back HEAD after a main branch switch failed", "repository", rep.ID, "head", previous, "error", rerr)
			}
		}
		return none, app.Fault("set a main branch", err)
	}
	out, err := a.rows.Get(ctx, rep.ID)
	if err != nil {
		return none, app.Fault("read a repository row", err)
	}
	row, err := one(out)
	if err != nil {
		return none, err
	}
	return apigen.SetProjectRepositoryMainBranch200(apigen.RepositoryRowAnswer{Repository: row}), nil
}

// currentMain is the branch that is rep's main: the row's, or when the row
// names none the branch the bare's HEAD names. It is "" when neither names
// one (a detached HEAD).
func (a *api) currentMain(ctx context.Context, rep repositories.Repository, repo *gitrepo.Repo) (string, error) {
	if rep.MainBranch != nil && strings.TrimSpace(*rep.MainBranch) != "" {
		return *rep.MainBranch, nil
	}
	head, err := repo.DefaultBranch(ctx)
	if err != nil {
		if gitrepo.ExitCode(err) == 1 {
			return "", nil
		}
		return "", app.Fault("read HEAD", err)
	}
	return head, nil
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
func (a *api) delete(ctx context.Context, call apigen.DeleteProjectRepositoryCall) (none apigen.DeleteProjectRepositoryAnswer, _ error) {
	rep, err := a.row(ctx, call.RepoID())
	if err != nil {
		return none, err
	}
	if same(rep.Archetype, ptr(apigen.RepositoryArchetypeProject.String())) {
		return none, app.BadRequest("This is the project's wrapper repository, the project root; it goes with the project, not on its own.")
	}
	if !rep.Archived {
		history, err := a.hasHistory(ctx, rep.ID)
		if err != nil {
			return none, app.Fault("read a repository's refs", err)
		}
		if history {
			name := rep.ID
			if rep.Name != nil && *rep.Name != "" {
				name = *rep.Name
			}
			return none, app.Refuse(http.StatusConflict, "archive-first", name+" has history. Retire it with archive (qits repositories archive --repository "+
				name+"), which keeps it readable as archived_"+name+"; delete removes only an archived repository or one with no history.")
		}
	}
	if repositories.Member(rep.Archetype) {
		rows, err := a.rows.ListProject(ctx, rep.ProjectID)
		if err != nil {
			return none, app.Fault("list a project's repository rows", err)
		}
		c, err := a.readCatalog(ctx, rows)
		if err != nil {
			return none, err
		}
		if entry, declared := c.declaring(rep); declared {
			if app.QueryText(ctx, "removeFromWrapper") != "true" {
				return none, app.Refuse(http.StatusConflict, "still-declared", "The wrapper still declares this repository at '"+entry.Path+
					"'. Remove its entry from the wrapper first, or ask with removeFromWrapper=true.")
			}
			if !wrapper.SafePath(entry.Path) {
				return none, app.Refuse(http.StatusUnprocessableEntity, "malformed-gitmodules", "The wrapper entry's path '"+entry.Path+"' is not a path this host writes.")
			}
			_, _, err := a.writer.Commit(ctx, c.repo, a.address(*c.wrapperRow), c.branch, wrapper.Change{
				Amend:    func(content string) (string, error) { return wrapper.Remove(content, entry.Name) },
				Removals: []string{entry.Path},
				Message:  "chore(platform): remove " + entry.Path + " from the project",
			})
			if err != nil {
				return none, commitFailed(err)
			}
		}
	}
	if err := a.remove(ctx, rep); err != nil {
		return none, err
	}
	return apigen.DeleteProjectRepository200(deleteResponse{Success: true}), nil
}

// remove deletes repository rep, its bare, its names and its row, and
// announces it. It ends once begun, also when the caller leaves: a row
// deleted without its event would never be announced, as no later delete
// finds it (qits-5139). While the row stays nothing is announced, and the
// next delete finishes the job. When the row is already gone, another
// delete running at the same time took it and announces it.
func (a *api) remove(ctx context.Context, rep repositories.Repository) error {
	ctx, done := app.Cleanup(ctx)
	defer done()
	if _, err := a.d.Repos.Delete(rep.ID); err != nil {
		return app.Fault("delete a bare repository", err)
	}
	if err := a.d.Names.Purge(ctx, rep.ID); err != nil {
		return app.Fault("forget a repository's names", err)
	}
	switch err := a.rows.Delete(ctx, rep.ID); {
	case errors.Is(err, repositories.ErrNotFound):
		return nil
	case err != nil:
		return app.Fault("delete a repository row", err)
	}
	a.announceDeleted(ctx, rep)
	return nil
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
	if _, err := events.Publish(ctx, a.d.Announcer.Bus, e); err != nil {
		a.d.Log.Error("could not publish", "event", DeletedEvent, "repository", rep.ID, "error", err)
	}
}
