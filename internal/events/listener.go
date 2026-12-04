package events

import "qits.wohlben.eu/qits-githost-goservice/internal/refrules"

// PushListener hears of every set of ref moves the Announcer is told of.
// Pushed must return at once and must not fail: it runs on the push path.
// The line counter (loc.Indexer) and the repacker are two.
type PushListener interface {
	Pushed(repoID string, moves []refrules.Command)
}

// tellListener passes the moves to every listener.
func (a *Announcer) tellListener(addr Address, moves []refrules.Command) {
	for _, l := range a.Listeners {
		l.Pushed(addr.RepoID, moves)
	}
}
