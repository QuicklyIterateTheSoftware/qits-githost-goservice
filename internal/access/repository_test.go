package access_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

const (
	ownRepo   = "0193a1c2-7b4e-7f00-8a1b-2c3d4e5f6a7b"
	otherRepo = "0193a1c2-7b4e-7f00-8a1b-2c3d4e5f6a7c"
)

// The repository claim is one UUID as a string; anything else binds the
// token to no repository at all.
func TestTheRepositoryClaim(t *testing.T) {
	a, idp := authenticator(t)
	for name, c := range map[string]struct {
		claims map[string]any
		want   string
		bound  bool
	}{
		"absent":     {nil, "", false},
		"a uuid":     {map[string]any{"repository": ownRepo}, ownRepo, true},
		"upper case": {map[string]any{"repository": "0193A1C2-7B4E-7F00-8A1B-2C3D4E5F6A7B"}, ownRepo, true},
		"star":       {map[string]any{"repository": "*"}, "", true},
		"empty":      {map[string]any{"repository": ""}, "", true},
		"no uuid":    {map[string]any{"repository": "contract-service"}, "", true},
		"a list":     {map[string]any{"repository": []string{ownRepo}}, "", true},
		"a number":   {map[string]any{"repository": 7}, "", true},
		"null":       {map[string]any{"repository": nil}, "", true},
	} {
		id, err := a.Identify(request("Bearer " + idp.Mint(t, []string{"qits:ci-run"}, c.claims)))
		if err != nil {
			t.Fatal(err)
		}
		got, bound := id.BoundRepository()
		if got != c.want || bound != c.bound {
			t.Errorf("%s: %q %v", name, got, bound)
		}
		if names := id.NamesRepository(ownRepo); names != (!c.bound || c.want != "") {
			t.Errorf("%s: names its own repository %v", name, names)
		}
		if id.NamesRepository(otherRepo) == c.bound {
			t.Errorf("%s: names another repository", name)
		}
	}
	var none *access.Identity
	if _, bound := none.BoundRepository(); bound || !none.NamesRepository(ownRepo) {
		t.Fatal("no identity is bound to nothing")
	}
}

// Require admits a bound token only on a route naming its own repository as
// {repoId}, and only when Reach agrees.
func TestRequireKeepsABoundTokenToItsRepository(t *testing.T) {
	a, idp := authenticator(t)
	var serveMethod func(method, path, bearer string) (int, string)
	reach := func(ok bool, err error) access.Reach {
		return func(_ context.Context, id *access.Identity, repoID string) (bool, error) {
			if repoID != ownRepo || id == nil {
				t.Errorf("reach asked for %q", repoID)
			}
			return ok, err
		}
	}
	serve := func(path, bearer string) (int, string) {
		return serveMethod(http.MethodGet, path, bearer)
	}
	serveMethod = func(method, path, bearer string) (int, string) {
		mux := http.NewServeMux()
		ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
		mux.Handle("/r/{repoId}", a.Require("qits:agent")(ok))
		mux.Handle("GET /list", a.Require("qits:agent")(ok))
		mux.Handle("GET /git/", a.RequireForGit("qits:agent")(ok))
		r := httptest.NewRequest(method, path, nil)
		r.Header.Set("Authorization", "Bearer "+bearer)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	bound := idp.Mint(t, []string{"qits:agent"}, map[string]any{"repository": ownRepo, "project": "p1"})
	malformed := idp.Mint(t, []string{"qits:agent"}, map[string]any{"repository": "*", "project": "p1"})
	unbound := idp.Mint(t, []string{"qits:agent"}, nil)

	a.Reach = reach(true, nil)
	for _, c := range []struct {
		path, bearer string
		want         int
	}{
		{"/r/" + ownRepo, bound, http.StatusTeapot},
		{"/r/" + otherRepo, bound, http.StatusForbidden},
		{"/list", bound, http.StatusForbidden},
		{"/r/" + ownRepo, malformed, http.StatusForbidden},
		{"/list", malformed, http.StatusForbidden},
		// The git handler checks the claim itself.
		{"/git/p1/x", bound, http.StatusTeapot},
		// Without the claim, nothing changes.
		{"/r/" + otherRepo, unbound, http.StatusTeapot},
		{"/list", unbound, http.StatusTeapot},
	} {
		code, body := serve(c.path, c.bearer)
		if code != c.want {
			t.Errorf("%s: %d %s", c.path, code, body)
		}
		if code == http.StatusForbidden && body != access.ScopeRefusal+"\n" {
			t.Errorf("%s: refusal %q", c.path, body)
		}
	}

	// A write is refused to a bound token, even on its own repository; a
	// HEAD is a read.
	for method, want := range map[string]int{http.MethodPost: 403, http.MethodPut: 403, http.MethodDelete: 403, http.MethodPatch: 403, http.MethodHead: http.StatusTeapot} {
		if code, _ := serveMethod(method, "/r/"+ownRepo, bound); code != want {
			t.Errorf("%s: %d", method, code)
		}
		if code, _ := serveMethod(method, "/r/"+ownRepo, unbound); code != http.StatusTeapot {
			t.Errorf("unbound %s: %d", method, code)
		}
	}

	a.Reach = reach(false, nil)
	if code, _ := serve("/r/"+ownRepo, bound); code != http.StatusForbidden {
		t.Errorf("a project the token does not cover: %d", code)
	}
	a.Reach = reach(false, errors.New("down"))
	if code, _ := serve("/r/"+ownRepo, bound); code != http.StatusServiceUnavailable {
		t.Errorf("reach unavailable: %d", code)
	}
	a.Reach = nil
	if code, _ := serve("/r/"+ownRepo, bound); code != http.StatusForbidden {
		t.Errorf("no reach configured: %d", code)
	}
}

// A read-only token holds qits:git:read and no other role that opens /git
// (qits-3509); a wider role beside it is not read-only.
func TestIsReadOnly(t *testing.T) {
	for name, c := range map[string]struct {
		roles []string
		want  bool
	}{
		"git:read":            {[]string{access.ReadRole, "clients/tok-repo-read-x"}, true},
		"git:read and ci-run": {[]string{access.ReadRole, "qits:ci-run"}, false},
		"git:read and system": {[]string{access.ReadRole, "qits:system"}, false},
		"ci-run":              {[]string{"qits:ci-run"}, false},
		"no roles":            {nil, false},
	} {
		id := &access.Identity{Claims: &auth.Claims{Groups: c.roles}}
		if got := id.IsReadOnly(); got != c.want {
			t.Errorf("%s: IsReadOnly = %v, want %v", name, got, c.want)
		}
	}
	if !slices.Contains(access.GitRoles, access.ReadRole) {
		t.Errorf("GitRoles %v does not open /git to %s", access.GitRoles, access.ReadRole)
	}
}
