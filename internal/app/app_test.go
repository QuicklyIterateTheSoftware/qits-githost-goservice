package app_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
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
	d.Fail(w, "count lines", errors.New("disk gone"))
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
