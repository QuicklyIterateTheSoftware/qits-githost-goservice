package loc

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
)

// Count scans commit and returns the payload to store and answer.
func Count(ctx context.Context, repo *gitrepo.Repo, commit string) (string, error) {
	languages, err := Scan(ctx, repo, commit)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(Summary{CommitSHA: commit, Languages: languages})
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

// queueSize bounds the waiting scans. Past it a scan is dropped: the
// per-repository /loc counts on a miss anyway, so a dropped scan costs
// latency, never an answer.
const queueSize = 1024

// scanTimeout bounds one scan.
const scanTimeout = 10 * time.Minute

// Indexer counts commits on one goroutine of its own, off the request and
// push paths, so the first read after a push finds the count stored. The
// queue is in memory: a restart drops it, which is fine for the same reason.
type Indexer struct {
	Repos *gitrepo.Store
	Store *Store
	Log   *slog.Logger

	once  sync.Once
	queue chan Key
}

// Enqueue hands one commit to the worker and returns at once.
func (ix *Indexer) Enqueue(repoID, sha string) {
	ix.once.Do(func() {
		ix.queue = make(chan Key, queueSize)
		go ix.run()
	})
	select {
	case ix.queue <- Key{repoID, sha}:
	default:
		ix.Log.Warn("the line count queue is full; dropping a count", "repository", repoID, "commit", sha)
	}
}

// Pushed queues the new tip of every branch a push created or moved, once
// per commit. It is the events.PushListener the announcer calls.
func (ix *Indexer) Pushed(repoID string, moves []refrules.Command) {
	seen := map[string]bool{}
	for _, m := range moves {
		if !strings.HasPrefix(m.Ref, "refs/heads/") || m.New == gitrepo.ZeroSHA || m.New == "" || seen[m.New] {
			continue
		}
		seen[m.New] = true
		ix.Enqueue(repoID, m.New)
	}
}

func (ix *Indexer) run() {
	for k := range ix.queue {
		ix.index(k)
	}
}

func (ix *Indexer) index(k Key) {
	ctx, cancel := context.WithTimeout(context.Background(), scanTimeout)
	defer cancel()
	if _, ok := ix.Store.Find(ctx, k.RepositoryID, k.CommitSHA); ok {
		return // a push or a reader got here first
	}
	repo := ix.Repos.Open(k.RepositoryID)
	if repo == nil {
		return // deleted since; nothing to count
	}
	commit, ok, err := repo.ResolveCommit(ctx, k.CommitSHA)
	if err == nil && !ok {
		return
	}
	var payload string
	if err == nil {
		payload, err = Count(ctx, repo, commit)
	}
	if err != nil {
		ix.Log.Warn("could not count lines; the first read will", "repository", k.RepositoryID, "commit", k.CommitSHA, "error", err)
		return
	}
	ix.Store.SaveQuietly(ctx, k.RepositoryID, commit, payload)
}
