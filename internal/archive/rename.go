package archive

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
)

// openReleaseRequests are the open release requests of repository repoID, each
// as a blocker a person reads. verb and name say what the caller is about to
// do, for the refusal when qits-release cannot be asked: it fails closed, 503
// without a client and 502 when qits-release does not answer.
func openReleaseRequests(ctx context.Context, releases ReleaseRequests, repoID, verb, name string) ([]string, error) {
	if releases == nil {
		return nil, failure(http.StatusServiceUnavailable, "release-requests-unavailable",
			"No qits-release client is configured; cannot "+verb+" "+name+".")
	}
	reqs, err := releases.ListRequests(ctx, repoID)
	if err != nil {
		return nil, upstreamFailure("release-requests-failed", "Could not check release requests on qits-release for "+name, err)
	}
	var open []string
	for _, r := range reqs {
		state := strings.ToUpper(strings.TrimSpace(r.State))
		if closedReleaseStates[state] {
			continue
		}
		ref := strings.TrimSpace(r.QualifiedID)
		if ref == "" {
			ref = "one without a qualified id" // it blocks all the same
		}
		if entry := fmt.Sprintf("open release request: %s (%s)", ref, state); !slices.Contains(open, entry) {
			open = append(open, entry)
		}
	}
	return open, nil
}

// RenameCheck refuses to rename a repository while a release request of it is
// open (qits-5161): the old name's address answers 404 at once, and the steps
// of a release hold that name. Its methods are asked before anything is
// written; their error is a *Failure for a refusal: 409 rename-blocked, or
// 503 or 502 when qits-release cannot be asked.
//
// A repository is renamed when it stops being known by the name its row shows,
// or by any name it answers to while no row shows one. Dropping another of its
// names is no rename, and nothing asks qits-release then.
//
// A request that opens between the check and the write is not seen.
//
// Not asked: Service.Archive, which has the same check of its own; Unarchive,
// as qits-release opens no request of an archived repository, and it must work
// while qits-release is away; Restore, whose repository is new; and putting
// back a rename that failed.
type RenameCheck struct {
	Rows     *repositories.Rows
	Names    *names.Index
	Releases ReleaseRequests
}

// NewRenameCheck is the check of the running service: it asks the qits-release
// of d's configuration.
func NewRenameCheck(d *app.Deps) *RenameCheck {
	return &RenameCheck{
		Rows:     &repositories.Rows{DB: d.DB, PublicURL: d.Config.PublicURL},
		Names:    d.Names,
		Releases: &ReleaseClient{URL: d.Config.ReleaseURL, HTTP: d.PeerHTTP},
	}
}

// Rename is asked before rep is renamed to name.
func (c *RenameCheck) Rename(ctx context.Context, rep repositories.Repository, name string) error {
	if rep.Name != nil && *rep.Name == name || rep.Name == nil && !drops(nil, rep.Names, []string{name}) {
		return nil
	}
	return c.refuse(ctx, rep.ID, rep.Name)
}

// Row is asked before the whole row id is written as in.
func (c *RenameCheck) Row(ctx context.Context, id string, in repositories.Input) error {
	shown, err := c.shown(ctx, id)
	if err != nil {
		return err
	}
	renamed := shown != nil && (in.Name == nil || *in.Name != *shown)
	if renamed {
		if err := c.refuse(ctx, id, shown); err != nil {
			return err
		}
	}
	if in.Names == nil {
		return nil
	}
	return c.statement(ctx, id, in.ProjectID, in.Names, in.NamesRevision, renamed)
}

// Statement is asked before set is stated as id's whole name set at revision.
func (c *RenameCheck) Statement(ctx context.Context, id, projectID string, set []string, revision int64) error {
	return c.statement(ctx, id, projectID, set, revision, false)
}

// Adopt is asked before id, which has no row, gets one under name.
func (c *RenameCheck) Adopt(ctx context.Context, id, name string) error {
	held, err := c.Names.Of(ctx, id)
	if err != nil || !drops(nil, held.Names, []string{name}) {
		return err
	}
	return c.refuse(ctx, id, nil)
}

// statement asks for every repository the statement renames: id itself, unless
// it was asked for already, and those a name moves away from. One not newer
// than the held set changes nothing.
func (c *RenameCheck) statement(ctx context.Context, id, projectID string, set []string, revision int64, asked bool) error {
	held, err := c.Names.Of(ctx, id)
	if err != nil || held.Revision >= revision {
		return err
	}
	if !asked {
		shown, err := c.shown(ctx, id)
		if err != nil {
			return err
		}
		if drops(shown, held.Names, set) {
			if err := c.refuse(ctx, id, shown); err != nil {
				return err
			}
		}
	}
	for _, name := range set {
		if slices.Contains(held.Names, name) {
			continue
		}
		owner, found, err := c.Names.Resolve(ctx, projectID, name)
		if err != nil {
			return err
		}
		if !found || owner == id {
			continue
		}
		shown, err := c.shown(ctx, owner)
		if err != nil {
			return err
		}
		if shown != nil && *shown != name {
			continue
		}
		if err := c.refuse(ctx, owner, &name); err != nil {
			return err
		}
	}
	return nil
}

// shown is the name id's row shows; nil when it shows none or there is no row.
func (c *RenameCheck) shown(ctx context.Context, id string) (*string, error) {
	rep, err := c.Rows.Get(ctx, id)
	if errors.Is(err, repositories.ErrNotFound) {
		return nil, nil
	}
	return rep.Name, err
}

// drops says whether a repository that shows the name shown and answers to
// held stops being known by its name when it answers to set alone.
func drops(shown *string, held, set []string) bool {
	for _, name := range held {
		if (shown == nil || *shown == name) && !slices.Contains(set, name) {
			return true
		}
	}
	return false
}

// refuse is the refusal to rename id while a release request of it is open;
// nil when none is.
func (c *RenameCheck) refuse(ctx context.Context, id string, shown *string) error {
	name := id
	if shown != nil {
		name = *shown
	}
	open, err := openReleaseRequests(ctx, c.Releases, id, "rename", name)
	if err != nil || len(open) == 0 {
		return err
	}
	return failure(http.StatusConflict, "rename-blocked", "Cannot rename "+name+": "+strings.Join(open, "; ")+
		". A repository keeps its name while a release request of it is open: wait until each one has ended, or withdraw it, then rename again.")
}

// Refused is err as an API answers it: a Failure as it tells itself, anything
// else a fault of what.
func Refused(what string, err error) error {
	var f *Failure
	if errors.As(err, &f) {
		return app.Refuse(f.Status, f.Code, f.Detail)
	}
	return app.Fault(what, err)
}
