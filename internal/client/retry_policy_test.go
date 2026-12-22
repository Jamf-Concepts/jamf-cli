// Copyright 2026, Jamf Software LLC

package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Jamf-Concepts/jamf-cli/internal/auth"
	"github.com/Jamf-Concepts/jamf-cli/internal/exitcode"
	"github.com/Jamf-Concepts/jamf-cli/internal/httptransport"
	"github.com/Jamf-Concepts/jamf-cli/internal/registry"
)

// slowServer answers every request only after release is closed, counting the
// requests that reached it.
func slowServer(t *testing.T) (srv *httptest.Server, hits *int32) {
	t.Helper()
	release := make(chan struct{})
	hits = new(int32)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(hits, 1)
		<-release
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	return srv, hits
}

// withHeaderTimeout gives c a header timeout short enough for a test to trip,
// and no timeout retries, so a test sees one attempt unless it asks for more.
func withHeaderTimeout(t *testing.T, c *Client, d time.Duration) {
	t.Helper()
	withTimeouts(t, c, httptransport.Timeouts{Read: d, Write: d, Delay: time.Millisecond})
}

func withTimeouts(t *testing.T, c *Client, to httptransport.Timeouts) {
	t.Helper()
	if _, ok := c.httpClient.Transport.(*http.Transport); !ok {
		t.Fatalf("transport is %T, want *http.Transport", c.httpClient.Transport)
	}
	WithTimeouts(to)(c)
}

func hintOf(t *testing.T, err error) string {
	t.Helper()
	var ee *exitcode.Error
	if !errors.As(err, &ee) {
		t.Fatalf("error %v is not an *exitcode.Error", err)
	}
	return ee.Hint
}

// The old policy re-sent a timed-out request three times, so the reporter of
// issue 392 waited three full timeouts for one error. A timeout means the
// server is still working on the request; the identical request only times
// out again.
func TestDoWithRetry_TimeoutIsNotRetried(t *testing.T) {
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPost} {
		t.Run(method, func(t *testing.T) {
			srv, hits := slowServer(t)
			c := New(srv.URL, auth.NewTokenProvider("test-token"))
			withHeaderTimeout(t, c, 50*time.Millisecond)

			var body io.Reader
			if method != http.MethodGet {
				body = strings.NewReader(`{"name":"x"}`)
			}
			_, err := c.Do(context.Background(), method, "/v1/things", body)
			if !errors.Is(err, registry.ErrServerTimeout) {
				t.Fatalf("error = %v, want one wrapping registry.ErrServerTimeout", err)
			}
			if n := atomic.LoadInt32(hits); n != 1 {
				t.Errorf("server saw %d requests, want 1", n)
			}
			hint := hintOf(t, err)
			// The client cannot know which flags the invoked command has, so a
			// read's hint names none (issue 476); commands.RefineTimeoutHint
			// adds the ones the command declares.
			if method == http.MethodGet && hint != registry.ServerTimeoutHint {
				t.Errorf("GET hint = %q, want the neutral server-timeout hint", hint)
			}
			if method != http.MethodGet && hint != mayHaveAppliedHint {
				t.Errorf("%s hint = %q, want the may-have-been-applied hint", method, hint)
			}
		})
	}
}

// A write whose connection dropped after it was sent may already have been
// applied. Re-sending it is how one command creates two objects.
func TestDoWithRetry_WriteIsNotResentAfterItReachedTheServer(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		_ = conn.Close()
	}))
	defer srv.Close()

	c := New(srv.URL, auth.NewTokenProvider("test-token"))
	_, err := c.Do(context.Background(), http.MethodPost, "/v1/things", strings.NewReader(`{"name":"x"}`))
	if err == nil {
		t.Fatal("expected an error")
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server saw %d POSTs, want 1", n)
	}
	if hint := hintOf(t, err); hint != mayHaveAppliedHint {
		t.Errorf("hint = %q, want the may-have-been-applied hint", hint)
	}
}

// failingTransport fails every request without sending it, the way a refused
// dial does: no WroteHeaders, so nothing reached a server.
type failingTransport struct{ calls atomic.Int32 }

func (f *failingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	f.calls.Add(1)
	return nil, errors.New("dial tcp: connection refused")
}

// A request that never left the client is safe to retry whatever its method.
func TestDoWithRetry_UnsentWriteIsRetried(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the retry backoff")
	}
	ft := &failingTransport{}
	c := New("http://jamf.invalid", auth.NewTokenProvider("test-token"))
	c.httpClient.Transport = ft

	_, err := c.Do(context.Background(), http.MethodPost, "/v1/things", strings.NewReader(`{}`))
	if err == nil || !strings.Contains(err.Error(), "after 3 retries") {
		t.Fatalf("error = %v, want retries exhausted", err)
	}
	if n := ft.calls.Load(); n != 3 {
		t.Errorf("transport saw %d attempts, want 3", n)
	}
}

// CloudFront answers 504 after 90s on the gateway. It must read as a server
// timeout — so a paginated walk can shrink its page — and must not repeat the
// edge's HTML page, which says nothing about the request.
func TestDo_GatewayTimeout504(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusGatewayTimeout)
		_, _ = w.Write([]byte(`<HTML><TITLE>ERROR: The request could not be satisfied</TITLE>Generated by cloudfront</HTML>`))
	}))
	defer srv.Close()

	c := New(srv.URL, auth.NewTokenProvider("test-token"))
	ctx := registry.WithPageWalk(context.Background(), 2000)
	_, err := c.Do(ctx, http.MethodGet, "/v4/computers-inventory?page=0&page-size=2000", nil)
	if !errors.Is(err, registry.ErrServerTimeout) {
		t.Fatalf("error = %v, want one wrapping registry.ErrServerTimeout", err)
	}
	if strings.Contains(err.Error(), "cloudfront") {
		t.Errorf("error repeats the edge's page: %v", err)
	}
	if !strings.Contains(err.Error(), "HTTP 504") {
		t.Errorf("error does not name the status: %v", err)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server saw %d requests, want 1", n)
	}
}

// A 504 on a read that is not a page of a walk has nothing smaller to ask for,
// so it is retried; the walk's own page is not (above), and neither is a write,
// which reached Jamf Pro and may still be running.
func TestDo_GatewayTimeoutRetriesAReadButNotAWrite(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()
	c := New(srv.URL, auth.NewTokenProvider("test-token"))

	resp, err := c.Do(context.Background(), http.MethodGet, "/v1/buildings/1", nil)
	if err != nil {
		t.Fatalf("GET after one 504: %v", err)
	}
	_ = resp.Body.Close()
	if n := hits.Load(); n != 2 {
		t.Errorf("GET: server saw %d requests, want 2", n)
	}

	hits.Store(0)
	_, err = c.Do(context.Background(), http.MethodPost, "/v1/buildings", strings.NewReader(`{"name":"x"}`))
	if !errors.Is(err, registry.ErrServerTimeout) {
		t.Fatalf("POST error = %v, want a server timeout", err)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("POST: server saw %d requests, want 1", n)
	}
}

// A page already at the floor will not be shrunk, so it is not marked and
// keeps the read retry.
func TestWithPageWalk_OnlyMarksAPageThatCanShrink(t *testing.T) {
	if registry.IsPageWalk(registry.WithPageWalk(context.Background(), registry.MinShrunkPageSize)) {
		t.Error("a floor-sized page was marked")
	}
	if !registry.IsPageWalk(registry.WithPageWalk(context.Background(), registry.MinShrunkPageSize+1)) {
		t.Error("a shrinkable page was not marked")
	}
}

// The gateway speaks HTTP/2, whose header timeout is a different error from
// HTTP/1.1's ("http2: timeout awaiting response headers", the one issue 392
// reported). It must read as a server timeout too.
func TestDoWithRetry_HTTP2TimeoutIsAServerTimeout(t *testing.T) {
	release := make(chan struct{})
	var hits atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.ProtoMajor != 2 {
			t.Errorf("request arrived over %s, want HTTP/2", r.Proto)
		}
		<-release
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(func() { close(release); srv.Close() })

	c := New(srv.URL, auth.NewTokenProvider("test-token"))
	withHeaderTimeout(t, c, 50*time.Millisecond)
	c.httpClient.Transport.(*http.Transport).TLSClientConfig = srv.Client().Transport.(*http.Transport).TLSClientConfig

	_, err := c.Do(context.Background(), http.MethodGet, "/v4/computers-inventory", nil)
	if !errors.Is(err, registry.ErrServerTimeout) {
		t.Fatalf("error = %v, want one wrapping registry.ErrServerTimeout", err)
	}
	if !strings.Contains(err.Error(), "timeout awaiting response headers") {
		t.Errorf("error = %v, want the response-header timeout", err)
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("server saw %d requests, want 1", n)
	}
}

// Issue 487: the same GET answers on one run and times out on the next, so a
// read is sent again, up to the configured count, and no further.
func TestDoWithRetry_TimedOutReadIsSentAgain(t *testing.T) {
	for _, retries := range []int{0, 1, 2, 3} {
		t.Run(fmt.Sprintf("retries=%d", retries), func(t *testing.T) {
			srv, hits := slowServer(t)
			c := New(srv.URL, auth.NewTokenProvider("test-token"))
			withTimeouts(t, c, httptransport.Timeouts{Read: 30 * time.Millisecond, Write: 30 * time.Millisecond, Retries: retries, Delay: time.Millisecond})

			_, err := c.Do(context.Background(), http.MethodGet, "/JSSResource/policies", nil)
			if !errors.Is(err, registry.ErrServerTimeout) {
				t.Fatalf("error = %v, want one wrapping registry.ErrServerTimeout", err)
			}
			if n := int(atomic.LoadInt32(hits)); n != retries+1 {
				t.Errorf("server saw %d requests, want %d", n, retries+1)
			}
		})
	}
}

// A read that times out and then answers is a success, and the caller is told
// of the wait.
func TestDoWithRetry_TimedOutReadThatThenAnswers(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			time.Sleep(300 * time.Millisecond)
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(srv.Close)
	var notices []httptransport.RetryNotice
	c := New(srv.URL, auth.NewTokenProvider("test-token"),
		WithTimeoutRetryNotice(func(n httptransport.RetryNotice) { notices = append(notices, n) }))
	withTimeouts(t, c, httptransport.Timeouts{Read: 50 * time.Millisecond, Write: 50 * time.Millisecond, Retries: 2, Delay: time.Millisecond})

	resp, err := c.Do(context.Background(), http.MethodGet, "/v1/things", nil)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	_ = resp.Body.Close()
	if hits.Load() != 2 {
		t.Errorf("server saw %d requests, want 2", hits.Load())
	}
	if len(notices) != 1 || notices[0].Attempt != 1 || notices[0].Of != 2 {
		t.Errorf("notices = %+v, want one: retry 1 of 2", notices)
	}
}

// A write is never sent again after a timeout, whatever the retry count: the
// server may still be running it.
func TestDoWithRetry_TimedOutWriteIsNeverSentAgain(t *testing.T) {
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			srv, hits := slowServer(t)
			c := New(srv.URL, auth.NewTokenProvider("test-token"))
			withTimeouts(t, c, httptransport.Timeouts{Read: 30 * time.Millisecond, Write: 30 * time.Millisecond, Retries: 5, Delay: time.Millisecond})

			_, err := c.Do(context.Background(), method, "/v1/things", strings.NewReader(`{}`))
			if !errors.Is(err, registry.ErrServerTimeout) {
				t.Fatalf("error = %v, want one wrapping registry.ErrServerTimeout", err)
			}
			if n := atomic.LoadInt32(hits); n != 1 {
				t.Errorf("server saw %d requests, want 1", n)
			}
		})
	}
}

// A page of a walk shrinks after a timeout rather than being sent again at the
// size that just failed (issue 392).
func TestDoWithRetry_TimedOutPageOfAWalkIsNotSentAgain(t *testing.T) {
	srv, hits := slowServer(t)
	c := New(srv.URL, auth.NewTokenProvider("test-token"))
	withTimeouts(t, c, httptransport.Timeouts{Read: 30 * time.Millisecond, Write: 30 * time.Millisecond, Retries: 3, Delay: time.Millisecond})

	ctx := registry.WithPageWalk(context.Background(), 2000)
	_, err := c.Do(ctx, http.MethodGet, "/v1/computers-inventory", nil)
	if !errors.Is(err, registry.ErrServerTimeout) {
		t.Fatalf("error = %v, want one wrapping registry.ErrServerTimeout", err)
	}
	if n := atomic.LoadInt32(hits); n != 1 {
		t.Errorf("server saw %d requests, want 1", n)
	}
}

// A write waits longer than a read by default: above the 180s the gateway
// allows one, so the gateway's answer arrives first.
func TestDefaultTimeouts_WriteOutlastsTheGatewayWriteCeiling(t *testing.T) {
	d := httptransport.Defaults()
	if d.Write <= 180*time.Second {
		t.Errorf("write timeout = %v, want above the gateway's 180s write ceiling", d.Write)
	}
	if d.Read <= 90*time.Second {
		t.Errorf("read timeout = %v, want above the edge's 90s", d.Read)
	}
	if d.Retries != 2 {
		t.Errorf("retries = %d, want 2", d.Retries)
	}
}
