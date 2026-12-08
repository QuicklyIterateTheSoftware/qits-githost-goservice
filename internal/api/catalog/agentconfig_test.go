package catalog_test

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

const agentConfig = "/githost/api/projects/" + project + "/agent-config-repository"

// The first call makes qits-agent-config: 201, seeded from the agent
// configuration template as one commit on main, no wrapper entry, no
// backup twin. Every later call answers the same row with 200.
func TestTheAgentConfigRepositoryIsMadeOnce(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	wrapperTip := k.tip(t, wrapperID)
	k.env.Bus.Take()
	made := decode[repositories.Repository](t, k.call(t, "POST", agentConfig, k.agent, "", http.StatusCreated))
	if made.Name == nil || *made.Name != repositories.AgentConfigName || made.Archetype == nil || *made.Archetype != repositories.AgentConfigArchetype ||
		made.MainBranch == nil || *made.MainBranch != "main" || made.BackupURL != nil || made.ProjectID != project {
		t.Fatalf("%+v", made)
	}
	if k.subject(t, made.ID) != wrapper.AgentConfigSeedMessage {
		t.Fatal(k.subject(t, made.ID))
	}
	tree, err := k.repo(t, made.ID).Run(context.Background(), nil, "ls-tree", "-r", "--name-only", "main")
	if err != nil || !strings.Contains(string(tree), "memory/MEMORY.md\n") || !strings.Contains(string(tree), ".claude-plugin/plugin.json\n") {
		t.Fatalf("%s %v", tree, err)
	}
	if k.tip(t, wrapperID) != wrapperTip {
		t.Fatal("the wrapper moved")
	}
	if evs := k.env.Bus.Take(); len(evs) != 1 {
		t.Fatalf("%+v", evs)
	}
	again := decode[repositories.Repository](t, k.call(t, "POST", agentConfig, k.desk, "", http.StatusOK))
	if again.ID != made.ID {
		t.Fatalf("%+v", again)
	}
	// By slug too.
	k.call(t, "POST", "/githost/api/projects/"+slug+"/agent-config-repository", k.admin, "", http.StatusOK)
}

// The roles are qits-projects' create roles; a desk only in its own
// project; an unknown project is 404; the follow refuses.
func TestTheAgentConfigRepositoryRefuses(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.call(t, "POST", agentConfig, "", "", http.StatusUnauthorized)
	plainDesk := k.env.Idp.Mint(t, []string{"qits:desk"}, map[string]any{"project": project})
	k.call(t, "POST", agentConfig, plainDesk, "", http.StatusForbidden)
	k.refused(t, "POST", agentConfig, k.outside, "", http.StatusForbidden, "forbidden")
	k.refused(t, "POST", "/githost/api/projects/nobody/agent-config-repository", k.system, "", http.StatusNotFound, "no-such-project")

	// A database fault is a 500 and leaves no bare behind.
	before, _ := k.env.Deps.Repos.List()
	k.db.broken.Store("begin")
	k.call(t, "POST", agentConfig, k.system, "", http.StatusInternalServerError)
	k.db.broken.Store("from repository_name")
	k.call(t, "POST", agentConfig, k.system, "", http.StatusInternalServerError)
	k.db.broken.Store("")
	if after, _ := k.env.Deps.Repos.List(); len(after) != len(before) {
		t.Fatalf("%v -> %v", before, after)
	}

	f := start(t, options{follow: true})
	f.fixture(t)
	f.refused(t, "POST", agentConfig, f.system, "", http.StatusConflict, "githost-follows")
	if list, _ := f.env.Deps.Repos.List(); len(list) != 2 {
		t.Fatalf("the follow made a repository: %v", list)
	}
}

// A repository already under the name is answered only when it is an
// agent configuration repository; any other is 409 and nothing is made, so
// nobody can hand the platform an agent configuration of their own.
func TestAnExistingNameIsAnsweredOnlyForTheAgentConfig(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	const id = "0190a5b0-0000-7000-8000-0000000000a1"
	k.bare(t, id, map[string]string{"a": "a\n"})
	for _, archetype := range []*string{ptr("SERVICE"), nil, ptr("FORK")} {
		k.row(t, id, repositories.AgentConfigName, archetype)
		before, _ := k.env.Deps.Repos.List()
		k.refused(t, "POST", agentConfig, k.admin, "", http.StatusConflict, "agent-config-name-taken")
		if after, _ := k.env.Deps.Repos.List(); len(after) != len(before) {
			t.Fatal("a repository was made")
		}
	}
	k.row(t, id, repositories.AgentConfigName, ptr("AGENT_CONFIG"))
	if got := decode[repositories.Repository](t, k.call(t, "POST", agentConfig, k.admin, "", http.StatusOK)); got.ID != id {
		t.Fatalf("%+v", got)
	}
}

// A name the names index holds for a repository with no row cannot be
// taken and has no row to answer: a 500, and no bare is left behind.
func TestANameWithNoRowIsAFault(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	if _, _, err := k.env.Deps.Names.Apply(context.Background(), "0190a5b0-0000-7000-8000-0000000000a2", project, slug, []string{repositories.AgentConfigName}, 1); err != nil {
		t.Fatal(err)
	}
	before, _ := k.env.Deps.Repos.List()
	k.call(t, "POST", agentConfig, k.admin, "", http.StatusInternalServerError)
	if after, _ := k.env.Deps.Repos.List(); len(after) != len(before) {
		t.Fatalf("%v -> %v", before, after)
	}
}

// git that cannot run makes no repository: a 500.
func TestAnAgentConfigGitCannotMakeIsAFault(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	k.env.Deps.Repos.Git = "/nonexistent/git"
	k.call(t, "POST", agentConfig, k.admin, "", http.StatusInternalServerError)
}
