package refs_test

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// corruptRefs writes a packed-refs file git cannot parse: every ref read
// in the repository fails.
func (f *fixture) corruptRefs(id string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.Deps.Repos.Path(id), "packed-refs"), []byte("garbage\n"), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

// readOnly makes a directory of repository id, and every directory below it,
// read-only until the test ends. Git writes into an existing objects/xx
// without touching objects, so the top directory alone is not enough.
func (f *fixture) readOnly(id, dir string) {
	f.t.Helper()
	path := filepath.Join(f.Deps.Repos.Path(id), dir)
	if err := os.MkdirAll(path, 0o755); err != nil {
		f.t.Fatal(err)
	}
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return err
		}
		f.t.Cleanup(func() { _ = os.Chmod(p, 0o755) })
		return os.Chmod(p, 0o555)
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

// fanOut creates every objects/xx directory of repository id, so whether a
// write is refused never depends on the object id.
func (f *fixture) fanOut(id string) {
	f.t.Helper()
	for i := range 256 {
		path := filepath.Join(f.Deps.Repos.Path(id), "objects", fmt.Sprintf("%02x", i))
		if err := os.MkdirAll(path, 0o755); err != nil {
			f.t.Fatal(err)
		}
	}
}

// rawObject writes an object into repository id unchecked.
func (f *fixture) rawObject(id, kind, content string) string {
	f.t.Helper()
	out, err := testkit.Repo(f.t, f.Deps.Repos, id).Run(f.t.Context(), strings.NewReader(content), "hash-object", "-w", "--literally", "-t", kind, "--stdin")
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func TestABadRepositoryIdIsA400Everywhere(t *testing.T) {
	f := start(t)
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/merges", request("refs/heads/x", "main")},
		{"POST", "/tags", tagBody("v1", "main", "x")},
		{"POST", "/commits", commitBody("refs/heads/main", "test(qits-1): x")},
		{"GET", "/branches/main", nil},
		{"DELETE", "/branches/main", nil},
		{"GET", "/contains?commit=main&in=main", nil},
	} {
		if status, _ := f.call(c.method, api+"_bad"+c.path, c.body); status != 400 {
			t.Errorf("%s %s: %d", c.method, c.path, status)
		}
	}
}

func TestMalformedRequestsAreA400(t *testing.T) {
	f := start(t)
	repo := f.seed()
	res, _ := f.Request(t, "POST", api+repo+"/tags", f.system, "{not json")
	if res.StatusCode != 400 {
		t.Fatalf("not json: %d", res.StatusCode)
	}
	f.expect(400, "POST", api+repo+"/tags", tagBody("v1", "a..b", "x"))
	f.expect(400, "POST", api+repo+"/commits", nil)

	many := map[string]any{}
	for i := 0; i <= 512; i++ {
		many[fmt.Sprintf("f%d", i)] = "x"
	}
	big := strings.Repeat("x", 1024*1024+1)
	gitlinkPath := map[string]any{"../x": strings.Repeat("a", 40)}
	for name, body := range map[string]map[string]any{
		"too many paths":     {"files": many},
		"too large":          {"files": map[string]any{"a": big}},
		"bad deletion":       {"deletePaths": []string{"/abs"}},
		"bad gitlink path":   {"gitlinks": gitlinkPath},
		"bad expected value": {"files": map[string]any{"a": "x"}, "expectedOld": "main"},
	} {
		b := commitBody("refs/heads/release/1", "test(qits-1): x")
		for k, v := range body {
			b[k] = v
		}
		if status, out := f.call("POST", api+repo+"/commits", b); status != 400 {
			t.Errorf("%s: %d %v", name, status, out)
		}
	}
	body := f.onTip(repo, commitBody("refs/heads/release/1", "test(qits-1): x"))
	body["files"] = map[string]any{"a": "x"}
	equal(t, "no repository", f.expect(404, "POST", api+newID()+"/commits", body)["error"], "no-such-repository")
	body["parent"] = strings.TrimSpace(f.git(repo, "rev-parse", "main^{tree}"))
	f.expect(400, "POST", api+repo+"/commits", body)

	f.expect(400, "GET", api+repo+"/branches/a..b", nil)
	equal(t, "no repository", f.expect(404, "GET", api+newID()+"/branches/main", nil)["error"], "no-such-repository")
	f.expect(400, "DELETE", api+repo+"/branches/a..b", nil)
	equal(t, "no repository", f.expect(404, "DELETE", api+newID()+"/branches/x", nil)["error"], "no-such-repository")

	f.expect(400, "GET", api+repo+"/contains?commit=main&in=a..b", nil)
	equal(t, "no repository", f.expect(404, "GET", api+newID()+"/contains?commit=main&in=main", nil)["error"], "no-such-repository")
	tree := strings.TrimSpace(f.git(repo, "rev-parse", "main^{tree}"))
	f.expect(400, "GET", api+repo+"/contains?commit=main&in="+tree, nil)
	equal(t, "missing in", f.expect(404, "GET", api+repo+"/contains?commit=main&in="+strings.Repeat("1", 40), nil)["error"], "no-such-commit")

	f.expect(400, "POST", api+repo+"/merges", request("refs/heads/release/9", "a..b"))
	resolutions := func(r ...any) map[string]any {
		b := request("refs/heads/release/9", "main")
		b["expectedTargetSha"] = noTarget
		b["resolutions"] = r
		return b
	}
	f.expect(400, "POST", api+repo+"/merges", resolutions(nil))
	f.expect(400, "POST", api+repo+"/merges", resolutions(map[string]any{"path": "../x", "gitlink": strings.Repeat("a", 40)}))
	f.expect(400, "POST", api+repo+"/merges", resolutions(map[string]any{"path": "sub", "gitlink": "short"}))
	f.expect(400, "POST", api+repo+"/merges", resolutions(
		map[string]any{"path": "sub", "gitlink": strings.Repeat("a", 40)},
		map[string]any{"path": "sub", "gitlink": strings.Repeat("b", 40)}))
	var sources []string
	for i := 0; i <= 64; i++ {
		sources = append(sources, "main")
	}
	f.expect(400, "POST", api+repo+"/merges", request("refs/heads/release/9", sources...))
	var lots []any
	for i := 0; i <= 512; i++ {
		lots = append(lots, map[string]any{"path": fmt.Sprintf("p%d", i), "gitlink": strings.Repeat("a", 40)})
	}
	f.expect(400, "POST", api+repo+"/merges", resolutions(lots...))
}

// A repository whose refs git cannot read is a 500 on every primitive that
// reads a ref, and nothing moves.
func TestUnreadableRefsAreA500(t *testing.T) {
	f := start(t)
	repo := f.seed()
	body := f.onTip(repo, commitBody("refs/heads/release/1", "test(qits-1): x"))
	body["files"] = map[string]any{"a": "x"}
	fold := f.onTarget(repo, request("refs/heads/release/9", "main"))
	f.corruptRefs(repo)
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"POST", "/tags", tagBody("v1", "main", "x")},
		{"POST", "/commits", body},
		{"POST", "/merges", fold},
		{"GET", "/branches/main", nil},
		{"DELETE", "/branches/release/1", nil},
	} {
		if status, out := f.call(c.method, api+repo+c.path, c.body); status != 500 {
			t.Errorf("%s %s: %d %v", c.method, c.path, status, out)
		}
	}
	if n := len(f.Bus.Take()); n != 0 {
		t.Fatalf("%d events", n)
	}
}

// A volume that cannot take new objects or refs is a 500, and nothing is
// announced.
func TestAReadOnlyRepositoryIsA500(t *testing.T) {
	f := start(t)
	repo := f.seed()
	f.fanOut(repo)
	f.readOnly(repo, "objects")
	body := f.onTip(repo, commitBody("refs/heads/release/1", "test(qits-1): x"))
	body["files"] = map[string]any{"a": "x"}
	f.expect(500, "POST", api+repo+"/tags", tagBody("v1", "main", "x"))
	f.expect(500, "POST", api+repo+"/commits", body)

	g := start(t)
	repo = g.seed()
	g.onTip(repo, body)
	fold := g.onTarget(repo, request("refs/heads/release/9", "main"))
	g.readOnly(repo, "refs/tags")
	g.readOnly(repo, "refs/heads")
	g.readOnly(repo, "refs/heads/release")
	g.expect(500, "POST", api+repo+"/tags", tagBody("v1", "main", "x"))
	g.expect(500, "POST", api+repo+"/commits", body)
	g.expect(500, "DELETE", api+repo+"/branches/release/1", nil)
	g.expect(500, "POST", api+repo+"/merges", fold)
	if n := len(g.Bus.Take()); n != 0 {
		t.Fatalf("%d events", n)
	}
	if g.ref(repo, "refs/heads/release/1") == "" {
		t.Fatal("release/1 is gone")
	}
}

// A branch that names a tree, or a commit whose tree is gone, is a 500.
func TestBrokenObjectsAreA500(t *testing.T) {
	f := start(t)
	repo := f.seed()
	tree := strings.TrimSpace(f.git(repo, "rev-parse", "main^{tree}"))
	if err := os.WriteFile(filepath.Join(f.Deps.Repos.Path(repo), "refs", "heads", "tree"), []byte(tree+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.expect(500, "GET", api+repo+"/branches/tree", nil)
	f.expect(500, "POST", api+repo+"/merges", f.onTarget(repo, request("refs/heads/tree", "main")))

	noTree := f.rawObject(repo, "commit", "tree "+strings.Repeat("1", 40)+"\nauthor a <a> 1 +0000\ncommitter a <a> 1 +0000\n\nx\n")
	body := f.onTip(repo, commitBody("refs/heads/release/1", "test(qits-1): x"))
	body["files"] = map[string]any{"a": "x"}
	body["parent"] = noTree
	f.expect(500, "POST", api+repo+"/commits", body)
}

// Racing callers never lose a write silently: every answer is a success or
// a refusal that says the ref moved, and the ref ends where one success
// put it.
func TestRacingWritersAreRefusedNotLost(t *testing.T) {
	f := start(t)
	repo := f.seed()
	const n = 12
	// Every racer read the same tip, so one commit lands and the rest are refused.
	read := f.ref(repo, "refs/heads/release/1")

	var wg sync.WaitGroup
	statuses := make([]int, n)
	answers := make([]map[string]any, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := commitBody("refs/heads/release/1", "test(qits-1): racer")
			body["files"] = map[string]any{fmt.Sprintf("r%d", i): "x"}
			body["expectedOld"] = read
			statuses[i], answers[i] = f.call("POST", api+repo+"/commits", body)
		}()
	}
	wg.Wait()
	won := map[string]bool{}
	for i := range n {
		switch statuses[i] {
		case 200:
			won[answers[i]["sha"].(string)] = true
		case 409:
			equal(t, "refused", answers[i]["error"], "ref-moved")
		default:
			t.Fatalf("racer %d: %d %v", i, statuses[i], answers[i])
		}
	}
	if len(won) != 1 || !won[f.ref(repo, "refs/heads/release/1")] {
		t.Fatalf("release/1 is not at the one winner's commit: %v", won)
	}

	tags := make([]map[string]any, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			statuses[i], tags[i] = f.call("POST", api+repo+"/tags", tagBody("2026.1206.1", "main", "race"))
		}()
	}
	wg.Wait()
	created := 0
	for i := range n {
		switch statuses[i] {
		case 201:
			created++
		case 409:
			equal(t, "refused", tags[i]["error"], "tag-exists")
		default:
			t.Fatalf("tagger %d: %d %v", i, statuses[i], tags[i])
		}
	}
	if created != 1 {
		t.Fatalf("%d tags created", created)
	}

	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Every folder read its target absent, so one creates it and the rest are refused.
			body := request(fmt.Sprintf("refs/heads/fold/%d", i%2), "main", "release/1")
			body["expectedTargetSha"] = noTarget
			statuses[i], answers[i] = f.call("POST", api+repo+"/merges", body)
		}()
	}
	wg.Wait()
	folded := map[string]int{}
	for i := range n {
		switch {
		case statuses[i] == 200:
			folded[answers[i]["target"].(string)]++
		case statuses[i] != 409 || answers[i]["error"] != "ref-moved":
			t.Fatalf("folder %d: %d %v", i, statuses[i], answers[i])
		}
	}
	if folded["refs/heads/fold/0"] != 1 || folded["refs/heads/fold/1"] != 1 {
		t.Fatalf("each target is not created exactly once: %v", folded)
	}
}

func TestMoreMalformedRequestsAreA400(t *testing.T) {
	f := start(t)
	repo := f.seed()
	for _, path := range []string{"/merges", "/commits"} {
		if res, _ := f.Request(t, "POST", api+repo+path, f.system, "{not json"); res.StatusCode != 400 {
			t.Errorf("%s not json: %d", path, res.StatusCode)
		}
	}
	body := commitBody("main", "test(qits-1): x")
	body["files"] = map[string]any{"a": "x"}
	f.expect(400, "POST", api+repo+"/commits", body)
	equal(t, "missing commit", f.expect(404, "GET", api+repo+"/contains?commit=feature/nope&in=main", nil)["detail"], "feature/nope")
}
