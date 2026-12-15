// Package contracts_test holds this service's contracts to the platform's
// contract tooling (qits-integrations-golib contracts), as the Java githost
// holds its own: the consumers' published pacts, the golden masters, the
// OpenAPI document, this service's own consumer pacts and the call guard.
// This service declares; the library does the work.
package contracts_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"
	artifactsgoldenmasters "qits.wohlben.eu/qits-artifacts-goservice-golden-masters"
	certificatesgoldenmasters "qits.wohlben.eu/qits-certificates-golden-masters"
	eventsgoldenmasters "qits.wohlben.eu/qits-events-golden-masters"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-githost-goservice/internal/api"
	"qits.wohlben.eu/qits-githost-goservice/internal/api/backups"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/archive"
	"qits.wohlben.eu/qits-githost-goservice/internal/certificate"
	"qits.wohlben.eu/qits-githost-goservice/internal/follow"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	idpgoldenmasters "qits.wohlben.eu/qits-idp-golden-masters"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
	"qits.wohlben.eu/qits-integrations-golib/publishes"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
	projectsgoldenmasters "qits.wohlben.eu/qits-projects-golden-masters"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// start runs the service with the provider states and a bearer that holds
// every role a consumer's call may need.
func start(t *testing.T) (*testkit.Env, *states, func(*http.Request)) {
	env := testkit.Start(t, testkit.Options{Routes: api.Routes})
	bearer := env.Idp.Mint(t, []string{"qits:admin", "qits:system", "clients/" + testkit.StorageClient}, nil)
	return env, &states{t: t, env: env}, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+bearer) }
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
	contracts.Verify(t, contracts.Options{Request: provider.VerifyRequest{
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
// each operation publishes (qits-3411), as the fake bus hears them.
func TestGoldenMasters(t *testing.T) {
	env, s, prepare := start(t)
	handlers := s.handlers()
	recorder := &publishes.Recorder{}
	env.Bus.Observe = recorder.Observe
	contracts.CheckGoldenMasters(t, contracts.GoldenOptions{
		BaseURL:   env.URL,
		Prepare:   prepare,
		Publishes: recorder,
		Setup: func(t *testing.T, state string) map[string]any {
			setup, ok := handlers[state]
			if !ok {
				t.Fatalf("no provider state %q", state)
			}
			s.reset()
			return setup()
		},
	})
}

// TestOpenAPI keeps docs/openapi.yml in step with the routes. A route
// qits-projects leaves out of its own document (the sign-in websocket) is
// left out here too, as qits-workspaces-goservice does (app.Documented).
func TestOpenAPI(t *testing.T) {
	env, _, _ := start(t)
	contracts.CheckOpenAPI(t, contracts.OpenAPIOptions{Register: func(m contracts.Mux) {
		env.Register(app.Documented(app.Mux(m), backups.RemoteLoginRoute))
	}})
}

// ownPacts are this service's calls to other services, built from the
// providers' golden masters, from their golden-masters modules (go.mod): the
// libraries' kits, with the follow's and the certificate's durable
// listeners, the follow's reads of qits-projects and the certificate fetch.
func ownPacts(t *testing.T) []contracts.ConsumerPact {
	return []contracts.ConsumerPact{
		contracts.IdpPact(t, idpgoldenmasters.FS, contracts.IdpCalls{Discover: auth.PactDiscover, JWKS: auth.PactJWKS, Mint: auth.PactMint,
			// The gate (qits-3260): a caller's client pair, and a qits_tok_ value.
			Grant: auth.PactGrant, IntrospectToken: auth.PactIntrospectToken}),
		contracts.EventsPact(t, eventsgoldenmasters.FS, contracts.EventsCalls{
			Publish: eventstream.PactPublish, Body: eventstream.PactEventBody,
			Newest: eventstream.PactNewest, After: eventstream.PactAfter, PageSize: eventstream.PactPageSize,
			Listeners: []contracts.CatchUpListener{
				{ConsumerID: follow.ListenerID, Names: follow.Events},
				{ConsumerID: certificate.ListenerID, Names: certificate.Events},
			},
		}),
		projectsPact(t),
		artifactsPact(t),
		// The certificate held in memory (qits-3258).
		contracts.CertificatesPact(t, certificatesgoldenmasters.FS, contracts.CertificatesCalls{Fetch: tlscert.PactFetch}),
	}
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
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				n, err := (&archive.ArtifactsClient{URL: base}).Purge(ctx, op.Params["application"], op.Params["repository"])
				if err == nil && n == 0 {
					err = errors.New("expected removed packages")
				}
				return err
			},
		},
	)
}

// projectsPact is the follow's reads of qits-projects (qits-3384): every
// project, then each project's repositories.
func projectsPact(t *testing.T) contracts.ConsumerPact {
	projects := contracts.MustReadGoldenMasters(t, projectsgoldenmasters.FS, "qits-projects-service")
	reconcile := contracts.OnSchedule("follow.Follower.Reconcile")
	const client = "internal/follow.ProjectsClient.get"
	return projects.Pact(t, "qits-githost-goservice", nil,
		contracts.GoldenRow{
			Trigger: reconcile, State: "a project exists", OperationID: "listProjects", Client: client,
			Consumes: []string{"entries[].project.id", "entries[].project.slug"},
			Call: func(ctx context.Context, base string, _ contracts.Operation) error {
				list, err := (&follow.ProjectsClient{URL: base}).Projects(ctx)
				if err == nil && len(list) == 0 {
					err = errors.New("no project")
				}
				return err
			},
		},
		contracts.GoldenRow{
			// The follow also reads component, backupUrl and lastBackup. Each is null in some
			// entries of every recorded list (the wrapper's row), which the Go kit cannot bind
			// yet, so the pact holds the fields every entry fills.
			Trigger: reconcile, State: "a project with one repository", OperationID: "listProjectRepositories",
			Client: client,
			Consumes: []string{
				"entries[].repository.id", "entries[].repository.name", "entries[].repository.mainBranch",
				"entries[].repository.archetype", "entries[].repository.projectId", "entries[].declared",
			},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				list, err := (&follow.ProjectsClient{URL: base}).Repositories(ctx, op.Params["projectId"])
				if err == nil && len(list) == 0 {
					err = errors.New("no repository")
				}
				return err
			},
		},
	)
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
			"internal/archive.DeploymentsClient.Check":    "qits-deployments-service does not publish a Go golden-masters module yet (maven/npm only)",
			"internal/archive.ReleaseClient.ListRequests": "qits-release-service does not publish a Go golden-masters module yet (maven/npm only)",
			"internal/archive.ReleaseClient.OpenRequest":  "qits-release-service does not publish a Go golden-masters module yet (maven/npm only)",
			"internal/archive.MaintenanceClient.Check":    "qits-maintenance-service does not publish a Go golden-masters module yet (maven/npm only)",
			"internal/archive.GitHubTwinRenamer.Rename":   "calls external GitHub REST API (api.github.com), not a qits platform service",
		},
	})
}
