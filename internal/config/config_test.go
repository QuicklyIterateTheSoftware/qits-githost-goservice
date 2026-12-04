package config

import (
	"testing"
	"time"
)

func TestAnEmptyStorageClientRefusesToStart(t *testing.T) {
	t.Setenv("QITS_GITHOST_STORAGE_CLIENT", "")
	if _, err := Load(); err == nil {
		t.Fatal("Load accepted an empty storage client")
	}
	t.Setenv("QITS_GITHOST_STORAGE_CLIENT", "  ")
	if _, err := Load(); err == nil {
		t.Fatal("Load accepted a blank storage client")
	}
}

func TestTheStorageClientDefaultsToTheEnvironmentsProjects(t *testing.T) {
	t.Setenv("QITS_ENVIRONMENT", "dev")
	c, err := Load()
	if err != nil || c.StorageClient != "dev-qits-projects" {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestDurationsTakeQuarkusSpellings(t *testing.T) {
	for v, want := range map[string]time.Duration{"": 15 * time.Second, "20s": 20 * time.Second, "15S": 15 * time.Second, "PT30S": 30 * time.Second, "1m": time.Minute} {
		t.Setenv("QITS_GITHOST_DB_RETRY_DEADLINE", v)
		c, err := Load()
		if err != nil || c.DBRetryDeadline != want {
			t.Errorf("%q: %v %v", v, c.DBRetryDeadline, err)
		}
	}
	t.Setenv("QITS_GITHOST_DB_RETRY_DEADLINE", "soon")
	if _, err := Load(); err == nil {
		t.Error("accepted soon")
	}
}
