package wrapper

import (
	"context"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
)

// The shapes of the API, as docs/openapi.yml has them.
type (
	View      = apigen.WrapperView
	ViewEntry = apigen.WrapperViewEntriesItem
)

// Resolver answers the repository a name of the project resolves to.
type Resolver func(ctx context.Context, name string) (id string, ok bool, err error)

// WrapperOf is the project's wrapper among its rows, or nil.
func WrapperOf(rows []repositories.Repository) *repositories.Repository {
	for i, r := range rows {
		if r.Archetype != nil && *r.Archetype == apigen.RepositoryArchetypeProject.String() {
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
// the reason comes back as the error: a listing goes on without them. rows
// are the project's, which name the repositories; one without a row or a
// name there goes by the entry's name, which it answers to.
func BuildView(ctx context.Context, repos *gitrepo.Store, wrapper repositories.Repository, rows []repositories.Repository, resolve Resolver) (*View, error) {
	v := &View{RepositoryID: wrapper.ID, RepositoryName: wrapper.Name, Branch: BranchOf(wrapper), Entries: []ViewEntry{}}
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
	nameOf := map[string]*string{}
	for _, r := range rows {
		nameOf[r.ID] = r.Name
	}
	seen := map[string]bool{}
	for _, e := range entries {
		if e.Path == "" || seen[e.Path] {
			continue
		}
		seen[e.Path] = true
		ve := ViewEntry{Path: e.Path, Name: Base(e.Path), URL: optional(e.URL), Branch: optional(e.Branch), Component: nil, RepositoryID: nil, RepositoryName: nil}
		if p, ok := ParsePath(e.Path); ok {
			ve.Component = &p.Component
		}
		id, ok, err := resolve(ctx, ve.Name)
		if err != nil {
			return &View{RepositoryID: v.RepositoryID, RepositoryName: v.RepositoryName, Branch: v.Branch, Entries: []ViewEntry{}}, err
		}
		if ok {
			ve.RepositoryID, ve.RepositoryName = &id, nameOf[id]
			if ve.RepositoryName == nil {
				ve.RepositoryName = &ve.Name
			}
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
