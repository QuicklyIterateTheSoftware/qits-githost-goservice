package events

import "qits.wohlben.eu/qits-githost-goservice/internal/refrules"

// PushListener hears of every set of ref moves the Announcer is told of.
// Pushed must return at once and must not fail: it runs on the push path.
// The line counter is one (loc.Indexer).
type PushListener interface {
	Pushed(repoID string, moves []refrules.Command)
}

// tellListener passes the moves to the listener, if there is one.
func (a *Announcer) tellListener(addr Address, moves []refrules.Command) {
	if a.Listener != nil {
		a.Listener.Pushed(addr.RepoID, moves)
	}
}
