// Package maintenance keeps the repositories repacked: one pack with a
// reachability bitmap, so a clone or fetch can send the pack as it is stored
// (pack reuse) instead of counting and compressing every object. That keeps
// a clone's memory close to flat, whatever the repository's size.
//
// A repack never runs inside a request. Pushes mark a repository; the
// repacker repacks it once no push has come for Debounce. A sweep every
// Interval marks every repository that is not packed yet (the REST writes,
// a restart, a failed repack). One repack runs at a time.
package maintenance

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
)

// Config is what every repack runs with: one thread and bounded caches, as
// the request path. A large blob is stored as it is rather than searched for
// deltas, and existing deltas are reused (no -f), so a repack mostly copies.
var Config = [][2]string{
	{"pack.threads", "1"},
	{"pack.windowMemory", "64m"},
	{"pack.deltaCacheSize", "16m"},
	{"core.deltaBaseCacheLimit", "16m"},
	{"core.packedGitLimit", "16m"},
	{"core.packedGitWindowSize", "1m"},
	{"core.bigFileThreshold", "8m"},
	{"pack.writeBitmapHashCache", "true"},
	{"repack.updateServerInfo", "false"},
	{"gc.auto", "0"},
	{"safe.directory", "*"},
}

// CruftExpiration is how long an unreachable object is kept, in a cruft
// pack, before a repack drops it.
const CruftExpiration = "2.weeks.ago"

// Repacker repacks marked repositories, one at a time.
type Repacker struct {
	Store    *gitrepo.Store
	Log      *slog.Logger
	Debounce time.Duration
	Interval time.Duration
	// Timeout bounds one repack; zero is one hour.
	Timeout time.Duration
	// Done, when set, is called after every repack (tests).
	Done func(id string, err error)
	// Lock, when set, is taken around every repack and shared with any
	// other process on the same volume (a start-first deploy runs two), so
	// two repacks never run at once. ok false means another holds it.
	Lock func(ctx context.Context) (unlock func(), ok bool, err error)

	once sync.Once
	mu   sync.Mutex
	due  map[string]time.Time
	wake chan struct{}
}

func (r *Repacker) init() {
	r.once.Do(func() {
		r.due = map[string]time.Time{}
		r.wake = make(chan struct{}, 1)
	})
}

// Pushed marks the repository a push moved. It is an events.PushListener
// and returns at once.
func (r *Repacker) Pushed(repoID string, _ []refrules.Command) { r.Mark(repoID, r.Debounce) }

// Mark makes the repository due after delay; a later mark moves it later.
func (r *Repacker) Mark(id string, delay time.Duration) {
	r.init()
	r.mu.Lock()
	r.due[id] = time.Now().Add(delay)
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Run repacks due repositories until ctx ends. The first sweep runs at once.
func (r *Repacker) Run(ctx context.Context) {
	r.init()
	interval := r.Interval
	if interval <= 0 {
		interval = 6 * time.Hour
	}
	sweep := time.NewTicker(interval)
	defer sweep.Stop()
	r.sweep()
	for {
		id, wait := r.next()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-r.wake:
		case <-sweep.C:
			r.sweep()
		case <-timer.C:
			if id != "" {
				r.mu.Lock()
				ready := !time.Now().Before(r.due[id])
				if ready {
					delete(r.due, id)
				}
				r.mu.Unlock()
				if ready {
					err := r.Repack(ctx, id)
					if r.Done != nil {
						r.Done(id, err)
					}
				}
			}
		}
		timer.Stop()
	}
}

// next is the earliest due repository and how long until it is due.
func (r *Repacker) next() (string, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var id string
	var at time.Time
	for k, t := range r.due {
		if id == "" || t.Before(at) {
			id, at = k, t
		}
	}
	if id == "" {
		return "", time.Hour
	}
	return id, max(0, time.Until(at))
}

// sweep marks every repository that is not packed yet.
func (r *Repacker) sweep() {
	ids, err := r.Store.List()
	if err != nil {
		r.log().Warn("repack sweep: cannot list the repositories", "err", err)
		return
	}
	for _, id := range ids {
		if repo, _ := r.Store.Open(id); repo != nil && NeedsRepack(repo) {
			r.Mark(id, 0)
		}
	}
}

// Repack packs one repository: every reachable object into one pack with a
// bitmap, the unreachable ones into a cruft pack (dropped after
// CruftExpiration), and the refs into packed-refs. A repository that is gone
// or has no objects is left alone.
func (r *Repacker) Repack(ctx context.Context, id string) error {
	repo, err := r.Store.Open(id)
	if err != nil {
		r.log().Warn("repack failed", "repo", id, "err", err)
		return err
	}
	if repo == nil {
		return nil
	}
	if r.Lock != nil {
		unlock, ok, err := r.Lock(ctx)
		if err != nil {
			r.Mark(id, r.Debounce)
			return err
		}
		if !ok {
			// The other process repacks; try again later.
			r.Mark(id, max(r.Debounce, time.Second))
			return nil
		}
		defer unlock()
	}
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = time.Hour
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	args := []string{}
	for _, kv := range Config {
		args = append(args, "-c", kv[0]+"="+kv[1])
	}
	if _, err := repo.Run(ctx, nil, append(args, "pack-refs", "--all", "--prune")...); err != nil {
		r.log().Warn("pack-refs failed", "repo", id, "err", err)
		return err
	}
	if _, err := repo.Run(ctx, nil, append(args, "repack", "-a", "-d", "-b", "-q",
		"--cruft", "--cruft-expiration="+CruftExpiration)...); err != nil {
		r.log().Warn("repack failed", "repo", id, "err", err)
		return err
	}
	r.log().Info("repacked", "repo", id, "took", time.Since(start).Round(time.Millisecond))
	return nil
}

func (r *Repacker) log() *slog.Logger {
	if r.Log != nil {
		return r.Log
	}
	return slog.Default()
}

// NeedsRepack reports a repository that is not one bitmapped pack yet: it
// has loose objects, more than one pack besides cruft packs, or no bitmap.
// An empty repository needs nothing.
func NeedsRepack(repo *gitrepo.Repo) bool {
	packs, bitmaps := 0, 0
	entries, _ := os.ReadDir(filepath.Join(repo.Dir, "objects", "pack"))
	names := map[string]bool{}
	for _, e := range entries {
		names[e.Name()] = true
	}
	for name := range names {
		base, ok := strings.CutSuffix(name, ".pack")
		if !ok || names[base+".mtimes"] {
			continue
		}
		packs++
		if names[base+".bitmap"] {
			bitmaps++
		}
	}
	return loose(repo) > 0 || packs > 1 || packs != bitmaps
}

// loose counts the loose objects, as count-objects does.
func loose(repo *gitrepo.Repo) int {
	out, err := repo.Run(context.Background(), nil, "count-objects", "-v")
	if err != nil {
		return 0
	}
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(line, "count: "); ok {
			n, _ := strconv.Atoi(strings.TrimSpace(v))
			return n
		}
	}
	return 0
}
