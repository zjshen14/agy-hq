# Building a Local-First Personal Agent Harness in Go: What Worked, What Broke, and What I Measured

In my first week auditing local agent logs (68 conversations, 4,894 model steps, 505.8 million gross tokens), one pair of numbers changed how I think about personal agents.

A 130-step coding subagent burned 15.2 million gross tokens across a long debugging run, yet only **396K** of those tokens were uncached fresh input (**97.4%** prefix-cache hit rate). Because it stepped every 3 to 8 seconds, it stayed inside a ~5-minute prompt-cache window the entire time.

Meanwhile, my main coordinator chat had quietly drifted to ~207K context tokens. I left it idle for 11 minutes, asked one quick question, left it idle for 29 minutes, and asked another. Those two wakeup steps billed **~414K** uncached input tokens combined—more fresh input than the entire 130-step coding worker.

That failure sums up why most "always-on" personal agent setups feel sluggish and expensive in daily use. The bottleneck is rarely model intelligence. It is the systems plumbing around the model: blocked chats, cache eviction, idle polling, memory bloat, broken telemetry, and personal data leaking into prompts or git history.

Over the past four weeks (~280 commits), I built **[agy-hq](https://github.com/zjshen14/agy-hq)** to attack those failure modes directly. It is an Apache-licensed, local-first control plane and harness: a single Go binary built strictly on the Go standard library (`go.mod` has zero external dependencies), paired with a git-ignored private vault (`local/`).

I built it around **Google Antigravity** (an agentic desktop IDE with mobile remote control and `SessionStart`/`PreToolUse`/`Stop` lifecycle hooks, similar in hook surface to Claude Code), and I dogfooded `agy-hq`'s own worktree coding agents to write most of it. The live loop plugs into Antigravity, though the core patterns—hook-enforced caps, file-locked event queues, SHA-256 outbound approvals, and bounded layered memory—port to any hookable agent harness.

### Try the Console Locally First (No Agent Host Required)

`bin/hq` is a harness and local dashboard, not a standalone model runner. You do not need Google Antigravity to inspect how the control plane works: with Git and Go on macOS or Linux, `--demo` populates a synthetic `[Sample]` vault (fictional ACME filing, tasks, staged SHA-256 approval, memory gauges) and opens the five-tab Console at `http://127.0.0.1:4242`:

```sh
git clone https://github.com/zjshen14/agy-hq.git headquarter && cd headquarter
go build -o ./bin/hq ./cmd/hq
./bin/hq init --demo && ./bin/hq webui
```

*(Read-only inspection and full Antigravity bootstrap flags are at the bottom.)*

---

## Why It Started: Prompts Are Advice, Hooks Are Rules

Most AI coding tools behave like a single-task contractor: open one repo, start one thread, and wait while the agent reads files and runs tests.

Over a normal day moving between laptop and phone, my tasks rarely stay inside one repository or even inside software engineering. I wanted one persistent home workspace that could check my calendar, triage an incoming document against my notes, and kick off bug fixes in two separate repos—while the thread in front of me stayed responsive for my next question.

My first attempt was pure prompt rules in `AGENTS.md`: *act as a front desk, answer quick questions inline, delegate coding and deep research to background subagents, keep personal notes organized, and ask before sending external messages.*

In calm two-turn tests, that worked. In real multitasking, it collapsed within an hour. Ask the main thread why a test failed while walking out the door, and the model reads a file "just to check," spots a typo, edits the code, runs `go test`, and chases a compiler warning. Ten minutes later, your phone screen is still scrolling build logs and your entry point is locked.

Instead of building a custom chat server and standalone agent runtime, I kept Antigravity for its UI, mobile remote control, subagents, and lifecycle hooks, and wrote a small stdlib-only Go binary (`bin/hq`) to enforce boundaries mechanically. The model handles judgment; deterministic Go enforces the rules.

### The Two-Layer Vault Split

From day one, the repo split into two layers: the tracked public engine (`cmd/hq/`, 38 packages under `internal/`, embedded `templates/`, and `.agents/plugins/agy-hq/`) and a git-ignored private vault (`local/`, its own private git repo) holding personal memory, notes, active worktrees, and credentials.

```text
  Antigravity (Desktop / Mobile)        Local Daemon (launchd / systemd)
  ├── [HQ] Front Desk (<=3 reads,       ├── 15s Go poller (0 LLM tokens idle)
  │    0 edits/builds via PreToolUse)   │   timers, local/inbox/, feed hashes
  ├── Subagents & Task Threads          └── hq webui (127.0.0.1:4242)
  │    └── local/worktrees/<repo>-<task>/
  └── Hooks (.agents/plugins/agy-hq/hooks.json)
                 │
                 ▼
  bin/hq (stdlib-only Go control plane: cmd/hq + internal/*)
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

Keeping personal files next to an open-source codebase creates an obvious leak risk—one sloppy `git add .` can commit private notes or home paths. Early in week one, an automated skill edit also slipped onto `main` because my initial 18 sandbox tests recompiled `bin/hq` per test (10.5 seconds total), just slow enough to skip.

Sharing one compiled binary via `sync.Once` cut those 18 tests to **1.8 seconds (~5.8x faster)**. That made it cheap enough to wire a strict `pre-commit` / `pre-push` gate: six privacy checks (including git-history scanning and a local denylist), hook boundary probes, static anti-slop checks (`go/types` dead unexported symbols, unlocked vault-file writes, file LOC ceilings), and today's **61 end-to-end sandbox workflow tests**.

---

## Keeping One Thread Responsive: Leases, Caps, and Worktrees

Making one main chat stay responsive required four mechanical pieces.

### Enforcing a Non-Blocking Front Desk

Early on, opening two chats in the same workspace caused both threads to act as coordinators, race on the shared Markdown dashboard (`hq_console.md`), and spawn duplicate work. Adding an explicit intake lease (`local/memory/front_desk.json`) fixed it: exactly one pinned thread owns `[HQ] Front Desk`, rotating cleanly to a fresh thread via `hq release-desk` or `hq adopt`. Other threads run in unrestricted task mode.

Inside `[HQ] Front Desk`, `PreToolUse` enforces two hard rules: inline read lookups (`read_file`, grep, non-`hq` shell reads) cap at **3 calls per turn**, and direct source edits or test commands (`go test`, `npm test`, `pytest`) are denied outright. When the cap triggers, the hook instructs the model to hand off, forcing three clean execution paths:

1. **Inline (`<= 3` lookups):** fast Q&A, status checks, or one-step `hq` actions.
2. **Background subagent (`invoke_subagent` / `hq subagent`):** bounded one-shot coding, bug fixes, tests, or research that returns a concise takeaway.
3. **Dedicated sidebar Task thread (`hq spawn --repo=<path> --task=<slug>`):** default whenever multi-turn iteration, design review, or follow-up discussion is expected.

Task routing also picks model and thinking-depth tiers—fast for polling and Front Desk, mid for routine coding/tests, heavy for design docs, security audits, and hard debugging—while honoring explicit `--model`/`--depth` overrides, per-vault pins (`hq models pin`), rate-limit fallback, and automatic budget step-down at 80% and 95% daily spend.

### Worktrees and a Depth-1 Task Board

Parallel coding tasks each get an isolated git worktree under `local/worktrees/<repo>-<task>/` so concurrent workers never stomp on the same working tree or index.

One UI bug hit quickly once subagent nesting started: if a coding task spawned three helper subagents, all three flooded the main Task Board and burned daily spawn quota. Enforcing a **depth-1 task boundary** cleaned that up—only top-level tasks and direct Front Desk subagents land in `tasks.json`, while deeper child helpers stay ephemeral in a separate lineage map.

### Closing the Cold-Cache Loop (252K -> 27K Tokens)

To address the cold-cache tax from the opening anecdote, `SessionStart` tracks Front Desk context length and nudges context summarization (`/compact`) or rotating to a fresh thread once Front Desk crosses **160K tokens** (with the Console showing softer warning/critical cold-wakeup markers at 120K and 180K). On a live Front Desk thread where a morning wakeup after a 285-minute idle gap had billed **252,166** uncached input tokens, compaction immediately dropped the next cold-start prompt to **27,244 tokens** (**89.2%** less), while `local/MEMORY.md` preserved continuity across the reset.

---

## The Background Loop: Staying Asleep 99% of the Time

Once interactive multitasking held together, I wired up scheduled jobs: inbox triage, a morning brief, and nightly memory consolidation. Naive cron-to-LLM setups immediately broke in predictable ways—overlapping triggers clobbered files, rate limits dropped inbox items, idle polls woke models just to read "0 new messages," and the same alert fired repeatedly under different phrasing.

I rebuilt the background loop in pure Go without Postgres, Redis, or Docker:

- **15-second daemon loop, 0-token prechecks, and a file-locked Event Inbox.** `hq daemon` runs under `launchd` (macOS) or `systemd` (Linux). Every 15 seconds, Go checks due timers, `local/inbox/`, and scheduled connector prechecks. Before waking a model, connector prechecks hash shell output; unchanged feeds go straight back to sleep at **0 LLM tokens**, while failing prechecks track errors separately so expired auth tokens surface loudly instead of looking like "no new mail." Real deltas land in a file-locked JSON queue (`pending` -> `leased` -> `done`/`dropped`) with per-scope leases, event batching, and crash retries.
- **Clear scheduling ownership.** Early on I let ad-hoc watches pile into `triggers.yaml`, where they were hard to see and prune. Now `hq daemon` owns only the three core OS loops (`gmail-inbox-watch`, `morning-brief`, `sleep-consolidate`) plus bounded ephemeral HTTP/ICS monitors (`hq monitor`), while user-requested recurring reminders stay in Antigravity's native chat scheduler where they remain visible in the UI.
- **Quiet-by-default Outbox and anti-repeat memory.** Daemon-spawned unattended runs (`[Auto]`) route findings across four attention tiers (`interrupt`, `brief_rollup`, `ideas_feed`, `silent_ledger`). Quiet Hours hold non-urgent pings, `reported.jsonl` deduplicates semantically similar alerts across 48–72 hours, and urgent alerts corroborate against fresher local state before waking me.

### Measured Background Cost (Week 2 Snapshot: ~1.51B Gross Tokens)

Running `./bin/hq obs tokens -since=all -by=kind` across a week-2 snapshot of **186 conversations, 1,346 transcript turns, and 31,296 model steps** totaled **~1.51B gross tokens** (1,507,060,386 gross: 1.38B cache reads, 119.9M uncached input, 9.9M output; **92.0%** overall prefix-cache hit rate). Quota Share below is measured in model-weighted quota units (1x fast tier, 5x deep tier—not raw token share or USD):

| Conversation Kind | Quota Share | Detail |
| :--- | ---: | :--- |
| Deep task threads | 75.6% | 33 threads, 91.5% cache hit |
| Delegated subagents | 19.8% | 130 workers, 94.5% cache hit |
| `[HQ] Front Desk` | 4.2% | 1 thread, 586 turns, 86.6% cache hit |
| `[Auto]` background runs | **0.41%** | 22 unattended runs from 59 queued events |

Nearly all spend went to work I explicitly asked for. All 22 `[Auto]` background runs combined used **0.41%** of weighted quota (6.73M gross / 983K fresh input tokens). Twenty-three unchanged scheduled connector prechecks stopped at the hash check for **0 LLM tokens**, and batching 59 incoming events into 22 runs cut wakeups **2.7x** with **0** dropped events. *(Note: this week-2 snapshot was collected before the week-3 telemetry audit described in Postmortem #1; those attribution bugs affected multi-phase interactive threads that switched models mid-conversation, not single-model `[Auto]` runs.)*

---

## Taint Tracking and SHA-256 Outbound Approvals

Reading untrusted external input in the same runtime that holds your notes and credentials is the core safety problem for a personal agent. `agy-hq` separates untrusted reads from irreversible actions across two distinct layers:

1. **Hook policy + OS path sandboxing:** Any session that reads untrusted input—an email, a chat thread, or an inbox drop—gets marked **tainted** permanently for the rest of its run. Under taint, `PreToolUse` blocks memory reads/writes, outbound CLI calls, and reads of `local/private/`. Because shell-command regexes alone are easy to bypass if a worker runs arbitrary code, `hq exec-sandboxed` wraps subprocesses in OS path sandboxes (`bwrap` on Linux, `sandbox-exec` on macOS) that mask `~/.ssh` and `local/private/`.
2. **Hash-locked outbound execution:** Across all sessions, hooks block direct outbound mutations (sending email or chat, merging third-party PRs, publishing releases). Instead, the worker stages the exact command—or an explicit `argv` array plus hashed payload—with a full preview rendered in chat and a 24-hour TTL. Tapping Approve verifies the SHA-256 prefix in Go and executes deterministically with **0 LLM tokens** in the loop:

```sh
# Staged by worker (direct outbound send is blocked by PreToolUse)
./bin/hq propose --type=messaging --summary="Send Q3 digest" --cmd='...'

# Verified and executed in Go only after human confirmation
./bin/hq approve prop-demo-acme-q3-alert --sha256=e951958440e4
```

This threat model guards against prompt-injected or mistaken agent actions, not a compromised local Unix user. Policy rules in `config.yaml` let reversible pushes on owned repos flow normally during interactive turns while unattended `[Auto]` and tainted sessions fail closed. In the week-2 snapshot, **47** hash-locked proposals went through this flow, with **9** rejections looping feedback straight back into the queue to redraft.

---

## Memory Without a Vector Database

Dropping one `MEMORY.md` file into a folder works for a weekend. After **12 days** of daily use (**226 conversations, 1,337 turn-journal files**), my startup context injection had bloated to **30.9 KB (~7,700 tokens)**.

Worse than the token cost was what got evicted. A naive "inject the latest 8 remembered facts" rule for lightweight workers evicted **all 8/8 architecture invariants and all 4/4 UX invariants** while handing coding subagents personal calendar errands. And whenever an agent wrote an optimistic turn summary ("fixed the build" when a hidden test failed), later sessions treated that note as ground truth.

I rebuilt memory into four explicit layers in plain Markdown and JSONL—no vector database, no embedding server, no CGo driver:

1. **Bounded startup index (`local/MEMORY.md`):** Hard-capped at **40 lines**, **2.2 KB**, and **180 bytes per line** (so models cannot smuggle paragraphs onto single lines). Paired with human-owned `local/USER.md`, which nightly automation never rewrites.
2. **Scoped Topic Wiki (`local/memory/topics/*.md`):** Curated topic pages, each carrying an **Active Playbook** capped at **25 lines**. A scoped coding thread loads only its matching repo playbook (`<= 1.2 KB`) and skips personal priorities entirely.
3. **Temporal facts (`local/memory/facts.jsonl`) and on-demand Entity Dossiers (`local/memory/entities/*.md`):** Facts carry explicit scopes (`global`, `repo:...`, `domain:...`), provenance, `valid_from`/`valid_to`, supersession links (`--supersedes`), and optional expiry timestamps so date-bound trivia self-prunes. Contact dossiers load only on demand via `hq memory lookup` (<5 ms across a personal vault of dozens of files).
4. **Raw `transcript.jsonl` + silent nightly consolidation (`sleep-consolidate`):** Every turn writes a deterministic journal entry on `Stop`. Late at night, a silent consolidation run audits turn claims against raw transcripts, distills durable lessons into topic pages, prunes stale facts, and commits the private `local/` git repo—rolling a concise summary into the 7:30 AM Morning Brief instead of messaging chat overnight.

For retrieval across older notes, topics, entities, and ~1,300+ turn journals, I built daemonless, direct-scan **BM25 lexical search** (`hq memory search`) in stdlib Go. It handles `camelCase`/`snake_case` code identifiers alongside CJK + English tokenization in under 15 ms, weights curated wiki pages above raw logs, and prints `file://path#Lstart-Lend` citations.

Two operational commands mattered as much as the storage layout: `hq memory forget "<query>"` scrubs matching lines across every layer (facts, `MEMORY.md`, topics, entities, notes, checkpoints, and archived journals) so deleted data does not ghost back into search; and `hq memory eval` runs fast deterministic checks on startup byte/line budgets, repo scope leakage, missing expiry timestamps, and wiki-to-raw compression—paired with an offline blinded A/B replay script (`scripts/eval_memory_ab.py`) that tests whether memory changes actually improve recall on historical prompts.

---

## One HTML Console for Desktop and Offline Mobile

Once the harness tracked pending approvals, parallel worktrees, memory caps, background daemons, and token telemetry, dumping status tables into chat burned output tokens and buried conversation.

Moving the dashboard to `http://127.0.0.1:4242` immediately hit a second wall: **my phone cannot reach `127.0.0.1`**. Sleeping laptops do not serve HTTP even over a mesh VPN, and managed machines often forbid reverse tunnels.

Antigravity gives plugins two UI surfaces: an embedded desktop sidecar pane proxied to `127.0.0.1:4242`, and standalone HTML Artifacts synced automatically to the mobile remote control app as offline previews with no loopback access.

My first mistake was writing two renderers: `console.html` for desktop, and an **841-line Go adapter (`console_space.go`)** for the mobile artifact. Within a week they drifted—new telemetry cards and approval badges landed on desktop and vanished on mobile.

So I deleted all 841 lines of `console_space.go` and unified both surfaces behind **one ~110 KB Go HTML template (`console.html`)** toggled by a single `StaticMode` boolean, covering five tabs (**Needs Me**, **Work**, **Memory**, **Tokens**, **Ops**).

On desktop, it polls `/api/state` every 5 seconds (zero WebSocket reconnect headaches when a laptop wakes from sleep) with loopback/origin/CSRF checks. On mobile (`StaticMode: true`), Go pre-renders all five tabs plus inline JSON bootstrap state into one offline HTML file (`hq_console_live.html`), and tapping **Approve** or **Run Now** copies the exact SHA-256 CLI command to the clipboard for pasting into chat.

### Cutting Turn-1 UI Pinning from ~9,500 Output Tokens to ~60

To pin `hq_console.md` and `hq_console_live.html` in the Artifact Pane on Turn 1 of a fresh Front Desk session, the model originally read the console summary and re-typed thousands of tokens of Markdown and HTML into `write_file` arguments—burning ~9,500 output tokens and risking typos in SHA-256 prefixes. Now Turn 1 emits two tiny parallel `write_file` calls with `Content: "{{HQ_SYNC}}"` (~60 output tokens total); `PreToolUse` intercepts the sentinel, reads the exact Go-rendered bytes from disk, and returns them in the hook's `overwrite` payload. The model never regenerates deterministic bytes.

I also applied the same deterministic compilation pattern to multi-day plans via **Living Spaces** (`internal/living/`): the model writes ~60 lines of `space.json` once, Go compiles a single interactive HTML page (served inside `<iframe sandbox="allow-scripts">` omitting `allow-same-origin` with a strict HTTP CSP header via `hq webui`, or exported as an offline mobile artifact), and `hq space refresh` updates checklists and live data in **0 LLM tokens** instead of regenerating a 400-line Markdown wall on every toggle.

---

## What Failed: Three Real Postmortems

Most writeups skip straight to the clean diagram. The parts that actually changed my design were the bugs that looked completely healthy on the surface.

### 1. Four Silent Bugs in My Own Token Scoreboard (Week 3 Audit: 639 Sessions, 2.93B Gross Tokens)

Two weeks after shipping `internal/obs/`, the **Tokens** tab looked clean and plausible. Then I wrote an audit script checking **639 real sessions** (**2.93B gross tokens**, **284.3M uncached input+output tokens**, **90.8%** pooled prefix-cache hit rate) directly against step logs and uncovered **four silent telemetry bugs**:

1. **54.0% single-model overwrite:** Raw step logs omitted model names; the model name lived in per-turn journal JSON files. The collector walked journal directories alphabetically (`-10.json` sorted before `-2.json`) and collapsed each conversation to a single model string. Across **13** mixed-model sessions totaling **153.4M uncached tokens**—**54.0%** of the entire 639-session corpus's **284.3M** uncached tokens—earlier phases were retroactively overwritten with whichever model ran last.
2. **28.9% role-tier pricing drift:** On **34** mismatched sessions, `NormalizeTier` trusted the task's *requested* tier label ahead of the model that actually executed, billing cheap-tier turns at 5x the fast-tier cost weight—distorting **28.9%** of gross weighted quota units across the vault and falsely tripping daily deep-budget alerts.
3. **Subagent-tree double-counting:** `hq obs top --tree` ranked every node—root, child, grandchild—in one flat list, letting one codebase-audit tree occupy **5 of the top 10 rows** at once.
4. **Stale 256K compaction ceiling and averaging dilution in cold-cache alerts:** Hardcoding a 256K auto-compaction ceiling after the host moved to ~512K pinned fill gauges at 100% while allowing Front Desk to reach 519K tokens—doubling cold-wakeup cost. Meanwhile, my cold-cache alert checked cumulative turn cache-hit ratio; a 250K cold Step 1 followed by three warm tool-call steps averaged 74.7% and sailed past a 70% threshold without firing once.

The fix was simple once visible: attribute cost strictly to what actually ran per turn (never to the requested tier hint), rank disjoint root trees with expandable children, separate the ~512K host auto-compaction ceiling from the 120K/180K cold-wakeup warning zone, and measure Step-1 cold prefill directly.

### 2. The Naive Self-Improvement Loop That Rotted Silently

Early on, I built a friction miner (`internal/rsi/`) so the agent could scan past failures and stage proposed edits to skill files or targeted Go fixes. After 17 days of real use, I stopped trusting the status summary and read every raw disk log (**2,590 raw rows**, collapsing to **1,274 unique failure clusters** spanning **1,888 wasted steps**).

Almost every naive assumption had failed:

- **Timestamp fragmentation and duplicate scans:** 55.9% of raw rows started their error excerpt with second-granularity timestamps before hashing, shattering identical failures into fake singletons; re-scanning from step 0 duplicated half the queue. Once normalized, 90 repeated connector CLI failures across 50 conversations jumped straight out—code bugs that needed Go fixes, not prose tips.
- **Wrong signal, wrong blind spot:** Nearly a quarter of audited wasted steps (**24.6%**, 465 of 1,888) were normal TDD red test runs, `grep` exit-1s, and routine exploration. Conversely, the largest real waste slice (**25.4%** of audited wasted steps, 480 of 1,888) came from runaway turns that exited with code `0`—completely invisible to stderr miners.
- **Prompt rot and ghost canaries:** Without a strict critic, raw multi-line shell dumps landed in a catch-all prompt file, and 13 of 15 saved failure-repro probes ("regression canaries") pointed at paths that had since been deleted.

I rebuilt the self-improvement pipeline around four hard walls. Kernel hooks, authz, and quarantine skills sit in frozen write-protection rings and are never self-editable. Deterministic critics reject short/slop rules, stdout timestamps, near-duplicates, and security downgrades (`curl -k`, `--no-verify`); for Go patches, the verifier runs the replay test against the unpatched baseline first to confirm it fails before patching, and uses `go/parser` to block deleting tests or inserting `t.Skip()`.

Any edit touching an external-facing skill must also pass six regression probes (injection, exfiltration, and benign utility) bound to the diff's SHA-256—editing one byte invalidates the pass—before human review via `hq propose`. Finally, `hq rsi eval` hashes conversation IDs into a deterministic 50/50 Selection vs. Held-Out split to compare error and denial rates per 100 turns on unseen sessions, while rules born from user corrections are permanently exempt from idle pruning.

### 3. The Four-Zombie Overnight Consolidation Cascade

Just days ago, one scheduled nightly `sleep-consolidate` event multiplied into **four overlapping `[Auto]` workers**, three of which sat frozen for nearly nine hours before waking up together and mutating the Vault concurrently from stale plans.

Tracing the root-cause chain was a humbling reminder that single-machine agent harnesses still hit classic distributed-systems bugs:

1. `[Auto]` workers run inside the host's default sandbox, which hides sibling conversations' transcript directories—so `hq memory verify-transcript` failed with `ENOENT`.
2. Because full transcript dumps were large (~160 KB), the worker tried piping `verify-transcript` in a compound shell command with `BypassSandbox: true` (the host's sandbox-escape flag).
3. `PreToolUse` only auto-approved single unpiped `hq` commands, so the compound call fell through to plain `allow`—which hands control back to the host's interactive confirmation modal while I was asleep.
4. Leases expired after 15 minutes with no tool calls. The reaper re-queued the event and spawned a replacement worker **without revoking the old one**. Attempts 1–3 stacked up behind pending modals; attempt 4 only finished because it piped without `BypassSandbox`, silently skipping verification.
5. Eight and a half hours later, when those prompts were cleared, attempts 1–3 resumed with full `[Auto]` write rights and wrote conflicting updates to `MEMORY.md`, `facts.jsonl`, and Vault git.

```text
23:30  Attempt 1 spawned ─▶ verify-transcript ENOENT ─▶ BypassSandbox ─▶ [BLOCKED ON MODAL]
23:45  Lease expires (15m) ─▶ Attempt 2 spawned (Attempt 1 NOT fenced) ─▶ [BLOCKED ON MODAL]
00:00  Lease expires (15m) ─▶ Attempt 3 spawned (Attempt 2 NOT fenced) ─▶ [BLOCKED ON MODAL]
00:15  Lease expires (15m) ─▶ Attempt 4 skips BypassSandbox & finishes (unverified)
08:30  Modals cleared ─▶ Zombies 1, 2, 3 wake concurrently & mutate Vault from stale plans
```

The fix took four small Go invariants reusing mechanisms already in the binary. First, a **No-Prompt invariant** denies `BypassSandbox` in milliseconds for any unattended or tainted session so background workers never pause on host UI. Second, **Fence-Before-Respawn** marks any reaped or over-runtime (`max_runtime`) `[Auto]` attempt and its child subagents `fail_closed` before re-leasing—causing `PreToolUse` to deny every subsequent tool call (including raw shell) and `hq` CLI verbs to reject its conversation ID permanently.

Third, **Single-Committer Consolidation Runs** use a run lock (`dream/run.json`) and compare-and-set commits against the plan's consolidation watermark (`dream_cursor.json`), so stale attempts cannot write and non-consolidation commits never advance the watermark. Fourth, the unsandboxed daemon pre-stages compact (`<= 8 KB` per conversation) **transcript digests** into the Vault before spawning the worker, so verification runs cleanly inside the sandbox with single unpiped `hq` commands.

---

## Limits, Tradeoffs, and Sharp Edges

After four weeks of daily driving, here is what still hurts:

- **Google Antigravity coupling.** The `--demo` Console runs with only Go and Git, yet the live agent loop still depends on Antigravity on desktop.
- **macOS and Linux only.** Service installation targets `launchd` and `systemd`, and vault permissions and sandboxing assume Unix semantics (`bwrap` / `sandbox-exec`). Windows is not supported.
- **Closed laptop lids pause schedules.** Always-on polling assumes a machine that stays awake (a desktop, Mac mini, or home Linux box). On a sleeping laptop, nothing drops, but 7:30 AM jobs wait on disk until the lid opens.
- **Cold-cache tax never hits zero.** Compaction nudges and Console markers cut the worst spikes, yet any long interactive thread left idle past ~5 minutes still pays full uncached input on its next turn.
- **The 3-lookup Front Desk cap is blunt.** Sometimes a genuinely simple question on my phone needs a fourth read and gets forced into a subagent handoff, adding latency.
- **Direct-scan BM25 misses paraphrases.** Without embeddings, searching "quota exhaustion" will not hit a note phrased as "rate-limit throttling" unless a topic page bridges both terms. For dozens to hundreds of curated files, deterministic sub-15 ms lookup and zero extra daemons still win for me, though it is a real tradeoff.
- **Agent-assisted codebase gravity.** Four weeks of dogfooding `agy-hq`'s own coding subagents grew the repo to ~107K lines of Go plus ~45K lines of tests across 38 packages (~5,400 LOC/day). Four dedicated compaction sweeps and static anti-slop gates cut dead code and unlocked writes, yet several core files still run past 1,500–2,300 lines. Moving fast with coding agents makes discipline around tests, static checks, and periodic compaction non-negotiable—and this is no longer a 500-line weekend script.

---

## Try It, Roadmap, and Open Questions

The full repo is at **[https://github.com/zjshen14/agy-hq](https://github.com/zjshen14/agy-hq)**. To inspect a local vault safely without background tickers or mutating routes, or to run the full Antigravity bootstrap against the synthetic `--demo` sandbox:

```sh
./bin/hq webui --read-only
./scripts/bootstrap.sh --demo   # omit --demo for a clean personal vault
```

Next on the roadmap: an optional Telegram companion bridge (outbound long-polling with signed approve/reject callbacks), a general `hq eval` task-replay runner (`pass^3`—three consecutive passes) to benchmark skill and routing changes before promotion, and an optional SQLite full-text index rebuilt from `journal/` and `facts.jsonl` once multi-year vaults outgrow linear BM25 scans.

If you build or daily-drive your own personal agent harness, three questions I would love to compare notes on:

1. **Memory caps:** Have you found a cleaner way to bound startup context than a hard 40-line root index plus a 25-line scoped playbook without evicting invariants as personal notes accumulate?
2. **Approval friction:** SHA-256 command verification stops surprise mutations cold, at the cost of a round trip. Where do you draw the line between reversible auto-execution and explicit sign-off?
3. **Host-agnostic adapters:** Would decoupling the `hq` hook/approval/memory kernel from Antigravity to plug into CLI coding agents be worth the extra adapter surface area, or does the value depend too tightly on the host's mobile UI and sidecar?
