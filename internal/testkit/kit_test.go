package testkit

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// A minted bearer passes the platform's validator against the fake idp,
// with its roles and extra claims.
func TestMintedBearerPassesTheValidator(t *testing.T) {
	idp := NewIdp(t)
	raw := idp.Mint(t, []string{"qits:system"}, map[string]any{"sub": "someone", "credential_type": "agent"})
	claims, err := (&auth.Validator{IdpURL: idp.URL}).Validate(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	if !claims.HasRole("qits:system") || claims.Subject != "someone" || claims.CredentialType != "agent" {
		t.Fatalf("claims: %+v", claims)
	}
	other := NewIdp(t)
	if _, err := (&auth.Validator{IdpURL: other.URL}).Validate(context.Background(), raw); err == nil {
		t.Fatal("another idp accepted the bearer")
	}
}

// The bus records events and the cause of each, forgets them on Take, and
// stores nothing while it fails.
func TestBusRecordsTakesAndFails(t *testing.T) {
	type key struct{}
	bus := &Bus{Cause: func(ctx context.Context) string { s, _ := ctx.Value(key{}).(string); return s }}
	ctx := context.WithValue(context.Background(), key{}, "from-context")
	if id, err := bus.Publish(ctx, eventstream.Event{Name: "A"}); err != nil || id != "1" {
		t.Fatalf("first: %q %v", id, err)
	}
	if id, _ := bus.Publish(ctx, eventstream.Event{Name: "B", ParentID: "parent"}); id != "2" {
		t.Fatalf("second: %q", id)
	}
	if bus.Causes[0] != "from-context" || bus.Causes[1] != "parent" {
		t.Fatalf("causes: %v", bus.Causes)
	}
	if got := bus.Take(); len(got) != 2 || got[0].Name != "A" || got[1].Name != "B" {
		t.Fatalf("take: %v", got)
	}
	if len(bus.Take()) != 0 || len(bus.Causes) != 0 {
		t.Fatal("take did not forget")
	}
	bus.Fail = errors.New("down")
	if _, err := bus.Publish(ctx, eventstream.Event{Name: "C"}); !errors.Is(err, bus.Fail) {
		t.Fatalf("fail: %v", err)
	}
	if len(bus.Events) != 0 {
		t.Fatal("a failed publish was stored")
	}
	// No Cause function: the cause stays empty.
	plain := &Bus{}
	_, _ = plain.Publish(ctx, eventstream.Event{Name: "D"})
	if plain.Causes[0] != "" {
		t.Fatalf("cause: %q", plain.Causes[0])
	}
}

// Request sends the bearer and a JSON body; MustGit returns git's output.
func TestRequestSendsBearerAndBody(t *testing.T) {
	env := Start(t, Options{})
	var got http.Header
	var body string
	srv := &Env{URL: echo(t, &got, &body)}
	if res, _ := srv.Request(t, "POST", "/x", "tok", `{"a":1}`); res.StatusCode != 200 {
		t.Fatalf("status %d", res.StatusCode)
	}
	if got.Get("Authorization") != "Bearer tok" || got.Get("Content-Type") != "application/json" || body != `{"a":1}` {
		t.Fatalf("headers %v body %q", got, body)
	}
	if out := env.MustGit(t, t.TempDir(), "", "version"); !strings.HasPrefix(out, "git version") {
		t.Fatalf("git version: %q", out)
	}
}

// echo serves one handler that records the request's headers and body.
func echo(t *testing.T, headers *http.Header, body *string) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*headers = r.Header.Clone()
		raw, _ := io.ReadAll(r.Body)
		*body = string(raw)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// A commit on a parent keeps the parent's files, adds a gitlink, and names
// the parent.
func TestCommitOnAParentWithAGitlink(t *testing.T) {
	s, err := gitrepo.NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := s.Create(context.Background(), "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	root := Commit(t, repo, "", Text(map[string]string{"a": "a\n"}), nil, "root")
	pin := strings.Repeat("ab", 20)
	child := Commit(t, repo, root, Text(map[string]string{"b": "b\n"}), map[string]string{"sub": pin}, "child\n")
	entries, err := repo.List(context.Background(), child, true)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range entries {
		got[e.Path] = e.Mode + " " + e.Type
	}
	if got["a"] != "100644 blob" || got["b"] != "100644 blob" || got["sub"] != "160000 commit" || len(got) != 3 {
		t.Fatalf("tree: %v", got)
	}
	out, err := repo.Run(context.Background(), nil, "rev-parse", child+"^")
	if err != nil || strings.TrimSpace(string(out)) != root {
		t.Fatalf("parent: %q %v", out, err)
	}
	for _, e := range entries {
		if e.Path == "sub" && e.SHA != pin {
			t.Fatalf("gitlink at %s", e.SHA)
		}
	}
}
