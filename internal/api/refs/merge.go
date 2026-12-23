package refs

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

// The shapes of the API, as docs/openapi.yml has them.
type (
	mergeResponse  = apigen.MergeResult
	conflictedPath = apigen.MergeConflictPath
)

// head is one head of the fold: its commit and how it was named.
type head struct {
	spelling string
	sha      string
}

// merge folds sources into target as git's octopus does: the target's own
// tip is the first head (unless rebuild), a head another head contains is
// dropped, and the rest are merged pairwise into one commit whose parents
// are all the heads. On a conflict no ref moves and the answer is a 409; so
// too when the target is not at expectedTargetSha (ref-moved), which every
// merge sends (qits-3589).
func (h *handler) merge(ctx context.Context, call apigen.MergeBranchesCall) (none apigen.MergeBranchesAnswer, _ error) {
	if !gitrepo.ValidID(call.RepoID()) {
		return none, app.BadRequest("repoId must match " + gitrepo.IDPattern)
	}
	req, err := readBody(ctx, call.Body)
	if err != nil {
		return none, err
	}
	if req == nil {
		return none, app.BadRequest("a merge needs a body")
	}
	if !isBranchRef(req.Target) {
		return none, app.BadRequest("target must be a valid refs/heads/… ref name")
	}
	if len(req.Sources) == 0 {
		return none, app.BadRequest("sources must name at least one ref, tag or sha")
	}
	if len(req.Sources) > maxSources {
		return none, app.BadRequest("at most " + strconv.Itoa(maxSources) + " sources")
	}
	for _, source := range req.Sources {
		if !validRev(source) {
			return none, app.BadRequest("source must match " + revPattern + ": " + source)
		}
	}
	// expectedTargetSha is required (qits-3589): a fold without it could land
	// on a target the caller never read and overwrite another writer's fold.
	if req.ExpectedTargetSha == "" {
		return none, app.BadRequest("a merge needs expectedTargetSha: the target's current full 40-hex sha, or 40 zeros for a target that must not exist yet")
	}
	if !shaRE.MatchString(req.ExpectedTargetSha) {
		return none, app.BadRequest("expectedTargetSha must be a full 40-hex commit sha, or 40 zeros for no target")
	}
	if len(req.Resolutions) > maxFiles {
		return none, app.BadRequest("at most " + strconv.Itoa(maxFiles) + " resolutions in one merge")
	}
	directed := map[string]string{}
	for _, res := range req.Resolutions {
		if res == nil || !validPath(res.Path) {
			path := "null"
			if res != nil {
				path = res.Path
			}
			return none, app.BadRequest("not a repository-relative file path: " + path)
		}
		if !shaRE.MatchString(res.Gitlink) {
			return none, app.BadRequest("a resolution pins a full 40-hex commit sha; " + res.Path + " does not")
		}
		if _, twice := directed[res.Path]; twice {
			return none, app.BadRequest("two resolutions for " + res.Path)
		}
		directed[res.Path] = res.Gitlink
	}
	repo, err := h.open(call.RepoID(), "merge")
	if err != nil {
		return none, err
	}
	return h.fold(ctx, repo, req, directed)
}

// orAbsent names where a ref stands for a refusal: its sha, or absent.
func orAbsent(sha string) string {
	if sha == "" {
		return "absent"
	}
	return sha
}

// fold is the merge itself, on an open repository.
func (h *handler) fold(ctx context.Context, repo *gitrepo.Repo, req *apigen.MergeRequest, directed map[string]string) (none apigen.MergeBranchesAnswer, _ error) {
	what := "merge into " + req.Target + " of repository " + repo.ID
	target := req.Target
	addr := address(repo.ID, req.ProjectID, req.RepoName)
	real := &odb{repo: repo}
	targetOld, err := exactRef(ctx, repo, target)
	if err != nil {
		return none, app.Fault(what, err)
	}
	// The fold is checked against the head the caller read; every ref move
	// below is a compare-and-swap from targetOld, so it holds to the end.
	expected := req.ExpectedTargetSha
	if expected == gitrepo.ZeroSHA {
		expected = ""
	}
	if targetOld != expected {
		return none, app.Refuse(http.StatusConflict, "ref-moved", target+" is at "+orAbsent(targetOld)+", not "+orAbsent(expected))
	}

	// The target first, as git octopus orders its parents; not in a rebuild,
	// where the target's tip is what is being replaced.
	var heads []head
	seen := map[string]bool{}
	if targetOld != "" && !isTrue(req.Rebuild) {
		tip, kind, err := commitOf(ctx, real, targetOld)
		if err != nil {
			return none, app.Fault(what, err)
		}
		if kind != isCommit {
			return none, app.Fault(what, fmt.Errorf("%s names no commit", target))
		}
		heads = append(heads, head{target, tip})
		seen[tip] = true
	}
	for _, source := range req.Sources {
		id, ok, err := resolve(ctx, real, source)
		if err != nil {
			return none, app.Fault(what, err)
		}
		if !ok {
			return none, app.Refuse(http.StatusNotFound, "no-such-source", source)
		}
		commit, kind, err := commitOf(ctx, real, id)
		if err != nil {
			return none, app.Fault(what, err)
		}
		if kind != isCommit {
			return none, app.BadRequest("source does not name a commit: " + source)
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
			return none, app.Fault(what, err)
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
		if err := unusedResolutions(directed, nil); err != nil {
			return none, err
		}
		only := effective[0]
		parents, err := parentsOf(ctx, real, only.sha)
		if err != nil {
			return none, app.Fault(what, err)
		}
		if only.sha == targetOld {
			return apigen.MergeBranches200(mergeResponse{Target: target, Sha: only.sha, Outcome: apigen.MergeResultOutcomeUnchanged, Parents: parents, Skipped: skipped,
				Resolved: []string{}, ResolvedVersions: []resolvedVersion{}, ResolvedGitlinks: []resolvedGitlink{}}), nil
		}
		refused, err := h.moveRef(ctx, repo, addr, target, targetOld, only.sha, "fast-forward: "+only.spelling)
		if err != nil {
			return none, app.Fault(what, err)
		}
		if refused != nil {
			return none, refused
		}
		return apigen.MergeBranches200(mergeResponse{Target: target, Sha: only.sha, Outcome: apigen.MergeResultOutcomeFastForward, Parents: parents, Skipped: skipped,
			Resolved: []string{}, ResolvedVersions: []resolvedVersion{}, ResolvedGitlinks: []resolvedGitlink{}}), nil
	}

	wanted := make([]string, len(effective))
	for i, hd := range effective {
		wanted[i] = hd.sha
	}
	if isTrue(req.Rebuild) && targetOld != "" {
		// The same heads in the same order are the fold the target holds.
		current, err := parentsOf(ctx, real, targetOld)
		if err != nil {
			return none, app.Fault(what, err)
		}
		if slices.Equal(current, wanted) {
			return apigen.MergeBranches200(mergeResponse{Target: target, Sha: targetOld, Outcome: apigen.MergeResultOutcomeUnchanged, Parents: current, Skipped: skipped,
				Resolved: []string{}, ResolvedVersions: []resolvedVersion{}, ResolvedGitlinks: []resolvedGitlink{}}), nil
		}
	}

	o, s, err := newScratch(repo)
	if err != nil {
		return none, app.Fault(what, err)
	}
	defer s.discard()
	var rule *gitlinkRule
	if isTrue(req.GitlinkPins) {
		rule = newGitlinkRule(h.d, real, req.ProjectID)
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
			return none, app.Fault(what, err)
		}
		folded := res.tree
		if !res.clean {
			if len(directed) == 0 && !isTrue(req.VersionPins) && rule == nil {
				return h.conflict(ctx, o, what, target, res, accumulator, next.sha, next, nil, nil)
			}
			// A directed step: a resolution, a rule, or several. The conflict
			// is taken out of the question instead of patched: both sides are
			// rewritten to hold what was decided, and the same merge runs
			// again, where those paths are the same on both sides.
			sides, err := sidesOf(ctx, o, res, accumulator, next.sha, res.unmerged)
			if err != nil {
				return none, app.Fault(what, err)
			}
			applies := map[string]string{}
			for _, path := range res.unmerged {
				pin, ok := directed[path]
				if !ok {
					continue
				}
				if sides[path].kind != apigen.MergeConflictPathKindGitlink {
					// A directive decides a submodule pin git could not
					// decide, and nothing else.
					return none, app.BadRequest(path + " is not an unmerged gitlink conflict; a resolution decides only those")
				}
				applies[path] = pin
			}
			declined := map[string]string{}
			var stepGitlinks []resolvedGitlink
			if rule != nil {
				for _, path := range res.unmerged {
					side := sides[path]
					if _, ok := applies[path]; ok || side.kind != apigen.MergeConflictPathKindGitlink {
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
			if isTrue(req.VersionPins) {
				for _, path := range res.unmerged {
					side := sides[path]
					if _, ok := applies[path]; ok || side.kind != apigen.MergeConflictPathKindFile || side.ours == nil || side.theirs == nil {
						continue
					}
					content, versions, ok, err := decideVersions(ctx, o, path, side.base, side.ours, side.theirs)
					if err != nil {
						return none, app.Fault(what, err)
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
				return h.conflict(ctx, o, what, target, res, accumulator, next.sha, next, residue, declined)
			}
			blobs, err := writeBlobs(ctx, o, rewritten)
			if err != nil {
				return none, app.Fault(what, err)
			}
			ours, err := directedHead(ctx, o, p, accumulator, applies, blobs, target)
			if err != nil {
				return none, app.Fault(what, err)
			}
			theirs, err := directedHead(ctx, o, p, next.sha, applies, blobs, next.spelling)
			if err != nil {
				return none, app.Fault(what, err)
			}
			retry, err := mergeTree(ctx, o, h.attributes, ours, theirs)
			if err != nil {
				return none, app.Fault(what, err)
			}
			if !retry.clean {
				// One attempt, never a loop.
				return h.conflict(ctx, o, what, target, retry, ours, theirs, next, nil, declined)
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
			return none, app.Fault(what, err)
		}
	}

	if err := unusedResolutions(directed, decided); err != nil {
		return none, err
	}
	// The real heads, always: the rewritten sides are throwaways.
	message := withTrailers(mergeMessage(req, effective), resolvedVersions, resolvedGitlinks)
	merged, err := writeCommit(ctx, o, resultTree, wanted, p, message)
	if err != nil {
		return none, app.Fault(what, err)
	}
	if err := s.migrate(); err != nil {
		return none, app.Fault(what, err)
	}
	reflog := "octopus merge"
	if isTrue(req.Rebuild) {
		reflog = "octopus merge (rebuilt from the sources)"
	}
	refused, err := h.moveRef(ctx, repo, addr, target, targetOld, merged, reflog)
	if err != nil {
		return none, app.Fault(what, err)
	}
	if refused != nil {
		return none, refused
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
	return apigen.MergeBranches200(mergeResponse{Target: target, Sha: merged, Outcome: apigen.MergeResultOutcomeMerged, Parents: wanted, Skipped: skipped,
		Resolved: resolved, ResolvedVersions: resolvedVersions, ResolvedGitlinks: resolvedGitlinks}), nil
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
func unusedResolutions(directed map[string]string, decided map[string]bool) error {
	for _, path := range sortedKeys(directed) {
		if !decided[path] {
			return app.BadRequest(path + " did not conflict; a resolution decides only a path this merge could not")
		}
	}
	return nil
}

// sides is what the three sides of a merge hold at one path.
type sides struct {
	kind               apigen.MergeConflictPathKind
	base, ours, theirs *entry
}

// sidesOf describes each path on the three sides. The base is the merge's
// own (a virtual one across several merge bases); ours and theirs are
// read from the two commits.
func sidesOf(ctx context.Context, o *odb, res mergeResult, ours, theirs string, paths []string) (map[string]sides, error) {
	out := map[string]sides{}
	for _, path := range paths {
		s := sides{kind: apigen.MergeConflictPathKindFile, base: res.base[path]}
		var err error
		if s.ours, err = lookup(ctx, o, ours, path); err != nil {
			return nil, err
		}
		if s.theirs, err = lookup(ctx, o, theirs, path); err != nil {
			return nil, err
		}
		if s.base.isGitlink() || s.ours.isGitlink() || s.theirs.isGitlink() {
			s.kind = apigen.MergeConflictPathKindGitlink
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
func (h *handler) conflict(ctx context.Context, o *odb, what, target string, res mergeResult, ours, theirs string, next head, only []string, declined map[string]string) (none apigen.MergeBranchesAnswer, _ error) {
	paths := res.unmerged
	if only != nil {
		paths = only
	}
	described, err := sidesOf(ctx, o, res, ours, theirs, paths)
	if err != nil {
		return none, app.Fault(what, err)
	}
	conflicts := []conflictedPath{}
	for _, path := range paths {
		s := described[path]
		c := conflictedPath{
			Path: path, Head: next.spelling, HeadSha: next.sha, Reason: "content", Kind: s.kind,
			Base: entryID(s.base), Ours: entryID(s.ours), Theirs: entryID(s.theirs),
			Declined: nil,
		}
		if why, ok := declined[path]; ok {
			c.Declined = &why
		}
		conflicts = append(conflicts, c)
	}
	return apigen.MergeBranches409(apigen.MergeRefused{Error: "merge-conflict", Target: target, Conflicts: conflicts}), nil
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
func isTrue(b *bool) bool { return b != nil && *b }

func mergeMessage(req *apigen.MergeRequest, heads []head) string {
	if strings.TrimSpace(req.Message) != "" {
		return req.Message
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
		b.WriteString("Resolved-Version: " + v.Path + ":" + strconv.Itoa(int(v.Line)) + " ours=" + v.Ours +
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
