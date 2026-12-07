package gitrepo

import "testing"

func TestBranchName(t *testing.T) {
	for b, want := range map[string]bool{"main": true, "feature/x": true, "": false, " ": false, "-x": false, "/x": false, "x/": false,
		"x.": false, "a..b": false, "a//b": false, "a@{1}": false, "@": false, "a b": false, "a~1": false, "a:b": false,
		".x": false, "a/.x": false, "x.lock": false, "a\x7f": false} {
		if BranchName(b) != want {
			t.Errorf("branch %q", b)
		}
	}
}
