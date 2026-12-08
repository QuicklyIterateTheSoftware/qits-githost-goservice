// Package workspaces is what the githost needs to know of qits-workspaces
// about a branch (qits-projects' WorkspaceLookup port): whether a workspace
// forks from it, and whether the workspace side lets it go with no loss.
// The facts are qits-workspaces', in its own database, so this is a seam:
// Unknown stands in until the githost asks qits-workspaces, and it can
// tell nothing, so every caller refuses.
package workspaces

import (
	"context"
	"errors"
)

// Lookup answers what qits-workspaces holds on a branch.
type Lookup interface {
	// HasChildren reports whether an active workspace of repository repoID
	// integrates back into branch (its parent).
	HasChildren(ctx context.Context, repoID, branch string) (bool, error)
	// Cleanable reports whether the workspace side lets branch go with no
	// loss (qits-workspaces' canCleanupBranch, less the git count the
	// githost makes itself): no active agent's wrapper branch, a clean
	// working tree when a workspace stands on it, and no workspace forking
	// from it.
	Cleanable(ctx context.Context, repoID, branch string) (bool, error)
}

// ErrUnavailable is Unknown's answer: the githost cannot ask
// qits-workspaces yet.
var ErrUnavailable = errors.New("this git host cannot ask qits-workspaces about workspaces yet")

// Unknown is the stand-in Lookup: it can tell nothing.
type Unknown struct{}

// HasChildren answers ErrUnavailable.
func (Unknown) HasChildren(context.Context, string, string) (bool, error) {
	return false, ErrUnavailable
}

// Cleanable answers ErrUnavailable.
func (Unknown) Cleanable(context.Context, string, string) (bool, error) { return false, ErrUnavailable }

// Or is l, or Unknown when l is nil.
func Or(l Lookup) Lookup {
	if l == nil {
		return Unknown{}
	}
	return l
}
