package tagsgc_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-githost-goservice/internal/backup"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/forge"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/tagsgc"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	secret  = "s3cr3t-forge-token-91"
	project = "0190a5b0-0000-7000-8000-0000000000aa"
	wrapID  = "0190a5b0-0000-7000-8000-0000000000a1"
	libID   = "0190a5b0-0000-7000-8000-0000000000b1"
	coreID  = "0190a5b0-0000-7000-8000-0000000000c1"
)

// now is after every seeded commit (2026-01-01) by far.
var now = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

var errDown = errors.New("injected: the database is down")

type breakable struct {
	repositories.DB
	broken atomic.Bool
}

func (b *breakable) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if b.broken.Load() {
		return nil, errDown
	}
	return b.DB.Query(ctx, sql, args...)
}

func (b *breakable) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return b.DB.Exec(ctx, sql, args...)
}

type fx struct {
	c      *tagsgc.Collector
	db     *breakable
	rows   *repositories.Rows
	repos  *gitrepo.Store
	forge  *testkit.Forge
	git    *forge.Git
	bus    *testkit.Bus
	log    *bytes.Buffer
	lib    *gitrepo.Repo
	core   *gitrepo.Repo
	twin   *gitrepo.Repo
	paused atomic.Bool
	sha    map[string]string
}

// setup is three repositories:
//
//	wrapper   main pins lib's L3 as a gitlink
//	lib       2026.101.1 at L1 (nothing keeps it), 2026.102.1 at L2 (pinned),
//	          2026.103.1 at L3 (the wrapper pins it), 2026.104.1 on a side
//	          commit (in flight), 2026.105.1 annotated an hour ago (young),
//	          2026.106.1 and 2026.107.1 (the newest two), v1.0.0 (not a release)
//	core      2026.200.1 (nothing keeps it), 2026.201.1 (lib's L3 pins it),
//	          2026.208.1 and 2026.209.1 (the newest two)
//
// lib's twin holds lib's tags, 2026.901.1 (twin only, nothing keeps it) and
// 2026.902.1 (twin only, pinned).
func setup(t *testing.T) *fx {
	t.Helper()
	ctx := context.Background()
	data := t.TempDir()
	repos, err := gitrepo.NewStore(filepath.Join(data, "repositories"), "git")
	if err != nil {
		t.Fatal(err)
	}
	f := &fx{db: &breakable{DB: testkit.Database(t)}, repos: repos, log: &bytes.Buffer{}, bus: &testkit.Bus{}, sha: map[string]string{}}
	f.rows = &repositories.Rows{DB: f.db}
	f.forge = testkit.StartForge(t, "bot", secret)
	twinURL := f.forge.Create(t, "org/lib.git")
	f.twin = f.forge.Repo(t, "org/lib.git")
	f.git = &forge.Git{Bin: "git", Credentials: filepath.Join(data, "credentials", "git-credentials"), Protocols: "http"}
	if err := f.git.Prepare(); err != nil {
		t.Fatal(err)
	}
	line := strings.Replace(f.forge.URL, "http://", "http://bot:"+secret+"@", 1) + "\n"
	if err := os.WriteFile(f.git.Credentials, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}

	f.core = f.bare(t, coreID)
	c := ""
	for _, n := range []string{"C0", "C1", "C8", "C9"} {
		c = testkit.Commit(t, f.core, c, testkit.Text(map[string]string{"core.txt": n + "\n"}), nil, "feat(qits-1): "+n+"\n")
		f.sha[n] = c
	}
	testkit.SetRef(t, f.core, "refs/heads/main", c)
	for tag, n := range map[string]string{"2026.200.1": "C0", "2026.201.1": "C1", "2026.208.1": "C8", "2026.209.1": "C9"} {
		testkit.SetRef(t, f.core, "refs/tags/"+tag, f.sha[n])
	}

	f.lib = f.bare(t, libID)
	l := ""
	for _, n := range []string{"L1", "L2", "L3", "L5", "L6", "L7"} {
		var links map[string]string
		if n == "L3" {
			links = map[string]string{"core": f.sha["C1"]}
		}
		l = testkit.Commit(t, f.lib, l, testkit.Text(map[string]string{"lib.txt": n + "\n"}), links, "feat(qits-1): "+n+"\n")
		f.sha[n] = l
	}
	f.sha["L4"] = testkit.Commit(t, f.lib, f.sha["L3"], testkit.Text(map[string]string{"side.txt": "L4\n"}), nil, "feat(qits-1): L4\n")
	testkit.SetRef(t, f.lib, "refs/heads/main", l)
	for tag, n := range map[string]string{"2026.101.1": "L1", "2026.102.1": "L2", "2026.103.1": "L3", "2026.104.1": "L4",
		"2026.106.1": "L6", "2026.107.1": "L7", "v1.0.0": "L1"} {
		testkit.SetRef(t, f.lib, "refs/tags/"+tag, f.sha[n])
	}
	young := []string{"GIT_COMMITTER_NAME=qits", "GIT_COMMITTER_EMAIL=qits@local", "GIT_COMMITTER_DATE=" + now.Add(-time.Hour).Format(time.RFC3339)}
	if out, err := f.lib.RunEnv(ctx, young, nil, "tag", "-a", "-m", "young", "--", "2026.105.1", f.sha["L5"]); err != nil {
		t.Fatalf("%s %v", out, err)
	}

	w := f.bare(t, wrapID)
	wm := testkit.Commit(t, w, "", testkit.Text(map[string]string{".gitmodules": "[submodule \"lib\"]\n\tpath = lib\n\turl = ../lib.git\n"}),
		map[string]string{"lib": f.sha["L3"]}, "chore(platform): start\n")
	testkit.SetRef(t, w, "refs/heads/main", wm)

	f.row(t, wrapID, "qits-qits", "", "main")
	f.row(t, libID, "lib", twinURL, "")
	f.row(t, coreID, "core", "", "main")

	// The twin: lib's branches and tags, and two tags only it holds.
	if out, err := f.git.Run(ctx, f.lib.Dir, "push", "--end-of-options", twinURL, "refs/heads/main:refs/heads/main", "refs/tags/*:refs/tags/*",
		f.sha["L1"]+":refs/tags/2026.901.1", f.sha["L2"]+":refs/tags/2026.902.1"); err != nil {
		t.Fatalf("%s %v", out, err)
	}

	f.c = &tagsgc.Collector{Rows: f.rows, Repos: repos, Git: f.git,
		Backups:   &backup.Service{Rows: f.rows, Repos: repos, Git: f.git},
		Announcer: &events.Announcer{Bus: f.bus}, KeepNewest: 2, MinAge: 24 * time.Hour,
		Now: func() time.Time { return now }, Paused: f.paused.Load, Log: slog.New(slog.NewTextHandler(f.log, nil))}
	return f
}

func (f *fx) bare(t *testing.T, id string) *gitrepo.Repo {
	t.Helper()
	r, err := f.repos.Create(context.Background(), id, "main")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func ptr(s string) *string { return &s }

func (f *fx) row(t *testing.T, id, name, twin, main string) {
	t.Helper()
	in := repositories.Input{ProjectID: project, ProjectSlug: "qits", Name: ptr(name), Names: []string{name}, NamesRevision: 1}
	if twin != "" {
		in.BackupURL = &twin
	}
	if main != "" {
		in.MainBranch = &main
	}
	if _, err := f.rows.Upsert(context.Background(), id, in); err != nil {
		t.Fatal(err)
	}
}

// pinned is what the five pin sources name.
var pinned = map[string]bool{"2026.102.1": true, "2026.902.1": true}

func tags(t *testing.T, r *gitrepo.Repo) []string {
	t.Helper()
	out, err := r.Run(context.Background(), nil, "for-each-ref", "--format=%(refname:strip=2)", "refs/tags")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Fields(string(out))
	sort.Strings(got)
	return got
}

// objects is every object the repository holds, by id, loose or packed.
// Not `count-objects -v`: its sizes are disk usage, which the filesystem
// settles after the write and so drifts between two reads of an unchanged
// store (qits-3885).
func objects(t *testing.T, r *gitrepo.Repo) []string {
	t.Helper()
	out, err := r.Run(context.Background(), nil, "cat-file", "--batch-all-objects", "--batch-check=%(objectname)")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(out))
}

// swept is in the rows' order (by name), each repository's oldest first.
var swept = []tagsgc.DeletedTag{
	{Repository: "core", Tag: "2026.200.1", Host: true},
	{Repository: "lib", Tag: "2026.101.1", Host: true, Twin: true},
	{Repository: "lib", Tag: "2026.901.1", Twin: true},
}

// A dry run judges each protected class and deletes nothing.
func TestADryRunJudgesAndDeletesNothing(t *testing.T) {
	f := setup(t)
	libTags, twinTags := tags(t, f.lib), tags(t, f.twin)
	rep, err := f.c.Collect(context.Background(), pinned, true)
	if err != nil {
		t.Fatal(err)
	}
	want := tagsgc.Report{DryRun: true, Repositories: 3, Examined: 13, Deleted: swept,
		Kept: tagsgc.KeptTags{Newest: 4, PinnedVersion: 2, Gitlink: 2, InFlight: 1, Young: 1}, Errors: []string{}}
	if !reflect.DeepEqual(rep, want) {
		t.Fatalf("%+v", rep)
	}
	if !reflect.DeepEqual(tags(t, f.lib), libTags) || !reflect.DeepEqual(tags(t, f.twin), twinTags) || len(f.bus.Take()) != 0 {
		t.Fatal("a dry run deleted")
	}
	if !strings.Contains(f.log.String(), "tag collection (dry run)") {
		t.Fatal(f.log.String())
	}
}

// A collection deletes on the host and on the twin, announces each host
// deletion, and leaves the object store as it was.
func TestACollectionDeletesHereAndOnTheTwin(t *testing.T) {
	f := setup(t)
	before := objects(t, f.lib)
	rep, err := f.c.Collect(context.Background(), pinned, false)
	if err != nil || rep.DryRun || !reflect.DeepEqual(rep.Deleted, swept) || len(rep.Errors) != 0 {
		t.Fatalf("%+v %v", rep, err)
	}
	if got := tags(t, f.lib); !reflect.DeepEqual(got, []string{"2026.102.1", "2026.103.1", "2026.104.1", "2026.105.1", "2026.106.1", "2026.107.1", "v1.0.0"}) {
		t.Fatal(got)
	}
	if got := tags(t, f.core); !reflect.DeepEqual(got, []string{"2026.201.1", "2026.208.1", "2026.209.1"}) {
		t.Fatal(got)
	}
	if got := tags(t, f.twin); !reflect.DeepEqual(got, []string{"2026.102.1", "2026.103.1", "2026.104.1", "2026.105.1", "2026.106.1", "2026.107.1", "2026.902.1", "v1.0.0"}) {
		t.Fatal(got)
	}
	if got := objects(t, f.lib); len(before) == 0 || !reflect.DeepEqual(got, before) {
		t.Fatalf("the object store changed: %d objects before, %d after", len(before), len(got))
	}
	var deleted []string
	for _, e := range f.bus.Take() {
		if e.Name == events.DeleteTag {
			deleted = append(deleted, e.Name)
		}
	}
	if len(deleted) != 2 {
		t.Fatalf("announced %v", deleted)
	}
	// Again: nothing left to go.
	rep, err = f.c.Collect(context.Background(), pinned, false)
	if err != nil || len(rep.Deleted) != 0 || len(rep.Errors) != 0 {
		t.Fatalf("%+v %v", rep, err)
	}
}

// While the follow runs only a dry run runs.
func TestPausedWhileTheFollowRuns(t *testing.T) {
	f := setup(t)
	f.paused.Store(true)
	if _, err := f.c.Collect(context.Background(), pinned, false); !errors.Is(err, tagsgc.ErrPaused) {
		t.Fatal(err)
	}
	if rep, err := f.c.Collect(context.Background(), pinned, true); err != nil || len(rep.Deleted) != 3 {
		t.Fatalf("%+v %v", rep, err)
	}
	if len(tags(t, f.lib)) != 8 {
		t.Fatal("deleted while paused")
	}
}

func TestADatabaseFault(t *testing.T) {
	f := setup(t)
	f.db.broken.Store(true)
	if _, err := f.c.Collect(context.Background(), pinned, false); !errors.Is(err, errDown) {
		t.Fatal(err)
	}
}

// A repository that cannot be read sweeps nothing anywhere: its gitlinks
// may be what keeps a release elsewhere.
func TestAnUnreadableRepositorySweepsNothing(t *testing.T) {
	for name, spoil := range map[string]func(*testing.T, *fx){
		"no bare": func(t *testing.T, f *fx) {
			f.row(t, "0190a5b0-0000-7000-8000-0000000000d1", "gone", "", "")
		},
		"a main git does not take": func(t *testing.T, f *fx) { f.row(t, coreID, "core", "", "-x") },
		"a kept tag at a blob": func(t *testing.T, f *fx) {
			blob, err := f.core.Run(context.Background(), strings.NewReader("x"), "hash-object", "-w", "--stdin")
			if err != nil {
				t.Fatal(err)
			}
			testkit.SetRef(t, f.core, "refs/tags/2026.999.1", strings.TrimSpace(string(blob)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			spoil(t, f)
			rep, err := f.c.Collect(context.Background(), pinned, false)
			if err != nil || len(rep.Deleted) != 0 || len(rep.Errors) != 1 || !strings.Contains(rep.Errors[0], "nothing was swept anywhere") {
				t.Fatalf("%+v %v", rep, err)
			}
			if len(tags(t, f.lib)) != 8 || len(tags(t, f.twin)) != 10 {
				t.Fatal("swept")
			}
		})
	}
}

// Without a main nothing is merged: every release tag is in flight.
func TestNoMainKeepsEveryRelease(t *testing.T) {
	f := setup(t)
	if _, err := f.core.Run(context.Background(), nil, "update-ref", "-d", "refs/heads/main"); err != nil {
		t.Fatal(err)
	}
	rep, err := f.c.Collect(context.Background(), pinned, true)
	if err != nil || len(rep.Errors) != 0 || reflect.DeepEqual(rep.Deleted, swept) || len(rep.Deleted) != 2 {
		t.Fatalf("%+v %v", rep, err)
	}
}

// A tag ref git will not delete (its lock is held) stays, here and on the
// twin, and is said.
func TestALockedTagStays(t *testing.T) {
	f := setup(t)
	if err := os.WriteFile(filepath.Join(f.lib.Dir, "refs", "tags", "2026.101.1.lock"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := f.c.Collect(context.Background(), pinned, false)
	if err != nil || len(rep.Errors) != 1 || !strings.Contains(rep.Errors[0], "lib: the git host kept 1 of 1 tags") {
		t.Fatalf("%+v %v", rep, err)
	}
	want := []tagsgc.DeletedTag{{Repository: "core", Tag: "2026.200.1", Host: true}, {Repository: "lib", Tag: "2026.901.1", Twin: true}}
	if !reflect.DeepEqual(rep.Deleted, want) {
		t.Fatalf("%+v", rep.Deleted)
	}
	if !strings.Contains(strings.Join(tags(t, f.twin), " "), "2026.101.1") {
		t.Fatal("the twin lost a tag the host kept")
	}
}

// The twin down, its credential gone or its url one this host does not
// push to: the twin is not read, the host is still swept, no credential is
// said anywhere.
func TestATwinThatCannotBeRead(t *testing.T) {
	for name, spoil := range map[string]func(*testing.T, *fx){
		"down":          func(t *testing.T, f *fx) { f.forge.Close() },
		"no credential": func(t *testing.T, f *fx) { _ = os.Remove(f.git.Credentials) },
		"a url with a login": func(t *testing.T, f *fx) {
			f.row(t, libID, "lib", "http://bot:"+secret+"@example.test/org/lib.git", "")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			spoil(t, f)
			rep, err := f.c.Collect(context.Background(), pinned, false)
			if err != nil || len(rep.Errors) != 1 || !strings.Contains(rep.Errors[0], "lib: the backup twin could not be read") {
				t.Fatalf("%+v %v", rep, err)
			}
			want := []tagsgc.DeletedTag{{Repository: "core", Tag: "2026.200.1", Host: true}, {Repository: "lib", Tag: "2026.101.1", Host: true}}
			if !reflect.DeepEqual(rep.Deleted, want) {
				t.Fatalf("%+v", rep.Deleted)
			}
			raw, _ := json.Marshal(rep)
			if strings.Contains(string(raw), secret) || strings.Contains(f.log.String(), secret) {
				t.Fatal("the credential leaked")
			}
		})
	}
}

// A twin that refuses the deletes keeps its tags, and says so.
func TestATwinThatRefuses(t *testing.T) {
	f := setup(t)
	f.forge.Refuse(t, "org/lib.git")
	rep, err := f.c.Collect(context.Background(), pinned, false)
	if err != nil || len(rep.Errors) != 1 || !strings.Contains(rep.Errors[0], "lib: the backup twin kept 2 of 2 tags") {
		t.Fatalf("%+v %v", rep, err)
	}
	want := []tagsgc.DeletedTag{{Repository: "core", Tag: "2026.200.1", Host: true}, {Repository: "lib", Tag: "2026.101.1", Host: true}}
	if !reflect.DeepEqual(rep.Deleted, want) || len(tags(t, f.twin)) != 10 {
		t.Fatalf("%+v", rep.Deleted)
	}
	raw, _ := json.Marshal(rep)
	if strings.Contains(string(raw), secret) {
		t.Fatal("the credential leaked")
	}
}

// More than a push's worth of twin-only tags goes in batches.
func TestTwinDeletesGoInBatches(t *testing.T) {
	f := setup(t)
	var in strings.Builder
	for i := 0; i < 150; i++ {
		fmt.Fprintf(&in, "create refs/tags/2026.%d.1 %s\n", 300+i, f.sha["L1"])
	}
	if out, err := f.twin.Run(context.Background(), strings.NewReader(in.String()), "update-ref", "--stdin"); err != nil {
		t.Fatalf("%s %v", out, err)
	}
	rep, err := f.c.Collect(context.Background(), pinned, false)
	if err != nil || len(rep.Errors) != 0 || len(rep.Deleted) != 153 {
		t.Fatalf("%d %v %v", len(rep.Deleted), rep.Errors, err)
	}
	if got := tags(t, f.twin); len(got) != 8 {
		t.Fatal(got)
	}
}
