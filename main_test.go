package main

import "testing"

// The sync (qits-3140) tells the two githosts apart by the publisher.
func TestEventsNameThisGithostAsPublisher(t *testing.T) {
	t.Setenv("QITS_EVENTSTREAM_PUBLISHER", "")
	if got := publisher(); got != "qits-githost-goservice" {
		t.Fatalf("publisher %q", got)
	}
}
