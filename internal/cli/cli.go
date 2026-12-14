// Package cli dispatches the oai-plan-proxy subcommands.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"runtime/debug"
	"time"

	"github.com/klhq/oai-plan-proxy/internal/auth"
	"github.com/klhq/oai-plan-proxy/internal/config"
	"github.com/klhq/oai-plan-proxy/internal/oauth"
	"github.com/klhq/oai-plan-proxy/internal/server"
	"github.com/klhq/oai-plan-proxy/internal/store"
	"github.com/klhq/oai-plan-proxy/internal/tokens"
)

// Env carries the process environment so tests can replace it.
type Env struct {
	Stdin         io.Reader
	Stdout        io.Writer
	Stderr        io.Writer
	Getenv        func(string) string
	UserConfigDir func() (string, error)
	// OAuth overrides the OpenAI endpoints. Tests point it at fakes.
	OAuth oauth.Endpoints
	// CodexOAuth overrides the Codex sign-in endpoints. Tests point it at
	// fakes.
	CodexOAuth oauth.Endpoints
	// HTTPClient is used for OAuth requests. Nil means a default client.
	HTTPClient *http.Client
	// Upstream overrides the API base URL. Tests point it at a fake.
	Upstream string
	// CodexUpstream overrides the Codex backend base URL. Tests point it at
	// a fake.
	CodexUpstream string
	// Version and Commit are stamped into release builds with -ldflags.
	Version string
	Commit  string
	// BuildInfo reads the Go build information. Nil means debug.ReadBuildInfo.
	BuildInfo func() (*debug.BuildInfo, bool)
}

const usage = `usage: oai-plan-proxy <command> [flags]

commands:
  login    sign in with ChatGPT through a browser: login [--codex [--device]] [--port n]
  serve    run the HTTP proxy: serve [--strict]
  status   show the stored sign-in
  logout   revoke the sign-in and delete the stored credentials
  export   move the sign-in to a file or standard output: export <file|->
  import   install exported credentials: import [--force] <file|->
  healthcheck  exit 0 when the running proxy's /healthz answers 200
  version  print the version and build details
`

// retryBackoff is the wait before serve's first retry of a transient
// upstream failure. Each next retry waits twice as long.
const retryBackoff = 500 * time.Millisecond

// shutdownTimeout bounds how long serve waits for in-flight requests.
const shutdownTimeout = 10 * time.Second

// Run executes the command named by args[0] and returns the exit code.
func Run(ctx context.Context, args []string, env Env) int {
	if len(args) == 0 {
		fmt.Fprint(env.Stderr, usage)
		return 2
	}
	switch args[0] {
	case "serve":
		return runServe(ctx, args[1:], env)
	case "status":
		return runStatus(env)
	case "login":
		return runLogin(ctx, args[1:], env)
	case "logout":
		return runLogout(ctx, env)
	case "export":
		return runExport(ctx, args[1:], env)
	case "import":
		return runImport(ctx, args[1:], env)
	case "healthcheck":
		return runHealthcheck(ctx, env)
	case "version", "--version":
		return runVersion(env)
	default:
		fmt.Fprintf(env.Stderr, "unknown command %q\n\n%s", args[0], usage)
		return 2
	}
}

func openStore(env Env) (*store.Store, error) {
	cfg, err := config.Load(env.Getenv, env.UserConfigDir)
	if err != nil {
		return nil, err
	}
	return store.Open(cfg.DataDir)
}

// agentName is the agent_name_hint shown on the consent screen.
const agentName = "oai-plan-proxy"

func (env Env) endpoints() oauth.Endpoints {
	if env.OAuth.AuthorizeURL != "" {
		return env.OAuth
	}
	return oauth.OpenAI
}

// codexUpstream is the Codex backend's base URL.
const codexUpstream = "https://chatgpt.com/backend-api/codex"

func (env Env) codexUpstream() string {
	if env.CodexUpstream != "" {
		return env.CodexUpstream
	}
	return codexUpstream
}

// storedAccount reads the stored sign-in's backend and ChatGPT account. With
// no stored sign-in it reports the openai backend.
func storedAccount(st *store.Store) (auth.Backend, string) {
	c, err := st.Load()
	if err != nil {
		return auth.BackendOpenAI, ""
	}
	return c.Backend, c.AccountID
}

func (env Env) codexEndpoints() oauth.Endpoints {
	if env.CodexOAuth.AuthorizeURL != "" {
		return env.CodexOAuth
	}
	return oauth.Codex
}

func (env Env) httpClient() *http.Client {
	if env.HTTPClient != nil {
		return env.HTTPClient
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (env Env) upstream() string {
	if env.Upstream != "" {
		return env.Upstream
	}
	return oauth.OpenAI.Resource
}

// runLogin signs in through the browser and stores the result.
func runLogin(ctx context.Context, args []string, env Env) int {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	port := fs.Int("port", 1455, "loopback callback port")
	codex := fs.Bool("codex", false, "sign in with the Codex CLI's client and serve from the Codex backend")
	device := fs.Bool("device", false, "with --codex: sign in by entering a code on any device, without a callback")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *device && !*codex {
		fmt.Fprintln(env.Stderr, "--device needs --codex: the official sign-in has no device flow")
		return 2
	}
	st, err := openStore(env)
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	backend := auth.BackendOpenAI
	ep := env.endpoints()
	params := oauth.Params{AgentName: agentName, Port: *port}
	if *codex {
		backend = auth.BackendCodex
		ep = env.codexEndpoints()
	} else {
		if params.HostID, err = st.HostID(); err != nil {
			fmt.Fprintln(env.Stderr, err)
			return 1
		}
		// A stored client ID, even from a dead sign-in, makes this a
		// returning sign-in instead of a new registration. A Codex
		// sign-in's client is not one this flow issued.
		if prev, err := st.Load(); err == nil && prev.Backend == auth.BackendOpenAI {
			params.ClientID = prev.ClientID
		}
	}

	var res oauth.Result
	if *device {
		res, err = oauth.DeviceLogin(ctx, oauth.DeviceOptions{Endpoints: ep, Client: env.httpClient(), Out: env.Stdout})
	} else {
		res, err = oauth.Login(ctx, oauth.LoginOptions{
			Endpoints: ep,
			Params:    params,
			Out:       env.Stdout,
			Client:    env.httpClient(),
			In:        env.Stdin,
			Err:       env.Stderr,
		})
	}
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}

	unlock, err := st.Lock(ctx)
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	defer unlock()
	if err := st.Save(store.Credentials{
		ClientID:     res.ClientID,
		AccessToken:  res.AccessToken,
		RefreshToken: res.RefreshToken,
		IDToken:      res.IDToken,
		ExpiresAt:    res.ExpiresAt,
		Email:        res.Email,
		Backend:      backend,
		AccountID:    res.AccountID,
	}); err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	fmt.Fprintf(env.Stdout, "Signed in as %s (client %s).\n", res.Email, res.ClientID)
	return 0
}

// runLogout revokes the refresh token and deletes the stored credentials.
// The host id stays.
func runLogout(ctx context.Context, env Env) int {
	st, err := openStore(env)
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	// The lock keeps a running serve from rotating the refresh token while
	// it is being revoked.
	unlock, err := st.Lock(ctx)
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	defer unlock()
	c, err := st.Load()
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	if c.Backend == auth.BackendCodex {
		// The Codex client offers other tools no documented revocation.
		if err := st.Delete(); err != nil {
			fmt.Fprintln(env.Stderr, err)
			return 1
		}
		fmt.Fprintln(env.Stdout, "Signed out. The Codex sign-in was deleted here but not revoked; it ends when its refresh token expires or another sign-in replaces it.")
		return 0
	}
	// A dead sign-in has no refresh token left to revoke.
	if c.RefreshToken != "" {
		if err := oauth.Revoke(ctx, env.httpClient(), env.endpoints(), c.ClientID, c.RefreshToken); err != nil {
			fmt.Fprintf(env.Stderr, "%v\nthe credentials were kept; run logout again\n", err)
			return 1
		}
	}
	if err := st.Delete(); err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	fmt.Fprintln(env.Stdout, "Signed out.")
	return 0
}

// runExport moves the stored sign-in to a file another host can import.
// It deletes the local credentials once the file is written, without
// revoking them: the refresh token rotates on every use, so two hosts
// holding it would end up invalidating each other. The host ID stays.
func runExport(ctx context.Context, args []string, env Env) int {
	if len(args) != 1 {
		fmt.Fprintln(env.Stderr, "usage: oai-plan-proxy export <file|->")
		return 2
	}
	st, err := openStore(env)
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	// Hold the lock so a serve on this data directory cannot refresh, and
	// rotate the token, between the read and the delete.
	unlock, err := st.Lock(ctx)
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	defer unlock()
	c, err := st.Load()
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	// With "-" the sign-in goes to standard output for a pipe such as
	// `export - | ssh host oai-plan-proxy import -`, and the messages go to
	// standard error so they cannot mix with it.
	dest := args[0]
	if dest == "-" {
		dest = "standard output"
		err = writeJSON(env.Stdout, c)
	} else {
		err = writePrivateJSON(dest, c)
	}
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	if err := st.Delete(); err != nil {
		fmt.Fprintf(env.Stderr, "%v\nthe sign-in went to %s and is still on this host; delete one copy\n", err, dest)
		return 1
	}
	if args[0] == "-" {
		fmt.Fprintln(env.Stderr, "Moved the sign-in to standard output; this host no longer holds it. If the import fails, sign in again.")
	} else {
		fmt.Fprintf(env.Stdout, "Moved the sign-in to %s; this host no longer holds it. The file holds live tokens: copy it over SSH, import it, and delete it.\n", dest)
	}
	return 0
}

// writeJSON writes v to w as indented JSON with a final newline.
func writeJSON(w io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("encode credentials: %w", err)
	}
	if _, err := w.Write(append(b, '\n')); err != nil {
		return fmt.Errorf("write credentials: %w", err)
	}
	return nil
}

// writePrivateJSON writes v to path readable by the owner only. Chmod covers
// a file that already existed with wider permissions.
func writePrivateJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return fmt.Errorf("encode credentials: %w", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create export file: %w", err)
	}
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return fmt.Errorf("restrict export file: %w", err)
	}
	if _, err := f.Write(append(b, '\n')); err != nil {
		f.Close()
		return fmt.Errorf("write export file: %w", err)
	}
	return f.Close()
}

// runImport installs credentials exported on another host.
func runImport(ctx context.Context, args []string, env Env) int {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	force := fs.Bool("force", false, "replace credentials that are already stored")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(env.Stderr, "usage: oai-plan-proxy import [--force] <file|->")
		return 2
	}
	file := fs.Arg(0)
	var b []byte
	var err error
	if file == "-" {
		file = "standard input"
		b, err = io.ReadAll(io.LimitReader(env.Stdin, 1<<20))
	} else {
		b, err = os.ReadFile(file)
	}
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	var c store.Credentials
	if err := json.Unmarshal(b, &c); err != nil {
		fmt.Fprintf(env.Stderr, "parse %s: %v\n", file, err)
		return 1
	}
	if c.ClientID == "" || c.RefreshToken == "" {
		fmt.Fprintf(env.Stderr, "%s holds no usable sign-in; create it with `oai-plan-proxy export`\n", file)
		return 1
	}
	st, err := openStore(env)
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	unlock, err := st.Lock(ctx)
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	defer unlock()
	if _, err := st.Load(); !*force && !errors.Is(err, store.ErrNoCredentials) {
		fmt.Fprintln(env.Stderr, "credentials are already stored; pass --force to replace them")
		return 1
	}
	if err := st.Save(c); err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	fmt.Fprintf(env.Stdout, "Imported the sign-in for %s (client %s).\n", c.Email, c.ClientID)
	return 0
}

// runStatus prints the stored sign-in. It never prints a token.
func runStatus(env Env) int {
	st, err := openStore(env)
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	c, err := st.Load()
	if errors.Is(err, store.ErrNoCredentials) {
		fmt.Fprintf(env.Stdout, "login:     %s\nrun `oai-plan-proxy login` to sign in\n", auth.StateMissing)
		return 0
	}
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	fmt.Fprintf(env.Stdout, "login:     %s\n", st.State())
	fmt.Fprintf(env.Stdout, "backend:   %s\n", c.Backend)
	fmt.Fprintf(env.Stdout, "account:   %s\n", c.Email)
	fmt.Fprintf(env.Stdout, "client id: %s\n", c.ClientID)
	fmt.Fprintf(env.Stdout, "expires:   %s\n", c.ExpiresAt.UTC().Format(time.RFC3339))
	return 0
}

func runServe(ctx context.Context, args []string, env Env) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(env.Stderr)
	strict := fs.Bool("strict", false, "reject preview-limited parameters with 400 instead of dropping them")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, err := config.Load(env.Getenv, env.UserConfigDir)
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	logger, err := newLogger(cfg.LogFormat, env.Stderr)
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	open := cfg.APIKey == "" && !config.Loopback(cfg.Listen)
	if open && !cfg.AllowNoKey {
		fmt.Fprintf(env.Stderr, "refusing to serve on %s without an API key: anyone who can reach it would use your ChatGPT plan.\n"+
			"Set %s or %s, or set %s=1 if the network in front of the proxy already limits who can reach it.\n",
			cfg.Listen, config.EnvAPIKey, config.EnvAPIKeyFile, config.EnvAllowNoKey)
		return 1
	}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	mgr := tokens.New(tokens.Options{
		Store:          st,
		Client:         env.httpClient(),
		Endpoints:      env.endpoints(),
		CodexEndpoints: env.codexEndpoints(),
		Logger:         logger,
	})
	refreshCtx, stopRefresh := context.WithCancel(ctx)
	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		mgr.Run(refreshCtx)
	}()
	// Wait for the refresher on every return, so no refresh or log record
	// outlives serve.
	defer func() {
		stopRefresh()
		<-refreshDone
	}()

	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		fmt.Fprintf(env.Stderr, "listen on %s: %v\n", cfg.Listen, err)
		return 1
	}
	srv := &http.Server{
		Handler: server.New(server.Options{
			Login:         st,
			Tokens:        mgr,
			Upstream:      env.upstream(),
			CodexUpstream: env.codexUpstream(),
			// Read per request, so a login while serve runs takes effect
			// without a restart.
			Account: func() (auth.Backend, string) { return storedAccount(st) },
			// No overall timeout: response streams run for minutes. The
			// caller's context still cancels a stalled request.
			Client:          &http.Client{Transport: env.httpClient().Transport},
			APIKey:          cfg.APIKey,
			Strict:          *strict,
			Logger:          logger,
			MaxConcurrent:   cfg.MaxConcurrent,
			UsageLimitPause: cfg.UsageLimitPause,
			// The caller's context also cancels a stalled request, but a
			// caller without a timeout would hold it for ever.
			UpstreamIdleTimeout: cfg.UpstreamIdleTimeout,
			UpstreamRetries:     cfg.UpstreamRetries,
			RetryBackoff:        retryBackoff,
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	login := st.State()
	version, commit := env.build()
	backend, _ := storedAccount(st)
	upstream := env.upstream()
	if backend == auth.BackendCodex {
		upstream = env.codexUpstream()
	}
	logger.Info("listening",
		"addr", ln.Addr().String(),
		"backend", string(backend),
		"upstream", upstream,
		"strict", *strict,
		"api_key_set", cfg.APIKey != "",
		"allow_no_key", cfg.AllowNoKey,
		"max_concurrent", cfg.MaxConcurrent,
		"usage_limit_pause", cfg.UsageLimitPause.String(),
		"upstream_idle_timeout", cfg.UpstreamIdleTimeout.String(),
		"upstream_retries", cfg.UpstreamRetries,
		"login", string(login),
		"version", version,
		"commit", commit)
	if open {
		logger.Warn("no API key", "addr", cfg.Listen,
			"hint", "anyone who can reach this address uses your ChatGPT plan")
	}
	if login != auth.StateValid {
		logger.Warn("sign-in needed", "login", string(login), "hint", tokens.SignInHint)
	}

	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()

	select {
	case err := <-errc:
		fmt.Fprintf(env.Stderr, "serve: %v\n", err)
		return 1
	case <-ctx.Done():
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		fmt.Fprintf(env.Stderr, "shutdown: %v\n", err)
		return 1
	}
	if err := <-errc; err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintf(env.Stderr, "serve: %v\n", err)
		return 1
	}
	return 0
}

// runHealthcheck probes /healthz on the listen address, for container
// healthchecks in images that have no shell or curl.
func runHealthcheck(ctx context.Context, env Env) int {
	cfg, err := config.Load(env.Getenv, env.UserConfigDir)
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+cfg.Listen+"/healthz", nil)
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(env.Stderr, err)
		return 1
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintf(env.Stderr, "/healthz answered %d\n", resp.StatusCode)
		return 1
	}
	return 0
}

// newLogger returns the serve logger for format, writing to w. An empty
// format means text.
func newLogger(format string, w io.Writer) (*slog.Logger, error) {
	switch format {
	case "", "text":
		return slog.New(slog.NewTextHandler(w, nil)), nil
	case "json":
		return slog.New(slog.NewJSONHandler(w, nil)), nil
	default:
		return nil, fmt.Errorf("%s must be text or json, not %q", config.EnvLogFormat, format)
	}
}
