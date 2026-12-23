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
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// Record is what a push's state directory says about the push
// (transport.RecordFile), enough to announce it again after a crash.
type Record struct {
	RepoID    string `json:"repoId"`
	ProjectID string `json:"projectId,omitempty"`
	RepoName  string `json:"repoName,omitempty"`
	Causation string `json:"causation,omitempty"`
	// OnBehalfOf is part of the event: qits-events refuses a replay without it
	// as other content under the same id.
	OnBehalfOf string    `json:"onBehalfOf,omitempty"`
	At         time.Time `json:"at"`
}

// announce publishes what a push moved. The event ids derive from the push,
// and the time, parent and subject come from the record, so a replay sends the
// same events again, which qits-events takes as the same events.
func (rec Record) announce(ctx context.Context, d *app.Deps, repo *gitrepo.Repo, got transport.Received) error {
	in := httpx.From(ctx)
	in.OnBehalfOf = rec.OnBehalfOf
	_, err := d.Announcer.AnnouncePush(httpx.With(ctx, in), repo,
		events.Address{RepoID: rec.RepoID, ProjectID: rec.ProjectID, RepoName: rec.RepoName},
		got.Moves, events.Push{ID: got.PushID, Parent: rec.Causation, At: rec.At})
	return err
}

// LeftoverAge is how old a create or delete scratch directory, or a push
// directory never locked and renamed, must be before the sweep removes it: a
// younger one may belong to the other process of a start-first deploy.
const LeftoverAge = time.Hour

// PushGrace is how long since its last write a push's state directory is
// left alone even when no process holds its lock.
const PushGrace = 5 * time.Minute

// Recover finishes what a crash or a failed read left behind. A push whose
// state directory no process holds is announced again if git recorded moves,
// then removed; one whose moves cannot be read or whose events cannot be
// stored yet is kept for the next run. Create and delete scratch directories
// older than LeftoverAge are removed. It returns how many pushes it announced.
func Recover(ctx context.Context, d *app.Deps, stateDir string) int {
	announced := 0
	pushes, _ := filepath.Glob(filepath.Join(stateDir, transport.PushPrefix+"*"))
	for _, dir := range pushes {
		// Only a push that wrote its record, and only past the grace.
		if _, err := os.Stat(filepath.Join(dir, transport.RecordFile)); err != nil || time.Since(lastWrite(dir)) < PushGrace {
			continue
		}
		lock, err := os.OpenFile(filepath.Join(dir, transport.LockFile), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			continue
		}
		if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
			lock.Close() // a running push
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, transport.RecordFile))
		keep := err != nil
		if keep {
			d.Log.Error("a push's record cannot be read; kept", "push", filepath.Base(dir), "error", err)
		}
		var rec Record
		if err == nil && json.Unmarshal(raw, &rec) == nil {
			moves, err := hooks.Received(dir)
			if err != nil {
				keep = true
				d.Log.Error("what a push moved cannot be read; kept", "push", filepath.Base(dir), "error", err)
			}
			repo, unreadable := d.Repos.Open(rec.RepoID)
			if unreadable != nil && err == nil && len(moves) > 0 {
				keep = true
				d.Log.Error("a crashed push's repository cannot be read; its events are kept", "push", filepath.Base(dir), "error", unreadable)
			}
			if err == nil && len(moves) > 0 && repo != nil {
				got := transport.Received{PushID: filepath.Base(dir), Moves: moves}
				if err := rec.announce(ctx, d, repo, got); err != nil {
					keep = true
					d.Log.Error("a push's events are still not stored; kept", "push", got.PushID, "error", err)
				} else {
					announced++
					d.Log.Warn("announced a push that had been left unannounced", "repository", rec.RepoID, "push", got.PushID)
				}
			}
		}
		if !keep {
			os.RemoveAll(dir)
		}
		lock.Close()
	}
	tmps, _ := filepath.Glob(filepath.Join(stateDir, transport.TmpPrefix+"*"))
	for _, dir := range tmps {
		if time.Since(lastWrite(dir)) > LeftoverAge {
			os.RemoveAll(dir)
		}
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

// lastWrite is the newest modification time of dir and the files in it.
func lastWrite(dir string) time.Time {
	var last time.Time
	if info, err := os.Stat(dir); err == nil {
		last = info.ModTime()
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.ModTime().After(last) {
			last = info.ModTime()
		}
	}
	return last
}
