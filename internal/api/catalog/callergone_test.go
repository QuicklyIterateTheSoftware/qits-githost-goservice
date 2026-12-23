package catalog_test

// A caller who leaves in the middle (qits-4800): what the request did so far
// is still undone, and its cancellation is no ERROR.

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
)

// leaving is the database of a caller who leaves right after the first
// transaction of its request is committed.
type leaving struct {
	app.DB
	leave func()
}

func (l *leaving) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := l.DB.Begin(ctx)
	return leavingTx{tx, l}, err
}

type leavingTx struct {
	pgx.Tx
	l *leaving
}

func (x leavingTx) Commit(ctx context.Context) error {
	err := x.Tx.Commit(ctx)
	x.l.leave()
	return err
}

// callLeaving serves one request whose context leave ends, and returns the log.
func (k *kit) callLeaving(t *testing.T, method, path, body string, hook func(leave func())) string {
	t.Helper()
	k.reconcile(t) // so the idp's keys are held
	var logs bytes.Buffer
	k.env.Deps.Log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	hook(leave)
	r := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+k.admin)
	r.Header.Set("Content-Type", "application/json")
	mux := http.NewServeMux()
	k.env.Register(mux)
	mux.ServeHTTP(httptest.NewRecorder(), r)
	if ctx.Err() == nil {
		t.Fatalf("the caller never left: %s", &logs)
	}
	return logs.String()
}

func wantDebug(t *testing.T, logs, msg string) {
	t.Helper()
	if strings.Contains(logs, "level=ERROR") || !strings.Contains(logs, `level=DEBUG msg="`+msg) {
		t.Errorf("want %q at DEBUG and no ERROR: %s", msg, logs)
	}
}

func TestACreateWhoseCallerLeavesHoldsNoName(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	before := k.gitmodules(t)
	logs := k.callLeaving(t, "POST", base, `{"name":"qits-new-service","component":"qits-new"}`, func(leave func()) {
		k.db.DB = &leaving{k.db.DB, leave}
	})
	wantDebug(t, logs, "read the wrapper's .gitmodules failed")
	if k.gitmodules(t) != before {
		t.Fatal("the wrapper was written")
	}
	ctx := context.Background()
	if id, held, err := k.env.Deps.Names.Resolve(ctx, project, "qits-new-service"); err != nil || held {
		t.Errorf("the name is still held by %s (%v)", id, err)
	}
	rows, err := k.rows().ListProject(ctx, project)
	if err != nil || len(rows) != 2 {
		t.Errorf("%d rows, want the wrapper's and qits-ci-service's (%v)", len(rows), err)
	}
}

func TestARenameWhoseCallerLeavesIsPutBack(t *testing.T) {
	k := start(t, options{})
	k.fixture(t)
	before := k.gitmodules(t)
	logs := k.callLeaving(t, "PATCH", repoBase+ciID, `{"name":"qits-ci-goservice"}`, func(leave func()) {
		k.db.DB = &leaving{k.db.DB, leave}
	})
	wantDebug(t, logs, "read the wrapper's .gitmodules failed")
	if k.gitmodules(t) != before {
		t.Fatal("the wrapper was written")
	}
	if r := k.get(t, ciID); *r.Name != "qits-ci-service" || !slices.Equal(r.Names, []string{"qits-ci-service"}) {
		t.Errorf("the wrapper says qits-ci-service, the row %s %v", *r.Name, r.Names)
	}
}

// cancelling fails the reads of the name index as cancelled, after leave.
type cancelling struct {
	app.DB
	leave func()
}

func (c *cancelling) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, "name: ResolveByProjectID") {
		c.leave()
		return cancelledRow{}
	}
	return c.DB.QueryRow(ctx, sql, args...)
}

type cancelledRow struct{}

func (cancelledRow) Scan(...any) error { return context.Canceled }

func TestAReconcileLogsOnlyItsCallersCancellationAtDebug(t *testing.T) {
	const msg = "reconcile of a wrapper entry failed"
	path := base + "/reconcile"
	k := start(t, options{})
	k.fixture(t)
	db := k.db.DB
	wantDebug(t, k.callLeaving(t, "POST", path, "", func(leave func()) { k.db.DB = &cancelling{db, leave} }), msg)

	var logs bytes.Buffer
	k.env.Deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	k.db.DB = &cancelling{db, func() {}}
	k.reconcile(t)
	if !strings.Contains(logs.String(), `level=ERROR msg="`+msg) {
		t.Errorf("a read cancelled beneath a caller who waits is an ERROR: %s", &logs)
	}
}
