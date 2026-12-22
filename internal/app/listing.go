package app

import (
	"sync"
	"time"
)

// RelogUnreadable is how long a repository that cannot be read stays quiet
// in the log of the listings after a line. They are asked often, and one
// damaged repository is in each answer.
const RelogUnreadable = time.Hour

// unreadableLog is when each unreadable repository was last logged.
type unreadableLog struct {
	mu sync.Mutex
	at map[string]time.Time
}

// ListRepositories is Repos.List, with the unreadable repositories logged
// (LogUnreadable). A listing answers them marked, never without them.
func (d *Deps) ListRepositories() (ids []string, unreadable map[string]error, err error) {
	ids, unreadable, err = d.Repos.List()
	for _, id := range ids {
		if fault := unreadable[id]; fault != nil {
			d.LogUnreadable(id, fault)
		}
	}
	return ids, unreadable, err
}

// LogUnreadable logs that a listing found repository id unreadable, and why:
// the first time, and again after RelogUnreadable.
func (d *Deps) LogUnreadable(id string, fault error) {
	l := &d.unreadable
	l.mu.Lock()
	defer l.mu.Unlock()
	if last, ok := l.at[id]; ok && time.Since(last) < RelogUnreadable {
		return
	}
	if l.at == nil {
		l.at = map[string]time.Time{}
	}
	l.at[id] = time.Now()
	d.Log.Error("a listed repository cannot be read", "repository", id, "error", fault)
}
