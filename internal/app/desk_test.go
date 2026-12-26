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
	unnamed := func(kind any, roles ...string) *access.Identity {
		return &access.Identity{Claims: &auth.Claims{Subject: "s", Groups: roles}, Payload: map[string]any{"context_kind": kind}}
	}
	claiming := func(project any) *access.Identity {
		id := unnamed("desk-delivery", "qits:desk")
		id.Payload["project"] = project
		return id
	}
	desk := who("p1", "qits:desk", "qits:desk-admin", "qits:agent")
	if !d.DeskMayActIn(ctx, desk, "p1") || d.DeskMayActIn(ctx, desk, "p2") || d.IsPlatformDesk(ctx, desk) {
		t.Fatal("no project has the slug qits: the desk acts in its own project only")
	}
	if id := unnamed("desk-delivery", "qits:desk"); !d.DeskMayActIn(ctx, id, "p2") || !d.IsPlatformDesk(ctx, id) {
		t.Fatal("no project has the slug qits: the delivery desk without a project is the platform's all the same")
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
		"no claim":                          {unnamed("desk-delivery", "qits:desk", "qits:agent"), "p2", true, true},
		"no claim, nowhere":                 {unnamed("desk-delivery", "qits:desk"), "", false, true},
		"a null claim":                      {claiming(nil), "p2", true, true},
		"a blank claim":                     {claiming(" "), "p2", true, true},
		"an empty list":                     {claiming([]any{}), "p2", false, false},
		"a number":                          {claiming(0.0), "p2", false, false},
		"another's claim, a delivery token": {claiming("p2"), "p3", false, false},
		"every project":                     {claiming("*"), "p2", true, false},
		"no claim, another kind":            {unnamed("desk-session", "qits:desk"), "p2", false, false},
		"no claim, no kind":                 {unnamed(nil, "qits:desk"), "p2", false, false},
		"no claim, a wider role":            {unnamed("desk-delivery", "qits:desk", "qits:admin-agent"), "p2", true, false},
		"no claim, desk-admin, no one":      {unnamed("desk-delivery", "qits:desk-admin"), "p2", true, false},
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
	if !d.DeskMayActIn(gone, unnamed("desk-delivery", "qits:desk"), "p2") {
		t.Error("the delivery desk without a project needs no read")
	}
}
