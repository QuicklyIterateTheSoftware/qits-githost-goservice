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

// DeploymentActiveCheck asks qits-deployments whether a repository is actively deployed.
type DeploymentActiveCheck interface {
	Check(ctx context.Context, repositoryName string) (DeploymentActiveResult, error)
}

// ReleaseRequestSummary is one release request returned by qits-release.
type ReleaseRequestSummary struct {
	ID          string `json:"id"`
	QualifiedID string `json:"qualifiedId"`
	State       string `json:"state"`
}

// OpenedReleaseRequest identifies a release request created or joined on qits-release.
type OpenedReleaseRequest struct {
	ID          string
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
	Purge(ctx context.Context, application, repositoryName string) (int, error)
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

// Check asks qits-deployments whether repositoryName has active deployments or pending requests.
func (c *DeploymentsClient) Check(ctx context.Context, repositoryName string) (DeploymentActiveResult, error) {
	if strings.TrimSpace(repositoryName) == "" {
		return DeploymentActiveResult{}, errors.New("repositoryName is blank")
	}
	base := strings.TrimRight(strings.TrimSpace(c.URL), "/")
	if base == "" {
		return DeploymentActiveResult{}, fmt.Errorf("%w: QITS_DEPLOYMENTS_URL is not configured", ErrUnconfigured)
	}
	endpoint := base + "/deployments/api/repositories/" + url.PathEscape(repositoryName) + "/active"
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
			ID          string `json:"id"`
			QualifiedID string `json:"qualifiedId"`
		} `json:"request"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return OpenedReleaseRequest{}, fmt.Errorf("qits-release returned invalid JSON: %w", err)
	}
	if strings.TrimSpace(body.Request.ID) == "" {
		return OpenedReleaseRequest{}, errors.New("qits-release answered without request.id")
	}
	return OpenedReleaseRequest{ID: body.Request.ID, QualifiedID: body.Request.QualifiedID}, nil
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
func (c *ArtifactsClient) Purge(ctx context.Context, application, repositoryName string) (int, error) {
	if strings.TrimSpace(application) == "" || strings.TrimSpace(repositoryName) == "" {
		return 0, errors.New("application and repositoryName are required")
	}
	base := strings.TrimRight(strings.TrimSpace(c.URL), "/")
	if base == "" {
		return 0, fmt.Errorf("%w: QITS_ARTIFACTS_URL is not configured", ErrUnconfigured)
	}
	payload, err := json.Marshal(map[string][]string{"repositories": {repositoryName}})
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
	patchReq, err := http.NewRequestWithContext(ctx, http.MethodPatch, patchURL, bytes.NewReader(payload))
	if err != nil {
		return "", err
	}
	setGitHubHeaders(patchReq, token, true)
	res, err := client.Do(patchReq)
	if err != nil {
		return "", fmt.Errorf("could not reach GitHub API: %w", err)
	}
	raw, readErr := io.ReadAll(io.LimitReader(res.Body, maxPeerAnswer+1))
	res.Body.Close()
	if readErr != nil {
		return "", fmt.Errorf("could not read GitHub API response: %w", readErr)
	}
	if res.StatusCode == http.StatusOK {
		return updatedURL, nil
	}
	if res.StatusCode == http.StatusNotFound {
		if probeURL == "" {
			return "", fmt.Errorf("GitHub answered 404 for %s/%s", owner, currentRepo)
		}
		probeReq, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
		if err != nil {
			return "", err
		}
		setGitHubHeaders(probeReq, token, false)
		probeRes, err := client.Do(probeReq)
		if err != nil {
			return "", fmt.Errorf("could not reach GitHub API while probing target repository: %w", err)
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(probeRes.Body, maxPeerAnswer))
		probeRes.Body.Close()
		if probeRes.StatusCode == http.StatusOK {
			if r.Log != nil {
				r.Log.Info("GitHub backup twin was already renamed", "owner", owner, "previous", currentRepo, "name", newRepoName)
			}
			return updatedURL, nil
		}
		return "", fmt.Errorf("GitHub answered 404 for %s/%s and %d for %s/%s", owner, currentRepo, probeRes.StatusCode, owner, newRepoName)
	}
	return "", fmt.Errorf("GitHub answered %d: %s", res.StatusCode, clip(string(raw)))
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
