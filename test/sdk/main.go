// Command sdk serves the proxy in front of a scripted upstream, for the
// openai-python tests in this folder. It never signs in and never reaches
// the real upstream: the proxy handler runs here with a fixed token and an
// upstream URL that only this program can set.
//
// It prints the proxy's /v1 base URL on its first line of output, then
// serves until it is stopped.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/klhq/oai-plan-proxy/internal/auth"
	"github.com/klhq/oai-plan-proxy/internal/server"
)

// apiKey is the key the tests send to the proxy.
const apiKey = "sdk-test-key"

// accessToken is the token the proxy sends upstream. The fake upstream
// rejects any other.
const accessToken = "sdk-test-access-token"

// idleTimeout is how long the fake upstream may stay quiet before the proxy
// gives up. It is short so the quiet scenarios finish fast.
const idleTimeout = 500 * time.Millisecond

type validLogin struct{}

func (validLogin) State() auth.State { return auth.StateValid }

type fixedToken struct{}

var session = auth.Session{AccessToken: accessToken, Backend: auth.BackendOpenAI}

func (fixedToken) AccessToken(context.Context) (auth.Session, error) { return session, nil }

func (fixedToken) RefreshRejected(context.Context, string) (auth.Session, error) {
	return session, nil
}

func main() {
	listen := flag.String("listen", "127.0.0.1:0", "address the proxy listens on")
	verbose := flag.Bool("v", false, "log one record per proxied request on standard error")
	flag.Parse()

	upstream, err := serve("127.0.0.1:0", newUpstream())
	if err != nil {
		log.Fatal(err)
	}
	logger := slog.New(slog.DiscardHandler)
	if *verbose {
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	proxy, err := serve(*listen, server.New(server.Options{
		Login:               validLogin{},
		Tokens:              fixedToken{},
		Upstream:            "http://" + upstream.String(),
		Client:              &http.Client{},
		APIKey:              apiKey,
		Logger:              logger,
		UpstreamIdleTimeout: idleTimeout,
		// Each test sees exactly what its scenario sent, so neither a retry
		// nor a usage-limit pause may carry over between requests.
		UpstreamRetries: 0,
		UsageLimitPause: 0,
	}))
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("http://%s/v1\n", proxy)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
}

// serve serves h on addr in the background and returns the address it
// listens on.
func serve(addr string, h http.Handler) (net.Addr, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	go func() { log.Fatal(http.Serve(ln, h)) }()
	return ln.Addr(), nil
}
