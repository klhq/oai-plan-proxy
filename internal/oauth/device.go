package oauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// DeviceOptions configures a device sign-in.
type DeviceOptions struct {
	Endpoints Endpoints
	Client    *http.Client
	// Out receives the verification URL and the code to enter.
	Out io.Writer
	// After waits like time.After. Nil means time.After.
	After func(time.Duration) <-chan time.Time
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
}

const (
	// deviceTimeout is how long a device code stays usable.
	deviceTimeout = 15 * time.Minute
	// minDeviceInterval is the shortest wait between polls.
	minDeviceInterval = time.Second
	// slowDownStep is added to the wait after a slow_down answer, as
	// RFC 8628 section 3.5 asks.
	slowDownStep = 5 * time.Second
)

// deviceCode is the device code endpoint's answer.
type deviceCode struct {
	DeviceAuthID string          `json:"device_auth_id"`
	UserCode     string          `json:"user_code"`
	Interval     json.RawMessage `json:"interval"`
}

// DeviceLogin runs one device sign-in: it prints a URL and a code for the
// operator to enter on any device, polls until they approve, and exchanges
// the authorization code it receives.
func DeviceLogin(ctx context.Context, opts DeviceOptions) (Result, error) {
	if opts.After == nil {
		opts.After = time.After
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	ep := opts.Endpoints
	var dc deviceCode
	if err := postJSON(ctx, opts.Client, ep.DeviceCodeURL, map[string]string{"client_id": ep.ClientID}, &dc); err != nil {
		return Result{}, fmt.Errorf("request a device code: %w", err)
	}
	interval, err := parseInterval(dc.Interval)
	if dc.DeviceAuthID == "" || dc.UserCode == "" || err != nil {
		return Result{}, errors.New("the device code answer lacks device_auth_id, user_code or a valid interval")
	}

	fmt.Fprintf(opts.Out, "On any device, open\n\n  %s\n\nand enter the code\n\n  %s\n\n", ep.DeviceVerifyURL, dc.UserCode)
	fmt.Fprintf(opts.Out, "Waiting for approval; the code expires in %d minutes.\n", int(deviceTimeout.Minutes()))

	deadline := opts.Now().Add(deviceTimeout)
	// The clock above may be a test's; this real timeout also bounds a
	// poll or exchange that stalls.
	pollCtx, cancel := context.WithTimeout(ctx, deviceTimeout)
	defer cancel()
	poll := map[string]string{"device_auth_id": dc.DeviceAuthID, "user_code": dc.UserCode}
	for {
		remaining := deadline.Sub(opts.Now())
		if remaining <= 0 {
			break
		}
		select {
		case <-ctx.Done():
			return Result{}, fmt.Errorf("sign-in cancelled: %w", ctx.Err())
		case <-opts.After(min(interval, remaining)):
		}
		if !opts.Now().Before(deadline) {
			break
		}
		code, verifier, outcome, err := pollDevice(pollCtx, opts.Client, ep.DeviceTokenURL, poll)
		switch outcome {
		case pollApproved:
			return exchangeCode(pollCtx, opts.Client, ep, ep.ClientID, code, verifier, ep.DeviceRedirectURI, "", opts.Now())
		case pollSlowDown:
			interval += slowDownStep
		case pollFailed:
			if ctx.Err() != nil {
				return Result{}, fmt.Errorf("sign-in cancelled: %w", ctx.Err())
			}
			return Result{}, err
		}
	}
	return Result{}, errors.New("the device code expired before it was approved; run login again")
}

// parseInterval reads the poll interval, which comes as a number or a
// numeric string, and raises it to minDeviceInterval.
func parseInterval(raw json.RawMessage) (time.Duration, error) {
	s := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	secs, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || secs < 0 {
		return 0, fmt.Errorf("interval %s is not a number of seconds", raw)
	}
	return max(time.Duration(secs*float64(time.Second)), minDeviceInterval), nil
}

type pollOutcome int

const (
	pollPending pollOutcome = iota
	pollSlowDown
	pollApproved
	pollFailed
)

// pollDevice asks once whether the operator has approved the code.
func pollDevice(ctx context.Context, client *http.Client, url string, body map[string]string) (code, verifier string, outcome pollOutcome, err error) {
	resp, err := sendJSON(ctx, client, url, body)
	if err != nil {
		return "", "", pollFailed, fmt.Errorf("poll for approval: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenResponse))
	if err != nil {
		return "", "", pollFailed, fmt.Errorf("read the approval answer: %w", err)
	}
	if resp.StatusCode == http.StatusOK {
		var ok struct {
			Code     string `json:"authorization_code"`
			Verifier string `json:"code_verifier"`
		}
		if json.Unmarshal(b, &ok) != nil || ok.Code == "" || ok.Verifier == "" {
			return "", "", pollFailed, errors.New("the approval answer lacks authorization_code or code_verifier")
		}
		return ok.Code, ok.Verifier, pollApproved, nil
	}
	// An error code wins over the status, so a slow_down sent with a 403
	// is not taken for a bare pending answer.
	switch errorCode(b) {
	case "deviceauth_authorization_pending":
		return "", "", pollPending, nil
	case "slow_down":
		return "", "", pollSlowDown, nil
	}
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
		return "", "", pollPending, nil
	}
	return "", "", pollFailed, fmt.Errorf("device sign-in failed: the server answered %d", resp.StatusCode)
}

// errorCode reads an error code given as "error": "code" or
// "error": {"code": "code"}.
func errorCode(b []byte) string {
	var e struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(b, &e) != nil {
		return ""
	}
	var s string
	if json.Unmarshal(e.Error, &s) == nil {
		return s
	}
	var obj struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(e.Error, &obj)
	return obj.Code
}

func sendJSON(ctx context.Context, client *http.Client, url string, body any) (*http.Response, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	return client.Do(req)
}

// postJSON posts body and decodes a 200 answer into out.
func postJSON(ctx context.Context, client *http.Client, url string, body, out any) error {
	resp, err := sendJSON(ctx, client, url, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the server answered %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxTokenResponse)).Decode(out)
}
