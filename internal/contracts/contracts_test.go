// Package contracts_test holds this service's contracts to the platform's
// contract tooling (qits-integrations-golib contracts), as the Java githost
// holds its own: the consumers' published pacts, the golden masters, the
// OpenAPI document, this service's own consumer pacts and the call guard.
// This service declares; the library does the work.
package contracts_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"
	artifactsgoldenmasters "qits.wohlben.eu/qits-artifacts-goservice-golden-masters"
	certificatesgoldenmasters "qits.wohlben.eu/qits-certificates-golden-masters"
	deploymentsgoldenmasters "qits.wohlben.eu/qits-deployments-goservice-golden-masters"
	eventsgoldenmasters "qits.wohlben.eu/qits-events-golden-masters"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-githost-goservice/internal/access"
	"qits.wohlben.eu/qits-githost-goservice/internal/api"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/backups"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/archive"
	"qits.wohlben.eu/qits-githost-goservice/internal/certificate"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	idpgoldenmasters "qits.wohlben.eu/qits-idp-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	releasegoldenmasters "qits.wohlben.eu/qits-release-golden-masters"
)

func TestMain(m *testing.M) {
	contracts.RoleFindingsFail = true
	testkit.Main(m)
}

// start runs the service with the provider states and a bearer that holds
// every role a consumer's call may need.
func start(t *testing.T) (*testkit.Env, *states, func(*http.Request)) {
	// The states have no open release request, so a consumer's rename goes through.
	releases, peers := testkit.NewReleases(t), archivePeers(t)
	env := testkit.Start(t, testkit.Options{Routes: api.Routes, Config: func(c *config.Config) {
		c.ReleaseURL, c.DeploymentsURL, c.MaintenanceURL = releases.URL, peers, peers
	}})
	bearer := env.Idp.Mint(t, []string{"qits:admin", "qits:system", "clients/" + testkit.StorageClient}, nil)
	return env, &states{t: t, env: env}, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+bearer) }
}

// archivePeers is a qits-deployments and a qits-maintenance to which nothing
// stands in the way of an archive: no deployment and no dependent.
func archivePeers(t *testing.T) string {
	mux := http.NewServeMux()
	answer := func(pattern, body string) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
		})
	}
	answer("GET /deployments/api/repositories/{name}/active", `{"active":false,"applications":[],"pendingRequests":[]}`)
	answer("GET /maintenance/api/repositories/{name}/archive-blockers", `{"blocked":false,"blockers":[]}`)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestConsumerPacts verifies the pacts the consumers PUBLISHED for the
// provider .config/qits/release.yml names (this repository,
// qits-githost-goservice): every deployed and rollback version.
func TestConsumerPacts(t *testing.T) {
	env, s, prepare := start(t)
	handlers := models.StateHandlers{}
	for name, setup := range s.handlers() {
		handlers[name] = func(setUp bool, _ models.ProviderState) (models.ProviderStateResponse, error) {
			if !setUp {
				return nil, nil
			}
			s.reset()
			return models.ProviderStateResponse(setup()), nil
		}
	}
	contracts.Verify(t, contracts.Options{Golden: golden(env, s, prepare), Request: provider.VerifyRequest{
		ProviderBaseURL: env.URL,
		StateHandlers:   handlers,
		RequestFilter: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				prepare(r)
				next.ServeHTTP(w, r)
			})
		},
	}})
}

// TestGoldenMasters keeps golden-masters/ current: the set the Java githost
// published, which the consumers write their pacts against, with the events
// each operation publishes (qits-3411) and their payloads (qits-5244).
func TestGoldenMasters(t *testing.T) {
	contracts.CheckGoldenMasters(t, golden(start(t)))
}

// golden is how the golden masters are replayed, for TestGoldenMasters and for
// a consumer's pact of an event (TestConsumerPacts).
func golden(env *testkit.Env, s *states, prepare func(*http.Request)) contracts.GoldenOptions {
	return contracts.GoldenOptions{
		BaseURL: env.URL,
		Prepare: prepare,
		Setup:   s.setUp,
		PublishedEvents: func() []contracts.PublishedEvent {
			var out []contracts.PublishedEvent
			for _, e := range env.Bus.Take() {
				out = append(out, contracts.PublishedEvent{Name: e.Name, Payload: e.Payload})
			}
			return out
		},
		// The recorded archive and unarchive ask for what the repository already
		// is, and publish nothing.
		Scenarios: []contracts.EventScenario{
			{Name: "a-repository-is-archived", Run: s.publishing(prepare, "activeRepositoryId", "archive", archive.ArchivedEvent, archive.RenamedEvent)},
			{Name: "a-repository-is-unarchived", Run: s.publishing(prepare, "archivedRepositoryId", "unarchive", archive.UnarchivedEvent, archive.RenamedEvent)},
		},
	}
}

// publishing is a scenario that sends action to the repository which the state
// "an archived repository and an active one" names by param, and fails unless
// that publishes events.
func (s *states) publishing(prepare func(*http.Request), param, action string, events ...string) func(context.Context) error {
	return func(ctx context.Context) error {
		id := s.setUp(s.t, "an archived repository and an active one")[param].(string)
		s.env.Bus.Take() // what the set-up published
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.env.URL+"/githost/api/repositories/"+id+"/"+action, nil)
		if err != nil {
			return err
		}
		prepare(req)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			return err
		}
		if res.StatusCode != http.StatusOK {
			return fmt.Errorf("%s answered %d: %s", action, res.StatusCode, body)
		}
		published := s.env.Bus.Names()
		for _, e := range events {
			if !slices.Contains(published, e) {
				return fmt.Errorf("%s published %v, not %s", action, published, e)
			}
		}
		return nil
	}
}

// setUp empties the host and brings it into one state of the golden masters.
func (s *states) setUp(t *testing.T, state string) map[string]any {
	setup, ok := s.handlers()[state]
	if !ok {
		t.Fatalf("no provider state %q", state)
	}
	s.reset()
	return setup()
}

// TestRoles holds the roles docs/openapi.yml names to the running service. A
// token that is bound by its claims gets those of the state's own project and
// repository, as qits-idp mints them.
func TestRoles(t *testing.T) {
	env, s, _ := start(t)
	var state params
	contracts.CheckRoles(t, contracts.RolesOptions{
		Golden: contracts.GoldenOptions{BaseURL: env.URL, Setup: func(t *testing.T, name string) map[string]any {
			state = s.setUp(t, name)
			return state
		}},
		Authorization: func(t *testing.T, roles ...string) string {
			claims := map[string]any{}
			if len(roles) == 1 {
				switch roles[0] {
				case access.AdminRole, access.AdminAgentRole:
					claims[access.CredentialTypeClaim] = access.CLICredential
				case access.DeskRole:
					claims[access.ContextKindClaim] = access.DeskContextKind
					claims[access.ProjectClaim] = state["projectId"]
				case access.ReadRole:
					claims[access.ProjectClaim] = state["projectId"]
					claims[access.RepositoryClaim] = state["repositoryId"]
				}
			}
			return "Bearer " + env.Idp.Mint(t, roles, claims)
		},
		Exceptions: map[string]string{
			"backupResetRepository qits:desk":       "the delivery desk decides with a token that holds qits:agent too",
			"setProjectBackupAddress qits:desk":     "the delivery desk decides with a token that holds qits:agent too",
			"removeProjectBackupAddress qits:desk":  "the delivery desk decides with a token that holds qits:agent too",
			"backupResetRepository qits:desk-admin": "the route admits it, but only a person, the project's delivery desk and qits:system may decide",
		},
	})
}

// TestOpenAPI keeps docs/openapi.yml in step with the routes. A route
// qits-projects leaves out of its own document (the sign-in websocket) is
// left out here too, as qits-workspaces-goservice does (app.Documented). The
// cold boot's ingress is switched on: the document has it.
func TestOpenAPI(t *testing.T) {
	env := testkit.Start(t, testkit.Options{Routes: api.Routes, Config: func(c *config.Config) { c.Bootstrap.Enabled = true }})
	contracts.CheckOpenAPI(t, contracts.OpenAPIOptions{Register: func(m contracts.Mux) {
		env.Register(app.Documented(app.Mux(m), backups.RemoteLoginRoute))
	}})
}

// ownPacts are this service's calls to other services, built from the
// providers' golden masters, from their golden-masters modules (go.mod): the
// libraries' kits, with the certificate's durable listener, and the
// certificate fetch, and the calls of an archive.
func ownPacts(t *testing.T) []contracts.ConsumerPact {
	return []contracts.ConsumerPact{
		contracts.IdpPact(t, idpgoldenmasters.FS, contracts.IdpCalls{Discover: auth.PactDiscover, JWKS: auth.PactJWKS, Mint: auth.PactMint,
			// The gate (qits-3260): a caller's client pair, and a qits_tok_ value.
			Grant: auth.PactGrant, IntrospectToken: auth.PactIntrospectToken}),
		contracts.EventsPact(t, eventsgoldenmasters.FS, contracts.EventsCalls{
			Publish: eventstream.PactPublish, Body: eventstream.PactEventBody,
			Newest: eventstream.PactNewest, After: eventstream.PactAfter, PageSize: eventstream.PactPageSize,
			Listeners: []contracts.CatchUpListener{
				{ConsumerID: certificate.ListenerID, Names: certificate.Events},
			},
		}),
		artifactsPact(t),
		releasePact(t),
		deploymentsPact(t),
		// The certificate held in memory (qits-3258).
		contracts.CertificatesPact(t, certificatesgoldenmasters.FS, contracts.CertificatesCalls{Fetch: tlscert.PactFetch}),
		certificateEventsPact(t),
	}
}

// deploymentsPact covers the question whether the repository to archive is deployed, asked for its
// project (qits-5104): the one that qits-deployments has the recorded application in.
func deploymentsPact(t *testing.T) contracts.ConsumerPact {
	const project = "contract-project"
	deployments := contracts.MustReadGoldenMasters(t, deploymentsgoldenmasters.FS, "qits-deployments-goservice")
	return deployments.Pact(t, "qits-githost-goservice", nil,
		contracts.GoldenRow{
			Trigger:     contracts.OnOperation("archiveRepository"),
			State:       "an application deployed in an environment",
			OperationID: "getRepositoryActiveDeployments",
			Client:      "internal/archive.DeploymentsClient.Check",
			Query:       map[string]string{"project": project},
			Consumes: []string{"active", "applications[].applicationName", "applications[].environmentName",
				"applications[].status"},
			Exact: []string{"active"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				got, err := (&archive.DeploymentsClient{URL: base}).Check(ctx, project, op.Params["repoId"])
				if err == nil && (!got.Active || len(got.Applications) == 0 || got.Applications[0].ApplicationName == "") {
					err = fmt.Errorf("the deployments read %+v", got)
				}
				return err
			},
		},
	)
}

// artifactsPact covers artifact purge when archiving with purge=true (epic qits-3743).
func artifactsPact(t *testing.T) contracts.ConsumerPact {
	artifacts := contracts.MustReadGoldenMasters(t, artifactsgoldenmasters.FS, "qits-artifacts-goservice")
	return artifacts.Pact(t, "qits-githost-goservice", nil,
		contracts.GoldenRow{
			Trigger:     contracts.OnOperation("archiveRepository"),
			State:       "an application with published artifacts",
			OperationID: "purgeApplication",
			Client:      "internal/archive.ArtifactsClient.Purge",
			Consumes:    []string{"removed[].name"},
			// The recording's body is the provider's fixture and names no project yet.
			Body:     []byte(`{"project":"qits","repositories":["contract-application-service"]}`),
			BodyType: "application/json",
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				n, err := (&archive.ArtifactsClient{URL: base}).Purge(ctx, op.Params["application"], "qits", op.Params["repository"])
				if err == nil && n == 0 {
					err = errors.New("expected removed packages")
				}
				return err
			},
		},
	)
}

// releasePact is what an archive reads of qits-release (qits-4873): the
// repository's requests, of which an open one stops it, and the request it opens
// for the wrapper, both by their qualified id. An open one also stops a rename,
// whichever operation makes it (qits-5161).
func releasePact(t *testing.T) contracts.ConsumerPact {
	release := contracts.MustReadGoldenMasters(t, releasegoldenmasters.FS, "qits-release-service")
	rows := []contracts.GoldenRow{
		{
			Trigger:     contracts.OnOperation("archiveRepository"),
			State:       "a project with a finalized release request",
			OperationID: "listRepositoryReleaseRequests",
			Client:      "internal/archive.ReleaseClient.ListRequests",
			Consumes: []string{"requests[].qualifiedId", "requests[].state",
				"requests[].sources[].kind", "requests[].sources[].name"},
			AnyLength: []string{"requests", "requests[].sources"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				got, err := (&archive.ReleaseClient{URL: base}).ListRequests(ctx, op.Params["repoId"])
				if err == nil && (len(got) == 0 || got[0].QualifiedID == "" || len(got[0].Sources) == 0) {
					err = fmt.Errorf("the requests read %+v", got)
				}
				return err
			},
		},
		{
			Trigger:     contracts.OnOperation("archiveRepository"),
			State:       "a repository with a branch to release",
			OperationID: "createReleaseRequest",
			Client:      "internal/archive.ReleaseClient.OpenRequest",
			Consumes:    []string{"request.qualifiedId"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				var ask struct{ Branch string }
				if err := json.Unmarshal(op.Body, &ask); err != nil {
					return err
				}
				got, err := (&archive.ReleaseClient{URL: base}).OpenRequest(ctx, op.Params["repoId"], ask.Branch)
				if err == nil && got.QualifiedID == "" {
					err = fmt.Errorf("the request reads %+v", got)
				}
				return err
			},
		},
	}
	for _, renames := range []string{"renameProjectRepository", "putRepositoryRecord", "putRepositoryNames", "adoptProjectRepository"} {
		rows = append(rows, contracts.GoldenRow{
			Trigger:     contracts.OnOperation(renames),
			State:       "a project with a finalized release request",
			OperationID: "listRepositoryReleaseRequests",
			Client:      "internal/archive.ReleaseClient.ListRequests",
			Consumes:    []string{"requests[].qualifiedId", "requests[].state"},
			AnyLength:   []string{"requests"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				got, err := (&archive.ReleaseClient{URL: base}).ListRequests(ctx, op.Params["repoId"])
				if err == nil && (len(got) == 0 || got[0].QualifiedID == "" || got[0].State == "") {
					err = fmt.Errorf("the requests read %+v", got)
				}
				return err
			},
		})
	}
	return release.Pact(t, "qits-githost-goservice", nil, rows...)
}

func TestOwnPacts(t *testing.T) {
	for _, p := range ownPacts(t) {
		p.Run(t)
	}
}

// TestEveryCallHasAPact fails when the code makes a call no pact covers.
func TestEveryCallHasAPact(t *testing.T) {
	contracts.Guard(t, contracts.GuardOptions{
		Pacts: ownPacts(t),
		Excluded: map[string]string{
			"internal/archive.MaintenanceClient.Check": "qits-maintenance-service does not publish a Go golden-masters module yet (maven/npm only)",
			"internal/archive.githubCall.do":           "calls external GitHub REST API (api.github.com) for GitHubTwinRenamer, not a qits platform service",
		},
	})
}
