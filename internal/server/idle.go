package server

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

// errUpstreamIdle is the error of an upstream request that sent nothing
// for longer than Options.UpstreamIdleTimeout.
var errUpstreamIdle = errors.New("upstream sent nothing for too long")

// upstreamTimeoutCode is the error code a caller gets for errUpstreamIdle.
const upstreamTimeoutCode = "upstream_timeout"

// idleWatch cancels an upstream request once upstream has sent nothing for
// d: neither the answer's headers nor more of its body. A zero idleWatch
// never fires.
type idleWatch struct {
	d     time.Duration
	timer *time.Timer
	fired atomic.Bool
}

func newIdleWatch(d time.Duration, cancel context.CancelFunc) *idleWatch {
	w := &idleWatch{d: d}
	if d > 0 {
		w.timer = time.AfterFunc(d, func() {
			w.fired.Store(true)
			cancel()
		})
	}
	return w
}

// heard restarts the wait after upstream sent something.
func (w *idleWatch) heard() {
	if w.timer != nil && !w.fired.Load() {
		w.timer.Reset(w.d)
	}
}

func (w *idleWatch) stop() {
	if w.timer != nil {
		w.timer.Stop()
	}
}

// explain returns errUpstreamIdle in place of err when the watch fired, so
// the cancellation it caused reads as the timeout it was.
func (w *idleWatch) explain(err error) error {
	if err != nil && w.fired.Load() {
		return errUpstreamIdle
	}
	return err
}

// watchedBody is an upstream answer's body under an idleWatch. Closing it
// ends the watch and the request.
type watchedBody struct {
	io.ReadCloser
	watch  *idleWatch
	cancel context.CancelFunc
}

func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.watch.heard()
	}
	return n, b.watch.explain(err)
}

func (b *watchedBody) Close() error {
	b.watch.stop()
	b.cancel()
	return b.ReadCloser.Close()
}

// watchIdle runs send under an idleWatch from p's options. The answer's
// body keeps the watch until it is closed.
func (p *proxy) watchIdle(ctx context.Context, send func(context.Context) (*http.Response, error)) (*http.Response, error) {
	ctx, cancel := context.WithCancel(ctx)
	watch := newIdleWatch(p.opts.UpstreamIdleTimeout, cancel)
	resp, err := send(ctx)
	if err != nil {
		watch.stop()
		cancel()
		return nil, watch.explain(err)
	}
	resp.Body = &watchedBody{ReadCloser: resp.Body, watch: watch, cancel: cancel}
	return resp, nil
}

// endOfStream answers a caller whose stream ended, with err, before any
// output: 504 when upstream went quiet, 502 otherwise.
func endOfStream(w http.ResponseWriter, err error, message string) {
	if errors.Is(err, errUpstreamIdle) {
		writeUpstreamTimeout(w)
		return
	}
	writeError(w, http.StatusBadGateway, "server_error", "upstream_incomplete", message)
}

func writeUpstreamTimeout(w http.ResponseWriter) {
	noteOf(w).errorCode = upstreamTimeoutCode
	writeError(w, http.StatusGatewayTimeout, "server_error", upstreamTimeoutCode,
		"upstream sent nothing for too long; try again")
}

// noteStreamCut records, for the log, a stream that ended with err after
// output had started.
func noteStreamCut(w http.ResponseWriter, err error) {
	if errors.Is(err, errUpstreamIdle) {
		n := noteOf(w)
		n.failed = true
		n.errorCode = upstreamTimeoutCode
	}
}
