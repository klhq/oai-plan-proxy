package server_test

import (
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/klhq/oai-plan-proxy/internal/auth"
	"github.com/klhq/oai-plan-proxy/internal/server"
)

// retryProxy builds the handler with a JSON logger, retries upstream
// failures up to n times, and waits almost nothing between them.
func retryProxy(u *fakeUpstream, n int) (http.Handler, *logBuffer) {
	logs := &logBuffer{}
	return server.New(server.Options{
		Login:               fakeLogin{state: auth.StateValid},
		Tokens:              &fakeTokens{current: "access-1"},
		Upstream:            u.URL + "/v1",
		Client:              u.Client(),
		UpstreamRetries:     n,
		RetryBackoff:        1,
		UpstreamIdleTimeout: idleTimeout,
		Logger:              slog.New(slog.NewJSONHandler(logs, nil)),
	}), logs
}

// failingFirst answers the first n requests with fail and the rest with a
// completed stream.
func failingFirst(t *testing.T, n int32, fail func(w http.ResponseWriter, r *http.Request)) *fakeUpstream {
	t.Helper()
	var seen atomic.Int32
	return newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if seen.Add(1) <= n {
			fail(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range []string{createdEvent, helloDelta, helloCompleted} {
			_, _ = io.WriteString(w, sse(ev))
		}
	})
}

func status(code int, header ...string) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i+1 < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, `{"error":{"type":"server_error","code":"server_error","message":"Upstream broke."}}`)
	}
}

// hangUp closes the connection without an answer.
func hangUp(w http.ResponseWriter, r *http.Request) {
	conn, _, err := http.NewResponseController(w).Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

const chatBody = `{"model":"gpt-a","messages":[{"role":"user","content":"hi"}]}`

func TestATransientUpstreamFailureIsRetriedUnseen(t *testing.T) {
	for name, fail := range map[string]func(http.ResponseWriter, *http.Request){
		"500":     status(http.StatusInternalServerError),
		"502":     status(http.StatusBadGateway),
		"503":     status(http.StatusServiceUnavailable),
		"504":     status(http.StatusGatewayTimeout),
		"hang-up": hangUp,
	} {
		u := failingFirst(t, 2, fail)
		h, logs := retryProxy(u, 2)

		rec := post(t, h, "/v1/chat/completions", chatBody)

		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Hello") {
			t.Errorf("%s: response = %d %q, want 200 with the answer", name, rec.Code, rec.Body.String())
			continue
		}
		if n := len(u.received()); n != 3 {
			t.Errorf("%s: upstream got %d requests, want 3", name, n)
		}
		if r := oneRequestRecord(t, logs); r["retries"] != float64(2) {
			t.Errorf("%s: log record = %v, want retries=2", name, r)
		}
	}
}

func TestRetriesStopAtTheLimitAndPassTheLastFailureOn(t *testing.T) {
	u := failingFirst(t, 100, status(http.StatusBadGateway))
	h, _ := retryProxy(u, 2)

	rec := post(t, h, "/v1/chat/completions", chatBody)

	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d %q, want upstream's 502", rec.Code, rec.Body.String())
	}
	if n := len(u.received()); n != 3 {
		t.Fatalf("upstream got %d requests, want the first and two retries", n)
	}
}

func TestFailuresThatARetryCannotFixAreNotRetried(t *testing.T) {
	for name, fail := range map[string]func(http.ResponseWriter, *http.Request){
		"400":                     status(http.StatusBadRequest),
		"429":                     status(http.StatusTooManyRequests),
		"x-should-retry false":    status(http.StatusServiceUnavailable, "x-should-retry", "false"),
		"a long Retry-After":      status(http.StatusServiceUnavailable, "Retry-After", "60"),
		"a Retry-After as a date": status(http.StatusServiceUnavailable, "Retry-After", "Wed, 21 Oct 2037 07:28:00 GMT"),
	} {
		u := failingFirst(t, 1, fail)
		h, _ := retryProxy(u, 2)

		rec := post(t, h, "/v1/chat/completions", chatBody)

		if rec.Code == http.StatusOK {
			t.Errorf("%s: status 200, want the failure passed on", name)
		}
		if n := len(u.received()); n != 1 {
			t.Errorf("%s: upstream got %d requests, want 1", name, n)
		}
	}
}

func TestAShortRetryAfterIsWaitedForAndRetried(t *testing.T) {
	u := failingFirst(t, 1, status(http.StatusServiceUnavailable, "Retry-After", "0"))
	h, _ := retryProxy(u, 2)

	rec := post(t, h, "/v1/chat/completions", chatBody)

	if rec.Code != http.StatusOK || len(u.received()) != 2 {
		t.Fatalf("status = %d after %d requests, want 200 after one retry", rec.Code, len(u.received()))
	}
}

func TestAnIdleTimeoutIsNotRetried(t *testing.T) {
	u := stallingUpstream(t)
	h, _ := retryProxy(u, 2)

	rec := post(t, h, "/v1/chat/completions", chatBody)

	assertUpstreamTimeout(t, rec)
	if n := len(u.received()); n != 1 {
		t.Fatalf("upstream got %d requests, want 1", n)
	}
}

func TestZeroRetriesTurnsRetryingOff(t *testing.T) {
	u := failingFirst(t, 1, status(http.StatusServiceUnavailable))
	h, logs := retryProxy(u, 0)

	rec := post(t, h, "/v1/chat/completions", chatBody)

	if rec.Code != http.StatusServiceUnavailable || len(u.received()) != 1 {
		t.Fatalf("status = %d after %d requests, want upstream's 503 after one", rec.Code, len(u.received()))
	}
	if r := oneRequestRecord(t, logs); r["retries"] != nil {
		t.Fatalf("log record = %v, want no retries attribute", r)
	}
}

func TestTheModelCatalogIsRetriedToo(t *testing.T) {
	var seen atomic.Int32
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if seen.Add(1) == 1 {
			status(http.StatusServiceUnavailable)(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"models":[]}`))
	})
	h, _ := retryProxy(u, 2)

	rec := get(t, h, "/v1/models")

	if rec.Code != http.StatusOK || len(u.received()) != 2 {
		t.Fatalf("status = %d after %d requests, want 200 after one retry", rec.Code, len(u.received()))
	}
}
