package alias

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestUpstreamOnlyForTheVariant(t *testing.T) {
	env := map[string]string{"QITS_APPLICATION": Main, "QITS_ENVIRONMENT": "dev"}
	if got := Upstream(func(k string) string { return env[k] }); got != "" {
		t.Fatalf("main application: Upstream = %q, want empty", got)
	}
	env["QITS_APPLICATION"] = Application
	if got, want := Upstream(func(k string) string { return env[k] }), "http://dev-qits-githost-goservice:8080"; got != want {
		t.Fatalf("variant: Upstream = %q, want %q", got, want)
	}
}

func TestHandlerForwardsUnchanged(t *testing.T) {
	var gotAuth, gotPath, gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.RequestURI()
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusTeapot)
		_, _ = io.WriteString(w, "from main")
	}))
	defer upstream.Close()
	h, err := Handler(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(h)
	defer front.Close()

	req, _ := http.NewRequest(http.MethodPost, front.URL+"/git/qits/repo.git/git-receive-pack?x=1", strings.NewReader("pack"))
	req.Header.Set("Authorization", "Bearer t")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusTeapot || string(body) != "from main" {
		t.Fatalf("answer = %d %q", res.StatusCode, body)
	}
	if gotAuth != "Bearer t" || gotPath != "/git/qits/repo.git/git-receive-pack?x=1" || gotBody != "pack" {
		t.Fatalf("forwarded auth=%q path=%q body=%q", gotAuth, gotPath, gotBody)
	}
}
