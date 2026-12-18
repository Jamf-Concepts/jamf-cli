// Copyright 2026, Jamf Software LLC

package platform

import (
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/Jamf-Concepts/jamf-cli/generator/parser"
)

// TestLoadResources_LiveSpecs runs the orchestrator against the committed
// specs/platform/ tree and asserts the merged resource set is well-formed.
// This catches regressions in spec ingest, tenant stripping, service
// prepending, tag grouping, and collision-renaming.
func TestLoadResources_LiveSpecs(t *testing.T) {
	specsDir, err := filepath.Abs("../../specs/platform")
	if err != nil {
		t.Fatalf("resolving specs dir: %v", err)
	}

	resources, files, err := LoadResources(specsDir)
	if err != nil {
		t.Fatalf("LoadResources: %v", err)
	}
	if len(resources) == 0 {
		t.Fatal("expected resources, got 0 — is specs/platform/ populated?")
	}
	if len(files) == 0 {
		t.Fatal("LoadResources returned no consumed spec files")
	}
	for i := 1; i < len(files); i++ {
		if files[i-1] >= files[i] {
			t.Errorf("consumed files not sorted: %q >= %q", files[i-1], files[i])
		}
	}

	seenNames := make(map[string]bool, len(resources))
	for _, r := range resources {
		if r.Name == "" {
			t.Errorf("resource with empty Name (GoName=%s)", r.GoName)
		}
		if r.GoName == "" {
			t.Errorf("resource %q missing GoName", r.Name)
		}
		if len(r.Operations) == 0 {
			t.Errorf("resource %q has no operations", r.Name)
		}
		if seenNames[r.Name] {
			t.Errorf("duplicate resource name %q", r.Name)
		}
		seenNames[r.Name] = true

		for _, op := range r.Operations {
			if op.Name == "" {
				t.Errorf("%s: op with empty name (method=%s path=%s)", r.Name, op.Method, op.Path)
			}
			if op.Method == "" {
				t.Errorf("%s/%s: op with empty method", r.Name, op.Name)
			}
			// Every emitted path must include /tenant/{tenantId}/ once we
			// re-add it during template build. At parse time the prefix is
			// stripped, so the path should NOT contain "/tenant/".
			if strings.Contains(op.Path, "/tenant/{tenantId}") {
				t.Errorf("%s/%s: parser-stage path still contains tenant placeholder: %s", r.Name, op.Name, op.Path)
			}
			assertNamespacePrefixed(t, r.Name+"/"+op.Name, op.Path)
		}
	}

	// Check the well-known collision rename: platform spec tag "users" must
	// map to "platform-users" so it doesn't collide with Pro's users.
	if seenNames["users"] {
		t.Errorf(`tag "users" must be renamed to "platform-users"`)
	}
	// And the renamed form must be present (assuming the spec carries that tag).
	// device-inventory-api.json defines a /users/{id}/devices endpoint with
	// tag "users", so the merged set should always include platform-users.
	if !seenNames["platform-users"] {
		t.Logf("platform-users not present — may indicate spec change, not a hard failure")
	}
}

// TestExtractPathParams covers placeholder extraction order.
func TestExtractPathParams(t *testing.T) {
	cases := []struct {
		path string
		want []string
	}{
		{"/v1/foo", nil},
		{"/v1/foo/{id}", []string{"id"}},
		{"/v1/foo/{id}/bar/{ruleId}", []string{"id", "ruleId"}},
		{"/x/v1/tenant/{tenantId}/y/{id}", []string{"tenantId", "id"}},
	}
	for _, c := range cases {
		got := extractPathParams(c.path)
		if len(got) != len(c.want) {
			t.Errorf("extractPathParams(%q) len = %d, want %d", c.path, len(got), len(c.want))
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("extractPathParams(%q)[%d] = %q, want %q", c.path, i, got[i], c.want[i])
			}
		}
	}
}

// TestGenerate_EmitsPrivilegeAnnotation verifies the platform generator emits
// the jamf:privileges annotation for ops that declare x-required-privileges
// (6 platform specs / 43 occurrences carry it). Generates from the live specs
// into a temp dir and asserts at least one generated command carries it.
func TestGenerate_EmitsPrivilegeAnnotation(t *testing.T) {
	specsDir, err := filepath.Abs("../../specs/platform")
	if err != nil {
		t.Fatalf("resolving specs dir: %v", err)
	}
	resources, _, err := LoadResources(specsDir)
	if err != nil {
		t.Fatalf("LoadResources: %v", err)
	}

	outDir := t.TempDir()
	if _, err := Generate(resources, outDir); err != nil {
		t.Fatalf("Generate: %v", err)
	}

	found := false
	walkErr := filepath.Walk(outDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(path, ".go") {
			return nil
		}
		b, rerr := os.ReadFile(path)
		if rerr != nil {
			return rerr
		}
		if strings.Contains(string(b), `"jamf:privileges"`) {
			found = true
		}
		return nil
	})
	if walkErr != nil {
		t.Fatalf("walk: %v", walkErr)
	}
	if !found {
		t.Error("no generated platform command carries the jamf:privileges annotation — template emission missing")
	}
}

// TestPlatformTableColumns_KeyedByService guards a mix-up that shipped: two
// specs produce a resource called "device-groups" — the Jamf Pro device group
// inventory and Jamf Security Cloud's device groups. Keyed on the bare name, the
// inventory's columns (description, deviceType, groupType, memberCount) landed
// on the Security Cloud resource, which carries only id and name, so `security
// device-groups list -o csv` emitted four permanently empty columns while the
// Pro resource the columns describe rendered without any.
func TestPlatformTableColumns_KeyedByService(t *testing.T) {
	for key := range platformTableColumns {
		service, name, ok := strings.Cut(key, "/")
		if !ok {
			t.Errorf("platformTableColumns key %q is not \"{service}/{name}\" — a bare resource name is not unique across services", key)
			continue
		}
		if service == "" || name == "" {
			t.Errorf("platformTableColumns key %q has an empty service or name", key)
		}
	}

	// The pairing that was inverted, asserted both ways round.
	if _, ok := platformTableColumns["device-groups/platform-device-groups"]; !ok {
		t.Error("expected the Pro device group inventory to own the inventory columns")
	}
	if _, ok := platformTableColumns["securitycloud/device-groups"]; ok {
		t.Error("Security Cloud device groups carry only id and name; giving them the inventory columns prints empty ones")
	}
}

// TestBuildEnumChoices_NestedAndSorted covers what makes a scaffold usable for
// enum fields: the scaffold renders them as "", so the choices have to be
// written down somewhere. Security Cloud's ipsec.right.vendor is the case that
// forced it — case-sensitive, and a wrong-case value is rejected with a 400 that
// does not name the field.
func TestBuildEnumChoices_NestedAndSorted(t *testing.T) {
	specsDir, err := filepath.Abs("../../specs/platform")
	if err != nil {
		t.Fatalf("resolving specs dir: %v", err)
	}
	resources, _, err := LoadResources(specsDir)
	if err != nil {
		t.Fatalf("LoadResources: %v", err)
	}

	var found []enumChoice
	for _, r := range resources {
		if r.Name != "ztna-gateways" {
			continue
		}
		for _, op := range r.Operations {
			if op.Name != "create" {
				continue
			}
			found = buildEnumChoices(op)
		}
	}
	if len(found) == 0 {
		t.Fatal("expected enum choices on ztna-gateways create — has the IPSec schema stopped constraining vendor?")
	}

	byPath := map[string][]string{}
	for _, c := range found {
		byPath[c.Path] = c.Values
	}
	// Nested two levels deep, which a properties-only walk would miss.
	vendor, ok := byPath["ipsec.right.vendor"]
	if !ok {
		t.Fatalf("expected ipsec.right.vendor collected, got paths %v", byPath)
	}
	if len(vendor) < 2 {
		t.Errorf("expected the vendor enum's values, got %v", vendor)
	}
	// Case matters on the wire, so the values must be carried verbatim.
	var sawMixedCase bool
	for _, v := range vendor {
		if v != strings.ToLower(v) && v != strings.ToUpper(v) {
			sawMixedCase = true
		}
	}
	if !sawMixedCase {
		t.Errorf("expected the vendor values to keep their original case (e.g. \"Palo Alto\"), got %v", vendor)
	}

	for i := 1; i < len(found); i++ {
		if found[i-1].Path >= found[i].Path {
			t.Errorf("enum choices not sorted by path: %q >= %q", found[i-1].Path, found[i].Path)
		}
	}
}

// TestAppendEnumChoices covers the help-text shaping, including the no-enum case
// where the long text must be returned untouched.
func TestAppendEnumChoices(t *testing.T) {
	if got := appendEnumChoices("Some description.", nil); got != "Some description." {
		t.Errorf("expected long text unchanged with no enums, got %q", got)
	}

	got := appendEnumChoices("Create a gateway.", []enumChoice{
		{Path: "ipsec.keyExchange", Values: []string{"ikev1", "ikev2"}},
	})
	for _, want := range []string{"Create a gateway.", "Allowed values:", "ipsec.keyExchange: ikev1, ikev2"} {
		if !strings.Contains(got, want) {
			t.Errorf("expected help to contain %q, got %q", want, got)
		}
	}

	// An op with no description still gets the choices, without a leading blank.
	bare := appendEnumChoices("", []enumChoice{{Path: "x", Values: []string{"a"}}})
	if strings.HasPrefix(bare, "\n") {
		t.Errorf("expected no leading newline when there is no description, got %q", bare)
	}
}

// TestBuildEnumChoices_ReachesArrayElements covers the half a properties-only
// walk misses. For an array the enum sits on the *element* schema, not on the
// property, so six of the ZTNA gateway's IPSec cipher-suite fields were
// constrained on the wire while the scaffold showed "[]" and the help listed
// nothing — and the server requires ipsec.esp and ipsec.ike, so anyone
// configuring IPSec has to fill them.
func TestBuildEnumChoices_ReachesArrayElements(t *testing.T) {
	specsDir, err := filepath.Abs("../../specs/platform")
	if err != nil {
		t.Fatalf("resolving specs dir: %v", err)
	}
	resources, _, err := LoadResources(specsDir)
	if err != nil {
		t.Fatalf("LoadResources: %v", err)
	}

	choices := func(resource, opName string) map[string][]string {
		out := map[string][]string{}
		for _, r := range resources {
			if r.Name != resource {
				continue
			}
			for _, op := range r.Operations {
				if op.Name != opName {
					continue
				}
				for _, c := range buildEnumChoices(op) {
					out[c.Path] = c.Values
				}
			}
		}
		return out
	}

	gw := choices("ztna-gateways", "create")
	enc, ok := gw["ipsec.esp.encryption[]"]
	if !ok {
		t.Fatalf("expected the element enum of ipsec.esp.encryption, got paths %v", keysOf(gw))
	}
	if len(enc) == 0 {
		t.Error("expected the cipher values, got none")
	}
	// The suffix is what tells a reader the constraint is per element, not on
	// the array as a whole.
	for path := range gw {
		if path == "ipsec.esp.encryption" {
			t.Error(`element enum recorded without the "[]" suffix — reads as if the array itself were the enum`)
		}
	}

	// An enum nested inside an array-of-objects element: two hops a
	// properties-only walk cannot make.
	bm := choices("benchmarks", "create")
	if _, ok := bm["selectedOsVersions[].osType"]; !ok {
		t.Errorf("expected an enum inside an array element, got paths %v", keysOf(bm))
	}
}

func keysOf(m map[string][]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// TestLoadResourcesDropsTheTenantFromEveryPath pins the scope being out of the
// URL across the whole platform surface.
//
// It matters because a leftover tenant segment fails silently in the direction
// that is hardest to notice. The gateway still routes the old shape during the
// transition window, so a generated path carrying a literal "/tenant/{tenantId}"
// would 404 only once that window closes — and until then the header and the
// path would both be sent, with nothing to say which one the gateway honoured.
func TestLoadResourcesDropsTheTenantFromEveryPath(t *testing.T) {
	specsDir, err := filepath.Abs("../../specs/platform")
	if err != nil {
		t.Fatalf("resolving specs dir: %v", err)
	}
	resources, _, err := LoadResources(specsDir)
	if err != nil {
		t.Fatalf("LoadResources: %v", err)
	}

	securityCloudOps, total := 0, 0
	for _, r := range resources {
		for _, op := range r.Operations {
			total++
			// The retired scope-in-URL shape, not the word: the organization API's
			// /tenants collection is a resource, not a scope segment.
			if strings.Contains(op.Path, "/tenant/") || strings.Contains(op.Path, "{tenantId}") {
				t.Errorf("%s/%s: request path still carries a tenant segment: %s", r.Name, op.Name, op.Path)
			}
			assertNamespacePrefixed(t, r.Name+"/"+op.Name, op.Path)
			if serviceFromPath(op.Path) == securityCloudService {
				securityCloudOps++
			}
		}
	}
	if total == 0 {
		t.Fatal("no operations loaded")
	}
	// Guard against the assertion passing because the Security Cloud specs
	// stopped being loaded at all.
	if securityCloudOps == 0 {
		t.Error("no Security Cloud operations loaded; the specs are not being read")
	}
}

// assertNamespacePrefixed checks a generated request path is mounted under its
// gateway namespace and carries no /api segment.
//
// Both halves matter. The GA gateway at {region}.api.jamfcloud.com mounts every
// namespace at the root and answers 404 "page not found" — the
// unknown-namespace tell — for anything under /api, so an /api prefix is a dead
// path. And a path whose first segment is a version means serviceSegment read
// no namespace off servers[0].url: it returns "" on a URL shape it does not
// recognise, the prefix then collapses to nothing, and every command in that
// spec 404s with no error raised anywhere in the build.
func assertNamespacePrefixed(t *testing.T, who, path string) {
	t.Helper()
	if strings.HasPrefix(path, "/api/") || path == "/api" {
		t.Errorf("%s: path is under /api, which the GA gateway does not serve: %s", who, path)
		return
	}
	service := serviceFromPath(path)
	if service == "" {
		t.Errorf("%s: path carries no namespace segment: %s", who, path)
		return
	}
	if len(service) >= 2 && service[0] == 'v' && service[1] >= '0' && service[1] <= '9' {
		t.Errorf("%s: path starts with a version, so no namespace was read from servers[0].url: %s", who, path)
	}
}

// TestDeviceGroupsUpdateIsServedByV2 asserts, against the committed specs, that
// `security device-groups update` ships and is served by the v2 PUT.
//
// This is the end-to-end half of parser.TestDropUnroutedPlatformOps, and it
// used to assert the reverse. Build v1865 declared PUT /v2/groups/{groupId} as
// the successor to the v1 PUT it deprecated while the gateway refused it, so
// the v2 PUT was withheld by platformUnroutedOps and update stayed on v1. The
// v2 handler was fixed on 2026-09-04 — re-probed here 2026-09-05, 204 3/3 with
// the rename read back through GET /v2/groups — and build v2082 then withdrew
// the v1 list and PUT outright, so v2 is the only update there is.
//
// Both halves are pinned because the failure was silent in each direction: with
// the drop still in place after the withdrawal, the resource shipped no update
// command at all, and `security device-groups --help` simply listed one fewer
// subcommand.
func TestDeviceGroupsUpdateIsServedByV2(t *testing.T) {
	specsDir, err := filepath.Abs("../../specs/platform")
	if err != nil {
		t.Fatalf("resolving specs dir: %v", err)
	}
	resources, _, err := LoadResources(specsDir)
	if err != nil {
		t.Fatalf("LoadResources: %v", err)
	}

	var groups *parser.Resource
	for _, r := range resources {
		if r.Name == "device-groups" && strings.Contains(r.Operations[0].Path, "/securitycloud/") {
			groups = r
			break
		}
	}
	if groups == nil {
		t.Fatal("no securitycloud device-groups resource — did the spec or its resource name move?")
	}

	var update, list *parser.Operation
	for _, op := range groups.Operations {
		switch op.Name {
		case "update":
			update = op
		case "list":
			list = op
		}
	}

	if update == nil {
		t.Fatal("device-groups has no update op — the v1 PUT is withdrawn, so a drop of the v2 PUT leaves no update at all")
	}
	if update.Path != "/securitycloud/v2/groups/{groupId}" {
		t.Errorf("update Path = %q, want the v2 path — v1 is withdrawn", update.Path)
	}
	if list == nil {
		t.Fatal("device-groups has no list op")
	}
	if list.Path != "/securitycloud/v2/groups" {
		t.Errorf("list Path = %q, want the routed v2 path", list.Path)
	}
	// Create and delete stayed on v1: v2082 withdrew only the v1 list and PUT,
	// so this pins that nothing swept the whole resource onto one version.
	for _, op := range groups.Operations {
		switch op.Name {
		case "create":
			if op.Path != "/securitycloud/v1/groups" {
				t.Errorf("create Path = %q, want the v1 collection", op.Path)
			}
		case "delete":
			if op.Path != "/securitycloud/v1/groups/{groupId}" {
				t.Errorf("delete Path = %q, want the v1 item path", op.Path)
			}
		}
	}
}

// TestPlatformTableColumnKeys asserts every key in platformTableColumns matches
// a real list operation in the committed specs.
//
// A key that matches nothing is invisible: the resource's list simply emits raw
// JSON, exactly as it would if no entry existed, so the entry looks configured
// and does nothing. That is how the AI Governance columns were first written
// wrong — the key was built from serviceFromPath, which returns only the first
// path segment, so a three-segment namespace produced "ai/ai-policies" instead
// of "ai/governance/policies/ai-policies".
func TestPlatformTableColumnKeys(t *testing.T) {
	specsDir, err := filepath.Abs("../../specs/platform")
	if err != nil {
		t.Fatalf("resolving specs dir: %v", err)
	}
	resources, _, err := LoadResources(specsDir)
	if err != nil {
		t.Fatalf("LoadResources: %v", err)
	}

	live := make(map[string]bool)
	for _, r := range resources {
		for _, op := range r.Operations {
			if op.Name == "list" {
				live[namespaceFromPath(op.Path)+"/"+r.Name] = true
			}
		}
	}

	for key := range platformTableColumns {
		if !live[key] {
			t.Errorf("platformTableColumns key %q matches no list operation — the columns are "+
				"silently unused; check the namespace against namespaceFromPath", key)
		}
	}
}

// TestPlatformPageSizeOverridesNameLivePaginatedOps fails when an override key
// stops matching a paginated operation, which would silently drop the raised
// ceiling back to the spec's.
func TestPlatformPageSizeOverridesNameLivePaginatedOps(t *testing.T) {
	specsDir, err := filepath.Abs("../../specs/platform")
	if err != nil {
		t.Fatalf("resolving specs dir: %v", err)
	}
	resources, _, err := LoadResources(specsDir)
	if err != nil {
		t.Fatalf("LoadResources: %v", err)
	}
	live := make(map[string]int)
	for _, r := range resources {
		for i := range r.Operations {
			op := r.Operations[i]
			if hasPaginationParams(op.Parameters) {
				live[strings.ToUpper(op.Method)+" "+op.Path] = platformPageSize(op)
			}
		}
	}
	for key, want := range platformPageSizeOverrides {
		got, ok := live[key]
		if !ok {
			t.Errorf("platformPageSizeOverrides key %q matches no paginated operation", key)
			continue
		}
		if got != want {
			t.Errorf("%s pages at %d, want the override %d", key, got, want)
		}
	}
}

// TestNamespaceFromPath pins the whole-namespace read, including the
// multi-segment shapes that broke the first-segment implementation.
func TestNamespaceFromPath(t *testing.T) {
	cases := []struct{ path, want string }{
		{"/blueprints/v1/blueprints", "blueprints"},
		{"/securitycloud/v1/groups", "securitycloud"},
		{"/securitycloud/uem-connect/v1/connectors", "securitycloud/uem-connect"},
		{"/ai/governance/policies/v1/policies", "ai/governance/policies"},
		{"/ddm/report/v1/declaration-status", "ddm/report"},
		{"/devices", "devices"},
		{"relative/v1/x", ""},
		{"", ""},
	}
	for _, c := range cases {
		if got := namespaceFromPath(c.path); got != c.want {
			t.Errorf("namespaceFromPath(%q) = %q, want %q", c.path, got, c.want)
		}
	}
}

// TestAccountAndAuditResourceNames pins the Jamf Account and audit command
// names, which all come from bare-noun tags that would otherwise collide with
// or be indistinguishable from Jamf Pro and Jamf Protect resources.
func TestAccountAndAuditResourceNames(t *testing.T) {
	specsDir, err := filepath.Abs("../../specs/platform")
	if err != nil {
		t.Fatalf("resolving specs dir: %v", err)
	}
	resources, _, err := LoadResources(specsDir)
	if err != nil {
		t.Fatalf("LoadResources: %v", err)
	}

	want := map[string][]string{
		"account-licenses":            {"list"},
		"deal-registrations":          {"create", "get", "list"},
		"distributor-configuration":   {"get", "patch"},
		"distributor-purchase-orders": {"create", "get", "validate"},
		"distributor-quotes":          {"get"},
		"sso-connections":             {"create", "delete", "get", "list", "update"},
		"sso-domains":                 {"allocation", "create", "delete", "list", "verify"},
		"audit":                       {"lineage", "list", "list-transactions", "sources", "transaction"},
	}

	got := make(map[string][]string)
	for _, r := range resources {
		if _, ok := want[r.Name]; !ok {
			continue
		}
		for _, op := range r.Operations {
			got[r.Name] = append(got[r.Name], op.Name)
		}
	}

	for name, wantOps := range want {
		gotOps, ok := got[name]
		if !ok {
			t.Errorf("resource %q not generated", name)
			continue
		}
		sort.Strings(gotOps)
		sort.Strings(wantOps)
		if strings.Join(gotOps, ",") != strings.Join(wantOps, ",") {
			t.Errorf("resource %q ops = %v, want %v", name, gotOps, wantOps)
		}
	}
}

// TestPlatformNameLookupTablesMatchLiveOps asserts both --name knobs still
// match a shipped operation.
//
// Either table going stale is invisible in opposite directions. A dead
// platformNoNameLookup key silently re-emits a --name flag that cannot work; a
// dead platformNameLookupFields key silently drops back to matching
// name/title/displayName, which for an SSO domain means matching nothing and
// reporting a not-found that reads as a typo.
func TestPlatformNameLookupTablesMatchLiveOps(t *testing.T) {
	specsDir, err := filepath.Abs("../../specs/platform")
	if err != nil {
		t.Fatalf("resolving specs dir: %v", err)
	}
	resources, _, err := LoadResources(specsDir)
	if err != nil {
		t.Fatalf("LoadResources: %v", err)
	}

	liveOps := make(map[string]bool)
	liveResources := make(map[string]bool)
	for _, r := range resources {
		for _, op := range r.Operations {
			liveOps[strings.ToUpper(op.Method)+" "+op.Path] = true
			liveResources[namespaceFromPath(op.Path)+"/"+r.Name] = true
		}
	}

	for key := range platformNoNameLookup {
		if !liveOps[key] {
			t.Errorf("platformNoNameLookup names %q, which no shipped spec declares — "+
				"remove the entry, or fix its key if a path was renamed", key)
		}
	}
	for key := range platformNameLookupFields {
		if !liveResources[key] {
			t.Errorf("platformNameLookupFields key %q matches no shipped resource — "+
				"the lookup silently falls back to name/title/displayName", key)
		}
	}
}

// TestSuppressedNameLookupOpsEmitNoNameFlag pins the effect rather than the
// table: the emitted operation must not advertise --name.
func TestSuppressedNameLookupOpsEmitNoNameFlag(t *testing.T) {
	specsDir, err := filepath.Abs("../../specs/platform")
	if err != nil {
		t.Fatalf("resolving specs dir: %v", err)
	}
	resources, _, err := LoadResources(specsDir)
	if err != nil {
		t.Fatalf("LoadResources: %v", err)
	}

	for _, r := range resources {
		tr, err := buildTemplateResource(r)
		if err != nil {
			t.Fatalf("buildTemplateResource(%s): %v", r.Name, err)
		}
		for _, op := range tr.Operations {
			key := strings.ToUpper(op.Method) + " " + op.Path
			if platformNoNameLookup[key] && op.SupportsNameLookup {
				t.Errorf("%s: --name is suppressed for this op but SupportsNameLookup is true", key)
			}
			want := platformNameLookupFields[namespaceFromPath(op.Path)+"/"+r.Name]
			if op.SupportsNameLookup && op.NameLookupField != want {
				t.Errorf("%s: NameLookupField = %q, want %q", key, op.NameLookupField, want)
			}
		}
	}
}

// TestBuildEnumChoices_ReachesAllOfComposedUnionVariants pins the two hops the
// three account specs need and that no other spec in the tree exercises.
//
// Every enum in those specs is authored as `allOf: [{$ref: SomeEnum}]` on the
// property — the OpenAPI idiom for "this named scalar, plus a description of my
// own" — so the values sit on the composed item, not on the property. And
// account_sso's `connection` is a bare oneOf over four provider variants that
// are themselves `allOf[BaseConnectionSettings, {…}]`, so a branch adopted from
// that union carries no properties of its own either. The values were therefore
// two levels out of reach of a properties-only walk: `sso-connections create
// --help` named no allowed values at all, for connectionType or for any
// connection setting, and the region enum could gain a value with nowhere to
// surface it. `make generate` exits 0 either way, which is why this asserts the
// paths and values rather than the absence of an error.
func TestBuildEnumChoices_ReachesAllOfComposedUnionVariants(t *testing.T) {
	specsDir, err := filepath.Abs("../../specs/platform")
	if err != nil {
		t.Fatalf("resolving specs dir: %v", err)
	}
	resources, _, err := LoadResources(specsDir)
	if err != nil {
		t.Fatalf("LoadResources: %v", err)
	}

	got := map[string][]string{}
	for _, r := range resources {
		if r.Name != "sso-connections" {
			continue
		}
		for _, op := range r.Operations {
			if op.Name != "create" {
				continue
			}
			for _, c := range buildEnumChoices(op) {
				got[c.Path] = c.Values
			}
		}
	}
	if len(got) == 0 {
		t.Fatal("sso-connections create has no enum choices — is specs/platform/account_sso_api.json populated?")
	}

	// A property-level allOf wrapping an enum component.
	if vals, ok := got["connectionType"]; !ok {
		t.Errorf("connectionType enum missing; paths: %v", keysOf(got))
	} else if !slices.Contains(vals, "WAAD") {
		t.Errorf("connectionType = %v, expected it to carry WAAD", vals)
	}

	// A property-reached union whose variants are allOf-composed: the path
	// existing at all is the union hop, and the values come off the composed
	// BaseConnectionSettings rather than off any variant's own properties.
	for _, field := range []string{"region", "tokenEndpointAuthMethod"} {
		path := "connection." + field
		vals, ok := got[path]
		if !ok {
			t.Errorf("%s enum missing; paths: %v", path, keysOf(got))
			continue
		}
		if len(vals) == 0 {
			t.Errorf("%s recorded with no values", path)
		}
	}
	if vals := got["connection.region"]; len(vals) > 0 && !slices.Contains(vals, "US") {
		t.Errorf("connection.region = %v, expected it to carry US", vals)
	}
}

// A paging parameter is filtered out only when the runtime loop owns it.
//
// hasPaginationParams requires page AND page-size, and three live operations
// declare neither pair: audit's list and lineage page by page-size + cursor,
// and the two DDM report ops page by page + size. Filtering unconditionally
// dropped whichever half matched the names — so audit lost --page-size while
// keeping --cursor, and the report ops lost --page while keeping --size, each
// leaving the caller with half a pager and no loop to make up the difference.
func TestNonPaginatedOpsKeepTheirPagingFlags(t *testing.T) {
	params := []*parser.Parameter{
		{Name: "page-size", In: "query", Type: "integer"},
		{Name: "cursor", In: "query", Type: "string"},
	}
	if got := hasPaginationParams(params); got {
		t.Fatalf("hasPaginationParams on a cursor pager = %v, want false", got)
	}
	names := func(qs []queryParam) []string {
		var out []string
		for _, q := range qs {
			out = append(out, q.FlagName)
		}
		return out
	}
	kept := names(buildQueryParams(params, "audit", false))
	if !slices.Contains(kept, "page-size") || !slices.Contains(kept, "cursor") {
		t.Errorf("cursor pager flags = %v, want both page-size and cursor", kept)
	}

	// Both halves present: the loop owns them and a flag would fight it.
	loop := []*parser.Parameter{
		{Name: "page", In: "query", Type: "integer"},
		{Name: "page-size", In: "query", Type: "integer"},
		{Name: "filter", In: "query", Type: "string"},
	}
	if !hasPaginationParams(loop) {
		t.Fatal("hasPaginationParams on page+page-size = false")
	}
	managed := names(buildQueryParams(loop, "pro", true))
	if slices.Contains(managed, "page") || slices.Contains(managed, "page-size") {
		t.Errorf("paginated op flags = %v, want the pager managed internally", managed)
	}
	if !slices.Contains(managed, "filter") {
		t.Errorf("paginated op flags = %v, want filter kept", managed)
	}
}

// The live specs, so the fix cannot rot into covering nothing: an operation
// declaring one paging parameter without its partner must expose it.
func TestLivePagingFlagsAreNotSilentlyDropped(t *testing.T) {
	specsDir, err := filepath.Abs("../../specs/platform")
	if err != nil {
		t.Fatalf("resolving specs dir: %v", err)
	}
	resources, _, err := LoadResources(specsDir)
	if err != nil {
		t.Fatalf("LoadResources: %v", err)
	}
	var checked int
	for _, r := range resources {
		for _, op := range r.Operations {
			if hasPaginationParams(op.Parameters) {
				continue
			}
			declared := map[string]bool{}
			for _, p := range op.Parameters {
				if p != nil && p.In == "query" {
					declared[p.Name] = true
				}
			}
			emitted := map[string]bool{}
			for _, q := range buildQueryParams(op.Parameters, serviceFromPath(op.Path), false) {
				emitted[q.Name] = true
			}
			for _, name := range []string{"page", "page-size", "size", "cursor"} {
				if declared[name] {
					checked++
					if !emitted[name] {
						t.Errorf("%s %s declares %s and emits no flag for it", op.Method, op.Path, name)
					}
				}
			}
		}
	}
	if checked == 0 {
		t.Error("no non-paginated op declares a paging parameter — this test is covering nothing")
	}
}

// TestBuildApplySpec_RequiresCreateUpdateAndName pins the four conditions a
// resource has to meet before `apply` is synthesized for it. Each subtest
// removes exactly one and expects nil, because a partially-qualified resource
// getting an apply is the failure that matters: a command that resolves a name
// and then has nowhere to send the create.
func TestBuildApplySpec_RequiresCreateUpdateAndName(t *testing.T) {
	nameBody := func() *parser.RequestBody {
		return &parser.RequestBody{Schema: &parser.Schema{Properties: map[string]*parser.Property{"name": {}}}}
	}
	create := func() *parser.Operation {
		return &parser.Operation{Name: "create", Method: "POST", Path: "/svc/v1/things", RequestBody: nameBody()}
	}
	update := func() *parser.Operation {
		return &parser.Operation{Name: "patch", Method: "PATCH", Path: "/svc/v1/things/{id}", RequestBody: nameBody()}
	}
	list := func() *parser.Operation {
		return &parser.Operation{Name: "list", Method: "GET", Path: "/svc/v1/things"}
	}

	tests := []struct {
		name        string
		ops         []*parser.Operation
		ownListPath string
		want        bool
	}{
		{"all four present", []*parser.Operation{list(), create(), update()}, "/svc/v1/things", true},
		{"no own list path", []*parser.Operation{list(), create(), update()}, "", false},
		{"no create", []*parser.Operation{list(), update()}, "/svc/v1/things", false},
		{"no update", []*parser.Operation{list(), create()}, "/svc/v1/things", false},
		{
			// An action POST is not a create: it hangs off an item and takes a
			// path parameter, so there is no collection to create into.
			"only an action POST",
			[]*parser.Operation{list(), {Name: "trigger", Method: "POST", Path: "/svc/v1/things/{id}/trigger", RequestBody: nameBody()}, update()},
			"/svc/v1/things",
			false,
		},
		{
			// A destructive collection POST is an action too (purge, unmanage).
			"destructive collection POST",
			[]*parser.Operation{list(), {Name: "purge", Method: "POST", Path: "/svc/v1/things", RequestBody: nameBody(), IsDestructive: true}, update()},
			"/svc/v1/things",
			false,
		},
		{
			"create body carries no name-ish field",
			[]*parser.Operation{
				list(),
				{Name: "create", Method: "POST", Path: "/svc/v1/things", RequestBody: &parser.RequestBody{Schema: &parser.Schema{Properties: map[string]*parser.Property{"quantity": {}}}}},
				update(),
			},
			"/svc/v1/things",
			false,
		},
		{
			// Multipart is a binary upload, not a desired-state document.
			"multipart create",
			[]*parser.Operation{
				list(),
				{Name: "create", Method: "POST", Path: "/svc/v1/things", RequestBody: &parser.RequestBody{IsMultipart: true, Schema: &parser.Schema{Properties: map[string]*parser.Property{"name": {}}}}},
				update(),
			},
			"/svc/v1/things",
			false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := buildApplySpec(&parser.Resource{Name: "things", Operations: tc.ops}, tc.ownListPath, "")
			if (got != nil) != tc.want {
				t.Fatalf("buildApplySpec() != nil = %v, want %v", got != nil, tc.want)
			}
		})
	}
}

// TestBuildApplySpec_PrefersPUTOverPATCH pins the update-method choice. PUT
// replaces, which is what apply means in the Pro and Classic namespaces, so a
// resource publishing both must not get the weaker merge semantics — and the
// generated help sentence is derived from this field, so picking the wrong one
// documents the wrong behaviour as well as performing it.
func TestBuildApplySpec_PrefersPUTOverPATCH(t *testing.T) {
	body := func() *parser.RequestBody {
		return &parser.RequestBody{Schema: &parser.Schema{Properties: map[string]*parser.Property{"name": {}}}}
	}
	ops := []*parser.Operation{
		{Name: "list", Method: "GET", Path: "/svc/v1/things"},
		{Name: "create", Method: "POST", Path: "/svc/v1/things", RequestBody: body()},
		// PATCH first, so a first-wins implementation fails this.
		{Name: "patch", Method: "PATCH", Path: "/svc/v1/things/{id}", RequestBody: body()},
		{Name: "update", Method: "PUT", Path: "/svc/v1/things/{id}", RequestBody: body()},
	}

	spec := buildApplySpec(&parser.Resource{Name: "things", Operations: ops}, "/svc/v1/things", "")
	if spec == nil {
		t.Fatal("buildApplySpec() = nil, want a spec")
	}
	if spec.UpdateMethod != "PUT" {
		t.Errorf("UpdateMethod = %q, want PUT", spec.UpdateMethod)
	}
	if spec.UpdateMergePatch {
		t.Error("UpdateMergePatch = true on a PUT update")
	}
}

// TestBuildApplySpec_NameFieldOverrideNeedsTheBodyToCarryIt guards the
// sso-domains case from becoming a footgun: the resource-specific lookup field
// wins only when the create body actually has that property, otherwise apply
// would read the name from a field the input never contains and report every
// call as missing it.
func TestBuildApplySpec_NameFieldOverrideNeedsTheBodyToCarryIt(t *testing.T) {
	mk := func(props ...string) []*parser.Operation {
		p := map[string]*parser.Property{}
		for _, k := range props {
			p[k] = &parser.Property{}
		}
		body := func() *parser.RequestBody { return &parser.RequestBody{Schema: &parser.Schema{Properties: p}} }
		return []*parser.Operation{
			{Name: "list", Method: "GET", Path: "/svc/v1/things"},
			{Name: "create", Method: "POST", Path: "/svc/v1/things", RequestBody: body()},
			{Name: "patch", Method: "PATCH", Path: "/svc/v1/things/{id}", RequestBody: body()},
		}
	}

	spec := buildApplySpec(&parser.Resource{Name: "things", Operations: mk("domain", "name")}, "/svc/v1/things", "domain")
	if spec == nil || spec.NameField != "domain" {
		t.Fatalf("NameField = %v, want domain when the body carries it", spec)
	}

	spec = buildApplySpec(&parser.Resource{Name: "things", Operations: mk("name")}, "/svc/v1/things", "domain")
	if spec == nil || spec.NameField != "name" {
		t.Fatalf("NameField = %v, want name when the body does not carry the override", spec)
	}
}

// TestPlatformNoApply_NamesResourcesThatHaveAHandWrittenApply keeps the
// blocklist honest. Both entries exist because a hand-written apply already
// covers the resource and its parent copies in every generated subcommand — so
// dropping an entry ships two subcommands named "apply" under one parent, which
// cobra accepts and dispatches by declaration order.
func TestPlatformNoApply_NamesResourcesThatHaveAHandWrittenApply(t *testing.T) {
	specsDir, err := filepath.Abs("../../specs/platform")
	if err != nil {
		t.Fatalf("resolving specs dir: %v", err)
	}
	resources, _, err := LoadResources(specsDir)
	if err != nil {
		t.Fatalf("LoadResources: %v", err)
	}

	byName := map[string]*parser.Resource{}
	for _, r := range resources {
		byName[r.Name] = r
	}
	for name := range platformNoApply {
		r, ok := byName[name]
		if !ok {
			t.Errorf("platformNoApply names %q, which is not a platform resource — stale entry", name)
			continue
		}
		tr, err := buildTemplateResource(r)
		if err != nil {
			t.Fatalf("buildTemplateResource(%q): %v", name, err)
		}
		if tr.Apply != nil {
			t.Errorf("resource %q is blocklisted but still got an apply spec", name)
		}
	}
}

// TestGenerate_ApplyIsSynthesizedForQualifyingResources asserts the verb
// actually reaches the emitted files, and that every apply it emits carries the
// three things that make it usable: --from-file, the exists check, and the
// confirmation on the update branch.
func TestGenerate_ApplyIsSynthesizedForQualifyingResources(t *testing.T) {
	specsDir, err := filepath.Abs("../../specs/platform")
	if err != nil {
		t.Fatalf("resolving specs dir: %v", err)
	}
	resources, _, err := LoadResources(specsDir)
	if err != nil {
		t.Fatalf("LoadResources: %v", err)
	}

	outDir := t.TempDir()
	files, err := Generate(resources, outDir)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}

	withApply := 0
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("reading %s: %v", f, err)
		}
		code := string(b)
		if !strings.Contains(code, "ApplyCmd(cliCtx)") {
			continue
		}
		withApply++
		for _, want := range []string{
			`"from-file"`,
			"platform.ApplyName(",
			"platform.IsNotFound(err)",
			"platform.ConfirmAction(",
			"platform.ReportDryRun(",
		} {
			if !strings.Contains(code, want) {
				t.Errorf("%s has an apply command but no %s", filepath.Base(f), want)
			}
		}
	}
	if withApply == 0 {
		t.Error("no platform resource got a synthesized apply — detection or emission is broken")
	}
}

func TestSingularize(t *testing.T) {
	tests := map[string]string{
		"dns-zones":      "dns-zone",
		"ztna-gateways":  "ztna-gateway",
		"ai-policies":    "ai-policy",
		"device-groups":  "device-group",
		"uem-sync":       "uem-sync",
		"content-status": "content-status",
		"risk-analysis":  "risk-analysis",
		"ip-address":     "ip-address",
	}
	for in, want := range tests {
		if got := singularize(in); got != want {
			t.Errorf("singularize(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestArticle(t *testing.T) {
	tests := map[string]string{
		"ai-policy":    "an",
		"dns-zone":     "a",
		"ztna-app":     "a",
		"enrollment":   "an",
		"device-group": "a",
		"":             "a",
	}
	for in, want := range tests {
		if got := article(in); got != want {
			t.Errorf("article(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestApplyNamespace pins the example prefix each service maps to. Wrong here
// costs only a misleading example, which is why it is a derivation — but a
// misleading example is still a support ticket, and the mapping is stable.
func TestApplyNamespace(t *testing.T) {
	if got := applyNamespace("/securitycloud/v1/dns/zones"); got != "security" {
		t.Errorf("applyNamespace(securitycloud) = %q, want security", got)
	}
	if got := applyNamespace("/ai/governance/policies/v1/policies"); got != "platform" {
		t.Errorf("applyNamespace(ai) = %q, want platform", got)
	}
}

// TestApplyLong_NonMergingPatchIsNotDocumentedAsMerging pins the one case where
// the update method does not describe the server's behaviour. ai-policies sends
// application/merge-patch+json and the server replaces `settings` wholesale
// anyway, so the generic PATCH sentence would tell an operator their omitted
// settings are safe when applying drops them.
func TestApplyLong_NonMergingPatchIsNotDocumentedAsMerging(t *testing.T) {
	merging := applyLong(&applySpec{NameSingular: "thing", NameField: "name", UpdateMethod: "PATCH"})
	if !strings.Contains(merging, "keep their current values") {
		t.Errorf("a plain PATCH apply should document merge semantics: %s", merging)
	}

	replacing := applyLong(&applySpec{NameSingular: "ai-policy", NameField: "name", UpdateMethod: "PATCH", PatchReplaces: "settings"})
	if strings.Contains(replacing, "fields you omit keep their current values") {
		t.Errorf("a non-merging PATCH apply must not document merge semantics: %s", replacing)
	}
	if !strings.Contains(replacing, "settings") {
		t.Errorf("a non-merging PATCH apply should name the replaced field: %s", replacing)
	}

	put := applyLong(&applySpec{NameSingular: "thing", NameField: "name", UpdateMethod: "PUT"})
	if !strings.Contains(put, "replaces the thing wholesale") {
		t.Errorf("a PUT apply should document replace semantics: %s", put)
	}
}

// TestPlatformPatchDoesNotMerge_NamesLiveResources keeps the table from going
// stale: an entry for a resource that no longer exists, or whose update is no
// longer a PATCH, documents nothing and hides the fact that it stopped.
func TestPlatformPatchDoesNotMerge_NamesLiveResources(t *testing.T) {
	specsDir, err := filepath.Abs("../../specs/platform")
	if err != nil {
		t.Fatalf("resolving specs dir: %v", err)
	}
	resources, _, err := LoadResources(specsDir)
	if err != nil {
		t.Fatalf("LoadResources: %v", err)
	}

	byName := map[string]*parser.Resource{}
	for _, r := range resources {
		byName[r.Name] = r
	}
	for name, field := range platformPatchDoesNotMerge {
		r, ok := byName[name]
		if !ok {
			t.Errorf("platformPatchDoesNotMerge names %q, which is not a platform resource — stale entry", name)
			continue
		}
		tr, err := buildTemplateResource(r)
		if err != nil {
			t.Fatalf("buildTemplateResource(%q): %v", name, err)
		}
		if tr.Apply == nil {
			// Harmless but pointless: the note only ever reaches apply's help.
			t.Errorf("platformPatchDoesNotMerge names %q (%s) but that resource has no apply, so the note is unreachable", name, field)
			continue
		}
		if tr.Apply.UpdateMethod != "PATCH" {
			t.Errorf("platformPatchDoesNotMerge names %q but its apply updates with %s, not PATCH — stale entry", name, tr.Apply.UpdateMethod)
		}
		if tr.Apply.PatchReplaces != field {
			t.Errorf("resource %q apply PatchReplaces = %q, want %q", name, tr.Apply.PatchReplaces, field)
		}
	}
}

// TestSendsMergePatch_FollowsTheDeclaredContentType pins the PATCH content
// type to the spec's. A PATCH declaring application/json used to reach the
// transport with no content type and go out as merge-patch, which the
// device and device-group endpoints refuse for every body.
func TestSendsMergePatch_FollowsTheDeclaredContentType(t *testing.T) {
	jsonPatch := &parser.Operation{Method: "PATCH", RequestBody: &parser.RequestBody{}}
	mergePatch := &parser.Operation{Method: "PATCH", RequestBody: &parser.RequestBody{IsMergePatch: true}}
	put := &parser.Operation{Method: "PUT", RequestBody: &parser.RequestBody{}}

	if sendsMergePatch("devices", jsonPatch) {
		t.Error("a PATCH declaring application/json is sent as merge-patch")
	}
	if !sendsMergePatch("blueprints", mergePatch) {
		t.Error("a PATCH declaring merge-patch is not sent as merge-patch")
	}
	if sendsMergePatch("devices", put) || sendsMergePatch("devices", &parser.Operation{Method: "PATCH"}) {
		t.Error("a PUT, or a PATCH with no body, is sent as merge-patch")
	}
	if !sendsMergePatch("ai-policies", jsonPatch) {
		t.Error("ai-policies lost the merge-patch its wire behaviour was verified with")
	}
}

// TestPlatformPatchMergeOnWire_NamesLiveJSONPatches keeps the override table
// honest: each entry must be a live resource with a PATCH that declares
// application/json, or the override is either dead or redundant.
func TestPlatformPatchMergeOnWire_NamesLiveJSONPatches(t *testing.T) {
	specsDir, err := filepath.Abs("../../specs/platform")
	if err != nil {
		t.Fatalf("resolving specs dir: %v", err)
	}
	resources, _, err := LoadResources(specsDir)
	if err != nil {
		t.Fatalf("LoadResources: %v", err)
	}
	for name := range platformPatchMergeOnWire {
		found := false
		for _, r := range resources {
			if r.Name != name {
				continue
			}
			for _, op := range r.Operations {
				if strings.EqualFold(op.Method, "PATCH") && op.RequestBody != nil && !op.RequestBody.IsMergePatch {
					found = true
				}
			}
		}
		if !found {
			t.Errorf("platformPatchMergeOnWire names %q, which has no PATCH declaring application/json", name)
		}
	}
}
