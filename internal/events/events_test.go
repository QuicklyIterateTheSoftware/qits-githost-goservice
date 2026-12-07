package events

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
)

func TestJavaInstant(t *testing.T) {
	cases := map[string]time.Time{
		"2026-12-04T12:44:19Z":           time.Date(2026, 12, 4, 12, 44, 19, 0, time.UTC),
		"2026-12-04T12:44:19.100Z":       time.Date(2026, 12, 4, 12, 44, 19, 100_000_000, time.UTC),
		"2026-12-04T12:44:19.913316Z":    time.Date(2026, 12, 4, 12, 44, 19, 913_316_000, time.UTC),
		"2026-12-04T12:54:04.913316778Z": time.Date(2026, 12, 4, 12, 54, 4, 913_316_778, time.UTC),
		"2026-12-04T11:44:19Z":           time.Date(2026, 12, 4, 12, 44, 19, 0, time.FixedZone("CET", 3600)),
	}
	for want, in := range cases {
		if got := JavaInstant(in); got != want {
			t.Errorf("JavaInstant(%v) = %s, want %s", in, got, want)
		}
	}
}

func TestSplitAndPerson(t *testing.T) {
	raw := []byte("tree abc\nparent p1\nparent p2\nauthor A Person <a@x> 1767225600 +0100\ncommitter C <c@x> 1767225601 -0500\ngpgsig -----BEGIN\n line\n -----END\n\nsubject\n\nbody\n")
	head, message := split(raw)
	if message != "subject\n\nbody\n" {
		t.Fatalf("message %q", message)
	}
	var authors []*Person
	for _, line := range head {
		if len(line) > 7 && line[:7] == "author " {
			authors = append(authors, person(line[7:]))
		}
	}
	if len(authors) != 1 || authors[0].Name != "A Person" || authors[0].Email != "a@x" || JavaInstant(authors[0].When) != "2026-01-01T00:00:00Z" {
		t.Fatalf("%+v", authors)
	}
}

func TestADeletedTagIsSCMDeleteTag(t *testing.T) {
	at := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	ev, err := Build(context.Background(), nil, Address{RepoID: "r", ProjectID: "p", RepoName: "n"},
		refrules.Command{Old: "abc", New: gitrepo.ZeroSHA, Ref: "refs/tags/v1"}, at)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(ev.Payload)
	want := `{"repoId":"r","projectId":"p","repoName":"n","tagName":"v1","sha":"abc","receivedAt":"2026-12-04T12:00:00Z"}`
	if ev.Name != DeleteTag || string(raw) != want {
		t.Fatalf("%s %s", ev.Name, raw)
	}
}

// The announcer logs to its own logger when it has one, else to the default.
func TestAnnouncerLogger(t *testing.T) {
	own := slog.New(slog.NewTextHandler(io.Discard, nil))
	if (&Announcer{Log: own}).log() != own {
		t.Error("its own logger is not used")
	}
	if (&Announcer{}).log() != slog.Default() {
		t.Error("no logger is not the default")
	}
}
