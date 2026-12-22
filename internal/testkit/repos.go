package testkit

import (
	"bytes"
	"log/slog"
	"os"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
)

// Repo opens repository id of store: nil when there is none. One that cannot
// be read fails the test.
func Repo(t testing.TB, store *gitrepo.Store, id string) *gitrepo.Repo {
	t.Helper()
	repo, err := store.Open(id)
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

// Unreadable puts a symbolic link to itself in the place of repository id's
// directory, until the returned function (or the test's end) puts the
// directory back. Every read of it then fails with ELOOP, which is an error
// for root too, as file permissions are not.
func Unreadable(t testing.TB, store *gitrepo.Store, id string) (restore func()) {
	t.Helper()
	dir := store.Path(id)
	aside := dir + ".aside"
	if err := os.Rename(dir, aside); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, dir); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	restore = func() {
		once.Do(func() {
			_ = os.Remove(dir)
			_ = os.Rename(aside, dir)
		})
	}
	t.Cleanup(restore)
	return restore
}

// Log is what the service logged.
type Log struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *Log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

// Take returns what was logged since the last Take.
func (l *Log) Take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	defer l.buf.Reset()
	return l.buf.String()
}

// KeepLog makes the handlers log to the Log it returns.
func (e *Env) KeepLog() *Log {
	l := &Log{}
	e.Deps.Log = slog.New(slog.NewTextHandler(l, nil))
	return l
}
