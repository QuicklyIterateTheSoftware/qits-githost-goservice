package backups_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/backups"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/backup"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	project = "0190a5b0-0000-7000-8000-0000000000aa"
	slug    = "qits"
	repoID  = "0190a5b0-0000-7000-8000-0000000000c1"
	other   = "0190a5b0-0000-7000-8000-0000000000c2"
	secret  = "s3cr3t-forge-token-api"
	base    = "/githost/api/repositories/" + repoID
)

var errDown = errors.New("injected: the database is down")

// breakable is the database with the statements whose sql contains broken
// made to fail.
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

type downRow struct{}

func (downRow) Scan(...any) error { return errDown }

type kit struct {
	env   *testkit.Env
	db    *breakable
	forge *testkit.Forge
	twin  string
	main  string

	admin, person, system, agent, desk, outsideDesk, deskAdmin string

	logs *lockedBuffer
}

// lockedBuffer is the service's log, kept for a test to read.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func start(t *testing.T) *kit {
	t.Helper()
	k := &kit{logs: &lockedBuffer{}}
	register := func(mux app.Mux, d *app.Deps) {
		d.Log = slog.New(slog.NewTextHandler(k.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		d.SignIn.Log = d.Log
		k.db = &breakable{DB: d.DB}
		d.DB = k.db
		d.Backups.Rows = &repositories.Rows{DB: k.db}
		backups.Register(mux, d)
	}
	k.env = testkit.Start(t, testkit.Options{Routes: []server.Routes{register}, Config: func(c *config.Config) {
		c.Backup.Enabled = true
	}})
	mint := func(roles []string, claims map[string]any) string { return k.env.Idp.Mint(t, roles, claims) }
	k.admin = mint([]string{"qits:admin"}, nil)
	k.person = mint([]string{"qits:admin"}, map[string]any{"credential_type": "cli", "preferred_username": "ada"})
	k.system = mint([]string{"qits:system"}, map[string]any{"preferred_username": "dev-qits-ci"})
	k.agent = mint([]string{"qits:agent"}, nil)
	k.deskAdmin = mint([]string{"qits:desk-admin"}, nil)
	desk := func(p string) string {
		return mint([]string{"qits:desk", "qits:agent"}, map[string]any{"context_kind": "desk-delivery", "project": p, "sub": "desk-" + p})
	}
	k.desk, k.outsideDesk = desk(project), desk("another")

	k.forge = testkit.StartForge(t, "bot", secret)
	k.twin = k.forge.Create(t, "org/qits-ci-service.git")
	line := strings.Replace(k.forge.URL, "http://", "http://bot:"+secret+"@", 1) + "\n"
	if err := os.WriteFile(k.env.Deps.Forge.Credentials, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r, err := k.env.Deps.Repos.Create(ctx, repoID, "main")
	if err != nil {
		t.Fatal(err)
	}
	k.main = testkit.Commit(t, r, "", testkit.Text(map[string]string{"README.md": "# ci\n"}), nil, "chore(platform): seed\n")
	testkit.SetRef(t, r, "refs/heads/main", k.main)
	rows := &repositories.Rows{DB: k.env.Deps.DB}
	for id, twin := range map[string]*string{repoID: &k.twin, other: nil} {
		in := repositories.Input{ProjectID: project, ProjectSlug: slug, Name: ptr("r-" + id[len(id)-2:]), MainBranch: ptr("main"),
			Names: []string{"r-" + id[len(id)-2:]}, NamesRevision: 1, BackupURL: twin}
		if _, err := rows.Upsert(ctx, id, in); err != nil {
			t.Fatal(err)
		}
	}
	return k
}

func ptr(s string) *string { return &s }

func (k *kit) call(t *testing.T, method, path, bearer, body string, want int) string {
	t.Helper()
	res, raw := k.env.Request(t, method, path, bearer, body)
	if res.StatusCode != want {
		t.Fatalf("%s %s: %d, want %d: %s", method, path, res.StatusCode, want, raw)
	}
	return raw
}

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

func (k *kit) twinMain(t *testing.T) string {
	t.Helper()
	sha, err := k.forge.Repo(t, "org/qits-ci-service.git").RefSHA(context.Background(), "refs/heads/main")
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

func (k *kit) lastBackup(t *testing.T) *repositories.LastBackup {
	t.Helper()
	rep, err := (&repositories.Rows{DB: k.env.Deps.DB}).Get(context.Background(), repoID)
	if err != nil {
		t.Fatal(err)
	}
	return rep.LastBackup
}

func TestBackupSyncQueuesABackup(t *testing.T) {
	k := start(t)
	raw := k.call(t, "POST", base+"/backup-sync", k.admin, "", http.StatusAccepted)
	if raw != `{"scheduled":true}`+"\n" {
		t.Fatal(raw)
	}
	k.env.Deps.Backups.Wait()
	if k.twinMain(t) != k.main || k.lastBackup(t).Outcome != apigen.RepositoryRowLastBackupOutcomeSucceeded.String() {
		t.Fatal("not backed up")
	}
	// A repository without a twin is accepted and does nothing.
	k.call(t, "POST", "/githost/api/repositories/"+other+"/backup-sync", k.system, "", http.StatusAccepted)
	k.refused(t, "POST", "/githost/api/repositories/0190a5b0-0000-7000-8000-00000000dead/backup-sync", k.admin, "", 404, "no-such-repository")
	k.refused(t, "POST", "/githost/api/repositories/x..y/backup-sync", k.admin, "", 400, "bad-request")
	for _, bearer := range []string{k.agent, k.deskAdmin, k.desk} {
		k.call(t, "POST", base+"/backup-sync", bearer, "", http.StatusForbidden)
	}
	k.call(t, "POST", base+"/backup-sync", "", "", http.StatusUnauthorized)
	k.db.broken.Store("from repository r")
	k.call(t, "POST", base+"/backup-sync", k.admin, "", http.StatusInternalServerError)
}

func TestProjectBackupSyncQueuesEveryTwin(t *testing.T) {
	k := start(t)
	for _, p := range []string{project, slug} {
		raw := k.call(t, "POST", "/githost/api/projects/"+p+"/repositories/backup-sync", k.admin, "", http.StatusAccepted)
		if raw != `{"scheduled":1}`+"\n" {
			t.Fatal(raw)
		}
	}
	k.env.Deps.Backups.Wait()
	if k.twinMain(t) != k.main {
		t.Fatal("not backed up")
	}
	k.refused(t, "POST", "/githost/api/projects/nope/repositories/backup-sync", k.admin, "", 404, "no-such-project")
	k.call(t, "POST", "/githost/api/projects/"+project+"/repositories/backup-sync", k.agent, "", http.StatusForbidden)
	k.db.broken.Store("backup_url is not null")
	k.call(t, "POST", "/githost/api/projects/"+project+"/repositories/backup-sync", k.admin, "", http.StatusInternalServerError)
	k.db.broken.Store("from project")
	k.call(t, "POST", "/githost/api/projects/"+project+"/repositories/backup-sync", k.admin, "", http.StatusInternalServerError)
}

func TestResetIsAPersonsOrTheDesksDecision(t *testing.T) {
	k := start(t)
	body := `{"reason":"the forge seeded a README"}`
	var r backup.Reset
	if err := json.Unmarshal([]byte(k.call(t, "POST", base+"/backup-reset", k.person, body, 200)), &r); err != nil ||
		r.DecidedBy != "ada" || r.Kind != apigen.RepositoryBackupResetKindFastForward.String() || r.PushedSha != k.main {
		t.Fatalf("%+v %v", r, err)
	}
	_ = json.Unmarshal([]byte(k.call(t, "POST", base+"/backup-reset", k.desk, body, 200)), &r)
	if r.DecidedBy != "desk-"+project {
		t.Fatalf("the desk is recorded by its subject: %+v", r)
	}
	_ = json.Unmarshal([]byte(k.call(t, "POST", base+"/backup-reset", k.system, body, 200)), &r)
	if r.DecidedBy != "dev-qits-ci" {
		t.Fatalf("%+v", r)
	}
	// An admin agent decides in every project, and is recorded by its id, no person's name (qits-5558).
	adminAgent := k.env.Idp.Mint(t, []string{"qits:agent", "qits:admin-agent"},
		map[string]any{"context_kind": "workspace-admin", "project": "another", "sub": "tok-1", "agent_id": "a-1"})
	_ = json.Unmarshal([]byte(k.call(t, "POST", base+"/backup-reset", adminAgent, body, 200)), &r)
	if r.DecidedBy != "agent:a-1" {
		t.Fatalf("%+v", r)
	}
	// An admin's bearer that is no person's CLI token, another project's
	// desk, and the roles qits-projects does not name, are refused.
	k.refused(t, "POST", base+"/backup-reset", k.admin, body, 403, "forbidden")
	if raw := k.refused(t, "POST", base+"/backup-reset", k.outsideDesk, body, 403, "forbidden"); !strings.Contains(raw, "platform's delivery desk") {
		t.Fatal(raw)
	}
	k.refused(t, "POST", base+"/backup-reset", k.deskAdmin, body, 403, "forbidden")
	// The repository's project is another than the platform's now: its own
	// desk decides nothing, the platform's decides here too (qits-5058).
	for _, sql := range []string{"update project set slug = 'names'", "insert into project (project_id, slug) values ('platform', 'qits')"} {
		if _, err := k.env.Deps.DB.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	k.refused(t, "POST", base+"/backup-reset", k.desk, body, 403, "forbidden")
	desk := map[string]any{"context_kind": "desk-delivery", "project": "platform", "sub": "desk-platform"}
	k.call(t, "POST", base+"/backup-reset", k.env.Idp.Mint(t, []string{"qits:agent"}, desk), body, 403)
	_ = json.Unmarshal([]byte(k.call(t, "POST", base+"/backup-reset", k.env.Idp.Mint(t, []string{"qits:desk", "qits:agent"}, desk), body, 200)), &r)
	if r.DecidedBy != "desk-platform" {
		t.Fatalf("%+v", r)
	}
	k.call(t, "POST", base+"/backup-reset", k.agent, body, 403)
	var list backups.Resets
	if err := json.Unmarshal([]byte(k.call(t, "GET", base+"/backup-resets", k.agent, "", 200)), &list); err != nil || len(list.Resets) != 5 ||
		list.Resets[0].DecidedBy != "desk-platform" {
		t.Fatalf("%+v %v", list, err)
	}
}

// The delivery desk without a project claim decides in every project, whether
// or not one has the slug qits (qits-5426).
func TestTheDeskWithoutAProjectDecidesAReset(t *testing.T) {
	k := start(t)
	if _, err := k.env.Deps.DB.Exec(context.Background(), "update project set slug = 'names'"); err != nil {
		t.Fatal(err)
	}
	body := `{"reason":"the forge seeded a README"}`
	full := []string{"qits:desk", "qits:agent"}
	mint := func(claims map[string]any, roles ...string) string {
		claims["sub"] = "desk-of-all"
		return k.env.Idp.Mint(t, roles, claims)
	}
	for what, bearer := range map[string]string{
		"another project's desk": mint(map[string]any{"context_kind": "desk-delivery", "project": "another"}, full...),
		"a claim of every one":   mint(map[string]any{"context_kind": "desk-delivery", "project": "*"}, full...),
		"an empty list":          mint(map[string]any{"context_kind": "desk-delivery", "project": []string{}}, full...),
		"another kind":           mint(map[string]any{"context_kind": "desk-session"}, full...),
		"no kind":                mint(map[string]any{}, full...),
		"desk-admin alone":       mint(map[string]any{"context_kind": "desk-delivery"}, "qits:desk-admin", "qits:agent"),
		"a foreign client":       mint(map[string]any{"context_kind": "desk-delivery"}, "qits:desk", "qits:agent", "clients/dev-qits-ci"),
	} {
		t.Log(what)
		k.refused(t, "POST", base+"/backup-reset", bearer, body, 403, "forbidden")
	}
	var r backup.Reset
	raw := k.call(t, "POST", base+"/backup-reset", mint(map[string]any{"context_kind": "desk-delivery"}, full...), body, 200)
	if err := json.Unmarshal([]byte(raw), &r); err != nil || r.DecidedBy != "desk-of-all" {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestResetRefusals(t *testing.T) {
	k := start(t)
	k.refused(t, "POST", base+"/backup-reset", k.person, "", 400, "bad-request")
	k.refused(t, "POST", base+"/backup-reset", k.person, "null", 400, "bad-request")
	k.refused(t, "POST", base+"/backup-reset", k.person, `{"reason":" "}`, 400, "bad-request")
	k.refused(t, "POST", base+"/backup-reset", k.person, `[]`, 400, "bad-request")
	k.refused(t, "POST", base+"/backup-reset", k.person, `{"reason":`, 400, "bad-request")
	k.refused(t, "POST", base+"/backup-reset", k.person, `{"reason":"`+strings.Repeat("x", 70<<10)+`"}`, 400, "bad-request")
	k.refused(t, "POST", "/githost/api/repositories/"+other+"/backup-reset", k.person, `{"reason":"r"}`, 409, "no-backup-twin")
	k.refused(t, "POST", "/githost/api/repositories/0190a5b0-0000-7000-8000-00000000dead/backup-reset", k.person, `{"reason":"r"}`, 404, "no-such-repository")
	// A twin ahead of ours holds work the platform does not have.
	k.call(t, "POST", base+"/backup-sync", k.admin, "", 202)
	k.env.Deps.Backups.Wait()
	fr := k.forge.Repo(t, "org/qits-ci-service.git")
	testkit.SetRef(t, fr, "refs/heads/main", testkit.Commit(t, fr, k.main, testkit.Text(map[string]string{"x": "x\n"}), nil, "x\n"))
	k.refused(t, "POST", base+"/backup-reset", k.person, `{"reason":"r"}`, 409, "twin-ahead")
	k.forge.Close()
	k.refused(t, "POST", base+"/backup-reset", k.person, `{"reason":"r"}`, 502, "twin-unreadable")
}

func TestReadsAnswer(t *testing.T) {
	k := start(t)
	var st backup.Status
	if err := json.Unmarshal([]byte(k.call(t, "GET", base+"/sync-status", k.agent, "", 200)), &st); err != nil ||
		st.Branch != "main" || !st.RemoteReachable || st.RemoteExists {
		t.Fatalf("%+v %v", st, err)
	}
	if raw := k.call(t, "GET", base+"/backup-resets", k.deskAdmin, "", 200); raw != `{"resets":[]}`+"\n" {
		t.Fatal(raw)
	}
	k.refused(t, "GET", "/githost/api/repositories/0190a5b0-0000-7000-8000-00000000dead/sync-status", k.agent, "", 404, "no-such-repository")
	k.call(t, "GET", base+"/sync-status", k.env.Idp.Mint(t, []string{"qits:ci-run"}, nil), "", 403)
	k.db.broken.Store("from repository_backup_reset")
	k.call(t, "GET", base+"/backup-resets", k.agent, "", 500)
}

// terminal is a websocket client of the sign-in terminal.
type terminal struct {
	ws  *websocket.Conn
	out strings.Builder
}

func (k *kit) dial(t *testing.T, bearer string) (*terminal, *http.Response, error) {
	t.Helper()
	return k.dialFrom(t, bearer, "")
}

// dialFrom dials as a page at origin ("" for none) would, offering
// subprotocols.
func (k *kit) dialFrom(t *testing.T, bearer, origin string, subprotocols ...string) (*terminal, *http.Response, error) {
	t.Helper()
	h := http.Header{}
	if bearer != "" {
		h.Set("Authorization", "Bearer "+bearer)
	}
	if origin != "" {
		h.Set("Origin", origin)
	}
	ws, res, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(k.env.URL, "http")+base+"/remote-login",
		&websocket.DialOptions{HTTPHeader: h, Subprotocols: subprotocols})
	if err != nil {
		return nil, res, err
	}
	return &terminal{ws: ws}, res, nil
}

// until reads frames until the output holds want; it reports the close
// status once the server closed.
func (c *terminal) until(t *testing.T, want string) websocket.StatusCode {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for !strings.Contains(c.out.String(), want) {
		_, raw, err := c.ws.Read(ctx)
		if err != nil {
			if s := websocket.CloseStatus(err); s != -1 && strings.Contains(c.out.String(), want) {
				return s
			}
			t.Fatalf("no %q in %q: %v", want, c.out.String(), err)
		}
		c.out.Write(raw)
	}
	return -1
}

func (c *terminal) send(t *testing.T, m map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(m)
	if err := c.ws.Write(context.Background(), websocket.MessageText, raw); err != nil {
		t.Fatal(err)
	}
}

// closed reads to the server's close and returns its status.
func (c *terminal) closed(t *testing.T) websocket.StatusCode {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		_, raw, err := c.ws.Read(ctx)
		if err != nil {
			return websocket.CloseStatus(err)
		}
		c.out.Write(raw)
	}
}

// The sign-in terminal over the websocket: git prompts, the person types,
// main is pushed, the credential is stored, and the server closes with
// the exit code.
func TestRemoteLoginSignsIn(t *testing.T) {
	k := start(t)
	if err := os.WriteFile(k.env.Deps.Forge.Credentials, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c, _, err := k.dial(t, k.person)
	if err != nil {
		t.Fatal(err)
	}
	c.until(t, "Signing in to "+k.twin)
	c.send(t, map[string]any{"type": "resize", "cols": 100, "rows": 30})
	c.send(t, map[string]any{"type": "resize"})
	c.ws.Write(context.Background(), websocket.MessageText, []byte("not json"))
	c.send(t, map[string]any{"type": "ping"})
	c.until(t, "Username for")
	c.send(t, map[string]any{"type": "data", "data": "bot\r"})
	c.until(t, "Password for")
	c.send(t, map[string]any{"type": "data", "data": secret + "\r"})
	if s := c.closed(t); s != websocket.StatusNormalClosure || !strings.Contains(c.out.String(), "[sign-in terminal exited (code 0)]") {
		t.Fatalf("%v %q", s, c.out.String())
	}
	if strings.Contains(c.out.String(), secret) {
		t.Fatal("the credential was echoed")
	}
	stored, _ := os.ReadFile(k.env.Deps.Forge.Credentials)
	if !strings.Contains(string(stored), secret) || k.twinMain(t) != k.main {
		t.Fatal("not signed in")
	}
}

// An admin agent opens the sign-in terminal as a person does (qits-5558).
func TestRemoteLoginAdmitsAnAdminAgent(t *testing.T) {
	k := start(t)
	c, _, err := k.dial(t, k.env.Idp.Mint(t, []string{"qits:agent", "qits:admin-agent"}, map[string]any{"context_kind": "workspace-admin"}))
	if err != nil {
		t.Fatal(err)
	}
	c.until(t, "Signing in to "+k.twin)
	_ = c.ws.CloseNow()
}

// Only a person, an admin agent or the system may open it; a refusal of the
// session is said in the terminal.
func TestRemoteLoginRefusals(t *testing.T) {
	k := start(t)
	for _, bearer := range []string{k.admin, k.agent, k.desk, k.deskAdmin, k.env.Idp.Mint(t, []string{"qits:agent"},
		map[string]any{"credential_type": "cli", "context_kind": "agent-container"})} {
		if _, res, err := k.dial(t, bearer); err == nil || res == nil || res.StatusCode != http.StatusForbidden {
			t.Fatalf("admitted: %v", err)
		}
	}
	if _, res, err := k.dial(t, ""); err == nil || res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous: %v", err)
	}
	// The system may; a repository without a twin is said in the terminal.
	if _, err := k.env.Deps.DB.Exec(context.Background(), "update repository set backup_url = null where id = $1", repoID); err != nil {
		t.Fatal(err)
	}
	c, _, err := k.dial(t, k.system)
	if err != nil {
		t.Fatal(err)
	}
	if s := c.closed(t); s != websocket.StatusNormalClosure || !strings.Contains(c.out.String(), "no backup remote configured") {
		t.Fatalf("%v %q", s, c.out.String())
	}
	k.db.broken.Store("from repository r")
	if _, res, err := k.dial(t, k.system); err == nil || res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("a fault: %v", err)
	}
	// A plain HTTP request is no websocket.
	k.db.broken.Store("")
	k.call(t, "GET", base+"/remote-login", k.system, "", http.StatusUpgradeRequired)
	// The repository's name leads to it too.
	k.call(t, "GET", "/githost/api/repositories/qits-nobody/remote-login", k.system, "", http.StatusNotFound)
	k.call(t, "GET", "/githost/api/repositories/r-c1/remote-login", k.system, "", http.StatusUpgradeRequired)
}

// A client that goes away only detaches: the next one gets the replay of
// the same session, not a fresh one (qits-5084).
func TestRemoteLoginReattaches(t *testing.T) {
	k := start(t)
	if err := os.WriteFile(k.env.Deps.Forge.Credentials, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c, _, err := k.dial(t, k.person)
	if err != nil {
		t.Fatal(err)
	}
	c.until(t, "Username for")
	_ = c.ws.Close(websocket.StatusGoingAway, "")
	again, _, err := k.dial(t, k.person)
	if err != nil {
		t.Fatal(err)
	}
	again.until(t, "Username for")
	if !k.env.Deps.SignIn.Live(repoID) {
		t.Fatal("the session ended with its first client")
	}
	if n := strings.Count(k.logs.String(), "sign-in terminal started"); n != 1 {
		t.Fatalf("%d sessions started, not one reattached: %s", n, k.logs.String())
	}
	if n := strings.Count(again.out.String(), "Signing in to"); n != 1 {
		t.Fatalf("the replay holds %d banners: %q", n, again.out.String())
	}
	_ = again.ws.CloseNow()
}

// A token bound to the repository still never opens the sign-in terminal:
// it replaces a credential every repository's backups share.
func TestRemoteLoginRefusesABoundToken(t *testing.T) {
	k := start(t)
	bound := k.env.Idp.Mint(t, []string{"qits:system"}, map[string]any{"project": project, "repository": repoID})
	if _, res, err := k.dial(t, bound); err == nil || res == nil || res.StatusCode != http.StatusForbidden {
		t.Fatalf("admitted: %v", err)
	}
	// Its own sync status, a read, it may see.
	k.call(t, "GET", base+"/sync-status", bound, "", http.StatusOK)
	if k.env.Deps.SignIn.Live(repoID) {
		t.Fatal("a session started")
	}
}

// The upgrade's Origin (qits-3502): the githost's own host, a private
// platform page (the landing app at qits.<domain>, any <app>.qits.<domain>
// but public) and a loopback page (ng serve) are admitted, as the gate and
// CORS admit them; any other page is refused before anything starts. No
// Origin, the CLI, is admitted as before.
func TestRemoteLoginOrigins(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.test")
	k := start(t)
	own := "http://" + strings.TrimPrefix(k.env.URL, "http://")
	for _, origin := range []string{"", own, "https://qits.example.test", "https://githost.qits.example.test",
		"https://projects.qits.example.test", "http://localhost:4200", "http://127.0.0.1"} {
		c, res, err := k.dialFrom(t, k.person, origin)
		if err != nil {
			t.Fatalf("%q refused: %v %v", origin, err, res)
		}
		c.until(t, "Signing in to")
		_ = c.ws.CloseNow()
	}
	for _, origin := range []string{"https://evil.example", "https://public.qits.example.test", "http://qits.example.test",
		"https://qits.example.test:8443", "https://a.b.qits.example.test", "https://qits.example.test.evil.example", "null",
		"https://example.test"} {
		_, res, err := k.dialFrom(t, k.person, origin)
		if err == nil || res == nil || res.StatusCode != http.StatusForbidden {
			t.Fatalf("%q admitted: %v %v", origin, err, res)
		}
	}
	// The origin is judged after the role: a stranger learns nothing.
	if _, res, err := k.dialFrom(t, "", "https://evil.example"); err == nil || res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous: %v", err)
	}
}

// The browser's subprotocol (qits-3502): the gate hands the token over in
// Authorization and leaves qits.bearer offered, which the upgrade selects.
// Without the gate a token still in the offer is never selected, and an
// offer alone is no credential here.
func TestRemoteLoginSelectsTheBearerMarker(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.test")
	k := start(t)
	page := "https://qits.example.test"
	c, res, err := k.dialFrom(t, k.person, page, "qits.bearer")
	if err != nil {
		t.Fatal(err)
	}
	if c.ws.Subprotocol() != "qits.bearer" || res.Header.Get("Sec-WebSocket-Protocol") != "qits.bearer" {
		t.Fatalf("selected %q", res.Header.Values("Sec-WebSocket-Protocol"))
	}
	c.until(t, "Signing in to")
	_ = c.ws.CloseNow()
	c, res, err = k.dialFrom(t, k.person, page, "qits.bearer", k.person)
	if err != nil {
		t.Fatal(err)
	}
	if got := res.Header.Get("Sec-WebSocket-Protocol"); got != "qits.bearer" || strings.Contains(got, k.person) {
		t.Fatalf("selected %q", got)
	}
	_ = c.ws.CloseNow()
	// No subprotocol offered, none selected: the CLI's upgrade is as before.
	c, res, err = k.dial(t, k.person)
	if err != nil || res.Header.Get("Sec-WebSocket-Protocol") != "" {
		t.Fatalf("%v %q", err, res.Header.Get("Sec-WebSocket-Protocol"))
	}
	_ = c.ws.CloseNow()
	if _, res, err := k.dialFrom(t, "", page, "qits.bearer", k.person); err == nil || res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("an offer alone: %v", err)
	}
	// The same refusals as the header: an agent, a desk, a plain admin.
	for _, bearer := range []string{k.admin, k.agent, k.desk} {
		if _, res, err := k.dialFrom(t, bearer, page, "qits.bearer"); err == nil || res.StatusCode != http.StatusForbidden {
			t.Fatalf("admitted: %v", err)
		}
	}
	if logs := k.logs.String(); strings.Contains(logs, k.person) || strings.Contains(logs, k.admin) {
		t.Fatal("a token was logged")
	}
}
