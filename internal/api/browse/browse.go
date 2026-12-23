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
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/loc"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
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

	plain := apicall.Options{PlainHTML: true}
	gate := d.Gate(roles)
	apigen.RegisterRepositoriesResource(mux, a, gate, d.Failed, plain)
	apigen.RegisterRepositoryBrowseResource(mux, a, gate, d.Failed, plain)
	apigen.RegisterRepositoryHistoryResource(mux, a, gate, d.Failed, plain)
	apigen.RegisterLocListResource(mux, a, gate, d.Failed, plain)
}

// roles are who may call the operations.
var roles = map[apicall.Operation][]string{
	// The catalogue is open to everyone: it answers ids only.
	apigen.OpListRepositories: nil,

	apigen.OpGetRepository:     access.BrowseRoles,
	apigen.OpListTags:          access.BrowseRoles,
	apigen.OpGetRepositoryTree: access.BrowseRoles,
	apigen.OpGetRepositoryFile: access.BrowseRoles,
	apigen.OpGetRaw:            access.BrowseRoles,
	apigen.OpGetLoc:            access.BrowseRoles,
	apigen.OpListLoc:           access.BrowseRoles,
	// The history reads (history.go, submodule.go): qits-projects'
	// repository reads, with qits:system admitted as on every API.
	apigen.OpListRepositoryBranches: access.BrowseRoles,
	apigen.OpListBranchCommits:      access.BrowseRoles,
	apigen.OpListCommitChanges:      access.BrowseRoles,
	apigen.OpGetCommitFileDiff:      access.BrowseRoles,
	apigen.OpGetSubmoduleChanges:    access.BrowseRoles,
	apigen.OpGetSubmoduleFileDiff:   access.BrowseRoles,
	apigen.OpMeasureCommitSubjects:  access.BrowseRoles,
	// Which commit added each API operation to a pact file (qits-3721).
	apigen.OpFindIntroductions: access.BrowseRoles,
}

// The shapes of the API, as docs/openapi.yml has them.
type (
	errorBody = apigen.ErrorBody
)

// refusal is an answer other than the asked one: an errorBody.
type refusal struct {
	status int
	code   string
}

func (r *refusal) Error() string { return r.code }

func badRequest(msg string) error { return &refusal{http.StatusBadRequest, msg} }

func notFound(code string) error { return &refusal{http.StatusNotFound, code} }

// refusals are an operation's answers for the statuses a refusal may have. One of another status
// is a fault: docs/openapi.yml has to name it first.
type refusals[A any] map[int]func(errorBody) A

func (rs refusals[A]) of(answer A, err error) (A, error) {
	var r *refusal
	if errors.As(err, &r) && rs[r.status] != nil {
		return rs[r.status](errorBody{Error: r.code}), nil
	}
	return answer, err
}

// send writes v as JSON for the operations that write their answers themselves, as the generated
// ones are written.
func send(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// failed answers err for such an operation.
func (a *api) failed(w http.ResponseWriter, r *http.Request, err error) {
	var refused *refusal
	if errors.As(err, &refused) {
		send(w, refused.status, errorBody{Error: refused.code})
		return
	}
	a.d.Failed(r, err)
	w.WriteHeader(http.StatusInternalServerError)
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
// repository. What it refuses is a refusal.
func (a *api) open(ctx context.Context, id, rev, what string) (*opened, error) {
	if !gitrepo.ValidID(id) {
		return nil, badRequest("repoId must match " + gitrepo.IDPattern)
	}
	if rev != "" && !server.ValidRev(rev) {
		return nil, badRequest("rev must match " + server.RevPattern)
	}
	return a.openRev(ctx, id, rev, what)
}

func (a *api) openRev(ctx context.Context, id, rev, what string) (*opened, error) {
	repo, err := a.bare(id, what)
	if err != nil {
		return nil, err
	}
	o := &opened{repo: repo, rev: rev, asked: rev}
	if rev == "" {
		branch, err := defaultBranch(ctx, repo)
		if err != nil {
			return nil, app.Fault(what, err)
		}
		o.rev = branch
	}
	return o, nil
}

// bare opens repository id: a 404 when there is none, a fault when its
// directory cannot be read.
func (a *api) bare(id, what string) (*gitrepo.Repo, error) {
	repo, err := a.d.Repos.Open(id)
	switch {
	case err != nil:
		return nil, app.Fault(what, err)
	case repo == nil:
		return nil, notFound(noSuchRepository)
	}
	return repo, nil
}

// commit resolves the opened rev to its commit; one that names none is
// no-such-rev.
func (a *api) commit(ctx context.Context, o *opened, what string) (string, error) {
	if o.rev == "" {
		return "", notFound(noSuchRev)
	}
	sha, ok, err := o.repo.ResolveCommit(ctx, o.rev)
	if err != nil {
		return "", app.Fault(what, err)
	}
	if !ok {
		return "", notFound(noSuchRev)
	}
	return sha, nil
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
