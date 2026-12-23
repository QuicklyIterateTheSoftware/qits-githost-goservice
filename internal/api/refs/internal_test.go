package refs

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestARefThatMovedUnderTheWriteIsRefused(t *testing.T) {
	ctx := context.Background()
	store, err := gitrepo.NewStore(t.TempDir(), "git")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := store.Create(ctx, "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	bus := &testkit.Bus{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := &handler{d: &app.Deps{Repos: store, Announcer: &events.Announcer{Bus: bus, Log: log}, Log: log}}
	o := &odb{repo: repo}
	tree, err := editTree(ctx, o, "4b825dc642cb6eb9a060e54bf8d69288fbee4904", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	p := person{"qits", "qits@local"}
	a, _ := writeCommit(ctx, o, tree, nil, p, "a")
	b, _ := writeCommit(ctx, o, tree, []string{a}, p, "b")
	addr := events.Address{RepoID: "r1"}

	if refused, err := h.moveRef(ctx, repo, addr, "refs/heads/x", "", a, "test"); err != nil || refused != nil {
		t.Fatalf("create: %v %v", refused, err)
	}
	// Created only if absent: a second create is refused.
	refused, err := h.moveRef(ctx, repo, addr, "refs/heads/x", "", b, "test")
	if err != nil || !isRefMoved(refused) {
		t.Fatalf("second create: %v %v", refused, err)
	}
	// A stale expected value is refused and moves nothing.
	refused, err = h.moveRef(ctx, repo, addr, "refs/heads/x", b, a, "test")
	if err != nil || refused == nil {
		t.Fatalf("stale: %v %v", refused, err)
	}
	if sha, _ := exactRef(ctx, repo, "refs/heads/x"); sha != a {
		t.Fatalf("x moved to %s", sha)
	}
	if n := len(bus.Take()); n != 1 {
		t.Fatalf("%d events, want only the create", n)
	}
	// A prefix of another ref is not that ref.
	if sha, _ := exactRef(ctx, repo, "refs/heads"); sha != "" {
		t.Fatalf("refs/heads resolved to %s", sha)
	}
}

// The caller leaves while git moves the ref: the move is answered and
// announced (qits-4822).
func TestARefMovedAsTheCallerLeavesIsAnnounced(t *testing.T) {
	dir := t.TempDir()
	moved, git := filepath.Join(dir, "moved"), filepath.Join(dir, "git")
	script := "#!/bin/sh\ncase \"$*\" in *update-ref*) git \"$@\" && touch '" + moved + "' && exec sleep 1;; esac\nexec git \"$@\"\n"
	if err := os.WriteFile(git, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := gitrepo.NewStore(t.TempDir(), git)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := store.Create(context.Background(), "r1", "main")
	if err != nil {
		t.Fatal(err)
	}
	commit := testkit.Commit(t, repo, "", nil, nil, "feat(qits-1): a")
	bus := &testkit.Bus{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := &handler{d: &app.Deps{Repos: store, Announcer: &events.Announcer{Bus: bus, Log: log}, Log: log}}
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	go func() {
		for ctx.Err() == nil {
			if _, err := os.Stat(moved); err == nil {
				leave()
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
	refused, err := h.moveRef(ctx, repo, events.Address{RepoID: "r1"}, "refs/heads/x", "", commit, "test")
	if ctx.Err() == nil {
		t.Fatal("the caller never left")
	}
	if n := len(bus.Take()); err != nil || refused != nil || n != 1 {
		t.Fatalf("%d events, %v %v", n, refused, err)
	}
	// One who left before it moves nothing.
	if _, err := h.moveRef(ctx, repo, events.Address{RepoID: "r1"}, "refs/heads/y", "", commit, "test"); !errors.Is(err, context.Canceled) {
		t.Fatalf("a caller who had left: %v", err)
	}
}

func TestStandaloneVersions(t *testing.T) {
	for line, want := range map[string][]string{
		"<version>1.2.3</version>":      {"1.2.3"},
		"<v>1.3.0-SNAPSHOT</v>":         {"1.3.0-SNAPSHOT"},
		"jdk1.8 foo-1.2.jar 1.2.3-rc.1": nil,
		`"x": "^1.2.3", "y": "~4.5"`:    {"1.2.3", "4.5"},
		"21":                            nil,
		"a 2026.1006.5 b":               {"2026.1006.5"},
	} {
		var got []string
		for _, tk := range standalone(line) {
			got = append(got, tk.text)
		}
		if len(got) != len(want) {
			t.Errorf("%q: %v, want %v", line, got, want)
			continue
		}
		for i := range got {
			if got[i] != want[i] {
				t.Errorf("%q: %v, want %v", line, got, want)
			}
		}
	}
}

func TestDockerVersions(t *testing.T) {
	for line, want := range map[string]string{
		"FROM eclipse-temurin:21.0.4-jre AS build":          "21.0.4-jre",
		"FROM registry.local:5000/qits/runtime:2026.1005.1": "2026.1005.1",
		"from --platform=linux/amd64 alpine:3.19":           "3.19",
		"ARG GO_VERSION=1.25":                               "1.25",
		"FROM alpine:latest":                                "",
		"FROM alpine:3.19@sha256:abc":                       "",
		"ENV TOOL_VERSION=1.2.3":                            "",
		"ARG X=1.2 # comment":                               "",
	} {
		got := ""
		if tokens := dockerTokens(line); len(tokens) == 1 {
			got = tokens[0].text
		}
		if got != want {
			t.Errorf("%q: %q, want %q", line, got, want)
		}
	}
}

func TestVersionOrder(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"2026.1006.5", "2026.919.120127", 1},
		{"1.4.10", "1.4.2", 1},
		{"1.2", "1.2.0", 0},
		{"01.2", "1.3", -1},
	} {
		if got := compareNumbers(c.a, c.b); got != c.want {
			t.Errorf("%s vs %s: %d, want %d", c.a, c.b, got, c.want)
		}
	}
	if compareCalver("2026.930.10", "2026.1001.5") >= 0 || compareCalver("2026.930.10", "2026.930.9") <= 0 {
		t.Error("calendar versions are not compared as numbers")
	}
}

func TestDecideMergedRefusesWhatIsNotAPureBump(t *testing.T) {
	f := formatFor("pom.xml")
	marker := func(c string) string {
		out := ""
		for range markerSize {
			out += c
		}
		return out
	}
	conflict := func(ours, theirs string) string {
		return marker("<") + " ours\n" + ours + marker("=") + "\n" + theirs + marker(">") + " theirs\n"
	}
	// Decided, with the clean lines kept.
	content, versions, ok := decideMerged("pom.xml", f, []byte("a\n"+conflict("<v>1.1</v>\n", "<v>1.2</v>\n")+"b\n"), false, false)
	if !ok || string(content) != "a\n<v>1.2</v>\nb\n" || len(versions) != 1 || versions[0].Line != 2 {
		t.Fatalf("decided: %q %v %v", content, versions, ok)
	}
	// Unequal line counts.
	if _, _, ok := decideMerged("pom.xml", f, []byte(conflict("<v>1.1</v>\n", "<v>1.2</v>\nx\n")), false, false); ok {
		t.Fatal("unequal groups were decided")
	}
	// A conflict at the end where only one side ends in a newline.
	if _, _, ok := decideMerged("pom.xml", f, []byte(conflict("<v>1.1</v>\n", "<v>1.2</v>\n")), true, false); ok {
		t.Fatal("a final-newline difference was decided")
	}
	// Both sides lack the final newline: so does the result.
	content, _, ok = decideMerged("pom.xml", f, []byte(conflict("<v>1.1</v>\n", "<v>1.2</v>\n")), true, true)
	if !ok || string(content) != "<v>1.2</v>" {
		t.Fatalf("no final newline: %q %v", content, ok)
	}
	// A base section (diff3 style) is skipped.
	diff3 := marker("<") + " ours\n<v>1.3</v>\n" + marker("|") + " base\n<v>1.0</v>\n" + marker("=") + "\n<v>1.2</v>\n" + marker(">") + " theirs\n"
	content, _, ok = decideMerged("pom.xml", f, []byte(diff3), false, false)
	if !ok || string(content) != "<v>1.3</v>\n" {
		t.Fatalf("diff3: %q %v", content, ok)
	}
	// No conflict at all is nothing to decide.
	if _, _, ok := decideMerged("pom.xml", f, []byte("a\n"), false, false); ok {
		t.Fatal("a clean file was decided")
	}
}

func TestTrailers(t *testing.T) {
	v := []resolvedVersion{{Path: "pom.xml", Line: 5, Ours: "1.1.0", Theirs: "1.0.1", Chosen: "1.1.0"}}
	for message, want := range map[string]string{
		"fix: fold":                          "fix: fold\n\nResolved-Version: pom.xml:5 ours=1.1.0 theirs=1.0.1 -> 1.1.0\n",
		"Subject\n\nRelease-Request: 17\n\n": "Subject\n\nRelease-Request: 17\nResolved-Version: pom.xml:5 ours=1.1.0 theirs=1.0.1 -> 1.1.0\n",
		"Subject\r\n\r\nnot a trailer\r\n":   "Subject\r\n\r\nnot a trailer\n\nResolved-Version: pom.xml:5 ours=1.1.0 theirs=1.0.1 -> 1.1.0\n",
	} {
		if got := withTrailers(message, v, nil); got != want {
			t.Errorf("%q: %q, want %q", message, got, want)
		}
	}
	if got := withTrailers("plain", nil, nil); got != "plain" {
		t.Errorf("no decisions: %q", got)
	}
}

func TestRefNames(t *testing.T) {
	for name, want := range map[string]string{
		"release/17":            "refs/heads/release/17",
		"refs/heads/release/17": "refs/heads/release/17",
		"":                      "",
		"a b":                   "",
		"a..b":                  "",
		"a.lock":                "",
		"x/":                    "",
		"a@{1}":                 "",
		"refs/heads/":           "",
	} {
		if got := branchRef(name); got != want {
			t.Errorf("branchRef(%q) = %q, want %q", name, got, want)
		}
	}
	if tagRef("2026.903.1") != "refs/tags/2026.903.1" || tagRef("refs/tags/") != "" {
		t.Error("tagRef")
	}
	for path, want := range map[string]bool{"a/b.txt": true, "../x": false, "/a": false, "a//b": false, "a/./b": false, "a\tb": false} {
		if validPath(path) != want {
			t.Errorf("validPath(%q) != %v", path, want)
		}
	}
}

func isRefMoved(err error) bool {
	var r *app.Refusal
	return errors.As(err, &r) && r.Status == http.StatusConflict && r.Code == "ref-moved"
}
