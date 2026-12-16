package config

import (
	"strings"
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

// clean unsets every variable Load reads, so the host's environment cannot
// leak into a test.
func clean(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"QITS_ENVIRONMENT", "QITS_HTTP_ADDR", "QITS_GITHOST_DATA_DIR", "QITS_GITHOST_GIT",
		"QITS_GITHOST_CONTENT_READERS", "QITS_REPOSITORIES_GIT_PUSH_TOKEN", "QITS_GIT_AUTHOR_NAME",
		"QITS_GIT_AUTHOR_EMAIL", "QITS_REPOSITORIES_GIT_PROTECT_DEFAULT_BRANCH",
		"QITS_REPOSITORIES_GIT_MAX_NEGOTIATION_SIZE", "QITS_GITHOST_REPACK_DEBOUNCE",
		"QITS_GITHOST_DB_RETRY_DEADLINE", "QITS_GITHOST_REPACK_INTERVAL",
		"QITS_BOOTSTRAP_INGRESS_GIT_ENABLED", "QITS_BOOTSTRAP_INGRESS_GIT_SECRET_HASH",
		"QITS_BOOTSTRAP_INGRESS_GIT_REPOSITORY", "QITS_BOOTSTRAP_INGRESS_GIT_REF_PATTERN",
		"QITS_BOOTSTRAP_INGRESS_GIT_EXPIRES_AT", "QITS_HTTPS_ADDR", "QITS_INGRESS_TLS_ENABLED",
		"QITS_INGRESS_AUTH_ENABLED", "QITS_INGRESS_CORS_ENABLED", "QITS_GITHOST_PUBLIC_URL", "QITS_DOMAIN",
		"QITS_GITHOST_FOLLOW_ENABLED", "QITS_GITHOST_FOLLOW_INTERVAL", "QITS_PROJECTS_URL",
		"QITS_GITHOST_BACKUP_ENABLED", "QITS_GITHOST_BACKUP_INTERVAL", "QITS_GITHOST_BACKUP_DEBOUNCE",
		"QITS_GITHOST_GC_TAGS_KEEP_NEWEST", "QITS_GITHOST_GC_TAGS_MIN_AGE",
		"QITS_GITHOST_BACKUP_TWIN_CHECK_TIMEOUT", "QITS_GITHOST_SIGNIN_LINGER",
		"QITS_DEPLOYMENTS_URL", "QITS_RELEASE_URL", "QITS_MAINTENANCE_URL", "QITS_ARTIFACTS_URL",
		"QITS_GITHOST_EGRESS_URL", "QITS_PUBLIC_CLAIM_ENABLED",
	} {
		t.Setenv(name, "")
	}
	t.Setenv("QITS_GITHOST_STORAGE_CLIENT", "client")
}

func TestLoadDefaults(t *testing.T) {
	clean(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Addr != ":8080" || c.DataDir != "/data" || c.Git != "git" || c.AuthorName != "qits" ||
		c.AuthorEmail != "qits@local" || !c.ProtectDefaultBranch || c.MaxNegotiation != 64<<20 ||
		c.RepackDebounce != time.Minute || c.RepackInterval != 6*time.Hour || c.Bootstrap.Enabled ||
		c.ContentReaders != nil || c.PushToken != "" || c.TLSAddr != ":443" ||
		c.Ingress != (Ingress{TLS: true, Gate: true, CORS: true}) || c.PublicURL != "" ||
		c.Follow.Enabled || c.Follow.Interval != time.Minute || c.Follow.ProjectsURL != "" ||
		c.EgressURL != "" || !c.PublicClaim {
		t.Fatalf("%+v", c)
	}
	if c.ReposDir() != "/data/repositories" || c.StateDir() != "/data/state" {
		t.Fatalf("%s %s", c.ReposDir(), c.StateDir())
	}
}

func TestLoadReadsEverySetting(t *testing.T) {
	clean(t)
	for k, v := range map[string]string{
		"QITS_HTTP_ADDR": ":9090", "QITS_GITHOST_DATA_DIR": "/srv", "QITS_GITHOST_GIT": "/usr/bin/git",
		"QITS_GITHOST_CONTENT_READERS": " qits:ci-run, ,qits:agent ", "QITS_REPOSITORIES_GIT_PUSH_TOKEN": "tok",
		"QITS_GIT_AUTHOR_NAME": "bot", "QITS_GIT_AUTHOR_EMAIL": "bot@x",
		"QITS_REPOSITORIES_GIT_PROTECT_DEFAULT_BRANCH": "false",
		"QITS_REPOSITORIES_GIT_MAX_NEGOTIATION_SIZE":   "2k",
		"QITS_GITHOST_REPACK_DEBOUNCE":                 "5s", "QITS_GITHOST_REPACK_INTERVAL": "1h",
		"QITS_BOOTSTRAP_INGRESS_GIT_ENABLED":     "true",
		"QITS_BOOTSTRAP_INGRESS_GIT_SECRET_HASH": "hash", "QITS_BOOTSTRAP_INGRESS_GIT_REPOSITORY": "repo",
		"QITS_BOOTSTRAP_INGRESS_GIT_REF_PATTERN": "refs/heads/*",
		"QITS_BOOTSTRAP_INGRESS_GIT_EXPIRES_AT":  "2026-12-31T00:00:00Z",
		"QITS_HTTPS_ADDR":                        ":9443",
		"QITS_INGRESS_TLS_ENABLED":               "false", "QITS_INGRESS_AUTH_ENABLED": "false",
		"QITS_INGRESS_CORS_ENABLED": "false", "QITS_PUBLIC_CLAIM_ENABLED": "false",
	} {
		t.Setenv(k, v)
	}
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	b := c.Bootstrap
	if c.Addr != ":9090" || c.DataDir != "/srv" || c.Git != "/usr/bin/git" || c.PushToken != "tok" ||
		c.AuthorName != "bot" || c.AuthorEmail != "bot@x" || c.ProtectDefaultBranch || c.MaxNegotiation != 2048 ||
		c.RepackDebounce != 5*time.Second || c.RepackInterval != time.Hour ||
		len(c.ContentReaders) != 2 || c.ContentReaders[0] != "qits:ci-run" || c.ContentReaders[1] != "qits:agent" ||
		!b.Enabled || b.SecretHash != "hash" || b.Repository != "repo" || b.RefPattern != "refs/heads/*" ||
		!b.ExpiresAt.Equal(time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)) ||
		c.TLSAddr != ":9443" || c.Ingress != (Ingress{}) || c.PublicClaim {
		t.Fatalf("%+v", c)
	}
}

// The clone URL's origin: the setting, else the githost's host on the
// domain, else none.
func TestThePublicURL(t *testing.T) {
	for _, c := range []struct{ setting, domain, want string }{
		{"https://git.example.test//", "example.test", "https://git.example.test"},
		{"", "example.test", "https://githost.qits.example.test"},
		{" ", " ", ""},
	} {
		clean(t)
		t.Setenv("QITS_GITHOST_PUBLIC_URL", c.setting)
		t.Setenv("QITS_DOMAIN", c.domain)
		cfg, err := Load()
		if err != nil || cfg.PublicURL != c.want {
			t.Errorf("%q %q: %q %v, want %q", c.setting, c.domain, cfg.PublicURL, err, c.want)
		}
	}
}

func TestSizesTakeASuffix(t *testing.T) {
	for v, want := range map[string]int64{"100": 100, "3K": 3 << 10, "64m": 64 << 20, "1G": 1 << 30} {
		if got, err := size(v); err != nil || got != want {
			t.Errorf("size(%q) = %d, %v", v, got, err)
		}
	}
	for _, v := range []string{"0", "-1M", "big", "1T"} {
		if _, err := size(v); err == nil {
			t.Errorf("size(%q) accepted", v)
		}
	}
}

// The follow is off by default; on, it needs qits-projects' origin: the
// setting, else the projects host on the domain.
func TestTheFollowSettings(t *testing.T) {
	clean(t)
	t.Setenv("QITS_GITHOST_FOLLOW_ENABLED", "true")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "QITS_PROJECTS_URL") {
		t.Fatalf("on without an origin: %v", err)
	}
	t.Setenv("QITS_DOMAIN", "example.test")
	t.Setenv("QITS_GITHOST_FOLLOW_INTERVAL", "5s")
	c, err := Load()
	if err != nil || !c.Follow.Enabled || c.Follow.Interval != 5*time.Second || c.Follow.ProjectsURL != "https://projects.qits.example.test" {
		t.Fatalf("%+v %v", c.Follow, err)
	}
	t.Setenv("QITS_PROJECTS_URL", "http://projects:8080/")
	if c, err = Load(); err != nil || c.Follow.ProjectsURL != "http://projects:8080" {
		t.Fatalf("%+v %v", c.Follow, err)
	}
}

func TestArchivePeerURLSettings(t *testing.T) {
	clean(t)
	c, err := Load()
	if err != nil || c.DeploymentsURL != "" || c.ReleaseURL != "" || c.MaintenanceURL != "" || c.ArtifactsURL != "" {
		t.Fatalf("empty defaults: %+v %v", c, err)
	}
	t.Setenv("QITS_DOMAIN", "example.test")
	c, err = Load()
	if err != nil ||
		c.DeploymentsURL != "https://deployments.qits.example.test" ||
		c.ReleaseURL != "https://release.qits.example.test" ||
		c.MaintenanceURL != "https://maintenance.qits.example.test" ||
		c.ArtifactsURL != "https://artifacts.qits.example.test" {
		t.Fatalf("domain defaults: %+v %v", c, err)
	}
	t.Setenv("QITS_DEPLOYMENTS_URL", "http://dep:8080/")
	t.Setenv("QITS_RELEASE_URL", "http://rel:8080/")
	t.Setenv("QITS_MAINTENANCE_URL", "http://mnt:8080/")
	t.Setenv("QITS_ARTIFACTS_URL", "http://art:8080/")
	c, err = Load()
	if err != nil ||
		c.DeploymentsURL != "http://dep:8080" ||
		c.ReleaseURL != "http://rel:8080" ||
		c.MaintenanceURL != "http://mnt:8080" ||
		c.ArtifactsURL != "http://art:8080" {
		t.Fatalf("explicit overrides: %+v %v", c, err)
	}
}

func TestEgressURLSettings(t *testing.T) {
	clean(t)
	c, err := Load()
	if err != nil || c.EgressURL != "" {
		t.Fatalf("empty default: %q %v", c.EgressURL, err)
	}
	t.Setenv("QITS_ENVIRONMENT", "dev")
	c, err = Load()
	if err != nil || c.EgressURL != "http://dev-qits-egress-goservice:8081" {
		t.Fatalf("env default: %q %v", c.EgressURL, err)
	}
	t.Setenv("QITS_GITHOST_EGRESS_URL", "http://custom-egress:8081///")
	c, err = Load()
	if err != nil || c.EgressURL != "http://custom-egress:8081" {
		t.Fatalf("explicit override: %q %v", c.EgressURL, err)
	}
	t.Setenv("QITS_ENVIRONMENT", "")
	c, err = Load()
	if err != nil || c.EgressURL != "http://custom-egress:8081" {
		t.Fatalf("override without env: %q %v", c.EgressURL, err)
	}
}

// Backups are on by default, hourly, after a 2s debounce, with a 30s
// twin check; the credential store sits on the data volume.
func TestTheBackupSettings(t *testing.T) {
	clean(t)
	c, err := Load()
	if err != nil || c.Backup != (Backup{Enabled: true, Interval: time.Hour, Debounce: 2 * time.Second, TwinCheckTimeout: 30 * time.Second,
		SignInLinger: time.Minute}) {
		t.Fatalf("%+v %v", c.Backup, err)
	}
	if c.CredentialsFile() != "/data/credentials/git-credentials" {
		t.Fatal(c.CredentialsFile())
	}
	t.Setenv("QITS_GITHOST_BACKUP_ENABLED", "false")
	t.Setenv("QITS_GITHOST_BACKUP_INTERVAL", "PT30M")
	t.Setenv("QITS_GITHOST_BACKUP_DEBOUNCE", "5s")
	t.Setenv("QITS_GITHOST_BACKUP_TWIN_CHECK_TIMEOUT", "10S")
	t.Setenv("QITS_GITHOST_SIGNIN_LINGER", "2m")
	c, err = Load()
	if err != nil || c.Backup != (Backup{Interval: 30 * time.Minute, Debounce: 5 * time.Second, TwinCheckTimeout: 10 * time.Second,
		SignInLinger: 2 * time.Minute}) {
		t.Fatalf("%+v %v", c.Backup, err)
	}
}

// The newest 5 release tags and any younger than a day are kept.
func TestTheTagCollectionSettings(t *testing.T) {
	clean(t)
	c, err := Load()
	if err != nil || c.TagGC != (TagGC{KeepNewest: 5, MinAge: 24 * time.Hour}) {
		t.Fatalf("%+v %v", c.TagGC, err)
	}
	t.Setenv("QITS_GITHOST_GC_TAGS_KEEP_NEWEST", "0")
	t.Setenv("QITS_GITHOST_GC_TAGS_MIN_AGE", "PT48H")
	if c, err = Load(); err != nil || c.TagGC != (TagGC{MinAge: 48 * time.Hour}) {
		t.Fatalf("%+v %v", c.TagGC, err)
	}
}

// Every malformed setting refuses to start and names the variable.
func TestLoadRefusesMalformedSettings(t *testing.T) {
	for name, value := range map[string]string{
		"QITS_REPOSITORIES_GIT_PROTECT_DEFAULT_BRANCH": "maybe",
		"QITS_REPOSITORIES_GIT_MAX_NEGOTIATION_SIZE":   "lots",
		"QITS_GITHOST_REPACK_DEBOUNCE":                 "-1s",
		"QITS_GITHOST_REPACK_INTERVAL":                 "often",
		"QITS_BOOTSTRAP_INGRESS_GIT_ENABLED":           "on-ish",
		"QITS_INGRESS_TLS_ENABLED":                     "yes please",
		"QITS_INGRESS_AUTH_ENABLED":                    "off-ish",
		"QITS_INGRESS_CORS_ENABLED":                    "nope",
		"QITS_BOOTSTRAP_INGRESS_GIT_EXPIRES_AT":        "tomorrow",
		"QITS_GITHOST_FOLLOW_ENABLED":                  "yes please",
		"QITS_GITHOST_FOLLOW_INTERVAL":                 "0s",
		"QITS_GITHOST_BACKUP_ENABLED":                  "sometimes",
		"QITS_GITHOST_BACKUP_INTERVAL":                 "hourly",
		"QITS_GITHOST_GC_TAGS_KEEP_NEWEST":             "-1",
		"QITS_GITHOST_GC_TAGS_MIN_AGE":                 "a day",
		"QITS_GITHOST_BACKUP_DEBOUNCE":                 "0s",
		"QITS_GITHOST_BACKUP_TWIN_CHECK_TIMEOUT":       "-5s",
		"QITS_GITHOST_SIGNIN_LINGER":                   "a while",
		"QITS_PUBLIC_CLAIM_ENABLED":                    "perhaps",
	} {
		t.Run(name, func(t *testing.T) {
			clean(t)
			t.Setenv("QITS_BOOTSTRAP_INGRESS_GIT_ENABLED", "true")
			t.Setenv("QITS_BOOTSTRAP_INGRESS_GIT_EXPIRES_AT", "2026-12-31T00:00:00Z")
			t.Setenv(name, value)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("%v", err)
			}
		})
	}
}
