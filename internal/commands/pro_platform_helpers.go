// Copyright 2026, Jamf Software LLC

package commands

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/Jamf-Concepts/jamf-cli/internal/auth"
	jamfclient "github.com/Jamf-Concepts/jamf-cli/internal/client"
	"github.com/Jamf-Concepts/jamf-cli/internal/config"
	"github.com/Jamf-Concepts/jamf-cli/internal/exitcode"
	"github.com/Jamf-Concepts/jamf-cli/internal/httptransport"
	"github.com/Jamf-Concepts/jamf-cli/internal/platform"
	"github.com/Jamf-Concepts/jamf-cli/internal/redact"
	"github.com/Jamf-Concepts/jamf-cli/internal/registry"
	"github.com/Jamf-Concepts/jamf-cli/internal/useragent"
	"github.com/jamf/jamfplatform-go-sdk/jamfplatform"
)

// verboseTransport wraps an http.RoundTripper to mirror the verbose
// logging the Pro HTTP client (internal/client) emits — request/response
// lines at -v, headers at -vv, bodies at -vvv. Plumbed into the SDK via
// WithHTTPClient so spec-generated commands log the same way as hand-written
// Pro commands. Protect, School and Security Cloud take it too, through
// verboseRoundTripper.
//
// It also labels retries, which nothing else can. This transport sits *below*
// retryablehttp, so it already sees every attempt — but a retry sequence came
// out as N identical request/response pairs with nothing saying they were
// retries and no timing, so a bounded 15s of backoff still read as the CLI
// looping or hanging. The SDK's own RequestLogHook does not help here: it emits
// through the SDK's Logger interface, whose LogRequest carries only method, URL
// and body, so the attempt number and the wait cannot travel through it — the
// hook exists for consumers that log *only* via that interface (the Terraform
// provider's tflog, which is not a RoundTripper) and would merely duplicate
// every line for this CLI.
type verboseTransport struct {
	inner http.RoundTripper
	level int

	// plainRetries turns the retry labelling off. It keys on method and URL,
	// which names a request only where the URL does: Protect is GraphQL, so
	// every call is a POST to one URL, and a different query after a failed one
	// would be reported as its retry.
	plainRetries bool

	// lastKey, lastFailed and attempt track consecutive identical requests so a
	// retry can be named as one. Two conditions, both needed:
	//
	//   - Consecutive. retryablehttp re-issues the same method and URL with
	//     nothing interleaved, so a different request in between resets it.
	//   - The previous attempt failed. retryablehttp only retries a failure, so
	//     a repeat after a 2xx is a fresh call however identical it looks —
	//     labelling it a retry is a confident lie about what the gateway did.
	//     Without this, a command that legitimately re-issues one request (a
	//     poll, or a --name lookup followed by a list of the same collection)
	//     reported "(retry 1, waited 0s)". Cheap to get right, because this
	//     transport sees the response the retry decision is made on.
	//
	// Not concurrency-guarded: the SDK drives one request at a time per
	// transport, and a racing command would only mislabel a log line.
	lastKey    string
	lastFailed bool
	attempt    int
	lastSent   time.Time
}

// verboseRoundTripper wraps rt in a verboseTransport at the -v level the user
// asked for, and returns rt itself when they asked for none. A nil rt is
// http.DefaultTransport, which is what a nil http.Client.Transport means.
//
// For a retryablehttp client, wrap the client's inner transport rather than the
// StandardClient built over it: that wrapper sits below the retry loop, so every
// attempt is logged rather than only the call.
func verboseRoundTripper(rt http.RoundTripper, plainRetries bool) http.RoundTripper {
	if verboseLevel == 0 {
		return rt
	}
	if rt == nil {
		rt = http.DefaultTransport
	}
	return &verboseTransport{inner: rt, level: verboseLevel, plainRetries: plainRetries}
}

func (t *verboseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.level >= 1 {
		key := req.Method + " " + req.URL.String()
		reqNote := jamfclient.RequestNote(req.ContentLength, req.Body != nil && req.Body != http.NoBody)
		if !t.plainRetries && key == t.lastKey && t.lastFailed {
			t.attempt++
			fmt.Fprintf(os.Stderr, "--> %s %s%s (retry %d, waited %s)\n",
				req.Method, redact.URL(req.URL), reqNote, t.attempt, time.Since(t.lastSent).Round(100*time.Millisecond))
		} else {
			t.lastKey, t.attempt = key, 0
			fmt.Fprintf(os.Stderr, "--> %s %s%s\n", req.Method, redact.URL(req.URL), reqNote)
		}
		t.lastSent = time.Now()
	}
	// Headers are traced where the bottom transport writes them rather than
	// dumped from req.Header, which holds neither Host, Content-Length,
	// Transfer-Encoding nor, on h2, the pseudo-headers. The trace rides the
	// request context, so it fires for the request that is actually sent, below
	// the SDK's own transports. The body is logged after the headers, or after
	// the round trip when nothing was written (a dial failure, a stub).
	var loggedBody []byte
	var bodyOnce sync.Once
	logRequestBody := func() {
		bodyOnce.Do(func() {
			if loggedBody != nil {
				jamfclient.LogBody(os.Stderr, loggedBody)
			}
		})
	}
	if t.level >= 2 {
		req = req.WithContext(jamfclient.TraceWireHeaders(req.Context(), os.Stderr, logRequestBody))
	}
	if t.level >= 3 && req.Body != nil && req.Body != http.NoBody {
		raw, err := io.ReadAll(io.LimitReader(req.Body, jamfclient.BodyLogLimit))
		_ = req.Body.Close()
		if err == nil {
			// Redacted, unlike before: the response side was already redacted
			// and the request side was not, which is backwards for the one
			// body guaranteed to carry a secret. The SDK's token exchange runs
			// through this transport, and clientcredentials.Config's
			// auto-detect AuthStyle retries with AuthStyleInParams after any
			// first-attempt error — so a rotated secret, the WAF 403 or a 5xx
			// is followed by an attempt whose form body carries client_secret
			// in plaintext.
			loggedBody = jamfclient.RedactBodyForLog(raw)
			req.Body = io.NopCloser(bytes.NewReader(raw))
			req.ContentLength = int64(len(raw))
		}
	}

	sentAt := time.Now()
	resp, err := t.inner.RoundTrip(req)
	elapsed := time.Since(sentAt)
	logRequestBody()
	if err != nil {
		// A transport-level error is retryable, so the next identical request
		// is a retry.
		t.lastFailed = true
		return resp, err
	}
	t.lastFailed = resp.StatusCode >= 400

	if t.level >= 1 {
		fmt.Fprintf(os.Stderr, "<-- %s %s%s\n", resp.Proto, termSafe(resp.Status), jamfclient.ResponseNote(elapsed, resp))
		jamfclient.TrackBody(os.Stderr, resp, sentAt)
	}
	if t.level >= 2 {
		jamfclient.LogHeaders(os.Stderr, jamfclient.ResponseWireHeaders(resp), false)
	}
	if t.level >= 3 && resp.Body != nil {
		preview, _ := io.ReadAll(io.LimitReader(resp.Body, jamfclient.BodyLogLimit))
		jamfclient.LogBody(os.Stderr, jamfclient.RedactBodyForLog(preview))
		// Replay the preview ahead of the rest of the body. Closing the original
		// and handing back the preview alone cut every response past the log
		// limit short for the command that consumed it.
		resp.Body = &replayedBody{Reader: io.MultiReader(bytes.NewReader(preview), resp.Body), Closer: resp.Body}
	}
	return resp, nil
}

// replayedBody is a response body whose first bytes were read for logging: it
// reads them again, then the rest, and closes the original.
type replayedBody struct {
	io.Reader
	io.Closer
}

// identityEncodingOnWrites asks for an uncompressed response on mutating
// requests.
//
// The gateway has a bug worth working around rather than living with: whenever
// a create response is gzipped it answers `"href": null` AND drops the Location
// header, and returns both when it is not — deterministic, wire-verified 3/3
// each way on POST /ztna/apps. Go's net/http sets Accept-Encoding: gzip on
// every request and decompresses transparently, so every create through this
// CLI saw null and the id was the only usable field in a response whose schema
// declares href required. Setting the header explicitly opts out of Go's
// transparent gzip (it only compresses/decompresses when it owns the header),
// which is safe here because a mutation's response body is a handful of bytes.
// Reads keep gzip: a full list is exactly where it earns its keep.
type identityEncodingOnWrites struct{ inner http.RoundTripper }

func (t *identityEncodingOnWrites) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch:
		if req.Header.Get("Accept-Encoding") == "" {
			req = req.Clone(req.Context())
			req.Header.Set("Accept-Encoding", "identity")
		}
	}
	return t.inner.RoundTrip(req)
}

// dryRunGuardTransport refuses to send a mutating platform request when
// --dry-run is set.
//
// It is a backstop, not the mechanism: generated commands report the request and
// return before reaching the transport (see platform.ReportDryRun), because only
// the command knows the success status its caller asserts. What is left are the
// hand-written platform commands — blueprints apply/clone/deploy/import-profile
// and friends — which orchestrate several calls through SDK subpackages and have
// no such gate. Before this they wrote for real under a flag that promised a
// preview, so failing loudly is the conservative reading: nothing is sent, the
// exit code is non-zero, and the message says which request was refused.
//
// The token endpoint is exempt: authenticating is not a change, and refusing it
// would make -n fail before it could report anything.
type dryRunGuardTransport struct{ inner http.RoundTripper }

func (t *dryRunGuardTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	switch req.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
	default:
		if !strings.Contains(req.URL.Path, "/auth/token") {
			// A synthetic response, not an error: the SDK's retry client treats a
			// transport error (resp == nil) as always retryable, so refusing by
			// error made -n hang through five attempts of backoff before saying
			// anything. A 412 is a status isRetryableWriteStatus will not retry,
			// and it carries the reason in the envelope the transport already
			// knows how to report.
			return dryRunRefusal(req, req.Method+" "+req.URL.Path), nil
		}
	}
	return t.inner.RoundTrip(req)
}

// dryRunRefusal is the response a --dry-run guard answers a write with: a 412
// carrying a DRY_RUN code, a status neither the Platform SDK's retry loop nor
// sdkRetryPolicy re-sends.
func dryRunRefusal(req *http.Request, what string) *http.Response {
	msg := fmt.Sprintf("refused %s: --dry-run is set and this command has no preview mode. Re-run without -n to apply.", what)
	envelope, _ := json.Marshal(map[string]any{
		"httpStatus": http.StatusPreconditionFailed,
		"errors":     []map[string]string{{"code": "DRY_RUN", "description": msg}},
	})
	return &http.Response{
		StatusCode: http.StatusPreconditionFailed,
		Status:     "412 Precondition Failed",
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(envelope)),
		Request:    req,
	}
}

// requirePlatformClient returns an error if the Platform SDK client is not
// available. Platform commands call this at the top of RunE so users get a
// clear message instead of a nil-pointer panic.
func requirePlatformClient(cliCtx *registry.CLIContext) error {
	if cliCtx.PlatformSDKClient == nil {
		// The same wrapped sentinel the generated commands' gate returns, so
		// AnnotateScopeLevelError can explain a withheld scope level on either.
		return platform.RequirePlatformClient(nil)
	}
	return nil
}

// newPlatformSDKClient constructs a *jamfplatform.Client used by all platform
// command code (both hand-written and spec-generated). The SDK transport
// handles auth, retry, and tenant injection; hand-written commands construct
// SDK subpackage clients per call (cheap — they share this transport).
//
// The retired-host refusal lives here, in the constructor, rather than at each
// caller: it is the one place every path that builds a platform client must
// pass through, and two of those paths did not have it. ResolveAuthForProfile
// checked it and the `security` and `school` resolvers did not, because
// PersistentPreRunE returns early for both products — so a profile still
// naming `{region}.apigw.jamf.com` reached the gateway-served Security Cloud
// commands and `school blueprints` and failed inside the token exchange, which
// is exactly the symptom the refusal exists to replace. A guard on a
// constructor cannot be forgotten by the next caller; a guard beside one
// caller can.
func newPlatformSDKClient(url, clientID, clientSecret string, scope auth.Scope, showSpinner bool) (*jamfplatform.Client, error) {
	if err := refuseRetiredGatewayURL(url); err != nil {
		return nil, err
	}
	// Recorded here, not beside a caller, for the same reason
	// refuseRetiredGatewayURL is: this is the one constructor every platform
	// path calls, and a guard on it cannot be forgotten by the next caller.
	// Read by annotateScopeLevelError and scopeMismatchHint, both of which run
	// after Execute returns and have no config to re-resolve from.
	resolvedPlatformScope = scope
	opts := []jamfplatform.Option{
		jamfplatform.WithUserAgent(useragent.String()),
	}
	// Exactly one scope option, or none: the SDK treats both-set as a mistake
	// and lets environment win, and an organization-scoped credential wants
	// neither — the gateway reads its scope from the access token.
	switch scope.Kind {
	case auth.ScopeEnvironment:
		if scope.ID != "" {
			opts = append(opts, jamfplatform.WithEnvironmentID(scope.ID))
		}
	case auth.ScopeTenant:
		if scope.ID != "" {
			opts = append(opts, jamfplatform.WithTenantID(scope.ID))
		}
	}

	if cacheDir, _ := os.UserCacheDir(); cacheDir != "" {
		opts = append(opts, jamfplatform.WithFileTokenCache(filepath.Join(cacheDir, "jamf-cli")))
	}

	// A plain *http.Client, deliberately: the SDK wraps whatever is injected
	// here in its OWN retryablehttp client (WithHTTPClient sets
	// retry.HTTPClient), so a retry client passed in becomes an inner retry
	// loop nested inside the SDK's outer one, and its policy wins on the
	// attempts it makes. That cost two real bugs. retryablehttp's default
	// policy retries a 5xx on any method, so a POST that answered 500 was
	// re-sent — four attempts against an endpoint whose write may already have
	// committed, which is how one command creates N objects. And its default
	// ErrorHandler drains the final response and returns a synthetic
	// "giving up after N attempt(s)", discarding the body: the traceId a 500
	// has to be reported with was gone from the error and from -vv alike.
	// The SDK's own client gets both right (isRetryableWriteStatus refuses to
	// retry POST/PATCH on a 500; PassthroughErrorHandler keeps the real
	// *APIResponseError), so the fix is to stop shadowing it.
	//
	// No http.Client.Timeout. It was a whole-request bound, which cuts off a
	// healthy long body and sat at 120s, under the 180s the gateway allows a
	// write (issue 487). Each request is bounded by method instead, on the wait
	// for response headers alone (activeTimeouts: a read 120s, a write 200s, or
	// what --timeout asks), the way the Platform SDK and the Terraform provider
	// bound theirs. The same wrapper sends a timed-out read again, since the
	// SDK refuses to retry any timeout after the send. A page of a walk is
	// skipped: the walk shrinks it instead (registry.WithPageWalk).
	// httptransport.New carries the HTTP/2 PING that notices a dead path, which
	// the whole-request timeout used to do bluntly.
	jar, _ := cookiejar.New(nil)
	stdClient := &http.Client{Jar: jar}
	stdClient.Transport = &identityEncodingOnWrites{inner: httptransport.NewTimeoutTransport(
		httptransport.NewFor(activeTimeouts), activeTimeouts,
		func(r *http.Request) bool { return registry.IsPageWalk(r.Context()) },
		noteTimeoutRetry,
	)}
	if dryRun {
		stdClient.Transport = &dryRunGuardTransport{inner: stdClient.Transport}
	}
	if verboseLevel > 0 {
		stdClient.Transport = &verboseTransport{inner: stdClient.Transport, level: verboseLevel}
	}
	if showSpinner {
		stdClient.Transport = &spinnerTransport{inner: stdClient.Transport}
	}
	opts = append(opts, jamfplatform.WithHTTPClient(stdClient))

	// No fixed gap between requests, as the Terraform provider runs it. The
	// SDK's 100ms default is a read-after-write cushion, not a rate-limit
	// control: its pacing on x-ratelimit-* keeps a client under the gateway's
	// limit with the interval at 0 (v1.6.1), and at 100ms a serial walk of
	// thousands of requests would spend minutes waiting.
	opts = append(opts, jamfplatform.WithMinRequestInterval(0))

	return jamfplatform.NewClient(url, clientID, clientSecret, opts...), nil
}

// jsonShaped rebuilds v from its own JSON encoding, so a YAML document
// rendered from the result carries the same keys and the same shapes as the
// JSON one.
//
// yaml.v3 honours neither `json` tags nor encoding/json's treatment of
// json.RawMessage. It matches the lower-cased Go field name, so
// `activationPredicate` was written `activationpredicate`, which nothing reads
// back; and a json.RawMessage is a []byte to it, so a blueprint component's
// configuration was written as a sequence of the integer bytes of its own JSON
// text (`- 123`, `- 34`, …) rather than as the object those bytes spell.
// encoding/json has a case for both, so going through it settles both.
//
// It is the same normalisation the Pro generated commands already do in
// printScaffoldOutput, which starts from a JSON string and so never had the
// defect.
func jsonShaped(v any) (any, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("marshalling output: %w", err)
	}
	var shaped any
	if err := json.Unmarshal(data, &shaped); err != nil {
		return nil, fmt.Errorf("marshalling output: %w", err)
	}
	return shaped, nil
}

// printScaffold marshals the given value to stdout, respecting the -o flag.
// Used by apply commands with --scaffold to show the expected input structure.
func printScaffold(v any) error {
	switch outputFmt {
	case "yaml":
		shaped, err := jsonShaped(v)
		if err != nil {
			return err
		}
		enc := yaml.NewEncoder(os.Stdout)
		enc.SetIndent(2)
		if err := enc.Encode(shaped); err != nil {
			return err
		}
		return enc.Close()
	default:
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		return enc.Encode(v)
	}
}

// resolveScope returns the level the active profile's integration is scoped to,
// and the identifier naming it.
//
// The three levels are mutually exclusive — an integration is created at one of
// them in Jamf Account, and the credential carries that choice — so this
// resolves to exactly one. Environment is the level to prefer; tenant is what
// Jamf Account calls the legacy method for integrations without a platform
// environment; organization-scoped credentials name neither, and the gateway
// resolves them from the access token.
//
// Precedence is flag, then env var, then the profile — the same ladder
// resolveAuth applies to every other credential input, so `--tenant-id B`
// against a profile holding tenant A retargets it the way `JAMF_TENANT_ID=B`
// already did. Reading only the env vars was worse than not honouring the flag
// at all: the `security` product never reaches ResolveAuthForProfile, so
// nothing on that path read the flag, and `--tenant-id B security device-groups
// delete <id>` deleted in the profile's tenant A and exited 0 with nothing in
// the output naming the tenant it used. --url is honoured here, so the two
// documented ways to override a profile's scope disagreed and only the failing
// one was silent.
//
// Environment wins over tenant when both are somehow present, matching the
// SDK's own precedence; a source naming both is rejected earlier, by
// checkScopeConflict, since the pair is a configuration mistake rather than a
// combination worth resolving silently.
func resolveScope(cfg *config.Config, profileName string) auth.Scope {
	resetPlatformScopeRecords()
	if environmentID != "" {
		return auth.EnvironmentScope(environmentID)
	}
	if tenantID != "" {
		return auth.TenantScope(tenantID)
	}
	if id := os.Getenv("JAMF_ENVIRONMENT_ID"); id != "" {
		return auth.EnvironmentScope(id)
	}
	if id := os.Getenv("JAMF_TENANT_ID"); id != "" {
		return auth.TenantScope(id)
	}
	if cfg == nil {
		return auth.Scope{}
	}
	// GetProfile resolves an empty name to the default profile, which the
	// caller may not have expanded yet.
	p, resolvedName, err := config.GetProfile(cfg, profileName)
	if err != nil {
		return auth.Scope{}
	}
	// resolvedName, not profileName: an empty -p resolves to default-profile
	// here, and passing the empty string on made the rules below read as "there
	// is no profile" — which dropped the scope of every default-profile user
	// rather than only of a spliced credential, and left the note with no
	// profile to name.
	//
	// Everything from here is the profile's, and a profile's level only applies
	// to the profile's own credentials. Both branches are dropped, not one:
	// neither a tenant nor an environment ID belonging to another integration
	// may be attached, and an organization-scoped credential must send no scope
	// header at all. See profileScopeAppliesTo.
	//
	// p.ClientID is passed rather than re-read from config, because the rule has
	// to compare the invocation's client ID against the one the profile names:
	// `client-id: env:JAMF_CLIENT_ID` is a documented profile shape whose
	// variable must be set for the profile to resolve its own credential, and a
	// rule keyed on the bare presence of a client ID read every such profile as
	// a foreign credential and dropped its scope.
	if !profileScopeAppliesTo(resolvedName, p.ClientID) {
		switch {
		case p.EnvironmentID != "":
			recordWithheldProfileScope(resolvedName, "environment", p.EnvironmentID)
		case p.TenantID != "":
			recordWithheldProfileScope(resolvedName, "tenant", p.TenantID)
		}
		return auth.Scope{}
	}
	if p.EnvironmentID != "" {
		return auth.EnvironmentScope(p.EnvironmentID)
	}
	return auth.TenantScope(p.TenantID)
}

// checkScopeConflict rejects a profile that names two levels at once.
//
// A credential is minted against one level, and the gateway refuses the other
// level's header with 403 OWNERSHIP_FORBIDDEN even when both IDs belong to the
// same customer. So there is no reading of "environment-id and tenant-id" that
// works: one of them is guaranteed to be wrong for this credential, and picking
// by precedence would report that as a permission error from whichever half
// lost.
func checkScopeConflict(cfg *config.Config, profileName string) error {
	// Flags first, then env vars: both override the profile, so a pair supplied
	// at either level is the same mistake one level up. Checking only the
	// profile let `--tenant-id … --environment-id …` and the JAMF_* pair
	// through to a request built from whichever won.
	if tenantID != "" && environmentID != "" {
		return exitcode.New(exitcode.Usage, fmt.Sprintf(
			"--environment-id (%s) and --tenant-id (%s) are both set\n\n"+
				"An API integration is created at one level — organization, platform environment, or\n"+
				"tenant — and its credential only works with that level's header. Pass only the one\n"+
				"this credential was created for.",
			environmentID, tenantID))
	}
	// A flag that names one level settles it, whatever the environment or the
	// profile says.
	if tenantID != "" || environmentID != "" {
		return nil
	}
	envTenant, envEnvironment := os.Getenv("JAMF_TENANT_ID"), os.Getenv("JAMF_ENVIRONMENT_ID")
	if envTenant != "" && envEnvironment != "" {
		return exitcode.New(exitcode.Usage, fmt.Sprintf(
			"JAMF_ENVIRONMENT_ID (%s) and JAMF_TENANT_ID (%s) are both set\n\n"+
				"An API integration is created at one level — organization, platform environment, or\n"+
				"tenant — and its credential only works with that level's header. Unset whichever one\n"+
				"this credential was not created for.",
			envEnvironment, envTenant))
	}
	// An env var that names one level settles it, whatever the profile says.
	if envTenant != "" || envEnvironment != "" {
		return nil
	}
	if cfg == nil {
		return nil
	}
	p, resolved, err := config.GetProfile(cfg, profileName)
	if err != nil || p == nil {
		return nil
	}
	if p.EnvironmentID == "" || p.TenantID == "" {
		return nil
	}
	return exitcode.New(exitcode.Usage, fmt.Sprintf(
		"profile %q sets both environment-id (%s) and tenant-id (%s)\n\n"+
			"An API integration is created at one level — organization, platform environment, or\n"+
			"tenant — and its credential only works with that level's header. Keep the one this\n"+
			"integration was created for and remove the other, or run 'jamf-cli platform setup'\n"+
			"again for %q.",
		resolved, p.EnvironmentID, p.TenantID, resolved))
}

// securityPlatformSDKClient builds the Platform SDK client that serves the
// gateway-hosted part of Jamf Security Cloud, or returns nil when the profile
// carries no platform credentials.
//
// A nil client with a nil error is a normal outcome: a profile configured only
// for Risk/Device Lifecycle/SSE still gets a working `security` tree, and the
// gateway-served subcommands report what to configure via
// platform.RequirePlatformClient when they run. An error means the credentials
// are present but unusable — today, a profile still naming the retired gateway
// host — which has to be reported rather than degraded into "no credentials
// configured".
func securityPlatformSDKClient(cfg *config.Config, profileName string) (*jamfplatform.Client, error) {
	// Reset here rather than only beside resolveScope below. This function
	// returns nil, nil for a profile with no credentials — one of the two paths
	// resetPlatformScopeRecords' own doc comment names — and that return is
	// *before* the resolveScope call, so on that path a previous resolution's
	// level and withheld record stood. A process that resolves twice then put a
	// sentence about the wrong profile on the second invocation's error.
	resetPlatformScopeRecords()

	url := serverURL
	if url == "" {
		url = os.Getenv("JAMF_URL")
	}
	clientID := os.Getenv("JAMF_CLIENT_ID")
	clientSecret := os.Getenv("JAMF_CLIENT_SECRET")

	if p, _, err := config.GetProfile(cfg, profileName); err == nil {
		if url == "" {
			// PlatformURL first: `school setup` keeps the gateway there because
			// its URL is the School instance. `platform setup` writes the
			// gateway to URL, which the Radar client never reads.
			url = p.PlatformURL
		}
		if url == "" {
			url = p.URL
		}
		// An id/secret pair is atomic — the same splicing hazard the scoped
		// pairs guard against — so the profile fills both or neither.
		//
		// A failed resolve is reported, not swallowed. Discarding it turned a
		// deleted keychain item, a locked login keychain or a moved file: path
		// into "no Jamf Security Cloud credentials configured", which sends the
		// operator to re-enter credentials that were already stored. Both
		// sibling copies — ResolveAuthForProfile and resolveSecurityClient's
		// fillPair — wrap and return; this one is no exception.
		if clientID == "" && clientSecret == "" {
			id, err := config.ResolveSecret(p.ClientID)
			if err != nil {
				return nil, fmt.Errorf("resolving client-id for profile %q: %w", profileName, err)
			}
			secret, err := config.ResolveSecret(p.ClientSecret)
			if err != nil {
				return nil, fmt.Errorf("resolving client-secret for profile %q: %w", profileName, err)
			}
			clientID, clientSecret = id, secret
		}
	}

	if url == "" || clientID == "" || clientSecret == "" {
		return nil, nil
	}
	// A scope is not required: an organization-scoped integration carries its
	// scope in the token. What is required is credentials.
	return newPlatformSDKClient(url, clientID, clientSecret, resolveScope(cfg, profileName), shouldShowSpinner())
}
