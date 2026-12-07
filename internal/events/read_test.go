package events_test

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// ReadCommit names every parent of a merge, in order.
func TestReadCommitNamesTheParents(t *testing.T) {
	repo := repository(t)
	a := testkit.Commit(t, repo, "", testkit.Text(map[string]string{"a": "a\n"}), nil, "feat(qits-1): a")
	b := testkit.Commit(t, repo, "", testkit.Text(map[string]string{"b": "b\n"}), nil, "feat(qits-1): b")
	tree := run(t, repo, "rev-parse", a+"^{tree}")
	merge := run(t, repo, "commit-tree", tree, "-p", a, "-p", b, "-m", "merge")
	c, err := events.ReadCommit(context.Background(), repo, merge)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Parents) != 2 || c.Parents[0] != a || c.Parents[1] != b || c.Tree != tree {
		t.Fatalf("commit: %+v", c)
	}
}
