package server_test

import (
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// giveUp pushes a commit of its own to branch and deletes the branch with
// keep=true. It returns the commit and the ref that keeps it.
func (f *fixture) giveUp(t *testing.T, branch string) (sha, kept string) {
	t.Helper()
	dir := t.TempDir()
	f.MustGit(t, "", f.system, "clone", "-q", f.url("contract-service"), dir)
	f.MustGit(t, dir, f.system, "commit", "-q", "--allow-empty", "-m", "feat(qits-1): "+branch)
	f.MustGit(t, dir, f.system, "push", "-q", "origin", "HEAD:refs/heads/"+branch)
	sha = strings.TrimSpace(f.MustGit(t, dir, f.system, "rev-parse", "HEAD"))
	res, body := f.Request(t, "DELETE", "/githost/api/repositories/"+repoID+"/branches/"+branch+"?keep=true&expectedSha="+sha, f.system, "")
	if res.StatusCode != 204 {
		t.Fatalf("give up: %d %s", res.StatusCode, body)
	}
	return sha, "refs/qits/given-up/" + branch + "/" + sha
}

func TestAKeptRefIsInNoCloneFetchOrBranchList(t *testing.T) {
	f := startScoped(t)
	sha, kept := f.giveUp(t, "ticket/qits-1")
	agent := f.Idp.Mint(t, []string{"qits:agent", "qits:system"}, map[string]any{"git_refs": []string{"refs/heads/ticket/qits-1"}})

	for _, version := range []string{"0", "1", "2"} {
		dir := t.TempDir()
		v := []string{"-c", "protocol.version=" + version}
		f.MustGit(t, "", agent, append(v, "clone", "-q", f.url("contract-service"), dir)...)
		f.MustGit(t, dir, agent, append(v, "fetch", "-q", "--prune", "--tags", "origin")...)
		if out, err := f.Git(t, dir, agent, "cat-file", "-e", sha); err == nil {
			t.Fatalf("v%s: a clone brought the kept commit: %s", version, out)
		}
		// Its commit can be fetched by its id in every version.
		f.MustGit(t, dir, agent, append(v, "fetch", "-q", "origin", sha)...)
	}

	// What goes over the wire before a client has asked for anything.
	for _, c := range []struct{ service, protocol string }{
		{"git-upload-pack", ""}, {"git-upload-pack", "version=1"}, {"git-upload-pack", "version=2"},
		{"git-receive-pack", ""}, {"git-receive-pack", "version=1"}, {"git-receive-pack", "version=2"},
	} {
		req, _ := http.NewRequest("GET", f.url("contract-service")+"/info/refs?service="+c.service, nil)
		req.Header.Set("Authorization", "Bearer "+f.system)
		if c.protocol != "" {
			req.Header.Set("Git-Protocol", c.protocol)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || strings.Contains(string(raw), "refs/qits") || strings.Contains(string(raw), sha) {
			t.Errorf("%v: %d %q", c, res.StatusCode, raw)
		}
		if v2 := c.service == "git-upload-pack" && c.protocol == "version=2"; !v2 && !strings.Contains(string(raw), "refs/heads/main") {
			t.Errorf("%v does not advertise main: %q", c, raw)
		}
	}
	for _, args := range [][]string{{"ls-remote", "--heads", "--tags"}, {"-c", "protocol.version=0", "ls-remote"}} {
		if out := f.MustGit(t, "", agent, append(args, f.url("contract-service"))...); strings.Contains(out, "refs/qits") {
			t.Errorf("%v: %s", args, out)
		}
	}

	for _, path := range []string{"/branches", ""} {
		res, body := f.Request(t, "GET", "/githost/api/repositories/"+repoID+path, f.system, "")
		if res.StatusCode != 200 || !strings.Contains(body, "main") || strings.Contains(body, "given-up") || strings.Contains(body, "ticket/qits-1") {
			t.Errorf("%q: %d %s", path, res.StatusCode, body)
		}
	}
	if kept != strings.TrimSpace(f.MustGit(t, f.Deps.Repos.Path(repoID), "", "for-each-ref", "--format=%(refname)", "refs/qits")) {
		t.Fatal("the kept ref is not there: the test proves nothing")
	}
}

// An agent that may read the repository and push the branch brings it back
// with a plain fetch and push, also after the repack.
func TestAGivenUpBranchIsTakenBack(t *testing.T) {
	f := startScoped(t)
	sha, kept := f.giveUp(t, "ticket/qits-1")
	agent := f.Idp.Mint(t, []string{"qits:agent", "qits:system"}, map[string]any{"git_refs": []string{"refs/heads/ticket/qits-1"}})
	reader := f.Idp.Mint(t, []string{"qits:git:read"}, map[string]any{"project": projectID, "repository": repoID})
	dir := t.TempDir()
	f.MustGit(t, "", reader, "clone", "-q", f.url("contract-service"), dir)
	f.MustGit(t, dir, reader, "fetch", "-q", "origin", kept)
	f.Bus.Take()
	f.MustGit(t, dir, agent, "push", "-q", "origin", "FETCH_HEAD:refs/heads/ticket/qits-1")
	repo := testkit.Repo(t, f.Deps.Repos, repoID)
	for _, ref := range []string{"refs/heads/ticket/qits-1", kept} {
		if got, err := repo.RefSHA(t.Context(), ref); err != nil || got != sha {
			t.Errorf("%s: %q %v", ref, got, err)
		}
	}
	if evs := f.Bus.Take(); len(evs) != 1 || evs[0].Name != events.PublishCommit {
		t.Fatalf("events: %+v", evs)
	}
}

// The nodes' git mirrors fetch refs/* (qits-mirror-node-godaemon), and most
// clones fetch from a mirror: a kept ref is there too, and in none of those
// clones.
func TestAMirrorHoldsTheKeptRefs(t *testing.T) {
	f := startScoped(t)
	mirror := filepath.Join(t.TempDir(), "mirror.git")
	f.MustGit(t, "", f.system, "clone", "-q", "--mirror", f.url("contract-service"), mirror)
	sha, kept := f.giveUp(t, "ticket/qits-1")
	f.MustGit(t, mirror, f.system, "fetch", "-q", "--prune", f.url("contract-service"), "+refs/*:refs/*")
	if out := f.MustGit(t, mirror, "", "for-each-ref", "--format=%(objectname) %(refname)", "refs/qits", "refs/heads/ticket"); out != sha+" "+kept+"\n" {
		t.Fatalf("the mirror's refs: %s", out)
	}
	dir := t.TempDir()
	f.MustGit(t, "", "", "clone", "-q", "file://"+mirror, dir)
	if _, err := f.Git(t, dir, "", "cat-file", "-e", sha); err == nil {
		t.Fatal("a clone of the mirror brought the kept commit")
	}
	f.MustGit(t, dir, "", "fetch", "-q", "origin", kept)
}

func TestNobodyPushesToTheHostsOwnRefs(t *testing.T) {
	f := startScoped(t)
	sha, kept := f.giveUp(t, "ticket/qits-1")
	f.Bus.Take()
	dir := t.TempDir()
	f.MustGit(t, "", f.system, "clone", "-q", f.url("contract-service"), dir)
	before := f.MustGit(t, f.Deps.Repos.Path(repoID), "", "for-each-ref")
	for name, bearer := range map[string]string{
		"agent":   f.Idp.Mint(t, []string{"qits:agent", "qits:system"}, map[string]any{"git_refs": []string{"refs/heads/ticket/qits-1", "refs/qits/*"}}),
		"desk":    f.Idp.Mint(t, []string{"qits:desk-admin", "qits:system"}, nil),
		"person":  f.Idp.Mint(t, []string{"qits:admin", "qits:system"}, map[string]any{"credential_type": "cli"}),
		"service": f.system,
		"storage": f.storage,
	} {
		for what, url := range map[string]string{"name": f.url("contract-service"), "id": f.URL + "/git/" + repoID} {
			for _, spec := range []string{"HEAD:refs/qits/given-up/x/" + sha, "HEAD:refs/qits/x", "HEAD:refs/qits", "+HEAD:" + kept} {
				if out, err := f.Git(t, dir, bearer, "push", "-q", url, spec, "HEAD:refs/heads/ticket/qits-1"); err == nil {
					t.Errorf("%s by %s pushed %s: %s", name, what, spec, out)
				} else if name == "service" && !strings.Contains(out, "is the git host's own") {
					t.Errorf("%s: %s", spec, out)
				}
			}
			// git looks a ref to delete up in the advertisement, which hides it; by
			// a request made by hand the delete reaches the hook.
			line := sha + " " + strings.Repeat("0", 40) + " " + kept + "\x00report-status delete-refs"
			body := pktLine(line) + "0000"
			req, _ := http.NewRequest("POST", url+"/git-receive-pack", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+bearer)
			req.Header.Set("Content-Type", "application/x-git-receive-pack-request")
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			raw, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode == 200 && !strings.Contains(string(raw), "ng "+kept) {
				t.Errorf("%s by %s: the delete was not refused: %q", name, what, raw)
			}
		}
	}
	if after := f.MustGit(t, f.Deps.Repos.Path(repoID), "", "for-each-ref"); after != before {
		t.Fatalf("refs moved:\n%s\nwere\n%s", after, before)
	}
	if evs := f.Bus.Take(); len(evs) != 0 {
		t.Fatalf("events: %+v", evs)
	}
}

func pktLine(s string) string { return fmt.Sprintf("%04x%s", len(s)+4, s) }
