package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/klhq/oai-plan-proxy/internal/tokens"
)

// maxRetryAfter is the longest Retry-After a retry waits for. A longer one
// goes to the caller, who can decide whether to wait.
const maxRetryAfter = 5 * time.Second

// retryWait reports whether an upstream attempt failed in a way a retry can
// fix, and how long to wait first at least. Only failures that reach the
// caller before any output are seen here, so a retry stays unseen.
func retryWait(ctx context.Context, resp *http.Response, err error) (time.Duration, bool) {
	if err != nil {
		// The caller hung up, upstream went quiet for the whole idle
		// timeout, or the sign-in is gone: another attempt cannot help.
		if ctx.Err() != nil || errors.Is(err, errUpstreamIdle) || errors.Is(err, tokens.ErrSignInDead) {
			return 0, false
		}
		return 0, true
	}
	switch resp.StatusCode {
	case http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
	default:
		return 0, false
	}
	if resp.Header.Get("x-should-retry") == "false" {
		return 0, false
	}
	v := resp.Header.Get("Retry-After")
	if v == "" {
		return 0, true
	}
	s, err := strconv.Atoi(v)
	if err != nil || s < 0 || time.Duration(s)*time.Second > maxRetryAfter {
		return 0, false
	}
	return time.Duration(s) * time.Second, true
}

// sendRetrying makes an upstream request through attempt, retrying a
// transient failure up to UpstreamRetries times. note counts the retries.
func (p *proxy) sendRetrying(ctx context.Context, note *requestNote, attempt func(context.Context) (*http.Response, error)) (*http.Response, error) {
	backoff := p.opts.RetryBackoff
	for tries := 0; ; tries++ {
		resp, err := attempt(ctx)
		if tries == p.opts.UpstreamRetries {
			return resp, err
		}
		least, ok := retryWait(ctx, resp, err)
		if !ok {
			return resp, err
		}
		if resp != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
			resp.Body.Close()
		}
		t := time.NewTimer(max(backoff, least))
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		case <-t.C:
		}
		note.retries++
		backoff *= 2
	}
}
