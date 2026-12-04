// Package server is the service's HTTP surface: the git wire protocol and
// the content reads under /git, the REST API under /githost/api, and health
// under /githost/q.
package server

import (
	"net/http"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/transport"
	"qits.wohlben.eu/qits-integrations-golib/health"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// Routes registers a group of REST routes on the mux.
type Routes func(mux *http.ServeMux, d *app.Deps)

// New builds the whole handler.
func New(d *app.Deps, backend *transport.Backend, probes *health.Registry, routes ...Routes) http.Handler {
	mux := http.NewServeMux()
	git := d.Auth.RequireOrSync(access.GitRoles...)(&gitHandler{d: d, backend: backend})
	mux.Handle("/git", git)
	mux.Handle("/git/", git)
	if d.Config.Bootstrap.Enabled {
		mux.Handle("/bootstrap-git/", &bootstrapHandler{g: &gitHandler{d: d, backend: backend}})
	}
	q := http.NewServeMux()
	probes.Register(q)
	mux.Handle("/githost/q/", http.StripPrefix("/githost", q))
	for _, register := range routes {
		register(mux, d)
	}
	return httpx.Middleware(mux)
}
