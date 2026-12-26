package refrules

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
)

const sha1 = "1111111111111111111111111111111111111111"
const sha2 = "2222222222222222222222222222222222222222"

func cred(roles []string, claims map[string]any) *Credential {
	if claims == nil {
		claims = map[string]any{}
	}
	return &Credential{Roles: roles, Claims: claims}
}

func refs(list ...string) []any {
	out := []any{}
	for _, r := range list {
		out = append(out, r)
	}
	return out
}

func update(ref string) Command { return Command{Old: sha1, New: sha2, Ref: ref} }

func TestGitRefsDecideWhateverTheRoles(t *testing.T) {
	for _, roles := range [][]string{{"qits:agent"}, {"qits:system"}, {"qits:admin", "qits:system"}} {
		s := ScopeOf(cred(roles, map[string]any{GitRefsClaim: refs("refs/heads/t-1-*")}))
		if s.Rule != RuleGitRefs || !s.Permits("refs/heads/t-1-fix") || s.Permits("refs/heads/main") {
			t.Errorf("roles %v: %+v", roles, s)
		}
	}
}

func TestEntryMatching(t *testing.T) {
	cases := []struct {
		entry, ref string
		want       bool
	}{
		{"refs/heads/a", "refs/heads/a", true},
		{"refs/heads/a", "refs/heads/ab", false},
		{"refs/heads/t-1/*", "refs/heads/t-1/x", true},
		{"refs/heads/t-1/*", "refs/heads/t-1", false},
		{"refs/heads/t-1-*", "refs/heads/t-1-fix", true},
		{"refs/heads/t-1-*", "refs/heads/t-1", false},
		{"refs/heads/*/x", "refs/heads/a/x", false},
		{"refs/tags/*", "refs/tags/v1", false},
		{"refs/heads/*", "refs/tags/v1", false},
	}
	for _, c := range cases {
		if got := Matches(c.entry, c.ref); got != c.want {
			t.Errorf("Matches(%q, %q) = %v", c.entry, c.ref, got)
		}
	}
}

func TestAnEmptyListPushesNothing(t *testing.T) {
	s := ScopeOf(cred([]string{"qits:agent"}, map[string]any{GitRefsClaim: refs()}))
	if s.Permits("refs/heads/x") || s.Allowance() != "this credential may push no ref" {
		t.Fatalf("%+v %q", s, s.Allowance())
	}
}

func TestAnUnreadableListPushesNothing(t *testing.T) {
	for _, claim := range []any{"refs/heads/x", []any{"refs/heads/x", 3.0}} {
		s := ScopeOf(cred([]string{"qits:system"}, map[string]any{GitRefsClaim: claim}))
		if s.Problem != UnreadableGitRefsRefusal {
			t.Errorf("%v: %+v", claim, s)
		}
	}
}

func TestGitRefsComeBeforeThePatternAndThePersonRule(t *testing.T) {
	s := ScopeOf(cred(nil, map[string]any{
		GitRefsClaim: refs("refs/heads/a"), GitRefPatternClaim: ExternalBranchPattern, CredentialTypeClaim: "cli",
	}))
	if s.Rule != RuleGitRefs {
		t.Fatal(s.Rule)
	}
}

func TestWorkstationPattern(t *testing.T) {
	for _, roles := range [][]string{nil, {"qits:system"}, {"qits:admin"}} {
		s := ScopeOf(cred(roles, map[string]any{GitRefPatternClaim: ExternalBranchPattern}))
		if s.Rule != RuleGitRefPattern || !s.Permits("refs/heads/external/x") || s.Permits("refs/heads/main") {
			t.Errorf("%v: %+v", roles, s)
		}
	}
	if s := ScopeOf(cred(nil, map[string]any{GitRefPatternClaim: "refs/heads/*"})); s.Problem != InvalidPatternRefusal {
		t.Errorf("other pattern: %+v", s)
	}
	if s := ScopeOf(cred([]string{ExternalGitRole}, nil)); s.Problem != InvalidPatternRefusal {
		t.Errorf("role without pattern: %+v", s)
	}
	if s := External(ExternalBranchPattern); !s.Permits("refs/heads/external/a") {
		t.Errorf("bootstrap ingress: %+v", s)
	}
}

func TestACliTokenIsAPersonWhateverTheRoles(t *testing.T) {
	for _, roles := range [][]string{nil, {"qits:system"}, {"qits:admin", "qits:system"}} {
		s := ScopeOf(cred(roles, map[string]any{CredentialTypeClaim: "cli"}))
		if s.Rule != RulePerson {
			t.Fatalf("%v: %+v", roles, s)
		}
		for _, c := range []Command{update("refs/heads/main"), update("refs/tags/v1"), update("refs/notes/x"), {Old: sha1, New: zero, Ref: "refs/heads/main"}} {
			if RejectOutsideScope([]Command{c}, s) == nil {
				t.Errorf("person pushed %s", c.Ref)
			}
		}
		if got := RejectOutsideScope([]Command{{Old: sha1, New: zero, Ref: "refs/heads/external/x"}}, s); got != nil {
			t.Errorf("person may delete an external branch: %v", got)
		}
	}
}

func TestClientTokens(t *testing.T) {
	for _, roles := range [][]string{{"qits:agent"}, {"qits:ci-run"}, nil} {
		s := ScopeOf(cred(roles, nil))
		if s.Rule != RuleUnscopedClient || RejectOutsideScope([]Command{update("refs/heads/x")}, s) == nil {
			t.Errorf("%v: %+v", roles, s)
		}
	}
	s := ScopeOf(cred([]string{"qits:system"}, nil))
	if !s.Unrestricted() || !s.TokenBypassAllowed() || RejectOutsideScope([]Command{update("refs/heads/main"), update("refs/tags/x"), {Old: sha1, New: zero, Ref: "refs/tags/y"}}, s) != nil {
		t.Errorf("service client: %+v", s)
	}
	if ScopeOf(cred([]string{"qits:agent"}, map[string]any{GitRefsClaim: refs("refs/heads/a")})).TokenBypassAllowed() {
		t.Error("only rule four may use the push token")
	}
}

func TestADeskAdminNeverPushes(t *testing.T) {
	s := ScopeOf(cred([]string{DeskAdminRole, "qits:agent", "qits:system"}, map[string]any{GitRefsClaim: refs("refs/heads/*")}))
	got := RejectOutsideScope([]Command{update("refs/heads/a"), update(MaintenanceAutomationPrefix + "x")}, s)
	if len(got) != 2 || got[0].Reason != DeskAdminRefusal || got[1].Reason != DeskAdminRefusal {
		t.Fatalf("%+v", got)
	}
}

func TestANilCredentialPushesNothing(t *testing.T) {
	got := RejectOutsideScope([]Command{update("refs/heads/a")}, ScopeOf(nil))
	if len(got) != 1 || got[0].Reason != NoIdentityRefusal {
		t.Fatalf("%+v", got)
	}
}

func bumpRun(entries ...string) *Credential {
	return cred([]string{CIRunRole}, map[string]any{GitRefsClaim: refs(entries...), ContextKindClaim: CIRunContextKind})
}

func TestMaintenanceBranches(t *testing.T) {
	branch := MaintenanceAutomationPrefix + "dependency-bump/1"
	s := ScopeOf(bumpRun(branch))
	for _, c := range []Command{{Old: zero, New: sha1, Ref: branch}, update(branch), {Old: sha1, New: zero, Ref: branch}} {
		if got := RejectOutsideScope([]Command{c}, s); got != nil {
			t.Errorf("bump run %s: %v", c.Kind(), got)
		}
	}
	group := MaintenanceBranchPrefix + "group"
	if got := RejectOutsideScope([]Command{update(group)}, ScopeOf(bumpRun(group))); len(got) != 1 || !strings.Contains(got[0].Reason, "retired in qits-1133") {
		t.Errorf("group branch: %v", got)
	}
	for _, entry := range []string{MaintenanceBranchPrefix + "*", "refs/heads/*", MaintenanceAutomationPrefix + "*"} {
		if RejectOutsideScope([]Command{update(branch)}, ScopeOf(bumpRun(entry))) == nil {
			t.Errorf("prefix entry %s covered the maintenance branch", entry)
		}
	}
	notCI := cred([]string{CIRunRole}, map[string]any{GitRefsClaim: refs(branch), ContextKindClaim: "bootstrap-publish"})
	if RejectOutsideScope([]Command{update(branch)}, ScopeOf(notCI)) == nil {
		t.Error("ci-run role without the ci-run context kind pushed a maintenance branch")
	}
	agent := cred([]string{"qits:agent"}, map[string]any{GitRefsClaim: refs(branch)})
	if RejectOutsideScope([]Command{update(branch)}, ScopeOf(agent)) == nil {
		t.Error("agent pushed a maintenance branch")
	}
	system := ScopeOf(cred([]string{"qits:system"}, nil))
	if RejectOutsideScope([]Command{update(branch)}, system) == nil || RejectOutsideScope([]Command{update("refs/heads/main")}, system) != nil {
		t.Error("service client: refused on maintenance, unrestricted elsewhere")
	}
	mixed := RejectOutsideScope([]Command{update("refs/heads/main"), update(branch)}, system)
	if len(mixed) != 2 || !strings.HasPrefix(mixed[0].Reason, "refused with the whole push, because "+branch) {
		t.Errorf("mixed: %+v", mixed)
	}
}

// refs/qits/ is the githost's own (qits-5025): no credential moves a ref there.
func TestNobodyPushesAReservedRef(t *testing.T) {
	kept := ReservedPrefix + "given-up/a/" + sha1
	wide := Scope{Rule: RuleGitRefs, Holder: "x", Refs: []string{"refs/*", "refs/heads/*"}}
	for name, s := range map[string]Scope{
		"service": ScopeOf(cred([]string{SystemRole}, nil)),
		"agent":   ScopeOf(cred([]string{"qits:agent"}, map[string]any{GitRefsClaim: refs("refs/heads/*", kept)})),
		"person":  ScopeOf(cred(nil, map[string]any{CredentialTypeClaim: "cli"})),
		"desk":    ScopeOf(cred([]string{DeskAdminRole}, nil)),
		"wide":    wide,
	} {
		for _, c := range []Command{update(kept), {Old: zero, New: sha1, Ref: kept}, {Old: sha1, New: zero, Ref: kept}, update("refs/qits"), update("refs/qits/x")} {
			if RejectOutsideScope([]Command{c}, s) == nil {
				t.Errorf("%s may %s %s", name, c.Kind(), c.Ref)
			}
		}
	}
	got := RejectOutsideScope([]Command{update("refs/heads/a"), update(kept)}, ScopeOf(cred([]string{SystemRole}, nil)))
	if len(got) != 2 || !strings.HasPrefix(got[0].Reason, "refused with the whole push, because "+kept) || got[1].Reason != ReservedRefusal(kept) {
		t.Fatalf("%+v", got)
	}
	if Reserved("refs/qits-probe/twin") || Reserved("refs/heads/refs/qits/x") {
		t.Fatal("a ref beside refs/qits/ is reserved")
	}
}

func TestAMixedPushIsRefusedWhole(t *testing.T) {
	s := ScopeOf(cred([]string{"qits:agent"}, map[string]any{GitRefsClaim: refs("refs/heads/a")}))
	got := RejectOutsideScope([]Command{update("refs/heads/a"), update("refs/heads/main")}, s)
	if len(got) != 2 ||
		got[0].Reason != "refused with the whole push, because refs/heads/main is outside the push scope: this credential may push only refs/heads/a" ||
		got[1].Reason != "refs/heads/main is outside the push scope: this credential may push only refs/heads/a" {
		t.Fatalf("%+v", got)
	}
}

func TestALongScopeIsShortened(t *testing.T) {
	s := ScopeOf(cred(nil, map[string]any{GitRefsClaim: refs("refs/heads/1", "refs/heads/2", "refs/heads/3", "refs/heads/4", "refs/heads/5", "refs/heads/6", "refs/heads/7")}))
	if got := s.Allowance(); got != "this credential may push only refs/heads/1, refs/heads/2, refs/heads/3, refs/heads/4, refs/heads/5 and 2 more" {
		t.Fatal(got)
	}
}

func TestProtection(t *testing.T) {
	main := "refs/heads/main"
	ff := func(Command) bool { return true }
	notFF := func(Command) bool { return false }
	p := Protection{Ref: main, PushToken: "secret", TokenBypassAllowed: true}
	if got := p.Check([]Command{{Old: zero, New: sha1, Ref: main}}, nil, ff); got != nil {
		t.Errorf("create refused: %v", got)
	}
	if got := p.Check([]Command{update(main), update("refs/heads/other")}, nil, ff); len(got) != 1 || !strings.Contains(got[0].Reason, "updating it directly is refused") {
		t.Errorf("update: %v", got)
	}
	if got := p.Check([]Command{update(main)}, []string{ReleaseOption}, ff); got != nil {
		t.Errorf("release ff: %v", got)
	}
	if got := p.Check([]Command{update(main)}, []string{ReleaseOption}, notFF); len(got) != 1 || !strings.Contains(got[0].Reason, "fast-forward only") {
		t.Errorf("release non-ff: %v", got)
	}
	if got := p.Check([]Command{{Old: sha1, New: zero, Ref: main}}, []string{ReleaseOption}, ff); len(got) != 1 || !strings.Contains(got[0].Reason, "never deletes it") {
		t.Errorf("release delete: %v", got)
	}
	if got := p.Check([]Command{update(main)}, []string{TokenOptionPrefix + "secret"}, notFF); got != nil {
		t.Errorf("token: %v", got)
	}
	if got := p.Check([]Command{update(main)}, []string{TokenOptionPrefix + "wrong"}, ff); len(got) != 1 || !strings.Contains(got[0].Reason, "does not match") {
		t.Errorf("wrong token: %v", got)
	}
	scoped := Protection{Ref: main, PushToken: "secret"}
	if got := scoped.Check([]Command{update(main)}, []string{TokenOptionPrefix + "secret"}, ff); len(got) != 1 || !strings.Contains(got[0].Reason, "only from a platform service client") {
		t.Errorf("scoped token: %v", got)
	}
	none := Protection{Ref: main, TokenBypassAllowed: true}
	if got := none.Check([]Command{update(main)}, []string{TokenOptionPrefix + "x"}, ff); len(got) != 1 || !strings.Contains(got[0].Reason, "no push token configured") {
		t.Errorf("no token configured: %v", got)
	}
	if got := (Protection{}).Check([]Command{update(main)}, nil, ff); got != nil {
		t.Errorf("unprotected: %v", got)
	}
}

// TestCommitMessageVectors reads the table shared with the Java githost and
// qits-projects-service.
func TestCommitMessageVectors(t *testing.T) {
	f, err := os.Open("testdata/commit-message-vectors.tsv")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	n := 0
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") || line == "" {
			continue
		}
		cols := strings.SplitN(line, "\t", 3)
		if len(cols) < 2 {
			t.Fatalf("bad line %q", line)
		}
		message := ""
		if len(cols) == 3 {
			message = strings.ReplaceAll(cols[2], `\n`, "\n")
		}
		parents, _ := strconv.Atoi(cols[1])
		want := cols[0]
		if want == "NONE" {
			want = ""
		}
		if got := Classify(message, parents); got != want {
			t.Errorf("%q with %d parents: got %q, want %q", message, parents, got, want)
		}
		n++
	}
	if n < 40 {
		t.Fatalf("only %d vectors", n)
	}
}

func TestExplanation(t *testing.T) {
	var offenders []Offender
	for i := 0; i < 12; i++ {
		offenders = append(offenders, Offender{SHA: sha1, Subject: "bad"})
	}
	lines := strings.Join(Explanation(offenders, false), "\n")
	if !strings.Contains(lines, "... and 2 more") || !strings.Contains(lines, "SUBJECT: term(") {
		t.Fatal(lines)
	}
}

func TestDeletingTheProtectedRefIsRefused(t *testing.T) {
	p := Protection{Ref: "refs/heads/main"}
	got := p.Check([]Command{{Old: sha1, New: zero, Ref: "refs/heads/main"}}, nil, func(Command) bool { return true })
	if len(got) != 1 || !strings.Contains(got[0].Reason, "deleting it directly is refused") {
		t.Fatalf("%v", got)
	}
}

// A service client may push anything; a scope with a problem pushes
// nothing, whatever its list says.
func TestPermitsServiceClientsAndRefusesProblems(t *testing.T) {
	if !(Scope{Rule: RuleServiceClient}).Permits("refs/heads/main") {
		t.Fatal("a service client was refused")
	}
	if (Scope{Rule: RuleGitRefs, Refs: []string{"refs/heads/*"}, Problem: InvalidPatternRefusal}).Permits("refs/heads/a") {
		t.Fatal("a scope with a problem permitted a ref")
	}
}

// Over the cap the explanation says why nothing was checked and lists no commit.
func TestExplanationOfAPushOverTheCap(t *testing.T) {
	lines := strings.Join(Explanation([]Offender{{SHA: sha1, Subject: "bad"}}, true), "\n")
	if !strings.Contains(lines, fmt.Sprintf("more than %d commits", WalkCap)) || strings.Contains(lines, "bad") {
		t.Fatal(lines)
	}
}

func TestComplies(t *testing.T) {
	if !Complies("feat(qits-1): a", 1) {
		t.Error("a conventional subject does not comply")
	}
	if Complies("did stuff", 1) {
		t.Error("a free subject complies")
	}
}
