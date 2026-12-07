package ingress

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/auth"
)

func basic(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

// Only Basic with a JWT-shaped password and a user other than oauth2
// becomes a Bearer; every other form is left for the gate.
func TestBasicJWTAsBearer(t *testing.T) {
	for in, want := range map[string]string{
		basic("git", "h.p.s"):        "Bearer h.p.s",
		basic("oauth2", "h.p.s"):     basic("oauth2", "h.p.s"),
		basic("ci-client", "secret"): basic("ci-client", "secret"),
		basic("x", "qits_tok_a.b.c"): basic("x", "qits_tok_a.b.c"),
		"Bearer h.p.s":               "Bearer h.p.s",
		"Basic !!!":                  "Basic !!!",
		"Basic " + base64.StdEncoding.EncodeToString([]byte("no-colon")): "Basic " + base64.StdEncoding.EncodeToString([]byte("no-colon")),
		"": "",
	} {
		r := httptest.NewRequest("GET", "/git", nil)
		if in != "" {
			r.Header.Set("Authorization", in)
		}
		basicJWTAsBearer(r)
		if got := r.Header.Get("Authorization"); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

// Without a gate and CORS the handler is the service's own.
func TestWrapWithNothingIsTheHandler(t *testing.T) {
	h := http.NotFoundHandler()
	if got := Wrap(h, Options{}); got == nil {
		t.Fatal("nil handler")
	}
	rec := httptest.NewRecorder()
	r := httptest.NewRequest("OPTIONS", "/githost/api/repositories", nil)
	r.Header.Set("Origin", "https://projects.qits.example.test")
	r.Header.Set("Access-Control-Request-Method", "GET")
	Wrap(h, Options{}).ServeHTTP(rec, r)
	if rec.Code != http.StatusNotFound || rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("%d %v", rec.Code, rec.Header())
	}
}

// /bootstrap-git/ passes the gate on a clean path only.
func TestOnlyACleanBootstrapPathPassesTheGate(t *testing.T) {
	served := 0
	h := Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { served++ }),
		Options{Gate: &auth.Normalizer{Validator: &auth.Validator{IdpURL: "http://127.0.0.1:1/idp"}}})
	for path, passes := range map[string]bool{
		"/bootstrap-git/r/info/refs":     true,
		"/bootstrap-git/../git/r":        false,
		"/bootstrap-git/r%2F..%2Fx/info": false,
		"/bootstrap-gitx/r/info/refs":    false,
		"/git/r/info/refs":               false,
	} {
		served = 0
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if (served == 1) != passes {
			t.Errorf("%s: served %d, code %d", path, served, rec.Code)
		}
	}
}
