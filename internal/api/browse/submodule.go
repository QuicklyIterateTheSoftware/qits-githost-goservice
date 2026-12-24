package browse

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

// The submodule reads (qits-3387): one gitlink a change moves, expanded
// into the submodule's own history. They answer what qits-projects'
// release request answers at …/changes/submodule and
// …/changes/submodule/diff, for any commit and base instead of a fold.
//
// The caller names a path and never a repository: the change must move
// that very path from one gitlink to another, the commit's .gitmodules
// names the submodule (its url's last segment, else its path's), and the
// superproject's project resolves that name. So these reads reach only
// the repositories the change pins. Every step that stops is a sentence in
// detail on a 200, never an error: a wrapper moves many submodules, and
// one that cannot be read must not fail the others. The sentences are
// qits-projects'.

// maxGitmodulesBytes bounds the .gitmodules read.
const maxGitmodulesBytes = 1024 * 1024

// The shapes of the API, as docs/openapi.yml has them.
type (
	submoduleChangesResponse = apigen.SubmoduleChanges
)

// submoduleTarget is what both reads agree on before they read the
// submodule: which repository, which two pins, or the sentence why not.
type submoduleTarget struct {
	path           string
	sibling        *gitrepo.Repo
	repositoryID   *string
	repositoryName *string // as its row has it
	name           *string // as .gitmodules has it
	oldSha, newSha *string
	detail         string
}

func (s submoduleTarget) answer() submoduleChangesResponse {
	out := submoduleChangesResponse{Path: s.path, RepositoryID: s.repositoryID, RepositoryName: s.repositoryName, Name: s.name,
		OldSha: s.oldSha, NewSha: s.newSha, Commits: []commitInfo{}, Files: []fileChange{},
		Truncated: false, Detail: nil}
	if s.detail != "" {
		out.Detail = &s.detail
	}
	return out
}

func stopped(path, detail string) submoduleTarget { return submoduleTarget{path: path, detail: detail} }

// submoduleChanges answers the submodule's commits and changed files
// between the two pins the change moves the gitlink at path between.
func (a *api) submoduleChanges(ctx context.Context, call apigen.GetSubmoduleChangesCall) (none apigen.GetSubmoduleChangesAnswer, _ error) {
	const what = "expand the submodule"
	path := call.Path()
	if err := pathParam("path", path); err != nil {
		return none, err
	}
	c, err := a.openChange(ctx, call.RepoID(), call.CommitHash(), call.Parent(), what)
	if err != nil {
		return none, err
	}
	target, err := a.submoduleTarget(ctx, c, path)
	if err != nil {
		return none, app.Fault(what, err)
	}
	out := target.answer()
	if target.detail != "" {
		return apigen.GetSubmoduleChanges200(out), nil
	}
	read := func() error {
		oldSha, newSha := *target.oldSha, *target.newSha
		detail := ""
		descends, err := isAncestor(ctx, target.sibling, oldSha, newSha)
		if err != nil {
			return err
		}
		if !descends {
			detail = "The new pin is not a descendant of the old one; these are the commits it adds, not the whole difference"
		}
		commits, cut, err := readLog(ctx, target.sibling, oldSha, newSha, MaxLogCommits)
		if err != nil {
			return err
		}
		if len(commits) == 0 && detail != "" {
			detail = "This release moves the pin back to " + short(newSha)
		}
		if cut {
			detail = join(detail, "This submodule release brings more than "+strconv.Itoa(MaxLogCommits)+
				" commits; the newest "+strconv.Itoa(MaxLogCommits)+" are listed")
		}
		files, err := diffTree(ctx, target.sibling, oldSha, newSha, "")
		if err != nil {
			return err
		}
		if len(files) > MaxChangedFiles {
			detail = join(detail, "This submodule release touches "+strconv.Itoa(len(files))+
				" files; the first "+strconv.Itoa(MaxChangedFiles)+" are listed")
		}
		out.Commits = commits
		out.Files, out.Truncated = capFiles(files)
		if detail != "" {
			out.Detail = &detail
		}
		return nil
	}
	if err := read(); err != nil {
		a.d.Log.Warn("could not read the submodule", "repository", *target.repositoryID, "error", err)
		out = submoduleTarget{path: path, repositoryID: target.repositoryID, repositoryName: target.repositoryName, name: target.name,
			oldSha: target.oldSha, newSha: target.newSha, detail: "Could not read " + *target.name}.answer()
	}
	return apigen.GetSubmoduleChanges200(out), nil
}

// submoduleDiff answers the patch of file inside the submodule at path,
// between the two pins. A chain that stops answers an empty patch.
func (a *api) submoduleDiff(ctx context.Context, call apigen.GetSubmoduleFileDiffCall) (none apigen.GetSubmoduleFileDiffAnswer, _ error) {
	const what = "read the submodule diff"
	path, file := call.Path(), call.File()
	if err := pathParam("path", path); err != nil {
		return none, err
	}
	if err := pathParam("file", file); err != nil {
		return none, err
	}
	c, err := a.openChange(ctx, call.RepoID(), call.CommitHash(), call.Parent(), what)
	if err != nil {
		return none, err
	}
	target, err := a.submoduleTarget(ctx, c, path)
	if err != nil {
		return none, app.Fault(what, err)
	}
	empty := fileDiffResponse{Path: file, ChangeType: apigen.CommitFileDiffChangeTypeModified, Diff: "", Truncated: false}
	if target.detail != "" {
		return apigen.GetSubmoduleFileDiff200(empty), nil
	}
	out, err := fileDiff(ctx, target.sibling, *target.oldSha, *target.newSha, file, "")
	if err != nil {
		a.d.Log.Warn("could not read the submodule diff", "repository", *target.repositoryID, "error", err)
		return apigen.GetSubmoduleFileDiff200(empty), nil
	}
	return apigen.GetSubmoduleFileDiff200(out), nil
}

// submoduleTarget follows the chain from the change's gitlink at path to
// the submodule repository. An error is a failure of this host (the name
// index or the superproject cannot be read); everything else is an answer.
func (a *api) submoduleTarget(ctx context.Context, c *change, path string) (submoduleTarget, error) {
	changed, err := diffTree(ctx, c.repo, c.base, c.commit, path)
	if err != nil {
		return submoduleTarget{}, err
	}
	var entry *fileChange
	for i := range changed {
		if changed[i].Path == path {
			entry = &changed[i]
			break
		}
	}
	if entry == nil {
		return stopped(path, "This release does not change this path"), nil
	}
	if !touchesGitlink(*entry) {
		return stopped(path, "This path is not a submodule in this release"), nil
	}
	pinned := func(detail string) submoduleTarget {
		return submoduleTarget{path: path, oldSha: entry.OldSha, newSha: entry.NewSha, detail: detail}
	}
	oldLink := entry.OldMode != nil && *entry.OldMode == "160000"
	newLink := entry.NewMode != nil && *entry.NewMode == "160000"
	switch {
	case !oldLink:
		return pinned("Added by this release"), nil
	case !newLink:
		return pinned("Removed by this release"), nil
	}

	declared, err := gitmodulesAt(ctx, c.repo, c.commit)
	if err != nil {
		return submoduleTarget{}, err
	}
	section, ok := declared[path]
	if !ok {
		return stopped(path, "The fold does not declare this path as a submodule"), nil
	}
	name := submoduleName(section)
	if name == "" {
		return stopped(path, "The fold's manifest gives this submodule no name to resolve"), nil
	}
	t := pinned("")
	t.name = &name
	held, err := a.d.Names.Of(ctx, c.repo.ID)
	if err != nil {
		return submoduleTarget{}, err
	}
	id, found := "", false
	if held.ProjectID != nil {
		id, found, err = a.d.Names.Resolve(ctx, *held.ProjectID, name)
		if err != nil {
			return submoduleTarget{}, err
		}
	}
	if hidden, err := a.outOfScope(ctx, id, found); err != nil || hidden {
		t.detail = outOfScopeDetail
		return t, err
	}
	if !found {
		t.detail = "This submodule is not a repository of this project"
		return t, nil
	}
	shown, err := a.shownNames(ctx, map[string]string{id: name})
	if err != nil {
		return submoduleTarget{}, err
	}
	t.repositoryID, t.repositoryName = &id, ptr(shown[id])
	t.sibling, err = a.d.Repos.Open(id)
	if err != nil {
		a.d.Log.Warn("could not read the submodule", "repository", id, "error", err)
	}
	if t.sibling == nil {
		t.detail = "Could not read " + name
		return t, nil
	}
	for _, pin := range []string{*t.oldSha, *t.newSha} {
		_, held, err := t.sibling.ResolveCommit(ctx, pin)
		if err != nil {
			a.d.Log.Warn("could not read the submodule", "repository", id, "error", err)
			t.detail = "Could not read " + name
			return t, nil
		}
		if !held {
			t.detail = short(pin) + " is not in " + name + "'s history"
			return t, nil
		}
	}
	return t, nil
}

// outOfScopeDetail is the submodule's sentence for a token bound to
// another repository: the same whether the submodule's repository exists
// or not, and without its id.
const outOfScopeDetail = "The token is bound to one repository; this submodule is not read"

// outOfScope reports whether the caller's token is bound to one repository
// that is not the submodule's: id, when found. A bound token never learns
// what a name resolves to unless it is its own repository.
func (a *api) outOfScope(ctx context.Context, id string, found bool) (bool, error) {
	who := access.From(ctx)
	if _, bound := who.BoundRepository(); !bound {
		return false, nil
	}
	if !found {
		return true, nil
	}
	ok, err := a.d.Reaches(ctx, who, id)
	return !ok, err
}

// gitmodulesSection is one submodule section of a .gitmodules.
type gitmodulesSection struct{ path, url string }

// gitmodulesAt maps each path the .gitmodules at commit declares to its
// section; the first section that claims a path wins. No file, or a file
// git cannot read as a config, declares nothing.
func gitmodulesAt(ctx context.Context, repo *gitrepo.Repo, commit string) (map[string]gitmodulesSection, error) {
	declared := map[string]gitmodulesSection{}
	e, found, err := repo.Lookup(ctx, commit, ".gitmodules")
	if err != nil || !found || !e.IsFile() {
		return declared, err
	}
	if e.Size > maxGitmodulesBytes {
		return declared, nil
	}
	out, err := repo.Run(ctx, nil, "config", "--blob", e.SHA, "-z", "--get-regexp", `^submodule\..*\.(path|url)$`)
	if err != nil {
		var failed *gitrepo.Error
		if errors.As(err, &failed) && (failed.Code == 1 || failed.Code == 128) {
			return declared, nil
		}
		return nil, err
	}
	sections := map[string]*gitmodulesSection{}
	var order []string
	for _, rec := range strings.Split(string(out), "\x00") {
		key, value, ok := strings.Cut(rec, "\n")
		if !ok {
			continue
		}
		rest := strings.TrimPrefix(key, "submodule.")
		dot := strings.LastIndexByte(rest, '.')
		if dot < 0 {
			continue
		}
		name, field := rest[:dot], rest[dot+1:]
		s, seen := sections[name]
		if !seen {
			s = &gitmodulesSection{}
			sections[name] = s
			order = append(order, name)
		}
		if field == "path" {
			s.path = value
		} else {
			s.url = value
		}
	}
	for _, name := range order {
		s := sections[name]
		if strings.TrimSpace(s.path) == "" {
			continue
		}
		if _, taken := declared[s.path]; !taken {
			declared[s.path] = *s
		}
	}
	return declared, nil
}

// submoduleName is the url's last segment without .git, else the path's
// last segment: qits-projects' submoduleName.
func submoduleName(s gitmodulesSection) string {
	if url := strings.TrimSpace(s.url); url != "" {
		tail := strings.TrimSpace(url[strings.LastIndexByte(url, '/')+1:])
		tail = strings.TrimSuffix(tail, ".git")
		if strings.TrimSpace(tail) != "" {
			return tail
		}
	}
	path := strings.TrimSpace(s.path)
	return strings.TrimSpace(path[strings.LastIndexByte(path, '/')+1:])
}

// short is a sha's first ten characters, as qits-projects shortens one.
func short(sha string) string {
	if len(sha) <= 10 {
		return sha
	}
	return sha[:10]
}

// join adds a sentence to a detail.
func join(detail, more string) string {
	if detail == "" {
		return more
	}
	return detail + ". " + more
}
