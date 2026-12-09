package backups

import (
	"net/http"
	"net/url"
	"strings"

	"qits.wohlben.eu/qits-integrations-golib/cors"
)

// originAdmitted decides whether the upgrade's Origin may open the sign-in
// terminal (qits-3502):
//
//   - no Origin: a non-browser client, the qits CLI, as before;
//   - an Origin whose host is the request's own (the websocket library's
//     default rule, which this replaces);
//   - a page the platform's CORS rule admits: a private platform page,
//     https://qits.<QITS_DOMAIN> (the landing app) or
//     https://<app>.qits.<QITS_DOMAIN> with one label that is not public,
//     or a loopback page (the landing app under ng serve).
//
// Every other Origin is refused. The platform rule is not written here:
// platformPage asks qits-integrations-golib's cors package, so it stays the
// rule the gate applies to the qits.bearer subprotocol and CORS to every
// response.
func originAdmitted(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	if u, err := url.Parse(origin); err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host) {
		return true
	}
	return platformPage(origin)
}

// corsRule is the library's CORS middleware around nothing; QITS_DOMAIN is
// read on every call, as the gate reads it.
var corsRule = cors.Middleware("")(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))

// platformPage reports whether the CORS rule echoes origin, which it does
// for exactly the private platform pages and the loopback pages.
func platformPage(origin string) bool {
	w := headers{}
	corsRule.ServeHTTP(w, &http.Request{Method: http.MethodGet, URL: &url.URL{Path: "/"}, Header: http.Header{"Origin": {origin}}})
	return w.Header().Get(cors.AllowOrigin) == origin
}

// headers is a response that keeps only its header.
type headers http.Header

func (h headers) Header() http.Header       { return http.Header(h) }
func (headers) Write(b []byte) (int, error) { return len(b), nil }
func (headers) WriteHeader(int)             {}
