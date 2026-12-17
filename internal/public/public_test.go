package public

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestThePingAnswersNoContent(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, httptest.NewRequest(method, "/githost/public/ping", nil))
		if rec.Code != http.StatusNoContent {
			t.Errorf("%s ping: %d, want 204", method, rec.Code)
		}
		if rec.Body.Len() != 0 {
			t.Errorf("%s ping: body %q", method, rec.Body.String())
		}
		if got := rec.Header().Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s ping: Cache-Control %q", method, got)
		}
	}
}

func TestEverythingElseIsNotFound(t *testing.T) {
	cases := []struct{ method, path string }{
		{http.MethodPost, "/githost/public/ping"},
		{http.MethodPut, "/githost/public/ping"},
		{http.MethodDelete, "/githost/public/ping"},
		{http.MethodOptions, "/githost/public/ping"},
		{http.MethodGet, "/githost/public"},
		{http.MethodGet, "/githost/public/"},
		{http.MethodGet, "/githost/public/ping/"},
		{http.MethodGet, "/githost/public/ping/more"},
		{http.MethodGet, "/githost/public/pong"},
		{http.MethodGet, "/githost/api/repositories"},
		{http.MethodGet, "/githost/q/health/ready"},
		{http.MethodGet, "/git/qits/qits-qits/info/refs"},
	}
	for _, c := range cases {
		rec := httptest.NewRecorder()
		Handler().ServeHTTP(rec, httptest.NewRequest(c.method, c.path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s: %d, want 404", c.method, c.path, rec.Code)
		}
	}
}
