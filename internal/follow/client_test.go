package follow_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/follow"
)

// projects is a qits-projects that answers each path with its body, 404
// for any other, and records the requests.
func projects(t *testing.T, answers map[string]string) (*follow.ProjectsClient, *[]*http.Request) {
	var seen []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r)
		body, ok := answers[r.URL.EscapedPath()]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	// A trailing slash on the origin is dropped.
	return &follow.ProjectsClient{URL: srv.URL + "/", HTTP: srv.Client()}, &seen
}

func TestTheClientReadsProjectsAndRepositories(t *testing.T) {
	ctx := context.Background()
	c, seen := projects(t, map[string]string{
		"/projects/api/projects": `{"entries":[{"project":{"id":"p1","slug":"qits","name":"ignored"}},{"project":{"id":"p2","slug":"other"}}]}`,
		"/projects/api/projects/p%2F1/repositories": `{"entries":[{"declared":true,"repository":{"id":"r1","name":"a","projectId":"p/1",
			"lastBackup":{"outcome":"FAILED","at":"2026-12-07T10:00:00.5Z","detail":"d"}}}]}`,
		"/projects/api/projects/p2/repositories": `{"entries":[]}`,
	})
	list, err := c.Projects(ctx)
	if err != nil || len(list) != 2 || list[0] != (follow.Project{ID: "p1", Slug: "qits"}) || list[1].Slug != "other" {
		t.Fatalf("projects: %+v %v", list, err)
	}
	if a := (*seen)[0].Header.Get("Accept"); a != "application/json" || (*seen)[0].URL.Path != "/projects/api/projects" {
		t.Fatalf("request: %s %s", (*seen)[0].URL, a)
	}
	entries, err := c.Repositories(ctx, "p/1")
	if err != nil || len(entries) != 1 || !entries[0].Declared || entries[0].Repository.ID != "r1" ||
		*entries[0].Repository.Name != "a" || entries[0].Repository.LastBackup.At.Nanosecond() != 500_000_000 {
		t.Fatalf("repositories: %+v %v", entries, err)
	}
	if entries, err := c.Repositories(ctx, "p2"); err != nil || entries == nil || len(entries) != 0 {
		t.Fatalf("an empty list: %+v %v", entries, err)
	}
}

// Every answer the follow cannot trust is an error, so a reconcile changes
// no row on it.
func TestTheClientRefusesAnswersItCannotTrust(t *testing.T) {
	ctx := context.Background()
	for body, says := range map[string]string{
		`{"entries":[{"project":null}]}`:                    "no id or slug",
		`{"entries":[{"project":{"id":"p1"}}]}`:             "no id or slug",
		`{"entries":[{"project":{"id":"","slug":"qits"}}]}`: "no id or slug",
		`{"entries":[{"project":{"id":"p1","slug":5}}]}`:    "not the expected JSON",
		`<html>`: "not the expected JSON",
	} {
		c, _ := projects(t, map[string]string{"/projects/api/projects": body})
		if list, err := c.Projects(ctx); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v %v", body, list, err)
		}
	}
	c, _ := projects(t, map[string]string{"/projects/api/projects/p1/repositories": `{}`})
	if _, err := c.Repositories(ctx, "p1"); err == nil || !strings.Contains(err.Error(), "no entries") {
		t.Errorf("no entries: %v", err)
	}
	if _, err := c.Repositories(ctx, "p2"); err == nil || !strings.Contains(err.Error(), "answered 404") {
		t.Errorf("a 404: %v", err)
	}
}

// One project whose repositories cannot be read fails the whole reconcile:
// the rows of the projects that could be read are not written either.
func TestOneUnreadableProjectFailsTheReconcile(t *testing.T) {
	k := start(t)
	c, _ := projects(t, map[string]string{
		"/projects/api/projects":                 `{"entries":[{"project":{"id":"p1","slug":"a"}},{"project":{"id":"p2","slug":"b"}}]}`,
		"/projects/api/projects/p1/repositories": `{"entries":[{"declared":true,"repository":{"id":"` + repo1 + `","name":"a-ci-service","projectId":"p1"}}]}`,
	})
	if _, err := k.follower(c).Reconcile(context.Background()); err == nil || !strings.Contains(err.Error(), "answered 404") {
		t.Fatalf("%v", err)
	}
	if list, _ := k.rows.List(context.Background()); len(list) != 0 {
		t.Fatalf("%d rows written", len(list))
	}
}

func TestTheClientRefusesAnOversizedAnswer(t *testing.T) {
	big := `{"entries":[],"pad":"` + strings.Repeat("x", 16<<20) + `"}`
	c, _ := projects(t, map[string]string{"/projects/api/projects": big})
	if _, err := c.Projects(context.Background()); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("%v", err)
	}
}

// An answer cut short is an error, not the part that arrived.
func TestTheClientRefusesATruncatedAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write([]byte(`{"entries":[]}`))
	}))
	defer srv.Close()
	c := &follow.ProjectsClient{URL: srv.URL} // no client: the default one
	if _, err := c.Projects(context.Background()); err == nil || !strings.Contains(err.Error(), "could not be read") {
		t.Fatalf("%v", err)
	}
}

func TestTheClientReportsAnUnreachableOrMalformedAddress(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	c := &follow.ProjectsClient{URL: srv.URL}
	if _, err := c.Projects(context.Background()); err == nil || !strings.Contains(err.Error(), "could not be asked") {
		t.Fatalf("closed: %v", err)
	}
	c = &follow.ProjectsClient{URL: "http://bad host"}
	if _, err := c.Projects(context.Background()); err == nil {
		t.Fatal("a malformed address was asked")
	}
}
