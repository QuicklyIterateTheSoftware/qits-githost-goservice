// Package server is the service's HTTP surface: the git wire protocol and
// the content reads under /git, the REST API under /githost/api, and health
// under /githost/q.
package server

import (
	"net/http"

	"qits.wohlben.eu/qits-githost-goservice/docs"
	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/transport"
	"qits.wohlben.eu/qits-integrations-golib/apicall"
	"qits.wohlben.eu/qits-integrations-golib/apidocs"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// Routes registers a group of REST routes on the mux.
type Routes func(mux app.Mux, d *app.Deps)

// New builds the whole handler.
func New(d *app.Deps, backend *transport.Backend, probes *health.Registry, routes ...Routes) http.Handler {
	mux := http.NewServeMux()
	Register(mux, d, backend, probes, routes...)
	return httpx.Middleware(mux)
}

// Register registers every route of the service on mux: the git wire
// protocol and the content reads under /git, health and the OpenAPI document
// under /githost/q, and the REST route groups.
func Register(mux app.Mux, d *app.Deps, backend *transport.Backend, probes *health.Registry, routes ...Routes) {
	git := d.Auth.RequireForGit(access.GitRoles...)(&gitHandler{d: d, backend: backend})
	apigen.RegisterDefault(mux, storage{git}, apicall.Open, d.Failed)
	mux.Handle("/git", git)
	mux.Handle("/git/", git)
	if d.Config.Bootstrap.Enabled {
		mux.Handle("/bootstrap-git/", &bootstrapHandler{g: &gitHandler{d: d, backend: backend}})
	}
	q := http.NewServeMux()
	probes.Register(q)
	// Where the Java githost served its document and the edge links the API docs.
	q.Handle("GET /q/openapi", apidocs.Handler(docs.OpenAPI))
	// SmallRye's startup probe. This handler is reachable only once main
	// has migrated both databases and run Recover, so being served is being
	// started.
	q.HandleFunc("GET /q/health/started", func(w http.ResponseWriter, _ *http.Request) {
		app.JSON(w, http.StatusOK, health.Response{Status: health.Up, Checks: []health.CheckResult{}})
	})
	mux.Handle("/githost/q/", http.StripPrefix("/githost", q))
	for _, register := range routes {
		register(mux, d)
	}
}

// storage serves the one operation of the Git addresses that is a route of its
// own. git asks who calls, and answers the list for GET /git.
type storage struct{ git http.Handler }

func (s storage) ListGitRepositories(w http.ResponseWriter, r *http.Request) { s.git.ServeHTTP(w, r) }
