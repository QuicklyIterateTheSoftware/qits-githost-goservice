package archive

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// ErrUnconfigured reports that a required peer URL or credential is not set.
// Callers map it to 503 Service Unavailable so archiving fails closed.
var ErrUnconfigured = errors.New("archive: peer is not configured")

const (
	maxPeerAnswer      = 8 << 20
	defaultGitHubAPI   = "https://api.github.com"
	githubAPIVersion   = "2022-11-28"
	githubUserAgent    = "qits-githost"
	maxErrorBodyLength = 300
)

// Peers bundles the external clients used by Service.
type Peers struct {
	Deployments   DeploymentActiveCheck
	Releases      ReleaseRequests
	Blockers      ArchiveBlockersCheck
	Artifacts     ArtifactsPurge
	BackupRenamer BackupTwinRenamer
	// Twins reads a backup twin for a restore (qits-4315).
	Twins TwinSource
}

// ActiveApplication is a running deployment of a repository reported by qits-deployments.
type ActiveApplication struct {
	ApplicationName string `json:"applicationName"`
	EnvironmentName string `json:"environmentName"`
	Status          string `json:"status"`
}

// PendingDeploymentRequest is an open deployment request reported by qits-deployments.
type PendingDeploymentRequest struct {
	ID              string `json:"id"`
	ApplicationName string `json:"applicationName"`
	EnvironmentName string `json:"environmentName"`
	Status          string `json:"status"`
}

// DeploymentActiveResult is the answer of GET /deployments/api/repositories/{name}/active.
type DeploymentActiveResult struct {
	Active          bool
	Applications    []ActiveApplication
	PendingRequests []PendingDeploymentRequest
}

// DeploymentActiveCheck asks qits-deployments whether a repository is actively deployed. projectSlug is
// its project's; with "" the repositories of this name in all projects count as one.
type DeploymentActiveCheck interface {
	Check(ctx context.Context, projectSlug, repositoryName string) (DeploymentActiveResult, error)
}

// ReleaseRequestSummary is one release request returned by qits-release.
type ReleaseRequestSummary struct {
	ID          string `json:"id"`
	QualifiedID string `json:"qualifiedId"`
	State       string `json:"state"`
	// Sources are what the request folds; a BRANCH source names a branch of
	// the repository.
	Sources []ReleaseRequestSource `json:"sources"`
}

// ReleaseRequestSource is one source of a release request on qits-release
// (kind BRANCH names the branch in Name).
type ReleaseRequestSource struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
}

// OpenedReleaseRequest identifies a release request created or joined on qits-release.
type OpenedReleaseRequest struct {
	QualifiedID string
}

// ReleaseRequests reads and opens release requests on qits-release.
type ReleaseRequests interface {
	ListRequests(ctx context.Context, repoID string) ([]ReleaseRequestSummary, error)
	OpenRequest(ctx context.Context, repoID, branch string) (OpenedReleaseRequest, error)
}

// DependentBlocker is a live repository depending on the repository being archived.
type DependentBlocker struct {
	Repository string   `json:"repository"`
	Pacts      bool     `json:"pacts"`
	Pins       []string `json:"pins"`
}

// ArchiveBlockersResult is the answer of GET /maintenance/api/repositories/{name}/archive-blockers.
type ArchiveBlockersResult struct {
	Blocked  bool
	Blockers []DependentBlocker
}

// ArchiveBlockersCheck asks qits-maintenance whether live dependents block archiving.
type ArchiveBlockersCheck interface {
	Check(ctx context.Context, repositoryName string) (ArchiveBlockersResult, error)
}

// ArtifactsPurge purges published artifacts of an application/repository from qits-artifacts.
type ArtifactsPurge interface {
	Purge(ctx context.Context, application, project, repositoryName string) (int, error)
}

// BackupTwinRenamer renames an external backup twin repository when archiving/unarchiving.
type BackupTwinRenamer interface {
	Rename(ctx context.Context, projectID, currentBackupURL, newRepoName string) (string, error)
}

// DeploymentsClient calls GET /deployments/api/repositories/{name}/active on qits-deployments.
type DeploymentsClient struct {
	URL  string
	HTTP *http.Client
}

// Check asks qits-deployments whether repositoryName has active deployments or pending requests in the
// project. An older qits-deployments ignores the project and answers for the name alone (qits-5104).
func (c *DeploymentsClient) Check(ctx context.Context, projectSlug, repositoryName string) (DeploymentActiveResult, error) {
	if strings.TrimSpace(repositoryName) == "" {
		return DeploymentActiveResult{}, errors.New("repositoryName is blank")
	}
	base := strings.TrimRight(strings.TrimSpace(c.URL), "/")
	if base == "" {
		return DeploymentActiveResult{}, fmt.Errorf("%w: QITS_DEPLOYMENTS_URL is not configured", ErrUnconfigured)
	}
	endpoint := base + "/deployments/api/repositories/" + url.PathEscape(repositoryName) + "/active"
	if projectSlug != "" {
		endpoint += "?project=" + url.QueryEscape(projectSlug)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return DeploymentActiveResult{}, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := httpClient(c.HTTP, 5*time.Second).Do(req)
	if err != nil {
		return DeploymentActiveResult{}, fmt.Errorf("could not reach qits-deployments: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxPeerAnswer+1))
	if err != nil {
		return DeploymentActiveResult{}, fmt.Errorf("could not read qits-deployments response: %w", err)
	}
	if len(raw) > maxPeerAnswer {
		return DeploymentActiveResult{}, fmt.Errorf("qits-deployments response exceeded %d bytes", maxPeerAnswer)
	}
	if res.StatusCode != http.StatusOK {
		return DeploymentActiveResult{}, fmt.Errorf("qits-deployments answered %d", res.StatusCode)
	}
	var body struct {
		Active          *bool                      `json:"active"`
		Applications    []ActiveApplication        `json:"applications"`
		PendingRequests []PendingDeploymentRequest `json:"pendingRequests"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return DeploymentActiveResult{}, fmt.Errorf("qits-deployments returned invalid JSON: %w", err)
	}
	if body.Active == nil {
		return DeploymentActiveResult{}, errors.New("qits-deployments answered without an active boolean")
	}
	return DeploymentActiveResult{
		Active:          *body.Active,
		Applications:    body.Applications,
		PendingRequests: body.PendingRequests,
	}, nil
}

// ReleaseClient calls qits-release-service:
//
//	GET  /release/api/repositories/{repoId}/release-requests?state=all
//	POST /release/api/repositories/{repoId}/release-requests
type ReleaseClient struct {
	URL  string
	HTTP *http.Client
}

// ListRequests lists all release requests for repoID on qits-release.
func (c *ReleaseClient) ListRequests(ctx context.Context, repoID string) ([]ReleaseRequestSummary, error) {
	if strings.TrimSpace(repoID) == "" {
		return nil, errors.New("repoId is blank")
	}
	base := strings.TrimRight(strings.TrimSpace(c.URL), "/")
	if base == "" {
		return nil, fmt.Errorf("%w: QITS_RELEASE_URL is not configured", ErrUnconfigured)
	}
	endpoint := base + "/release/api/repositories/" + url.PathEscape(repoID) + "/release-requests?state=all"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := httpClient(c.HTTP, 10*time.Second).Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach qits-release: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxPeerAnswer+1))
	if err != nil {
		return nil, fmt.Errorf("could not read qits-release response: %w", err)
	}
	if len(raw) > maxPeerAnswer {
		return nil, fmt.Errorf("qits-release response exceeded %d bytes", maxPeerAnswer)
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("qits-release answered %d", res.StatusCode)
	}
	var body struct {
		Requests *[]ReleaseRequestSummary `json:"requests"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, fmt.Errorf("qits-release returned invalid JSON: %w", err)
	}
	if body.Requests == nil {
		return nil, errors.New("qits-release answered without a requests array")
	}
	return *body.Requests, nil
}

// OpenRequest opens (or joins) a release request for branch of repoID on qits-release.
func (c *ReleaseClient) OpenRequest(ctx context.Context, repoID, branch string) (OpenedReleaseRequest, error) {
	if strings.TrimSpace(repoID) == "" || strings.TrimSpace(branch) == "" {
		return OpenedReleaseRequest{}, errors.New("repoId and branch are required")
	}
	base := strings.TrimRight(strings.TrimSpace(c.URL), "/")
	if base == "" {
		return OpenedReleaseRequest{}, fmt.Errorf("%w: QITS_RELEASE_URL is not configured", ErrUnconfigured)
	}
	payload, err := json.Marshal(map[string]string{"branch": branch})
	if err != nil {
		return OpenedReleaseRequest{}, err
	}
	endpoint := base + "/release/api/repositories/" + url.PathEscape(repoID) + "/release-requests"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return OpenedReleaseRequest{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	res, err := httpClient(c.HTTP, 30*time.Second).Do(req)
	if err != nil {
		return OpenedReleaseRequest{}, fmt.Errorf("could not reach qits-release: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxPeerAnswer+1))
	if err != nil {
		return OpenedReleaseRequest{}, fmt.Errorf("could not read qits-release response: %w", err)
	}
	if len(raw) > maxPeerAnswer {
		return OpenedReleaseRequest{}, fmt.Errorf("qits-release response exceeded %d bytes", maxPeerAnswer)
	}
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusCreated {
		return OpenedReleaseRequest{}, fmt.Errorf("qits-release answered %d: %s", res.StatusCode, clip(string(raw)))
	}
	var body struct {
		Request struct {
			QualifiedID string `json:"qualifiedId"`
		} `json:"request"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return OpenedReleaseRequest{}, fmt.Errorf("qits-release returned invalid JSON: %w", err)
	}
	if strings.TrimSpace(body.Request.QualifiedID) == "" {
		return OpenedReleaseRequest{}, errors.New("qits-release answered without request.qualifiedId")
	}
	return OpenedReleaseRequest{QualifiedID: body.Request.QualifiedID}, nil
}

// MaintenanceClient calls GET /maintenance/api/repositories/{name}/archive-blockers on qits-maintenance.
type MaintenanceClient struct {
	URL  string
	HTTP *http.Client
}

// Check asks qits-maintenance whether live dependents block archiving repositoryName.
func (c *MaintenanceClient) Check(ctx context.Context, repositoryName string) (ArchiveBlockersResult, error) {
	if strings.TrimSpace(repositoryName) == "" {
		return ArchiveBlockersResult{}, errors.New("repositoryName is blank")
	}
	base := strings.TrimRight(strings.TrimSpace(c.URL), "/")
	if base == "" {
		return ArchiveBlockersResult{}, fmt.Errorf("%w: QITS_MAINTENANCE_URL is not configured", ErrUnconfigured)
	}
	endpoint := base + "/maintenance/api/repositories/" + url.PathEscape(repositoryName) + "/archive-blockers"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return ArchiveBlockersResult{}, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := httpClient(c.HTTP, 5*time.Second).Do(req)
	if err != nil {
		return ArchiveBlockersResult{}, fmt.Errorf("could not reach qits-maintenance: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxPeerAnswer+1))
	if err != nil {
		return ArchiveBlockersResult{}, fmt.Errorf("could not read qits-maintenance response: %w", err)
	}
	if len(raw) > maxPeerAnswer {
		return ArchiveBlockersResult{}, fmt.Errorf("qits-maintenance response exceeded %d bytes", maxPeerAnswer)
	}
	if res.StatusCode != http.StatusOK {
		return ArchiveBlockersResult{}, fmt.Errorf("qits-maintenance answered %d", res.StatusCode)
	}
	var body struct {
		Blocked  *bool              `json:"blocked"`
		Blockers []DependentBlocker `json:"blockers"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return ArchiveBlockersResult{}, fmt.Errorf("qits-maintenance returned invalid JSON: %w", err)
	}
	if body.Blocked == nil {
		return ArchiveBlockersResult{}, errors.New("qits-maintenance answered without a blocked boolean")
	}
	return ArchiveBlockersResult{Blocked: *body.Blocked, Blockers: body.Blockers}, nil
}

// ArtifactsClient calls POST /artifacts/api/applications/{application}/purge on qits-artifacts.
type ArtifactsClient struct {
	URL  string
	HTTP *http.Client
}

// Purge purges published artifacts for application and repositoryName from qits-artifacts.
func (c *ArtifactsClient) Purge(ctx context.Context, application, project, repositoryName string) (int, error) {
	if strings.TrimSpace(application) == "" || strings.TrimSpace(project) == "" || strings.TrimSpace(repositoryName) == "" {
		return 0, errors.New("application, project and repositoryName are required")
	}
	base := strings.TrimRight(strings.TrimSpace(c.URL), "/")
	if base == "" {
		return 0, fmt.Errorf("%w: QITS_ARTIFACTS_URL is not configured", ErrUnconfigured)
	}
	payload, err := json.Marshal(struct {
		Project      string   `json:"project"`
		Repositories []string `json:"repositories"`
	}{project, []string{repositoryName}})
	if err != nil {
		return 0, err
	}
	endpoint := base + "/artifacts/api/applications/" + url.PathEscape(application) + "/purge"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	res, err := httpClient(c.HTTP, 60*time.Second).Do(req)
	if err != nil {
		return 0, fmt.Errorf("could not reach qits-artifacts: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxPeerAnswer+1))
	if err != nil {
		return 0, fmt.Errorf("could not read qits-artifacts response: %w", err)
	}
	if len(raw) > maxPeerAnswer {
		return 0, fmt.Errorf("qits-artifacts response exceeded %d bytes", maxPeerAnswer)
	}
	if res.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("qits-artifacts answered %d: %s", res.StatusCode, clip(string(raw)))
	}
	var body struct {
		Removed *[]json.RawMessage `json:"removed"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return 0, fmt.Errorf("qits-artifacts returned invalid JSON: %w", err)
	}
	if body.Removed == nil {
		return 0, errors.New("qits-artifacts answered without a removed array")
	}
	return len(*body.Removed), nil
}

var githubHTTPSPattern = regexp.MustCompile(`(?i)^https://github\.com/([^/]+)/([^/]+?)(?:\.git)?/?$`)

// ParseGitHubHTTPS parses https://github.com/{owner}/{repo}(.git) and reports
// whether rawURL is a GitHub HTTPS repository URL and whether it carried a .git suffix.
func ParseGitHubHTTPS(rawURL string) (owner, repo string, hasGitSuffix, ok bool) {
	trimmed := strings.TrimSpace(rawURL)
	m := githubHTTPSPattern.FindStringSubmatch(trimmed)
	if m == nil {
		return "", "", false, false
	}
	withoutSlash := strings.TrimSuffix(trimmed, "/")
	hasGit := strings.HasSuffix(strings.ToLower(withoutSlash), ".git")
	return m[1], m[2], hasGit, true
}

// GitHubTwinRenamer renames a GitHub HTTPS backup twin via the GitHub REST API,
// routing through qits-egress-goservice when the project declares a matching
// egress route, or falling back to the github.com token stored in git-credentials.
// Non-GitHub URLs are returned untouched. Tokens are never logged.
type GitHubTwinRenamer struct {
	// Credentials is the path to <data dir>/credentials/git-credentials.
	Credentials string
	// APIBase overrides https://api.github.com in tests.
	APIBase string
	// HTTP overrides the HTTP client used for direct GitHub calls and plain-HTTP
	// qits-egress-goservice gateway calls.
	HTTP *http.Client
	// PeerHTTP is used as a fallback when EgressToken is nil.
	PeerHTTP *http.Client
	// EgressToken mints the service's OIDC bearer for plain-HTTP qits-egress-goservice
	// gateway calls (httpx.NewClient strips Authorization on http:// origins).
	EgressToken func(context.Context) (string, error)
	// ResolveEgress maps (projectID, targetURL) to a qits-egress-goservice gateway URL.
	ResolveEgress func(ctx context.Context, projectID, targetURL string) (string, bool)
	Log           *slog.Logger
}

// Rename renames a GitHub HTTPS backup twin to newRepoName, preserving any .git suffix.
// If GitHub answers 404 for the old name and 200 for the target name, the rename is
// treated as already completed (idempotent).
func (r *GitHubTwinRenamer) Rename(ctx context.Context, projectID, currentBackupURL, newRepoName string) (string, error) {
	if strings.TrimSpace(currentBackupURL) == "" {
		return currentBackupURL, nil
	}
	owner, currentRepo, hasGit, ok := ParseGitHubHTTPS(currentBackupURL)
	if !ok {
		return currentBackupURL, nil
	}
	suffix := ""
	if hasGit {
		suffix = ".git"
	}
	updatedURL := "https://github.com/" + owner + "/" + newRepoName + suffix
	if currentRepo == newRepoName {
		return updatedURL, nil
	}
	apiBase := strings.TrimRight(strings.TrimSpace(r.APIBase), "/")
	if apiBase == "" {
		apiBase = defaultGitHubAPI
	}
	apiTarget := fmt.Sprintf("%s/repos/%s/%s", apiBase, url.PathEscape(owner), url.PathEscape(currentRepo))
	probeTarget := fmt.Sprintf("%s/repos/%s/%s", apiBase, url.PathEscape(owner), url.PathEscape(newRepoName))

	useEgress := false
	patchURL := apiTarget
	probeURL := probeTarget
	if r.ResolveEgress != nil && strings.TrimSpace(projectID) != "" {
		if gatewayURL, ok := r.ResolveEgress(ctx, projectID, apiTarget); ok {
			useEgress = true
			patchURL = gatewayURL
			if probeGateway, ok := r.ResolveEgress(ctx, projectID, probeTarget); ok {
				probeURL = probeGateway
			} else {
				probeURL = ""
			}
		}
	}

	var token string
	var client *http.Client
	if useEgress {
		if r.EgressToken != nil {
			var err error
			token, err = r.EgressToken(ctx)
			if err != nil {
				return "", fmt.Errorf("could not obtain service token for egress rename: %w", err)
			}
			client = httpClient(r.HTTP, 15*time.Second)
		} else {
			client = httpClient(r.PeerHTTP, 15*time.Second)
		}
	} else {
		var err error
		token, err = readGitHubToken(r.Credentials)
		if err != nil {
			return "", fmt.Errorf("could not read GitHub credential from %s: %w", r.Credentials, err)
		}
		if token == "" {
			return "", fmt.Errorf("no GitHub credential found for github.com in %s", r.Credentials)
		}
		client = httpClient(r.HTTP, 15*time.Second)
	}
	payload, err := json.Marshal(map[string]string{"name": newRepoName})
	if err != nil {
		return "", err
	}
	apiOrigin, err := url.Parse(apiBase)
	if err != nil {
		return "", fmt.Errorf("invalid GitHub API base: %w", err)
	}
	call := githubCall{
		client:    noRedirects(client),
		token:     token,
		apiOrigin: apiOrigin,
		useEgress: useEgress,
		projectID: projectID,
		resolve:   r.ResolveEgress,
	}
	status, raw, err := call.do(ctx, http.MethodPatch, patchURL, payload)
	if err != nil {
		return "", err
	}
	if status == http.StatusOK {
		return updatedURL, nil
	}
	if status == http.StatusNotFound {
		if probeURL == "" {
			return "", fmt.Errorf("GitHub answered 404 for %s/%s", owner, currentRepo)
		}
		probeStatus, _, err := call.do(ctx, http.MethodGet, probeURL, nil)
		if err != nil {
			return "", fmt.Errorf("while probing target repository: %w", err)
		}
		if probeStatus == http.StatusOK {
			if r.Log != nil {
				r.Log.Info("GitHub backup twin was already renamed", "owner", owner, "previous", currentRepo, "name", newRepoName)
			}
			return updatedURL, nil
		}
		return "", fmt.Errorf("GitHub answered 404 for %s/%s and %d for %s/%s", owner, currentRepo, probeStatus, owner, newRepoName)
	}
	return "", fmt.Errorf("GitHub answered %d: %s", status, clip(string(raw)))
}

// maxGitHubRedirects caps how many redirects one GitHub call follows.
const maxGitHubRedirects = 5

// githubCall sends one GitHub REST request and follows GitHub's redirects itself:
// a renamed repository answers 301 to /repositories/<id>, and net/http would
// follow that as a GET (for 301/302) or drop the Authorization header (for any
// host change), so GitHub answers 401 (qits-4196). The request is re-sent with its
// method, body and token to a Location on the same origin, or, through the egress
// gateway, to a Location on the GitHub API origin mapped by ResolveEgress. Any
// other Location is refused before the token is sent.
type githubCall struct {
	client    *http.Client
	token     string
	apiOrigin *url.URL
	useEgress bool
	projectID string
	resolve   func(ctx context.Context, projectID, targetURL string) (string, bool)
}

func (c githubCall) do(ctx context.Context, method, target string, body []byte) (int, []byte, error) {
	current, err := url.Parse(target)
	if err != nil {
		return 0, nil, err
	}
	for hop := 0; ; hop++ {
		var reader io.Reader
		if body != nil {
			reader = bytes.NewReader(body)
		}
		req, err := http.NewRequestWithContext(ctx, method, current.String(), reader)
		if err != nil {
			return 0, nil, err
		}
		setGitHubHeaders(req, c.token, body != nil)
		res, err := c.client.Do(req)
		if err != nil {
			return 0, nil, fmt.Errorf("could not reach GitHub API: %w", err)
		}
		raw, readErr := io.ReadAll(io.LimitReader(res.Body, maxPeerAnswer+1))
		res.Body.Close()
		if readErr != nil {
			return 0, nil, fmt.Errorf("could not read GitHub API response: %w", readErr)
		}
		switch res.StatusCode {
		case http.StatusMovedPermanently, http.StatusFound, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		default:
			return res.StatusCode, raw, nil
		}
		location := res.Header.Get("Location")
		if location == "" {
			return res.StatusCode, raw, nil
		}
		if hop >= maxGitHubRedirects {
			return 0, nil, fmt.Errorf("GitHub API redirected more than %d times", maxGitHubRedirects)
		}
		next, err := c.redirectTarget(ctx, current, location)
		if err != nil {
			return 0, nil, err
		}
		current = next
	}
}

// redirectTarget decides where a redirect is re-sent, or refuses it.
func (c githubCall) redirectTarget(ctx context.Context, current *url.URL, location string) (*url.URL, error) {
	loc, err := url.Parse(location)
	if err != nil {
		return nil, fmt.Errorf("GitHub API answered an unparseable redirect: %w", err)
	}
	next := current.ResolveReference(loc)
	if sameOrigin(next, current) {
		return next, nil
	}
	if c.useEgress && sameOrigin(next, c.apiOrigin) {
		if c.resolve == nil {
			return nil, fmt.Errorf("GitHub API redirected to %s, which has no egress route", redactURL(next))
		}
		gateway, ok := c.resolve(ctx, c.projectID, next.String())
		if !ok {
			return nil, fmt.Errorf("GitHub API redirected to %s, which has no egress route", redactURL(next))
		}
		return url.Parse(gateway)
	}
	return nil, fmt.Errorf("refusing GitHub API redirect to another host: %s", redactURL(next))
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) && strings.EqualFold(a.Host, b.Host)
}

func redactURL(u *url.URL) string {
	c := *u
	c.User = nil
	c.RawQuery = ""
	c.Fragment = ""
	return c.String()
}

// noRedirects returns a shallow copy of c that hands every redirect back to the
// caller, leaving the shared client untouched.
func noRedirects(c *http.Client) *http.Client {
	cp := *c
	cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &cp
}

func setGitHubHeaders(req *http.Request, token string, jsonBody bool) {
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", githubAPIVersion)
	req.Header.Set("User-Agent", githubUserAgent)
	if jsonBody {
		req.Header.Set("Content-Type", "application/json")
	}
}

// readGitHubToken extracts the github.com credential token from a git-credentials file.
// The token is never returned in errors or logged.
func readGitHubToken(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", nil
	}
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		u, err := url.Parse(line)
		if err != nil || !strings.EqualFold(u.Hostname(), "github.com") || u.User == nil {
			continue
		}
		if pass, ok := u.User.Password(); ok && strings.TrimSpace(pass) != "" {
			return pass, nil
		}
		if user := u.User.Username(); strings.TrimSpace(user) != "" {
			return user, nil
		}
	}
	return "", sc.Err()
}

func httpClient(c *http.Client, timeout time.Duration) *http.Client {
	if c != nil {
		return c
	}
	return &http.Client{Timeout: timeout}
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxErrorBodyLength {
		return s
	}
	return s[:maxErrorBodyLength] + "…"
}
