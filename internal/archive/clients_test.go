package archive_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/archive"
)

func TestDeploymentsClient(t *testing.T) {
	ctx := context.Background()
	if _, err := (&archive.DeploymentsClient{}).Check(ctx, "qits", "foo"); !errors.Is(err, archive.ErrUnconfigured) {
		t.Fatalf("unconfigured: %v", err)
	}
	var query string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		switch r.URL.Path {
		case "/deployments/api/repositories/active-repo/active":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"active": true,
				"applications": []map[string]string{
					{"applicationName": "qits-app", "environmentName": "dev", "status": "ACTIVE"},
				},
				"pendingRequests": []map[string]string{},
			})
		case "/deployments/api/repositories/bad-json/active":
			_, _ = w.Write([]byte(`{}`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	c := &archive.DeploymentsClient{URL: srv.URL, HTTP: srv.Client()}
	res, err := c.Check(ctx, "qits", "active-repo")
	if err != nil || !res.Active || len(res.Applications) != 1 || res.Applications[0].ApplicationName != "qits-app" {
		t.Fatalf("active: %+v %v", res, err)
	}
	if _, err := c.Check(ctx, "qits", "bad-json"); err == nil {
		t.Fatal("expected error for missing active boolean")
	}
	if _, err := c.Check(ctx, "qits", "fail"); err == nil {
		t.Fatal("expected error for 500")
	}
	if query != "project=qits" {
		t.Fatalf("the project is asked for: %q", query)
	}
	// A project whose slug is not known is not named: not with an empty value either, which is refused.
	if _, err := c.Check(ctx, "", "active-repo"); err != nil || query != "" {
		t.Fatalf("without a slug: %q %v", query, err)
	}
}

func TestReleaseClient(t *testing.T) {
	ctx := context.Background()
	if _, err := (&archive.ReleaseClient{}).ListRequests(ctx, "r1"); !errors.Is(err, archive.ErrUnconfigured) {
		t.Fatalf("unconfigured list: %v", err)
	}
	if _, err := (&archive.ReleaseClient{}).OpenRequest(ctx, "r1", "archive/a"); !errors.Is(err, archive.ErrUnconfigured) {
		t.Fatalf("unconfigured open: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/release/api/repositories/r1/release-requests" && r.URL.RawQuery == "state=all":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"requests": []map[string]any{
					{"id": "req-1", "qualifiedId": "qfoo-rr-1", "state": "PENDING"},
					{"id": "req-2", "qualifiedId": "qfoo-rr-2", "state": "FOLDED", "sources": []map[string]string{
						{"kind": "BRANCH", "name": "archive/foo"},
						{"kind": "VERSION", "name": "2026.1223.1"},
					}},
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/release/api/repositories/w1/release-requests":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["branch"] != "archive/foo" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"request": map[string]string{"id": "rr-9", "qualifiedId": "qqit-rr-9"},
			})
		default:
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer srv.Close()

	c := &archive.ReleaseClient{URL: srv.URL, HTTP: srv.Client()}
	list, err := c.ListRequests(ctx, "r1")
	if err != nil || len(list) != 2 || list[0].QualifiedID != "qfoo-rr-1" || len(list[0].Sources) != 0 {
		t.Fatalf("list: %+v %v", list, err)
	}
	wantSources := []archive.ReleaseRequestSource{{Kind: "BRANCH", Name: "archive/foo"}, {Kind: "VERSION", Name: "2026.1223.1"}}
	if list[1].State != "FOLDED" || !slices.Equal(list[1].Sources, wantSources) {
		t.Fatalf("list sources: %+v", list[1])
	}
	opened, err := c.OpenRequest(ctx, "w1", "archive/foo")
	if err != nil || opened.QualifiedID != "qqit-rr-9" {
		t.Fatalf("open: %+v %v", opened, err)
	}
}

func TestMaintenanceAndArtifactsClients(t *testing.T) {
	ctx := context.Background()
	if _, err := (&archive.MaintenanceClient{}).Check(ctx, "foo"); !errors.Is(err, archive.ErrUnconfigured) {
		t.Fatalf("unconfigured maintenance: %v", err)
	}
	if _, err := (&archive.ArtifactsClient{}).Purge(ctx, "app", "qits", "foo"); !errors.Is(err, archive.ErrUnconfigured) {
		t.Fatalf("unconfigured artifacts: %v", err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/maintenance/api/repositories/foo/archive-blockers":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"blocked": true,
				"blockers": []map[string]any{
					{"repository": "consumer-a", "pacts": true, "pins": []string{"g:a"}},
				},
			})
		case "/artifacts/api/applications/qits-foo/purge":
			raw, _ := io.ReadAll(r.Body)
			if string(raw) != `{"project":"qits","repositories":["foo"]}` {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"application": "qits-foo",
				"removed":     []map[string]string{{"name": "p1"}, {"name": "p2"}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	mc := &archive.MaintenanceClient{URL: srv.URL, HTTP: srv.Client()}
	res, err := mc.Check(ctx, "foo")
	if err != nil || !res.Blocked || len(res.Blockers) != 1 || res.Blockers[0].Repository != "consumer-a" {
		t.Fatalf("maintenance: %+v %v", res, err)
	}

	ac := &archive.ArtifactsClient{URL: srv.URL, HTTP: srv.Client()}
	if _, err := ac.Purge(ctx, "qits-foo", "", "foo"); err == nil {
		t.Fatal("purge without a project")
	}
	n, err := ac.Purge(ctx, "qits-foo", "qits", "foo")
	if err != nil || n != 2 {
		t.Fatalf("purge: %d %v", n, err)
	}
}

func TestGitHubTwinRenamer(t *testing.T) {
	ctx := context.Background()
	const secret = "ghp_superSecretToken123"
	credFile := filepath.Join(t.TempDir(), "git-credentials")
	if err := os.WriteFile(credFile, []byte("# comment\nhttps://x-access-token:"+secret+"@github.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		calls = append(calls, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/org/old-repo":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"archived_old-repo"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/org/already-done":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Path == "/repos/org/archived_already-done":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/org/missing":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	renamer := &archive.GitHubTwinRenamer{Credentials: credFile, APIBase: srv.URL, HTTP: srv.Client()}

	// Non-GitHub URL untouched.
	u, err := renamer.Rename(ctx, "", "https://gitlab.example.com/org/repo.git", "archived_repo")
	if err != nil || u != "https://gitlab.example.com/org/repo.git" || len(calls) != 0 {
		t.Fatalf("non-github: %q %v %v", u, err, calls)
	}

	// GitHub URL with .git suffix preserved.
	u, err = renamer.Rename(ctx, "", "https://github.com/org/old-repo.git", "archived_old-repo")
	if err != nil || u != "https://github.com/org/archived_old-repo.git" {
		t.Fatalf("with .git: %q %v", u, err)
	}

	// GitHub URL without .git suffix preserved.
	u, err = renamer.Rename(ctx, "", "https://github.com/org/old-repo", "archived_old-repo")
	if err != nil || u != "https://github.com/org/archived_old-repo" {
		t.Fatalf("without .git: %q %v", u, err)
	}

	// 404 on PATCH + 200 on probe -> idempotent success.
	u, err = renamer.Rename(ctx, "", "https://github.com/org/already-done.git", "archived_already-done")
	if err != nil || u != "https://github.com/org/archived_already-done.git" {
		t.Fatalf("idempotent probe: %q %v", u, err)
	}

	// 404 on PATCH + 404 on probe -> error (and never leaks token).
	_, err = renamer.Rename(ctx, "", "https://github.com/org/missing.git", "archived_missing")
	if err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("missing repo error: %v", err)
	}

	// Missing credential file -> error.
	noCreds := &archive.GitHubTwinRenamer{Credentials: filepath.Join(t.TempDir(), "absent"), APIBase: srv.URL, HTTP: srv.Client()}
	if _, err := noCreds.Rename(ctx, "", "https://github.com/org/old-repo.git", "archived_old-repo"); err == nil {
		t.Fatal("expected error when credential missing")
	}
}

func TestGitHubTwinRenamerViaEgressAndFallback(t *testing.T) {
	ctx := context.Background()
	const (
		projectID    = "0190a5b0-0000-7000-8000-0000000000aa"
		serviceToken = "service-oidc-token-for-egress"
		githubPAT    = "ghp_fallback_pat_token"
	)

	var egressCalls []string
	egressSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+serviceToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		egressCalls = append(egressCalls, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/project-"+projectID+"-github-api/repos/org/old-repo":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"archived_old-repo"}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/project-"+projectID+"-github-api/repos/org/already-done":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodGet && r.URL.Path == "/project-"+projectID+"-github-api/repos/org/archived_already-done":
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer egressSrv.Close()

	// No git-credentials file on disk; egress route handles rename & idempotent probe
	// using EgressToken over plain HTTP (matching http://<env>-qits-egress-goservice:8081).
	renamer := &archive.GitHubTwinRenamer{
		Credentials: filepath.Join(t.TempDir(), "does-not-exist"),
		HTTP:        egressSrv.Client(),
		EgressToken: func(context.Context) (string, error) { return serviceToken, nil },
		ResolveEgress: func(_ context.Context, pid, targetURL string) (string, bool) {
			if pid == projectID && strings.HasPrefix(targetURL, "https://api.github.com/") {
				return egressSrv.URL + "/project-" + pid + "-github-api" + strings.TrimPrefix(targetURL, "https://api.github.com"), true
			}
			return "", false
		},
	}

	u, err := renamer.Rename(ctx, projectID, "https://github.com/org/old-repo.git", "archived_old-repo")
	if err != nil || u != "https://github.com/org/archived_old-repo.git" {
		t.Fatalf("egress rename: %q %v", u, err)
	}
	u, err = renamer.Rename(ctx, projectID, "https://github.com/org/already-done.git", "archived_already-done")
	if err != nil || u != "https://github.com/org/archived_already-done.git" {
		t.Fatalf("egress idempotent probe: %q %v", u, err)
	}
	if len(egressCalls) != 3 {
		t.Fatalf("unexpected egress calls: %v", egressCalls)
	}

	// Fallback to git-credentials when ResolveEgress returns false.
	credFile := filepath.Join(t.TempDir(), "git-credentials")
	if err := os.WriteFile(credFile, []byte("https://x-access-token:"+githubPAT+"@github.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	directHit := false
	directSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+githubPAT {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPatch && r.URL.Path == "/repos/org/fallback-repo" {
			directHit = true
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer directSrv.Close()

	fallbackRenamer := &archive.GitHubTwinRenamer{
		Credentials: credFile,
		APIBase:     directSrv.URL,
		HTTP:        directSrv.Client(),
		EgressToken: func(context.Context) (string, error) { return serviceToken, nil },
		ResolveEgress: func(context.Context, string, string) (string, bool) {
			return "", false
		},
	}
	u, err = fallbackRenamer.Rename(ctx, projectID, "https://github.com/org/fallback-repo.git", "archived_fallback-repo")
	if err != nil || u != "https://github.com/org/archived_fallback-repo.git" || !directHit {
		t.Fatalf("fallback rename: u=%q err=%v directHit=%v", u, err, directHit)
	}
}

// A twin renamed on GitHub earlier answers 301 to /repositories/<id>; the PATCH
// is re-sent there with its body and token (qits-4196).
func TestGitHubTwinRenamerFollowsRedirect(t *testing.T) {
	ctx := context.Background()
	const secret = "ghp_redirectToken"
	credFile := filepath.Join(t.TempDir(), "git-credentials")
	if err := os.WriteFile(credFile, []byte("https://x-access-token:"+secret+"@github.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var calls []string
	var leaked bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked = true
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+secret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		calls = append(calls, r.Method+" "+r.URL.Path+" "+body["name"])
		switch r.URL.Path {
		case "/repos/org/old-name":
			w.Header().Set("Location", "http://"+r.Host+"/repositories/42")
			w.WriteHeader(http.StatusMovedPermanently)
		case "/repositories/42":
			if r.Method != http.MethodPatch {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/repos/org/relative":
			w.Header().Set("Location", "/repositories/42")
			w.WriteHeader(http.StatusTemporaryRedirect)
		case "/repos/org/elsewhere":
			w.Header().Set("Location", other.URL+"/repositories/42")
			w.WriteHeader(http.StatusMovedPermanently)
		case "/repos/org/loop":
			w.Header().Set("Location", "/repos/org/loop")
			w.WriteHeader(http.StatusPermanentRedirect)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	renamer := &archive.GitHubTwinRenamer{Credentials: credFile, APIBase: srv.URL, HTTP: srv.Client()}

	u, err := renamer.Rename(ctx, "", "https://github.com/org/old-name.git", "archived_old-name")
	if err != nil || u != "https://github.com/org/archived_old-name.git" {
		t.Fatalf("redirected rename: %q %v %v", u, err, calls)
	}
	want := []string{"PATCH /repos/org/old-name archived_old-name", "PATCH /repositories/42 archived_old-name"}
	if strings.Join(calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls: %v", calls)
	}
	if srv.Client().CheckRedirect != nil {
		t.Fatal("the shared client was mutated")
	}

	if _, err := renamer.Rename(ctx, "", "https://github.com/org/relative", "archived_relative"); err != nil {
		t.Fatalf("relative redirect: %v", err)
	}

	_, err = renamer.Rename(ctx, "", "https://github.com/org/elsewhere", "archived_elsewhere")
	if err == nil || !strings.Contains(err.Error(), "another host") || strings.Contains(err.Error(), secret) {
		t.Fatalf("cross-host redirect: %v", err)
	}
	if leaked {
		t.Fatal("the token reached another host")
	}

	if _, err := renamer.Rename(ctx, "", "https://github.com/org/loop", "archived_loop"); err == nil {
		t.Fatal("expected a redirect loop to fail")
	}
}

// Through the egress gateway, GitHub's absolute Location is mapped through the
// project's egress route and the PATCH re-sent to the gateway.
func TestGitHubTwinRenamerFollowsRedirectViaEgress(t *testing.T) {
	ctx := context.Background()
	const (
		projectID    = "0190a5b0-0000-7000-8000-0000000000bb"
		serviceToken = "service-oidc-token"
	)
	prefix := "/project-" + projectID + "-github-api"
	var calls []string
	egressSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+serviceToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		calls = append(calls, r.Method+" "+r.URL.Path+" "+body["name"])
		switch r.URL.Path {
		case prefix + "/repos/org/old-name":
			w.Header().Set("Location", "https://api.github.com/repositories/42")
			w.WriteHeader(http.StatusMovedPermanently)
		case prefix + "/repositories/42":
			w.WriteHeader(http.StatusOK)
		case prefix + "/repos/org/unrouted":
			w.Header().Set("Location", "https://api.github.com/unrouted/42")
			w.WriteHeader(http.StatusMovedPermanently)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer egressSrv.Close()
	renamer := &archive.GitHubTwinRenamer{
		Credentials: filepath.Join(t.TempDir(), "absent"),
		HTTP:        egressSrv.Client(),
		EgressToken: func(context.Context) (string, error) { return serviceToken, nil },
		ResolveEgress: func(_ context.Context, pid, targetURL string) (string, bool) {
			if pid != projectID || !strings.HasPrefix(targetURL, "https://api.github.com/") || strings.Contains(targetURL, "/unrouted/") {
				return "", false
			}
			return egressSrv.URL + prefix + strings.TrimPrefix(targetURL, "https://api.github.com"), true
		},
	}
	u, err := renamer.Rename(ctx, projectID, "https://github.com/org/old-name.git", "archived_old-name")
	if err != nil || u != "https://github.com/org/archived_old-name.git" {
		t.Fatalf("egress redirected rename: %q %v %v", u, err, calls)
	}
	want := []string{"PATCH " + prefix + "/repos/org/old-name archived_old-name", "PATCH " + prefix + "/repositories/42 archived_old-name"}
	if strings.Join(calls, "|") != strings.Join(want, "|") {
		t.Fatalf("calls: %v", calls)
	}
	if _, err := renamer.Rename(ctx, projectID, "https://github.com/org/unrouted", "archived_unrouted"); err == nil || !strings.Contains(err.Error(), "no egress route") {
		t.Fatalf("unrouted redirect: %v", err)
	}
}
