package workspaces_test

import (
	"context"
	"errors"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/workspaces"
)

type fake struct{ workspaces.Unknown }

// The stand-in tells nothing, so a caller refuses; Or puts it in for none.
func TestUnknownTellsNothing(t *testing.T) {
	ctx := context.Background()
	l := workspaces.Or(nil)
	if has, err := l.HasChildren(ctx, "r", "b"); has || !errors.Is(err, workspaces.ErrUnavailable) {
		t.Fatalf("%v %v", has, err)
	}
	if ok, err := l.Cleanable(ctx, "r", "b"); ok || !errors.Is(err, workspaces.ErrUnavailable) {
		t.Fatalf("%v %v", ok, err)
	}
	if f := (fake{}); workspaces.Or(f) != workspaces.Lookup(f) {
		t.Fatal("Or replaced a lookup")
	}
}
