// Package refs is the git primitives: the REST routes a platform service
// composes its release flow from. They speak refs, shas and paths and know
// nothing about what they are used for.
//
//	POST   /githost/api/repositories/{repoId}/merges           fold sources into a target branch
//	POST   /githost/api/repositories/{repoId}/tags             create an annotated tag, never twice
//	POST   /githost/api/repositories/{repoId}/commits          write files as one commit on a branch
//	GET    /githost/api/repositories/{repoId}/branches/{name}  where a branch stands
//	DELETE /githost/api/repositories/{repoId}/branches/{name}  delete a branch, never the default one
//	GET    /githost/api/repositories/{repoId}/contains         whether one commit is in another
//
// They are for machines only (qits:system); the branch read also admits
// qits:agent. Every ref move is announced exactly like a push.
package refs

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
)

const (
	// revPattern is what a source may look like: a full ref, a short name or
	// a sha. No revision expressions (^~@{}:), no leading dash or dot.
	revPattern = "[A-Za-z0-9][A-Za-z0-9._/-]{0,254}"
	// maxSources bounds one merge.
	maxSources = 64
	// maxFiles and maxFileBytes bound one commit (and the resolutions of
	// one merge).
	maxFiles     = 512
	maxFileBytes = 1024 * 1024
	maxPathBytes = 1024
	// maxBody bounds a request body: the most files of the most bytes.
	maxBody = 600 << 20

	// defaultMergeAttributes is every repository's info/attributes for a
	// fold (qits-1691): two branches that each append a line to the memory
	// index keep both lines.
	defaultMergeAttributes = "memory/MEMORY.md merge=union"
)

var (
	revRE  = regexp.MustCompile(`^` + revPattern + `$`)
	shaRE  = regexp.MustCompile(`^[0-9a-f]{40}$`)
	prefix = "/githost/api/repositories/{repoId}"
)

type handler struct {
	d *app.Deps
	// attributes is the gitattributes file a merge reads, or "".
	attributes string
}

// Register adds the git primitives to mux.
func Register(mux app.Mux, d *app.Deps) {
	h := &handler{d: d, attributes: mergeAttributes(d)}
	machine := d.Auth.Require(access.MachineRole)
	reader := d.Auth.Require(access.MachineRole, access.AgentRole)
	mux.Handle("POST "+prefix+"/merges", machine(http.HandlerFunc(h.merge)))
	mux.Handle("POST "+prefix+"/tags", machine(http.HandlerFunc(h.tag)))
	mux.Handle("POST "+prefix+"/commits", machine(http.HandlerFunc(h.commit)))
	mux.Handle("GET "+prefix+"/branches/{name...}", reader(http.HandlerFunc(h.branch)))
	mux.Handle("DELETE "+prefix+"/branches/{name...}", machine(http.HandlerFunc(h.deleteBranch)))
	mux.Handle("GET "+prefix+"/contains", machine(http.HandlerFunc(h.contains)))
}

// mergeAttributes writes the merge's gitattributes file and returns its
// path. QITS_GITHOST_MERGE_INFO_ATTRIBUTES replaces the rules; set and
// empty, there are none.
func mergeAttributes(d *app.Deps) string {
	text, set := os.LookupEnv("QITS_GITHOST_MERGE_INFO_ATTRIBUTES")
	if !set {
		text = defaultMergeAttributes
	}
	if strings.TrimSpace(text) == "" {
		return ""
	}
	dir := d.Config.StateDir()
	path := filepath.Join(dir, "merge-attributes")
	if err := os.MkdirAll(dir, 0o750); err == nil {
		if err = os.WriteFile(path, []byte(text+"\n"), 0o640); err == nil {
			return path
		}
	}
	d.Log.Warn("could not write the merge attributes; folds merge without them", "path", path)
	return ""
}

// errorBody is the house error shape: a code a caller branches on and a
// detail for a person reading a log.
type errorBody struct {
	Error  string `json:"error"`
	Detail string `json:"detail,omitempty"`
}

func badRequest(w http.ResponseWriter, detail string) {
	app.JSON(w, http.StatusBadRequest, errorBody{"bad-request", detail})
}

func notFound(w http.ResponseWriter, code, detail string) {
	app.JSON(w, http.StatusNotFound, errorBody{code, detail})
}

func conflictBody(w http.ResponseWriter, code, detail string) {
	app.JSON(w, http.StatusConflict, errorBody{code, detail})
}

// malformedMessage is the 422 for a commit message no accepted form takes.
func malformedMessage(w http.ResponseWriter, message string) {
	lines := append([]string{"commit message matches no accepted form: " + refrules.FirstLine(message)}, refrules.AcceptedForms()...)
	app.JSON(w, http.StatusUnprocessableEntity, errorBody{"malformed-commit-message", strings.Join(lines, "\n")})
}

// readBody decodes a JSON body into v. It reports false (and has answered)
// when the body is malformed; an empty body or a JSON null leaves v nil.
func readBody[T any](w http.ResponseWriter, r *http.Request) (*T, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		badRequest(w, "the body could not be read: "+err.Error())
		return nil, false
	}
	var v *T
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil, true
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		badRequest(w, "the body is not valid JSON: "+err.Error())
		return nil, false
	}
	return v, true
}

func validRev(rev string) bool { return !strings.Contains(rev, "..") && revRE.MatchString(rev) }

// validRefName is git's own rule for a ref name (git check-ref-format).
func validRefName(ref string) bool {
	if ref == "" || ref == "@" || strings.HasPrefix(ref, "/") || strings.HasSuffix(ref, "/") ||
		strings.HasSuffix(ref, ".") || strings.Contains(ref, "..") || strings.Contains(ref, "//") ||
		strings.Contains(ref, "@{") || !utf8.ValidString(ref) {
		return false
	}
	for _, c := range []byte(ref) {
		if c < 0x20 || c == 0x7f || strings.IndexByte(" ~^:?*[\\", c) >= 0 {
			return false
		}
	}
	for _, part := range strings.Split(ref, "/") {
		if strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func isBranchRef(ref string) bool {
	return len(ref) > len("refs/heads/") && strings.HasPrefix(ref, "refs/heads/") && validRefName(ref)
}

// branchRef is the full ref for a branch named either way, or "".
func branchRef(name string) string {
	if strings.TrimSpace(name) == "" {
		return ""
	}
	ref := name
	if !strings.HasPrefix(ref, "refs/heads/") {
		ref = "refs/heads/" + name
	}
	if !isBranchRef(ref) {
		return ""
	}
	return ref
}

// tagRef is the full ref for a tag named either way, or "".
func tagRef(name string) string {
	if strings.TrimSpace(name) == "" {
		return ""
	}
	ref := name
	if !strings.HasPrefix(ref, "refs/tags/") {
		ref = "refs/tags/" + name
	}
	if len(ref) <= len("refs/tags/") || !validRefName(ref) {
		return ""
	}
	return ref
}

// validPath is a repository-relative file path: no leading slash, no ".",
// ".." or empty segment, no control character.
func validPath(path string) bool {
	if path == "" || len(path) > maxPathBytes || strings.HasPrefix(path, "/") {
		return false
	}
	for _, c := range []byte(path) {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	for _, seg := range strings.Split(path, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// author is a caller's own identity: both halves or neither.
type author struct {
	Name  *string `json:"name"`
	Email *string `json:"email"`
}

// personOf is the caller's identity when it named one, the configured one
// otherwise.
func (h *handler) personOf(a *author) person {
	if a != nil && a.Name != nil && a.Email != nil && strings.TrimSpace(*a.Name) != "" && strings.TrimSpace(*a.Email) != "" {
		return person{identPart(*a.Name), identPart(*a.Email)}
	}
	return person{identPart(h.d.Config.AuthorName), identPart(h.d.Config.AuthorEmail)}
}

// open opens the repository the path names. It answers the request and
// returns nil when there is none (404) or its directory cannot be read (500).
func (h *handler) open(w http.ResponseWriter, r *http.Request, what string) *gitrepo.Repo {
	id := r.PathValue("repoId")
	repo, err := h.d.Repos.Open(id)
	switch {
	case err != nil:
		h.d.Fail(w, r, what, err)
	case repo == nil:
		notFound(w, "no-such-repository", id)
	}
	return repo
}

// moveRef moves ref from expectedOld ("" for none) to to as a
// compare-and-swap, and announces the move. It returns a refusal body when
// the ref was not where this request read it.
func (h *handler) moveRef(ctx context.Context, repo *gitrepo.Repo, addr events.Address, ref, expectedOld, to, reflog string) (*errorBody, error) {
	if expectedOld == to {
		return nil, nil
	}
	old := expectedOld
	if old == "" {
		old = gitrepo.ZeroSHA
	}
	if _, err := repo.Run(ctx, nil, "update-ref", "-m", "qits-githost: "+reflog, ref, to, old); err != nil {
		current, rerr := exactRef(ctx, repo, ref)
		if rerr == nil && current != expectedOld {
			return &errorBody{"ref-moved", ref + ": LOCK_FAILURE"}, nil
		}
		return nil, err
	}
	h.d.Announcer.Announce(ctx, repo, addr, []refrules.Command{{Old: old, New: to, Ref: ref}})
	return nil, nil
}

func address(repoID string, projectID, repoName *string) events.Address {
	a := events.Address{RepoID: repoID}
	if projectID != nil {
		a.ProjectID = strings.TrimSpace(*projectID)
	}
	if repoName != nil {
		a.RepoName = strings.TrimSpace(*repoName)
	}
	return a
}

// --- tags ------------------------------------------------------------------

type tagRequest struct {
	Name      string  `json:"name"`
	SHA       string  `json:"sha"`
	Message   *string `json:"message"`
	Author    *author `json:"author"`
	ProjectID *string `json:"projectId"`
	RepoName  *string `json:"repoName"`
}

type tagResponse struct {
	Tag    string `json:"tag"`
	SHA    string `json:"sha"`
	Object string `json:"object"`
}

type tagExists struct {
	Error string `json:"error"`
	Tag   string `json:"tag"`
	SHA   string `json:"sha"`
}

// tag creates an annotated tag, and refuses a name that is taken with a
// 409 tag-exists: the platform's version-uniqueness guarantee. The ref is
// created only if it does not exist, so two callers racing for one name
// get one tag and one refusal.
func (h *handler) tag(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !gitrepo.ValidID(r.PathValue("repoId")) {
		badRequest(w, "repoId must match "+gitrepo.IDPattern)
		return
	}
	req, ok := readBody[tagRequest](w, r)
	if !ok {
		return
	}
	if req == nil {
		badRequest(w, "a tag needs a body")
		return
	}
	ref := tagRef(req.Name)
	if ref == "" {
		badRequest(w, "name must be a valid tag name or a refs/tags/… ref name")
		return
	}
	if !validRev(req.SHA) {
		badRequest(w, "sha must match "+revPattern)
		return
	}
	repo := h.open(w, r, "tag")
	if repo == nil {
		return
	}
	existing, err := exactRef(ctx, repo, ref)
	if err != nil {
		h.d.Fail(w, r, "tag", err)
		return
	}
	if existing != "" {
		app.JSON(w, http.StatusConflict, tagExists{"tag-exists", ref, existing})
		return
	}
	o := &odb{repo: repo}
	id, found, err := resolve(ctx, o, req.SHA)
	if err != nil {
		h.d.Fail(w, r, "tag", err)
		return
	}
	if !found {
		notFound(w, "no-such-object", req.SHA)
		return
	}
	commit, kind, err := commitOf(ctx, o, id)
	if err != nil {
		h.d.Fail(w, r, "tag", err)
		return
	}
	if kind != isCommit {
		badRequest(w, "sha does not name a commit: "+req.SHA)
		return
	}
	name := strings.TrimPrefix(ref, "refs/tags/")
	message := name
	if req.Message != nil && strings.TrimSpace(*req.Message) != "" {
		message = *req.Message
	}
	tagID, err := writeTag(ctx, o, commit, name, h.personOf(req.Author), message)
	if err != nil {
		h.d.Fail(w, r, "tag", err)
		return
	}
	refused, err := h.moveRef(ctx, repo, address(repo.ID, req.ProjectID, req.RepoName), ref, "", tagID, "tag "+name)
	if err != nil {
		h.d.Fail(w, r, "tag", err)
		return
	}
	if refused != nil {
		// Lost the race: the other caller's tag is the one that exists.
		if raced, err := exactRef(ctx, repo, ref); err == nil && raced != "" {
			app.JSON(w, http.StatusConflict, tagExists{"tag-exists", ref, raced})
			return
		}
		app.JSON(w, http.StatusConflict, refused)
		return
	}
	app.JSON(w, http.StatusCreated, tagResponse{ref, tagID, commit})
}

// --- commits ---------------------------------------------------------------

type commitRequest struct {
	Ref         string             `json:"ref"`
	Message     *string            `json:"message"`
	Files       map[string]*string `json:"files"`
	DeletePaths []string           `json:"deletePaths"`
	Gitlinks    map[string]*string `json:"gitlinks"`
	Author      *author            `json:"author"`
	ProjectID   *string            `json:"projectId"`
	RepoName    *string            `json:"repoName"`
	Parent      *string            `json:"parent"`
	ExpectedOld *string            `json:"expectedOld"`
}

type commitResponse struct {
	Ref     string `json:"ref"`
	SHA     string `json:"sha"`
	Parent  string `json:"parent"`
	Outcome string `json:"outcome"`
}

// commit writes one commit's worth of files onto a branch: the content is
// the caller's, and this host reads none of it. An edit that gives the
// parent's own tree writes nothing ("unchanged"). The message is held to
// the push's rule with one parent. The ref moves as a compare-and-swap
// from expectedOld, which every commit sends (qits-3588): the tip the
// caller read, or 40 zeros creating the ref on parent.
func (h *handler) commit(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !gitrepo.ValidID(r.PathValue("repoId")) {
		badRequest(w, "repoId must match "+gitrepo.IDPattern)
		return
	}
	req, ok := readBody[commitRequest](w, r)
	if !ok {
		return
	}
	if req == nil {
		badRequest(w, "a commit needs a body")
		return
	}
	if !isBranchRef(req.Ref) {
		badRequest(w, "ref must be a valid refs/heads/… ref name")
		return
	}
	if len(req.Files) == 0 && len(req.DeletePaths) == 0 && len(req.Gitlinks) == 0 {
		badRequest(w, "a commit must write or delete at least one path")
		return
	}
	if len(req.Files)+len(req.DeletePaths)+len(req.Gitlinks) > maxFiles {
		badRequest(w, "at most "+strconv.Itoa(maxFiles)+" paths in one commit")
		return
	}
	for _, path := range sortedKeys(req.Files) {
		if !validPath(path) {
			badRequest(w, "not a repository-relative file path: "+path)
			return
		}
		content := req.Files[path]
		if content == nil {
			badRequest(w, "no content for "+path+" (a deletion goes in deletePaths)")
			return
		}
		if len(*content) > maxFileBytes {
			badRequest(w, path+" is larger than "+strconv.Itoa(maxFileBytes)+" bytes")
			return
		}
	}
	for _, path := range req.DeletePaths {
		if !validPath(path) {
			badRequest(w, "not a repository-relative file path: "+path)
			return
		}
	}
	gitlinks := map[string]string{}
	for _, path := range sortedKeys(req.Gitlinks) {
		if !validPath(path) {
			badRequest(w, "not a repository-relative file path: "+path)
			return
		}
		if _, both := req.Files[path]; both {
			badRequest(w, path+" is both a file and a gitlink")
			return
		}
		sha := req.Gitlinks[path]
		if sha == nil || !shaRE.MatchString(*sha) {
			badRequest(w, "a gitlink pins a full 40-hex commit sha; "+path+" does not")
			return
		}
		gitlinks[path] = *sha
	}
	if req.Message == nil || strings.TrimSpace(*req.Message) == "" {
		badRequest(w, "a commit needs a message")
		return
	}
	if req.Parent != nil && !shaRE.MatchString(*req.Parent) {
		badRequest(w, "parent must be a full 40-hex commit sha")
		return
	}
	// expectedOld is required (qits-3588): a commit without it could land on
	// a tip the caller never read and overwrite another writer.
	if req.ExpectedOld == nil || *req.ExpectedOld == "" {
		badRequest(w, "a commit needs expectedOld: the ref's current full 40-hex sha, or 40 zeros for a new ref")
		return
	}
	if !shaRE.MatchString(*req.ExpectedOld) {
		badRequest(w, "expectedOld must be a full 40-hex commit sha, or 40 zeros for a new ref")
		return
	}
	// A new ref has no tip to build on, so it names the commit it starts from.
	creating := *req.ExpectedOld == gitrepo.ZeroSHA
	if creating && req.Parent == nil {
		badRequest(w, "a new ref (expectedOld of 40 zeros) needs a parent")
		return
	}
	// The commit this writes always has exactly one parent, so MERGE never applies.
	if !refrules.Complies(*req.Message, 1) {
		malformedMessage(w, *req.Message)
		return
	}

	repo := h.open(w, r, "commit")
	if repo == nil {
		return
	}
	tip, err := exactRef(ctx, repo, req.Ref)
	if err != nil {
		h.d.Fail(w, r, "commit", err)
		return
	}
	// expectedOld is a compare-and-swap on the ref (qits-3550): the ref must
	// stand where the caller read it, or be absent when it says 40 zeros.
	expected := "" // absent
	if !creating {
		expected = *req.ExpectedOld
	}
	if tip != expected {
		conflictBody(w, "ref-moved", req.Ref+" is at "+describeTip(tip)+", not "+describeTip(expected))
		return
	}
	o, s, err := newScratch(repo)
	if err != nil {
		h.d.Fail(w, r, "commit", err)
		return
	}
	defer s.discard()
	parentID := tip
	if req.Parent != nil {
		parentID = *req.Parent
	}
	parent, kind, err := commitOf(ctx, o, parentID)
	if err != nil {
		h.d.Fail(w, r, "commit", err)
		return
	}
	switch kind {
	case isMissing:
		notFound(w, "no-such-commit", parentID)
		return
	case isNotCommit:
		badRequest(w, "parent does not name a commit: "+parentID)
		return
	}
	parentTree, err := treeOf(ctx, o, parent)
	if err != nil {
		h.d.Fail(w, r, "commit", err)
		return
	}
	contents := map[string][]byte{}
	for path, content := range req.Files {
		contents[path] = []byte(*content)
	}
	blobs, err := writeBlobs(ctx, o, contents)
	if err != nil {
		h.d.Fail(w, r, "commit", err)
		return
	}
	tree, err := editTree(ctx, o, parentTree, blobs, gitlinks, req.DeletePaths)
	if err != nil {
		h.d.Fail(w, r, "commit", err)
		return
	}
	if tree == parentTree {
		if creating {
			// Nothing to commit, but the ref the caller asked for is created on its parent.
			refused, err := h.moveRef(ctx, repo, address(repo.ID, req.ProjectID, req.RepoName), req.Ref, "", parent, "create "+req.Ref)
			if err != nil {
				h.d.Fail(w, r, "commit", err)
				return
			}
			if refused != nil {
				app.JSON(w, http.StatusConflict, refused)
				return
			}
		}
		app.JSON(w, http.StatusOK, commitResponse{req.Ref, parent, parent, "unchanged"})
		return
	}
	committed, err := writeCommit(ctx, o, tree, []string{parent}, h.personOf(req.Author), *req.Message)
	if err == nil {
		err = s.migrate()
	}
	if err != nil {
		h.d.Fail(w, r, "commit", err)
		return
	}
	refused, err := h.moveRef(ctx, repo, address(repo.ID, req.ProjectID, req.RepoName), req.Ref, tip, committed, "commit onto "+req.Ref)
	if err != nil {
		h.d.Fail(w, r, "commit", err)
		return
	}
	if refused != nil {
		app.JSON(w, http.StatusConflict, refused)
		return
	}
	app.JSON(w, http.StatusOK, commitResponse{req.Ref, committed, parent, "committed"})
}

// describeTip names where a ref stands for a refusal: its sha, or absent.
func describeTip(sha string) string {
	if sha == "" {
		return "absent"
	}
	return sha
}

// --- branches --------------------------------------------------------------

type branchResponse struct {
	Ref     string   `json:"ref"`
	SHA     string   `json:"sha"`
	Parents []string `json:"parents"`
	Message string   `json:"message"`
}

// branch says where a branch stands: its commit, that commit's parents and
// its message. The name is the path tail, short or full.
func (h *handler) branch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !gitrepo.ValidID(r.PathValue("repoId")) {
		badRequest(w, "repoId must match "+gitrepo.IDPattern)
		return
	}
	ref := branchRef(r.PathValue("name"))
	if ref == "" {
		badRequest(w, "name must be a valid branch name or a refs/heads/… ref name")
		return
	}
	repo := h.open(w, r, "branch read")
	if repo == nil {
		return
	}
	sha, err := exactRef(ctx, repo, ref)
	if err != nil {
		h.d.Fail(w, r, "branch read", err)
		return
	}
	if sha == "" {
		notFound(w, "no-such-branch", ref)
		return
	}
	o := &odb{repo: repo}
	tip, kind, err := commitOf(ctx, o, sha)
	if err != nil {
		h.d.Fail(w, r, "branch read", err)
		return
	}
	if kind != isCommit {
		h.d.Fail(w, r, "branch read", errors.New(ref+" names no commit"))
		return
	}
	c, err := events.ReadCommit(ctx, repo, tip)
	if err != nil {
		h.d.Fail(w, r, "branch read", err)
		return
	}
	app.JSON(w, http.StatusOK, branchResponse{ref, tip, c.Parents, c.Message})
}

// deleteBranch deletes a branch ref. The default branch is refused always,
// not under the push seatbelt's switch: no caller of a primitive has a
// reason to delete it. expectedSha, when given, must be where the branch
// still points.
func (h *handler) deleteBranch(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !gitrepo.ValidID(r.PathValue("repoId")) {
		badRequest(w, "repoId must match "+gitrepo.IDPattern)
		return
	}
	q := r.URL.Query()
	expected, hasExpected := q["expectedSha"]
	if hasExpected && !shaRE.MatchString(expected[0]) {
		badRequest(w, "expectedSha must be a full 40-hex commit sha")
		return
	}
	ref := branchRef(r.PathValue("name"))
	if ref == "" {
		badRequest(w, "name must be a valid branch name or a refs/heads/… ref name")
		return
	}
	repo := h.open(w, r, "branch delete")
	if repo == nil {
		return
	}
	// symbolic-ref exits 1 for a detached HEAD, which names no branch;
	// anything else is a fault, never a reason to delete.
	head, err := repo.HeadRef(ctx)
	if err != nil && gitrepo.ExitCode(err) != 1 {
		h.d.Fail(w, r, "branch delete", err)
		return
	}
	if err == nil && head == ref {
		conflictBody(w, "protected-branch", ref+" is this repository's default branch")
		return
	}
	sha, err := exactRef(ctx, repo, ref)
	if err != nil {
		h.d.Fail(w, r, "branch delete", err)
		return
	}
	if sha == "" {
		notFound(w, "no-such-branch", ref)
		return
	}
	if hasExpected && sha != expected[0] {
		conflictBody(w, "ref-moved", ref+" is at "+sha+", not "+expected[0])
		return
	}
	if _, err := repo.Run(ctx, nil, "update-ref", "-m", "qits-githost: delete "+ref, "-d", ref, sha); err != nil {
		if current, rerr := exactRef(ctx, repo, ref); rerr == nil && current != sha {
			conflictBody(w, "ref-moved", ref+": LOCK_FAILURE")
			return
		}
		h.d.Fail(w, r, "branch delete", err)
		return
	}
	projectID, repoName := q.Get("projectId"), q.Get("repoName")
	h.d.Announcer.Announce(ctx, repo, address(repo.ID, &projectID, &repoName),
		[]refrules.Command{{Old: sha, New: gitrepo.ZeroSHA, Ref: ref}})
	w.WriteHeader(http.StatusNoContent)
}

// --- contains --------------------------------------------------------------

type containsResponse struct {
	RepoID   string `json:"repoId"`
	Commit   string `json:"commit"`
	In       string `json:"in"`
	Contains bool   `json:"contains"`
}

// contains answers whether commit is reachable from in. false is an
// answer, never a failure.
func (h *handler) contains(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !gitrepo.ValidID(r.PathValue("repoId")) {
		badRequest(w, "repoId must match "+gitrepo.IDPattern)
		return
	}
	q := r.URL.Query()
	commit, in := q.Get("commit"), q.Get("in")
	if !validRev(commit) {
		badRequest(w, "commit must match "+revPattern)
		return
	}
	if !validRev(in) {
		badRequest(w, "in must match "+revPattern)
		return
	}
	repo := h.open(w, r, "contains")
	if repo == nil {
		return
	}
	o := &odb{repo: repo}
	contained, ok, err := resolve(ctx, o, commit)
	if err != nil {
		h.d.Fail(w, r, "contains", err)
		return
	}
	if !ok {
		notFound(w, "no-such-commit", commit)
		return
	}
	container, ok, err := resolve(ctx, o, in)
	if err != nil {
		h.d.Fail(w, r, "contains", err)
		return
	}
	if !ok {
		notFound(w, "no-such-commit", in)
		return
	}
	a, kind, err := commitOf(ctx, o, contained)
	if err != nil {
		h.d.Fail(w, r, "contains", err)
		return
	}
	switch kind {
	case isMissing:
		notFound(w, "no-such-commit", commit)
		return
	case isNotCommit:
		badRequest(w, "commit does not name a commit: "+commit)
		return
	}
	b, kind, err := commitOf(ctx, o, container)
	if err != nil {
		h.d.Fail(w, r, "contains", err)
		return
	}
	switch kind {
	case isMissing:
		notFound(w, "no-such-commit", in)
		return
	case isNotCommit:
		badRequest(w, "in does not name a commit: "+in)
		return
	}
	yes, err := isAncestor(ctx, o, a, b)
	if err != nil {
		h.d.Fail(w, r, "contains", err)
		return
	}
	app.JSON(w, http.StatusOK, containsResponse{repo.ID, a, b, yes})
}
