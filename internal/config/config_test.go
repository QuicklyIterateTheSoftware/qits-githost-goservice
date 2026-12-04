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
