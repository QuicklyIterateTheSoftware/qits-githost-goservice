// Package refs is the git primitives: the REST routes a platform service
// composes its release flow from. They speak refs, shas and paths and know
// nothing about what they are used for.
//
//	POST   /githost/api/repositories/{repoId}/merges           fold sources into a target branch
//	POST   /githost/api/repositories/{repoId}/tags             create an annotated tag, never twice
//	POST   /githost/api/repositories/{repoId}/commits          write files as one commit on a branch
//	GET    /githost/api/repositories/{repoId}/branches/{name}  where a branch stands
//	DELETE /githost/api/repositories/{repoId}/branches/{name}  delete a branch, never the default one;
//	                                                           keep=true keeps its commit under refs/qits/given-up/
//	GET    /githost/api/repositories/{repoId}/contains         whether one commit is in another
//
// They are for machines only (qits:system); the branch read also admits
// qits:agent. Every ref move is announced exactly like a push.
package refs

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"unicode/utf8"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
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
	revRE = regexp.MustCompile(`^` + revPattern + `$`)
	shaRE = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

type handler struct {
	d *app.Deps
	// attributes is the gitattributes file a merge reads, or "".
	attributes string
}

// Register adds the git primitives to mux.
func Register(mux app.Mux, d *app.Deps) {
	h := &handler{d: d, attributes: mergeAttributes(d)}
	apigen.RegisterRepositoryRefsResource(mux, h, d.Gate(roles), d.Failed)
}

// roles are who may call the operations.
var roles = map[apicall.Operation][]string{
	apigen.OpMergeBranches:  {access.MachineRole},
	apigen.OpCreateTag:      {access.MachineRole},
	apigen.OpCommitFiles:    {access.MachineRole},
	apigen.OpGetBranch:      {access.MachineRole, access.AgentRole},
	apigen.OpDeleteBranch:   {access.MachineRole},
	apigen.OpContainsCommit: {access.MachineRole},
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

// The shapes of the API, as docs/openapi.yml has them.
type (
	tagResponse      = apigen.CreatedTag
	commitResponse   = apigen.CommitResult
	branchResponse   = apigen.BranchTip
	containsResponse = apigen.Containment
)

// malformedMessage is the 422 for a commit message no accepted form takes.
func malformedMessage(message string) error {
	lines := append([]string{"commit message matches no accepted form: " + refrules.FirstLine(message)}, refrules.AcceptedForms()...)
	return app.Refuse(http.StatusUnprocessableEntity, "malformed-commit-message", strings.Join(lines, "\n"))
}

// readBody decodes a JSON body into v. It reports false (and has answered)
// when the body is malformed; an empty body or a JSON null leaves v nil.
func readBody[T any](ctx context.Context, read func(limit int64) (T, error)) (*T, error) {
	b := app.Read(ctx, read, maxBody)
	switch {
	case b.Unread != nil:
		return nil, app.BadRequest("the body could not be read: " + b.Unread.Error())
	case b.First == 0, b.First == 'n' && b.Err == nil: // none, or null
		return nil, nil
	case b.Err != nil:
		return nil, app.BadRequest("the body is not valid JSON: " + b.Err.Error())
	}
	return &b.Value, nil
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

// personOf is the caller's identity when it named one, the configured one
// otherwise.
func (h *handler) personOf(a *apigen.Author) person {
	if a != nil && strings.TrimSpace(a.Name) != "" && strings.TrimSpace(a.Email) != "" {
		return person{identPart(a.Name), identPart(a.Email)}
	}
	return person{identPart(h.d.Config.AuthorName), identPart(h.d.Config.AuthorEmail)}
}

// open opens the repository the path names. It answers the request and
// returns nil when there is none (404) or its directory cannot be read (500).
func (h *handler) open(id, what string) (*gitrepo.Repo, error) {
	repo, err := h.d.Repos.Open(id)
	switch {
	case err != nil:
		return nil, app.Fault(what, err)
	case repo == nil:
		return nil, app.Refuse(http.StatusNotFound, "no-such-repository", id)
	}
	return repo, nil
}

// moveRef moves ref from expectedOld ("" for none) to to as a
// compare-and-swap, and announces the move. It returns a refusal body when
// the ref was not where this request read it.
func (h *handler) moveRef(ctx context.Context, repo *gitrepo.Repo, addr events.Address, ref, expectedOld, to, reflog string) (refused, fault error) {
	if expectedOld == to {
		return nil, nil
	}
	old := expectedOld
	if old == "" {
		old = gitrepo.ZeroSHA
	}
	if err := repo.UpdateRef(ctx, "-m", "qits-githost: "+reflog, ref, to, old); err != nil {
		current, rerr := exactRef(ctx, repo, ref)
		if rerr == nil && current != expectedOld {
			return app.Refuse(http.StatusConflict, "ref-moved", ref+": LOCK_FAILURE"), nil
		}
		return nil, err
	}
	h.d.Announcer.Announce(ctx, repo, addr, []refrules.Command{{Old: old, New: to, Ref: ref}})
	return nil, nil
}

func address(repoID, projectID, repoName string) events.Address {
	a := events.Address{RepoID: repoID}
	a.ProjectID, a.RepoName = strings.TrimSpace(projectID), strings.TrimSpace(repoName)
	return a
}

// --- tags ------------------------------------------------------------------

// tag creates an annotated tag, and refuses a name that is taken with a
// 409 tag-exists: the platform's version-uniqueness guarantee. The ref is
// created only if it does not exist, so two callers racing for one name
// get one tag and one refusal.
func (h *handler) tag(ctx context.Context, call apigen.CreateTagCall) (none apigen.CreateTagAnswer, _ error) {
	if !gitrepo.ValidID(call.RepoID()) {
		return none, app.BadRequest("repoId must match " + gitrepo.IDPattern)
	}
	req, err := readBody(ctx, call.Body)
	if err != nil {
		return none, err
	}
	if req == nil {
		return none, app.BadRequest("a tag needs a body")
	}
	ref := tagRef(req.Name)
	if ref == "" {
		return none, app.BadRequest("name must be a valid tag name or a refs/tags/… ref name")
	}
	if !validRev(req.Sha) {
		return none, app.BadRequest("sha must match " + revPattern)
	}
	repo, err := h.open(call.RepoID(), "tag")
	if err != nil {
		return none, err
	}
	existing, err := exactRef(ctx, repo, ref)
	if err != nil {
		return none, app.Fault("tag", err)
	}
	if existing != "" {
		return apigen.CreateTag409(apigen.TagRefused{Error: "tag-exists", Tag: ref, Sha: existing}), nil
	}
	o := &odb{repo: repo}
	id, found, err := resolve(ctx, o, req.Sha)
	if err != nil {
		return none, app.Fault("tag", err)
	}
	if !found {
		return none, app.Refuse(http.StatusNotFound, "no-such-object", req.Sha)
	}
	commit, kind, err := commitOf(ctx, o, id)
	if err != nil {
		return none, app.Fault("tag", err)
	}
	if kind != isCommit {
		return none, app.BadRequest("sha does not name a commit: " + req.Sha)
	}
	name := strings.TrimPrefix(ref, "refs/tags/")
	message := name
	if strings.TrimSpace(req.Message) != "" {
		message = req.Message
	}
	tagID, err := writeTag(ctx, o, commit, name, h.personOf(req.Author), message)
	if err != nil {
		return none, app.Fault("tag", err)
	}
	refused, err := h.moveRef(ctx, repo, address(repo.ID, req.ProjectID, req.RepoName), ref, "", tagID, "tag "+name)
	if err != nil {
		return none, app.Fault("tag", err)
	}
	if refused != nil {
		// Lost the race: the other caller's tag is the one that exists.
		if raced, err := exactRef(ctx, repo, ref); err == nil && raced != "" {
			return apigen.CreateTag409(apigen.TagRefused{Error: "tag-exists", Tag: ref, Sha: raced}), nil
		}
		return none, refused
	}
	return apigen.CreateTag201(tagResponse{Tag: ref, Sha: tagID, Object: commit}), nil
}

// --- commits ---------------------------------------------------------------

// commit writes one commit's worth of files onto a branch: the content is
// the caller's, and this host reads none of it. An edit that gives the
// parent's own tree writes nothing ("unchanged"). The message is held to
// the push's rule with one parent. The ref moves as a compare-and-swap
// from expectedOld, which every commit sends (qits-3588): the tip the
// caller read, or 40 zeros creating the ref on parent.
func (h *handler) commit(ctx context.Context, call apigen.CommitFilesCall) (none apigen.CommitFilesAnswer, _ error) {
	if !gitrepo.ValidID(call.RepoID()) {
		return none, app.BadRequest("repoId must match " + gitrepo.IDPattern)
	}
	req, err := readBody(ctx, call.Body)
	if err != nil {
		return none, err
	}
	if req == nil {
		return none, app.BadRequest("a commit needs a body")
	}
	if !isBranchRef(req.Ref) {
		return none, app.BadRequest("ref must be a valid refs/heads/… ref name")
	}
	if len(req.Files) == 0 && len(req.DeletePaths) == 0 && len(req.Gitlinks) == 0 {
		return none, app.BadRequest("a commit must write or delete at least one path")
	}
	if len(req.Files)+len(req.DeletePaths)+len(req.Gitlinks) > maxFiles {
		return none, app.BadRequest("at most " + strconv.Itoa(maxFiles) + " paths in one commit")
	}
	for _, path := range sortedKeys(req.Files) {
		if !validPath(path) {
			return none, app.BadRequest("not a repository-relative file path: " + path)
		}
		content := req.Files[path]
		if content == nil {
			return none, app.BadRequest("no content for " + path + " (a deletion goes in deletePaths)")
		}
		if len(*content) > maxFileBytes {
			return none, app.BadRequest(path + " is larger than " + strconv.Itoa(maxFileBytes) + " bytes")
		}
	}
	for _, path := range req.DeletePaths {
		if !validPath(path) {
			return none, app.BadRequest("not a repository-relative file path: " + path)
		}
	}
	gitlinks := map[string]string{}
	for _, path := range sortedKeys(req.Gitlinks) {
		if !validPath(path) {
			return none, app.BadRequest("not a repository-relative file path: " + path)
		}
		if _, both := req.Files[path]; both {
			return none, app.BadRequest(path + " is both a file and a gitlink")
		}
		sha := req.Gitlinks[path]
		if sha == nil || !shaRE.MatchString(*sha) {
			return none, app.BadRequest("a gitlink pins a full 40-hex commit sha; " + path + " does not")
		}
		gitlinks[path] = *sha
	}
	if strings.TrimSpace(req.Message) == "" {
		return none, app.BadRequest("a commit needs a message")
	}
	if req.Parent != nil && !shaRE.MatchString(*req.Parent) {
		return none, app.BadRequest("parent must be a full 40-hex commit sha")
	}
	// expectedOld is required (qits-3588): a commit without it could land on
	// a tip the caller never read and overwrite another writer.
	if req.ExpectedOld == "" {
		return none, app.BadRequest("a commit needs expectedOld: the ref's current full 40-hex sha, or 40 zeros for a new ref")
	}
	if !shaRE.MatchString(req.ExpectedOld) {
		return none, app.BadRequest("expectedOld must be a full 40-hex commit sha, or 40 zeros for a new ref")
	}
	// A new ref has no tip to build on, so it names the commit it starts from.
	creating := req.ExpectedOld == gitrepo.ZeroSHA
	if creating && req.Parent == nil {
		return none, app.BadRequest("a new ref (expectedOld of 40 zeros) needs a parent")
	}
	// The commit this writes always has exactly one parent, so MERGE never applies.
	if !refrules.Complies(req.Message, 1) {
		return none, malformedMessage(req.Message)
	}

	repo, err := h.open(call.RepoID(), "commit")
	if err != nil {
		return none, err
	}
	tip, err := exactRef(ctx, repo, req.Ref)
	if err != nil {
		return none, app.Fault("commit", err)
	}
	// expectedOld is a compare-and-swap on the ref (qits-3550): the ref must
	// stand where the caller read it, or be absent when it says 40 zeros.
	expected := "" // absent
	if !creating {
		expected = req.ExpectedOld
	}
	if tip != expected {
		return none, app.Refuse(http.StatusConflict, "ref-moved", req.Ref+" is at "+describeTip(tip)+", not "+describeTip(expected))
	}
	o, s, err := newScratch(repo)
	if err != nil {
		return none, app.Fault("commit", err)
	}
	defer s.discard()
	parentID := tip
	if req.Parent != nil {
		parentID = *req.Parent
	}
	parent, kind, err := commitOf(ctx, o, parentID)
	if err != nil {
		return none, app.Fault("commit", err)
	}
	switch kind {
	case isMissing:
		return none, app.Refuse(http.StatusNotFound, "no-such-commit", parentID)
	case isNotCommit:
		return none, app.BadRequest("parent does not name a commit: " + parentID)
	}
	parentTree, err := treeOf(ctx, o, parent)
	if err != nil {
		return none, app.Fault("commit", err)
	}
	contents := map[string][]byte{}
	for path, content := range req.Files {
		contents[path] = []byte(*content)
	}
	blobs, err := writeBlobs(ctx, o, contents)
	if err != nil {
		return none, app.Fault("commit", err)
	}
	tree, err := editTree(ctx, o, parentTree, blobs, gitlinks, req.DeletePaths)
	if err != nil {
		return none, app.Fault("commit", err)
	}
	if tree == parentTree {
		if creating {
			// Nothing to commit, but the ref the caller asked for is created on its parent.
			refused, err := h.moveRef(ctx, repo, address(repo.ID, req.ProjectID, req.RepoName), req.Ref, "", parent, "create "+req.Ref)
			if err != nil {
				return none, app.Fault("commit", err)
			}
			if refused != nil {
				return none, refused
			}
		}
		return apigen.CommitFiles200(commitResponse{Ref: req.Ref, Sha: parent, Parent: parent, Outcome: apigen.CommitResultOutcomeUnchanged}), nil
	}
	committed, err := writeCommit(ctx, o, tree, []string{parent}, h.personOf(req.Author), req.Message)
	if err == nil {
		err = s.migrate()
	}
	if err != nil {
		return none, app.Fault("commit", err)
	}
	refused, err := h.moveRef(ctx, repo, address(repo.ID, req.ProjectID, req.RepoName), req.Ref, tip, committed, "commit onto "+req.Ref)
	if err != nil {
		return none, app.Fault("commit", err)
	}
	if refused != nil {
		return none, refused
	}
	return apigen.CommitFiles200(commitResponse{Ref: req.Ref, Sha: committed, Parent: parent, Outcome: apigen.CommitResultOutcomeCommitted}), nil
}

// describeTip names where a ref stands for a refusal: its sha, or absent.
func describeTip(sha string) string {
	if sha == "" {
		return "absent"
	}
	return sha
}

// --- branches --------------------------------------------------------------

// branch says where a branch stands: its commit, that commit's parents and
// its message. The name is the path tail, short or full.
func (h *handler) branch(ctx context.Context, call apigen.GetBranchCall) (none apigen.GetBranchAnswer, _ error) {
	if !gitrepo.ValidID(call.RepoID()) {
		return none, app.BadRequest("repoId must match " + gitrepo.IDPattern)
	}
	ref := branchRef(call.Name())
	if ref == "" {
		return none, app.BadRequest("name must be a valid branch name or a refs/heads/… ref name")
	}
	repo, err := h.open(call.RepoID(), "branch read")
	if err != nil {
		return none, err
	}
	sha, err := exactRef(ctx, repo, ref)
	if err != nil {
		return none, app.Fault("branch read", err)
	}
	if sha == "" {
		return none, app.Refuse(http.StatusNotFound, "no-such-branch", ref)
	}
	o := &odb{repo: repo}
	tip, kind, err := commitOf(ctx, o, sha)
	if err != nil {
		return none, app.Fault("branch read", err)
	}
	if kind != isCommit {
		return none, app.Fault("branch read", errors.New(ref+" names no commit"))
	}
	c, err := events.ReadCommit(ctx, repo, tip)
	if err != nil {
		return none, app.Fault("branch read", err)
	}
	return apigen.GetBranch200(branchResponse{Ref: ref, Sha: tip, Parents: c.Parents, Message: c.Message}), nil
}

// deleteBranch deletes a branch ref. The default branch is refused always,
// not under the push seatbelt's switch: no caller of a primitive has a
// reason to delete it. expectedSha, when given, must be where the branch
// still points. keep=true needs it, and keeps the commit under keptRef in the
// same step; asked again once that has happened, the answer is the same.
func (h *handler) deleteBranch(ctx context.Context, call apigen.DeleteBranchCall) (none apigen.DeleteBranchAnswer, _ error) {
	if !gitrepo.ValidID(call.RepoID()) {
		return none, app.BadRequest("repoId must match " + gitrepo.IDPattern)
	}
	expected, hasExpected := call.ExpectedSha(), call.HasExpectedSha()
	if hasExpected && !shaRE.MatchString(expected) {
		return none, app.BadRequest("expectedSha must be a full 40-hex commit sha")
	}
	given, err := call.Keep()
	if err != nil {
		return none, app.BadRequest("keep must be true or false")
	}
	keep := given != nil && *given
	if keep && !hasExpected {
		return none, app.BadRequest("keep=true needs expectedSha, the commit to keep")
	}
	ref := branchRef(call.Name())
	if ref == "" {
		return none, app.BadRequest("name must be a valid branch name or a refs/heads/… ref name")
	}
	repo, err := h.open(call.RepoID(), "branch delete")
	if err != nil {
		return none, err
	}
	// symbolic-ref exits 1 for a detached HEAD, which names no branch;
	// anything else is a fault, never a reason to delete.
	head, err := repo.HeadRef(ctx)
	if err != nil && gitrepo.ExitCode(err) != 1 {
		return none, app.Fault("branch delete", err)
	}
	if err == nil && head == ref {
		return none, app.Refuse(http.StatusConflict, "protected-branch", ref+" is this repository's default branch")
	}
	sha, err := exactRef(ctx, repo, ref)
	if err != nil {
		return none, app.Fault("branch delete", err)
	}
	held := "" // what the kept ref holds
	if keep {
		if held, err = exactRef(ctx, repo, keptRef(ref, expected)); err != nil {
			return none, app.Fault("branch delete", err)
		}
	}
	if sha == "" && keep && held == expected {
		return apigen.DeleteBranch204(), nil // done and announced before; the answer was lost
	}
	if sha == "" {
		return none, app.Refuse(http.StatusNotFound, "no-such-branch", ref)
	}
	if hasExpected && sha != expected {
		return none, app.Refuse(http.StatusConflict, "ref-moved", ref+" is at "+sha+", not "+expected)
	}
	if keep {
		err = h.keepAndDelete(ctx, repo, ref, sha, held)
	} else {
		err = repo.UpdateRef(ctx, "-m", "qits-githost: delete "+ref, "-d", ref, sha)
	}
	if err != nil {
		if refused := (*app.Refusal)(nil); errors.As(err, &refused) {
			return none, err
		}
		if current, rerr := exactRef(ctx, repo, ref); rerr == nil && current != sha {
			if current == "" && keep {
				if held, rerr = exactRef(ctx, repo, keptRef(ref, sha)); rerr == nil && held == sha {
					return apigen.DeleteBranch204(), nil // the same call beside this one did it
				}
			}
			return none, app.Refuse(http.StatusConflict, "ref-moved", ref+": LOCK_FAILURE")
		}
		return none, app.Fault("branch delete", err)
	}
	h.d.Announcer.Announce(ctx, repo, address(repo.ID, call.ProjectID(), call.RepoName()),
		[]refrules.Command{{Old: sha, New: gitrepo.ZeroSHA, Ref: ref}})
	return apigen.DeleteBranch204(), nil
}

// givenUpPrefix is where the commits of branches deleted with keep=true stay.
const givenUpPrefix = refrules.ReservedPrefix + "given-up/"

// keptRef is the ref that keeps commit sha of the deleted branch ref:
// refs/qits/given-up/<branch>/<sha>. The commit is part of the name, so a
// branch given up, taken back and given up again keeps every commit.
func keptRef(ref, sha string) string {
	return givenUpPrefix + strings.TrimPrefix(ref, "refs/heads/") + "/" + sha
}

// keepAndDelete deletes branch ref at sha and keeps sha under keptRef, which
// holds held ("" for nothing), in one step.
func (h *handler) keepAndDelete(ctx context.Context, repo *gitrepo.Repo, ref, sha, held string) error {
	kept := keptRef(ref, sha)
	if len(filepath.Join(repo.Dir, kept))+len(".lock") >= syscall.PathMax {
		return app.BadRequest("the branch's name is too long to keep its commit under " + givenUpPrefix)
	}
	taken := func(by string) error {
		return app.Refuse(http.StatusConflict, "kept-ref-taken", kept+" cannot be made: "+by+" is there. Nothing was deleted")
	}
	if held != "" && held != sha {
		return taken("the ref with the commit " + held)
	}
	err := repo.MoveBranchTo(ctx, ref, kept, sha, held != "", "qits-githost: give up "+ref)
	if err == nil {
		return nil
	}
	// A ref is a file and its name's parts are directories. Two kept refs meet
	// there when one branch's name is another's with a commit id behind it.
	for dir := filepath.Dir(kept); len(dir) > len(givenUpPrefix); dir = filepath.Dir(dir) {
		if !shaRE.MatchString(filepath.Base(dir)) {
			continue // no kept ref ends so
		}
		if other, rerr := exactRef(ctx, repo, dir); rerr == nil && other != "" {
			return taken(dir)
		}
	}
	below, rerr := repo.ForEachRef(ctx, "--count=1", "--format=%(refname)", "--", kept+"/")
	if name := strings.TrimSpace(string(below)); rerr == nil && name != "" {
		return taken(name)
	}
	return err
}

// --- contains --------------------------------------------------------------

// contains answers whether commit is reachable from in. false is an
// answer, never a failure.
func (h *handler) contains(ctx context.Context, call apigen.ContainsCommitCall) (none apigen.ContainsCommitAnswer, _ error) {
	if !gitrepo.ValidID(call.RepoID()) {
		return none, app.BadRequest("repoId must match " + gitrepo.IDPattern)
	}
	commit, in := call.Commit(), call.In()
	if !validRev(commit) {
		return none, app.BadRequest("commit must match " + revPattern)
	}
	if !validRev(in) {
		return none, app.BadRequest("in must match " + revPattern)
	}
	repo, err := h.open(call.RepoID(), "contains")
	if err != nil {
		return none, err
	}
	o := &odb{repo: repo}
	contained, ok, err := resolve(ctx, o, commit)
	if err != nil {
		return none, app.Fault("contains", err)
	}
	if !ok {
		return none, app.Refuse(http.StatusNotFound, "no-such-commit", commit)
	}
	container, ok, err := resolve(ctx, o, in)
	if err != nil {
		return none, app.Fault("contains", err)
	}
	if !ok {
		return none, app.Refuse(http.StatusNotFound, "no-such-commit", in)
	}
	a, kind, err := commitOf(ctx, o, contained)
	if err != nil {
		return none, app.Fault("contains", err)
	}
	switch kind {
	case isMissing:
		return none, app.Refuse(http.StatusNotFound, "no-such-commit", commit)
	case isNotCommit:
		return none, app.BadRequest("commit does not name a commit: " + commit)
	}
	b, kind, err := commitOf(ctx, o, container)
	if err != nil {
		return none, app.Fault("contains", err)
	}
	switch kind {
	case isMissing:
		return none, app.Refuse(http.StatusNotFound, "no-such-commit", in)
	case isNotCommit:
		return none, app.BadRequest("in does not name a commit: " + in)
	}
	yes, err := isAncestor(ctx, o, a, b)
	if err != nil {
		return none, app.Fault("contains", err)
	}
	return apigen.ContainsCommit200(containsResponse{RepoID: repo.ID, Commit: a, In: b, Contains: yes}), nil
}
