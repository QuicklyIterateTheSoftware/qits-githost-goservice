package access

import "strings"

// The claims qits-projects' PersonCheck and ApproverCheck read.
const (
	CredentialTypeClaim = "credential_type"
	ContextKindClaim    = "context_kind"
	// CLICredential is a person's qits CLI token.
	CLICredential = "cli"
	// DeskContextKind is the delivery desk's own token.
	DeskContextKind = "desk-delivery"
)

// Person is the verified person a bearer belongs to, as qits-projects'
// PersonCheck.cliPerson decides: a person's qits CLI token (credential_type
// cli), not an agent's or a workspace's (no context_kind), minted by no
// machine (no clients/ group), holding qits:admin or qits:admin-agent. It
// answers the person's name and true, else "" and false.
//
// qits-projects also takes a browser session it checks with the idp (the
// qits-session cookie). This host reads bearers only. The landing app sends
// one: it signs in with the idp's PKCE client (epic qits-543), and no
// service accepts the cookie alone on its APIs (README, "Direct ingress").
func (i *Identity) Person() (string, bool) {
	if i == nil || claim(i.Payload, CredentialTypeClaim) != CLICredential || i.Payload[ContextKindClaim] != nil {
		return "", false
	}
	admin := false
	for _, g := range i.Claims.Groups {
		if strings.HasPrefix(g, ClientRolePrefix) {
			return "", false
		}
		admin = admin || g == AdminRole || g == AdminAgentRole
	}
	if !admin {
		return "", false
	}
	return i.Name(), i.Name() != ""
}

// DeskOf is the project a delivery desk's own token acts for, as
// qits-projects' ApproverCheck.desk decides: context_kind desk-delivery, a
// subject, qits:agent and qits:desk, no client group but its own, and a
// project claim. It answers "" when the bearer is no desk's.
func (i *Identity) DeskOf() string {
	if i == nil || claim(i.Payload, ContextKindClaim) != DeskContextKind || strings.TrimSpace(i.Subject()) == "" ||
		!i.HasRole(AgentRole) || !i.HasRole(DeskRole) {
		return ""
	}
	for _, g := range i.Claims.Groups {
		if strings.HasPrefix(g, ClientRolePrefix) && g != ClientRolePrefix+i.Subject() {
			return ""
		}
	}
	return strings.TrimSpace(claim(i.Payload, ProjectClaim))
}

// Name is the token's principal name, as MicroProfile JWT reads it: upn,
// else preferred_username, else sub.
func (i *Identity) Name() string {
	if i == nil {
		return ""
	}
	for _, c := range []string{"upn", "preferred_username"} {
		if v := strings.TrimSpace(claim(i.Payload, c)); v != "" {
			return v
		}
	}
	return strings.TrimSpace(i.Subject())
}

func claim(payload map[string]any, name string) string {
	s, _ := payload[name].(string)
	return s
}
