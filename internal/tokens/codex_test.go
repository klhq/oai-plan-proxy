package tokens_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/klhq/oai-plan-proxy/internal/auth"
	"github.com/klhq/oai-plan-proxy/internal/oauth"
	"github.com/klhq/oai-plan-proxy/internal/store"
	"github.com/klhq/oai-plan-proxy/internal/tokens"
)

func accessJWT(accountID string) string {
	b, _ := json.Marshal(map[string]any{
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": accountID},
	})
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(`{"alg":"none"}`)) + "." + enc.EncodeToString(b) + ".sig"
}

func TestACodexSignInRefreshesAtTheCodexTokenEndpoint(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Save(store.Credentials{
		ClientID: oauth.CodexClientID, AccessToken: accessJWT("account-1"), RefreshToken: "refresh-1",
		ExpiresAt: start, Backend: auth.BackendCodex, AccountID: "account-1",
	}); err != nil {
		t.Fatal(err)
	}
	var form url.Values
	codex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form = r.PostForm
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": accessJWT("account-2"), "refresh_token": "refresh-2", "expires_in": 3600,
		})
	}))
	t.Cleanup(codex.Close)
	codexEP := oauth.Codex
	codexEP.TokenURL = codex.URL + "/oauth/token"
	mgr := tokens.New(tokens.Options{
		Store:          st,
		Client:         codex.Client(),
		Endpoints:      oauth.Endpoints{TokenURL: "http://127.0.0.1:1/token", Resource: "https://api.example.test/v1"},
		CodexEndpoints: codexEP,
		Now:            func() time.Time { return start },
	})

	tok, err := mgr.AccessToken(context.Background())

	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != accessJWT("account-2") || tok.AccountID != "account-2" || tok.Backend != auth.BackendCodex {
		t.Errorf("session is not the refreshed one: account %q, backend %q", tok.AccountID, tok.Backend)
	}
	if form.Get("client_id") != oauth.CodexClientID || form.Get("refresh_token") != "refresh-1" || form.Has("resource") {
		t.Errorf("refresh form = %v", form)
	}
	c, err := st.Load()
	if err != nil || c.RefreshToken != "refresh-2" || c.AccountID != "account-2" || c.Backend != auth.BackendCodex {
		t.Fatalf("stored refresh %q, account %q, backend %q, %v", c.RefreshToken, c.AccountID, c.Backend, err)
	}
}

func TestADeadCodexSignInStaysOnTheCodexBackend(t *testing.T) {
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Save(store.Credentials{
		ClientID: oauth.CodexClientID, AccessToken: "access-1", RefreshToken: "refresh-1",
		ExpiresAt: start, Backend: auth.BackendCodex, AccountID: "account-1",
	}); err != nil {
		t.Fatal(err)
	}
	codex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	t.Cleanup(codex.Close)
	codexEP := oauth.Codex
	codexEP.TokenURL = codex.URL + "/oauth/token"
	mgr := tokens.New(tokens.Options{Store: st, Client: codex.Client(), CodexEndpoints: codexEP, Now: func() time.Time { return start }})

	_, _ = mgr.AccessToken(context.Background())

	c, err := st.Load()
	if err != nil || st.State() != auth.StateDead || c.Backend != auth.BackendCodex {
		t.Fatalf("state %q, backend %q, %v; want a dead codex sign-in", st.State(), c.Backend, err)
	}
}
