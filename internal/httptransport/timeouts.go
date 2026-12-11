// Copyright 2026, Jamf Software LLC

package httptransport

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// The defaults, and the bounds a caller-supplied value is held to.
//
// Reads and writes get different budgets because the two fail differently. A
// read that times out is abandoned and asked for again, or asked for in
// smaller pieces. A write that times out may still be running: the platform
// gateway's Tyk allows a write to the smart-group surface 180 seconds before it
// cuts the connection (terraform-provider-jamfplatform records it in
// smart_computer_group/resource.go, citing the SDK's docs/WIRE-FACTS.md), and a
// client that gives up at 120s walks away from a write the gateway is still
// willing to wait on, then reports "may have been applied". The write default
// sits above that ceiling, so the gateway's own answer arrives first.
const (
	// DefaultReadTimeout is how long a GET, HEAD or OPTIONS waits for the
	// server to start answering. It is above the CloudFront edge's 90s so the
	// 504, which carries a status the caller can act on, arrives first (issue
	// 392).
	DefaultReadTimeout = 120 * time.Second
	// DefaultWriteTimeout is the same wait for any other method. Above the
	// gateway's 180s write ceiling.
	DefaultWriteTimeout = 200 * time.Second
	// MinTimeout is the shortest --timeout accepted. Below it a healthy
	// request on a loaded tenant fails, and nobody means it.
	MinTimeout = 10 * time.Second
	// MaxTimeout is the longest. Past it a dead connection hangs for an hour
	// before the CLI says so.
	MaxTimeout = 30 * time.Minute

	// DefaultTimeoutRetries is how many times a read that timed out is sent
	// again: three attempts in all.
	DefaultTimeoutRetries = 2
	// MaxTimeoutRetries bounds --timeout-retries. Every attempt waits the full
	// timeout, so five retries at the default is twelve minutes before the
	// error.
	MaxTimeoutRetries = 5

	// timeoutRetryDelay is the wait before the first re-send, doubled for each
	// one after. The server is still working on the request that timed out, so
	// an immediate re-send adds load to the thing that is already slow.
	timeoutRetryDelay = 5 * time.Second
	// ceilingSlack keeps the transport's own header timeout above the
	// per-request one, so ours fires first and carries a typed error.
	ceilingSlack = 10 * time.Second
)

// Timeouts is how long a request waits for the server to start answering, and
// how many times a read that timed out is sent again.
type Timeouts struct {
	// Read applies to GET, HEAD and OPTIONS.
	Read time.Duration
	// Write applies to every other method.
	Write time.Duration
	// Retries is how many times a timed-out read is re-sent. Zero turns the
	// retry off.
	Retries int
	// Delay is the wait before the first re-send, doubled for each one after.
	// Zero means the default; a test sets it small.
	Delay time.Duration
}

// Defaults returns the timeouts used when the caller asks for nothing.
func Defaults() Timeouts {
	return Timeouts{Read: DefaultReadTimeout, Write: DefaultWriteTimeout, Retries: DefaultTimeoutRetries}
}

// WithRead returns t with the read timeout replaced, which is what --timeout
// sets. A write keeps its default unless the new value is longer: lowering a
// write below the gateway's ceiling makes the CLI abandon a request the server
// is still running, which is the one outcome a timeout flag should not buy.
// Raising it raises both, since a tenant slow enough to need 300s for a read is
// slow for a write too.
func (t Timeouts) WithRead(d time.Duration) Timeouts {
	t.Read = d
	t.Write = max(DefaultWriteTimeout, d)
	return t
}

// Validate refuses a timeout or a retry count outside the supported range.
func (t Timeouts) Validate() error {
	if t.Read < MinTimeout || t.Read > MaxTimeout {
		return fmt.Errorf("timeout %s is outside %s to %s", t.Read, MinTimeout, MaxTimeout)
	}
	if t.Retries < 0 || t.Retries > MaxTimeoutRetries {
		return fmt.Errorf("timeout retries %d is outside 0 to %d", t.Retries, MaxTimeoutRetries)
	}
	return nil
}

// For returns the timeout for a request method.
func (t Timeouts) For(method string) time.Duration {
	if IsReadMethod(method) {
		return t.Read
	}
	return t.Write
}

// Ceiling is the longest either timeout. A transport's own header timeout is
// set a little above it, as a backstop that never fires first.
func (t Timeouts) Ceiling() time.Duration {
	return max(t.Read, t.Write) + ceilingSlack
}

// RetryDelay is the wait before re-send number attempt (zero for the first).
func (t Timeouts) RetryDelay(attempt int) time.Duration {
	d := t.Delay
	if d <= 0 {
		d = timeoutRetryDelay
	}
	return d << attempt
}

// IsReadMethod reports whether a method cannot change state on the server, so
// a timed-out request can be sent again.
func IsReadMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

// HeaderTimeoutError is the error for a request whose response headers did not
// arrive within the timeout. It reports Timeout() so every layer that already
// recognises a net/http timeout (isTimeout in internal/client, the Platform
// SDK's IsServerTimeout) treats it as one.
type HeaderTimeoutError struct {
	After time.Duration
}

func (e *HeaderTimeoutError) Error() string {
	return fmt.Sprintf("timeout awaiting response headers after %s", e.After)
}

// Timeout reports true so net.Error callers read this as a timeout.
func (*HeaderTimeoutError) Timeout() bool { return true }

// Temporary is part of net.Error.
func (*HeaderTimeoutError) Temporary() bool { return true }

// HeaderTimer bounds the wait for one request's response headers. The request's
// context is cancelled if Headers is not called within the timeout, and the
// body is not bounded at all: a healthy long transfer must not be cut off.
type HeaderTimer struct {
	cancel  context.CancelCauseFunc
	timer   *time.Timer
	timeout time.Duration
	ctx     context.Context
}

// StartHeaderTimer returns a context derived from ctx and the timer that
// cancels it. The caller must call Release once the response body is closed, or
// at once when the request failed.
func StartHeaderTimer(ctx context.Context, timeout time.Duration) (context.Context, *HeaderTimer) {
	derived, cancel := context.WithCancelCause(ctx)
	h := &HeaderTimer{cancel: cancel, timeout: timeout, ctx: derived}
	h.timer = time.AfterFunc(timeout, func() {
		cancel(&HeaderTimeoutError{After: timeout})
	})
	return derived, h
}

// Headers stops the clock: the response has started.
func (h *HeaderTimer) Headers() { h.timer.Stop() }

// Release stops the clock and frees the context. Calling it twice is safe.
func (h *HeaderTimer) Release() {
	h.timer.Stop()
	h.cancel(context.Canceled)
}

// Err replaces err with the typed timeout when this timer is what cancelled the
// request. transport.RoundTrip reports a cancelled context as the context's own
// error, which says nothing about why.
func (h *HeaderTimer) Err(err error) error {
	if err == nil {
		return nil
	}
	te, ok := context.Cause(h.ctx).(*HeaderTimeoutError)
	if !ok {
		return err
	}
	// Keep the method and URL net/http put in front of the cause, so the
	// message still reads `Get "https://host/path": timeout awaiting ...`.
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return &url.Error{Op: ue.Op, URL: ue.URL, Err: te}
	}
	return te
}

// ReleaseOnClose wraps body so that closing it releases the timer's context.
func (h *HeaderTimer) ReleaseOnClose(body io.ReadCloser) io.ReadCloser {
	return &releasingBody{ReadCloser: body, release: h.Release}
}

type releasingBody struct {
	io.ReadCloser
	release func()
}

func (b *releasingBody) Close() error {
	err := b.ReadCloser.Close()
	b.release()
	return err
}
