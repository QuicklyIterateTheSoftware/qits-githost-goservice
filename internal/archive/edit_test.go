package archive

import (
	"strings"
	"testing"
)

// The text edit, case by case as qits-projects' RepositoryArchivedEditTest
// pins it: comments and other keys stay, only repository.archived moves.
func TestApply(t *testing.T) {
	for _, c := range []struct {
		name    string
		in      string
		found   bool
		archive bool
		changed bool
		want    string
	}{
		{"no file, archive", "", false, true, true, created},
		{"no file, unarchive", "", false, false, false, ""},
		{"insert under the section", "version: 1\nrepository:\n  archetype: SERVICE\n", true, true, true,
			"version: 1\nrepository:\n  archived: true\n  archetype: SERVICE\n"},
		{"insert with the section's own indent", "repository:\n    archetype: SERVICE # kind\n", true, true, true,
			"repository:\n    archived: true\n    archetype: SERVICE # kind\n"},
		{"false becomes true, its comment kept", "repository: # mine\n  archived: false # keep\n", true, true, true,
			"repository: # mine\n  archived: true # keep\n"},
		{"an empty section at the end", "version: 1\nrepository:", true, true, true, "version: 1\nrepository:\n  archived: true\n"},
		{"no section", "version: 1\n", true, true, true, "version: 1\n\nrepository:\n  archived: true\n"},
		{"an empty file", "", true, true, true, "\nrepository:\n  archived: true\n"},
		{"crlf", "repository:\r\n  archetype: SERVICE\r\n", true, true, true, "repository:\r\n  archived: true\r\n  archetype: SERVICE\r\n"},
		{"already archived", "repository:\n  archived: true\n", true, true, false, "repository:\n  archived: true\n"},
		{"unarchive removes the line", "# head\nrepository:\n  archived: true # x\n  archetype: SERVICE\nversion: 1\n", true, false, true,
			"# head\nrepository:\n  archetype: SERVICE\nversion: 1\n"},
		{"unarchive the only key", "repository:\n  archived: true\n", true, false, true, "repository:\n"},
		{"unarchive skips a nested archived", "repository:\n  nested:\n    archived: true\n  archived: true\n", true, false, true,
			"repository:\n  nested:\n    archived: true\n"},
		{"already unarchived", "repository:\n  archived: false\n", true, false, false, "repository:\n  archived: false\n"},
		{"yes is no boolean", "repository:\n  archived: yes\n", true, false, false, "repository:\n  archived: yes\n"},
		{"no repository at all", "version: 1\n", true, false, false, "version: 1\n"},
		{"a nested archived only", "repository:\n  nested:\n    archived: true\nx:\n  archived: true\n", true, false, false,
			"repository:\n  nested:\n    archived: true\nx:\n  archived: true\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, err := Apply(c.in, c.found, c.archive)
			if err != nil || e.Changed != c.changed || e.Content != c.want {
				t.Fatalf("got %v %q %v", e.Changed, e.Content, err)
			}
		})
	}
}

func TestApplyRefusesWhatItCannotEditSafely(t *testing.T) {
	for _, c := range []struct {
		name    string
		in      string
		archive bool
		why     string
	}{
		{"flow style", "repository: {archetype: SERVICE}\n", true, "not a block-style mapping"},
		{"flow style, unarchive", "repository: {archived: true}\n", false, "not a block-style mapping"},
		{"twice", "repository:\n  a: 1\n---\nrepository:\n  b: 2\n", true, "more than once"},
		{"not yaml", "repository: [\n", true, "not valid YAML"},
		{"not a mapping", "- a\n- b\n", true, "not a YAML mapping"},
		{"a scalar section", "repository: x\n", true, "`repository` is not a mapping"},
		{"a block value", "repository:\n  archived: |\n    true\n", true, "does not say `repository.archived` as asked"},
		{"an archived the section does not hold as a line", "repository:\n  ? archived\n  : true\n", false, "is not a line"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := Apply(c.in, true, c.archive)
			if !IsRefused(err) || !strings.Contains(err.Error(), c.why) || !strings.Contains(err.Error(), "Nothing was written") {
				t.Fatalf("%v", err)
			}
		})
	}
	if IsRefused(nil) {
		t.Fatal("nil refused")
	}
}

func TestUnarchiveWithoutASectionLine(t *testing.T) {
	if _, err := unarchiveText("version: 1\n"); !IsRefused(err) || !strings.Contains(err.Error(), "no block-style") {
		t.Fatal(err)
	}
	if _, err := unarchiveText("repository: {a: 1}\n"); !IsRefused(err) {
		t.Fatal(err)
	}
	if _, err := archiveText("repository:\nrepository:\n"); !IsRefused(err) {
		t.Fatal(err)
	}
	if err := verify(map[string]any{}, "- x\n", true); !IsRefused(err) {
		t.Fatal(err)
	}
	if err := verify(map[string]any{}, "repository: x\n", true); !IsRefused(err) {
		t.Fatal(err)
	}
	if err := verify(map[string]any{"a": 1}, "repository:\n  archived: true\n", true); !IsRefused(err) ||
		!strings.Contains(err.Error(), "more than") {
		t.Fatal(err)
	}
	if got := withoutArchived(map[string]any{"repository": nil}); len(got) != 0 {
		t.Fatal(got)
	}
	if firstLine("a\nb") != "a" {
		t.Fatal("firstLine")
	}
}
