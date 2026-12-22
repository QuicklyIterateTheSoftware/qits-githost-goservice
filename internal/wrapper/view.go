package wrapper

import (
	"context"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
)

// View is a project's catalog as its wrapper's .gitmodules declares it at
// the wrapper's main branch, each entry joined to the repository its name
// resolves to (qits-projects' WrapperReconcileService.WrapperView).
type View struct {
	// RepositoryID is the wrapper repository's own id.
	RepositoryID string `json:"repositoryId"`
	// Branch is the branch the file was read at.
	Branch  string      `json:"branch"`
	Entries []ViewEntry `json:"entries"`
}

// ViewEntry is one declared entry. Name is the path's last segment, the
// name ../<name>.git resolves to; Component is the path's second segment
// when the path is components/<component>/<name>.
type ViewEntry struct {
	Path         string  `json:"path"`
	Name         string  `json:"name"`
	Component    *string `json:"component"`
	URL          *string `json:"url"`
	Branch       *string `json:"branch"`
	RepositoryID *string `json:"repositoryId"`
}

// Resolver answers the repository a name of the project resolves to.
type Resolver func(ctx context.Context, name string) (id string, ok bool, err error)

// WrapperOf is the project's wrapper among its rows, or nil.
func WrapperOf(rows []repositories.Repository) *repositories.Repository {
	for i, r := range rows {
		if r.Archetype != nil && *r.Archetype == repositories.WrapperArchetype {
			return &rows[i]
		}
	}
	return nil
}

// BranchOf is a row's main branch, main when it has none.
func BranchOf(r repositories.Repository) string {
	if r.MainBranch == nil || *r.MainBranch == "" {
		return "main"
	}
	return *r.MainBranch
}

// BuildView reads the wrapper's catalog. An entry without a path, or with a
// path an earlier entry has, is left out. A wrapper that is not on disk, or
// whose .gitmodules cannot be read or does not parse, has no entries and
// the reason comes back as the error: a listing goes on without them.
func BuildView(ctx context.Context, repos *gitrepo.Store, wrapper repositories.Repository, resolve Resolver) (*View, error) {
	v := &View{RepositoryID: wrapper.ID, Branch: BranchOf(wrapper), Entries: []ViewEntry{}}
	repo, err := repos.Open(wrapper.ID)
	if err != nil || repo == nil {
		return v, err
	}
	content, _, err := Gitmodules(ctx, repo, v.Branch)
	if err != nil {
		return v, err
	}
	entries, err := Parse(content)
	if err != nil {
		return v, err
	}
	seen := map[string]bool{}
	for _, e := range entries {
		if e.Path == "" || seen[e.Path] {
			continue
		}
		seen[e.Path] = true
		ve := ViewEntry{Path: e.Path, Name: Base(e.Path), URL: optional(e.URL), Branch: optional(e.Branch)}
		if p, ok := ParsePath(e.Path); ok {
			ve.Component = &p.Component
		}
		id, ok, err := resolve(ctx, ve.Name)
		if err != nil {
			return &View{RepositoryID: v.RepositoryID, Branch: v.Branch, Entries: []ViewEntry{}}, err
		}
		if ok {
			ve.RepositoryID = &id
		}
		v.Entries = append(v.Entries, ve)
	}
	return v, nil
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Declares reports whether the wrapper declares repository id
// (qits-projects' WrapperReconcileService.declares): true for everything
// membership does not apply to (no wrapper, a catalog that declares nothing
// or could not be read, an archetype that is no component of its project,
// the wrapper itself), else whether an entry resolves to id.
func Declares(v *View, id string, archetype *string) bool {
	if v == nil || len(v.Entries) == 0 || !repositories.Member(archetype) || id == v.RepositoryID {
		return true
	}
	for _, e := range v.Entries {
		if e.RepositoryID != nil && *e.RepositoryID == id {
			return true
		}
	}
	return false
}
