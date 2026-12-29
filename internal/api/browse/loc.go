package browse

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/loc"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
)

// GetLoc answers the line count at one commit (default: the default
// branch). A stored count goes out as stored; a missing one is counted in
// the request and stored. The store is fail-soft here: a database that
// cannot answer costs a rescan, never a 500. The scan failing is a 500.
func (a *api) GetLoc(w http.ResponseWriter, r *http.Request) {
	const what = "count lines"
	ctx := r.Context()
	o, err := a.open(ctx, r.PathValue("repoId"), r.URL.Query().Get("rev"), what)
	if err != nil {
		a.failed(w, r, err)
		return
	}
	commit, err := a.commit(ctx, o, what)
	if err != nil {
		a.failed(w, r, err)
		return
	}
	payload, ok := a.loc.Find(ctx, o.repo.ID, commit)
	if !ok {
		if payload, err = loc.Count(ctx, o.repo, commit); err != nil {
			a.d.Fail(w, r, what, err)
			return
		}
		a.loc.SaveQuietly(ctx, o.repo.ID, commit, payload)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(payload))
}

// The states of a row of the list.
var (
	counted = apigen.LocStatusCounted // the tip is counted
	stale   = apigen.LocStatusStale   // the tip is not; the row carries an older count
	pending = apigen.LocStatusPending // never counted; the tip is queued
	empty   = apigen.LocStatusEmpty   // no commit yet
	// The directory cannot be read; the row carries the newest stored count,
	// if there is one.
	unreadable = apigen.LocStatusUnreadable
)

// The shapes of the API, as docs/openapi.yml has them.
type (
	locEntry        = apigen.LocEntry
	locListResponse = apigen.LocListResponse
)

// locList answers the line count of every repository's default branch, or
// of each asked repository this host holds, sorted by project slug, then
// repository name (nulls last), then id. It answers from
// stored counts only and queues every tip that is not counted, so the
// request never waits for a scan. A repository whose directory cannot be
// read keeps its row, marked. Every other read here is strict: a failed one
// is a 500, never a row marked pending.
func (a *api) locList(ctx context.Context, call apigen.ListLocCall) (none apigen.ListLocAnswer, _ error) {
	const what = "list line counts"
	var asked map[string]bool
	refs, project := call.RepositoryID(), strings.TrimSpace(call.Project())
	if slices.ContainsFunc(refs, app.NamesNothing) {
		return none, badRequest("repositoryId must be a repository's name or id")
	}
	if len(refs) > 0 || project != "" {
		var err error
		if asked, err = a.d.RepositoriesAsked(ctx, project, refs); err != nil {
			return none, err
		}
	}
	all, _, err := a.d.Repos.List() // each is opened below, which tells the unreadable ones
	if err != nil {
		return none, app.Fault(what, err)
	}
	type tip struct {
		id, sha    string
		unreadable bool
	}
	var tips []tip
	var wanted []loc.Key
	var uncounted []string
	for _, id := range all {
		if asked != nil && !asked[id] {
			continue
		}
		repo, err := a.d.Repos.Open(id)
		if err != nil {
			a.d.LogUnreadable(id, err)
			tips = append(tips, tip{id: id, unreadable: true})
			uncounted = append(uncounted, id)
			continue
		}
		if repo == nil {
			continue // deleted since the listing
		}
		sha, _, err := repo.Resolve(ctx, "HEAD")
		if err != nil {
			return none, app.Fault(what, err)
		}
		tips = append(tips, tip{id: id, sha: sha})
		if sha != "" {
			wanted = append(wanted, loc.Key{RepositoryID: id, CommitSHA: sha})
		}
	}
	stored, err := a.loc.FindAll(ctx, wanted)
	if err != nil {
		return none, app.Fault(what, err)
	}
	for _, k := range wanted {
		if _, ok := stored[k]; !ok {
			uncounted = append(uncounted, k.RepositoryID)
		}
	}
	newest, err := a.loc.Newest(ctx, uncounted)
	if err != nil {
		return none, app.Fault(what, err)
	}

	rows, err := a.d.Queries().ListRepositoryNames(ctx)
	if err != nil {
		return none, app.Fault(what, err)
	}
	rowOf := map[string]store.ListRepositoryNamesRow{}
	for _, row := range rows {
		rowOf[row.ID] = row
	}
	slices.SortFunc(tips, func(a, b tip) int {
		ra, rb := rowOf[a.id], rowOf[b.id]
		if c := compareText(ra.ProjectSlug, rb.ProjectSlug); c != 0 {
			return c
		}
		if c := compareText(ra.Name, rb.Name); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	entry := func(id string, sha *string, status apigen.LocStatus, languages []loc.LanguageLoc) locEntry {
		row := rowOf[id]
		return locEntry{Repository: textPtr(row.Name), ProjectSlug: textPtr(row.ProjectSlug), CommitSha: sha, Status: status, Languages: languages}
	}

	out := locListResponse{Entries: []locEntry{}}
	for _, t := range tips {
		if t.sha == "" && !t.unreadable {
			out.Entries = append(out.Entries, entry(t.id, nil, empty, []loc.LanguageLoc{}))
			continue
		}
		status, sha := counted, t.sha
		payload, ok := stored[loc.Key{RepositoryID: t.id, CommitSHA: t.sha}]
		if !ok {
			older, ok := newest[t.id]
			switch {
			case t.unreadable && !ok:
				out.Entries = append(out.Entries, entry(t.id, nil, unreadable, []loc.LanguageLoc{}))
				continue
			case t.unreadable:
				status = unreadable
			default:
				a.indexer.Enqueue(t.id, t.sha)
				if !ok {
					out.Entries = append(out.Entries, entry(t.id, &sha, pending, []loc.LanguageLoc{}))
					continue
				}
				status = stale
			}
			sha, payload = older.CommitSHA, older.Payload
		}
		var summary loc.Summary
		if err := json.Unmarshal([]byte(payload), &summary); err != nil {
			return none, app.Fault(what, err)
		}
		if summary.Languages == nil {
			summary.Languages = []loc.LanguageLoc{}
		}
		out.Entries = append(out.Entries, entry(t.id, &sha, status, summary.Languages))
	}
	return apigen.ListLoc200(out), nil
}

func textPtr(t pgtype.Text) *string {
	if !t.Valid {
		return nil
	}
	return &t.String
}

func compareText(a, b pgtype.Text) int {
	if a.Valid != b.Valid {
		if a.Valid {
			return -1
		}
		return 1
	}
	if !a.Valid {
		return 0
	}
	return cmp.Compare(a.String, b.String)
}
