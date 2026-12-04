package refrules

import (
	"strings"
	"testing"
)

// qits:system decides first: its git_refs, kind or other roles do not narrow it.
func TestQitsSystemIsItsOwnScope(t *testing.T) {
	for _, c := range []*Credential{
		cred([]string{SystemRole}, nil),
		cred([]string{SystemRole}, map[string]any{GitRefsClaim: refs("refs/heads/a")}),
		cred([]string{SystemRole, DeskAdminRole}, nil),
		cred([]string{SystemRole}, map[string]any{ContextKindClaim: "githost-sync"}),
	} {
		s := ScopeOf(c)
		if s.Rule != RuleSystem || !s.Permits("refs/heads/anything") || !s.AdmitsMaintenance("refs/heads/maintenance/x") {
			t.Errorf("%+v: %+v", c, s)
		}
	}
	for _, c := range []*Credential{
		cred(nil, map[string]any{ContextKindClaim: "githost-sync"}),
		cred([]string{CIRunRole}, map[string]any{ContextKindClaim: CIRunContextKind}),
	} {
		if ScopeOf(c).Rule == RuleSystem {
			t.Errorf("%+v read as qits:system", c)
		}
	}
}

func TestSystemRules(t *testing.T) {
	ff := func(Command) bool { return true }
	notFF := func(c Command) bool { return c.Ref != "refs/heads/a" }
	main := "refs/heads/main"
	del := func(ref string) Command { return Command{Old: sha1, New: zero, Ref: ref} }
	allowed := [][]Command{
		{update(main), update("refs/heads/maintenance/x"), {Old: zero, New: sha1, Ref: "refs/tags/v1"}},
		{del("refs/heads/feature/x"), del("refs/heads/external/x"), del("refs/heads/maintenance/automations/x")},
	}
	for _, push := range allowed {
		if got := SystemRules(push, main, ff); got != nil {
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
		got := SystemRules(append(push, update("refs/heads/other")), "refs/heads/trunk", check)
		if len(got) != 2 || !strings.Contains(got[0].Reason, want) || !strings.Contains(got[1].Reason, "refused with the whole push") {
			t.Errorf("%s: %+v", want, got)
		}
	}
}
