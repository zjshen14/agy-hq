---
name: weekly-review
description: >-
  Weekly wrap-up of tasks, worktrees, goals, WaitingOn items, memory topics, and
  open ideas, saved as a short note in local/notes/. Use when the user asks for a
  weekly review, a Friday or Sunday wrap-up, or what to plan for next week.
---

# Weekly Review (`/weekly-review`)

Look back on one week and pick what matters for the next one. `morning-brief` covers today and `sleep-consolidate` tidies memory overnight; this skill connects the days.

## Scope & Safety Boundaries

- **Local State Only:** Read the output of the `hq` commands below and trusted notes in `local/notes/`. Never run `hq watch read` or a quarantined Google Chat read in this session: either one taints it, and the note can no longer be written.
- **Read-Only on External Channels:** The only file this skill writes is the review note. Never send, merge, or approve anything. Stage a follow-up via `hq propose` so the user approves it with 1 tap.
- **No State Changes Without a Yes:** Do not complete goals, archive tasks, remove worktrees, or dismiss ideas on your own. List them as suggestions and act only on the ones the user confirms.

## Steps

0. **Extension Dispatch & Overlay Check:** Run `hq dispatch resolve --skill=weekly-review --json`; if `overridden == true`, activate `skill_path` and stop following this file; if `has_overlay == true` with non-empty `overlay_rules`, apply those active personal rules for this run.
1. **Fix the Week:** Review the last 7 days ending today in the user's timezone (`hq tz status`), unless the user names other dates. Read the previous `local/notes/general/weekly-review-*.md` if there is one, to see what was planned.
2. **Tasks & Worktrees:**
   - Run `hq tasks --all --json` and keep the tasks that were updated during the week. Group them into completed, still open, and stalled.
   - Run `hq worktree list`. Flag worktrees whose task is completed or that nobody touched this week.
3. **Goals & Waiting On:**
   - Run `hq goals list --json` for progress and next milestones.
   - Run `hq goals due --within=168h --json` for what is due in the coming week and for overdue `WaitingOn` items. For each overdue reply, name who owes it and since when.
4. **Memory & Ideas:**
   - Run `hq memory topics`, and `git -C "$(hq vault-path)" log --since="7 days ago" --name-only --format= -- memory/topics` to see which of them changed this week. Mention a topic only when it changes what to do next.
   - Run `hq ideas list` for pending ideas. Suggest promoting, snoozing, or dismissing at most three.
5. **Write the Note:** Save `local/notes/general/weekly-review-YYYY-MM-DD.md` (the last day of the week) with the sections below. Keep it under one page, and leave out a section that has nothing in it.
   - **Done:** outcomes, not activity.
   - **Still Open:** what is left and the next step.
   - **Waiting On:** person, item, and days overdue.
   - **Decisions Needed:** at most three questions for the user.
   - **Next Week:** at most three priorities, each tied to a goal or a due date.
6. **Close the Loop:** Give the summary in chat with a link to the note. Offer to stage follow-ups for overdue items via `hq propose`, and to apply the cleanups the user picks. If a command failed or returned nothing, say so instead of guessing.
