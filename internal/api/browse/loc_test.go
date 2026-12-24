package browse_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// brokenDB is a database whose connection is gone and stays gone.
type brokenDB struct{}

var errGone = errors.New("connection pool severed")

func (brokenDB) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errGone
}
func (brokenDB) Query(context.Context, string, ...any) (pgx.Rows, error) { return nil, errGone }
func (brokenDB) QueryRow(context.Context, string, ...any) pgx.Row        { return brokenRow{} }
func (brokenDB) Begin(context.Context) (pgx.Tx, error)                   { return nil, errGone }

type brokenRow struct{}

func (brokenRow) Scan(...any) error { return errGone }

func storeKey(id, sha string) store.FindLocParams {
	return store.FindLocParams{RepositoryID: id, CommitSha: sha}
}

type locList struct {
	Entries []struct {
		RepositoryID string  `json:"repositoryId"`
		CommitSHA    *string `json:"commitSha"`
		Status       string  `json:"status"`
		Languages    []struct {
			Language  string `json:"language"`
			MainLines int64  `json:"mainLines"`
		} `json:"languages"`
	} `json:"entries"`
}

func (f *fixture) locList(t *testing.T, query string) locList {
	t.Helper()
	res, body := f.get(t, "/githost/api/loc"+query)
	if res.StatusCode != 200 {
		t.Fatalf("loc list: %d %s", res.StatusCode, body)
	}
	var out locList
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// pushToDisk commits files and pushes them straight to the bare repository,
// past the service, so no push event counts them.
func (f *fixture) pushToDisk(t *testing.T, w *worktree, id string, files map[string]string) string {
	t.Helper()
	for path, content := range files {
		w.write(t, path, []byte(content))
	}
	sha := w.commit(t, "", "files")
	w.git(t, "", "push", "-q", f.Deps.Repos.Path(id), "main")
	return sha
}

// await reads the list until the entry is COUNTED, for up to ten seconds.
func (f *fixture) awaitCounted(t *testing.T, id string) locList {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		l := f.locList(t, "?repositoryId="+id)
		if len(l.Entries) == 1 && l.Entries[0].Status == "COUNTED" {
			return l
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s was never counted", id)
	return locList{}
}

func TestTheLocList(t *testing.T) {
	f := start(t, nil)
	pending := "00000000-0000-4000-8000-000000000001"
	older := "00000000-0000-4000-8000-000000000002"
	empty := "00000000-0000-4000-8000-000000000003"
	unknown := "00000000-0000-4000-8000-0000000000ff"
	for _, id := range []string{pending, older, empty} {
		f.create(t, id)
	}
	tip := f.pushToDisk(t, f.worktree(t), pending, map[string]string{"App.java": "a\nb\nc\n"})

	w := f.worktree(t)
	f.pushToDisk(t, w, older, map[string]string{"App.java": "a\nb\nc\n", "web/a.ts": "a\n"})
	// Count the older commit through the per-repository read, then move the tip on.
	if res, body := f.get(t, api+older+"/loc"); res.StatusCode != 200 {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	olderSHA := w.git(t, "", "rev-parse", "HEAD")
	olderTip := f.pushToDisk(t, w, older, map[string]string{"web/a.ts": "a\nb\nc\nd\ne\n"})

	t.Run("an uncounted repository is pending and the call queues it", func(t *testing.T) {
		l := f.locList(t, "?repositoryId="+pending)
		if len(l.Entries) != 1 || l.Entries[0].Status != "PENDING" || *l.Entries[0].CommitSHA != tip || l.Entries[0].Languages == nil || len(l.Entries[0].Languages) != 0 {
			t.Fatalf("got %+v", l)
		}
		l = f.awaitCounted(t, pending)
		if *l.Entries[0].CommitSHA != tip || l.Entries[0].Languages[0].Language != "Java" || l.Entries[0].Languages[0].MainLines != 3 {
			t.Fatalf("got %+v", l)
		}
	})

	t.Run("a tip not counted yet answers the newest older count as stale", func(t *testing.T) {
		l := f.locList(t, "?repositoryId="+older)
		e := l.Entries[0]
		if e.Status != "STALE" || *e.CommitSHA != olderSHA || e.Languages[0].Language != "Java" {
			t.Fatalf("got %+v", l)
		}
		l = f.awaitCounted(t, older)
		e = l.Entries[0]
		if *e.CommitSHA != olderTip || e.Languages[0].Language != "TypeScript" || e.Languages[0].MainLines != 5 {
			t.Fatalf("got %+v", l)
		}
	})

	t.Run("a repository with no commit is empty", func(t *testing.T) {
		res, body := f.get(t, "/githost/api/loc?repositoryId="+empty)
		want := `{"entries":[{"repositoryId":"` + empty + `","repository":null,"projectSlug":null,"commitSha":null,"status":"EMPTY","languages":[]}]}` + "\n"
		if res.StatusCode != 200 || body != want {
			t.Fatalf("%d %s", res.StatusCode, body)
		}
	})

	t.Run("unfiltered, every repository is listed sorted by id", func(t *testing.T) {
		l := f.locList(t, "")
		var ids []string
		for _, e := range l.Entries {
			ids = append(ids, e.RepositoryID)
		}
		if strings.Join(ids, ",") != strings.Join([]string{pending, older, empty}, ",") {
			t.Fatalf("ids %v", ids)
		}
	})

	t.Run("a named repository this host does not hold is left out", func(t *testing.T) {
		l := f.locList(t, "?repositoryId="+empty+"&repositoryId="+unknown)
		if len(l.Entries) != 1 || l.Entries[0].RepositoryID != empty {
			t.Fatalf("got %+v", l)
		}
	})

	t.Run("an invalid repository id is a bad request", func(t *testing.T) {
		f.wantError(t, "/githost/api/loc?repositoryId=..%2Fetc", 400, "")
		f.wantError(t, "/githost/api/loc?repositoryId=", 400, "")
	})
}

func TestAPushLeavesTheTipCountedWithoutAnyRead(t *testing.T) {
	f := start(t, nil)
	id := "00000000-0000-4000-8000-000000000001"
	f.create(t, id)
	w := f.worktree(t)
	w.write(t, "src/main/java/App.java", []byte(strings.Repeat("line\n", 3)))
	tip := w.commit(t, "", "seed")
	w.git(t, "", "push", "-q", f.URL+"/git/"+id, "main")

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		payload, err := f.Deps.Queries().FindLoc(context.Background(), storeKey(id, tip))
		if err == nil {
			if !strings.Contains(payload, `"language":"Java"`) || !strings.Contains(payload, `"mainLines":3`) {
				t.Fatalf("payload %s", payload)
			}
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("the push left no count for %s", tip)
}

func TestTheStoreKeepsTwentyCountsPerRepository(t *testing.T) {
	f := start(t, nil)
	id := "00000000-0000-4000-8000-000000000001"
	f.create(t, id)
	w := f.worktree(t)
	var shas []string
	for i := 0; i < 22; i++ {
		shas = append(shas, f.pushToDisk(t, w, id, map[string]string{"n.md": strings.Repeat("x\n", i+1)}))
		if res, body := f.get(t, api+id+"/loc?rev="+shas[i]); res.StatusCode != 200 {
			t.Fatalf("%d %s", res.StatusCode, body)
		}
	}
	var n int
	if err := f.Deps.DB.QueryRow(context.Background(), "select count(*) from repository_loc where repository_id = $1", id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 20 {
		t.Fatalf("%d rows, want 20", n)
	}
	if _, err := f.Deps.Queries().FindLoc(context.Background(), storeKey(id, shas[21])); err != nil {
		t.Fatalf("the newest count is gone: %v", err)
	}
}

// The list is asked for by name too. Two projects have a repository of one
// name: its project tells them apart, in the question and in the answer.
func TestTheLocListByName(t *testing.T) {
	f := start(t, nil)
	const (
		app, far, lib, bare, old = "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002",
			"00000000-0000-4000-8000-000000000003", "00000000-0000-4000-8000-000000000004", "r-old"
		qits, other = "00000000-0000-4000-8000-0000000000a1", "00000000-0000-4000-8000-0000000000a2"
	)
	rows := &repositories.Rows{DB: f.Deps.DB}
	for _, r := range []struct{ id, project, slug, name string }{
		{app, qits, "qits", "app"}, {far, other, "other", "app"}, {lib, qits, "qits", "archived_lib"}, {bare, "", "", ""}, {old, "", "", ""},
	} {
		f.create(t, r.id)
		if r.name == "" {
			continue
		}
		if _, err := rows.Upsert(t.Context(), r.id, repositories.Input{ProjectID: r.project, ProjectSlug: r.slug, Name: &r.name,
			Names: []string{r.name}, NamesRevision: 1}); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := f.Deps.Names.Apply(t.Context(), bare, qits, "qits", []string{"new-app"}, 1); err != nil {
		t.Fatal(err)
	}
	entry := func(id, name, project string) string {
		return `{"repositoryId":"` + id + `","repository":` + name + `,"projectSlug":` + project + `,"commitSha":null,"status":"EMPTY","languages":[]}`
	}
	ofApp, ofFar, ofLib := entry(app, `"app"`, `"qits"`), entry(far, `"app"`, `"other"`), entry(lib, `"archived_lib"`, `"qits"`)
	ofBare, ofOld := entry(bare, "null", "null"), entry(old, "null", "null")
	for _, c := range []struct{ query, want string }{
		{"", ofApp + "," + ofFar + "," + ofLib + "," + ofBare + "," + ofOld},
		{"?repositoryId=app&project=qits", ofApp},
		{"?repositoryId=app&project=" + other, ofFar},
		{"?repositoryId=archived_lib&repositoryId=" + far, ofFar + "," + ofLib},
		{"?project=qits", ofApp + "," + ofLib + "," + ofBare},
		{"?repositoryId=" + app + "&project=other", ""},
		{"?repositoryId=nobody", ""},
		{"?repositoryId=" + old, ofOld},
	} {
		if res, body := f.get(t, "/githost/api/loc"+c.query); res.StatusCode != 200 || body != `{"entries":[`+c.want+"]}\n" {
			t.Errorf("%s: %d %s", c.query, res.StatusCode, body)
		}
	}
	f.wantError(t, "/githost/api/loc?repositoryId=app", 409, "ambiguous-repository")
	f.wantError(t, "/githost/api/loc?project=nobody", 404, "no-such-project")
	f.wantError(t, "/githost/api/loc?repositoryId=app&project=nobody", 404, "no-such-project")

	// An id that is no UUID and cannot be read keeps its row, marked.
	defer testkit.Unreadable(t, f.Deps.Repos, old)()
	if l := f.locList(t, "?repositoryId="+old); len(l.Entries) != 1 || l.Entries[0].Status != "UNREADABLE" {
		t.Errorf("unreadable: %+v", l)
	}
}
