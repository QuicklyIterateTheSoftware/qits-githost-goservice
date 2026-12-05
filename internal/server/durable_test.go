package server_test

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
	"qits.wohlben.eu/qits-githost-goservice/internal/server"
	"qits.wohlben.eu/qits-githost-goservice/internal/transport"
)

// age makes dir and its files look last written long ago.
func age(dir string) {
	past := time.Now().Add(-2 * server.LeftoverAge)
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		os.Chtimes(filepath.Join(dir, e.Name()), past, past)
	}
	os.Chtimes(dir, past, past)
}

func pushDirs(t *testing.T, f *fixture) []string {
	t.Helper()
	dirs, _ := filepath.Glob(filepath.Join(f.Deps.Config.StateDir(), "push-*"))
	return dirs
}

// A push whose events can be neither delivered nor stored keeps its record;
// Recover announces it later, with ids that derive from the push.
func TestAPushThatCannotBeAnnouncedIsReplayed(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	f.seed(t)
	f.Bus.Take()
	dir := t.TempDir()
	f.MustGit(t, "", f.system, "clone", "-q", f.url("contract-service"), dir)
	f.MustGit(t, dir, f.system, "commit", "-q", "--allow-empty", "-m", "feat(qits-1): x")
	f.Bus.Fail = errors.New("events down and the outbox too")
	cause := "01a240a1-fb1f-7777-9220-5dea5194e534"
	f.MustGit(t, dir, f.system, "-c", "http.extraHeader=X-Qits-Causation-Id: "+cause, "push", "-q", "origin", "HEAD:refs/heads/side")
	kept := pushDirs(t, f)
	if len(kept) != 1 || len(f.Bus.Take()) != 0 {
		t.Fatalf("kept %v", kept)
	}
	f.Bus.Fail = nil
	// Within the grace the record is left alone.
	if n := server.Recover(context.Background(), f.Deps, f.Deps.Config.StateDir()); n != 0 || len(pushDirs(t, f)) != 1 {
		t.Fatalf("recovered %d inside the grace", n)
	}
	age(kept[0])
	if n := server.Recover(context.Background(), f.Deps, f.Deps.Config.StateDir()); n != 1 {
		t.Fatalf("recovered %d", n)
	}
	evs := f.Bus.Take()
	tip := strings.TrimSpace(f.MustGit(t, dir, f.system, "rev-parse", "HEAD"))
	want := events.EventID(filepath.Base(kept[0]), refrules.Command{Old: strings.Repeat("0", 40), New: tip, Ref: "refs/heads/side"})
	if len(evs) != 1 || evs[0].Name != events.PublishCommit || evs[0].ID != want || evs[0].ParentID != cause {
		t.Fatalf("%+v, want id %s", evs, want)
	}
	if left := pushDirs(t, f); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// What a crash leaves: a push git recorded but nobody announced, a push
// still running (locked), and scratch directories, old and new.
func TestRecoverFinishesWhatACrashLeft(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	tip := f.seed(t)
	f.Bus.Take()
	state := f.Deps.Config.StateDir()
	write := func(name string, files map[string]string) string {
		dir := filepath.Join(state, name)
		os.MkdirAll(dir, 0o700)
		for k, v := range files {
			os.WriteFile(filepath.Join(dir, k), []byte(v), 0o600)
		}
		return dir
	}
	record := `{"repoId":"` + repoID + `","projectId":"` + projectID + `","repoName":"contract-service","at":"2026-12-04T12:00:00Z"}`
	write("push-crashed", map[string]string{transport.RecordFile: record, "received": strings.Repeat("0", 40) + " " + tip + " refs/heads/again\n"})
	write("push-synced", map[string]string{transport.RecordFile: record, "sync": "", "received": strings.Repeat("0", 40) + " " + tip + " refs/heads/copied\n"})
	write("push-nothing", map[string]string{transport.RecordFile: record})
	for _, d := range []string{"push-crashed", "push-synced", "push-nothing"} {
		age(filepath.Join(state, d))
	}
	// The window: a push being made (not yet locked and renamed), a fresh
	// unlocked push, and an old push directory with no record. All stay.
	making := write(".push-tmp-making", map[string]string{})
	age(making)
	young := write("push-young", map[string]string{transport.RecordFile: record, "received": strings.Repeat("0", 40) + " " + tip + " refs/heads/young\n"})
	norecord := write("push-norecord", map[string]string{"received": strings.Repeat("0", 40) + " " + tip + " refs/heads/norecord\n"})
	age(norecord)
	staleTmp := write(".push-tmp-stale", map[string]string{})
	age(staleTmp)
	os.Chtimes(making, time.Now(), time.Now())
	running := write("push-running", map[string]string{transport.RecordFile: record, "received": strings.Repeat("0", 40) + " " + tip + " refs/heads/later\n"})
	age(running)
	lock, _ := os.OpenFile(filepath.Join(running, transport.LockFile), os.O_CREATE|os.O_RDWR, 0o600)
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	old := filepath.Join(f.Deps.Repos.Root, ".create-x-1")
	fresh := filepath.Join(f.Deps.Repos.Root, ".delete-y-2")
	os.MkdirAll(old, 0o700)
	os.MkdirAll(fresh, 0o700)
	past := time.Now().Add(-2 * server.LeftoverAge)
	os.Chtimes(old, past, past)

	if n := server.Recover(context.Background(), f.Deps, state); n != 2 {
		t.Fatalf("recovered %d", n)
	}
	evs := f.Bus.Take()
	if len(evs) != 1 || !strings.Contains(mustJSON(evs[0].Payload), `"branch":"again"`) || !evs[0].OccurredAt.Equal(time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("%+v", evs)
	}
	for dir, want := range map[string]bool{"push-crashed": false, "push-synced": false, "push-nothing": false, "push-running": true,
		filepath.Base(making): true, filepath.Base(young): true, filepath.Base(norecord): true, filepath.Base(staleTmp): false} {
		if _, err := os.Stat(filepath.Join(state, dir)); (err == nil) != want {
			t.Errorf("%s: exists=%v", dir, err == nil)
		}
	}
	if _, err := os.Stat(old); err == nil {
		t.Error("the old scratch directory is still there")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("a fresh scratch directory was removed")
	}
}

// -o qits.sync: qits:system's push announces nothing; anyone else is refused.
func TestASyncPushPublishesNoEvents(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	f.seed(t)
	f.Bus.Take()
	dir := t.TempDir()
	f.MustGit(t, "", f.system, "clone", "-q", f.url("contract-service"), dir)
	f.MustGit(t, dir, f.system, "commit", "-q", "--allow-empty", "-m", "feat(qits-1): copied")
	f.MustGit(t, dir, f.system, "push", "-q", "-o", "qits.sync", "origin", "HEAD:refs/heads/copied", "HEAD:refs/tags/v9")
	if evs := f.Bus.Take(); len(evs) != 0 {
		t.Fatalf("a sync push published %+v", evs)
	}
	if ls := f.MustGit(t, dir, f.system, "ls-remote", "origin"); !strings.Contains(ls, "refs/heads/copied") {
		t.Fatal("the sync push did not land")
	}
	agent := f.Idp.Mint(t, []string{"qits:agent"}, map[string]any{"git_refs": []string{"refs/heads/*"}})
	out, err := f.Git(t, dir, agent, "push", "-o", "qits.sync", "origin", "HEAD:refs/heads/sneaky")
	if err == nil || !strings.Contains(out, "-o qits.sync is for qits:system only") {
		t.Fatalf("%v %s", err, out)
	}
	if ls := f.MustGit(t, dir, f.system, "ls-remote", "origin"); strings.Contains(ls, "sneaky") {
		t.Fatal("the refused push landed")
	}
	// A sync push may write refs/heads/maintenance/* (qits-3140); without the
	// option the maintenance-prefix rule still refuses the same pusher.
	bump := "refs/heads/maintenance/automations/dependency-bump/r-1"
	if out, err := f.Git(t, dir, f.system, "push", "origin", "HEAD:"+bump); err == nil {
		t.Fatalf("a maintenance branch landed without -o qits.sync: %s", out)
	}
	f.MustGit(t, dir, f.system, "push", "-q", "-o", "qits.sync", "origin", "HEAD:"+bump, "HEAD:refs/heads/maintenance/dependencies")
	if ls := f.MustGit(t, dir, f.system, "ls-remote", "origin"); !strings.Contains(ls, bump) {
		t.Fatal("the sync push of a maintenance branch did not land")
	}
	f.Bus.Take()
	// Without the option the same pusher announces as always.
	f.MustGit(t, dir, f.system, "push", "-q", "origin", "HEAD:refs/heads/announced")
	if evs := f.Bus.Take(); len(evs) != 1 {
		t.Fatalf("%+v", evs)
	}
}

func TestTheStartupProbe(t *testing.T) {
	f := start(t, nil)
	res, body := f.Request(t, http.MethodGet, "/githost/q/health/started", "", "")
	if res.StatusCode != 200 || body != `{"status":"UP","checks":[]}`+"\n" {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
}
