package server_test

import (
	"bytes"
	"strings"
	"sync"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// logSink is a log git's goroutines may write while a test reads.
type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *logSink) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// The line names the repository as the push addressed it, and who pushed (qits-5113).
func TestARefusedPushIsLoggedWithTheRepositorysNameAndTheSubject(t *testing.T) {
	logs := &logSink{}
	env := testkit.Start(t, testkit.Options{Log: logs, Config: func(c *config.Config) { c.StorageClient = storage }})
	f := &fixture{Env: env, storage: env.Idp.Mint(t, []string{"qits:system", "clients/" + storage}, nil),
		system: env.Idp.Mint(t, []string{"qits:system"}, nil)}
	if res, body := f.Request(t, "PUT", "/git/"+repoID, f.storage, `{"defaultBranch":"main"}`); res.StatusCode != 201 {
		t.Fatalf("create: %d %s", res.StatusCode, body)
	}
	if res, body := f.Request(t, "PUT", "/git/"+repoID+"/names", f.storage,
		`{"projectId":"`+projectID+`","projectSlug":"contract","names":["contract-service"],"revision":1}`); res.StatusCode != 200 {
		t.Fatalf("names: %d %s", res.StatusCode, body)
	}
	url := f.URL + "/git/contract/contract-service"
	dir := t.TempDir()
	f.MustGit(t, dir, f.system, "init", "-q")
	f.MustGit(t, dir, f.system, "commit", "-q", "--allow-empty", "-m", "feat(contract-1): seed")
	f.MustGit(t, dir, f.system, "push", "-q", url, "HEAD:refs/heads/main")
	f.MustGit(t, dir, f.system, "commit", "-q", "--allow-empty", "-m", "a subject of no form")
	out, err := f.Git(t, dir, f.system, "push", url, "HEAD:refs/heads/ticket/x")
	if err == nil || !strings.Contains(out, "commit message matches no accepted form") {
		t.Fatalf("%v %s", err, out)
	}
	log := logs.String()
	if strings.Count(log, `msg="push refused"`) != 1 ||
		!strings.Contains(log, `msg="push refused" repository=contract-service branch=ticket/x subject=test-subject rule="commit message" commits=1`) {
		t.Fatalf("logged %s", log)
	}
	if strings.Contains(log, f.system) || strings.Contains(log, "a subject of no form") {
		t.Fatalf("too much in the log: %s", log)
	}
}
