package server_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// rawDelete sends a deletion of ref by hand, with old as its old commit, and
// answers what the git host reports. No git client sends a wrong old commit.
func (f *fixture) rawDelete(t *testing.T, bearer, old, ref string) string {
	t.Helper()
	body := pktLine(old+" "+strings.Repeat("0", 40)+" "+ref+"\x00report-status delete-refs") + "0000"
	req, _ := http.NewRequest("POST", f.url("contract-service")+"/git-receive-pack", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/x-git-receive-pack-request")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return string(raw)
}

// An agent gives up the branch of its item; it does not delete it by a push
// (qits-5460).
func TestAnAgentDeletesNoItemBranchByAPush(t *testing.T) {
	logs := &logSink{}
	env := testkit.Start(t, testkit.Options{Log: logs, Config: func(c *config.Config) { c.StorageClient = storage }})
	f := &fixture{Env: env, storage: env.Idp.Mint(t, []string{"qits:system", "clients/" + storage}, nil),
		system: env.Idp.Mint(t, []string{"qits:system"}, nil)}
	f.provision(t)
	f.seed(t)
	agent := f.Idp.Mint(t, []string{"qits:agent"}, map[string]any{"context_kind": "workspace",
		"git_refs": []string{"refs/heads/ticket/qits-1", "refs/heads/ticket/qits-1-*", "refs/heads/external/fox"}})
	repo := testkit.Repo(t, f.Deps.Repos, repoID)
	at := func(ref string) string {
		t.Helper()
		sha, err := repo.RefSHA(t.Context(), ref)
		if err != nil {
			t.Fatal(err)
		}
		return sha
	}
	dir := t.TempDir()
	f.MustGit(t, "", agent, "clone", "-q", f.url("contract-service"), dir)
	// ticket/qits-1-merged has no commit that main lacks.
	f.MustGit(t, dir, agent, "push", "-q", "origin", "HEAD:refs/heads/ticket/qits-1-merged")
	f.MustGit(t, dir, agent, "commit", "-q", "--allow-empty", "-m", "feat(qits-1): x")
	f.MustGit(t, dir, agent, "push", "-q", "origin", "HEAD:refs/heads/ticket/qits-1", "HEAD:refs/heads/ticket/qits-1-fix", "HEAD:refs/heads/external/fox")
	tip := at("refs/heads/ticket/qits-1")
	f.MustGit(t, dir, agent, "commit", "-q", "--allow-empty", "-m", "feat(qits-1): y")
	f.Bus.Take()

	const command = "qits work branch give-up --entity qits-1 --repository contract-service"
	for _, c := range []struct {
		push []string
		want string
	}{
		{[]string{":refs/heads/ticket/qits-1"}, command + ` --reason "<why>"`},
		{[]string{"--delete", "ticket/qits-1-fix"}, command + ` --branch ticket/qits-1-fix --reason "<why>"`},
		{[]string{":ticket/qits-1-merged"}, command + " --branch ticket/qits-1-merged"},
		{[]string{"HEAD:refs/heads/ticket/qits-1", ":refs/heads/ticket/qits-1-fix"},
			"refs/heads/ticket/qits-1: refused with the whole push, because it deletes refs/heads/ticket/qits-1-fix"},
	} {
		before := len(logs.String())
		out, err := f.Git(t, dir, agent, append([]string{"push", "origin"}, c.push...)...)
		if err == nil || !strings.Contains(out, c.want) || !strings.Contains(out, "(pre-receive hook declined)") {
			t.Errorf("%v: %v %s", c.push, err, out)
		}
		if line := logs.String()[before:]; strings.Count(line, `msg="push refused"`) != 1 || !strings.Contains(line, `rule="branch deletion"`) {
			t.Errorf("%v logged %s", c.push, line)
		}
	}
	for _, old := range []string{tip, strings.Repeat("0", 40), strings.Repeat("a", 40)} {
		if got := f.rawDelete(t, agent, old, "refs/heads/ticket/qits-1"); !strings.Contains(got, "ng refs/heads/ticket/qits-1") {
			t.Errorf("old commit %s: %q", old, got)
		}
	}
	for _, ref := range []string{"refs/heads/ticket/qits-1", "refs/heads/ticket/qits-1-fix"} {
		if at(ref) != tip {
			t.Errorf("%s is at %q", ref, at(ref))
		}
	}
	if at("refs/heads/ticket/qits-1-merged") == "" {
		t.Error("the merged branch is gone")
	}
	if evs := f.Bus.Take(); len(evs) != 0 {
		t.Fatalf("events: %+v", evs)
	}

	// What an agent pushes otherwise goes on: a commit, the branch after a
	// rebase, and the deletion of a branch that belongs to no item.
	f.MustGit(t, dir, agent, "push", "-q", "origin", "HEAD:refs/heads/ticket/qits-1")
	f.MustGit(t, dir, agent, "commit", "-q", "--amend", "--allow-empty", "-m", "feat(qits-1): z")
	f.MustGit(t, dir, agent, "push", "-q", "--force-with-lease", "origin", "HEAD:refs/heads/ticket/qits-1")
	f.MustGit(t, dir, agent, "push", "-q", "origin", ":refs/heads/external/fox")
	if at("refs/heads/external/fox") != "" {
		t.Error("external/fox is still there")
	}
	// qits-workspaces deletes merged branches with a push of its own.
	f.MustGit(t, dir, f.system, "push", "-q", "--force-with-lease=refs/heads/ticket/qits-1-fix:"+tip, "origin", ":refs/heads/ticket/qits-1-fix")
	if at("refs/heads/ticket/qits-1-fix") != "" {
		t.Error("the platform's deletion did nothing")
	}
}

// The default branch's seatbelt holds against a deletion that names no old
// commit, too: git carries it out.
func TestADeletionWithoutAnOldCommitDoesNotPassTheSeatbelt(t *testing.T) {
	f := start(t, func(c *config.Config) { c.ProtectDefaultBranch = true })
	f.provision(t)
	sha := f.seed(t)
	if got := f.rawDelete(t, f.system, strings.Repeat("0", 40), "refs/heads/main"); !strings.Contains(got, "ng refs/heads/main hook declined") {
		t.Errorf("%q", got)
	}
	if got, err := testkit.Repo(t, f.Deps.Repos, repoID).RefSHA(t.Context(), "refs/heads/main"); err != nil || got != sha {
		t.Fatalf("main is at %q: %v", got, err)
	}
}

// git takes a no-break space in the name of a ref; no rule may lose such a ref.
func TestANoBreakSpaceHidesNoRef(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	f.seed(t)
	agent := f.Idp.Mint(t, []string{"qits:agent"}, map[string]any{"context_kind": "workspace",
		"git_refs": []string{"refs/heads/ticket/qits-1", "refs/heads/ticket/qits-1-*"}})
	repo := testkit.Repo(t, f.Deps.Repos, repoID)
	dir := t.TempDir()
	f.MustGit(t, "", agent, "clone", "-q", f.url("contract-service"), dir)
	f.MustGit(t, dir, agent, "commit", "-q", "--allow-empty", "-m", "feat(qits-1): x")
	for _, ref := range []string{"refs/heads/other\u00a0x", "refs/qits/given-up/a\u00a0b", "refs/tags/2026.1.1\u00a0"} {
		out, err := f.Git(t, dir, agent, "push", "origin", "HEAD:"+ref)
		if sha, _ := repo.RefSHA(t.Context(), ref); err == nil || sha != "" {
			t.Errorf("%q is at %q: %s", ref, sha, out)
		}
	}
	const own = "refs/heads/ticket/qits-1-a\u00a0b"
	f.MustGit(t, dir, agent, "push", "-q", "origin", "HEAD:"+own)
	f.rawDelete(t, agent, strings.Repeat("0", 40), own)
	if sha, _ := repo.RefSHA(t.Context(), own); sha == "" {
		t.Error("the agent deleted the branch")
	}
}
