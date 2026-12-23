package server_test

// A push whose caller leaves, or whose commit cannot be read, once the refs
// have moved (qits-4822).

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/transport"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// gone is a caller who leaves when the push is announced: the refs have moved
// and nothing is read for the events yet.
type gone struct{ leave context.CancelFunc }

func (g *gone) Pushed(string, []refrules.Command) { g.leave() }

func TestAPushWhoseCallerLeavesIsAnnounced(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	f.seed(t)
	f.Bus.Take()
	dir := t.TempDir()
	f.MustGit(t, "", f.system, "clone", "-q", f.url("contract-service"), dir)
	f.MustGit(t, dir, f.system, "commit", "-q", "--allow-empty", "-m", "feat(qits-1): x")
	var pushed context.Context
	caller := &gone{}
	f.Deps.Announcer.Listeners = append(f.Deps.Announcer.Listeners, caller)
	mux := http.NewServeMux()
	f.Register(mux)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, leave := context.WithCancel(r.Context())
		defer leave()
		if r.Method == http.MethodPost {
			pushed, caller.leave = ctx, leave
		}
		mux.ServeHTTP(w, r.WithContext(ctx))
	}))
	f.MustGit(t, dir, f.system, "push", "-q", srv.URL+"/git/contract/contract-service", "HEAD:refs/heads/side")
	srv.Close() // waits for the push to end
	if pushed.Err() == nil {
		t.Fatal("the caller never left")
	}
	evs := f.Bus.Take()
	if len(evs) != 1 || evs[0].Name != events.PublishCommit || !strings.Contains(mustJSON(evs[0].Payload), `"projectId":"contract"`) {
		t.Fatalf("the branch moved, the events are %+v", evs)
	}
	if left := pushDirs(t, f); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// failOnce is a git whose next read of a commit fails, as one that ran out of
// time or memory does.
func failOnce(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	armed, git := filepath.Join(dir, "armed"), filepath.Join(dir, "git")
	script := "#!/bin/sh\ncase \"$*\" in *'cat-file commit'*) if rm '" + armed + "' 2>/dev/null; then echo 'fatal: out of memory' >&2; exit 128; fi;; esac\nexec git \"$@\"\n"
	if err := os.WriteFile(git, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(armed, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return git
}

// One of two refs cannot be read: the record stays, and the replay sends both
// under the ids they had, the same for the one already sent.
func TestAPushWhoseCommitCouldNotBeReadIsReplayed(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	f.seed(t)
	f.Bus.Take()
	dir := t.TempDir()
	f.MustGit(t, "", f.system, "clone", "-q", f.url("contract-service"), dir)
	f.MustGit(t, dir, f.system, "commit", "-q", "--allow-empty", "-m", "feat(qits-1): x")
	var subjects []string
	f.Bus.Observe = func(ctx context.Context, _ string) { subjects = append(subjects, httpx.From(ctx).OnBehalfOf) }
	f.Deps.Repos.Git = failOnce(t)
	f.MustGit(t, dir, f.system, "-c", "http.extraHeader=X-Qits-On-Behalf-Of: alice", "push", "-q", "origin", "HEAD:refs/heads/a", "HEAD:refs/heads/b")
	kept, first := pushDirs(t, f), f.Bus.Take()
	if len(kept) != 1 || len(first) != 1 {
		t.Fatalf("kept %v, sent %+v", kept, first)
	}
	age(kept[0])
	if n := server.Recover(context.Background(), f.Deps, f.Deps.Config.StateDir()); n != 1 {
		t.Fatalf("recovered %d", n)
	}
	replay := f.Bus.Take()
	tip := strings.TrimSpace(f.MustGit(t, dir, f.system, "rev-parse", "HEAD"))
	var got, want []string
	for _, e := range replay {
		got = append(got, e.ID)
	}
	for _, ref := range []string{"refs/heads/a", "refs/heads/b"} {
		want = append(want, events.EventID(filepath.Base(kept[0]), refrules.Command{Old: strings.Repeat("0", 40), New: tip, Ref: ref}))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("ids %v, want %v", got, want)
	}
	i := slices.Index(want, first[0].ID)
	if i < 0 || mustJSON(replay[i]) != mustJSON(first[0]) {
		t.Fatalf("sent first %+v, then %+v", first, replay)
	}
	if !slices.Equal(subjects, []string{"alice", "alice", "alice"}) {
		t.Fatalf("on behalf of %q", subjects)
	}
	if left := pushDirs(t, f); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// A commit this host does not hold is given up, with a WARN.
func TestRecoverGivesUpACommitThatIsNotThere(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	var logs bytes.Buffer
	f.Deps.Announcer.Log = slog.New(slog.NewTextHandler(&logs, nil))
	dir := filepath.Join(f.Deps.Config.StateDir(), "push-lost")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		transport.RecordFile: `{"repoId":"` + repoID + `","at":"2026-12-04T12:00:00Z"}`,
		"received":           strings.Repeat("0", 40) + " " + strings.Repeat("9", 40) + " refs/heads/lost\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	age(dir)
	server.Recover(context.Background(), f.Deps, f.Deps.Config.StateDir())
	if left := pushDirs(t, f); len(left) != 0 || len(f.Bus.Take()) != 0 {
		t.Fatalf("left %v", left)
	}
	if !strings.Contains(logs.String(), `level=WARN msg="no event for a ref move"`) || strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("log %s", &logs)
	}
}

// What a push moved, or its record, cannot be read now: it is kept.
func TestRecoverKeepsAPushItCannotRead(t *testing.T) {
	for _, name := range []string{transport.RecordFile, "received"} {
		f := start(t, nil)
		dir := filepath.Join(f.Deps.Config.StateDir(), "push-unread")
		// A directory opens but does not read, also for root.
		if err := os.MkdirAll(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if name != transport.RecordFile {
			if err := os.WriteFile(filepath.Join(dir, transport.RecordFile), []byte(`{"repoId":"`+repoID+`"}`), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		age(dir)
		if n := server.Recover(context.Background(), f.Deps, f.Deps.Config.StateDir()); n != 0 || len(pushDirs(t, f)) != 1 {
			t.Errorf("%s: recovered %d, left %v", name, n, pushDirs(t, f))
		}
	}
}
