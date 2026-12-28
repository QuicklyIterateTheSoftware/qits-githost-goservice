package catalog

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/backup"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

// Where a project's wrapper is backed up (qits-5776). The other repositories
// take their address from it, so this publishes the code of a whole project:
// a call without confirm changes nothing and answers what would be copied.

// maxReason is what repository_backup_address keeps of a reason.
const maxReason = 4000

// checksAtOnce is how many copies the forge is asked about at a time: each is
// a git process in this service's memory.
const checksAtOnce = 4

// applyTimeout bounds giving the repositories their address once the wrapper
// has its own. The forge has answered by then.
const applyTimeout = 2 * time.Minute

func (a *api) backupAddress(ctx context.Context, call apigen.GetProjectBackupAddressCall) (none apigen.GetProjectBackupAddressAnswer, _ error) {
	p, wr, err := a.wrapperRowOf(ctx, call.Project())
	if err != nil {
		return none, err
	}
	signIn, err := a.signIn(ctx, p, text(wr.BackupURL))
	if err != nil {
		return none, err
	}
	changes, err := a.rows.AddressChanges(ctx, p.ID)
	if err != nil {
		return none, app.Fault("list a project's backup address changes", err)
	}
	out := apigen.ProjectBackupAddress{Wrapper: wr.Name, BackupURL: wr.BackupURL, SignIn: signIn, Changes: []apigen.ProjectBackupAddressChange{}}
	for _, c := range changes {
		at := events.JavaInstant(c.At)
		out.Changes = append(out.Changes, apigen.ProjectBackupAddressChange{Repository: c.Name, BackupURL: c.BackupURL,
			PreviousBackupURL: c.Previous, DecidedBy: c.By, DecidedAt: app.Instant(&at), Reason: c.Reason})
	}
	return apigen.GetProjectBackupAddress200(out), nil
}

// wrapperRowOf is the project and the row of its wrapper, without its catalog.
func (a *api) wrapperRowOf(ctx context.Context, project string) (repositories.Project, repositories.Repository, error) {
	p, err := a.project(ctx, project)
	if err != nil {
		return p, repositories.Repository{}, err
	}
	rows, err := a.rows.ListProject(ctx, p.ID)
	if err != nil {
		return p, repositories.Repository{}, app.Fault("list a project's repository rows", err)
	}
	wr := wrapper.WrapperOf(rows)
	if wr == nil {
		return p, repositories.Repository{}, app.BadRequest("The project has no wrapper repository on this host.")
	}
	return p, *wr, nil
}

func (a *api) setBackupAddress(ctx context.Context, call apigen.SetProjectBackupAddressCall) (none apigen.SetProjectBackupAddressAnswer, _ error) {
	by, err := a.d.Decider(ctx)
	if err != nil {
		return none, err
	}
	body, err := app.Object(ctx, call.Body, maxBody, unread)
	if err != nil {
		return none, err
	}
	reason, err := reasonOf(body.Reason)
	if err != nil {
		return none, err
	}
	p, err := a.project(ctx, call.Project())
	if err != nil {
		return none, err
	}
	rows, c, err := a.wrapperOf(ctx, p.ID)
	if err != nil {
		return none, err
	}
	wr := *c.wrapperRow
	address, err := wrapper.WrapperTarget(text(wr.BackupURL), a.d.Config.Backup.Forge, body.BackupURL)
	if err != nil {
		return none, app.Refuse(http.StatusBadRequest, "backup-url-refused", err.Error())
	}
	if a.d.Backups.Idle() {
		return none, app.Refuse(http.StatusConflict, "backups-disabled", "Backups are off on this git host, so a copy can neither be checked nor made.")
	}
	signIn, err := a.signIn(ctx, p, address)
	if err != nil {
		return none, err
	}
	verdicts, err := a.checkCopies(ctx, p, wr, address, rows, c.entries, signIn)
	if err != nil {
		return none, err
	}
	confirmed := body.Confirm != nil && *body.Confirm
	if confirmed {
		release, err := a.writing(ctx, p.ID)
		if err != nil {
			return none, err
		}
		defer release()
		d := repositories.Decision{By: by, At: time.Now().UTC(), Reason: reason}
		switch err := a.rows.SetWrapperAddress(ctx, p.ID, wr.ID, address, wr.BackupURL, d); {
		case errors.Is(err, repositories.ErrAddressMoved):
			return none, app.Refuse(http.StatusConflict, "backup-address-moved", "Somebody else changed the wrapper's address meanwhile. Nothing was changed; look at it again.")
		case err != nil:
			return none, app.Fault("write the wrapper's backup address", err)
		}
		a.d.Log.Info("backup address set", "repository", wr.ID, "from", text(wr.BackupURL), "to", address, "by", by, "reason", reason)
		// The wrapper has its address: the others get theirs also when the caller has left.
		var done context.CancelFunc
		ctx, done = context.WithTimeout(context.WithoutCancel(ctx), applyTimeout)
		defer done()
	}
	copies := a.follow(ctx, p, wr, address, rows, c.entries, verdicts, !confirmed)
	answer := apigen.ProjectBackupAddressChanged{Preview: !confirmed, BackupURL: &address, PreviousBackupURL: wr.BackupURL, SignIn: signIn,
		Repositories: make([]apigen.ProjectBackupCopy, 0, len(copies))}
	for _, x := range copies {
		answer.Repositories = append(answer.Repositories, x.ProjectBackupCopy)
		if confirmed && x.BackupURL != nil {
			a.d.Backups.Schedule(x.id)
		}
	}
	return apigen.SetProjectBackupAddress200(answer), nil
}

// verdicts are why a repository may not be copied to an address, "" when it may.
type verdicts map[wanted]string

type wanted struct{ id, address string }

// checkCopies asks the forge about each address the project's repositories would
// newly get. One that refuses the wrapper refuses the call.
func (a *api) checkCopies(ctx context.Context, p repositories.Project, wr repositories.Repository, address string,
	rows []repositories.Repository, entries []wrapper.Entry, signIn apigen.ProjectBackupSignIn) (verdicts, error) {
	all, err := a.rows.List(ctx)
	if err != nil {
		return nil, app.Fault("list repository rows", err)
	}
	holders := map[string]repositories.Repository{}
	for _, r := range all {
		if r.BackupURL != nil {
			holders[sameCopy(*r.BackupURL)] = r
		}
	}
	taken := func(id, address string) string {
		if h, ok := holders[sameCopy(address)]; ok && h.ID != id {
			return address + " is already the copy of the repository " + nameOf(h) + "."
		}
		return ""
	}
	if why := taken(wr.ID, address); why != "" {
		return nil, app.Refuse(http.StatusConflict, "backup-address-taken", why)
	}
	var ask []wanted
	run := a.following(p, wr, address, rows)
	run.preview = true
	run.check = func(_ context.Context, id, target, _ string) error {
		ask = append(ask, wanted{id, target})
		return nil
	}
	for _, e := range entries {
		run.entry(ctx, e)
	}
	for _, w := range ask {
		if sameCopy(w.address) == sameCopy(address) {
			return nil, app.Refuse(http.StatusConflict, "backup-address-taken", address+" would be the copy of another repository of the project,"+
				" which the wrapper declares under that name.")
		}
	}
	var refusal *backup.Refusal
	switch err := a.d.Backups.CheckCopy(ctx, wr.ID, address); {
	case errors.As(err, &refusal):
		return nil, app.Refuse(refusal.Status, refusal.Code, refused(refusal, signIn))
	case err != nil:
		return nil, app.Fault("check the wrapper's copy", err)
	}
	out := verdicts{}
	var mu sync.Mutex
	var asked sync.WaitGroup
	turns := make(chan struct{}, checksAtOnce)
	for _, w := range ask {
		asked.Add(1)
		go func() {
			defer asked.Done()
			turns <- struct{}{}
			defer func() { <-turns }()
			why := taken(w.id, w.address)
			if why == "" {
				var refusal *backup.Refusal
				switch err := a.d.Backups.CheckCopy(ctx, w.id, w.address); {
				case errors.As(err, &refusal):
					why = refused(refusal, signIn)
				case err != nil:
					a.d.LogFailure(ctx, "the check of a repository's copy failed", err, "repository", w.id)
					why = "This git host could not check the copy."
				}
			}
			mu.Lock()
			defer mu.Unlock()
			out[w] = why
		}()
	}
	asked.Wait()
	return out, ctx.Err()
}

// refused is a refusal of a copy, with the sign-in it was asked with when the
// forge's answer may be about that. qits-egress answers 502 while it has no
// token for a project's route.
func refused(r *backup.Refusal, signIn apigen.ProjectBackupSignIn) string {
	switch r.Code {
	case backup.CopyNeedsSignIn, backup.CopyUnreachable, backup.CopyNotWritable:
		return r.Detail + " " + signIn.Detail
	}
	return r.Detail
}

// following is a reconcile run as if the wrapper were backed up to address.
func (a *api) following(p repositories.Project, wr repositories.Repository, address string, rows []repositories.Repository) *reconcileRun {
	wr.BackupURL = &address
	return a.newRun(p, wr, rows)
}

type copied struct {
	apigen.ProjectBackupCopy
	id string
}

func copyOf(id, name string, address, previous *string, detail *string) copied {
	c := copied{id: id, ProjectBackupCopy: apigen.ProjectBackupCopy{Repository: name, Outcome: apigen.ProjectBackupCopyOutcomeCopied,
		BackupURL: address, PreviousBackupURL: previous, Detail: detail}}
	if address == nil {
		c.Outcome = apigen.ProjectBackupCopyOutcomeNotCopied
	}
	return c
}

// follow reconciles the repositories the wrapper declares with its new
// address, and says for each repository of the project where it is copied to.
func (a *api) follow(ctx context.Context, p repositories.Project, wr repositories.Repository, address string, rows []repositories.Repository,
	entries []wrapper.Entry, known verdicts, preview bool) []copied {
	out := []copied{copyOf(wr.ID, nameOf(wr), &address, wr.BackupURL, nil)}
	run := a.following(p, wr, address, rows)
	run.preview = preview
	var refusal *string
	run.check = func(_ context.Context, id, target, _ string) error {
		why, asked := known[wanted{id, target}]
		if !asked {
			why = "The wrapper changed while the copies were checked. Set the address again."
		}
		if why == "" {
			return nil
		}
		refusal = &why
		return errors.New(why)
	}
	told := map[string]bool{wr.ID: true}
	for _, e := range entries {
		id := ""
		var now *string
		refusal = nil
		run.applied = func(repoID string, backupURL *string) { id, now = repoID, backupURL }
		o := run.entry(ctx, e)
		if id != "" {
			detail := o.Warning
			if now != nil {
				detail = nil // about the row, not about its copy
			}
			told[id] = true
			out = append(out, copyOf(id, *o.Name, now, run.byID[id].BackupURL, detail))
			continue
		}
		// Not applied: a repository that has an address keeps it.
		name := wrapper.Base(e.Path)
		var held *string
		for _, r := range rows {
			if !told[r.ID] && r.HasName(name) {
				id, held = r.ID, r.BackupURL
				told[id] = true
			}
		}
		why := o.Warning
		if refusal != nil {
			why = refusal
		}
		out = append(out, copyOf(id, name, held, held, why))
	}
	for _, r := range rows {
		if told[r.ID] || r.Archived {
			continue
		}
		why := "The wrapper does not declare it, so it gets no address."
		if r.BackupURL != nil {
			why = "The wrapper does not declare it, so it keeps its address."
		}
		out = append(out, copyOf(r.ID, nameOf(r), r.BackupURL, r.BackupURL, &why))
	}
	return out
}

func (a *api) removeBackupAddress(ctx context.Context, call apigen.RemoveProjectBackupAddressCall) (none apigen.RemoveProjectBackupAddressAnswer, _ error) {
	by, err := a.d.Decider(ctx)
	if err != nil {
		return none, err
	}
	body, err := app.Object(ctx, call.Body, maxBody, unread)
	if err != nil {
		return none, err
	}
	reason, err := reasonOf(body.Reason)
	if err != nil {
		return none, err
	}
	p, wr, err := a.wrapperRowOf(ctx, call.Project())
	if err != nil {
		return none, err
	}
	signIn, err := a.signIn(ctx, p, text(wr.BackupURL))
	if err != nil {
		return none, err
	}
	confirmed := body.Confirm != nil && *body.Confirm
	answer := apigen.ProjectBackupAddressChanged{Preview: !confirmed, BackupURL: nil, PreviousBackupURL: wr.BackupURL, SignIn: signIn,
		Repositories: []apigen.ProjectBackupCopy{}}
	stops := func(name string, address *string) {
		c := apigen.ProjectBackupCopy{Repository: name, Outcome: apigen.ProjectBackupCopyOutcomeStopped,
			BackupURL: nil, PreviousBackupURL: address, Detail: nil}
		if address != nil && wr.Name != nil && name == *wr.Name {
			answer.Repositories = append([]apigen.ProjectBackupCopy{c}, answer.Repositories...)
			return
		}
		answer.Repositories = append(answer.Repositories, c)
	}
	if confirmed {
		release, err := a.writing(ctx, p.ID)
		if err != nil {
			return none, err
		}
		defer release()
		gone, err := a.rows.RemoveAddresses(ctx, p.ID, repositories.Decision{By: by, At: time.Now().UTC(), Reason: reason})
		if err != nil {
			return none, app.Fault("remove a project's backup addresses", err)
		}
		for _, c := range gone {
			name := c.RepositoryID
			if c.Name != nil {
				name = *c.Name
			}
			stops(name, c.Previous)
		}
		a.d.Log.Info("backup addresses removed", "project", p.ID, "repositories", len(gone), "by", by, "reason", reason)
	} else {
		rows, err := a.rows.ListProject(ctx, p.ID)
		if err != nil {
			return none, app.Fault("list a project's repository rows", err)
		}
		for _, r := range rows {
			if r.BackupURL != nil {
				stops(nameOf(r), r.BackupURL)
			}
		}
	}
	if len(answer.Repositories) == 0 {
		return none, app.Refuse(http.StatusConflict, "no-backup-url", "No repository of the project has a backup address; there is nothing to end.")
	}
	return apigen.RemoveProjectBackupAddress200(answer), nil
}

// signIn is the sign-in the copies of the project use at address, or at the
// platform's forge while it has none.
func (a *api) signIn(ctx context.Context, p repositories.Project, address string) (none apigen.ProjectBackupSignIn, _ error) {
	at, org := address, "<organisation>"
	if at == "" {
		at = a.d.Config.Backup.Forge
	}
	host := ""
	if u, err := url.Parse(at); err == nil {
		host = u.Host
		if o, _, ok := strings.Cut(strings.TrimPrefix(u.Path, "/"), "/"); ok {
			org = o
		}
	}
	setting := func(secret string) string {
		return "QITS_EGRESS_SECRET_PROJECT_" + strings.ToUpper(strings.ReplaceAll(p.Slug, "-", "_")) + "_" + secret
	}
	routes := a.d.Egress.Routes(ctx, p.ID)
	route, ok := forge.RouteOf(routes, at)
	if address == "" {
		// Any route to the forge is the one the copies will take.
		for _, r := range routes {
			if u, err := url.Parse(r.Target); err == nil && strings.EqualFold(u.Host, host) {
				route, ok = r, true
				break
			}
		}
	}
	if ok {
		return apigen.ProjectBackupSignIn{Kind: apigen.ProjectBackupSignInKindProjectToken, Route: &route.Name,
			Detail: "The copies use the project's own token, by the route '" + route.Name + "' of the wrapper's " + forge.EgressConfigPath +
				". The token is the setting " + setting(route.Secret) + " of qits-egress-goservice, which reads it when it starts." +
				" It has to be allowed to write to every repository that is copied."}, nil
	}
	own := "For a token of the project's own, declare a route in the wrapper's " + forge.EgressConfigPath + " (name: backup-git, target: https://" + host + "/" + org +
		", secret: GITHUB_BACKUP, inject: basic:x-access-token, methods: [GET, POST], for: " + forge.EgressApplicationPrincipal +
		"), store the token as the setting " + setting("GITHUB_BACKUP") + " of qits-egress-goservice and redeploy that."
	shared, err := a.d.Forge.SignedIn(host)
	if err != nil {
		return none, app.Fault("read whether the git host is signed in at the forge", err)
	}
	if shared {
		return apigen.ProjectBackupSignIn{Kind: apigen.ProjectBackupSignInKindShared, Route: nil,
			Detail: "The project has no token of its own, so the copies use the sign-in for " + host + " that this git host keeps for every such project." +
				" `qits repositories remote-login`, at a repository with a copy on " + host + ", replaces it. " + own}, nil
	}
	return apigen.ProjectBackupSignIn{Kind: apigen.ProjectBackupSignInKindNone, Route: nil,
		Detail: "There is no sign-in for " + host + ". " + own + " Or sign the git host in, for every project without a token of its own:" +
			" `qits repositories remote-login`, at a repository with a copy on " + host + "."}, nil
}

func reasonOf(raw string) (string, error) {
	reason := strings.TrimSpace(raw)
	switch {
	case reason == "":
		return "", app.BadRequest("A reason is required: say why the project's code is copied to another place, or not any more.")
	case len([]rune(reason)) > maxReason:
		return "", app.BadRequest("The reason is longer than 4000 characters.")
	}
	return reason, nil
}

// sameCopy is an address as the forge tells repositories apart: in any case,
// with .git or without.
func sameCopy(address string) string {
	return strings.TrimSuffix(strings.ToLower(address), ".git")
}

func nameOf(r repositories.Repository) string {
	if r.Name != nil {
		return *r.Name
	}
	return r.ID
}

func text(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
