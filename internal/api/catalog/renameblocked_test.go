package catalog_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

const renamePath = repoBase + ciID

// An open release request stops a rename before anything is written, and the
// refusal names each one and what to do (qits-5161).
func TestARenameIsRefusedWhileAReleaseRequestIsOpen(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.env.Bus.Take()
	tip := k.tip(t, wrapperID)
	const what = ". A repository keeps its name while a release request of it is open: wait until each one has ended, or withdraw it, then rename again."
	for _, c := range []struct {
		held []testkit.Release
		says string
	}{
		{[]testkit.Release{{QualifiedID: "qci-rr-1", State: "FINALIZED"}, {QualifiedID: "qci-rr-2", State: "READY"}},
			"open release request: qci-rr-2 (READY)"},
		{[]testkit.Release{{QualifiedID: "qci-rr-2", State: "READY"}, {QualifiedID: "qci-rr-3", State: "QUEUED"}},
			"open release request: qci-rr-2 (READY); open release request: qci-rr-3 (QUEUED)"},
	} {
		k.releases.Hold(ciID, c.held...)
		raw := k.refused(t, "PATCH", renamePath, k.desk, `{"name":"qits-ci-goservice"}`, http.StatusConflict, "rename-blocked")
		if got := decode[struct{ Detail string }](t, raw).Detail; got != "Cannot rename qits-ci-service: "+c.says+what {
			t.Errorf("detail %q", got)
		}
	}
	if r := k.get(t, ciID); *r.Name != "qits-ci-service" || !slices.Equal(r.Names, []string{"qits-ci-service"}) || k.tip(t, wrapperID) != tip || len(k.env.Bus.Take()) != 0 {
		t.Fatalf("something was written: %+v", r)
	}
	// Requests that ended refuse nothing.
	k.releases.Hold(ciID, testkit.Release{QualifiedID: "qci-rr-1", State: "FINALIZED"}, testkit.Release{QualifiedID: "qci-rr-2", State: "REJECTED"},
		testkit.Release{QualifiedID: "qci-rr-3", State: "WITHDRAWN"}, testkit.Release{QualifiedID: "qci-rr-4", State: "OBSOLETE"})
	k.call(t, "PATCH", renamePath, k.desk, `{"name":"qits-ci-goservice"}`, http.StatusOK)
}

// The name it has asks nobody, and neither do the other writes of a row: they
// go through while a request is open and qits-release does not answer.
func TestAWriteThatKeepsTheNameAsksNobody(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.releases.Hold(ciID, testkit.Release{QualifiedID: "qci-rr-2", State: "READY"})
	k.releases.Status(http.StatusServiceUnavailable)
	if got := decode[renamed](t, k.call(t, "PATCH", renamePath, k.admin, `{"name":" qits-ci-service "}`, http.StatusOK)); got.Changed {
		t.Fatalf("%+v", got)
	}
	k.call(t, "PUT", renamePath+"/main-branch", k.admin, `{"branch":"main"}`, http.StatusOK)
	k.reconcile(t)
	if asked := k.releases.Asked(); len(asked) != 0 {
		t.Fatalf("asked for %v", asked)
	}
}

// A qits-release that cannot be asked refuses the rename, as it refuses an
// archive.
func TestARenameFailsClosed(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.releases.Status(http.StatusInternalServerError)
	raw := k.refused(t, "PATCH", renamePath, k.admin, `{"name":"x"}`, http.StatusBadGateway, "release-requests-failed")
	if !strings.Contains(raw, "qits-release answered 500") {
		t.Fatal(raw)
	}
	k = start(t, options{noReleases: true})
	k.fixture(t)
	k.refused(t, "PATCH", renamePath, k.admin, `{"name":"x"}`, http.StatusServiceUnavailable, "release-requests-failed")
	if *k.get(t, ciID).Name != "qits-ci-service" {
		t.Fatal("renamed")
	}
}

// Putting back a rename whose wrapper commit failed asks nobody again.
func TestAFailedRenameAsksOnce(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	defer k.lock(t)()
	k.call(t, "PATCH", renamePath, k.admin, `{"name":"x"}`, http.StatusInternalServerError)
	if asked := k.releases.Asked(); !slices.Equal(asked, []string{ciID}) || *k.get(t, ciID).Name != "qits-ci-service" {
		t.Fatalf("asked for %v", asked)
	}
}

// A row that was deleted leaves its names: adopting the repository under
// another one renames it. A repository without names is new and asks nobody,
// as on a fresh platform that has no qits-release yet.
func TestAdoptAsksOnlyWhenItRenames(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.releases.Hold(ciID, testkit.Release{QualifiedID: "qci-rr-2", State: "READY"})
	k.call(t, "DELETE", "/githost/api/repository-records/"+ciID, k.system, "", http.StatusNoContent)
	k.refused(t, "POST", base+"/adopt", k.system, `{"repositoryId":"`+ciID+`","name":"qits-ci-goservice"}`, http.StatusConflict, "rename-blocked")
	k.releases.Status(http.StatusBadGateway)
	k.refused(t, "POST", base+"/adopt", k.system, `{"repositoryId":"`+ciID+`","name":"qits-ci-goservice"}`, http.StatusBadGateway, "release-requests-failed")
	k.releases.Asked()
	k.call(t, "POST", base+"/adopt", k.system, `{"repositoryId":"`+ciID+`","name":"qits-ci-service"}`, http.StatusOK)
	k.bare(t, "a1", map[string]string{"x": "x\n"})
	k.call(t, "POST", base+"/adopt", k.system, `{"repositoryId":"a1","name":"qits-a-service"}`, http.StatusOK)
	if asked := k.releases.Asked(); len(asked) != 0 {
		t.Fatalf("asked for %v", asked)
	}
}
