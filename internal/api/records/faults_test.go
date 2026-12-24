package records_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/records"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

var errDown = errors.New("injected: the database is down")

// breakable is the service's database with the statements whose sql
// contains broken made to fail; "" fails nothing, "*" fails every one.
type breakable struct {
	app.DB
	broken atomic.Value
	// spared is how many of the statements to fail go through first.
	spared atomic.Int32
}

func (b *breakable) fails(sql string) bool {
	s, _ := b.broken.Load().(string)
	if s != "*" && (s == "" || !strings.Contains(sql, s)) {
		return false
	}
	return s == "*" || b.spared.Add(-1) < 0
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

// startBreakable serves the routes on a database the test can break.
func startBreakable(t *testing.T) (*kit, *breakable) {
	var db *breakable
	register := func(mux app.Mux, d *app.Deps) {
		db = &breakable{DB: d.DB}
		d.DB = db
		records.Register(mux, d)
	}
	env := testkit.Start(t, testkit.Options{Routes: []server.Routes{register}})
	return &kit{env: env, system: env.Idp.Mint(t, []string{"qits:system"}, nil), admin: env.Idp.Mint(t, []string{"qits:admin"}, nil),
		agent: env.Idp.Mint(t, []string{"qits:agent"}, nil)}, db
}

// A database that cannot answer is a 500 on every route, never a 404 or
// an empty list.
func TestADatabaseFaultIsA500(t *testing.T) {
	k, db := startBreakable(t)
	k.call(t, "PUT", base+repoA, k.system, rowA, http.StatusCreated)
	slug := `{"shortSlug":"qcis"}`
	for _, c := range []struct {
		broken, method, path, bearer, body string
	}{
		{"*", "GET", "/githost/api/repository-records", k.agent, ""},
		{"*", "GET", "/githost/api/projects/qits/repositories", k.agent, ""},
		{"*", "GET", base + repoA, k.agent, ""},
		{"*", "GET", "/githost/api/projects/qits/repositories/ci", k.agent, ""},
		{"*", "DELETE", base + repoA, k.system, ""},
		{"*", "PUT", base + repoA + "/short-slug", k.admin, slug},
		{"begin", "PUT", base + repoA, k.system, rowA},
		// The rename check reads the row before the write.
		{"name: GetRepository", "PUT", base + repoB, k.system, `{"projectId":"p","projectSlug":"p"}`},
	} {
		db.broken.Store(c.broken)
		k.call(t, c.method, c.path, c.bearer, c.body, http.StatusInternalServerError)
	}
	db.broken.Store("")
	k.call(t, "GET", base+repoB, k.agent, "", http.StatusNotFound)
	// The write goes through, the read back fails.
	db.spared.Store(1)
	db.broken.Store("name: GetRepository")
	k.call(t, "PUT", base+repoB, k.system, `{"projectId":"p","projectSlug":"p"}`, http.StatusInternalServerError)
	db.broken.Store("")
	// The failed delete and slug left the row as it was; the row whose read
	// back failed was written.
	if r := one(t, k.call(t, "GET", base+repoA, k.agent, "", http.StatusOK)); r.ShortSlug != nil {
		t.Fatalf("a failed slug write landed: %+v", r)
	}
	k.call(t, "GET", base+repoB, k.agent, "", http.StatusOK)
}

// Every field the row's checks hold is refused when out of form, and the
// refusal says which.
func TestEveryFieldIsChecked(t *testing.T) {
	k := start(t)
	long := func(n int) string { return strings.Repeat("x", n) }
	head := `{"projectId":"p","projectSlug":"qits",`
	for body, says := range map[string]string{
		`{"projectId":"` + long(65) + `","projectSlug":"qits"}`:                   "projectId",
		`{"projectId":" ","projectSlug":"qits"}`:                                  "projectId",
		`{"projectId":"p","projectSlug":"` + long(256) + `"}`:                     "projectSlug",
		head + `"name":"` + long(256) + `"}`:                                      "name",
		head + `"name":"a b"}`:                                                    "name",
		head + `"mainBranch":"` + long(256) + `"}`:                                "mainBranch",
		head + `"component":""}`:                                                  "component",
		head + `"component":"` + long(256) + `"}`:                                 "component",
		head + `"backupUrl":" "}`:                                                 "backupUrl",
		head + `"backupUrl":"` + long(1001) + `"}`:                                "backupUrl",
		head + `"configWarning":"` + long(4001) + `"}`:                            "configWarning",
		head + `"lastBackup":{}}`:                                                 "lastBackup.outcome",
		head + `"lastBackup":{"outcome":"FAILED","detail":"` + long(1001) + `"}}`: "lastBackup.detail",
		head + `"names":["a","b/c"],"namesRevision":1}`:                           "every name",
		head + `"names":["a"],"namesRevision":1.5}`:                               "not valid JSON",
		head + `"archived":"yes"}`:                                                "not valid JSON",
	} {
		raw := k.call(t, "PUT", base+repoA, k.system, body, http.StatusBadRequest)
		if !strings.Contains(raw, says) {
			t.Errorf("%.60s: %s does not name %s", body, raw, says)
		}
	}
	// At the limits the row is taken.
	ok := `{"projectId":"` + long(64) + `","projectSlug":"` + long(255) + `","component":"` + long(255) +
		`","backupUrl":"` + long(1000) + `","configWarning":"` + long(4000) +
		`","lastBackup":{"outcome":"SUCCEEDED","detail":"` + long(1000) + `"}}`
	r := one(t, k.call(t, "PUT", base+repoA, k.system, ok, http.StatusCreated))
	if len(*r.BackupURL) != 1000 || len(*r.ConfigWarning) != 4000 || r.LastBackup.At != nil || len(*r.LastBackup.Detail) != 1000 {
		t.Fatalf("at the limits: %+v", r)
	}
}

// A body over the limit is refused before it is read whole.
func TestAnOversizedBodyIsRefused(t *testing.T) {
	k := start(t)
	body := `{"projectId":"p","projectSlug":"qits","configWarning":"` + strings.Repeat("x", 1<<20) + `"}`
	raw := k.call(t, "PUT", base+repoA, k.system, body, http.StatusBadRequest)
	if !strings.Contains(raw, "could not be read") {
		t.Fatalf("%s", raw)
	}
	k.call(t, "GET", base+repoA, k.system, "", http.StatusNotFound)
}

// A malformed id is a 400 on every route that takes one.
func TestAMalformedIDIsRefused(t *testing.T) {
	k := start(t)
	bad := base + "not%20an%20id"
	k.call(t, "GET", bad, k.agent, "", http.StatusBadRequest)
	k.call(t, "DELETE", bad, k.system, "", http.StatusBadRequest)
	k.call(t, "PUT", bad+"/short-slug", k.system, `{"shortSlug":"qcis"}`, http.StatusBadRequest)
}
