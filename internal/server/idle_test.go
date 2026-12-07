package server_test

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/klhq/oai-plan-proxy/internal/auth"
	"github.com/klhq/oai-plan-proxy/internal/server"
)

// idleTimeout is short so a stalled upstream fails a test quickly.
const idleTimeout = 100 * time.Millisecond

// idleProxy builds the handler with a JSON logger and the idle timeout.
func idleProxy(u *fakeUpstream) (http.Handler, *logBuffer) {
	logs := &logBuffer{}
	return server.New(server.Options{
		Login:               fakeLogin{state: auth.StateValid},
		Tokens:              &fakeTokens{current: "access-1"},
		Upstream:            u.URL + "/v1",
		Client:              u.Client(),
		UpstreamIdleTimeout: idleTimeout,
		Logger:              slog.New(slog.NewJSONHandler(logs, nil)),
	}), logs
}

// stallingUpstream sends events, flushes them, then sends nothing more
// until the proxy gives up on the request. It fails the test if the proxy
// has not given up within a few seconds.
func stallingUpstream(t *testing.T, events ...string) *fakeUpstream {
	t.Helper()
	return newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		// The server notices that the proxy hung up only once the request
		// body is read.
		_, _ = io.Copy(io.Discard, r.Body)
		if len(events) > 0 {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, ev := range events {
				_, _ = io.WriteString(w, sse(ev))
			}
			w.(http.Flusher).Flush()
		}
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			t.Errorf("the proxy kept waiting on a stalled upstream")
		}
	})
}

func assertUpstreamTimeout(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("status = %d %q, want 504", rec.Code, rec.Body.String())
	}
	if _, _, code := openAIError(t, rec); code != "upstream_timeout" {
		t.Fatalf("code = %q, want upstream_timeout", code)
	}
}

func TestAnUpstreamThatNeverAnswersIsA504(t *testing.T) {
	h, _ := idleProxy(stallingUpstream(t))

	rec := post(t, h, "/v1/responses", `{"model":"gpt-5","input":"hi"}`)

	assertUpstreamTimeout(t, rec)
}

func TestAnUpstreamThatStallsBeforeOutputIsA504InEveryMode(t *testing.T) {
	for _, c := range []struct{ path, body string }{
		{"/v1/responses", `{"model":"gpt-5","input":"hi"}`},
		{"/v1/responses", `{"model":"gpt-5","input":"hi","stream":true}`},
		{"/v1/chat/completions", `{"model":"gpt-a","messages":[{"role":"user","content":"hi"}]}`},
		{"/v1/chat/completions", `{"model":"gpt-a","messages":[{"role":"user","content":"hi"}],"stream":true}`},
	} {
		h, _ := idleProxy(stallingUpstream(t, createdEvent))

		rec := post(t, h, c.path, c.body)

		assertUpstreamTimeout(t, rec)
	}
}

func TestAChatStreamThatStallsAfterOutputEndsWithATimeoutErrorAndNoDone(t *testing.T) {
	h, logs := idleProxy(stallingUpstream(t, createdEvent, helloDelta))

	rec := post(t, h, "/v1/chat/completions", `{"model":"gpt-a","messages":[{"role":"user","content":"hi"}],"stream":true}`)

	data := chatData(t, rec.Body.String())
	if last := data[len(data)-1]; !strings.Contains(last, `"code":"upstream_timeout"`) {
		t.Fatalf("last data = %q, want an error with code upstream_timeout", last)
	}
	if strings.Contains(rec.Body.String(), "[DONE]") {
		t.Fatalf("stream contains [DONE]; a stalled stream must not look complete")
	}
	rec2 := oneRequestRecord(t, logs)
	if rec2["error_code"] != "upstream_timeout" || rec2["stream_error"] != true || rec2["level"] != "WARN" {
		t.Fatalf("log record = %v, want a WARN stream_error with error_code upstream_timeout", rec2)
	}
}

func TestAResponsesStreamThatStallsAfterOutputIsLoggedAsATimeout(t *testing.T) {
	h, logs := idleProxy(stallingUpstream(t, evCreated, evDelta))

	rec := post(t, h, "/v1/responses", `{"model":"gpt-5","input":"hi","stream":true}`)

	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Hel") {
		t.Fatalf("response = %d %q, want 200 with the output sent so far", rec.Code, rec.Body.String())
	}
	if r := oneRequestRecord(t, logs); r["error_code"] != "upstream_timeout" || r["stream_error"] != true {
		t.Fatalf("log record = %v, want stream_error with error_code upstream_timeout", r)
	}
}

// The timeout is for silence between events, not for the whole answer.
func TestASlowStreamThatKeepsSendingRunsPastTheIdleTimeout(t *testing.T) {
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, ev := range []string{createdEvent, helloDelta, helloDelta, helloDelta, helloDelta, helloCompleted} {
			_, _ = io.WriteString(w, sse(ev))
			w.(http.Flusher).Flush()
			time.Sleep(idleTimeout / 2)
		}
	})
	h, _ := idleProxy(u)

	rec := post(t, h, "/v1/chat/completions", `{"model":"gpt-a","messages":[{"role":"user","content":"hi"}],"stream":true}`)

	if !strings.HasSuffix(strings.TrimSpace(rec.Body.String()), "data: [DONE]") {
		t.Fatalf("stream = %q, want it to finish with [DONE]", rec.Body.String())
	}
}

func TestAModelsCatalogThatNeverArrivesIsA504(t *testing.T) {
	h, _ := idleProxy(stallingUpstream(t))

	rec := get(t, h, "/v1/models")

	assertUpstreamTimeout(t, rec)
}
