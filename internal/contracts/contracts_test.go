// Package contracts_test holds this service's contracts to the platform's
// contract tooling (qits-integrations-golib contracts), as the Java githost
// holds its own: the consumers' published pacts, the golden masters, the
// OpenAPI document, this service's own consumer pacts and the call guard.
// This service declares; the library does the work.
package contracts_test

import (
	"net/http"
	"os"
	"testing"

	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-githost-goservice/internal/api"
	"qits.wohlben.eu/qits-githost-goservice/internal/app"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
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
// provider .config/qits/release.yml names (qits-githost-service, which this
// service stands in for): every deployed and rollback version.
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
// published, which the consumers write their pacts against.
func TestGoldenMasters(t *testing.T) {
	env, s, prepare := start(t)
	handlers := s.handlers()
	contracts.CheckGoldenMasters(t, contracts.GoldenOptions{
		BaseURL: env.URL,
		Prepare: prepare,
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

// TestOpenAPI keeps docs/openapi.yml in step with the routes.
func TestOpenAPI(t *testing.T) {
	env, _, _ := start(t)
	contracts.CheckOpenAPI(t, contracts.OpenAPIOptions{Register: func(m contracts.Mux) { env.Register(app.Mux(m)) }})
}

// The providers' golden masters the kits are built from. For now a copy, in
// testdata/golden-masters, of what qits-idp and qits-events publish as
// eu.wohlben.qits:qits-idp-golden-masters and qits-events-golden-masters. Once
// they also publish the Go modules qits.<domain>/qits-idp-golden-masters and
// qits-events-golden-masters (qits-3182), this takes their FS from go.mod
// instead, and the copy goes.
var (
	idpGoldenMasters    = os.DirFS("testdata/golden-masters/qits-idp")
	eventsGoldenMasters = os.DirFS("testdata/golden-masters/qits-events")
)

// ownPacts are this service's calls to other services: all of them made by
// the platform libraries, so all of them are the libraries' kits, built from
// the providers' golden masters.
func ownPacts(t *testing.T) []contracts.ConsumerPact {
	return []contracts.ConsumerPact{
		contracts.IdpPact(t, idpGoldenMasters, contracts.IdpCalls{Discover: auth.PactDiscover, JWKS: auth.PactJWKS, Mint: auth.PactMint}),
		contracts.EventsPact(t, eventsGoldenMasters, contracts.EventsCalls{Publish: eventstream.PactPublish, Body: eventstream.PactEventBody}),
	}
}

func TestOwnPacts(t *testing.T) {
	for _, p := range ownPacts(t) {
		p.Run(t)
	}
}

// TestEveryCallHasAPact fails when the code makes a call no pact covers.
func TestEveryCallHasAPact(t *testing.T) {
	contracts.Guard(t, contracts.GuardOptions{Pacts: ownPacts(t)})
}
