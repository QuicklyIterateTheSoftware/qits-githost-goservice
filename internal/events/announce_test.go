package events_test

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

type bus struct {
	mu   sync.Mutex
	sent []eventstream.Event
	fail error
}

func (b *bus) Publish(_ context.Context, e eventstream.Event) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fail != nil {
		return "", b.fail
	}
	b.sent = append(b.sent, e)
	return "id", nil
}

type listener struct{ heard []string }

func (l *listener) Pushed(repoID string, moves []refrules.Command) {
	for _, m := range moves {
		l.heard = append(l.heard, repoID+" "+m.Ref)
	}
}

func mustJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func repository(t *testing.T) *gitrepo.Repo {
	t.Helper()
	s, err := gitrepo.NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := s.Create(context.Background(), "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	return repo
}

func run(t *testing.T, repo *gitrepo.Repo, args ...string) string {
	t.Helper()
	out, err := repo.RunEnv(context.Background(), testkit.Ident, nil, args...)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

// looseObject writes a loose object whose header says kind but whose
// compressed body is cut short, as a disk fault leaves it, and returns its
// name.
func looseObject(t *testing.T, repo *gitrepo.Repo, kind string) string {
	t.Helper()
	full := []byte(kind + " 100\x00" + strings.Repeat("z", 100))
	sum := sha1.Sum(full)
	sha := hex.EncodeToString(sum[:])
	var buf bytes.Buffer
	w, _ := zlib.NewWriterLevel(&buf, zlib.NoCompression)
	w.Write(full)
	w.Close()
	dir := filepath.Join(repo.Dir, "objects", sha[:2])
	os.MkdirAll(dir, 0o755)
	if err := os.WriteFile(filepath.Join(dir, sha[2:]), buf.Bytes()[:40], 0o444); err != nil {
		t.Fatal(err)
	}
	return sha
}

func TestAnnouncePush(t *testing.T) {
	ctx := context.Background()
	repo := repository(t)
	commit := testkit.Commit(t, repo, "", testkit.Text(map[string]string{"a": "a\n"}), nil, "feat(qits-1): a")
	testkit.SetRef(t, repo, "refs/heads/main", commit)
	run(t, repo, "tag", "-a", "-m", "release one", "v1", commit)
	annotated := run(t, repo, "rev-parse", "refs/tags/v1")
	clock := time.Date(2026, 12, 4, 12, 0, 0, 0, time.FixedZone("CET", 3600))
	b := &bus{}
	l := &listener{}
	a := &events.Announcer{Bus: b, Now: func() time.Time { return clock }, Listeners: []events.PushListener{l}}
	zero := gitrepo.ZeroSHA
	missing := strings.Repeat("9", 40)
	moves := []refrules.Command{
		{Old: zero, New: commit, Ref: "refs/heads/main"},
		{Old: zero, New: commit, Ref: "refs/tags/light"},
		{Old: zero, New: annotated, Ref: "refs/tags/v1"},
		{Old: zero, New: commit, Ref: "refs/notes/commits"}, // no event
		{Old: zero, New: missing, Ref: "refs/heads/lost"},   // no commit: no event
		{Old: zero, New: missing, Ref: "refs/tags/lost"},
		{Old: commit, New: zero, Ref: "refs/heads/old"},
	}
	sent, err := a.AnnouncePush(ctx, repo, events.Address{RepoID: "r1"}, moves, events.Push{ID: "push-1", Parent: "cause"})
	if err != nil || sent != 4 {
		t.Fatalf("sent %d %v", sent, err)
	}
	if len(l.heard) != len(moves) || l.heard[0] != "r1 refs/heads/main" {
		t.Fatalf("listener heard %v", l.heard)
	}
	want := []string{events.PublishCommit, events.PublishTag, events.PublishTag, events.DeleteBranch}
	for i, e := range b.sent {
		if e.Name != want[i] || e.ParentID != "cause" || !e.OccurredAt.Equal(clock) || e.ID != events.EventID("push-1", movesWithEvents(moves)[i]) {
			t.Errorf("event %d: %+v", i, e)
		}
	}
	light := mustJSON(b.sent[1].Payload)
	if !strings.Contains(light, `"targetSha":"`+commit+`"`) || strings.Contains(light, `"annotated":true`) {
		t.Errorf("lightweight tag %s", light)
	}
	tag := mustJSON(b.sent[2].Payload)
	for _, s := range []string{`"targetSha":"` + commit + `"`, `"annotated":true`, `"message":"release one\n"`, `"taggerName":"qits contract"`, `"receivedAt":"2026-12-04T11:00:00Z"`} {
		if !strings.Contains(tag, s) {
			t.Errorf("annotated tag lacks %s: %s", s, tag)
		}
	}

	// A failed publish is returned, after the rest went out.
	b.fail = errors.New("down")
	if sent, err := a.AnnouncePush(ctx, repo, events.Address{RepoID: "r1"}, moves[:1], events.Push{}); sent != 0 || err == nil {
		t.Fatalf("failed publish: %d %v", sent, err)
	}
	if a.Announce(ctx, repo, events.Address{RepoID: "r1"}, moves[:1]) != 0 {
		t.Fatal("announce counted a failed publish")
	}
}

// A read that failed for time or cancellation is returned, so the push's
// record stays; Announce, which has no record, does not end with its caller.
func TestAnnounceWhenTheCallerIsGone(t *testing.T) {
	repo := repository(t)
	commit := testkit.Commit(t, repo, "", testkit.Text(map[string]string{"a": "a\n"}), nil, "feat(qits-1): a")
	moves := []refrules.Command{
		{Old: gitrepo.ZeroSHA, New: commit, Ref: "refs/heads/main"},
		{Old: gitrepo.ZeroSHA, New: commit, Ref: "refs/tags/v1"},
	}
	b := &bus{}
	a := &events.Announcer{Bus: b}
	ctx, leave := context.WithCancel(context.Background())
	leave()
	if sent, err := a.AnnouncePush(ctx, repo, events.Address{RepoID: "r1"}, moves, events.Push{ID: "push-1"}); sent != 0 || !errors.Is(err, context.Canceled) {
		t.Fatalf("sent %d %v", sent, err)
	}
	if sent := a.Announce(ctx, repo, events.Address{RepoID: "r1"}, moves); sent != 2 {
		t.Fatalf("sent %d", sent)
	}
}

// A damaged object is there, so its event is owed; a tag of a commit that is
// not there is given up.
func TestAnnounceTellsDamagedFromMissing(t *testing.T) {
	ctx := context.Background()
	repo := repository(t)
	a := &events.Announcer{Bus: &bus{}}
	announce := func(ref, sha string) error {
		_, err := a.AnnouncePush(ctx, repo, events.Address{RepoID: "r1"}, []refrules.Command{{Old: gitrepo.ZeroSHA, New: sha, Ref: ref}}, events.Push{ID: "p"})
		return err
	}
	if announce("refs/heads/cut", looseObject(t, repo, "commit")) == nil {
		t.Error("a damaged commit was given up")
	}
	body := "object " + strings.Repeat("8", 40) + "\ntype commit\ntag t\ntagger T <t@x> 1767225600 +0000\n\nm\n"
	out, err := repo.Run(ctx, strings.NewReader(body), "hash-object", "-t", "tag", "-w", "--stdin", "--literally")
	if err != nil {
		t.Fatal(err)
	}
	if err := announce("refs/tags/o", strings.TrimSpace(string(out))); err != nil {
		t.Errorf("a tag of a missing commit is owed: %v", err)
	}
}

type slugs map[string]string

func (s slugs) SlugOf(_ context.Context, project string) (string, bool, error) {
	if project == "broken" {
		return "", false, errors.New("down")
	}
	slug, ok := s[project]
	return slug, ok, nil
}

// The project goes out as its held slug; a segment with none, or whose read
// failed, as addressed; an id-addressed push names no project (qits-3499).
func TestAnnounceNamesTheProjectBySlug(t *testing.T) {
	ctx := context.Background()
	repo := repository(t)
	commit := testkit.Commit(t, repo, "", testkit.Text(map[string]string{"a": "a\n"}), nil, "feat(qits-1): a")
	b := &bus{}
	a := &events.Announcer{Bus: b, Slugs: slugs{"8273c743-e0bb-4d93-90d4-391aa10d9151": "qits"}}
	moves := []refrules.Command{
		{Old: gitrepo.ZeroSHA, New: commit, Ref: "refs/heads/main"},
		{Old: gitrepo.ZeroSHA, New: commit, Ref: "refs/tags/v1"},
		{Old: commit, New: gitrepo.ZeroSHA, Ref: "refs/heads/old"},
		{Old: commit, New: gitrepo.ZeroSHA, Ref: "refs/tags/old"},
	}
	for project, want := range map[string]string{
		"8273c743-e0bb-4d93-90d4-391aa10d9151": `"projectId":"qits"`,
		"qits":                                 `"projectId":"qits"`,
		"broken":                               `"projectId":"broken"`,
	} {
		b.sent = nil
		if sent := a.Announce(ctx, repo, events.Address{RepoID: "r1", ProjectID: project, RepoName: "x"}, moves); sent != 4 {
			t.Fatalf("%s: sent %d", project, sent)
		}
		for _, e := range b.sent {
			if p := mustJSON(e.Payload); !strings.Contains(p, want) {
				t.Errorf("%s %s: %s", project, e.Name, p)
			}
		}
	}
	b.sent = nil
	a.Announce(ctx, repo, events.Address{RepoID: "r1"}, moves[:1])
	if p := mustJSON(b.sent[0].Payload); strings.Contains(p, "projectId") {
		t.Errorf("id-addressed: %s", p)
	}
}

// movesWithEvents are the moves of TestAnnouncePush that make an event.
func movesWithEvents(m []refrules.Command) []refrules.Command {
	return []refrules.Command{m[0], m[1], m[2], m[6]}
}

// A tag whose object or target a disk fault damaged makes no event.
func TestBuildFailsOnDamagedTags(t *testing.T) {
	ctx := context.Background()
	repo := repository(t)
	at := time.Now()
	// The tag object itself is cut short.
	broken := looseObject(t, repo, "tag")
	if _, err := events.Build(ctx, repo, events.Address{RepoID: "r1"}, refrules.Command{Old: gitrepo.ZeroSHA, New: broken, Ref: "refs/tags/b"}, at); err == nil {
		t.Fatal("a cut tag object made an event")
	}
	// A whole tag object whose target is not there.
	body := "object " + strings.Repeat("8", 40) + "\ntype commit\ntag t\ntagger T <t@x> 1767225600 +0000\n\nm\n"
	out, err := repo.Run(ctx, strings.NewReader(body), "hash-object", "-t", "tag", "-w", "--stdin", "--literally")
	if err != nil {
		t.Fatal(err)
	}
	orphan := strings.TrimSpace(string(out))
	if _, err := events.Build(ctx, repo, events.Address{RepoID: "r1"}, refrules.Command{Old: gitrepo.ZeroSHA, New: orphan, Ref: "refs/tags/o"}, at); err == nil {
		t.Fatal("a tag of a missing object made an event")
	}
}

func TestReadCommitAndTagRefuseOtherObjects(t *testing.T) {
	ctx := context.Background()
	repo := repository(t)
	commit := testkit.Commit(t, repo, "", nil, nil, "feat(qits-1): empty")
	if _, err := events.ReadTag(ctx, repo, commit); err == nil {
		t.Fatal("read a commit as a tag")
	}
	if _, err := events.ReadCommit(ctx, repo, strings.Repeat("7", 40)); err == nil {
		t.Fatal("read a missing commit")
	}
	// A committer line with no email reads as no committer.
	body := "tree 4b825dc642cb6eb9a060e54bf8d69288fbee4904\nauthor A <a@x> 1767225600 +0000\ncommitter nobody\n\nm\n"
	out, err := repo.Run(ctx, strings.NewReader(body), "hash-object", "-t", "commit", "-w", "--stdin", "--literally")
	if err != nil {
		t.Fatal(err)
	}
	c, err := events.ReadCommit(ctx, repo, strings.TrimSpace(string(out)))
	if err != nil || c.Committer != nil || c.Author == nil || c.Author.Name != "A" {
		t.Fatalf("%+v %v", c, err)
	}
}
