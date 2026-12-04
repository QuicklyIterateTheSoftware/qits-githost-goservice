package main

import "testing"

// The sync (qits-3140) tells the two githosts apart by the publisher, and
// nothing may change it.
func TestEventsNameThisGithostAsPublisher(t *testing.T) {
	t.Setenv("QITS_EVENTSTREAM_PUBLISHER", "something-else")
	if Publisher != "qits-githost-goservice" {
		t.Fatalf("publisher %q", Publisher)
	}
}
