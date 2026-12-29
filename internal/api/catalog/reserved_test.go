package catalog_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

// The wrapper's name (<slug>-<slug>) is made by its own API alone: create,
// adopt and rename refuse it, and so do create and adopt any archetype that is
// not a component's.
func TestReservedNamesAreRefused(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	const loose = "0190a5b0-0000-7000-8000-0000000000b1"
	k.bare(t, loose, map[string]string{"a": "a\n"})
	const name = slug + "-" + slug
	k.refused(t, "POST", base, k.admin, `{"name":"`+name+`"}`, http.StatusBadRequest, "reserved-name")
	k.refused(t, "POST", base+"/adopt", k.system, `{"repositoryId":"`+loose+`","name":"`+name+`"}`, http.StatusBadRequest, "reserved-name")
	k.refused(t, "PATCH", repoBase+ciID, k.admin, `{"name":"`+name+`"}`, http.StatusBadRequest, "reserved-name")
	for _, archetype := range []string{apigen.RepositoryArchetypeAgentConfig.String(), apigen.RepositoryArchetypeProject.String()} {
		k.refused(t, "POST", base, k.admin, `{"name":"x","archetype":"`+archetype+`"}`, http.StatusBadRequest, "bad-request")
		k.refused(t, "POST", base+"/adopt", k.system, `{"repositoryId":"`+loose+`","name":"x","archetype":"`+archetype+`"}`, http.StatusBadRequest, "bad-request")
	}
	if _, err := k.rows().Get(context.Background(), loose); err == nil {
		t.Fatal("adopted")
	}
}

// The reconcile neither reads an entry under the reserved name nor lets a
// committed config give a row the archetype of the retired agent configuration.
func TestReconcileHoldsTheReservedNamesAndArchetypes(t *testing.T) {
	k := start(t, options{})
	ciHead := k.bare(t, ciID, map[string]string{wrapper.ConfigPath: "repository:\n  archetype: agent-config\n"})
	k.row(t, ciID, "qits-ci-service", ptr("SERVICE"))
	const reserved = slug + "-" + slug
	reservedPath := "components/qits/" + reserved
	k.wrapperWith(t, ciGitmodules+"[submodule \""+reserved+"\"]\n\tpath = "+reservedPath+"\n", map[string]string{ciPath: ciHead})
	lines := byPath(t, k.reconcile(t))
	if l := lines[reservedPath]; l.Outcome != "SKIPPED" || !strings.Contains(val(l.Warning), "reserved for the project's wrapper repository") {
		t.Fatalf("%+v %s", l, val(l.Warning))
	}
	row := k.get(t, ciID)
	if *row.Archetype != "SERVICE" || !strings.Contains(val(row.ConfigWarning), "AGENT_CONFIG") {
		t.Fatalf("%+v %s", row, val(row.ConfigWarning))
	}
}
