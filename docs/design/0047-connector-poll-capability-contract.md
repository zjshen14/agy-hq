# RFC-0047: Single-Source Connector Poll Capability Contract, Runtime `unsupported` Semantics & Honest OBS-1 Classification

- **Status:** Draft — Pending User Approval (Phase 1)
- **Date:** `2026-12-23`
- **Baseline:** `agy-hq` `main` @ `55b15ee` · Pure Go stdlib (`0` external deps)
- **Research Basis:** [Research Audit 39](../research/39_connector_poll_capability_and_obs1_audit.md)
- **Amends:** [RFC-0008](./0008-gchat-integration.md), [RFC-0017a](./0017a-connector-protocol-and-watcher-engine.md), [RFC-0036](./0036-watcher-daemon-prestaging.md), [RFC-0041](./0041-holistic-proactive-chief-of-staff.md)

---

## 1. Executive Summary & Architectural Framing

Production operation of RFC-0041 Pipeline Liveness Observability (`OBS-0`–`OBS-4`) surfaced a false-positive `OBS-1 · UNSCHEDULED` alert on `gchat:personal` (which uses Chrome `cdp` transport) alongside a duplicate `Needs Me` Pipeline Health banner. Auditing the connector and watcher layers revealed that patching `gchat` alone with a `case "gchat":` predicate would mask a **class-wide architectural gap**:

- **Layer 1 — Observability & Capability Contract (This RFC):** `capabilities.poll.enabled` is declared per connector, while pollability is determined per **(driver × account transport × local config)**. Without a single shared capability resolver consumed by both evaluators and observers, unsupported transports trigger false `UNSCHEDULED`/`ERROR` breaches, silently-broken pollable accounts (`gmail` OAuth falling back to CLI → `DESKTOP_OFFLINE`) masquerade as healthy, and non-poll `gchat` ops return silent-zero `OK: true`.
- **Layer 2 — Channel Connectivity (Deferred Follow-Up Milestone):** Wiring `internal/gchat`'s existing `cdp` / `oauth` / `gmail-bridge` read paths into background polling is an independent connectivity feature. By making the capability table data-driven here, wiring any new transport route later flips that transport from `unsupported` to `supported` with **zero** observability special-casing.

### Core Design Principles & Ring-0 Invariants

1. **Single Source of Truth (Zero Predicate–Evaluator Drift):** `connector.ResolvedConnector.ResolvePollSupport(vaultDir, account)` owns both classification and execution route selection (`mock`, `rest_oauth`, `cli`, `jsonmap_cli`, `external`). Built-in evaluators dispatch on `ps.Route`; they never re-derive transport eligibility independently.
2. **Honest Inventory (Never Silently Omit Configured Accounts):** Every enabled account on a poll-enabled connector appears **exactly once** in `PipelineHealth.Connectors` and `hq watch status` with an honest classification:
   - `supported` → enters full OBS-1 scheduling, freshness, auth, and silent-zero checks.
   - `unsupported` → **`NOT_POLLABLE`** (`Healthy: true`, `BreachCount: +0`, neutral UI badge, no misleading `Poll` button, stale historical errors suppressed).
   - `misconfigured` → **`MISCONFIGURED`** (`Healthy: false`, alerting OBS-1 breach, `Actionable: "view_ops"`).
3. **Fail-Closed Transport Validation, Preserving Runtime Auth Errors:** Static checks are strictly pure local file/JSON checks (zero network I/O). Missing/unparseable OAuth tokens on explicit OAuth accounts classify as `MISCONFIGURED`; present-but-expired tokens remain `supported` so runtime surfaces `AUTH_EXPIRED`.
4. **Zero-Dep Pure Stdlib & Monolith Hygiene:** Pure Go stdlib (`H4-A`), zero new lock ranks (`H5-C`), zero `internal/needsme` import inversions (`H5-G`), and new capability logic isolated in dedicated `internal/connector/poll_support.go` to protect monolith LOC ceilings (`H5-F`).

---

## 2. Concrete Failure Modes Addressed (`F1`–`F7`)

Full forensic evidence is documented in [Research Audit 39](../research/39_connector_poll_capability_and_obs1_audit.md). In summary, this RFC eliminates seven systemic defects across `main` (`55b15ee`):

| ID | Defect in `main` (`55b15ee`) | Resolution in RFC-0047 |
|---|---|---|
| **F1** | `gmail` `direct_oauth`/`oauth` with missing/corrupt token silently falls back to CLI → flips `RequiresDesktop` → shows `DESKTOP_OFFLINE (Healthy: true)`; invalid `gmail` transports (`cdp`, `webhook`, `gmail-bridge`) silently run CLI | Explicit `gmail` transport table; explicit OAuth without usable token → `misconfigured (token_unusable)`; invalid transports → `unsupported` + instance validation error |
| **F2** | Manifest `transport.cli.path` overrides account `transport_kind: "cdp"`; standalone predicates drift from `evalBuiltin*` | Account transport always wins over manifest fallback; evaluators switch on `ps.Route` |
| **F3** | Three conflicting defaults for empty `transport_kind` across `connector.json`, `gchat.LoadRegistry`, and `evalBuiltinGChat` | Single exported `EffectiveTransport(acc, manifest)` helper shared by `connector` and `gchat` |
| **F4** | `evalBuiltinGChat` returns `OK: true` with empty data for unroutable non-poll ops (`inspect_thread`, `read_quarantined`, `brief`) — silent zero | Return `&ProtocolError{Code: "unsupported", ...}` for unroutable ops across all modes |
| **F5** | External `driver.command` connectors have no non-alerting `unsupported` protocol code | Add first-class `ProtocolError.Code = "unsupported"` latched on `PausedConfigHash` with `LastStatus = "unsupported"` (non-alerting) |
| **F6** | `InspectStatus` resurrects stale `st.Accounts` errors; explicit `--account` executes unsupported targets; `desktop_piggyback.go`, `liveness.go`, `stage.go`, `doctor.go` diverge | Unified inventory via `ListConfiguredPollTargets` + `Pollable()` helper; stale-state suppression for `unsupported`; honest `--account` output |
| **F7** | Duplicate `role="alert"` banners on `Needs Me`; Ops table renders `never` + active `Poll` button on non-pollable rows | CSS `:has(...)` global strip dedup + Ops table `n/a` / conditional `Poll` action + browser E2E coverage |

---

## 3. Single-Source Poll Capability Resolver (`internal/connector/poll_support.go`)

### 3.1 Core Types & Resolution Contract

Delete any ad-hoc `AccountSupportsPoll` helper and introduce `internal/connector/poll_support.go`:

```go
package connector

type PollMode string

const (
	PollModeSupported     PollMode = "supported"
	PollModeUnsupported   PollMode = "unsupported"
	PollModeMisconfigured PollMode = "misconfigured"
)

type PollRoute string

const (
	PollRouteNone       PollRoute = ""
	PollRouteMock       PollRoute = "mock"
	PollRouteRestOAuth  PollRoute = "rest_oauth"
	PollRouteCLI        PollRoute = "cli"
	PollRouteJSONMapCLI PollRoute = "jsonmap_cli"
	PollRouteExternal   PollRoute = "external"
)

// PollSupport is the single source of truth describing whether a resolved (connector, account)
// pair can be polled in the background and which execution route its driver must take.
// Resolution is strictly pure/local (no network I/O; stat/JSON reads only).
type PollSupport struct {
	Mode      PollMode  `json:"mode"`
	Route     PollRoute `json:"route,omitempty"`
	Transport string    `json:"transport,omitempty"`
	Reason    string    `json:"reason,omitempty"` // stable machine code
	Detail    string    `json:"detail,omitempty"` // safe operator summary (no raw host paths or PII)
}
```

Stable `Reason` codes (closed enum):

| `Mode` | `Reason` | Meaning |
|---|---|---|
| `unsupported` | `poll_disabled` | Connector manifest has `capabilities.poll.enabled != true` or connector/account is disabled |
| `unsupported` | `transport_not_pollable` | Transport is inherently send-only / push-only or incompatible with this driver (e.g., `webhook`, or `cdp`/`gmail-bridge` on `gmail`) |
| `unsupported` | `not_implemented` | Transport supports interactive reads in another layer (e.g., `gchat` `cdp` / `oauth` / `gmail-bridge`), but no background poll route is registered yet |
| `misconfigured` | `token_unusable` | Explicit `direct_oauth`/`oauth` account has an absent or unparseable read token file |
| `misconfigured` | `no_watch_spaces` | `gchat` `cli` account has neither `watch_spaces` nor `auto_discover_spaces: true` |
| `misconfigured` | `poll_verb_missing` | `jsonmap` / CLI manifest has `poll.enabled: true` without any resolvable poll/view/list verb |
| `misconfigured` | `unknown_account` | Requested explicit account alias does not exist in `instance.json` |
| `misconfigured` | `unknown_driver` | Unknown `driver.builtin` name |

### 3.2 Unified Account & Effective Transport Resolution

1. **Account lookup:** Reuse existing `resolveAccountInstance(rc, account)` (`builtin_drivers.go:181`) so `DefaultAccount` fallback and alias normalization are 100% identical between resolver and evaluator.
2. **Unified `EffectiveTransport(acc AccountInstance, manifest Manifest) string`:**
   ```text
   1. strings.ToLower(strings.TrimSpace(acc.TransportKind))   (if non-empty — account ALWAYS wins)
   2. strings.ToLower(strings.TrimSpace(manifest.Transport.Kind)) (if non-empty)
   3. "cli"                                                   (canonical fallback)
   ```
   Export `EffectiveTransport` and reuse it inside `internal/gchat/gchat.go:LoadRegistry` so there is one default chain across the entire repo.
3. **Mock precedence (identical in resolver & evaluator):** If `hasConnectorMock(vaultDir, rc.ID)` (e.g., `HQ_GMAIL_MOCK_DIR`, `HQ_GCHAT_MOCK_DIR`, or `memory/<id>/mock.json`) is true, `ResolvePollSupport` short-circuits to `{Mode: PollModeSupported, Route: PollRouteMock, Transport: "mock"}` before transport checks.

### 3.3 Per-Driver Transport Capability Tables (No `default: return true`)

Every builtin driver registers an explicit transport capability resolver. Any transport not present in the driver's table resolves to `PollModeUnsupported` (`Reason: "transport_not_pollable"`):

1. **External `len(rc.Manifest.Driver.Command) > 0`:**
   - Returns `{Mode: PollModeSupported, Route: PollRouteExternal, Transport: effTransport}` (runtime `ProtocolError{Code: "unsupported"}` acts as the backstop — see §4).
2. **`gmail`:**
   - Explicit `acc.TransportKind` is `"direct_oauth"` or `"oauth"`:
     - If `HasUsableTokenFile(vaultDir, accCfg.TokenRefs.Read)` → `supported (rest_oauth)`.
     - Otherwise → **`misconfigured (token_unusable)`** (*removes the silent REST→CLI fallback*).
   - Explicit `acc.TransportKind == "cli"`:
     - Returns `supported (cli)`.
   - Empty `acc.TransportKind == ""` (legacy backward compatibility):
     - If `HasUsableTokenFile(vaultDir, accCfg.TokenRefs.Read)` → `supported (rest_oauth)`.
     - Else if effective transport is `"cli"` → `supported (cli)`.
   - Any other transport (`cdp`, `webhook`, `gmail-bridge`, unknown):
     - Returns `unsupported (transport_not_pollable)`.
3. **`gchat`:**
   - Check registered dynamic poll routes first (forward-compatible hook for Phase B, see §7).
   - `effTransport == "cli"`:
     - Notice: **account `transport_kind` wins** — manifest `transport.cli.path != ""` no longer overrides `acc.TransportKind == "cdp"`.
     - If `len(accCfg.WatchSpaces) > 0 || accCfg.IsAutoDiscoverSpaces()` → `supported (cli)`.
     - Otherwise → **`misconfigured (no_watch_spaces)`**, `Detail: "gchat cli account requires watch_spaces or auto_discover_spaces: true"`.
   - `effTransport == "webhook"`:
     - Returns `unsupported (transport_not_pollable)`, `Detail: "webhook transport is send-only and does not support background polling"`.
   - `effTransport ∈ {"cdp", "oauth", "gmail-bridge"}`:
     - Returns `unsupported (not_implemented)`, `Detail: "transport <tk> has no background poll route; inbound reads are on-demand (e.g. hq gchat read-quarantined)"`.
   - Any other transport → `unsupported (transport_not_pollable)`.
4. **`jsonmap`:**
   - Requires `effTransport == "cli"` (other transports → `unsupported (transport_not_pollable)`).
   - Calls shared `resolveJSONMapPollVerb(rc.Manifest)` checking `poll.views` verbs or fallback verbs (`poll`, `list`, `search`, `list_messages`) in `rc.Manifest.Transport.CLI.Verbs`.
   - Present → `supported (jsonmap_cli)`; missing → **`misconfigured (poll_verb_missing)`**.
5. **`gcalendar`:**
   - Query-only driver (`poll.enabled: false` in manifest; even if overridden to `true`, returns `unsupported (transport_not_pollable)`).
6. **Unknown `driver.builtin`:**
   - Returns `misconfigured (unknown_driver)`.

### 3.4 Anti-Drift Evaluator Dispatch & Manifest Validation

- **`evalBuiltinGmail` / `loadGmailRawMessages`:** Resolve `ps := rc.ResolvePollSupport(vaultDir, alias)` on `poll`/`brief`; switch strictly on `ps.Route` (`PollRouteMock`, `PollRouteRestOAuth`, `PollRouteCLI`). For non-supported modes, return `&ProtocolError{Code: errCodeForPollSupport(ps), Message: ps.Detail}` (`"unsupported"` for `PollModeUnsupported`, `"permanent"` for `PollModeMisconfigured`). Remove the silent REST→CLI fallthrough.
- **`evalBuiltinGChat`:** Dispatch `poll`/`brief` on `ps.Route`. For non-poll ops (`inspect_thread`, `read_quarantined`, `brief`) on transports without a wired handler, **stop returning `OK: true` empty responses** — return `&ProtocolError{Code: "unsupported", Message: ...}` instead (closing **F4**).
- **`EffectiveRequiresDesktopSession` (`builtin_drivers.go:455`):** Check `ResolvePollSupport` (or `EffectiveTransport`) so `NOT_POLLABLE` and `MISCONFIGURED` accounts never flip `RequiresDesktop = true` and get masked behind `DESKTOP_OFFLINE`.
- **Manifest & Resolve-Time Lint (`internal/connector/manifest.go`):**
  - `LintManifest`: reject `jsonmap` manifests with `capabilities.poll.enabled == true` and zero resolvable poll verbs.
  - `ResolveConnector` / `ListConnectors`: validate account `transport_kind` against the driver's allowed transports (e.g., flag `gmail` + `cdp`/`webhook`/`gmail-bridge` rather than silently accepting all 7 transport values on every driver).

---

## 4. Runtime Backstop: `ProtocolError{Code: "unsupported"}`

For external `driver.command` connectors (whose internal account capabilities are opaque to the static resolver) and non-poll operations:

1. **Protocol code (`internal/connector/`):**
   - Add `"unsupported"` as a documented `ProtocolError.Code` alongside `transient`, `rate_limited`, `auth_expired`, `permanent`, and `payload_too_large`.
   - Update `classifyErrCode` to preserve `Code == "unsupported"` without rewriting it to `transient` or `permanent`.
   - External drivers must return a well-formed JSON `ProtocolResponse{OK: false, Error: &ProtocolError{Code: "unsupported", Message: "..."}}`. Non-zero process exits or malformed JSON continue classifying as `permanent` / `transient` (never downgraded to `unsupported`).
2. **Watcher handling (`internal/watcher/watcher.go`):**
   - When `RunPrecheck` receives `code == "unsupported"`:
     - Latch `cur.PausedConfigHash = mut.cfgHash` (so the watcher does not spin on subsequent 15m ticks until config changes).
     - Set `cur.LastStatus = "unsupported"` (distinct from `"error:permanent"`), store `cur.LastError = msg`, clear cooldowns, and **do not emit a permanent-error notice** (`emitPermNotice = false`).
   - Because `configFingerprint` hashes the manifest SHA + account JSON, changing an account from `cdp` to `cli` automatically invalidates `PausedConfigHash` and resumes polling on the next tick.

---

## 5. Watcher Inventory, Precheck, Status & Secondary Callers

### 5.1 Full Inventory vs. `Pollable()` Filter

Extend `watcher.ConfiguredPollTarget`:

```go
type ConfiguredPollTarget struct {
	Connector        string                `json:"connector"`
	Account          string                `json:"account"`
	RequiresDesktop  bool                  `json:"requiresDesktop,omitempty"`
	StrictQuarantine bool                  `json:"strictQuarantine,omitempty"`
	ConfiguredAt     time.Time             `json:"configuredAt,omitempty"`
	Poll             connector.PollSupport `json:"poll"`
}

// PollableTargets filters targets strictly to Poll.Mode == connector.PollModeSupported.
func PollableTargets(targets []ConfiguredPollTarget) []ConfiguredPollTarget
```

- `ListConfiguredPollTargets(vaultDir)` returns **all** enabled accounts on connectors with `capabilities.poll.enabled && instance.IsEnabled()`, each populated with `Poll: rc.ResolvePollSupport(vaultDir, acct)`.
  - `RequiresDesktop` is computed **only** when `Poll.Mode == PollModeSupported` (otherwise `false`).
- Update all downstream consumers explicitly:
  - **`RunPrecheck` (`watcher.go`):**
    - `PollModeUnsupported`: skip execution (never spawn subprocess/driver), clear any stale persisted error fields for that key if present (`LastStatus = "unsupported"`, `LastError = ""`), and when explicitly targeted via `--account=<alias>` or `--connector=<id>`, emit an honest `AccountPrecheckResult{Status: "unsupported (" + ps.Transport + ": " + ps.Reason + ")"}` instead of executing or silently returning empty.
    - `PollModeMisconfigured`: do not exec subprocess; synthesize `pollErr = &connector.ProtocolError{Code: "permanent", Message: ps.Detail}` so existing `PausedConfigHash` latching fires one clean notice without retry spam.
    - `PollModeSupported`: execute normally (including runtime `unsupported` backstop for external drivers).
  - **`InspectStatus` (`watcher.go:3080`):**
    - For targets with `PollModeUnsupported`, report `status = "not_pollable"` with **zero warnings**, suppressing any leftover `st.Accounts` `error:*` / `PausedConfigHash` entries for that key.
    - For targets with `PollModeMisconfigured`, report `status = "misconfigured"` with warning `ps.Detail`.
  - **`DesktopPollNeeded` (`desktop_piggyback.go:65`):** gate strictly on `ps.Mode == PollModeSupported && rc.EffectiveRequiresDesktopSession(vaultDir, acct)`.
  - **`RunSilentZeroProbe` (`liveness.go:147`):** guard entry on `rc.ResolvePollSupport(vaultDir, acct).Mode == PollModeSupported`.
  - **`resolveQueryAccounts` (`stage.go:1163`):** keep query-capable accounts distinct from poll targets (and skip disabled/invalid accounts cleanly).
  - **`doctor.go:709` (`isWatchPrecheckSchedule`):** pass `watcher.PollableTargets(pollTargets)` so non-pollable accounts do not generate bogus schedule advisories, plus add an optional informational check flagging `private/gchat/accounts.json` vs. `private/connectors/gchat/instance.json` transport drift.

---

## 6. OBS-1 Pipeline Health Taxonomy & Console UX

### 6.1 `EvaluatePipelineHealth` (`internal/kernel/pipeline_health.go`)

Extend `ConnectorLivenessRow.Status` with two explicit states evaluated **before** `OBS-1a` schedule coverage and desktop-offline checks:

```text
Order of OBS-1 classification per ConfiguredPollTarget:
  1. tgt.Poll.Mode == PollModeUnsupported || accState.LastStatus == "unsupported"
       -> Status: "NOT_POLLABLE", Healthy: true, BreachCount: +0
       -> Row.LastError = "" (never inherit stale historical errors)
       -> Row.RequiresDesktop = false
       -> Row.Detail = tgt.Poll.Detail (or sanitized accState.LastError for external drivers)
       -> Exempt from OBS-1a UNSCHEDULED, DESKTOP_OFFLINE, STALE, and OBS-2a zero-flow candidates
  2. tgt.Poll.Mode == PollModeMisconfigured
       -> Status: "MISCONFIGURED", Healthy: false
       -> Row.Detail = tgt.Poll.Detail
       -> Emit PipelineBreach{ID: "OBS-1", Code: "MISCONFIGURED", Severity: "error",
            Target: targetKey, Title: "Connector <key> is misconfigured",
            Detail: tgt.Poll.Detail, Actionable: "view_ops"}
  3. tgt.Poll.Mode == PollModeSupported
       -> Existing OBS-1a (UNSCHEDULED / PAUSED_BY_USER)
       -> DESKTOP_OFFLINE
       -> OBS-1c (CURSOR_DRIFT / AUTH_EXPIRED / ERROR)
       -> Presence suppression (PAUSED_OOO / PAUSED_IDLE)
       -> Grace barrier (WARMING_UP)
       -> OBS-1b (STALE / HEALTHY) + OBS-2a zero-flow tracking
```

Add `Transport string` and `PollMode string` (or omit if `Status` + `Detail` suffice; `Status` + `Detail` keeps JSON payload compact and fully mobile-sanitized via existing `scrubPathText(h.Detail)` in `internal/webui/mobile_sanitize.go:149`).

### 6.2 Console UI Updates (`internal/webui/assets/console.html`)

1. **Duplicate Banner Deduplication (Orthogonal UI Fix):**
   Add the Selectors-4 sibling rule in `console.html` CSS:
   ```css
   #pipeline-health-global-strip:has(~ #panel-needs_me.active #nm-pipeline-health-banner) { display: none; }
   ```
   Because `#pipeline-health-global-strip` and `#panel-needs_me` are siblings and `display: none` removes the global strip from the accessibility tree, the `Needs Me` tab renders exactly one `role="alert"` banner while all other tabs (`Work`, `Memory`, `Tokens`, `Ops`) keep the global strip.
2. **Ops → Connector Liveness Table (`console.html:1228-1235, 3654-3665`):**
   - `NOT_POLLABLE`: renders neutral `badge-info` (`Healthy: true`), shows `—` (on-demand) instead of `never` in `Last Successful Poll`, and **omits** the misleading `Poll` button.
   - `MISCONFIGURED`: renders `badge-danger` (`Healthy: false`), displays `Detail`, and **omits** the misleading `Poll` button (since clicking Poll cannot fix missing config).
   - `HEALTHY` and other pollable states remain unchanged.

---

## 7. Orthogonal Connectivity Roadmap (Phase B — Separate Follow-Up)

This RFC intentionally keeps **observability contract correctness** separate from **new channel polling transports**. Once RFC-0047 is implemented, enabling background polling for personal Google Chat (`gchat:personal` on `cdp`) requires only a focused, acyclic follow-up:

1. Expose a registration hook in `internal/connector/poll_support.go`:
   ```go
   type GChatPollRouteFunc func(ctx context.Context, vaultDir string, rc ResolvedConnector, alias string, acc AccountInstance, req ProtocolRequest) (ProtocolResponse, error)
   func RegisterGChatPollRoute(transport string, fn GChatPollRouteFunc)
   ```
2. Wire `internal/gchat`'s existing CDP space/thread reader (or `gmail-bridge` / `oauth` reader) via `cmd/hq` init (avoiding any `connector -> gchat` import cycle).
3. Inside `ResolvePollSupport` for `gchat`, if a handler is registered for `effTransport` (and local prerequisites like CDP profile/cookies exist), `ResolvePollSupport` automatically returns `PollModeSupported` — and OBS-1 immediately transitions `gchat:personal` from `NOT_POLLABLE` into full freshness, schedule, and silent-zero monitoring with **zero** special-case code.

---

## 8. Phased Implementation Plan & Verification Contract

### PR Split (Phase 2 — After User Approval)

| PR | Scope | Files |
|---|---|---|
| **PR 1 (Optional Standalone)** | Needs Me duplicate Pipeline Health banner dedup + DOM-level headless browser E2E check | `internal/webui/assets/console.html`, `internal/webui/pipeline_health_http_test.go`, `internal/webui/console_browser_e2e_test.go` |
| **PR 2 (Core Capability Contract)** | `ResolvePollSupport`, `EffectiveTransport`, evaluator dispatch alignment, Gmail silent-fallback removal, `gchat` non-poll `unsupported`, `ProtocolError{Code: "unsupported"}`, manifest/resolve transport validation | `internal/connector/poll_support.go` (new), `internal/connector/builtin_drivers.go`, `internal/connector/manifest.go`, `internal/gchat/gchat.go`, `internal/connector/poll_support_test.go` (new) |
| **PR 3 (Watcher, OBS-1, Doctor & Ops UI)** | `ConfiguredPollTarget.Poll` + `PollableTargets`, `RunPrecheck`/`InspectStatus` stale-state cleanup & `unsupported` latching, `desktop_piggyback`/`liveness`/`doctor`, OBS-1 `NOT_POLLABLE` & `MISCONFIGURED`, Ops table rendering + browser E2E | `internal/watcher/{watcher.go,desktop_piggyback.go,liveness.go}`, `internal/kernel/pipeline_health.go`, `internal/doctor/doctor.go`, `internal/webui/assets/console.html`, tests across `watcher`, `kernel`, `webui` |

*(PR 1–3 can either be landed as 2–3 clean commits on one branch or PR 1 immediately while PR 2+3 land together.)*

### Mandatory Verification & Anti-Drift Test Matrix

1. **Anti-Drift Matrix Test (`internal/connector/poll_support_test.go`):**
   - Table-driven matrix across **all 5 drivers** (`gmail`, `gchat`, `jsonmap`, `gcalendar`, `external`) × **all 8 transport values** (`""`, `cli`, `direct_oauth`, `oauth`, `cdp`, `webhook`, `gmail-bridge`, `mock`) × **config states** (`token ok` / `token missing` / `watch_spaces set` / `watch_spaces empty` / `mock dir set` / `manifest cli.path set alongside account cdp`).
   - **Invariant assertion:** For every matrix cell, assert both `ResolvePollSupport(...)` AND that `EvalConnector(..., Op: "poll")` takes the exact matching route or returns the exact matching `ProtocolError.Code` (`"unsupported"` vs. `"permanent"`). This makes future resolver–evaluator drift a compile/test failure.
2. **OBS-1 & Stale-State Regression Tests (`internal/kernel/pipeline_health_test.go`, `internal/watcher/rfc0041_watcher_test.go`):**
   - `gchat:personal (cdp)` → `NOT_POLLABLE`, `Healthy: true`, `BreachCount == 0`, even when `watcher/state.json` still contains a legacy `LastStatus: "error:permanent"` + `PausedConfigHash`.
   - `gchat (cli)` without `watch_spaces` → `MISCONFIGURED`, `BreachCount == 1`, `Actionable: "view_ops"`.
   - `gmail (direct_oauth)` with missing token while desktop is offline → `MISCONFIGURED` (never `DESKTOP_OFFLINE`).
   - `gmail (direct_oauth)` with present-but-expired token → `supported` statically, `AUTH_EXPIRED` after runtime poll.
   - External `driver.command` returning `Code: "unsupported"` → latched on `PausedConfigHash`, `LastStatus == "unsupported"`, OBS-1 `NOT_POLLABLE`, 0 breaches.
3. **Real Headless Browser E2E (`HQ_REQUIRE_BROWSER_E2E=1 go test -v -race ./internal/webui -run TestConsoleBrowserE2E`):**
   - On `Needs Me` tab with active breach: `#nm-pipeline-health-banner` is visible (`getComputedStyle` !== `none`) AND `#pipeline-health-global-strip` is hidden (`display: none`). Switching to `Work`/`Ops` makes `#pipeline-health-global-strip` visible again.
   - On `Ops` tab: `NOT_POLLABLE` row shows neutral badge, `—` poll time, clean `Detail`, and **no** `Poll` button; `MISCONFIGURED` row shows error badge and **no** `Poll` button.
4. **Full Pre-Push Gate:** `go build -o ./bin/hq ./cmd/hq && ./bin/hq ci pre-push` (`P1`–`P6`, `H1`–`H5-H`, `go vet ./...`, full unit + CUJ E2E suite).

---

## 9. Open Decisions for User Approval

Before entering Phase 2 implementation, please confirm these three decisions:

| # | Question | Recommended Default |
|---|---|---|
| **D1** | **Approve RFC-0047 core contract (`ResolvePollSupport` + `ProtocolError{Code: "unsupported"}` + OBS-1 `NOT_POLLABLE` / `MISCONFIGURED`)?** | **(Recommended) Approve as specified** — replaces the narrow `gchat`-only patch with a class-wide single-source capability contract. |
| **D2** | **Landing strategy for `console.html` Needs Me duplicate banner dedup?** | **(Recommended) Land together in the same RFC-0047 branch** (clean separate commit before the capability refactor), or fast-track as a 1-commit PR right now if you want the visual noise gone immediately. |
| **D3** | **Follow-up Phase B connectivity (`gchat:personal` CDP background polling into Needs Me / Inbox Triage)?** | **(Recommended) Defer to a separate RFC / task** after RFC-0047 lands, so observability stays decoupled from headless Chrome CDP polling stability and rate/battery trade-offs. |
