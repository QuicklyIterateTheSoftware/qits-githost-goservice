// Package ingress puts what the platform edge did in front of the service,
// for when callers reach it without the edge (qits-3260): the credential
// gate (qits-integrations-golib auth.Normalizer) and CORS. TLS and 421 are
// tlsserve's, in main.
//
// It is on only when the deployer hands the service a certificate
// (`tls: wildcard`). Without one, Wrap returns the handler unchanged: the
// service behaves exactly as before.
package ingress

import (
	"encoding/base64"
	"net/http"
	"path"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/cors"
)

// HealthPaths are the deployer's probes and the service's other paths under
// /githost/q. The gate lets them through with no credential, on an exact
// match.
var HealthPaths = []string{
	"/githost/q/health",
	"/githost/q/health/live",
	"/githost/q/health/ready",
	"/githost/q/health/started",
}

// OpenPaths are the other exact paths that answer without a credential
// today, and so must after the gate too:
//   - /githost/q/openapi: the API document.
//   - /githost/api/repositories: the catalogue, which answers ids only.
//
// Exact paths, never prefixes: /githost/api/repositories/{id} needs a role.
var OpenPaths = []string{
	"/githost/q/openapi",
	"/githost/api/repositories",
}

// BootstrapPrefix is the cold boot's git ingress. It checks its own
// capability header (X-Qits-Bootstrap-Git-Capability) and has no idp
// credential, so it is served past the gate, which would refuse it and strip
// the header.
const BootstrapPrefix = "/bootstrap-git/"

// Options say what to put in front of the handler.
type Options struct {
	// Gate is the credential check; nil for none.
	Gate *auth.Normalizer
	// CORS turns on the edge's CORS rules for Domain.
	CORS bool
	// Domain is the platform domain; QITS_DOMAIN when empty.
	Domain string
}

// Wrap puts the gate and CORS in front of h:
//
//	CORS (preflight answered before the gate)
//	  -> /bootstrap-git/ straight to h
//	  -> Basic <user>:<JWT> becomes Bearer <JWT>
//	  -> the gate
//	  -> h
//
// h must read X-Qits-* headers only inside the gate (server.New wraps its
// mux in httpx.Middleware itself), so a header the gate strips is never
// read.
func Wrap(h http.Handler, o Options) http.Handler {
	out := h
	if o.Gate != nil {
		o.Gate.HealthPaths = append(append([]string{}, HealthPaths...), OpenPaths...)
		gated := o.Gate.Middleware(h)
		out = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if isBootstrap(r) {
				h.ServeHTTP(w, r)
				return
			}
			basicJWTAsBearer(r)
			gated.ServeHTTP(w, r)
		})
	}
	if o.CORS {
		out = cors.Middleware(o.Domain)(out)
	}
	return out
}

// isBootstrap: a clean path under /bootstrap-git/. An unclean one (a dot
// segment, an encoded character) goes through the gate like any other.
func isBootstrap(r *http.Request) bool {
	p := r.URL.Path
	return r.URL.RawPath == "" && strings.HasPrefix(p, BootstrapPrefix) && path.Clean(p) == p
}

// basicJWTAsBearer keeps a form this service accepted before the gate
// (internal/access): HTTP Basic with a JWT as the password and any user
// name. The gate reads a JWT password only with the user oauth2, and would
// spend any other user as a client id at idp, which refuses it. A password
// that is not JWT-shaped (three dot-separated parts) is left alone.
func basicJWTAsBearer(r *http.Request) {
	scheme, value, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "basic") {
		return
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil {
		return
	}
	user, password, ok := strings.Cut(string(raw), ":")
	if !ok || user == "oauth2" || strings.HasPrefix(password, auth.TokenPrefix) || strings.Count(password, ".") != 2 {
		return
	}
	r.Header.Set("Authorization", "Bearer "+password)
}
