package wrapper

import (
	"context"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
)

// ViewEntry is an entry's shape in the API, as docs/openapi.yml has it.
type ViewEntry = apigen.WrapperViewEntriesItem

// View is a wrapper's catalog: what the API answers of it, which names
// repositories by name only, and the ids Declares goes by.
type View struct {
	apigen.WrapperView
	wrapperID string
	declared  map[string]bool // the ids the entries' names address
}

// Answer is the view as the API answers it; nil for none.
func (v *View) Answer() *apigen.WrapperView {
	if v == nil {
		return nil
	}
	return &v.WrapperView
}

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
	empty := func() *View {
		return &View{WrapperView: apigen.WrapperView{RepositoryName: wrapper.Name, Branch: BranchOf(wrapper), Entries: []ViewEntry{}},
			wrapperID: wrapper.ID, declared: map[string]bool{}}
	}
	v := empty()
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
		ve := ViewEntry{Path: e.Path, Name: Base(e.Path), URL: optional(e.URL), Branch: optional(e.Branch), Component: nil, RepositoryName: nil}
		if p, ok := ParsePath(e.Path); ok {
			ve.Component = &p.Component
		}
		id, ok, err := resolve(ctx, ve.Name)
		if err != nil {
			return empty(), err
		}
		if ok {
			v.declared[id] = true
			ve.RepositoryName = nameOf[id]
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
	if v == nil || len(v.Entries) == 0 || !repositories.Member(archetype) || id == v.wrapperID {
		return true
	}
	return v.declared[id]
}
