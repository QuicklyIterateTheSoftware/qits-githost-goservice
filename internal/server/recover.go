package server

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/hooks"
	"qits.wohlben.eu/qits-githost-goservice/internal/transport"
)

// Record is what a push's state directory says about the push
// (transport.RecordFile), enough to announce it again after a crash.
type Record struct {
	RepoID    string    `json:"repoId"`
	ProjectID string    `json:"projectId,omitempty"`
	RepoName  string    `json:"repoName,omitempty"`
	Causation string    `json:"causation,omitempty"`
	At        time.Time `json:"at"`
}

// announce publishes what a push moved. The event ids derive from the push,
// and the time and parent come from the record, so a replay sends the same
// events again, which qits-events takes as the same events.
func (rec Record) announce(ctx context.Context, d *app.Deps, repo *gitrepo.Repo, got transport.Received) error {
	_, err := d.Announcer.AnnouncePush(ctx, repo,
		events.Address{RepoID: rec.RepoID, ProjectID: rec.ProjectID, RepoName: rec.RepoName},
		got.Moves, events.Push{ID: got.PushID, Parent: rec.Causation, At: rec.At, Silent: got.Sync})
	return err
}

// LeftoverAge is how old a create or delete scratch directory must be
// before the start-up sweep removes it: a younger one may belong to the
// other process of a start-first deploy.
const LeftoverAge = time.Hour

// Recover finishes what a crash left behind. A push whose state directory
// no process holds is announced again if git recorded moves, then removed;
// one whose events cannot be stored yet is kept for the next run. Create
// and delete scratch directories older than LeftoverAge are removed. It
// returns how many pushes it announced.
func Recover(ctx context.Context, d *app.Deps, stateDir string) int {
	announced := 0
	pushes, _ := filepath.Glob(filepath.Join(stateDir, "push-*"))
	for _, dir := range pushes {
		lock, err := os.OpenFile(filepath.Join(dir, transport.LockFile), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			continue
		}
		if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
			lock.Close() // a running push
			continue
		}
		keep := false
		raw, err := os.ReadFile(filepath.Join(dir, transport.RecordFile))
		var rec Record
		if err == nil && json.Unmarshal(raw, &rec) == nil {
			moves, err := hooks.Received(dir)
			repo := d.Repos.Open(rec.RepoID)
			if err == nil && len(moves) > 0 && repo != nil {
				got := transport.Received{PushID: filepath.Base(dir), Moves: moves, Sync: hooks.IsSync(dir)}
				if err := rec.announce(ctx, d, repo, got); err != nil {
					keep = true
					d.Log.Error("a crashed push's events are still not stored; kept", "push", got.PushID, "error", err)
				} else {
					announced++
					d.Log.Warn("announced a push a crash had left unannounced", "repository", rec.RepoID, "push", got.PushID)
				}
			}
		}
		if !keep {
			os.RemoveAll(dir)
		}
		lock.Close()
	}
	entries, _ := os.ReadDir(d.Repos.Root)
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), ".create-") && !strings.HasPrefix(e.Name(), ".delete-") {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > LeftoverAge {
			os.RemoveAll(filepath.Join(d.Repos.Root, e.Name()))
		}
	}
	return announced
}
