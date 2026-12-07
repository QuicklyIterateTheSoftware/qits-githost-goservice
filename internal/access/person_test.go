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
	if _, ok := none.Person(); ok || none.Name() != "" || none.DeskOf() != "" {
		t.Fatal("no identity")
	}
}

// Whose desk a token is, pinned as qits-projects' ApproverCheck.desk decides
// (service/src/main/java/eu/wohlben/qits/projects/security/ApproverCheck.java:120).
func TestDeskOf(t *testing.T) {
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
	if p := identify([]string{"qits:agent", "qits:desk", "clients/test-subject"}, desk).DeskOf(); p != "p1" {
		t.Fatalf("the desk of p1: %q", p)
	}
	for what, c := range map[string]struct {
		roles  []string
		claims map[string]any
	}{
		"another kind":     {[]string{"qits:agent", "qits:desk"}, map[string]any{"context_kind": "agent-container", "project": "p1"}},
		"no qits:desk":     {[]string{"qits:agent"}, desk},
		"no qits:agent":    {[]string{"qits:desk"}, desk},
		"a foreign client": {[]string{"qits:agent", "qits:desk", "clients/dev-qits-ci"}, desk},
		"no project":       {[]string{"qits:agent", "qits:desk"}, map[string]any{"context_kind": "desk-delivery"}},
		"no subject":       {[]string{"qits:agent", "qits:desk"}, map[string]any{"context_kind": "desk-delivery", "project": "p1", "sub": ""}},
	} {
		if p := identify(c.roles, c.claims).DeskOf(); p != "" {
			t.Errorf("%s is the desk of %q", what, p)
		}
	}
}
