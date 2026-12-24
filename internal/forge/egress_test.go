package forge_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func TestParseEgressConfig(t *testing.T) {
	raw := []byte(`
version: 1
routes:
  - name: github-agent
    target: https://api.github.com
    secret: GITHUB_READ
    inject: bearer
    methods: [GET, HEAD]
  - name: other-service
    target: https://github.com/Org
    for: application:qits-other-service
    methods: [GET, POST]
  - name: github-backup
    target: https://github.com/QuicklyIterateTheSoftware/
    for: application:qits-githost-goservice
    secret: GITHUB_BACKUP
    inject: basic
    methods: [GET, POST]
  - name: github-api
    target: https://api.github.com
    for: application:qits-githost-goservice
    secret: GITHUB_BACKUP
    inject: bearer
    methods: [GET, PATCH]
`)
	routes, err := forge.ParseEgressConfig(raw)
	if err != nil {
		t.Fatalf("ParseEgressConfig: %v", err)
	}
	if len(routes) != 2 {
		t.Fatalf("got %d routes, want 2: %+v", len(routes), routes)
	}
	if routes[0].Name != "github-backup" || routes[0].Target != "https://github.com/QuicklyIterateTheSoftware" {
		t.Fatalf("route[0] = %+v", routes[0])
	}
	if routes[1].Name != "github-api" || routes[1].Target != "https://api.github.com" {
		t.Fatalf("route[1] = %+v", routes[1])
	}

	for name, bad := range map[string]string{
		"invalid yaml":         ":::\n\t[",
		"missing version":      "routes: []\n",
		"unsupported version":  "version: 2\nroutes: []\n",
		"invalid route name":   "version: 1\nroutes:\n  - name: bad/name\n    target: https://github.com\n    for: application:qits-githost-goservice\n",
		"empty route name":     "version: 1\nroutes:\n  - name: ''\n    target: https://github.com\n    for: application:qits-githost-goservice\n",
		"invalid scheme":       "version: 1\nroutes:\n  - name: gh\n    target: ssh://github.com\n    for: application:qits-githost-goservice\n",
		"target with userinfo": "version: 1\nroutes:\n  - name: gh\n    target: https://u:p@github.com\n    for: application:qits-githost-goservice\n",
		"target with query":    "version: 1\nroutes:\n  - name: gh\n    target: https://github.com?x=1\n    for: application:qits-githost-goservice\n",
	} {
		if _, err := forge.ParseEgressConfig([]byte(bad)); err == nil {
			t.Errorf("%s: expected parse error", name)
		}
	}
}

func TestMatchEgressRoute(t *testing.T) {
	const (
		base      = "http://dev-qits-egress-goservice:8081/"
		projectID = "0190a5b0-0000-7000-8000-0000000000aa"
	)
	routes := []forge.EgressRoute{
		{Name: "agent-only", Target: "https://github.com/QuicklyIterateTheSoftware", For: ""},
		{Name: "github-root", Target: "https://github.com", For: forge.EgressApplicationPrincipal},
		{Name: "github-org", Target: "https://github.com/QuicklyIterateTheSoftware/", For: forge.EgressApplicationPrincipal},
		{Name: "github-api", Target: "https://api.github.com", For: forge.EgressApplicationPrincipal},
	}

	cases := []struct {
		name      string
		base      string
		projectID string
		target    string
		wantURL   string
		wantOK    bool
	}{
		{
			name:      "longest prefix wins",
			base:      base,
			projectID: projectID,
			target:    "https://github.com/QuicklyIterateTheSoftware/qits-qits.git",
			wantURL:   "http://dev-qits-egress-goservice:8081/project-" + projectID + "-github-org/qits-qits.git",
			wantOK:    true,
		},
		{
			name:      "segment boundary enforced",
			base:      base,
			projectID: projectID,
			target:    "https://github.com/QuicklyIterateTheSoftwareEvil/repo.git",
			wantURL:   "http://dev-qits-egress-goservice:8081/project-" + projectID + "-github-root/QuicklyIterateTheSoftwareEvil/repo.git",
			wantOK:    true,
		},
		{
			name:      "api route match",
			base:      base,
			projectID: projectID,
			target:    "https://api.github.com/repos/QuicklyIterateTheSoftware/qits-configuration-frontend",
			wantURL:   "http://dev-qits-egress-goservice:8081/project-" + projectID + "-github-api/repos/QuicklyIterateTheSoftware/qits-configuration-frontend",
			wantOK:    true,
		},
		{
			name:      "exact match",
			base:      base,
			projectID: projectID,
			target:    "https://api.github.com",
			wantURL:   "http://dev-qits-egress-goservice:8081/project-" + projectID + "-github-api",
			wantOK:    true,
		},
		{
			name:      "no matching route",
			base:      base,
			projectID: projectID,
			target:    "https://gitlab.example.com/org/repo.git",
			wantOK:    false,
		},
		{
			name:      "empty base url",
			base:      "",
			projectID: projectID,
			target:    "https://api.github.com/repos/a/b",
			wantOK:    false,
		},
		{
			name:      "empty project id",
			base:      base,
			projectID: "",
			target:    "https://api.github.com/repos/a/b",
			wantOK:    false,
		},
		{
			name:      "invalid target url",
			base:      base,
			projectID: projectID,
			target:    "file:///etc/passwd",
			wantOK:    false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := forge.MatchEgressRoute(tc.base, tc.projectID, routes, tc.target)
			if ok != tc.wantOK || got != tc.wantURL {
				t.Fatalf("MatchEgressRoute = (%q, %v), want (%q, %v)", got, ok, tc.wantURL, tc.wantOK)
			}
		})
	}
}

func TestEgressResolverReadsWrapperRepo(t *testing.T) {
	ctx := context.Background()
	pool := testkit.Database(t)
	repos, err := gitrepo.NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	rows := &repositories.Rows{DB: pool}
	const (
		projectID = "0190a5b0-0000-7000-8000-0000000000aa"
		wrapperID = "0190a5b0-0000-7000-8000-00000000000w"
		otherProj = "0190a5b0-0000-7000-8000-0000000000bb"
		otherWrap = "0190a5b0-0000-7000-8000-00000000000x"
	)

	// Project with .config/qits/egress.yml on refs/heads/main.
	wr, err := repos.Create(ctx, wrapperID, "main")
	if err != nil {
		t.Fatal(err)
	}
	egressYML := `version: 1
routes:
  - name: github-agent
    target: https://api.github.com
    methods: [GET]
  - name: github-git
    target: https://github.com/QuicklyIterateTheSoftware
    for: application:qits-githost-goservice
    methods: [GET, POST]
`
	c := testkit.Commit(t, wr, "", testkit.Text(map[string]string{forge.EgressConfigPath: egressYML}), nil, "chore: egress\n")
	testkit.SetRef(t, wr, "refs/heads/main", c)
	arch := apigen.RepositoryArchetypeProject.String()
	name := "qits-qits"
	main := "main"
	if _, err := rows.Upsert(ctx, wrapperID, repositories.Input{
		ProjectID: projectID, ProjectSlug: "qits", Name: &name, MainBranch: &main, Archetype: &arch,
		Names: []string{name}, NamesRevision: 1,
	}); err != nil {
		t.Fatal(err)
	}

	// Project whose wrapper has no .config/qits/egress.yml.
	wr2, err := repos.Create(ctx, otherWrap, "main")
	if err != nil {
		t.Fatal(err)
	}
	c2 := testkit.Commit(t, wr2, "", testkit.Text(map[string]string{"README.md": "hi\n"}), nil, "chore: seed\n")
	testkit.SetRef(t, wr2, "refs/heads/main", c2)
	name2 := "other-other"
	if _, err := rows.Upsert(ctx, otherWrap, repositories.Input{
		ProjectID: otherProj, ProjectSlug: "other", Name: &name2, MainBranch: &main, Archetype: &arch,
		Names: []string{name2}, NamesRevision: 1,
	}); err != nil {
		t.Fatal(err)
	}

	resolver := &forge.EgressResolver{
		BaseURL: "http://dev-qits-egress-goservice:8081",
		DB:      pool,
		Repos:   repos,
	}

	got, ok := resolver.Resolve(ctx, projectID, "https://github.com/QuicklyIterateTheSoftware/qits-qits.git")
	want := "http://dev-qits-egress-goservice:8081/project-" + projectID + "-github-git/qits-qits.git"
	if !ok || got != want {
		t.Fatalf("Resolve matching = (%q, %v), want (%q, true)", got, ok, want)
	}

	// Agent-only route must be ignored.
	if got, ok := resolver.Resolve(ctx, projectID, "https://api.github.com/repos/a/b"); ok {
		t.Fatalf("agent-only route matched: %q", got)
	}

	// Wrapper without egress.yml returns no route, no error.
	if got, ok := resolver.Resolve(ctx, otherProj, "https://github.com/QuicklyIterateTheSoftware/qits-qits.git"); ok {
		t.Fatalf("missing egress.yml matched: %q", got)
	}

	// Unknown project returns no route.
	if got, ok := resolver.Resolve(ctx, "0190a5b0-0000-7000-8000-00000000dead", "https://github.com/QuicklyIterateTheSoftware/qits-qits.git"); ok {
		t.Fatalf("unknown project matched: %q", got)
	}
}

func TestGitRunRemoteViaEgressProxyAndScrubsBearer(t *testing.T) {
	ctx := context.Background()
	const (
		projectID    = "0190a5b0-0000-7000-8000-0000000000aa"
		serviceToken = "eyJ_super_secret_oidc_bearer_token_999"
		remoteURL    = "https://github.com/QuicklyIterateTheSoftware/qits-qits.git"
		routePrefix  = "/project-" + projectID + "-github-git"
	)

	// Real upstream git smart-HTTP forge requiring Basic auth.
	upstream := testkit.StartForge(t, "bot", "upstream-pat-secret")
	upstream.Create(t, "QuicklyIterateTheSoftware/qits-qits.git")

	var mu sync.Mutex
	var seenAuth []string
	var seenPaths []string
	var forceStatus int
	var forceErrBody string

	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAuth = append(seenAuth, r.Header.Get("Authorization"))
		seenPaths = append(seenPaths, r.URL.Path)
		st := forceStatus
		errBody := forceErrBody
		mu.Unlock()

		if st != 0 {
			if st == http.StatusUnauthorized {
				w.Header().Set("WWW-Authenticate", `Bearer realm="qits-egress"`)
			}
			w.WriteHeader(st)
			_, _ = io.WriteString(w, errBody)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+serviceToken {
			w.Header().Set("WWW-Authenticate", `Bearer realm="qits-egress"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if !strings.HasPrefix(r.URL.Path, routePrefix+"/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		rel := strings.TrimPrefix(r.URL.Path, routePrefix)
		target := upstream.URL + "/QuicklyIterateTheSoftware" + rel
		if r.URL.RawQuery != "" {
			target += "?" + r.URL.RawQuery
		}
		body, _ := io.ReadAll(r.Body)
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target, bytes.NewReader(body))
		if err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		req.Header = r.Header.Clone()
		req.Header.Del("Authorization")
		req.Header.Del("Accept-Encoding")
		req.SetBasicAuth(upstream.User, upstream.Password)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxy.Close()

	routes := []forge.EgressRoute{{
		Name:   "github-git",
		Target: "https://github.com/QuicklyIterateTheSoftware",
		For:    forge.EgressApplicationPrincipal,
	}}

	// Note: Protocols is empty (defaults to "https" only) and Credentials points to a non-existent file.
	g := &forge.Git{
		Bin:         "git",
		Credentials: filepath.Join(t.TempDir(), "absent-git-credentials"),
		Egress: &forge.EgressConfig{
			BaseURL: proxy.URL,
			Token:   func(context.Context) (string, error) { return serviceToken, nil },
			Resolve: func(_ context.Context, pid, target string) (string, bool) {
				return forge.MatchEgressRoute(proxy.URL, pid, routes, target)
			},
		},
	}

	// Check still runs on the original URL BEFORE egress resolution.
	if _, err := g.LsRemoteForProject(ctx, projectID, "", "http://github.com/QuicklyIterateTheSoftware/qits-qits.git"); err != forge.ErrTarget {
		t.Fatalf("expected ErrTarget for http:// rawURL, got %v", err)
	}

	// LsRemote against https://github.com/... goes through the http:// egress proxy with Bearer auth.
	refs, err := g.LsRemoteForProject(ctx, projectID, "", remoteURL)
	if err != nil || len(refs) != 0 {
		t.Fatalf("LsRemoteForProject via egress: refs=%v err=%v", refs, err)
	}

	// Push a real commit from a local bare repo through the egress proxy.
	localStore, err := gitrepo.NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	localRepo, err := localStore.Create(ctx, "0190a5b0-0000-7000-8000-0000000000c1", "main")
	if err != nil {
		t.Fatal(err)
	}
	sha := testkit.Commit(t, localRepo, "", testkit.Text(map[string]string{"README.md": "hello\n"}), nil, "chore: init\n")
	testkit.SetRef(t, localRepo, "refs/heads/main", sha)

	if _, err := g.RunRemote(ctx, projectID, localRepo.Dir, remoteURL, []string{"push", "--end-of-options"}, sha+":refs/heads/main"); err != nil {
		t.Fatalf("push via egress failed: %v", err)
	}
	gotSHA, err := upstream.Repo(t, "QuicklyIterateTheSoftware/qits-qits.git").RefSHA(ctx, "refs/heads/main")
	if err != nil || gotSHA != sha {
		t.Fatalf("upstream main = %q (%v), want %q", gotSHA, err, sha)
	}

	mu.Lock()
	if len(seenAuth) == 0 {
		mu.Unlock()
		t.Fatal("proxy saw no requests")
	}
	for i, auth := range seenAuth {
		if auth != "Bearer "+serviceToken {
			t.Errorf("request %d Authorization = %q, want Bearer token", i, auth)
		}
		if !strings.HasPrefix(seenPaths[i], routePrefix+"/qits-qits.git/") {
			t.Errorf("request %d path = %q", i, seenPaths[i])
		}
	}
	mu.Unlock()

	// Egress 401 -> classified as AUTH_REQUIRED; egress 502 -> classified as FAILED.
	mu.Lock()
	forceStatus = http.StatusUnauthorized
	forceErrBody = `{"error":"bad-credentials"}`
	mu.Unlock()
	if _, err := g.LsRemoteForProject(ctx, projectID, "", remoteURL); err == nil || forge.Classify(err.Error()) != apigen.RepositoryRowLastBackupOutcomeAuthRequired.String() {
		t.Fatalf("egress 401: %v (classified %s)", err, forge.Classify(fmt.Sprint(err)))
	}

	mu.Lock()
	forceStatus = http.StatusBadGateway
	forceErrBody = `{"error":"secret not configured"}`
	mu.Unlock()
	if _, err := g.LsRemoteForProject(ctx, projectID, "", remoteURL); err == nil || forge.Classify(err.Error()) != apigen.RepositoryRowLastBackupOutcomeFailed.String() {
		t.Fatalf("egress 502: %v (classified %s)", err, forge.Classify(fmt.Sprint(err)))
	}

	// Verify bearer token is scrubbed if git ever echoes it in output/error.
	fakeGit := filepath.Join(t.TempDir(), "fake-git.sh")
	script := "#!/bin/sh\necho \"fatal: leaked $GIT_CONFIG_VALUE_2\" >&2\nexit 128\n"
	if err := os.WriteFile(fakeGit, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	gScrub := *g
	gScrub.Bin = fakeGit
	out, err := gScrub.RunRemote(ctx, projectID, "", remoteURL, []string{"ls-remote", "--end-of-options"})
	if err == nil {
		t.Fatal("expected fake git to fail")
	}
	if strings.Contains(out, serviceToken) || strings.Contains(err.Error(), serviceToken) {
		t.Fatalf("bearer token leaked! out=%q err=%q", out, err.Error())
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("expected [redacted] in scrubbed error, got %q", err.Error())
	}
}
