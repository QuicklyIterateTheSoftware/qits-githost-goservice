package app_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// The repository's own override wins; without one, or when it cannot be
// read, the platform switch answers.
func TestProtectsDefaultBranch(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	var logs bytes.Buffer
	d := &app.Deps{DB: pool, Config: config.Config{ProtectDefaultBranch: true}, Log: slog.New(slog.NewTextHandler(&logs, nil))}
	if _, err := pool.Exec(ctx, "insert into repository_protection (repository_id, protect_default_branch, updated_at) values ('off', false, now())"); err != nil {
		t.Fatal(err)
	}
	if d.ProtectsDefaultBranch(ctx, "off") {
		t.Fatal("the override was ignored")
	}
	if !d.ProtectsDefaultBranch(ctx, "other") {
		t.Fatal("no override did not fall back to the switch")
	}
	if logs.Len() != 0 {
		t.Fatalf("a missing override was logged: %s", logs.String())
	}
	pool.Close()
	if !d.ProtectsDefaultBranch(ctx, "off") {
		t.Fatal("an unreadable override did not fall back to the switch")
	}
	if !strings.Contains(logs.String(), "could not read the protection override") {
		t.Fatalf("log %q", logs.String())
	}
}

func TestResponses(t *testing.T) {
	w := httptest.NewRecorder()
	app.JSON(w, http.StatusCreated, map[string]int{"a": 1})
	if w.Code != http.StatusCreated || w.Header().Get("Content-Type") != "application/json" || w.Body.String() != "{\"a\":1}\n" {
		t.Fatalf("json: %d %q", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	app.Text(w, http.StatusConflict, "taken")
	if w.Code != http.StatusConflict || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain") || w.Body.String() != "taken" {
		t.Fatalf("text: %d %q", w.Code, w.Body)
	}
	var logs bytes.Buffer
	d := &app.Deps{Log: slog.New(slog.NewTextHandler(&logs, nil))}
	w = httptest.NewRecorder()
	d.Fail(w, httptest.NewRequest(http.MethodGet, "/", nil), "count lines", errors.New("disk gone"))
	if w.Code != http.StatusInternalServerError || w.Body.Len() != 0 {
		t.Fatalf("fail: %d %q", w.Code, w.Body)
	}
	if !strings.Contains(logs.String(), "count lines failed") || !strings.Contains(logs.String(), "disk gone") {
		t.Fatalf("log %q", logs.String())
	}
}

// Documented leaves the hidden routes out and registers the rest.
func TestDocumented(t *testing.T) {
	mux := http.NewServeMux()
	d := app.Documented(mux, "GET /hidden")
	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }
	d.HandleFunc("GET /hidden", ok)
	d.Handle("GET /hidden", http.HandlerFunc(ok))
	d.HandleFunc("GET /shown", ok)
	d.Handle("GET /also", http.HandlerFunc(ok))
	for path, want := range map[string]int{"/hidden": http.StatusNotFound, "/shown": http.StatusTeapot, "/also": http.StatusTeapot} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != want {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}
}

// A token without the repository claim reaches every repository. A bound
// one reaches its own repository only, in a project its claim covers by id
// or slug; a repository with no project is covered by no claim.
func TestReaches(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	index := &names.Index{DB: pool}
	d := &app.Deps{DB: pool, Names: index}
	const (
		repo     = "0193a1c2-7b4e-7f00-8a1b-2c3d4e5f6a7b"
		other    = "0193a1c2-7b4e-7f00-8a1b-2c3d4e5f6a7c"
		nameless = "0193a1c2-7b4e-7f00-8a1b-2c3d4e5f6a7d"
	)
	if _, _, err := index.Apply(ctx, repo, "p-id", "p-slug", []string{"r"}, 1); err != nil {
		t.Fatal(err)
	}
	identity := func(claims map[string]any) *access.Identity {
		return &access.Identity{Claims: &auth.Claims{}, Payload: claims}
	}
	for _, c := range []struct {
		name   string
		claims map[string]any
		repo   string
		want   bool
	}{
		{"unbound", map[string]any{}, other, true},
		{"by project id", map[string]any{"repository": repo, "project": "p-id"}, repo, true},
		{"by project slug", map[string]any{"repository": repo, "project": "p-slug"}, repo, true},
		{"every project", map[string]any{"repository": repo, "project": "*"}, repo, true},
		{"another project", map[string]any{"repository": repo, "project": "q"}, repo, false},
		{"no project", map[string]any{"repository": repo}, repo, false},
		{"another repository", map[string]any{"repository": repo, "project": "*"}, other, false},
		{"malformed", map[string]any{"repository": "*", "project": "*"}, repo, false},
		{"no project in the index", map[string]any{"repository": nameless, "project": "*"}, nameless, false},
	} {
		got, err := d.Reaches(ctx, identity(c.claims), c.repo)
		if err != nil || got != c.want {
			t.Errorf("%s: %v %v", c.name, got, err)
		}
	}
	pool.Close()
	if _, err := d.Reaches(ctx, identity(map[string]any{"repository": repo, "project": "*"}), repo); err == nil {
		t.Fatal("an unreadable index answered")
	}
}

// A request its caller cancelled is no fault of the service, whatever wraps the
// cancellation; a call beneath that was cancelled while the caller waits is one
// (qits-4800).
func TestFailLevels(t *testing.T) {
	cases := []struct {
		name  string
		left  bool
		err   error
		level string
	}{
		{"the caller left", true, context.Canceled, "level=DEBUG"},
		{"the caller left, wrapped", true, fmt.Errorf("x: %w", context.Canceled), "level=DEBUG"},
		{"the caller left, git", true, &gitrepo.Error{Args: []string{"log"}, Code: -1, Err: context.Canceled}, "level=DEBUG"},
		{"cancelled beneath, the caller waits", false, context.Canceled, "level=ERROR"},
		{"cancelled git, the caller waits", false, &gitrepo.Error{Args: []string{"log"}, Code: -1, Err: context.Canceled}, "level=ERROR"},
		{"deadline", false, context.DeadlineExceeded, "level=ERROR"},
		{"deadline beneath, then the caller left", true, context.DeadlineExceeded, "level=ERROR"},
		{"other", false, errors.New("boom"), "level=ERROR"},
		{"other, and the caller left", true, errors.New("boom"), "level=ERROR"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var logs bytes.Buffer
			d := &app.Deps{Log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
			ctx, leave := context.WithCancel(context.Background())
			defer leave()
			if c.left {
				leave()
			}
			w := httptest.NewRecorder()
			d.Fail(w, httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil), "read", c.err)
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("status %d", w.Code)
			}
			if !strings.Contains(logs.String(), c.level) {
				t.Fatalf("want %s, log %q", c.level, logs.String())
			}
		})
	}
}

func TestACleanupOutlivesTheCaller(t *testing.T) {
	ctx, leave := context.WithCancel(context.Background())
	clean, done := app.Cleanup(ctx)
	defer done()
	leave()
	if _, bounded := clean.Deadline(); clean.Err() != nil || !bounded {
		t.Fatalf("err %v, bounded %v", clean.Err(), bounded)
	}
}
