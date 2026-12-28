package catalog_test

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	outside "qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

const (
	addressPath    = "/githost/api/projects/" + slug + "/backup-address"
	wrapperAddress = testkit.ForgeAddress + "/org/qits-qits.git"
	ciAddress      = testkit.ForgeAddress + "/org/qits-ci-service.git"
	setIt          = `{"backupUrl":"` + wrapperAddress + `","reason":"a copy outside","confirm":true}`
)

type addressKit struct {
	*kit
	forge  *testkit.Forge
	person string
	// readOnly makes the forge serve everybody and take no push.
	readOnly bool
}

// addressed is project qits as a new project is: its wrapper declares
// qits-ci-service, and neither is backed up. The forge has an empty
// repository for the wrapper.
func addressed(t *testing.T) *addressKit {
	k := &addressKit{kit: start(t, options{}), forge: testkit.StartForge(t, "bot", "pw")}
	k.person = k.env.Idp.Mint(t, []string{"qits:admin"}, map[string]any{"credential_type": "cli", "preferred_username": "ada"})
	head := k.fixture(t)
	k.commitOn(t, wrapperID, map[string]string{outside.EgressConfigPath: testkit.EgressFile("org")}, map[string]string{ciPath: head})
	in := repositories.Input{ProjectID: project, ProjectSlug: slug, Name: ptr("qits-qits"), MainBranch: ptr("main"), Archetype: ptr("PROJECT"),
		Names: []string{"qits-qits"}, NamesRevision: 1}
	if _, err := k.rows().Upsert(context.Background(), wrapperID, in); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(k.env.BackUpTo(t, k.forge, "org", func(r *http.Request) bool {
		return k.readOnly && (r.URL.Query().Get("service") == "git-receive-pack" || strings.HasSuffix(r.URL.Path, "git-receive-pack"))
	}))
	k.forge.Create(t, "org/qits-qits.git")
	return k
}

func (k *addressKit) set(t *testing.T, body string) apigen.ProjectBackupAddressChanged {
	t.Helper()
	return decode[apigen.ProjectBackupAddressChanged](t, k.call(t, "PUT", addressPath, k.person, body, 200))
}

func (k *addressKit) show(t *testing.T) apigen.ProjectBackupAddress {
	t.Helper()
	return decode[apigen.ProjectBackupAddress](t, k.call(t, "GET", addressPath, k.agent, "", 200))
}

func (k *addressKit) address(t *testing.T, id string) string {
	t.Helper()
	if u := k.get(t, id).BackupURL; u != nil {
		return *u
	}
	return ""
}

// untouched fails when a repository of the project has an address, or the
// forge has got anything.
func (k *addressKit) untouched(t *testing.T) {
	t.Helper()
	k.env.Deps.Backups.Wait()
	for _, id := range []string{wrapperID, ciID} {
		if got := k.address(t, id); got != "" {
			t.Errorf("%s is backed up to %s", id, got)
		}
	}
	if n := len(k.show(t).Changes); n != 0 {
		t.Errorf("%d decisions are recorded", n)
	}
}

func (k *addressKit) copied(t *testing.T, path, id string) bool {
	t.Helper()
	sha, err := k.forge.Repo(t, path).RefSHA(context.Background(), "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	return sha != "" && sha == k.tip(t, id)
}

func TestTheAddressOfTheWrapperIsSetAndTheOthersFollow(t *testing.T) {
	k := addressed(t)
	k.forge.Create(t, "org/qits-ci-service.git")
	k.row(t, "0190a5b0-0000-7000-8000-0000000000c9", "qits-old-service", ptr("SERVICE"))

	// Without confirm it only says what would be copied.
	preview := k.set(t, strings.Replace(setIt, `,"confirm":true`, "", 1))
	k.untouched(t)
	if k.copied(t, "org/qits-qits.git", wrapperID) {
		t.Fatal("the preview copied the wrapper")
	}
	done := k.set(t, setIt)
	if !preview.Preview || done.Preview {
		t.Errorf("preview %v, then %v", preview.Preview, done.Preview)
	}
	for _, got := range []apigen.ProjectBackupAddressChanged{preview, done} {
		if *got.BackupURL != wrapperAddress || got.PreviousBackupURL != nil {
			t.Errorf("the address: %+v", got)
		}
		if got.SignIn.Kind != apigen.ProjectBackupSignInKindProjectToken || *got.SignIn.Route != "backup-git" ||
			!strings.Contains(got.SignIn.Detail, "QITS_EGRESS_SECRET_PROJECT_QITS_GITHUB_BACKUP") {
			t.Errorf("the sign-in: %+v", got.SignIn)
		}
		if len(got.Repositories) != 3 {
			t.Fatalf("the repositories: %+v", got.Repositories)
		}
		for i, want := range []struct {
			name, address string
			outcome       apigen.ProjectBackupCopyOutcome
		}{
			{"qits-qits", wrapperAddress, apigen.ProjectBackupCopyOutcomeCopied},
			{"qits-ci-service", ciAddress, apigen.ProjectBackupCopyOutcomeCopied},
			{"qits-old-service", "", apigen.ProjectBackupCopyOutcomeNotCopied},
		} {
			r := got.Repositories[i]
			address := ""
			if r.BackupURL != nil {
				address = *r.BackupURL
			}
			if r.Repository != want.name || address != want.address || r.Outcome != want.outcome {
				t.Errorf("repository %d: %+v, want %+v", i, r, want)
			}
		}
	}
	if k.address(t, wrapperID) != wrapperAddress || k.address(t, ciID) != ciAddress {
		t.Errorf("stored: %q and %q", k.address(t, wrapperID), k.address(t, ciID))
	}
	k.env.Deps.Backups.Wait()
	if !k.copied(t, "org/qits-qits.git", wrapperID) || !k.copied(t, "org/qits-ci-service.git", ciID) {
		t.Error("the first backup did not reach the forge")
	}
	shown := k.show(t)
	if *shown.BackupURL != wrapperAddress || len(shown.Changes) != 1 {
		t.Fatalf("shown: %+v", shown)
	}
	if c := shown.Changes[0]; c.DecidedBy != "ada" || c.Reason != "a copy outside" || *c.Repository != "qits-qits" || len(c.DecidedAt) < 20 {
		t.Errorf("the record: %+v", c)
	}
}

// A repository whose copy is refused gets no address and says why; setting the
// address again picks it up.
func TestARepositoryWithoutACopyIsLeftOut(t *testing.T) {
	k := addressed(t)
	r := k.set(t, setIt).Repositories[1]
	if r.Outcome != apigen.ProjectBackupCopyOutcomeNotCopied || r.BackupURL != nil || r.Detail == nil || !strings.Contains(*r.Detail, ciAddress) {
		t.Errorf("without a copy: %+v", r)
	}
	if k.address(t, ciID) != "" {
		t.Error("it got an address")
	}
	k.env.Deps.Backups.Wait()
	k.forge.Create(t, "org/qits-ci-service.git")
	if r := k.set(t, setIt).Repositories[1]; r.Outcome != apigen.ProjectBackupCopyOutcomeCopied {
		t.Errorf("with a copy: %+v", r)
	}
}

func TestOnlyThoseWhoDecideSetTheAddress(t *testing.T) {
	k := addressed(t)
	k.forge.Create(t, "org/qits-ci-service.git")
	mint := func(claims map[string]any, roles ...string) string { return k.env.Idp.Mint(t, roles, claims) }
	desk := func(p string) string {
		return mint(map[string]any{"context_kind": "desk-delivery", "project": p, "sub": "desk-" + p}, "qits:desk", "qits:agent")
	}
	const remove = `{"reason":"over","confirm":true}`
	for name, bearer := range map[string]string{
		"a plain agent": k.agent, "a desk admin": k.deskAdmin, "the desk of another project": desk("another"),
		"an admin role that is no person": k.admin, "a service of the ci": mint(nil, "qits:ci-run"),
	} {
		t.Run(name, func(t *testing.T) {
			k.call(t, "PUT", addressPath, bearer, setIt, 403)
			k.call(t, "PUT", addressPath, bearer, strings.Replace(setIt, "true", "false", 1), 403)
			k.call(t, "DELETE", addressPath, bearer, remove, 403)
		})
	}
	k.call(t, "PUT", addressPath, "", setIt, 401)
	k.untouched(t)
	for by, bearer := range map[string]string{
		"ada": k.person, "desk-" + project: desk(project),
		"agent:a1": mint(map[string]any{"context_kind": "workspace-admin", "agent_id": "a1"}, "qits:admin-agent"),
	} {
		k.call(t, "PUT", addressPath, bearer, setIt, 200)
		k.call(t, "DELETE", addressPath, bearer, remove, 200)
		if c := k.show(t).Changes[0]; c.DecidedBy != by || c.BackupURL != nil {
			t.Errorf("the record of %s: %+v", by, c)
		}
	}
}

// Everyone who may set or remove the address can look at it, and those who
// only read can too.
func TestWhoReadsTheAddress(t *testing.T) {
	k := addressed(t)
	mint := func(claims map[string]any, roles ...string) string { return k.env.Idp.Mint(t, roles, claims) }
	for name, c := range map[string]struct {
		bearer string
		status int
	}{
		"a person":                     {k.person, 200},
		"a plain agent":                {k.agent, 200},
		"a desk admin":                 {k.deskAdmin, 200},
		"an admin agent":               {mint(map[string]any{"context_kind": "workspace-admin", "agent_id": "a1"}, "qits:admin-agent"), 200},
		"the desk, without qits:agent": {mint(map[string]any{"context_kind": "desk-delivery", "project": project, "sub": "desk"}, "qits:desk"), 200},
		"a service of the ci":          {mint(nil, "qits:ci-run"), 403},
		"nobody":                       {"", 401},
	} {
		t.Run(name, func(t *testing.T) { k.call(t, "GET", addressPath, c.bearer, "", c.status) })
	}
}

func TestAnAddressThatIsRefusedChangesNothing(t *testing.T) {
	k := addressed(t)
	ask := func(address string) string { return `{"backupUrl":"` + address + `","reason":"a copy","confirm":true}` }
	for _, address := range []string{
		"", "http://forge.example.test/org/x.git", "https://other.example.test/org/x.git", "https://forge.example.test:8443/org/x.git",
		"https://bot:pw@forge.example.test/org/x.git", wrapperAddress + "?a=b", testkit.ForgeAddress + "/org/../x.git",
		testkit.ForgeAddress + "/x.git", testkit.ForgeAddress + "/git/x/y.git", "../qits-qits.git", "git@forge.example.test:org/x.git",
	} {
		k.refused(t, "PUT", addressPath, k.person, ask(address), 400, "backup-url-refused")
	}
	k.refused(t, "PUT", addressPath, k.person, `{"backupUrl":"`+wrapperAddress+`","reason":"  "}`, 400, "bad-request")
	k.refused(t, "PUT", "/githost/api/projects/nobody/backup-address", k.person, setIt, 404, "no-such-project")
	k.refused(t, "DELETE", addressPath, k.person, `{"reason":"over"}`, 409, "no-backup-url")

	// The copy itself.
	k.refused(t, "PUT", addressPath, k.person, ask(ciAddress), 409, "backup-address-taken")
	k.refused(t, "PUT", addressPath, k.person, ask(testkit.ForgeAddress+"/org/missing.git"), 409, "backup-sign-in-needed")
	k.forge.Create(t, "org/other.git")
	other := k.forge.Repo(t, "org/other.git")
	strange := testkit.Commit(t, other, "", testkit.Text(map[string]string{"README.md": "# Another\n"}), nil, "feat(other-1): seed\n")
	testkit.SetRef(t, other, "refs/heads/master", strange)
	k.refused(t, "PUT", addressPath, k.person, ask(testkit.ForgeAddress+"/org/other.git"), 409, "backup-copy-not-empty")
	testkit.SetRef(t, other, "refs/heads/main", strange)
	k.refused(t, "PUT", addressPath, k.person, ask(testkit.ForgeAddress+"/org/other.git"), 409, "backup-copy-unrelated")
	// A public repository answers every reader, and takes no push without a sign-in.
	k.readOnly = true
	if raw := k.refused(t, "PUT", addressPath, k.person, setIt, 409, "backup-sign-in-needed"); !strings.Contains(raw, "QITS_EGRESS_SECRET_PROJECT_QITS_GITHUB_BACKUP") ||
		!strings.Contains(raw, wrapperAddress) || strings.Contains(raw, "127.0.0.1") {
		t.Errorf("the refusal: %s", raw)
	}
	k.readOnly = false
	k.env.Deps.Backups.Enabled = false
	k.refused(t, "PUT", addressPath, k.person, setIt, 409, "backups-disabled")
	k.untouched(t)
}

func TestTheCopiesEnd(t *testing.T) {
	k := addressed(t)
	k.forge.Create(t, "org/qits-ci-service.git")
	k.set(t, setIt)
	k.env.Deps.Backups.Wait()
	remove := func(body string) apigen.ProjectBackupAddressChanged {
		return decode[apigen.ProjectBackupAddressChanged](t, k.call(t, "DELETE", addressPath, k.person, body, 200))
	}
	if got := remove(`{"reason":"over"}`); !got.Preview || len(got.Repositories) != 2 || k.address(t, ciID) == "" {
		t.Errorf("the preview: %+v", got)
	}
	got := remove(`{"reason":"over","confirm":true}`)
	if got.Preview || got.BackupURL != nil || *got.PreviousBackupURL != wrapperAddress || len(got.Repositories) != 2 ||
		got.Repositories[0].Repository != "qits-qits" || got.Repositories[1].Outcome != apigen.ProjectBackupCopyOutcomeStopped {
		t.Errorf("the removal: %+v", got)
	}
	for _, id := range []string{wrapperID, ciID} {
		if r := k.get(t, id); r.BackupURL != nil || r.LastBackup != nil {
			t.Errorf("after the removal: %+v", r)
		}
	}
	// What is on the forge stays, and a push or a reconcile copies nothing more.
	if !k.copied(t, "org/qits-ci-service.git", ciID) {
		t.Error("the copy is gone")
	}
	k.commitOn(t, ciID, map[string]string{"NEW.md": "new\n"}, nil)
	k.call(t, "POST", base+"/reconcile", k.person, "", 200)
	k.env.Deps.Backups.BackupNow(context.Background(), ciID)
	if k.address(t, ciID) != "" || k.copied(t, "org/qits-ci-service.git", ciID) {
		t.Error("it is still copied")
	}
	changes := k.show(t).Changes
	if len(changes) != 3 || !slices.ContainsFunc(changes, func(c apigen.ProjectBackupAddressChange) bool {
		return *c.Repository == "qits-ci-service" && c.BackupURL == nil && *c.PreviousBackupURL == ciAddress
	}) {
		t.Errorf("the record: %+v", changes)
	}
	if s := k.show(t); s.BackupURL != nil || s.SignIn.Kind != apigen.ProjectBackupSignInKindProjectToken {
		t.Errorf("shown: %+v", s)
	}
}

// A project without a route of its own uses the git host's sign-in, or none.
func TestTheSignInOfAProjectWithoutARoute(t *testing.T) {
	k := addressed(t)
	k.setGitmodules(t, ciGitmodules)
	k.commitOn(t, wrapperID, map[string]string{outside.EgressConfigPath: "version: 1\nroutes: []\n"}, nil)
	if s := k.show(t).SignIn; s.Kind != apigen.ProjectBackupSignInKindNone || s.Route != nil || !strings.Contains(s.Detail, "remote-login") {
		t.Errorf("without one: %+v", s)
	}
	testkit.SignIn(t, k.env.Deps.Forge, "https://bot:pw@forge.example.test")
	s := k.show(t).SignIn
	if s.Kind != apigen.ProjectBackupSignInKindShared || strings.Contains(s.Detail, "pw@") {
		t.Errorf("with the shared one: %+v", s)
	}
}

func TestTheForgeOfAWrapperWithAnAddressStays(t *testing.T) {
	const here = "https://git.example.test/org/qits-qits.git"
	for _, c := range []struct{ current, raw, want string }{
		{"", "https://Forge.Example.Test/Org/a.git", testkit.ForgeAddress + "/Org/a.git"},
		{"", here, ""},
		{here, "https://git.example.test/other/a.git", "https://git.example.test/other/a.git"},
		{here, wrapperAddress, ""},
	} {
		got, err := wrapper.WrapperTarget(c.current, testkit.ForgeAddress, c.raw)
		if got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("from %q to %q: %q, %v", c.current, c.raw, got, err)
		}
	}
	if _, err := wrapper.WrapperTarget("", "", wrapperAddress); err == nil {
		t.Error("a platform without a forge took an address")
	}
}
