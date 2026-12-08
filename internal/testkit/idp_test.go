package testkit

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-integrations-golib/auth"
)

// The fake idp's client-credentials grant answers a qits:system bearer to
// the CI client alone, its introspection answers only the service's own
// client and only LiveToken, and Close takes it out of reach.
func TestTheFakeIdpGrantsAndIntrospects(t *testing.T) {
	idp := NewIdp(t)
	grant := func(id, secret, kind string) (int, string) {
		req, _ := http.NewRequest("POST", idp.URL+"/token", strings.NewReader(url.Values{"grant_type": {kind}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.SetBasicAuth(id, secret)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out struct {
			AccessToken string `json:"access_token"`
		}
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out.AccessToken
	}
	status, token := grant(GrantClientID, GrantClientSecret, "client_credentials")
	if status != http.StatusOK {
		t.Fatal(status)
	}
	claims, err := (&auth.Validator{IdpURL: idp.URL}).Validate(context.Background(), token)
	if err != nil || !claims.HasRole("qits:system") {
		t.Fatalf("%+v %v", claims, err)
	}
	for _, c := range [][3]string{{GrantClientID, "wrong", "client_credentials"}, {GrantClientID, GrantClientSecret, "password"}} {
		if status, _ := grant(c[0], c[1], c[2]); status != http.StatusUnauthorized {
			t.Fatalf("%v: %d", c, status)
		}
	}
	introspect := func(id, secret, token string) int {
		req, _ := http.NewRequest("POST", idp.URL+"/api/tokens/introspect", strings.NewReader(`{"token":"`+token+`"}`))
		req.SetBasicAuth(id, secret)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if s := introspect(OwnClientID, OwnClientSecret, LiveToken); s != http.StatusOK {
		t.Fatal(s)
	}
	if s := introspect(GrantClientID, GrantClientSecret, LiveToken); s != http.StatusUnauthorized {
		t.Fatal(s)
	}
	if s := introspect(OwnClientID, OwnClientSecret, "qits_tok_dead"); s != http.StatusNotFound {
		t.Fatal(s)
	}
	if idp.Grants.Load() != 3 || idp.Introspections.Load() != 3 {
		t.Fatal(idp.Grants.Load(), idp.Introspections.Load())
	}
	idp.Close()
	if _, err := http.Get(idp.URL + "/.well-known/openid-configuration"); err == nil {
		t.Fatal("the idp still answers")
	}
}
