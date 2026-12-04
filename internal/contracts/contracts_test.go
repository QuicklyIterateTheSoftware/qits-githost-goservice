// Package contracts_test verifies every consumer pact of qits-githost against
// this service with pact-go, through qits-integrations-golib's contracts
// helper. The pacts in testdata/pacts are the versions the Java githost pins
// (its service/pom.xml); the consumers name the provider by the Java
// repository, qits-githost-service, because this service takes its place.
package contracts_test

import (
	"net/http"
	"testing"

	"github.com/pact-foundation/pact-go/v2/models"
	"github.com/pact-foundation/pact-go/v2/provider"
	"qits.wohlben.eu/qits-githost-goservice/internal/api"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// Provider is the provider name the consumer pacts carry.
const Provider = "qits-githost-service"

func TestConsumerPacts(t *testing.T) {
	env := testkit.Start(t, testkit.Options{Routes: api.Routes})
	s := &states{t: t, env: env}
	bearer := env.Idp.Mint(t, []string{"qits:admin", "qits:system", "clients/" + testkit.StorageClient}, nil)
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
	contracts.Verify(t, contracts.Options{
		Provider: Provider,
		Request: provider.VerifyRequest{
			ProviderBaseURL: env.URL,
			StateHandlers:   handlers,
			RequestFilter: func(next http.Handler) http.Handler {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					r.Header.Set("Authorization", "Bearer "+bearer)
					next.ServeHTTP(w, r)
				})
			},
		},
		PactDirs: []string{"testdata/pacts"},
		Required: true,
	})
}
