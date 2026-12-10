package refs_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/events"
)

// Pins of a submodule's repository: deliberately commits nothing here holds.
const (
	pinBase     = "1111111111111111111111111111111111111111"
	pinLeft     = "2222222222222222222222222222222222222222"
	pinRight    = "3333333333333333333333333333333333333333"
	pinDirected = "4444444444444444444444444444444444444444"
)

func request(target string, sources ...string) map[string]any {
	return map[string]any{"target": target, "sources": sources}
}

func directed(body map[string]any, path, gitlink string) map[string]any {
	body["resolutions"] = []map[string]string{{"path": path, "gitlink": gitlink}}
	return body
}

func pinned(body map[string]any) map[string]any {
	body["versionPins"] = true
	return body
}

func rebuild(body map[string]any) map[string]any {
	body["rebuild"] = true
	return body
}

// noTarget is the expectedTargetSha of a target that must not exist yet.
const noTarget = "0000000000000000000000000000000000000000"

// onTarget names where the body's target stands now as its
// expectedTargetSha, the compare-and-swap every merge carries (qits-3589):
// its tip, or 40 zeros while it is absent.
func (f *fixture) onTarget(repo string, body map[string]any) map[string]any {
	f.t.Helper()
	tip := f.ref(repo, body["target"].(string))
	if tip == "" {
		tip = noTarget
	}
	body["expectedTargetSha"] = tip
	return body
}

// merge posts a fold. A body that names no expectedTargetSha is sent, as a
// copy, expecting the target where it stands at the call; a test about the
// field itself sets it, or posts through expect.
func (f *fixture) merge(repo string, status int, body map[string]any) map[string]any {
	f.t.Helper()
	if _, set := body["expectedTargetSha"]; !set {
		sent := make(map[string]any, len(body)+1)
		for k, v := range body {
			sent[k] = v
		}
		body = f.onTarget(repo, sent)
	}
	return f.expect(status, "POST", api+repo+"/merges", body)
}

// seedThreeBranches is main and three branches, each adding a file of its own.
func (f *fixture) seedThreeBranches() string {
	f.t.Helper()
	id := f.create()
	w := f.work()
	w.write("base.txt", "base\n")
	w.commit("base")
	for _, b := range []string{"a", "b", "c"} {
		w.git("checkout", "-q", "-b", "feature/"+b, "main")
		w.write(b+".txt", b+"\n")
		w.commit(b)
	}
	w.git("checkout", "-q", "main")
	w.push(id, "main", "feature/a", "feature/b", "feature/c")
	return id
}

// seedFileConflict is main, feature/left and feature/right, each writing path differently.
func (f *fixture) seedFileConflict(path, base, left, right string) string {
	f.t.Helper()
	id := f.create()
	w := f.work()
	w.write(path, base)
	w.commit("base")
	w.git("checkout", "-q", "-b", "feature/left", "main")
	w.write(path, left)
	w.commit("left")
	w.git("checkout", "-q", "-b", "feature/right", "main")
	w.write(path, right)
	w.commit("right")
	w.git("checkout", "-q", "main")
	w.push(id, "main", "feature/left", "feature/right")
	return id
}

// gitlinkBase is a working copy whose main carries a file and sub pinned at pinBase.
func (f *fixture) gitlinkBase() *work {
	f.t.Helper()
	w := f.work()
	w.write("base.txt", "base\n")
	w.git("add", "base.txt")
	w.pin("sub", pinBase)
	w.commitIndex("base")
	return w
}

func (f *fixture) seedGitlinkConflict(text bool) string {
	f.t.Helper()
	id := f.create()
	w := f.gitlinkBase()
	for _, side := range []struct{ name, pin string }{{"left", pinLeft}, {"right", pinRight}} {
		w.git("checkout", "-q", "-b", "feature/"+side.name, "main")
		if text {
			w.write("shared.txt", side.name+"\n")
			w.git("add", "shared.txt")
		}
		w.pin("sub", side.pin)
		w.commitIndex(side.name)
	}
	w.git("checkout", "-q", "main")
	w.push(id, "main", "feature/left", "feature/right")
	return id
}

func TestThreeSourcesFoldIntoOneCommitWithThreeParents(t *testing.T) {
	f := start(t)
	repo := f.seedThreeBranches()
	f.Bus.Take()
	body := request("refs/heads/release/1", "feature/a", "feature/b", "feature/c")
	body["projectId"], body["repoName"] = "proj", "contract-service"
	merged := f.merge(repo, 200, body)
	equal(t, "outcome", merged["outcome"], "merged")
	equal(t, "parents", strs(merged["parents"]), []string{f.ref(repo, "refs/heads/feature/a"), f.ref(repo, "refs/heads/feature/b"), f.ref(repo, "refs/heads/feature/c")})
	equal(t, "skipped", merged["skipped"], []string{})
	equal(t, "resolved", merged["resolved"], []string{})
	equal(t, "resolvedVersions", merged["resolvedVersions"], []string{})
	equal(t, "resolvedGitlinks", merged["resolvedGitlinks"], []string{})
	sha := merged["sha"].(string)
	equal(t, "ref", f.ref(repo, "refs/heads/release/1"), sha)
	paths := f.paths(repo, sha)
	for _, p := range []string{"a.txt", "b.txt", "c.txt", "base.txt"} {
		if !has(paths, p) {
			t.Fatalf("%s is missing: %v", p, paths)
		}
	}
	equal(t, "message", f.message(repo, sha), "Merge feature/b, feature/c into refs/heads/release/1\n")
	// The objects landed in the repository itself, and the scratch is gone.
	f.git(repo, "fsck", "--connectivity-only", "--no-dangling")

	evs := f.Bus.Take()
	if len(evs) != 1 || evs[0].Name != events.PublishCommit {
		t.Fatalf("events: %+v", evs)
	}
	payload, _ := json.Marshal(evs[0].Payload)
	for _, want := range []string{`"branch":"release/1"`, `"oldSha":"0000000000000000000000000000000000000000"`, `"sha":"` + sha, `"projectId":"proj"`} {
		if !strings.Contains(string(payload), want) {
			t.Errorf("payload lacks %s: %s", want, payload)
		}
	}
}

func TestTheTargetsOwnTipIsTheFirstParentOfTheNextFold(t *testing.T) {
	f := start(t)
	repo := f.seedThreeBranches()
	first := f.merge(repo, 200, request("refs/heads/release/2", "feature/a", "feature/b", "feature/c"))["sha"]

	w := f.work()
	w.git("fetch", "-q", f.Deps.Repos.Path(repo), "+refs/heads/*:refs/remotes/origin/*")
	for _, b := range []string{"a", "b", "c"} {
		w.git("checkout", "-q", "-B", "feature/"+b, "origin/feature/"+b)
		w.write(b+"-more.txt", b+"\n")
		w.commit("test(qits-1): " + b + " again")
	}
	w.push(repo, "feature/a", "feature/b", "feature/c")

	second := f.merge(repo, 200, request("refs/heads/release/2", "feature/a", "feature/b", "feature/c"))
	equal(t, "outcome", second["outcome"], "merged")
	parents := strs(second["parents"])
	if len(parents) != 4 || parents[0] != first {
		t.Fatalf("parents %v, want 4 with %s first", parents, first)
	}
}

func TestASecondIdenticalCallCreatesNoCommit(t *testing.T) {
	f := start(t)
	repo := f.seedThreeBranches()
	first := f.merge(repo, 200, request("refs/heads/release/3", "feature/a", "feature/b"))
	f.Bus.Take()
	again := f.merge(repo, 200, request("refs/heads/release/3", "feature/a", "feature/b"))
	equal(t, "outcome", again["outcome"], "unchanged")
	equal(t, "sha", again["sha"], first["sha"])
	reordered := f.merge(repo, 200, request("refs/heads/release/3", "feature/b", "feature/a"))
	equal(t, "outcome", reordered["outcome"], "unchanged")
	equal(t, "sha", reordered["sha"], first["sha"])
	if evs := f.Bus.Take(); len(evs) != 0 {
		t.Fatalf("an unchanged fold announced %+v", evs)
	}
}

func TestAHeadAnotherHeadAlreadyContainsIsSkipped(t *testing.T) {
	f := start(t)
	repo := f.seedThreeBranches()
	answer := f.merge(repo, 200, request("refs/heads/release/4", "refs/heads/main", "feature/a"))
	equal(t, "outcome", answer["outcome"], "fast-forward")
	equal(t, "skipped", answer["skipped"], []string{"refs/heads/main"})
	equal(t, "sha", answer["sha"], f.ref(repo, "refs/heads/feature/a"))
	equal(t, "ref", f.ref(repo, "refs/heads/release/4"), f.ref(repo, "refs/heads/feature/a"))
	again := f.merge(repo, 200, request("refs/heads/release/4", "refs/heads/main", "feature/a"))
	equal(t, "outcome", again["outcome"], "unchanged")
}

func TestAConflictIsReportedWithItsPathsAndItsHeadAndMovesNoRef(t *testing.T) {
	f := start(t)
	id := f.create()
	w := f.work()
	w.write("shared.txt", "base\n")
	w.write("quiet.txt", "untouched\n")
	w.commit("base")
	w.git("checkout", "-q", "-b", "feature/left", "main")
	w.write("shared.txt", "left\n")
	w.commit("left")
	w.git("checkout", "-q", "-b", "feature/right", "main")
	w.write("shared.txt", "right\n")
	w.commit("right")
	w.push(id, "main", "feature/left", "feature/right")
	objects := f.git(id, "count-objects", "-v")
	f.Bus.Take()

	conflict := f.merge(id, 409, request("refs/heads/release/5", "feature/left", "feature/right"))
	equal(t, "error", conflict["error"], "merge-conflict")
	equal(t, "target", conflict["target"], "refs/heads/release/5")
	c := conflict["conflicts"]
	equal(t, "path", fieldStrs(c, "path"), []string{"shared.txt"})
	equal(t, "head", fieldStrs(c, "head"), []string{"feature/right"})
	equal(t, "headSha", fieldStrs(c, "headSha"), []string{f.ref(id, "refs/heads/feature/right")})
	equal(t, "reason", fieldStrs(c, "reason"), []string{"content"})
	equal(t, "kind", fieldStrs(c, "kind"), []string{"file"})
	equal(t, "base", fieldStrs(c, "base"), []string{strings.TrimSpace(f.git(id, "rev-parse", "main:shared.txt"))})
	equal(t, "ours", fieldStrs(c, "ours"), []string{strings.TrimSpace(f.git(id, "rev-parse", "feature/left:shared.txt"))})
	equal(t, "theirs", fieldStrs(c, "theirs"), []string{strings.TrimSpace(f.git(id, "rev-parse", "feature/right:shared.txt"))})
	if _, ok := c.([]any)[0].(map[string]any)["declined"]; !ok {
		t.Fatal("declined is left out rather than null")
	}
	equal(t, "ref", f.ref(id, "refs/heads/release/5"), "")
	// Nothing was left behind.
	equal(t, "objects", f.git(id, "count-objects", "-v"), objects)
	if evs := f.Bus.Take(); len(evs) != 0 {
		t.Fatalf("a conflict announced %+v", evs)
	}
}

const (
	memoryBase  = "- [one](one.md) — the first memory\n"
	memoryLeft  = "- [left](left.md) — appended on one branch\n"
	memoryRight = "- [right](right.md) — appended on the other\n"
)

func TestTwoAppendsToTheMemoryIndexFoldCleanlyAndKeepBothLines(t *testing.T) {
	f := start(t)
	repo := f.seedFileConflict("memory/MEMORY.md", memoryBase, memoryBase+memoryLeft, memoryBase+memoryRight)
	merged := f.merge(repo, 200, request("refs/heads/release/m1", "feature/left", "feature/right"))
	equal(t, "memory", f.blob(repo, merged["sha"].(string), "memory/MEMORY.md"), memoryBase+memoryLeft+memoryRight)

	other := f.seedFileConflict("README.md", memoryBase, memoryBase+memoryLeft, memoryBase+memoryRight)
	conflict := f.merge(other, 409, request("refs/heads/release/m2", "feature/left", "feature/right"))
	equal(t, "path", fieldStrs(conflict["conflicts"], "path"), []string{"README.md"})
}

func TestAGitlinkConflictSaysSoAndNamesWhatAllThreeSidesPin(t *testing.T) {
	f := start(t)
	repo := f.seedGitlinkConflict(false)
	c := f.merge(repo, 409, request("refs/heads/release/g1", "feature/left", "feature/right"))["conflicts"]
	equal(t, "path", fieldStrs(c, "path"), []string{"sub"})
	equal(t, "kind", fieldStrs(c, "kind"), []string{"gitlink"})
	equal(t, "reason", fieldStrs(c, "reason"), []string{"content"})
	equal(t, "base", fieldStrs(c, "base"), []string{pinBase})
	equal(t, "ours", fieldStrs(c, "ours"), []string{pinLeft})
	equal(t, "theirs", fieldStrs(c, "theirs"), []string{pinRight})
	equal(t, "ref", f.ref(repo, "refs/heads/release/g1"), "")
}

func TestADirectedGitlinkConflictFoldsAndKeepsTheRealHeadsAsParents(t *testing.T) {
	f := start(t)
	repo := f.seedGitlinkConflict(false)
	merged := f.merge(repo, 200, directed(request("refs/heads/release/g3", "feature/left", "feature/right"), "sub", pinDirected))
	equal(t, "outcome", merged["outcome"], "merged")
	equal(t, "resolved", merged["resolved"], []string{"sub"})
	heads := []string{f.ref(repo, "refs/heads/feature/left"), f.ref(repo, "refs/heads/feature/right")}
	sha := merged["sha"].(string)
	equal(t, "parents", strs(merged["parents"]), heads)
	equal(t, "real parents", f.parents(repo, sha), heads)
	if e := f.treeEntry(repo, sha, "sub"); !strings.HasPrefix(e, "160000 commit "+pinDirected) {
		t.Fatalf("sub: %s", e)
	}
	f.git(repo, "fsck", "--connectivity-only", "--no-dangling")
}

func TestADirectiveOnAPathThatDidNotConflictIsRefused(t *testing.T) {
	f := start(t)
	repo := f.seedThreeBranches()
	equal(t, "error", f.merge(repo, 400, directed(request("refs/heads/release/g4", "feature/a", "feature/b"), "sub", pinDirected))["error"], "bad-request")
	equal(t, "ref", f.ref(repo, "refs/heads/release/g4"), "")
	f.merge(repo, 400, directed(request("refs/heads/release/g4b", "refs/heads/main"), "sub", pinDirected))
	equal(t, "ref", f.ref(repo, "refs/heads/release/g4b"), "")
}

func TestADirectiveOnAConflictThatIsNotAGitlinkIsRefused(t *testing.T) {
	f := start(t)
	repo := f.seedFileConflict("shared.txt", "base\n", "left\n", "right\n")
	equal(t, "error", f.merge(repo, 400, directed(request("refs/heads/release/g5", "feature/left", "feature/right"), "shared.txt", pinDirected))["error"], "bad-request")
	equal(t, "ref", f.ref(repo, "refs/heads/release/g5"), "")
	f.merge(repo, 400, directed(request("refs/heads/release/g5", "feature/left", "feature/right"), "sub", "nope"))
	f.merge(repo, 400, directed(request("refs/heads/release/g5", "feature/left", "feature/right"), "../escape", pinDirected))
	twice := request("refs/heads/release/g5", "feature/left", "feature/right")
	twice["resolutions"] = []map[string]string{{"path": "sub", "gitlink": pinDirected}, {"path": "sub", "gitlink": pinLeft}}
	f.merge(repo, 400, twice)
}

func TestAPartlyDirectedFoldIsAConflictRatherThanHalfAMerge(t *testing.T) {
	f := start(t)
	repo := f.seedGitlinkConflict(true)
	c := f.merge(repo, 409, directed(request("refs/heads/release/g6", "feature/left", "feature/right"), "sub", pinDirected))["conflicts"]
	equal(t, "path", fieldStrs(c, "path"), []string{"shared.txt"})
	equal(t, "kind", fieldStrs(c, "kind"), []string{"file"})
	equal(t, "ref", f.ref(repo, "refs/heads/release/g6"), "")
}

func TestAConflictOnALaterOctopusStepNeverNamesAnAccumulator(t *testing.T) {
	f := start(t)
	repo := f.create()
	w := f.gitlinkBase()
	w.git("checkout", "-q", "-b", "feature/a", "main")
	w.write("a.txt", "a\n")
	w.git("add", "a.txt")
	w.commitIndex("a")
	for _, side := range []struct{ name, pin string }{{"left", pinLeft}, {"right", pinRight}} {
		w.git("checkout", "-q", "-b", "feature/"+side.name, "main")
		w.pin("sub", side.pin)
		w.commitIndex(side.name)
	}
	w.push(repo, "main", "feature/a", "feature/left", "feature/right")

	c := f.merge(repo, 409, request("refs/heads/release/g8", "feature/a", "feature/left", "feature/right"))["conflicts"]
	equal(t, "path", fieldStrs(c, "path"), []string{"sub"})
	equal(t, "kind", fieldStrs(c, "kind"), []string{"gitlink"})
	equal(t, "headSha", fieldStrs(c, "headSha"), []string{f.ref(repo, "refs/heads/feature/right")})
	equal(t, "head", fieldStrs(c, "head"), []string{"feature/right"})
	equal(t, "base", fieldStrs(c, "base"), []string{pinBase})
	equal(t, "ours", fieldStrs(c, "ours"), []string{pinLeft})
	equal(t, "theirs", fieldStrs(c, "theirs"), []string{pinRight})

	merged := f.merge(repo, 200, directed(request("refs/heads/release/g8", "feature/a", "feature/left", "feature/right"), "sub", pinDirected))
	equal(t, "outcome", merged["outcome"], "merged")
	equal(t, "resolved", merged["resolved"], []string{"sub"})
	heads := []string{f.ref(repo, "refs/heads/feature/a"), f.ref(repo, "refs/heads/feature/left"), f.ref(repo, "refs/heads/feature/right")}
	equal(t, "parents", strs(merged["parents"]), heads)
	sha := merged["sha"].(string)
	equal(t, "real parents", f.parents(repo, sha), heads)
	if e := f.treeEntry(repo, sha, "sub"); !strings.HasPrefix(e, "160000 commit "+pinDirected) {
		t.Fatalf("sub: %s", e)
	}
	if !has(f.paths(repo, sha), "a.txt") {
		t.Fatal("a.txt is missing")
	}
}

// --- the version-pin rule ----------------------------------------------------

func pom(artifact, protocol, eventstream string) string {
	return "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n" +
		"<project>\n" +
		"  <artifactId>" + artifact + "</artifactId>\n" +
		"  <properties>\n" +
		"    <qits.workspace-daemon-protocol.version>" + protocol + "</qits.workspace-daemon-protocol.version>\n" +
		"    <java.version>21</java.version>\n" +
		"    <maven.compiler.release>21</maven.compiler.release>\n" +
		"    <qits.eventstream.version>" + eventstream + "</qits.eventstream.version>\n" +
		"  </properties>\n" +
		"</project>\n"
}

func TestTwoBumpsOfTheSameVersionsInAPomFoldToTheNewerOnes(t *testing.T) {
	f := start(t)
	repo := f.seedFileConflict("pom.xml",
		pom("demo", "2026.1005.191755", "1.4.0"),
		pom("demo", "2026.1006.55511", "1.4.10"),
		pom("demo-app", "2026.1006.64435", "1.4.2"))
	merged := f.merge(repo, 200, pinned(request("refs/heads/release/v1", "feature/left", "feature/right")))
	equal(t, "outcome", merged["outcome"], "merged")
	equal(t, "resolved", merged["resolved"], []string{"pom.xml"})
	equal(t, "resolvedVersions", merged["resolvedVersions"], []map[string]any{
		{"path": "pom.xml", "line": 5, "ours": "2026.1006.55511", "theirs": "2026.1006.64435", "chosen": "2026.1006.64435"},
		{"path": "pom.xml", "line": 8, "ours": "1.4.10", "theirs": "1.4.2", "chosen": "1.4.10"},
	})
	sha := merged["sha"].(string)
	equal(t, "ref", f.ref(repo, "refs/heads/release/v1"), sha)
	heads := []string{f.ref(repo, "refs/heads/feature/left"), f.ref(repo, "refs/heads/feature/right")}
	equal(t, "parents", strs(merged["parents"]), heads)
	equal(t, "real parents", f.parents(repo, sha), heads)
	equal(t, "pom", f.blob(repo, sha, "pom.xml"), pom("demo-app", "2026.1006.64435", "1.4.10"))
	equal(t, "message", f.message(repo, sha), "Merge feature/right into refs/heads/release/v1\n"+
		"\n"+
		"Resolved-Version: pom.xml:5 ours=2026.1006.55511 theirs=2026.1006.64435 -> 2026.1006.64435\n"+
		"Resolved-Version: pom.xml:8 ours=1.4.10 theirs=1.4.2 -> 1.4.10\n")
	f.git(repo, "fsck", "--connectivity-only", "--no-dangling")
}

func TestVersionTrailersJoinACallersOwnTrailerBlock(t *testing.T) {
	f := start(t)
	repo := f.seedFileConflict("pom.xml", pom("demo", "1.0.0", "1.4.0"), pom("demo", "1.1.0", "1.4.0"), pom("demo", "1.0.1", "1.4.0"))
	body := pinned(request("refs/heads/release/v10", "feature/left", "feature/right"))
	body["message"] = "Release request 17\n\nfolds two sources\n\nRelease-Request: 17\n"
	sha := f.merge(repo, 200, body)["sha"].(string)
	equal(t, "message", f.message(repo, sha), "Release request 17\n\nfolds two sources\n\nRelease-Request: 17\n"+
		"Resolved-Version: pom.xml:5 ours=1.1.0 theirs=1.0.1 -> 1.1.0\n")

	subject := pinned(request("refs/heads/release/v11", "feature/left", "feature/right"))
	subject["message"] = "fix: fold"
	other := f.merge(repo, 200, subject)["sha"].(string)
	equal(t, "message", f.message(repo, other), "fix: fold\n\nResolved-Version: pom.xml:5 ours=1.1.0 theirs=1.0.1 -> 1.1.0\n")
}

func TestAFoldThatDecidedNoVersionWritesTheMessageUntouched(t *testing.T) {
	f := start(t)
	repo := f.seedThreeBranches()
	body := pinned(request("refs/heads/release/v12", "feature/a", "feature/b"))
	body["message"] = "Plain fold\n\nRelease-Request: 18"
	sha := f.merge(repo, 200, body)["sha"].(string)
	equal(t, "message", f.message(repo, sha), "Plain fold\n\nRelease-Request: 18\n")
}

func TestComponentsAreComparedAsNumbersWhateverTheirLength(t *testing.T) {
	f := start(t)
	base := "<project>\r\n  <version>2026.901.1</version>\r\n</project>"
	left := "<project>\r\n  <version>2026.1006.5</version>\r\n</project>"
	right := "<project>\r\n  <version>2026.919.120127</version>\r\n</project>"
	repo := f.seedFileConflict("sub/dir/pom.xml", base, left, right)
	merged := f.merge(repo, 200, pinned(request("refs/heads/release/v2", "feature/left", "feature/right")))
	equal(t, "resolved", merged["resolved"], []string{"sub/dir/pom.xml"})
	equal(t, "chosen", fieldStrs(merged["resolvedVersions"], "chosen"), []string{"2026.1006.5"})
	equal(t, "line", field(merged["resolvedVersions"], "line"), []int{2})
	equal(t, "pom", f.blob(repo, merged["sha"].(string), "sub/dir/pom.xml"), left)
}

func TestAVersionBumpBesideAnyOtherChangeIsStillAConflict(t *testing.T) {
	f := start(t)
	repo := f.seedFileConflict("pom.xml",
		"<project>\n  <!-- pinned -->\n  <version>1.2.0</version>\n</project>\n",
		"<project>\n  <!-- pinned for the bug -->\n  <version>1.3.0</version>\n</project>\n",
		"<project>\n  <!-- pinned -->\n  <version>1.4.0</version>\n</project>\n")
	c := f.merge(repo, 409, pinned(request("refs/heads/release/v3", "feature/left", "feature/right")))["conflicts"]
	equal(t, "path", fieldStrs(c, "path"), []string{"pom.xml"})
	equal(t, "kind", fieldStrs(c, "kind"), []string{"file"})
	equal(t, "ref", f.ref(repo, "refs/heads/release/v3"), "")
}

func TestAPackageJsonRangeIsDecidedOnlyWhenItsOperatorAgrees(t *testing.T) {
	f := start(t)
	base := "{\n  \"dependencies\": {\n    \"@qits/x\": \"^1.2.3\"\n  }\n}\n"
	left := "{\n  \"dependencies\": {\n    \"@qits/x\": \"^1.3.0\"\n  }\n}\n"
	same := "{\n  \"dependencies\": {\n    \"@qits/x\": \"^1.2.9\"\n  }\n}\n"
	tilde := "{\n  \"dependencies\": {\n    \"@qits/x\": \"~1.2.9\"\n  }\n}\n"
	agreeing := f.seedFileConflict("package.json", base, left, same)
	merged := f.merge(agreeing, 200, pinned(request("refs/heads/release/v4", "feature/left", "feature/right")))
	equal(t, "chosen", fieldStrs(merged["resolvedVersions"], "chosen"), []string{"1.3.0"})
	equal(t, "package", f.blob(agreeing, merged["sha"].(string), "package.json"), left)

	disagreeing := f.seedFileConflict("package.json", base, left, tilde)
	c := f.merge(disagreeing, 409, pinned(request("refs/heads/release/v4", "feature/left", "feature/right")))["conflicts"]
	equal(t, "path", fieldStrs(c, "path"), []string{"package.json"})
}

func TestAQualifierMismatchOrAnUnorderablePairIsAConflict(t *testing.T) {
	f := start(t)
	base := "<project>\n  <version>1.2.0</version>\n</project>\n"
	snapshot := f.seedFileConflict("pom.xml", base, "<project>\n  <version>1.3.0-SNAPSHOT</version>\n</project>\n", "<project>\n  <version>1.3.0</version>\n</project>\n")
	f.merge(snapshot, 409, pinned(request("refs/heads/release/v5", "feature/left", "feature/right")))
	spelled := f.seedFileConflict("pom.xml", base, "<project>\n  <version>1.3</version>\n</project>\n", "<project>\n  <version>1.3.0</version>\n</project>\n")
	f.merge(spelled, 409, pinned(request("refs/heads/release/v5", "feature/left", "feature/right")))
	equal(t, "ref", f.ref(spelled, "refs/heads/release/v5"), "")
}

func TestOnlyAManifestIsDecided(t *testing.T) {
	f := start(t)
	repo := f.seedFileConflict("versions.txt", "x 1.0.0\n", "x 1.1.0\n", "x 1.2.0\n")
	equal(t, "path", fieldStrs(f.merge(repo, 409, pinned(request("refs/heads/release/v6", "feature/left", "feature/right")))["conflicts"], "path"), []string{"versions.txt"})
	lock := f.seedFileConflict("package-lock.json", "{\"version\": \"1.0.0\"}\n", "{\"version\": \"1.1.0\"}\n", "{\"version\": \"1.2.0\"}\n")
	equal(t, "path", fieldStrs(f.merge(lock, 409, pinned(request("refs/heads/release/v6", "feature/left", "feature/right")))["conflicts"], "path"), []string{"package-lock.json"})
}

func TestWithoutTheFlagAVersionBumpIsTheConflictItAlwaysWas(t *testing.T) {
	f := start(t)
	repo := f.seedFileConflict("pom.xml", pom("demo", "2026.1005.191755", "1.4.0"), pom("demo", "2026.1006.55511", "1.4.0"), pom("demo", "2026.1006.64435", "1.4.0"))
	f.merge(repo, 409, request("refs/heads/release/v7", "feature/left", "feature/right"))
	off := request("refs/heads/release/v7", "feature/left", "feature/right")
	off["versionPins"] = false
	f.merge(repo, 409, off)
	equal(t, "ref", f.ref(repo, "refs/heads/release/v7"), "")
}

func TestAVersionPinAndAGitlinkDirectiveDecideOneFoldTogether(t *testing.T) {
	f := start(t)
	repo := f.create()
	w := f.gitlinkBase()
	w.write("pom.xml", pom("demo", "1.0.0", "1.4.0"))
	w.git("add", "pom.xml")
	w.commitIndex("pom")
	for _, side := range []struct{ name, version, pin string }{{"left", "1.1.0", pinLeft}, {"right", "1.0.1", pinRight}} {
		w.git("checkout", "-q", "-b", "feature/"+side.name, "main")
		w.write("pom.xml", pom("demo", side.version, "1.4.0"))
		w.git("add", "pom.xml")
		w.pin("sub", side.pin)
		w.commitIndex(side.name)
	}
	w.push(repo, "main", "feature/left", "feature/right")

	c := f.merge(repo, 409, pinned(request("refs/heads/release/v8", "feature/left", "feature/right")))["conflicts"]
	equal(t, "rule alone", fieldStrs(c, "path"), []string{"sub"})
	equal(t, "kind", fieldStrs(c, "kind"), []string{"gitlink"})
	c = f.merge(repo, 409, directed(request("refs/heads/release/v8", "feature/left", "feature/right"), "sub", pinDirected))["conflicts"]
	equal(t, "directive alone", fieldStrs(c, "path"), []string{"pom.xml"})
	equal(t, "ref", f.ref(repo, "refs/heads/release/v8"), "")

	merged := f.merge(repo, 200, pinned(directed(request("refs/heads/release/v8", "feature/left", "feature/right"), "sub", pinDirected)))
	equal(t, "resolved", merged["resolved"], []string{"pom.xml", "sub"})
	equal(t, "chosen", fieldStrs(merged["resolvedVersions"], "chosen"), []string{"1.1.0"})
	sha := merged["sha"].(string)
	equal(t, "pom", f.blob(repo, sha, "pom.xml"), pom("demo", "1.1.0", "1.4.0"))
	if e := f.treeEntry(repo, sha, "sub"); !strings.HasPrefix(e, "160000 commit "+pinDirected) {
		t.Fatalf("sub: %s", e)
	}
}

func TestABumpThatOnlyConflictsOnTheSecondOctopusStepIsDecidedThere(t *testing.T) {
	f := start(t)
	repo := f.create()
	w := f.work()
	w.write("pom.xml", pom("demo", "2026.1005.191755", "1.4.0"))
	w.commit("base")
	w.git("checkout", "-q", "-b", "feature/a", "main")
	w.write("a.txt", "a\n")
	w.commit("a")
	w.git("checkout", "-q", "-b", "feature/left", "main")
	w.write("pom.xml", pom("demo", "2026.1006.64435", "1.4.0"))
	w.commit("left")
	w.git("checkout", "-q", "-b", "feature/right", "main")
	w.write("pom.xml", pom("demo", "2026.1006.55511", "1.5.0"))
	w.commit("right")
	w.push(repo, "main", "feature/a", "feature/left", "feature/right")

	merged := f.merge(repo, 200, pinned(request("refs/heads/release/v9", "feature/a", "feature/left", "feature/right")))
	equal(t, "outcome", merged["outcome"], "merged")
	if len(strs(merged["parents"])) != 3 {
		t.Fatalf("parents: %v", merged["parents"])
	}
	equal(t, "resolved", merged["resolved"], []string{"pom.xml"})
	equal(t, "ours", fieldStrs(merged["resolvedVersions"], "ours"), []string{"2026.1006.64435"})
	equal(t, "theirs", fieldStrs(merged["resolvedVersions"], "theirs"), []string{"2026.1006.55511"})
	equal(t, "chosen", fieldStrs(merged["resolvedVersions"], "chosen"), []string{"2026.1006.64435"})
	sha := merged["sha"].(string)
	equal(t, "pom", f.blob(repo, sha, "pom.xml"), pom("demo", "2026.1006.64435", "1.5.0"))
	equal(t, "a", f.blob(repo, sha, "a.txt"), "a\n")
	f.git(repo, "fsck", "--connectivity-only", "--no-dangling")
}

// seedCrissCross gives feature/left and feature/right two merge bases.
func (f *fixture) seedCrissCross(path, base, left, right string) string {
	f.t.Helper()
	id := f.create()
	w := f.work()
	w.write(path, base)
	w.commit("base")
	w.git("checkout", "-q", "-b", "feature/x", "main")
	w.write("x.txt", "x\n")
	w.commit("x")
	w.git("checkout", "-q", "main")
	w.write("main.txt", "main\n")
	w.commit("main moves on")
	w.git("checkout", "-q", "-b", "feature/left", "main")
	w.git("merge", "-q", "--no-ff", "-m", "left merges x", "feature/x")
	w.write(path, left)
	w.commit("left")
	w.git("checkout", "-q", "-b", "feature/right", "feature/x")
	w.git("merge", "-q", "--no-ff", "-m", "right merges main", "main")
	w.write(path, right)
	w.commit("right")
	if n := len(strings.Fields(w.git("merge-base", "--all", "feature/left", "feature/right"))); n != 2 {
		f.t.Fatalf("%d merge bases, want 2", n)
	}
	w.push(id, "main", "feature/x", "feature/left", "feature/right")
	return id
}

func TestAVersionBumpAcrossTwoMergeBasesIsDecidedByTheRule(t *testing.T) {
	f := start(t)
	repo := f.seedCrissCross("pom.xml", pom("demo", "2026.1005.191755", "1.4.0"), pom("demo", "2026.1006.55511", "1.4.0"), pom("demo", "2026.1006.64435", "1.4.0"))
	merged := f.merge(repo, 200, pinned(request("refs/heads/release/v13", "feature/left", "feature/right")))
	equal(t, "resolved", merged["resolved"], []string{"pom.xml"})
	equal(t, "chosen", fieldStrs(merged["resolvedVersions"], "chosen"), []string{"2026.1006.64435"})
	equal(t, "parents", strs(merged["parents"]), []string{f.ref(repo, "refs/heads/feature/left"), f.ref(repo, "refs/heads/feature/right")})
	sha := merged["sha"].(string)
	equal(t, "pom", f.blob(repo, sha, "pom.xml"), pom("demo", "2026.1006.64435", "1.4.0"))
	equal(t, "x", f.blob(repo, sha, "x.txt"), "x\n")
	equal(t, "main", f.blob(repo, sha, "main.txt"), "main\n")
}

func TestAConflictAcrossTwoMergeBasesIsTheOrdinaryConflict(t *testing.T) {
	f := start(t)
	repo := f.seedCrissCross("shared.txt", "base\n", "left\n", "right\n")
	for _, body := range []map[string]any{
		request("refs/heads/release/v14", "feature/left", "feature/right"),
		pinned(request("refs/heads/release/v14", "feature/left", "feature/right")),
	} {
		conflict := f.merge(repo, 409, body)
		c := conflict["conflicts"]
		equal(t, "path", fieldStrs(c, "path"), []string{"shared.txt"})
		equal(t, "head", fieldStrs(c, "head"), []string{"feature/right"})
		equal(t, "kind", fieldStrs(c, "kind"), []string{"file"})
		equal(t, "base", fieldStrs(c, "base"), []string{strings.TrimSpace(f.git(repo, "rev-parse", "main:shared.txt"))})
	}
	equal(t, "ref", f.ref(repo, "refs/heads/release/v14"), "")
}

func TestTwoBumpsOfADockerfileFromTagFoldToTheNewerOnes(t *testing.T) {
	f := start(t)
	base := "FROM eclipse-temurin:21.0.4-jre AS build\nWORKDIR /app\nCOPY . .\nFROM registry.local:5000/qits/runtime:2026.1005.191755\n"
	left := "FROM eclipse-temurin:21.0.10-jre AS build\nWORKDIR /app\nCOPY . .\nFROM registry.local:5000/qits/runtime:2026.1006.55511\n"
	right := "FROM eclipse-temurin:21.0.6-jre AS build\nWORKDIR /app\nCOPY . .\nFROM registry.local:5000/qits/runtime:2026.1006.64435\n"
	repo := f.seedFileConflict("images/runtime.Dockerfile", base, left, right)
	merged := f.merge(repo, 200, pinned(request("refs/heads/release/d1", "feature/left", "feature/right")))
	equal(t, "resolved", merged["resolved"], []string{"images/runtime.Dockerfile"})
	equal(t, "line", field(merged["resolvedVersions"], "line"), []int{1, 4})
	equal(t, "chosen", fieldStrs(merged["resolvedVersions"], "chosen"), []string{"21.0.10-jre", "2026.1006.64435"})
	equal(t, "file", f.blob(repo, merged["sha"].(string), "images/runtime.Dockerfile"),
		"FROM eclipse-temurin:21.0.10-jre AS build\nWORKDIR /app\nCOPY . .\nFROM registry.local:5000/qits/runtime:2026.1006.64435\n")
}

func TestADockerfileDigestOrAnEnvIsNeverAVersion(t *testing.T) {
	f := start(t)
	digest := f.seedFileConflict("Dockerfile",
		"FROM alpine:3.19@sha256:"+strings.Repeat("a", 64)+"\n",
		"FROM alpine:3.20@sha256:"+strings.Repeat("b", 64)+"\n",
		"FROM alpine:3.21@sha256:"+strings.Repeat("c", 64)+"\n")
	f.merge(digest, 409, pinned(request("refs/heads/release/d2", "feature/left", "feature/right")))
	env := f.seedFileConflict("Dockerfile",
		"FROM alpine:3.19\nENV TOOL_VERSION=1.2.3\n",
		"FROM alpine:3.19\nENV TOOL_VERSION=1.2.4\n",
		"FROM alpine:3.19\nENV TOOL_VERSION=1.2.5\n")
	f.merge(env, 409, pinned(request("refs/heads/release/d3", "feature/left", "feature/right")))
}

func TestContainmentIsAnOrdinaryReadWithTwoOrdinaryAnswers(t *testing.T) {
	f := start(t)
	repo := f.seedThreeBranches()
	main := f.ref(repo, "refs/heads/main")
	a := f.ref(repo, "refs/heads/feature/a")
	contains := func(status int, commit, in string) map[string]any {
		t.Helper()
		return f.expect(status, "GET", api+repo+"/contains?commit="+commit+"&in="+in, nil)
	}
	equal(t, "main in a", contains(200, main, "feature/a")["contains"], true)
	equal(t, "a in main", contains(200, a, "refs/heads/main")["contains"], false)
	equal(t, "self", contains(200, "feature/a", "feature/a"), map[string]any{"repoId": repo, "commit": a, "in": a, "contains": true})
	equal(t, "missing", contains(404, "0000000000000000000000000000000000000001", "refs/heads/main")["error"], "no-such-commit")
	equal(t, "detail", contains(404, "refs/heads/main", "feature/nope"), map[string]any{"error": "no-such-commit", "detail": "feature/nope"})
	equal(t, "no repository", f.expect(404, "GET", api+newID()+"/contains?commit=main&in=main", nil)["error"], "no-such-repository")
	f.expect(400, "GET", api+repo+"/contains?commit=main%5E%7Btree%7D&in=main", nil)
	f.expect(400, "GET", api+repo+"/contains", nil)
	tree := strings.TrimSpace(f.git(repo, "rev-parse", "main^{tree}"))
	contains(400, tree, "main")
}

func TestOneSourceOnlyCreatesTheTargetRatherThanAnEmptyOctopus(t *testing.T) {
	f := start(t)
	repo := f.seedThreeBranches()
	answer := f.merge(repo, 200, request("refs/heads/release/6", "refs/heads/main"))
	equal(t, "outcome", answer["outcome"], "fast-forward")
	equal(t, "sha", answer["sha"], f.ref(repo, "refs/heads/main"))
	equal(t, "parents", answer["parents"], []string{})
}

func TestWhatTheHostCannotResolveIsNamedRatherThanGuessed(t *testing.T) {
	f := start(t)
	repo := f.seedThreeBranches()
	missing := request("refs/heads/release/7", "refs/heads/main")
	missing["expectedTargetSha"] = noTarget
	equal(t, "repository", f.merge(newID(), 404, missing)["error"], "no-such-repository")
	equal(t, "source", f.merge(repo, 404, request("refs/heads/release/7", "feature/nope"))["error"], "no-such-source")
	f.merge(repo, 400, request("release/7", "refs/heads/main"))
	f.merge(repo, 400, request("refs/tags/v1", "refs/heads/main"))
	f.merge(repo, 400, request("refs/heads/release/7"))
	f.merge(repo, 400, request("refs/heads/release/7", "main^{tree}"))
	tree := strings.TrimSpace(f.git(repo, "rev-parse", "main^{tree}"))
	f.merge(repo, 400, request("refs/heads/release/7", tree))
	f.expect(400, "POST", api+repo+"/merges", nil)
}

// --- rebuild -----------------------------------------------------------------

func TestARebuildFoldsTheSourcesAloneWithTheirParentsInRequestOrder(t *testing.T) {
	f := start(t)
	repo := f.seedThreeBranches()
	first := f.merge(repo, 200, rebuild(request("refs/heads/release/r1", "feature/a", "feature/b")))
	equal(t, "outcome", first["outcome"], "merged")
	equal(t, "parents", strs(first["parents"]), []string{f.ref(repo, "refs/heads/feature/a"), f.ref(repo, "refs/heads/feature/b")})

	w := f.work()
	w.git("fetch", "-q", f.Deps.Repos.Path(repo), "+refs/heads/*:refs/remotes/origin/*")
	w.git("checkout", "-q", "-B", "feature/b", "origin/feature/b")
	w.write("b-more.txt", "b\n")
	w.commit("test(qits-1): b again")
	w.push(repo, "feature/b")

	second := f.merge(repo, 200, rebuild(request("refs/heads/release/r1", "feature/a", "feature/b")))
	equal(t, "outcome", second["outcome"], "merged")
	equal(t, "parents", strs(second["parents"]), []string{f.ref(repo, "refs/heads/feature/a"), f.ref(repo, "refs/heads/feature/b")})
	equal(t, "ref", f.ref(repo, "refs/heads/release/r1"), second["sha"])
	equal(t, "count", strings.TrimSpace(f.git(repo, "rev-list", "--count", "main..release/r1")), "4")
}

func TestARebuildOfTheSameHeadsInTheSameOrderIsUnchanged(t *testing.T) {
	f := start(t)
	repo := f.seedThreeBranches()
	first := f.merge(repo, 200, rebuild(request("refs/heads/release/r2", "feature/a", "feature/b")))["sha"]
	again := f.merge(repo, 200, rebuild(request("refs/heads/release/r2", "feature/a", "feature/b")))
	equal(t, "outcome", again["outcome"], "unchanged")
	equal(t, "sha", again["sha"], first)
	reversed := f.merge(repo, 200, rebuild(request("refs/heads/release/r2", "feature/b", "feature/a")))
	equal(t, "outcome", reversed["outcome"], "merged")
	equal(t, "parents", strs(reversed["parents"]), []string{f.ref(repo, "refs/heads/feature/b"), f.ref(repo, "refs/heads/feature/a")})
}

func TestARebuildWithOneEffectiveHeadMovesTheTargetOntoItEvenBackwards(t *testing.T) {
	f := start(t)
	repo := f.seedThreeBranches()
	f.merge(repo, 200, rebuild(request("refs/heads/release/r3", "feature/a", "feature/b")))
	answer := f.merge(repo, 200, rebuild(request("refs/heads/release/r3", "refs/heads/main", "feature/a")))
	equal(t, "outcome", answer["outcome"], "fast-forward")
	equal(t, "skipped", answer["skipped"], []string{"refs/heads/main"})
	equal(t, "sha", answer["sha"], f.ref(repo, "refs/heads/feature/a"))
	equal(t, "ref", f.ref(repo, "refs/heads/release/r3"), f.ref(repo, "refs/heads/feature/a"))
	again := f.merge(repo, 200, rebuild(request("refs/heads/release/r3", "refs/heads/main", "feature/a")))
	equal(t, "outcome", again["outcome"], "unchanged")
}

// --- the gitlink-pin rule ----------------------------------------------------

// sibling is a repository with one release line and a side branch:
//
//	r0 2026.930.1 - r1 2026.930.9 - r2 2026.930.10 - r3 2026.1001.6 + 2026.1001.7 - r4 (untagged) - r5 2026.900.1
//	                  \- s1 2026.1001.5 (side branch: newer, contains none of r2)
type sibling struct {
	id                         string
	r0, r1, r2, r3, r4, r5, s1 string
}

func (f *fixture) seedSibling() sibling {
	f.t.Helper()
	s := sibling{id: f.create()}
	w := f.work()
	release := func(file, tag string, annotated bool) string {
		w.write(file+".txt", file+"\n")
		w.commit(file)
		if annotated {
			w.git("tag", "-a", "-m", tag, tag)
		} else {
			w.git("tag", tag)
		}
		return w.head()
	}
	s.r0 = release("r0", "2026.930.1", false)
	s.r1 = release("r1", "2026.930.9", true)
	s.r2 = release("r2", "2026.930.10", false)
	s.r3 = release("r3", "2026.1001.6", true)
	w.git("tag", "-a", "-m", "again", "2026.1001.7")
	w.git("tag", "not-a-version")
	w.write("r4.txt", "r4\n")
	w.commit("r4")
	s.r4 = w.head()
	s.r5 = release("r5", "2026.900.1", true)
	w.git("checkout", "-q", "-b", "side", s.r1)
	s.s1 = release("s1", "2026.1001.5", true)
	w.git("checkout", "-q", "main")
	w.push(s.id, "main", "side", "--tags")
	return s
}

// seedWrapper is a wrapper whose main declares submodule sib at sub, pinned
// at base, and one branch feature/p<i> per pin.
func (f *fixture) seedWrapper(base string, pins ...string) string {
	f.t.Helper()
	id := f.create()
	w := f.work()
	w.write(".gitmodules", "[submodule \"sib\"]\n\tpath = sub\n\turl = ../sib.git\n")
	w.git("add", ".gitmodules")
	w.pin("sub", base)
	w.commitIndex("base")
	refs := []string{"main"}
	for i, p := range pins {
		branch := "feature/p" + string(rune('0'+i))
		w.git("checkout", "-q", "-b", branch, "main")
		w.pin("sub", p)
		w.commitIndex(branch)
		refs = append(refs, branch)
	}
	w.git("checkout", "-q", "main")
	w.push(id, refs...)
	return id
}

// projectNaming is a fresh project in which sib names the sibling.
func (f *fixture) projectNaming(s sibling) string {
	f.t.Helper()
	project := "proj-" + newID()
	if _, _, err := f.Deps.Names.Apply(context.Background(), s.id, project, "slug-"+project, []string{"sib"}, 1); err != nil {
		f.t.Fatal(err)
	}
	return project
}

func gitlinked(body map[string]any, project string) map[string]any {
	body["gitlinkPins"] = true
	if project != "" {
		body["projectId"] = project
	}
	return body
}

func TestTwoReleasesOfOneSubmoduleFoldToTheNewerDescendant(t *testing.T) {
	f := start(t)
	s := f.seedSibling()
	wrapper := f.seedWrapper(s.r0, s.r3, s.r2)
	body := gitlinked(request("refs/heads/release/gp1", "feature/p0", "feature/p1"), f.projectNaming(s))
	body["message"] = "Release request 21\n\nRelease-Request: 21\n"
	merged := f.merge(wrapper, 200, body)
	equal(t, "outcome", merged["outcome"], "merged")
	equal(t, "resolved", merged["resolved"], []string{"sub"})
	equal(t, "resolvedGitlinks", merged["resolvedGitlinks"], []map[string]string{{"path": "sub", "name": "sib", "from": s.r2, "to": s.r3, "tag": "2026.1001.7"}})
	equal(t, "resolvedVersions", merged["resolvedVersions"], []string{})
	sha := merged["sha"].(string)
	if e := f.treeEntry(wrapper, sha, "sub"); !strings.HasPrefix(e, "160000 commit "+s.r3) {
		t.Fatalf("sub: %s", e)
	}
	equal(t, "parents", f.parents(wrapper, sha), []string{f.ref(wrapper, "refs/heads/feature/p0"), f.ref(wrapper, "refs/heads/feature/p1")})
	equal(t, "message", f.message(wrapper, sha), "Release request 21\n\nRelease-Request: 21\n"+
		"Resolved-Gitlink: sub "+s.r2+" -> "+s.r3+" (sib 2026.1001.7)\n")
}

func (f *fixture) declined(wrapper, project string, target string) string {
	f.t.Helper()
	c := f.merge(wrapper, 409, gitlinked(request(target, "feature/p0", "feature/p1"), project))["conflicts"]
	equal(f.t, "path", fieldStrs(c, "path"), []string{"sub"})
	equal(f.t, "reason", fieldStrs(c, "reason"), []string{"content"})
	equal(f.t, "ref", f.ref(wrapper, target), "")
	return fieldStrs(c, "declined")[0]
}

func TestTheGitlinkPinRuleDeclinesWhatItCannotDecide(t *testing.T) {
	f := start(t)
	s := f.seedSibling()
	project := f.projectNaming(s)
	const lead = "the conflict at sub is not one this service can decide: "

	side := f.seedWrapper(s.r0, s.r2, s.s1)
	equal(t, "side branch", f.declined(side, project, "refs/heads/release/gp2"),
		lead+"2026.1001.5 of 'sib' is the later release but does not contain 2026.930.10, so pinning it would drop released work")

	lower := f.seedWrapper(s.r0, s.r3, s.r5)
	equal(t, "lower", f.declined(lower, project, "refs/heads/release/gp3"),
		lead+"2026.900.1 of 'sib' contains 2026.1001.7 but carries the lower version, so ancestry and version disagree")

	untagged := f.seedWrapper(s.r0, s.r2, s.r4)
	equal(t, "untagged", f.declined(untagged, project, "refs/heads/release/gp4"),
		lead+s.r4[:10]+" is not a release tag of 'sib'")

	known := f.seedWrapper(s.r0, s.r3, s.r2)
	equal(t, "unknown name", f.declined(known, "proj-"+newID(), "refs/heads/release/gp5"),
		lead+"'sib' names no repository of this project")
	equal(t, "no project", f.declined(known, "", "refs/heads/release/gp5"),
		lead+"the fold names no project, so 'sib' resolves to no repository")
}

func TestThreeReleasesOfOnePathEndAtTheNewestWhicheverOrderTheyFold(t *testing.T) {
	f := start(t)
	s := f.seedSibling()
	wrapper := f.seedWrapper(s.r0, s.r3, s.r1, s.r2)
	project := f.projectNaming(s)
	for _, order := range [][]string{
		{"feature/p0", "feature/p1", "feature/p2"},
		{"feature/p1", "feature/p2", "feature/p0"},
		{"feature/p2", "feature/p0", "feature/p1"},
	} {
		target := "refs/heads/release/gp6-" + order[0][len("feature/"):]
		merged := f.merge(wrapper, 200, gitlinked(request(target, order...), project))
		to := fieldStrs(merged["resolvedGitlinks"], "to")
		if len(to) != 2 || to[1] != s.r3 {
			t.Fatalf("%v: resolved %v", order, merged["resolvedGitlinks"])
		}
		equal(t, "resolved", merged["resolved"], []string{"sub"})
		if e := f.treeEntry(wrapper, merged["sha"].(string), "sub"); !strings.HasPrefix(e, "160000 commit "+s.r3) {
			t.Fatalf("%v: sub %s", order, e)
		}
	}
}

func TestAnExplicitResolutionWinsOverTheRule(t *testing.T) {
	f := start(t)
	s := f.seedSibling()
	wrapper := f.seedWrapper(s.r0, s.r3, s.r2)
	merged := f.merge(wrapper, 200, directed(gitlinked(request("refs/heads/release/gp7", "feature/p0", "feature/p1"), f.projectNaming(s)), "sub", s.r2))
	equal(t, "resolved", merged["resolved"], []string{"sub"})
	equal(t, "resolvedGitlinks", merged["resolvedGitlinks"], []string{})
	sha := merged["sha"].(string)
	if e := f.treeEntry(wrapper, sha, "sub"); !strings.HasPrefix(e, "160000 commit "+s.r2) {
		t.Fatalf("sub: %s", e)
	}
	if strings.Contains(f.message(wrapper, sha), "Resolved-Gitlink") {
		t.Fatal("an explicit resolution wrote a trailer")
	}
}

func TestWithoutTheFlagTwoReleasesAreTheConflictTheyAlwaysWere(t *testing.T) {
	f := start(t)
	s := f.seedSibling()
	wrapper := f.seedWrapper(s.r0, s.r3, s.r2)
	body := request("refs/heads/release/gp8", "feature/p0", "feature/p1")
	body["projectId"] = f.projectNaming(s)
	c := f.merge(wrapper, 409, body)["conflicts"]
	equal(t, "kind", fieldStrs(c, "kind"), []string{"gitlink"})
	first := c.([]any)[0].(map[string]any)
	if declined, ok := first["declined"]; !ok || declined != nil {
		t.Fatalf("declined: %v (present %v)", declined, ok)
	}
}

func TestGitlinkPinsAndVersionPinsDecideOneFoldTogether(t *testing.T) {
	f := start(t)
	s := f.seedSibling()
	wrapper := f.create()
	w := f.work()
	w.write(".gitmodules", "[submodule \"sib\"]\n\tpath = sub\n\turl = ../sib.git\n")
	w.write("pom.xml", pom("demo", "1.0.0", "1.4.0"))
	w.git("add", ".gitmodules", "pom.xml")
	w.pin("sub", s.r0)
	w.commitIndex("base")
	for _, side := range []struct{ name, version, pin string }{{"left", "1.1.0", s.r1}, {"right", "1.0.1", s.r2}} {
		w.git("checkout", "-q", "-b", "feature/"+side.name, "main")
		w.write("pom.xml", pom("demo", side.version, "1.4.0"))
		w.git("add", "pom.xml")
		w.pin("sub", side.pin)
		w.commitIndex(side.name)
	}
	w.push(wrapper, "main", "feature/left", "feature/right")
	project := f.projectNaming(s)

	c := f.merge(wrapper, 409, gitlinked(request("refs/heads/release/gp9", "feature/left", "feature/right"), project))["conflicts"]
	equal(t, "path", fieldStrs(c, "path"), []string{"pom.xml"})
	if c.([]any)[0].(map[string]any)["declined"] != nil {
		t.Fatal("a text conflict carries a decline")
	}
	c = f.merge(wrapper, 409, pinned(request("refs/heads/release/gp9", "feature/left", "feature/right")))["conflicts"]
	equal(t, "path", fieldStrs(c, "path"), []string{"sub"})

	merged := f.merge(wrapper, 200, pinned(gitlinked(request("refs/heads/release/gp9", "feature/left", "feature/right"), project)))
	equal(t, "resolved", merged["resolved"], []string{"pom.xml", "sub"})
	equal(t, "chosen", fieldStrs(merged["resolvedVersions"], "chosen"), []string{"1.1.0"})
	equal(t, "to", fieldStrs(merged["resolvedGitlinks"], "to"), []string{s.r2})
	sha := merged["sha"].(string)
	equal(t, "pom", f.blob(wrapper, sha, "pom.xml"), pom("demo", "1.1.0", "1.4.0"))
	if e := f.treeEntry(wrapper, sha, "sub"); !strings.HasPrefix(e, "160000 commit "+s.r2) {
		t.Fatalf("sub: %s", e)
	}
	equal(t, "message", f.message(wrapper, sha), "Merge feature/right into refs/heads/release/gp9\n\n"+
		"Resolved-Version: pom.xml:5 ours=1.1.0 theirs=1.0.1 -> 1.1.0\n"+
		"Resolved-Gitlink: sub "+s.r1+" -> "+s.r2+" (sib 2026.930.10)\n")
}

// qits-3551: expectedTargetSha holds the fold to the head the caller read;
// 40 zeros hold it to a target that does not exist yet.
func TestAMergeExpectingAnotherTargetHeadIsA409AndMovesNothing(t *testing.T) {
	f := start(t)
	repo := f.seedThreeBranches()
	main := f.ref(repo, "refs/heads/main")
	f.Bus.Take()

	body := request("refs/heads/main", "feature/a")
	body["expectedTargetSha"] = f.ref(repo, "refs/heads/feature/b")
	equal(t, "moved", f.merge(repo, 409, body)["error"], "ref-moved")
	body["expectedTargetSha"] = noTarget
	equal(t, "exists", f.merge(repo, 409, body)["error"], "ref-moved")
	equal(t, "ref", f.ref(repo, "refs/heads/main"), main)
	if evs := f.Bus.Take(); len(evs) != 0 {
		t.Fatalf("a refused merge announced %+v", evs)
	}
	body["expectedTargetSha"] = "main"
	f.merge(repo, 400, body)

	body["expectedTargetSha"] = main
	equal(t, "merged", f.merge(repo, 200, body)["outcome"], "fast-forward")
	equal(t, "ref", f.ref(repo, "refs/heads/main"), f.ref(repo, "refs/heads/feature/a"))

	fresh := request("refs/heads/release/1", "feature/b", "feature/c")
	fresh["expectedTargetSha"] = main
	equal(t, "absent", f.merge(repo, 409, fresh)["error"], "ref-moved")
	equal(t, "absent ref", f.ref(repo, "refs/heads/release/1"), "")
	fresh["expectedTargetSha"] = noTarget
	merged := f.merge(repo, 200, fresh)
	equal(t, "outcome", merged["outcome"], "merged")
	equal(t, "created", f.ref(repo, "refs/heads/release/1"), merged["sha"])
}

// qits-3589: expectedTargetSha is required. A merge without it, or with an
// empty one, is a 400 that names what to send, and moves nothing.
func TestAMergeWithoutExpectedTargetShaIsA400(t *testing.T) {
	f := start(t)
	repo := f.seedThreeBranches()
	main := f.ref(repo, "refs/heads/main")
	f.Bus.Take()
	for _, c := range []struct {
		name string
		body map[string]any
	}{
		{"existing target", request("refs/heads/main", "feature/a")},
		{"new target", request("refs/heads/release/1", "feature/a", "feature/b")},
	} {
		refused := f.expect(400, "POST", api+repo+"/merges", c.body)
		equal(t, c.name+" error", refused["error"], "bad-request")
		if detail, _ := refused["detail"].(string); !strings.Contains(detail, "expectedTargetSha") || !strings.Contains(detail, "40 zeros") {
			t.Fatalf("%s detail: %v", c.name, refused["detail"])
		}
		c.body["expectedTargetSha"] = ""
		f.expect(400, "POST", api+repo+"/merges", c.body)
	}
	equal(t, "main", f.ref(repo, "refs/heads/main"), main)
	equal(t, "release/1", f.ref(repo, "refs/heads/release/1"), "")
	if evs := f.Bus.Take(); len(evs) != 0 {
		t.Fatalf("a refused merge announced %+v", evs)
	}
}
