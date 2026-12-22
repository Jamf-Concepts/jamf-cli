// Copyright 2026, Jamf Software LLC

package httptransport

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func fast(retries int) Timeouts {
	return Timeouts{Read: 40 * time.Millisecond, Write: 40 * time.Millisecond, Retries: retries, Delay: time.Millisecond}
}

func hangingServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	return srv, &hits
}

func do(t *testing.T, rt http.RoundTripper, method, url string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	return rt.RoundTrip(req)
}

func TestTimeoutTransport_ReadIsSentAgainUpToTheCount(t *testing.T) {
	for _, retries := range []int{0, 2} {
		srv, hits := hangingServer(t)
		rt := NewTimeoutTransport(NewFor(fast(retries)), fast(retries), nil, nil)
		_, err := do(t, rt, http.MethodGet, srv.URL)
		var ne interface{ Timeout() bool }
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Fatalf("retries=%d: error = %v, want a timeout", retries, err)
		}
		if int(hits.Load()) != retries+1 {
			t.Errorf("retries=%d: server saw %d requests, want %d", retries, hits.Load(), retries+1)
		}
	}
}

func TestTimeoutTransport_WriteAndSkippedRequestAreSentOnce(t *testing.T) {
	srv, hits := hangingServer(t)
	skip := func(*http.Request) bool { return true }
	rt := NewTimeoutTransport(NewFor(fast(3)), fast(3), skip, nil)

	if _, err := do(t, rt, http.MethodGet, srv.URL); err == nil {
		t.Fatal("want a timeout")
	}
	if hits.Load() != 1 {
		t.Errorf("skipped read: server saw %d requests, want 1", hits.Load())
	}

	hits.Store(0)
	rt = NewTimeoutTransport(NewFor(fast(3)), fast(3), nil, nil)
	if _, err := do(t, rt, http.MethodPut, srv.URL); err == nil {
		t.Fatal("want a timeout")
	}
	if hits.Load() != 1 {
		t.Errorf("write: server saw %d requests, want 1", hits.Load())
	}
}

// The timeout bounds the wait for headers and nothing after: a body that takes
// longer than the timeout to arrive is a healthy long transfer.
func TestTimeoutTransport_DoesNotBoundTheBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		time.Sleep(150 * time.Millisecond)
		_, _ = w.Write([]byte("done"))
	}))
	t.Cleanup(srv.Close)
	rt := NewTimeoutTransport(NewFor(fast(0)), fast(0), nil, nil)

	resp, err := do(t, rt, http.MethodGet, srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil || string(body) != "done" {
		t.Fatalf("body = %q, err = %v, want a complete read", body, err)
	}
}

func TestTimeoutTransport_NoticeNamesTheRetry(t *testing.T) {
	srv, _ := hangingServer(t)
	var got []RetryNotice
	rt := NewTimeoutTransport(NewFor(fast(2)), fast(2), nil, func(n RetryNotice) { got = append(got, n) })
	_, _ = do(t, rt, http.MethodGet, srv.URL)
	if len(got) != 2 || got[0].Attempt != 1 || got[1].Attempt != 2 || got[0].Of != 2 {
		t.Fatalf("notices = %+v, want retry 1 of 2 then 2 of 2", got)
	}
	if got[1].Wait != 2*got[0].Wait {
		t.Errorf("waits = %v then %v, want the second doubled", got[0].Wait, got[1].Wait)
	}
}

func TestTimeouts_WithReadKeepsTheWriteDefaultUnlessRaised(t *testing.T) {
	if w := Defaults().WithRead(30 * time.Second).Write; w != DefaultWriteTimeout {
		t.Errorf("lowering --timeout moved the write timeout to %v, want %v", w, DefaultWriteTimeout)
	}
	if w := Defaults().WithRead(300 * time.Second).Write; w != 300*time.Second {
		t.Errorf("raising --timeout left the write timeout at %v, want 300s", w)
	}
}

func TestTimeouts_Validate(t *testing.T) {
	bad := []Timeouts{
		{Read: time.Second, Write: time.Minute},
		{Read: 2 * time.Hour, Write: 2 * time.Hour},
		{Read: time.Minute, Retries: -1},
		{Read: time.Minute, Retries: MaxTimeoutRetries + 1},
	}
	for _, b := range bad {
		if b.Validate() == nil {
			t.Errorf("%+v validated, want an error", b)
		}
	}
	if err := Defaults().Validate(); err != nil {
		t.Errorf("defaults do not validate: %v", err)
	}
}
