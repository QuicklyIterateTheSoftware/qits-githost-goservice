// Package browse is the browser's read API under /githost/api: the
// repository catalogue, one repository's branches and tags, its tree, its
// files as JSON or raw bytes, its lines of code, and its history: commits,
// changes, diffs and the submodules a change moves.
//
// Addressing is the storage id. A 404 body says what is absent:
// {"error": "no-such-repository" | "no-such-rev" | "no-such-path"}.
// A read this API cannot make is a 500, never an empty answer or a 404.
package browse

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/loc"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
)

// The error codes of a 404.
const (
	noSuchRepository = "no-such-repository"
	noSuchRev        = "no-such-rev"
	noSuchPath       = "no-such-path"
)

type api struct {
	d       *app.Deps
	loc     *loc.Store
	indexer *loc.Indexer
}

// Register adds the browse routes. It also makes the line counter hear of
// every push, so a branch tip is counted before anyone asks.
func Register(mux app.Mux, d *app.Deps) {
	store := &loc.Store{Deps: d}
	a := &api{d: d, loc: store, indexer: &loc.Indexer{Repos: d.Repos, Store: store, Log: d.Log}}
	if d.Announcer != nil {
		d.Announcer.Listeners = append(d.Announcer.Listeners, a.indexer)
	}

	// The catalogue is open to everyone: it answers ids only.
	mux.HandleFunc("GET /githost/api/repositories", a.catalogue)

	browse := d.Auth.Require(access.BrowseRoles...)
	routes := map[string]http.HandlerFunc{
		"GET /githost/api/repositories/{repoId}":      a.describe,
		"GET /githost/api/repositories/{repoId}/tags": a.tags,
		"GET /githost/api/repositories/{repoId}/tree": a.tree,
		"GET /githost/api/repositories/{repoId}/file": a.file,
		"GET /githost/api/repositories/{repoId}/raw":  a.raw,
		"GET /githost/api/repositories/{repoId}/loc":  a.repositoryLoc,
		"GET /githost/api/loc":                        a.locList,
		// The history reads (history.go, submodule.go): qits-projects'
		// repository reads, with qits:system admitted as on every API.
		"GET /githost/api/repositories/{repoId}/branches":                            a.branches,
		"GET /githost/api/repositories/{repoId}/commits":                             a.commits,
		"GET /githost/api/repositories/{repoId}/commits/{commitHash}/changes":        a.changes,
		"GET /githost/api/repositories/{repoId}/commits/{commitHash}/diff":           a.diff,
		"GET /githost/api/repositories/{repoId}/commits/{commitHash}/submodule":      a.submoduleChanges,
		"GET /githost/api/repositories/{repoId}/commits/{commitHash}/submodule/diff": a.submoduleDiff,
		"GET /githost/api/repositories/{repoId}/commit-subjects":                     a.commitSubjects,
		// Which commit added each API operation to a pact file (qits-3721).
		"GET /githost/api/repositories/{repoId}/introductions": a.introductions,
	}
	for pattern, h := range routes {
		mux.Handle(pattern, browse(h))
	}
}

type errorBody struct {
	Error string `json:"error"`
}

// send writes v as JSON. HTML characters stay as they are, as Jackson
// writes them.
func send(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func badRequest(w http.ResponseWriter, msg string) {
	send(w, http.StatusBadRequest, errorBody{msg})
}

func notFound(w http.ResponseWriter, code string) {
	send(w, http.StatusNotFound, errorBody{code})
}

// opened is a request's repository and the rev it reads, both checked.
type opened struct {
	repo *gitrepo.Repo
	// rev is the rev as asked, or the default branch when none was.
	rev string
	// asked is the rev query parameter as spelled, maybe empty.
	asked string
}

// open checks the repository id and the rev query parameter, and opens the
// repository. It answers the request itself and returns nil when it cannot
// go on.
func (a *api) open(w http.ResponseWriter, r *http.Request, what string) *opened {
	id := r.PathValue("repoId")
	if !gitrepo.ValidID(id) {
		badRequest(w, "repoId must match "+gitrepo.IDPattern)
		return nil
	}
	rev := r.URL.Query().Get("rev")
	if rev != "" && !server.ValidRev(rev) {
		badRequest(w, "rev must match "+server.RevPattern)
		return nil
	}
	return a.openRev(w, r, id, rev, what)
}

func (a *api) openRev(w http.ResponseWriter, r *http.Request, id, rev, what string) *opened {
	repo := a.bare(w, r, id, what)
	if repo == nil {
		return nil
	}
	o := &opened{repo: repo, rev: rev, asked: rev}
	if rev == "" {
		branch, err := defaultBranch(r.Context(), repo)
		if err != nil {
			a.d.Fail(w, r, what, err)
			return nil
		}
		o.rev = branch
	}
	return o
}

// bare opens repository id. It answers the request and returns nil when there
// is none (404) or its directory cannot be read (500).
func (a *api) bare(w http.ResponseWriter, r *http.Request, id, what string) *gitrepo.Repo {
	repo, err := a.d.Repos.Open(id)
	switch {
	case err != nil:
		a.d.Fail(w, r, what, err)
	case repo == nil:
		notFound(w, noSuchRepository)
	}
	return repo
}

// commit resolves the opened rev to its commit. It answers no-such-rev
// itself and returns "" when the rev names no commit.
func (a *api) commit(w http.ResponseWriter, r *http.Request, o *opened, what string) string {
	if o.rev == "" {
		notFound(w, noSuchRev)
		return ""
	}
	sha, ok, err := o.repo.ResolveCommit(r.Context(), o.rev)
	if err != nil {
		a.d.Fail(w, r, what, err)
		return ""
	}
	if !ok {
		notFound(w, noSuchRev)
		return ""
	}
	return sha
}

// defaultBranch is the branch HEAD names, without refs/heads/. A detached
// HEAD answers its sha and an unreadable one "", as JGit's getFullBranch.
func defaultBranch(ctx context.Context, repo *gitrepo.Repo) (string, error) {
	ref, err := repo.HeadRef(ctx)
	if err == nil {
		return strings.TrimPrefix(ref, "refs/heads/"), nil
	}
	if gitrepo.ExitCode(err) != 1 {
		return "", err
	}
	sha, _, err := repo.Resolve(ctx, "HEAD")
	return sha, err
}
