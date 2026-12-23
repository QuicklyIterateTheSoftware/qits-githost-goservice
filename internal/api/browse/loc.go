package browse

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/loc"
)

// repositoryLoc answers the line count at one commit (default: the default
// branch). A stored count goes out as stored; a missing one is counted in
// the request and stored. The store is fail-soft here: a database that
// cannot answer costs a rescan, never a 500. The scan failing is a 500.
func (a *api) repositoryLoc(w http.ResponseWriter, r *http.Request) {
	const what = "count lines"
	o := a.open(w, r, what)
	if o == nil {
		return
	}
	commit := a.commit(w, r, o, what)
	if commit == "" {
		return
	}
	ctx := r.Context()
	payload, ok := a.loc.Find(ctx, o.repo.ID, commit)
	if !ok {
		var err error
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
const (
	counted = "COUNTED" // the tip is counted
	stale   = "STALE"   // the tip is not; the row carries an older count
	pending = "PENDING" // never counted; the tip is queued
	empty   = "EMPTY"   // no commit yet
	// The directory cannot be read; the row carries the newest stored count,
	// if there is one.
	unreadable = "UNREADABLE"
)

type locEntry struct {
	RepositoryID string            `json:"repositoryId"`
	Repository   *string           `json:"repository"` // its name; null when it has none
	CommitSHA    *string           `json:"commitSha"`
	Status       string            `json:"status"`
	Languages    []loc.LanguageLoc `json:"languages"`
}

type locListResponse struct {
	Entries []locEntry `json:"entries"`
}

// locList answers the line count of every repository's default branch, or
// of each named repositoryId this host holds, sorted by id. It answers from
// stored counts only and queues every tip that is not counted, so the
// request never waits for a scan. A repository whose directory cannot be
// read keeps its row, marked. Every other read here is strict: a failed one
// is a 500, never a row marked pending.
func (a *api) locList(w http.ResponseWriter, r *http.Request) {
	const what = "list line counts"
	var named map[string]bool
	if values := r.URL.Query()["repositoryId"]; len(values) > 0 {
		named = map[string]bool{}
		for _, id := range values {
			if !gitrepo.ValidID(id) {
				badRequest(w, "repositoryId must match "+gitrepo.IDPattern)
				return
			}
			named[id] = true
		}
	}
	all, _, err := a.d.Repos.List() // each is opened below, which tells the unreadable ones
	if err != nil {
		a.d.Fail(w, r, what, err)
		return
	}
	ctx := r.Context()
	type tip struct {
		id, sha    string
		unreadable bool
	}
	var tips []tip
	var wanted []loc.Key
	var uncounted []string
	for _, id := range all {
		if named != nil && !named[id] {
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
			a.d.Fail(w, r, what, err)
			return
		}
		tips = append(tips, tip{id: id, sha: sha})
		if sha != "" {
			wanted = append(wanted, loc.Key{RepositoryID: id, CommitSHA: sha})
		}
	}
	stored, err := a.loc.FindAll(ctx, wanted)
	if err != nil {
		a.d.Fail(w, r, what, err)
		return
	}
	for _, k := range wanted {
		if _, ok := stored[k]; !ok {
			uncounted = append(uncounted, k.RepositoryID)
		}
	}
	newest, err := a.loc.Newest(ctx, uncounted)
	if err != nil {
		a.d.Fail(w, r, what, err)
		return
	}

	rows, err := a.d.Queries().ListRepositoryNames(ctx)
	if err != nil {
		a.d.Fail(w, r, what, err)
		return
	}
	nameOf := map[string]*string{}
	for _, row := range rows {
		nameOf[row.ID] = &row.Name
	}

	out := locListResponse{Entries: []locEntry{}}
	for _, t := range tips {
		if t.sha == "" && !t.unreadable {
			out.Entries = append(out.Entries, locEntry{t.id, nameOf[t.id], nil, empty, []loc.LanguageLoc{}})
			continue
		}
		status, sha := counted, t.sha
		payload, ok := stored[loc.Key{RepositoryID: t.id, CommitSHA: t.sha}]
		if !ok {
			older, ok := newest[t.id]
			switch {
			case t.unreadable && !ok:
				out.Entries = append(out.Entries, locEntry{t.id, nameOf[t.id], nil, unreadable, []loc.LanguageLoc{}})
				continue
			case t.unreadable:
				status = unreadable
			default:
				a.indexer.Enqueue(t.id, t.sha)
				if !ok {
					out.Entries = append(out.Entries, locEntry{t.id, nameOf[t.id], &sha, pending, []loc.LanguageLoc{}})
					continue
				}
				status = stale
			}
			sha, payload = older.CommitSHA, older.Payload
		}
		var summary loc.Summary
		if err := json.Unmarshal([]byte(payload), &summary); err != nil {
			a.d.Fail(w, r, what, err)
			return
		}
		if summary.Languages == nil {
			summary.Languages = []loc.LanguageLoc{}
		}
		out.Entries = append(out.Entries, locEntry{t.id, nameOf[t.id], &sha, status, summary.Languages})
	}
	slices.SortFunc(out.Entries, func(x, y locEntry) int { return strings.Compare(x.RepositoryID, y.RepositoryID) })
	send(w, http.StatusOK, out)
}
