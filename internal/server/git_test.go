package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"qits.wohlben.eu/qits-githost-goservice/internal/config"
	"qits.wohlben.eu/qits-githost-goservice/internal/events"
	"qits.wohlben.eu/qits-githost-goservice/internal/names"
	"qits.wohlben.eu/qits-githost-goservice/internal/testkit"
)

func TestMain(m *testing.M) { testkit.Main(m) }

const (
	repoID    = "00000000-0000-4000-8000-000000000002"
	projectID = "00000000-0000-4000-8000-000000000001"
	storage   = "dev-qits-projects-goservice"
)

type fixture struct {
	*testkit.Env
	storage string // the storage client's bearer
	system  string // a platform service client's bearer
}

func start(t *testing.T, change func(*config.Config)) *fixture {
	t.Helper()
	env := testkit.Start(t, testkit.Options{Config: func(c *config.Config) {
		c.StorageClient = storage
		if change != nil {
			change(c)
		}
	}})
	f := &fixture{
		Env:     env,
		storage: env.Idp.Mint(t, []string{"qits:system", "clients/" + storage}, nil),
		system:  env.Idp.Mint(t, []string{"qits:system"}, nil),
	}
	return f
}

// provision creates the repository and names it contract-service in the
// project with slug "contract", as qits-projects does.
func (f *fixture) provision(t *testing.T) {
	t.Helper()
	res, body := f.Request(t, "PUT", "/git/"+repoID, f.storage, `{"defaultBranch":"main"}`)
	if res.StatusCode != 201 || !strings.Contains(body, `"defaultBranch":"main"`) {
		t.Fatalf("create: %d %s", res.StatusCode, body)
	}
	res, body = f.Request(t, "PUT", "/git/"+repoID+"/names", f.storage,
		`{"projectId":"`+projectID+`","projectSlug":"contract","names":["contract-service"],"revision":1}`)
	if res.StatusCode != 200 || !strings.Contains(body, `"applied":true`) {
		t.Fatalf("names: %d %s", res.StatusCode, body)
	}
}

func (f *fixture) url(name string) string {
	return f.URL + "/git/contract/" + name
}

// seed pushes a first commit to main as a platform service client.
func (f *fixture) seed(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	f.MustGit(t, dir, f.system, "init", "-q")
	os.MkdirAll(filepath.Join(dir, ".config/qits"), 0o755)
	os.WriteFile(filepath.Join(dir, ".config/qits/release.yml"), []byte("archetype: java-service\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Contract repository\n"), 0o644)
	f.MustGit(t, dir, f.system, "add", ".")
	f.MustGit(t, dir, f.system, "commit", "-q", "-m", "feat(contract-1): seed")
	f.MustGit(t, dir, f.system, "push", "-q", f.url("contract-service"), "HEAD:refs/heads/main")
	return strings.TrimSpace(f.MustGit(t, dir, f.system, "rev-parse", "HEAD"))
}

func TestCloneFetchAndPushOverProtocolV2(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	sha := f.seed(t)

	evs := f.Bus.Take()
	if len(evs) != 1 || evs[0].Name != events.PublishCommit {
		t.Fatalf("events: %+v", evs)
	}
	payload, _ := json.Marshal(evs[0].Payload)
	for _, want := range []string{`"branch":"main"`, `"projectId":"contract"`, `"repoName":"contract-service"`, `"sha":"` + sha, `"oldSha":"0000000000000000000000000000000000000000"`, `"message":"feat(contract-1): seed\n"`, `"authoredAt":"2026-01-01T00:00:00Z"`} {
		if !strings.Contains(string(payload), want) {
			t.Errorf("payload lacks %s: %s", want, payload)
		}
	}

	clone := filepath.Join(t.TempDir(), "clone")
	out := f.MustGit(t, "", f.system, "-c", "trace2.eventTarget=", "clone", "-q", f.url("contract-service.git"), clone)
	if head := strings.TrimSpace(f.MustGit(t, clone, f.system, "rev-parse", "HEAD")); head != sha {
		t.Fatalf("clone HEAD %s, want %s (%s)", head, sha, out)
	}

	// A second working copy pushes a branch; the first fetches it.
	os.WriteFile(filepath.Join(clone, "b.txt"), []byte("b\n"), 0o644)
	f.MustGit(t, clone, f.system, "add", ".")
	f.MustGit(t, clone, f.system, "commit", "-q", "-m", "feat(contract-2): b")
	f.MustGit(t, clone, f.system, "push", "-q", "origin", "HEAD:refs/heads/feature/b")
	f.MustGit(t, clone, f.system, "fetch", "-q", "origin")
	if out := f.MustGit(t, clone, f.system, "ls-remote", "origin"); !strings.Contains(out, "refs/heads/feature/b") {
		t.Fatalf("ls-remote: %s", out)
	}
	// The negotiation is protocol v2.
	cmdOut := f.MustGit(t, clone, f.system, "-c", "trace2.normalTarget=", "ls-remote", "--refs", "origin")
	if !strings.Contains(cmdOut, "refs/heads/main") {
		t.Fatal(cmdOut)
	}
}

func TestAPushNamesItsCause(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	f.seed(t)
	f.Bus.Take()
	dir := t.TempDir()
	f.MustGit(t, "", f.system, "clone", "-q", f.url("contract-service"), dir)
	f.MustGit(t, dir, f.system, "tag", "-a", "-m", "release", "2026.101.120000")
	cause := "01a240a1-fb1f-7777-9220-5dea5194e534"
	f.MustGit(t, dir, f.system, "-c", "http.extraHeader=X-Qits-Causation-Id: "+cause, "push", "-q", "origin", "refs/tags/2026.101.120000")
	if len(f.Bus.Causes) != 1 || f.Bus.Causes[0] != cause {
		t.Fatalf("causes %v", f.Bus.Causes)
	}
	evs := f.Bus.Take()
	payload, _ := json.Marshal(evs[0].Payload)
	if evs[0].Name != events.PublishTag || !strings.Contains(string(payload), `"annotated":true`) || !strings.Contains(string(payload), `"taggerName":"Test"`) {
		t.Fatalf("%s %s", evs[0].Name, payload)
	}
	f.MustGit(t, dir, f.system, "push", "-q", "origin", ":refs/tags/2026.101.120000", "HEAD:refs/heads/side")
	f.MustGit(t, dir, f.system, "push", "-q", "origin", ":refs/heads/side")
	var got []string
	for _, e := range f.Bus.Take() {
		got = append(got, e.Name)
	}
	if strings.Join(got, ",") != "SCMDeleteTag,SCMPublishCommit,SCMDeleteBranch" {
		t.Fatalf("events %v", got)
	}
}

// A push addressed by the project's id names the project by its slug on
// every event, as one addressed by the slug does (qits-3499).
func TestAPushByTheProjectIDNamesTheProjectBySlug(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	f.seed(t)
	f.Bus.Take()
	dir := t.TempDir()
	byID := f.URL + "/git/" + projectID + "/contract-service"
	f.MustGit(t, "", f.system, "clone", "-q", byID, dir)
	f.MustGit(t, dir, f.system, "commit", "-q", "--allow-empty", "-m", "feat(contract-2): by id")
	f.MustGit(t, dir, f.system, "tag", "-a", "-m", "release", "2026.102.120000")
	f.MustGit(t, dir, f.system, "push", "-q", "origin", "HEAD:refs/heads/side", "refs/tags/2026.102.120000")
	f.MustGit(t, dir, f.system, "push", "-q", "origin", ":refs/heads/side", ":refs/tags/2026.102.120000")
	var got []string
	for _, e := range f.Bus.Take() {
		payload, _ := json.Marshal(e.Payload)
		if !strings.Contains(string(payload), `"projectId":"contract"`) || strings.Contains(string(payload), projectID) {
			t.Errorf("%s names the project by its id: %s", e.Name, payload)
		}
		got = append(got, e.Name)
	}
	slices.Sort(got)
	if strings.Join(got, ",") != "SCMDeleteBranch,SCMDeleteTag,SCMPublishCommit,SCMPublishTag" {
		t.Fatalf("events %v", got)
	}
}

func TestAPersonPushesOnlyExternalBranches(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	f.seed(t)
	person := f.Idp.Mint(t, []string{"qits:admin", "qits:system"}, map[string]any{"credential_type": "cli"})
	dir := t.TempDir()
	f.MustGit(t, "", person, "clone", "-q", f.url("contract-service"), dir)
	os.WriteFile(filepath.Join(dir, "c.txt"), []byte("c\n"), 0o644)
	f.MustGit(t, dir, person, "add", ".")
	f.MustGit(t, dir, person, "commit", "-q", "-m", "feat(contract-3): c")
	out, err := f.Git(t, dir, person, "push", "origin", "HEAD:refs/heads/main")
	if err == nil || !strings.Contains(out, "refs/heads/main is outside the push scope: a person's credential may push only refs/heads/external/*") {
		t.Fatalf("main push: %v %s", err, out)
	}
	f.MustGit(t, dir, person, "push", "-q", "origin", "HEAD:refs/heads/external/c")
}

func TestAnAgentPushesOnlyItsBranches(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	f.seed(t)
	agent := f.Idp.Mint(t, []string{"qits:agent", "qits:system"}, map[string]any{"git_refs": []string{"refs/heads/ticket/qits-1-*"}})
	dir := t.TempDir()
	f.MustGit(t, "", agent, "clone", "-q", f.url("contract-service"), dir)
	f.MustGit(t, dir, agent, "commit", "-q", "--allow-empty", "-m", "feat(qits-1): x")
	if out, err := f.Git(t, dir, agent, "push", "origin", "HEAD:refs/heads/epic/qits-1"); err == nil || !strings.Contains(out, "outside the push scope") {
		t.Fatalf("epic push: %v %s", err, out)
	}
	f.MustGit(t, dir, agent, "push", "-q", "origin", "HEAD:refs/heads/ticket/qits-1-fix")
}

func TestCommitMessagesAreChecked(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	f.seed(t)
	dir := t.TempDir()
	f.MustGit(t, "", f.system, "clone", "-q", f.url("contract-service"), dir)
	f.MustGit(t, dir, f.system, "commit", "-q", "--allow-empty", "-m", "fix things")
	out, err := f.Git(t, dir, f.system, "push", "origin", "HEAD:refs/heads/x")
	if err == nil || !strings.Contains(out, "These commits do not:") || !strings.Contains(out, "fix things") {
		t.Fatalf("%v %s", err, out)
	}
	f.Bus.Take()
	f.MustGit(t, dir, f.system, "commit", "-q", "--amend", "--allow-empty", "-m", "fix(qits-2): things")
	f.MustGit(t, dir, f.system, "push", "-q", "origin", "HEAD:refs/heads/x")
	if evs := f.Bus.Take(); len(evs) != 1 {
		t.Fatalf("events %v", evs)
	}
}

func TestTheDefaultBranchIsProtected(t *testing.T) {
	f := start(t, func(c *config.Config) {
		c.ProtectDefaultBranch = true
		c.PushToken = "secret"
	})
	f.provision(t)
	f.seed(t) // creating main is allowed
	dir := t.TempDir()
	f.MustGit(t, "", f.system, "clone", "-q", f.url("contract-service"), dir)
	f.MustGit(t, dir, f.system, "commit", "-q", "--allow-empty", "-m", "feat(qits-4): x")
	f.Bus.Take()
	out, err := f.Git(t, dir, f.system, "push", "origin", "HEAD:refs/heads/main", "HEAD:refs/heads/other")
	if err == nil || !strings.Contains(out, "protected ref refs/heads/main: updating it directly is refused") {
		t.Fatalf("%v %s", err, out)
	}
	// The other ref of the push landed.
	if evs := f.Bus.Take(); len(evs) != 1 || !strings.Contains(mustJSON(evs[0].Payload), `"branch":"other"`) {
		t.Fatalf("events %+v", evs)
	}
	f.MustGit(t, dir, f.system, "push", "-q", "-o", "qits.release", "origin", "HEAD:refs/heads/main")
	f.MustGit(t, dir, f.system, "commit", "-q", "--amend", "--allow-empty", "-m", "feat(qits-4): y")
	if out, err := f.Git(t, dir, f.system, "push", "-f", "-o", "qits.release", "origin", "HEAD:refs/heads/main"); err == nil || !strings.Contains(out, "fast-forward only") {
		t.Fatalf("%v %s", err, out)
	}
	// The push token works only for qits:system and only with the
	// configured value.
	if out, err := f.Git(t, dir, f.system, "push", "-f", "-o", "qits.token=wrong", "origin", "HEAD:refs/heads/main"); err == nil {
		t.Fatalf("a wrong token bypassed the seatbelt: %s", out)
	}
	agent := f.Idp.Mint(t, []string{"qits:agent"}, map[string]any{"git_refs": []string{"refs/heads/*"}})
	if out, err := f.Git(t, dir, agent, "push", "-f", "-o", "qits.token=secret", "origin", "HEAD:refs/heads/main"); err == nil {
		t.Fatalf("a non-system credential used the push token: %s", out)
	}
	f.MustGit(t, dir, f.system, "push", "-q", "-f", "-o", "qits.token=secret", "origin", "HEAD:refs/heads/main")
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func TestTheStorageSchemeIsTheStorageClients(t *testing.T) {
	f := start(t, func(c *config.Config) { c.ContentReaders = []string{"qits:deployer"} })
	f.provision(t)
	f.seed(t)
	agent := f.Idp.Mint(t, []string{"qits:agent", "qits:admin"}, nil)
	client := f.Idp.Mint(t, []string{"qits:agent", "clients/" + storage}, nil)
	for _, path := range []string{"/git", "/git/" + repoID, "/git/" + repoID + "/names", "/git/" + repoID + "/info/refs?service=git-upload-pack", "/git/" + repoID + "/blob/main/README.md"} {
		res, body := f.Request(t, "GET", path, agent, "")
		if res.StatusCode != 403 || !strings.Contains(body, "clients/"+storage) {
			t.Errorf("%s as qits:agent: %d %s", path, res.StatusCode, body)
		}
		// qits:system may use every API (owner ruling).
		if res, body := f.Request(t, "GET", path, f.system, ""); res.StatusCode != 200 {
			t.Errorf("%s as qits:system: %d %s", path, res.StatusCode, body)
		}
		if res, body := f.Request(t, "GET", path, client, ""); res.StatusCode != 200 {
			t.Errorf("%s as the storage client: %d %s", path, res.StatusCode, body)
		}
	}
	reader := f.Idp.Mint(t, []string{"qits:agent", "qits:deployer"}, nil)
	if res, body := f.Request(t, "GET", "/git/"+repoID+"/blob/main/README.md", reader, ""); res.StatusCode != 200 || body != "# Contract repository\n" {
		t.Errorf("content reader blob: %d %s", res.StatusCode, body)
	}
	if res, _ := f.Request(t, "GET", "/git/"+repoID+"/info/refs?service=git-upload-pack", reader, ""); res.StatusCode != 403 {
		t.Errorf("content reader clone: %d", res.StatusCode)
	}
	if res, body := f.Request(t, "GET", "/git", f.storage, ""); res.StatusCode != 200 || body != `{"repositories":["`+repoID+`"]}`+"\n" {
		t.Errorf("list: %d %s", res.StatusCode, body)
	}
	if res, _ := f.Request(t, "GET", "/git", "", ""); res.StatusCode != 401 || len(res.Header.Values("WWW-Authenticate")) != 2 {
		t.Errorf("anonymous: %d %v", res.StatusCode, res.Header)
	}
}

func TestContentReads(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	sha := f.seed(t)
	res, body := f.Request(t, "GET", "/git/"+projectID+"/contract-service/blob/main/.config/qits/release.yml", f.system, "")
	if res.StatusCode != 200 || body != "archetype: java-service\n" || res.Header.Get("Git-Commit-Sha") != sha {
		t.Fatalf("blob: %d %q %v", res.StatusCode, body, res.Header)
	}
	res, body = f.Request(t, "GET", "/git/contract/contract-service/tree/"+sha, f.system, "")
	if res.StatusCode != 200 || body != `{"entries":[{"name":".config","type":"tree"},{"name":"README.md","type":"blob"}]}`+"\n" {
		t.Fatalf("tree: %d %s", res.StatusCode, body)
	}
	res, body = f.Request(t, "GET", "/git/contract/contract-service/tree/main/.config/?recursive=true", f.system, "")
	if res.StatusCode != 200 || body != `{"entries":[{"name":"release.yml","type":"blob","path":"qits/release.yml"}],"recursive":true}`+"\n" {
		t.Fatalf("recursive tree: %d %s", res.StatusCode, body)
	}
	for path, want := range map[string]int{
		"/git/contract/contract-service/blob/main/absent.yml":                          404,
		"/git/contract/contract-service/tree/0123456789abcdef0123456789abcdef01234567": 404,
		"/git/contract/contract-service/blob/main/.config":                             404,
		"/git/contract/contract-service/tree/main/README.md":                           404,
		"/git/contract/contract-service/blob/a..b/README.md":                           400,
		"/git/contract/nothing/blob/main/README.md":                                    404,
		"/git/" + repoID + "/tree/0123456789abcdef0123456789abcdef01234567":            404,
		"/git/00000000-0000-4000-8000-000000000009/blob/main/README.md":                404,
		"/git/" + repoID + "/blob/main/README.md":                                      200,
		"/git/" + repoID + "/tree/feature%2Fnone":                                      404,
	} {
		bearer := f.system
		if strings.HasPrefix(path, "/git/0") {
			bearer = f.storage
		}
		if res, body := f.Request(t, "GET", path, bearer, ""); res.StatusCode != want {
			t.Errorf("%s: %d, want %d (%s)", path, res.StatusCode, want, body)
		}
	}
}

func TestLifecycleAndNames(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	if res, _ := f.Request(t, "PUT", "/git/"+repoID, f.storage, `{"defaultBranch":"trunk"}`); res.StatusCode != 200 {
		t.Fatalf("second create: %d", res.StatusCode)
	}
	if res, body := f.Request(t, "GET", "/git/"+repoID, f.storage, ""); res.StatusCode != 200 || body != `{"repoId":"`+repoID+`","defaultBranch":"main"}`+"\n" {
		t.Fatalf("describe: %d %s", res.StatusCode, body)
	}
	if res, _ := f.Request(t, "PUT", "/git/x", f.storage, `{"defaultBranch":"-x"}`); res.StatusCode != 400 {
		t.Fatalf("bad branch: %d", res.StatusCode)
	}
	// An older statement changes nothing.
	res, body := f.Request(t, "PUT", "/git/"+repoID+"/names", f.storage, `{"projectId":"p","projectSlug":"s","names":[],"revision":1}`)
	if res.StatusCode != 200 || !strings.Contains(body, `"applied":false`) || !strings.Contains(body, `"names":["contract-service"]`) {
		t.Fatalf("stale: %d %s", res.StatusCode, body)
	}
	if res, body := f.Request(t, "PUT", "/git/"+repoID+"/names", f.storage, `{"projectId":"p","projectSlug":"s","names":["a/b"],"revision":2}`); res.StatusCode != 400 {
		t.Fatalf("bad name: %d %s", res.StatusCode, body)
	}
	if res, _ := f.Request(t, "PUT", "/git/00000000-0000-4000-8000-000000000001/names", f.storage, `{"projectId":"p","projectSlug":"s","names":["x"],"revision":1}`); res.StatusCode != 404 {
		t.Fatalf("unknown repository: %d", res.StatusCode)
	}
	res, body = f.Request(t, "GET", "/git/"+repoID+"/names", f.storage, "")
	if res.StatusCode != 200 || body != `{"repoId":"`+repoID+`","projectId":"`+projectID+`","projectSlug":"contract","names":["contract-service"],"revision":1}`+"\n" {
		t.Fatalf("get names: %d %s", res.StatusCode, body)
	}
	if res, _ := f.Request(t, "HEAD", "/git/"+repoID, f.storage, ""); res.StatusCode != 200 {
		t.Fatal(res.StatusCode)
	}
	if res, _ := f.Request(t, "DELETE", "/git/"+repoID, f.storage, ""); res.StatusCode != http.StatusNoContent {
		t.Fatal(res.StatusCode)
	}
	if res, _ := f.Request(t, "DELETE", "/git/"+repoID, f.storage, ""); res.StatusCode != 404 {
		t.Fatal(res.StatusCode)
	}
	if res, _ := f.Request(t, "GET", "/git/contract/contract-service/info/refs?service=git-upload-pack", f.system, ""); res.StatusCode != 404 {
		t.Fatalf("deleted repository by name: %d", res.StatusCode)
	}
}

func TestTheAdvertisementSpeaksProtocolV2(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	f.seed(t)
	req, _ := http.NewRequest("GET", f.url("contract-service")+"/info/refs?service=git-upload-pack", nil)
	req.Header.Set("Authorization", "Bearer "+f.system)
	req.Header.Set("Git-Protocol", "version=2")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw := make([]byte, 4096)
	n, _ := res.Body.Read(raw)
	if res.StatusCode != 200 || !strings.Contains(string(raw[:n]), "version 2") || res.Header.Get("Content-Type") != "application/x-git-upload-pack-advertisement" {
		t.Fatalf("%d %v %q", res.StatusCode, res.Header, raw[:n])
	}
	if res, body := f.Request(t, "GET", "/git/contract/contract-service/info/refs", f.system, ""); res.StatusCode != 403 || body != "only smart HTTP is supported" {
		t.Fatalf("dumb http: %d %s", res.StatusCode, body)
	}
}

func TestNoStorageClientRefusesTheStorageScheme(t *testing.T) {
	f := start(t, func(c *config.Config) { c.StorageClient = "" })
	for _, bearer := range []string{f.Idp.Mint(t, []string{"qits:agent", "clients/" + storage}, nil), f.Idp.Mint(t, []string{"qits:agent"}, nil)} {
		for _, path := range []string{"/git", "/git/" + repoID, "/git/" + repoID + "/blob/main/README.md"} {
			if res, _ := f.Request(t, "GET", path, bearer, ""); res.StatusCode != 403 {
				t.Errorf("%s: %d, want 403", path, res.StatusCode)
			}
		}
	}
}

func TestArchivedUnderscoreNameResolvesAndServesGit(t *testing.T) {
	f := start(t, nil)
	const archivedName = "archived_qits-foo-service"
	if res, body := f.Request(t, "PUT", "/git/"+repoID, f.storage, `{"defaultBranch":"main"}`); res.StatusCode != 201 {
		t.Fatalf("create: %d %s", res.StatusCode, body)
	}
	if res, body := f.Request(t, "PUT", "/git/"+repoID+"/names", f.storage,
		`{"projectId":"`+projectID+`","projectSlug":"contract","names":["`+archivedName+`"],"revision":1}`); res.StatusCode != 200 || !strings.Contains(body, `"applied":true`) {
		t.Fatalf("names: %d %s", res.StatusCode, body)
	}

	dir := t.TempDir()
	f.MustGit(t, dir, f.system, "init", "-q")
	os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Archived\n"), 0o644)
	f.MustGit(t, dir, f.system, "add", ".")
	f.MustGit(t, dir, f.system, "commit", "-q", "-m", "feat(contract-1): seed archived")
	f.MustGit(t, dir, f.system, "push", "-q", f.url(archivedName), "HEAD:refs/heads/main")
	sha := strings.TrimSpace(f.MustGit(t, dir, f.system, "rev-parse", "HEAD"))

	for _, name := range []string{archivedName, archivedName + ".git"} {
		clone := filepath.Join(t.TempDir(), "clone")
		f.MustGit(t, "", f.system, "clone", "-q", f.url(name), clone)
		if head := strings.TrimSpace(f.MustGit(t, clone, f.system, "rev-parse", "HEAD")); head != sha {
			t.Fatalf("%s HEAD %s, want %s", name, head, sha)
		}
	}

	res, body := f.Request(t, "GET", "/git/contract/"+archivedName+"/blob/main/README.md", f.system, "")
	if res.StatusCode != 200 || body != "# Archived\n" {
		t.Fatalf("blob: %d %q", res.StatusCode, body)
	}
}

// leaving is the database of a caller who leaves when a transaction begins.
type leaving struct {
	names.DB
	leave func()
}

func (l leaving) Begin(ctx context.Context) (pgx.Tx, error) {
	l.leave()
	return l.DB.Begin(ctx)
}

// The repository is deleted when its caller leaves, and a second DELETE is a
// 404: its names must go now, or they stay for good (qits-4800).
func TestADeleteForgetsTheNamesWhenItsCallerLeaves(t *testing.T) {
	f := start(t, nil)
	f.provision(t)
	f.Request(t, "GET", "/git/"+repoID, f.storage, "") // so the idp's keys are held
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	index := f.Deps.Names
	f.Deps.Names = &names.Index{DB: leaving{index.DB, leave}}
	mux := http.NewServeMux()
	f.Register(mux)
	r := httptest.NewRequestWithContext(ctx, "DELETE", "/git/"+repoID, nil)
	r.Header.Set("Authorization", "Bearer "+f.storage)
	mux.ServeHTTP(httptest.NewRecorder(), r)
	if ctx.Err() == nil || testkit.Repo(t, f.Deps.Repos, repoID) != nil {
		t.Fatalf("the caller left: %v, or the repository is still there", ctx.Err())
	}
	if id, held, err := index.Resolve(context.Background(), "contract", "contract-service"); err != nil || held {
		t.Fatalf("contract-service still names the deleted %s (%v)", id, err)
	}
}
