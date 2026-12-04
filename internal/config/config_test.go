package config

import "testing"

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

func TestAnEmptySyncClientRefusesToStart(t *testing.T) {
	for _, v := range []string{"", "  "} {
		t.Setenv("QITS_GITHOST_SYNC_CLIENT", v)
		if _, err := Load(); err == nil {
			t.Fatalf("Load accepted sync client %q", v)
		}
	}
}

func TestTheSyncClientDefaultsToTheEnvironmentsMaintenance(t *testing.T) {
	t.Setenv("QITS_ENVIRONMENT", "dev")
	c, err := Load()
	if err != nil || c.SyncClient != "dev-qits-maintenance" {
		t.Fatalf("%+v %v", c, err)
	}
	t.Setenv("QITS_GITHOST_SYNC_CLIENT", "prod-qits-maintenance")
	if c, _ := Load(); c.SyncClient != "prod-qits-maintenance" {
		t.Fatalf("%q", c.SyncClient)
	}
}
