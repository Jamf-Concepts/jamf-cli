// Copyright 2026, Jamf Software LLC

package commands

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/Jamf-Concepts/jamf-cli/internal/auth"
	"github.com/Jamf-Concepts/jamf-cli/internal/client"
	"github.com/Jamf-Concepts/jamf-cli/internal/config"
	"github.com/Jamf-Concepts/jamf-cli/internal/exitcode"
	"github.com/Jamf-Concepts/jamf-cli/internal/output"
	"github.com/Jamf-Concepts/jamf-cli/internal/redact"
	"github.com/Jamf-Concepts/jamf-cli/internal/registry"
	"github.com/Jamf-Concepts/jamf-cli/internal/scope"
	"github.com/Jamf-Concepts/jamf-cli/internal/security"
	"github.com/Jamf-Concepts/jamf-cli/internal/spinner"
	"github.com/Jamf-Concepts/jamf-cli/internal/useragent"
	"github.com/Jamf-Concepts/jamf-cli/internal/xmlconv"
	"github.com/Jamf-Concepts/jamfprotect-go-sdk/jamfprotect"
	"github.com/Jamf-Concepts/jamfschool-go-sdk/jamfschool"
)

// Global flags
var (
	profile             string
	outputFmt           string
	quiet               bool
	noHints             bool
	verboseLevel        int
	noInput             bool
	noColor             bool
	environmentID       string
	dryRun              bool
	wide                bool
	compact             bool
	allowPartialFailure bool
	selectFields        []string
	outFile             string
	fieldName           string
	serverURL           string
	token               string
	tokenFile           string
	clientID            string
	clientSecret        string
	tenantID            string
	cliVersion          string // set by NewRootCmd for use by power commands
	noVersionCheck      bool   // skip tenant version compatibility probe
	noUpdateCheck       bool   // skip the newer-jamf-cli-release advisory
)

// cliClient wraps our client to implement registry.HTTPClient
type cliClient struct {
	*client.Client
}

func (c *cliClient) Do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	return c.Client.Do(ctx, method, path, body)
}

// cliOutput wraps our output formatter to implement registry.OutputFormatter
type cliOutput struct {
	*output.Formatter
}

func (o *cliOutput) PrintResponse(resp *http.Response) error {
	body, err := io.ReadAll(io.LimitReader(resp.Body, 100<<20)) // 100 MB limit
	if err != nil {
		return err
	}
	return o.PrintRaw(body)
}

func (o *cliOutput) PrintRaw(data []byte) error {
	// Convert XML to JSON if needed (Classic API responses).
	if xmlconv.IsXML(data) {
		if converted, err := xmlconv.ToJSON(data); err == nil {
			data = converted
		}
	}

	if fieldName == "" {
		return o.Formatter.PrintRaw(data)
	}

	// Parse JSON and extract the named field
	var parsed any
	if err := json.Unmarshal(data, &parsed); err != nil {
		return fmt.Errorf("cannot extract field from non-JSON response")
	}

	// --field names a field of a row, so a single page is read as its rows.
	parsed, _ = output.UnwrapPage(parsed)

	var objects []map[string]any
	switch v := parsed.(type) {
	case []any:
		for _, item := range v {
			if m, ok := item.(map[string]any); ok {
				objects = append(objects, m)
			}
		}
	case map[string]any:
		objects = []map[string]any{v}
	default:
		return fmt.Errorf("cannot extract field %q from scalar value", fieldName)
	}

	w := o.Writer()
	if w == nil {
		w = os.Stdout
	}
	return printFieldValues(w, objects, fieldName, o.Terminal())
}

// printFieldValues writes one extracted value per line for --field.
//
// It takes the writer rather than reaching for os.Stdout, which is what --field
// used to do. That split one report between two destinations: the section
// headers of a multi-section report follow --out-file through the formatter
// while the values went to the terminal, so `--field source --out-file f` left
// f holding a 28-byte header and put 3917 bytes of values on stdout, exit 0.
// With no -o at all, f was 0 bytes, which is the signature issue #349 reports.
//
// Shared by cliOutput.PrintRaw, which parses bytes off the wire first, and by
// printRows, which already holds the rows. Two callers, one extraction, so the
// two cannot disagree about what --field means.
//
// terminal sanitizes each value, and is true only when w is a terminal, so a
// value piped to a script stays byte-faithful.
func printFieldValues(w io.Writer, objects []map[string]any, field string, terminal bool) error {
	parts := strings.Split(field, ".")
	written := 0
	for _, obj := range objects {
		val, ok := walkFieldPath(obj, parts)
		if !ok {
			continue
		}
		text := output.FormatValue(val)
		if terminal {
			text = output.SanitizeTerminal(text)
		}
		if _, err := fmt.Fprintln(w, text); err != nil {
			return err
		}
		written++
	}
	// Reported here rather than at either caller, so the byte route through
	// PrintRaw and the row route through printRows both say it. A --field miss
	// writes nothing at all, so without this `commands --field nosuchfield
	// --out-file f` left f at 0 bytes with both streams empty at exit 0.
	// Not suppressed by --quiet or --no-hints: the formatter's projection-miss
	// note follows the same rule.
	if written == 0 && len(objects) > 0 {
		fmt.Fprintf(os.Stderr, "--field %s matched no field in %d row(s)\n", field, len(objects))
	}
	return nil
}

// walkFieldPath traverses a dot-separated path through nested maps.
// "general.id" on {"general": {"id": 42}} returns (42, true).
func walkFieldPath(obj map[string]any, parts []string) (any, bool) {
	current := any(obj)
	for _, part := range parts {
		m, ok := current.(map[string]any)
		if !ok {
			return nil, false
		}
		current, ok = m[part]
		if !ok {
			return nil, false
		}
	}
	return current, true
}

// stdoutIsTerminal reports whether standard output is an interactive terminal.
// A variable so a test can stand in for a terminal, which go test never has.
var stdoutIsTerminal = func() bool { return output.IsTerminal(os.Stdout.Fd()) }

// buildOutputFormatter assembles the one formatter every command prints
// through, shared by all products and by the auth-skipped commands. It is the
// only sanctioned call to output.New in the tree: a formatter built anywhere
// else receives none of the setters below, so --out-file, --select, --compact,
// --quiet and --no-hints are parsed and then discarded, with no symptom, since
// --out-file still creates the file and the payload still reaches standard
// output. TestNoFileBuildsItsOwnOutputFormatter refuses a second construction
// site, this file included.
func buildOutputFormatter(outFileHandle *os.File, explicitNoColor bool) *output.Formatter {
	formatter := output.New(outputFmt, noColor, wide)
	if outFileHandle != nil {
		formatter.SetWriter(outFileHandle)
	}
	formatter.SetProjector(output.Projector{Compact: compact, Select: selectFields})
	formatter.SetQuiet(quiet)
	formatter.SetNoHints(noHints)
	formatter.SetExplicitNoColor(explicitNoColor)
	formatter.SetTerminal(outFileHandle == nil && stdoutIsTerminal())
	return formatter
}

// shouldShowSpinner reports whether HTTP clients should be wrapped to display
// the loading spinner. The spinner is suppressed when the user has asked for
// quiet output, has opted out of ANSI escapes via NO_COLOR or --no-color, or
// has requested verbose logging (which would interleave with the animation).
func shouldShowSpinner() bool {
	return !quiet && !noColor && verboseLevel == 0
}

// spinnerClient wraps an HTTPClient to show a loading spinner during requests.
type spinnerClient struct {
	inner registry.HTTPClient
}

func (c *spinnerClient) Do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	if spinner.IsSuppressed(ctx) {
		return c.inner.Do(ctx, method, path, body)
	}
	s := spinner.New("Loading...")
	s.Start()
	defer s.Stop()
	return c.inner.Do(ctx, method, path, body)
}

// spinnerTransport wraps an http.RoundTripper to show a loading spinner
// during requests. Used to add spinner support to SDK HTTP clients that
// manage their own transport (e.g., Platform SDK, Protect SDK).
type spinnerTransport struct {
	inner http.RoundTripper
}

func (t *spinnerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if spinner.IsSuppressed(req.Context()) {
		return t.inner.RoundTrip(req)
	}
	s := spinner.New("Loading...")
	s.Start()
	defer s.Stop()
	return t.inner.RoundTrip(req)
}

// dryRunClient wraps an HTTPClient to intercept mutating requests.
// GET/HEAD pass through; POST/PUT/PATCH/DELETE print what would happen
// and return a synthetic empty response.
type dryRunClient struct {
	inner registry.HTTPClient
}

func (c *dryRunClient) Do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	if method == "GET" || method == "HEAD" {
		return c.inner.Do(ctx, method, path, body)
	}

	fmt.Fprintf(os.Stderr, "[dry-run] %s %s\n", method, path)

	if body != nil {
		data, err := io.ReadAll(io.LimitReader(body, 10<<20)) // 10 MB limit
		if err == nil && len(data) > 0 {
			fmt.Fprintf(os.Stderr, "[dry-run] Request body:\n%s\n", redact.Body(data))
		}
	}

	return &http.Response{
		StatusCode: http.StatusOK,
		Body:       io.NopCloser(strings.NewReader("{}")),
		Header:     make(http.Header),
	}, nil
}

// dryRunUploader refuses a streaming upload under --dry-run. Generated upload
// commands report and return before reaching it; it holds the line for any
// upload that has no preview of its own. An upload marked validation-only
// stores nothing and is sent.
type dryRunUploader struct{ inner registry.FileUploader }

func (u dryRunUploader) Upload(ctx context.Context, path string, body io.Reader, contentType string, contentLength int64) (*http.Response, error) {
	if registry.IsValidationOnlyUpload(ctx) {
		return u.inner.Upload(ctx, path, body, contentType, contentLength)
	}
	fmt.Fprintf(os.Stderr, "[dry-run] POST %s (%s, %d bytes)\n", path, contentType, contentLength)
	return nil, exitcode.New(exitcode.General, fmt.Sprintf("refused upload to %s: --dry-run is set and this command has no preview mode. Re-run without -n to apply.", path))
}

// versionCacheEntry holds a single cached tenant version probe result.
type versionCacheEntry struct {
	Version   string    `json:"version"`
	CheckedAt time.Time `json:"checked_at"`
}

const versionCacheTTL = 24 * time.Hour

func versionCachePath() string {
	return filepath.Join(filepath.Dir(config.ConfigPath()), ".version-cache.json")
}

func readVersionCache() map[string]versionCacheEntry {
	data, err := os.ReadFile(versionCachePath())
	if err != nil {
		return nil
	}
	var cache map[string]versionCacheEntry
	if json.Unmarshal(data, &cache) != nil {
		return nil
	}
	return cache
}

func writeVersionCache(profileName, version string) {
	cache := readVersionCache()
	if cache == nil {
		cache = make(map[string]versionCacheEntry)
	}
	cache[profileName] = versionCacheEntry{Version: version, CheckedAt: time.Now().UTC()}
	data, err := json.Marshal(cache)
	if err != nil {
		return
	}
	// Atomic write: temp file then rename to avoid corrupt reads from parallel invocations.
	tmp := versionCachePath() + ".tmp"
	if os.WriteFile(tmp, data, 0o600) == nil {
		_ = os.Rename(tmp, versionCachePath())
	}
}

// proVersionPattern is the shape of a Jamf Pro version ("11.28.0",
// "11.28.0-t1729188960"), with room for a pre-release or build suffix such as
// "-rc.1" or "+abc". The version comes off the wire, is cached and is printed
// on every Pro command, so anything else is dropped rather than sanitized: a
// value carrying terminal escapes is not a version at all.
var proVersionPattern = regexp.MustCompile(`^[0-9]{1,6}(\.[0-9]{1,6}){1,3}([-.+][0-9A-Za-z][0-9A-Za-z.+-]{0,63})?$`)

// checkTenantVersion probes /v1/jamf-pro-version and emits a one-line warning
// to w when the tenant is running an older Jamf Pro than the spec version this
// CLI was generated from. Results are cached per named profile for 24 hours so
// that fast single-shot commands don't pay an extra round-trip on every call.
// Any error (auth failure, timeout, unparseable response) is silently ignored —
// this check must never break a command.
func checkTenantVersion(c registry.HTTPClient, specVersion, profileName string, w io.Writer) {
	if specVersion == "unknown" {
		return
	}

	// Use cached version when available and fresh to avoid a round-trip per command.
	if profileName != "" {
		if cache := readVersionCache(); cache != nil {
			if entry, ok := cache[profileName]; ok && time.Since(entry.CheckedAt) < versionCacheTTL && proVersionPattern.MatchString(entry.Version) {
				if compareProVersions(entry.Version, specVersion) < 0 {
					_, _ = fmt.Fprintf(w, "warning: tenant is on Jamf Pro %s; this CLI was built against %s — some commands may not be available\n", entry.Version, specVersion)
				}
				return
			}
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	resp, err := c.Do(ctx, "GET", "/v1/jamf-pro-version", nil)
	if err != nil {
		return
	}
	defer func() { _ = resp.Body.Close() }()

	var result struct {
		Version string `json:"version"`
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512))
	if err != nil || json.Unmarshal(body, &result) != nil || !proVersionPattern.MatchString(result.Version) {
		return
	}

	if profileName != "" {
		writeVersionCache(profileName, result.Version)
	}

	if compareProVersions(result.Version, specVersion) < 0 {
		_, _ = fmt.Fprintf(w, "warning: tenant is on Jamf Pro %s; this CLI was built against %s — some commands may not be available\n", result.Version, specVersion)
	}
}

// compareProVersions compares two Jamf Pro version strings (e.g. "11.28.0").
// Returns -1 if a < b, 0 if equal, 1 if a > b. Any non-numeric suffix is
// stripped before comparison (e.g. "11.28.0-t1234" → "11.28.0").
func compareProVersions(a, b string) int {
	parse := func(v string) [3]int {
		// Strip build suffix at first non-digit/dot character.
		end := len(v)
		for i, c := range v {
			if c != '.' && (c < '0' || c > '9') {
				end = i
				break
			}
		}
		v = v[:end]
		parts := strings.SplitN(v, ".", 3)
		var n [3]int
		for i, p := range parts {
			if i >= 3 {
				break
			}
			for _, c := range p {
				if c >= '0' && c <= '9' {
					n[i] = n[i]*10 + int(c-'0')
				}
			}
		}
		return n
	}
	av, bv := parse(a), parse(b)
	for i := range av {
		if av[i] < bv[i] {
			return -1
		}
		if av[i] > bv[i] {
			return 1
		}
	}
	return 0
}

// AuthParams holds all auth-related inputs for profile resolution.
// Enables callers (like diff) to resolve multiple profiles independently.
type AuthParams struct {
	Profile      string
	ServerURL    string
	Token        string
	TokenFile    string
	TokenStdin   bool
	ClientID     string
	ClientSecret string
	// TenantID and EnvironmentID are the two scope identifiers a platform
	// integration can name, and they are mutually exclusive — see the scope
	// handling in ResolveAuthForProfile. Neither set means organization scope.
	TenantID      string
	EnvironmentID string
}

// ResolveAuthForProfile determines the server URL and auth provider for a
// specific profile name using the given config. Unlike resolveAuth, it reads
// none of the package-level flag variables — every input arrives in params —
// which is what makes it callable per profile (e.g. in the diff command).
//
// It does write two package vars, and the contract is that both are per
// resolution rather than cumulative: withheldProfileScope, reset at the top
// here so a stale record cannot put a sentence about the wrong profile on a
// later error, and resolvedPlatformScope, reset for the same reason and then
// written by newPlatformSDKClient when a client is built. Sequential calls are
// therefore safe and each answers for the profile it was given; two concurrent
// ones are not, and `pro diff` resolves its two sides in sequence.
func ResolveAuthForProfile(cfg *config.Config, params AuthParams) (string, auth.Provider, error) {
	profileName := params.Profile
	url := params.ServerURL
	tok := params.Token
	cid := params.ClientID
	csecret := params.ClientSecret
	tid := params.TenantID
	eid := params.EnvironmentID
	// An explicitly supplied scope — flag or env var — settles the level, so the
	// profile's other level must not be merged in beside it. Without this, a
	// profile carrying tenant-id plus JAMF_ENVIRONMENT_ID read as "both levels"
	// and was refused, when the caller had in fact overridden the profile the way
	// every other env var here overrides it.
	scopeFromParams := tid != "" || eid != ""
	isPlatform := false
	// Reset per resolution: this is called more than once in one process by the
	// tests and the MCP server, and a stale answer here would put a sentence
	// about the wrong profile on a later error. Both vars, not one — the level
	// note reads resolvedPlatformScope the same way the withheld note reads
	// withheldProfileScope, and only the first was ever cleared, so a second
	// resolution that built no client kept the first one's level and the note
	// described a credential this invocation was not using.
	resetPlatformScopeRecords()
	// The client ID names the integration, and an integration's scope level is
	// its own. Read before the profile fill below overwrites cid, because after
	// it the two sources are indistinguishable.
	//
	// params only, deliberately — not the package var or the environment.
	// resolveAuth folds JAMF_CLIENT_ID into clientID and passes it here as
	// params.ClientID, so params is already the complete answer on this path,
	// and reading the mutable package var instead would make this function's
	// result depend on global state its params exist to isolate. resolveScope
	// reads the environment directly for the opposite reason: PersistentPreRunE
	// returns for the `security` product before resolveAuth folds anything, so
	// there is nothing folded to read on that path.
	//
	// "Supplied on this invocation" is not yet "belongs to another
	// integration": a profile may name JAMF_CLIENT_ID as its own client-id
	// reference. The comparison against the profile happens at the switch
	// below, where the profile is in hand.
	invocationClientID := params.ClientID

	// Config profile: fill remaining gaps.
	// Skip profile credential resolution when a token was explicitly provided
	// via flags/env — the explicit token should take priority over profile
	// credentials to support ad-hoc bearer token usage (e.g., basic auth
	// bootstrap scripts).
	explicitToken := tok != ""
	if len(cfg.Profiles) > 0 {
		p, resolvedProfileName, err := config.GetProfile(cfg, profileName)
		if err == nil {
			if url == "" {
				url = p.URL
			}
			if !explicitToken {
				switch p.AuthMethod {
				case "platform":
					isPlatform = true
					if cid == "" && p.ClientID != "" {
						resolved, err := config.ResolveSecret(p.ClientID)
						if err != nil {
							return "", nil, fmt.Errorf("resolving client-id from profile: %w", err)
						}
						cid = resolved
					}
					if csecret == "" && p.ClientSecret != "" {
						resolved, err := config.ResolveSecret(p.ClientSecret)
						if err != nil {
							return "", nil, fmt.Errorf("resolving client-secret from profile: %w", err)
						}
						csecret = resolved
					}
					// A profile's scope level only applies to the profile's
					// own credentials, so it is withheld — both levels, not
					// one — when the client ID came from this invocation. An
					// organization-scoped credential must send no scope header
					// at all, and a level belonging to another integration is
					// redundant at best and unusable at worst. Recorded here
					// and in resolveScope, the only two ladders, rather than
					// re-derived at error time, so there is no third copy of
					// the precedence rules to drift. See
					// profileScopeAppliesTo.
					switch {
					case scopeFromParams:
						// The caller named a level for these credentials; the
						// profile's is not consulted either way.
					case invocationClientID != "" &&
						!profileNamesTheInvocationClientID(p.ClientID, invocationClientID):
						// The invocation's client ID names a different
						// integration than the profile's, so the profile's
						// level is not this credential's. A profile whose
						// client-id is `env:JAMF_CLIENT_ID` names the same
						// integration and keeps its level — the variable has to
						// be set for the profile to resolve its own credential
						// at all, so a rule reading only "was a client ID
						// supplied?" dropped the scope of every profile using
						// that documented shape.
						// resolvedProfileName, not profileName: an empty -p
						// resolves to default-profile inside GetProfile, and
						// the note has to be able to name the profile whose
						// level it passed over.
						switch {
						case p.EnvironmentID != "":
							recordWithheldProfileScope(resolvedProfileName, "environment", p.EnvironmentID)
						case p.TenantID != "":
							recordWithheldProfileScope(resolvedProfileName, "tenant", p.TenantID)
						}
					default:
						if p.EnvironmentID != "" {
							eid = p.EnvironmentID
						}
						if tid == "" && p.TenantID != "" {
							tid = p.TenantID
						}
					}
				case "oauth2":
					if cid == "" && p.ClientID != "" {
						resolved, err := config.ResolveSecret(p.ClientID)
						if err != nil {
							return "", nil, fmt.Errorf("resolving client-id from profile: %w", err)
						}
						cid = resolved
					}
					if csecret == "" && p.ClientSecret != "" {
						resolved, err := config.ResolveSecret(p.ClientSecret)
						if err != nil {
							return "", nil, fmt.Errorf("resolving client-secret from profile: %w", err)
						}
						csecret = resolved
					}
				default: // "token" or empty
					if tok == "" && p.Token != "" {
						resolved, err := config.ResolveSecret(p.Token)
						if err != nil {
							return "", nil, fmt.Errorf("resolving token from profile: %w", err)
						}
						tok = resolved
					}
				}
			}
		}
		if err != nil && profileName != "" {
			return "", nil, fmt.Errorf("loading profile: %w", err)
		}
	}

	// Token from file
	if tok == "" && params.TokenFile != "" {
		data, err := os.ReadFile(params.TokenFile)
		if err != nil {
			return "", nil, fmt.Errorf("reading token file %s: %w", params.TokenFile, err)
		}
		tok = strings.TrimSpace(string(data))
	}

	// Normalize: strip trailing slash (silently fixes profiles saved before this
	// check was added) and add https:// to bare hostnames in env/flag inputs.
	url = strings.TrimRight(url, "/")
	if url != "" && !strings.Contains(url, "://") {
		url = "https://" + url
	}

	// Validate
	if url == "" {
		return "", nil, exitcode.New(exitcode.Usage, "server URL is required: use --url, JAMF_URL env var, or jamf-cli config add-profile")
	}
	if strings.HasPrefix(url, "http://") {
		fmt.Fprintln(os.Stderr, "WARNING: using HTTP (not HTTPS) — credentials will be sent in plaintext")
	}
	if (cid != "") != (csecret != "") {
		if cid != "" {
			return "", nil, exitcode.New(exitcode.Usage, "client secret is required when client ID is provided: set JAMF_CLIENT_SECRET env var or use a config profile")
		}
		return "", nil, exitcode.New(exitcode.Usage, "client ID is required when client secret is provided: set JAMF_CLIENT_ID env var or use a config profile")
	}

	// Platform gateway auth. Client credentials are required; a scope is not.
	// An integration is created at one of three levels and its credential
	// carries that choice: organization-scoped credentials name no ID at all
	// (the gateway reads the scope from the access token), while environment-
	// and tenant-scoped ones name theirs. Both IDs at once cannot be honoured,
	// since the credential only works with one level's header.
	//
	// The gateway host counts as a request for platform auth in its own right.
	// Without that, the only env-var route into this branch was a tenant or
	// environment ID — so an *organization*-scoped credential, which names no
	// ID at all by definition, could only be used from a saved profile and
	// JAMF_URL + JAMF_CLIENT_ID + JAMF_CLIENT_SECRET fell through to oauth2
	// against a URL that is not a Jamf Pro instance. Nothing exercised it until
	// the Jamf Account commands arrived: they are the first surface that is
	// organization-scoped only, and CI/CD is exactly the env-var case.
	if isPlatform || tid != "" || eid != "" || isPlatformGatewayURL(url) {
		if cid == "" || csecret == "" {
			return "", nil, exitcode.New(exitcode.Usage, "client ID and client secret are required for platform gateway auth: set JAMF_CLIENT_ID/JAMF_CLIENT_SECRET env vars or use a config profile")
		}
		// Refuse the retired gateway host by name, before the token exchange.
		// Shared with newPlatformSDKClient rather than spelled twice: the
		// wording is the whole value of the refusal, and two copies drift.
		if err := refuseRetiredGatewayURL(url); err != nil {
			return "", nil, err
		}
		// Both set can now only mean both were supplied together — the profile
		// cannot contribute a second level past scopeFromParams — so this is a
		// genuine "you asked for two levels at once" rather than an override.
		if tid != "" && eid != "" {
			return "", nil, exitcode.New(exitcode.Usage,
				"--environment-id and --tenant-id are mutually exclusive: an API integration is created at one level, and its credential only works with that level's header")
		}
		scope := auth.TenantScope(tid)
		if eid != "" {
			scope = auth.EnvironmentScope(eid)
		}
		return url, auth.NewPlatformOAuth2Provider(url, cid, csecret, scope), nil
	}

	// Construct auth provider
	switch {
	case cid != "" && csecret != "":
		return url, auth.NewOAuth2Provider(url, cid, csecret), nil
	case tok != "":
		return url, auth.NewTokenProvider(tok), nil
	default:
		return "", nil, exitcode.New(exitcode.Usage, "authentication required: use JAMF_TOKEN/JAMF_CLIENT_ID/JAMF_CLIENT_SECRET env vars, or jamf-cli config add-profile")
	}
}

// resolveAuth determines the server URL and auth provider using the priority
// chain: CLI flags > environment variables > config profile. It reads and
// fills gaps in the package-level flag variables. Thin wrapper around
// ResolveAuthForProfile.
func resolveAuth(cfg *config.Config) (string, auth.Provider, error) {
	// Environment variable fallbacks
	if profile == "" {
		profile = os.Getenv("JAMF_PROFILE")
	}
	if serverURL == "" {
		serverURL = os.Getenv("JAMF_URL")
	}
	if token == "" {
		token = os.Getenv("JAMF_TOKEN")
	}
	if clientID == "" {
		clientID = os.Getenv("JAMF_CLIENT_ID")
	}
	if clientSecret == "" {
		clientSecret = os.Getenv("JAMF_CLIENT_SECRET")
	}
	// A scope flag settles the level, so the OTHER level must not be backfilled
	// from the environment beside it. Backfilling both independently made
	// `--tenant-id X` with JAMF_ENVIRONMENT_ID exported arrive at
	// ResolveAuthForProfile as two levels supplied together, which it refuses —
	// while the same pair on the `security` path let the flag win, because
	// PersistentPreRunE returns before this function and checkScopeConflict
	// reads the flag vars unbackfilled. Measured on the built binary: exit 2
	// "mutually exclusive" on `pro blueprints list`, and a request against the
	// flag's tenant on `security device-groups list`. One documented rule, two
	// answers. The env var still overrides the profile; what it no longer does
	// is contradict a flag on one path only.
	if tenantID == "" && environmentID == "" {
		tenantID = os.Getenv("JAMF_TENANT_ID")
		environmentID = os.Getenv("JAMF_ENVIRONMENT_ID")
	}

	// Token from file
	if token == "" && tokenFile != "" {
		data, err := os.ReadFile(tokenFile)
		if err != nil {
			return "", nil, fmt.Errorf("reading token file %s: %w", tokenFile, err)
		}
		token = strings.TrimSpace(string(data))
	}

	url, provider, err := ResolveAuthForProfile(cfg, AuthParams{
		Profile:       profile,
		ServerURL:     serverURL,
		Token:         token,
		TokenFile:     tokenFile,
		ClientID:      clientID,
		ClientSecret:  clientSecret,
		TenantID:      tenantID,
		EnvironmentID: environmentID,
	})
	if err != nil {
		return "", nil, err
	}

	// Write back resolved URL so other code (overview health check) sees it
	serverURL = url
	return url, provider, nil
}

func NewRootCmd(version, commit, date, specProVersion string) *cobra.Command {
	cliVersion = version
	useragent.Set(version)
	// CLIContext is populated in PersistentPreRunE after token/URL resolution
	cliCtx := &registry.CLIContext{}
	var outFileHandle *os.File

	cmd := &cobra.Command{
		Use:     "jamf-cli",
		Short:   "CLI for the Jamf platform",
		Version: version,
		Long: `jamf-cli is a command-line interface for the Jamf platform.

Use "jamf-cli pro" for Jamf Pro commands (device management, inventory,
configuration, reporting, and API automation).
Use "jamf-cli protect" for Jamf Protect commands (endpoint security,
analytics, threat prevention, and configuration).
Use "jamf-cli school" for Jamf School commands (education device management,
users, classes, and apps).
Use "jamf-cli security" for Jamf Security Cloud commands (device risk,
device lifecycle, and Shared Signals & Events stream configuration).

Set JAMF_CLI_ARGS to prepend default flags to every invocation:
  export JAMF_CLI_ARGS='--quiet --no-input'
  export JAMF_CLI_ARGS='--profile "My CI Profile"'

Set JAMF_CLI_NO_HINTS=1 to suppress advisory hints while keeping the
spinner and progress output (narrower than --quiet).

Once a day, an interactive release build checks whether a newer jamf-cli
exists and prints a one-line hint to stderr. Silence it with
--no-update-check, JAMF_CLI_NO_UPDATE_CHECK=1, or "update-check: false"
in the config file. It never runs in CI, when output is piped, or under
--quiet / --no-hints.`,
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			// First, before anything can return early. A deprecated resource
			// name has to warn on every path that reaches a command through it
			// — including --scaffold and the products that resolve their own
			// client and return below.
			warnIfDeprecatedName(cmd)

			// Ahead of the --out-file create and every auth-skip return below.
			if err := refuseInMCPChild(cmd); err != nil {
				return err
			}

			// Respect NO_COLOR env var (https://no-color.org)
			if _, ok := os.LookupEnv("NO_COLOR"); ok {
				noColor = true
			}

			// JAMF_CLI_NO_HINTS disables advisory hints (parallels NO_COLOR,
			// but value-parsed so JAMF_CLI_NO_HINTS=0 leaves hints on).
			if b, err := strconv.ParseBool(os.Getenv("JAMF_CLI_NO_HINTS")); err == nil && b {
				noHints = true
			}

			// --timeout and --timeout-retries, before any product branch can
			// return: every client constructor reads the result.
			// A command that never calls an API ignores a bad value, so a
			// stray JAMF_CLI_TIMEOUT cannot break `completion` or `config`.
			resolved, err := resolveTimeouts(cmd)
			if err != nil && !skipsAuthByName(cmd) {
				return err
			}
			if err == nil {
				activeTimeouts = resolved
			}

			// Load config up-front so the formatter honours default-output
			// for every command, including those that skip auth.
			cfg, err := config.Load()
			if err != nil {
				return fmt.Errorf("loading config: %w", err)
			}

			// Resolve effective output format: explicit --output wins, then
			// config default_output, then auto (TTY -> table, piped -> json).
			// Color is disabled whenever stdout is not an interactive terminal
			// so ANSI never leaks into a pipe.
			stdoutTTY := output.IsTerminal(os.Stdout.Fd())
			outputFmt = output.ResolveFormat(
				cmd.Flags().Changed("output"), outputFmt, cfg.DefaultOutput,
				stdoutTTY, outFile != "",
			)
			// noColor at this point reflects only explicit sources (--no-color
			// flag or NO_COLOR env), before stdout-piping / out-file auto-disable.
			explicitNoColor := noColor
			if !stdoutTTY {
				noColor = true
			}

			if outputFmt == string(output.FormatJSONMulti) && os.Getenv("JAMF_CLI_MULTI_CAPTURE") == "" {
				return fmt.Errorf("output format %q is reserved for internal use", outputFmt)
			}

			// Build output formatter (shared by all products and by skipped
			// commands like config/completion/version).
			if outFile != "" {
				f, err := os.Create(outFile)
				if err != nil {
					return fmt.Errorf("opening output file: %w", err)
				}
				outFileHandle = f
				noColor = true
			}
			cliCtx.Output = &cliOutput{buildOutputFormatter(outFileHandle, explicitNoColor)}
			// Set before any product branch: the Protect, School and Security
			// Cloud paths return from here directly, so an assignment made
			// alongside the Pro client would leave DryRun false for exactly the
			// commands whose transports cannot be wrapped by dryRunClient.
			cliCtx.DryRun = dryRun

			// Release advisory — probes at most once per 24 h, in the
			// background, and prints in PersistentPostRunE so it can neither
			// delay nor interleave with the command's own output. Started
			// before the auth-skip returns below so it covers auth-free
			// commands too. Every suppression rule lives in the gate; see
			// startUpdateCheck.
			pendingUpdateCheck = startUpdateCheck(cmd, cfg, version, noUpdateCheck)

			// Group parent commands (made runnable only to reject unknown
			// subcommands) never call an API; skip auth so `pro buildings`
			// help and typos work without credentials.
			if cmd.Annotations[groupParentAnnotation] == "true" {
				return nil
			}

			// Skip auth for commands that don't need it. Most are matched
			// anywhere in the chain (e.g. "config" covers all subcommands,
			// "setup" covers both "pro setup" and "protect setup").
			//
			// rootOnlySkip names the ones that must match a direct child of the
			// root and nothing else, because they are ordinary English words a
			// resource can legitimately use for an operation. Matching them
			// anywhere is a silent auth bypass: the command runs with no client
			// and fails at its own gate with "this command requires platform
			// gateway auth", which sends the operator to fix credentials that
			// were never the problem. "commands" was already here because
			// "pro mdm-commands commands" must not skip; "version" joined it
			// when AI Governance's GET /policies/{id}/versions/{n} became
			// "platform ai-policies version" and stopped authenticating.
			if skipsAuthByName(cmd) {
				return nil
			}

			// A command that opts out for itself, wherever it sits in the tree.
			if cmd.Annotations[noAuthAnnotation] == "true" {
				return nil
			}

			// --scaffold just prints a JSON template — no auth needed.
			if scaffold, _ := cmd.Flags().GetBool("scaffold"); scaffold {
				return nil
			}

			// A command that is auth-free under one of its own flags. Same
			// reasoning as --scaffold above, except the flag is named by the
			// command rather than known to the root: `pro open --list` prints
			// this binary's own section table and asks the instance nothing,
			// but the command it sits on does resolve auth, so without this it
			// demanded credentials to answer a local question. An annotation
			// rather than a second name in the flag check, so the bypass
			// cannot be inherited by every other command that comes to declare
			// a --list.
			if flag := cmd.Annotations[noAuthWhenFlagAnnotation]; flag != "" {
				if set, err := cmd.Flags().GetBool(flag); err == nil && set {
					return nil
				}
			}

			// Determine product type from command hierarchy or profile
			product := resolveProduct(cmd, cfg)

			if product == "protect" {
				return resolveProtectClient(cfg, cliCtx)
			}
			if product == "school" {
				return resolveSchoolClient(cfg, cliCtx)
			}
			if product == "security" {
				return resolveSecurityClient(cfg, cliCtx)
			}

			// Default: Jamf Pro auth flow
			resolvedURL, authProvider, err := resolveAuth(cfg)
			if err != nil {
				return err
			}

			// Build HTTP client with decorators.
			// jarProvider is satisfied by OAuth2Provider and PlatformOAuth2Provider.
			type jarProvider interface {
				Jar() http.CookieJar
			}
			clientOpts := append([]client.Option{client.WithVerbose(verboseLevel)}, timeoutClientOpts()...)
			if p, ok := authProvider.(*auth.PlatformOAuth2Provider); ok {
				clientOpts = append(clientOpts, client.WithGatewayScope(p.Scope()))
			}
			if jp, ok := authProvider.(jarProvider); ok {
				clientOpts = append(clientOpts, client.WithCookieJar(jp.Jar()))
			}
			proClient := &cliClient{client.New(resolvedURL, authProvider, clientOpts...)}
			cliCtx.Uploader = proClient
			if dryRun {
				cliCtx.Uploader = dryRunUploader{inner: proClient}
			}
			var httpClient registry.HTTPClient = proClient
			if registry.InMCPChild() {
				httpClient = &cdnKeyRedactingClient{inner: httpClient}
			}
			if dryRun {
				httpClient = &dryRunClient{inner: httpClient}
			}
			if shouldShowSpinner() {
				httpClient = &spinnerClient{inner: httpClient}
			}
			cliCtx.Client = httpClient
			cliCtx.AuthProvider = authProvider

			// Resolve effective profile name and per-profile cooldown setting.
			resolvedProfile := profile
			if resolvedProfile == "" {
				resolvedProfile = os.Getenv("JAMF_PROFILE")
			}
			if resolvedProfile == "" {
				resolvedProfile = cfg.DefaultProfile
			}
			cliCtx.ProfileName = resolvedProfile
			if resolvedProfile != "" {
				if p, ok := cfg.Profiles[resolvedProfile]; ok {
					cliCtx.DestructiveCooldown = p.DestructiveCooldown
				}
			}

			// Refuse an API the resolved credentials cannot reach, before any
			// request goes out — a Pro or Classic endpoint the gateway does not
			// expose, or a Platform command on an instance profile. Placed
			// after the clients are built but before anything is sent (the
			// version check below is the first request), because it needs the
			// resolved profile name to say which credentials are in play.
			if err := checkAPIMatch(cmd, authProvider, resolvedProfile); err != nil {
				return err
			}

			// When platform gateway auth is active, also construct the
			// Platform SDK client for platform-native commands (blueprints,
			// compliance-benchmarks, etc.). The SDK manages its own OAuth2
			// token lifecycle independently from the Pro HTTP client.
			if p, ok := authProvider.(*auth.PlatformOAuth2Provider); ok {
				if err := checkScopeConflict(cfg, resolvedProfile); err != nil {
					return err
				}
				sdk, err := newPlatformSDKClient(
					resolvedURL, p.ClientID(), p.ClientSecret(), p.Scope(),
					shouldShowSpinner(),
				)
				if err != nil {
					return err
				}
				cliCtx.PlatformSDKClient = sdk
			}

			// Tenant version check — probes once per 24 h per profile and warns if
			// the tenant is running an older Jamf Pro than the spec. Non-fatal: any
			// error is silently ignored. Suppressed by --no-version-check, --quiet,
			// or JAMF_NO_VERSION_CHECK. The "unknown" guard is inside the function.
			if !noVersionCheck && !quiet && os.Getenv("JAMF_NO_VERSION_CHECK") == "" {
				checkTenantVersion(proClient, specProVersion, profile, os.Stderr)
			}

			return nil
		},
		PersistentPostRunE: func(cmd *cobra.Command, args []string) error {
			// Only on the success path: a user staring at an error does not
			// need to hear about a release too.
			pendingUpdateCheck.notify(os.Stderr)
			if outFileHandle != nil {
				return outFileHandle.Close()
			}
			return nil
		},
	}

	// Custom version template so --version matches the `version` subcommand output
	cmd.SetVersionTemplate(fmt.Sprintf("jamf-cli %s\n  commit: %s\n  built:  %s\n", version, commit, date))

	// Suggest the nearest command for typos ("did you mean ...").
	cmd.SuggestionsMinimumDistance = 2
	// Suggest the nearest flag for unknown-flag typos, then classify as a usage
	// error (exit 2) so the exit code matches the helpers.go contract.
	cmd.SetFlagErrorFunc(func(c *cobra.Command, ferr error) error {
		e := exitcode.Wrap(exitcode.Usage, ferr)
		const marker = "unknown flag: --"
		if i := strings.Index(ferr.Error(), marker); i >= 0 {
			bad := strings.SplitN(ferr.Error()[i+len(marker):], " ", 2)[0]
			var known []string
			c.Flags().VisitAll(func(f *pflag.Flag) { known = append(known, f.Name) })
			if s := suggestFlag(bad, known); s != "" {
				// Carried on the error rather than written straight to stderr,
				// so it lands in the envelope's "hint" field like every other
				// hint in this CLI. The raw write put the line ahead of the
				// JSON error block in combined output and left `-o json`'s hint
				// field empty — so the one hint a caller most needs to
				// auto-remediate (a renamed flag) was the one they could not
				// read structurally.
				e.Hint = fmt.Sprintf("did you mean --%s?", s)
			} else if cats := c.Annotations[scope.AnnotationCategories]; cats != "" {
				// A scope command registers only the categories its own
				// resource carries, so a category belonging to another device
				// family is an unknown flag rather than a refusal the scope
				// matrix can explain. Naming this resource's vocabulary is the
				// answer a caller needs: "--computer-group on a mobile
				// configuration profile" is the commonest scope mistake and
				// the server's own answer to it is a page of HTML.
				e.Hint = "scope categories for this resource: " + cats
			}
		}
		return e
	})

	// Global flags
	cmd.PersistentFlags().StringVarP(&profile, "profile", "p", "", "config profile to use (or JAMF_PROFILE env)")
	// Empty means "not resolved yet": PersistentPreRunE fills it from the flag,
	// the profile's default-output or the TTY, and ResolveFormat ignores this
	// value unless the flag was changed. So the only readers of the default are
	// the paths that run BEFORE resolution — an Args refusal (cobra validates
	// args first) and a flag error — and defaulting it to "json" made both
	// render the machine envelope on stdout for a caller who never asked for
	// JSON, while a refusal raised from RunE printed plain text on stderr.
	cmd.PersistentFlags().StringVarP(&outputFmt, "output", "o", "", "output format: table, json, ndjson, csv, yaml, plain, xml (pretty), raw (classic commands default to xml)")
	cmd.PersistentFlags().BoolVarP(&quiet, "quiet", "q", false, "suppress non-error output")
	cmd.PersistentFlags().BoolVar(&noHints, "no-hints", false, "suppress advisory hints (e.g. large-result narrowing tips); keeps spinner and progress output (or JAMF_CLI_NO_HINTS env)")
	cmd.PersistentFlags().CountVarP(&verboseLevel, "verbose", "v", "show HTTP requests/responses with body sizes and response times (-vv adds headers, -vvv adds bodies)")
	cmd.PersistentFlags().BoolVar(&noInput, "no-input", false, "never prompt; fail if input required")
	cmd.PersistentFlags().BoolVar(&noColor, "no-color", false, "disable colored output")
	cmd.PersistentFlags().BoolVarP(&dryRun, "dry-run", "n", false, "preview changes without executing")
	cmd.PersistentFlags().BoolVarP(&wide, "wide", "w", false, "show all columns in table output")
	cmd.PersistentFlags().BoolVar(&compact, "compact", false, "keep only high-signal scalar fields (identity + fields common across rows); smaller payloads for agents; table/csv/plain take the column union across rows, and render nothing when no field matches; ignored when --field is set")
	cmd.PersistentFlags().StringSliceVar(&selectFields, "select", nil, "project output to these dot-path fields only, e.g., --select id,general.name,udid; shows a named field without --wide; table/csv/plain take the column union across rows, and render nothing when no field matches; on a list command a path outside the summary columns is read from the full record, and an array of scalars is joined with \"; \" (ignored when --field is set)")
	cmd.PersistentFlags().StringVar(&outFile, "out-file", "", "write output to file instead of stdout")
	cmd.PersistentFlags().StringVar(&fieldName, "field", "", "extract a single field from JSON response (e.g., --field id)")
	cmd.PersistentFlags().BoolVar(&allowPartialFailure, "allow-partial-failure", false, "downgrade a partial batch failure (some items failed) to a warning and exit 0")

	// Connection flags
	cmd.PersistentFlags().StringVar(&serverURL, "url", "", "Jamf Pro server URL (or JAMF_URL env)")
	cmd.PersistentFlags().StringVar(&tokenFile, "token-file", "", "path to file containing API token")
	cmd.PersistentFlags().StringVar(&tenantID, "tenant-id", "", "tenant ID for platform gateway auth (or JAMF_TENANT_ID env); mutually exclusive with --environment-id")
	cmd.PersistentFlags().StringVar(&environmentID, "environment-id", "", "platform environment ID for platform gateway auth (or JAMF_ENVIRONMENT_ID env); mutually exclusive with --tenant-id")
	cmd.PersistentFlags().BoolVar(&noVersionCheck, "no-version-check", false, "skip tenant version compatibility check (also: JAMF_NO_VERSION_CHECK env)")
	registerTimeoutFlags(cmd)
	cmd.PersistentFlags().BoolVar(&noUpdateCheck, "no-update-check", false, "skip the daily check for a newer jamf-cli release (also: JAMF_CLI_NO_UPDATE_CHECK env, or update-check: false in config)")

	// Version command (extracted to version.go so it can pull in provenance).
	cmd.AddCommand(newVersionCmd(cliCtx, version, commit, date, specProVersion))

	// Config command group
	cmd.AddCommand(newConfigCmd(cliCtx))

	// Doctor — diagnostic command, no auth required.
	cmd.AddCommand(newDoctorCmd(cliCtx))

	// Completion command
	cmd.AddCommand(newCompletionCmd())

	// Commands discovery subcommand
	cmd.AddCommand(newCommandsCmd(cmd, cliCtx))

	// Agent operating guide (auth, exit codes, flags, MCP)
	cmd.AddCommand(newAgentContextCmd())

	// Multi-profile command runner
	cmd.AddCommand(newMultiCmd(cliCtx))

	// MCP server (exposes the command tree to AI clients over stdio)
	cmd.AddCommand(newMCPCmd())

	// Jamf Pro product namespace
	cmd.AddCommand(newProCmd(cliCtx))

	// Jamf Protect product namespace
	cmd.AddCommand(newProtectCmd(cliCtx))

	// Jamf School product namespace
	cmd.AddCommand(newSchoolCmd(cliCtx))

	// Jamf Security Cloud product namespace
	cmd.AddCommand(newSecurityCmd(cliCtx))

	// Jamf Platform namespace
	cmd.AddCommand(newPlatformCmd(cliCtx))

	// Cross-product dashboard
	cmd.AddCommand(newDashboardCmd(cliCtx))

	// Apply root-level aliases and groups for --help output
	applyRootAliases(cmd)
	applyRootGroups(cmd)

	// Say in --help which Pro and Classic commands the platform gateway does
	// not carry, so it is discoverable without running one and failing.
	applyGatewayCoverageHelp(cmd)

	// cobra only rejects unknown subcommands at the root; extend that to every
	// non-runnable parent so typos like `pro buildings lst` error with a hint
	// instead of silently printing help and exiting 0.
	guardUnknownSubcommands(cmd)

	// After that walk, not before: it wraps the RunE guardUnknownSubcommands
	// installs, and a group parent made runnable first would be skipped there —
	// losing the "did you mean" refusal for a typo beneath it.
	guardFormerLeafGroups(cmd)

	// cobra supplies no default Args validator, so a leaf that takes only flags
	// accepts any positional and discards it. Refuse it instead.
	guardStrayPositionals(cmd)

	// The same shape as guardFormerLeafGroups one level down: a verb that
	// resolves and exits 0 under a deprecated resource name while addressing a
	// different object than it did.
	//
	// After guardStrayPositionals, not before, because it fronts the leaf's Args
	// as well as its RunE — and that walk installs a validator only on a leaf
	// that has none, so running first made `pro enrollment-customization create`
	// look already-guarded and it accepted a stray positional again.
	guardDeprecatedNameVerbMoves(cmd)

	// A sibling walk rather than part of the one above, which returns early for
	// every command that has an argument validator — a leaf has no subcommands.
	// It has to run last: the walk above installs a validator on every leaf that
	// had none, and this one codes only the validators it finds, so reversing the
	// two leaves every refusal the walk installs unwrapped. Both also have to run
	// after the last AddCommand, having no way to reach a command added later.
	// TestEveryLeafRefusesAnUndocumentedPositional holds the order, because
	// nothing else can: an unwrapped refusal still exits 2 on its own.
	classifyArgsErrors(cmd)

	return cmd
}

// commandEntry represents a single leaf command for structured output.
type commandEntry struct {
	Command     string   `json:"command"`
	Description string   `json:"description"`
	Aliases     []string `json:"aliases,omitempty"`
	Flags       []string `json:"flags,omitempty"`
	Product     string   `json:"product,omitempty"`
	Group       string   `json:"group,omitempty"`
	Destructive bool     `json:"destructive,omitempty"`
	// Preview is true when the API's published spec marks this operation a
	// preview endpoint: it works, and its request and response shape may change
	// without warning. Carried here because the catalog is the machine surface —
	// the fact also reaches the help text, but only as prose upstream authors and
	// can reword at any ingest, which is the wrong thing for a script to match
	// on. Set for all twelve Jamf AI Governance commands as of SDK v1.1.0, which
	// names 2027-03-03 as the expected GA date in their --help.
	Preview    bool     `json:"preview,omitempty"`
	Privileges []string `json:"privileges,omitempty"`
	// API is which Jamf API serves the command, and so which credentials it
	// needs — "platform-gateway" or "radar". It matters most under `security`,
	// where both appear side by side and take different credentials.
	API string `json:"api,omitempty"`
	// Gateway is set to "unserved" when the Jamf Platform gateway's published API
	// does not carry this Pro or Classic endpoint, in which case a gateway
	// profile is refused before a request is sent. GatewayBasis is the evidence
	// — "probe" (wire-confirmed unrouted) or "unpublished" (absent from the
	// published surface; the gateway may still route it today, transitionally) —
	// and GatewayDetail spells it out. Absent when the gateway serves it.
	// GatewaySuccessor names a command that ships in this binary, does the same
	// job, and is served by the gateway — the answer to "then what do I run".
	// Present only for a refused command that has one, from the curated table
	// in internal/gateway; the runtime refusal and the --help caveat render the
	// same entry, so a script and an operator get the same answer.
	Gateway          string `json:"gateway,omitempty"`
	GatewayBasis     string `json:"gatewayBasis,omitempty"`
	GatewayDetail    string `json:"gatewayDetail,omitempty"`
	GatewaySuccessor string `json:"gatewaySuccessor,omitempty"`
	// GatewayPrivileges are the Jamf Account capability permissions the gateway
	// requires for this Pro or Classic command — a different vocabulary from
	// Privileges above, not a translation of it, since the GA consolidation
	// folded several Jamf Pro privileges into one capability and Jamf Account no
	// longer offers the old names. Both are carried so a Platform API
	// integration can be sized from this catalog rather than by provoking 403s.
	//
	// Absent for an unserved endpoint (the published spec declares no scope for
	// what it does not publish), for the 44 unauthenticated Jamf Pro endpoints,
	// and for hand-written commands, which send no single endpoint. A --name,
	// --serial or --udid lookup additionally resolves the identifier through the
	// resource's collection, so those invocations also need its read permission.
	GatewayPrivileges []string `json:"gatewayPrivileges,omitempty"`
	// GatewayPermissions is the same requirement in the words Jamf Account
	// prints — "Organizational context > Categories: Read (categories:read)",
	// one row per permission, deduplicated across actions.
	//
	// It is not a convenience over GatewayPrivileges, it is the only actionable
	// form: an integration can only be created in the Jamf Account UI, whose
	// picker is a list of named permissions with a checkbox per action and shows
	// the capability slug nowhere. A reader handed only slugs has to go to Jamf's
	// permissions-map article to act, and the names differ enough that guessing
	// fails — computer-inventory-collection-settings is "Device inventory
	// collection settings". The slugs stay beside it because that is what the
	// gateway's own errors and the specs use, so a script matching on them keeps
	// a stable key.
	GatewayPermissions []string `json:"gatewayPermissions,omitempty"`
	// Scopes are the Jamf Platform API scope levels the published spec says a
	// credential must be created at to run this command — some subset of
	// "organization", "environment" and "tenant", widest first. A Platform API
	// integration is created at exactly one level in Jamf Account and its
	// credential only works with that level, so this is the one requirement a
	// 403 cannot teach: the gateway's refusal names a permission and says
	// nothing about the level.
	//
	// Platform-served commands only. A Pro or Classic command routed through
	// the gateway carries none, because its scope is a property of the gateway
	// route rather than of the endpoint, and the three Jamf Account specs
	// declare no x-scope-types at all despite being organization-scoped —
	// absent here means the spec is silent, not that any level works.
	//
	// What the spec claims, which is currently stricter than what the gateway
	// serves: build v2082 moved six Platform specs to environment-only while a
	// tenant credential still reaches at least platform-devices and
	// platform-device-groups. Nothing refuses on it.
	Scopes []string `json:"scopes,omitempty"`
	// Subcommands counts the catalog commands under this one. Set only by a
	// --children query, where a row stands for its whole subtree.
	Subcommands int `json:"subcommands,omitempty"`
}

// isFullDetailFormat reports whether an output format carries the full
// per-command detail (aliases, flags, product, group, destructive) in the
// `commands` catalog. Structured machine formats get full detail; table/plain
// stay compact unless --wide is set.
func isFullDetailFormat(format string) bool {
	switch output.Format(format) {
	case output.FormatJSON, output.FormatNDJSON, output.FormatYAML, output.FormatCSV:
		return true
	default:
		return false
	}
}

// newCommandsCmd creates the "commands" subcommand that outputs the full
// command tree in a machine-readable format.
func newCommandsCmd(root *cobra.Command, cliCtx *registry.CLIContext) *cobra.Command {
	var q catalogQuery
	cmd := &cobra.Command{
		Use:   "commands",
		Short: "List all available commands",
		Long: `List all available commands in a structured format for discovery by scripts and AI agents.

With no flags, every command in the tree is listed. Three flags narrow the list:

  --prefix <path>   only the commands under one command path, for example
                    --prefix "pro computers". Aliases are accepted.
  --children        only the direct children of --prefix, or of the top level
                    when there is no prefix. A row that has commands under it
                    carries "subcommands": the number of them.
  --search <words>  only the commands whose path, description or aliases
                    contain every word. A word matches the start of a word,
                    and singular and plural forms match each other.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			entries, err := queryCatalog(root, q)
			if err != nil {
				return err
			}
			// Structured formats always get full detail; table/plain
			// show only command+description unless --wide is set.
			// --select names its own fields, so the narrow row set must not
			// hide them: `commands -o table --select api` rendered nothing,
			// because `api` is only in the wide rows and the projection then
			// matched no field in any row.
			full := wide || isFullDetailFormat(outputFmt) || len(selectFields) > 0
			rows := commandEntriesToMaps(entries, full)
			// A table's columns are its first row's keys, and the first row is
			// often a command with no count, so a table, CSV or plain listing
			// carries the count on every row, zero included.
			if q.Children && !output.RendersStructureVerbatim(cliCtx.Output.Format()) {
				for i, e := range entries {
					rows[i]["subcommands"] = e.Subcommands
				}
			}
			return printRows(cliCtx, rows)
		},
	}
	cmd.Flags().StringVar(&q.Prefix, "prefix", "", "list only the commands under this command path, e.g. \"pro computers\"")
	cmd.Flags().BoolVar(&q.Children, "children", false, "list only the direct children of --prefix (or of the top level), with a subcommand count on each group")
	cmd.Flags().StringVar(&q.Search, "search", "", "list only the commands whose path, description or aliases contain every word")
	return cmd
}

// catalogQuery selects part of the command catalog. The zero value selects the
// whole catalog, which is what `commands` printed before it took flags.
type catalogQuery struct {
	Prefix   string
	Children bool
	Search   string
}

func queryCatalog(root *cobra.Command, q catalogQuery) ([]commandEntry, error) {
	node, path, product, group, err := resolveCatalogPrefix(root, q.Prefix)
	if err != nil {
		return nil, err
	}

	var entries []commandEntry
	switch {
	case q.Children:
		entries = catalogChildren(node, path, product, group)
	case node == root:
		entries = collectCommands(root, "", "", "")
	default:
		if isCatalogCommand(node) {
			entries = append(entries, newCommandEntry(node, path, product, group))
		}
		entries = append(entries, collectCommands(node, path, product, group)...)
	}

	if q.Search != "" {
		return searchCatalog(entries, q.Search)
	}
	return entries, nil
}

// resolveCatalogPrefix walks root to the command a space-separated path names,
// taking the same product and group collectCommands would assign on the way.
func resolveCatalogPrefix(root *cobra.Command, prefix string) (node *cobra.Command, path, product, group string, err error) {
	node = root
	for _, word := range strings.Fields(prefix) {
		var next *cobra.Command
		for _, child := range node.Commands() {
			if !skipInCatalog(child, path) && (child.Name() == word || child.HasAlias(word)) {
				next = child
				break
			}
		}
		if next == nil {
			return nil, "", "", "", exitcode.New(exitcode.Usage,
				fmt.Sprintf("--prefix %q: %q has no subcommand %q", prefix, catalogPathOrTop(path), word)).
				WithHint("start from the top level, with no prefix, and add one word of a listed command path at a time")
		}
		product, group = catalogScope(next, product, group)
		path = joinCatalogPath(path, next.Name())
		node = next
	}
	return node, path, product, group, nil
}

func catalogPathOrTop(path string) string {
	if path == "" {
		return "the top level"
	}
	return path
}

// catalogChildren lists node's direct children, each counted by the catalog
// commands under it. A command with no children lists itself, so a path that
// reaches a runnable command still answers with that command's row.
func catalogChildren(node *cobra.Command, path, product, group string) []commandEntry {
	var entries []commandEntry
	for _, child := range node.Commands() {
		if skipInCatalog(child, path) {
			continue
		}
		childPath := joinCatalogPath(path, child.Name())
		childProduct, childGroup := catalogScope(child, product, group)
		entry := commandEntry{Command: childPath, Description: child.Short, Product: childProduct, Group: childGroup}
		if isCatalogCommand(child) {
			entry = newCommandEntry(child, childPath, childProduct, childGroup)
		}
		if child.HasSubCommands() {
			entry.Subcommands = len(collectCommands(child, childPath, childProduct, childGroup))
		}
		if entry.Subcommands == 0 && !isCatalogCommand(child) {
			continue
		}
		entries = append(entries, entry)
	}
	if len(entries) == 0 && isCatalogCommand(node) && path != "" {
		entries = append(entries, newCommandEntry(node, path, product, group))
	}
	return entries
}

// searchCatalog keeps the entries whose path, description or aliases hold every
// word of search, each word matching the start of a word there. A search with
// no letters or digits is refused, since it would match every command.
func searchCatalog(entries []commandEntry, search string) ([]commandEntry, error) {
	words := catalogWords(search)
	if len(words) == 0 {
		return nil, exitcode.New(exitcode.Usage,
			fmt.Sprintf("--search %q has no letters or digits to match", search)).
			WithHint("search for one or more words, such as \"delete policy\"")
	}
	var kept []commandEntry
	for _, e := range entries {
		hay := catalogWords(e.Command + " " + e.Description + " " + strings.Join(e.Aliases, " "))
		if catalogMatchesAll(hay, words) {
			kept = append(kept, e)
		}
	}
	return kept, nil
}

// catalogMatchesAll reports whether every word of words has a form that starts
// some form of a word of hay.
func catalogMatchesAll(hay, words []string) bool {
	for _, w := range words {
		if !catalogMatchesOne(hay, w) {
			return false
		}
	}
	return true
}

func catalogMatchesOne(hay []string, word string) bool {
	for _, wf := range catalogWordForms(word) {
		for _, h := range hay {
			for _, hf := range catalogWordForms(h) {
				if strings.HasPrefix(hf, wf) {
					return true
				}
			}
		}
	}
	return false
}

// catalogWords lowercases s and splits it on anything but letters and digits.
func catalogWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// catalogWordForms returns w and each singular it can be the plural of, so
// "policies" yields "policy", "patches" yields "patch" and "caches" yields
// "cache". A wrong candidate costs nothing, because a match needs a real word
// to start with it.
func catalogWordForms(w string) []string {
	forms := []string{w}
	if len(w) <= 3 || !strings.HasSuffix(w, "s") || strings.HasSuffix(w, "ss") {
		return forms
	}
	forms = append(forms, w[:len(w)-1])
	if strings.HasSuffix(w, "es") {
		forms = append(forms, w[:len(w)-2])
	}
	if len(w) > 4 && strings.HasSuffix(w, "ies") {
		forms = append(forms, w[:len(w)-3]+"y")
	}
	return forms
}

// collectCommands recursively walks the command tree and returns leaf commands.
// product and group are inherited from parent context and updated as we descend.
func collectCommands(cmd *cobra.Command, prefix, product, group string) []commandEntry {
	var entries []commandEntry
	for _, child := range cmd.Commands() {
		if skipInCatalog(child, prefix) {
			continue
		}
		fullPath := joinCatalogPath(prefix, child.Name())
		childProduct, childGroup := catalogScope(child, product, group)
		if isCatalogCommand(child) {
			entries = append(entries, newCommandEntry(child, fullPath, childProduct, childGroup))
		}
		if child.HasSubCommands() {
			entries = append(entries, collectCommands(child, fullPath, childProduct, childGroup)...)
		}
	}
	return entries
}

// skipInCatalog reports whether child stays out of the catalog. parentPath is
// the path of child's parent, empty at the root.
//
// "commands" is skipped only at the root, where it is this catalog command
// itself. Matching the name at any depth is the same mistake chainSkip made
// with "version": it silently dropped `pro mdm-commands commands` — a real
// generated operation, and one the gateway refuses, so the catalog was missing
// exactly the entry a reader consults it for. "help" stays unconditional:
// cobra gives every command one.
func skipInCatalog(child *cobra.Command, parentPath string) bool {
	return child.Hidden || child.Name() == "help" || (child.Name() == "commands" && parentPath == "")
}

func joinCatalogPath(parentPath, name string) string {
	if parentPath == "" {
		return name
	}
	return parentPath + " " + name
}

// catalogScope returns the product and group child's subtree carries. Only
// top-level namespaces set the product: product is empty only at the root, so
// gating on it prevents a nested command that happens to be named after a
// namespace (e.g. "pro report security") from being re-tagged.
func catalogScope(child *cobra.Command, product, group string) (string, string) {
	if product == "" {
		switch child.Name() {
		case "pro", "protect", "school", "security", "platform":
			product = child.Name()
		}
	}
	if child.GroupID != "" {
		group = groupTitle(child.GroupID)
	}
	return product, group
}

func isCatalogCommand(cmd *cobra.Command) bool {
	return cmd.RunE != nil || cmd.Run != nil
}

func newCommandEntry(cmd *cobra.Command, fullPath, product, group string) commandEntry {
	var privileges []string
	if p := cmd.Annotations["jamf:privileges"]; p != "" {
		privileges = strings.Split(p, ",")
	}
	entry := commandEntry{
		Command:     fullPath,
		Description: cmd.Short,
		Product:     product,
		Group:       group,
		Destructive: cmd.Annotations["jamf:destructive"] == "true",
		Preview:     cmd.Annotations["jamf:preview"] == "true",
		Privileges:  privileges,
		API:         cmd.Annotations["jamf:api"],

		Gateway:          cmd.Annotations[annotationGateway],
		GatewayBasis:     cmd.Annotations[annotationGatewayBasis],
		GatewayDetail:    cmd.Annotations[annotationGatewayDetail],
		GatewaySuccessor: gatewaySuccessorOf(cmd),

		GatewayPrivileges:  gatewayPrivilegesOf(cmd),
		GatewayPermissions: gatewayPermissionsOf(cmd),

		Scopes: scopesOf(cmd),
	}

	// For leaf commands under a top-level group (e.g., "computers list"),
	// expose the group's aliases ("comp") so agents know "comp list" also works.
	if len(cmd.Aliases) > 0 {
		entry.Aliases = cmd.Aliases
	} else if parent := cmd.Parent(); parent != nil && len(parent.Aliases) > 0 {
		entry.Aliases = parent.Aliases
	}

	cmd.LocalFlags().VisitAll(func(f *pflag.Flag) {
		if !f.Hidden {
			entry.Flags = append(entry.Flags, "--"+f.Name)
		}
	})
	return entry
}

// commandEntriesToMaps converts command entries to the []map[string]interface{}
// format expected by the output formatter. When full is true, aliases and flags
// columns are included; otherwise only command and description are emitted
// for a compact table.
func commandEntriesToMaps(entries []commandEntry, full bool) []map[string]any {
	result := make([]map[string]any, len(entries))
	for i, e := range entries {
		m := map[string]any{
			"command":     e.Command,
			"description": e.Description,
		}
		if full {
			aliases := ""
			if len(e.Aliases) > 0 {
				aliases = strings.Join(e.Aliases, ", ")
			}
			flags := ""
			if len(e.Flags) > 0 {
				flags = strings.Join(e.Flags, ", ")
			}
			m["aliases"] = aliases
			m["flags"] = flags
			m["product"] = e.Product
			m["group"] = e.Group
			// Emit unconditionally (not just when true) so CSV and table output,
			// which derive their columns from the first row, carry the field for
			// every row rather than dropping it when the first row isn't destructive.
			m["destructive"] = e.Destructive
			// Positive-only, unlike destructive above: preview is a claim about
			// the endpoint's stability that only a spec can make, and most
			// commands' specs say nothing — so false on every row would read as
			// "this one is GA" rather than "nothing was declared". The cost is
			// that CSV and table output derive their columns from row 0 and will
			// not show it; it is a JSON signal, like privileges below.
			if e.Preview {
				m["preview"] = true
			}
			// Privileges, unlike destructive above, is positive-only: an empty
			// array would falsely assert "needs no privileges" for commands that
			// simply don't declare them (classic, platform, handwritten), so the
			// key is omitted when absent. It is primarily a JSON/agent + 403-hint
			// signal; CSV/table may not surface it (column set derives from row 0).
			if len(e.Privileges) > 0 {
				m["privileges"] = e.Privileges
			}
			// Positive-only for the same reason as privileges: hand-written
			// commands declare no API, and an empty string in every row would
			// read as a claim rather than an absence.
			if e.API != "" {
				m["api"] = e.API
			}
			// Positive-only, likewise: an empty "gateway" on every row would
			// read as "known to be served", which is a stronger claim than the
			// coverage manifest supports — most commands are simply not
			// annotated. The detail travels with it so a reader can weigh the
			// evidence rather than take the level on faith.
			if e.Gateway != "" {
				m["gateway"] = e.Gateway
				m["gatewayBasis"] = e.GatewayBasis
				m["gatewayDetail"] = e.GatewayDetail
				// Positive-only again: most refused commands have no
				// successor, and an empty string on every row would read as
				// "no replacement exists" rather than "none is recorded".
				if e.GatewaySuccessor != "" {
					m["gatewaySuccessor"] = e.GatewaySuccessor
				}
			}
			// Positive-only, as privileges is, and for the same reason: absent
			// means "no capability recorded", which is not "needs none".
			if len(e.GatewayPrivileges) > 0 {
				m["gatewayPrivileges"] = e.GatewayPrivileges
			}
			// Emitted independently of the slugs above: a Platform command's own
			// privileges are already the capability vocabulary, so it has a
			// Jamf Account rendering without a second slug list to carry.
			if len(e.GatewayPermissions) > 0 {
				m["gatewayPermissions"] = e.GatewayPermissions
			}
			// Positive-only: a Pro or Classic command carries no declared level
			// and the three Jamf Account specs declare none either, so an empty
			// array on every row would read as "any level works".
			if len(e.Scopes) > 0 {
				m["scopes"] = e.Scopes
			}
			// Positive-only: zero is every row of a whole-catalog listing,
			// where no row stands for a subtree.
			if e.Subcommands > 0 {
				m["subcommands"] = e.Subcommands
			}
		}
		result[i] = m
	}
	return result
}

// resolveProduct determines the product type. The command's own namespace is
// definitive when it has one; otherwise the config profile's product field
// decides.
//
// Only the top-level namespace counts, and matching at any depth is what made
// `pro report security` resolve as Jamf Security Cloud: the walk started at the
// leaf, so the innermost name won. PersistentPreRunE then returned early on the
// security branch without building cliCtx.Client, and the command dereferenced
// a nil one — a SIGSEGV where the same input used to be a clean error, because
// securityPlatformSDKClient now succeeds from the generic JAMF_* credentials
// where resolveSecurityClient used to fail for want of Radar ones. This is the
// same hazard collectCommands guards with rootOnlySkip; the catalog walk was
// fixed and the auth walk was not.
func resolveProduct(cmd *cobra.Command, cfg *config.Config) string {
	if ns := topLevelNamespace(cmd); ns != "" {
		return ns
	}

	// Fall back to profile product field
	profileName := profile
	if profileName == "" {
		profileName = os.Getenv("JAMF_PROFILE")
	}
	if profileName == "" {
		profileName = cfg.DefaultProfile
	}
	if profileName == "" {
		return "pro"
	}
	p, ok := cfg.Profiles[profileName]
	if !ok {
		return "pro"
	}
	switch p.Product {
	case "protect":
		return "protect"
	case "school":
		return "school"
	case "security":
		return "security"
	default:
		return "pro"
	}
}

// topLevelNamespace returns the product namespace cmd sits under — the name of
// its ancestor that is a direct child of the root — or "" when cmd is the root
// itself or its namespace is not a product.
//
// Deliberately not a match at any depth: a subcommand may legitimately be named
// after a namespace (`pro report security`), and only the top level says which
// product's credentials and client the invocation needs.
func topLevelNamespace(cmd *cobra.Command) string {
	if cmd == nil {
		return ""
	}
	top := cmd
	for top.Parent() != nil && top.Parent().Parent() != nil {
		top = top.Parent()
	}
	if top.Parent() == nil {
		return "" // cmd is the root
	}
	switch top.Name() {
	case "protect", "school", "security", "pro":
		return top.Name()
	}
	return ""
}

// clearableProtectCache is a jamfprotect.TokenCache that stores tokens on disk
// (using the same file format as the SDK's built-in FileTokenCache) and
// supports forced invalidation via Clear(). Clear() marks the cache as bypassed
// so the next Load call returns nothing, forcing the SDK to exchange fresh
// credentials. Store resets the bypass flag and persists the new token.
//
// The SDK calls Load/Store with a pre-computed key (sha256 of baseURL+clientID),
// so we use it directly as the filename suffix — no key derivation needed here.
type clearableProtectCache struct {
	dir     string
	mu      sync.Mutex
	cleared bool
	lastKey string
}

func (c *clearableProtectCache) Load(key string) (string, time.Time, bool) {
	c.mu.Lock()
	cleared := c.cleared
	c.lastKey = key
	c.mu.Unlock()
	if cleared {
		_ = os.Remove(filepath.Join(c.dir, "jamfprotect-token-"+key))
		return "", time.Time{}, false
	}
	data, err := os.ReadFile(filepath.Join(c.dir, "jamfprotect-token-"+key))
	if err != nil {
		return "", time.Time{}, false
	}
	var entry struct {
		AccessToken string    `json:"access_token"`
		ExpiresAt   time.Time `json:"expires_at"`
	}
	if err := json.Unmarshal(data, &entry); err != nil || entry.AccessToken == "" {
		return "", time.Time{}, false
	}
	return entry.AccessToken, entry.ExpiresAt, true
}

func (c *clearableProtectCache) Store(key string, token string, expiresAt time.Time) error {
	c.mu.Lock()
	c.cleared = false
	c.mu.Unlock()
	if err := os.MkdirAll(c.dir, 0o700); err != nil {
		return fmt.Errorf("creating protect token cache dir: %w", err)
	}
	data, err := json.Marshal(struct {
		AccessToken string    `json:"access_token"`
		ExpiresAt   time.Time `json:"expires_at"`
	}{token, expiresAt})
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(c.dir, "jamfprotect-token-"+key), data, 0o600)
}

// Clear removes any cached token from disk (if the key is known) and marks the
// cache as bypassed so the next Load returns nothing, forcing the SDK to
// exchange fresh credentials. Store resets the bypass automatically.
func (c *clearableProtectCache) Clear() {
	c.mu.Lock()
	c.cleared = true
	key := c.lastKey
	c.mu.Unlock()
	if key != "" {
		_ = os.Remove(filepath.Join(c.dir, "jamfprotect-token-"+key))
	}
}

// resolveProtectClient constructs a Jamf Protect SDK client from config/flags/env
// and assigns it to cliCtx.ProtectClient.
func resolveProtectClient(cfg *config.Config, cliCtx *registry.CLIContext) error {
	profileName := profile
	if profileName == "" {
		profileName = os.Getenv("JAMF_PROFILE")
	}

	url := serverURL
	cid := clientID
	csecret := clientSecret

	// Environment variable fallbacks (Protect-specific)
	if url == "" {
		url = os.Getenv("JAMFPROTECT_URL")
	}
	if cid == "" {
		cid = os.Getenv("JAMFPROTECT_CLIENT_ID")
	}
	if csecret == "" {
		csecret = os.Getenv("JAMFPROTECT_CLIENT_SECRET")
	}

	// Fill from config profile
	if p, _, err := config.GetProfile(cfg, profileName); err == nil {
		if url == "" {
			url = p.URL
		}
		if cid == "" && p.ClientID != "" {
			resolved, err := config.ResolveSecret(p.ClientID)
			if err != nil {
				return fmt.Errorf("resolving client-id from profile: %w", err)
			}
			cid = resolved
		}
		if csecret == "" && p.ClientSecret != "" {
			resolved, err := config.ResolveSecret(p.ClientSecret)
			if err != nil {
				return fmt.Errorf("resolving client-secret from profile: %w", err)
			}
			csecret = resolved
		}
	}

	// Also check generic env vars as fallback
	if url == "" {
		url = os.Getenv("JAMF_URL")
	}
	if cid == "" {
		cid = os.Getenv("JAMF_CLIENT_ID")
	}
	if csecret == "" {
		csecret = os.Getenv("JAMF_CLIENT_SECRET")
	}

	if url == "" {
		return exitcode.New(exitcode.Usage, "server URL is required: use --url, JAMFPROTECT_URL env var, or configure a protect profile")
	}
	if cid == "" || csecret == "" {
		return exitcode.New(exitcode.Usage, "client-id and client-secret are required for Jamf Protect: use JAMFPROTECT_CLIENT_ID/JAMFPROTECT_CLIENT_SECRET env vars, or configure a protect profile")
	}

	stdClient := newProtectHTTPClient()
	if shouldShowSpinner() {
		stdClient.Transport = &spinnerTransport{inner: stdClient.Transport}
	}

	protectOpts := []jamfprotect.Option{
		jamfprotect.WithUserAgent(useragent.String()),
		jamfprotect.WithHTTPClient(stdClient),
	}
	if cacheDir, err := os.UserCacheDir(); err == nil {
		cache := &clearableProtectCache{dir: filepath.Join(cacheDir, "jamf-cli")}
		protectOpts = append(protectOpts, jamfprotect.WithTokenCache(cache))
		cliCtx.ClearProtectToken = cache.Clear
	}
	sdkClient := jamfprotect.NewClient(url, cid, csecret, protectOpts...)
	cliCtx.ProtectClient = sdkClient
	cliCtx.ProtectURL = url
	return nil
}

// resolveSchoolClient constructs a Jamf School SDK client from config/flags/env
// and assigns it to cliCtx.SchoolClient.
func resolveSchoolClient(cfg *config.Config, cliCtx *registry.CLIContext) error {
	profileName := profile
	if profileName == "" {
		profileName = os.Getenv("JAMF_PROFILE")
	}

	url := serverURL
	networkID := os.Getenv("JAMFSCHOOL_NETWORK_ID")
	apiKey := os.Getenv("JAMFSCHOOL_API_KEY")

	// Environment variable fallbacks (School-specific)
	if url == "" {
		url = os.Getenv("JAMFSCHOOL_URL")
	}

	// Platform API credentials (optional — enables blueprints + DDM reports)
	platformURL := os.Getenv("JAMFSCHOOL_PLATFORM_URL")
	cid := os.Getenv("JAMF_CLIENT_ID")
	csecret := os.Getenv("JAMF_CLIENT_SECRET")
	tid := os.Getenv("JAMF_TENANT_ID")

	// Reset per resolution, for the reason ResolveAuthForProfile and
	// resolveScope do: this runs more than once in one process, and a stale
	// record would put a sentence about the wrong profile on a later error.
	resetPlatformScopeRecords()

	// Fill from config profile. resolvedName rather than a discarded blank: an
	// empty -p resolves to default-profile inside GetProfile, and the withheld
	// note has to be able to name the profile whose level it passed over.
	if p, resolvedName, err := config.GetProfile(cfg, profileName); err == nil {
		if url == "" {
			url = p.URL
		}
		if networkID == "" && p.NetworkID != "" {
			resolved, err := config.ResolveSecret(p.NetworkID)
			if err != nil {
				return fmt.Errorf("resolving network-id from profile: %w", err)
			}
			networkID = resolved
		}
		if apiKey == "" && p.APIKey != "" {
			resolved, err := config.ResolveSecret(p.APIKey)
			if err != nil {
				return fmt.Errorf("resolving api-key from profile: %w", err)
			}
			apiKey = resolved
		}
		// Platform credentials from profile (env vars take precedence)
		if platformURL == "" && p.PlatformURL != "" {
			platformURL = p.PlatformURL
		}
		if cid == "" && p.ClientID != "" {
			resolved, err := config.ResolveSecret(p.ClientID)
			if err != nil {
				return fmt.Errorf("resolving client-id from profile: %w", err)
			}
			cid = resolved
		}
		if csecret == "" && p.ClientSecret != "" {
			resolved, err := config.ResolveSecret(p.ClientSecret)
			if err != nil {
				return fmt.Errorf("resolving client-secret from profile: %w", err)
			}
			csecret = resolved
		}
		// A profile's level belongs to the profile's own integration — the same
		// rule ResolveAuthForProfile and resolveScope apply. This was the third
		// copy of the ladder and the one that still spliced: a school profile
		// carrying platform-url, keychain credentials and tenant-id, in a
		// pipeline exporting JAMF_CLIENT_ID/JAMF_CLIENT_SECRET for a different
		// integration, built the platform client from the environment's
		// credentials and the profile's X-Tenant-Id, with nothing recorded for a
		// note to explain it.
		if tid == "" && p.TenantID != "" {
			if profileScopeAppliesTo(resolvedName, p.ClientID) {
				tid = p.TenantID
			} else {
				recordWithheldProfileScope(resolvedName, "tenant", p.TenantID)
			}
		}
	}

	// Also check generic env vars as fallback
	if url == "" {
		url = os.Getenv("JAMF_URL")
	}

	if url == "" {
		return exitcode.New(exitcode.Usage, "server URL is required: use --url, JAMFSCHOOL_URL env var, or configure a school profile")
	}
	if networkID == "" || apiKey == "" {
		return exitcode.New(exitcode.Usage, "network-id and api-key are required for Jamf School: use JAMFSCHOOL_NETWORK_ID/JAMFSCHOOL_API_KEY env vars, or configure a school profile")
	}

	stdClient := newSchoolHTTPClient()
	if shouldShowSpinner() {
		stdClient.Transport = &spinnerTransport{inner: stdClient.Transport}
	}

	schoolOpts := []jamfschool.Option{
		jamfschool.WithUserAgent(useragent.String()),
		jamfschool.WithHTTPClient(stdClient),
	}
	cliCtx.SchoolClient = jamfschool.NewClient(url, networkID, apiKey, schoolOpts...)

	// When platform credentials are present, also construct the Platform SDK
	// client for blueprint and DDM report commands.
	if platformURL != "" && cid != "" && csecret != "" && tid != "" {
		// School reaches the Platform API for blueprints and DDM reports only;
		// Security Cloud is not part of that surface, so it has no tenant here.
		sdk, err := newPlatformSDKClient(
			platformURL, cid, csecret, auth.TenantScope(tid),
			shouldShowSpinner(),
		)
		if err != nil {
			return err
		}
		cliCtx.PlatformSDKClient = sdk
	}

	return nil
}

// resolveSecurityClient constructs a Jamf Security Cloud client from
// config/flags/env and assigns it to cliCtx.SecurityClient. Unlike Pro/
// Protect/School, Security Cloud has one shared production host
// (api.wandera.com) across all customers — tenancy is carried inside the
// login JWT's customer_id claim, not the URL — so a URL is not required
// here: security.NewClient falls back to its own defaults (api.wandera.com /
// sse.jamf.com) when both are empty.
//
// The Radar host is overridden only by JAMFSECURITY_URL, never by --url or
// the profile's url: those name the Jamf Pro instance or the platform gateway,
// and the /v1/login request carries the Radar secret as Basic auth to
// whatever host this resolves to.
//
// Also unlike those products, Security provisions a separate application
// ID/secret per API (Risk, Device Lifecycle, SSE) — any subset may be
// configured, and only commands that touch an unconfigured API fail (with a
// "run security setup" hint), rather than failing here for the whole product.
func resolveSecurityClient(cfg *config.Config, cliCtx *registry.CLIContext) error {
	return buildSecurityClient(cfg, cliCtx, http.DefaultTransport)
}

func buildSecurityClient(cfg *config.Config, cliCtx *registry.CLIContext, transport http.RoundTripper) error {
	profileName := profile
	if profileName == "" {
		profileName = os.Getenv("JAMF_PROFILE")
	}

	url := os.Getenv("JAMFSECURITY_URL")
	sseURL := os.Getenv("JAMFSECURITY_SSE_URL")

	riskID, riskSecret := os.Getenv("JAMFSECURITY_RISK_CLIENT_ID"), os.Getenv("JAMFSECURITY_RISK_CLIENT_SECRET")
	lifecycleID, lifecycleSecret := os.Getenv("JAMFSECURITY_LIFECYCLE_CLIENT_ID"), os.Getenv("JAMFSECURITY_LIFECYCLE_CLIENT_SECRET")
	sseID, sseSecret := os.Getenv("JAMFSECURITY_SSE_CLIENT_ID"), os.Getenv("JAMFSECURITY_SSE_CLIENT_SECRET")

	// Fill any still-empty values from the config profile.
	if p, _, err := config.GetProfile(cfg, profileName); err == nil {
		if sseURL == "" {
			sseURL = p.SSEURL
		}

		var resolveErr error
		fillPair := func(scope string, id, secret *string, profileID, profileSecret string) {
			if resolveErr != nil {
				return
			}
			// Treat id/secret as an atomic pair: if one half already came
			// from the environment and the other would be backfilled from
			// the profile, refuse rather than risk splicing together a
			// mismatched credential pair that surfaces as an opaque 401.
			idFromEnv, secretFromEnv := *id != "", *secret != ""
			if idFromEnv && !secretFromEnv && profileSecret != "" {
				resolveErr = fmt.Errorf("JAMFSECURITY_%s_CLIENT_ID is set via env but the client secret would come from the config profile; set both via env or neither", scope)
				return
			}
			if secretFromEnv && !idFromEnv && profileID != "" {
				resolveErr = fmt.Errorf("JAMFSECURITY_%s_CLIENT_SECRET is set via env but the client ID would come from the config profile; set both via env or neither", scope)
				return
			}
			if *id == "" && profileID != "" {
				resolved, err := config.ResolveSecret(profileID)
				if err != nil {
					resolveErr = fmt.Errorf("resolving credential from profile: %w", err)
					return
				}
				*id = resolved
			}
			if *secret == "" && profileSecret != "" {
				resolved, err := config.ResolveSecret(profileSecret)
				if err != nil {
					resolveErr = fmt.Errorf("resolving credential from profile: %w", err)
					return
				}
				*secret = resolved
			}
		}
		fillPair("RISK", &riskID, &riskSecret, p.RiskClientID, p.RiskClientSecret)
		fillPair("LIFECYCLE", &lifecycleID, &lifecycleSecret, p.LifecycleClientID, p.LifecycleClientSecret)
		fillPair("SSE", &sseID, &sseSecret, p.SSEClientID, p.SSEClientSecret)
		if resolveErr != nil {
			return resolveErr
		}
	}

	// Part of Jamf Security Cloud is served on the platform gateway
	// (/api/securitycloud — DNS, ZTNA, content categories, device groups, UEM
	// Connect) rather than on api.wandera.com, and reached with platform
	// client-credentials plus a Security Cloud tenant ID instead of the scoped
	// pairs above. A profile may carry either set or both, so this is resolved
	// independently and neither half is required.
	if err := checkScopeConflict(cfg, profileName); err != nil {
		return err
	}
	platformSDK, err := securityPlatformSDKClient(cfg, profileName)
	if err != nil {
		return err
	}
	cliCtx.PlatformSDKClient = platformSDK

	if riskID == "" && lifecycleID == "" && sseID == "" && cliCtx.PlatformSDKClient == nil {
		return exitcode.New(exitcode.Usage, "no Jamf Security Cloud credentials configured: run 'jamf-cli security setup', or set JAMFSECURITY_RISK_CLIENT_ID/SECRET, JAMFSECURITY_LIFECYCLE_CLIENT_ID/SECRET, and/or JAMFSECURITY_SSE_CLIENT_ID/SECRET env vars. For the gateway-served commands (dns-*, ztna-*, content-categories, device-groups, uem-*) configure a platform profile: 'jamf-cli config add-profile <name> --auth-method platform --tenant-id <id>'")
	}

	if strings.HasPrefix(url, "http://") || strings.HasPrefix(sseURL, "http://") {
		fmt.Fprintln(os.Stderr, "WARNING: using HTTP (not HTTPS) — credentials will be sent in plaintext")
	}

	transport = verboseRoundTripper(transport, false)
	stdClient := &http.Client{Timeout: 60 * time.Second, Transport: transport}
	if shouldShowSpinner() {
		stdClient.Transport = &spinnerTransport{inner: transport}
	}

	cliCtx.SecurityClient = security.NewClient(
		security.WithUserAgent(useragent.String()),
		security.WithHTTPClient(stdClient),
		security.WithAPIBaseURL(url),
		security.WithSSEBaseURL(sseURL),
		security.WithRiskCredentials(riskID, riskSecret),
		security.WithLifecycleCredentials(lifecycleID, lifecycleSecret),
		security.WithSSECredentials(sseID, sseSecret),
	)
	return nil
}

// FormatError writes a structured JSON error to stdout when the output format
// is "json". Returns true if the error was handled, false otherwise (caller
// should fall back to plain stderr).
func FormatError(err error) bool {
	return formatErrorTo(os.Stdout, err, errorConfigDefault(), output.IsTerminal(os.Stdout.Fd()), outFile != "")
}

// errorFormat answers which format an error should be rendered in.
//
// resolved is outputFmt, empty until PersistentPreRunE fills it. Cobra
// validates args and parses flags before that runs, so errors from those two
// paths arrive unresolved, and this reproduces the answer PersistentPreRunE
// would have given. Without it a piped run got the envelope for a RunE error
// and plain text for an Args refusal: two answers to one question, which is
// worse than either alone.
//
// Split out from formatErrorTo because the interesting inputs are whether
// stdout is a terminal and what the profile pins, and a test writing to a pipe
// can never be the first. Both arrive as arguments so this stays a pure
// decision; errorConfigDefault supplies the second at the one real call site.
func errorFormat(resolved, configDefault string, stdoutTTY, hasOutFile bool) string {
	if resolved != "" {
		return resolved
	}
	return output.ResolveFormat(false, "", configDefault, stdoutTTY, hasOutFile)
}

// errorConfigDefault reads the profile's default-output for an error that is
// being rendered before PersistentPreRunE resolved one.
//
// It exists because skipping it gave a profile pinning `default-output: json`
// two answers to one question on a terminal: an Args refusal printed plain text
// while a RunE refusal, raised after resolution, printed the envelope. On main
// both printed the envelope, so this PR introduced the divergence rather than
// removing one — against the reasoning it is justified by.
//
// A failed load answers "", which falls back to the terminal decision. That is
// the right failure: an unreadable config cannot be what the operator asked
// for, and the process is already exiting.
func errorConfigDefault() string {
	cfg, err := config.Load()
	if err != nil || cfg == nil {
		return ""
	}
	return cfg.DefaultOutput
}

// formatErrorTo writes the JSON error envelope to w when output is "json",
// including the remediation hint and any structured details when present.
//
// stdoutTTY and hasOutFile are parameters rather than read here, for the same
// reason errorFormat takes them: a test writes to a pipe, so nothing that reads
// the real terminal can exercise the branch where a human is watching.
// Replacing the IsTerminal argument at the single call site with a literal
// false — treating every invocation as piped — left every test in this package
// and in cmd/jamf-cli passing.
func formatErrorTo(w io.Writer, err error, configDefault string, stdoutTTY, hasOutFile bool) bool {
	if errorFormat(outputFmt, configDefault, stdoutTTY, hasOutFile) != "json" {
		return false
	}
	code := exitcode.CodeFrom(err)
	envelope := map[string]any{
		"error":        exitcode.CodeName(code),
		"message":      err.Error(),
		"exitCode":     code,
		"exitCodeName": exitcode.CodeName(code),
	}
	var e *exitcode.Error
	if errors.As(err, &e) {
		if e.Hint != "" {
			envelope["hint"] = e.Hint
		}
		for k, v := range e.Details {
			envelope[k] = v
		}
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(envelope); err != nil {
		return false // stdout broken (e.g. SIGPIPE); fall back to stderr
	}
	return true
}

// FprintError writes a human-facing error (and a "hint:" line when present) to
// w. Used by main when the JSON envelope path does not apply.
func FprintError(w io.Writer, err error) {
	_, _ = fmt.Fprintln(w, output.SanitizeTerminalLines(err.Error()))
	var e *exitcode.Error
	if errors.As(err, &e) && e.Hint != "" {
		_, _ = fmt.Fprintf(w, "hint: %s\n", output.SanitizeTerminalLines(e.Hint))
	}
}

// ClassifyError normalizes framework errors that carry no explicit exit code so
// they map to the documented codes. Cobra's flag-group and required-flag
// validators report a wrong invocation as a plain error, which defaults to exit
// 1; classify those as a usage error (2) to match the unknown-flag path handled
// by SetFlagErrorFunc. Errors that already carry an exit code pass through
// unchanged — including the unknown-flag errors and every argument-count error,
// which classifyArgsErrors codes at its own call site.
//
// Only two prefixes were listed at first, so `pro backup` with no --output
// exited 1 while `pro backup --nosuchflag` exited 2, the two halves of one
// mistake answering differently on every command in the CLI that calls
// MarkFlagRequired. Exit 1 is this CLI's generic failure, so a wrapper could not
// tell "you invoked it wrong" from "the request failed", which is the whole
// distinction exitcode.Usage exists to draw.
func ClassifyError(err error) error {
	if err == nil {
		return nil
	}
	var e *exitcode.Error
	if errors.As(err, &e) {
		return err
	}
	for _, p := range usageErrorPrefixes {
		if strings.HasPrefix(err.Error(), p) {
			return exitcode.Wrap(exitcode.Usage, err)
		}
	}
	return err
}

// declaredPositionals reads the positional contract a command states in its Use
// string: how many placeholders it documents, and whether the last of them is
// variadic. Cobra's own "[flags]" and "--" tokens are not positionals.
//
// The Use string is the only place that contract is written once, so both the
// stray-positional guard and the test that holds every leaf to it read the
// arity from here rather than each carrying its own idea of the shape.
func declaredPositionals(use, name string) (count int, variadic bool) {
	fields := strings.Fields(use)
	if len(fields) > 0 && fields[0] == name {
		fields = fields[1:]
	}
	for _, f := range fields {
		switch f {
		case "[flags]", "--", "[--]":
			continue
		}
		count++
		if strings.Contains(f, "...") {
			variadic = true
		}
	}
	return count, variadic
}

// Cobra's own format literals for an invocation that is wrong rather than a
// request that failed. Prefix matching is forced, not chosen. Cobra returns
// these as plain errors with no type to assert on, and SetFlagErrorFunc is
// reached only from ParseFlags, never from ValidateRequiredFlags or
// ValidateFlagGroups. Each const is cobra's literal verbatim, so an upstream
// reword fails TestUsageErrorPrefixesMatchCobrasOwnMessages by name instead of
// silently returning those invocations to exit 1.
//
// Argument counts are deliberately not on this list. classifyArgsErrors codes
// them where cobra calls the validator, so the two prefixes they used to need,
// "accepts " and "requires at least ", are gone entirely. Both matched a
// user-supplied path at character zero: `pro packages upload --file "accepts x"`
// and `protect backup --output "requires at least a dir"` reported a plain
// failure as exit 2, while the same commands reported the identical failure as
// exit 1 for a directory named anything else.
//
// So a candidate prefix has to be judged against the messages this repository
// can assemble, not against the literals it declares. errors.As returns early
// for anything internal/client built, which leaves only errors from this
// repository's own Go code — and several of those interpolate a caller-supplied
// path or URL at character zero (grep `Errorf("%[sv]`; a `%q` site cannot
// collide, its first character being a quote). A prefix is safe when landing on
// it at character zero would take a whole cobra clause reproduced verbatim, as
// all four below would. A prefix that opens on one ordinary English word is not
// safe however long the rest of its literal is.
//
// `invalid argument ` (cobra's OnlyValidArgs) is absent for a third reason. No
// command here sets ValidArgs, and syscall.EINVAL.Error() is exactly "invalid
// argument", so the prefix would match an OS error verbatim. pflag's own
// invalid-argument error already reaches exit 2 through SetFlagErrorFunc.
const (
	usagePrefixUnknownCommand = "unknown command"
	usagePrefixRequiredFlags  = "required flag(s)"
	// Covers MarkFlagsRequiredTogether and MarkFlagsMutuallyExclusive both,
	// because cobra opens the two messages with the same clause.
	usagePrefixFlagGroup      = "if any flags in the group ["
	usagePrefixFlagGroupOneOf = "at least one of the flags in the group ["
)

var usageErrorPrefixes = []string{
	usagePrefixUnknownCommand,
	usagePrefixRequiredFlags,
	usagePrefixFlagGroup,
	usagePrefixFlagGroupOneOf,
}

// asUsageError codes err as a usage error unless it already carries a code.
//
// exitcode.Wrap builds a fresh *exitcode.Error around whatever it is handed and
// CodeFrom reads the outermost one, so wrapping an already-coded error would
// overwrite its code with Usage. The guard is what makes the wrap idempotent.
func asUsageError(err error) error {
	var e *exitcode.Error
	if err == nil || errors.As(err, &e) {
		return err
	}
	return exitcode.Wrap(exitcode.Usage, err)
}

// classifyArgsErrors wraps every positional-argument validator in the tree so a
// wrong argument count carries exitcode.Usage from the one place cobra reports
// it, command.go's single `c.Args(c, args)` call site.
//
// The alternative was two more entries in usageErrorPrefixes, and those two had
// to be "accepts " and "requires at least " — broad enough to match a
// user-supplied path at character zero, which is documented above the const
// block. Coding the validator instead removes the guess: the error is known to
// be an argument-count error because of where it came from, not because of how
// it reads.
//
// A command whose Args is nil must stay nil. Find consults that field to decide
// whether to run legacyArgs, which is what rejects an unknown command at the
// root and what guardUnknownSubcommands leaves in place for every group parent
// below it; assigning a validator to a nil field would silently switch that off.
//
// Cobra adds three commands of its own after this walk, from ExecuteC: the help
// command and the default completion command (which this CLI pre-empts with its
// own) both leave Args nil, so neither is affected. __complete sets
// MinimumNArgs(1) and so keeps exit 1 for a malformed shell-completion probe,
// which no shell reads — completion is consumed from stdout.
func classifyArgsErrors(cmd *cobra.Command) {
	for _, c := range cmd.Commands() {
		classifyArgsErrors(c)
	}
	if cmd.Args == nil {
		return
	}
	declared := cmd.Args
	cmd.Args = func(c *cobra.Command, args []string) error {
		return asUsageError(declared(c, args))
	}
}

// noAuthAnnotation marks a single command that calls no API, so PersistentPreRunE
// skips auth for it. An annotation travels with the one command it is set on,
// which a third name map could not: matching a name is what makes chainSkip a
// silent auth bypass for any other command that happens to share it, and what
// rootOnlySkip exists to contain.
const noAuthAnnotation = "jamf:no-auth"

// noAuthWhenFlagAnnotation names a bool flag on the command it is set on that
// makes the command auth-free — it answers from this binary alone and sends no
// request. The value is the flag name.
//
// It exists because auth is resolved per command, not per invocation, so a
// command that usually needs credentials and sometimes does not had no way to
// say so: `pro open --list` renders a table compiled into the binary and was
// refused for a missing server URL.
const noAuthWhenFlagAnnotation = "jamf:no-auth-when-flag"

// groupParentAnnotation marks a parent command that guardUnknownSubcommands made
// runnable solely to reject unknown subcommands. PersistentPreRunE skips auth for
// these — a group parent never calls an API itself.
const groupParentAnnotation = "jamfcli/group-parent"

// secretPositionalAnnotation marks a command whose stray positional is most
// likely a secret meant for its body, so the refusal must not echo it. erase
// takes a Find My PIN in a body that has no flag of its own to name it.
const secretPositionalAnnotation = "jamf:secret-positional"

// guardUnknownSubcommands makes every non-root group parent reject an unknown
// subcommand with a "did you mean" hint and a usage exit code. Cobra applies
// this only to the root command (via legacyArgs in Find); a child parent would
// otherwise silently print help and exit 0.
//
// We attach a RunE rather than an Args validator because cobra short-circuits a
// non-runnable command to help before arguments are ever validated, so an Args
// validator on a pure group never runs. Making the parent runnable routes it
// through RunE, where args are available — and the annotation lets the auth
// pre-run skip it.
func guardUnknownSubcommands(cmd *cobra.Command) {
	for _, c := range cmd.Commands() {
		guardUnknownSubcommands(c)
	}
	if !cmd.HasParent() || !cmd.HasSubCommands() || cmd.Runnable() {
		return
	}
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[groupParentAnnotation] = "true"
	cmd.RunE = func(c *cobra.Command, args []string) error {
		if len(args) == 0 {
			return c.Help() // bare parent (e.g. `pro buildings`) shows help
		}
		return unknownSubcommandError(c, args[0])
	}
}

// guardStrayPositionals makes every leaf command that documents no positional
// argument refuse one. Cobra validates Args per command and has no default, so
// such a leaf accepted any positional and threw it away: `pro backup /tmp/out`
// ran a whole backup and ignored the directory, which --output takes.
//
// The Use string decides, because it is where each command already states its
// positional contract. A leaf that documents a placeholder keeps whatever
// validator it declares, and TestEveryLeafRefusesAnUndocumentedPositional fails
// when it declares none.
//
// It walks what is registered at construction time. Cobra's own default help
// command is added later, inside ExecuteC, so `help` keeps its stock validator
// and still discards a stray positional. That is left alone: it prints text and
// makes no request, and its real arity is a whole command path rather than the
// single `[command]` its Use suggests.
func guardStrayPositionals(cmd *cobra.Command) {
	for _, c := range cmd.Commands() {
		guardStrayPositionals(c)
	}
	// A parent belongs to guardUnknownSubcommands instead, whose RunE reads the
	// argument to name it in the "did you mean" hint; an Args validator would
	// refuse the call before that hint is built.
	if !cmd.Runnable() || cmd.HasSubCommands() {
		return
	}
	count, _ := declaredPositionals(cmd.Use, cmd.Name())
	if count > 0 {
		return
	}
	// A leaf that declares refuseStrayPositionals by hand keeps it, and still
	// needs the completion half below, so the two are decided separately.
	if cmd.Args == nil {
		cmd.Args = refuseStrayPositionals
	}
	// Cobra derives no completion from Args, so the leaf would still offer
	// filenames for the positional it refuses.
	if cmd.ValidArgsFunction == nil && len(cmd.ValidArgs) == 0 {
		cmd.ValidArgsFunction = cobra.NoFileCompletions
	}
}

// secretFlagSegments are the words that mark a --set key as naming a
// credential.
//
// Words rather than substrings: "mapping" contains "pin", and "keychain"
// contains "key", so a substring test redacts values that carry no secret.
var secretFlagSegments = map[string]bool{
	"password": true, "passcode": true, "pin": true,
	"token": true, "secret": true, "key": true,
}

// secretShapedAssignment reports whether a stray positional is itself a
// key=value pair whose key names a credential — the shape a dropped --set
// leaves behind.
//
// carriesASecretFlag cannot see this one. --set is a stringArray, not a string,
// and its NAME carries no secret word while its value can: `--set` is
// repeatable, so omitting it before the second pair drops that pair to a
// positional. CLAUDE.md names `--set deviceSyncAuth.clientSecret=…` as a real
// invocation it discourages because the value reaches shell history and ps;
// echoing it here adds the third vector that paragraph names, the CI log.
//
// A body key is camelCase where a flag name is hyphenated, so a separator is
// inserted at each lower-to-upper transition and the one segment set reads
// both. Keyed on the value rather than on "does this leaf take --set", because
// the coarse form would hide an ordinary typo on several hundred leaves.
func secretShapedAssignment(v string) bool {
	key, _, ok := strings.Cut(v, "=")
	if !ok {
		return false
	}
	// Split the key on camelCase boundaries as well as separators, then match a
	// segment exactly; fall back to a suffix for a key with no boundary at all.
	//
	// Two boundaries, and the second is what a naive rule misses. A separator
	// before EVERY uppercase rune shredded a run of capitals into single
	// letters, so TOKEN= normalised to "-t-o-k-e-n" and matched nothing while
	// the doc comment claimed a transition rule. Inserting one only at
	// lower-to-upper then misses the other end of a run: SECRETValue keeps V
	// attached to SECRET, because V follows an uppercase T.
	for _, seg := range redact.Words(key) {
		if secretFlagSegments[seg] {
			return true
		}
	}
	// A key with no boundary and no separator — apikey, clientsecret,
	// authtoken — is one opaque segment the exact match cannot reach.
	//
	// Matched as a SUFFIX rather than anywhere in the segment, because a field
	// that holds a credential names it last: clientSecret, apiKey, authToken.
	// A plain substring test caught "pin" inside "mapping" and "key" starting
	// "keychain", so `--set deviceFieldMappings.userEmailMapping=x` would have
	// redacted a value that is no secret. Over-redaction is the right bias on
	// the value side — a false negative prints a credential — but it is not a
	// reason to stop distinguishing.
	for _, seg := range redact.Words(key) {
		for word := range secretFlagSegments {
			if strings.HasSuffix(seg, word) {
				return true
			}
		}
	}
	return false
}

// setPairSplitByASpace reports whether a stray positional on cmd is most likely
// the value half of a --set pair typed with a space instead of an "=".
//
// It asks the FLAG SET, not the value. `--set <key> <value>` has cobra take the
// key as the flag's one element and drop the value to args[0], so what
// identifies the invocation is that a supplied --set element itself carries no
// "=" — nothing about the value. Keying on the value failed in both directions
// at once: an early return on any "=" in it echoed a credential whose value
// contains one, which is routine for an Intune or Azure application secret
// (base64 padding, or the character itself), and
// `--set deviceSyncAuth.clientSecret 'dGVzdHNlY3JldA=='` printed it verbatim;
// while `--set vendor=JAMF_PRO body.json` redacted an ordinary filename,
// because supplying --set is exactly what a caller building a body does. So the
// narrowing this comment used to claim did not hold where it was claimed.
//
// Every --set in the tree is a StringArrayVar with a nil default — 231 sites,
// checked — so one accessor reaches all of them. The Changed gate is redundant
// against that default, since an unsupplied flag yields an empty slice and the
// loop below returns false either way; it is kept because a future non-nil
// default would otherwise read as a supplied pair, and
// TestSetPairSplitIgnoresAnUnsuppliedDefault pins that.
func setPairSplitByASpace(cmd *cobra.Command) bool {
	f := cmd.Flags().Lookup("set")
	if f == nil || !f.Changed {
		return false
	}
	pairs, err := cmd.Flags().GetStringArray("set")
	if err != nil {
		return false
	}
	for _, pair := range pairs {
		if !strings.Contains(pair, "=") {
			return true
		}
	}
	return false
}

// registersASecretFileFlag reports whether cmd declares its own flag that
// reads a secret from a file (--new-password-file, --pin-file). A stray
// positional there is most likely the secret typed without the flag:
// `set-recovery-lock --serial X --yes 'S3cur3P@ss'`.
//
// Only the command's own flags count. The root's persistent --token-file is
// merged into every command once flags are parsed, and counting it would hide
// every typo in the tree.
func registersASecretFileFlag(cmd *cobra.Command) bool {
	found := false
	cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
		stem, ok := strings.CutSuffix(f.Name, "-file")
		if !ok || found {
			return
		}
		for _, seg := range strings.Split(stem, "-") {
			if secretFlagSegments[seg] {
				found = true
				return
			}
		}
	})
	return found
}

// refuseStrayPositionals reports a positional given to a command that documents
// none, and carries its own exit code.
//
// cobra.NoArgs is the obvious choice and says `unknown command "x" for "y"`,
// which is guardUnknownSubcommands' message for a parent. On a leaf there is no
// subcommand the value could have named, so that wording sends the reader
// hunting for one: `pro backup /tmp/out` reported an unknown command for a
// directory --output takes, and named neither the flag nor the real mistake.
//
// It builds an *exitcode.Error rather than a plain error because that is what
// carries the Hint, and the hint is the half of the answer that says where the
// value belongs. The exit code is not the reason: classifyArgsErrors codes every
// argument error at cobra's own call site, so a plain error from here would
// still exit 2. The two are independent on purpose, and neither substitutes for
// the other.
//
// The value is redacted when the command reads a secret from a --*-file flag,
// or when it is a --set pair naming a credential or the value half of one, because this message reaches stdout as JSON whenever
// output is piped, which is the CI case. CLAUDE.md's credential policy names
// that exposure — shell history, ps output and CI logs — as the thing it exists
// to prevent.
func refuseStrayPositionals(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	value := args[0]
	if cmd.Annotations[secretPositionalAnnotation] == "true" || registersASecretFileFlag(cmd) ||
		secretShapedAssignment(value) || setPairSplitByASpace(cmd) {
		value = "<redacted>"
	}
	return &exitcode.Error{
		Code:    exitcode.Usage,
		Message: fmt.Sprintf("%q takes no positional arguments, but got %q", cmd.CommandPath(), value),
		Hint:    fmt.Sprintf("run %s --help for the flags it accepts", cmd.CommandPath()),
	}
}

// refuseStrayArgs rejects any positional argument with the same message builder
// and usage exit code guardUnknownSubcommands gives a group parent. It covers
// the case that guard cannot: a command that is already runnable, which cobra
// routes straight to RunE with the stray positional silently discarded. `pro
// backup` and `pro diff` both take their whole input as flags, and `pro backup`
// owns a subcommand, so a subcommand typo there would otherwise start a full
// backup.
//
// A runnable command must NOT be given groupParentAnnotation instead:
// PersistentPreRunE reads that annotation to skip auth, so annotating one that
// calls an API would run it with a nil client.
func refuseStrayArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return unknownSubcommandError(cmd, args[0])
}

// unknownSubcommandError reports arg as an unresolvable positional of cmd, in
// the exit code cobra's own root-level handling uses.
//
// The wording follows whether cmd owns subcommands, because "unknown command"
// is only true when there was a command to get wrong. `pro diff` owns none and
// takes its whole input as flags, so reporting a stray positional as an unknown
// command read as though diff were a command group, when the mistake is almost
// always a missing --source or --target.
//
// Either wording then names any required flag that was not supplied, and
// carries a hint saying where to find the flags — #360's tree-wide guard holds
// every zero-arity leaf to that, and two wordings for one mistake is what it
// exists to prevent.
func unknownSubcommandError(cmd *cobra.Command, arg string) error {
	var msg, hint, suggestions string
	if cmd.HasSubCommands() {
		// SuggestionsFor reads this directly with no default, and a child
		// command leaves it at 0, which suppresses all but exact matches.
		// Cobra's own findSuggestions defaults it the same way at the same
		// point.
		if cmd.SuggestionsMinimumDistance <= 0 {
			cmd.SuggestionsMinimumDistance = 2
		}
		msg = fmt.Sprintf("unknown command %q for %q", arg, cmd.CommandPath())
		hint = fmt.Sprintf("run %s --help to list its subcommands", cmd.CommandPath())
		if s := cmd.SuggestionsFor(arg); len(s) > 0 {
			suggestions = "\n\nDid you mean this?\n\t" + strings.Join(s, "\n\t")
		}
	} else {
		msg = fmt.Sprintf("%q takes no positional arguments, but got %q", cmd.CommandPath(), arg)
		hint = fmt.Sprintf("run %s --help for the flags it accepts", cmd.CommandPath())
	}
	// Cobra runs ValidateArgs before ValidateRequiredFlags, so this refusal
	// pre-empts the required-flag error and would otherwise be the last word.
	// Its own exported validator states the missing set, in the wording the CLI
	// already prints for a missing required flag everywhere else — so `pro diff
	// staging production` names --source and --target again. Re-deriving the
	// rule here meant copying cobra's completion-annotation marker, which is
	// internal in spirit and would name nothing if cobra ever changed it.
	//
	// Only when no suggestion was produced. A suggestion means the positional
	// was meant to be a subcommand, so the parent's required flags are not what
	// the operator is missing — and naming one is actively wrong here:
	// `pro backup list-resourcez` recommended --output one line above the
	// suggestion for `list-resources`, the single subcommand where --output is
	// the inherited root FORMAT flag rather than a destination directory.
	// Following that literally writes no file and prints a table.
	if suggestions == "" {
		if err := cmd.ValidateRequiredFlags(); err != nil {
			msg += " (" + err.Error() + ")"
		}
	}
	return &exitcode.Error{Code: exitcode.Usage, Message: msg + suggestions, Hint: hint}
}

// suggestFlag returns the closest known flag name to unknown, or "" when none
// is a plausible match. It anchors on a shared first letter and keeps the edit
// distance small relative to the typo length, so a short typo resolves to the
// intended flag (--fld -> --field) rather than an unrelated one at the same
// distance (--all), and a typo with no real match (--id) yields no hint at all.
// renamedFlags maps a flag this CLI used to accept to the one that replaced it,
// so the hint for a removed name is the answer rather than a guess.
//
// Edit distance is the wrong tool for a rename, and --file is the case that
// proves it: "file" is two edits from "field" and five from "from-file", so the
// nearest-flag search sent everyone migrating off --file to --field — an
// output-field selector, nothing to do with a request body. A rename has a
// known destination, so it is looked up, not measured.
var renamedFlags = map[string]string{
	// Platform and Security Cloud request bodies. Renamed with no compat alias;
	// --file still exists on the upload commands, which is why this is a hint
	// and not a rewrite.
	"file": "from-file",
	// And the same confusion the other way: the request-body flag is the one
	// most callers know, so --from-file is what gets typed at an upload. The
	// command-scoped check below is what keeps the two entries from crossing —
	// each fires only where its destination is a real flag, and no command has
	// both.
	"from-file": "file",
	// import-profile's --legacy became --convert when keeping the profile as
	// installed became the default. Fires only on commands that have --convert.
	"legacy": "convert",
	// Device secrets that used to be flag values, where ps and shell history
	// could read them. Each moved to a file flag on the same command.
	"new-password": "new-password-file",
	"pin":          "pin-file",
	"unlock-token": "unlock-token-file",
}

func suggestFlag(unknown string, known []string) string {
	if unknown == "" {
		return ""
	}
	// A deliberate rename beats the distance search, but only when the
	// replacement is actually a flag on this command: --file is still the real
	// flag on the upload commands, and pointing those at --from-file would be
	// the same misdirection in the other direction.
	if to, ok := renamedFlags[unknown]; ok {
		for _, k := range known {
			if k == to {
				return to
			}
		}
	}
	best, bestDist := "", 0
	for _, k := range known {
		if k == "" || k[0] != unknown[0] {
			continue
		}
		d := levenshtein(unknown, k)
		if d > 2 || d >= len(unknown) {
			continue
		}
		if best == "" || d < bestDist {
			best, bestDist = k, d
		}
	}
	return best
}

func levenshtein(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := []int{i}
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur = append(cur, min(min(prev[j]+1, cur[j-1]+1), prev[j-1]+cost))
		}
		prev = cur
	}
	return prev[len(b)]
}

// skipsAuthByName reports whether cmd sits under a namespace that never calls
// an API: the chainSkip names anywhere in the chain, the rootOnlySkip names
// only as a direct child of the root. The comment at the auth bypass in
// PersistentPreRunE says why the two maps differ.
func skipsAuthByName(cmd *cobra.Command) bool {
	chainSkip := map[string]bool{
		"completion":    true,
		"help":          true,
		"config":        true,
		"diff":          true,
		"setup":         true,
		"multi":         true,
		"doctor":        true,
		"mcp":           true,
		"agent-context": true,
	}
	rootOnlySkip := map[string]bool{
		"commands": true,
		"version":  true,
	}
	for c := cmd; c != nil; c = c.Parent() {
		if chainSkip[c.Name()] {
			return true
		}
		if rootOnlySkip[c.Name()] && c.Parent() != nil && c.Parent().Parent() == nil {
			return true
		}
	}
	return false
}
