package oauth_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klhq/oai-plan-proxy/internal/oauth"
)

// deviceServer fakes the Codex device endpoints and token endpoint. The
// token poll answers with poll, in order, then with the authorization code.
type deviceServer struct {
	*httptest.Server
	polls     atomic.Int32
	userCode  map[string]any
	pollBody  map[string]any
	tokenForm url.Values
}

func newDeviceServer(t *testing.T, interval any, poll []func(http.ResponseWriter)) *deviceServer {
	t.Helper()
	d := &deviceServer{}
	tokens := codexTokens(t, "account-1", &d.tokenForm)
	d.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/accounts/deviceauth/usercode":
			_ = json.NewDecoder(r.Body).Decode(&d.userCode)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"device_auth_id": "dev-1", "user_code": "ABCD-1234", "interval": interval})
		case "/api/accounts/deviceauth/token":
			_ = json.NewDecoder(r.Body).Decode(&d.pollBody)
			n := int(d.polls.Add(1))
			if n <= len(poll) {
				poll[n-1](w)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"authorization_code": "code-1", "code_verifier": "verifier-1"})
		case "/oauth/token":
			tokens(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(d.Close)
	return d
}

func (d *deviceServer) endpoints() oauth.Endpoints {
	ep := oauth.Codex
	ep.TokenURL = d.URL + "/oauth/token"
	ep.DeviceCodeURL = d.URL + "/api/accounts/deviceauth/usercode"
	ep.DeviceTokenURL = d.URL + "/api/accounts/deviceauth/token"
	return ep
}

func status(code int) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { w.WriteHeader(code) }
}

// noWait records the waits a device login asks for and returns at once.
type noWait struct{ waits []time.Duration }

func (n *noWait) after(d time.Duration) <-chan time.Time {
	n.waits = append(n.waits, d)
	c := make(chan time.Time, 1)
	c <- fixedNow
	return c
}

func TestDeviceLoginPollsUntilApprovedAndExchangesTheCode(t *testing.T) {
	d := newDeviceServer(t, "5", []func(http.ResponseWriter){status(http.StatusForbidden), status(http.StatusNotFound)})
	var out bytes.Buffer
	wait := &noWait{}

	res, err := oauth.DeviceLogin(context.Background(), oauth.DeviceOptions{
		Endpoints: d.endpoints(), Client: d.Client(), Out: &out,
		After: wait.after, Now: func() time.Time { return fixedNow },
	})

	if err != nil {
		t.Fatal(err)
	}
	if res.AccountID != "account-1" || res.RefreshToken != "refresh-1" || res.ClientID != oauth.CodexClientID {
		t.Errorf("result = account %q, refresh %q, client %q", res.AccountID, res.RefreshToken, res.ClientID)
	}
	if !strings.Contains(out.String(), "https://auth.openai.com/codex/device") || !strings.Contains(out.String(), "ABCD-1234") {
		t.Errorf("output lacks the verification URL or the code:\n%s", out.String())
	}
	if d.userCode["client_id"] != oauth.CodexClientID || d.pollBody["device_auth_id"] != "dev-1" || d.pollBody["user_code"] != "ABCD-1234" {
		t.Errorf("usercode body %v, poll body %v", d.userCode, d.pollBody)
	}
	if d.polls.Load() != 3 {
		t.Errorf("polls = %d, want 3", d.polls.Load())
	}
	f := d.tokenForm
	if f.Get("code") != "code-1" || f.Get("code_verifier") != "verifier-1" ||
		f.Get("redirect_uri") != "https://auth.openai.com/deviceauth/callback" || f.Get("client_id") != oauth.CodexClientID {
		t.Errorf("exchange form = %v", f)
	}
	for _, w := range wait.waits {
		if w != 5*time.Second {
			t.Errorf("waited %v between polls, want 5s", w)
		}
	}
}

func TestDeviceLoginWaitsFiveSecondsLongerAfterSlowDown(t *testing.T) {
	slowDown := func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"slow_down"}}`))
	}
	d := newDeviceServer(t, 2, []func(http.ResponseWriter){slowDown})
	wait := &noWait{}

	_, err := oauth.DeviceLogin(context.Background(), oauth.DeviceOptions{
		Endpoints: d.endpoints(), Client: d.Client(), Out: &bytes.Buffer{},
		After: wait.after, Now: func() time.Time { return fixedNow },
	})

	if err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{2 * time.Second, 7 * time.Second}
	if len(wait.waits) != 2 || wait.waits[0] != want[0] || wait.waits[1] != want[1] {
		t.Fatalf("waits = %v, want %v", wait.waits, want)
	}
}

func TestDeviceLoginStopsOnAnUnexpectedAnswer(t *testing.T) {
	d := newDeviceServer(t, 1, []func(http.ResponseWriter){status(http.StatusInternalServerError)})

	_, err := oauth.DeviceLogin(context.Background(), oauth.DeviceOptions{
		Endpoints: d.endpoints(), Client: d.Client(), Out: &bytes.Buffer{},
		After: (&noWait{}).after, Now: func() time.Time { return fixedNow },
	})

	if err == nil || !strings.Contains(err.Error(), "500") || d.polls.Load() != 1 {
		t.Fatalf("err = %v after %d polls, want a failure naming 500 after one poll", err, d.polls.Load())
	}
}

func TestDeviceLoginGivesUpWhenTheCodeExpires(t *testing.T) {
	pending := make([]func(http.ResponseWriter), 100)
	for i := range pending {
		pending[i] = status(http.StatusForbidden)
	}
	d := newDeviceServer(t, 60, pending)
	now := fixedNow
	clock := func() time.Time { return now }
	after := func(w time.Duration) <-chan time.Time {
		now = now.Add(w)
		c := make(chan time.Time, 1)
		c <- now
		return c
	}

	_, err := oauth.DeviceLogin(context.Background(), oauth.DeviceOptions{
		Endpoints: d.endpoints(), Client: d.Client(), Out: &bytes.Buffer{}, After: after, Now: clock,
	})

	if err == nil || !strings.Contains(err.Error(), "expired") || d.polls.Load() != 14 {
		t.Fatalf("err = %v after %d polls, want expiry after 14 one-minute polls, none at the expiry itself", err, d.polls.Load())
	}
}

func errorAnswer(status int, code string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":{"code":"` + code + `"}}`))
	}
}

func TestDeviceLoginKeepsPollingWhileAuthorizationIsPending(t *testing.T) {
	d := newDeviceServer(t, 1, []func(http.ResponseWriter){errorAnswer(http.StatusBadRequest, "deviceauth_authorization_pending")})

	_, err := oauth.DeviceLogin(context.Background(), oauth.DeviceOptions{
		Endpoints: d.endpoints(), Client: d.Client(), Out: &bytes.Buffer{},
		After: (&noWait{}).after, Now: func() time.Time { return fixedNow },
	})

	if err != nil || d.polls.Load() != 2 {
		t.Fatalf("err = %v after %d polls, want approval on the second poll", err, d.polls.Load())
	}
}

func TestDeviceLoginReadsSlowDownEvenOnA403(t *testing.T) {
	d := newDeviceServer(t, 2, []func(http.ResponseWriter){errorAnswer(http.StatusForbidden, "slow_down")})
	wait := &noWait{}

	_, err := oauth.DeviceLogin(context.Background(), oauth.DeviceOptions{
		Endpoints: d.endpoints(), Client: d.Client(), Out: &bytes.Buffer{},
		After: wait.after, Now: func() time.Time { return fixedNow },
	})

	if err != nil || len(wait.waits) != 2 || wait.waits[1] != 7*time.Second {
		t.Fatalf("err = %v, waits = %v; want the second wait 5s longer", err, wait.waits)
	}
}

func TestDeviceLoginNeverWaitsPastTheCodesExpiry(t *testing.T) {
	d := newDeviceServer(t, 600, []func(http.ResponseWriter){status(http.StatusForbidden), status(http.StatusForbidden)})
	now := fixedNow
	wait := &noWait{}
	after := func(w time.Duration) <-chan time.Time {
		now = now.Add(w)
		return wait.after(w)
	}

	_, err := oauth.DeviceLogin(context.Background(), oauth.DeviceOptions{
		Endpoints: d.endpoints(), Client: d.Client(), Out: &bytes.Buffer{},
		After: after, Now: func() time.Time { return now },
	})

	if err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("err = %v, want expiry", err)
	}
	var total time.Duration
	for _, w := range wait.waits {
		total += w
	}
	if total > 15*time.Minute || d.polls.Load() != 1 {
		t.Fatalf("waited %v over %d polls, want at most 15m and no poll after expiry", total, d.polls.Load())
	}
}

func TestCancellingADeviceLoginStopsItWithoutAnotherPoll(t *testing.T) {
	d := newDeviceServer(t, 1, []func(http.ResponseWriter){status(http.StatusForbidden)})
	ctx, cancel := context.WithCancel(context.Background())
	never := func(time.Duration) <-chan time.Time { cancel(); return make(chan time.Time) }

	_, err := oauth.DeviceLogin(ctx, oauth.DeviceOptions{
		Endpoints: d.endpoints(), Client: d.Client(), Out: &bytes.Buffer{},
		After: never, Now: func() time.Time { return fixedNow },
	})

	if err == nil || !strings.Contains(err.Error(), "cancelled") || d.polls.Load() != 0 {
		t.Fatalf("err = %v after %d polls, want cancelled before any poll", err, d.polls.Load())
	}
}

func TestDeviceLoginStopsOnACutOffPollAnswer(t *testing.T) {
	cutOff := func(w http.ResponseWriter) {
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":`))
	}
	d := newDeviceServer(t, 1, []func(http.ResponseWriter){cutOff})

	_, err := oauth.DeviceLogin(context.Background(), oauth.DeviceOptions{
		Endpoints: d.endpoints(), Client: d.Client(), Out: &bytes.Buffer{},
		After: (&noWait{}).after, Now: func() time.Time { return fixedNow },
	})

	if err == nil || d.polls.Load() != 1 {
		t.Fatalf("err = %v after %d polls, want a failure on the cut-off answer", err, d.polls.Load())
	}
}
