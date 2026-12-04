package browse_test

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/api/browse"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const api = "/githost/api/repositories/"

// A 1x1 transparent PNG, byte for byte.
var png, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==")

type fixture struct {
	*testkit.Env
	system string // a platform service's bearer: pushes and reads
	reader string // a person reading the browse API
}

func start(t *testing.T, change func(*config.Config)) *fixture {
	t.Helper()
	env := testkit.Start(t, testkit.Options{Config: change, Routes: []server.Routes{browse.Register}})
	return &fixture{
		Env:    env,
		system: env.Idp.Mint(t, []string{"qits:system", "clients/" + testkit.StorageClient}, nil),
		reader: env.Idp.Mint(t, []string{"qits:admin"}, nil),
	}
}

// get reads path as the reader and returns the status and the body.
func (f *fixture) get(t *testing.T, path string) (*http.Response, string) {
	t.Helper()
	return f.Request(t, "GET", path, f.reader, "")
}

// getJSON reads path, wants status and decodes the body.
func (f *fixture) getJSON(t *testing.T, path string, status int) map[string]any {
	t.Helper()
	res, body := f.get(t, path)
	if res.StatusCode != status {
		t.Fatalf("GET %s: %d %s, want %d", path, res.StatusCode, body, status)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("GET %s: content type %q", path, ct)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("GET %s: %v: %s", path, err, body)
	}
	return out
}

func (f *fixture) wantError(t *testing.T, path string, status int, code string) {
	t.Helper()
	body := f.getJSON(t, path, status)
	if code != "" && body["error"] != code {
		t.Fatalf("GET %s: error %v, want %s", path, body["error"], code)
	}
}

// worktree is a working copy that pushes to the service.
type worktree struct {
	f   *fixture
	dir string
}

func (f *fixture) worktree(t *testing.T) *worktree {
	t.Helper()
	w := &worktree{f: f, dir: t.TempDir()}
	w.git(t, "", "init", "-q", "-b", "main")
	return w
}

// git runs git in the working copy at a clock (both author and committer;
// a tag takes the committer's), or at 2026-01-01 when when is empty.
func (w *worktree) git(t *testing.T, when string, args ...string) string {
	t.Helper()
	if when == "" {
		when = "2026-01-01T00:00:00Z"
	}
	full := []string{"-c", "http.extraHeader=Authorization: Bearer " + w.f.system,
		"-c", "user.name=qits", "-c", "user.email=qits@local", "-c", "core.autocrlf=false"}
	cmd := exec.Command("git", append(full, args...)...)
	cmd.Dir = w.dir
	cmd.Env = append(gitrepo.BaseEnv(), "GIT_AUTHOR_DATE="+when, "GIT_COMMITTER_DATE="+when)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (w *worktree) write(t *testing.T, path string, data []byte) {
	t.Helper()
	full := filepath.Join(w.dir, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func (w *worktree) commit(t *testing.T, when, message string) string {
	t.Helper()
	w.git(t, "", "add", ".")
	w.git(t, when, "commit", "-q", "-m", message)
	return w.git(t, "", "rev-parse", "HEAD")
}

func (f *fixture) create(t *testing.T, id string) {
	t.Helper()
	if _, err := f.Deps.Repos.Create(context.Background(), id, "main"); err != nil {
		t.Fatal(err)
	}
}

// seeded is one repository with everything the reads care about.
type seeded struct {
	id          string
	annotated   string // the commit both annotated tags name
	lightweight string // the commit the lightweight tag names
}

func (f *fixture) seed(t *testing.T) seeded {
	t.Helper()
	s := seeded{id: "00000000-0000-4000-8000-00000000000a"}
	f.create(t, s.id)
	w := f.worktree(t)
	w.write(t, "README.md", []byte("hello browse\n"))
	w.write(t, "src/app/main.txt", []byte("nested\n"))
	w.write(t, "logo.bin", []byte{0x00, 0x01, 0x02, 0xff, 0x00})
	large := strings.Repeat(strings.Repeat("x", 80)+"\n", browse.MaxContentBytes/81+42)
	w.write(t, "large.txt", []byte(large)) // past the cap but plainly text
	if err := os.Symlink("README.md", filepath.Join(w.dir, "link.txt")); err != nil {
		t.Fatal(err)
	}
	// The line count's fixture: a main/test pair per rule, and one file per skip.
	w.write(t, "src/main/java/App.java", []byte(strings.Repeat("line\n", 5)))
	w.write(t, "src/test/java/AppTest.java", []byte(strings.Repeat("line\n", 9)))
	w.write(t, "web/thing.ts", []byte(strings.Repeat("line\n", 3)))
	w.write(t, "web/thing.spec.ts", []byte(strings.Repeat("line\n", 4)))
	w.write(t, "big.sql", []byte(large))                        // past the cap: no SQL
	w.write(t, "art.css", []byte{0x00, 0x01, 0x02, 0xff, 0x00}) // binary: no CSS
	if err := os.Symlink("README.md", filepath.Join(w.dir, "link.md")); err != nil {
		t.Fatal(err)
	}
	// The raw read's fixture.
	w.write(t, "shots/logo.png", png)
	w.write(t, "shots/LOGO.JPEG", png)
	w.write(t, "shots/icon.svg", []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`+"\n"))
	w.write(t, "huge.bin", make([]byte, browse.MaxRawBytes+1))
	tip := w.commit(t, "", "seed")
	// A gitlink at vendored, pointing at the tip.
	w.git(t, "", "update-index", "--add", "--cacheinfo", "160000,"+tip+",vendored")
	w.git(t, "", "commit", "-q", "-m", "vendor a submodule pointer")
	w.git(t, "", "branch", "feature/slashy")
	s.annotated = w.git(t, "", "rev-parse", "HEAD")
	// Two annotated tags whose names sort against their clocks.
	w.git(t, "2026-09-01T10:00:00+00:00", "tag", "-a", "-m", "earlier", "2026.902.100000")
	w.git(t, "2026-09-03T10:00:00+00:00", "tag", "-a", "-m", "later", "2026.831.090000")
	// A lightweight tag on a commit of its own: its clock is the committer's.
	w.write(t, "VERSION", []byte("0\n"))
	s.lightweight = w.commit(t, "2026-09-02T10:00:00+00:00", "a commit to hang a lightweight tag on")
	w.git(t, "", "tag", "lightweight")
	w.git(t, "", "push", "-q", "--tags", f.URL+"/git/"+s.id, "main", "feature/slashy")
	return s
}

func names(v any, key string) []string {
	var out []string
	for _, item := range v.([]any) {
		out = append(out, item.(map[string]any)[key].(string))
	}
	return out
}

func TestBrowse(t *testing.T) {
	f := start(t, nil)
	s := f.seed(t)
	repo := api + s.id

	t.Run("describe answers the default branch and the branches", func(t *testing.T) {
		body := f.getJSON(t, repo, 200)
		want := map[string]any{"id": s.id, "defaultBranch": "main", "branches": []any{"feature/slashy", "main"}}
		if !reflect.DeepEqual(body, want) {
			t.Fatalf("got %v", body)
		}
	})

	t.Run("a fresh repository has a default branch, no branches and no tree", func(t *testing.T) {
		id := "00000000-0000-4000-8000-0000000000e1"
		f.create(t, id)
		body := f.getJSON(t, api+id, 200)
		if body["defaultBranch"] != "main" || len(body["branches"].([]any)) != 0 {
			t.Fatalf("got %v", body)
		}
		f.wantError(t, api+id+"/tree", 404, "no-such-rev")
		if tags := f.getJSON(t, api+id+"/tags", 200)["tags"]; len(tags.([]any)) != 0 {
			t.Fatalf("tags %v", tags)
		}
	})

	t.Run("an absent repository and a bad id", func(t *testing.T) {
		for _, sub := range []string{"", "/tags", "/tree", "/loc", "/file?path=README.md", "/raw?path=README.md"} {
			f.wantError(t, api+"00000000-0000-4000-8000-0000000000ff"+sub, 404, "no-such-repository")
		}
		f.wantError(t, api+"..%2Fetc", 400, "")
		f.wantError(t, api+"-bad/tree", 400, "")
	})

	t.Run("tags answer newest first with their peeled commits", func(t *testing.T) {
		body := f.getJSON(t, repo+"/tags", 200)
		if body["id"] != s.id {
			t.Fatalf("id %v", body["id"])
		}
		tags := body["tags"].([]any)
		if got := names(tags, "name"); !reflect.DeepEqual(got, []string{"2026.831.090000", "lightweight", "2026.902.100000"}) {
			t.Fatalf("names %v", got)
		}
		if got := names(tags, "taggedAt"); !reflect.DeepEqual(got, []string{"2026-09-03T10:00:00Z", "2026-09-02T10:00:00Z", "2026-09-01T10:00:00Z"}) {
			t.Fatalf("taggedAt %v", got)
		}
		if got := names(tags, "commitSha"); !reflect.DeepEqual(got, []string{s.annotated, s.lightweight, s.annotated}) {
			t.Fatalf("commitSha %v", got)
		}
	})

	t.Run("limit trims after the sort", func(t *testing.T) {
		tags := f.getJSON(t, repo+"/tags?limit=1", 200)["tags"]
		if got := names(tags, "name"); !reflect.DeepEqual(got, []string{"2026.831.090000"}) {
			t.Fatalf("names %v", got)
		}
		f.wantError(t, repo+"/tags?limit=0", 400, "")
	})

	t.Run("tree answers every file path, without the gitlink", func(t *testing.T) {
		body := f.getJSON(t, repo+"/tree", 200)
		if body["rev"] != "main" || len(body["commitSha"].(string)) != 40 {
			t.Fatalf("got %v", body)
		}
		paths := strings.Join(strings.Fields(fmt.Sprint(body["paths"])), " ")
		for _, want := range []string{"README.md", "src/app/main.txt", "link.txt"} {
			if !strings.Contains(" "+strings.Trim(paths, "[]")+" ", " "+want+" ") {
				t.Errorf("paths lack %s: %s", want, paths)
			}
		}
		if strings.Contains(paths, "vendored") {
			t.Errorf("paths carry the gitlink: %s", paths)
		}
		slashy := f.getJSON(t, repo+"/tree?rev=feature/slashy", 200)
		if slashy["rev"] != "feature/slashy" {
			t.Fatalf("got %v", slashy["rev"])
		}
		f.wantError(t, repo+"/tree?rev=no-such-branch", 404, "no-such-rev")
		f.wantError(t, repo+"/tree?rev=a..b", 400, "")
	})

	t.Run("file answers content and size", func(t *testing.T) {
		body := f.getJSON(t, repo+"/file?path=src/app/main.txt", 200)
		want := map[string]any{"path": "src/app/main.txt", "binary": false, "size": 7.0, "content": "nested\n"}
		if !reflect.DeepEqual(body, want) {
			t.Fatalf("got %v", body)
		}
		bin := f.getJSON(t, repo+"/file?path=logo.bin", 200)
		if bin["binary"] != true || bin["size"] != 5.0 {
			t.Fatalf("binary: %v", bin)
		}
		if _, ok := bin["content"]; ok {
			t.Fatalf("binary carries content: %v", bin)
		}
		large := f.getJSON(t, repo+"/file?path=large.txt", 200)
		if large["binary"] != true || large["size"].(float64) <= browse.MaxContentBytes || large["content"] != nil {
			t.Fatalf("large: %v", large)
		}
		link := f.getJSON(t, repo+"/file?path=link.txt", 200)
		if link["content"] != "README.md" {
			t.Fatalf("symlink: %v", link)
		}
		f.wantError(t, repo+"/file?path=no/such/file.txt", 404, "no-such-path")
		f.wantError(t, repo+"/file?path=src/app", 404, "no-such-path")
		f.wantError(t, repo+"/file?path=vendored", 404, "no-such-path")
		f.wantError(t, repo+"/file?rev=no-such-branch&path=README.md", 404, "no-such-rev")
		f.wantError(t, repo+"/file", 400, "")
		f.wantError(t, repo+"/file?path=../x", 400, "")
	})

	t.Run("raw answers an image with its safety headers", func(t *testing.T) {
		etag := `"` + blobID(png) + `"`
		res, body := f.get(t, repo+"/raw?path=shots/logo.png")
		if res.StatusCode != 200 || body != string(png) {
			t.Fatalf("raw: %d", res.StatusCode)
		}
		want := map[string]string{
			"Content-Type": "image/png", "X-Content-Type-Options": "nosniff",
			"Content-Security-Policy": "default-src 'none'; sandbox", "ETag": etag,
			"Cache-Control": "private, no-cache", "Content-Disposition": "",
		}
		for k, v := range want {
			if got := res.Header.Get(k); got != v {
				t.Errorf("%s = %q, want %q", k, got, v)
			}
		}
		res, _ = f.get(t, repo+"/raw?path=shots/LOGO.JPEG")
		if res.Header.Get("Content-Type") != "image/jpeg" {
			t.Errorf("upper-case extension: %q", res.Header.Get("Content-Type"))
		}
	})

	t.Run("raw at a full sha is immutable, at a branch it is not", func(t *testing.T) {
		sha := f.getJSON(t, repo+"/tree", 200)["commitSha"].(string)
		res, _ := f.get(t, repo+"/raw?path=shots/logo.png&rev="+sha)
		if res.StatusCode != 200 || res.Header.Get("Cache-Control") != "private, max-age=31536000, immutable" {
			t.Fatalf("sha: %d %q", res.StatusCode, res.Header.Get("Cache-Control"))
		}
		res, _ = f.get(t, repo+"/raw?path=shots/logo.png&rev=feature/slashy")
		if res.StatusCode != 200 || res.Header.Get("Cache-Control") != "private, no-cache" {
			t.Fatalf("branch: %d %q", res.StatusCode, res.Header.Get("Cache-Control"))
		}
	})

	t.Run("raw answers 304 to the blob's ETag", func(t *testing.T) {
		etag := `"` + blobID(png) + `"`
		for _, header := range []string{etag, "W/" + etag, `"x", ` + etag, "*"} {
			req, _ := http.NewRequest("GET", f.URL+repo+"/raw?path=shots/logo.png", nil)
			req.Header.Set("Authorization", "Bearer "+f.reader)
			req.Header.Set("If-None-Match", header)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != 304 || res.Header.Get("ETag") != etag || res.Header.Get("X-Content-Type-Options") != "nosniff" ||
				res.Header.Get("Content-Security-Policy") != "default-src 'none'; sandbox" {
				t.Fatalf("If-None-Match %s: %d %v", header, res.StatusCode, res.Header)
			}
		}
		req, _ := http.NewRequest("GET", f.URL+repo+"/raw?path=shots/logo.png", nil)
		req.Header.Set("Authorization", "Bearer "+f.reader)
		req.Header.Set("If-None-Match", `"`+strings.Repeat("0", 40)+`"`)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != 200 {
			t.Fatalf("another tag: %d", res.StatusCode)
		}
	})

	t.Run("raw serves anything but a raster image as an attachment", func(t *testing.T) {
		for _, path := range []string{"shots/icon.svg", "logo.bin"} {
			res, _ := f.get(t, repo+"/raw?path="+path)
			name := path[strings.LastIndex(path, "/")+1:]
			if res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/octet-stream" ||
				res.Header.Get("Content-Disposition") != `attachment; filename="`+name+`"` ||
				res.Header.Get("X-Content-Type-Options") != "nosniff" {
				t.Fatalf("%s: %d %v", path, res.StatusCode, res.Header)
			}
		}
	})

	t.Run("raw names what is absent as file does, in JSON", func(t *testing.T) {
		f.wantError(t, repo+"/raw?rev=no-such-branch&path=README.md", 404, "no-such-rev")
		for _, path := range []string{"no/such/file.png", "shots", "vendored"} {
			f.wantError(t, repo+"/raw?path="+path, 404, "no-such-path")
		}
		f.wantError(t, repo+"/raw?path=../x", 400, "")
		f.wantError(t, repo+"/raw", 400, "")
	})

	t.Run("raw refuses a blob past the cap with its size", func(t *testing.T) {
		body := f.getJSON(t, repo+"/raw?path=huge.bin", 413)
		if body["error"] != "too-large" || body["size"] != float64(browse.MaxRawBytes+1) {
			t.Fatalf("got %v", body)
		}
	})

	t.Run("loc counts lines per language, test apart from main", func(t *testing.T) {
		res, first := f.get(t, repo+"/loc")
		if res.StatusCode != 200 {
			t.Fatalf("loc: %d %s", res.StatusCode, first)
		}
		var body struct {
			CommitSHA string `json:"commitSha"`
			Languages []struct {
				Language             string
				Category             string
				MainLines, TestLines int64
			} `json:"languages"`
		}
		if err := json.Unmarshal([]byte(first), &body); err != nil {
			t.Fatal(err)
		}
		got := fmt.Sprint(body.Languages)
		if want := "[{Java CODE 5 9} {TypeScript CODE 3 4} {Markdown DOCS 1 0}]"; got != want {
			t.Fatalf("languages %s, want %s", got, want)
		}
		// A second read answers the stored count, byte for byte.
		_, second := f.get(t, repo+"/loc")
		if second != first {
			t.Fatalf("second read differs:\n%s\n%s", first, second)
		}
		if _, err := f.Deps.Queries().FindLoc(context.Background(), storeKey(s.id, body.CommitSHA)); err != nil {
			t.Fatalf("not stored: %v", err)
		}
		f.wantError(t, repo+"/loc?rev=no-such-branch", 404, "no-such-rev")
		f.wantError(t, repo+"/loc?rev=-not-a-rev", 400, "")
	})
}

func blobID(data []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return fmt.Sprintf("%x", h.Sum(nil))
}

func TestAnAnonymousCallerIsRefusedTheContentReadsButNotTheCatalogue(t *testing.T) {
	f := start(t, nil)
	id := "00000000-0000-4000-8000-000000000001"
	for _, path := range []string{api + id, api + id + "/tags", api + id + "/tree", api + id + "/file?path=README.md",
		api + id + "/raw?path=logo.png", api + id + "/loc", "/githost/api/loc"} {
		if res, _ := f.Request(t, "GET", path, "", ""); res.StatusCode != 401 {
			t.Errorf("%s: %d, want 401", path, res.StatusCode)
		}
	}
	outsider := f.Idp.Mint(t, []string{"qits:git:external"}, nil)
	if res, _ := f.Request(t, "GET", api+id, outsider, ""); res.StatusCode != 403 {
		t.Errorf("a role the policy does not name: %d, want 403", res.StatusCode)
	}
	if res, _ := f.Request(t, "GET", "/githost/api/repositories", "", ""); res.StatusCode != 200 {
		t.Errorf("catalogue: %d, want 200", res.StatusCode)
	}
}

func TestTheCatalogueListsEveryRepositoryWithItsProtection(t *testing.T) {
	f := start(t, nil)
	a, b := "00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000001"
	f.create(t, a)
	f.create(t, b)
	if _, err := f.Deps.DB.Exec(context.Background(),
		"insert into repository_protection (repository_id, protect_default_branch, updated_at) values ($1, true, now())", a); err != nil {
		t.Fatal(err)
	}
	res, body := f.Request(t, "GET", "/githost/api/repositories", "", "")
	want := `{"repositories":[{"id":"` + b + `","protectDefaultBranch":false},{"id":"` + a + `","protectDefaultBranch":true}]}` + "\n"
	if res.StatusCode != 200 || body != want || res.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("%d %s", res.StatusCode, body)
	}

	// The platform switch is the answer where there is no override.
	f2 := start(t, func(c *config.Config) { c.ProtectDefaultBranch = true })
	f2.create(t, b)
	if _, body := f2.Request(t, "GET", "/githost/api/repositories", "", ""); !strings.Contains(body, `"protectDefaultBranch":true`) {
		t.Fatalf("switch: %s", body)
	}

	// Nothing on disk is an empty list, not null.
	f3 := start(t, nil)
	if _, body := f3.Request(t, "GET", "/githost/api/repositories", "", ""); body != `{"repositories":[]}`+"\n" {
		t.Fatalf("empty: %s", body)
	}
}

func TestACatalogueReadThatFailsIsA500(t *testing.T) {
	f := start(t, nil)
	id := "00000000-0000-4000-8000-000000000001"
	f.create(t, id)
	f.pushToDisk(t, f.worktree(t), id, map[string]string{"App.java": "a\n"})
	f.Deps.DB = brokenDB{}
	if res, _ := f.Request(t, "GET", "/githost/api/repositories", "", ""); res.StatusCode != 500 {
		t.Fatalf("overrides: %d, want 500", res.StatusCode)
	}
	if res, body := f.get(t, "/githost/api/loc"); res.StatusCode != 500 {
		t.Fatalf("loc list: %d %s, want 500", res.StatusCode, body)
	}

	g := start(t, nil)
	g.Deps.Repos.Root = filepath.Join(t.TempDir(), "gone")
	if res, _ := g.Request(t, "GET", "/githost/api/repositories", "", ""); res.StatusCode != 500 {
		t.Fatalf("enumeration: %d, want 500", res.StatusCode)
	}
	if res, _ := g.get(t, "/githost/api/loc"); res.StatusCode != 500 {
		t.Fatalf("loc list enumeration: %d, want 500", res.StatusCode)
	}
}

func TestPerRepositoryLocCountsEvenWhenTheStoreIsDown(t *testing.T) {
	f := start(t, nil)
	id := "00000000-0000-4000-8000-000000000001"
	f.create(t, id)
	w := f.worktree(t)
	w.write(t, "App.java", []byte("a\nb\n"))
	w.commit(t, "", "seed")
	w.git(t, "", "push", "-q", f.Deps.Repos.Path(id), "main") // straight to disk: nothing counts it
	f.Deps.DB = brokenDB{}
	res, body := f.get(t, api+id+"/loc")
	if res.StatusCode != 200 || !strings.Contains(body, `"mainLines":2`) {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
}
