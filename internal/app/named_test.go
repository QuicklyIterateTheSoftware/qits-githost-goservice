package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

const (
	qitsID  = "00000000-0000-4000-8000-0000000000a1"
	otherID = "00000000-0000-4000-8000-0000000000a2"
	ciID    = "00000000-0000-4000-8000-000000000001"
	docsID  = "00000000-0000-4000-8000-000000000002"
	farID   = "00000000-0000-4000-8000-000000000003"
	bareID  = "00000000-0000-4000-8000-000000000004"
	// oldID is an id that is no UUID; a repository of qits has it as its name.
	oldID     = "old-repository"
	missingID = "00000000-0000-4000-8000-000000000009"
	routes    = "/githost/api/repositories/"
)

// startNamed serves routes that answer the {repoId} their handler reads.
func startNamed(t *testing.T) *testkit.Env {
	t.Helper()
	env := testkit.Start(t, testkit.Options{Routes: []server.Routes{func(mux app.Mux, d *app.Deps) {
		echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { app.Text(w, 200, r.PathValue("repoId")) })
		all := d.Auth.Require(access.AgentRole)
		mux.Handle("GET /githost/api/repositories/{repoId}/branches", all(echo))
		mux.Handle("DELETE /githost/api/repositories/{repoId}", d.Auth.Require(access.AdminRole)(echo))
		mux.Handle("GET /githost/api/repository-records/{repoId}", all(echo))
		mux.Handle("PUT /githost/api/repository-records/{repoId}", all(echo))
		mux.Handle("PUT /githost/api/repository-records/{repoId}/short-slug", all(echo))
	}}})
	for _, r := range []struct{ id, project, slug, name string }{
		{ciID, qitsID, "qits", "qits-ci-service"},
		{docsID, qitsID, "qits", oldID},
		{farID, otherID, "other", "qits-ci-service"},
		{oldID, otherID, "other", "far-app"},
	} {
		if _, err := env.Deps.Repos.Create(t.Context(), r.id, "main"); err != nil {
			t.Fatal(err)
		}
		rows := &repositories.Rows{DB: env.Deps.DB}
		if _, err := rows.Upsert(t.Context(), r.id, repositories.Input{ProjectID: r.project, ProjectSlug: r.slug,
			Name: &r.name, Names: []string{r.name}, NamesRevision: 1}); err != nil {
			t.Fatal(err)
		}
	}
	// It has names, and no row yet.
	if _, _, err := env.Deps.Names.Apply(t.Context(), bareID, qitsID, "qits", []string{"new-app"}, 1); err != nil {
		t.Fatal(err)
	}
	return env
}

func TestARepositoryIsNamedByItsNameOrItsID(t *testing.T) {
	env := startNamed(t)
	agent := env.Idp.Mint(t, []string{"qits:agent"}, nil)
	for _, c := range []struct {
		what, path string
		status     int
		want       string
	}{
		{"an id", ciID + "/branches", 200, ciID},
		{"an unknown id is the handler's to refuse", missingID + "/branches", 200, missingID},
		{"a name and its project's slug", "qits-ci-service/branches?project=qits", 200, ciID},
		{"a name and its project's id", "qits-ci-service/branches?project=" + otherID, 200, farID},
		{"a name only one project has", "far-app/branches", 200, oldID},
		{"a name of a repository without a row", "new-app/branches?project=qits", 200, bareID},
		{"an id and its project", ciID + "/branches?project=qits", 200, ciID},
		{"an id without a row and its project", bareID + "/branches?project=qits", 200, bareID},
		{"an id that is no UUID", oldID + "/branches", 200, oldID},
		{"an id that is no UUID, in its project", oldID + "/branches?project=other", 200, oldID},
		{"a name goes before an id in a project", oldID + "/branches?project=qits", 200, docsID},
		{"a name several projects have", "qits-ci-service/branches", 409, "other, qits"},
		{"an unknown name", "no-such-app/branches", 404, "no-such-app"},
		{"an unknown name in a project", "no-such-app/branches?project=qits", 404, "no-such-app"},
		{"an id of another project", farID + "/branches?project=qits", 404, farID},
		{"an unknown id in a project", missingID + "/branches?project=qits", 404, missingID},
		{"an unknown project", ciID + "/branches?project=nobody", 404, "nobody"},
		{"a project of no form", ciID + "/branches?project=a%2Fb%00", 404, "no-such-project"},
		{"a name of no form is the handler's to refuse", "a%20b/branches", 200, "a b"},
		{"a name of no form in a project", "a%00b/branches?project=qits", 404, "no-such-repository"},
	} {
		res, body := env.Request(t, "GET", routes+c.path, agent, "")
		if res.StatusCode != c.status || (c.status == 200 && body != c.want) || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s, want %d %s", c.what, res.StatusCode, body, c.status, c.want)
		}
		if c.status != 200 {
			var said struct{ Error, Detail string }
			if err := json.Unmarshal([]byte(body), &said); err != nil || said.Error == "" || said.Detail == "" {
				t.Errorf("%s: %q is no refusal", c.what, body)
			}
		}
	}
	// A row is read by the same names, and its short slug set.
	for _, c := range []struct {
		method, path string
		status       int
		want         string
	}{
		{"GET", ciID, 200, ciID},
		{"GET", "qits-ci-service?project=other", 200, farID},
		{"GET", "far-app", 200, oldID},
		{"GET", "qits-ci-service", 409, "ambiguous-repository"},
		{"GET", ciID + "?project=other", 404, "no-such-repository"},
		{"PUT", "qits-ci-service/short-slug?project=qits", 200, ciID},
		{"PUT", "qits-ci-service/short-slug", 409, "ambiguous-repository"},
	} {
		if res, body := env.Request(t, c.method, "/githost/api/repository-records/"+c.path, agent, ""); res.StatusCode != c.status || !strings.Contains(body, c.want) {
			t.Errorf("%s a record at %s: %d %s", c.method, c.path, res.StatusCode, body)
		}
	}
	// The write of a whole row takes the id as it is: the row may be new.
	if _, body := env.Request(t, "PUT", "/githost/api/repository-records/qits-ci-service", agent, ""); body != "qits-ci-service" {
		t.Errorf("a record: %s", body)
	}
}

// Whom the id does not let through, the name does not either.
func TestANameOpensNothingTheIDDoesNot(t *testing.T) {
	env := startNamed(t)
	agent := env.Idp.Mint(t, []string{"qits:agent"}, nil)
	for _, ref := range []string{ciID, "far-app", "no-such-app"} {
		if res, _ := env.Request(t, "DELETE", routes+ref, agent, ""); res.StatusCode != 403 {
			t.Errorf("%s without the role: %d", ref, res.StatusCode)
		}
		if res, _ := env.Request(t, "GET", routes+ref+"/branches", "", ""); res.StatusCode != 401 {
			t.Errorf("%s without a credential: %d", ref, res.StatusCode)
		}
	}
	bound := env.Idp.Mint(t, []string{"qits:agent"}, map[string]any{"project": "qits", "repository": ciID})
	if res, body := env.Request(t, "GET", routes+"qits-ci-service/branches?project=qits", bound, ""); res.StatusCode != 200 || body != ciID {
		t.Errorf("its own repository by name: %d %s", res.StatusCode, body)
	}
	// Every other name gets one answer, whether it leads somewhere or not.
	for _, path := range []string{
		farID + "/branches", "far-app/branches", "qits-ci-service/branches?project=other", oldID + "/branches?project=qits",
		"qits-ci-service/branches", "no-such-app/branches", "no-such-app/branches?project=qits", ciID + "/branches?project=nobody",
	} {
		if res, body := env.Request(t, "GET", routes+path, bound, ""); res.StatusCode != 403 || strings.TrimSpace(body) != access.ScopeRefusal {
			t.Errorf("%s: %d %s", path, res.StatusCode, body)
		}
	}
}

// An id needs no database; a name that cannot be looked up is a 503.
func TestNamesWhenTheDatabaseIsDown(t *testing.T) {
	env := startNamed(t)
	agent := env.Idp.Mint(t, []string{"qits:agent"}, nil)
	env.Deps.DB.(interface{ Close() }).Close()
	for path, status := range map[string]int{
		ciID + "/branches":                      200,
		"far-app/branches":                      503,
		"qits-ci-service/branches?project=qits": 503,
		ciID + "/branches?project=qits":         503,
	} {
		if res, body := env.Request(t, "GET", routes+path, agent, ""); res.StatusCode != status {
			t.Errorf("%s: %d %s", path, res.StatusCode, body)
		}
	}
}

// cancelledDB fails every read as cancelled.
type cancelledDB struct{ app.DB }

func (cancelledDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, context.Canceled
}

func (cancelledDB) QueryRow(context.Context, string, ...any) pgx.Row { return cancelledRow{} }

type cancelledRow struct{}

func (cancelledRow) Scan(...any) error { return context.Canceled }

// A look-up its caller cancelled is no fault; one cancelled beneath a caller
// who waits is, and is not kept silent (qits-4800).
func TestACancelledLookUpOfANameIsLogged(t *testing.T) {
	repos, err := gitrepo.NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	for level, left := range map[string]bool{"DEBUG": true, "ERROR": false} {
		var logs bytes.Buffer
		d := &app.Deps{Repos: repos, DB: cancelledDB{}, Log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
		ctx, leave := context.WithCancel(t.Context())
		defer leave()
		if left {
			leave()
		}
		r := httptest.NewRequestWithContext(ctx, "GET", routes+"far-app/branches", nil)
		r.Pattern = "GET " + routes + "{repoId}/branches"
		r.SetPathValue("repoId", "far-app")
		if err := d.ResolveRepository(r); !errors.Is(err, context.Canceled) {
			t.Fatalf("err %v", err)
		}
		if !strings.Contains(logs.String(), "level="+level) {
			t.Errorf("the caller left: %v, want %s: %q", left, level, &logs)
		}
	}
}
