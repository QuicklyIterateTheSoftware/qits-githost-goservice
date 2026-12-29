package events_test

import (
	"testing"

	"qits.wohlben.eu/qits-eventstream-golib/eventrule"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
)

// Every event of this service, and who acts on it (qits-5566). "The web app" reads the page that shows it
// again; every one can also be waited for with `qits wait --event`.
func TestWhatMayGoOnQitsEvents(t *testing.T) {
	eventrule.Check(t, events.Keeps, map[string]eventrule.Event{
		events.PublishCommit: {Kind: eventrule.Change, ActedOnBy: "qits-release, which folds anew; qits-maintenance, which scans; qits-projects; the web app"},
		events.PublishTag:    {Kind: eventrule.Change, ActedOnBy: "the web app, which lists the tags"},
		events.DeleteBranch:  {Kind: eventrule.Change, ActedOnBy: "qits-release, whose requests may lose a branch; the CLI, which clears up worktrees"},
		// About 180 in 12 hours on 2026-12-28, nearly all from the removal of old tags.
		events.DeleteTag:            {Kind: eventrule.Change, ActedOnBy: "qits-mirror-node-godaemon on every node, keeping its copy of the repository up to date (qits-5603)"},
		events.RepositoryArchived:   {Kind: eventrule.Change, ActedOnBy: "qits-maintenance, which leaves it out"},
		events.RepositoryUnarchived: {Kind: eventrule.Change, ActedOnBy: "qits-maintenance, which takes it in again"},
		events.RepositoryRenamed:    {Kind: eventrule.Change, ActedOnBy: "every service that keeps a repository's name"},
		events.RepositoryDeleted:    {Kind: eventrule.Change, ActedOnBy: "qits-maintenance, which drops what it keeps of it"},
	})
}
