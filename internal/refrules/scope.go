// Package refrules decides which refs a push may move. It is the Go port of
// the Java githost's RefScopeHook (which refs a credential may push),
// ProtectedRefHook (the default branch's seatbelt) and CommitMessageHook
// (every new commit's message has an accepted form). The decisions are pure
// functions; package hooks runs them inside git's receive hooks.
package refrules

import (
	"fmt"
	"slices"
	"strings"
)

// The names the rules read, as the Java githost spells them.
const (
	ExternalBranchPrefix        = "refs/heads/external/"
	ExternalBranchPattern       = ExternalBranchPrefix + "*"
	DeskAdminRole               = "qits:desk-admin"
	DeskAdminRefusal            = "qits:desk-admin never pushes (qits-1621)"
	GitRefsClaim                = "git_refs"
	GitRefPatternClaim          = "git_ref_pattern"
	CredentialTypeClaim         = "credential_type"
	ExternalGitRole             = "qits:git:external"
	SystemRole                  = "qits:system"
	MaintenanceBranchPrefix     = "refs/heads/maintenance/"
	MaintenanceAutomationPrefix = MaintenanceBranchPrefix + "automations/"
	CIRunRole                   = "qits:ci-run"
	ContextKindClaim            = "context_kind"
	CIRunContextKind            = "ci-run"

	// ReservedPrefix is the githost's own refs: the commits kept of deleted
	// branches (qits-5025). No push moves one, whatever the credential.
	ReservedPrefix = "refs/qits/"

	InvalidPatternRefusal    = "an external workstation credential without a valid git_ref_pattern claim may push nothing"
	UnreadableGitRefsRefusal = "this credential's git_refs claim is not a list of refs, so it may push nothing"
	NoIdentityRefusal        = "this push has no verified identity, so it may push nothing"
	UnscopedClientRefusal    = "a client token with no git_refs claim and without qits:system may push nothing"
)

const branchPrefix = "refs/heads/"

const listedEntries = 5

// Rule names which row of the scope table decided.
type Rule string

// The rows, in the Java githost's names.
const (
	RuleGitRefs        Rule = "GIT_REFS"
	RuleGitRefPattern  Rule = "GIT_REF_PATTERN"
	RulePerson         Rule = "PERSON"
	RuleServiceClient  Rule = "SERVICE_CLIENT"
	RuleUnscopedClient Rule = "UNSCOPED_CLIENT"
	RuleNone           Rule = "NONE"
	RuleDeskAdmin      Rule = "DESK_ADMIN"
)

// Scope is what one push's credential may move. It is decided at the HTTP
// boundary and handed to the receive hooks as a value (JSON in the
// environment); the hooks never see the credential itself.
type Scope struct {
	Rule            Rule     `json:"rule"`
	Holder          string   `json:"holder"`
	Refs            []string `json:"refs"`
	Problem         string   `json:"problem,omitempty"`
	MaintenanceRefs []string `json:"maintenanceRefs,omitempty"`
}

// Credential is the verified identity behind a push.
type Credential struct {
	// Roles is the token's groups claim.
	Roles []string
	// Claims is the token's whole payload.
	Claims map[string]any
}

func (c *Credential) hasRole(role string) bool { return c != nil && slices.Contains(c.Roles, role) }

// External is the scope of a workstation credential granted pattern.
func External(pattern string) Scope {
	holder := "an external workstation credential"
	if pattern == ExternalBranchPattern {
		return Scope{Rule: RuleGitRefPattern, Holder: holder, Refs: []string{ExternalBranchPattern}}
	}
	return Scope{Rule: RuleGitRefPattern, Holder: holder, Refs: []string{}, Problem: InvalidPatternRefusal}
}

// Nothing is the scope of a push with no verified identity.
func Nothing() Scope {
	return Scope{Rule: RuleNone, Holder: "this push", Refs: []string{}, Problem: NoIdentityRefusal}
}

// ScopeOf decides the scope of a credential; nil is no identity. The first
// row that fits decides, as in RefScopeHook.scopeOf.
func ScopeOf(c *Credential) Scope {
	if c == nil {
		return Nothing()
	}
	if c.hasRole(DeskAdminRole) {
		return Scope{Rule: RuleDeskAdmin, Holder: DeskAdminRole, Refs: []string{}, Problem: DeskAdminRefusal}
	}
	if claim, ok := c.Claims[GitRefsClaim]; ok {
		scope := gitRefs(claim)
		if maintenancePusher(c) {
			for _, ref := range scope.Refs {
				if strings.HasPrefix(ref, MaintenanceAutomationPrefix) && !strings.Contains(ref, "*") {
					scope.MaintenanceRefs = append(scope.MaintenanceRefs, ref)
				}
			}
		}
		return scope
	}
	if pattern, ok := c.Claims[GitRefPatternClaim]; ok || c.hasRole(ExternalGitRole) {
		text, _ := pattern.(string)
		return External(text)
	}
	if _, ok := c.Claims[CredentialTypeClaim]; ok {
		return Scope{Rule: RulePerson, Holder: "a person's credential", Refs: []string{ExternalBranchPattern}}
	}
	if c.hasRole(SystemRole) {
		return Scope{Rule: RuleServiceClient, Holder: "a platform service client", Refs: []string{}}
	}
	return Scope{Rule: RuleUnscopedClient, Holder: "this credential", Refs: []string{}, Problem: UnscopedClientRefusal}
}

func maintenancePusher(c *Credential) bool {
	kind, _ := c.Claims[ContextKindClaim].(string)
	return c.hasRole(CIRunRole) && kind == CIRunContextKind
}

func gitRefs(claim any) Scope {
	holder := "this credential"
	entries, ok := claim.([]any)
	if !ok {
		return Scope{Rule: RuleGitRefs, Holder: holder, Refs: []string{}, Problem: UnreadableGitRefsRefusal}
	}
	refs := []string{}
	for _, e := range entries {
		ref, ok := e.(string)
		if !ok {
			return Scope{Rule: RuleGitRefs, Holder: holder, Refs: []string{}, Problem: UnreadableGitRefsRefusal}
		}
		refs = append(refs, ref)
	}
	return Scope{Rule: RuleGitRefs, Holder: holder, Refs: refs}
}

// Unrestricted reports the platform service client row: it may push any ref.
func (s Scope) Unrestricted() bool { return s.Rule == RuleServiceClient }

// TokenBypassAllowed reports whether `-o qits.token=` may be honoured: only
// for a platform service client.
func (s Scope) TokenBypassAllowed() bool { return s.Rule == RuleServiceClient }

// AdmitsMaintenance reports whether ref is outside refs/heads/maintenance/
// or listed exactly for a maintenance bump run.
func (s Scope) AdmitsMaintenance(ref string) bool {
	return !strings.HasPrefix(ref, MaintenanceBranchPrefix) || slices.Contains(s.MaintenanceRefs, ref)
}

// Permits reports whether the scope covers ref.
func (s Scope) Permits(ref string) bool {
	if s.Unrestricted() {
		return true
	}
	if s.Problem != "" {
		return false
	}
	for _, entry := range s.Refs {
		if Matches(entry, ref) {
			return true
		}
	}
	return false
}

// Allowance says what the scope may push, for a refusal message.
func (s Scope) Allowance() string {
	if len(s.Refs) == 0 {
		return s.Holder + " may push no ref"
	}
	n := min(listedEntries, len(s.Refs))
	listed := strings.Join(s.Refs[:n], ", ")
	more := ""
	if extra := len(s.Refs) - listedEntries; extra > 0 {
		more = fmt.Sprintf(" and %d more", extra)
	}
	return s.Holder + " may push only " + listed + more
}

// Matches reports whether a git_refs entry covers ref: the exact ref, or any
// ref starting with what precedes a trailing '*'. Only branch entries count.
func Matches(entry, ref string) bool {
	if !strings.HasPrefix(entry, branchPrefix) {
		return false
	}
	star := strings.IndexByte(entry, '*')
	if star < 0 {
		return entry == ref
	}
	if star != len(entry)-1 {
		return false
	}
	return strings.HasPrefix(ref, entry[:star])
}

// Command is one ref update of a push.
type Command struct {
	Old string
	New string
	Ref string
}

// Kind is CREATE, UPDATE or DELETE. New decides first: git also deletes a
// branch for a client that sends zeros for its old commit.
func (c Command) Kind() string {
	switch {
	case c.New == zero:
		return "DELETE"
	case c.Old == zero:
		return "CREATE"
	}
	return "UPDATE"
}

const zero = "0000000000000000000000000000000000000000"

// Refusal is the reason one ref of a push is refused.
type Refusal struct {
	Ref    string
	Reason string
}

// RejectOutsideScope refuses the whole push when any ref is outside the
// scope: every ref gets a reason. It returns nil when the scope covers the
// push. The desk-admin check comes first, then the reserved refs, then the
// maintenance branches.
func RejectOutsideScope(commands []Command, s Scope) []Refusal {
	if s.Rule == RuleDeskAdmin {
		return all(commands, func(Command) string { return DeskAdminRefusal })
	}
	firstRefused := ""
	for _, c := range commands {
		if Reserved(c.Ref) {
			firstRefused = c.Ref
			break
		}
	}
	if firstRefused != "" {
		return all(commands, func(c Command) string {
			if Reserved(c.Ref) {
				return ReservedRefusal(c.Ref)
			}
			return "refused with the whole push, because " + ReservedRefusal(firstRefused)
		})
	}
	for _, c := range commands {
		if !s.AdmitsMaintenance(c.Ref) {
			firstRefused = c.Ref
			break
		}
	}
	if firstRefused != "" {
		return all(commands, func(c Command) string {
			if s.AdmitsMaintenance(c.Ref) {
				return "refused with the whole push, because " + MaintenanceRefusal(firstRefused)
			}
			return MaintenanceRefusal(c.Ref)
		})
	}
	if s.Unrestricted() {
		return nil
	}
	if s.Problem != "" {
		return all(commands, func(Command) string { return s.Problem })
	}
	for _, c := range commands {
		if !s.Permits(c.Ref) {
			firstRefused = c.Ref
			break
		}
	}
	if firstRefused == "" {
		return nil
	}
	allowance := s.Allowance()
	return all(commands, func(c Command) string {
		if s.Permits(c.Ref) {
			return "refused with the whole push, because " + firstRefused + " is outside the push scope: " + allowance
		}
		return c.Ref + " is outside the push scope: " + allowance
	})
}

// Reserved reports whether ref is one of the githost's own, or takes the place
// of their directory.
func Reserved(ref string) bool {
	return strings.HasPrefix(ref+"/", ReservedPrefix)
}

// ReservedRefusal is why ref under refs/qits/ is refused.
func ReservedRefusal(ref string) string {
	return ref + " is the git host's own: it keeps the commits of deleted branches under " + ReservedPrefix +
		", and no credential may push, update or delete one"
}

// MaintenanceRefusal is why ref under refs/heads/maintenance/ is refused.
func MaintenanceRefusal(ref string) string {
	if strings.HasPrefix(ref, MaintenanceAutomationPrefix) {
		return ref + " is managed by qits-maintenance and may be pushed only by its bump runs: push your" +
			" own branch and join the release request (qits release-request join)"
	}
	return ref + " is a maintenance/<group> branch; group branches were retired in qits-1133 and no" +
		" credential may push, update or delete one"
}

func all(commands []Command, reason func(Command) string) []Refusal {
	out := make([]Refusal, 0, len(commands))
	for _, c := range commands {
		out = append(out, Refusal{Ref: c.Ref, Reason: reason(c)})
	}
	return out
}
