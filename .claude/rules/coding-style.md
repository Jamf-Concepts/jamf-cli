# Coding Style and Conventions

## Output Routing — Always `printRows`, Never `output.New`

**Print rows through `printRows`, never `output.New`.** `internal/output.New` sets 3 of the formatter's 8 configured fields. The other five (`--out-file`, `--select`, `--compact`, `--quiet`, `--no-hints`) are applied to the one formatter `PersistentPreRunE` builds and stores as `cliCtx.Output`. A command that constructs its own parses all six global output flags and then discards them, with no symptom: `--out-file` exits 0 and leaves the file at 0 bytes while the bytes go to stdout. 24 commands did this.

The three sanctioned routes:
- `printRows` — rows
- `formatterFor` — a command whose own argument names the format (e.g. `multi`, `group-tools export`)
- `writerFor` — a bespoke text renderer that takes a writer (in `internal/commands/doctor.go`)

The first two are in `internal/commands/output_route.go`. `TestNoFileBuildsItsOwnOutputFormatter` refuses a formatter built outside these three and names its reason at each site. It resolves the import rather than matching construction syntax, so a file that cannot name `internal/output` cannot trip it in any form.

Reach for `output.New` only where the contract is deliberately not the global one. That is the two `--yes` preview tables, which stay a table whatever `-o` says and must not follow `--out-file` into the data file. Record why in the sanctioned-sites map.

## Server-Supplied Text on a Terminal — `SanitizeTerminal`

**A value a server or a device user chose is printed through `output.SanitizeTerminal`, never raw.** A computer name, an id, an error body or a version string can carry escape sequences that clear the screen, retitle the window or write the clipboard. Sanitize values, not streams: the CLI's own colour and spinner sequences are written around sanitized values and must survive.

- `printTable` and `printDetail` sanitize always. Plain, CSV, `--field` and the non-JSON `PrintRaw` fallbacks sanitize only when `Formatter.Terminal()` is true, because a parser reads them in a pipe. `-o raw` is never touched.
- `printJSON`, `printNDJSON` and the JSON `PrintRaw` path escape the DEL and C1 characters `encoding/json` leaves raw as `\u00NN` on a terminal, which keeps the document valid JSON.
- `FprintError` sanitizes the error and the hint with `SanitizeTerminalLines`, which keeps `\n` and a `\r` directly before it.
- A hand-written stderr line wraps an id or an error in `termSafe` (generated code: `termSafe` from the registry template, `platform.TermSafe` in the platform template), or prints it with `%q`. `TestNoStderrLinePrintsARawID` enforces this for every argument whose name ends in `id` or `err`. It keys on spelling, so a name or a status from a server needs the same treatment by review.
- CSV cells that a spreadsheet would evaluate get a leading `'` (`neutralizeCSVFormula`), in files as well. This is the one change CSV makes to a file or a pipe.

## Flag Rules

**Never declare a local flag whose name matches a root persistent one.** Cobra's `AddFlagSet` skips an inherited flag whose name is already taken and the *shorthand goes with it*, so a local `--dry-run` removed `-n` entirely (`unknown shorthand flag: 'n'`, exit 2) and the flag stopped appearing in that command's Global Flags list. Read the package var instead, the way `pro backup` and `protect backup` read `allowPartialFailure` and `protect restore` reads `dryRun`.

Where the collision is unavoidable — `--output` on both `backup` commands is a destination directory, not an output format — the command's `Long` has to say the shorthand is gone, because `JAMF_CLI_ARGS='-o json'` is a documented CI mechanism that then exits 2.

**The adjacent failure is inheriting a flag cleanly and then ignoring it.** A root persistent flag appears in a command's own `--help` whether the code reads it or not, so `protect backup` advertised `-n, --dry-run` and pruned files anyway — a documented flag that does nothing is worse than an absent one. Every command that inherits `-n` either honours it or says in its `Long` what it does not cover.

## Positional Contract — `guardStrayPositionals`

**A command's `Use` string is its enforced positional contract.** `guardStrayPositionals` (`internal/commands/root.go`) walks the assembled tree beside `guardUnknownSubcommands` and gives every leaf that documents no placeholder a validator that refuses one, covering 736 leaves without a second declaration in each.

**A leaf that reads `args` must document the placeholder in `Use`, or the guard clamps it and the positional silently stops working.**

`refuseStrayPositionals` returns an `*exitcode.Error` (not a plain error) because that carries the `Hint`; the exit code is not the reason — `classifyArgsErrors` codes every argument error at cobra's own call site, so a plain error from there still exits 2. The guard also sets `ValidArgsFunction`, since cobra derives no completion from `Args` and the leaf would otherwise offer filenames for a positional it refuses.

**`guardStrayPositionals` must run before `classifyArgsErrors` in `NewRootCmd`.** The guard installs a validator on every leaf that had none and the classifier wraps only what it finds, so reversing the two leaves unwrapped every refusal the walk installs. Swapping the calls left the whole suite green, so `TestEveryLeafRefusesAnUndocumentedPositional` also asserts that no zero-arity leaf's `Args` is `refuseStrayPositionals` by pointer identity — if it is, the wrap did not reach it.

**Five tests hold the whole positional tree:**

- `TestEveryLeafRefusesAnUndocumentedPositional` — every leaf against its own `Use`, plus the refusal's wording and hint. (`pro report software-installs` once declared `cobra.NoArgs` and answered cobra's "unknown command" phrasing with no hint, because the walk read only the exit code.)
- `TestScaffoldKeepsTheDeclaredPositionalCeiling` — the validator a `--scaffold` flag swaps in at runtime.
- `TestNoExampleDocumentsAnUndeclaredPositional` — each leaf's own `Example`. (The generator once rendered `delete 1` and `history 1` on 22 singletons whose `Use` takes no id, so `--help` taught a form the guard refused.)
- `TestEveryExampleInvocationNamesACommandThatExists` — every `jamf-cli` on an `Example` line. (The filter previously hid the head of every pipe; 13 lines on 8 resources opened with `<resource> get` against a resource shipping no `get`.)
- `TestNoCommandLiteralReadsAnUndeclaredPositional` — an AST scan requiring any `cobra.Command` literal that mentions `args` to declare `Args`.

`TestNoCommandLiteralReadsAnUndeclaredPositional` has two blind spots: it sees **composite literals only**, so `cmd.RunE = func(…)` assigned afterwards (as in `platform_account.go` and `platform_audit.go`) is invisible. And it keys on the **spelling** `args` — a closure written `func(cmd *cobra.Command, positional []string)` that reads `positional[0]` passes the scan, gets clamped by the guard, and its positional stops working silently. Every closure in the tree spells it `args` or `_`.

The generator-side guard is `getPipeBlock` / `getByNamePipeBlock` (`generator/parser/generator.go`), which render a read-edit-write example only when the resource ships a `get`, taking positionals from `get`'s own path parameters rather than assuming them.

## Request Body Flag — `--from-file` Uniformity

**The request-body flag is `--from-file` in all four products; `--file` means only an upload.** Platform and Security Cloud generators use `--from-file`; `--file` survives only on the 9 multipart uploads and the two `--file`/`--dir` YAML imports (11 leaves total). Do not rename those — a `--from-file` promises stdin delivery, and a multipart upload cannot keep that promise.

`TestRequestBodyFlagIsUniformlyFromFile` walks the assembled tree and refuses a `--file` that is not on the named upload list.

**A removed flag needs a looked-up hint, not an edit-distance one.** `suggestFlag` anchors on the first letter and takes the nearest flag within two edits — `file` is two edits from `field` and five from `from-file` — so every caller migrating off `--file` was pointed at `--field`. `renamedFlags` (`root.go`) is consulted first and carries both directions. Each entry fires **only where its destination is a real flag on the command in hand**: no command declares both, and `TestSuggestFlag_RenameIsScopedToCommandsThatHaveTheReplacement` asserts that.

**The rename was the smaller half; the stdin gap was the real defect.** `ReadBody` in both `internal/platform` and `internal/security` was `os.ReadFile(file)` only. Both now read stdin when the flag is absent. **An empty pipe is not a body** and an empty named file is: a CI runner hands every process a non-character-device stdin, so `file != ""` in `hasInput` is what keeps `bodyinput.Normalize`'s empty-input error reachable.

## List Input Flag — `--list-file`

**A list of records to act on is `--list-file`, never `--from-file`** (issue #342). `--from-file` is a request body and nothing else. The two used to share `--from-file` — a body on ~460 leaves, a list of IDs, serials or names on ~125 — so neither a reader nor an agent could tell from the flag which a command wanted, and `computer-inventory erase`, which needs both, had to call its body `--body-file`.

- **Register it through `listfile.AddFlag`**, which owns the name, the usage wording and the stdin form; mark exclusivity with `listfile.MarkExclusive` so the alias is covered too. Read it with `listfile.Read`, which also reads `-` as stdin. Stdin is **memoised**, because `pro packages delete` reads the list twice (file names first, then the generated delete).
- **Stdin is read only for an explicit `-`**, never when the flag is absent — a CI runner's non-terminal stdin would otherwise turn a single-ID call into an empty list. `WithoutStdin()` plus `listfile.RefuseStdin` for a command whose stdin is spoken for (`pro setup` prompts on it). Over MCP, `-` is refused outright (`refuseLocalPath`): a command run for the model has no stdin, and a file called `-` must not stand in for it.
- **Not a root persistent flag.** It would be advertised under Global Flags on ~1,550 leaves that cannot honour it — the "documented flag that does nothing" failure above.
- **The deprecated alias.** Every leaf that took a list through `--from-file` keeps it via `listfile.WithLegacyAlias()`: hidden, bound to the same variable, mutually exclusive with `--list-file`, removed in `listfile.LegacyAliasRemoval` (2027-05). Never add the alias to a command that gains a list now — it never had one to keep. `listfile.IsListFlag` tells an alias from a body `--from-file`.

`TestFromFileIsAlwaysARequestBody` walks the tree: a non-deprecated `--from-file` whose usage describes a list fails, an alias without `--list-file` beside it fails, and a `--list-file` not registered through `AddFlag` fails.

**Resolve a list with `internal/resolve`, never a per-line loop.** A device resource (`DeviceKind` in `generator/parser/parser.go`, `classicDeviceKinds` in `generator/classic`) goes to `resolve.ComputerTargetsFromFile` / `MobileDeviceTargetsFromFile`: an ID, serial, UDID, management ID or name per line, resolved in batched `=in=` queries to the Jamf Pro ID. Anything else goes to `resolve.ResolveNamedFile`: an all-digit line is an ID, never a name, and every name is resolved with one `NameLookup` — `ProNameLookup` (chunked `name=in=(…)`, falling back to OR'd `==` and then the whole collection on a 400) or the Classic `classicNameLookup` (one collection GET, case-folded and narrowed to the one exact-case match). **A line that matches nothing or more than one record is warned about and skipped**, never prompted for, and counts towards exit 7. The generated `delete` used to abort the whole batch on the first such line, and spent one request per name (Classic: one *whole collection* per name).

**`get --list-file` reuses `get <id>`'s request.** The Pro template wraps the single-record request in `fetchOne` (`opHasListGet` decides which reads qualify: no pagination, binary download or documented status, since those return from inside the request block), and `runListGet` prints the records as one JSON array through `PrintRaw`, so every `-o`, `--select` and `--out-file` applies. Classic `runClassicListGet` prints one XML document shaped like a Classic list (`<printers><size>N</size><printer>…`) by default and an array of unwrapped records otherwise, and passes every record through the same MCP-child redaction as `get <id>`. `TestEveryNamedGetTakesAListFile` holds every named `get` to it, with exemptions that carry a reason.

**Platform and the hand-written device commands use the same two halves.** The Platform template gives every single-ID read and DELETE with a `--name` lookup a `--list-file` (`listFileOp`, `generator/platform/emitter.go`), resolved by `platform.NamedTargets` — one `listAllItems` walk of the collection matching every line against each item's ID and name fields, since Platform IDs have no one shape (UUIDs, an SSO domain's integer, an SSO connection's `con_…`) — and printed by `platform.PrintListRecords` or sent by `platform.RunListDelete`. That covers the gateway-served Security Cloud commands too, which come out of the same template; the Radar commands take no `{id}`, so they have nothing to list. A hand-written command whose product has its own one-at-a-time resolver (`protect computers get`, `school devices get`, `pro platform-devices get`) uses `resolve.ResolveEachFile`, which keeps the skip-and-count rule but **stops the whole list** on an authentication, permission, rate-limit or unsupported refusal, since every later line would meet it too. `PrintListRecords` is the printer for all of them.

## Empty Lists Print `[]`, Never `null`

**An empty list prints `[]`, never `null`.** A nil slice marshals to `null` — so `security ztna-gateways list -o json` answered `null` on a tenant with no gateways while `dns-zones list` answered `[]` for a byte-identical wire response, the difference being only which spec declares `page`/`page-size`. Anything piping to `jq` then failed with "Cannot iterate over null" on exactly the tenants where the collection was empty.

The slices are initialised empty in `generator/platform/template.go`, `generator/security/template.go` and `generator/parser/generator.go` (the Pro `list --all` path). Keep it that way when touching the aggregation loops.

## Go Toolchain Pin

**The Go toolchain is pinned in three places so an artifact cannot depend on which `go` a developer happens to have.** go.mod declares **1.27.4**, CI reads `go-version-file: go.mod`, and `make generate` / `make fmt` export `GOTOOLCHAIN=$(GO_PINNED_TOOLCHAIN)` derived from that same line.

`GOTOOLCHAIN=auto` treats go.mod's version as a minimum, so a newer local toolchain is used silently — and gofmt's alignment rules move between releases. Go 1.26 breaks a map literal's alignment group at a long key where 1.27 keeps one group; on 1.26 a single gofmt pass over generator output was not even a fixed point. It failed in CI on a pure-whitespace diff in a file nobody had touched.

Two consequences:
- **`make fmt` skips the generated trees** (`FMT_GO`), because gofumpt's stricter style disagrees with the plain `go fmt` the generator runs and the two rewrote each other in turn.
- The repo was moved to 1.27.0 rather than left straddling two versions.

## YAML/JSON Decoding

**`encoding/json` matches struct field names case-insensitively; `yaml.v3` does NOT** — it matches the lowercased Go field name exactly. This is why exception export carries json tags and no yaml tags except on genuinely new fields, and why PascalCase keys in a document still bind through JSON but silently drop on yaml.v3 decode.

**What `encoding/json` refuses is a moving target.** `Normalize` (`internal/bodyinput`) and `normalizeInputToJSON` in the Pro template convert YAML → JSON by round-tripping through `json.Marshal` — which refuses the shapes yaml.v3 produces: a mapping with a non-string key (`map[any]any`) and a timestamp scalar (`time.Time`). `jsonSafe` / `jsonSafeYAML` walk the value first. Go 1.26 refuses any non-string key; 1.27 spells an integer key and still refuses boolean, float or null keys — all of which YAML permits. Tests assert the resulting *shapes* rather than error strings, since an integer key no longer catches a regression on 1.27.

## Table Column Visibility

**A table's columns are the keys of its *first* row, so `omitempty` on a row field means "sometimes not a column at all".** `printTable` and `printCSV` (`internal/output/output.go`) both read `sortedKeys(rows[0])`; `--wide` reads it too. `config list` sorts profiles alphabetically, which made one instance profile sorting first hide the scope of every platform profile below it.

The fix is per-command, not in the formatter: `listRowsForFormat` (`internal/commands/config.go`) emits a separate row type for `table`/`csv`/`plain` with no `omitempty` on fields that must always be columns, and leaves `json`/`yaml` untouched — the same narrow-for-columns, full-for-structured split as Protect's `printResult`. A new list command with an optional field needs the per-command treatment or the column silently comes and goes with sort order.

`config list`'s table shows `environment-id` and not `tenant-id` — one scope column, the level Jamf wants integrations created at — with `tenant-id` still in `-o json` for anything parsing it.

## `--dry-run` Per Product

**`--dry-run` is honoured per product, not centrally.** Jamf Pro gets it from `dryRunClient`, which wraps the `HTTPClient`. The Platform SDK client and Security Cloud client cannot be wrapped that way — their transports assert an exact success status and a synthetic response would have to guess 200 vs 201 vs 204 per operation.

Both Platform and Security Cloud generators emit a `cliCtx.DryRun` check on every non-GET operation, reporting method, resolved path and body to **stderr** and returning. `cliCtx.DryRun` is set right after the output formatter in `PersistentPreRunE`, *before* the product branches, because Protect, School and Security Cloud all return from there directly.

Hand-written platform commands have no per-command preview, so `dryRunGuardTransport` refuses their writes with a 412 carrying a `DRY_RUN` code. (A transport *error* would be retried by the SDK, hanging `-n` through the whole backoff ladder.)

**Protect and School SDK clients are guarded by `sendTracker`** (`internal/commands/sdk_retry_client.go`), which sits under the retry client so it sees every attempt and answers a write with the same 412 `DRY_RUN`. School classifies by method. Protect sends every call, reads included, as a GraphQL POST to `/app`, so it classifies by whether the document holds a `mutation` (`isGraphQLMutation`); the token exchange (a POST to `/token`) passes, and any other body that is not readable GraphQL is a write. `TestGraphQLDocumentWrites_EverySDKDocument` classifies every document the Protect SDK sends, so an SDK bump that the lexer misreads fails there. **Pro uploads** bypass `dryRunClient` (`cliCtx.Uploader` is the unwrapped client), so the multipart template branch and `pro packages upload` preview and return, and `dryRunUploader` refuses any upload that does not. A validation-only upload (`validationOnlyUploads` in `generator/parser/parser.go`, today `inventory-preload csv-validate`) is sent under `-n`: the generated command marks it with `registry.WithValidationOnlyUpload` and `dryRunUploader` passes it through.

**The preview comes before the confirmation, in both templates.** Previously reversed: `ConfirmAction` errors when `--yes` is absent and stdin is not a terminal, so `--no-input -n pro blueprints delete <id>` reported "requires --yes" and previewed nothing. The operator's fix of `-n --yes` would execute the delete if `-n` was dropped. Interactively the old order prompted "Continue? [y/N]" and *then* printed `[dry-run]`, teaching the operator that confirming is harmless. Name→ID resolution stays ahead of both; validations also stay ahead. `confirmStmt` in both emitters keeps the paginated and single-request branches from drifting apart.

## Protect and School SDK HTTP Client

**All three Protect/School clients come from `newSDKRetryClient`** — `resolveProtectClient`, `resolveSchoolClient` and the dashboard's `buildProtectClient`. Neither SDK retries on its own, so this is the only retry loop, and it follows the `doWithRetry` rule below: `sdkRetryPolicy` retries a 429 always, a 5xx for a read only, a transport failure unless a write had reached the server, and a timeout never. `retryablehttp.ErrorPropagatedRetryPolicy` alone re-sent a POST four times on one 502. `sdkRetryBackoff` holds Retry-After to `client.RateLimitWaitMax`.

## Platform SDK HTTP Client

**Never hand the platform SDK a retry client.** `jamfplatform.WithHTTPClient` assigns whatever is given to the SDK's `retry.HTTPClient`, so an injected retryablehttp client becomes an inner retry loop whose policy wins. Pass a plain `*http.Client` carrying only the jar and the timeout, verbose and spinner transports.

## Retries and Timeouts — Never Re-send a Sent Write

**`doWithRetry` (`internal/client/client.go`) retries by whether the request reached the server, not by method alone.** A request never sent is retried whatever its method. A write that timed out is never retried, since the server may still be running it; a read that timed out is, up to `--timeout-retries` (below). Any other failure after sending is retried for GET, HEAD and OPTIONS only, and a write carries the hint that it may have been applied. PUT is deliberately not retry-safe: a smart group PUT recalculates membership inside the request.

**Gateway traffic from `internal/client` paces itself** (`internal/client/ratelimit.go`), ported from jamfplatform-go-sdk's internal throttle and in step with v1.6.1 — a copy, not a shared budget, so keep the two in step until that traffic moves onto the SDK transport. A gateway 429 carries no `Retry-After`; it waits for `x-ratelimit-reset` and holds every goroutine until the window ends. The budget gate alone let a 60-worker live burst put 149 requests into one second (whole-second reset headers against a one-second window), so a ceiling of 1.25s / `x-ratelimit-limit` between starts sits on top of it. Do not port the SDK's fixed 100ms interval: it is a read-after-write cushion, not a rate-limit control, and costs a serial walk minutes. `newPlatformSDKClient` sets it to 0 on the SDK client for the same reason, as the Terraform provider does. A 429 or 504 the retry loop consumes is logged by `logRetriedStatus`, since `Do` logs only the surviving response.

**A timeout and a 504 are both `registry.ErrServerTimeout`,** and a fetch-everything walk answers either with `registry.ShrinkAfterTimeout` and `registry.PageAt` rather than failing. **A 504 on a GET/HEAD/OPTIONS that is not a walk page is retried with backoff** (nothing smaller to ask for); a walk marks each page with `registry.WithPageWalk` so its 504 is surfaced at once and shrunk instead — at the 100-row floor the mark is withheld and the page gets the ordinary retry. A write's 504 and a write's client-side timeout are never retried. **A read that times out client-side is sent again up to `--timeout-retries` times (default 2, max 5, `JAMF_CLI_TIMEOUT_RETRIES`; 5s then 10s apart)** — on a loaded tenant the same GET answers on one run and not the next (#487) — except a page of a walk, which shrinks instead. Jamf Pro does it in `doWithRetry` on a budget separate from the 429 one; the Platform SDK client does it in `httptransport.NewTimeoutTransport`, because the SDK refuses to retry any timeout after the send. Platform commands get the same split from the SDK (`ListAllRaw` / `IsServerTimeout`) through `platform.ListPages`, which also gives every generated platform list Pro's `--all`/`--page`/`--page-size`/`--limit`. A new hand-written walk goes through `FetchAllPaginated` or does the same. **The wait for response headers is bounded per request by method** (`httptransport.Timeouts`, `--timeout` / `JAMF_CLI_TIMEOUT`): a read 120s, above the edge's 90s; a write 200s, above the 180s Tyk allows a write to the smart-group surface (terraform-provider-jamfplatform, `smart_computer_group/resource.go`). `--timeout` sets the read and raises the write when it is longer, and never lowers it below 200s. The body is never bounded, and the Platform client has no `http.Client.Timeout` (it was a whole-request 120s, under the write ceiling). Protect, School and Security Cloud Radar still use their own 60s whole-request limit and do not read `--timeout`; the flag's help says so and `honoursTimeoutFlag` keeps the hint from offering it there. `httptransport.ResponseHeaderTimeout` (120s) now serves only the token exchange. Full reasoning: `docs/solutions/logic-errors/timeout-retried-at-the-same-size-2026-09-30.md`.

## Output Flags

- `NO_COLOR` env var respected (https://no-color.org).
- `--no-hints` flag / `JAMF_CLI_NO_HINTS` env (value-parsed via `strconv.ParseBool`) suppress advisory hints only, leaving the spinner and progress output intact.
- `--quiet` remains a strict superset of `--no-hints` — it silences both hints and spinner/progress.

## Filename Prefixes

- `pro_` — Jamf Pro + Platform handwritten commands
- `protect_` — Jamf Protect
- `school_` — Jamf School
- `security_` — Jamf Security Cloud (currently just `setup`; all generated Security Cloud commands are generator-owned)
- `pro_platform_` — Platform infix where resource name overlaps with existing Pro resources

Help groups in `groups.go`, short aliases in `aliases.go` — each split into root / pro (including platform: `bp`, `cb`, `pdev`, `pdg`, `ddm`) / protect / school / security.

## `apply` Name Resolution

**The name comes out of the body, never a flag** (`platform.ApplyName`). `apply`'s contract is that the input is the desired state and carries its own identity. A `--name` beside it would be a second source of truth with no correct resolution when the two disagree.

A non-string or empty name is refused before anything is sent, because the value is matched against list results and `"1"` matching an item named `1` is a coincidence rather than a resolution.

**Only a genuine `ErrNotFound` takes the create branch.** Treating an auth error or a 5xx during the lookup as absence is how a failed read becomes a duplicate.
