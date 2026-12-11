// Copyright 2026, Jamf Software LLC

package httptransport

import (
	"context"
	"errors"
	"net/http"
	"time"
)

// RetryNotice describes a read that timed out and is about to be sent again,
// for the caller to report. Attempt counts from 1.
type RetryNotice struct {
	Method  string
	URL     string
	Attempt int
	Of      int
	After   time.Duration
	Wait    time.Duration
}

// timeoutTransport bounds the wait for response headers per request, by method,
// and sends a timed-out read again. It is the Platform SDK client's equivalent
// of what internal/client does for Jamf Pro: the SDK refuses to retry any
// timeout after the send, so a read that times out would otherwise surface on
// the first one.
type timeoutTransport struct {
	inner http.RoundTripper
	t     Timeouts
	// skipRetry reports a request that must not be sent again, such as a page
	// of a walk, which asks for a smaller page instead.
	skipRetry func(*http.Request) bool
	notify    func(RetryNotice)
}

// NewTimeoutTransport wraps inner with the per-method header timeout and the
// read retry. skipRetry and notify may be nil.
func NewTimeoutTransport(inner http.RoundTripper, t Timeouts, skipRetry func(*http.Request) bool, notify func(RetryNotice)) http.RoundTripper {
	return &timeoutTransport{inner: inner, t: t, skipRetry: skipRetry, notify: notify}
}

func (tt *timeoutTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	retries := 0
	if IsReadMethod(req.Method) && (req.Body == nil || req.Body == http.NoBody) &&
		(tt.skipRetry == nil || !tt.skipRetry(req)) {
		retries = tt.t.Retries
	}
	for attempt := 0; ; attempt++ {
		resp, err := tt.once(req)
		var hte *HeaderTimeoutError
		if err == nil || attempt >= retries || !errors.As(err, &hte) {
			return resp, err
		}
		wait := tt.t.RetryDelay(attempt)
		if tt.notify != nil {
			tt.notify(RetryNotice{
				Method: req.Method, URL: req.URL.Redacted(),
				Attempt: attempt + 1, Of: retries, After: hte.After, Wait: wait,
			})
		}
		if err := sleep(req.Context(), wait); err != nil {
			return nil, err
		}
	}
}

func (tt *timeoutTransport) once(req *http.Request) (*http.Response, error) {
	ctx, timer := StartHeaderTimer(req.Context(), tt.t.For(req.Method))
	resp, err := tt.inner.RoundTrip(req.WithContext(ctx))
	if err != nil {
		timer.Release()
		return nil, timer.Err(err)
	}
	timer.Headers()
	resp.Body = timer.ReleaseOnClose(resp.Body)
	return resp, nil
}

// sleep waits d or until ctx is done.
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
