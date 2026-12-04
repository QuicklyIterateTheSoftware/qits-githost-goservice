package refrules

import (
	"strings"
	"testing"
)

const syncClient = "dev-qits-maintenance"

func syncCred(roles []string, claims map[string]any) *Credential {
	c := map[string]any{ContextKindClaim: SyncContextKind, CommissionedByClaim: syncClient, "sub": "dyn-1"}
	for k, v := range claims {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	return &Credential{Roles: roles, Claims: c, SyncClient: syncClient}
}

func TestTheSyncCredentialIsItsOwnScope(t *testing.T) {
	for _, roles := range [][]string{nil, {"clients/dyn-1"}} {
		if s := ScopeOf(syncCred(roles, nil)); s.Rule != RuleSync {
			t.Fatalf("%v: %+v", roles, s)
		}
	}
	ci := &Credential{Roles: []string{CIRunRole}, Claims: map[string]any{ContextKindClaim: CIRunContextKind}, SyncClient: syncClient}
	if ScopeOf(ci).Rule == RuleSync {
		t.Fatal("a ci-run token read as the sync")
	}
}

func TestOnlyTheSyncClientsBareTokenIsTheSyncs(t *testing.T) {
	refused := map[string]*Credential{
		"no azp":                  syncCred(nil, map[string]any{CommissionedByClaim: nil}),
		"another commissioner":    syncCred(nil, map[string]any{CommissionedByClaim: "dev-qits-projects"}),
		"azp not a string":        syncCred(nil, map[string]any{CommissionedByClaim: []any{syncClient}}),
		"a role":                  syncCred([]string{"qits:agent"}, nil),
		"another client's role":   syncCred([]string{"clients/dev-qits-maintenance"}, nil),
		"own role and a role":     syncCred([]string{"clients/dyn-1", "qits:system"}, nil),
		"a role and no subject":   syncCred([]string{"clients/"}, map[string]any{"sub": nil}),
		"a git_refs claim":        syncCred(nil, map[string]any{GitRefsClaim: refs("refs/heads/a")}),
		"an empty git_refs claim": syncCred(nil, map[string]any{GitRefsClaim: refs()}),
	}
	noClient := syncCred(nil, nil)
	noClient.SyncClient = " "
	refused["no sync client configured"] = noClient
	for name, c := range refused {
		s := ScopeOf(c)
		if s.Rule != RuleNone || s.Problem != SyncRefusal {
			t.Errorf("%s: %+v", name, s)
		}
		if got := RejectOutsideScope([]Command{update("refs/heads/x")}, s); got == nil {
			t.Errorf("%s: a push went through", name)
		}
	}
	if v := SyncVerdictOf([]string{"qits:agent"}, map[string]any{CommissionedByClaim: syncClient}, syncClient); v != NotSync {
		t.Fatalf("a token of another kind: %v", v)
	}
}

func TestSyncRules(t *testing.T) {
	ff := func(Command) bool { return true }
	notFF := func(c Command) bool { return c.Ref != "refs/heads/a" }
	main := "refs/heads/main"
	del := func(ref string) Command { return Command{Old: sha1, New: zero, Ref: ref} }
	allowed := [][]Command{
		{update(main), update("refs/heads/maintenance/x"), {Old: zero, New: sha1, Ref: "refs/tags/v1"}},
		{del("refs/heads/feature/x"), del("refs/heads/external/x"), del("refs/heads/maintenance/automations/x")},
	}
	for _, push := range allowed {
		if got := SyncRules(push, main, ff); got != nil {
			t.Errorf("%v refused: %v", push, got)
		}
	}
	refused := map[string][]Command{
		"is not a fast-forward":                {update("refs/heads/a")},
		"tags never move":                      {update("refs/tags/v1")},
		"protected ref: refs/heads/trunk":      {del("refs/heads/trunk")},
		"protected ref: refs/heads/main":       {del(main)},
		"protected ref: refs/heads/release/17": {del("refs/heads/release/17")},
		"protected ref: refs/tags/v1":          {del("refs/tags/v1")},
	}
	for want, push := range refused {
		check := ff
		if want == "is not a fast-forward" {
			check = notFF
		}
		got := SyncRules(append(push, update("refs/heads/other")), "refs/heads/trunk", check)
		if len(got) != 2 || !strings.Contains(got[0].Reason, want) || !strings.Contains(got[1].Reason, "refused with the whole push") {
			t.Errorf("%s: %+v", want, got)
		}
	}
}
