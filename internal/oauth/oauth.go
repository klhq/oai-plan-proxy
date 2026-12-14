// Package oauth runs the Sign in with ChatGPT authorization code flow.
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"
)

// Scope is the scope list for ChatGPT plan usage.
const Scope = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"

// DynamicClientID is the client_id of a first sign-in. The callback returns
// the issued client ID that replaces it.
const DynamicClientID = "dynamic_agent_client"

// CallbackPath is the loopback callback path the authorization server
// redirects to.
const CallbackPath = "/auth/callback"

// Endpoints locates the authorization server and the API the tokens are for.
type Endpoints struct {
	AuthorizeURL string
	TokenURL     string
	Issuer       string
	Resource     string
	// DiscoveryURL is the OpenID Connect discovery document. Logout reads
	// the revocation endpoint from it.
	DiscoveryURL string
	// ClientID is a fixed public client. Empty means the client is
	// registered dynamically on the first sign-in.
	ClientID string
	// Scope overrides the requested scope. Empty means Scope.
	Scope string
	// RedirectHost is the host in the redirect URI. Empty means 127.0.0.1.
	RedirectHost string
	// AuthorizeParams are added to the authorization URL.
	AuthorizeParams map[string]string
	// DeviceCodeURL, DeviceTokenURL, DeviceVerifyURL and
	// DeviceRedirectURI locate the device sign-in. Empty means the client
	// has none.
	DeviceCodeURL     string
	DeviceTokenURL    string
	DeviceVerifyURL   string
	DeviceRedirectURI string
}

// OpenAI holds the production endpoints from the Sign in with ChatGPT docs.
// The issuer value is inferred from the authorization host and still needs
// confirmation against a live id_token.
var OpenAI = Endpoints{
	AuthorizeURL: "https://auth.openai.com/api/accounts/authorize",
	TokenURL:     "https://auth.openai.com/api/accounts/oauth/token",
	Issuer:       "https://auth.openai.com",
	Resource:     "https://api.openai.com/v1",
	DiscoveryURL: "https://auth.openai.com/.well-known/openid-configuration",
}

// CodexClientID is the Codex CLI's public OAuth client.
const CodexClientID = "app_EMoamEEZ73f0CkXaXp7hrann"

// Codex holds the endpoints and client of the Codex CLI's sign-in. OpenAI
// does not offer this client to other tools.
var Codex = Endpoints{
	AuthorizeURL: "https://auth.openai.com/oauth/authorize",
	TokenURL:     "https://auth.openai.com/oauth/token",
	Issuer:       "https://auth.openai.com",
	ClientID:     CodexClientID,
	Scope:        "openid profile email offline_access",
	RedirectHost: "localhost",
	AuthorizeParams: map[string]string{
		"id_token_add_organizations": "true",
		"codex_cli_simplified_flow":  "true",
		"originator":                 "oai-plan-proxy",
	},
	DeviceCodeURL:     "https://auth.openai.com/api/accounts/deviceauth/usercode",
	DeviceTokenURL:    "https://auth.openai.com/api/accounts/deviceauth/token",
	DeviceVerifyURL:   "https://auth.openai.com/codex/device",
	DeviceRedirectURI: "https://auth.openai.com/deviceauth/callback",
}

// Params describes one sign-in attempt.
type Params struct {
	// ClientID is the issued client ID from an earlier sign-in. Leave it
	// empty for a first, dynamic registration.
	ClientID  string
	HostID    string
	AgentName string
	Port      int
	// Now returns the current time. Nil means time.Now.
	Now func() time.Time
}

// Flow is one sign-in attempt and its one-time secrets.
type Flow struct {
	// URL is the authorization URL the user opens in a browser.
	URL string

	ep          Endpoints
	clientID    string
	now         func() time.Time
	verifier    string
	state       string
	nonce       string
	redirectURI string
}

// NewFlow prepares a sign-in attempt with fresh PKCE, state and nonce values.
func NewFlow(ep Endpoints, p Params) (*Flow, error) {
	verifier, err := randomString()
	if err != nil {
		return nil, err
	}
	state, err := randomString()
	if err != nil {
		return nil, err
	}
	nonce, err := randomString()
	if err != nil {
		return nil, err
	}
	now := p.Now
	if now == nil {
		now = time.Now
	}
	redirectHost := ep.RedirectHost
	if redirectHost == "" {
		redirectHost = "127.0.0.1"
	}
	f := &Flow{
		ep:          ep,
		clientID:    p.ClientID,
		now:         now,
		verifier:    verifier,
		state:       state,
		nonce:       nonce,
		redirectURI: fmt.Sprintf("http://%s:%d%s", redirectHost, p.Port, CallbackPath),
	}
	scope := ep.Scope
	if scope == "" {
		scope = Scope
	}

	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type":         {"code"},
		"redirect_uri":          {f.redirectURI},
		"scope":                 {scope},
		"state":                 {state},
		"code_challenge":        {base64.RawURLEncoding.EncodeToString(sum[:])},
		"code_challenge_method": {"S256"},
	}
	for k, v := range ep.AuthorizeParams {
		q.Set(k, v)
	}
	switch {
	case ep.ClientID != "":
		// A fixed client sends no nonce and no resource, as its own
		// tool does; Exchange skips the nonce check for it.
		f.clientID = ep.ClientID
		f.nonce = ""
		q.Set("client_id", ep.ClientID)
	case p.ClientID == "":
		q.Set("client_id", DynamicClientID)
		q.Set("agent_name_hint", p.AgentName)
	default:
		q.Set("client_id", p.ClientID)
	}
	if ep.ClientID == "" {
		q.Set("ext_agent_host_id", p.HostID)
		q.Set("resource", ep.Resource)
		q.Set("nonce", nonce)
	}
	f.URL = ep.AuthorizeURL + "?" + q.Encode()
	return f, nil
}

// Result is a completed sign-in.
type Result struct {
	ClientID     string
	AccessToken  string
	RefreshToken string
	IDToken      string
	ExpiresAt    time.Time
	Subject      string
	Email        string
	// AccountID is the ChatGPT account from the access token. Only a
	// fixed-client sign-in reads it.
	AccountID string
}

// Exchange validates the callback query and trades its code for tokens.
func (f *Flow) Exchange(ctx context.Context, callback url.Values, client *http.Client) (Result, error) {
	if err := f.checkState(callback); err != nil {
		return Result{}, err
	}
	if oauthErr := callback.Get("error"); oauthErr != "" {
		return Result{}, fmt.Errorf("sign-in was not completed: %s", oauthErr)
	}
	clientID := f.clientID
	if clientID == "" {
		clientID = callback.Get("client_id")
		if clientID == "" || clientID == DynamicClientID {
			return Result{}, errors.New("registration incomplete: the sign-in callback carried no issued client_id")
		}
	}

	return exchangeCode(ctx, client, f.ep, clientID, callback.Get("code"), f.verifier, f.redirectURI, f.nonce, f.now())
}

// exchangeCode trades an authorization code for tokens and checks the
// id_token. A fixed-client sign-in also reads the ChatGPT account from the
// access token.
func exchangeCode(ctx context.Context, client *http.Client, ep Endpoints, clientID, code, verifier, redirectURI, nonce string, now time.Time) (Result, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {clientID},
		"code":          {code},
		"code_verifier": {verifier},
		"redirect_uri":  {redirectURI},
	}
	if ep.Resource != "" {
		form.Set("resource", ep.Resource)
	}
	tok, err := postToken(ctx, client, ep.TokenURL, form)
	if err != nil {
		return Result{}, err
	}
	claims, err := parseIDToken(tok.IDToken)
	if err != nil {
		return Result{}, err
	}
	if err := checkClaims(claims, ep.Issuer, clientID, nonce, now); err != nil {
		return Result{}, err
	}
	var accountID string
	if ep.ClientID != "" {
		if accountID, err = AccountID(tok.AccessToken); err != nil {
			return Result{}, err
		}
	}
	return Result{
		AccountID:    accountID,
		ClientID:     clientID,
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		IDToken:      tok.IDToken,
		ExpiresAt:    now.Add(time.Duration(tok.ExpiresIn) * time.Second),
		Subject:      claims.Subject,
		Email:        claims.Email,
	}, nil
}

// checkClaims applies the id_token checks the sign-in docs require: issuer,
// audience against the issued client ID, expiry and nonce. A sign-in that
// sent no nonce expects none back.
func checkClaims(c idClaims, issuer, clientID, nonce string, now time.Time) error {
	if subtle.ConstantTimeCompare([]byte(c.Nonce), []byte(nonce)) != 1 {
		return errors.New("id_token nonce does not match this sign-in attempt")
	}
	if c.Issuer != issuer {
		return fmt.Errorf("id_token issuer %q is not %q", c.Issuer, issuer)
	}
	if !slices.Contains(c.Audience, clientID) {
		return fmt.Errorf("id_token audience %v does not include the issued client ID", []string(c.Audience))
	}
	if !now.Before(time.Unix(c.Expiry, 0)) {
		return errors.New("id_token has expired")
	}
	return nil
}

// randomString returns 32 random bytes as unpadded base64url, which is 43
// characters and valid as a PKCE verifier.
func randomString() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate random value: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// checkState rejects a callback that does not belong to this sign-in.
func (f *Flow) checkState(callback url.Values) error {
	if subtle.ConstantTimeCompare([]byte(callback.Get("state")), []byte(f.state)) != 1 {
		return errors.New("sign-in callback has an unexpected state; start the sign-in again")
	}
	return nil
}
