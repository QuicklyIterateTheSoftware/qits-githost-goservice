package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/archive"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
	"qits.wohlben.eu/qits-githost-goservice/internal/transport"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// CommitSHAHeader names the commit a content read resolved.
const CommitSHAHeader = "Git-Commit-Sha"

// The limits of the content reads and the lifecycle bodies, as the Java
// githost's.
const (
	MaxBlobBytes       = 8 << 20
	maxPathLength      = 1024
	lifecycleBodyLimit = 4096
	namesBodyLimit     = 64 << 10
	maxProjectIDLength = 64
	maxNameLength      = 255
)

// RevPattern is what a rev in a content read must match.
const RevPattern = "[A-Za-z0-9][A-Za-z0-9._/-]{0,254}"

var revPattern = regexp.MustCompile("^" + RevPattern + "$")

// ValidRev reports a rev the content reads accept.
func ValidRev(rev string) bool { return !strings.Contains(rev, "..") && revPattern.MatchString(rev) }

// ValidPath reports a repository-relative path: no leading slash, no empty,
// "." or ".." segment, no control character. The empty path is the root.
func ValidPath(path string) bool {
	if len(path) > maxPathLength {
		return false
	}
	if path == "" {
		return true
	}
	if strings.HasPrefix(path, "/") {
		return false
	}
	for _, c := range path {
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

// gitHandler serves /git and everything under it.
type gitHandler struct {
	d       *app.Deps
	backend *transport.Backend
}

// opened is a repository plus the address it was reached by.
type opened struct {
	repo    *gitrepo.Repo
	address events.Address
	// fault is why the repository's directory cannot be read; repo is nil
	// then. It is answered only after reach, so that a token bound to
	// another repository learns nothing of it.
	fault error
}

func (g *gitHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	segs, ok := segments(r.URL.EscapedPath(), "/git")
	if !ok {
		http.NotFound(w, r)
		return
	}
	m := r.Method
	n := len(segs)
	// A token bound to one repository reaches only that repository's git
	// transport and content reads; the storage scheme's list, lifecycle and
	// names are refused to it, as is every path that is no route.
	caller := access.From(r.Context())
	_, bound := caller.BoundRepository()
	// A read-only token (qits-idp's repo-read) fetches its one repository:
	// no push, not even the advertisement of one, and nothing at all
	// without a repository claim. Decided before any name is resolved, so
	// the refusal tells nothing about the repository.
	if caller.IsReadOnly() {
		last := ""
		if n > 0 {
			last = segs[n-1]
		}
		switch {
		case !bound:
			g.refuse(w, r, "", "a read-only token with no repository claim")
			return
		case last == transport.ReceivePack || r.URL.Query().Get("service") == transport.ReceivePack ||
			m != http.MethodGet && m != http.MethodHead && !(m == http.MethodPost && last == transport.UploadPack):
			g.refuseWrite(w, r)
			return
		}
	}
	switch {
	case bound && (n == 0 || n == 1 || n == 2 && segs[1] == "names"):
		g.refuse(w, r, "", "the storage scheme's list, lifecycle and names")
		return
	case n == 0:
		if m == http.MethodGet {
			g.guarded(w, r, false, g.list)
			return
		}
	case n == 3 && segs[1] == "info" && segs[2] == "refs" && m == http.MethodGet:
		g.guarded(w, r, false, func(w http.ResponseWriter, r *http.Request) { g.smart(w, r, g.byID(segs[0]), transport.InfoRefs) })
		return
	case n == 2 && (segs[1] == transport.UploadPack || segs[1] == transport.ReceivePack) && m == http.MethodPost:
		g.guarded(w, r, false, func(w http.ResponseWriter, r *http.Request) { g.smart(w, r, g.byID(segs[0]), segs[1]) })
		return
	case n == 1:
		id := unescape(segs[0])
		switch m {
		case http.MethodPut:
			g.guarded(w, r, false, func(w http.ResponseWriter, r *http.Request) { g.create(w, r, id) })
			return
		case http.MethodGet:
			g.guarded(w, r, false, func(w http.ResponseWriter, r *http.Request) { g.describe(w, r, id) })
			return
		case http.MethodHead:
			g.guarded(w, r, false, func(w http.ResponseWriter, r *http.Request) { g.head(w, r, id) })
			return
		case http.MethodDelete:
			g.guarded(w, r, false, func(w http.ResponseWriter, r *http.Request) { g.delete(w, r, id) })
			return
		}
	case n == 2 && segs[1] == "names" && (m == http.MethodPut || m == http.MethodGet):
		id := unescape(segs[0])
		g.guarded(w, r, false, func(w http.ResponseWriter, r *http.Request) {
			if m == http.MethodPut {
				g.putNames(w, r, id)
			} else {
				g.getNames(w, r, id)
			}
		})
		return
	}
	if m == http.MethodGet && g.content(w, r, segs) {
		return
	}
	switch {
	case n == 4 && segs[2] == "info" && segs[3] == "refs" && m == http.MethodGet:
		g.named(w, r, segs, transport.InfoRefs)
		return
	case n == 3 && (segs[2] == transport.UploadPack || segs[2] == transport.ReceivePack) && m == http.MethodPost:
		g.named(w, r, segs, segs[2])
		return
	}
	if bound {
		g.refuse(w, r, "", "no route")
		return
	}
	http.NotFound(w, r)
}

// refuse answers a token bound to one repository with the scope refusal,
// and logs who was refused what: the token's subject and claims, the path
// and the repository it reached (empty when none), never the token itself.
func (g *gitHandler) refuse(w http.ResponseWriter, r *http.Request, reached, why string) {
	id := access.From(r.Context())
	claimed, _ := id.Payload[access.RepositoryClaim].(string)
	project, _ := id.Payload[access.ProjectClaim].(string)
	g.d.Log.Info("git request refused to a token bound to one repository",
		"subject", id.Subject(), "claimedRepository", claimed, "claimedProject", project,
		"method", r.Method, "path", r.URL.Path, "repository", reached, "reason", why)
	app.Text(w, http.StatusForbidden, access.ScopeRefusal)
}

// refuseWrite answers a read-only token's push (or any other write) with
// 403, and logs who was refused, never the token itself.
func (g *gitHandler) refuseWrite(w http.ResponseWriter, r *http.Request) {
	id := access.From(r.Context())
	claimed, _ := id.Payload[access.RepositoryClaim].(string)
	project, _ := id.Payload[access.ProjectClaim].(string)
	g.d.Log.Info("git write refused to a read-only token",
		"subject", id.Subject(), "claimedRepository", claimed, "claimedProject", project,
		"method", r.Method, "path", r.URL.Path)
	app.Text(w, http.StatusForbidden, access.ReadOnlyRefusal)
}

// reach reports whether the caller may reach o, and answers the request
// when not. A token not bound to a repository passes, o nil included (the
// caller answers 404). A bound token passes only for its own repository in a
// project it covers (app.Deps.Reaches); anything else, a name or id that
// leads nowhere included, is the same 403, so the refusal tells nothing
// about another repository.
func (g *gitHandler) reach(w http.ResponseWriter, r *http.Request, o *opened) bool {
	id := access.From(r.Context())
	if _, bound := id.BoundRepository(); !bound {
		return true
	}
	if o == nil {
		g.refuse(w, r, "", "the name or id leads to no repository")
		return false
	}
	ok, err := g.d.Reaches(r.Context(), id, o.address.RepoID)
	if err != nil {
		g.d.Log.Warn("git request refused: the token's repository cannot be checked now", "path", r.URL.Path, "error", err)
		app.Text(w, http.StatusServiceUnavailable, "cannot check the token's repository now")
		return false
	}
	if !ok {
		g.refuse(w, r, o.address.RepoID, "not the claimed repository, a claim that names none, or a project the token does not cover")
	}
	return ok
}

// segments splits an escaped path below prefix into its escaped segments,
// dropping a trailing slash.
func segments(escaped, prefix string) ([]string, bool) {
	rest, ok := strings.CutPrefix(escaped, prefix)
	if !ok || (rest != "" && !strings.HasPrefix(rest, "/")) {
		return nil, false
	}
	rest = strings.Trim(rest, "/")
	if rest == "" {
		return nil, true
	}
	return strings.Split(rest, "/"), true
}

func unescape(s string) string {
	if u, err := url.PathUnescape(s); err == nil {
		return u
	}
	return s
}

// trimGit drops git's conventional .git suffix: an id or a name never ends
// in it, so it is a pure alias.
func trimGit(s string) string { return strings.TrimSuffix(s, ".git") }

// byID opens the repository at an id-addressed segment, or returns nil.
func (g *gitHandler) byID(seg string) *opened {
	id := trimGit(unescape(seg))
	repo, err := g.d.Repos.Open(id)
	if err == nil && repo == nil {
		return nil
	}
	return &opened{repo: repo, address: events.Address{RepoID: id}, fault: err}
}

// resolution is the outcome of a name lookup.
type resolution int

const (
	miss resolution = iota
	absent
	found
)

// byName resolves /git/<project>/<name>. A name the index holds but whose
// repository is gone is absent; a name it does not hold is a miss.
func (g *gitHandler) byName(r *http.Request, projectSeg, nameSeg string) (*opened, resolution, error) {
	project, name := unescape(projectSeg), trimGit(unescape(nameSeg))
	id, ok, err := g.d.Names.Resolve(r.Context(), project, name)
	if err != nil {
		return nil, miss, err
	}
	if !ok {
		return nil, miss, nil
	}
	repo, fault := g.d.Repos.Open(id)
	if fault == nil && repo == nil {
		return nil, absent, nil
	}
	return &opened{repo: repo, address: events.Address{RepoID: id, ProjectID: project, RepoName: name}, fault: fault}, found, nil
}

func (g *gitHandler) unavailable(w http.ResponseWriter, r *http.Request, err error) {
	g.d.Log.Warn("name-addressed request refused: the name lookup is unavailable", "path", r.URL.Path, "error", err)
	app.Text(w, http.StatusServiceUnavailable, "the repository name lookup is unavailable; this is not an answer about the name")
}

// named serves a smart-HTTP request on the public scheme.
func (g *gitHandler) named(w http.ResponseWriter, r *http.Request, segs []string, op string) {
	o, _, err := g.byName(r, segs[0], segs[1])
	if err != nil {
		g.unavailable(w, r, err)
		return
	}
	g.smart(w, r, o, op)
}

// smart runs git http-backend for one request.
func (g *gitHandler) smart(w http.ResponseWriter, r *http.Request, o *opened, op string) {
	if !g.reach(w, r, o) {
		return
	}
	if o == nil {
		http.NotFound(w, r)
		return
	}
	if o.fault != nil {
		g.d.Fail(w, r, "git-"+op, o.fault)
		return
	}
	id := access.From(r.Context())
	var push *transport.Push
	if op == transport.ReceivePack || (op == transport.InfoRefs && r.URL.Query().Get("service") == transport.ReceivePack) {
		push = g.push(r, o.repo, refrules.ScopeOf(id.Credential()))
	}
	g.serve(w, r, o, op, push, id.Subject())
}

func (g *gitHandler) push(r *http.Request, repo *gitrepo.Repo, scope refrules.Scope) *transport.Push {
	p := &transport.Push{Scope: scope}
	if g.d.ProtectsDefaultBranch(r.Context(), repo.ID) {
		if ref, err := repo.HeadRef(r.Context()); err == nil && strings.HasPrefix(ref, "refs/heads/") {
			p.ProtectedRef = ref
		}
	}
	return p
}

func (g *gitHandler) serve(w http.ResponseWriter, r *http.Request, o *opened, op string, push *transport.Push, user string) {
	if push != nil && op == transport.ReceivePack {
		push.Name = o.address.RepoName
		// The push's record goes to disk before git runs, and the events are
		// delivered or in the outbox before the response ends; a crash or a
		// failed read in between is replayed later (Recover).
		rec := Record{
			RepoID: o.repo.ID, ProjectID: o.address.ProjectID, RepoName: o.address.RepoName,
			Causation: httpx.From(r.Context()).CausationID, OnBehalfOf: httpx.From(r.Context()).OnBehalfOf, At: time.Now().UTC(),
		}
		raw, err := json.Marshal(rec)
		if err != nil {
			g.d.Fail(w, r, "push-record", err)
			return
		}
		push.Record = raw
		push.Announce = func(got transport.Received) error {
			// The refs have moved, also when the caller has left.
			return rec.announce(context.WithoutCancel(r.Context()), g.d, o.repo, got)
		}
	}
	if _, err := g.backend.Serve(w, r, o.repo, op, push, user); err != nil {
		g.d.Log.Error("git request failed", "repository", o.repo.ID, "operation", op, "error", err)
	}
}

// guarded runs next when the id-addressed scheme is open to the caller:
// qits:system (owner ruling: it may use every API), the storage client's
// self-role, and the content readers for the two content reads. Otherwise it
// fails closed: config.Load refuses to start without a storage client, and
// should one still be empty here the scheme is refused to everyone else.
// (The Java githost leaves the scheme open when its key is unset.)
func (g *gitHandler) guarded(w http.ResponseWriter, r *http.Request, contentRead bool, next http.HandlerFunc) {
	id := access.From(r.Context())
	if id.HasRole(access.MachineRole) {
		next(w, r)
		return
	}
	client := g.d.Config.StorageClient
	if client == "" {
		app.Text(w, http.StatusForbidden, "/git/<repoId> is qits-githost's internal storage scheme, and no storage client is configured. Clone from /git/<projectId>/<repoName>.")
		return
	}
	if id.HasRole(access.ClientRolePrefix + client) {
		next(w, r)
		return
	}
	if contentRead && id.HasAny(g.d.Config.ContentReaders) {
		next(w, r)
		return
	}
	app.Text(w, http.StatusForbidden, "/git/<repoId> is qits-githost's internal storage scheme and is served only to "+
		access.ClientRolePrefix+client+". Clone from /git/<projectId>/<repoName>.")
}

type repositoryList struct {
	Repositories []string `json:"repositories"`
	// Unreadable are those of Repositories whose directory cannot be read;
	// left out when there are none.
	Unreadable []string `json:"unreadable,omitempty"`
}

func (g *gitHandler) list(w http.ResponseWriter, r *http.Request) {
	ids, unreadable, err := g.d.ListRepositories()
	if err != nil {
		g.d.Fail(w, r, "git-list", err)
		return
	}
	out := repositoryList{Repositories: append([]string{}, ids...)}
	for _, id := range ids {
		if unreadable[id] != nil {
			out.Unreadable = append(out.Unreadable, id)
		}
	}
	app.JSON(w, http.StatusOK, out)
}

type repositoryBody struct {
	DefaultBranch string `json:"defaultBranch"`
}

func (g *gitHandler) respondRepository(w http.ResponseWriter, r *http.Request, status int, id string) {
	repo, err := g.d.Repos.Open(id)
	if err != nil {
		g.d.Fail(w, r, "git-lifecycle", err)
		return
	}
	if repo == nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	branch, err := repo.DefaultBranch(r.Context())
	if err != nil {
		g.d.Fail(w, r, "git-lifecycle", err)
		return
	}
	app.JSON(w, status, repositoryBody{DefaultBranch: branch})
}

func badID(w http.ResponseWriter) {
	app.Text(w, http.StatusBadRequest, "repo id must match "+gitrepo.IDPattern)
}

func (g *gitHandler) create(w http.ResponseWriter, r *http.Request, id string) {
	if !gitrepo.ValidID(id) {
		badID(w)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, lifecycleBodyLimit+1))
	var req struct {
		DefaultBranch *string `json:"defaultBranch"`
	}
	if len(body) > lifecycleBodyLimit || json.Unmarshal(body, &req) != nil || req.DefaultBranch == nil || !validBranch(*req.DefaultBranch) {
		app.Text(w, http.StatusBadRequest, `defaultBranch must be a non-blank branch name with no leading dash, no "..", and no whitespace`)
		return
	}
	_, err := g.d.Repos.Create(r.Context(), id, *req.DefaultBranch)
	switch {
	case err == nil:
		g.respondRepository(w, r, http.StatusCreated, id)
	case errors.Is(err, gitrepo.ErrExists):
		g.respondRepository(w, r, http.StatusOK, id)
	default:
		g.d.Fail(w, r, "git-create", err)
	}
}

func validBranch(name string) bool {
	return strings.TrimSpace(name) != "" && !strings.HasPrefix(name, "-") && !strings.Contains(name, "..") &&
		!strings.ContainsFunc(name, func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' || r == '\r' || r == '\f' || r == '\v' })
}

func (g *gitHandler) describe(w http.ResponseWriter, r *http.Request, id string) {
	if !gitrepo.ValidID(id) {
		badID(w)
		return
	}
	g.respondRepository(w, r, http.StatusOK, id)
}

func (g *gitHandler) head(w http.ResponseWriter, r *http.Request, id string) {
	if !gitrepo.ValidID(id) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if g.exists(w, r, id, "git-lifecycle") {
		w.WriteHeader(http.StatusOK)
	}
}

// exists reports whether repository id is on disk. It answers the request
// when it is not (404) or cannot be read (500).
func (g *gitHandler) exists(w http.ResponseWriter, r *http.Request, id, what string) bool {
	there, err := g.d.Repos.Exists(id)
	switch {
	case err != nil:
		g.d.Fail(w, r, what, err)
	case !there:
		w.WriteHeader(http.StatusNotFound)
	}
	return there
}

func (g *gitHandler) delete(w http.ResponseWriter, r *http.Request, id string) {
	if !gitrepo.ValidID(id) {
		badID(w)
		return
	}
	gone, err := g.d.Repos.Delete(id)
	if err != nil {
		g.d.Fail(w, r, "git-delete", err)
		return
	}
	if !gone {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	// The repository is gone, and asking again answers 404: the names go now,
	// also when the caller has left.
	ctx, done := app.Cleanup(r.Context())
	defer done()
	if err := g.d.Names.Purge(ctx, id); err != nil {
		g.d.Log.Error("deleted a repository but could not forget its names", "repository", id, "error", err)
	}
	w.WriteHeader(http.StatusNoContent)
}

type namesBody struct {
	ProjectSlug *string  `json:"projectSlug"`
	Names       []string `json:"names"`
	Revision    int64    `json:"revision"`
	Applied     *bool    `json:"applied,omitempty"`
}

func body(s names.State) namesBody {
	return namesBody{ProjectSlug: s.ProjectSlug, Names: s.Names, Revision: s.Revision}
}

func (g *gitHandler) putNames(w http.ResponseWriter, r *http.Request, id string) {
	if !gitrepo.ValidID(id) {
		badID(w)
		return
	}
	raw, _ := io.ReadAll(io.LimitReader(r.Body, namesBodyLimit+1))
	st, err := readStatement(raw)
	if err != nil {
		app.Text(w, http.StatusBadRequest, err.Error())
		return
	}
	if !g.exists(w, r, id, "git-names") {
		return
	}
	if err := archive.NewRenameCheck(g.d).Statement(r.Context(), id, st.projectID, st.names, st.revision); err != nil {
		g.d.Answer(w, r, archive.Refused("check a rename", err))
		return
	}
	state, applied, err := g.d.Names.Apply(r.Context(), id, st.projectID, st.projectSlug, st.names, st.revision)
	if err != nil {
		g.d.Fail(w, r, "git-names", err)
		return
	}
	b := body(state)
	b.Applied = &applied
	app.JSON(w, http.StatusOK, b)
}

func (g *gitHandler) getNames(w http.ResponseWriter, r *http.Request, id string) {
	if !gitrepo.ValidID(id) {
		badID(w)
		return
	}
	if !g.exists(w, r, id, "git-names") {
		return
	}
	state, err := g.d.Names.Of(r.Context(), id)
	if err != nil {
		g.d.Fail(w, r, "git-names", err)
		return
	}
	app.JSON(w, http.StatusOK, body(state))
}

type statement struct {
	projectID, projectSlug string
	names                  []string
	revision               int64
}

var errObject = errors.New("the body must be a JSON object")

func readStatement(raw []byte) (statement, error) {
	if len(raw) == 0 || len(raw) > namesBodyLimit {
		return statement{}, errObject
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil || root == nil {
		return statement{}, errObject
	}
	var st statement
	var err error
	if st.projectID, err = text(root, "projectId", maxProjectIDLength); err != nil {
		return st, err
	}
	if st.projectSlug, err = text(root, "projectSlug", maxNameLength); err != nil {
		return st, err
	}
	var list []json.RawMessage
	if json.Unmarshal(root["names"], &list) != nil || list == nil {
		return st, errors.New("names must be an array of repository names")
	}
	st.names = []string{}
	for _, item := range list {
		var name string
		if json.Unmarshal(item, &name) != nil || !validName(name) {
			return st, errors.New("every name must be a non-blank string of at most 255 characters, with no '/', no whitespace, and not ending in .git")
		}
		st.names = append(st.names, name)
	}
	var revision json.Number
	dec := json.NewDecoder(strings.NewReader(string(root["revision"])))
	dec.UseNumber()
	if dec.Decode(&revision) != nil {
		return st, errors.New("revision must be an integer >= 0")
	}
	if st.revision, err = revision.Int64(); err != nil || st.revision < 0 {
		return st, errors.New("revision must be an integer >= 0")
	}
	return st, nil
}

func text(root map[string]json.RawMessage, field string, max int) (string, error) {
	var v string
	if json.Unmarshal(root[field], &v) != nil || strings.TrimSpace(v) == "" || len([]rune(v)) > max {
		return "", errors.New(field + " must be a non-blank string of at most " + itoa(max) + " characters")
	}
	return v, nil
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func validName(name string) bool { return names.Valid(name) }

// bootstrapHandler serves /bootstrap-git/<repoId>/..., the cold boot's
// short-lived ingress: an opaque capability whose hash, repository, ref
// pattern and deadline come from the seed environment.
type bootstrapHandler struct {
	g *gitHandler
}

// BootstrapHeader carries the bootstrap capability.
const BootstrapHeader = "X-Qits-Bootstrap-Git-Capability"

func (b *bootstrapHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	segs, ok := segments(r.URL.EscapedPath(), "/bootstrap-git")
	if !ok || len(segs) < 2 {
		http.NotFound(w, r)
		return
	}
	op := ""
	switch {
	case len(segs) == 3 && segs[1] == "info" && segs[2] == "refs" && r.Method == http.MethodGet:
		op = transport.InfoRefs
	case len(segs) == 2 && (segs[1] == transport.UploadPack || segs[1] == transport.ReceivePack) && r.Method == http.MethodPost:
		op = segs[1]
	default:
		http.NotFound(w, r)
		return
	}
	cfg := b.g.d.Config.Bootstrap
	id := trimGit(unescape(segs[0]))
	if !permits(cfg.SecretHash, cfg.Repository, cfg.ExpiresAt, r.Header.Get(BootstrapHeader), id) {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	o := b.g.byID(segs[0])
	if o == nil {
		http.NotFound(w, r)
		return
	}
	var push *transport.Push
	if op == transport.ReceivePack || r.URL.Query().Get("service") == transport.ReceivePack {
		push = b.g.push(r, o.repo, refrules.External(cfg.RefPattern))
	}
	b.g.serve(w, r, o, op, push, "bootstrap")
}

func permits(secretHash, repository string, expires time.Time, capability, id string) bool {
	if capability == "" || id != repository || time.Now().After(expires) {
		return false
	}
	sum := sha256.Sum256([]byte(capability))
	return subtle.ConstantTimeCompare([]byte(secretHash), []byte(hex.EncodeToString(sum[:]))) == 1
}
