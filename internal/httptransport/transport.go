// Copyright 2026, Jamf Software LLC

// Package httptransport provides a shared *http.Transport factory used by the
// Jamf Pro HTTP client and the auth providers. Lives in its own package so
// both can import it without creating a cycle (client already depends on auth).
package httptransport

import (
	"net"
	"net/http"
	"time"
)

// Per-phase HTTP timeouts. http.Client.Timeout is deliberately unset — it's a
// whole-request deadline that caps body transfer, which breaks multi-GB
// package uploads and silently overrides caller-supplied context deadlines.
// Body transfer time is bounded solely by ctx; these phase timeouts exist to
// fail fast on dead networks, not healthy long transfers.
const (
	dialTimeout         = 10 * time.Second
	tlsHandshakeTimeout = 10 * time.Second
	idleConnTimeout     = 90 * time.Second
	// maxIdleConnsPerHost: Go default of 2 serialises parallel commands at
	// the connection pool. HTTP/2 multiplexes on a single conn when the
	// server speaks it, so this only binds on the HTTP/1.1 fallback path.
	maxIdleConnsPerHost = 10
	http2PingAfter      = 30 * time.Second
	http2PingTimeout    = 15 * time.Second
)

// ResponseHeaderTimeout is how long a request waits for the server to start
// answering once it has been sent.
//
// Above 90s on purpose: the CloudFront edge in front of the platform gateway
// answers 504 after 90s (issue 392), and that 504 is a better answer than a
// client-side timeout — it arrives with a status the caller can act on, and
// at 60s the CLI gave up on requests the server was about to answer (a
// 1000-row computer inventory page took 45s on the reporter's tenant, and
// the same request timed out on another run). Not much above it either: it is
// also how long a dead connection hangs before the CLI says so.
const ResponseHeaderTimeout = 120 * time.Second

// New returns a fresh *http.Transport tuned for the CLI's workload: large
// package uploads, bursts of small API calls, HTTP/2 where the server
// supports it. Each caller owns its pool.
func New() *http.Transport {
	return &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   dialTimeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   maxIdleConnsPerHost,
		IdleConnTimeout:       idleConnTimeout,
		TLSHandshakeTimeout:   tlsHandshakeTimeout,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: ResponseHeaderTimeout,
		// A silent dead path is noticed by an HTTP/2 PING in ~45s without
		// penalising a slow response: the peer answers a PING whatever its
		// handler is doing. The Platform SDK does the same on its own transport
		// (http2PingAfter, http2PingTimeout); the CLI injects its own client
		// there, so it has to ask for it. HTTP/1.1 has no equivalent.
		HTTP2: &http.HTTP2Config{
			SendPingTimeout: http2PingAfter,
			PingTimeout:     http2PingTimeout,
		},
		// 1 MiB write buffer pairs with the upload copy path — fewer
		// syscalls when streaming big package bodies.
		WriteBufferSize: 1 << 20,
		ReadBufferSize:  1 << 16,
	}
}

// NewFor is New with the header timeout set to t's ceiling, for a client that
// bounds each request itself (StartHeaderTimer, NewTimeoutTransport). The
// transport's own timeout is then a backstop that never fires first, so the
// error a caller sees is the typed one naming the method's real timeout.
func NewFor(t Timeouts) *http.Transport {
	tr := New()
	tr.ResponseHeaderTimeout = t.Ceiling()
	return tr
}

// HTTP1Only returns a copy of t that negotiates HTTP/1.1 and never HTTP/2.
// The copy has its own connection pool, so closing its idle connections cannot
// disturb t's.
func HTTP1Only(t *http.Transport) *http.Transport {
	c := t.Clone()
	c.ForceAttemptHTTP2 = false
	c.Protocols = new(http.Protocols)
	c.Protocols.SetHTTP1(true)
	// A TLS config the caller supplied can still offer h2 in ALPN, and the
	// server would then answer h2 to a transport that only speaks HTTP/1.1.
	if c.TLSClientConfig != nil {
		c.TLSClientConfig = c.TLSClientConfig.Clone()
		c.TLSClientConfig.NextProtos = []string{"http/1.1"}
	}
	return c
}
