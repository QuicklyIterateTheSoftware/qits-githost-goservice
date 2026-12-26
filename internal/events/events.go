// Package events announces every ref move as a domain event, with the Java
// githost's names and payloads: SCMPublishCommit, SCMPublishTag,
// SCMDeleteBranch and SCMDeleteTag. They go out through
// qits-eventstream-golib, whose outbox keeps an event that qits-events could
// not take at once.
package events

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
)

// The names of every event this service publishes.
const (
	PublishCommit = "SCMPublishCommit"
	PublishTag    = "SCMPublishTag"
	DeleteBranch  = "SCMDeleteBranch"
	DeleteTag     = "SCMDeleteTag"

	RepositoryArchived   = "RepositoryArchived"
	RepositoryUnarchived = "RepositoryUnarchived"
	RepositoryRenamed    = "RepositoryRenamed"
	RepositoryDeleted    = "RepositoryDeleted"
)

// Keeps is how long qits-events keeps each of them: the publisher decides. What
// consumers rebuild their state from is for good; the rest is kept at least 8
// days, as waits read 7 days back (qits-5391).
var Keeps = map[string]eventstream.Keep{
	PublishCommit:        month,
	PublishTag:           month,
	DeleteBranch:         month,
	DeleteTag:            month,
	RepositoryArchived:   month,
	RepositoryUnarchived: month,
	RepositoryRenamed:    eventstream.KeepForever,
	RepositoryDeleted:    month,
}

var month = eventstream.KeepDays(30)

// Publisher takes an event; *eventstream.Bus is one.
type Publisher interface {
	Publish(ctx context.Context, e eventstream.Event) (string, error)
}

// Publish sends e over bus with the retention Keeps has for its name. A name
// without one is an error and is not published.
func Publish(ctx context.Context, bus Publisher, e eventstream.Event) (string, error) {
	keep, ok := Keeps[e.Name]
	if !ok {
		return "", fmt.Errorf("event %q has no declared retention", e.Name)
	}
	e.Keep = keep
	return bus.Publish(ctx, e)
}

// Address is the repository a move happened in, and the public address it
// was reached by: ProjectID and RepoName are empty on the id-addressed scheme
// and then left out of the payload.
type Address struct {
	RepoID    string
	ProjectID string
	RepoName  string
}

// Announcer turns ref moves into events.
type Announcer struct {
	Bus Publisher
	Log *slog.Logger
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	// Listeners hear of every move before the events go out.
	Listeners []PushListener
	// Slugs, when set, name the project by its slug (qits-3499, as the Java
	// githost's qits-2951 did): the address's project segment, a slug or an
	// id, goes out as the slug this host holds for it.
	Slugs Slugs
}

// Slugs name a project by its slug. ok is false for a project segment with
// no held slug (a slug among them), which then goes out as addressed.
type Slugs interface {
	SlugOf(ctx context.Context, project string) (slug string, ok bool, err error)
}

// slugged is addr with its project named by its slug: a segment with no held
// slug, or one whose read failed, goes out as addressed.
func (a *Announcer) slugged(ctx context.Context, addr Address) Address {
	if a.Slugs == nil || addr.ProjectID == "" {
		return addr
	}
	ctx, done := context.WithTimeout(ctx, readTimeout)
	defer done()
	slug, ok, err := a.Slugs.SlugOf(ctx, addr.ProjectID)
	if err != nil {
		a.log().Warn("the project's slug could not be read; the events name it as addressed",
			"repository", addr.RepoID, "project", addr.ProjectID, "error", err)
		return addr
	}
	if ok && slug != "" {
		addr.ProjectID = slug
	}
	return addr
}

// The payloads, field for field the Java records (bus/PostReceiveEvents).
// Optional fields are pointers and left out when nil, as the platform's
// canonical JSON leaves out nulls.

type commitPayload struct {
	RepoID      string   `json:"repoId"`
	ProjectID   *string  `json:"projectId,omitempty"`
	RepoName    *string  `json:"repoName,omitempty"`
	Branch      string   `json:"branch"`
	OldSHA      string   `json:"oldSha"`
	SHA         string   `json:"sha"`
	Parents     []string `json:"parents"`
	AuthorName  *string  `json:"authorName,omitempty"`
	AuthorEmail *string  `json:"authorEmail,omitempty"`
	AuthoredAt  *string  `json:"authoredAt,omitempty"`
	CommittedAt *string  `json:"committedAt,omitempty"`
	Message     string   `json:"message"`
	// MessageTruncated is true when Message was cut to MaxCommitMessage
	// (qits-3631), and left out otherwise.
	MessageTruncated *bool  `json:"messageTruncated,omitempty"`
	ReceivedAt       string `json:"receivedAt"`
}

// MaxCommitMessage is the most of a commit message, in bytes, that
// SCMPublishCommit carries (qits-3631). Messages of up to 1.8 MiB ran
// qits-events catch-up pages out of heap (qits-3599) and every consumer paid
// for them; no consumer reads more than the subject, which matches item ids,
// so 16 KiB keeps the subject and a generous body. The full text stays with
// the git host.
const MaxCommitMessage = 16 << 10

// CapMessage cuts message to at most limit bytes without splitting a UTF-8
// character, and says whether it cut. A message that fits is returned as is.
func CapMessage(message string, limit int) (string, bool) {
	if len(message) <= limit {
		return message, false
	}
	cut := limit
	// Step back over continuation bytes to the start of the character the
	// limit falls in, which then does not fit and is left out.
	for cut > 0 && !utf8.RuneStart(message[cut]) {
		cut--
	}
	return message[:cut], true
}

type tagPayload struct {
	RepoID      string  `json:"repoId"`
	ProjectID   *string `json:"projectId,omitempty"`
	RepoName    *string `json:"repoName,omitempty"`
	TagName     string  `json:"tagName"`
	SHA         string  `json:"sha"`
	TargetSHA   string  `json:"targetSha"`
	TaggerName  *string `json:"taggerName,omitempty"`
	TaggerEmail *string `json:"taggerEmail,omitempty"`
	Message     *string `json:"message,omitempty"`
	Annotated   bool    `json:"annotated"`
	ReceivedAt  string  `json:"receivedAt"`
}

type deleteBranchPayload struct {
	RepoID     string  `json:"repoId"`
	ProjectID  *string `json:"projectId,omitempty"`
	RepoName   *string `json:"repoName,omitempty"`
	Branch     string  `json:"branch"`
	SHA        string  `json:"sha"`
	ReceivedAt string  `json:"receivedAt"`
}

type deleteTagPayload struct {
	RepoID     string  `json:"repoId"`
	ProjectID  *string `json:"projectId,omitempty"`
	RepoName   *string `json:"repoName,omitempty"`
	TagName    string  `json:"tagName"`
	SHA        string  `json:"sha"`
	ReceivedAt string  `json:"receivedAt"`
}

// Push says how one push's moves are announced.
type Push struct {
	// ID names the push; each event's id derives from it and the move
	// (EventID), so announcing the same push again publishes the same ids.
	// Empty gives random ids.
	ID string
	// Parent is the parent event; empty takes the context's causation.
	Parent string
	// At is when the push was received; zero is now.
	At time.Time
}

// Announce publishes one event per moved branch or tag ref; other refs
// (notes, for example) are not announced. A failure is logged and never
// returned: an announcement must not fail the move it reports. The refs have
// moved, so it also goes on when the caller of ctx leaves.
func (a *Announcer) Announce(ctx context.Context, repo *gitrepo.Repo, addr Address, moves []refrules.Command) int {
	sent, _ := a.AnnouncePush(context.WithoutCancel(ctx), repo, addr, moves, Push{})
	return sent
}

// readTimeout bounds what is read for one event. It is per ref, so that a push
// of many refs is not cut short, and outlasts the patience of the database
// pool (db.Patience, 14 s).
const readTimeout = 20 * time.Second

// AnnouncePush is Announce for one push, but ends with ctx. It returns an
// error when a move could not be read, or its event neither delivered nor
// stored in the outbox, so the caller can keep the push's record and announce
// it again later. A move to an object the repository does not hold is only
// logged: no later try would find it.
func (a *Announcer) AnnouncePush(ctx context.Context, repo *gitrepo.Repo, addr Address, moves []refrules.Command, p Push) (int, error) {
	a.tellListener(addr, moves)
	addr = a.slugged(ctx, addr)
	receivedAt := p.At
	if receivedAt.IsZero() {
		now := time.Now
		if a.Now != nil {
			now = a.Now
		}
		receivedAt = now()
	}
	receivedAt = receivedAt.UTC()
	sent := 0
	var failed error
	for _, m := range moves {
		e, gone, err := build(ctx, repo, addr, m, receivedAt)
		if gone {
			a.log().Warn("no event for a ref move", "repository", addr.RepoID, "ref", m.Ref, "error", err)
			continue
		}
		if err != nil {
			a.log().Error("could not read a ref move for its event", "repository", addr.RepoID, "ref", m.Ref, "error", err)
			failed = err
			continue
		}
		if e == nil {
			continue
		}
		if p.ID != "" {
			e.ID = EventID(p.ID, m)
		}
		e.ParentID = p.Parent
		if _, err := Publish(ctx, a.Bus, *e); err != nil {
			a.log().Error("could not publish", "event", e.Name, "repository", addr.RepoID, "ref", m.Ref, "error", err)
			failed = err
			continue
		}
		sent++
	}
	return sent, failed
}

// build is Build within readTimeout. gone says that it failed because the
// object the ref moved to, or the one its tag names, is not in repo.
func build(ctx context.Context, repo *gitrepo.Repo, addr Address, m refrules.Command, at time.Time) (e *eventstream.Event, gone bool, err error) {
	ctx, done := context.WithTimeout(ctx, readTimeout)
	defer done()
	if e, err = Build(ctx, repo, addr, m, at); err == nil {
		return e, false, nil
	}
	if gone = repo.Lacks(ctx, m.New); !gone {
		if t, terr := ReadTag(ctx, repo, m.New); terr == nil {
			gone = repo.Lacks(ctx, t.Object)
		}
	}
	return nil, gone, err
}

// EventID is the id of the event for move m of push pushID: a version 8
// UUID from their sha256, the same every time.
func EventID(pushID string, m refrules.Command) string {
	sum := sha256.Sum256([]byte(pushID + "\x00" + m.Ref + "\x00" + m.Old + "\x00" + m.New))
	b := sum[:16]
	b[6] = b[6]&0x0f | 0x80
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func (a *Announcer) log() *slog.Logger {
	if a.Log != nil {
		return a.Log
	}
	return slog.Default()
}

// Build makes the event for one ref move, or nil for a ref that is neither
// a branch nor a tag.
func Build(ctx context.Context, repo *gitrepo.Repo, addr Address, m refrules.Command, receivedAt time.Time) (*eventstream.Event, error) {
	at := JavaInstant(receivedAt)
	project, name := optional(addr.ProjectID), optional(addr.RepoName)
	deleted := m.New == gitrepo.ZeroSHA
	event := func(n string, payload any) *eventstream.Event {
		return &eventstream.Event{Name: n, OccurredAt: receivedAt, Payload: payload}
	}
	if branch, ok := strings.CutPrefix(m.Ref, "refs/heads/"); ok {
		if deleted {
			return event(DeleteBranch, deleteBranchPayload{addr.RepoID, project, name, branch, m.Old, at}), nil
		}
		c, err := ReadCommit(ctx, repo, m.New)
		if err != nil {
			return nil, err
		}
		p := commitPayload{
			RepoID: addr.RepoID, ProjectID: project, RepoName: name, Branch: branch,
			OldSHA: m.Old, SHA: m.New, Parents: c.Parents, ReceivedAt: at,
		}
		var truncated bool
		if p.Message, truncated = CapMessage(c.Message, MaxCommitMessage); truncated {
			p.MessageTruncated = &truncated
		}
		if c.Author != nil {
			p.AuthorName, p.AuthorEmail = &c.Author.Name, &c.Author.Email
			authored := JavaInstant(c.Author.When)
			p.AuthoredAt = &authored
		}
		if c.Committer != nil {
			committed := JavaInstant(c.Committer.When)
			p.CommittedAt = &committed
		}
		return event(PublishCommit, p), nil
	}
	if tag, ok := strings.CutPrefix(m.Ref, "refs/tags/"); ok {
		if deleted {
			return event(DeleteTag, deleteTagPayload{addr.RepoID, project, name, tag, m.Old, at}), nil
		}
		p := tagPayload{RepoID: addr.RepoID, ProjectID: project, RepoName: name, TagName: tag, SHA: m.New, TargetSHA: m.New, ReceivedAt: at}
		kind, err := repo.Run(ctx, nil, "cat-file", "-t", m.New)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(string(kind)) == "tag" {
			t, err := ReadTag(ctx, repo, m.New)
			if err != nil {
				return nil, err
			}
			target, err := repo.Run(ctx, nil, "rev-parse", "--verify", m.New+"^{}")
			if err != nil {
				return nil, err
			}
			p.TargetSHA = strings.TrimSpace(string(target))
			p.Message = &t.Message
			p.Annotated = true
			if t.Tagger != nil {
				p.TaggerName, p.TaggerEmail = &t.Tagger.Name, &t.Tagger.Email
			}
		}
		return event(PublishTag, p), nil
	}
	return nil, nil
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// JavaInstant writes t as java.time.Instant.toString does: UTC, and the
// fraction in groups of three digits, none when it is zero.
func JavaInstant(t time.Time) string {
	t = t.UTC()
	base := t.Format("2006-01-02T15:04:05")
	n := t.Nanosecond()
	switch {
	case n == 0:
		return base + "Z"
	case n%1_000_000 == 0:
		return fmt.Sprintf("%s.%03dZ", base, n/1_000_000)
	case n%1_000 == 0:
		return fmt.Sprintf("%s.%06dZ", base, n/1_000)
	}
	return fmt.Sprintf("%s.%09dZ", base, n)
}

// Person is an author, committer or tagger line.
type Person struct {
	Name  string
	Email string
	When  time.Time
}

// Commit is the part of a commit object the events read.
type Commit struct {
	Tree      string
	Parents   []string
	Author    *Person
	Committer *Person
	Message   string
}

// Tag is the part of a tag object the events read.
type Tag struct {
	Object  string
	Type    string
	Name    string
	Tagger  *Person
	Message string
}

// ReadCommit parses commit sha.
func ReadCommit(ctx context.Context, repo *gitrepo.Repo, sha string) (Commit, error) {
	raw, err := repo.Run(ctx, nil, "cat-file", "commit", sha)
	if err != nil {
		return Commit{}, err
	}
	head, message := split(raw)
	c := Commit{Parents: []string{}, Message: message}
	for _, line := range head {
		key, value, _ := strings.Cut(line, " ")
		switch key {
		case "tree":
			c.Tree = value
		case "parent":
			c.Parents = append(c.Parents, value)
		case "author":
			c.Author = person(value)
		case "committer":
			c.Committer = person(value)
		}
	}
	return c, nil
}

// ReadTag parses annotated tag sha.
func ReadTag(ctx context.Context, repo *gitrepo.Repo, sha string) (Tag, error) {
	raw, err := repo.Run(ctx, nil, "cat-file", "tag", sha)
	if err != nil {
		return Tag{}, err
	}
	head, message := split(raw)
	t := Tag{Message: message}
	for _, line := range head {
		key, value, _ := strings.Cut(line, " ")
		switch key {
		case "object":
			t.Object = value
		case "type":
			t.Type = value
		case "tag":
			t.Name = value
		case "tagger":
			t.Tagger = person(value)
		}
	}
	return t, nil
}

// split cuts a raw object into its header lines and its message. Header
// continuation lines (a gpgsig, for example) start with a space and are
// skipped.
func split(raw []byte) ([]string, string) {
	head, message, _ := bytes.Cut(raw, []byte("\n\n"))
	var lines []string
	for _, line := range strings.Split(string(head), "\n") {
		if line != "" && !strings.HasPrefix(line, " ") {
			lines = append(lines, line)
		}
	}
	return lines, string(message)
}

// person reads "Name <email> 1700000000 +0100".
func person(value string) *Person {
	lt := strings.IndexByte(value, '<')
	gt := strings.LastIndexByte(value, '>')
	if lt < 0 || gt < lt {
		return nil
	}
	p := &Person{Name: strings.TrimSpace(value[:lt]), Email: value[lt+1 : gt]}
	fields := strings.Fields(value[gt+1:])
	if len(fields) >= 1 {
		if secs, err := strconv.ParseInt(fields[0], 10, 64); err == nil {
			p.When = time.Unix(secs, 0).UTC()
		}
	}
	return p
}
