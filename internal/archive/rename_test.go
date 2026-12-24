package archive_test

import (
	"context"
	"slices"
	"testing"
)

// An archive and the way back rename the repository too: the archive asks
// qits-release once, with its own check, and the unarchive not at all, so it
// works while qits-release is away (qits-5161).
func TestAnArchiveAsksOnceAndAnUnarchiveNever(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	row := h.seedRepo("r1", "p1", "qits", "qits-foo-service", "SERVICE", nil, nil)
	if _, err := h.svc.Archive(ctx, row, false); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(h.releases.listed, []string{"r1"}) {
		t.Fatalf("the archive asked for %v", h.releases.listed)
	}
	h.releases.listed = nil
	h.svc.Releases = nil
	row, err := h.rows.Get(ctx, "r1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.Unarchive(ctx, row); err != nil {
		t.Fatal(err)
	}
	if row, err = h.rows.Get(ctx, "r1"); err != nil || *row.Name != "qits-foo-service" || row.Archived {
		t.Fatalf("%+v %v", row, err)
	}
}
