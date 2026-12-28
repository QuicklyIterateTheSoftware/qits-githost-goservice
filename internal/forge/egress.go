package forge

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"strings"

	"gopkg.in/yaml.v3"
	"qits.wohlben.eu/qits-githost-goservice/internal/apigen"
	"qits.wohlben.eu/qits-githost-goservice/internal/gitrepo"
	"qits.wohlben.eu/qits-githost-goservice/internal/store"
)

// EgressApplicationPrincipal is the `for` principal in .config/qits/egress.yml
// that grants a project's egress route to this service.
const EgressApplicationPrincipal = "application:qits-githost-goservice"

// EgressConfigPath is the path inside a project wrapper repository that declares
// project-scoped egress routes.
const EgressConfigPath = ".config/qits/egress.yml"

const (
	maxEgressConfigBytes = 1 << 20
)

// EgressRoute is one route entry from a project wrapper's .config/qits/egress.yml.
type EgressRoute struct {
	Name    string   `yaml:"name"`
	Target  string   `yaml:"target"`
	For     string   `yaml:"for"`
	Methods []string `yaml:"methods"`
	// Secret names the token qits-egress adds to a call.
	Secret string `yaml:"secret"`
}

type egressConfigFile struct {
	Version int           `yaml:"version"`
	Routes  []EgressRoute `yaml:"routes"`
}

// ParseEgressConfig strictly parses a project wrapper's .config/qits/egress.yml
// (version 1) and returns the validated routes granted to EgressApplicationPrincipal.
func ParseEgressConfig(raw []byte) ([]EgressRoute, error) {
	var doc egressConfigFile
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("egress: invalid yaml: %w", err)
	}
	if doc.Version != 1 {
		return nil, fmt.Errorf("egress: unsupported version %d (want 1)", doc.Version)
	}
	var out []EgressRoute
	for i, rt := range doc.Routes {
		rt.Name = strings.TrimSpace(rt.Name)
		rt.Target = strings.TrimRight(strings.TrimSpace(rt.Target), "/")
		rt.For = strings.TrimSpace(rt.For)
		if rt.For != EgressApplicationPrincipal {
			continue
		}
		if !validEgressRouteName(rt.Name) {
			return nil, fmt.Errorf("egress: route[%d] has invalid name %q", i, rt.Name)
		}
		if err := validateEgressURL(rt.Target); err != nil {
			return nil, fmt.Errorf("egress: route %q has invalid target %q: %w", rt.Name, rt.Target, err)
		}
		out = append(out, rt)
	}
	return out, nil
}

func validEgressRouteName(name string) bool {
	if name == "" {
		return false
	}
	for i, r := range name {
		isAlnum := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if i == 0 {
			if !isAlnum {
				return false
			}
			continue
		}
		if !isAlnum && r != '-' && r != '_' && r != '.' {
			return false
		}
	}
	return true
}

func validateEgressURL(raw string) error {
	if raw == "" || strings.TrimSpace(raw) != raw ||
		strings.ContainsFunc(raw, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return fmt.Errorf("empty or control characters")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if !strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http") {
		return fmt.Errorf("scheme %q must be http or https", u.Scheme)
	}
	if u.Host == "" || u.User != nil || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("must be a plain origin/path URL without credentials, query, or fragment")
	}
	return nil
}

// MatchEgressRoute finds the route for EgressApplicationPrincipal that targetURL
// takes (RouteOf) and returns the rewritten qits-egress gateway URL.
func MatchEgressRoute(egressBaseURL, projectID string, routes []EgressRoute, targetURL string) (string, bool) {
	base := strings.TrimRight(strings.TrimSpace(egressBaseURL), "/")
	projectID = strings.TrimSpace(projectID)
	targetURL = strings.TrimSpace(targetURL)
	if base == "" || projectID == "" {
		return "", false
	}
	best, ok := RouteOf(routes, targetURL)
	if !ok {
		return "", false
	}
	return base + "/project-" + projectID + "-" + best.Name + strings.TrimPrefix(targetURL, best.Target), true
}

// RouteOf finds the route for EgressApplicationPrincipal whose target
// (stripped of trailing `/`) is the longest prefix matching targetURL (exact match
// or followed by `/`).
func RouteOf(routes []EgressRoute, targetURL string) (EgressRoute, bool) {
	var best EgressRoute
	u, err := url.Parse(targetURL)
	if err != nil || u.Host == "" || u.User != nil || u.Opaque != "" ||
		(!strings.EqualFold(u.Scheme, "https") && !strings.EqualFold(u.Scheme, "http")) {
		return best, false
	}
	matched := false
	for _, rt := range routes {
		if strings.TrimSpace(rt.For) != EgressApplicationPrincipal {
			continue
		}
		rt.Name = strings.TrimSpace(rt.Name)
		rt.Target = strings.TrimRight(strings.TrimSpace(rt.Target), "/")
		if !validEgressRouteName(rt.Name) || rt.Target == "" {
			continue
		}
		if (targetURL == rt.Target || strings.HasPrefix(targetURL, rt.Target+"/")) && (!matched || len(rt.Target) > len(best.Target)) {
			best, matched = rt, true
		}
	}
	return best, matched
}

// EgressResolver resolves external URLs to qits-egress-goservice gateway routes
// declared in each project wrapper's .config/qits/egress.yml at refs/heads/main.
type EgressResolver struct {
	BaseURL string
	DB      store.DBTX
	Repos   *gitrepo.Store
	Log     *slog.Logger
}

// Resolve returns the gateway URL for targetURL by the routes of projectID
// (Routes); no matching route returns ("", false).
func (r *EgressResolver) Resolve(ctx context.Context, projectID, targetURL string) (string, bool) {
	routes := r.Routes(ctx, projectID)
	if len(routes) == 0 {
		return "", false
	}
	return MatchEgressRoute(r.BaseURL, projectID, routes, targetURL)
}

// Routes looks up projectID's wrapper repository on disk and reads the routes
// granted to this service from refs/heads/main:.config/qits/egress.yml. Missing
// wrapper, missing file or unconfigured BaseURL is none.
func (r *EgressResolver) Routes(ctx context.Context, projectID string) []EgressRoute {
	if r == nil || strings.TrimRight(strings.TrimSpace(r.BaseURL), "/") == "" ||
		strings.TrimSpace(projectID) == "" || r.DB == nil || r.Repos == nil {
		return nil
	}
	wrapperID, ok := r.wrapperID(ctx, projectID)
	if !ok {
		return nil
	}
	repo, err := r.Repos.Open(wrapperID)
	if err != nil {
		r.warn("could not open the project wrapper for egress resolution", "project", projectID, "error", err)
	}
	if repo == nil {
		return nil
	}
	raw, over, err := repo.RunCapped(ctx, maxEgressConfigBytes, "show", "refs/heads/main:"+EgressConfigPath)
	if err != nil {
		// Absent refs/heads/main or absent .config/qits/egress.yml -> no routes, no error.
		return nil
	}
	if over {
		r.warn("wrapper egress config exceeded size limit", "project", projectID, "wrapper", wrapperID, "limit", maxEgressConfigBytes)
		return nil
	}
	routes, err := ParseEgressConfig(raw)
	if err != nil {
		r.warn("wrapper egress config could not be parsed", "project", projectID, "wrapper", wrapperID, "error", err)
		return nil
	}
	return routes
}

func (r *EgressResolver) wrapperID(ctx context.Context, projectID string) (string, bool) {
	rows, err := store.New(r.DB).ListProjectRepositories(ctx, projectID)
	if err != nil {
		r.warn("could not look up project wrapper for egress resolution", "project", projectID, "error", err)
		return "", false
	}
	for _, row := range rows {
		if row.Archetype.Valid && row.Archetype.String == apigen.RepositoryArchetypeProject.String() {
			return row.ID, true
		}
	}
	return "", false
}

func (r *EgressResolver) warn(msg string, args ...any) {
	if r.Log != nil {
		r.Log.Warn(msg, args...)
	}
}
