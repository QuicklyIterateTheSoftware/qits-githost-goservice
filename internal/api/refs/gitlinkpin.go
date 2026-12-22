package refs

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
)

// The gitlink-pin merge rule: a superproject's submodule conflict where
// both heads pin a release of the same sibling, and the newer release
// contains the older one, is decided for the newer release.
//
// A path is decided only when all of this holds, and when in doubt it is a
// conflict:
//  1. both sides pin the submodule, at different commits;
//  2. the .gitmodules of the head folded in at this step declares a
//     submodule whose path is the conflicting path;
//  3. (projectId, <name>) resolves to a repository this host holds;
//  4. both shas are the peeled commit of a calendar-version tag there (the
//     highest one, if a commit carries several);
//  5. the two versions differ;
//  6. the release with the higher version strictly contains the other.
//
// Nothing here fails the request: whatever goes wrong declines the one
// path with a sentence saying why. One rule serves one fold, and its caches
// live as long as that fold.

// calver is the calendar version a release tag is spelled in.
var calver = regexp.MustCompile(`^\d{4}\.\d{3,4}\.\d{1,6}$`)

const maxGitmodulesBytes = 1024 * 1024

// ambiguous marks a path two submodule sections both claim.
const ambiguous = "\x00ambiguous"

// resolvedGitlink is one decision: at path, the submodule declared as name
// moved from the release that lost to the release tagged tag.
type resolvedGitlink struct {
	Path string `json:"path"`
	Name string `json:"name"`
	From string `json:"from"`
	To   string `json:"to"`
	Tag  string `json:"tag"`
}

type gitlinkRule struct {
	d         *app.Deps
	wrapper   *odb
	projectID string

	declarations map[string]map[string]string // head -> path -> name; nil value: unparsable
	resolved     map[string]string            // name -> sibling id ("" for none)
	tagIndexes   map[string]map[string]string // sibling id -> commit -> highest version
}

func newGitlinkRule(d *app.Deps, wrapper *odb, projectID string) *gitlinkRule {
	return &gitlinkRule{
		d: d, wrapper: wrapper, projectID: strings.TrimSpace(projectID),
		declarations: map[string]map[string]string{},
		resolved:     map[string]string{},
		tagIndexes:   map[string]map[string]string{},
	}
}

// decide decides the gitlink conflict at path, or says why not. head is
// the head folded in at this step, spelling how the caller named it.
func (g *gitlinkRule) decide(ctx context.Context, path string, ours, theirs *entry, head, spelling string) (*resolvedGitlink, string) {
	decided, reason, err := g.decideOrDecline(ctx, path, ours, theirs, head, spelling)
	if err != nil {
		if errors.Is(err, names.ErrUnavailable) {
			return nil, no(path, "the repositories of this project could not be looked up: "+err.Error())
		}
		g.d.Log.Warn("the gitlink-pin rule could not decide a path; it stands as a conflict", "path", path, "error", err)
		return nil, no(path, "the rule could not read what it needs: "+err.Error())
	}
	if decided != nil {
		return decided, ""
	}
	return nil, no(path, reason)
}

func no(path, reason string) string {
	return "the conflict at " + path + " is not one this service can decide: " + reason
}

func short(sha string) string {
	if len(sha) <= 10 {
		return sha
	}
	return sha[:10]
}

func (g *gitlinkRule) decideOrDecline(ctx context.Context, path string, ours, theirs *entry, head, spelling string) (*resolvedGitlink, string, error) {
	if !ours.isGitlink() || !theirs.isGitlink() {
		return nil, "one side does not have the submodule at all, which is a person's call", nil
	}
	if ours.sha == theirs.sha {
		return nil, "both sides pin the same commit, so there is nothing to decide", nil
	}
	declared, err := g.declarationsAt(ctx, head)
	if err != nil {
		return nil, "", err
	}
	if declared == nil {
		return nil, "the submodule declarations at " + spelling + " could not be parsed", nil
	}
	name, ok := declared[path]
	if !ok {
		return nil, "no submodule is declared there at " + spelling, nil
	}
	if name == ambiguous {
		return nil, "two submodules are declared there at " + spelling, nil
	}
	if g.projectID == "" {
		return nil, "the fold names no project, so '" + name + "' resolves to no repository", nil
	}
	siblingID, err := g.siblingOf(ctx, name)
	if err != nil {
		return nil, "", err
	}
	if siblingID == "" {
		return nil, "'" + name + "' names no repository of this project", nil
	}
	repo, err := g.d.Repos.Open(siblingID)
	if err != nil {
		return nil, "", err
	}
	if repo == nil {
		return nil, "'" + name + "' names no repository this host holds", nil
	}
	sibling := &odb{repo: repo}
	tags, err := g.tagIndex(ctx, sibling)
	if err != nil {
		return nil, "", err
	}
	oursTag, ok := tags[ours.sha]
	if !ok {
		return nil, short(ours.sha) + " is not a release tag of '" + name + "'", nil
	}
	theirsTag, ok := tags[theirs.sha]
	if !ok {
		return nil, short(theirs.sha) + " is not a release tag of '" + name + "'", nil
	}
	o := compareCalver(oursTag, theirsTag)
	if o == 0 {
		return nil, "both releases of '" + name + "' carry the same version", nil
	}
	later, earlier, laterTag, earlierTag := ours.sha, theirs.sha, oursTag, theirsTag
	if o < 0 {
		later, earlier, laterTag, earlierTag = theirs.sha, ours.sha, theirsTag, oursTag
	}
	contains, err := isAncestor(ctx, sibling, earlier, later)
	if err != nil {
		return nil, "", err
	}
	if !contains {
		backwards, err := isAncestor(ctx, sibling, later, earlier)
		if err != nil {
			return nil, "", err
		}
		if backwards {
			return nil, earlierTag + " of '" + name + "' contains " + laterTag +
				" but carries the lower version, so ancestry and version disagree", nil
		}
		return nil, laterTag + " of '" + name + "' is the later release but does not contain " +
			earlierTag + ", so pinning it would drop released work", nil
	}
	return &resolvedGitlink{Path: path, Name: name, From: earlier, To: later, Tag: laterTag}, "", nil
}

// declarationsAt maps each path head's .gitmodules declares to its section
// name. It is empty when there is no .gitmodules, nil when the file is not
// a config file.
func (g *gitlinkRule) declarationsAt(ctx context.Context, head string) (map[string]string, error) {
	if declared, ok := g.declarations[head]; ok {
		return declared, nil
	}
	declared := map[string]string{}
	e, err := lookup(ctx, g.wrapper, head, ".gitmodules")
	if err != nil {
		return nil, err
	}
	if e != nil && e.mode == "100644" {
		size, err := g.wrapper.run(ctx, nil, "cat-file", "-s", e.sha)
		if err != nil {
			return nil, err
		}
		if n, _ := strconv.Atoi(strings.TrimSpace(string(size))); n > maxGitmodulesBytes {
			return nil, errors.New(".gitmodules is larger than " + strconv.Itoa(maxGitmodulesBytes) + " bytes")
		}
		out, err := g.wrapper.run(ctx, nil, "config", "--blob", e.sha, "-z", "--get-regexp", `^submodule\..*\.path$`)
		var failed *gitrepo.Error
		switch {
		case err == nil:
		case errors.As(err, &failed) && failed.Code == 1 && strings.TrimSpace(failed.Stderr) == "":
			// no submodule declares a path
		case errors.As(err, &failed) && (failed.Code == 1 || failed.Code == 128):
			// not a config file: git 2.39 exits 128, newer git exits 1
			// and says why on stderr
			declared = nil
		default:
			return nil, err
		}
		paths := map[string]string{} // section -> path; the last value counts
		var order []string
		for _, rec := range strings.Split(string(out), "\x00") {
			key, value, ok := strings.Cut(rec, "\n")
			if !ok {
				continue
			}
			section := strings.TrimSuffix(strings.TrimPrefix(key, "submodule."), ".path")
			if _, seen := paths[section]; !seen {
				order = append(order, section)
			}
			paths[section] = value
		}
		for _, section := range order {
			path := paths[section]
			if declared == nil || strings.TrimSpace(path) == "" {
				continue
			}
			if _, taken := declared[path]; taken {
				declared[path] = ambiguous
			} else {
				declared[path] = section
			}
		}
	}
	g.declarations[head] = declared
	return declared, nil
}

// siblingOf is the repository id name resolves to in the fold's project,
// or "" when it names none. An outage is an error and is not cached.
func (g *gitlinkRule) siblingOf(ctx context.Context, name string) (string, error) {
	if id, ok := g.resolved[name]; ok {
		return id, nil
	}
	id, ok, err := g.d.Names.Resolve(ctx, g.projectID, name)
	if err != nil {
		return "", err
	}
	if !ok || !gitrepo.ValidID(id) {
		id = ""
	}
	g.resolved[name] = id
	return id, nil
}

// tagIndex maps each commit of the sibling to the highest calendar version
// tagging it. Annotated tags are peeled; a tag of something that is not a
// commit, or whose object is missing, tags nothing.
func (g *gitlinkRule) tagIndex(ctx context.Context, sibling *odb) (map[string]string, error) {
	if index, ok := g.tagIndexes[sibling.repo.ID]; ok {
		return index, nil
	}
	out, err := sibling.run(ctx, nil, "for-each-ref", "--format=%(objectname) %(refname)", "refs/tags/")
	if err != nil {
		return nil, err
	}
	var versions []string
	var query strings.Builder
	for _, line := range strings.Split(string(out), "\n") {
		sha, ref, ok := strings.Cut(line, " ")
		version := strings.TrimPrefix(ref, "refs/tags/")
		if !ok || !calver.MatchString(version) {
			continue
		}
		versions = append(versions, version)
		query.WriteString(sha + "^{}\n")
	}
	index := map[string]string{}
	if len(versions) > 0 {
		peeled, err := sibling.run(ctx, []byte(query.String()), "cat-file", "--batch-check=%(objectname) %(objecttype)")
		if err != nil {
			return nil, err
		}
		for i, line := range strings.Split(strings.TrimSuffix(string(peeled), "\n"), "\n") {
			f := strings.Fields(line)
			if i >= len(versions) || len(f) != 2 || f[1] != "commit" {
				continue
			}
			if held, ok := index[f[0]]; !ok || compareCalver(versions[i], held) > 0 {
				index[f[0]] = versions[i]
			}
		}
	}
	g.tagIndexes[sibling.repo.ID] = index
	return index, nil
}

// compareCalver orders two calendar versions numerically, segment by
// segment: 2026.930.9 < 2026.930.10 < 2026.1001.5.
func compareCalver(a, b string) int {
	left, right := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < max(len(left), len(right)); i++ {
		var l, r int64
		if i < len(left) {
			l, _ = strconv.ParseInt(left[i], 10, 64)
		}
		if i < len(right) {
			r, _ = strconv.ParseInt(right[i], 10, 64)
		}
		if l != r {
			if l < r {
				return -1
			}
			return 1
		}
	}
	return 0
}
