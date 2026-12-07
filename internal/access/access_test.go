package access_test

import (
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

func authenticator(t *testing.T) (*access.Authenticator, *testkit.Idp) {
	t.Helper()
	idp := testkit.NewIdp(t)
	return &access.Authenticator{Verifier: &auth.Validator{IdpURL: idp.URL}}, idp
}

func request(header string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	if header != "" {
		r.Header.Set("Authorization", header)
	}
	return r
}

func basic(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

func TestIdentifyReadsBearerAndBasic(t *testing.T) {
	a, idp := authenticator(t)
	tok := idp.Mint(t, []string{"qits:agent"}, map[string]any{"git_refs": []string{"refs/heads/x"}})
	for name, header := range map[string]string{
		"bearer":       "Bearer " + tok,
		"bearer lower": "bearer  " + tok + " ",
		"basic":        basic("x-token", tok),
	} {
		id, err := a.Identify(request(header))
		if err != nil || id == nil {
			t.Fatalf("%s: %v %v", name, id, err)
		}
		if id.Subject() != "test-subject" || !id.HasRole("qits:agent") || id.HasRole("qits:admin") {
			t.Fatalf("%s: %+v", name, id.Claims)
		}
		c := id.Credential()
		if len(c.Roles) != 1 || c.Claims["git_refs"] == nil {
			t.Fatalf("%s: credential %+v", name, c)
		}
	}
}

// A header that carries no bearer is no credential, not a refusal.
func TestIdentifyWithoutACredential(t *testing.T) {
	a, _ := authenticator(t)
	for _, header := range []string{
		"", "Bearer", "Bearer   ", "Digest abc", "Basic !!!not-base64",
		basic("user", "no-jwt"), "Basic " + base64.StdEncoding.EncodeToString([]byte("no-colon")),
	} {
		if id, err := a.Identify(request(header)); id != nil || err != nil {
			t.Errorf("%q: %v %v", header, id, err)
		}
	}
}

func TestIdentifyRefusesABadTokenAndReportsAnUnreachableIdp(t *testing.T) {
	a, _ := authenticator(t)
	_, err := a.Identify(request("Bearer a.b.c"))
	if !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("bad token: %v", err)
	}
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	gone := &access.Authenticator{Verifier: &auth.Validator{IdpURL: down.URL + "/idp"}}
	if _, err := gone.Identify(request("Bearer a.b.c")); !errors.Is(err, access.ErrUnavailable) {
		t.Fatalf("idp down: %v", err)
	}
}

// No identity has no subject, no roles and no credential.
func TestTheNilIdentity(t *testing.T) {
	var id *access.Identity
	if id.Subject() != "" || id.HasRole("qits:system") || id.HasAny([]string{"qits:system"}) || id.Credential() != nil {
		t.Fatal("a nil identity holds something")
	}
	if access.From(httptest.NewRequest(http.MethodGet, "/", nil).Context()) != nil {
		t.Fatal("an empty context has an identity")
	}
}

func TestRequireAnswersByRole(t *testing.T) {
	a, idp := authenticator(t)
	var seen *access.Identity
	h := a.Require("qits:agent")(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = access.From(r.Context())
		w.WriteHeader(http.StatusNoContent)
	}))
	serve := func(header string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, request(header))
		return w
	}
	if w := serve("Bearer " + idp.Mint(t, []string{"qits:agent"}, nil)); w.Code != http.StatusNoContent || seen == nil {
		t.Fatalf("role held: %d", w.Code)
	}
	if w := serve("Bearer " + idp.Mint(t, []string{auth.RoleSystem}, nil)); w.Code != http.StatusNoContent {
		t.Fatalf("qits:system: %d", w.Code)
	}
	if w := serve("Bearer " + idp.Mint(t, []string{"qits:admin"}, nil)); w.Code != http.StatusForbidden {
		t.Fatalf("wrong role: %d", w.Code)
	}
	for header, want := range map[string]string{"": "credential required", "Bearer a.b.c": "invalid credential"} {
		w := serve(header)
		if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), want) {
			t.Fatalf("%q: %d %q", header, w.Code, w.Body)
		}
		if got := w.Header().Values("WWW-Authenticate"); len(got) != 2 {
			t.Fatalf("%q: challenge %v", header, got)
		}
	}

	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	gone := &access.Authenticator{Verifier: &auth.Validator{IdpURL: down.URL + "/idp"}}
	w := httptest.NewRecorder()
	gone.Require("qits:agent")(http.NotFoundHandler()).ServeHTTP(w, request("Bearer a.b.c"))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("idp down: %d", w.Code)
	}
}

// A desk is qits:desk without a wider role, and its project claim covers its
// own project, or every project with "*".
func TestDeskIsBoundToItsProject(t *testing.T) {
	a, idp := authenticator(t)
	identify := func(roles []string, claims map[string]any) *access.Identity {
		id, err := a.Identify(request("Bearer " + idp.Mint(t, roles, claims)))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	desk := identify([]string{"qits:desk", "qits:desk-admin"}, map[string]any{"project": "p1"})
	if !desk.IsDesk() || !desk.CoversProject("p1") || desk.CoversProject("p2") || desk.CoversProject("") {
		t.Fatal("a desk of p1")
	}
	if !identify([]string{"qits:desk"}, map[string]any{"project": "*"}).CoversProject("p2") {
		t.Fatal("a desk of every project")
	}
	if identify([]string{"qits:desk"}, nil).CoversProject("p1") {
		t.Fatal("a desk with no project claim covers none")
	}
	for _, wider := range []string{"qits:admin", "qits:admin-agent", "qits:system"} {
		if identify([]string{"qits:desk", wider}, nil).IsDesk() {
			t.Fatalf("%s is no desk", wider)
		}
	}
	var none *access.Identity
	if none.IsDesk() || none.CoversProject("p1") {
		t.Fatal("no identity")
	}
}

// Behind httpx.Middleware, Require settles the call chain the middleware left
// anonymous (qits-3430): a plain service client keeps the origin and the
// on-behalf-of it stated, a person or an agent starts its own chain at the
// request's trace id on behalf of its own sub (qits-3442).
func TestRequireSettlesTheChain(t *testing.T) {
	a, idp := authenticator(t)
	const (
		traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
		stated  = "0af7651916cd43dd8448eb211c80319c"
	)
	var seen httpx.Incoming
	h := httpx.Middleware(a.Require(access.GitRoles...)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = httpx.From(r.Context())
		w.WriteHeader(http.StatusNoContent)
	})))
	cases := []struct {
		name           string
		roles          []string
		claims         map[string]any
		origin, behalf string
	}{
		{"plain service client", []string{auth.RoleSystem, "clients/prod-qits-ci"}, nil, stated, "alice"},
		{"person", []string{"qits:admin"}, map[string]any{"credential_type": "cli"}, traceID, "test-subject"},
		{"person with qits:system", []string{auth.RoleSystem}, map[string]any{"credential_type": "cli"}, traceID, "test-subject"},
		{"agent", []string{"qits:agent"}, map[string]any{"context_kind": "project-agent"}, traceID, "test-subject"},
		{"dyn- client", []string{auth.RoleSystem}, map[string]any{"sub": "dyn-0190d6b2"}, traceID, "dyn-0190d6b2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			seen = httpx.Incoming{}
			r := request("Bearer " + idp.Mint(t, tc.roles, tc.claims))
			r.Header.Set("traceparent", "00-"+traceID+"-00f067aa0ba902b7-01")
			r.Header.Set(httpx.HeaderOrigin, stated)
			r.Header.Set(httpx.HeaderOnBehalfOf, "alice")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != http.StatusNoContent {
				t.Fatalf("status %d", w.Code)
			}
			if seen.OriginTraceID != tc.origin || seen.OnBehalfOf != tc.behalf {
				t.Fatalf("chain (%q, %q), want (%q, %q)", seen.OriginTraceID, seen.OnBehalfOf, tc.origin, tc.behalf)
			}
		})
	}
}
