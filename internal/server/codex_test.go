package server_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/klhq/oai-plan-proxy/internal/auth"
	"github.com/klhq/oai-plan-proxy/internal/server"
)

// headerUpstream records the last request's URL and headers and answers it
// with respond.
type headerUpstream struct {
	*httptest.Server
	mu     sync.Mutex
	url    string
	header http.Header
	body   string
}

func newHeaderUpstream(t *testing.T, respond http.HandlerFunc) *headerUpstream {
	t.Helper()
	u := &headerUpstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b := new(strings.Builder)
		if r.Body != nil {
			buf := make([]byte, 1<<16)
			n, _ := r.Body.Read(buf)
			b.Write(buf[:n])
		}
		u.mu.Lock()
		u.url, u.header, u.body = r.URL.RequestURI(), r.Header.Clone(), b.String()
		u.mu.Unlock()
		respond(w, r)
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *headerUpstream) last() (string, http.Header, string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.url, u.header, u.body
}

// codexProxy serves a codex sign-in for account-1 from u, with the openai
// upstream pointed at a closed port.
func codexProxy(u *headerUpstream) http.Handler {
	return server.New(server.Options{
		Login:         fakeLogin{state: auth.StateValid},
		Tokens:        &fakeTokens{current: "tok-1", backend: auth.BackendCodex, account: "account-1"},
		Upstream:      "http://127.0.0.1:1/v1",
		CodexUpstream: u.URL + "/backend-api/codex",
		Client:        u.Client(),
	})
}

func TestModelsOnCodexAskTheCodexCatalogForTheAccount(t *testing.T) {
	u := newHeaderUpstream(t, planModels(`{"models":[{"slug":"model-a","visibility":"list"}]}`))
	rec := httptest.NewRecorder()

	codexProxy(u).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"model-a"`) {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
	url, h, _ := u.last()
	if url != "/backend-api/codex/models?client_version=1.0.0" {
		t.Errorf("upstream URL = %q", url)
	}
	if h.Get("chatgpt-account-id") != "account-1" || h.Get("originator") != "oai-plan-proxy" || h.Get("Authorization") != "Bearer tok-1" {
		t.Errorf("upstream headers = %v", h)
	}
}

func TestResponsesOnCodexCarryTheCodexHeaders(t *testing.T) {
	u := newHeaderUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"output\":[]}}\n\n"))
	})
	rec := httptest.NewRecorder()
	body := `{"model":"model-a","input":"hi"}`

	codexProxy(u).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body)))

	if rec.Code != http.StatusOK {
		t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
	}
	url, h, _ := u.last()
	if url != "/backend-api/codex/responses" {
		t.Errorf("upstream URL = %q", url)
	}
	for k, v := range map[string]string{
		"chatgpt-account-id": "account-1",
		"originator":         "oai-plan-proxy",
		"OpenAI-Beta":        "responses=experimental",
		"Accept":             "text/event-stream",
	} {
		if got := h.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
}

func completedStream(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = w.Write([]byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"r1\",\"status\":\"completed\",\"output\":[]}}\n\n"))
}

func TestModelRequestsOnCodexSendOneCacheKeyInTheBodyAndHeader(t *testing.T) {
	for _, tc := range []struct{ path, body string }{
		{"/v1/responses", `{"model":"m","instructions":"be brief","input":"hi"}`},
		{"/v1/chat/completions", `{"model":"m","messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}]}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			u := newHeaderUpstream(t, completedStream)
			rec := httptest.NewRecorder()

			codexProxy(u).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)))

			if rec.Code != http.StatusOK {
				t.Fatalf("status %d, body %s", rec.Code, rec.Body.String())
			}
			_, h, body := u.last()
			var sent struct {
				Key          string  `json:"prompt_cache_key"`
				Instructions *string `json:"instructions"`
			}
			if err := json.Unmarshal([]byte(body), &sent); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(sent.Key, "opp-") || h.Get("session-id") != sent.Key {
				t.Errorf("prompt_cache_key %q, session-id %q; want one derived key in both", sent.Key, h.Get("session-id"))
			}
			if sent.Instructions != nil {
				t.Errorf("instructions reached upstream: %s", body)
			}
		})
	}
}

func TestModelRequestsOnOpenAIGetNoCacheKeyOrSessionHeader(t *testing.T) {
	u := newHeaderUpstream(t, completedStream)
	h := server.New(server.Options{
		Login:    fakeLogin{state: auth.StateValid},
		Tokens:   &fakeTokens{current: "tok-1"},
		Upstream: u.URL + "/v1",
		Client:   u.Client(),
	})
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"m","instructions":"be brief","input":"hi"}`)))

	_, hdr, body := u.last()
	if rec.Code != http.StatusOK || strings.Contains(body, "prompt_cache_key") || !strings.Contains(body, `"instructions"`) || hdr.Get("session-id") != "" {
		t.Fatalf("status %d, session-id %q, body %s", rec.Code, hdr.Get("session-id"), body)
	}
}

func TestARequestUsesTheBackendAndAccountOfTheTokenItSends(t *testing.T) {
	u := newHeaderUpstream(t, planModels(`{"models":[]}`))
	h := server.New(server.Options{
		Login:         fakeLogin{state: auth.StateValid},
		Tokens:        &fakeTokens{current: "tok-2", backend: auth.BackendCodex, account: "account-2"},
		Upstream:      "http://127.0.0.1:1/v1",
		CodexUpstream: u.URL + "/backend-api/codex",
		Client:        u.Client(),
	})
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/models", nil))

	_, hdr, _ := u.last()
	if rec.Code != http.StatusOK || hdr.Get("chatgpt-account-id") != "account-2" || hdr.Get("Authorization") != "Bearer tok-2" {
		t.Fatalf("status %d, headers %v", rec.Code, hdr)
	}
}

func TestACallersCacheKeyReachesTheCodexBodyAndHeader(t *testing.T) {
	for _, tc := range []struct{ path, body string }{
		{"/v1/responses", `{"model":"m","prompt_cache_key":"caller-key","input":"hi"}`},
		{"/v1/chat/completions", `{"model":"m","prompt_cache_key":"caller-key","messages":[{"role":"user","content":"hi"}]}`},
	} {
		t.Run(tc.path, func(t *testing.T) {
			u := newHeaderUpstream(t, completedStream)
			rec := httptest.NewRecorder()

			codexProxy(u).ServeHTTP(rec, httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body)))

			_, h, body := u.last()
			if rec.Code != http.StatusOK || h.Get("session-id") != "caller-key" || !strings.Contains(body, `"prompt_cache_key":"caller-key"`) {
				t.Fatalf("status %d, session-id %q, body %s", rec.Code, h.Get("session-id"), body)
			}
		})
	}
}

// rotatingTokens hands out codex sessions; RefreshRejected moves to the
// second account's token.
type rotatingTokens struct{ refreshed bool }

func (r *rotatingTokens) AccessToken(context.Context) (auth.Session, error) {
	if r.refreshed {
		return auth.Session{AccessToken: "tok-2", Backend: auth.BackendCodex, AccountID: "account-2"}, nil
	}
	return auth.Session{AccessToken: "tok-1", Backend: auth.BackendCodex, AccountID: "account-1"}, nil
}

func (r *rotatingTokens) RefreshRejected(ctx context.Context, _ string) (auth.Session, error) {
	r.refreshed = true
	return r.AccessToken(ctx)
}

func TestACodex401RetriesWithTheRefreshedSessionAndTheSameKey(t *testing.T) {
	var keys []string
	u := newHeaderUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		keys = append(keys, r.Header.Get("session-id"))
		if r.Header.Get("Authorization") == "Bearer tok-1" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		completedStream(w, r)
	})
	h := server.New(server.Options{
		Login:         fakeLogin{state: auth.StateValid},
		Tokens:        &rotatingTokens{},
		Upstream:      "http://127.0.0.1:1/v1",
		CodexUpstream: u.URL + "/backend-api/codex",
		Client:        u.Client(),
	})
	rec := httptest.NewRecorder()

	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"m","input":"hi"}`)))

	_, hdr, body := u.last()
	if rec.Code != http.StatusOK || hdr.Get("Authorization") != "Bearer tok-2" || hdr.Get("chatgpt-account-id") != "account-2" {
		t.Fatalf("status %d, retry headers %v", rec.Code, hdr)
	}
	if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] || !strings.Contains(body, `"prompt_cache_key":"`+keys[1]+`"`) {
		t.Fatalf("session-id per attempt %v, retry body %s", keys, body)
	}
}
