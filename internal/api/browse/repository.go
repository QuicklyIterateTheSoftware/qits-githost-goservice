package browse

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

type repositoryRecord struct {
	ID                   string `json:"id"`
	ProtectDefaultBranch bool   `json:"protectDefaultBranch"`
	// Unreadable is a repository whose directory cannot be read; left out
	// of the answer for every other one.
	Unreadable bool `json:"unreadable,omitempty"`
}

type repositoriesResponse struct {
	Repositories []repositoryRecord `json:"repositories"`
}

// catalogue answers every repository on disk, sorted, with its effective
// protection: the repository's override, else the platform switch. Both
// reads must succeed; an override that cannot be read is a 500, not a
// guess. A repository that cannot be read is in the answer, marked.
func (a *api) catalogue(w http.ResponseWriter, r *http.Request) {
	ids, unreadable, err := a.d.ListRepositories()
	if err != nil {
		a.d.Fail(w, r, "list repositories", err)
		return
	}
	rows, err := a.d.Queries().ProtectionOverrides(r.Context())
	if err != nil {
		a.d.Fail(w, r, "read the protection overrides", err)
		return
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
		out.Repositories = append(out.Repositories, repositoryRecord{id, protect, unreadable[id] != nil})
	}
	send(w, http.StatusOK, out)
}

type describeResponse struct {
	ID            string   `json:"id"`
	DefaultBranch string   `json:"defaultBranch"`
	Branches      []string `json:"branches"`
}

// describe answers the default branch and every branch. No branches means
// an empty repository: nothing to browse yet.
func (a *api) describe(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("repoId")
	if !gitrepo.ValidID(id) {
		badRequest(w, "repoId must match "+gitrepo.IDPattern)
		return
	}
	repo := a.bare(w, r, id, "describe repository")
	if repo == nil {
		return
	}
	ctx := r.Context()
	branch, err := defaultBranch(ctx, repo)
	if err != nil {
		a.d.Fail(w, r, "describe repository", err)
		return
	}
	out, err := repo.ForEachRef(ctx, "--format=%(refname)", "refs/heads/")
	if err != nil {
		a.d.Fail(w, r, "describe repository", err)
		return
	}
	branches := []string{}
	for _, line := range strings.Split(string(out), "\n") {
		if name, ok := strings.CutPrefix(line, "refs/heads/"); ok {
			branches = append(branches, name)
		}
	}
	slices.Sort(branches)
	send(w, http.StatusOK, describeResponse{id, branch, branches})
}

type tagInfo struct {
	Name      string  `json:"name"`
	CommitSHA string  `json:"commitSha"`
	TaggedAt  *string `json:"taggedAt"`
}

type tagsResponse struct {
	ID   string    `json:"id"`
	Tags []tagInfo `json:"tags"`
}

// tags answers the tags newest first, each with its peeled commit. The
// clock is the tagger's for an annotated tag and the committer's for a
// lightweight one; the name, descending, breaks a tie, and a tag with no
// clock comes last. Calver names do not sort as text, so the clock is the
// order. limit trims after the sort.
func (a *api) tags(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("repoId")
	if !gitrepo.ValidID(id) {
		badRequest(w, "repoId must match "+gitrepo.IDPattern)
		return
	}
	limit := 0
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			badRequest(w, "limit must be a positive count")
			return
		}
		limit = n
	}
	repo := a.bare(w, r, id, "list tags")
	if repo == nil {
		return
	}
	tags, err := readTags(r.Context(), repo)
	if err != nil {
		a.d.Fail(w, r, "list tags", err)
		return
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
	send(w, http.StatusOK, out)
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
		dt := datedTag{info: tagInfo{Name: t.name, CommitSHA: commit}}
		if secs, err := strconv.ParseInt(date, 10, 64); err == nil {
			at := time.Unix(secs, 0).UTC()
			s := events.JavaInstant(at)
			dt.at, dt.info.TaggedAt = &at, &s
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
