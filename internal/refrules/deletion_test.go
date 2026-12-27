package refrules

import (
	"strings"
	"testing"
)

func remove(ref string) Command { return Command{Old: sha1, New: zero, Ref: ref} }

func TestAnAgentsPushDeletesNoItemBranch(t *testing.T) {
	agent := func(entries ...string) Scope {
		return ScopeOf(cred([]string{"qits:agent"}, map[string]any{GitRefsClaim: refs(entries...)}))
	}
	ticket := agent("refs/heads/ticket/qits-1", "refs/heads/ticket/qits-1-*")
	for _, c := range []struct {
		scope      Scope
		ref        string
		repository string
		command    string
	}{
		{ticket, "refs/heads/ticket/qits-1", "a-service", "--entity qits-1 --repository a-service --reason"},
		{ticket, "refs/heads/ticket/qits-1-2", "a-service", "--entity qits-1 --repository a-service --branch ticket/qits-1-2 --reason"},
		{ticket, "refs/heads/ticket/qits-1", "", "--entity qits-1 --repository <repository> --reason"},
		{agent("refs/heads/epic/my-2-proj-7", "refs/heads/epic/my-2-proj-7-*"), "refs/heads/epic/my-2-proj-7-x", "r",
			"--entity my-2-proj-7 --repository r --branch epic/my-2-proj-7-x --reason"},
		// An agent of several items: the entry that covers the branch says whose it is.
		{agent("refs/heads/ticket/qits-1-*", "refs/heads/ticket/qits-1-2", "refs/heads/ticket/qits-3"), "refs/heads/ticket/qits-1-2", "r",
			"--entity qits-1-2 --repository r --reason"},
		{agent("refs/heads/*"), "refs/heads/ticket/x", "r", "--entity <id> --repository r --branch ticket/x --reason"},
		{agent("refs/heads/ticket/qits-1-fix"), "refs/heads/ticket/qits-1-fix", "r", "--entity <id> --repository r --branch ticket/qits-1-fix --reason"},
	} {
		got := RejectItemBranchDeletion([]Command{remove(c.ref)}, c.scope, c.repository)
		if len(got) != 1 || got[0].Ref != c.ref || !strings.Contains(got[0].Reason, "`qits work branch give-up "+c.command+` "<why>"`+"`") {
			t.Errorf("%s: %+v", c.ref, got)
		}
	}

	// A client may say anything about the old commit; git deletes the branch.
	if got := RejectItemBranchDeletion([]Command{{Old: zero, New: zero, Ref: "refs/heads/ticket/qits-1"}}, ticket, "r"); len(got) != 1 {
		t.Errorf("a deletion with no old commit: %+v", got)
	}
	for _, c := range []Command{update("refs/heads/ticket/qits-1"), {Old: zero, New: sha1, Ref: "refs/heads/ticket/qits-1"}, remove("refs/heads/external/fox")} {
		if got := RejectItemBranchDeletion([]Command{c}, agent("refs/heads/*"), "r"); got != nil {
			t.Errorf("%s of %s: %+v", c.Kind(), c.Ref, got)
		}
	}
	got := RejectItemBranchDeletion([]Command{update("refs/heads/ticket/qits-1-a"), remove("refs/heads/ticket/qits-1")}, ticket, "r")
	if len(got) != 2 || got[0].Reason != "refused with the whole push, because it deletes refs/heads/ticket/qits-1" ||
		!strings.Contains(got[1].Reason, "give-up") {
		t.Errorf("a mixed push: %+v", got)
	}
}

// The platform deletes branches as before: its service clients any branch, a
// step of a release and a bump run their own.
func TestOthersStillDelete(t *testing.T) {
	service := ScopeOf(cred([]string{SystemRole}, nil))
	for name, c := range map[string]struct {
		scope Scope
		ref   string
	}{
		"service, ticket": {service, "refs/heads/ticket/qits-1"},
		"service, epic":   {service, "refs/heads/epic/qits-1-x"},
		"release step": {ScopeOf(cred([]string{CIRunRole}, map[string]any{ContextKindClaim: CIRunContextKind,
			GitRefsClaim: refs("refs/heads/rel/qits-1/auto/golden")})), "refs/heads/rel/qits-1/auto/golden"},
		"bump run": {ScopeOf(bumpRun("refs/heads/maintenance/automations/a")), "refs/heads/maintenance/automations/a"},
		"person": {ScopeOf(cred([]string{"qits:admin"}, map[string]any{CredentialTypeClaim: "cli",
			GitRefsClaim: refs(ExternalBranchPattern)})), "refs/heads/external/x"},
	} {
		push := []Command{remove(c.ref)}
		if got := RejectOutsideScope(push, c.scope); got != nil {
			t.Errorf("%s: %+v", name, got)
		}
		if got := RejectItemBranchDeletion(push, c.scope, "r"); got != nil {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
