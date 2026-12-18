// Copyright 2026, Jamf Software LLC

package parser

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/iancoleman/strcase"
)

// ParsePlatformSpec parses a Platform Gateway OpenAPI spec and returns one
// Resource per operation tag. Platform paths share an /api/{service}/{version}/
// prefix that the runtime fills from auth context — it is not a per-call
// parameter. This loader strips the prefix to /v1/ and removes the tenantId
// path parameter from each operation before parsing.
//
// Resources are grouped by the first tag on each operation. Operations without
// tags fall back to filename-based grouping via ParseSpec.
func ParsePlatformSpec(specPath string) ([]*Resource, error) {
	raw, err := os.ReadFile(specPath)
	if err != nil {
		return nil, fmt.Errorf("reading platform spec: %w", err)
	}

	var rawDoc map[string]any
	if err := json.Unmarshal(raw, &rawDoc); err != nil {
		return nil, fmt.Errorf("decoding platform spec: %w", err)
	}
	service := serviceSegment(rawDoc)
	expectedStatuses := normalisePlatformPaths(rawDoc, service, tenantPathVersion(rawDoc))

	tmpPath, err := writeNormalisedTempSpec(specPath, rawDoc)
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(filepath.Dir(tmpPath)) }()

	loader := openapi3.NewLoader()
	loader.IsExternalRefsAllowed = true
	doc, err := loader.LoadFromFile(tmpPath)
	if err != nil {
		return nil, fmt.Errorf("loading platform spec: %w", err)
	}

	// Parse all operations + schemas using shared helpers.
	allOps, opTags := parsePlatformOps(doc)
	if len(allOps) == 0 {
		return nil, nil
	}
	applyPlatformPathMetadata(allOps, expectedStatuses)
	if levels := scopeTypes(rawDoc, filepath.Base(specPath)); len(levels) > 0 {
		for _, op := range allOps {
			op.ScopeTypes = levels
		}
	}
	allOps = dropUnroutedPlatformOps(allOps)

	schemas := make(map[string]*Schema)
	if doc.Components != nil {
		for name, schemaRef := range doc.Components.Schemas {
			if schemaRef != nil && schemaRef.Value != nil {
				schemas[name] = parseSchema(name, schemaRef.Value)
			}
		}
	}

	// If every op has a tag, group by tag. Otherwise fall back to ParseSpec.
	groupable := true
	for _, op := range allOps {
		if opTags[op] == "" {
			groupable = false
			break
		}
	}
	if !groupable {
		return ParseLoadedSpec(doc, tmpPath)
	}

	// Group ops by tag.
	byTag := make(map[string][]*Operation)
	for _, op := range allOps {
		tag := opTags[op]
		byTag[tag] = append(byTag[tag], op)
	}

	tags := make([]string, 0, len(byTag))
	for t := range byTag {
		tags = append(tags, t)
	}
	sort.Strings(tags)

	nameField := detectNameField(schemas)
	description := doc.Info.Description

	resources := make([]*Resource, 0, len(tags))
	for _, tag := range tags {
		ops := byTag[tag]
		// Apply standard post-processing.
		reclassifyMisannotatedCreates(ops)
		renameSingletonRootGet(ops, nil, false)
		ops = deduplicateVersionedOps(ops)
		resolveNoParamConflicts(ops, nil)
		disambiguateSameTerminalOps(ops, nil)
		// Overrides are applied last, after the derivation passes, because an
		// override is the final word on a name. Applying them earlier let a
		// pass overwrite one silently: two no-param GETs under the audit tag
		// both derived "list", so resolveNoParamConflicts renamed *both* to
		// their terminal segment and the override naming /audit/v1/audit
		// "list" was undone — shipping `platform audit audit`. A collision an
		// override introduces is caught downstream by the platform generator's
		// duplicate-operation check, so overriding after the passes cannot
		// produce two same-named commands unnoticed.
		applyPlatformOperationNameOverrides(ops)

		// Each tag may span multiple collection roots (e.g. the "blueprints"
		// tag covers both /blueprints and /blueprint-components). Reuse the
		// existing path-family splitter to cleanly produce one resource per
		// collection. Falls back to a single resource named after the tag
		// when no sibling collections are present.
		families := splitByPathFamilies(description, ops, schemas, nameField, detectIDField(schemas, ops))
		if families != nil {
			for _, fam := range families {
				// splitByPathFamilies derives names from the full collection path
				// ("/blueprints/v1/blueprints" → "blueprints-v1-blueprints").
				// Platform paths share the /{service}/v{n}/ prefix; strip it
				// so names stay short and match the spec resource (e.g. "blueprints").
				fam.Name = applyResourceNameOverride(platformNamespace(fam.Operations), service, trimPlatformPathPrefix(fam.Name))
				fam.NameSingular = fam.Name
				fam.GoName = strcase.ToCamel(fam.Name)
				if detectSingleton(fam.Operations) {
					fam.IsSingleton = true
					for _, op := range fam.Operations {
						if op.Name == "list" {
							op.Name = "get"
						}
					}
				}
				fam.HasVersionLock = detectVersionLock(fam.Operations)
				resources = append(resources, fam)
			}
			continue
		}

		name := applyResourceNameOverride(platformNamespace(ops), service, strcase.ToKebab(tag))
		idField := detectIDField(schemas, ops)

		r := &Resource{
			Name:         name,
			NameSingular: name,
			GoName:       strcase.ToCamel(name),
			Description:  description,
			Operations:   ops,
			Schemas:      schemas,
			NameField:    nameField,
			IDField:      idField,
		}
		if detectSingleton(ops) {
			r.IsSingleton = true
			for _, op := range ops {
				if op.Name == "list" {
					op.Name = "get"
				}
			}
		}
		r.HasVersionLock = detectVersionLock(ops)
		resources = append(resources, r)
	}
	return resources, nil
}

// parsePlatformOps walks the doc's paths, parses each operation via
// parseOperation, and returns the operations alongside a map of operation →
// first tag (kebab-cased) for grouping.
func parsePlatformOps(doc *openapi3.T) ([]*Operation, map[*Operation]string) {
	pathsMap := doc.Paths.Map()
	sortedPaths := make([]string, 0, len(pathsMap))
	for p := range pathsMap {
		sortedPaths = append(sortedPaths, p)
	}
	sort.Strings(sortedPaths)

	var ops []*Operation
	tagOf := make(map[*Operation]string)
	for _, path := range sortedPaths {
		pathItem := pathsMap[path]
		if pathItem == nil {
			continue
		}
		opsMap := pathItem.Operations()
		methods := make([]string, 0, len(opsMap))
		for m := range opsMap {
			methods = append(methods, m)
		}
		sort.Strings(methods)
		for _, method := range methods {
			rawOp := opsMap[method]
			if rawOp == nil {
				continue
			}
			parsed := parseOperation(path, method, rawOp)
			ops = append(ops, parsed)
			if len(rawOp.Tags) > 0 {
				tagOf[parsed] = strings.TrimSpace(rawOp.Tags[0])
			}
		}
	}
	return ops, tagOf
}

// tenantPathVersionExt is the published-spec extension naming the URL version
// segment an operation's path needs but does not carry. The Jamf Security Cloud
// -beta specs inject /tenant/{tenantId} without the version, and the gateway
// answers 403 BAD_PERMISSIONS for the versionless form, so the SDK records the
// correct version here when it publishes the spec.
const tenantPathVersionExt = "x-jamf-tenant-path-version"

// expectedStatusExt is the published-spec extension naming the success status
// the server actually answers, where the spec's declared status is wrong.
const expectedStatusExt = "x-jamf-expected-status"

// scopeTypesExt is the published-spec extension naming the Jamf Platform API
// scope levels a credential may be created at to reach the spec's operations.
// Declared at the document root, since a scope is a property of the service.
const scopeTypesExt = "x-scope-types"

// knownScopeTypes is every level auth.Scope can express. An unknown value is
// dropped rather than passed through, because everything downstream compares it
// against a profile's resolved level and an unrecognised string would render as
// a requirement nothing can satisfy.
//
// scopeLevelOrder is the same set, ordered widest-first, and it is the rendering
// order every consumer inherits: the jamf:scopes annotation, the commands
// catalog's scopes array, the runtime scope-level note and platform setup's
// closing summary all read the slice scopeTypes returns. Two specs declaring the
// same set therefore render identically, whatever order they wrote it in.
var (
	knownScopeTypes = map[string]bool{
		"organization": true,
		"environment":  true,
		"tenant":       true,
	}
	scopeLevelOrder = []string{"organization", "environment", "tenant"}
)

// scopeTypes returns the document-level scope levels named by specName,
// ordered widest-first per scopeLevelOrder.
//
// A spec declaring nothing returns nil, silently. That is the honest answer
// rather than a guessed default: the three account specs declare no
// x-scope-types at all and are organization-scoped, which the SDK supplies from
// its own config rather than from the artifact — see the account privileges note
// in CLAUDE.md for why this repo does not hand-supply values the published spec
// omits.
//
// A spec declaring the key and giving it something unusable is a different
// thing, and it is reported on stderr rather than absorbed. The value is
// case-sensitive and must be an array of the three known strings; a scalar
// ("environment"), a miscased entry ("Environment") or an empty array all yield
// nil, and nil is indistinguishable downstream from a spec that never declared
// the key. So a malformed extension would drop every one of the spec's resources
// out of *both* buckets platform setup partitions — neither reachable at the
// profile's level nor listed as needing another one — quietly shrinking the
// "N of M Platform API resources" count it prints, with make generate exiting 0.
// That is a spec or ingest defect, and it has to be visible before commit; the
// warning follows dropUnroutedPlatformOps' shape for the same reason.
func scopeTypes(doc map[string]any, specName string) []string {
	declared, present := doc[scopeTypesExt]
	if !present {
		return nil
	}

	raw, ok := declared.([]any)
	if !ok {
		fmt.Fprintf(os.Stderr, "  Warning: %s declares %s as %T, not an array — no scope level recorded for its operations\n",
			specName, scopeTypesExt, declared)
		return nil
	}
	if len(raw) == 0 {
		fmt.Fprintf(os.Stderr, "  Warning: %s declares an empty %s — no scope level recorded for its operations\n",
			specName, scopeTypesExt)
		return nil
	}

	seen := make(map[string]bool, len(raw))
	unusable := make([]string, 0, len(raw))
	for _, v := range raw {
		s, isString := v.(string)
		switch {
		case !isString:
			unusable = append(unusable, fmt.Sprintf("%v", v))
		case !knownScopeTypes[s]:
			unusable = append(unusable, s)
		default:
			seen[s] = true
		}
	}
	if len(unusable) > 0 {
		fmt.Fprintf(os.Stderr, "  Warning: %s declares unrecognised %s value(s) %q — dropped; the levels auth.Scope can express are %s\n",
			specName, scopeTypesExt, unusable, strings.Join(scopeLevelOrder, ", "))
	}

	out := make([]string, 0, len(seen))
	for _, level := range scopeLevelOrder {
		if seen[level] {
			out = append(out, level)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// tenantPathVersion returns the document-level tenant path version, or "" when
// the spec's own paths already carry their version.
func tenantPathVersion(doc map[string]any) string {
	v, _ := doc[tenantPathVersionExt].(string)
	return v
}

// normalisePlatformPaths rewrites every path key to its gateway form
// ("/{service}[/{version}]{specPath}"), dropping /tenant/{tenantId} wherever a
// spec still declares it.
//
// There is no /api segment. The GA gateway at {region}.api.jamfcloud.com mounts
// each namespace at the root and answers 404 "page not found" for anything
// under /api; the retired {region}.apigw.jamf.com required it. See
// serviceSegment, which drops the segment specs published before GitOps build
// v1807 still declare.
//
// The scope is not in the path any more. Until 2026-08-25 every Jamf URL
// embedded it and the gateway's Tyk config resolved the request context from
// `path`; `header` became an allowed source in prod on that date, and the
// published specs dropped the segment in GitOps build v1495 in favour of a
// required X-Tenant-Id header. The Security Cloud specs have already lost it;
// blueprints, benchmarks, devices, pro and classic still declare it, so this
// strips it for them and the transport supplies the header instead. That is why
// there is no stripped→full mapping any more: the stripped path *is* the
// request path, and nothing has to guess where a tenant segment belonged.
//
// The return value maps "<path> <METHOD>" to the operation's expected-status
// override, which has to be read off the raw document before kin-openapi
// re-serialises it but applied to operations keyed by their rewritten path.
//
// Mutates doc in place.
func normalisePlatformPaths(doc map[string]any, service, version string) (expectedStatuses map[string]int) {
	paths, ok := doc["paths"].(map[string]any)
	if !ok {
		return nil
	}
	var prefix string
	if service != "" {
		prefix = "/" + service
	}
	if version != "" {
		prefix += "/" + version
	}

	rewritten := make(map[string]any, len(paths))
	expectedStatuses = make(map[string]int)
	for path, item := range paths {
		stripped := stripTenantSegment(prefix + path)
		if pi, ok := item.(map[string]any); ok {
			collectExpectedStatuses(pi, stripped, expectedStatuses)
			stripTenantParam(pi)
		}
		rewritten[stripped] = item
	}
	doc["paths"] = rewritten
	return expectedStatuses
}

// collectExpectedStatuses records any x-jamf-expected-status on a path item's
// operations, keyed by "<strippedPath> <METHOD>".
func collectExpectedStatuses(pathItem map[string]any, strippedPath string, out map[string]int) {
	for _, method := range []string{"get", "post", "put", "patch", "delete"} {
		op, ok := pathItem[method].(map[string]any)
		if !ok {
			continue
		}
		// JSON numbers decode to float64.
		code, ok := op[expectedStatusExt].(float64)
		if !ok || code == 0 {
			continue
		}
		out[strippedPath+" "+strings.ToUpper(method)] = int(code)
	}
}

// platformOperationNameOverrides renames operations whose auto-derived name —
// taken from the last meaningful path segment — reads badly as a CLI verb.
// Keyed "{METHOD} {path}", the same form the generated command dispatches.
//
// UEM Connect models sync as a collection of runs, so the derived names come
// out as "runs"/"create-runs"/"current" — describing the resource rather than
// the action. The SDK names the same three operations List/Trigger/Cancel.
var platformOperationNameOverrides = map[string]string{
	// AI Governance names a collection sub-path and its {id} child. Both are
	// GETs carrying a path param, so both infer "get", and the disambiguation
	// passes cannot separate them: they key on a shared non-param terminal
	// segment, and the child's terminal is "{versionNumber}". Naming them here
	// also reads better than any generic rule could — "versions"/"version" and
	// "schema" say what they fetch, where a derived name would carry the path
	// parameter into the command name.
	"GET /ai/governance/policies/v1/policies/{policyId}/versions":                 "versions",
	"GET /ai/governance/policies/v1/policies/{policyId}/versions/{versionNumber}": "version",
	"GET /ai/governance/policies/v1/policies/{policyId}/deployment":               "deployment",
	"GET /ai/governance/policies/v1/tools/{toolId}/schemas/{schemaVersion}":       "schema",

	// Jamf Account — audit. The events collection is /audit inside the audit
	// namespace, so the derived name stutters ("platform audit audit"). The two
	// keyed reads are named for what they fetch rather than for the identifier
	// they take: "get <txId>" would read as fetching an audit event by id,
	// which is not what it does.
	//
	// The transactions collection (SDK v1.14.0) is a second no-param GET in the
	// same tag, so it would also derive "list". Named "list-transactions" rather
	// than "transactions": that sits one letter from "transaction <txId>".
	"GET /audit/v1/audit":                     "list",
	"GET /audit/v1/audit/transactions":        "list-transactions",
	"GET /audit/v1/audit/transactions/{txId}": "transaction",

	// Jamf Account — SSO. There is no get-a-domain-by-id operation at all;
	// this one answers which identity provider connection a domain is
	// allocated to, so "get" would name the wrong thing rather than merely
	// read awkwardly.
	"GET /sso/v1/domains/allocation/{domain}": "allocation",

	// Jamf Account — partners. The distributor configuration is a singleton
	// (GET + PATCH, no {id}), which detectSingleton does not recognise: it
	// requires a GET paired with a PUT, so the collection-shaped GET came out
	// as "list". And the validate operation repeats the resource name it is
	// already nested under.
	"GET /partners/v1/distributor/configuration":            "get",
	"POST /partners/v1/distributor/validate-purchase-order": "validate",

	"GET /securitycloud/uem-connect/v1/connectors/{configId}/sync/runs":            "list",
	"POST /securitycloud/uem-connect/v1/connectors/{configId}/sync/runs":           "trigger",
	"DELETE /securitycloud/uem-connect/v1/connectors/{configId}/sync/runs/current": "cancel",

	// Enablement is a sub-resource written with PUT and cleared with DELETE;
	// named for the path it reads as "enablement"/"delete-enablement". The SDK
	// calls the same pair Enable/Disable.
	"PUT /securitycloud/uem-connect/v1/connectors/{configId}/enablement":    "enable",
	"DELETE /securitycloud/uem-connect/v1/connectors/{configId}/enablement": "disable",

	// Sync settings are a singleton under the connector, so the terminal
	// segment repeats the resource name it is already nested under.
	"GET /securitycloud/uem-connect/v1/connectors/{configId}/sync-settings": "get",
	"PUT /securitycloud/uem-connect/v1/connectors/{configId}/sync-settings": "update",
}

// platformUnroutedOps names operations a published spec declares that the
// gateway does not route, keyed "{METHOD} {path}" in the same normalised form
// platformOperationNameOverrides uses. They are dropped before name
// disambiguation and before deduplicateVersionedOps, so they neither ship as a
// command nor displace the working operation they claim to succeed.
//
// A dropped operation needs a recorded wire probe behind it, and dropping is
// only right when the alternative is worse. The table is empty, and the entry
// it held is the shape to expect one to end in. Security Cloud's device groups
// forced it: build v1865 declared PUT /v2/groups/{groupId} as the successor to
// the v1 PUT it deprecated, and the gateway did not route it — 403
// BAD_PERMISSIONS 7/7 on 2026-08-29, then a bare 404 NOT_FOUND on a group
// GET /v2/groups returned in the same invocation once authorization-policies#265
// deployed, which was a service defect behind the authorization one rather than
// the same failure clearing. Left in, deduplicateVersionedOps would correctly
// prefer the higher version and `security device-groups update` — a command
// that worked on v1 — would have become a permanent 403 reading as a missing
// privilege. FallbackPaths is no escape: it is populated for GETs and DELETEs
// only, and the platform template ignores it deliberately, because falling back
// on a 403 turns a permission failure into a silent downgrade.
//
// The v2 handler was fixed on 2026-09-04 and the entry is gone. Re-probed here
// 2026-09-05 against an EU environment credential: PUT /v2/groups/{groupId}
// answers 204 3/3 and the rename reads back through GET /v2/groups — a
// different operation from the one written, so a handler accepting a write and
// discarding it would not have passed — with PUT /v1/groups/{id} at 200 and a
// bogus id at a field-attributed 404 GROUP_NOT_FOUND as controls in the same
// invocation. Build v2082 then withdrew the v1 list and PUT, so v2 is the only
// update there is: leaving the entry would have shipped no update at all.
//
// Add an entry only when the endpoint is probed unrouted *and* it would displace
// a working command; remove it when the endpoint becomes routed, which nothing
// in a spec announces, so that also takes a probe.
// TestPlatformUnroutedOpsAreDeclared fails if an entry stops matching any
// shipped spec, which catches the other way an entry goes stale: upstream
// withdrawing the path.
var platformUnroutedOps = map[string]bool{}

// dropUnroutedPlatformOps removes every operation named in platformUnroutedOps,
// reporting each on stderr so a generate run says what it withheld rather than
// leaving a silently missing command.
func dropUnroutedPlatformOps(ops []*Operation) []*Operation {
	kept := make([]*Operation, 0, len(ops))
	for _, op := range ops {
		key := strings.ToUpper(op.Method) + " " + op.Path
		if platformUnroutedOps[key] {
			fmt.Fprintf(os.Stderr, "  Info: dropping %s — declared but not routed by the gateway\n", key)
			continue
		}
		kept = append(kept, op)
	}
	return kept
}

// applyPlatformPathMetadata attaches any expected-status override to each
// parsed operation. Name overrides are applied separately, and later — see
// applyPlatformOperationNameOverrides.
func applyPlatformPathMetadata(ops []*Operation, expectedStatuses map[string]int) {
	for _, op := range ops {
		if code, ok := expectedStatuses[op.Path+" "+strings.ToUpper(op.Method)]; ok {
			op.ExpectedStatus = code
		}
	}
}

// applyPlatformOperationNameOverrides renames every operation named in
// platformOperationNameOverrides. Called after the name-derivation passes so an
// override wins over whatever they inferred.
func applyPlatformOperationNameOverrides(ops []*Operation) {
	for _, op := range ops {
		if name, ok := platformOperationNameOverrides[strings.ToUpper(op.Method)+" "+op.Path]; ok {
			op.Name = name
		}
	}
}

// serviceSegment extracts the "{service}" namespace from the spec's
// servers[0].url (e.g. "https://{region}.api.jamfcloud.com/blueprints" →
// "blueprints", "https://{region}.api.jamfcloud.com/ddm/report" → "ddm/report").
// Returns empty string when the URL carries no path at all.
//
// A leading "api/" is dropped rather than required. The GA gateway mounts each
// namespace at the root and answers 404 "page not found" for anything under
// /api — wire-checked 2026-08-28 on eu.api.jamfcloud.com, where every namespace
// answered under its bare name and 404 under /api. GitOps build v1807 dropped
// the segment from the published specs, but the Security Cloud four are
// generated from a different upstream tree that still carries it, so the two
// forms have to coexist in one drop. Matching on the URL's path rather than on
// an "/api/" marker is also what stops the host from being read as the
// namespace: "{region}.api.jamfcloud.com" has no slash-delimited "api" segment,
// so the old Cut found no marker and silently returned "" — every path would
// have lost its namespace with no error anywhere.
func serviceSegment(doc map[string]any) string {
	servers, _ := doc["servers"].([]any)
	if len(servers) == 0 {
		return ""
	}
	srv, _ := servers[0].(map[string]any)
	if srv == nil {
		return ""
	}
	rawURL, _ := srv["url"].(string)
	// Take the path portion. net/url would do, but the host is a template
	// ("{region}.api.jamfcloud.com") and this only needs the first slash.
	if _, after, ok := strings.Cut(rawURL, "://"); ok {
		rawURL = after
	}
	_, path, ok := strings.Cut(rawURL, "/")
	if !ok {
		return ""
	}
	path = strings.Trim(path, "/")
	if rest, ok := strings.CutPrefix(path, "api/"); ok {
		return strings.Trim(rest, "/")
	}
	if path == "api" {
		return ""
	}
	return path
}

// platformResourceNameOverrides renames tag-derived resource names that would
// otherwise be ambiguous or collide. Keys are tried most-specific first:
// "{namespace}/{name}", where the namespace is everything before the version
// segment of the resource's own paths; then "{service}/{name}", the namespace
// from the spec's servers[0].url; then a bare "{name}" matching any service.
//
// The namespace key exists because a service is not fine-grained enough to name
// a resource within it. Two Security Cloud specs tag a resource
// "activation-profiles" — uem-connect, which deploys a profile to a UEM, and
// the enrollment API, which mints and lists them — and both declare the service
// "securitycloud", so one "securitycloud/activation-profiles" entry renamed
// both and the two resources merged into one file redeclaring each other's
// constructors. Their paths do differ (/securitycloud/uem-connect/v1/... vs
// /securitycloud/v1/...), which is what the namespace key reads.
//
// Two reasons an entry exists here:
//
//   - Collision. Every platform spec emits into one Go package, so two specs
//     whose tags kebab to the same name would merge into one file and redeclare
//     each other's constructors. Jamf Platform and Jamf Security Cloud both tag
//     a resource "device-groups"; the Platform one is renamed because it is
//     already presented as "platform-device-groups" under `pro`.
//   - Ambiguity. Security Cloud's tags are bare nouns ("zones", "Apps",
//     "gateways") that say nothing about which service they belong to once they
//     sit alongside every other Jamf resource. They take the prefix their
//     product uses ("dns-", "ztna-", "uem-").
var platformResourceNameOverrides = map[string]string{
	// "users" is a reserved CLI name shared with Pro/Protect/School;
	// the platform's users tag covers /users/{id}/devices only.
	"users": "platform-users",

	// Jamf Platform device groups — renamed so Security Cloud's device-groups
	// tag keeps the unprefixed name, matching how each is surfaced (this one
	// under `pro` as platform-device-groups, that one under `security`).
	"device-groups/device-groups": "platform-device-groups",

	// Jamf Account. Three specs whose tags are bare nouns that say nothing
	// about which service they belong to once they sit alongside every other
	// Jamf resource — and "connections" is already a Jamf Protect concept
	// (identity provider connections) while "licenses" reads as a Jamf Pro
	// one. The partners spec needs no entry: its four tags
	// ("deal-registrations", "distributor-*") name themselves.
	"licensing/licenses": "account-licenses",
	"sso/connections":    "sso-connections",
	"sso/domains":        "sso-domains",

	// Jamf AI Governance. The spec's two tags are bare nouns — "policies"
	// collides with Jamf Pro's own policies and "tools" says nothing about
	// what it lists. Keyed on the full service, which is "ai/governance/
	// policies" rather than a single segment: the gateway routes ai/governance
	// as the product with policies and visibility as capabilities beneath it.
	"ai/governance/policies/policies": "ai-policies",
	"ai/governance/policies/tools":    "ai-tools",

	// Jamf Security Cloud — DNS.
	"securitycloud/zones":                    "dns-zones",
	"securitycloud/search-domains":           "dns-search-domains",
	"securitycloud/custom-hostname-mappings": "dns-custom-hostname-mappings",

	// Jamf Security Cloud — ZTNA.
	"securitycloud/apps":             "ztna-apps",
	"securitycloud/gateways":         "ztna-gateways",
	"securitycloud/grouped-gateways": "ztna-grouped-gateways",
	"securitycloud/shared-gateways":  "ztna-shared-gateways",
	"securitycloud/predefined-apps":  "ztna-predefined-apps",

	// Jamf Security Cloud — devices (SDK v1.14.0): move a device between
	// groups and look one up by user email. The tag is a bare "devices", which
	// is also the Platform API's resource, and both would emit devices.go.
	// Prefixed here and not on the Platform side because `pro platform-devices`
	// wraps the Platform resource by name.
	"securitycloud/devices": "security-devices",

	// Jamf Security Cloud — content categories. "categories" alone collides
	// conceptually with Pro's categories.
	"securitycloud/categories": "content-categories",

	// Jamf Security Cloud — UEM Connect. One spec, five tags, all describing
	// the connector and its sub-resources. Keyed on the full namespace rather
	// than the service, because "activation-profiles" is a tag this spec shares
	// with the enrollment API below — see the lookup order above.
	"securitycloud/uem-connect/connectors":           "uem-connectors",
	"securitycloud/uem-connect/connector-enablement": "uem-connector-enablement",
	"securitycloud/uem-connect/sync-configuration":   "uem-sync-settings",
	"securitycloud/uem-connect/sync-execution":       "uem-sync",
	"securitycloud/uem-connect/activation-profiles":  "uem-activation-profiles",

	// Jamf Security Cloud — enrollment. The same "activation-profiles" tag as
	// uem-connect's, on the service that owns the object: this is where a
	// profile is created, read, paused, resumed and deleted, where uem-connect
	// holds only the deploy-to-UEM action on a code minted here. Prefixed for
	// the reason every other Security Cloud resource is — the tag is a bare
	// noun once it sits beside every other Jamf resource — and the two cannot
	// share a name.
	"securitycloud/activation-profiles": "enrollment-activation-profiles",
}

// applyResourceNameOverride applies platformResourceNameOverrides, preferring a
// namespace-scoped entry over a service-scoped one, and either over a bare name.
func applyResourceNameOverride(namespace, service, name string) string {
	for _, key := range []string{namespace + "/" + name, service + "/" + name, name} {
		if override, ok := platformResourceNameOverrides[key]; ok {
			return override
		}
	}
	return name
}

// platformNamespace returns the gateway namespace the given operations sit
// under: everything before the version segment of their (already normalised)
// path. Paths in one resource share a namespace, so the first operation
// answers for all of them.
//
// It is the parser-side twin of the platform emitter's namespaceFromPath, which
// keys platformTableColumns and platformNameLookupFields the same way. Kept
// local because generator/platform imports this package, not the reverse.
func platformNamespace(ops []*Operation) string {
	if len(ops) == 0 {
		return ""
	}
	segments := strings.Split(strings.Trim(ops[0].Path, "/"), "/")
	for i, seg := range segments {
		if len(seg) >= 2 && seg[0] == 'v' && seg[1] >= '0' && seg[1] <= '9' {
			return strings.Join(segments[:i], "/")
		}
	}
	return ""
}

// trimPlatformPathPrefix strips the leading "{service}-v{n}-" segments from a
// path-derived resource name. Platform paths all share that shape, so the
// remainder is the actual collection name (e.g. "blueprints",
// "blueprint-components"). Returns the input unchanged when no version segment
// is present.
func trimPlatformPathPrefix(name string) string {
	// name = "blueprints-v1-blueprints" — split on '-' and drop everything up
	// to and including the first segment that starts with 'v' followed by a digit.
	parts := strings.Split(name, "-")
	for i, p := range parts {
		if len(p) >= 2 && p[0] == 'v' && p[1] >= '0' && p[1] <= '9' {
			if i+1 < len(parts) {
				return strings.Join(parts[i+1:], "-")
			}
			return ""
		}
	}
	return name
}

func stripTenantSegment(p string) string {
	const marker = "/tenant/{tenantId}"
	before, after, ok := strings.Cut(p, marker)
	if !ok {
		return p
	}
	return before + after
}

func stripTenantParam(pi map[string]any) {
	if params, ok := pi["parameters"].([]any); ok {
		pi["parameters"] = filterTenantParams(params)
	}
	for _, method := range []string{"get", "post", "put", "patch", "delete", "head", "options"} {
		op, ok := pi[method].(map[string]any)
		if !ok {
			continue
		}
		if params, ok := op["parameters"].([]any); ok {
			op["parameters"] = filterTenantParams(params)
		}
	}
}

func filterTenantParams(params []any) []any {
	out := params[:0]
	for _, p := range params {
		m, ok := p.(map[string]any)
		if !ok {
			out = append(out, p)
			continue
		}
		if name, _ := m["name"].(string); name == "tenantId" {
			continue
		}
		out = append(out, p)
	}
	return out
}

// writeNormalisedTempSpec writes the rewritten doc to a temp file that
// preserves the original filename (so filename-based fallbacks still work).
func writeNormalisedTempSpec(originalPath string, doc map[string]any) (string, error) {
	dir, err := os.MkdirTemp("", "platform-spec-*")
	if err != nil {
		return "", fmt.Errorf("creating temp dir: %w", err)
	}
	tmpPath := filepath.Join(dir, filepath.Base(originalPath))
	tmp, err := os.Create(tmpPath)
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("creating temp spec: %w", err)
	}
	enc := json.NewEncoder(tmp)
	enc.SetIndent("", "  ")
	if err := enc.Encode(doc); err != nil {
		_ = tmp.Close()
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("encoding normalised spec: %w", err)
	}
	_ = tmp.Close()
	return tmpPath, nil
}
