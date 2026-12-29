package repositories_test

import (
	"testing"

	"qits.wohlben.eu/qits-githost-goservice/internal/repositories"
)

// The wrapper's name is reserved; any other name is free, also that of the
// retired agent configuration repository (qits-5845).
func TestReservedNames(t *testing.T) {
	if repositories.WrapperName("qits") != "qits-qits" {
		t.Fatal(repositories.WrapperName("qits"))
	}
	for name, reserved := range map[string]bool{"qits-qits": true, "qits-agent-config": false, "qits-ci-service": false, "other-other": false} {
		if got := repositories.ReservedName("qits", name) != ""; got != reserved {
			t.Errorf("%s: %v", name, got)
		}
	}
}
