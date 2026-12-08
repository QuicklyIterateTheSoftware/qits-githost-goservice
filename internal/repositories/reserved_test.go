package repositories_test

import (
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
)

// The wrapper's name and the agent configuration's are reserved; any
// other name is free.
func TestReservedNames(t *testing.T) {
	if repositories.WrapperName("qits") != "qits-qits" {
		t.Fatal(repositories.WrapperName("qits"))
	}
	for name, reserved := range map[string]bool{"qits-qits": true, "qits-agent-config": true, "qits-ci-service": false, "other-other": false} {
		if got := repositories.ReservedName("qits", name) != ""; got != reserved {
			t.Errorf("%s: %v", name, got)
		}
	}
}
