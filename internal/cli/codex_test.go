package cli_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/klhq/oai-plan-proxy/internal/auth"
	"github.com/klhq/oai-plan-proxy/internal/cli"
	"github.com/klhq/oai-plan-proxy/internal/oauth"
	"github.com/klhq/oai-plan-proxy/internal/store"
)

func fakeJWT(claims map[string]any) string {
	b, _ := json.Marshal(claims)
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(`{"alg":"none"}`)) + "." + enc.EncodeToString(b) + ".sig"
}

// fakeCodexAuth answers Codex token requests with an access token that names
// the ChatGPT account account-1, and returns the authorization URLs login
// prints.
func (h *harness) fakeCodexAuth(t *testing.T) (authURLs <-chan string) {
	t.Helper()
	urls := h.fakeAuth(t)
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(map[string]any{
			"access_token": fakeJWT(map[string]any{
				"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "account-1"},
			}),
			"refresh_token": "refresh-1",
			"expires_in":    3600,
			"id_token": fakeJWT(map[string]any{
				"iss": oauth.Codex.Issuer, "aud": oauth.CodexClientID, "sub": "user-sub-1",
				"email": "user@example.com", "exp": time.Now().Add(time.Hour).Unix(),
			}),
		})
	}))
	t.Cleanup(srv.Close)
	h.client = srv.Client()
	h.codexOAuth = oauth.Codex
	h.codexOAuth.TokenURL = srv.URL + "/oauth/token"
	return urls
}

func TestLoginCodexStoresACodexSignInWithItsAccount(t *testing.T) {
	h := newHarness(t)
	urls := h.fakeCodexAuth(t)
	port := freePort(t)

	done := runAsync(context.Background(), []string{"login", "--codex", "--port", port}, h.env())
	authURL := nextURL(t, urls, done)
	if !strings.HasPrefix(authURL, "https://auth.openai.com/oauth/authorize?") {
		t.Fatalf("login printed %q, want the Codex authorize URL", authURL)
	}
	visitCallback(t, authURL, nil)
	code := waitExit(t, done)

	if code != 0 {
		t.Fatalf("exit code = %d; stderr: %s", code, h.stderr.String())
	}
	creds, err := h.store(t).Load()
	if err != nil {
		t.Fatal(err)
	}
	if creds.Backend != auth.BackendCodex || creds.AccountID != "account-1" || creds.ClientID != oauth.CodexClientID {
		t.Fatalf("stored backend %q, account %q, client %q", creds.Backend, creds.AccountID, creds.ClientID)
	}
}

func TestLoginAfterACodexSignInRegistersANewClient(t *testing.T) {
	h := newHarness(t)
	c := signedIn()
	c.ClientID = oauth.CodexClientID
	c.Backend = auth.BackendCodex
	h.saveCredentials(t, c)
	urls := h.fakeAuth(t)

	done := runAsync(context.Background(), []string{"login", "--port", freePort(t)}, h.env())
	authURL := nextURL(t, urls, done)
	visitCallback(t, authURL, map[string][]string{"client_id": {"oaiapp_issued"}})
	code := waitExit(t, done)

	if got := mustQuery(t, authURL).Get("client_id"); got != oauth.DynamicClientID {
		t.Errorf("client_id = %q, want a new registration", got)
	}
	creds, err := h.store(t).Load()
	if code != 0 || err != nil || creds.Backend != auth.BackendOpenAI || creds.ClientID != "oaiapp_issued" {
		t.Fatalf("exit %d, stored %+v, %v; stderr: %s", code, creds, err, h.stderr.String())
	}
}

func TestLogoutOfACodexSignInDeletesItWithoutRevoking(t *testing.T) {
	h := newHarness(t)
	c := signedIn()
	c.ClientID = oauth.CodexClientID
	c.Backend = auth.BackendCodex
	h.saveCredentials(t, c)

	code := cli.Run(context.Background(), []string{"logout"}, h.env())

	if code != 0 {
		t.Fatalf("exit code = %d; stderr: %s", code, h.stderr.String())
	}
	if _, err := h.store(t).Load(); !errors.Is(err, store.ErrNoCredentials) {
		t.Errorf("Load after logout: err = %v, want ErrNoCredentials", err)
	}
	if !strings.Contains(h.stdout.String(), "not revoked") {
		t.Errorf("stdout does not say the sign-in was not revoked:\n%s", h.stdout.String())
	}
}
