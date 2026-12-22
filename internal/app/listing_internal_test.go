package app

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestAnUnreadableRepositoryIsLoggedOnceAnHour(t *testing.T) {
	var logs bytes.Buffer
	d := &Deps{Log: slog.New(slog.NewTextHandler(&logs, nil))}
	lines := func() int { return strings.Count(logs.String(), "level=ERROR") }
	for range 3 {
		d.LogUnreadable("r1", errors.New("disk gone"))
	}
	if lines() != 1 || !strings.Contains(logs.String(), "r1") || !strings.Contains(logs.String(), "disk gone") {
		t.Fatalf("logged %q", logs.String())
	}
	d.LogUnreadable("r2", errors.New("disk gone"))
	if lines() != 2 {
		t.Fatalf("another repository: %q", logs.String())
	}
	d.unreadable.at["r1"] = time.Now().Add(-RelogUnreadable)
	d.LogUnreadable("r1", errors.New("disk gone"))
	d.LogUnreadable("r1", errors.New("disk gone"))
	if lines() != 3 {
		t.Fatalf("an hour later: %q", logs.String())
	}
}
