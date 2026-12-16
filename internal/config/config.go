// Package config reads the service's settings from the environment.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config is every setting the service reads. Load fills it from the
// environment; tests build it directly.
type Config struct {
	// Addr is where the HTTP server listens (QITS_HTTP_ADDR, default :8080).
	Addr string
	// TLSAddr is where the HTTPS server listens when the deployer hands over
	// a certificate (QITS_HTTPS_ADDR, default :443).
	TLSAddr string
	// Ingress says which parts of direct ingress (qits-3260) are on when the
	// deployer hands over a certificate.
	Ingress Ingress
	// DataDir holds the bare repositories under repositories/ and the
	// per-push scratch under state/ (QITS_GITHOST_DATA_DIR, default /data).
	DataDir string
	// Git is the git binary (QITS_GITHOST_GIT, default "git").
	Git string
	// StorageClient is the idp client whose self-role (clients/<value>)
	// opens the id-addressed scheme /git/<repoId>. It is required: Load
	// refuses an empty value (QITS_GITHOST_STORAGE_CLIENT, default
	// <QITS_ENVIRONMENT or dev>-qits-projects, as the Java githost's prod
	// profile).
	StorageClient string
	// ContentReaders are the roles also admitted to the id-addressed blob
	// and tree reads (QITS_GITHOST_CONTENT_READERS, comma-separated).
	ContentReaders []string
	// ProtectDefaultBranch is the default branch's seatbelt
	// (QITS_REPOSITORIES_GIT_PROTECT_DEFAULT_BRANCH, default true).
	ProtectDefaultBranch bool
	// PushToken is what `-o qits.token=<value>` must match
	// (QITS_REPOSITORIES_GIT_PUSH_TOKEN). Empty: no token matches.
	PushToken string
	// AuthorName and AuthorEmail sign the commits and tags the REST doors
	// write (QITS_GIT_AUTHOR_NAME / QITS_GIT_AUTHOR_EMAIL, default
	// qits <qits@local>).
	AuthorName  string
	AuthorEmail string
	// MaxNegotiation bounds a fetch negotiation body
	// (QITS_REPOSITORIES_GIT_MAX_NEGOTIATION_SIZE, bytes, default 64 MiB).
	MaxNegotiation int64
	// PublicURL is the origin of the public clone URL,
	// <PublicURL>/git/<project slug>/<name> (QITS_GITHOST_PUBLIC_URL, default
	// https://githost.qits.<QITS_DOMAIN>, as qits-projects' PublicCloneUrls).
	// Empty: there is no public origin and no clone URL.
	PublicURL string
	// Bootstrap is the short-lived bootstrap ingress (/bootstrap-git),
	// off unless QITS_BOOTSTRAP_INGRESS_GIT_ENABLED=true.
	Bootstrap Bootstrap
	// RepackDebounce is how long a repository must go without a push
	// before it is repacked (QITS_GITHOST_REPACK_DEBOUNCE, default 1m).
	RepackDebounce time.Duration
	// RepackInterval is how often every repository is checked and the
	// unpacked ones repacked (QITS_GITHOST_REPACK_INTERVAL, default 6h).
	RepackInterval time.Duration
	// DBRetryDeadline is how long a database call waits out a database that
	// is not there yet (QITS_GITHOST_DB_RETRY_DEADLINE, the Java githost's
	// qits.githost.db-retry-deadline; default 15s; "15S" and "PT15S" too).
	DBRetryDeadline time.Duration
	// Follow is the copy of qits-projects' repository rows (qits-3384).
	Follow Follow
	// Backup is the push of every repository to its backup twin (qits-3386).
	Backup Backup
	// TagGC is the collection of release tags nothing keeps (qits-3386).
	TagGC TagGC
	// Peer service origins used by repository archiving (epic qits-3743):
	// QITS_DEPLOYMENTS_URL, QITS_RELEASE_URL, QITS_MAINTENANCE_URL, QITS_ARTIFACTS_URL,
	// defaulting to https://<service>.qits.<QITS_DOMAIN> when QITS_DOMAIN is set.
	DeploymentsURL string
	ReleaseURL     string
	MaintenanceURL string
	ArtifactsURL   string
	// EgressURL is qits-egress-goservice's origin for project-scoped egress routes
	// (QITS_GITHOST_EGRESS_URL, default http://<QITS_ENVIRONMENT>-qits-egress-goservice:8081
	// when QITS_ENVIRONMENT is non-empty, else "").
	EgressURL string
	// PublicClaim turns the claim of /githost/public on qits-public on
	// (qits-3758; QITS_PUBLIC_CLAIM_ENABLED, default true). It runs only
	// where there is a public address too, which QITS_DOMAIN names.
	PublicClaim bool
}

// TagGC configures the collection of release tags (qits-projects'
// qits.projects.gc.tags.*).
type TagGC struct {
	// KeepNewest release tags of each repository always stay
	// (QITS_GITHOST_GC_TAGS_KEEP_NEWEST, default 5).
	KeepNewest int
	// MinAge is the youngest a release tag may be to go
	// (QITS_GITHOST_GC_TAGS_MIN_AGE, default 24h).
	MinAge time.Duration
}

// Backup configures the backup of repositories to their twins on an
// outside forge (qits-projects' qits.projects.backup.*).
type Backup struct {
	// Enabled turns the backups on: the pushes, the sweep and the twin
	// check (QITS_GITHOST_BACKUP_ENABLED, default true).
	Enabled bool
	// Interval is how often every repository with a twin is backed up
	// (QITS_GITHOST_BACKUP_INTERVAL, default 1h).
	Interval time.Duration
	// Debounce is how long a backup waits for the rest of a push
	// (QITS_GITHOST_BACKUP_DEBOUNCE, default 2s).
	Debounce time.Duration
	// TwinCheckTimeout bounds the probe of a twin before its url is stored
	// (QITS_GITHOST_BACKUP_TWIN_CHECK_TIMEOUT, default 30s).
	TwinCheckTimeout time.Duration
	// SignInLinger is how long a sign-in terminal with no client lives on
	// (QITS_GITHOST_SIGNIN_LINGER, default 60s; qits-projects'
	// qits.repositories.remote-login-linger-ms).
	SignInLinger time.Duration
}

// Follow configures the follow of qits-projects' repository rows: until the
// cutover (qits-3388) qits-projects writes them and this host copies them.
type Follow struct {
	// Enabled turns the follow on (QITS_GITHOST_FOLLOW_ENABLED, default false).
	Enabled bool
	// Interval is how often every row is compared (QITS_GITHOST_FOLLOW_INTERVAL,
	// default 60s).
	Interval time.Duration
	// ProjectsURL is qits-projects' origin (QITS_PROJECTS_URL, default
	// https://projects.qits.<QITS_DOMAIN>).
	ProjectsURL string
}

// Ingress are the switches of direct ingress (qits-3260). They act only
// when the deployer sets QITS_TLS_CERT_FILE and QITS_TLS_KEY_FILE
// (`tls: wildcard`): without the certificate nothing of direct ingress is on,
// whatever they say. Each is a setting, so it can be turned off without a
// release (`qits deployments settings set`).
type Ingress struct {
	// TLS: false keeps all of direct ingress off, the certificate
	// notwithstanding (QITS_INGRESS_TLS_ENABLED, default true).
	TLS bool
	// Gate: the credential check in front of the service, on both ports
	// (QITS_INGRESS_AUTH_ENABLED, default true).
	Gate bool
	// CORS: the edge's CORS rules (QITS_INGRESS_CORS_ENABLED, default true).
	CORS bool
}

// Bootstrap configures the /bootstrap-git ingress a cold boot uses before
// the idp exists.
type Bootstrap struct {
	Enabled    bool
	SecretHash string
	Repository string
	RefPattern string
	ExpiresAt  time.Time
}

// ReposDir is where the bare repositories live: <DataDir>/repositories.
func (c Config) ReposDir() string { return filepath.Join(c.DataDir, "repositories") }

// CredentialsFile is git's credential store for the outside forge, which
// the remote sign-in fills: <DataDir>/credentials/git-credentials.
func (c Config) CredentialsFile() string {
	return filepath.Join(c.DataDir, "credentials", "git-credentials")
}

// StateDir is the scratch for hooks and pushes: <DataDir>/state.
func (c Config) StateDir() string { return filepath.Join(c.DataDir, "state") }

// Load reads the configuration from the environment.
func Load() (Config, error) {
	rawEnv := strings.TrimSpace(os.Getenv("QITS_ENVIRONMENT"))
	env := rawEnv
	if env == "" {
		env = "dev"
	}
	c := Config{
		Addr:                 get("QITS_HTTP_ADDR", ":8080"),
		TLSAddr:              get("QITS_HTTPS_ADDR", ":443"),
		DataDir:              get("QITS_GITHOST_DATA_DIR", "/data"),
		Git:                  get("QITS_GITHOST_GIT", "git"),
		StorageClient:        env + "-qits-projects",
		ContentReaders:       list(os.Getenv("QITS_GITHOST_CONTENT_READERS")),
		PushToken:            os.Getenv("QITS_REPOSITORIES_GIT_PUSH_TOKEN"),
		AuthorName:           get("QITS_GIT_AUTHOR_NAME", "qits"),
		AuthorEmail:          get("QITS_GIT_AUTHOR_EMAIL", "qits@local"),
		ProtectDefaultBranch: true,
		MaxNegotiation:       64 << 20,
	}
	c.PublicURL = publicURL(os.Getenv("QITS_GITHOST_PUBLIC_URL"), os.Getenv("QITS_DOMAIN"))
	if v, ok := os.LookupEnv("QITS_GITHOST_STORAGE_CLIENT"); ok {
		c.StorageClient = strings.TrimSpace(v)
	}
	var err error
	if c.StorageClient == "" {
		return c, fmt.Errorf("QITS_GITHOST_STORAGE_CLIENT is empty: the id-addressed scheme would have no owner; name the storage client")
	}
	if c.ProtectDefaultBranch, err = boolean("QITS_REPOSITORIES_GIT_PROTECT_DEFAULT_BRANCH", true); err != nil {
		return c, err
	}
	if v := os.Getenv("QITS_REPOSITORIES_GIT_MAX_NEGOTIATION_SIZE"); v != "" {
		if c.MaxNegotiation, err = size(v); err != nil {
			return c, fmt.Errorf("QITS_REPOSITORIES_GIT_MAX_NEGOTIATION_SIZE: %w", err)
		}
	}
	if c.RepackDebounce, err = duration("QITS_GITHOST_REPACK_DEBOUNCE", time.Minute); err != nil {
		return c, err
	}
	if c.DBRetryDeadline, err = duration("QITS_GITHOST_DB_RETRY_DEADLINE", 15*time.Second); err != nil {
		return c, err
	}
	if c.RepackInterval, err = duration("QITS_GITHOST_REPACK_INTERVAL", 6*time.Hour); err != nil {
		return c, err
	}
	if c.Ingress.TLS, err = boolean("QITS_INGRESS_TLS_ENABLED", true); err != nil {
		return c, err
	}
	if c.Ingress.Gate, err = boolean("QITS_INGRESS_AUTH_ENABLED", true); err != nil {
		return c, err
	}
	if c.Ingress.CORS, err = boolean("QITS_INGRESS_CORS_ENABLED", true); err != nil {
		return c, err
	}
	if c.PublicClaim, err = boolean("QITS_PUBLIC_CLAIM_ENABLED", true); err != nil {
		return c, err
	}
	if c.Follow.Enabled, err = boolean("QITS_GITHOST_FOLLOW_ENABLED", false); err != nil {
		return c, err
	}
	if c.Follow.Interval, err = duration("QITS_GITHOST_FOLLOW_INTERVAL", time.Minute); err != nil {
		return c, err
	}
	domain := os.Getenv("QITS_DOMAIN")
	c.Follow.ProjectsURL = origin(os.Getenv("QITS_PROJECTS_URL"), "projects", domain)
	if c.Follow.Enabled && c.Follow.ProjectsURL == "" {
		return c, fmt.Errorf("QITS_GITHOST_FOLLOW_ENABLED is true, but there is no QITS_PROJECTS_URL or QITS_DOMAIN to reach qits-projects")
	}
	c.DeploymentsURL = origin(os.Getenv("QITS_DEPLOYMENTS_URL"), "deployments", domain)
	c.ReleaseURL = origin(os.Getenv("QITS_RELEASE_URL"), "release", domain)
	c.MaintenanceURL = origin(os.Getenv("QITS_MAINTENANCE_URL"), "maintenance", domain)
	c.ArtifactsURL = origin(os.Getenv("QITS_ARTIFACTS_URL"), "artifacts", domain)
	if v := strings.TrimRight(strings.TrimSpace(os.Getenv("QITS_GITHOST_EGRESS_URL")), "/"); v != "" {
		c.EgressURL = v
	} else if rawEnv != "" {
		c.EgressURL = fmt.Sprintf("http://%s-qits-egress-goservice:8081", rawEnv)
	}
	if c.Backup.Enabled, err = boolean("QITS_GITHOST_BACKUP_ENABLED", true); err != nil {
		return c, err
	}
	if c.Backup.Interval, err = duration("QITS_GITHOST_BACKUP_INTERVAL", time.Hour); err != nil {
		return c, err
	}
	if c.Backup.Debounce, err = duration("QITS_GITHOST_BACKUP_DEBOUNCE", 2*time.Second); err != nil {
		return c, err
	}
	if c.Backup.TwinCheckTimeout, err = duration("QITS_GITHOST_BACKUP_TWIN_CHECK_TIMEOUT", 30*time.Second); err != nil {
		return c, err
	}
	if c.Backup.SignInLinger, err = duration("QITS_GITHOST_SIGNIN_LINGER", time.Minute); err != nil {
		return c, err
	}
	if c.TagGC.KeepNewest, err = count("QITS_GITHOST_GC_TAGS_KEEP_NEWEST", 5); err != nil {
		return c, err
	}
	if c.TagGC.MinAge, err = duration("QITS_GITHOST_GC_TAGS_MIN_AGE", 24*time.Hour); err != nil {
		return c, err
	}
	if c.Bootstrap.Enabled, err = boolean("QITS_BOOTSTRAP_INGRESS_GIT_ENABLED", false); err != nil {
		return c, err
	}
	if c.Bootstrap.Enabled {
		c.Bootstrap.SecretHash = os.Getenv("QITS_BOOTSTRAP_INGRESS_GIT_SECRET_HASH")
		c.Bootstrap.Repository = os.Getenv("QITS_BOOTSTRAP_INGRESS_GIT_REPOSITORY")
		c.Bootstrap.RefPattern = os.Getenv("QITS_BOOTSTRAP_INGRESS_GIT_REF_PATTERN")
		if c.Bootstrap.ExpiresAt, err = time.Parse(time.RFC3339, os.Getenv("QITS_BOOTSTRAP_INGRESS_GIT_EXPIRES_AT")); err != nil {
			return c, fmt.Errorf("QITS_BOOTSTRAP_INGRESS_GIT_EXPIRES_AT: %w", err)
		}
	}
	return c, nil
}

// publicURL is the configured origin without a trailing slash, else the
// githost's host on the domain, else "".
func publicURL(configured, domain string) string { return origin(configured, "githost", domain) }

// origin is the configured origin without a trailing slash, else
// https://<host>.qits.<domain>, else "".
func origin(configured, host, domain string) string {
	if v := strings.TrimRight(strings.TrimSpace(configured), "/"); v != "" {
		return v
	}
	if d := strings.TrimSpace(domain); d != "" {
		return "https://" + host + ".qits." + d
	}
	return ""
}

func get(name, def string) string {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		return v
	}
	return def
}

func duration(name string, def time.Duration) (time.Duration, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	// Quarkus spells durations 15S or PT15S.
	d, err := time.ParseDuration(strings.TrimPrefix(strings.ToLower(v), "pt"))
	if err != nil || d <= 0 {
		return def, fmt.Errorf("%s: %q is not a positive duration such as 90s or 6h", name, v)
	}
	return d, nil
}

// count is a whole number of at least 0.
func count(name string, def int) (int, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		return def, fmt.Errorf("%s: %q is not a whole number of at least 0", name, v)
	}
	return n, nil
}

func boolean(name string, def bool) (bool, error) {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return def, fmt.Errorf("%s: %q is not true or false", name, v)
	}
	return b, nil
}

func list(v string) []string {
	var out []string
	for _, part := range strings.Split(v, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// size reads a byte count with an optional K, M or G suffix (powers of 1024).
func size(v string) (int64, error) {
	v = strings.TrimSpace(strings.ToUpper(v))
	mult := int64(1)
	switch {
	case strings.HasSuffix(v, "K"):
		mult, v = 1<<10, strings.TrimSuffix(v, "K")
	case strings.HasSuffix(v, "M"):
		mult, v = 1<<20, strings.TrimSuffix(v, "M")
	case strings.HasSuffix(v, "G"):
		mult, v = 1<<30, strings.TrimSuffix(v, "G")
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%q is not a positive size", v)
	}
	return n * mult, nil
}
