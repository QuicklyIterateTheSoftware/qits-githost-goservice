package access

import (
	"context"
	"net/http"
	"regexp"
	"strings"
)

// RepositoryClaim binds a token to one repository (qits-3509): the
// githost's repositoryId, a JSON string. qits-idp states it on a release
// step's token. A token without it is not bound to a repository.
//
// qits-integrations-golib's auth.Claims does not name it yet, so it is read
// from the token's payload here.
const RepositoryClaim = "repository"

// ScopeRefusal is the 403 a token bound to one repository gets for anything
// else. It says nothing about whether the other repository exists.
const ScopeRefusal = "the token is bound to one repository and may not reach this"

var repositoryIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// BoundRepository reads the repository claim. bound is false when the token
// has no such claim. When bound, repoID is the repository's id in lower
// case, or "" when the claim is not one UUID as a string (a list, "*", an
// empty string): such a token reaches no repository.
func (i *Identity) BoundRepository() (repoID string, bound bool) {
	if i == nil {
		return "", false
	}
	raw, ok := i.Payload[RepositoryClaim]
	if !ok {
		return "", false
	}
	s, _ := raw.(string)
	if !repositoryIDPattern.MatchString(s) {
		return "", true
	}
	return strings.ToLower(s), true
}

// NamesRepository reports whether the token may name repoID: true for a
// token not bound to a repository, else true only when its claim is repoID.
// The project check is the caller's (Authenticator.Reach, app.Deps.Reaches).
func (i *Identity) NamesRepository(repoID string) bool {
	bound, ok := i.BoundRepository()
	if !ok {
		return true
	}
	return bound != "" && strings.EqualFold(bound, repoID)
}

// Reach decides whether a token bound to one repository may reach repoID:
// the claim names it and the token's project claim covers its project.
// An error means it cannot be decided now (a 503).
type Reach func(ctx context.Context, id *Identity, repoID string) (bool, error)

// reaches is Require's repository rule. A token not bound to a repository
// passes. A bound one passes only on a read (GET or HEAD) of a route that
// names one repository by its {repoId} path value, when that is its own
// repository (Reach). Every other route refuses it: the lists, and every
// write, since a write may reach further than its repository (a catalog
// write moves the wrapper, a fold reads the submodules' tags). A handler
// that reads another repository than {repoId} checks that one itself
// (app.Deps.Reaches).
func (a *Authenticator) reaches(w http.ResponseWriter, r *http.Request, id *Identity) bool {
	if _, bound := id.BoundRepository(); !bound {
		return true
	}
	repoID := r.PathValue("repoId")
	if r.Method != http.MethodGet && r.Method != http.MethodHead || repoID == "" || !id.NamesRepository(repoID) || a.Reach == nil {
		http.Error(w, ScopeRefusal, http.StatusForbidden)
		return false
	}
	ok, err := a.Reach(r.Context(), id, repoID)
	if err != nil {
		http.Error(w, "cannot check the token's repository now", http.StatusServiceUnavailable)
		return false
	}
	if !ok {
		http.Error(w, ScopeRefusal, http.StatusForbidden)
		return false
	}
	return true
}
