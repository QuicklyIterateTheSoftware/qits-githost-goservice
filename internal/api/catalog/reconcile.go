package catalog

import (
	"context"
	"errors"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

// The outcomes of a reconcile line (qits-projects'
// WrapperReconcileService.Outcome). CREATED, a clone from the entry's
// backend, is not one this host makes.
var (
	Adopted           = apigen.ReconciledEntryOutcomeAdopted
	Kept              = apigen.ReconciledEntryOutcomeKept
	ComponentUpdated  = apigen.ReconciledEntryOutcomeComponentUpdated
	SyncTargetUpdated = apigen.ReconciledEntryOutcomeSyncTargetUpdated
	Undeclared        = apigen.ReconciledEntryOutcomeUndeclared
	Skipped           = apigen.ReconciledEntryOutcomeSkipped
)

// The shapes of the API, as docs/openapi.yml has them.
type (
	reconcileResponse = apigen.RepositoryReconcile
	outcome           = apigen.ReconciledEntry
)

// reconcile brings a project's rows in line with its wrapper's .gitmodules:
// each declared entry gets a row when this host holds its repository, the
// rows take the entry's component, the backup twin it implies and what the
// repository states in its own .config/qits/repository.yml, and the rows no
// entry declares are reported UNDECLARED and left alone. It deletes nothing
// and touches no project configuration.
func (a *api) reconcile(ctx context.Context, call apigen.ReconcileProjectRepositoriesCall) (none apigen.ReconcileProjectRepositoriesAnswer, _ error) {
	p, err := a.project(ctx, call.Project())
	if err != nil {
		return none, err
	}
	if err := a.desk(ctx, p.ID); err != nil {
		return none, err
	}
	release, err := a.writing(ctx, p.ID)
	if err != nil {
		return none, err
	}
	defer release()
	rows, c, err := a.wrapperOf(ctx, p.ID)
	if err != nil {
		return none, err
	}
	run := a.newRun(p, *c.wrapperRow, rows)
	out := []outcome{}
	for _, e := range c.entries {
		out = append(out, run.entry(ctx, e))
	}
	if len(c.entries) == 0 {
		out = append(out, outcome{Outcome: Skipped, Warning: ptr("The wrapper declares no submodules, so nothing was registered and nothing was" +
			" reported undeclared. Commit a .gitmodules entry per component and run this again."),
			Path: nil, Name: c.wrapperRow.Name, Archetype: nil, Component: nil})
	} else {
		for _, row := range rows {
			if run.matched[row.ID] || row.Archetype == nil || !repositories.Member(row.Archetype) {
				continue
			}
			name := row.ID
			if row.Name != nil {
				name = *row.Name
			}
			out = append(out, outcome{Name: ptr(name), Archetype: row.Archetype, Component: row.Component,
				Outcome: Undeclared, Warning: ptr("No wrapper entry names this repository, so it is not part of the project." +
					" Delete it from the project setup page, or add the entry back to the wrapper."),
				Path: nil})
		}
	}
	return apigen.ReconcileProjectRepositories200(reconcileResponse{Branch: c.branch, Entries: out}), nil
}

// wrapperOf reads the project's rows and its catalog. A project with no
// wrapper here is refused.
func (a *api) wrapperOf(ctx context.Context, projectID string) ([]repositories.Repository, catalogOf, error) {
	rows, err := a.rows.ListProject(ctx, projectID)
	if err != nil {
		return nil, catalogOf{}, app.Fault("list a project's repository rows", err)
	}
	c, err := a.readCatalog(ctx, rows)
	if err == nil && c.wrapperRow == nil {
		err = app.BadRequest("The project has no wrapper repository on this host, so there is no catalog to reconcile against.")
	}
	return rows, c, err
}

func (a *api) newRun(p repositories.Project, wr repositories.Repository, rows []repositories.Repository) *reconcileRun {
	run := &reconcileRun{a: a, project: p, wrapper: wr, byID: map[string]repositories.Repository{},
		matched: map[string]bool{wr.ID: true}, seen: map[string]bool{},
		check: func(ctx context.Context, _, target, name string) error { return a.twins.Admit(ctx, p.ID, target, name) }}
	for _, row := range rows {
		run.byID[row.ID] = row
	}
	return run
}

type reconcileRun struct {
	a       *api
	project repositories.Project
	wrapper repositories.Repository
	byID    map[string]repositories.Repository
	matched map[string]bool
	seen    map[string]bool
	// check asks whether a new backup url may be stored for repository id.
	check func(ctx context.Context, id, target, name string) error
	// preview writes nothing.
	preview bool
	// applied is told of each entry that leads to a repository, once it is
	// reconciled: the backup url its row has then, nil for none.
	applied func(id string, backupURL *string)
}

func (x *reconcileRun) reconciled(id string, backupURL *string) {
	if x.applied != nil {
		x.applied(id, backupURL)
	}
}

func skipped(e wrapper.Entry, component *string, warning string) outcome {
	o := outcome{Name: optional(e.Name), Component: component, Outcome: Skipped, Warning: ptr(warning), Path: nil, Archetype: nil}
	o.Path = optional(e.Path)
	return o
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// entry reconciles one declared entry. Whatever goes wrong with it is a
// SKIPPED line; it never fails the others.
func (x *reconcileRun) entry(ctx context.Context, e wrapper.Entry) outcome {
	p, ok := wrapper.ParsePath(e.Path)
	if !ok {
		return skipped(e, nil, "'"+e.Path+"' is not '"+wrapper.ComponentsDir+"/<component>/<name>', so there is no component and no name to read out of it.")
	}
	if !wrapper.Segment(p.Component) || !wrapper.Segment(p.Name) {
		return skipped(e, nil, "'"+e.Path+"' names a component or a repository that is not 1 to 64 letters, digits and dashes"+
			" starting with a letter or a digit, so it was not read.")
	}
	if why := repositories.ReservedName(x.project.Slug, p.Name); why != "" {
		return skipped(e, &p.Component, why+" The wrapper does not declare it as a component.")
	}
	if x.seen[p.Name] {
		return skipped(e, &p.Component, "Another entry already declares '"+p.Name+"', so this one was not read.")
	}
	x.seen[p.Name] = true
	backupURL := ""
	if x.wrapper.BackupURL != nil {
		backupURL = *x.wrapper.BackupURL
	}
	target, targetWarning, refusal := wrapper.BackupTarget(backupURL, e.URL)
	id, found, err := x.a.d.Names.Resolve(ctx, x.project.ID, p.Name)
	if err != nil {
		return x.failed(ctx, e, p, err)
	}
	if refusal != nil {
		if _, ok := x.byID[id]; found && ok {
			x.matched[id] = true // declared, so not UNDECLARED as well
		}
		return skipped(e, &p.Component, "The entry's backup url was refused, so the entry was not read: "+
			refusal.Error())
	}
	if row, ok := x.byID[id]; found && ok {
		x.matched[id] = true
		return x.adjust(ctx, row, p, target, targetWarning)
	}
	// Only a bare this project's names index points at is adopted. A bare is
	// never claimed because its storage id equals the declared name: storage
	// ids are row ids (UUIDs), and a bare found by name alone may belong to
	// another project.
	if !found {
		return skipped(e, &p.Component, "No repository of this project answers to '"+p.Name+"' on this host, so there is no repository to register."+
			" The wrapper declares it, but it is missing here.")
	}
	there, err := x.a.d.Repos.Exists(id)
	switch {
	case err != nil:
		return x.failed(ctx, e, p, err)
	case !there:
		return skipped(e, &p.Component, "Nothing is served as '"+p.Name+"' on this host, so there is no repository to register.")
	}
	return x.adopt(ctx, e, id, p, target, targetWarning)
}

func (x *reconcileRun) failed(ctx context.Context, e wrapper.Entry, p wrapper.Path, err error) outcome {
	x.a.d.LogFailure(ctx, "reconcile of a wrapper entry failed", err, "path", e.Path)
	why := err.Error()
	if errors.Is(err, gitrepo.ErrUnreadable) {
		why = gitrepo.ErrUnreadable.Error() // the log has the path and the cause
	}
	return skipped(e, &p.Component, "The entry could not be reconciled: "+why)
}

// committed reads what the repository states about itself. A file that is
// not valid is the row's configuration warning; a fault reading it keeps
// the row as it is.
func (x *reconcileRun) committed(ctx context.Context, id, branch string) (cfg wrapper.Config, warning *string, err error) {
	repo, err := x.a.d.Repos.Open(id)
	if err != nil || repo == nil {
		return wrapper.Config{}, nil, err
	}
	cfg, err = wrapper.ReadConfig(ctx, repo, branch)
	if errors.Is(err, wrapper.ErrConfig) {
		return wrapper.Config{}, ptr(err.Error()), nil
	}
	return cfg, nil, err
}

// adjust brings a matched row in line with its entry and its own
// configuration.
func (x *reconcileRun) adjust(ctx context.Context, row repositories.Repository, p wrapper.Path, target, targetWarning string) outcome {
	e := wrapper.Entry{Name: p.Name, Path: p.Path}
	cfg, configWarning, err := x.committed(ctx, row.ID, wrapper.BranchOf(row))
	if err != nil {
		return x.failed(ctx, e, p, err)
	}
	c := repositories.Catalog{Component: &p.Component, Archetype: row.Archetype, BackupURL: row.BackupURL, ConfigWarning: configWarning}
	var notes []string
	if cfg.Found {
		if cfg.Archetype != nil && !same(row.Archetype, cfg.Archetype) && !same(row.Archetype, ptr(apigen.RepositoryArchetypeProject.String())) {
			notes = append(notes, "The committed repository config declares archetype "+*cfg.Archetype+"; the row carried "+
				show(row.Archetype)+" and now carries "+*cfg.Archetype+".")
			c.Archetype = cfg.Archetype
		}
	}
	retargeted := target != "" && !same(row.BackupURL, &target)
	if retargeted {
		if refused := x.admit(ctx, row.ID, e, p, target); refused != nil {
			return *refused
		}
		c.BackupURL = &target
	}
	if !x.preview {
		if err := x.a.rows.SetCatalog(ctx, row.ID, c); err != nil {
			return x.failed(ctx, e, p, err)
		}
	}
	x.reconciled(row.ID, c.BackupURL)
	result := Kept
	switch {
	case !same(row.Component, &p.Component):
		result = ComponentUpdated
	case retargeted:
		result = SyncTargetUpdated
	}
	if targetWarning != "" {
		notes = append(notes, targetWarning)
	}
	return outcome{Path: &p.Path, Name: &p.Name, Archetype: c.Archetype, Component: &p.Component, Outcome: result, Warning: joined(notes)}
}

// adopt writes the row of a repository this host holds and no row has.
func (x *reconcileRun) adopt(ctx context.Context, e wrapper.Entry, id string, p wrapper.Path, target, targetWarning string) outcome {
	repo, err := x.a.d.Repos.Open(id)
	if err != nil {
		return x.failed(ctx, e, p, err)
	}
	head, err := repo.DefaultBranch(ctx)
	if err != nil {
		return x.failed(ctx, e, p, err)
	}
	cfg, configWarning, err := x.committed(ctx, id, head)
	if err != nil {
		return x.failed(ctx, e, p, err)
	}
	in := repositories.Input{ProjectID: x.project.ID, ProjectSlug: x.project.Slug, Name: &p.Name, MainBranch: &head,
		Archetype: cfg.Archetype, Component: &p.Component, ConfigWarning: configWarning}
	if target != "" {
		if refused := x.admit(ctx, id, e, p, target); refused != nil {
			return *refused
		}
		in.BackupURL = &target
	}
	if x.preview {
		err = nil
	} else {
		err = x.a.rows.Create(ctx, id, in)
	}
	switch {
	case errors.Is(err, repositories.ErrNameTaken), errors.Is(err, repositories.ErrExists):
		return skipped(e, &p.Component, "'"+p.Name+"' could not be registered: "+err.Error())
	case err != nil:
		return x.failed(ctx, e, p, err)
	}
	x.matched[id] = true
	x.reconciled(id, in.BackupURL)
	var notes []string
	if targetWarning != "" {
		notes = append(notes, targetWarning)
	}
	return outcome{Path: &p.Path, Name: &p.Name, Archetype: cfg.Archetype, Component: &p.Component, Outcome: Adopted, Warning: joined(notes)}
}

// admit asks the backup twin check before a new backup url is stored; a
// refusal is the entry's SKIPPED line, and nothing is written.
func (x *reconcileRun) admit(ctx context.Context, id string, e wrapper.Entry, p wrapper.Path, target string) *outcome {
	if err := x.check(ctx, id, target, p.Name); err != nil {
		o := skipped(e, &p.Component, "The backup target this entry implies ("+target+") was refused, so the entry was not applied: "+err.Error())
		return &o
	}
	return nil
}

func same(a, b *string) bool { return a == nil && b == nil || a != nil && b != nil && *a == *b }

func show(s *string) string {
	if s == nil {
		return "none"
	}
	return *s
}

func joined(notes []string) *string {
	if len(notes) == 0 {
		return nil
	}
	s := notes[0]
	for _, n := range notes[1:] {
		s += " " + n
	}
	return &s
}
