package records_test

import (
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// Writing a whole row renames the repository when the name differs, with or
// without a name set: refused while a release request is open, or while
// qits-release does not answer (qits-5161).
func TestARowWriteThatRenamesIsRefusedWhileAReleaseRequestIsOpen(t *testing.T) {
	k := start(t)
	row := func(name, more string) string {
		return `{"projectId":"` + project + `","projectSlug":"qits","name":` + name + more + `}`
	}
	k.releases.Hold(repoA, testkit.Release{QualifiedID: "qci-rr-2", State: "PENDING"})
	k.call(t, "PUT", base+repoA, k.system, rowA, http.StatusCreated) // a new row renames nothing
	// The name stays: another backup address, another component, an alias less.
	k.call(t, "PUT", base+repoA, k.system, row(`"qits-ci-service"`, `,"backupUrl":"https://forge.test/org/x.git","component":"ci"`), http.StatusOK)
	k.call(t, "PUT", base+repoA, k.system, row(`"qits-ci-service"`, `,"names":["qits-ci-service"],"namesRevision":2`), http.StatusOK)
	if asked := k.releases.Asked(); len(asked) != 0 {
		t.Fatalf("asked for %v", asked)
	}
	renames := []string{row(`"x"`, ""), row("null", ""), row(`"x"`, `,"names":["x"],"namesRevision":3`),
		row(`"qits-ci-service"`, `,"names":["qits-ci-service","x"],"namesRevision":1`)}
	for _, body := range renames[:3] {
		raw := k.call(t, "PUT", base+repoA, k.system, body, http.StatusConflict)
		if !strings.Contains(raw, `"rename-blocked"`) || !strings.Contains(raw, "Cannot rename qits-ci-service: open release request: qci-rr-2 (PENDING).") {
			t.Fatal(raw)
		}
		if asked := k.releases.Asked(); len(asked) != 1 {
			t.Fatalf("asked for %v", asked)
		}
	}
	k.call(t, "PUT", base+repoA, k.system, renames[3], http.StatusOK) // a stale name set changes no name
	// Another repository that takes the name renames this one.
	k.call(t, "PUT", base+repoB, k.system, row(`"qits-ci-service"`, `,"names":["qits-ci-service"],"namesRevision":1`), http.StatusConflict)
	k.releases.Status(http.StatusInternalServerError)
	k.call(t, "PUT", base+repoA, k.system, renames[0], http.StatusBadGateway)
	if r := one(t, k.call(t, "GET", base+repoA, k.system, "", http.StatusOK)); *r.Name != "qits-ci-service" || r.NamesRevision != 2 {
		t.Fatalf("%+v", r)
	}
	k.releases.Status(http.StatusOK)
	k.releases.Hold(repoA)
	k.call(t, "PUT", base+repoA, k.system, renames[2], http.StatusOK)
}
