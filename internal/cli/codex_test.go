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

func TestServeWithACodexSignInUsesTheCodexBackend(t *testing.T) {
	h := newHarness(t)
	h.vars["OAI_PLAN_PROXY_LOG_FORMAT"] = "json"
	creds := signedIn()
	creds.ExpiresAt = time.Now().Add(time.Hour)
	creds.ClientID = oauth.CodexClientID
	creds.Backend = auth.BackendCodex
	creds.AccountID = "account-1"
	h.saveCredentials(t, creds)
	seen := make(chan string, 1)
	codex := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case seen <- r.URL.RequestURI() + " " + r.Header.Get("chatgpt-account-id"):
		default:
		}
		_, _ = w.Write([]byte(`{"models":[{"slug":"gpt-a","visibility":"list"}]}`))
	}))
	t.Cleanup(codex.Close)
	h.codexUpstream = codex.URL + "/backend-api/codex"
	addr := freeAddr(t)
	h.vars["OAI_PLAN_PROXY_LISTEN"] = addr
	ctx, cancel := context.WithCancel(context.Background())
	done := runAsync(ctx, []string{"serve"}, h.env())
	defer stopServe(t, cancel, done)
	waitForGet(t, "http://"+addr+"/healthz").Body.Close()

	resp, err := http.Get("http://" + addr + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	select {
	case got := <-seen:
		if got != "/backend-api/codex/models?client_version=1.0.0 account-1" {
			t.Fatalf("codex upstream saw %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("codex upstream received no request")
	}
	recs := logRecords(t, h.stderr.String(), "listening")
	if len(recs) != 1 || recs[0]["backend"] != "codex" || recs[0]["upstream"] != h.codexUpstream {
		t.Fatalf("listening records = %v", recs)
	}
}

func TestLoginCodexDeviceStoresACodexSignIn(t *testing.T) {
	h := newHarness(t)
	h.fakeCodexAuth(t)
	tokens := h.codexOAuth.TokenURL
	dev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/usercode":
			_, _ = w.Write([]byte(`{"device_auth_id":"dev-1","user_code":"ABCD-1234","interval":"1"}`))
		case "/token":
			_, _ = w.Write([]byte(`{"authorization_code":"code-1","code_verifier":"verifier-1"}`))
		}
	}))
	t.Cleanup(dev.Close)
	h.codexOAuth.DeviceCodeURL = dev.URL + "/usercode"
	h.codexOAuth.DeviceTokenURL = dev.URL + "/token"
	h.codexOAuth.TokenURL = tokens

	code := cli.Run(context.Background(), []string{"login", "--codex", "--device"}, h.env())

	if code != 0 {
		t.Fatalf("exit code = %d; stderr: %s", code, h.stderr.String())
	}
	if !strings.Contains(h.stdout.String(), "ABCD-1234") {
		t.Errorf("stdout lacks the code:\n%s", h.stdout.String())
	}
	creds, err := h.store(t).Load()
	if err != nil || creds.Backend != auth.BackendCodex || creds.AccountID != "account-1" {
		t.Fatalf("stored %+v, %v", creds, err)
	}
}

func TestLoginDeviceWithoutCodexIsAUsageError(t *testing.T) {
	h := newHarness(t)

	code := cli.Run(context.Background(), []string{"login", "--device"}, h.env())

	if code != 2 || !strings.Contains(h.stderr.String(), "--codex") {
		t.Fatalf("exit code = %d, stderr = %q; want 2 naming --codex", code, h.stderr.String())
	}
}

func TestALoginCodexWithoutAnAccountStoresNothing(t *testing.T) {
	h := newHarness(t)
	urls := h.fakeCodexAuth(t)
	h.saveCredentials(t, signedIn())
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, req *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(rw).Encode(map[string]any{
			"access_token": fakeJWT(map[string]any{}), "refresh_token": "refresh-new", "expires_in": 3600,
			"id_token": fakeJWT(map[string]any{
				"iss": oauth.Codex.Issuer, "aud": oauth.CodexClientID, "sub": "user-sub-1",
				"email": "user@example.com", "exp": time.Now().Add(time.Hour).Unix(),
			}),
		})
	}))
	t.Cleanup(srv.Close)
	h.client = srv.Client()
	h.codexOAuth.TokenURL = srv.URL + "/oauth/token"

	done := runAsync(context.Background(), []string{"login", "--codex", "--port", freePort(t)}, h.env())
	visitCallback(t, nextURL(t, urls, done), nil)
	code := waitExit(t, done)

	creds, err := h.store(t).Load()
	if code == 0 || err != nil || creds != signedIn() {
		t.Fatalf("exit %d, stored %+v, %v; want a failure that keeps the earlier sign-in", code, creds, err)
	}
}
