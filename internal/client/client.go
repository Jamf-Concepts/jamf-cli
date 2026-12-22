// Copyright 2026, Jamf Software LLC

package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Jamf-Concepts/jamf-cli/internal/auth"
	"github.com/Jamf-Concepts/jamf-cli/internal/exitcode"
	"github.com/Jamf-Concepts/jamf-cli/internal/gateway"
	"github.com/Jamf-Concepts/jamf-cli/internal/httptransport"
	"github.com/Jamf-Concepts/jamf-cli/internal/privileges"
	"github.com/Jamf-Concepts/jamf-cli/internal/redact"
	"github.com/Jamf-Concepts/jamf-cli/internal/registry"
	"github.com/Jamf-Concepts/jamf-cli/internal/useragent"
)

// Client is the HTTP client for Jamf Pro API
type Client struct {
	baseURL      string
	httpClient   *http.Client
	auth         auth.Provider
	verboseLevel int // 1 = request/response lines, 2 = +headers
	// gateway is set when requests route through the Jamf Platform Gateway:
	// paths are mapped into their gateway namespace and the scope travels as a
	// header. It is separate from scope because an organization-scoped
	// credential is gateway auth with no header at all, so the presence of an
	// ID cannot stand in for "this is the gateway".
	gateway bool
	scope   auth.Scope
	// throttle paces requests on the gateway's rate-limit headers. Nil off
	// the gateway, where it is a no-op. See ratelimit.go.
	throttle *requestThrottle
	// timeouts is how long a request waits for response headers, by method, and
	// how often a timed-out read is sent again.
	timeouts httptransport.Timeouts
	// onTimeoutRetry reports a read about to be sent again. Nil is silent.
	onTimeoutRetry func(httptransport.RetryNotice)
}

// Option configures the client
type Option func(*Client)

// WithVerbose sets the verbosity level (1 = request/response lines, 2 = +headers).
func WithVerbose(level int) Option {
	return func(c *Client) {
		c.verboseLevel = level
	}
}

// WithTimeouts sets the response-header timeouts and the number of times a
// timed-out read is sent again. The default is httptransport.Defaults.
func WithTimeouts(t httptransport.Timeouts) Option {
	return func(c *Client) {
		c.timeouts = t
		if tr, ok := c.httpClient.Transport.(*http.Transport); ok {
			tr.ResponseHeaderTimeout = t.Ceiling()
		}
	}
}

// WithTimeoutRetryNotice sets the function told of each timed-out read before
// it is sent again, which is how the command line reports the wait.
func WithTimeoutRetryNotice(fn func(httptransport.RetryNotice)) Option {
	return func(c *Client) { c.onTimeoutRetry = fn }
}

// WithGatewayScope enables platform gateway mode: paths are rewritten into their
// gateway namespace (/api/v1/x -> /pro/v1/x, /JSSResource/x ->
// /proclassic/x) and the scope travels as a request header —
// X-Environment-Id or X-Tenant-Id, or nothing for an organization-scoped
// credential, which the gateway resolves from the access token.
func WithGatewayScope(scope auth.Scope) Option {
	return func(c *Client) {
		c.gateway = true
		c.scope = scope
	}
}

// WithCookieJar sets the cookie jar on the HTTP client. Sharing a jar with the
// auth provider enables sticky session affinity cookies (e.g. APBALANCEID on
// Jamf Cloud) to persist from the token exchange through all API calls.
func WithCookieJar(jar http.CookieJar) Option {
	return func(c *Client) {
		c.httpClient.Jar = jar
	}
}

// New creates a new Jamf Pro API client
func New(baseURL string, authProvider auth.Provider, opts ...Option) *Client {
	c := &Client{
		baseURL: baseURL,
		// No Client.Timeout — bound by ctx; per-phase timeouts live on
		// the tuned Transport. See NewTunedTransport for rationale.
		httpClient: &http.Client{
			Transport: httptransport.NewFor(httptransport.Defaults()),
		},
		auth:     authProvider,
		timeouts: httptransport.Defaults(),
	}
	for _, opt := range opts {
		opt(c)
	}
	if c.gateway {
		c.throttle = &requestThrottle{}
	}
	return c
}

// Do executes an HTTP request with authentication and retry logic
func (c *Client) Do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	// Ensure path has /api prefix (OpenAPI paths omit it).
	// Classic API paths start with /JSSResource and bypass the /api prefix.
	if !strings.HasPrefix(path, "/api") && !strings.HasPrefix(path, "/JSSResource") {
		path = "/api" + path
	}

	// Platform gateway mode: map the path into its gateway namespace. The
	// tenant is sent as a header, not a path segment — see setScopeHeader.
	//   /JSSResource/* → /proclassic/*
	//   /api/v*        → /pro/v*
	if c.gateway {
		path = rewritePathForGateway(path)
	}

	// Buffer the request body so it can be replayed on retries.
	var bodyData []byte
	if body != nil {
		var err error
		bodyData, err = io.ReadAll(io.LimitReader(body, 100<<20)) // 100 MB limit
		if err != nil {
			return nil, fmt.Errorf("reading request body: %w", err)
		}
	}

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	token, err := c.auth.GetToken(ctx)
	if err != nil {
		return nil, exitcode.Wrap(exitcode.Authentication, fmt.Errorf("getting auth token: %w", err))
	}

	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", useragent.String())
	c.setScopeHeader(req)

	// Classic API endpoints use XML; modern API uses JSON.
	// An explicit Accept override in the context takes precedence (used by binary download commands).
	isClassic := strings.HasPrefix(path, "/JSSResource") || strings.HasPrefix(path, "/proclassic")
	if override := registry.AcceptFromContext(ctx); override != "" {
		req.Header.Set("Accept", override)
	} else if isClassic {
		req.Header.Set("Accept", "application/xml")
	} else {
		req.Header.Set("Accept", "application/json")
	}
	if bodyData != nil {
		if override := registry.ContentTypeFromContext(ctx); override != "" {
			req.Header.Set("Content-Type", override)
		} else if isClassic {
			req.Header.Set("Content-Type", "application/xml")
		} else {
			req.Header.Set("Content-Type", "application/json")
		}
	}

	if c.verboseLevel >= 1 {
		fmt.Fprintf(os.Stderr, "--> %s %s%s\n", method, redact.URL(req.URL), RequestNote(int64(len(bodyData)), bodyData != nil))
	}

	resp, sentAt, err := c.doWithRetry(ctx, req, bodyData)
	if err != nil {
		return nil, err
	}

	if c.verboseLevel >= 1 {
		fmt.Fprintf(os.Stderr, "<-- %s %s%s\n", resp.Proto, resp.Status, ResponseNote(time.Since(sentAt), resp))
		TrackBody(os.Stderr, resp, sentAt)
	}
	if c.verboseLevel >= 2 {
		logHeaders(os.Stderr, responseWireHeaders(resp), false)
	}

	// Map HTTP error status codes to structured exit codes, unless the caller
	// declared this status a documented result (registry.WithAllowedStatuses) —
	// then the response is returned with its body intact for the caller to render.
	if resp.StatusCode >= 400 && !registry.StatusAllowed(ctx, resp.StatusCode) {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, bodyLogLimit))
		_ = resp.Body.Close()
		if c.verboseLevel >= 3 {
			logBody(os.Stderr, redact.Body(body))
		}
		return nil, httpStatusError(resp.StatusCode, method, path, body)
	}

	if c.verboseLevel >= 3 {
		preview, _ := io.ReadAll(io.LimitReader(resp.Body, bodyLogLimit))
		resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(preview), resp.Body))
		logBody(os.Stderr, redact.Body(preview))
	}

	return resp, nil
}

// Upload executes a streaming HTTP request with a caller-specified Content-Type
// and Content-Length. The body is never buffered, so multi-GB files stream
// straight through.
//
// On the platform gateway the request goes out over HTTP/1.1 with the declared
// Content-Length, as the jamfplatform-go-sdk does for its own uploads.
// CloudFront advertises a 64 KiB per-stream HTTP/2 window, so one h2 upload
// often runs at half the speed of HTTP/1.1; framing made no measurable
// difference over HTTP/1.1 (20 MiB uploads, EU gateway, 2026-10-26). A direct
// instance connection is unmeasured and keeps h2.
//
// 429 retry: when body implements io.Seeker (e.g. *os.File, *bytes.Reader, or
// the seekable multipart body from NewMultipartFileUpload), Upload retries up
// to 3 times on HTTP 429, honoring Retry-After. Non-seekable bodies surface
// 429 to the caller immediately — retrying would corrupt the upload.
func (c *Client) Upload(ctx context.Context, path string, body io.Reader, contentType string, contentLength int64) (*http.Response, error) {
	if !strings.HasPrefix(path, "/api") && !strings.HasPrefix(path, "/JSSResource") {
		path = "/api" + path
	}
	if c.gateway {
		path = rewritePathForGateway(path)
	}

	seeker, _ := body.(io.Seeker)
	maxAttempts := 1
	if seeker != nil {
		maxAttempts = 3
	}

	httpClient := c.httpClient
	if c.gateway {
		httpClient = c.gatewayUploadClient()
		if httpClient != c.httpClient {
			defer httpClient.CloseIdleConnections()
		}
	}

	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			if _, err := seeker.Seek(0, io.SeekStart); err != nil {
				return nil, exitcode.Wrap(exitcode.General, fmt.Errorf("rewinding upload body for retry: %w", err))
			}
		}

		req, err := http.NewRequestWithContext(ctx, "POST", c.baseURL+path, body)
		if err != nil {
			return nil, fmt.Errorf("creating upload request: %w", err)
		}

		token, err := c.auth.GetToken(ctx)
		if err != nil {
			return nil, exitcode.Wrap(exitcode.Authentication, fmt.Errorf("getting auth token: %w", err))
		}

		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("User-Agent", useragent.String())
		c.setScopeHeader(req)
		req.Header.Set("Content-Type", contentType)
		req.Header.Set("Accept", "application/json")
		// -1 declares the length unknown, so net/http chunks without probing
		// the body first.
		req.ContentLength = contentLength

		if c.verboseLevel >= 1 {
			framing := fmt.Sprintf("%d bytes", contentLength)
			if contentLength < 0 {
				framing = "chunked"
			}
			if maxAttempts > 1 {
				fmt.Fprintf(os.Stderr, "--> POST %s (%s, attempt %d/%d)\n", redact.URL(req.URL), framing, attempt+1, maxAttempts)
			} else {
				fmt.Fprintf(os.Stderr, "--> POST %s (%s)\n", redact.URL(req.URL), framing)
			}
		}
		reqCtx := ctx
		if c.verboseLevel >= 2 {
			reqCtx = traceWireHeaders(ctx, os.Stderr, func() {
				if c.verboseLevel >= 3 {
					fmt.Fprintf(os.Stderr, "    [streaming body: %d bytes, %s]\n", contentLength, contentType)
				}
			})
		}

		seq, err := c.pace(ctx)
		if err != nil {
			return nil, err
		}
		sentAt := time.Now()
		resp, err := httpClient.Do(req.WithContext(reqCtx))
		if err != nil {
			return nil, exitcode.Wrap(exitcode.General, fmt.Errorf("upload request failed: %w", err))
		}
		c.throttle.observe(resp, seq, time.Now())

		// Rate limited and rewindable — sleep, rewind on next iteration, retry.
		if resp.StatusCode == http.StatusTooManyRequests && seeker != nil && attempt+1 < maxAttempts {
			delay := parseRetryAfter(resp.Header.Get("Retry-After"), time.Second*time.Duration(1<<attempt))
			if wait, ok := rateLimitResetWait(resp, rateLimitWaitMax); ok {
				delay = wait
			}
			c.logRetriedStatus(resp, true, delay, time.Since(sentAt))
			_ = resp.Body.Close()
			if err := sleepWithContext(ctx, delay); err != nil {
				return nil, err
			}
			continue
		}

		if c.verboseLevel >= 1 {
			fmt.Fprintf(os.Stderr, "<-- %s %s%s\n", resp.Proto, resp.Status, ResponseNote(time.Since(sentAt), resp))
			TrackBody(os.Stderr, resp, sentAt)
		}
		if c.verboseLevel >= 2 {
			logHeaders(os.Stderr, responseWireHeaders(resp), false)
		}

		if resp.StatusCode >= 400 {
			respBody, _ := io.ReadAll(io.LimitReader(resp.Body, bodyLogLimit))
			_ = resp.Body.Close()
			if c.verboseLevel >= 3 {
				logBody(os.Stderr, redact.Body(respBody))
			}
			if resp.StatusCode == http.StatusTooManyRequests {
				return nil, exitcode.New(exitcode.RateLimited, fmt.Sprintf("upload rate limited (HTTP 429) after %d attempt(s): %s", attempt+1, redact.Body(respBody)))
			}
			return nil, exitcode.Wrap(exitcode.General, fmt.Errorf("upload failed (HTTP %d): %s", resp.StatusCode, redact.Body(respBody)))
		}

		if c.verboseLevel >= 3 {
			preview, _ := io.ReadAll(io.LimitReader(resp.Body, bodyLogLimit))
			resp.Body = io.NopCloser(io.MultiReader(bytes.NewReader(preview), resp.Body))
			logBody(os.Stderr, redact.Body(preview))
		}

		return resp, nil
	}

	return nil, exitcode.New(exitcode.RateLimited, fmt.Sprintf("upload rate limited: server returned HTTP 429 on all %d attempts", maxAttempts))
}

// gatewayUploadClient returns an HTTP client for one gateway upload: the
// client's own, with its transport pinned to HTTP/1.1 and its cookie jar kept.
// A caller-supplied transport that is not an *http.Transport is left alone,
// since it is not ours to rewrite.
func (c *Client) gatewayUploadClient() *http.Client {
	t, ok := c.httpClient.Transport.(*http.Transport)
	if !ok {
		return c.httpClient
	}
	return &http.Client{
		Transport:     httptransport.HTTP1Only(t),
		Jar:           c.httpClient.Jar,
		CheckRedirect: c.httpClient.CheckRedirect,
		Timeout:       c.httpClient.Timeout,
	}
}

// parseRetryAfter returns the delay from a Retry-After header value, held to
// rateLimitWaitMax. Supports the delta-seconds form only (Jamf uses integers).
// Falls back to the caller-supplied default when the header is missing,
// malformed or negative.
func parseRetryAfter(header string, fallback time.Duration) time.Duration {
	if header == "" {
		return fallback
	}
	secs, err := strconv.Atoi(strings.TrimSpace(header))
	if err != nil || secs < 0 {
		return fallback
	}
	if secs > int(rateLimitWaitMax/time.Second) {
		return rateLimitWaitMax
	}
	return time.Duration(secs) * time.Second
}

// retrySafeMethods are the methods whose request may be sent again after it
// reached the server. Deliberately narrower than HTTP's idempotent set: a PUT
// that timed out may still be running — a smart group update recalculates
// membership inside the request — and a second one lands on top of it.
var retrySafeMethods = map[string]bool{
	http.MethodGet:     true,
	http.MethodHead:    true,
	http.MethodOptions: true,
}

// doWithRetry sends req, retrying a 429 and a transport failure that is safe
// to retry.
//
// Which transport failures are safe depends on whether the request reached the
// server, which WroteHeaders reports:
//   - never sent (dial, TLS, a dead pooled connection): retried whatever the
//     method, since nothing reached the server.
//   - sent, then timed out waiting for the response: a write is never retried,
//     since the server may still be running it. A read is sent again after a
//     pause, up to c.timeouts.Retries times, because on a loaded tenant the
//     same GET answers on one run and not the next (issue 487). A page of a
//     walk is not: the identical page asks for the work that just failed to
//     finish, so the walk shrinks it instead (registry.ShrinkAfterTimeout).
//     The old policy re-sent every timeout three times, so a 2000-row
//     inventory page cost three full timeouts before the error (issue 392).
//   - sent, then failed otherwise (connection reset): retried for GET, HEAD
//     and OPTIONS only. A write may already have been applied.
//
// It also returns when the surviving attempt was sent, so the caller can report
// how long that one call took — not the retries and the waits before it.
func (c *Client) doWithRetry(ctx context.Context, req *http.Request, bodyData []byte) (*http.Response, time.Time, error) {
	maxRetries := 3
	baseDelay := time.Second

	// A read that timed out is sent again up to c.timeouts.Retries times, on a
	// budget of its own: a 429 or a dropped connection still has the usual
	// three attempts. Not a page of a walk — that asks for a smaller page —
	// and never a write, which the server may still be running.
	timeoutRetries := 0
	if httptransport.IsReadMethod(req.Method) && !registry.IsPageWalk(req.Context()) {
		timeoutRetries = c.timeouts.Retries
	}
	timeoutsUsed := 0

	var lastErr error
	for i := 0; i < maxRetries; i++ {
		var sent atomic.Bool
		attemptCtx := httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
			WroteHeaders: func() { sent.Store(true) },
		})
		if c.verboseLevel >= 2 {
			attemptCtx = traceWireHeaders(attemptCtx, os.Stderr, func() {
				if c.verboseLevel >= 3 {
					logBody(os.Stderr, redact.Body(bodyData))
				}
			})
		}
		// The wait for response headers is bounded per attempt and by method.
		// The body is not, so a long healthy transfer is never cut off.
		attemptCtx, hdr := httptransport.StartHeaderTimer(attemptCtx, c.timeouts.For(req.Method))
		attempt := req.WithContext(attemptCtx)
		// Reset body for each attempt so retries send the full payload.
		if bodyData != nil {
			attempt.Body = io.NopCloser(bytes.NewReader(bodyData))
			attempt.ContentLength = int64(len(bodyData))
		}

		seq, err := c.pace(ctx)
		if err != nil {
			return nil, time.Time{}, err
		}
		sentAt := time.Now()
		resp, err := c.httpClient.Do(attempt)
		if err != nil {
			hdr.Release()
			err = hdr.Err(err)
		} else {
			hdr.Headers()
			resp.Body = hdr.ReleaseOnClose(resp.Body)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil, time.Time{}, exitcode.Wrap(exitcode.General, err)
			}
			if sent.Load() {
				if isTimeout(err) {
					if timeoutsUsed < timeoutRetries {
						wait := c.timeouts.RetryDelay(timeoutsUsed)
						timeoutsUsed++
						if c.onTimeoutRetry != nil {
							after := c.timeouts.For(req.Method)
							if hte, ok := errors.AsType[*httptransport.HeaderTimeoutError](err); ok {
								after = hte.After
							}
							c.onTimeoutRetry(httptransport.RetryNotice{
								Method: req.Method, URL: req.URL.Path,
								Attempt: timeoutsUsed, Of: timeoutRetries, After: after, Wait: wait,
							})
						}
						if sleepErr := sleepWithContext(ctx, wait); sleepErr != nil {
							return nil, time.Time{}, sleepErr
						}
						i-- // a timed-out read does not spend the usual budget
						continue
					}
					return nil, time.Time{}, serverTimeoutError(req.Method, err)
				}
				if !retrySafeMethods[req.Method] {
					return nil, time.Time{}, exitcode.Wrap(exitcode.General, fmt.Errorf("%s request failed after it was sent: %w", req.Method, err)).
						WithHint(mayHaveAppliedHint)
				}
			}
			lastErr = err
			if sleepErr := sleepWithContext(ctx, baseDelay*time.Duration(1<<i)); sleepErr != nil {
				return nil, time.Time{}, sleepErr
			}
			continue
		}

		c.throttle.observe(resp, seq, time.Now())

		// Rate limited: Retry-After, else the gateway's x-ratelimit-reset (its
		// 429 carries no Retry-After), else the exponential curve. A 429 is a
		// refusal, so it is retried whatever the method. The last attempt does
		// not sleep: nothing follows it.
		if resp.StatusCode == http.StatusTooManyRequests {
			delay := baseDelay * time.Duration(1<<i)
			if retryAfter := resp.Header.Get("Retry-After"); retryAfter != "" {
				delay = parseRetryAfter(retryAfter, delay)
			} else if wait, ok := rateLimitResetWait(resp, rateLimitWaitMax); ok {
				delay = wait
			}
			// Do logs only the response that survives this loop, so a 429 is
			// logged here or never: its x-ratelimit-* headers are the evidence.
			c.logRetriedStatus(resp, i < maxRetries-1, delay, time.Since(sentAt))
			_ = resp.Body.Close()
			if i == maxRetries-1 {
				break
			}
			if sleepErr := sleepWithContext(ctx, delay); sleepErr != nil {
				return nil, time.Time{}, sleepErr
			}
			continue
		}

		// Gateway timeout on a read: retried with backoff, since for a single
		// object there is nothing smaller to ask for and the edge's 504 is
		// often load rather than size. Not for a write — the request reached
		// Jamf Pro and may still be running — and not for a page of a walk,
		// which asks for a smaller page instead (registry.WithPageWalk). The
		// last attempt's 504 is returned for Do to map to ErrServerTimeout.
		if resp.StatusCode == http.StatusGatewayTimeout && retrySafeMethods[req.Method] &&
			!registry.IsPageWalk(req.Context()) && i < maxRetries-1 {
			delay := baseDelay * time.Duration(1<<i)
			c.logRetriedStatus(resp, true, delay, time.Since(sentAt))
			_ = resp.Body.Close()
			if sleepErr := sleepWithContext(ctx, delay); sleepErr != nil {
				return nil, time.Time{}, sleepErr
			}
			continue
		}

		return resp, sentAt, nil
	}

	if lastErr != nil {
		return nil, time.Time{}, exitcode.Wrap(exitcode.General, fmt.Errorf("request failed after %d retries: %w", maxRetries, lastErr))
	}
	return nil, time.Time{}, exitcode.New(exitcode.RateLimited, fmt.Sprintf("rate limited: request failed after %d retries. The server is throttling requests — wait a moment and try again.", maxRetries))
}

// pace waits for the gateway throttle's go-ahead and returns the start's
// sequence number for observe. A wait long enough to read as a hang is reported
// under --verbose.
func (c *Client) pace(ctx context.Context) (uint64, error) {
	seq, waited, err := c.throttle.wait(ctx)
	if err != nil {
		return 0, exitcode.Wrap(exitcode.General, err)
	}
	if waited >= time.Second && c.verboseLevel >= 1 {
		fmt.Fprintf(os.Stderr, "--- waited %v for the gateway rate-limit window\n", waited.Round(time.Millisecond))
	}
	return seq, nil
}

// logRetriedStatus logs a 429 or 504 that the retry loop consumes, at the levels Do
// logs a response: the status line under -v (with the wait when a retry
// follows), headers under -vv, body under -vvv. It reads at most bodyLogLimit
// of the body, which the caller then closes.
func (c *Client) logRetriedStatus(resp *http.Response, retrying bool, delay time.Duration, elapsed time.Duration) {
	if c.verboseLevel < 1 {
		return
	}
	if retrying {
		fmt.Fprintf(os.Stderr, "<-- %s %s, retrying in %v%s\n", resp.Proto, resp.Status, delay.Round(time.Millisecond), ResponseNote(elapsed, resp))
	} else {
		fmt.Fprintf(os.Stderr, "<-- %s %s%s\n", resp.Proto, resp.Status, ResponseNote(elapsed, resp))
	}
	if c.verboseLevel >= 2 {
		logHeaders(os.Stderr, responseWireHeaders(resp), false)
	}
	if c.verboseLevel >= 3 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, bodyLogLimit))
		logBody(os.Stderr, redact.Body(body))
	}
}

// mayHaveAppliedHint is the remedy for a write that failed after it was sent:
// the CLI cannot tell whether the server applied it, and re-running blind is
// how one command creates two objects.
const mayHaveAppliedHint = "the request reached the server and may have been applied — check the object's current state before retrying"

// isTimeout reports whether err is a timeout: the response-header timeout on
// the tuned transport, in either protocol ("net/http: timeout awaiting
// response headers", "http2: timeout awaiting response headers"). Both
// surface as a net.Error inside the *url.Error http.Client.Do returns.
func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// serverTimeoutError reports a request the server did not answer in time,
// wrapping registry.ErrServerTimeout so a paginated walk can recognise it and
// ask for a smaller page.
func serverTimeoutError(method string, cause error) *exitcode.Error {
	e := exitcode.Wrap(exitcode.General, fmt.Errorf("%w: %w", registry.ErrServerTimeout, cause))
	if !retrySafeMethods[method] {
		return e.WithHint(mayHaveAppliedHint)
	}
	// No flag is named here: this layer cannot tell whether the invoked command
	// has any. commands.RefineTimeoutHint adds the ones it does (issue 476).
	return e.WithHint(registry.ServerTimeoutHint)
}

// MaxResponseBody is the largest response body ReadResponseBody and ReadBounded
// buffer by default. It sits far above any real Jamf document (an advanced
// computer search that embeds every managed Mac runs to about 10 MB on a large
// fleet) and exists only so a broken or hostile server cannot exhaust memory.
const MaxResponseBody = 256 << 20

// ErrBodyTooLarge is wrapped by ReadBounded when the body exceeds its limit.
var ErrBodyTooLarge = errors.New("response body exceeds size limit")

// ReadBounded reads r to the end, failing when it holds more than max bytes.
//
// A bare io.LimitReader cannot be used for this: it reports a clean EOF at the
// limit, so an oversized body arrives as a truncated one and surfaces later as
// a parse error ("unexpected EOF") that names neither the size nor the cause.
// That cut a backup of a large advanced computer search short in #470.
func ReadBounded(r io.Reader, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, exitcode.Wrap(exitcode.General, fmt.Errorf("%w: more than %d MB", ErrBodyTooLarge, max>>20))
	}
	return data, nil
}

// ReadResponseBody reads the full body from an HTTP response, failing with
// ErrBodyTooLarge past MaxResponseBody rather than truncating it.
func ReadResponseBody(resp *http.Response) ([]byte, error) {
	return ReadBounded(resp.Body, MaxResponseBody)
}

// sleepWithContext blocks for the given duration or until the context is cancelled.
func sleepWithContext(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// bodyLogLimit is the maximum number of body bytes written to stderr at -vvv.
const bodyLogLimit = 64 << 10 // 64 KB

// BodyLogLimit is the truncation cap used by LogBody.
const BodyLogLimit = bodyLogLimit

// LogHeaders is the exported alias of logHeaders, callable from other packages
// that wrap HTTP transports (e.g. the Platform Gateway client wired through
// the SDK).
func LogHeaders(w io.Writer, h http.Header, redactAuth bool) {
	logHeaders(w, h, redactAuth)
}

// TraceWireHeaders and ResponseWireHeaders are the exported aliases of
// traceWireHeaders and responseWireHeaders, for the same wrapped transports.
func TraceWireHeaders(ctx context.Context, w io.Writer, afterHeaders func()) context.Context {
	return traceWireHeaders(ctx, w, afterHeaders)
}

// ResponseWireHeaders is responseWireHeaders.
func ResponseWireHeaders(resp *http.Response) http.Header {
	return responseWireHeaders(resp)
}

// LogBody is the exported alias of logBody.
func LogBody(w io.Writer, data []byte) {
	logBody(w, data)
}

// RedactTokenBody, RedactCredentialBody and RedactBodyForLog are one rule,
// redact.Body, under the names this package's callers already use.
func RedactTokenBody(data []byte) []byte { return redact.Body(data) }

// RedactCredentialBody is redact.Body.
func RedactCredentialBody(data []byte) []byte { return redact.Body(data) }

// RedactBodyForLog is redact.Body, for transports wrapped outside this package
// (the Platform Gateway client wired through the SDK).
func RedactBodyForLog(data []byte) []byte { return redact.Body(data) }

// logHeaders prints HTTP headers to w in sorted order. A Cookie or Set-Cookie
// value is always replaced with "[redacted]", since a session cookie
// authenticates the same as the token, and so is Authorization when redactAuth
// is true.
func logHeaders(w io.Writer, h http.Header, redactAuth bool) {
	keys := make([]string, 0, len(h))
	for k := range h {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		_, _ = fmt.Fprintf(w, "    %s: %s\n", k, headerLogValue(k, strings.Join(h[k], ", "), redactAuth))
	}
}

// headerLogValue is v, or "[redacted]" where k carries a credential.
func headerLogValue(k, v string, redactAuth bool) string {
	if redactAuth && strings.EqualFold(k, "Authorization") || strings.EqualFold(k, "Cookie") || strings.EqualFold(k, "Set-Cookie") {
		return "[redacted]"
	}
	return v
}

// traceWireHeaders returns ctx with a trace that prints every request header as
// the transport writes it, in wire order, then calls afterHeaders.
//
// req.Header is not the wire: net/http adds Host, Content-Length or
// Transfer-Encoding: chunked, and Accept-Encoding itself, and HTTP/2 reports its
// pseudo-headers (:authority, :method, ...), so a dump of the map shows none of
// the framing or protocol a request actually went out with. A trace sees what
// was written. Authorization and cookies are redacted as in logHeaders.
func traceWireHeaders(ctx context.Context, w io.Writer, afterHeaders func()) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteHeaderField: func(key string, value []string) {
			_, _ = fmt.Fprintf(w, "    %s: %s\n", key, headerLogValue(key, strings.Join(value, ", "), true))
		},
		WroteHeaders: afterHeaders,
	})
}

// responseWireHeaders is resp.Header plus the framing net/http lifts out of it:
// a chunked response's Transfer-Encoding is moved to resp.TransferEncoding.
func responseWireHeaders(resp *http.Response) http.Header {
	h := resp.Header.Clone()
	if h == nil {
		h = http.Header{}
	}
	if len(resp.TransferEncoding) > 0 && h.Get("Transfer-Encoding") == "" {
		h.Set("Transfer-Encoding", strings.Join(resp.TransferEncoding, ", "))
	}
	return h
}

// StatusError maps an HTTP error response to the same structured exit error Do
// would have returned. For callers that opted a status out of that mapping with
// registry.WithAllowedStatuses and then decided the response was a genuine
// failure after all — so the error text and hint stay in one place.
func StatusError(status int, method, path string, body []byte) error {
	return httpStatusError(status, method, path, body)
}

// httpStatusError maps an HTTP error response to a structured exit error with a
// short message and a separate remediation Hint (surfaced on stderr and in the
// JSON error envelope).
func httpStatusError(status int, method, path string, body []byte) error {
	switch status {
	case http.StatusUnauthorized:
		return exitcode.New(exitcode.Authentication,
			fmt.Sprintf("authentication failed (HTTP 401): %s", redact.Body(body))).
			WithHint("run 'jamf-cli config validate', or check JAMF_TOKEN / client credentials")
	case http.StatusForbidden:
		if note := edgeBlockedNote(body); note != "" {
			return exitcode.New(exitcode.PermissionDenied,
				"request blocked at the Jamf gateway edge (HTTP 403), before it reached Jamf").
				WithHint(note)
		}
		return exitcode.New(exitcode.PermissionDenied,
			fmt.Sprintf("permission denied (HTTP 403): %s", redact.Body(body))).
			WithHint(withGatewayUnservedNote(forbiddenHint(method, path), method, path, body))
	case http.StatusNotFound:
		return exitcode.New(exitcode.NotFound,
			fmt.Sprintf("resource not found (HTTP 404): %s %s", method, path)).
			WithHint(withGatewayUnservedNote(
				"run the matching 'list' command to see valid IDs/names",
				method, path, body))
	case http.StatusTooManyRequests:
		return exitcode.New(exitcode.RateLimited,
			"rate limited (HTTP 429): server is throttling requests").
			WithHint("retry shortly, or lower batch concurrency")
	case http.StatusGatewayTimeout:
		// The edge gave up waiting for Jamf Pro — CloudFront in front of the
		// platform gateway does so at 90s. The body is the edge's own HTML
		// page and says nothing about the request, so it is not repeated.
		return serverTimeoutError(method, fmt.Errorf("gateway timeout (HTTP 504) on %s %s", method, path))
	default:
		if reason := classicHTMLErrorReason(body); reason != "" {
			return exitcode.New(exitcode.General,
				fmt.Sprintf("request failed (HTTP %d): %s", status, reason))
		}
		return exitcode.Wrap(exitcode.General, fmt.Errorf("request failed (HTTP %d): %s", status, redact.Body(body)))
	}
}

// classicHTMLErrorReason pulls the one useful sentence out of a Classic API
// error, or returns "" when the body is not one of its HTML status pages.
//
// The Classic API reports a refused write as an HTML page rather than JSON,
// and the reason it carries is specific and actionable — "Error: Unable to
// match computer group", "Error: Mobile device groups cannot be assigned to an
// macOS profile", "Unable to update the database". Passing the page through
// verbatim buried that in ~400 bytes of markup and inline CSS, which in a JSON
// error envelope arrives as one escaped line; every scope and classic-write
// failure read as a wall of noise with the answer in the middle of it.
//
// The page's shape is stable: a styled <p> carrying the HTTP status name, a
// bare <p> carrying the reason, then a bare <p> of boilerplate links. So the
// attribute-less paragraphs are the candidates, minus the boilerplate. When
// nothing matches, the caller falls back to the raw body rather than swallowing
// a page this does not recognise.
func classicHTMLErrorReason(body []byte) string {
	if !bytes.Contains(body, []byte("<title>Status page</title>")) {
		return ""
	}
	var reasons []string
	for _, m := range bareParagraphRe.FindAllSubmatch(body, -1) {
		text := strings.TrimSpace(stripTagsRe.ReplaceAllString(string(m[1]), ""))
		text = strings.Join(strings.Fields(text), " ")
		if text == "" || strings.Contains(text, "technical details") || strings.Contains(text, "continue your visit") {
			continue
		}
		reasons = append(reasons, text)
	}
	return strings.Join(reasons, "; ")
}

// bareParagraphRe matches a <p> with no attributes — the Classic status page
// styles its status-name paragraph and leaves the reason unstyled.
var bareParagraphRe = regexp.MustCompile(`(?s)<p>(.*?)</p>`)

// stripTagsRe removes the <a> and <br> markup the boilerplate paragraph holds.
var stripTagsRe = regexp.MustCompile(`<[^>]*>`)

// edgeBlockedNote recognises a CloudFront/WAF refusal and returns a hint for it,
// or "" when the body is not one.
//
// The GA gateway sits behind CloudFront, and its WAF refuses some requests before
// Jamf ever sees them. Left alone this surfaces as "permission denied (HTTP 403)"
// with a full HTML page dumped into the message and a hint telling the operator
// to check their API role — wrong twice over: the credential is fine, and no role
// change will help.
//
// The tell is the response body: an HTML error page carrying CloudFront's own
// wording. There is also a "Server: CloudFront" header, but it is not available
// here and the body is unambiguous, which keeps this a pure function.
//
// Known triggers, wire-established 2026-08-28 against EU:
//
//   - "file://" anywhere in the request body. Verified as a 2x2 where that
//     substring was the only variable. A legitimate value in Jamf Classic
//     payloads — a dock item's path is exactly where it belongs — so this
//     refuses real requests.
//   - .pkg upload content, matched inside the xar table of contents.
//   - A burst of writes, seemingly rate- or volume-based: 13 Classic creates
//     fired straight after ~440 requests were all refused, and none of them
//     reproduces in isolation.
//
// The hint names all of them and does NOT claim which one fired, because the
// response cannot say: the same page comes back for a content match and for a
// volume block, with no traceId and nothing identifying the rule. An earlier
// version of this asserted a specific trigger inferred from probes run inside a
// volume block, and the correlation was spurious.
//
// Deliberately no client-side workaround. Rewriting a caller-supplied body to
// dodge a WAF rule would be silent, lossy on a path where the content is
// meaningful, and would go on happening after the rule was fixed.
func edgeBlockedNote(body []byte) string {
	if !bytes.Contains(body, []byte("Request blocked")) &&
		!bytes.Contains(body, []byte("The request could not be satisfied")) {
		return ""
	}
	// The response is CloudFront's page, so it cannot say which rule fired —
	// name every known trigger and let the caller match on what they sent.
	return "This is the gateway's CDN/WAF, not Jamf and not your API privileges, so no role change will help. " +
		"Known triggers: \"file://\" anywhere in the request body (a legitimate value in some Classic payloads), .pkg upload content, and a burst of writes. " +
		"The response cannot say which one fired. There is no client-side fix — retry a single request cold, and report it to Jamf."
}

// isGatewayPath reports whether a path is in gateway form. The rewrite to
// /pro/ or /proclassic/ happens before a request is sent and those prefixes
// exist only in gateway mode, so this is also the answer to "were these
// credentials a platform gateway credential" — no flag needs threading down
// here.
func isGatewayPath(path string) bool {
	return strings.HasPrefix(path, "/pro/") || strings.HasPrefix(path, "/proclassic/")
}

// forbiddenHint names the permission a 403 wanted, in the vocabulary that
// matches the credential that sent the request.
//
// The two are not interchangeable and neither is derivable from the other. A
// Jamf Pro instance enforces API-role privileges ("Read Categories"), granted in
// Jamf Pro; the gateway enforces GA capability permissions (categories:read),
// granted in Jamf Account when the API integration is created, and the GA
// consolidation folded several privileges into one capability. So a gateway 403
// answered with Jamf Pro privilege names sends the operator to a console where
// the grant it names does not exist — which is the same class of wrong answer as
// the unrouted-endpoint 403 that gatewayUnservedNote exists for.
//
// The command's own jamf:privileges annotation is deliberately not used here:
// it is the Jamf Pro vocabulary for a Pro command, and a hand-written command
// fanning out over many endpoints carries one annotation for the whole batch,
// where only the request knows which endpoint was refused.
func forbiddenHint(method, path string) string {
	if !isGatewayPath(path) {
		return "the authenticated account lacks the required API privileges; check its API role"
	}
	if hint := privileges.Hint(gateway.Scopes(method, path)); hint != "" {
		return hint
	}
	return privileges.GatewayFallbackHint()
}

// withGatewayUnservedNote appends an explanation when a failure looks like the
// platform gateway declining to serve a Jamf Pro or Classic namespace it does
// not expose.
//
// The gateway's answer for a path it does not route is 403 BAD_PERMISSIONS or
// Tyk's bare "404 page not found", and neither says anything about the gateway
// — 403 BAD_PERMISSIONS in particular is exactly what a real missing privilege
// looks like, so an operator reads it as "grant me the privilege" and goes
// looking for a role that will never help.
//
// This is the response-side half of the pair. The other half refuses an
// Unserved command before it is sent (checkGatewayCoverage in
// internal/commands/root.go), which is the better error because it names the
// command rather than the URL. This half still matters for two reasons: the
// Undeclared level is deliberately not refused, and a hand-written command that
// fans out over many endpoints — pro overview makes ~41 calls, pro backup and
// pro diff more — carries one command annotation for a whole batch, so only the
// request itself knows which endpoint was refused.
//
// The note is APPENDED rather than substituted, deliberately. Both signals can
// legitimately mean what they normally mean — a 404 for a deployment ID that
// really is gone, a 403 for a role that really is short a privilege — so the
// cost of a false positive has to be one extra sentence, never a confidently
// wrong exclusive answer. The path is already the rewritten gateway one by the
// time this is called, and /pro/ and /proclassic/ only exist in gateway mode, so
// no gateway flag needs threading down here.
func withGatewayUnservedNote(hint, method, path string, body []byte) string {
	if !isGatewayPath(path) {
		return hint
	}
	note := gateway.NoteForRequest(method, path)
	if note == "" {
		return hint
	}
	// Tyk's unrouted 404 is a plain-text page, not a JSON envelope; a JSON body
	// means the request reached Jamf Pro and the 404 is about the resource.
	if bytes.Contains(body, []byte("404 page not found")) ||
		bytes.Contains(body, []byte("BAD_PERMISSIONS")) ||
		len(bytes.TrimSpace(body)) == 0 {
		return strings.TrimRight(hint, ". ") + ". " + note
	}
	return hint
}

// logBody prints body bytes to w indented by four spaces. Truncates at bodyLogLimit
// and notes when truncation occurs.
func logBody(w io.Writer, data []byte) {
	if len(data) == 0 {
		return
	}
	truncated := len(data) >= bodyLogLimit
	_, _ = fmt.Fprintf(w, "    %s\n", strings.ReplaceAll(strings.TrimRight(string(data), "\n"), "\n", "\n    "))
	if truncated {
		_, _ = fmt.Fprintf(w, "    [body truncated at %d bytes]\n", bodyLogLimit)
	}
}

// rewritePathForGateway maps an instance API path onto its Jamf Platform
// Gateway namespace.
//
//	/JSSResource/computers        → /proclassic/computers
//	/api/v1/accounts              → /pro/v1/accounts
//	/api/preview/computers        → /pro/preview/computers
//
// There is NO /api segment on the gateway. The GA gateway at
// {region}.api.jamfcloud.com mounts each namespace at the root and answers
// 404 "page not found" — the unknown-namespace tell — for anything under /api;
// the retired {region}.apigw.jamf.com required it. Wire-verified 2026-08-28
// against EU: /pro/v1/categories and /proclassic/categories both answered 200
// on the same credential in the same run where their /api forms answered 404.
// Dropped outright rather than selected per host, the same call as the tenant
// path→header migration below: a second code path nothing exercises is how
// that URL-shape bug went unnoticed for weeks.
//
// The tenant is NOT in the path. Until 2026-08-25 every gateway URL embedded it
// — /api/pro/{version}/tenant/{tenantID}/{resource} — and Tyk resolved the
// request context from `path`; `header` became an allowed source in prod on that
// date (tyk-gateway-management 0793131b, "JSC-73421 Enable header context
// support - Prod") and the published specs dropped the segment in GitOps build
// v1495 in favour of a required X-Tenant-Id header. Both forms answer during the
// transition window, so this follows the platform SDK onto headers only rather
// than keeping a second code path nothing exercises.
func rewritePathForGateway(path string) string {
	if after, ok := strings.CutPrefix(path, "/JSSResource/"); ok {
		return "/proclassic/" + after
	}
	if after, ok := strings.CutPrefix(path, "/JSSResource"); ok {
		return "/proclassic" + after
	}
	// Modern API: /api/v1/..., /api/v2/..., /api/preview/..., etc. The /api the
	// caller-facing path carries is the instance's, not the gateway's — it is
	// replaced by the namespace here, never prefixed onto it.
	if after, ok := strings.CutPrefix(path, "/api/"); ok {
		return "/pro/" + after
	}
	return path
}

// setScopeHeader stamps the gateway scope header on a request. Only in gateway
// mode, and only when there is one to send: a direct-to-instance request is not
// scoped at all, and an organization-scoped gateway credential carries its scope
// in the token rather than a header.
func (c *Client) setScopeHeader(req *http.Request) {
	if !c.gateway {
		return
	}
	if name, value := c.scope.Header(); name != "" {
		req.Header.Set(name, value)
	}
}
