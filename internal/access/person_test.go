package access_test

import (
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/access"
)

// Who is a person, pinned as qits-projects' PersonCheckTest pins it
// (service/src/test/java/eu/wohlben/qits/projects/security/PersonCheckTest.java).
func TestPerson(t *testing.T) {
	a, idp := authenticator(t)
	identify := func(roles []string, claims map[string]any) *access.Identity {
		t.Helper()
		id, err := a.Identify(request("Bearer " + idp.Mint(t, roles, claims)))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	cli := map[string]any{"credential_type": "cli", "preferred_username": "ada"}
	if name, ok := identify([]string{"qits:admin"}, cli).Person(); !ok || name != "ada" {
		t.Fatalf("a person's CLI token: %q %v", name, ok)
	}
	if name, ok := identify([]string{"qits:admin-agent"}, map[string]any{"credential_type": "cli"}).Person(); !ok || name != "test-subject" {
		t.Fatalf("admin-agent, named by sub: %q %v", name, ok)
	}
	if name, _ := identify([]string{"qits:admin"}, map[string]any{"credential_type": "cli", "upn": "u", "preferred_username": "p"}).Person(); name != "u" {
		t.Fatalf("upn first: %q", name)
	}
	for what, c := range map[string]struct {
		roles  []string
		claims map[string]any
	}{
		"a service client":     {[]string{"qits:system", "qits:admin", "clients/dev-qits-ci"}, map[string]any{"credential_type": "cli"}},
		"an agent":             {[]string{"qits:admin"}, map[string]any{"credential_type": "cli", "context_kind": "agent-container"}},
		"a workstation":        {[]string{"qits:git:external", "qits:admin"}, map[string]any{"credential_type": "workstation"}},
		"no credential type":   {[]string{"qits:admin"}, nil},
		"no admin":             {[]string{"qits:agent"}, map[string]any{"credential_type": "cli"}},
		"the system, unmarked": {[]string{"qits:system"}, nil},
		"a blank principal":    {[]string{"qits:admin"}, map[string]any{"credential_type": "cli", "sub": " "}},
	} {
		if _, ok := identify(c.roles, c.claims).Person(); ok {
			t.Errorf("%s counted as a person", what)
		}
	}
	var none *access.Identity
	if _, ok := none.Person(); ok || none.Name() != "" || none.IsDeskToken() || none.IsDeliveryContext() || none.NamesProject() {
		t.Fatal("no identity")
	}
}

// What is a delivery desk's own token, pinned as qits-projects' ApproverCheck.desk decides
// (service/src/main/java/eu/wohlben/qits/projects/security/ApproverCheck.java:120).
func TestIsDeskToken(t *testing.T) {
	a, idp := authenticator(t)
	identify := func(roles []string, claims map[string]any) *access.Identity {
		t.Helper()
		id, err := a.Identify(request("Bearer " + idp.Mint(t, roles, claims)))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	desk := map[string]any{"context_kind": "desk-delivery", "project": " p1 "}
	for what, claims := range map[string]map[string]any{
		"the desk of p1":           desk,
		"a desk of every project":  {"context_kind": "desk-delivery", "project": "*"},
		"a desk without a project": {"context_kind": "desk-delivery"},
	} {
		if !identify([]string{"qits:agent", "qits:desk", "clients/test-subject"}, claims).IsDeskToken() {
			t.Errorf("%s has no desk's token", what)
		}
	}
	for what, c := range map[string]struct {
		roles  []string
		claims map[string]any
	}{
		"another kind":     {[]string{"qits:agent", "qits:desk"}, map[string]any{"context_kind": "agent-container", "project": "p1"}},
		"no qits:desk":     {[]string{"qits:agent"}, desk},
		"no qits:agent":    {[]string{"qits:desk"}, desk},
		"a foreign client": {[]string{"qits:agent", "qits:desk", "clients/dev-qits-ci"}, desk},
		"no kind":          {[]string{"qits:agent", "qits:desk"}, map[string]any{"project": "p1"}},
		"desk-admin alone": {[]string{"qits:agent", "qits:desk-admin"}, desk},
		"no subject":       {[]string{"qits:agent", "qits:desk"}, map[string]any{"context_kind": "desk-delivery", "project": "p1", "sub": ""}},
	} {
		if identify(c.roles, c.claims).IsDeskToken() {
			t.Errorf("%s is a desk's token", what)
		}
	}
}

// An absent, null or blank project claim names no project; any other value is a claim.
func TestNamesProject(t *testing.T) {
	a, idp := authenticator(t)
	for what, c := range map[string]struct {
		claims map[string]any
		names  bool
	}{
		"absent":        {nil, false},
		"null":          {map[string]any{"project": nil}, false},
		"empty":         {map[string]any{"project": ""}, false},
		"blank":         {map[string]any{"project": " "}, false},
		"an id":         {map[string]any{"project": "p1"}, true},
		"every project": {map[string]any{"project": "*"}, true},
		"a list":        {map[string]any{"project": []string{"p1"}}, true},
		"an empty list": {map[string]any{"project": []string{}}, true},
		"a number":      {map[string]any{"project": 0}, true},
	} {
		id, err := a.Identify(request("Bearer " + idp.Mint(t, []string{"qits:desk"}, c.claims)))
		if err != nil {
			t.Fatal(err)
		}
		if id.NamesProject() != c.names {
			t.Errorf("%s: %v", what, id.NamesProject())
		}
	}
}

// An admin agent is its own token alone (qits-5558), and is named by its id.
func TestAdminAgent(t *testing.T) {
	a, idp := authenticator(t)
	identify := func(roles []string, claims map[string]any) *access.Identity {
		t.Helper()
		id, err := a.Identify(request("Bearer " + idp.Mint(t, roles, claims)))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	roles := []string{"qits:agent", "qits:admin-agent"}
	if name, ok := identify(roles, map[string]any{"context_kind": "workspace-admin", "agent_id": "a-1"}).AdminAgent(); !ok || name != "agent:a-1" {
		t.Fatalf("%q %v", name, ok)
	}
	if name, ok := identify(roles, map[string]any{"context_kind": "workspace-admin"}).AdminAgent(); !ok || name != "agent:test-subject" {
		t.Fatalf("without an id, named by its subject: %q %v", name, ok)
	}
	for what, id := range map[string]*access.Identity{
		"an ordinary agent": identify([]string{"qits:agent"}, map[string]any{"context_kind": "workspace", "agent_id": "a-1"}),
		"the kind alone":    identify([]string{"qits:agent"}, map[string]any{"context_kind": "workspace-admin"}),
		"the role alone":    identify(roles, nil),
		"a person":          identify([]string{"qits:admin"}, map[string]any{"credential_type": "cli"}),
		"the desk":          identify([]string{"qits:agent", "qits:desk", "qits:desk-admin"}, map[string]any{"context_kind": "desk-delivery"}),
		"nobody":            nil,
	} {
		if _, ok := id.AdminAgent(); ok {
			t.Errorf("%s is an admin agent", what)
		}
	}
}
