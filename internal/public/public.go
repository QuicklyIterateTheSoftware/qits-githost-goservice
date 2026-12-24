// Package public is what qits-githost-goservice answers to the internet, on
// two hosts side by side: at qits-public,
// https://public.qits.<QITS_DOMAIN>/githost/public (qits-3758, declared in
// .config/qits/public.yml), and at the public ingress, on the public host of
// the project (qits-5008, .config/qits/endpoints.yml). It registers at both
// with qits-integrations-golib publicclaim.
//
// Every request here comes from the public internet, anonymous: publicclaim
// strips every credential before it reaches Handler. So Handler serves only
// these routes, never the service's own mux.
package public

import "net/http"

// Prefix is the claimed prefix, as public.yml declares it.
const Prefix = "/githost/public"

// Ping is the one path at the public ingress, as endpoints.yml declares it.
const Ping = Prefix + "/ping"

// Handler answers the public routes: GET and HEAD Prefix/ping with 204, and
// 404 for everything else under the prefix.
func Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+Ping, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusNoContent)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h, pattern := mux.Handler(r); pattern != "" {
			h.ServeHTTP(w, r)
			return
		}
		// Not the mux's 405 or redirects: a route the public side does not
		// serve is not there.
		http.NotFound(w, r)
	})
}
