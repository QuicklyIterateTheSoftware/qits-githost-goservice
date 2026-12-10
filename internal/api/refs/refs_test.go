package refs_test

import (
	"encoding/json"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/events"
)

// seed is a repository with main carrying two files, and release/1 beside it.
func (f *fixture) seed() string {
	f.t.Helper()
	id := f.create()
	w := f.work()
	w.write("pom.xml", "<version>0</version>\n")
	w.write("README.md", "seed\n")
	w.commit("seed")
	w.git("branch", "release/1")
	w.push(id, "main", "release/1")
	return id
}

const zeros = "0000000000000000000000000000000000000000"

func tagBody(name, sha, message string) map[string]any {
	return map[string]any{"name": name, "sha": sha, "message": message}
}

func commitBody(ref, message string) map[string]any {
	body := map[string]any{"ref": ref}
	if message != "" {
		body["message"] = message
	}
	return body
}

// onTip names the ref's current tip as the body's expectedOld, the
// compare-and-swap every commit carries (qits-3588).
func (f *fixture) onTip(repo string, body map[string]any) map[string]any {
	f.t.Helper()
	body["expectedOld"] = f.ref(repo, body["ref"].(string))
	return body
}

func TestATagIsAnnotatedAndPointsAtTheCommit(t *testing.T) {
	f := start(t)
	repo := f.seed()
	head := f.ref(repo, "refs/heads/main")
	f.Bus.Take()
	body := tagBody("2026.903.120000", "refs/heads/main", "released")
	body["projectId"], body["repoName"] = "proj", "contract-service"
	tagged := f.expect(201, "POST", api+repo+"/tags", body)

	equal(t, "tag", tagged["tag"], "refs/tags/2026.903.120000")
	equal(t, "object", tagged["object"], head)
	if tagged["sha"] == head {
		t.Fatal("the tag ref names the commit, not a tag object")
	}
	equal(t, "ref", f.ref(repo, "refs/tags/2026.903.120000"), tagged["sha"])
	equal(t, "peeled", strings.TrimSpace(f.git(repo, "rev-parse", "refs/tags/2026.903.120000^{}")), head)
	if kind := strings.TrimSpace(f.git(repo, "cat-file", "-t", tagged["sha"].(string))); kind != "tag" {
		t.Fatalf("the ref names a %s", kind)
	}
	if !strings.Contains(f.git(repo, "cat-file", "tag", tagged["sha"].(string)), "\n\nreleased\n") {
		t.Fatal("the tag lacks its message")
	}

	evs := f.Bus.Take()
	if len(evs) != 1 || evs[0].Name != events.PublishTag {
		t.Fatalf("events: %+v", evs)
	}
	payload, _ := json.Marshal(evs[0].Payload)
	for _, want := range []string{`"tagName":"2026.903.120000"`, `"annotated":true`, `"targetSha":"` + head, `"projectId":"proj"`, `"repoName":"contract-service"`} {
		if !strings.Contains(string(payload), want) {
			t.Errorf("payload lacks %s: %s", want, payload)
		}
	}
}

func TestAnExistingTagIsRefusedWithAnAnswerOfItsOwn(t *testing.T) {
	f := start(t)
	repo := f.seed()
	first := f.expect(201, "POST", api+repo+"/tags", tagBody("2026.903.130000", "refs/heads/main", "first"))["sha"]
	f.Bus.Take()

	again := f.expect(409, "POST", api+repo+"/tags", tagBody("2026.903.130000", "refs/heads/main", "again"))
	equal(t, "error", again["error"], "tag-exists")
	equal(t, "tag", again["tag"], "refs/tags/2026.903.130000")
	equal(t, "sha", again["sha"], first)
	equal(t, "ref", f.ref(repo, "refs/tags/2026.903.130000"), first)
	full := f.expect(409, "POST", api+repo+"/tags", tagBody("refs/tags/2026.903.130000", "refs/heads/main", "full"))
	equal(t, "error", full["error"], "tag-exists")
	if evs := f.Bus.Take(); len(evs) != 0 {
		t.Fatalf("a refused tag announced %+v", evs)
	}
}

func TestATagOfNothingIsNamedRatherThanGuessed(t *testing.T) {
	f := start(t)
	repo := f.seed()
	equal(t, "error", f.expect(404, "POST", api+repo+"/tags", tagBody("2026.903.140000", "refs/heads/nope", "x"))["error"], "no-such-object")
	f.expect(400, "POST", api+repo+"/tags", tagBody("", "refs/heads/main", "x"))
	f.expect(400, "POST", api+repo+"/tags", tagBody("a b", "refs/heads/main", "x"))
	f.expect(400, "POST", api+repo+"/tags", nil)
	equal(t, "error", f.expect(404, "POST", api+newID()+"/tags", tagBody("v1", "refs/heads/main", "x"))["error"], "no-such-repository")
	// A tree is not a commit.
	tree := strings.TrimSpace(f.git(repo, "rev-parse", "main^{tree}"))
	f.expect(400, "POST", api+repo+"/tags", tagBody("v2", tree, "x"))
}

func TestFilesAreWrittenAsOneCommitOnTheTip(t *testing.T) {
	f := start(t)
	repo := f.seed()
	tip := f.ref(repo, "refs/heads/release/1")
	f.Bus.Take()
	body := f.onTip(repo, commitBody("refs/heads/release/1", "test(qits-1): bump the manifests"))
	body["files"] = map[string]string{"pom.xml": "<version>2026.903.1</version>\n", "web/package.json": "{\"v\":1}\n"}
	body["author"] = map[string]string{"name": " Release Bot ", "email": "bot@qits.test"}
	committed := f.expect(200, "POST", api+repo+"/commits", body)

	equal(t, "outcome", committed["outcome"], "committed")
	equal(t, "parent", committed["parent"], tip)
	sha := committed["sha"].(string)
	equal(t, "ref", f.ref(repo, "refs/heads/release/1"), sha)
	equal(t, "pom", f.blob(repo, sha, "pom.xml"), "<version>2026.903.1</version>\n")
	if !has(f.paths(repo, sha), "web/package.json") {
		t.Fatal("web/package.json is missing")
	}
	equal(t, "parents", f.parents(repo, sha), []string{tip})
	raw := f.git(repo, "cat-file", "commit", sha)
	if !strings.Contains(raw, "\nauthor Release Bot <bot@qits.test> ") || !strings.Contains(raw, "\ncommitter Release Bot <bot@qits.test> ") {
		t.Fatalf("author: %s", raw)
	}
	equal(t, "message", f.message(repo, sha), "test(qits-1): bump the manifests\n")
	evs := f.Bus.Take()
	if len(evs) != 1 || evs[0].Name != events.PublishCommit {
		t.Fatalf("events: %+v", evs)
	}
}

func TestAnEditThatChangesNothingWritesNothing(t *testing.T) {
	f := start(t)
	repo := f.seed()
	tip := f.ref(repo, "refs/heads/release/1")
	f.Bus.Take()
	body := f.onTip(repo, commitBody("refs/heads/release/1", "test(qits-1): same bytes"))
	body["files"] = map[string]string{"pom.xml": "<version>0</version>\n"}
	answer := f.expect(200, "POST", api+repo+"/commits", body)
	equal(t, "outcome", answer["outcome"], "unchanged")
	equal(t, "sha", answer["sha"], tip)
	equal(t, "ref", f.ref(repo, "refs/heads/release/1"), tip)
	if evs := f.Bus.Take(); len(evs) != 0 {
		t.Fatalf("an unchanged commit announced %+v", evs)
	}
}

func TestADeletionIsPartOfTheSameCommit(t *testing.T) {
	f := start(t)
	repo := f.seed()
	body := f.onTip(repo, commitBody("refs/heads/release/1", "test(qits-1): drop the readme, keep the pom"))
	body["files"] = map[string]string{"pom.xml": "<version>1</version>\n"}
	body["deletePaths"] = []string{"README.md", "never/was/there.txt"}
	equal(t, "outcome", f.expect(200, "POST", api+repo+"/commits", body)["outcome"], "committed")
	paths := f.paths(repo, "release/1")
	if has(paths, "README.md") || !has(paths, "pom.xml") {
		t.Fatalf("paths: %v", paths)
	}
}

func TestAnExecutableBitIsKept(t *testing.T) {
	f := start(t)
	repo := f.create()
	w := f.work()
	w.write("run.sh", "echo 1\n")
	w.git("add", "run.sh")
	w.git("update-index", "--chmod=+x", "run.sh")
	w.commitIndex("seed")
	w.push(repo, "main")
	body := f.onTip(repo, commitBody("refs/heads/main", "test(qits-1): bump the script"))
	body["files"] = map[string]string{"run.sh": "echo 2\n", "new.sh": "echo 3\n"}
	sha := f.expect(200, "POST", api+repo+"/commits", body)["sha"].(string)
	if e := f.treeEntry(repo, sha, "run.sh"); !strings.HasPrefix(e, "100755 ") {
		t.Fatalf("run.sh: %s", e)
	}
	if e := f.treeEntry(repo, sha, "new.sh"); !strings.HasPrefix(e, "100644 ") {
		t.Fatalf("new.sh: %s", e)
	}
}

func TestACommitOntoNothingIsRefusedBeforeAnythingIsWritten(t *testing.T) {
	f := start(t)
	repo := f.seed()
	missing := commitBody("refs/heads/no-such-branch", "test(qits-1): x")
	missing["files"] = map[string]string{"a.txt": "a\n"}
	missing["expectedOld"] = f.ref(repo, "refs/heads/release/1")
	equal(t, "error", f.expect(409, "POST", api+repo+"/commits", missing)["error"], "ref-moved")
	equal(t, "missing ref", f.ref(repo, "refs/heads/no-such-branch"), "")

	escaping := commitBody("refs/heads/release/1", "test(qits-1): x")
	escaping["files"] = map[string]string{"../etc/passwd": "no\n"}
	f.expect(400, "POST", api+repo+"/commits", escaping)

	silent := commitBody("refs/heads/release/1", "")
	silent["files"] = map[string]string{"a.txt": "a\n"}
	f.expect(400, "POST", api+repo+"/commits", silent)

	f.expect(400, "POST", api+repo+"/commits", commitBody("refs/heads/release/1", "test(qits-1): nothing to do"))

	nullContent := commitBody("refs/heads/release/1", "test(qits-1): x")
	nullContent["files"] = map[string]any{"a.txt": nil}
	f.expect(400, "POST", api+repo+"/commits", nullContent)
}

func TestAMalformedMessageIsA422AndWritesNothing(t *testing.T) {
	f := start(t)
	repo := f.seed()
	tip := f.ref(repo, "refs/heads/release/1")
	body := f.onTip(repo, commitBody("refs/heads/release/1", "bump the manifests\n\nbody"))
	body["files"] = map[string]string{"pom.xml": "<version>9</version>\n"}
	refused := f.expect(422, "POST", api+repo+"/commits", body)
	equal(t, "error", refused["error"], "malformed-commit-message")
	detail := refused["detail"].(string)
	if !strings.HasPrefix(detail, "commit message matches no accepted form: bump the manifests\n") || !strings.Contains(detail, "RELEASE: release(<version>): message") {
		t.Fatalf("detail: %s", detail)
	}
	equal(t, "ref", f.ref(repo, "refs/heads/release/1"), tip)
	// A release stamp is an accepted form.
	body["message"] = "release(2026.1104.22323): stamp the version"
	f.expect(200, "POST", api+repo+"/commits", body)
}

func TestAPinnedCommitSitsOnItsParentAndRefusesAMovedBranch(t *testing.T) {
	f := start(t)
	repo := f.seed()
	fold := f.ref(repo, "refs/heads/release/1")

	refold := f.onTip(repo, commitBody("refs/heads/release/1", "test(qits-1): a newer fold"))
	refold["files"] = map[string]string{"late.txt": "late\n"}
	newer := f.expect(200, "POST", api+repo+"/commits", refold)["sha"].(string)

	pinned := commitBody("refs/heads/release/1", "release(2026.1001.1): stamp")
	pinned["files"] = map[string]string{"pom.xml": "<version>1</version>\n"}
	pinned["parent"] = fold
	pinned["expectedOld"] = fold
	equal(t, "error", f.expect(409, "POST", api+repo+"/commits", pinned)["error"], "ref-moved")
	equal(t, "ref", f.ref(repo, "refs/heads/release/1"), newer)

	pinned["expectedOld"] = newer
	committed := f.expect(200, "POST", api+repo+"/commits", pinned)
	equal(t, "outcome", committed["outcome"], "committed")
	equal(t, "parent", committed["parent"], fold)
	equal(t, "ref", f.ref(repo, "refs/heads/release/1"), committed["sha"])
	if has(f.paths(repo, committed["sha"].(string)), "late.txt") {
		t.Fatal("the pinned commit carries the newer fold")
	}

	malformed := f.onTip(repo, commitBody("refs/heads/release/1", "test(qits-1): x"))
	malformed["files"] = map[string]string{"a.txt": "a\n"}
	malformed["parent"] = "main"
	f.expect(400, "POST", api+repo+"/commits", malformed)
	malformed["parent"] = "0000000000000000000000000000000000000001"
	equal(t, "error", f.expect(404, "POST", api+repo+"/commits", malformed)["error"], "no-such-commit")
}

// qits-3550: expectedOld is a compare-and-swap. Without parent the commit
// sits on expectedOld; 40 zeros creates the ref on parent, and only while
// it is absent.
func TestExpectedOldIsTheParentAndAMovedOrMissingRefIsA409(t *testing.T) {
	f := start(t)
	repo := f.seed()
	tip := f.ref(repo, "refs/heads/release/1")

	body := commitBody("refs/heads/release/1", "test(qits-1): on the checked tip")
	body["files"] = map[string]string{"a.txt": "a\n"}
	body["expectedOld"] = tip
	committed := f.expect(200, "POST", api+repo+"/commits", body)
	equal(t, "parent", committed["parent"], tip)
	equal(t, "parents", f.parents(repo, committed["sha"].(string)), []string{tip})

	// The same expectation again: the ref moved under it.
	body["files"] = map[string]string{"b.txt": "b\n"}
	equal(t, "moved", f.expect(409, "POST", api+repo+"/commits", body)["error"], "ref-moved")
	equal(t, "ref", f.ref(repo, "refs/heads/release/1"), committed["sha"])

	// A ref that is gone moved too.
	gone := commitBody("refs/heads/release/2", "test(qits-1): onto a missing ref")
	gone["files"] = map[string]string{"a.txt": "a\n"}
	gone["expectedOld"] = tip
	equal(t, "gone", f.expect(409, "POST", api+repo+"/commits", gone)["error"], "ref-moved")
	equal(t, "gone ref", f.ref(repo, "refs/heads/release/2"), "")
}

// qits-3588: expectedOld is required. A commit without it, or with an
// empty one, is a 400 and writes nothing.
func TestACommitWithoutExpectedOldIsA400(t *testing.T) {
	f := start(t)
	repo := f.seed()
	tip := f.ref(repo, "refs/heads/release/1")
	f.Bus.Take()
	body := commitBody("refs/heads/release/1", "test(qits-1): no expectation")
	body["files"] = map[string]string{"a.txt": "a\n"}
	body["parent"] = tip
	refused := f.expect(400, "POST", api+repo+"/commits", body)
	equal(t, "error", refused["error"], "bad-request")
	if detail, _ := refused["detail"].(string); !strings.Contains(detail, "expectedOld") {
		t.Fatalf("detail: %v", refused["detail"])
	}
	body["expectedOld"] = ""
	f.expect(400, "POST", api+repo+"/commits", body)
	equal(t, "ref", f.ref(repo, "refs/heads/release/1"), tip)
	if evs := f.Bus.Take(); len(evs) != 0 {
		t.Fatalf("a refused commit announced %+v", evs)
	}
}

func TestZerosCreateANewRefOnItsParentOnlyWhileItIsAbsent(t *testing.T) {
	f := start(t)
	repo := f.seed()
	main := f.ref(repo, "refs/heads/main")
	f.Bus.Take()

	fresh := commitBody("refs/heads/release/2", "test(qits-1): start release/2")
	fresh["files"] = map[string]string{"a.txt": "a\n"}
	fresh["expectedOld"] = zeros
	equal(t, "no parent", f.expect(400, "POST", api+repo+"/commits", fresh)["error"], "bad-request")

	fresh["parent"] = main
	committed := f.expect(200, "POST", api+repo+"/commits", fresh)
	equal(t, "outcome", committed["outcome"], "committed")
	equal(t, "parent", committed["parent"], main)
	equal(t, "ref", f.ref(repo, "refs/heads/release/2"), committed["sha"])
	evs := f.Bus.Take()
	if len(evs) != 1 || evs[0].Name != events.PublishCommit {
		t.Fatalf("events: %+v", evs)
	}

	// The ref exists now, so zeros no longer hold.
	equal(t, "exists", f.expect(409, "POST", api+repo+"/commits", fresh)["error"], "ref-moved")
	equal(t, "ref kept", f.ref(repo, "refs/heads/release/2"), committed["sha"])

	// Creating with the parent's own tree writes no commit but makes the ref.
	same := commitBody("refs/heads/release/3", "test(qits-1): start release/3")
	same["files"] = map[string]string{"README.md": "seed\n"}
	same["expectedOld"] = zeros
	same["parent"] = main
	answer := f.expect(200, "POST", api+repo+"/commits", same)
	equal(t, "outcome", answer["outcome"], "unchanged")
	equal(t, "ref", f.ref(repo, "refs/heads/release/3"), main)
}

func TestABranchIsDeletedAndSayingItTwiceIsNotTheSameAnswer(t *testing.T) {
	f := start(t)
	repo := f.seed()
	sha := f.ref(repo, "refs/heads/release/1")
	f.Bus.Take()
	res, _ := f.Request(t, "DELETE", api+repo+"/branches/release/1?projectId=proj&repoName=contract-service", f.system, "")
	if res.StatusCode != 204 {
		t.Fatalf("delete: %d", res.StatusCode)
	}
	equal(t, "ref", f.ref(repo, "refs/heads/release/1"), "")
	evs := f.Bus.Take()
	if len(evs) != 1 || evs[0].Name != events.DeleteBranch {
		t.Fatalf("events: %+v", evs)
	}
	payload, _ := json.Marshal(evs[0].Payload)
	for _, want := range []string{`"branch":"release/1"`, `"sha":"` + sha, `"projectId":"proj"`, `"repoName":"contract-service"`} {
		if !strings.Contains(string(payload), want) {
			t.Errorf("payload lacks %s: %s", want, payload)
		}
	}
	equal(t, "error", f.expect(404, "DELETE", api+repo+"/branches/release/1", nil)["error"], "no-such-branch")
}

func TestADeleteExpectingAnOldShaKeepsAMovedBranch(t *testing.T) {
	f := start(t)
	repo := f.seed()
	checked := f.ref(repo, "refs/heads/release/1")
	push := f.onTip(repo, commitBody("refs/heads/release/1", "test(qits-1): a late push"))
	push["files"] = map[string]string{"late.txt": "late\n"}
	moved := f.expect(200, "POST", api+repo+"/commits", push)["sha"].(string)

	equal(t, "error", f.expect(409, "DELETE", api+repo+"/branches/release/1?expectedSha="+checked, nil)["error"], "ref-moved")
	equal(t, "ref", f.ref(repo, "refs/heads/release/1"), moved)
	f.expect(400, "DELETE", api+repo+"/branches/release/1?expectedSha=main", nil)
	res, _ := f.Request(t, "DELETE", api+repo+"/branches/release/1?expectedSha="+moved, f.system, "")
	if res.StatusCode != 204 {
		t.Fatalf("delete: %d", res.StatusCode)
	}
	equal(t, "ref", f.ref(repo, "refs/heads/release/1"), "")
}

func TestTheDefaultBranchIsRefused(t *testing.T) {
	f := start(t)
	repo := f.seed()
	equal(t, "error", f.expect(409, "DELETE", api+repo+"/branches/main", nil)["error"], "protected-branch")
	equal(t, "error", f.expect(409, "DELETE", api+repo+"/branches/refs/heads/main", nil)["error"], "protected-branch")
	if f.ref(repo, "refs/heads/main") == "" {
		t.Fatal("main is gone")
	}
}

func TestAGitlinkPinIsWrittenAsASubmoduleEntry(t *testing.T) {
	f := start(t)
	repo := f.seed()
	pinned := "1234567890abcdef1234567890abcdef12345678"
	body := f.onTip(repo, commitBody("refs/heads/release/1", "test(qits-1): bank the estate"))
	body["files"] = map[string]string{".gitmodules": "[submodule \"y\"]\n\tpath = components/x/y\n"}
	body["gitlinks"] = map[string]string{"components/x/y": pinned}
	equal(t, "outcome", f.expect(200, "POST", api+repo+"/commits", body)["outcome"], "committed")
	equal(t, "entry", f.treeEntry(repo, "release/1", "components/x/y"), "160000 commit "+pinned+"\tcomponents/x/y")

	again := f.onTip(repo, commitBody("refs/heads/release/1", "test(qits-1): bank the same estate"))
	again["gitlinks"] = map[string]string{"components/x/y": pinned}
	equal(t, "outcome", f.expect(200, "POST", api+repo+"/commits", again)["outcome"], "unchanged")
}

func TestAGitlinkPinsAFullShaAndAPathIsOneKindOnly(t *testing.T) {
	f := start(t)
	repo := f.seed()
	short := commitBody("refs/heads/release/1", "test(qits-1): x")
	short["gitlinks"] = map[string]string{"components/x/y": "123abc"}
	f.expect(400, "POST", api+repo+"/commits", short)
	both := commitBody("refs/heads/release/1", "test(qits-1): x")
	both["files"] = map[string]string{"components/x/y": "content"}
	both["gitlinks"] = map[string]string{"components/x/y": "1234567890abcdef1234567890abcdef12345678"}
	f.expect(400, "POST", api+repo+"/commits", both)
}

func TestABranchIsReadBackWithItsHead(t *testing.T) {
	f := start(t)
	repo := f.seed()
	tip := f.ref(repo, "refs/heads/main")
	got := f.expect(200, "GET", api+repo+"/branches/main", nil)
	equal(t, "branch", got, map[string]any{"ref": "refs/heads/main", "sha": tip, "parents": []string{}, "message": "seed\n"})
	f.expect(404, "GET", api+repo+"/branches/never-was-there", nil)

	bump := f.onTip(repo, commitBody("refs/heads/release/1", "release(2026.1001.1): stamp"))
	bump["files"] = map[string]string{"pom.xml": "<version>1</version>\n"}
	bumped := f.expect(200, "POST", api+repo+"/commits", bump)["sha"]
	got = f.expect(200, "GET", api+repo+"/branches/refs/heads/release/1", nil)
	equal(t, "sha", got["sha"], bumped)
	equal(t, "parents", got["parents"], []string{tip})
	equal(t, "message", got["message"], "release(2026.1001.1): stamp\n")

	// An agent may read a branch, and nothing else here.
	agent := f.Idp.Mint(t, []string{"qits:agent"}, nil)
	if status, _ := f.callAs(agent, "GET", api+repo+"/branches/main", nil); status != 200 {
		t.Fatalf("agent read: %d", status)
	}
	if status, _ := f.callAs(agent, "DELETE", api+repo+"/branches/release/1", nil); status != 403 {
		t.Fatalf("agent delete: %d", status)
	}
}

func TestABrowserSessionIsNotAMachineOnAnyOfThem(t *testing.T) {
	f := start(t)
	repo := f.seed()
	person := f.Idp.Mint(t, []string{"qits:admin"}, nil)
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/tags", tagBody("2026.903.150000", "refs/heads/main", "x")},
		{"POST", "/commits", commitBody("refs/heads/release/1", "test(qits-1): x")},
		{"POST", "/merges", map[string]any{"target": "refs/heads/release/8", "sources": []string{"refs/heads/main"}}},
		{"DELETE", "/branches/release/1", nil},
		{"GET", "/branches/main", nil},
		{"GET", "/contains?commit=main&in=main", nil},
	} {
		if status, _ := f.callAs(person, c.method, api+repo+c.path, c.body); status != 403 {
			t.Errorf("%s %s: %d", c.method, c.path, status)
		}
	}
	if status, _ := f.callAs("", "GET", api+repo+"/contains?commit=main&in=main", nil); status != 401 {
		t.Errorf("anonymous: %d", status)
	}
	if f.ref(repo, "refs/heads/release/1") == "" {
		t.Fatal("release/1 is gone")
	}
}
