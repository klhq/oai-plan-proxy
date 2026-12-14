// Package auth holds the ChatGPT sign-in state and its OAuth tokens.
package auth

// State says whether the proxy holds a usable sign-in.
type State string

const (
	// StateMissing means no credentials are stored.
	StateMissing State = "missing"
	// StateValid means credentials exist and the last refresh did not fail
	// permanently.
	StateValid State = "valid"
	// StateDead means the refresh token was rejected and the operator must
	// sign in again.
	StateDead State = "dead"
)

// Backend names the upstream a sign-in is for.
type Backend string

const (
	// BackendOpenAI is the official Sign in with ChatGPT flow for
	// open-source tools, served from the OpenAI API.
	BackendOpenAI Backend = "openai"
	// BackendCodex is the Codex CLI's sign-in, served from the ChatGPT
	// Codex backend.
	BackendCodex Backend = "codex"
)

// Session is an access token together with the sign-in it belongs to, read
// as one snapshot so a request never pairs one sign-in's token with
// another's backend or account.
type Session struct {
	AccessToken string
	Backend     Backend
	// AccountID is the ChatGPT account on the codex backend.
	AccountID string
}
