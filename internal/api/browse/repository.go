package browse

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
)

// The shapes of the API, as docs/openapi.yml has them.
type (
	repositoryRecord     = apigen.RepositoryRecord
	repositoriesResponse = apigen.RepositoriesResponse
	describeResponse     = apigen.RepositoryDescription
	tagInfo              = apigen.RepositoryTag
	tagsResponse         = apigen.RepositoryTags
)

// catalogue answers every repository on disk, sorted, with its effective
// protection: the repository's override, else the platform switch. Both
// reads must succeed; an override that cannot be read is a 500, not a
// guess. A repository that cannot be read is in the answer, marked.
func (a *api) catalogue(ctx context.Context, call apigen.ListRepositoriesCall) (none apigen.ListRepositoriesAnswer, _ error) {
	ids, unreadable, err := a.d.ListRepositories()
	if err != nil {
		return none, app.Fault("list repositories", err)
	}
	rows, err := a.d.Queries().ProtectionOverrides(ctx)
	if err != nil {
		return none, app.Fault("read the protection overrides", err)
	}
	overrides := map[string]bool{}
	for _, row := range rows {
		overrides[row.RepositoryID] = row.ProtectDefaultBranch
	}
	out := repositoriesResponse{Repositories: []repositoryRecord{}}
	for _, id := range ids {
		protect, ok := overrides[id]
		if !ok {
			protect = a.d.Config.ProtectDefaultBranch
		}
		out.Repositories = append(out.Repositories, repositoryRecord{ID: id, ProtectDefaultBranch: protect, Unreadable: orNil(unreadable[id] != nil)})
	}
	return apigen.ListRepositories200(out), nil
}

// describe answers the default branch and every branch. No branches means
// an empty repository: nothing to browse yet.
func (a *api) describe(ctx context.Context, call apigen.GetRepositoryCall) (none apigen.GetRepositoryAnswer, _ error) {
	id := call.RepoID()
	if !gitrepo.ValidID(id) {
		return none, badRequest("repoId must match " + gitrepo.IDPattern)
	}
	repo, err := a.bare(id, "describe repository")
	if err != nil {
		return none, err
	}
	branch, err := defaultBranch(ctx, repo)
	if err != nil {
		return none, app.Fault("describe repository", err)
	}
	out, err := repo.ForEachRef(ctx, "--format=%(refname)", "refs/heads/")
	if err != nil {
		return none, app.Fault("describe repository", err)
	}
	branches := []string{}
	for _, line := range strings.Split(string(out), "\n") {
		if name, ok := strings.CutPrefix(line, "refs/heads/"); ok {
			branches = append(branches, name)
		}
	}
	slices.Sort(branches)
	return apigen.GetRepository200(describeResponse{ID: id, DefaultBranch: branch, Branches: branches}), nil
}

// tags answers the tags newest first, each with its peeled commit. The
// clock is the tagger's for an annotated tag and the committer's for a
// lightweight one; the name, descending, breaks a tie, and a tag with no
// clock comes last. Calver names do not sort as text, so the clock is the
// order. limit trims after the sort.
func (a *api) tags(ctx context.Context, call apigen.ListTagsCall) (none apigen.ListTagsAnswer, _ error) {
	id := call.RepoID()
	if !gitrepo.ValidID(id) {
		return none, badRequest("repoId must match " + gitrepo.IDPattern)
	}
	limit := 0
	if n, err := call.Limit(); n != nil || err != nil && !errors.Is(err, apicall.ErrEmpty) {
		if err != nil || *n <= 0 {
			return none, badRequest("limit must be a positive count")
		}
		limit = int(*n)
	}
	repo, err := a.bare(id, "list tags")
	if err != nil {
		return none, err
	}
	tags, err := readTags(ctx, repo)
	if err != nil {
		return none, app.Fault("list tags", err)
	}
	slices.SortStableFunc(tags, func(x, y datedTag) int {
		switch {
		case x.at != nil && y.at == nil:
			return -1
		case x.at == nil && y.at != nil:
			return 1
		case x.at != nil && !x.at.Equal(*y.at):
			return y.at.Compare(*x.at)
		}
		return strings.Compare(y.info.Name, x.info.Name)
	})
	out := tagsResponse{ID: id, Tags: []tagInfo{}}
	for _, t := range tags {
		if limit > 0 && len(out.Tags) == limit {
			break
		}
		out.Tags = append(out.Tags, t.info)
	}
	return apigen.ListTags200(out), nil
}

// orNil leaves a member out unless it is true.
func orNil(b bool) *bool {
	if !b {
		return nil
	}
	return &b
}

type datedTag struct {
	info tagInfo
	at   *time.Time
}

// readTags reads every tag that peels to a commit. A tag of a tree or a blob
// is skipped: there is nothing to browse there.
func readTags(ctx context.Context, repo *gitrepo.Repo) ([]datedTag, error) {
	out, err := repo.ForEachRef(ctx,
		"--format=%(refname)%00%(objectname)%00%(objecttype)%00%(taggerdate:unix)%00%(committerdate:unix)",
		"refs/tags/")
	if err != nil {
		return nil, err
	}
	type ref struct{ name, sha, kind, taggerDate, committerDate string }
	var refs []ref
	var annotated []string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Split(line, "\x00")
		if len(f) != 5 {
			continue
		}
		name, ok := strings.CutPrefix(f[0], "refs/tags/")
		if !ok {
			continue
		}
		refs = append(refs, ref{name, f[1], f[2], f[3], f[4]})
		if f[2] == "tag" {
			annotated = append(annotated, f[1])
		}
	}
	peeled, err := peel(ctx, repo, annotated)
	if err != nil {
		return nil, err
	}
	var tags []datedTag
	for _, t := range refs {
		var commit, date string
		switch t.kind {
		case "commit":
			commit, date = t.sha, t.committerDate
		case "tag":
			p := peeled[t.sha]
			if p.kind != "commit" {
				continue
			}
			commit, date = p.sha, t.taggerDate
		default:
			continue
		}
		dt := datedTag{info: tagInfo{Name: t.name, CommitSha: commit, TaggedAt: nil}}
		if secs, err := strconv.ParseInt(date, 10, 64); err == nil {
			at := time.Unix(secs, 0).UTC()
			s := events.JavaInstant(at)
			dt.at, dt.info.TaggedAt = &at, app.Instant(&s)
		}
		tags = append(tags, dt)
	}
	return tags, nil
}

type object struct{ sha, kind string }

// peel follows each annotated tag, through any tag of a tag, to the object
// at the end of the chain.
func peel(ctx context.Context, repo *gitrepo.Repo, tags []string) (map[string]object, error) {
	out := map[string]object{}
	if len(tags) == 0 {
		return out, nil
	}
	var in bytes.Buffer
	for _, sha := range tags {
		in.WriteString(sha + "^{}\n")
	}
	raw, err := repo.Run(ctx, &in, "cat-file", "--batch-check=%(objectname) %(objecttype)")
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) != len(tags) {
		return nil, fmt.Errorf("peeling %d tags answered %d lines", len(tags), len(lines))
	}
	for i, line := range lines {
		sha, kind, ok := strings.Cut(line, " ")
		if !ok || kind == "missing" {
			return nil, fmt.Errorf("cannot peel tag object %s: %s", tags[i], line)
		}
		out[tags[i]] = object{sha, kind}
	}
	return out, nil
}
