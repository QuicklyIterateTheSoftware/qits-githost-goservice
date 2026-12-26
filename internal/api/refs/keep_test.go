package refs_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/maintenance"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

const givenUp = "refs/qits/given-up/"

// allRefs is every ref of repository id with its object.
func (f *fixture) allRefs(id string) string {
	f.t.Helper()
	return f.git(id, "for-each-ref", "--format=%(refname) %(objectname)")
}

// sideCommit puts a commit of its own on branch and returns it.
func (f *fixture) sideCommit(id, branch string) string {
	f.t.Helper()
	w := f.work()
	w.write("own.txt", branch+"\n")
	w.commit("feat(qits-1): " + branch)
	w.push(id, "HEAD:refs/heads/"+branch)
	return w.head()
}

func (f *fixture) repo(id string) *gitrepo.Repo {
	f.t.Helper()
	return testkit.Repo(f.t, f.Deps.Repos, id)
}

func keepPath(id, branch, sha string) string {
	return api + id + "/branches/" + branch + "?keep=true&expectedSha=" + sha
}

// refused gives branch up, expects the refusal, and that nothing changed.
func (f *fixture) refused(status int, code, id, path string) {
	f.t.Helper()
	before := f.allRefs(id)
	f.Bus.Take()
	got, out := f.call("DELETE", path, nil)
	if got != status || out["error"] != code {
		f.t.Errorf("%s: %d %v, want %d %s", path, got, out, status, code)
	}
	equal(f.t, "refs after "+path, f.allRefs(id), before)
	if evs := f.Bus.Take(); len(evs) != 0 {
		f.t.Errorf("%s: events %+v", path, evs)
	}
}

func TestAKeptBranchIsDeletedAndItsCommitStays(t *testing.T) {
	f := start(t)
	repo := f.seed()
	sha := f.sideCommit(repo, "ticket/qits-1")
	f.Bus.Take()

	f.expect(204, "DELETE", keepPath(repo, "ticket/qits-1", sha)+"&projectId=proj&repoName=contract-service", nil)
	equal(t, "branch", f.ref(repo, "refs/heads/ticket/qits-1"), "")
	equal(t, "kept", f.ref(repo, givenUp+"ticket/qits-1/"+sha), sha)
	evs := f.Bus.Take()
	if len(evs) != 1 || evs[0].Name != events.DeleteBranch {
		t.Fatalf("events: %+v", evs)
	}
	payload, _ := json.Marshal(evs[0].Payload)
	if !strings.Contains(string(payload), `"branch":"ticket/qits-1"`) || !strings.Contains(string(payload), `"sha":"`+sha) {
		t.Fatalf("payload: %s", payload)
	}

	// The caller who lost the answer asks again: the same answer, no second event.
	f.expect(204, "DELETE", keepPath(repo, "ticket/qits-1", sha), nil)
	if evs := f.Bus.Take(); len(evs) != 0 {
		t.Fatalf("events of the repeated call: %+v", evs)
	}
	// Without keep, or for a commit nobody kept, the branch is just not there.
	f.refused(404, "no-such-branch", repo, api+repo+"/branches/ticket/qits-1?expectedSha="+sha)
	f.refused(404, "no-such-branch", repo, keepPath(repo, "ticket/qits-1", f.ref(repo, "refs/heads/main")))

	// Taken back and given up again, at that commit and at another one.
	f.git(repo, "update-ref", "refs/heads/ticket/qits-1", sha)
	f.expect(204, "DELETE", keepPath(repo, "ticket/qits-1", sha), nil)
	next := f.sideCommit(repo, "ticket/qits-1")
	f.expect(204, "DELETE", keepPath(repo, "ticket/qits-1", next), nil)
	equal(t, "branch", f.ref(repo, "refs/heads/ticket/qits-1"), "")
	for _, c := range []string{sha, next} {
		equal(t, "kept", f.ref(repo, givenUp+"ticket/qits-1/"+c), c)
	}
}

func TestAKeepThatIsRefusedChangesNothing(t *testing.T) {
	f := start(t)
	repo := f.seed()
	sha := f.sideCommit(repo, "x")
	main := f.ref(repo, "refs/heads/main")

	f.refused(400, "bad-request", repo, api+repo+"/branches/x?keep=true")
	f.refused(400, "bad-request", repo, api+repo+"/branches/x?keep=maybe&expectedSha="+sha)
	f.refused(400, "bad-request", repo, api+repo+"/branches/x?keep=true&expectedSha="+sha[:12])
	f.refused(400, "bad-request", repo, keepPath(repo, "a..b", sha))
	f.refused(409, "ref-moved", repo, keepPath(repo, "x", main))
	f.refused(409, "protected-branch", repo, keepPath(repo, "main", main))
	f.refused(404, "no-such-branch", repo, keepPath(repo, "y", sha))
	f.refused(404, "no-such-repository", repo, keepPath(newID(), "x", sha))
	for _, role := range []string{"qits:agent", "qits:admin", "qits:desk-admin"} {
		if status, _ := f.callAs(f.Idp.Mint(t, []string{role}, nil), "DELETE", keepPath(repo, "x", sha), nil); status != 403 {
			t.Errorf("%s: %d", role, status)
		}
	}
	equal(t, "branch", f.ref(repo, "refs/heads/x"), sha)

	// keep=false is the plain delete.
	f.expect(204, "DELETE", api+repo+"/branches/x?keep=false", nil)
	equal(t, "kept", f.git(repo, "for-each-ref", "refs/qits/"), "")
}

// Each half of the step fails alone: the kept ref cannot be written, or the
// branch cannot be locked. Neither happens then.
func TestAKeepIsOneStep(t *testing.T) {
	f := start(t)
	repo := f.seed()
	sha := f.sideCommit(repo, "x")
	before := f.allRefs(repo)
	fails := func(what string) {
		t.Helper()
		f.Bus.Take()
		f.expect(500, "DELETE", keepPath(repo, "x", sha), nil)
		equal(t, what, f.allRefs(repo), before)
		if evs := f.Bus.Take(); len(evs) != 0 {
			t.Fatalf("%s: events %+v", what, evs)
		}
	}
	lock := f.Deps.Repos.Path(repo) + "/refs/heads/x.lock"
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	fails("the branch is locked")
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	f.readOnly(repo, "refs/qits")
	fails("refs/qits cannot be written")
	for _, dir := range []string{"", "/given-up", "/given-up/x"} {
		if err := os.Chmod(f.Deps.Repos.Path(repo)+"/refs/qits"+dir, 0o755); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	f.expect(204, "DELETE", keepPath(repo, "x", sha), nil)
}

// Two callers at once: both are told that it happened, and it is announced once.
func TestTwoKeepsAtOnce(t *testing.T) {
	f := start(t)
	repo := f.seed()
	for range 5 {
		sha := f.sideCommit(repo, "x")
		f.Bus.Take()
		var done sync.WaitGroup
		status := make([]int, 2)
		for i := range status {
			done.Go(func() {
				res, _ := f.Request(t, "DELETE", keepPath(repo, "x", sha), f.system, "")
				status[i] = res.StatusCode
			})
		}
		done.Wait()
		// One of them may meet the other's lock, which is a fault it may repeat.
		if status[0] != 204 && status[1] != 204 {
			t.Fatalf("statuses %v", status)
		}
		f.expect(204, "DELETE", keepPath(repo, "x", sha), nil)
		equal(t, "branch", f.ref(repo, "refs/heads/x"), "")
		equal(t, "kept", f.ref(repo, givenUp+"x/"+sha), sha)
		if n := len(f.Bus.Take()); n != 1 {
			t.Fatalf("%d events", n)
		}
	}
}

// The service's own repack, with a cruft pack whose time is up: the kept
// commit stays, and a commit that nothing keeps goes.
func TestAKeptCommitOutlivesTheRepackAndTheCruft(t *testing.T) {
	f := start(t)
	repo := f.seed()
	kept, lost := f.sideCommit(repo, "kept"), f.sideCommit(repo, "lost")
	repacker := &maintenance.Repacker{Store: f.Deps.Repos}
	repack := func() {
		t.Helper()
		if err := repacker.Repack(t.Context(), repo); err != nil {
			t.Fatal(err)
		}
	}
	// The branches were packed two months ago: an object is as old as its pack.
	repack()
	packs, _ := filepath.Glob(filepath.Join(f.Deps.Repos.Path(repo), "objects", "pack", "*"))
	old := time.Now().Add(-60 * 24 * time.Hour)
	for _, p := range packs {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	f.expect(204, "DELETE", keepPath(repo, "kept", kept), nil)
	f.expect(204, "DELETE", api+repo+"/branches/lost", nil)
	repack()
	equal(t, "content", f.blob(repo, kept, "own.txt"), "kept\n")
	equal(t, "kept ref", f.ref(repo, givenUp+"kept/"+kept), kept)
	if _, ok, err := f.repo(repo).ResolveCommit(t.Context(), lost); ok || err != nil {
		t.Fatalf("the cruft is still there: the test proves nothing (%v)", err)
	}
	// Its refs are packed now, and it is given up and repeated all the same.
	again := f.sideCommit(repo, "kept")
	f.expect(204, "DELETE", keepPath(repo, "kept", again), nil)
	f.expect(204, "DELETE", keepPath(repo, "kept", kept), nil)
}

// A kept ref is a file in directories. Branch names that meet as file and
// directory cost nobody a commit, whichever comes first, packed or not.
func TestKeptRefsThatMeet(t *testing.T) {
	f := start(t)
	repo := f.seed()
	// a and a/b do not meet: a's commit lies beside the directory a/b.
	for _, branch := range []string{"a", "a/b"} {
		sha := f.sideCommit(repo, branch)
		f.expect(204, "DELETE", keepPath(repo, branch, sha), nil)
		equal(t, branch, f.ref(repo, givenUp+branch+"/"+sha), sha)
	}
	for _, packed := range []bool{false, true} {
		id := f.seed()
		first := f.sideCommit(id, "a")
		f.expect(204, "DELETE", keepPath(id, "a", first), nil)
		if packed {
			f.git(id, "pack-refs", "--all", "--prune")
		}
		second := f.sideCommit(id, "a/"+first)
		f.refused(409, "kept-ref-taken", id, keepPath(id, "a/"+first, second))

		// The other way round.
		id = f.seed()
		first = f.ref(id, "refs/heads/main")
		second = f.sideCommit(id, "a/"+first)
		f.expect(204, "DELETE", keepPath(id, "a/"+first, second), nil)
		if packed {
			f.git(id, "pack-refs", "--all", "--prune")
		}
		f.git(id, "update-ref", "refs/heads/a", first)
		f.refused(409, "kept-ref-taken", id, keepPath(id, "a", first))
	}
	// A kept ref that names one commit and holds another was made by hand.
	sha := f.sideCommit(repo, "c")
	f.git(repo, "update-ref", givenUp+"c/"+sha, f.ref(repo, "refs/heads/main"))
	f.refused(409, "kept-ref-taken", repo, keepPath(repo, "c", sha))
}

func TestOddAndLongNamesAreKept(t *testing.T) {
	f := start(t)
	repo := f.seed()
	main := f.ref(repo, "refs/heads/main")
	for branch, escaped := range map[string]string{
		`q"uo'te$x`:              `q%22uo%27te$x`,
		"ünï/côde":               "%C3%BCn%C3%AF/c%C3%B4de",
		"per%cent#and;semi&co":   "per%25cent%23and%3Bsemi%26co",
		"@/HEAD":                 "@/HEAD",
		strings.Repeat("n", 250): strings.Repeat("n", 250),
		strings.Repeat("d/", 60): "",
	} {
		if escaped == "" {
			branch += "end"
			escaped = branch
		}
		f.git(repo, "update-ref", "refs/heads/"+branch, main)
		f.expect(204, "DELETE", keepPath(repo, escaped, main), nil)
		equal(t, "branch "+branch, f.ref(repo, "refs/heads/"+branch), "")
		equal(t, "kept "+branch, f.ref(repo, givenUp+branch+"/"+main), main)
	}
	// As long as a branch can be, its kept ref's file has no name any more.
	room := 4095 - len(f.Deps.Repos.Path(repo)+"/refs/heads/") - len(".lock")
	segment := strings.Repeat("d", 199) + "/"
	long := strings.Repeat(segment, room/200) + strings.Repeat("e", room%200)
	f.git(repo, "update-ref", "refs/heads/"+long, main)
	f.refused(400, "bad-request", repo, keepPath(repo, long, main))
	// 49 bytes less, for given-up/ and /<commit>, and it is kept.
	fits := long[len(givenUp)-len("refs/heads/")+1+40:]
	f.git(repo, "update-ref", "refs/heads/"+fits, main)
	f.expect(204, "DELETE", keepPath(repo, fits, main), nil)
}
