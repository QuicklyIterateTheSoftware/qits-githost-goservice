package catalog_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

// The agent configuration's name and the wrapper's (<slug>-<slug>) are
// made by their own APIs alone: create, adopt and rename refuse them, and
// so does any archetype that is not a component's.
func TestReservedNamesAreRefused(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	const loose = "0190a5b0-0000-7000-8000-0000000000b1"
	k.bare(t, loose, map[string]string{"a": "a\n"})
	for _, name := range []string{repositories.AgentConfigName, slug + "-" + slug} {
		k.refused(t, "POST", base, k.admin, `{"name":"`+name+`"}`, http.StatusBadRequest, "reserved-name")
		k.refused(t, "POST", base+"/adopt", k.system, `{"repositoryId":"`+loose+`","name":"`+name+`"}`, http.StatusBadRequest, "reserved-name")
		k.refused(t, "PATCH", repoBase+ciID, k.admin, `{"name":"`+name+`"}`, http.StatusBadRequest, "reserved-name")
	}
	for _, archetype := range []string{apigen.RepositoryArchetypeAgentConfig.String(), apigen.RepositoryArchetypeProject.String()} {
		k.refused(t, "POST", base, k.admin, `{"name":"x","archetype":"`+archetype+`"}`, http.StatusBadRequest, "bad-request")
		k.refused(t, "POST", base+"/adopt", k.system, `{"repositoryId":"`+loose+`","name":"x","archetype":"`+archetype+`"}`, http.StatusBadRequest, "bad-request")
	}
	if _, err := k.rows().Get(context.Background(), loose); err == nil {
		t.Fatal("adopted")
	}
	// The agent configuration itself keeps its name.
	made := decode[repositories.Repository](t, k.call(t, "POST", agentConfig, k.admin, "", http.StatusCreated))
	k.refused(t, "PATCH", repoBase+made.ID, k.admin, `{"name":"mine"}`, http.StatusBadRequest, "bad-request")
	if *k.get(t, made.ID).Name != repositories.AgentConfigName {
		t.Fatal("renamed")
	}
}

// The reconcile neither adopts a repository under a reserved name nor lets
// a committed config give a row the agent configuration's archetype.
func TestReconcileHoldsTheReservedNamesAndArchetypes(t *testing.T) {
	ctx := context.Background()
	k := start(t, options{})
	ciHead := k.bare(t, ciID, map[string]string{wrapper.ConfigPath: "repository:\n  archetype: agent-config\n"})
	k.row(t, ciID, "qits-ci-service", ptr("SERVICE"))
	k.bare(t, "a1", map[string]string{"a": "a\n"})
	if _, _, err := k.env.Deps.Names.Apply(ctx, "a1", project, slug, []string{repositories.AgentConfigName}, 1); err != nil {
		t.Fatal(err)
	}
	agentPath := "components/qits/" + repositories.AgentConfigName
	k.wrapperWith(t, ciGitmodules+"[submodule \""+repositories.AgentConfigName+"\"]\n\tpath = "+agentPath+"\n", map[string]string{ciPath: ciHead})
	lines := byPath(t, k.reconcile(t))
	if l := lines[agentPath]; l.Outcome != "SKIPPED" || !strings.Contains(val(l.Warning), "reserved for the project's agent configuration") {
		t.Fatalf("%+v %s", l, val(l.Warning))
	}
	if _, err := k.rows().Get(ctx, "a1"); err == nil {
		t.Fatal("adopted under the reserved name")
	}
	row := k.get(t, ciID)
	if *row.Archetype != "SERVICE" || !strings.Contains(val(row.ConfigWarning), "AGENT_CONFIG") {
		t.Fatalf("%+v %s", row, val(row.ConfigWarning))
	}
}
