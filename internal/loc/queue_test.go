package loc

import (
	"fmt"
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/refrules"
)

// No count is dropped however much waits; a newer tip of a branch replaces
// the older one still waiting.
func TestTheQueueCoalescesAndNeverDrops(t *testing.T) {
	ix := &Indexer{}
	// Hold the worker back: the queue alone is under test.
	ix.once.Do(func() { ix.pending = map[string]Key{}; ix.wake = make(chan struct{}, 1) })
	for i := 0; i < 5000; i++ {
		ix.Enqueue("r1", fmt.Sprintf("%040d", i))
	}
	if n := ix.Waiting(); n != 5000 {
		t.Fatalf("%d waiting, want 5000", n)
	}
	for i := 0; i < 3; i++ {
		ix.Pushed("r2", []refrules.Command{{Old: "a", New: fmt.Sprintf("tip%d", i), Ref: "refs/heads/main"}, {Old: "a", New: "x", Ref: "refs/tags/v1"}})
	}
	if n := ix.Waiting(); n != 5001 {
		t.Fatalf("%d waiting, want 5001", n)
	}
	var last Key
	for {
		k, ok := ix.take()
		if !ok {
			break
		}
		last = k
	}
	if last != (Key{"r2", "tip2"}) {
		t.Fatalf("last %+v", last)
	}
}
