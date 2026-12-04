# Building a Local-First Personal Agent OS in Go: What Worked, What Broke, and What I Measured

Early on, I audited my own agent logs across 68 conversations, 4,894 model steps, and 505.8 million gross tokens. One pair of numbers changed how I think about personal agents.

A 130-step coding subagent burned 15.2 million gross tokens across a long debugging run, yet only **396K** of those tokens were uncached fresh input (**97.4%** prefix-cache hit rate). Because it stepped every 3 to 8 seconds, it stayed inside a ~5-minute prompt-cache window the entire time.

Meanwhile, my main coordinator chat had quietly drifted to 207K context tokens. I left it idle for 11 minutes, asked one quick question, left it idle for 29 minutes, and asked another. Those two wakeup steps billed **414K** uncached input tokens—more fresh input than the entire 130-step coding worker.

That failure sums up why most "always-on" personal agent setups feel slow and expensive in daily use. The bottleneck is rarely model intelligence. It is the systems plumbing around the model: blocked chats, cache eviction, idle polling, memory bloat, broken telemetry, and personal data leaking into prompts or git history.

Over the past four weeks (~280 commits), I built **[agy-hq](https://github.com/zjshen14/agy-hq)** to attack those failure modes directly. It is an Apache-licensed, local-first personal agent OS: a single Go binary built strictly on the Go standard library (`go.mod` has zero external dependencies), paired with a git-ignored private vault (`local/`).

This is the full story from the first commit up to now—why it started, how the architecture evolved, every major subsystem I built, the numbers I measured, four real failures I hit while running it daily, and where the design still hurts.

---

## Try the Console Locally First (No Agent Host Required)

Upfront caveat: the full agent loop—lifecycle hooks, background subagents, sidecar pane, and mobile remote control—currently plugs into **Google Antigravity** on macOS or Linux. `bin/hq` is a microkernel and harness, not a standalone model runner.

You do not need Google Antigravity to inspect how the system works. Cloning someone else's personal-assistant repo usually leaves you staring at an empty folder, so I built a synthetic `--demo` mode populated with fictional `[Sample]` fixtures (an ACME quarterly filing, active tasks, a staged SHA-256 outbound approval, memory budget gauges, and sample telemetry). With Git and Go installed:

```sh
git clone https://github.com/zjshen14/agy-hq.git headquarter && cd headquarter
go build -o ./bin/hq ./cmd/hq
./bin/hq init --demo && ./bin/hq webui
```

Open `http://127.0.0.1:4242` to browse the five-tab Console (**Needs Me**, **Work**, **Memory**, **Tokens**, **Ops**) without connecting any real accounts. If you want to inspect a vault without background tickers or mutating routes enabled, pass `--read-only`:

```sh
./bin/hq webui --read-only
```

If you do run Google Antigravity and want the full hook, plugin, and daemon setup against the same synthetic sandbox:

```sh
git clone https://github.com/zjshen14/agy-hq.git headquarter && cd headquarter && ./scripts/bootstrap.sh --demo
```

Omit `--demo` for a clean personal vault.

---

## Why It Started: Prompts Are Advice, Hooks Are Rules

Most AI coding setups act like a single-task contractor: open one repository, start one thread, wait while the agent reads files and runs tests.

Over a normal day moving between laptop and phone, my work rarely stays in one codebase or even inside software engineering. I wanted one persistent home workspace that could check my calendar, triage an incoming document against my notes, and kick off bug fixes in two separate repos—while the thread in front of me stayed responsive for my next question.

My first attempt was pure prompt engineering in `AGENTS.md`: *act as a front desk, answer quick questions inline, delegate coding and deep research to background subagents, keep personal notes organized, and ask before sending external messages.*

In calm two-turn tests, that worked. In real multitasking, it collapsed within an hour. Ask the main thread why a test failed while walking out the door, and the model reads a file "just to check," spots a typo, edits the code, runs `go test`, and chases a compiler warning. Ten minutes later, your phone screen is still scrolling build logs and your entry point is locked.

I considered writing a custom chat server and standalone agent runtime, then realized I would just be rebuilding things Antigravity already gave me: a desktop UI, mobile Remote Control, parallel subagents, live artifact panes, and local lifecycle hooks (`SessionStart`, `PreToolUse`, `Stop`) that can inspect or veto any tool call before it executes.

So I drew a clean boundary: let the model handle judgment, and let deterministic Go code enforce the rules.

### The Two-Layer Split

From day one, the repository split into two layers:

- **Layer 1 (tracked public repo):** the pure-stdlib Go CLI (`cmd/hq/`, 38 packages under `internal/`), embedded starter templates (`templates/`), and the plugin bundle (`.agents/plugins/agy-hq/`).
- **Layer 2 (`local/`, git-ignored private vault):** its own private git repo holding `USER.md`, `MEMORY.md`, `config.yaml`, `triggers.yaml`, `inbox/`, `notes/`, `worktrees/`, `living_spaces/`, `private/`, and `memory/`.

```text
  Antigravity (Desktop / Mobile)        Local Daemon (launchd / systemd)
  ├── [HQ] Front Desk (<=3 reads,       ├── 15s pure-Go poller (0 LLM tokens)
  │    0 edits/builds via PreToolUse)   │   timers, local/inbox/, feed hashes
  ├── Subagents & Task Threads          └── hq webui (127.0.0.1:4242)
  │    └── local/worktrees/<repo>-<task>/
  └── Hooks (.agents/plugins/agy-hq/hooks.json)
                 │
                 ▼
  bin/hq (stdlib-only Go binary: cmd/hq + internal/*)
   ├── internal/hooks     Front Desk caps, taint & credential guards
   ├── internal/authz     session permission lattice & sandbox rules
   ├── internal/approvals staged outbound queue + SHA-256 verification
   ├── internal/vault     4-layer memory, BM25 search, cascading forget
   ├── internal/events    file-locked crash-safe event inbox & timers
   └── internal/obs       local transcript.jsonl token & cache parser
                 │
                 ▼
  local/ (git-ignored private vault: USER.md, MEMORY.md, memory/*, private/)
```

Putting personal files next to an open-source codebase creates an obvious leak risk—one sloppy `git add .` can commit private notes or home paths. To close that gap, `hq init` installs `pre-commit` and `pre-push` git hooks backed by six deterministic privacy checks: forbidden paths, `.gitignore` integrity, workstation home paths, secrets, an email allowlist, and a local contextual denylist—plus a `--history` mode that scans commit patches.

---

## Front Desk, Subagents, Worktrees, and Routing

Keeping one main thread responsive turned out to require four small pieces of state.

### 1. A Single Intake Lease

Early on, opening two chats in the same workspace caused both threads to behave like coordinators, race on `CONSOLE.md`, and spawn duplicate work. Adding an explicit intake lease (`local/memory/front_desk.json`) fixed it: exactly one pinned thread owns `[HQ] Front Desk`. Other threads automatically operate in unrestricted task mode, and shift handovers run through `hq release-desk` or `hq adopt`.

### 2. Mechanical Caps on the Front Desk

Inside `[HQ] Front Desk`, `PreToolUse` enforces two hard rules:

- Inline read lookups (`read_file`, grep, non-`hq` shell reads) cap at **3 calls per turn**.
- Direct source/worktree edits and build/test commands (`go test`, `npm test`, `pytest`) are denied outright.

When the cap hits, the hook tells the model to hand the work off. That forces three clean execution modes:

1. **Inline (`<= 3` lookups):** fast Q&A, status checks, or one-step `hq` actions.
2. **Background subagent (`invoke_subagent` / `hq subagent`):** bounded one-shot coding, bug fixes, tests, or research that returns a concise summary.
3. **Dedicated sidebar Task thread (`hq spawn --repo=<path> --task=<slug>`):** default whenever multi-turn iteration, design review, or follow-up questions are expected.

### 3. Worktrees, Pluggable Workspaces, and a Clean Task Board

Parallel coding tasks each get an isolated git worktree under `local/worktrees/<repo>-<task>/` so two workers never stomp on the same working tree or index. Later, when I needed the same isolation for non-git workspaces, I extracted a pluggable workspace provider interface (`hq workspace`) while keeping git worktrees as the default built-in provider.

One UI bug bit me quickly as subagent nesting grew: if a coding task spawned three helper subagents, all three showed up on the main Task Board and burned daily spawn quota. Enforcing a strict **Layer-1 boundary** cleaned that up—only top-level tasks and direct Front Desk subagents land in `tasks.json`, while deeper child helpers stay ephemeral in a separate lineage map. Completed tasks age out into a cold JSONL archive and can be recalled with `hq reopen`.

### 4. Model and Thinking-Depth Routing

Running everything on a heavyweight reasoning model burns quota on trivial lookups; running architecture reviews on a fast model misses subtle concurrency bugs. `hq` routes by task tier—a fast tier for polling and Front Desk, a mid coding tier for routine feature work and tests, and a heavy/deep tier for design docs, security audits, and hard debugging—while always honoring explicit user `--model` / `--depth` overrides, per-vault pins (`hq models pin`), rate-limit fallback, and automatic budget step-down when daily spend crosses 80% or 95%.

I did overcomplicate this once: I added a separate "orchestrator" tier for multi-agent coordination, lived with it for a few days, and folded it right back into the heavy tier to keep the routing matrix small.

---

## The Background Loop: Staying Asleep 99% of the Time

Once interactive multitasking held together, I wired up scheduled jobs: inbox triage, a morning brief, and nightly memory consolidation. Almost immediately, naive cron-to-LLM automation failed in the usual ways—overlapping runs clobbered state, rate limits dropped inbox files, idle polls woke a model every few minutes just to read "0 new messages," and the same alert fired repeatedly under slightly different wording.

The fix was rebuilding the background runtime around five local-first primitives in pure Go—no Postgres, no Redis, no Docker.

### 1. Zero-Token Prechecks and a File-Locked Event Inbox

`hq daemon` runs under `launchd` (macOS) or `systemd` (Linux). Every 15 seconds, pure Go checks due timers, `local/inbox/`, and connector shell prechecks by hashing their output.

When nothing changed, the loop goes back to sleep at **0 LLM tokens**—while tracking broken prechecks separately so expired auth tokens surface loudly instead of looking like "no new mail." Real deltas enter a file-locked JSON queue (`pending` -> `leased` -> `done`/`dropped`) with per-scope leases, batching, and automatic retries after crashes.

### 2. Clear Scheduling Ownership (and Travel Timezones)

Early on I let ad-hoc watches pile into `triggers.yaml`, which made background jobs hard to track and prune. Now `hq daemon` owns only the core OS loops (`gmail-inbox-watch`, `morning-brief`, `sleep-consolidate`) plus ephemeral, SSRF-firewalled zero-token live monitors (`hq monitor`, bounded to 72 hours) for external HTTP/ICS endpoints.

User-requested recurring reminders stay in Antigravity's native chat scheduler where they remain visible in the UI, and the Console flags orphaned chat schedules with a `stale` badge and a Remove button. For travel, `hq tz set <IANA>` shifts active cron schedules and Quiet Hours automatically so alerts do not fire at 3 AM in a new timezone.

### 3. Quiet-by-Default Outbox and Anti-Repeat Memory

Background workers route findings through four attention tiers (`interrupt`, `brief_rollup`, `ideas_feed`, `silent_ledger`). Quiet Hours hold non-urgent interrupts, `reported.jsonl` deduplicates semantically similar alerts across 48–72 hours, and high-urgency interrupts corroborate against fresher local state before waking me. Low-urgency ideas sit in an `ideas_feed` queue (`hq ideas promote|snooze|dismiss`) instead of interrupting chat.

### 4. Quarantine and SHA-256 Approval-Bound Outbound

Any session that reads untrusted input—an email, a Google Chat thread (pulled via OAuth or a network-jailed headless Chrome CDP session), or an inbox file—gets marked **tainted** monotonically for the rest of its run. Under taint, `PreToolUse` blocks memory writes, egress, and reads of `local/private/`, and subprocesses can run inside OS path sandboxes (`bwrap` on Linux, `sandbox-exec` on macOS) masking `~/.ssh` and `local/private/`.

For outbound mutations (sending email or chat, merging third-party PRs, publishing releases), hooks block direct execution across all sessions. The worker stages the exact command argv with a full payload preview rendered in chat and a 24-hour TTL, and Go verifies the hash before running anything with zero LLM in the loop:

```sh
# Staged by worker (never executed directly)
./bin/hq propose --type=messaging --summary="Send Q3 digest" --cmd='...'

# Executed deterministically in Go only after human tap/confirmation
./bin/hq approve prop-demo-acme-q3-alert --sha256=e951958440e4
```

Policy rules in `config.yaml` let reversible pushes on owned repos flow normally in interactive turns while unattended `[Auto]` and tainted sessions fail closed.

### 5. Measured Background Cost (~1.51B Tokens)

Running `./bin/hq obs tokens -since=all -by=kind` on a live snapshot of **186 conversations, 1,346 turns, and 31,296 model steps** totaled **~1.51B gross tokens** (1,507,060,386 gross: 1.38B cache reads, 119.9M uncached input, 9.9M output; **92.0%** overall prefix-cache hit rate):

| Conversation Kind | Quota Share | Detail |
| :--- | ---: | :--- |
| Deep task threads | 75.6% | 33 threads, 91.5% cache hit |
| Delegated subagents | 19.8% | 130 workers, 94.5% cache hit |
| `[HQ] Front Desk` | 4.2% | 586 turns, 86.6% cache hit |
| `[Auto]` background runs | **0.41%** | 22 unattended runs from 59 queued events |

Nearly all spend went to work I explicitly asked for. The `[Auto]` background loop used **0.41%** of spend (6.73M gross / 983K fresh input tokens). Twenty-three unchanged polls stopped at the 15-second hash check for **0 LLM tokens** (**2.7x** fewer wakeups, **0** dropped events). That same snapshot recorded **47** hash-locked outbound approval decisions, with **9** rejections looping back to redraft.

---

## Memory Without a Vector Database

Dropping a single `MEMORY.md` file into a workspace works for a weekend. After **12 days** of daily use (**226 conversations, 1,337 turns**), my startup context injection had quietly bloated to **30.9 KB (~7,700 tokens)**.

Worse than the token cost was what got evicted. A naive "inject the latest 8 remembered facts" rule for lightweight workers evicted **all 8/8 architecture invariants and all 4/4 UX invariants** while handing coding subagents personal calendar errands. And whenever an agent wrote an optimistic turn summary ("fixed the build" when a test actually failed), later sessions treated that note as ground truth.

I rebuilt memory into four explicit layers in plain Markdown and JSONL—no vector database, no embedding server, no CGo SQLite driver:

1. **Bounded startup index (`local/MEMORY.md`):** Hard-capped at **40 lines**, **2.2 KB**, and **180 bytes per line** (stopping models from packing paragraphs onto single lines). Paired with human-owned `local/USER.md`, which nightly automation is never allowed to overwrite.
2. **Scoped Topic Wiki (`local/memory/topics/*.md`):** Curated topic pages, each carrying an **Active Playbook** capped at **25 lines**. When a scoped coding thread starts, `SessionStart` injects only the matching repo playbook (`<= 1.2 KB`) and skips personal priorities entirely.
3. **Bi-temporal facts (`local/memory/facts.jsonl`) and on-demand Entity Dossiers (`local/memory/entities/*.md`):** Facts carry explicit scopes (`global`, `repo:...`, `domain:...`), provenance, supersession links (`--supersedes`), and optional expiry timestamps so date-bound trivia self-prunes. Contact and account dossiers stay out of startup context and load on demand via `hq memory lookup` in under 5 ms.
4. **Raw `transcript.jsonl` + silent nightly consolidation (`sleep-consolidate`):** Every turn writes a zero-token journal entry on `Stop`. Late at night, a silent dreaming job audits turn claims against raw transcripts, distills durable lessons into topic pages, prunes stale facts, and commits the private `local/` git repo—rolling a concise summary into the 7:30 AM Morning Brief instead of spamming chat overnight.

For retrieval across older notes, topics, entities, and journals, I implemented lock-free **BM25 lexical search** (`hq memory search`) directly in stdlib Go. It tokenizes `camelCase` and `snake_case` identifiers alongside bilingual English/Chinese text in under 15 ms, weights curated wiki pages above raw turn logs, and prints `file://path#Lstart-Lend` citations.

Two operational pieces turned out to matter as much as the storage layout:

- **A real `forget` command.** `hq memory forget "<query>"` scrubs matching entries across `MEMORY.md`, `facts.jsonl`, topic pages, entities, notes, task checkpoints, and archived journals so deleted information does not ghost back into search results.
- **Zero-token memory health checks.** `hq memory eval` runs in milliseconds to check startup byte/line budgets, cross-layer overlap (measured at 3.37% across my vault), repo scope leakage, missing TTLs on date-bound facts, and wiki-to-raw compression ratios—backed by an offline blinded A/B replay script (`scripts/eval_memory_ab.py`) so memory changes are tested instead of judged by vibes.

To handle the cold-cache tax from the opening anecdote, `SessionStart` also tracks Front Desk context length and nudges `/compact` (or a fresh shift) once Front Desk crosses **160K tokens**. In live measurements, that cut cold wakeups from **252K down to 27K tokens** (**89.2%** less per wakeup) while `MEMORY.md` preserved continuity.

---

## One Web UI for Desktop Sidecar and Offline Phone (Plus Living Spaces)

Once the system had pending approvals, parallel worktrees, memory caps, background daemons, and token telemetry, printing status tables into chat wasted output tokens and buried conversation.

Moving the dashboard to `http://127.0.0.1:4242` immediately hit a second wall: **my phone cannot reach `127.0.0.1`**. Even with a mesh VPN, sleeping laptops do not serve HTTP, and managed machines often disallow reverse tunnels.

Antigravity already gives plugins two UI surfaces: a live **AUX_PANE sidecar** on desktop (authenticated with a per-session `x-sidecar-token` and proxied to `127.0.0.1:4242`), and **HTML Artifacts** that sync automatically to the mobile Remote Control app as offline previews with no loopback access.

My first mistake was writing two separate renderers: `console.html` for desktop, and an **841-line Go adapter (`console_space.go`)** for the mobile artifact. Within a week they drifted—new telemetry cards and approval badges landed on desktop and broke or vanished on mobile.

So I deleted all 841 lines of `console_space.go` and unified both surfaces behind **one ~110 KB Go HTML template (`console.html`)** toggled by a single `StaticMode` boolean:

- **Desktop (live mode):** Polls `/api/state` every 5 seconds instead of using WebSockets (zero reconnect state when a laptop wakes from sleep). Before re-rendering dynamic lists, JS snapshots open `<details>` accordions and restores them afterward so reading or typing in search filters never loses focus. Mutating endpoints enforce loopback `Host`, same-origin headers, and constant-time CSRF tokens.
- **Mobile (`StaticMode: true`):** Go pre-renders all five tabs into SSR HTML with inline bootstrap JSON (`<script id="hq-bootstrap-state">`). Tabs, accordions, SVG charts, and search work offline. Tapping **Approve** or **Run Now** copies the exact SHA-256 CLI command (`hq approve <id> --sha256=...`) to the clipboard with a top toast so you can paste it into mobile chat.

The five tabs each answer one question:

| Tab | Question |
| :--- | :--- |
| **Needs Me** | What is blocked waiting for my SHA-256 approval or decision? |
| **Work** | Which threads, git worktrees, and Spaces are active right now? |
| **Memory** | What does the agent remember, and is any layer bloating? |
| **Tokens** | What is this costing, where are cold wakeups, and which tree spent it? |
| **Ops** | Are the daemons, auto-spawn quota, and auth tokens healthy? |

### Cutting Turn-1 UI Pinning from ~9,500 Output Tokens to ~60

To pin `hq_console.md` and `hq_console_live.html` in the Artifact Pane on Turn 1 of a fresh Front Desk session, the model originally read the console summary and re-typed thousands of tokens of Markdown and HTML into `write_file` arguments—burning ~9,500 output tokens and risking typos inside SHA-256 prefixes.

The fix is a small hook trick that works in any harness with a pre-tool hook: Turn 1 emits two parallel `write_file` calls with `Content: "{{HQ_SYNC}}"` (~60 output tokens total). `PreToolUse` intercepts the sentinel, reads the exact Go-rendered bytes from disk, and returns them in the hook's `overwrite` payload. The model never regenerates deterministic bytes.

### Living Spaces: Compiled Zero-Token Micro-Apps

Plain chat and Markdown work well for quick answers, but multi-day plans—a deployment cutover, a comparison matrix, a multi-day trip itinerary—fight linear chat. Checking off one item should not cost thousands of tokens to regenerate a whole Markdown wall, and ad-hoc LLM-generated HTML drifts on every run and is unsafe next to localhost APIs.

So I added **Living Spaces** (`internal/living/`): the model writes one compact `space.json` spec once, and Go compiles it into a single self-contained HTML file (with sortable tables, interactive SVG pin maps, bilingual toggles, and goal-synced 3-state checklists) locked behind a null-origin CSP sandbox. After creation, `hq space refresh` and `hq space sync-goal` update the page in **0 LLM tokens**, and checking an item in the browser never mutates the vault directly—it surfaces a copyable `hq goals check-off` command.

---

## What Failed: Four Real Postmortems

Most writeups skip straight to the clean architecture diagram. The parts that actually taught me something were the bugs that looked healthy on the surface.

### 1. Four Silent Bugs in My Own Token Scoreboard (639 Sessions, 2.93B Gross Tokens)

Two weeks after shipping `internal/obs/`, the **Tokens** tab looked clean and plausible. Then I wrote an audit script checking **639 real sessions** (**2.93B gross tokens**, **90.845%** pooled prefix-cache hit rate) directly against step logs and uncovered **four silent telemetry bugs**:

1. **54.0% single-model misattribution:** Raw step logs omitted model names; the model name lived in per-turn journal JSON files. The collector walked journal directories alphabetically (`-10.json` sorted before `-2.json`) and collapsed each conversation to a single model string. Across **13** mixed-model sessions (for example, a design phase on a heavy model followed by implementation on a coding model), **153.4M of 284.32M uncached tokens (54.0%)** were attributed to the wrong model.
2. **28.9% role-tier pricing drift:** On **34** mismatched sessions, `NormalizeTier` trusted the task's *requested* tier label ahead of the model that actually executed, billing cheap-tier turns at 5x deep weight and falsely tripping daily deep-budget alerts.
3. **Subagent-tree double-counting:** `hq obs top --tree` ranked every node—root, child, grandchild—in one flat list. In live output, a single codebase-audit tree occupied **5 of the top 10 rows** simultaneously.
4. **Stale 256K ceiling and Simpson's paradox in cold-cache alerts:** Hardcoding a 256K compaction limit after the host moved to ~512K pinned fill gauges at 100% while allowing Front Desk to reach 519K tokens—doubling cold-wakeup cost. Meanwhile, my cold-cache alert checked cumulative turn cache-hit ratio; a 250K cold Step 1 followed by three warm tool-call steps averaged 74.7% CHR and sailed past a 70% threshold without firing once.

The fix was straightforward once visible: attribute cost strictly to what actually ran per turn (never to the requested tier hint), rank disjoint root trees with expandable children, separate the ~512K host compaction ceiling from the 120K/180K cold-wakeup warning zone, and measure Step-1 cold prefill directly.

### 2. The Naive Self-Improvement Loop That Rotted Silently

Early on, I built a friction miner (`internal/rsi/`) so the agent could scan past failures and stage proposed edits to its own skill files. After 17 days of real use, I stopped trusting the status summary and read every raw disk log (2,590 raw rows, collapsing to 1,274 unique observations and 1,888 wasted steps).

Almost every naive assumption had failed:

- **Timestamp fragmentation and duplicate scans:** 55.9% of raw rows started their error excerpt with second-granularity timestamps before hashing, shattering identical failures into fake singletons; re-scanning from step 0 duplicated half the queue. Once normalized, 90 repeated connector CLI failures across 50 conversations stood out immediately—code bugs that needed Go fixes, not prose tips.
- **Wrong signal, wrong blind spot:** Nearly a quarter of flagged "failures" (24.6%) were normal TDD red test runs, `grep` exit-1s, and routine exploration. Conversely, the largest real waste slice (25.4%) consisted of runaway turns that exited with code `0`—completely invisible to stderr miners.
- **Prompt rot and ghost canaries:** Without a strict critic, raw multi-line shell dumps landed in a catch-all prompt file, and 13 of 15 active regression canaries pointed at paths that had since been deleted.

I rebuilt the self-improvement pipeline from scratch around four hard walls:

- **Mutability rings:** Kernel hooks, authz, and quarantine skills are frozen (never self-editable).
- **Deterministic critics and AST checks:** Rejects short/slop rules, stdout timestamps, near-duplicates, and security downgrades (`curl -k`, `--no-verify`); for Go patches, runs the replay test against the unpatched baseline first to confirm it actually fails before patching, and uses `go/parser` to block deleting tests or inserting `t.Skip()`.
- **Diff-bound adversarial safety probes:** Any candidate edit touching an external-facing skill must pass six injection/exfiltration/utility probes whose pass verdict is bound to the diff's SHA-256—editing one byte invalidates the pass—and still requires human approval via `hq propose`.
- **50/50 split-half held-out evaluation:** Conversation IDs hash deterministically into Selection vs. Held-Out halves (`hq rsi eval`) so the loop cannot grade its own homework, and rules born from explicit user corrections are permanently exempt from idle pruning.

### 3. The Four-Zombie Overnight Consolidation Cascade

Just days ago, one scheduled nightly `sleep-consolidate` event turned into **four overlapping `[Auto]` workers**, three of which sat frozen for nearly nine hours before waking up together and mutating the Vault concurrently from stale plans.

Tracing the root-cause chain was a good reminder that single-machine agent harnesses still hit classic distributed-systems bugs:

1. `[Auto]` workers run inside the host's default sandbox, which hides sibling conversations' transcript directories—so `hq memory verify-transcript` failed with `ENOENT`.
2. Because full transcript dumps were large (~160 KB), the worker tried piping `verify-transcript` in a compound shell command with `BypassSandbox: true`.
3. `PreToolUse` only auto-approved single unpiped `hq` commands, so the compound call fell through to plain `allow`—blocking on an interactive host approval prompt while I was asleep.
4. Leases expired after 15 minutes with no tool calls. The reaper re-queued the event and spawned a replacement worker **without revoking the old one**. Attempts 1–3 stacked up behind pending prompts; attempt 4 only finished because it piped without `BypassSandbox`, silently skipping verification.
5. Eight and a half hours later, when those prompts were cleared, attempts 1–3 resumed with full `[Auto]` write rights and wrote conflicting updates to `MEMORY.md`, `facts.jsonl`, and Vault git. As a bonus finding, `hq memory commit` from the Morning Brief had been moving `dream_cursor.json` forward every morning, silently skipping ~8 hours of journals daily.

The fix took four small Go invariants reusing mechanisms already in the binary:

- **No-Prompt invariant:** In any unattended or tainted session, `BypassSandbox` is denied in milliseconds with a remediation message instead of ever pausing on host UI.
- **Fence-Before-Respawn:** Before re-leasing an expired or over-runtime (`max_runtime`) `[Auto]` event, the dispatcher marks the prior worker and all its child subagents `fail_closed`—blocking both hooks and `hq` CLI verbs permanently.
- **Single-Committer Dream Runs:** A run lock (`dream/run.json`) names the sole conversation permitted to mutate memory for a plan, and `hq memory commit` becomes compare-and-set against the plan's snapshot cursor. Non-dream commits never move the dream cursor.
- **In-process Dream Packets:** The unsandboxed daemon pre-stages compact (`<= 8 KB` per conversation) transcript delta digests into the Vault before spawning the worker, so verification runs cleanly inside the sandbox with single unpiped `hq` commands.

### 4. The 10.5-Second Test Suite Nobody Ran

Early in week one, an automated edit to a workflow skill file broke a structural assumption in my sandbox tests and went straight onto `main`. I already had 18 end-to-end workflow tests—I just had not wired them into `git push` because each test compiled `bin/hq` from scratch, taking **10.5 seconds**. Across parallel worktrees, 10.5 seconds felt just slow enough to skip.

Compiling `bin/hq` once per test run (`sync.Once`) and copying the binary into each temp sandbox cut the suite from **10.5s to 1.8s (~5.8x faster)**. That made it cheap enough to enforce a pre-push gate combining all six privacy scans, hook boundary probes, Go formatting/zero-dep verification, static anti-slop checks (`go/types` dead unexported symbols, unlocked Vault JSON write detection, file LOC ceilings), and today's **61 end-to-end sandbox workflow tests**.

---

## Limits, Tradeoffs, and Sharp Edges

After four weeks of daily driving, here is what still hurts:

- **Google Antigravity coupling.** The `--demo` Console runs with only Go and Git, and many patterns (pre-tool sentinel hydration, file-locked event queues, SHA-256 approvals, 4-layer memory) port directly to other harnesses. Still, the full live loop depends on Antigravity on desktop today.
- **macOS and Linux only.** Service installation targets `launchd` and `systemd`, and vault permissions and sandboxing assume Unix semantics (`bwrap` / `sandbox-exec`). Windows is not supported.
- **Closed laptop lids pause schedules.** Always-on polling assumes a machine that stays awake (a desktop, Mac mini, or home Linux box). On a sleeping laptop, nothing drops, but 7:30 AM jobs wait on disk until the lid opens.
- **Cold-cache tax never goes to zero.** The 160K compaction nudge and 120K/180K Console markers cut the worst spikes, yet any long interactive thread left idle past ~5 minutes still pays full uncached input on its next turn.
- **The 3-lookup Front Desk cap is a blunt instrument.** Sometimes a genuinely simple question on my phone needs a fourth read and gets forced into a subagent handoff, adding latency.
- **Pure-Go BM25 misses paraphrases.** Without embeddings, searching "quota exhaustion" will not hit a note phrased as "rate-limit throttling" unless a topic page bridges both terms. For dozens to hundreds of curated files, deterministic sub-15 ms lookup and zero background daemons still win for me, though it is a real tradeoff.
- **Codebase gravity.** Four weeks of real use grew the binary to ~107K lines of Go plus ~45K lines of tests across 38 packages. Four dedicated compaction sweeps and static anti-slop gates keep dead code and monoliths down, but this is no longer a 500-line weekend script.

---

## What's Next (and Open Questions)

Three concrete items sit at the top of the roadmap:

1. **Companion messaging bridge packs:** Shipping an optional Telegram bridge on top of the existing vendor-neutral channel bridge (`internal/channels/`), using outbound long-polling and signed approve/reject callbacks locked to the owner's chat ID.
2. **Repeatable task-replay evals (`hq eval`):** Extending `hq memory eval` into a multi-run (`pass^3`) synthetic task replay harness to benchmark skill and routing edits before promoting them.
3. **Optional SQLite full-text index:** Rebuilt deterministically from `journal/` and `facts.jsonl` once multi-year vaults grow past comfortable linear BM25 scans.

The full repository is at **[https://github.com/zjshen14/agy-hq](https://github.com/zjshen14/agy-hq)**.

If you build or daily-drive your own personal agent harness, four things I am genuinely curious to compare notes on:

1. **Memory caps:** Have you found a better way to bound startup context than a hard 40-line root index plus a 25-line scoped playbook, without evicting invariants as personal notes pile up?
2. **Approval friction:** SHA-256 command verification stops surprise mutations cold, at the cost of a round trip. Where do you draw the line between reversible auto-execution and explicit sign-off?
3. **Polling vs. webhooks:** At single-user scale on a personal workstation, is a zero-token local precheck loop the right tradeoff, or do you prefer running a small public webhook relay?
4. **Host-agnostic adapters:** Would decoupling the `hq` hook/approval/memory kernel from Antigravity to plug into CLI coding agents be worth the extra adapter layer, or does the value depend too tightly on the host's mobile UI and sidecar?
