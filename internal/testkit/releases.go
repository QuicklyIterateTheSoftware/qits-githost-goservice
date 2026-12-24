package testkit

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
)

// Releases is a fake qits-release: it answers the release requests of a
// repository. Give its URL to the configuration as ReleaseURL.
type Releases struct {
	URL string

	mu     sync.Mutex
	held   map[string][]Release
	status int
	asked  []string
}

// Release is a release request as Releases answers it.
type Release struct {
	QualifiedID string `json:"qualifiedId"`
	State       string `json:"state"`
}

// NewReleases starts a fake qits-release that holds no request.
func NewReleases(t testing.TB) *Releases {
	t.Helper()
	f := &Releases{held: map[string][]Release{}, status: http.StatusOK}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /release/api/repositories/{repoId}/release-requests", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		id := r.PathValue("repoId")
		f.asked = append(f.asked, id)
		w.WriteHeader(f.status)
		_ = json.NewEncoder(w).Encode(map[string]any{"requests": append([]Release{}, f.held[id]...)})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	f.URL = srv.URL
	return f
}

// Hold makes requests the release requests of repository repoID.
func (f *Releases) Hold(repoID string, requests ...Release) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held[repoID] = requests
}

// Status makes every answer one of status.
func (f *Releases) Status(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
}

// Asked returns the repositories asked for since the last call, in order.
func (f *Releases) Asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := slices.Clone(f.asked)
	f.asked = nil
	return out
}
