package refrules

import (
	"strings"
	"testing"
)

func TestTheSyncCredentialIsItsOwnScope(t *testing.T) {
	s := ScopeOf(cred(nil, map[string]any{ContextKindClaim: SyncContextKind, GitRefsClaim: refs("refs/heads/a")}))
	if s.Rule != RuleSync {
		t.Fatalf("%+v", s)
	}
	if ScopeOf(cred([]string{CIRunRole}, map[string]any{ContextKindClaim: CIRunContextKind})).Rule == RuleSync {
		t.Fatal("a ci-run token read as the sync")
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
