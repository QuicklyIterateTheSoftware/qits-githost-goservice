package catalog_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/catalog"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/records"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-githost-goservice/internal/wrapper"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	project   = "0190a5b0-0000-7000-8000-0000000000aa"
	slug      = "qits"
	wrapperID = "0190a5b0-0000-7000-8000-00000000000w"
	ciID      = "0190a5b0-0000-7000-8000-0000000000c1"
	forge     = "https://forge.test/org/qits-qits.git"
	ciPath    = "components/qits-ci/qits-ci-service"
	base      = "/githost/api/projects/" + project + "/repositories"
)

var errDown = errors.New("injected: the database is down")

// breakable is the database with the statements whose sql contains broken
// made to fail ("begin" fails every transaction).
type breakable struct {
	app.DB
	broken atomic.Value
}

func (b *breakable) fails(sql string) bool {
	s, _ := b.broken.Load().(string)
	return s != "" && strings.Contains(sql, s)
}

func (b *breakable) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if b.fails(sql) {
		return pgconn.CommandTag{}, errDown
	}
	return b.DB.Exec(ctx, sql, args...)
}

func (b *breakable) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if b.fails(sql) {
		return nil, errDown
	}
	return b.DB.Query(ctx, sql, args...)
}

func (b *breakable) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if b.fails(sql) {
		return downRow{}
	}
	return b.DB.QueryRow(ctx, sql, args...)
}

func (b *breakable) Begin(ctx context.Context) (pgx.Tx, error) {
	if b.fails("begin") {
		return nil, errDown
	}
	return b.DB.Begin(ctx)
}

type downRow struct{}

func (downRow) Scan(...any) error { return errDown }

type kit struct {
	env                                            *testkit.Env
	db                                             *breakable
	releases                                       *testkit.Releases
	admin, system, agent, deskAdmin, desk, outside string
}

type options struct {
	twins catalog.Twins
	// noReleases starts the service without the address of qits-release.
	noReleases bool
}

func start(t *testing.T, o options) *kit {
	k := &kit{releases: testkit.NewReleases(t)}
	register := func(mux app.Mux, d *app.Deps) {
		k.db = &breakable{DB: d.DB}
		d.DB = k.db
		d.Names = &names.Index{DB: k.db}
		records.Register(mux, d)
		if o.twins == nil {
			catalog.Register(mux, d)
		} else {
			catalog.RegisterWith(o.twins)(mux, d)
		}
	}
	k.env = testkit.Start(t, testkit.Options{Routes: []server.Routes{register}, Config: func(c *config.Config) {
		if !o.noReleases {
			c.ReleaseURL = k.releases.URL
		}
	}})
	mint := func(roles []string, claims map[string]any) string { return k.env.Idp.Mint(t, roles, claims) }
	k.admin = mint([]string{"qits:admin"}, nil)
	k.system = mint([]string{"qits:system"}, nil)
	k.agent = mint([]string{"qits:agent"}, nil)
	k.deskAdmin = mint([]string{"qits:desk-admin"}, nil)
	k.desk = mint([]string{"qits:desk", "qits:desk-admin", "qits:agent"}, map[string]any{"project": project})
	k.outside = mint([]string{"qits:desk", "qits:desk-admin", "qits:agent"}, map[string]any{"project": "another"})
	return k
}

func (k *kit) call(t *testing.T, method, path, bearer, body string, want int) string {
	t.Helper()
	res, raw := k.env.Request(t, method, path, bearer, body)
	if res.StatusCode != want {
		t.Fatalf("%s %s: %d, want %d: %s", method, path, res.StatusCode, want, raw)
	}
	return raw
}

// refused calls and checks the error code too.
func (k *kit) refused(t *testing.T, method, path, bearer, body string, want int, code string) string {
	t.Helper()
	raw := k.call(t, method, path, bearer, body, want)
	var e struct{ Error string }
	_ = json.Unmarshal([]byte(raw), &e)
	if e.Error != code {
		t.Fatalf("%s %s: error %q, want %q: %s", method, path, e.Error, code, raw)
	}
	return raw
}

func (k *kit) rows() *repositories.Rows {
	return &repositories.Rows{DB: k.env.Deps.DB, PublicURL: testkit.PublicURL}
}

func (k *kit) repo(t *testing.T, id string) *gitrepo.Repo {
	t.Helper()
	r := testkit.Repo(t, k.env.Deps.Repos, id)
	if r == nil {
		t.Fatalf("no repository %s", id)
	}
	return r
}

func ptr(s string) *string { return &s }

// row writes a repository row of the project answering to name.
func (k *kit) row(t *testing.T, id, name string, archetype *string) {
	t.Helper()
	in := repositories.Input{ProjectID: project, ProjectSlug: slug, Name: ptr(name), MainBranch: ptr("main"), Archetype: archetype,
		Names: []string{name}, NamesRevision: 1}
	if _, err := k.rows().Upsert(context.Background(), id, in); err != nil {
		t.Fatal(err)
	}
}

// bare makes a repository with one commit of files on main.
func (k *kit) bare(t *testing.T, id string, files map[string]string) string {
	t.Helper()
	r, err := k.env.Deps.Repos.Create(context.Background(), id, "main")
	if err != nil {
		t.Fatal(err)
	}
	c := testkit.Commit(t, r, "", testkit.Text(files), nil, "chore(platform): seed\n")
	testkit.SetRef(t, r, "refs/heads/main", c)
	return c
}

const ciGitmodules = "[submodule \"qits-ci-service\"]\n\tpath = " + ciPath + "\n\turl = ../qits-ci-service.git\n\tbranch = main\n\tignore = all\n\tupdate = merge\n"

// fixture is project qits: its wrapper, backed up to forge, declaring
// qits-ci-service, which states DAEMON in its own configuration.
func (k *kit) fixture(t *testing.T) (ciHead string) {
	t.Helper()
	ciHead = k.bare(t, ciID, map[string]string{"README.md": "# ci\n", wrapper.ConfigPath: "repository:\n  archetype: DAEMON\n"})
	k.row(t, ciID, "qits-ci-service", ptr("SERVICE"))
	k.wrapperWith(t, ciGitmodules, map[string]string{ciPath: ciHead})
	return ciHead
}

// wrapperWith makes the wrapper with .gitmodules content and gitlinks.
func (k *kit) wrapperWith(t *testing.T, content string, links map[string]string) {
	t.Helper()
	r, err := k.env.Deps.Repos.Create(context.Background(), wrapperID, "main")
	if err != nil {
		t.Fatal(err)
	}
	c := testkit.Commit(t, r, "", testkit.Text(map[string]string{wrapper.GitmodulesPath: content}), links, "chore(platform): start\n")
	testkit.SetRef(t, r, "refs/heads/main", c)
	in := repositories.Input{ProjectID: project, ProjectSlug: slug, Name: ptr("qits-qits"), MainBranch: ptr("main"),
		Archetype: ptr("PROJECT"), BackupURL: ptr(forge), Names: []string{"qits-qits"}, NamesRevision: 1}
	if _, err := k.rows().Upsert(context.Background(), wrapperID, in); err != nil {
		t.Fatal(err)
	}
}

// setGitmodules commits content as the wrapper's .gitmodules on main.
func (k *kit) setGitmodules(t *testing.T, content string) {
	t.Helper()
	r := k.repo(t, wrapperID)
	tip, _ := wrapper.Tip(context.Background(), r, "main")
	testkit.SetRef(t, r, "refs/heads/main", testkit.Commit(t, r, tip, testkit.Text(map[string]string{wrapper.GitmodulesPath: content}), nil, "chore(platform): edit\n"))
}

// commitOn commits files and gitlinks on top of repository
// id's main.
func (k *kit) commitOn(t *testing.T, id string, files, links map[string]string) {
	t.Helper()
	r := k.repo(t, id)
	testkit.SetRef(t, r, "refs/heads/main", testkit.Commit(t, r, k.tip(t, id), testkit.Text(files), links, "chore(platform): edit\n"))
}

func (k *kit) gitmodules(t *testing.T) string {
	t.Helper()
	content, _, err := wrapper.Gitmodules(context.Background(), k.repo(t, wrapperID), "main")
	if err != nil {
		t.Fatal(err)
	}
	return content
}

func (k *kit) tip(t *testing.T, id string) string {
	t.Helper()
	tip, err := wrapper.Tip(context.Background(), k.repo(t, id), "main")
	if err != nil {
		t.Fatal(err)
	}
	return tip
}

func (k *kit) gitlink(t *testing.T, path string) string {
	t.Helper()
	link, err := wrapper.GitlinkAt(context.Background(), k.repo(t, wrapperID), k.tip(t, wrapperID), path)
	if err != nil {
		t.Fatal(err)
	}
	return link
}

func (k *kit) subject(t *testing.T, id string) string {
	t.Helper()
	out, err := k.repo(t, id).Run(context.Background(), nil, "log", "-1", "--format=%s", "main")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// lock makes the wrapper's main a ref git cannot update.
func (k *kit) lock(t *testing.T) func() {
	t.Helper()
	lock := filepath.Join(k.repo(t, wrapperID).Dir, "refs", "heads", "main.lock")
	if err := os.WriteFile(lock, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return func() { _ = os.Remove(lock) }
}

func (k *kit) get(t *testing.T, id string) repositories.Repository {
	t.Helper()
	r, err := k.rows().Get(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func decode[T any](t *testing.T, raw string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return v
}
