package browse

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/workspaces"
)

// The history reads (qits-3387): the branches with where each stands
// against the main branch, the commit log, the files one commit (or one
// range) changed, one file's patch, and how the newest commits fit the
// commit-message forms. Each answers what qits-projects' repository API
// answers, so a consumer can move here without reading anything new.
//
// A range is a commit and a base: `parent` names the base on every read,
// so `parent=A` on commit B reads A..B. Without it the log reads against
// the main branch and the changes against the commit's first parent.
// Every revision is resolved to a sha first; git never sees the caller's
// text.

// The caps. Past each one the answer says so.
const (
	// MaxLogCommits is the most commits one log answers (truncated: true).
	MaxLogCommits = 1000
	// MaxChangedFiles is the most files one change list answers
	// (truncated: true, total: every file), as qits-projects caps a fold's.
	MaxChangedFiles = 2000
	// MaxDiffBytes is the largest patch one diff answers. A larger one
	// answers its change type with no text and truncated: true.
	MaxDiffBytes = 1024 * 1024
	// DefaultSubjects and MaxSubjects are commit-subjects' limit.
	DefaultSubjects = 100
	MaxSubjects     = 1000
	// EmptyTree is git's empty tree: the base of a root commit, and a base a
	// caller may name to read a whole tree as added.
	EmptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
)

// logFormat is qits-projects' CommitService LOG_FORMAT: each commit starts
// with \x1e, its fields are split by \x1f.
const logFormat = "--format=%x1e%H%x1f%h%x1f%P%x1f%an%x1f%ae%x1f%cI%x1f%s"

// repository checks the repository id and opens it. It answers the request
// and returns nil when it cannot go on.
func (a *api) repository(w http.ResponseWriter, r *http.Request) *gitrepo.Repo {
	id := r.PathValue("repoId")
	if !gitrepo.ValidID(id) {
		badRequest(w, "repoId must match "+gitrepo.IDPattern)
		return nil
	}
	return a.bare(w, r, id, "open the repository")
}

// mainBranch is the repository row's main branch, else the branch HEAD
// names.
func (a *api) mainBranch(ctx context.Context, repo *gitrepo.Repo) (string, error) {
	row, err := (&repositories.Rows{DB: a.d.DB}).Get(ctx, repo.ID)
	switch {
	case err == nil:
		if row.MainBranch != nil && *row.MainBranch != "" {
			return *row.MainBranch, nil
		}
	case !errors.Is(err, repositories.ErrNotFound):
		return "", err
	}
	return defaultBranch(ctx, repo)
}

// resolveBase resolves a base the caller named: a commit, or the empty
// tree. ok is false when it names neither.
func resolveBase(ctx context.Context, repo *gitrepo.Repo, base string) (string, bool, error) {
	if base == EmptyTree {
		return EmptyTree, true, nil
	}
	return repo.ResolveCommit(ctx, base)
}

// firstParent is the commit's first parent, or "" for a root commit.
func firstParent(ctx context.Context, repo *gitrepo.Repo, commit string) (string, error) {
	sha, ok, err := repo.ResolveCommit(ctx, commit+"^1")
	if err != nil || !ok {
		return "", err
	}
	return sha, nil
}

// --- branches ---

type branchInfo struct {
	Name string `json:"name"`
	SHA  string `json:"sha"`
	// CanCleanup is whether the branch can go with no loss
	// (qits-projects' BranchDto.canCleanup): not the main branch, nothing
	// ahead of it, and qits-workspaces lets it go.
	CanCleanup bool `json:"canCleanup"`
	// Parent is the main branch; null for the main branch itself.
	Parent *string `json:"parent"`
	// Ahead and Behind count against Parent; null when there is nothing to
	// count against.
	Ahead  *int `json:"ahead"`
	Behind *int `json:"behind"`
}

type branchesResponse struct {
	Branches []branchInfo `json:"branches"`
}

// branches answers every branch by name, each with its commit, how far it is ahead of
// and behind the main branch, and whether it can be cleaned up.
func (a *api) branches(w http.ResponseWriter, r *http.Request) {
	const what = "list branches"
	repo := a.repository(w, r)
	if repo == nil {
		return
	}
	ctx := r.Context()
	main, err := a.mainBranch(ctx, repo)
	if err != nil {
		a.d.Fail(w, r, what, err)
		return
	}
	out, err := repo.ForEachRef(ctx, "--format=%(refname)%00%(objectname)", "refs/heads/")
	if err != nil {
		a.d.Fail(w, r, what, err)
		return
	}
	type head struct{ name, sha string }
	var heads []head
	mainSHA := ""
	for _, line := range strings.Split(string(out), "\n") {
		ref, sha, ok := strings.Cut(line, "\x00")
		name, isHead := strings.CutPrefix(ref, "refs/heads/")
		if !ok || !isHead {
			continue
		}
		heads = append(heads, head{name, sha})
		if name == main {
			mainSHA = sha
		}
	}
	slices.SortFunc(heads, func(x, y head) int { return strings.Compare(x.name, y.name) })
	answer := branchesResponse{Branches: []branchInfo{}}
	for _, h := range heads {
		b := branchInfo{Name: h.name, SHA: h.sha}
		if h.name != main {
			b.Parent = &main
			if mainSHA != "" {
				ahead, behind, ok, err := aheadBehind(ctx, repo, mainSHA, h.sha)
				if err != nil {
					a.d.Fail(w, r, what, err)
					return
				}
				if ok {
					b.Ahead, b.Behind = &ahead, &behind
					b.CanCleanup = ahead == 0 && a.cleanable(ctx, repo.ID, h.name)
				}
			}
		}
		answer.Branches = append(answer.Branches, b)
	}
	send(w, http.StatusOK, answer)
}

// cleanable is qits-workspaces' half of canCleanup (qits-projects'
// WorkspaceLookup.canCleanupBranch): a name git cannot be handed as a
// branch is never cleanable, and a lookup that cannot tell, or fails, says
// no.
func (a *api) cleanable(ctx context.Context, repoID, branch string) bool {
	if strings.HasPrefix(branch, "-") {
		return false
	}
	ok, err := workspaces.Or(a.d.Workspaces).Cleanable(ctx, repoID, branch)
	if err != nil && !errors.Is(err, workspaces.ErrUnavailable) {
		a.d.Log.Warn("could not ask whether a branch can be cleaned up; it cannot", "repository", repoID, "branch", branch, "error", err)
	}
	return err == nil && ok
}

// aheadBehind counts the commits branch has that base has not (ahead) and
// the other way round (behind). ok is false when git cannot compare them,
// e.g. a branch that points at no commit.
func aheadBehind(ctx context.Context, repo *gitrepo.Repo, base, branch string) (ahead, behind int, ok bool, err error) {
	out, err := repo.Run(ctx, nil, "rev-list", "--left-right", "--count", base+"..."+branch, "--")
	if err != nil {
		var failed *gitrepo.Error
		if errors.As(err, &failed) {
			return 0, 0, false, nil
		}
		return 0, 0, false, err
	}
	f := strings.Fields(string(out))
	if len(f) != 2 {
		return 0, 0, false, nil
	}
	behind, err1 := strconv.Atoi(f[0])
	ahead, err2 := strconv.Atoi(f[1])
	if err1 != nil || err2 != nil {
		return 0, 0, false, nil
	}
	return ahead, behind, true, nil
}

// --- the log ---

// commitInfo is qits-projects' CommitDto.
type commitInfo struct {
	Hash      string   `json:"hash"`
	ShortHash string   `json:"shortHash"`
	Author    string   `json:"author"`
	Email     string   `json:"email"`
	Date      string   `json:"date"`
	Message   string   `json:"message"`
	Files     []string `json:"files"`
	Parents   []string `json:"parents"`
	// Fold is qits-projects' marker for a release request's own fold
	// merges; this host never sets it.
	Fold bool `json:"fold"`
}

type commitLogResponse struct {
	Branch    string       `json:"branch"`
	Parent    *string      `json:"parent"`
	Commits   []commitInfo `json:"commits"`
	Truncated bool         `json:"truncated"`
}

// commits answers the commits on branch that are not on its parent, newest
// first: parent as given, else the main branch. Without a parent that
// resolves, or when branch is the main branch, it is branch's whole
// history. At most limit (default and most MaxLogCommits) commits.
func (a *api) commits(w http.ResponseWriter, r *http.Request) {
	const what = "read the commit log"
	q := r.URL.Query()
	branch, parent := q.Get("branch"), q.Get("parent")
	if branch == "" || !server.ValidRev(branch) {
		badRequest(w, "branch must match "+server.RevPattern)
		return
	}
	if parent != "" && !server.ValidRev(parent) {
		badRequest(w, "parent must match "+server.RevPattern)
		return
	}
	limit, ok := limitParam(w, q.Get("limit"), MaxLogCommits, MaxLogCommits)
	if !ok {
		return
	}
	repo := a.repository(w, r)
	if repo == nil {
		return
	}
	ctx := r.Context()
	tip, found, err := repo.ResolveCommit(ctx, branch)
	if err != nil {
		a.d.Fail(w, r, what, err)
		return
	}
	if !found {
		notFound(w, noSuchRev)
		return
	}
	out := commitLogResponse{Branch: branch}
	base := ""
	if parent != "" {
		sha, found, err := repo.ResolveCommit(ctx, parent)
		if err != nil {
			a.d.Fail(w, r, what, err)
			return
		}
		if !found {
			notFound(w, noSuchRev)
			return
		}
		base, out.Parent = sha, &parent
	} else {
		main, err := a.mainBranch(ctx, repo)
		if err != nil {
			a.d.Fail(w, r, what, err)
			return
		}
		if main != "" && main != branch {
			sha, found, err := repo.ResolveCommit(ctx, main)
			if err != nil {
				a.d.Fail(w, r, what, err)
				return
			}
			if found {
				base, out.Parent = sha, &main
			}
		}
	}
	out.Commits, out.Truncated, err = readLog(ctx, repo, base, tip, limit)
	if err != nil {
		a.d.Fail(w, r, what, err)
		return
	}
	send(w, http.StatusOK, out)
}

// limitParam reads a limit query parameter: def when absent, 1 to max.
func limitParam(w http.ResponseWriter, raw string, def, max int) (int, bool) {
	if raw == "" {
		return def, true
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > max {
		badRequest(w, "limit must be between 1 and "+strconv.Itoa(max))
		return 0, false
	}
	return n, true
}

// readLog reads base..tip (tip's whole history when base is ""), newest
// first, at most limit commits; truncated reports more.
func readLog(ctx context.Context, repo *gitrepo.Repo, base, tip string, limit int) ([]commitInfo, bool, error) {
	args := []string{"log", "--name-only", logFormat, "-n", strconv.Itoa(limit + 1), tip}
	if base != "" {
		args = append(args, "^"+base)
	}
	out, err := repo.Run(ctx, nil, append(args, "--")...)
	if err != nil {
		return nil, false, err
	}
	commits := parseLog(string(out))
	if len(commits) > limit {
		return commits[:limit], true, nil
	}
	return commits, false, nil
}

// parseLog reads `git log --name-only` in logFormat: each record's first
// line holds the fields, the other lines the paths it changed (none for a
// merge).
func parseLog(out string) []commitInfo {
	commits := []commitInfo{}
	for _, block := range strings.Split(out, "\x1e") {
		if strings.TrimSpace(block) == "" {
			continue
		}
		lines := strings.Split(block, "\n")
		f := strings.Split(lines[0], "\x1f")
		if len(f) != 7 {
			continue
		}
		c := commitInfo{Hash: f[0], ShortHash: f[1], Author: f[3], Email: f[4], Date: f[5], Message: f[6],
			Files: []string{}, Parents: []string{}}
		for _, line := range lines[1:] {
			if strings.TrimSpace(line) != "" {
				c.Files = append(c.Files, line)
			}
		}
		if p := strings.TrimSpace(f[2]); p != "" {
			c.Parents = strings.Split(p, " ")
		}
		commits = append(commits, c)
	}
	return commits
}

// --- changes and diffs ---

// fileChange is qits-projects' CommitFileChangeDto. Submodule is set on a
// gitlink of a commit's change list (labelGitlinks), null everywhere else.
type fileChange struct {
	Path       string        `json:"path"`
	OldPath    *string       `json:"oldPath"`
	ChangeType string        `json:"changeType"`
	OldMode    *string       `json:"oldMode"`
	NewMode    *string       `json:"newMode"`
	OldSha     *string       `json:"oldSha"`
	NewSha     *string       `json:"newSha"`
	Submodule  *submoduleRef `json:"submodule"`
}

// submoduleRef is qits-projects' SubmoduleRefDto: the repository a gitlink
// names and its two pins, or the sentence why it cannot be expanded.
type submoduleRef struct {
	RepositoryID *string `json:"repositoryId"`
	Name         *string `json:"name"`
	OldSha       *string `json:"oldSha"`
	NewSha       *string `json:"newSha"`
	Detail       *string `json:"detail"`
}

func (f fileChange) touchesGitlink() bool {
	return f.OldMode != nil && *f.OldMode == "160000" || f.NewMode != nil && *f.NewMode == "160000"
}

type changesResponse struct {
	Commit    string       `json:"commit"`
	Parent    *string      `json:"parent"`
	Files     []fileChange `json:"files"`
	Truncated bool         `json:"truncated"`
	// Total is how many files changed; more than len(Files) when truncated
	// or read from an offset.
	Total int `json:"total"`
}

type fileDiffResponse struct {
	Path string `json:"path"`
	// OldPath is the rename's source, as /changes reports it; absent
	// unless the request named oldPath and the pair was a rename or copy.
	OldPath    *string `json:"oldPath,omitempty"`
	ChangeType string  `json:"changeType"`
	Diff       string  `json:"diff"`
	Truncated  bool    `json:"truncated"`
}

// change is a commit read against its base, both resolved.
type change struct {
	repo *gitrepo.Repo
	// commit is the commit's sha; base is the base's sha, or EmptyTree.
	commit, base string
	// asked is the commit as spelled; parent is the base as answered.
	asked  string
	parent *string
}

// openChange reads the commitHash path value and the parent query
// parameter: the commit, and its base (parent as given, else the first
// parent, else the empty tree for a root commit). It answers the request
// and returns nil when it cannot go on.
func (a *api) openChange(w http.ResponseWriter, r *http.Request, what string) *change {
	commit, parent := r.PathValue("commitHash"), r.URL.Query().Get("parent")
	if !server.ValidRev(commit) {
		badRequest(w, "commitHash must match "+server.RevPattern)
		return nil
	}
	if parent != "" && !server.ValidRev(parent) {
		badRequest(w, "parent must match "+server.RevPattern)
		return nil
	}
	repo := a.repository(w, r)
	if repo == nil {
		return nil
	}
	ctx := r.Context()
	sha, found, err := repo.ResolveCommit(ctx, commit)
	if err != nil {
		a.d.Fail(w, r, what, err)
		return nil
	}
	if !found {
		notFound(w, noSuchRev)
		return nil
	}
	c := &change{repo: repo, commit: sha, base: EmptyTree, asked: commit}
	if parent != "" {
		base, found, err := resolveBase(ctx, repo, parent)
		if err != nil {
			a.d.Fail(w, r, what, err)
			return nil
		}
		if !found {
			notFound(w, noSuchRev)
			return nil
		}
		c.base, c.parent = base, &parent
		return c
	}
	first, err := firstParent(ctx, repo, sha)
	if err != nil {
		a.d.Fail(w, r, what, err)
		return nil
	}
	if first != "" {
		c.base, c.parent = first, &first
	}
	return c
}

// pathParam reads a required repository-relative path from the query.
func pathParam(w http.ResponseWriter, r *http.Request, name string) (string, bool) {
	p := r.URL.Query().Get(name)
	if p == "" || strings.HasPrefix(p, "-") || !server.ValidPath(p) {
		badRequest(w, name+" must be a repository-relative file path")
		return "", false
	}
	return p, true
}

// changes answers the files a commit changed against its base, renames
// found, at most MaxChangedFiles. offset skips that many files of the list
// (qits-4002), so a caller reads a list past the cap page by page: the
// order is git's, the same for the same commit and base.
func (a *api) changes(w http.ResponseWriter, r *http.Request) {
	const what = "list the changes"
	offset := 0
	if v := r.URL.Query().Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			badRequest(w, "offset must be a whole number, 0 or more")
			return
		}
		offset = n
	}
	c := a.openChange(w, r, what)
	if c == nil {
		return
	}
	files, err := diffTree(r.Context(), c.repo, c.base, c.commit, "")
	if err != nil {
		a.d.Fail(w, r, what, err)
		return
	}
	out := changesResponse{Commit: c.asked, Parent: c.parent, Total: len(files)}
	files = files[min(offset, len(files)):]
	out.Files, out.Truncated = capFiles(files)
	if err := a.labelGitlinks(r.Context(), c, out.Files); err != nil {
		a.d.Fail(w, r, what, err)
		return
	}
	send(w, http.StatusOK, out)
}

// labelGitlinks sets each gitlink's submodule (qits-projects'
// ReleaseRequests.labelGitlinks, for a commit instead of a fold): the
// commit's .gitmodules, read once and only when a gitlink changed, names
// the submodule; the superproject's project resolves the name. It reads
// no submodule. A .gitmodules that cannot be read declares nothing, as
// there; a names index that cannot be read fails the list.
func (a *api) labelGitlinks(ctx context.Context, c *change, files []fileChange) error {
	if !slices.ContainsFunc(files, fileChange.touchesGitlink) {
		return nil
	}
	declared, err := gitmodulesAt(ctx, c.repo, c.commit)
	if err != nil {
		a.d.Log.Warn("could not read the commit's .gitmodules; its gitlinks are labelled as undeclared", "repository", c.repo.ID, "error", err)
	}
	held, err := a.d.Names.Of(ctx, c.repo.ID)
	if err != nil {
		return err
	}
	for i, f := range files {
		if !f.touchesGitlink() {
			continue
		}
		ref := &submoduleRef{OldSha: f.OldSha, NewSha: f.NewSha}
		section, ok := declared[f.Path]
		name := ""
		if ok {
			name = submoduleName(section)
		}
		switch {
		case !ok:
			ref.Detail = ptr("The fold does not declare this path as a submodule")
		case name == "":
			ref.Detail = ptr("The fold's manifest gives this submodule no name to resolve")
		default:
			ref.Name = &name
			id, found := "", false
			if held.ProjectID != nil {
				if id, found, err = a.d.Names.Resolve(ctx, *held.ProjectID, name); err != nil {
					return err
				}
			}
			hidden, err := a.outOfScope(ctx, id, found)
			switch {
			case err != nil:
				return err
			case hidden:
				ref.Detail = ptr(outOfScopeDetail)
			case found:
				ref.RepositoryID = &id
				ref.Detail = expandability(f)
			default:
				ref.Detail = ptr("This submodule is not a repository of this project")
			}
		}
		files[i].Submodule = ref
	}
	return nil
}

// expandability is why a gitlink that resolved cannot be expanded into
// its submodule's commits, or nil when both sides are gitlinks
// (qits-projects' expandabilityOf). f touches a gitlink.
func expandability(f fileChange) *string {
	oldLink := f.OldMode != nil && *f.OldMode == "160000"
	newLink := f.NewMode != nil && *f.NewMode == "160000"
	switch {
	case oldLink && newLink:
		return nil
	case newLink:
		return ptr("Added by this release")
	}
	return ptr("Removed by this release")
}

func ptr(s string) *string { return &s }

func capFiles(files []fileChange) ([]fileChange, bool) {
	if len(files) > MaxChangedFiles {
		return files[:MaxChangedFiles], true
	}
	return files, false
}

// diff answers the patch of one path in a commit against its base.
func (a *api) diff(w http.ResponseWriter, r *http.Request) {
	const what = "read the diff"
	path, ok := pathParam(w, r, "path")
	if !ok {
		return
	}
	oldPath := ""
	if r.URL.Query().Has("oldPath") {
		if oldPath, ok = pathParam(w, r, "oldPath"); !ok {
			return
		}
	}
	c := a.openChange(w, r, what)
	if c == nil {
		return
	}
	out, err := fileDiff(r.Context(), c.repo, c.base, c.commit, path, oldPath)
	if err != nil {
		a.d.Fail(w, r, what, err)
		return
	}
	send(w, http.StatusOK, out)
}

// diffTree lists what changed from base to commit (both shas, or the empty
// tree as base), narrowed to pathspec when it is not "". It is
// qits-projects' CommitService.listChanges: `diff-tree -r --raw -M -z`.
func diffTree(ctx context.Context, repo *gitrepo.Repo, base, commit, pathspec string) ([]fileChange, error) {
	args := []string{"diff-tree", "-r", "--raw", "-M", "-z", "--no-commit-id", base, commit, "--"}
	if pathspec != "" {
		args = append(args, pathspec)
	}
	out, err := repo.Run(ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	return parseRaw(string(out)), nil
}

// parseRaw reads `diff-tree --raw -z`: one run of NUL-ended fields,
// ":<oldMode> <newMode> <oldSha> <newSha> <STATUS>" then one path, or two
// for a rename or a copy (the source first).
func parseRaw(out string) []fileChange {
	files := []fileChange{}
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); {
		header := fields[i]
		if !strings.HasPrefix(header, ":") {
			i++
			continue
		}
		head := strings.Fields(header[1:])
		if len(head) < 5 || head[4] == "" {
			i++
			continue
		}
		code := head[4][0]
		two := code == 'R' || code == 'C'
		n := 1
		if two {
			n = 2
		}
		if i+n >= len(fields) {
			break
		}
		f := fileChange{Path: fields[i+1], ChangeType: changeType(code),
			OldMode: absent(head[0]), NewMode: absent(head[1]), OldSha: absent(head[2]), NewSha: absent(head[3])}
		if two {
			from := fields[i+1]
			f.Path, f.OldPath = fields[i+2], &from
		}
		files = append(files, f)
		i += n + 1
	}
	return files
}

// absent is nil for git's all-zero "this side does not exist".
func absent(raw string) *string {
	if strings.Trim(raw, "0") == "" {
		return nil
	}
	return &raw
}

func changeType(code byte) string {
	switch code {
	case 'A':
		return "ADDED"
	case 'D':
		return "DELETED"
	case 'R':
		return "RENAMED"
	case 'C':
		return "COPIED"
	case 'T':
		return "TYPE_CHANGED"
	}
	return "MODIFIED"
}

// fileDiff is the patch of path from base to commit. A patch over
// MaxDiffBytes answers its change type with no text. A non-empty oldPath
// other than path joins the pathspec, so -M can pair a rename with its
// source and the patch is the rename's own, not an addition.
func fileDiff(ctx context.Context, repo *gitrepo.Repo, base, commit, path, oldPath string) (fileDiffResponse, error) {
	spec := []string{path}
	if oldPath != "" && oldPath != path {
		spec = append(spec, oldPath)
	} else {
		oldPath = ""
	}
	args := append([]string{"diff-tree", "-p", "-M", "--no-commit-id", base, commit, "--"}, spec...)
	out, over, err := repo.RunCapped(ctx, MaxDiffBytes, args...)
	if err != nil {
		return fileDiffResponse{}, err
	}
	resp := fileDiffResponse{Path: path}
	if over {
		// The headers say what kind of change it is; read them alone.
		head, err := repo.Run(ctx, nil, append([]string{"diff-tree", "--summary", "-M", "--no-commit-id", base, commit, "--"}, spec...)...)
		if err != nil {
			return fileDiffResponse{}, err
		}
		resp.ChangeType, resp.Truncated = summaryChangeType(string(head)), true
	} else {
		resp.ChangeType, resp.Diff = patchChangeType(string(out)), string(out)
	}
	if oldPath != "" && (resp.ChangeType == "RENAMED" || resp.ChangeType == "COPIED") {
		resp.OldPath = &oldPath
	}
	return resp, nil
}

// patchChangeType reads the change type off a patch's headers, as
// qits-projects' changeTypeFromPatch does.
func patchChangeType(diff string) string {
	switch {
	case strings.TrimSpace(diff) == "":
		return "MODIFIED"
	case strings.Contains(diff, "new file mode"):
		return "ADDED"
	case strings.Contains(diff, "deleted file mode"):
		return "DELETED"
	case strings.Contains(diff, "rename from "):
		return "RENAMED"
	case strings.Contains(diff, "copy from "):
		return "COPIED"
	}
	return "MODIFIED"
}

// summaryChangeType reads the change type off `diff-tree --summary`.
func summaryChangeType(summary string) string {
	switch {
	case strings.Contains(summary, " create mode "):
		return "ADDED"
	case strings.Contains(summary, " delete mode "):
		return "DELETED"
	case strings.Contains(summary, " rename "):
		return "RENAMED"
	case strings.Contains(summary, " copy "):
		return "COPIED"
	}
	return "MODIFIED"
}

// --- commit subjects ---

// subjectFormat is logFormat with the raw message (%B) for the subject:
// %s joins a paragraph's lines, and the check reads the first line only.
const subjectFormat = "--format=%x1e%H%x1f%h%x1f%P%x1f%an%x1f%ae%x1f%cI%x1f%B"

type subjectCounts struct {
	Total        int `json:"total"`
	Merge        int `json:"merge"`
	Bump         int `json:"bump"`
	Release      int `json:"release"`
	Platform     int `json:"platform"`
	Subject      int `json:"subject"`
	NonComplying int `json:"nonComplying"`
}

type nonComplyingCommit struct {
	Hash        string `json:"hash"`
	ShortHash   string `json:"shortHash"`
	Subject     string `json:"subject"`
	AuthorName  string `json:"authorName"`
	AuthorEmail string `json:"authorEmail"`
	Date        string `json:"date"`
}

type subjectsResponse struct {
	RepositoryID string               `json:"repositoryId"`
	Branch       string               `json:"branch"`
	Limit        int                  `json:"limit"`
	Counts       subjectCounts        `json:"counts"`
	NonComplying []nonComplyingCommit `json:"nonComplying"`
	QualifiedIDs []string             `json:"qualifiedIds"`
}

// commitSubjects counts how the newest limit commits of branch (default the
// main branch) fit the commit-message forms the push check accepts, and
// lists those that fit none.
func (a *api) commitSubjects(w http.ResponseWriter, r *http.Request) {
	const what = "measure the commit subjects"
	q := r.URL.Query()
	branch := q.Get("branch")
	if branch != "" && !server.ValidRev(branch) {
		badRequest(w, "branch must match "+server.RevPattern)
		return
	}
	limit, ok := limitParam(w, q.Get("limit"), DefaultSubjects, MaxSubjects)
	if !ok {
		return
	}
	repo := a.repository(w, r)
	if repo == nil {
		return
	}
	ctx := r.Context()
	if branch == "" {
		main, err := a.mainBranch(ctx, repo)
		if err != nil {
			a.d.Fail(w, r, what, err)
			return
		}
		branch = main
	}
	tip, found, err := repo.ResolveCommit(ctx, branch)
	if err != nil {
		a.d.Fail(w, r, what, err)
		return
	}
	if !found {
		notFound(w, noSuchRev)
		return
	}
	out, err := repo.Run(ctx, nil, "log", subjectFormat, "-n", strconv.Itoa(limit), tip, "--")
	if err != nil {
		a.d.Fail(w, r, what, err)
		return
	}
	answer := subjectsResponse{RepositoryID: repo.ID, Branch: branch, Limit: limit,
		NonComplying: []nonComplyingCommit{}, QualifiedIDs: []string{}}
	seen := map[string]bool{}
	for _, block := range strings.Split(string(out), "\x1e") {
		if strings.TrimSpace(block) == "" {
			continue
		}
		f := strings.SplitN(block, "\x1f", 7)
		if len(f) != 7 {
			continue
		}
		parents := len(strings.Fields(f[2]))
		subject := refrules.FirstLine(f[6])
		answer.Counts.Total++
		switch refrules.Classify(subject, parents) {
		case "MERGE":
			answer.Counts.Merge++
		case "BUMP":
			answer.Counts.Bump++
		case "RELEASE":
			answer.Counts.Release++
		case "PLATFORM":
			answer.Counts.Platform++
		case "SUBJECT":
			answer.Counts.Subject++
			for _, id := range qualifiedIDs(subject) {
				if !seen[id] {
					seen[id] = true
					answer.QualifiedIDs = append(answer.QualifiedIDs, id)
				}
			}
		default:
			answer.Counts.NonComplying++
			answer.NonComplying = append(answer.NonComplying, nonComplyingCommit{
				Hash: f[0], ShortHash: f[1], Subject: subject, AuthorName: f[3], AuthorEmail: f[4], Date: f[5]})
		}
	}
	send(w, http.StatusOK, answer)
}

var (
	subjectHead  = regexp.MustCompile(`^([^()\s:]*)\(([^()]+)\)(!?):`)
	subjectScope = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9-]*)-([0-9]{1,18})$`)
)

// qualifiedIDs are the ids a subject's scope names, as qits-projects'
// CommitSubjectEntities.references reads them: none unless every part of
// the scope is one. The number loses its leading zeros.
func qualifiedIDs(subject string) []string {
	head := subjectHead.FindStringSubmatch(strings.TrimSpace(subject))
	if head == nil {
		return nil
	}
	var ids []string
	for _, part := range strings.Split(head[2], ",") {
		m := subjectScope.FindStringSubmatch(strings.TrimSpace(part))
		if m == nil {
			return nil
		}
		n, err := strconv.ParseInt(m[2], 10, 64)
		if err != nil {
			return nil
		}
		id := m[1] + "-" + strconv.FormatInt(n, 10)
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// isAncestor reports whether ancestor is reachable from descendant.
func isAncestor(ctx context.Context, repo *gitrepo.Repo, ancestor, descendant string) (bool, error) {
	_, err := repo.Run(ctx, nil, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	if gitrepo.ExitCode(err) == 1 {
		return false, nil
	}
	return false, err
}
