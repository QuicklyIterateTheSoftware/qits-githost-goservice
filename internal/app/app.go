// Package app holds what every handler of the service shares: the
// repositories on disk, the database, the name index, the authenticator and
// the event announcer. main builds one Deps; the tests build theirs.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/backup"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/maintenance"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/signin"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
	"qits.wohlben.eu/qits-githost-goservice/internal/workspaces"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// DB is the service's database: queries and transactions. *db.Pool of
// qits-integrations-golib is one.
type DB interface {
	store.DBTX
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Mux is what the routes register on. *http.ServeMux is one; so is the
// recorder the OpenAPI check (contracts.CheckOpenAPI) registers them on.
type Mux interface {
	Handle(pattern string, handler http.Handler)
	HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request))
}

// Deps is everything a handler may use.
type Deps struct {
	Config    config.Config
	Repos     *gitrepo.Store
	DB        DB
	Names     *names.Index
	Auth      *access.Authenticator
	Announcer *events.Announcer
	// Forge runs git against the outside forge with the stored credential.
	Forge *forge.Git
	// Egress resolves external URLs to qits-egress-goservice gateway routes declared
	// in each project wrapper's .config/qits/egress.yml. Nil when egress is not configured.
	Egress *forge.EgressResolver
	// Backups push repositories to their backup twins.
	Backups *backup.Service
	// SignIn runs the remote sign-in terminals.
	SignIn *signin.Sessions
	// RepackPause coordinates short-lived advisory leases pausing background repacks.
	RepackPause *maintenance.PauseManager
	// Workspaces answers what qits-workspaces holds on a branch; nil is
	// workspaces.Unknown, which tells nothing.
	Workspaces workspaces.Lookup
	// PeerHTTP sends authenticated machine-to-machine requests to peer platform
	// services (httpx.NewClient(tokens) in main).
	PeerHTTP *http.Client
	Log      *slog.Logger

	unreadable unreadableLog
}

// Queries returns the sqlc queries on the database.
func (d *Deps) Queries() *store.Queries { return store.New(d.DB) }

// ProtectsDefaultBranch is the seatbelt's answer for repoID: the
// repository's own override, else the platform switch. An unreadable
// override falls back to the switch, as in the Java githost.
func (d *Deps) ProtectsDefaultBranch(ctx context.Context, repoID string) bool {
	override, err := d.Queries().ProtectionOverride(ctx, repoID)
	if err == nil {
		return override
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		d.Log.Warn("could not read the protection override; using the platform default", "repository", repoID, "error", err)
	}
	return d.Config.ProtectDefaultBranch
}

// Reaches decides whether the caller may reach repository repoID
// (access.Reach). A token not bound to a repository reaches every
// repository its roles open. A bound one reaches only the repository its
// claim names, and only when its project claim covers that repository's
// project, by id or slug. A repository with no project in the name index
// is covered by no claim. An error means the name index could not be read.
func (d *Deps) Reaches(ctx context.Context, id *access.Identity, repoID string) (bool, error) {
	if _, bound := id.BoundRepository(); !bound {
		return true, nil
	}
	if !id.NamesRepository(repoID) {
		return false, nil
	}
	state, err := d.Names.Of(ctx, repoID)
	if err != nil {
		return false, err
	}
	return state.ProjectID != nil && id.CoversProject(*state.ProjectID) ||
		state.ProjectSlug != nil && id.CoversProject(*state.ProjectSlug), nil
}

// JSON writes v as a JSON response with status.
func JSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Text writes a plain-text response with status.
func Text(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(msg))
}

// Fail logs why r failed and answers 500.
func (d *Deps) Fail(w http.ResponseWriter, r *http.Request, what string, err error) {
	d.LogFailure(r.Context(), what+" failed", err)
	w.WriteHeader(http.StatusInternalServerError)
}

// LogFailure logs err, why a request or a part of it failed. ctx is the request's: at debug when its
// caller went away and err is that cancellation, else at error. A call beneath
// that was cancelled or timed out while the caller waits is an error
// (qits-4800).
func (d *Deps) LogFailure(ctx context.Context, msg string, err error, args ...any) {
	level := slog.LevelError
	if httpx.CallerGone((&http.Request{}).WithContext(ctx), err) {
		level = slog.LevelDebug
	}
	d.Log.Log(ctx, level, msg, append(args, "error", err)...)
}

// cleanupTimeout bounds a clean-up. It outlasts the patience of the database
// pool (db.Patience, 14 s).
const cleanupTimeout = 20 * time.Second

// Cleanup is the context for putting right what a request left half done: it
// does not end when the caller goes away, only after cleanupTimeout.
func Cleanup(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
}

// Documented is mux without the hidden routes: what the OpenAPI document
// holds. A route is hidden where the Java service leaves it out of its own
// document (a websocket, for one), as qits-workspaces-goservice does.
func Documented(mux Mux, hidden ...string) Mux {
	set := map[string]bool{}
	for _, p := range hidden {
		set[p] = true
	}
	return documented{mux, set}
}

type documented struct {
	Mux
	hidden map[string]bool
}

func (d documented) Handle(pattern string, h http.Handler) {
	if !d.hidden[pattern] {
		d.Mux.Handle(pattern, h)
	}
}

func (d documented) HandleFunc(pattern string, h func(http.ResponseWriter, *http.Request)) {
	if !d.hidden[pattern] {
		d.Mux.HandleFunc(pattern, h)
	}
}
