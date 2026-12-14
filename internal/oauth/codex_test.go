package oauth_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/klhq/oai-plan-proxy/internal/oauth"
)

func TestCodexSignInURLUsesTheFixedClientAndItsParameters(t *testing.T) {
	flow, err := oauth.NewFlow(oauth.Codex, oauth.Params{Port: 1455})
	if err != nil {
		t.Fatal(err)
	}

	q := query(t, flow.URL)
	want := map[string]string{
		"response_type":              "code",
		"client_id":                  "app_EMoamEEZ73f0CkXaXp7hrann",
		"redirect_uri":               "http://localhost:1455/auth/callback",
		"scope":                      "openid profile email offline_access",
		"code_challenge_method":      "S256",
		"id_token_add_organizations": "true",
		"codex_cli_simplified_flow":  "true",
		"originator":                 "oai-plan-proxy",
	}
	for k, v := range want {
		if got := q.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	for _, k := range []string{"resource", "ext_agent_host_id", "agent_name_hint", "nonce"} {
		if q.Has(k) {
			t.Errorf("%s = %q, want it absent", k, q.Get(k))
		}
	}
	if got := flow.URL[:len("https://auth.openai.com/oauth/authorize?")]; got != "https://auth.openai.com/oauth/authorize?" {
		t.Errorf("URL starts %q, want the Codex authorize endpoint", got)
	}
}

// codexTokens answers a Codex code exchange. The access token carries the
// ChatGPT account claim when accountID is not empty.
func codexTokens(t *testing.T, accountID string, form *url.Values) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		*form = r.PostForm
		auth := map[string]any{}
		if accountID != "" {
			auth["chatgpt_account_id"] = accountID
		}
		access := unsignedJWT(t, map[string]any{"https://api.openai.com/auth": auth})
		id := unsignedJWT(t, map[string]any{
			"iss":   oauth.Codex.Issuer,
			"aud":   oauth.CodexClientID,
			"sub":   "user-sub-1",
			"email": "user@example.com",
			"exp":   fixedNow.Add(time.Hour).Unix(),
		})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": access, "refresh_token": "refresh-1", "id_token": id, "expires_in": 3600,
		})
	}
}

func codexFlow(t *testing.T, tokenURL string) *oauth.Flow {
	ep := oauth.Codex
	ep.TokenURL = tokenURL
	return newFlow(t, ep, oauth.Params{Port: 1455})
}

func TestCodexExchangeReadsTheAccountFromTheAccessToken(t *testing.T) {
	var form url.Values
	srv := newFakeTokenServer(t, codexTokens(t, "account-1", &form))
	flow := codexFlow(t, srv.URL)
	callback := url.Values{"code": {"code-1"}, "state": {query(t, flow.URL).Get("state")}}

	res, err := flow.Exchange(context.Background(), callback, srv.Client())

	if err != nil {
		t.Fatal(err)
	}
	if res.AccountID != "account-1" || res.ClientID != oauth.CodexClientID || res.Email != "user@example.com" {
		t.Errorf("result = account %q, client %q, email %q", res.AccountID, res.ClientID, res.Email)
	}
	if form.Get("client_id") != oauth.CodexClientID || form.Get("redirect_uri") != "http://localhost:1455/auth/callback" {
		t.Errorf("exchange form = %v", form)
	}
	if form.Has("resource") {
		t.Errorf("exchange sent resource %q, want none", form.Get("resource"))
	}
}

func TestCodexExchangeWithoutAnAccountClaimFails(t *testing.T) {
	var form url.Values
	srv := newFakeTokenServer(t, codexTokens(t, "", &form))
	flow := codexFlow(t, srv.URL)
	callback := url.Values{"code": {"code-1"}, "state": {query(t, flow.URL).Get("state")}}

	_, err := flow.Exchange(context.Background(), callback, srv.Client())

	if err == nil || !strings.Contains(err.Error(), "account") {
		t.Fatalf("err = %v, want an error about the missing account", err)
	}
}
