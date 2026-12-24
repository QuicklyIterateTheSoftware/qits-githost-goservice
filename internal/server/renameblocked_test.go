package server_test

import (
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// A statement that takes the repository's name away renames it: refused while
// a release request is open, or while qits-release cannot be asked. The first
// names of a repository, and more of them, ask nobody (qits-5161).
func TestANamesStatementThatRenamesIsRefusedWhileAReleaseRequestIsOpen(t *testing.T) {
	releases := testkit.NewReleases(t)
	f := start(t, func(c *config.Config) { c.ReleaseURL = releases.URL })
	releases.Hold(repoID, testkit.Release{QualifiedID: "csa-rr-4", State: "FOLDED"})
	state := func(names, revision string, want int) string {
		t.Helper()
		res, body := f.Request(t, "PUT", "/git/"+repoID+"/names", f.storage,
			`{"projectId":"`+projectID+`","projectSlug":"contract","names":[`+names+`],"revision":`+revision+`}`)
		if res.StatusCode != want {
			t.Fatalf("%s at %s: %d, want %d: %s", names, revision, res.StatusCode, want, body)
		}
		return body
	}
	f.provision(t)
	state(`"contract-service","contract"`, "2", http.StatusOK)
	state(`"other"`, "2", http.StatusOK) // not newer: nothing changes
	if asked := releases.Asked(); len(asked) != 0 {
		t.Fatalf("asked for %v", asked)
	}
	for _, names := range []string{`"other"`, ``} {
		if body := state(names, "3", http.StatusConflict); !strings.Contains(body, `"rename-blocked"`) || !strings.Contains(body, "csa-rr-4 (FOLDED)") {
			t.Fatal(body)
		}
	}
	releases.Status(http.StatusServiceUnavailable)
	state(`"other"`, "3", http.StatusBadGateway)
	if _, body := f.Request(t, "GET", "/git/"+repoID+"/names", f.storage, ""); !strings.Contains(body, `"names":["contract","contract-service"],"revision":2`) {
		t.Fatal(body)
	}
	releases.Status(http.StatusOK)
	releases.Hold(repoID)
	state(`"other"`, "3", http.StatusOK)
}
