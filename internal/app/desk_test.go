package app_test

import (
	"context"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// The delivery desk of the project with the slug qits acts in every project
// (qits-5058); any other desk in its own only, and so does that one while the
// platform's project cannot be told.
func TestWhereADeskMayAct(t *testing.T) {
	env := testkit.Start(t, testkit.Options{})
	d, ctx := env.Deps, context.Background()
	who := func(project string, roles ...string) *access.Identity {
		return &access.Identity{Claims: &auth.Claims{Subject: "s", Groups: roles}, Payload: map[string]any{"project": project}}
	}
	desk := who("p1", "qits:desk", "qits:desk-admin", "qits:agent")
	if !d.DeskMayActIn(ctx, desk, "p1") || d.DeskMayActIn(ctx, desk, "p2") || d.IsPlatformDesk(ctx, desk) {
		t.Fatal("no project has the slug qits: the desk acts in its own project only")
	}
	for id, slug := range map[string]string{"p1": "qits", "p2": "names"} {
		if _, err := d.DB.Exec(ctx, "insert into project (project_id, slug) values ($1, $2)", id, slug); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		id       *access.Identity
		project  string
		may, one bool
	}{
		"the platform's desk elsewhere":     {desk, "p2", true, true},
		"the platform's desk at home":       {desk, "p1", true, true},
		"the platform's desk nowhere":       {desk, "", false, true},
		"another desk at home":              {who("p2", "qits:desk"), "p2", true, false},
		"another desk at the platform":      {who("p2", "qits:desk"), "p1", false, false},
		"another desk elsewhere":            {who("p2", "qits:desk"), "p3", false, false},
		"a desk that claims the slug":       {who("qits", "qits:desk"), "p2", false, false},
		"a desk of no project":              {who("", "qits:desk"), "p2", false, false},
		"the platform's agent is no desk":   {who("p1", "qits:agent"), "p2", true, false},
		"a wider role is no desk":           {who("p1", "qits:desk", "qits:admin"), "p2", true, false},
		"the platform's desk-admin, no one": {who("p1", "qits:desk-admin"), "p2", true, false},
	} {
		if got := d.DeskMayActIn(ctx, c.id, c.project); got != c.may {
			t.Errorf("%s: %v", name, got)
		}
		if got := d.IsPlatformDesk(ctx, c.id); got != c.one {
			t.Errorf("%s is the platform's desk: %v", name, got)
		}
	}
	gone, cancel := context.WithCancel(ctx)
	cancel()
	if d.DeskMayActIn(gone, desk, "p2") || !d.DeskMayActIn(gone, desk, "p1") {
		t.Error("with the project unread the desk acts in its own project only")
	}
}
