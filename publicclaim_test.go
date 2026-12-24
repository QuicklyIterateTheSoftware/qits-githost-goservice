package main

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/public"
	"qits.wohlben.eu/qits-integrations-golib/publicclaim"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// The claim runs only with the switch on and a public address.
func TestThePublicClaimNeedsTheSwitchAndADomain(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	t.Setenv("QITS_DOMAIN", "example.test")
	if startPublicClaim(ctx, config.Config{PublicClaim: false}, fixedToken("t"), quiet) != nil {
		t.Fatal("it claims with the switch off")
	}
	t.Setenv("QITS_DOMAIN", "")
	t.Setenv("QITS_PUBLIC_ENDPOINT_HOST", "")
	if startPublicClaim(ctx, config.Config{PublicClaim: true, PublicIngress: true}, fixedToken("t"), quiet) != nil {
		t.Fatal("it claims with no public address")
	}
	t.Setenv("QITS_PUBLIC_ENDPOINT_HOST", "qits.public.example.test")
	if startPublicClaim(ctx, config.Config{PublicIngress: false}, fixedToken("t"), quiet) != nil {
		t.Fatal("it registers at the public ingress with the switch off")
	}
}

// A claim that gets nowhere (no workload certificate, no qits-public) ends
// with ctx, at once.
func TestThePublicClaimEndsWithItsContext(t *testing.T) {
	t.Setenv("QITS_DOMAIN", "example.test")
	// Nowhere the bearer may go: the workload certificate is refused
	// before any token is minted.
	t.Setenv("QITS_WORKLOAD_CERTIFICATE_URL", "https://127.0.0.1:1/certificates/api/workload-certificates")
	ctx, cancel := context.WithCancel(context.Background())
	done := startPublicClaim(ctx, config.Config{PublicClaim: true}, fixedToken("t"), quiet)
	if done == nil {
		t.Fatal("no claim with the switch on and a domain")
	}
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the claim did not end with its context")
	}
}

func TestAwaitingTheClaimIsBounded(t *testing.T) {
	awaitPublicClaim(nil, time.Hour, quiet) // no claim: no wait
	start := time.Now()
	awaitPublicClaim(make(chan struct{}), 50*time.Millisecond, quiet)
	if waited := time.Since(start); waited > 5*time.Second {
		t.Fatalf("waited %s", waited)
	}
}

// With the claim on, the git host serves as before, the public route is not
// on its own mux, and it stops.
func TestRunServesWithThePublicClaimOn(t *testing.T) {
	environment(t)
	t.Setenv("QITS_PUBLIC_CLAIM_ENABLED", "true")
	t.Setenv("QITS_DOMAIN", "example.test")
	t.Setenv("QITS_WORKLOAD_CERTIFICATE_URL", "https://127.0.0.1:1/certificates/api/workload-certificates")
	url, stop := serve(t)
	if code, body := call(t, "GET", url+"/githost/q/health/ready", "", ""); code != http.StatusOK {
		t.Fatalf("ready: %d %s", code, body)
	}
	if code, _ := call(t, "GET", url+"/githost/public/ping", "", ""); code == http.StatusNoContent {
		t.Fatal("the public route is served on the service's own address")
	}
	start := time.Now()
	if err := stop(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 15*time.Second {
		t.Fatalf("the stop took %s", took)
	}
}

// hello is what a client says first to a public host: its name and protocol.
type hello struct{ name, protocol string }

// Each switch and address starts its own registration, with its own name and
// protocol, and one address that is unusable does not stop the other.
func TestEachPublicHostGetsItsOwnRegistration(t *testing.T) {
	old := hello{"public.qits.example.test", "qits-public/1"}
	new := hello{"qits.public.example.test", "public-ingress/1"}
	for name, tc := range map[string]struct {
		cfg        config.Config
		host, port string
		want       []hello
	}{
		"both":                  {config.Config{PublicClaim: true, PublicIngress: true}, new.name, "8443", []hello{old, new}},
		"only the old switch":   {config.Config{PublicClaim: true}, new.name, "8443", []hello{old}},
		"only the new switch":   {config.Config{PublicIngress: true}, new.name, "8443", []hello{new}},
		"no host from deployer": {config.Config{PublicClaim: true, PublicIngress: true}, "", "", []hello{old}},
		"half an address":       {config.Config{PublicClaim: true, PublicIngress: true}, new.name, "", []hello{old}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("QITS_DOMAIN", "example.test")
			t.Setenv("QITS_WORKLOAD_CERTIFICATE_URL", "https://127.0.0.1:1/x")
			t.Setenv("QITS_PUBLIC_ENDPOINT_HOST", tc.host)
			t.Setenv("QITS_PUBLIC_ENDPOINT_PORT", tc.port)
			heard := make(chan hello, 100)
			ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
				heard <- hello{h.ServerName, strings.Join(h.SupportedProtos, ",")}
				return nil, errors.New("heard enough")
			}})
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					go func() { _ = c.(*tls.Conn).Handshake(); _ = c.Close() }()
				}
			}()
			publicOptions = func(at string, o *publicclaim.Options) {
				o.Address = ln.Addr().String()
				if at == "qits-public" {
					o.ServerName = old.name // else taken from Address
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := startPublicClaim(ctx, tc.cfg, fixedToken("t"), quiet)
			t.Cleanup(func() {
				cancel()
				awaitPublicClaim(done, 10*time.Second, quiet)
				publicOptions = func(string, *publicclaim.Options) {}
			})
			got := map[hello]bool{}
			for end := time.After(700 * time.Millisecond); ; {
				select {
				case h := <-heard:
					got[h] = true
					continue
				case <-end:
				}
				break
			}
			if len(got) != len(tc.want) {
				t.Errorf("heard %v, want %v", got, tc.want)
			}
			for _, h := range tc.want {
				if !got[h] {
					t.Errorf("heard %v, not %v", got, h)
				}
			}
		})
	}
}

// The declarations and the code name the same paths.
func TestTheDeclaredPathsAreTheClaimedOnes(t *testing.T) {
	for file, want := range map[string]string{
		".config/qits/public.yml":    "  - prefix: " + public.Prefix,
		".config/qits/endpoints.yml": "  - https: " + public.Ping,
	} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		var entries []string
		for _, l := range strings.Split(string(raw), "\n") {
			if strings.HasPrefix(l, "  - ") {
				entries = append(entries, l)
			}
		}
		if len(entries) != 1 || entries[0] != want {
			t.Errorf("%s declares %q, want %q", file, entries, want)
		}
	}
}
