package events_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

// commitEvent pushes a commit with message to main and returns the
// SCMPublishCommit payload as JSON fields.
func commitEvent(t *testing.T, message string) map[string]any {
	t.Helper()
	repo := repository(t)
	first := testkit.Commit(t, repo, "", testkit.Text(map[string]string{"a": "a\n"}), nil, "feat(qits-3631): a")
	// The message goes on stdin: a 2 MiB one is past the argument limit.
	out, err := repo.RunEnv(context.Background(), testkit.Ident, strings.NewReader(message), "commit-tree", "-F", "-", first+"^{tree}")
	if err != nil {
		t.Fatal(err)
	}
	commit := strings.TrimSpace(string(out))
	e, err := events.Build(context.Background(), repo, events.Address{RepoID: "r1"},
		refrules.Command{Old: gitrepo.ZeroSHA, New: commit, Ref: "refs/heads/main"}, time.Now())
	if err != nil || e == nil || e.Name != events.PublishCommit {
		t.Fatalf("event %+v %v", e, err)
	}
	var fields map[string]any
	if err := json.Unmarshal([]byte(mustJSON(e.Payload)), &fields); err != nil {
		t.Fatal(err)
	}
	return fields
}

// A 2 MiB message goes out capped and flagged, its subject whole (qits-3631).
func TestALargeCommitMessageIsCapped(t *testing.T) {
	subject := "feat(qits-3631): a very long body"
	fields := commitEvent(t, subject+"\n\n"+strings.Repeat("body line\n", 2<<20/10))
	message, _ := fields["message"].(string)
	if len(message) > events.MaxCommitMessage || len(message) < events.MaxCommitMessage-utf8.UTFMax {
		t.Fatalf("message is %d bytes", len(message))
	}
	if !strings.HasPrefix(message, subject+"\n\n") {
		t.Fatalf("subject lost: %q", message[:80])
	}
	if fields["messageTruncated"] != true {
		t.Fatalf("messageTruncated %v", fields["messageTruncated"])
	}
}

// A short message goes out as it is, with no flag.
func TestAShortCommitMessageIsUnchanged(t *testing.T) {
	fields := commitEvent(t, "feat(qits-3631): short\n\nbody ü\n")
	if fields["message"] != "feat(qits-3631): short\n\nbody ü\n" {
		t.Fatalf("message %q", fields["message"])
	}
	if _, ok := fields["messageTruncated"]; ok {
		t.Fatalf("an uncut message is flagged: %v", fields)
	}
}

// The cut never splits a multi-byte character: one straddling the limit is
// left out whole.
func TestCapMessageKeepsUTF8Whole(t *testing.T) {
	for _, char := range []string{"é", "€", "😀"} {
		for pad := 0; pad < len(char); pad++ {
			limit := 16
			message := strings.Repeat("a", limit-pad-1) + char + strings.Repeat("b", 8)
			got, cut := events.CapMessage(message, limit)
			if !cut || !utf8.ValidString(got) || !strings.HasPrefix(message, got) || len(got) > limit {
				t.Fatalf("%q pad %d: %q %v", char, pad, got, cut)
			}
			if fits := limit-pad-1+len(char) <= limit; fits != strings.HasSuffix(got, char) {
				t.Fatalf("%q pad %d: %q", char, pad, got)
			}
		}
	}
	if got, cut := events.CapMessage(strings.Repeat("€", 6000), events.MaxCommitMessage); !cut || !utf8.ValidString(got) || len(got) != 16383 {
		t.Fatalf("%d bytes, cut %v", len(got), cut)
	}
	if got, cut := events.CapMessage("exactly", 7); cut || got != "exactly" {
		t.Fatalf("%q %v", got, cut)
	}
}
