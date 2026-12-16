package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
	"qits.wohlben.eu/qits-integrations-golib/auth"
	"qits.wohlben.eu/qits-integrations-golib/tlscert"
)

// Direct ingress (qits-3260): with the deployer's certificate the service
// serves TLS and checks every caller itself, on the TLS port and on 8080,
// where the edge still proxies. These tests run the whole service from its
// environment, as the binary does, with a fake idp that judges every
// credential (no bypass).

const (
	domain = "example.test"
	host   = "githost.qits." + domain
)

// certificate writes a self-signed pair for the served names, as the
// deployer's two files.
func certificate(t *testing.T) (string, string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: host},
		DNSNames: []string{host, "*.qits." + domain}, IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	k, _ := x509.MarshalECPrivateKey(key)
	dir := t.TempDir()
	crt, kf := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	os.WriteFile(crt, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	os.WriteFile(kf, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: k}), 0o600)
	return crt, kf
}

// deployer sets what the deployer sets for `tls: wildcard`, on top of the
// working environment.
func deployer(t *testing.T) *testkit.Idp {
	t.Helper()
	idp, _ := environment(t)
	crt, key := certificate(t)
	for k, v := range map[string]string{
		"QITS_TLS_CERT_FILE": crt, "QITS_TLS_KEY_FILE": key,
		"QITS_SERVED_HOSTS": host + ",127.0.0.1", "QITS_DOMAIN": domain,
		"QITS_HTTPS_ADDR":             "127.0.0.1:0",
		"QITS_RESOURCE_IDP_CLIENT_ID": testkit.OwnClientID, "QITS_RESOURCE_IDP_CLIENT_SECRET": testkit.OwnClientSecret,
	} {
		t.Setenv(k, v)
	}
	// qits-certificates is at an address that may not get the bearer, so
	// its fetch fails before a grant at the fake idp: the counts below are
	// the gate's.
	t.Setenv(tlscert.EnvURL, "https://127.0.0.1:1/certificates/api/public-certificate")
	t.Setenv(tlscert.EnvAllowedHosts, "")
	return idp
}

// serveBoth runs the service until the test ends and returns its plain and
// TLS base URLs ("" without TLS).
func serveBoth(t *testing.T) (string, string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	type addrs struct{ plain, secure net.Addr }
	got := make(chan addrs, 1)
	done := make(chan error, 1)
	go func() { done <- run(ctx, func(p, s net.Addr) { got <- addrs{p, s} }) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(time.Minute):
			t.Error("run did not stop")
		}
	})
	select {
	case a := <-got:
		secure := ""
		if a.secure != nil {
			secure = "https://" + a.secure.String()
		}
		return "http://" + a.plain.String(), secure
	case err := <-done:
		t.Fatalf("run stopped at start: %v", err)
	case <-time.After(time.Minute):
		t.Fatal("run did not start")
	}
	return "", ""
}

var insecure = &http.Client{Transport: &http.Transport{
	TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
	ForceAttemptHTTP2: true,
}}

type reply struct {
	code   int
	header http.Header
	body   string
	proto  string
}

// send makes one request; header may hold "Host" and "body" as well.
func send(t *testing.T, method, url string, header map[string]string) reply {
	t.Helper()
	var body io.Reader
	if b, ok := header["body"]; ok {
		body = strings.NewReader(b)
	}
	req, _ := http.NewRequest(method, url, body)
	for k, v := range header {
		if k == "body" {
			continue
		}
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	res, err := insecure.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	return reply{res.StatusCode, res.Header, string(raw), res.Proto}
}

func basic(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

// gitDeadline bounds one git command, far below the package timeout, so a
// stalled transfer names itself (qits-3763).
const gitDeadline = 2 * time.Minute

// gitAs runs git in dir with an Authorization header, trusting the test
// certificate. Over TLS git negotiates HTTP/2.
//
// http.postBuffer holds a push body up to 16 MiB in memory and sends it with
// a Content-Length (qits-3763). A larger push streams it with no length, and
// git before 2.44 with libcurl before 8.2.1 (the build images' 2.39 and 7.88)
// can deadlock there over HTTP/2: curl asks for more body after git's EOF and
// git blocks reading a pipe that never fills ("remote-curl: avoid hang if curl
// asks for more data after eof"). The 3 MB push still crosses the gate.
func gitAs(t *testing.T, dir, authorization string, args ...string) {
	t.Helper()
	full := append([]string{"-C", dir, "-c", "http.sslVerify=false", "-c", "http.version=HTTP/2",
		"-c", "http.postBuffer=16777216",
		"-c", "http.extraHeader=Authorization: " + authorization,
		"-c", "user.name=t", "-c", "user.email=t@t"}, args...)
	ctx, cancel := context.WithTimeout(context.Background(), gitDeadline)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", full...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("git %v: no answer within %s\n%s", args, gitDeadline, out)
	}
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// Every caller of the git host, in the credential form its code sends, on
// both ports, with the gate on.
func TestDirectIngressAdmitsEveryCaller(t *testing.T) {
	idp := deployer(t)
	plain, secure := serveBoth(t)
	if secure == "" {
		t.Fatal("no TLS listener with the deployer's certificate")
	}
	system := idp.Mint(t, []string{auth.RoleSystem}, nil)
	person := idp.Mint(t, []string{"qits:admin"}, nil)

	// qits-projects and bootstrap create repositories with a qits:system bearer.
	if r := send(t, "PUT", secure+"/git/r-direct", map[string]string{"Authorization": "Bearer " + system, "body": `{"defaultBranch":"main"}`}); r.code != http.StatusCreated {
		t.Fatalf("create: %d %s", r.code, r.body)
	}

	// CI and maven, npm, git with a client id and secret: spent at idp. The
	// push carries 3 MB over HTTP/2 through the gate: the body must arrive.
	work := t.TempDir()
	gitAs(t, work, "Bearer "+system, "init", "-q", "-b", "main")
	blob := make([]byte, 3<<20)
	rand.Read(blob)
	os.WriteFile(filepath.Join(work, "blob.bin"), blob, 0o600)
	gitAs(t, work, "Bearer "+system, "add", "blob.bin")
	gitAs(t, work, "Bearer "+system, "commit", "-q", "-m", "feat(qits-1): a large file")
	before := idp.Grants.Load()
	gitAs(t, work, basic(testkit.GrantClientID, testkit.GrantClientSecret), "push", "-q", secure+"/git/r-direct", "main")
	if idp.Grants.Load() == before {
		t.Fatal("the client pair was not spent at idp")
	}
	sum := sha256.Sum256(blob)

	for _, base := range []string{plain, secure} {
		for name, authorization := range map[string]string{
			// qits git-credential, the CI slot helper, the agents' and
			// workspaces' helpers: username=oauth2, password=<JWT>.
			"Basic oauth2:<JWT>": basic("oauth2", system),
			// projects, workspaces and agents mirrors, bootstrap: http.extraHeader.
			"Bearer <JWT>": "Bearer " + system,
			// A person's or CI's qits_tok_, as Bearer and as a Basic password.
			"Bearer qits_tok_": "Bearer " + testkit.LiveToken,
			"Basic qits_tok_":  basic("anyone", testkit.LiveToken),
			// A JWT as the password with another user name, as this
			// service accepted before the gate.
			"Basic <user>:<JWT>": basic("git", system),
			"Basic client pair":  basic(testkit.GrantClientID, testkit.GrantClientSecret),
		} {
			clone := filepath.Join(t.TempDir(), "c")
			gitAs(t, filepath.Dir(clone), authorization, "clone", "-q", base+"/git/r-direct", clone)
			got, err := os.ReadFile(filepath.Join(clone, "blob.bin"))
			if err != nil || sha256.Sum256(got) != sum {
				t.Fatalf("%s %s: the clone does not hold the pushed file (%v)", base, name, err)
			}
		}

		// REST: qits-ci, qits-projects, qits-maintenance with qits:system;
		// the landing app with a person's JWT; an agent's qits_tok_.
		for name, h := range map[string]map[string]string{
			"system":    {"Authorization": "Bearer " + system},
			"person":    {"Authorization": "Bearer " + person, "Origin": "https://projects.qits." + domain},
			"qits_tok_": {"Authorization": "Bearer " + testkit.LiveToken},
		} {
			if r := send(t, "GET", base+"/githost/api/repositories/r-direct", h); r.code != http.StatusOK {
				t.Fatalf("%s REST %s: %d %s", base, name, r.code, r.body)
			}
		}

		// The reads qits-3383, qits-3384 and qits-3387 added: the same callers
		// with a role pass the gate and reach the route.
		for _, p := range []string{"/githost/api/repository-records", "/githost/api/projects/p-direct/repositories",
			"/githost/api/repository-follow", "/githost/api/repositories/r-direct/branches",
			"/githost/api/repositories/r-direct/commits?branch=main"} {
			for name, authorization := range map[string]string{"system": "Bearer " + system, "person": "Bearer " + person} {
				if r := send(t, "GET", base+p, map[string]string{"Authorization": authorization}); r.code != http.StatusOK {
					t.Fatalf("%s %s %s: %d %s", base, name, p, r.code, r.body)
				}
			}
			if r := send(t, "GET", base+p, nil); r.code != http.StatusUnauthorized {
				t.Fatalf("%s anonymous %s: %d", base, p, r.code)
			}
		}
		// The repository writes qits-3385 added: a person's JWT passes the
		// gate (the route then answers, here 404 for a project with no
		// wrapper); no credential is 401 at the gate.
		create := base + "/githost/api/projects/p-direct/repositories"
		if r := send(t, "POST", create, map[string]string{"Authorization": "Bearer " + person, "body": `{"name":"x"}`}); r.code == http.StatusUnauthorized || r.code == http.StatusForbidden {
			t.Fatalf("%s person create: %d %s", base, r.code, r.body)
		}
		if r := send(t, "POST", create, map[string]string{"body": `{"name":"x"}`}); r.code != http.StatusUnauthorized {
			t.Fatalf("%s anonymous create: %d", base, r.code)
		}

		// Open today, open after: health, the API document, the catalogue.
		for _, p := range []string{"/githost/q/health/ready", "/githost/q/health/live", "/githost/q/health",
			"/githost/q/health/started", "/githost/q/openapi", "/githost/api/repositories"} {
			if r := send(t, "GET", base+p, nil); r.code != http.StatusOK {
				t.Fatalf("%s anonymous %s: %d %s", base, p, r.code, r.body)
			}
		}

		// No credential, or a wrong one: 401 with both challenges.
		for name, h := range map[string]map[string]string{
			"anonymous git":       nil,
			"wrong client secret": {"Authorization": basic(testkit.GrantClientID, "wrong")},
			"unknown qits_tok_":   {"Authorization": "Bearer qits_tok_unknown"},
			"forged JWT":          {"Authorization": "Bearer a.b.c"},
		} {
			r := send(t, "GET", base+"/git/r-direct/info/refs?service=git-upload-pack", h)
			ch := strings.Join(r.header.Values("WWW-Authenticate"), " | ")
			if r.code != http.StatusUnauthorized || !strings.Contains(ch, "Bearer") || !strings.Contains(ch, "Basic") {
				t.Fatalf("%s %s: %d %q", base, name, r.code, ch)
			}
		}
		for _, p := range []string{"/githost/api/repositories/r-direct", "/githost/api/loc", "/githost/api/repositories/r-direct/branches/main"} {
			if r := send(t, "GET", base+p, nil); r.code != http.StatusUnauthorized {
				t.Fatalf("%s anonymous %s: %d", base, p, r.code)
			}
		}

		// CORS for the landing app: preflight before the gate, the origin
		// echoed on the answer; a foreign page gets no CORS header.
		pre := send(t, "OPTIONS", base+"/githost/api/repositories/r-direct", map[string]string{
			"Origin": "https://projects.qits." + domain, "Access-Control-Request-Method": "GET",
			"Access-Control-Request-Headers": "authorization"})
		if pre.code != http.StatusNoContent || pre.header.Get("Access-Control-Allow-Origin") != "https://projects.qits."+domain ||
			pre.header.Get("Access-Control-Allow-Credentials") != "true" {
			t.Fatalf("%s preflight: %d %v", base, pre.code, pre.header)
		}
		get := send(t, "GET", base+"/githost/api/repositories/r-direct", map[string]string{
			"Authorization": "Bearer " + person, "Origin": "https://projects.qits." + domain})
		if get.header.Get("Access-Control-Allow-Origin") != "https://projects.qits."+domain {
			t.Fatalf("%s CORS read: %v", base, get.header)
		}
		foreign := send(t, "GET", base+"/githost/api/repositories/r-direct", map[string]string{
			"Authorization": "Bearer " + person, "Origin": "https://evil.example"})
		if foreign.header.Get("Access-Control-Allow-Origin") != "" {
			t.Fatalf("%s foreign origin admitted", base)
		}
	}

	// TLS: HTTP/2 is offered, and a name this service does not serve gets 421.
	if r := send(t, "GET", secure+"/githost/q/health/ready", map[string]string{"Host": host}); r.code != http.StatusOK || r.proto != "HTTP/2.0" {
		t.Fatalf("own name: %d %s", r.code, r.proto)
	}
	if r := send(t, "GET", secure+"/githost/q/health/ready", map[string]string{"Host": "registry.qits." + domain}); r.code != http.StatusMisdirectedRequest {
		t.Fatalf("foreign name: %d", r.code)
	}
	// 421 is the TLS listener's only: on 8080 the edge proxies with any Host.
	if r := send(t, "GET", plain+"/githost/q/health/ready", map[string]string{"Host": "registry.qits." + domain}); r.code != http.StatusOK {
		t.Fatalf("foreign name on 8080: %d", r.code)
	}
}

// The sign-in terminal (qits-3386) is a websocket: the upgrade must pass the
// gate and CORS on both ports, for a person's qits CLI and for qits:system.
// The row has no backup url, so the terminal sends why it cannot start and
// closes; the upgrade itself is what this proves.
func TestSignInTerminalPassesTheGate(t *testing.T) {
	idp := deployer(t)
	plain, secure := serveBoth(t)
	system := idp.Mint(t, []string{auth.RoleSystem}, nil)
	person := idp.Mint(t, []string{"qits:admin"}, map[string]any{"credential_type": "cli", "preferred_username": "ada"})
	const id = "r-signin"
	if r := send(t, "PUT", secure+"/githost/api/repository-records/"+id, map[string]string{"Authorization": "Bearer " + system,
		"body": `{"projectId":"p-direct","projectSlug":"qits","name":"signin","mainBranch":"main"}`}); r.code != http.StatusCreated {
		t.Fatalf("row: %d %s", r.code, r.body)
	}
	h1 := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	for _, base := range []string{plain, secure} {
		url := "ws" + strings.TrimPrefix(base, "http") + "/githost/api/repositories/" + id + "/remote-login"
		for name, bearer := range map[string]string{"person": person, "system": system} {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			ws, res, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: h1,
				HTTPHeader: http.Header{"Authorization": {"Bearer " + bearer}}})
			if err != nil {
				cancel()
				t.Fatalf("%s %s: %v (%v)", base, name, err, res)
			}
			_, msg, err := ws.Read(ctx)
			cancel()
			if err != nil || len(msg) == 0 {
				t.Fatalf("%s %s: no note before the close: %v", base, name, err)
			}
			ws.CloseNow()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, res, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: h1})
		cancel()
		if err == nil || res == nil || res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s anonymous: %v %v", base, err, res)
		}
	}
}

// The landing app opens the sign-in terminal from its own host (qits-3502):
// a browser cannot set Authorization on a websocket, so it offers the
// subprotocols qits.bearer and its bearer. Through the gate, on both ports,
// that bearer meets the checks of the header, the upgrade selects only the
// marker, and a page that is not the platform's is refused.
func TestABrowserOpensTheSignInTerminalWithTheBearerSubprotocol(t *testing.T) {
	idp := deployer(t)
	plain, secure := serveBoth(t)
	system := idp.Mint(t, []string{auth.RoleSystem}, nil)
	person := idp.Mint(t, []string{"qits:admin"}, map[string]any{"credential_type": "cli", "preferred_username": "ada"})
	agent := idp.Mint(t, []string{"qits:admin-agent"}, map[string]any{"credential_type": "cli", "context_kind": "agent-container"})
	admin := idp.Mint(t, []string{"qits:admin"}, nil)
	const id = "r-browser"
	if r := send(t, "PUT", secure+"/githost/api/repository-records/"+id, map[string]string{"Authorization": "Bearer " + system,
		"body": `{"projectId":"p-direct","projectSlug":"qits","name":"browser","mainBranch":"main"}`}); r.code != http.StatusCreated {
		t.Fatalf("row: %d %s", r.code, r.body)
	}
	h1 := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
	dial := func(url, origin string, header http.Header, subprotocols ...string) (*websocket.Conn, *http.Response, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if header == nil {
			header = http.Header{}
		}
		if origin != "" {
			header.Set("Origin", origin)
		}
		return websocket.Dial(ctx, url, &websocket.DialOptions{HTTPClient: h1, HTTPHeader: header, Subprotocols: subprotocols})
	}
	for _, base := range []string{plain, secure} {
		url := "ws" + strings.TrimPrefix(base, "http") + "/githost/api/repositories/" + id + "/remote-login"
		for _, page := range []string{"https://qits." + domain, "https://" + host, "http://localhost:4200"} {
			ws, res, err := dial(url, page, nil, "qits.bearer", person)
			if err != nil {
				t.Fatalf("%s from %s: %v (%v)", base, page, err, res)
			}
			if ws.Subprotocol() != "qits.bearer" || strings.Contains(strings.Join(res.Header.Values("Sec-WebSocket-Protocol"), ","), person) {
				t.Fatalf("%s from %s selected %q", base, page, res.Header.Values("Sec-WebSocket-Protocol"))
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			_, msg, err := ws.Read(ctx)
			cancel()
			if err != nil || len(msg) == 0 {
				t.Fatalf("%s from %s: no note before the close: %v", base, page, err)
			}
			ws.CloseNow()
		}
		// The checks of the header: an agent's or a plain admin's bearer is
		// no person; an unknown one is no bearer; a marker without a token
		// is no credential.
		for name, c := range map[string]struct {
			offer []string
			code  int
		}{
			"agent":       {[]string{"qits.bearer", agent}, http.StatusForbidden},
			"admin":       {[]string{"qits.bearer", admin}, http.StatusForbidden},
			"forged":      {[]string{"qits.bearer", "eyJhbGciOiJub25lIn0.e30.x"}, http.StatusUnauthorized},
			"marker only": {[]string{"qits.bearer"}, http.StatusUnauthorized},
		} {
			if _, res, err := dial(url, "https://qits."+domain, nil, c.offer...); err == nil || res == nil || res.StatusCode != c.code {
				t.Fatalf("%s %s: %v %v", base, name, err, res)
			}
		}
		// Another page is refused, with the subprotocol (the gate) or with
		// the header (the handler).
		for _, page := range []string{"https://evil.example", "https://public.qits." + domain} {
			if _, res, err := dial(url, page, nil, "qits.bearer", person); err == nil || res == nil || res.StatusCode != http.StatusForbidden {
				t.Fatalf("%s subprotocol from %s: %v %v", base, page, err, res)
			}
			if _, res, err := dial(url, page, http.Header{"Authorization": {"Bearer " + person}}); err == nil || res == nil ||
				res.StatusCode != http.StatusForbidden {
				t.Fatalf("%s header from %s: %v %v", base, page, err, res)
			}
		}
	}
}

// The browser's qits-session cookie alone opens nothing (qits-3534): not the
// REST APIs, which take the bearer the landing app signs in for, and never
// git, where a cookie must not clone or push. The Java services answer the
// same on their APIs.
func TestTheSessionCookieAloneOpensNothing(t *testing.T) {
	idp := deployer(t)
	system := idp.Mint(t, []string{auth.RoleSystem}, nil)
	plain, secure := serveBoth(t)
	if r := send(t, "PUT", secure+"/git/r-cookie", map[string]string{"Authorization": "Bearer " + system, "body": `{"defaultBranch":"main"}`}); r.code != http.StatusCreated {
		t.Fatalf("create: %d %s", r.code, r.body)
	}
	cookie := "qits-session=a-session-value"
	page := "https://qits." + domain
	for _, base := range []string{plain, secure} {
		for _, c := range []struct{ method, path string }{
			{"GET", "/githost/api/loc"},
			{"GET", "/githost/api/repositories/r-cookie"},
			{"POST", "/githost/api/projects/p-direct/repositories"},
			{"GET", "/git/r-cookie/info/refs?service=git-upload-pack"},
			{"GET", "/git/r-cookie/info/refs?service=git-receive-pack"},
			{"POST", "/git/r-cookie/git-receive-pack"},
		} {
			r := send(t, c.method, base+c.path, map[string]string{"Cookie": cookie, "Origin": page, "body": ""})
			if r.code != http.StatusUnauthorized {
				t.Fatalf("%s %s %s with the cookie alone: %d %s", base, c.method, c.path, r.code, r.body)
			}
		}
	}
}

// idp out of reach: a credential that needs idp is 503, never 401, which
// would make git's credential helper erase it.
func TestDirectIngressAnswers503WhileIdpIsAway(t *testing.T) {
	idp := deployer(t)
	plain, _ := serveBoth(t)
	idp.Close()
	for _, h := range []string{basic(testkit.GrantClientID, testkit.GrantClientSecret), "Bearer " + testkit.LiveToken} {
		r := send(t, "GET", plain+"/git/r-x/info/refs?service=git-upload-pack", map[string]string{"Authorization": h})
		if r.code != http.StatusServiceUnavailable || r.header.Get("Retry-After") == "" {
			t.Fatalf("%q: %d %s", h, r.code, r.body)
		}
	}
}

// The cold boot's /bootstrap-git has no idp credential, only its capability
// header, which the gate would strip: it is served past the gate.
func TestBootstrapIngressPassesTheGate(t *testing.T) {
	idp := deployer(t)
	capability := "cap-secret"
	sum := sha256.Sum256([]byte(capability))
	for k, v := range map[string]string{
		"QITS_BOOTSTRAP_INGRESS_GIT_ENABLED": "true", "QITS_BOOTSTRAP_INGRESS_GIT_SECRET_HASH": hex.EncodeToString(sum[:]),
		"QITS_BOOTSTRAP_INGRESS_GIT_REPOSITORY": "r-boot", "QITS_BOOTSTRAP_INGRESS_GIT_REF_PATTERN": "refs/heads/*",
		"QITS_BOOTSTRAP_INGRESS_GIT_EXPIRES_AT": time.Now().Add(time.Hour).UTC().Format(time.RFC3339),
	} {
		t.Setenv(k, v)
	}
	plain, secure := serveBoth(t)
	system := idp.Mint(t, []string{auth.RoleSystem}, nil)
	if r := send(t, "PUT", plain+"/git/r-boot", map[string]string{"Authorization": "Bearer " + system, "body": `{"defaultBranch":"main"}`}); r.code != http.StatusCreated {
		t.Fatalf("create: %d %s", r.code, r.body)
	}
	for _, base := range []string{plain, secure} {
		url := base + "/bootstrap-git/r-boot/info/refs?service=git-upload-pack"
		if r := send(t, "GET", url, map[string]string{"X-Qits-Bootstrap-Git-Capability": capability}); r.code != http.StatusOK {
			t.Fatalf("%s with the capability: %d %s", base, r.code, r.body)
		}
		if r := send(t, "GET", url, nil); r.code != http.StatusUnauthorized {
			t.Fatalf("%s without: %d", base, r.code)
		}
		// A dot segment does not reach past the gate.
		if r := send(t, "GET", base+"/bootstrap-git/../git/r-boot/info/refs?service=git-upload-pack", nil); r.code == http.StatusOK {
			t.Fatalf("%s a dot segment passed", base)
		}
	}
}

// Without the deployer's certificate nothing of direct ingress is on: no
// TLS listener, no gate (a client pair is never spent at idp), no CORS.
// The two settings turn parts off with the certificate present.
func TestDirectIngressIsOffWithoutTheCertificateOrBySetting(t *testing.T) {
	for _, c := range []struct {
		name      string
		set       map[string]string
		tls, gate bool
	}{
		{"no certificate", map[string]string{"QITS_TLS_CERT_FILE": "", "QITS_TLS_KEY_FILE": ""}, false, false},
		{"QITS_INGRESS_TLS_ENABLED=false", map[string]string{"QITS_INGRESS_TLS_ENABLED": "false"}, false, false},
		{"QITS_INGRESS_AUTH_ENABLED=false", map[string]string{"QITS_INGRESS_AUTH_ENABLED": "false"}, true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			idp := deployer(t)
			for k, v := range c.set {
				t.Setenv(k, v)
			}
			plain, secure := serveBoth(t)
			if (secure != "") != c.tls {
				t.Fatalf("TLS listener: %q", secure)
			}
			r := send(t, "GET", plain+"/git", map[string]string{"Authorization": basic(testkit.GrantClientID, testkit.GrantClientSecret)})
			if r.code != http.StatusUnauthorized || idp.Grants.Load() != 0 {
				t.Fatalf("client pair: %d, grants %d", r.code, idp.Grants.Load())
			}
			// The challenge is the service's own, as before qits-3260.
			if ch := r.header.Values("WWW-Authenticate"); len(ch) != 2 || ch[0] != `Basic realm="qits"` {
				t.Fatalf("challenge: %v", ch)
			}
			if c.tls {
				return
			}
			pre := send(t, "OPTIONS", plain+"/githost/api/repositories", map[string]string{
				"Origin": "https://projects.qits." + domain, "Access-Control-Request-Method": "GET"})
			if pre.header.Get("Access-Control-Allow-Origin") != "" {
				t.Fatalf("CORS without the certificate: %v", pre.header)
			}
		})
	}
}

// The configuration as the binary resolves it from the deployer's
// environment: the Go counterpart of the Java services'
// NativeConfigResolutionTest. One binary serves behind the edge and
// directly; only the environment decides.
func TestTheDeployersEnvironmentDecidesDirectIngress(t *testing.T) {
	crt, key := certificate(t)
	resolve := func(env map[string]string) (bool, bool, bool, error) {
		for _, k := range []string{"QITS_TLS_CERT_FILE", "QITS_TLS_KEY_FILE", "QITS_INGRESS_TLS_ENABLED",
			"QITS_INGRESS_AUTH_ENABLED", "QITS_INGRESS_CORS_ENABLED", "QITS_GITHOST_STORAGE_CLIENT"} {
			t.Setenv(k, "")
		}
		t.Setenv("QITS_GITHOST_STORAGE_CLIENT", "dev-qits-projects")
		// The deployer always sets it; the holder fetches by it (qits-3607).
		t.Setenv("QITS_DOMAIN", "wohlben.eu")
		for k, v := range env {
			t.Setenv(k, v)
		}
		cfg, err := config.Load()
		if err != nil {
			return false, false, false, err
		}
		src, err := certificateFromEnv(cfg, fixedToken("t"))
		if err != nil {
			return false, false, false, err
		}
		o := ingressOptions(cfg, src, &auth.Validator{IdpURL: "http://idp.invalid/idp"}, nil, nil)
		return src != nil, o.Gate != nil, o.CORS, nil
	}
	both := map[string]string{"QITS_TLS_CERT_FILE": crt, "QITS_TLS_KEY_FILE": key}
	with := func(extra map[string]string) map[string]string {
		m := map[string]string{}
		for k, v := range both {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	for _, c := range []struct {
		name            string
		env             map[string]string
		tls, gate, cors bool
	}{
		{"behind the edge, as before", nil, false, false, false},
		{"tls: wildcard", both, true, true, true},
		{"gate off by setting", with(map[string]string{"QITS_INGRESS_AUTH_ENABLED": "false"}), true, false, true},
		{"CORS off by setting", with(map[string]string{"QITS_INGRESS_CORS_ENABLED": "false"}), true, true, false},
		{"all off by setting", with(map[string]string{"QITS_INGRESS_TLS_ENABLED": "false"}), false, false, false},
		{"settings without a certificate", map[string]string{"QITS_INGRESS_AUTH_ENABLED": "true"}, false, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			tlsOn, gate, cors, err := resolve(c.env)
			if err != nil || tlsOn != c.tls || gate != c.gate || cors != c.cors {
				t.Fatalf("tls %v gate %v cors %v err %v", tlsOn, gate, cors, err)
			}
		})
	}
	// One file without the other refuses to start, naming both variables.
	if _, _, _, err := resolve(map[string]string{"QITS_TLS_CERT_FILE": crt}); err == nil || !strings.Contains(err.Error(), "QITS_TLS_KEY_FILE") {
		t.Fatalf("half a pair: %v", err)
	}
	// A pair that does not load refuses to start.
	if _, _, _, err := resolve(map[string]string{"QITS_TLS_CERT_FILE": crt, "QITS_TLS_KEY_FILE": crt}); err == nil {
		t.Fatal("a broken pair started")
	}
}
