package access

import "testing"

// payload reads the claims of a well formed token and gives an empty map
// for anything else.
func TestPayload(t *testing.T) {
	if got := payload("e30.eyJhIjoxfQ.sig"); got["a"] != float64(1) {
		t.Fatalf("well formed: %v", got)
	}
	for _, raw := range []string{"one.two", "a.b.c.d", "a.!!!.c", "a.bm90IGpzb24.c"} {
		if got := payload(raw); len(got) != 0 {
			t.Errorf("%q: %v", raw, got)
		}
	}
}
