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
	// AdminAgentContextKind is an admin agent's own token (qits-5065).
	AdminAgentContextKind = "workspace-admin"
	// AgentIDClaim is an agent's id in its token.
	AgentIDClaim = "agent_id"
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

// AdminAgent is the admin agent a bearer belongs to: a token of the kind
// workspace-admin holding qits:admin-agent. It is the equal of a person with
// qits:admin (owner, 2026-12-27, qits-5558). It answers the name records give
// it and true, else "" and false: agent:<its id>, as qits-idp names it, or
// agent:<its subject> when its token states no id.
func (i *Identity) AdminAgent() (string, bool) {
	if i == nil || claim(i.Payload, ContextKindClaim) != AdminAgentContextKind || !i.HasRole(AdminAgentRole) {
		return "", false
	}
	name := strings.TrimSpace(claim(i.Payload, AgentIDClaim))
	if name == "" {
		name = strings.TrimSpace(i.Subject())
	}
	return "agent:" + name, name != ""
}

// IsDeliveryContext reports the context_kind of a delivery desk's token.
func (i *Identity) IsDeliveryContext() bool {
	return i != nil && claim(i.Payload, ContextKindClaim) == DeskContextKind
}

// IsDeskToken reports a delivery desk's own token, as qits-projects'
// ApproverCheck.desk decides: context_kind desk-delivery, a subject,
// qits:agent and qits:desk, and no client group but its own. It does not say
// whose desk it is: app.IsPlatformDesk tells the platform's.
func (i *Identity) IsDeskToken() bool {
	if !i.IsDeliveryContext() || strings.TrimSpace(i.Subject()) == "" || !i.HasRole(AgentRole) || !i.HasRole(DeskRole) {
		return false
	}
	for _, g := range i.Claims.Groups {
		if strings.HasPrefix(g, ClientRolePrefix) && g != ClientRolePrefix+i.Subject() {
			return false
		}
	}
	return true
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
