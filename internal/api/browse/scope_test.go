package browse_test

import (
	"context"
	"strings"
	"testing"
)

const outOfScope = "The token is bound to one repository; this submodule is not read"

// A token bound to a wrapper reads the wrapper, never a submodule's
// repository through it: the submodule reads and the change labels say one
// neutral sentence, with no id, whether the submodule's repository exists
// or not. An unbound token still reads through.
func TestABoundTokenReadsNoSubmoduleThroughItsWrapper(t *testing.T) {
	f := start(t, nil)
	w := f.wrapper(t)
	held, err := f.Deps.Names.Of(context.Background(), w.super.repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	bound := f.Idp.Mint(t, []string{"qits:admin"}, map[string]any{"project": *held.ProjectID, "repository": w.super.repo.ID})
	read := func(bearer, path string) map[string]any {
		t.Helper()
		f.reader = bearer
		return f.getJSON(t, path, 200)
	}
	unbound := f.reader
	base := api + w.super.repo.ID + "/commits/" + w.w2

	// A name that resolves to no repository answers the same as one that does.
	foreign := w.super.commit([]string{w.w2}, map[string][]byte{".gitmodules": text(gitmodules + "[submodule \"x\"]\n\tpath = other\n\turl = ../elsewhere.git\n")},
		map[string]string{subPath: w.s1, "other": w.s2}, "feat(qits-1): foreign")
	foreignMoved := w.super.commit([]string{foreign}, nil, map[string]string{"other": w.s1}, "feat(qits-1): move foreign")
	for _, path := range []string{
		base + "/submodule?path=" + subPath,
		base + "/submodule/diff?path=" + subPath + "&file=README.md",
		api + w.super.repo.ID + "/commits/" + foreignMoved + "/submodule?path=other",
	} {
		body := read(bound, path)
		if strings.Contains(path, "/diff?") {
			// The diff's neutral answer is the empty patch of a chain that stops.
			if body["diff"] != "" || body["changeType"] != "MODIFIED" {
				t.Errorf("%s: %v", path, body)
			}
			continue
		}
		if body["detail"] != outOfScope || body["repositoryId"] != nil || body["repositoryName"] != nil || len(list(body["commits"])) != 0 || len(list(body["files"])) != 0 {
			t.Errorf("%s: %v", path, body)
		}
	}
	for _, c := range []struct{ commit, path string }{{w.w2, subPath}, {foreignMoved, "other"}} {
		for _, file := range list(read(bound, api+w.super.repo.ID+"/commits/"+c.commit+"/changes")["files"]) {
			if file["path"] != c.path {
				continue
			}
			label := file["submodule"].(map[string]any)
			if label["detail"] != outOfScope || label["repositoryId"] != nil || label["repositoryName"] != nil {
				t.Errorf("%s label: %v", c.path, label)
			}
		}
	}
	// The wrapper's own reads stand; the submodule's repository by id does not.
	f.reader = bound
	for _, path := range []string{"", "/tree", "/file?path=.gitmodules", "/raw?path=.gitmodules", "/loc", "/commits?branch=main"} {
		if res, body := f.get(t, api+w.super.repo.ID+path); res.StatusCode != 200 {
			t.Errorf("the wrapper's %s: %d %s", path, res.StatusCode, body)
		}
	}
	for _, path := range []string{"", "/tree", "/file?path=README.md", "/raw?path=README.md", "/loc", "/commits/" + w.s2 + "/diff?path=README.md"} {
		res, body := f.get(t, api+w.sub.repo.ID+path)
		if res.StatusCode != 403 || !strings.Contains(body, "bound to one repository") {
			t.Errorf("the submodule's %s: %d %s", path, res.StatusCode, body)
		}
	}

	// Without the claim the same reads go through.
	body := read(unbound, base+"/submodule?path="+subPath)
	if body["repositoryId"] != w.sub.repo.ID || body["detail"] != nil || len(list(body["commits"])) != 1 {
		t.Fatalf("unbound: %v", body)
	}
	if diff := read(unbound, base+"/submodule/diff?path="+subPath+"&file=README.md"); !strings.Contains(diff["diff"].(string), "+two") {
		t.Fatalf("unbound diff: %v", diff)
	}
}

// A gitlink that names the bound repository itself is its own to read.
func TestABoundTokenReadsASubmoduleThatIsItsOwnRepository(t *testing.T) {
	f := start(t, nil)
	w := f.wrapper(t)
	held, err := f.Deps.Names.Of(context.Background(), w.super.repo.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.reader = f.Idp.Mint(t, []string{"qits:admin"}, map[string]any{"project": "slug-" + *held.ProjectID, "repository": w.super.repo.ID})
	self := gitmodules + "[submodule \"self\"]\n\tpath = self\n\turl = ../qits-qits.git\n"
	one := w.super.commit([]string{w.w2}, map[string][]byte{".gitmodules": text(self)}, map[string]string{"self": w.w1}, "feat(qits-1): self")
	two := w.super.commit([]string{one}, nil, map[string]string{"self": w.w2}, "feat(qits-1): move self")
	body := f.getJSON(t, api+w.super.repo.ID+"/commits/"+two+"/submodule?path=self", 200)
	if body["repositoryId"] != w.super.repo.ID || body["detail"] != nil || len(list(body["commits"])) != 1 {
		t.Fatalf("self: %v", body)
	}
	for _, file := range list(f.getJSON(t, api+w.super.repo.ID+"/commits/"+two+"/changes", 200)["files"]) {
		if label := file["submodule"].(map[string]any); label["repositoryId"] != w.super.repo.ID {
			t.Fatalf("self label: %v", label)
		}
	}
}
