package maintenance_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/api"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	maint "qits.wohlben.eu/qits-githost-goservice/internal/maintenance"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

func TestRepackPauseLifecycleAndAuth(t *testing.T) {
	env := testkit.Start(t, testkit.Options{Routes: api.Routes})
	sysBearer := env.Idp.Mint(t, []string{access.MachineRole}, nil)
	adminBearer := env.Idp.Mint(t, []string{access.AdminRole}, nil)
	agentBearer := env.Idp.Mint(t, []string{access.AgentRole}, nil)

	// Auth: unauthenticated -> 401; non-admin/non-system -> 403.
	res, _ := env.Request(t, http.MethodGet, "/githost/api/maintenance/repack-pause", "", "")
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET = %d, want 401", res.StatusCode)
	}
	res, _ = env.Request(t, http.MethodPost, "/githost/api/maintenance/repack-pause", agentBearer, `{}`)
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("agent POST = %d, want 403", res.StatusCode)
	}

	// Initial GET with admin -> unpaused, inactive.
	res, body := env.Request(t, http.MethodGet, "/githost/api/maintenance/repack-pause", adminBearer, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d: %s", res.StatusCode, body)
	}
	var st apigen.RepackPauseStatus
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	if st.Paused || st.RepackActive || st.Lease != nil {
		t.Fatalf("initial status = %+v", st)
	}

	// Acquire with qits:system.
	res, body = env.Request(t, http.MethodPost, "/githost/api/maintenance/repack-pause", sysBearer, `{"ttlSeconds":60,"reason":"nightly backup"}`)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("POST acquire = %d: %s", res.StatusCode, body)
	}
	var lease apigen.RepackPauseLease
	if err := json.Unmarshal([]byte(body), &lease); err != nil {
		t.Fatal(err)
	}
	if lease.LeaseID == "" || lease.TTLSeconds != 60 || lease.Reason != "nightly backup" {
		t.Fatalf("unexpected lease: %+v", lease)
	}

	// GET reports paused with lease metadata.
	res, body = env.Request(t, http.MethodGet, "/githost/api/maintenance/repack-pause", sysBearer, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET paused = %d: %s", res.StatusCode, body)
	}
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Paused || st.RepackActive || st.Lease == nil || st.Lease.LeaseID != lease.LeaseID {
		t.Fatalf("paused status = %+v", st)
	}

	// Second acquire while held -> 409 repack-pause-held.
	res, body = env.Request(t, http.MethodPost, "/githost/api/maintenance/repack-pause", sysBearer, `{}`)
	if res.StatusCode != http.StatusConflict || !strings.Contains(body, "repack-pause-held") {
		t.Fatalf("duplicate POST = %d: %s", res.StatusCode, body)
	}

	// Wrong lease ID -> 404 no-such-lease.
	res, body = env.Request(t, http.MethodDelete, "/githost/api/maintenance/repack-pause/rp-other", sysBearer, "")
	if res.StatusCode != http.StatusNotFound || !strings.Contains(body, "no-such-lease") {
		t.Fatalf("wrong DELETE = %d: %s", res.StatusCode, body)
	}

	// Release with matching lease ID -> 204.
	res, body = env.Request(t, http.MethodDelete, "/githost/api/maintenance/repack-pause/"+lease.LeaseID, sysBearer, "")
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE = %d: %s", res.StatusCode, body)
	}

	// Idempotent second DELETE -> 204.
	res, body = env.Request(t, http.MethodDelete, "/githost/api/maintenance/repack-pause/"+lease.LeaseID, sysBearer, "")
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("second DELETE = %d: %s", res.StatusCode, body)
	}

	// Empty body POST uses default 600s TTL.
	res, body = env.Request(t, http.MethodPost, "/githost/api/maintenance/repack-pause", sysBearer, "")
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("empty POST = %d: %s", res.StatusCode, body)
	}
	if err := json.Unmarshal([]byte(body), &lease); err != nil {
		t.Fatal(err)
	}
	if lease.TTLSeconds != 600 {
		t.Fatalf("default TTLSeconds = %d, want 600", lease.TTLSeconds)
	}
	res, _ = env.Request(t, http.MethodDelete, "/githost/api/maintenance/repack-pause/"+lease.LeaseID, sysBearer, "")
	if res.StatusCode != http.StatusNoContent {
		t.Fatalf("cleanup DELETE = %d", res.StatusCode)
	}
}

func TestRepackPauseValidation(t *testing.T) {
	env := testkit.Start(t, testkit.Options{Routes: api.Routes})
	bearer := env.Idp.Mint(t, []string{access.MachineRole}, nil)

	cases := map[string]string{
		"bad json":       `{`,
		"ttl too low":    `{"ttlSeconds":0}`,
		"ttl too high":   `{"ttlSeconds":3601}`,
		"wait negative":  `{"waitSeconds":-1}`,
		"wait too high":  `{"waitSeconds":31}`,
		"reason to long": `{"reason":"` + strings.Repeat("a", 257) + `"}`,
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			res, body := env.Request(t, http.MethodPost, "/githost/api/maintenance/repack-pause", bearer, payload)
			if res.StatusCode != http.StatusBadRequest {
				t.Fatalf("%s: status = %d, want 400: %s", name, res.StatusCode, body)
			}
		})
	}
}

func TestRepackPausePostgresAdvisoryLockDefersRepackAndExpires(t *testing.T) {
	env := testkit.Start(t, testkit.Options{Routes: api.Routes})
	bearer := env.Idp.Mint(t, []string{access.MachineRole}, nil)
	ctx := context.Background()

	// Create a repository with loose objects needing repack.
	repo, err := env.Deps.Repos.Create(ctx, "repo-1", "main")
	if err != nil {
		t.Fatal(err)
	}
	blob, err := repo.Run(ctx, strings.NewReader("hello\n"), "hash-object", "-w", "--stdin")
	if err != nil {
		t.Fatal(err)
	}
	tree, err := repo.Run(ctx, strings.NewReader("100644 blob "+strings.TrimSpace(string(blob))+"\tf\n"), "mktree")
	if err != nil {
		t.Fatal(err)
	}
	ident := []string{"GIT_AUTHOR_NAME=a", "GIT_AUTHOR_EMAIL=a@x", "GIT_COMMITTER_NAME=a", "GIT_COMMITTER_EMAIL=a@x"}
	commit, err := repo.RunEnv(ctx, ident, nil, "commit-tree", strings.TrimSpace(string(tree)), "-m", "init")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.Run(ctx, nil, "update-ref", "refs/heads/main", strings.TrimSpace(string(commit))); err != nil {
		t.Fatal(err)
	}

	repacker := &maint.Repacker{
		Store:    env.Deps.Repos,
		Lock:     env.Deps.RepackPause.Lock,
		Debounce: 50 * time.Millisecond,
	}

	// Acquire pause with 1s TTL via HTTP.
	res, body := env.Request(t, http.MethodPost, "/githost/api/maintenance/repack-pause", bearer, `{"ttlSeconds":1,"reason":"restic"}`)
	if res.StatusCode != http.StatusCreated {
		t.Fatalf("POST acquire = %d: %s", res.StatusCode, body)
	}

	// Repacker sharing the Postgres advisory lock defers while the lease is active.
	if err := repacker.Repack(ctx, "repo-1"); err != nil {
		t.Fatalf("repack while paused: %v", err)
	}
	due, err := maint.NeedsRepack(repo)
	if err != nil || !due {
		t.Fatalf("expected repo to remain unpacked while paused (due=%v, err=%v)", due, err)
	}

	// Wait for TTL expiry.
	time.Sleep(1200 * time.Millisecond)
	res, body = env.Request(t, http.MethodGet, "/githost/api/maintenance/repack-pause", bearer, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET after expiry = %d: %s", res.StatusCode, body)
	}
	var st apigen.RepackPauseStatus
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	if st.Paused || st.RepackActive {
		t.Fatalf("expected unpaused after expiry, got %+v", st)
	}

	// Now Repacker acquires the Postgres advisory lock and repacks.
	if err := repacker.Repack(ctx, "repo-1"); err != nil {
		t.Fatalf("repack after expiry: %v", err)
	}
	due, err = maint.NeedsRepack(repo)
	if err != nil || due {
		t.Fatalf("expected repo to be packed after expiry (due=%v, err=%v)", due, err)
	}

	// Simulate an in-flight repack holding the Postgres advisory lock directly.
	unlock, ok, err := env.Deps.RepackPause.Lock(ctx)
	if err != nil || !ok {
		t.Fatalf("acquire external lock: ok=%v err=%v", ok, err)
	}
	defer unlock()

	res, body = env.Request(t, http.MethodGet, "/githost/api/maintenance/repack-pause", bearer, "")
	if res.StatusCode != http.StatusOK {
		t.Fatalf("GET during repack = %d: %s", res.StatusCode, body)
	}
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	if st.Paused || !st.RepackActive {
		t.Fatalf("expected RepackActive=true, got %+v", st)
	}

	res, body = env.Request(t, http.MethodPost, "/githost/api/maintenance/repack-pause", bearer, `{"waitSeconds":0}`)
	if res.StatusCode != http.StatusConflict || !strings.Contains(body, "repack-in-progress") {
		t.Fatalf("POST during in-flight repack = %d: %s", res.StatusCode, body)
	}
}
