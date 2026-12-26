// Package access decides who a request is and what it may reach. A caller
// proves itself with an idp bearer: in an Authorization: Bearer header, or as
// the password of HTTP Basic, which is what git's credential helpers send.
// The platform edge rewrites a Basic pair into a bearer before it reaches
// this service; accepting a token as a Basic password as well keeps a direct
// call working.
package access

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// The roles the path policies name, as the Java githost's
// application.properties does.
var (
	// GitRoles open /git and /git/*.
	GitRoles = []string{"qits:admin", "qits:admin-agent", "qits:system", "qits:git:external", "qits:agent", "qits:ci-run", ReadRole}
	// BrowseRoles open /githost/api/repositories/* and /githost/api/loc.
	BrowseRoles = []string{"qits:admin", "qits:admin-agent", "qits:system", "qits:agent", "qits:desk-admin"}
	// MachineRole opens the git primitives (merges, tags, commits, branch deletes).
	MachineRole = "qits:system"
	// AgentRole may also read a branch.
	AgentRole = "qits:agent"
	// AdminRole, AdminAgentRole, DeskAdminRole and DeskRole are the people's
	// and the agents' roles qits-projects' repository writes name.
	AdminRole      = "qits:admin"
	AdminAgentRole = "qits:admin-agent"
	DeskAdminRole  = "qits:desk-admin"
	// DeskRole is a delivery desk, bound to its token's project claim
	// (IsDesk, CoversProject) unless it is the platform's.
	DeskRole = "qits:desk"
)

// ReadRole is qits-idp's repo-read token (qits-3509): it may fetch the one
// repository its project and repository claims name, and nothing else. /git
// admits it (GitRoles) for info/refs and upload-pack only (IsReadOnly); no
// other route names it.
const ReadRole = "qits:git:read"

// ReadOnlyRefusal is the 403 a read-only token gets for a push.
const ReadOnlyRefusal = "the token may only read its repository"

// IsReadOnly reports a read-only token: ReadRole and no other role that
// opens /git. Such a token reaches one repository and pushes nothing.
func (i *Identity) IsReadOnly() bool {
	if !i.HasRole(ReadRole) {
		return false
	}
	for _, r := range GitRoles {
		if r != ReadRole && i.HasRole(r) {
			return false
		}
	}
	return true
}

// ProjectClaim is the claim naming the project a token may act in; "*"
// covers every project.
const ProjectClaim = "project"

// IsDesk reports a delivery desk: qits:desk without a wider role
// (qits-projects' AgentAccess.isDesk). A desk acts in its own project
// only, the platform's in every one (app.DeskMayActIn).
func (i *Identity) IsDesk() bool {
	return i.HasRole(DeskRole) && !i.HasAny([]string{AdminRole, AdminAgentRole, MachineRole})
}

// NamesProject reports whether the token has a project claim. An absent, null
// or blank one is none; a value that is no string is one, an empty list too.
func (i *Identity) NamesProject() bool {
	if i == nil {
		return false
	}
	switch v := i.Payload[ProjectClaim].(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(v) != ""
	}
	return true
}

// CoversProject reports whether the token's project claim covers project.
func (i *Identity) CoversProject(project string) bool {
	if i == nil || project == "" {
		return false
	}
	claim, _ := i.Payload[ProjectClaim].(string)
	return claim == "*" || claim == project
}

// ClientRolePrefix is the prefix of an idp client's self-role.
const ClientRolePrefix = "clients/"

// Verifier checks a raw bearer. *auth.Validator is one.
type Verifier interface {
	Validate(ctx context.Context, raw string) (*auth.Claims, error)
}

// Identity is a verified caller.
type Identity struct {
	Claims *auth.Claims
	// Payload is the token's whole payload, for the claims auth.Claims does
	// not name (git_refs, git_ref_pattern, context_kind).
	Payload map[string]any
}

// HasRole reports whether the caller holds role.
func (i *Identity) HasRole(role string) bool {
	return i != nil && slices.Contains(i.Claims.Groups, role)
}

// HasAny reports whether the caller holds one of roles.
func (i *Identity) HasAny(roles []string) bool {
	for _, r := range roles {
		if i.HasRole(r) {
			return true
		}
	}
	return false
}

// Subject is the token's sub claim.
func (i *Identity) Subject() string {
	if i == nil {
		return ""
	}
	return i.Claims.Subject
}

// Credential is the identity as the ref rules read it; nil for no identity.
func (i *Identity) Credential() *refrules.Credential {
	if i == nil {
		return nil
	}
	return &refrules.Credential{Roles: i.Claims.Groups, Claims: i.Payload}
}

type identityKey struct{}

// With puts an identity on the context.
func With(ctx context.Context, id *Identity) context.Context {
	return context.WithValue(ctx, identityKey{}, id)
}

// From returns the identity on the context, or nil.
func From(ctx context.Context) *Identity {
	id, _ := ctx.Value(identityKey{}).(*Identity)
	return id
}

// Authenticator identifies callers.
type Authenticator struct {
	Verifier Verifier
	// Reach decides a token bound to one repository (RepositoryClaim) on
	// the REST APIs; nil refuses every bound token there.
	Reach Reach
	// Resolve puts the repository's id in the place of a name on the REST
	// APIs (an *Unresolved error when it leads to none); nil takes ids only.
	Resolve func(r *http.Request) error
}

// ErrUnavailable means the bearer could not be checked now (the idp is
// unreachable): a 503, never a 401.
var ErrUnavailable = errors.New("access: cannot check the bearer now")

// Identify returns the caller, nil when the request carries no credential,
// auth.ErrUnauthenticated (wrapped) for a credential that does not verify,
// or ErrUnavailable.
func (a *Authenticator) Identify(r *http.Request) (*Identity, error) {
	raw, ok := token(r)
	if !ok {
		return nil, nil
	}
	claims, err := a.Verifier.Validate(r.Context(), raw)
	if err != nil {
		if errors.Is(err, auth.ErrUnauthenticated) {
			return nil, err
		}
		return nil, ErrUnavailable
	}
	return &Identity{Claims: claims, Payload: payload(raw)}, nil
}

// token reads the bearer: Authorization: Bearer <jwt>, or Basic with a JWT
// as the password.
func token(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	scheme, value, ok := strings.Cut(h, " ")
	if !ok {
		return "", false
	}
	value = strings.TrimSpace(value)
	switch strings.ToLower(scheme) {
	case "bearer":
		return value, value != ""
	case "basic":
		decoded, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return "", false
		}
		_, password, ok := strings.Cut(string(decoded), ":")
		if !ok || strings.Count(password, ".") != 2 {
			return "", false
		}
		return password, true
	}
	return "", false
}

func payload(raw string) map[string]any {
	parts := strings.Split(raw, ".")
	out := map[string]any{}
	if len(parts) != 3 {
		return out
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return out
	}
	_ = json.Unmarshal(body, &out)
	return out
}

// Challenge writes a 401 that both git (Basic, so its credential helper
// answers) and API clients (Bearer) understand.
func Challenge(w http.ResponseWriter, msg string) {
	w.Header().Add("WWW-Authenticate", `Basic realm="qits"`)
	w.Header().Add("WWW-Authenticate", `Bearer realm="qits"`)
	http.Error(w, msg, http.StatusUnauthorized)
}

// Require admits a caller holding one of roles (qits:system always,
// owner ruling qits-3092), settles the request's call chain for it
// (auth.SettleChain) and puts the identity on the request context. It
// answers 401 without a valid credential, 403 with the wrong roles and 503
// when the credential cannot be checked.
//
// A token bound to one repository (RepositoryClaim) is admitted only on a
// route that names its own repository as {repoId}; anywhere else it gets a
// 403 (ScopeRefusal).
func (a *Authenticator) Require(roles ...string) func(http.Handler) http.Handler {
	return a.require(roles, true)
}

// RequireForGit is Require without the repository rule: the /git handler
// finds the repository from the path itself and checks the claim there.
func (a *Authenticator) RequireForGit(roles ...string) func(http.Handler) http.Handler {
	return a.require(roles, false)
}

func (a *Authenticator) require(roles []string, repositoryRule bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, err := a.Identify(r)
			switch {
			case errors.Is(err, ErrUnavailable):
				http.Error(w, "cannot check the bearer now", http.StatusServiceUnavailable)
				return
			case err != nil:
				Challenge(w, "invalid credential")
				return
			case id == nil:
				Challenge(w, "credential required")
				return
			}
			if !id.HasRole(auth.RoleSystem) && !id.HasAny(roles) {
				http.Error(w, "the token's roles do not allow this", http.StatusForbidden)
				return
			}
			if repositoryRule && (!a.resolved(w, r, id) || !a.reaches(w, r, id)) {
				return
			}
			// The bearer is checked here, never in auth.Validator.Middleware,
			// so the chain httpx.Middleware left anonymous is settled here:
			// a plain service client keeps the chain it stated, anyone else
			// starts its own on behalf of its sub (qits-3430, qits-3442).
			ctx := auth.SettleChain(r.Context(), id.Claims)
			next.ServeHTTP(w, r.WithContext(With(ctx, id)))
		})
	}
}
