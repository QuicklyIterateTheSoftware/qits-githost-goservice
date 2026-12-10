package refs

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

// resolution directs the gitlink conflict at path to the pin gitlink. It is
// honoured only for a path git itself refused to decide, and only as a
// submodule entry; anything else is a 400.
type resolution struct {
	Path    string `json:"path"`
	Gitlink string `json:"gitlink"`
}

type mergeRequest struct {
	Target      string        `json:"target"`
	Sources     []string      `json:"sources"`
	Message     *string       `json:"message"`
	Author      *author       `json:"author"`
	Resolutions []*resolution `json:"resolutions"`
	ProjectID   *string       `json:"projectId"`
	RepoName    *string       `json:"repoName"`
	VersionPins bool          `json:"versionPins"`
	Rebuild     bool          `json:"rebuild"`
	GitlinkPins bool          `json:"gitlinkPins"`
	// ExpectedTargetSha is where the caller read the target (qits-3551): its
	// sha, or 40 zeros for a target that must not exist yet. The fold lands
	// only while the target is there; elsewhere it is a 409 ref-moved.
	// Required (qits-3589): a merge without it is a 400.
	ExpectedTargetSha *string `json:"expectedTargetSha"`
}

type mergeResponse struct {
	Target           string            `json:"target"`
	SHA              string            `json:"sha"`
	Outcome          string            `json:"outcome"`
	Parents          []string          `json:"parents"`
	Skipped          []string          `json:"skipped"`
	Resolved         []string          `json:"resolved"`
	ResolvedVersions []resolvedVersion `json:"resolvedVersions"`
	ResolvedGitlinks []resolvedGitlink `json:"resolvedGitlinks"`
}

// conflictedPath is a conflict, reported rather than resolved. head is the
// source as the caller spelled it: the head folded in when it broke. kind
// is gitlink when the entry is a submodule on any of the three sides.
// base, ours and theirs are the entry's id on each side, null where the
// path is absent. declined says why the gitlink-pin rule did not decide it.
type conflictedPath struct {
	Path     string  `json:"path"`
	Head     string  `json:"head"`
	HeadSHA  string  `json:"headSha"`
	Reason   string  `json:"reason"`
	Kind     string  `json:"kind"`
	Base     *string `json:"base"`
	Ours     *string `json:"ours"`
	Theirs   *string `json:"theirs"`
	Declined *string `json:"declined"`
}

type mergeConflict struct {
	Error     string           `json:"error"`
	Target    string           `json:"target"`
	Conflicts []conflictedPath `json:"conflicts"`
}

// head is one head of the fold: its commit and how it was named.
type head struct {
	spelling string
	sha      string
}

// answer is what a fold came to: a status and a body.
type answer struct {
	status int
	body   any
}

func reply(status int, body any) *answer { return &answer{status, body} }

func refusal(detail string) *answer {
	return reply(http.StatusBadRequest, errorBody{"bad-request", detail})
}

// merge folds sources into target as git's octopus does: the target's own
// tip is the first head (unless rebuild), a head another head contains is
// dropped, and the rest are merged pairwise into one commit whose parents
// are all the heads. On a conflict no ref moves and the answer is a 409; so
// too when the target is not at expectedTargetSha (ref-moved), which every
// merge sends (qits-3589).
func (h *handler) merge(w http.ResponseWriter, r *http.Request) {
	if !gitrepo.ValidID(r.PathValue("repoId")) {
		badRequest(w, "repoId must match "+gitrepo.IDPattern)
		return
	}
	req, ok := readBody[mergeRequest](w, r)
	if !ok {
		return
	}
	if req == nil {
		badRequest(w, "a merge needs a body")
		return
	}
	if !isBranchRef(req.Target) {
		badRequest(w, "target must be a valid refs/heads/… ref name")
		return
	}
	if len(req.Sources) == 0 {
		badRequest(w, "sources must name at least one ref, tag or sha")
		return
	}
	if len(req.Sources) > maxSources {
		badRequest(w, "at most "+strconv.Itoa(maxSources)+" sources")
		return
	}
	for _, source := range req.Sources {
		if !validRev(source) {
			badRequest(w, "source must match "+revPattern+": "+source)
			return
		}
	}
	// expectedTargetSha is required (qits-3589): a fold without it could land
	// on a target the caller never read and overwrite another writer's fold.
	if req.ExpectedTargetSha == nil || *req.ExpectedTargetSha == "" {
		badRequest(w, "a merge needs expectedTargetSha: the target's current full 40-hex sha, or 40 zeros for a target that must not exist yet")
		return
	}
	if !shaRE.MatchString(*req.ExpectedTargetSha) {
		badRequest(w, "expectedTargetSha must be a full 40-hex commit sha, or 40 zeros for no target")
		return
	}
	if len(req.Resolutions) > maxFiles {
		badRequest(w, "at most "+strconv.Itoa(maxFiles)+" resolutions in one merge")
		return
	}
	directed := map[string]string{}
	for _, res := range req.Resolutions {
		if res == nil || !validPath(res.Path) {
			path := "null"
			if res != nil {
				path = res.Path
			}
			badRequest(w, "not a repository-relative file path: "+path)
			return
		}
		if !shaRE.MatchString(res.Gitlink) {
			badRequest(w, "a resolution pins a full 40-hex commit sha; "+res.Path+" does not")
			return
		}
		if _, twice := directed[res.Path]; twice {
			badRequest(w, "two resolutions for "+res.Path)
			return
		}
		directed[res.Path] = res.Gitlink
	}
	repo := h.open(r)
	if repo == nil {
		notFound(w, "no-such-repository", r.PathValue("repoId"))
		return
	}
	a, err := h.fold(r.Context(), repo, req, directed)
	if err != nil {
		h.d.Fail(w, "merge into "+req.Target+" of repository "+repo.ID, err)
		return
	}
	app.JSON(w, a.status, a.body)
}

// orAbsent names where a ref stands for a refusal: its sha, or absent.
func orAbsent(sha string) string {
	if sha == "" {
		return "absent"
	}
	return sha
}

// fold is the merge itself, on an open repository.
func (h *handler) fold(ctx context.Context, repo *gitrepo.Repo, req *mergeRequest, directed map[string]string) (*answer, error) {
	target := req.Target
	addr := address(repo.ID, req.ProjectID, req.RepoName)
	real := &odb{repo: repo}
	targetOld, err := exactRef(ctx, repo, target)
	if err != nil {
		return nil, err
	}
	// The fold is checked against the head the caller read; every ref move
	// below is a compare-and-swap from targetOld, so it holds to the end.
	expected := *req.ExpectedTargetSha
	if expected == gitrepo.ZeroSHA {
		expected = ""
	}
	if targetOld != expected {
		return reply(http.StatusConflict, errorBody{"ref-moved", target + " is at " + orAbsent(targetOld) + ", not " + orAbsent(expected)}), nil
	}

	// The target first, as git octopus orders its parents; not in a rebuild,
	// where the target's tip is what is being replaced.
	var heads []head
	seen := map[string]bool{}
	if targetOld != "" && !req.Rebuild {
		tip, kind, err := commitOf(ctx, real, targetOld)
		if err != nil {
			return nil, err
		}
		if kind != isCommit {
			return nil, fmt.Errorf("%s names no commit", target)
		}
		heads = append(heads, head{target, tip})
		seen[tip] = true
	}
	for _, source := range req.Sources {
		id, ok, err := resolve(ctx, real, source)
		if err != nil {
			return nil, err
		}
		if !ok {
			return reply(http.StatusNotFound, errorBody{"no-such-source", source}), nil
		}
		commit, kind, err := commitOf(ctx, real, id)
		if err != nil {
			return nil, err
		}
		if kind != isCommit {
			return refusal("source does not name a commit: " + source), nil
		}
		// A commit another source already named is one head, spelled twice.
		if !seen[commit] {
			seen[commit] = true
			heads = append(heads, head{source, commit})
		}
	}

	var effective []head
	skipped := []string{}
	for _, hd := range heads {
		contained, err := containedInAnother(ctx, real, hd, heads)
		if err != nil {
			return nil, err
		}
		if contained {
			if hd.spelling != target {
				skipped = append(skipped, hd.spelling)
			}
			continue
		}
		effective = append(effective, hd)
	}

	if len(effective) == 1 {
		// Nothing was merged, so nothing was decided: a directive here named
		// a path no conflict touched.
		if a := unusedResolutions(directed, nil); a != nil {
			return a, nil
		}
		only := effective[0]
		parents, err := parentsOf(ctx, real, only.sha)
		if err != nil {
			return nil, err
		}
		if only.sha == targetOld {
			return reply(http.StatusOK, mergeResponse{target, only.sha, "unchanged", parents, skipped, []string{}, []resolvedVersion{}, []resolvedGitlink{}}), nil
		}
		refused, err := h.moveRef(ctx, repo, addr, target, targetOld, only.sha, "fast-forward: "+only.spelling)
		if err != nil || refused != nil {
			return conflictOr(refused), err
		}
		return reply(http.StatusOK, mergeResponse{target, only.sha, "fast-forward", parents, skipped, []string{}, []resolvedVersion{}, []resolvedGitlink{}}), nil
	}

	wanted := make([]string, len(effective))
	for i, hd := range effective {
		wanted[i] = hd.sha
	}
	if req.Rebuild && targetOld != "" {
		// The same heads in the same order are the fold the target holds.
		current, err := parentsOf(ctx, real, targetOld)
		if err != nil {
			return nil, err
		}
		if slices.Equal(current, wanted) {
			return reply(http.StatusOK, mergeResponse{target, targetOld, "unchanged", current, skipped, []string{}, []resolvedVersion{}, []resolvedGitlink{}}), nil
		}
	}

	o, s, err := newScratch(repo)
	if err != nil {
		return nil, err
	}
	defer s.discard()
	var rule *gitlinkRule
	if req.GitlinkPins {
		projectID := ""
		if req.ProjectID != nil {
			projectID = *req.ProjectID
		}
		rule = newGitlinkRule(h.d, real, projectID)
	}
	p := h.personOf(req.Author)
	accumulator := effective[0].sha
	var resultTree string
	decided := map[string]bool{}
	pinned := map[string]bool{}
	resolvedVersions := []resolvedVersion{}
	resolvedGitlinks := []resolvedGitlink{}
	for i := 1; i < len(effective); i++ {
		next := effective[i]
		res, err := mergeTree(ctx, o, h.attributes, accumulator, next.sha)
		if err != nil {
			return nil, err
		}
		folded := res.tree
		if !res.clean {
			if len(directed) == 0 && !req.VersionPins && rule == nil {
				return h.conflict(ctx, o, target, res, accumulator, next.sha, next, nil, nil)
			}
			// A directed step: a resolution, a rule, or several. The conflict
			// is taken out of the question instead of patched: both sides are
			// rewritten to hold what was decided, and the same merge runs
			// again, where those paths are the same on both sides.
			sides, err := sidesOf(ctx, o, res, accumulator, next.sha, res.unmerged)
			if err != nil {
				return nil, err
			}
			applies := map[string]string{}
			for _, path := range res.unmerged {
				pin, ok := directed[path]
				if !ok {
					continue
				}
				if sides[path].kind != "gitlink" {
					// A directive decides a submodule pin git could not
					// decide, and nothing else.
					return refusal(path + " is not an unmerged gitlink conflict; a resolution decides only those"), nil
				}
				applies[path] = pin
			}
			declined := map[string]string{}
			var stepGitlinks []resolvedGitlink
			if rule != nil {
				for _, path := range res.unmerged {
					side := sides[path]
					if _, ok := applies[path]; ok || side.kind != "gitlink" {
						continue
					}
					verdict, why := rule.decide(ctx, path, side.ours, side.theirs, next.sha, next.spelling)
					if verdict != nil {
						applies[path] = verdict.To
						stepGitlinks = append(stepGitlinks, *verdict)
					} else {
						declined[path] = why
					}
				}
			}
			rewritten := map[string][]byte{}
			var stepVersions []resolvedVersion
			if req.VersionPins {
				for _, path := range res.unmerged {
					side := sides[path]
					if _, ok := applies[path]; ok || side.kind != "file" || side.ours == nil || side.theirs == nil {
						continue
					}
					content, versions, ok, err := decideVersions(ctx, o, path, side.base, side.ours, side.theirs)
					if err != nil {
						return nil, err
					}
					if ok {
						rewritten[path] = content
						stepVersions = append(stepVersions, versions...)
					}
				}
			}
			var residue []string
			for _, path := range res.unmerged {
				_, a := applies[path]
				_, b := rewritten[path]
				if !a && !b {
					residue = append(residue, path)
				}
			}
			if len(residue) > 0 {
				// Partly directed is not directed: answer what is left.
				return h.conflict(ctx, o, target, res, accumulator, next.sha, next, residue, declined)
			}
			blobs, err := writeBlobs(ctx, o, rewritten)
			if err != nil {
				return nil, err
			}
			ours, err := directedHead(ctx, o, p, accumulator, applies, blobs, target)
			if err != nil {
				return nil, err
			}
			theirs, err := directedHead(ctx, o, p, next.sha, applies, blobs, next.spelling)
			if err != nil {
				return nil, err
			}
			retry, err := mergeTree(ctx, o, h.attributes, ours, theirs)
			if err != nil {
				return nil, err
			}
			if !retry.clean {
				// One attempt, never a loop.
				return h.conflict(ctx, o, target, retry, ours, theirs, next, nil, declined)
			}
			for path := range applies {
				decided[path] = true
			}
			for path := range rewritten {
				pinned[path] = true
			}
			resolvedVersions = append(resolvedVersions, stepVersions...)
			resolvedGitlinks = append(resolvedGitlinks, stepGitlinks...)
			folded = retry.tree
		}
		if i == len(effective)-1 {
			resultTree = folded
			break
		}
		// An accumulator the next step computes its merge base against. Nothing
		// names it, and it is discarded with the scratch if a later step fails.
		accumulator, err = writeCommit(ctx, o, folded, []string{accumulator, next.sha}, p, "octopus fold onto "+target)
		if err != nil {
			return nil, err
		}
	}

	if a := unusedResolutions(directed, decided); a != nil {
		return a, nil
	}
	// The real heads, always: the rewritten sides are throwaways.
	message := withTrailers(mergeMessage(req, effective), resolvedVersions, resolvedGitlinks)
	merged, err := writeCommit(ctx, o, resultTree, wanted, p, message)
	if err != nil {
		return nil, err
	}
	if err := s.migrate(); err != nil {
		return nil, err
	}
	reflog := "octopus merge"
	if req.Rebuild {
		reflog = "octopus merge (rebuilt from the sources)"
	}
	refused, err := h.moveRef(ctx, repo, addr, target, targetOld, merged, reflog)
	if err != nil || refused != nil {
		return conflictOr(refused), err
	}
	resolved := []string{}
	for path := range decided {
		resolved = append(resolved, path)
	}
	for path := range pinned {
		if !decided[path] {
			resolved = append(resolved, path)
		}
	}
	slices.Sort(resolved)
	return reply(http.StatusOK, mergeResponse{target, merged, "merged", wanted, skipped, resolved, resolvedVersions, resolvedGitlinks}), nil
}

func conflictOr(refused *errorBody) *answer {
	if refused == nil {
		return nil
	}
	return reply(http.StatusConflict, refused)
}

// containedInAnother reports whether another head already contains hd,
// which makes it nothing to merge.
func containedInAnother(ctx context.Context, o *odb, hd head, heads []head) (bool, error) {
	for _, other := range heads {
		if other.sha == hd.sha {
			continue
		}
		yes, err := isAncestor(ctx, o, hd.sha, other.sha)
		if err != nil || yes {
			return yes, err
		}
	}
	return false, nil
}

// unusedResolutions refuses a directive that decided nothing: a resolution
// that silently does nothing is how a caller ships a typo.
func unusedResolutions(directed map[string]string, decided map[string]bool) *answer {
	for _, path := range sortedKeys(directed) {
		if !decided[path] {
			return refusal(path + " did not conflict; a resolution decides only a path this merge could not")
		}
	}
	return nil
}

// sides is what the three sides of a merge hold at one path.
type sides struct {
	kind               string
	base, ours, theirs *entry
}

// sidesOf describes each path on the three sides. The base is the merge's
// own (a virtual one across several merge bases); ours and theirs are
// read from the two commits.
func sidesOf(ctx context.Context, o *odb, res mergeResult, ours, theirs string, paths []string) (map[string]sides, error) {
	out := map[string]sides{}
	for _, path := range paths {
		s := sides{kind: "file", base: res.base[path]}
		var err error
		if s.ours, err = lookup(ctx, o, ours, path); err != nil {
			return nil, err
		}
		if s.theirs, err = lookup(ctx, o, theirs, path); err != nil {
			return nil, err
		}
		if s.base.isGitlink() || s.ours.isGitlink() || s.theirs.isGitlink() {
			s.kind = "gitlink"
		}
		out[path] = s
	}
	return out, nil
}

func entryID(e *entry) *string {
	if e == nil {
		return nil
	}
	return &e.sha
}

// conflict is the 409: every unmerged path (or only those in only),
// attributed to the head folded in and described on all three sides.
// ours and theirs are the commits the sides are read from (rewritten heads
// on a retry); the report still names the real head.
func (h *handler) conflict(ctx context.Context, o *odb, target string, res mergeResult, ours, theirs string, next head, only []string, declined map[string]string) (*answer, error) {
	paths := res.unmerged
	if only != nil {
		paths = only
	}
	described, err := sidesOf(ctx, o, res, ours, theirs, paths)
	if err != nil {
		return nil, err
	}
	conflicts := []conflictedPath{}
	for _, path := range paths {
		s := described[path]
		c := conflictedPath{
			Path: path, Head: next.spelling, HeadSHA: next.sha, Reason: "content", Kind: s.kind,
			Base: entryID(s.base), Ours: entryID(s.ours), Theirs: entryID(s.theirs),
		}
		if why, ok := declined[path]; ok {
			c.Declined = &why
		}
		conflicts = append(conflicts, c)
	}
	return reply(http.StatusConflict, mergeConflict{"merge-conflict", target, conflicts}), nil
}

// directedHead is one side of a directed step rewritten to hold what was
// decided: the head's tree with the pins and blobs set, committed over the
// head's own parents, so the retry merges against the same base. A side
// that already holds all of it is returned as it is.
func directedHead(ctx context.Context, o *odb, p person, commit string, pins, blobs map[string]string, spelling string) (string, error) {
	tree, err := treeOf(ctx, o, commit)
	if err != nil {
		return "", err
	}
	edited, err := editTree(ctx, o, tree, blobs, pins, nil)
	if err != nil {
		return "", err
	}
	if edited == tree {
		return commit, nil
	}
	parents, err := parentsOf(ctx, o, commit)
	if err != nil {
		return "", err
	}
	return writeCommit(ctx, o, edited, parents, p, "directed resolution of "+spelling)
}

// mergeMessage is the caller's message, or one that says what was folded.
func mergeMessage(req *mergeRequest, heads []head) string {
	if req.Message != nil && strings.TrimSpace(*req.Message) != "" {
		return *req.Message
	}
	var names []string
	for _, hd := range heads[1:] {
		names = append(names, hd.spelling)
	}
	return "Merge " + strings.Join(names, ", ") + " into " + req.Target
}

// trailerLine is a git trailer: "Token: value".
var trailerLine = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9-]*: .*$`)

// withTrailers adds one trailer per decision a merge rule made: a
// Resolved-Version per version, then a Resolved-Gitlink per pin. They join
// the message's own trailer block when it ends in one, and follow a blank
// line otherwise. A fold that decided nothing keeps the message as it is.
func withTrailers(message string, versions []resolvedVersion, gitlinks []resolvedGitlink) string {
	if len(versions) == 0 && len(gitlinks) == 0 {
		return message
	}
	body := strings.TrimRight(message, "\r\n")
	lines := javaLines(body)
	lastBlank := -1
	for i, line := range lines {
		if strings.TrimSpace(line) == "" {
			lastBlank = i
		}
	}
	block := lastBlank > 0 && lastBlank < len(lines)-1
	if block {
		for _, line := range lines[lastBlank+1:] {
			if !trailerLine.MatchString(line) {
				block = false
				break
			}
		}
	}
	var b strings.Builder
	b.WriteString(body)
	if block {
		b.WriteString("\n")
	} else {
		b.WriteString("\n\n")
	}
	for _, v := range versions {
		b.WriteString("Resolved-Version: " + v.Path + ":" + strconv.Itoa(v.Line) + " ours=" + v.Ours +
			" theirs=" + v.Theirs + " -> " + v.Chosen + "\n")
	}
	for _, g := range gitlinks {
		b.WriteString("Resolved-Gitlink: " + g.Path + " " + g.From + " -> " + g.To + " (" + g.Name + " " + g.Tag + ")\n")
	}
	return b.String()
}

// javaLines splits text into lines at \n, \r or \r\n, as Java's
// String.lines does.
func javaLines(text string) []string {
	if text == "" {
		return nil
	}
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	return strings.Split(strings.TrimSuffix(text, "\n"), "\n")
}
