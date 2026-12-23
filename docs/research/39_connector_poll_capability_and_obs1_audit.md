# 39 — Forensic Audit: Connector Poll Capability Gaps, Transport-Dispatch Drift & OBS-1 Misclassification

- **Date:** `2026-12-23`
- **Baseline:** `agy-hq` `main` @ `55b15ee`
- **Scope:** `internal/connector`, `internal/watcher`, `internal/kernel/pipeline_health.go`, `internal/doctor`, `internal/gchat`, `internal/webui`
- **Companion RFC:** [RFC-0047 — Single-Source Connector Poll Capability Contract & Honest OBS-1 Classification](../design/0047-connector-poll-capability-contract.md)

---

## 1. Trigger Incident & Dual-Layer Root Cause

Live dogfooding of RFC-0041 Pipeline Liveness Observability (`OBS-0`–`OBS-4`) surfaced a persistent red breach:

```text
OBS-1 · UNSCHEDULED — Connector gchat:personal has no covering schedule
```

Simultaneously, when the Console rendered the `Needs Me` tab during any active breach, **both** the global `#pipeline-health-global-strip` and the inline `#nm-pipeline-health-banner` rendered simultaneously as duplicate `role="alert"` banners.

An initial hotfix attempt (`case "gchat":` inside a standalone `AccountSupportsPoll` predicate) exposed a deeper architectural question: **is this an observability bug or a connectivity bug?**

Forensic inspection of `main` (`55b15ee`) proves it is **both, cleanly separable into two layers**:

1. **Observability / Capability-Contract Bug (Class-Wide):** `connector.json` declares `capabilities.poll.enabled: true` at the **connector** level (`templates/connectors/gchat/connector.json`), whereas whether background polling can actually execute is determined at the **account × transport × configuration** level inside each driver's evaluator. Because `watcher.ListConfiguredPollTargets`, `RunPrecheck`, `InspectStatus`, and `kernel.EvaluatePipelineHealth` inspect only the manifest boolean, any enabled account whose transport has no poll route is misclassified as `UNSCHEDULED` (blaming the cron schedule for a transport limitation) or crashes with a `permanent` error. Simply omitting unsupported accounts via a `gchat`-only `if` statement hides the coverage gap and leaves every other driver broken in the exact same way.
2. **Connectivity Gap (Channel-Specific Follow-Up):** `internal/gchat` already implements interactive read paths for `cdp` (`ListSpaces`, `readThreadViaCDP`), `oauth`, and `gmail-bridge` (`pollGmailBridge`), but `evalBuiltinGChat` in `internal/connector/builtin_drivers.go` only dispatches `poll` for `mock` and `cli`. Wiring CDP/OAuth/Gmail-Bridge background polling into the connector driver is a separate connectivity milestone — and becomes trivial once the capability contract is data-driven.

---

## 2. Empirical Driver × Transport Audit (`main` @ `55b15ee`)

`internal/connector/manifest.go:226, 499-504` permits seven `account.transport_kind` values (`cli`, `direct_oauth`, `oauth`, `webhook`, `cdp`, `gmail-bridge`, `mock`) plus empty `""`, **without per-driver validation**. Auditing every driver against every transport reveals systemic divergence:

| Driver | `mock` (env/file) | `cli` | `direct_oauth` / `oauth` | `""` (empty) | `cdp` | `webhook` | `gmail-bridge` |
|---|---|---|---|---|---|---|---|
| **`gmail`** (`evalBuiltinGmail` / `loadGmailRawMessages`) | Supported (`mock`) | Supported (`cli`, desktop-scoped if CLI requires desktop) | REST if `HasUsableTokenFile`; **silently falls back to CLI if token missing/broken** | REST if token usable, else CLI | **Invalid — silently treated as CLI** | **Invalid — silently treated as CLI** | **Invalid — silently treated as CLI** |
| **`gchat`** (`evalBuiltinGChat`) | Supported (`mock`) | Supported only if `watch_spaces` (or `auto_discover_spaces`) configured; else `permanent` error | **No poll route** (`permanent` error) | **3 conflicting defaults** (see §3.3) | **No poll route** (`permanent` error); overridden if manifest sets `cli.path` | Send-only; **no poll route** (`permanent` error) | **No poll route** (`permanent` error) |
| **`jsonmap`** (`evalJSONMapConnector`, e.g. `github`) | Supported (`mock`) | Supported only if `transport.cli.verbs` resolves `poll`/view/`list`/`search`/`list_messages` | N/A (`cli`-only) | Inherits manifest `transport.kind` | N/A | N/A | N/A |
| **`gcalendar`** (`evalBuiltinGCalendar`) | Query-only (`poll.enabled: false`) | Query-only | Query-only | Query-only | N/A | N/A | N/A |
| **External `driver.command`** | Supported (`mock`) | Opaque subprocess (`hq-connector-protocol/v1`) | Opaque | Opaque | Opaque | Opaque | Opaque |

---

## 3. Seven Concrete Defects Identified in `main` (`55b15ee`)

### Defect F1 — Silent Gmail OAuth → CLI Fallback Masks Broken Pollable Accounts as `HEALTHY` (`DESKTOP_OFFLINE`)
In `internal/connector/builtin_drivers.go:1168` (`loadGmailRawMessages`) and `builtin_drivers.go:455-466` (`EffectiveRequiresDesktopSession`):
- When an account explicitly configures `transport_kind: "direct_oauth"` (or `"oauth"`) and its read token file is deleted or corrupt, `HasUsableTokenFile(vaultDir, accCfg.TokenRefs.Read)` returns `false`.
- `loadGmailRawMessages` silently falls through to the CLI path instead of failing cleanly, AND `EffectiveRequiresDesktopSession` flips to `true`.
- When the desktop app is closed, OBS-1 (`pipeline_health.go:659-665`) classifies the account as **`DESKTOP_OFFLINE` (`Healthy: true`, 0 breaches)**. A genuinely broken pollable account looks green.
- Conversely, configuring `gmail` with `transport_kind: "cdp"`, `"webhook"`, or `"gmail-bridge"` is accepted by `ParseInstanceStrict` (`manifest.go:502`) and silently executed as CLI.

### Defect F2 — No Shared Source of Truth Between Capability Predicates and Evaluators
Any predicate that re-checks `MockDir`, `accCfg.TransportKind`, and `Manifest.Transport.CLI.Path` outside the evaluator creates a second copy of routing logic that inevitably drifts. In fact, `evalBuiltinGChat` (`builtin_drivers.go:1694`) checks:
```go
if accCfg.TransportKind == "cli" || (rc.Manifest.Transport.CLI != nil && strings.TrimSpace(rc.Manifest.Transport.CLI.Path) != "")
```
A manifest-level `transport.cli.path` silently overrides an account's explicit `transport_kind: "cdp"` or `"webhook"`. Account-level transport must take precedence over manifest fallback.

### Defect F3 — Three Conflicting Empty-Transport Defaults for `gchat`
When `account.transport_kind == ""`:
1. `templates/connectors/gchat/connector.json` declares `transport.kind: "cli"`.
2. `internal/gchat/gchat.go:142-174` (`LoadRegistry`) defaults empty `transport_kind` to `"cli"` (or `"cdp"` for legacy personal configs).
3. `evalBuiltinGChat` only enters the CLI branch if `accCfg.TransportKind == "cli"` or `cli.path != ""`, returning `"gchat account has no configured poll transport"` when `transport_kind == ""` and `cli.path == ""`.

### Defect F4 — Silent Zero on Non-Poll `gchat` Ops (`inspect_thread`, `read_quarantined`, `brief`)
At `internal/connector/builtin_drivers.go:1803-1806`:
```go
if req.Op == "poll" {
    return ProtocolResponse{}, &ProtocolError{Code: "permanent", Message: "gchat account has no configured poll transport"}
}
return ProtocolResponse{ProtocolVersion: ProtocolVersionV1, OK: true}, nil
```
When `evalBuiltinGChat` receives `inspect_thread`, `read_quarantined`, or `brief` for an unroutable transport (`cdp`, `webhook`, `oauth`), it returns **`OK: true` with zero messages and `CounterpartyReplied: false`**. Callers such as `WaitingOn` reply corroboration and Morning Brief treat this as a valid "no new replies" response instead of an unsupported operation.

### Defect F5 — Missing Runtime `unsupported` Protocol Code for External Drivers
`hq-connector-protocol/v1` (`ProtocolError.Code`) currently recognizes `transient`, `rate_limited`, `auth_expired`, `permanent`, and `payload_too_large` (added in `98b5547`). An external `driver.command` connector whose configured account cannot be polled has no way to report "unsupported transport" without returning `permanent`, which sets `PausedConfigHash` and triggers a persistent OBS-1 `ERROR` breach.

### Defect F6 — Inconsistent Watcher, Stale State & Secondary Caller Semantics
1. **Stale state resurrection (`watcher.go:3119-3123`):** `InspectStatus` merges every key in persisted `st.Accounts` back into `knownTargets`. Even if an account is later reclassified as non-pollable, historical `LastStatus: "error:permanent"` and `PausedConfigHash` entries continue triggering `HasWarnings: true` in `hq watch status` (and `row.LastError` overrides `row.Detail` in `console.html:1232, 3663`).
2. **Account-resolution mismatch:** Ad-hoc account map lookups omit `resolveAccountInstance`'s `DefaultAccount` fallback, causing `hq watch precheck --connector=gchat` without an `instance.json` (`accts = ["default"]`) to behave inconsistently.
3. **Explicit `--account` honesty:** Skipping unsupported accounts only when `opts.AccountFilter == ""` leaves `hq watch precheck --connector=gchat --account=personal` executing and writing a `permanent` error.
4. **Unpatched secondary callers:** `watcher/desktop_piggyback.go:65`, `watcher/liveness.go:147` (`RunSilentZeroProbe`), `watcher/stage.go:1163` (`resolveQueryAccounts`), and `doctor/doctor.go:709` (`isWatchPrecheckSchedule`) all assume every listed target is poll-capable.
5. **Dual gchat registries:** `<vault>/private/gchat/accounts.json` and `<vault>/private/connectors/gchat/instance.json` can drift on the same alias's transport; `evalBuiltinGChat` reads only `instance.json`, while `hq gchat` reads `LoadRegistry` (which merges both).

### Defect F7 — Console UI Duplicate Alert Banners & Misleading Action Controls
1. **Duplicate OBS-4 banner (`console.html:668` + `needs_me.partial.html:15`):** Both `#pipeline-health-global-strip` and `#nm-pipeline-health-banner` carry `role="alert"` and render simultaneously when the `Needs Me` tab is active.
2. **Misleading Ops row controls (`console.html:1228-1234, 3654-3665`):** The `Connector Liveness (OBS-1)` table unconditionally renders `Last Successful Poll: never` and an active `Poll` button on every row, even for accounts that are non-pollable or statically misconfigured.

---

## 4. Key Architectural Trade-Offs Analyzed

### 4.1 Silent Omission vs. Explicit Non-Alerting Visibility (`NOT_POLLABLE`)
| Option | Behavior for `gchat:personal (cdp)` | Pros | Cons |
|---|---|---|---|
| **A. Silent Omission** | Filtered out of `ListConfiguredPollTargets` and `PipelineHealth.Connectors` | Zero UI changes; zero breaches | **Violates observability honesty:** hides a real inbound coverage gap; user reasonably assumes enabled `gchat:personal` is monitored; makes `hq watch status` look mysteriously empty for configured accounts. |
| **B. Explicit `NOT_POLLABLE` Row (Recommended)** | Appears once in `PipelineHealth.Connectors` and `hq watch status` with `Status: "NOT_POLLABLE"`, `Healthy: true`, `BreachCount: +0`, neutral badge, clear `Detail`, no `Poll` button | **Single-occurrence inventory invariant:** every enabled account on a poll-capable connector is honestly accounted for; zero false-positive alert fatigue; broken pollable accounts still fail loud as `MISCONFIGURED`. | Small additive update to OBS-1 status enum and Ops table row rendering. |

### 4.2 Static Misconfiguration (`MISCONFIGURED`) vs. Runtime Auth Failures (`AUTH_EXPIRED`)
A subtle trap is over-classifying runtime failures as static misconfiguration:
- **Static `MISCONFIGURED` (0-network, local check only):** Missing/unparseable OAuth token file on explicit `direct_oauth`/`oauth`, missing `watch_spaces` (with `auto_discover_spaces: false`) on `gchat` `cli`, or missing poll verb on `jsonmap`. These cannot be fixed by clicking `Poll now` (`Actionable: "view_ops"`).
- **Runtime `AUTH_EXPIRED` (existing flow preserved):** An OAuth token file that exists and parses cleanly but is revoked/expired upstream **must** still classify as `supported` statically so it reaches runtime, triggers `auth_expired`, and surfaces `AUTH_EXPIRED`.

### 4.3 Future Connectivity Path (Why Package Direction Matters)
`internal/gchat` imports `internal/connector` (for `NormalizedItem`, `MockDir`, etc.). Therefore `internal/connector` cannot import `internal/gchat` directly without creating an import cycle. The standard `agy-hq` pattern (used in `kernel.RegisteredDreamLivenessEvaluator` at `internal/kernel/pipeline_health.go:21`) is an acyclic registration hook (`connector.RegisterGChatPollRoute`) wired in `cmd/hq`. When Phase B later registers the `cdp` poll handler, `ResolvePollSupport` simply checks the registered handler table and flips `cdp` from `unsupported` to `supported` — requiring **zero** changes to `watcher`, `pipeline_health.go`, or `webui`.
