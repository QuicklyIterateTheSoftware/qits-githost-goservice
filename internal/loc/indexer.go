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

// scanTimeout bounds one scan.
const scanTimeout = 10 * time.Minute

// Indexer counts commits on one goroutine of its own, off the request and
// push paths, so the first read after a push finds the count stored. The
// waiting work is never dropped: it is coalesced per repository and branch,
// so a newer tip of a branch replaces an older one still waiting, whose count
// no reader would ask for first. It is in memory: a restart drops it, and
// the per-repository /loc counts on a miss anyway.
type Indexer struct {
	Repos *gitrepo.Store
	Store *Store
	Log   *slog.Logger

	once    sync.Once
	mu      sync.Mutex
	pending map[string]Key
	order   []string
	wake    chan struct{}
}

func (ix *Indexer) put(slot string, k Key) {
	ix.once.Do(func() {
		ix.pending = map[string]Key{}
		ix.wake = make(chan struct{}, 1)
		go ix.run()
	})
	ix.mu.Lock()
	if _, waiting := ix.pending[slot]; !waiting {
		ix.order = append(ix.order, slot)
	}
	ix.pending[slot] = k
	ix.mu.Unlock()
	select {
	case ix.wake <- struct{}{}:
	default:
	}
}

// Enqueue hands one commit to the worker and returns at once.
func (ix *Indexer) Enqueue(repoID, sha string) {
	ix.put(repoID+"\x00commit\x00"+sha, Key{repoID, sha})
}

// Pushed queues the new tip of every branch a push created or moved. It is
// an events.PushListener.
func (ix *Indexer) Pushed(repoID string, moves []refrules.Command) {
	for _, m := range moves {
		if !strings.HasPrefix(m.Ref, "refs/heads/") || m.New == gitrepo.ZeroSHA || m.New == "" {
			continue
		}
		ix.put(repoID+"\x00ref\x00"+m.Ref, Key{repoID, m.New})
	}
}

// Waiting is how many counts wait.
func (ix *Indexer) Waiting() int {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return len(ix.pending)
}

func (ix *Indexer) take() (Key, bool) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	for len(ix.order) > 0 {
		slot := ix.order[0]
		ix.order = ix.order[1:]
		if k, ok := ix.pending[slot]; ok {
			delete(ix.pending, slot)
			return k, true
		}
	}
	return Key{}, false
}

func (ix *Indexer) run() {
	for {
		k, ok := ix.take()
		if !ok {
			<-ix.wake
			continue
		}
		ix.index(k)
	}
}

func (ix *Indexer) index(k Key) {
	ctx, cancel := context.WithTimeout(context.Background(), scanTimeout)
	defer cancel()
	if _, ok := ix.Store.Find(ctx, k.RepositoryID, k.CommitSHA); ok {
		return // a push or a reader got here first
	}
	repo, err := ix.Repos.Open(k.RepositoryID)
	if err != nil {
		ix.Log.Warn("could not count lines; the first read will", "repository", k.RepositoryID, "commit", k.CommitSHA, "error", err)
		return
	}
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
