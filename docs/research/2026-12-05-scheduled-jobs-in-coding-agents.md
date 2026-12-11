# Scheduled jobs in coding agents

Research report, 2026-12-05. Scope: how coding-agent harnesses implement cron, recurring, and
scheduled work; the tool and API shapes they expose; the academic evidence; and what Evener
should build.

**Top line.** Scheduled runs are common in hosted coding agents and, until recently, rare in local
CLI agents; what local agents do offer is a session-scoped loop. The products that get them right keep the schedule in a durable service outside the agent
session, make each fire produce a normal session or run, and state an explicit overlap and
missed-run policy; the ones that get them wrong leave a timer inside a live process, where it
dies with the process and silently stops firing.

**Five findings.**

1. There is no standard tool shape. The field splits into seven: cron expression (Goose,
   OpenHands, Cline, LangGraph, Warp, Claude Code session tools), natural language (Amp, Factory,
   ChatGPT, Manus, Claude cloud `/schedule`), RFC 5545 RRULE (Codex advanced UI, Devin), interval
   loop in a live session (Claude Code `/loop`, Copilot CLI `/every`, Letta `Wake`), event hook
   (Kiro, Aider, Gemini CLI hooks), external CI cron (Claude Code GitHub Action, `codex exec`,
   `droid exec`), and file-drop specs picked up by a hub or compiler (Cline `.cline/cron/*.cron.md`,
   Copilot Agentic Workflows `.md` → Actions).
2. Timezone handling is the most common defect. Products force UTC (Factory, Warp, Kiro web,
   GitHub Actions), silently use machine-local time (Goose, Cline, both MCP cron servers), or
   split the rule inside one product: Claude Code session and desktop tasks use local time while
   cloud cron is UTC unless `CRON_TZ` is set, and a changelog entry records the resulting DST bug
   being fixed. Only OpenHands, LangGraph, Kiro Crew, Codex's API, and Devin take an explicit
   IANA zone per job (Devin's builder is DST-safe).
3. Overlap and missed-run policy is usually undocumented and often accidental. Goose's cron path
   and `mcp-cron` have no skip-if-running guard; Kiro Crew and Factory explicitly do not replay
   missed runs; Claude Code's session scheduler fires once when idle with "no catch-up", while
   Desktop does exactly one catch-up for the latest miss in seven days; Devin queues with a
   concurrency cap and drops overflow; Cline is the only product found that states "queue one
   catch-up run, not one for each missed time."
4. The durable-execution literature says the naive design is wrong: a scheduler that can fire
   twice or resume after a crash needs a per-slot claim before any side effect, and must separate
   permission-to-dispatch from evidence-the-effect-landed (arXiv 2608.03836, 2610.31916).
5. A cron entry is durable, delayed, cross-surface execution under the owner's identity, so it is
   also a prompt-injection persistence mechanism (arXiv 2605.13471, a confused-deputy cron attack
   through OpenClaw). Provenance and an approval story belong in v1, not later.

**Recommendation for Evener** (detail in §7): a hub-owned schedule store and scheduler, a single
model-facing `schedule` tool for Manager sessions, cron expressions plus an IANA timezone,
targets of *new session* / *resume session* / *shell command*, overlap default `skip`, missed-run
default one catch-up inside a grace window, a durable per-slot claim before dispatch, and run history as
ordinary sessions. Do not extend `job_watch`: its timers are session- and process-local and are
cancelled on restore (`agent/watch_expiry.go`).

---

## 1. What Evener has today, and why it is not cron

Verified against the current tree on `main` (2026-12-05).

| Primitive | Where | Lifetime | Trigger | Fires what |
| --- | --- | --- | --- | --- |
| `job_watch` timer | `agent/session_tools_job_watch.go`, `agent/watch_timers.go` | Process-local; restore cancels it and notifies the receiver | `after_seconds` 60–86400, `repeat_seconds` 60–3600, or `progress_interval_ms` 1000–3600000 | A note/frame delivered into the watching session |
| `job_watch` event | same | Bound to a live target job/session | `output_match` regex, `events`, `completion` | Same |
| `job_watch` hub roster | `agent/job_watch_hub.go` | Manager connection lifetime; re-register after resync | `new`, `needs_you`, `error`, `disappeared` | Same |
| Job store | `agent/internal/jobstore` (`jobs.jsonl` events) | Durable records, not durable execution | — | Run history |
| Watch store | `jobstore` `watch_registered` / `watch_cleared` events | Durable evidence, live registry in memory | — | Activity projection |
| Session lifecycle | `docs/product/lifecycles.md` | `idle`, `active`, `awaiting`, `closed`; cold resume supported | — | — |
| Hub durable stores | `cmd/evener-hub/internal/hostops/store.go` pattern | Versioned JSON + `fsatomic` under the hub state root | — | — |

Three consequences:

- **No cron anywhere.** `rg -i 'cron'` over non-test Go finds only prose uses of "scheduled" for
  timers and goroutines; `go.mod` has no cron library.
- **Timers do not survive restart.** `agent/watch_expiry.go` states the reason directly: "callback
  watch is process-local, so restore cancels it and tells its receiver." The same doc
  (`docs/job-control.md`, "Restart behavior") says running shell jobs are finalized as
  `stopped/runtime_lost`, not resumed.
- **The hub is the only always-on process.** A schedule that must fire while nobody is watching
  cannot live in a session runtime. It has to be owned and stored by the hub, with the session as
  the *effect* of a fire rather than the owner of the trigger.

ACP contributes nothing to reuse: the protocol defines `session/new`, `session/load`,
`session/prompt`, `session/cancel`, `session/update`, `session/set_mode`, and
`session/request_permission`, and no deferred or periodic execution concept
(agentclientprotocol.com/protocol/overview, fetched 2026-12-05).

```mermaid
flowchart LR
  subgraph today["Today"]
    S1[Session runtime] -- job_watch repeat_seconds --> S1
    S1 -. dies on restart .-> X[watch cancelled]
  end
  subgraph proposed["Proposed"]
    H[Hub schedule store] --> T[Scheduler loop]
    T -- claim slot --> L[(run record)]
    T --> A[New session]
    T --> B[Resume idle session]
    T --> C[Shell command]
    A --> N[Attention / digest]
    B --> N
  end
```

---

## 2. The design space

Every scheduler in the survey is a choice along eight product-facing axes. The axes are independent, and most
product defects are a choice left implicit on one of them.

| Axis | Options seen | Who gets it right |
| --- | --- | --- |
| **Trigger grammar** | 5-field cron; 6/7-field cron with seconds/year; `@daily`/`@every` descriptors; natural language; interval (`every 15m`); RRULE; EventBridge `cron(...)`; one-shot (`at`) | Cron plus a one-shot `at` covers both cases without a second concept |
| **Timezone** | UTC-only; host-local; per-job IANA; global config with per-job override | Per-job IANA, stored with the job, evaluated in that zone |
| **Job body** | Inline prompt; recipe file; spec file with frontmatter; shell command; HTTP call; AI task | Prompt plus optional command, with the rest referenced |
| **Target** | New session per run; resume one persistent session; new thread; fresh sandbox | Both, chosen per job (`fresh` or `persistent`) |
| **Delivery** | Session transcript; PR; chat channel; webhook; notification inbox | The run *is* a session; attention rails carry the result |
| **Overlap** | Skip; queue; allow; interrupt/replace | Explicit `skip` default, `queue` opt-in, `max_parallel` |
| **Missed runs** | None; catch up once; catch up all; resume mid-run | One catch-up inside a grace window, then skip |
| **Governance** | Inherit creator; service account; per-job allowlist; approval policy; budget cap | Inherit creator with an explicit unattended-approval mode and a spend cap |
| **Multi-session access** | Per-session store; single writer with no authority model; creator plus admin override; revision-checked edits | One writer, an owner per job, and a revision checked on every edit |

Two more axes matter operationally and are almost never exposed:

- **Run identity.** A scheduled fire needs a `(job_id, scheduled_slot)` key so a restart, a
  double-tick, or two hub instances cannot dispatch the same slot twice.
- **Staleness.** A run that starts 40 minutes late may work on a repo state the prompt no longer
  describes. Products either ignore this (most) or make catch-up a policy (Cline).

---

## 3. Harness survey

Sections 3.1–3.23 are reverse-engineered from primary sources fetched on 2026-12-05: official
docs, changelogs, and main-branch source. Quotes are verbatim. "None" means the product was
checked and has no time-based scheduler, with the checked surface named.

A visual companion shows every shape side by side and writes one job in each product's grammar:
<https://artifacts.trout-rigel.ts.net/p/scheduled-job-tool-shapes/>. The sources behind each
claim, the parser edge cases, and the behaviours worth testing are in the field notes:
<https://artifacts.trout-rigel.ts.net/p/scheduled-jobs-field-notes/>.

### 3.0 Summary matrix

| Product | Native scheduler | Name | Primary surface | Trigger grammar | Timezone | Overlap / catch-up |
| --- | --- | --- | --- | --- | --- | --- |
| Claude Code | Yes, four tiers | `/loop`, `CronCreate`, `/schedule`, Desktop tasks | session skill/tool, CLI, web, desktop | interval, 5-field cron, NL, one-shot, API fire, GitHub events | session/desktop local; cloud UTC unless `CRON_TZ` | session: fire once when idle, no catch-up; desktop: skip, one catch-up in 7 days; cloud: hourly caps |
| Codex | Yes (app/cloud; not CLI) | Scheduled tasks, Agents API automations | ChatGPT web/desktop, HTTP API | NL, RRULE, 5-field cron (API), events | API: explicit IANA | API waits for a busy session; no catch-up documented |
| GitHub Copilot | Yes, three layers | Automations, CLI `/every`, Agentic Workflows | repo UI, CLI, markdown→Actions | hourly/daily/weekly presets, events, API; CLI interval; `on: daily`, cron | Actions/gh-aw UTC by default (optional zone); CLI local | gh-aw `cooldown` + `skip-if-match`; automations undocumented |
| Cursor | Yes | Automations, Agent SDK schedules | dashboard, `/automate`, webhook, API | presets or 5-field cron, events, webhook | SDK: UTC; dashboard undocumented | SDK: at most one run per time, stopped deploy skips; dashboard "may run with a delay" |
| Devin | Yes | Automations (Schedule trigger); legacy Scheduled Sessions | UI, API v3, Terraform | hourly/daily/weekly, RRULE, one-time, events | per-schedule, defaults to browser zone, DST-safe | queueing with concurrent-run cap and queue depth; overflow dropped |
| Jules | Yes | Scheduled Tasks | web UI only | Frequency + Cadence presets | undocumented | undocumented |

### 3.1 Claude Code (Anthropic)

**Exists, in four tiers plus CI.** (1) `/loop` (alias `/proactive`), a bundled skill that repeats a
prompt while the session stays open; (2) session cron tools `CronCreate`, `CronList`,
`CronDelete`; (3) `/schedule` (alias `/routines`), cloud scheduled tasks that run on
Anthropic-managed infrastructure or a routed self-hosted environment; (4) Claude Code Desktop
scheduled tasks; plus the GitHub Action with a normal Actions `schedule:` event. Hooks are
event-driven only, and the Agent SDK has no scheduler API.

**Session surface.** `/loop` accepts a leading or trailing interval:

```
/loop 5m check the deploy
/loop check the deploy every 2 hours
/loop 20m /review-pr 1234
/loop                      # dynamic interval between 1 minute and 1 hour
```

"Seconds round up to the nearest minute because cron has one-minute granularity", and intervals
that do not map cleanly (`7m`, `90m`) are rounded and reported. A bare `/loop` uses a maintenance
prompt or `loop.md` (project `.claude/loop.md` wins; 25,000-byte cap).

**Session cron.** `CronCreate` takes 5-field cron with `*`, values, `*/n`, ranges, and lists; no
`L`, `W`, `?`, or `MON`/`JAN` names. All times are **local**; when both day-of-month and
day-of-week are constrained it uses Vixie OR semantics. Natural-language one-shots (`remind me at
3pm...`, `in 45 minutes...`) are resolved to a cron entry and delete themselves after running.

**Session execution.** The scheduler checks every second, enqueues at low priority, and fires
between turns. "No catch-up for missed fires." Recurring tasks expire 30 days after creation.
Jitter delays a recurring task by up to half the gap to the next run, capped at 30 minutes.
Tasks persist in `.claude/scheduled_tasks.json` and are restored on `--resume` except expired
recurring tasks and past one-shots. Limit: 50 tasks per session; `CLAUDE_CODE_DISABLE_CRON=1`
disables the scheduler.

**Cloud surface.** Presets use the user's local zone; a custom 5-field cron is **UTC** unless a
`CRON_TZ=` prefix is used, and "more frequent than once per hour is rejected". Triggers combine
schedule, API fire (`POST /v1/claude_code/routines/trig_.../fire` with a bearer token), and GitHub
App events (PR, release, issue, with filters). Every run is a full cloud session; PRs use the
user's GitHub identity. Cloud limits: 100 scheduled runs/hour/account (wait), 30/hour/task for
run-now/API/re-arm (fail), GitHub events beyond caps dropped, missing GitHub connection skipped
for up to 72 hours then the task turns off. No catch-up documented.

**Desktop.** Presets plus custom cron in local time, minimum once per hour; skips a run if the
previous one is still going; on app start or wake, "Desktop starts exactly one catch-up run for
the most recently missed time and discards anything older", and a run skipped because the computer
slept stays skipped.

**CI.** The action has no schedule inputs; the workflow event is the trigger. Verified gotcha:
"GitHub runs scheduled workflows only from the default branch and, in public repositories,
disables the schedule after 60 days without repository activity," with a 5-minute minimum
interval.

**Design notes.** The tiering is instructive: session loops for immediacy, cloud jobs for
durability, desktop jobs for local files. The cost is four different grammars and three different
timezone rules inside one product. The changelog also records the bug this report predicts: "Fixed
new cloud scheduled tasks made with `/schedule` moving an hour when daylight saving starts or
ends."

### 3.2 OpenAI Codex

**Exists in the app and API, not the CLI.** "Scheduled tasks" live in the ChatGPT web/desktop
**Scheduled** inbox; the Agents API exposes automations at `POST /v1/agents/automations`.
`codex exec` has no scheduling flag and is documented as the non-interactive mode "for scripts,
CI, and scheduled jobs" — i.e. the scheduler is whatever invokes it.

**UI trigger.** Natural language plus custom schedule controls, with an advanced escape hatch:
"For an advanced schedule, edit its RFC 5545 recurrence rule (RRULE), such as
`RRULE:FREQ=MONTHLY;BYMONTHDAY=1;BYHOUR=9;BYMINUTE=0`." Event triggers (Gmail, Slack, GitHub) can
be multiple per task but "cannot combine event triggers with a time-based schedule".

**API shape** (verbatim field set):

```jsonc
{
  "type": "periodic",              // or "once" with run_at (Unix seconds)
  "name": "Daily session",
  "expression": "0 10 * * *",    // 5-field cron
  "timezone": "America/New_York", // UTC or IANA
  "target": {
    "type": "new_session",        // or "existing_session" + session_id + instructions
    "agent_id": "agt_123",
    "environment": { "type": "openai_hosted" },
    "input": [{ "role": "user", "content": [{ "type": "input_text", "text": "Summarize status and next steps." }] }]
  }
}
```

"Periodic schedules follow clock times in the time zone, not intervals from creation." "If the
target session is busy, delivery waits until it becomes available" — a serialize-on-busy policy,
not skip. Recurring runs get "a small randomized delay to spread load". No catch-up documented.

**Working directory.** Desktop tasks can run in the local project or a dedicated worktree:
"Worktrees keep changes from scheduled tasks separate from unfinished local work, while running in
the local project can modify files you are still working on."

**Permissions.** "Scheduled tasks run unattended with your default sandbox settings", using
`approval_policy = "never"` when org policy allows. Delivery is the **Scheduled** inbox; runs with
findings appear there with an unread indicator.

### 3.3 GitHub Copilot coding agent

**Three scheduling layers, none of them in the coding agent itself.**

1. **Copilot automations** — "Automations let you run Copilot cloud agent automatically on a
   schedule, in response to events in a repository, or programmatically via the API." Triggers:
   "On a schedule: the automation runs at a recurring interval—hourly, daily, or weekly", issue and
   PR events, and API. No cron grammar is documented. Automations are stored outside the repo:
   "not committed to Git, so they are not versioned alongside your code or managed through pull
   requests." Fields include prompt, triggers, tools (GitHub + repo MCP servers), model/reasoning,
   and AI-credit limits (per run, daily, weekly, monthly; minimum 30 credits per run).
2. **Copilot CLI `/every` and `/after`** — session-scoped: `/every 1h run the test suite`, `/every
   day at 9am post the standup`, `/after 30m ...`. Minimum 10 seconds, maximum 24 hours. Fires
   "as a normal prompt into the session, prefixed with text like `[Scheduled prompt #4]`". Schedules
   restore on `--continue`/`--resume` with the next interval measured from reopen; absolute-time
   prompts fire immediately if their time passed while closed.
3. **GitHub Agentic Workflows** (gh-aw) — markdown with frontmatter compiled to Actions:

```yaml
on:
  schedule: daily                 # or "daily around 14:00", "daily between 9:00 and 17:00"
  # or fixed cron with an optional IANA zone:
  # - cron: "30 9 * * 1-5"
  #   timezone: "America/New_York"
```

Shorthands compile to a deterministic scattered cron based on the file path (`daily` →
`43 5 * * *`), with a 5-minute floor. This layer has the best overlap primitives in the survey:
`on.cooldown: 4h` ("skip agent execution until a duration has elapsed since the latest completed
run") and `skip-if-match` for duplicate suppression. But "If run history cannot be queried, the
cooldown check fails open."

Permissions note: "Approvals are a workflow convenience, not a security control. They don't
enforce a server-side boundary."

### 3.4 Cursor

**Exists.** Dashboard **Automations**: "Scheduled triggers run on a recurring schedule. Choose from
preset options or enter a cron expression for precise control", plus GitHub/GitLab/Slack/Linear/
Sentry/PagerDuty/webhook triggers. API object:

```json
"workflow": {
  "triggers": [{ "cron": { "cron": "0 9 * * *" } }],
  "actions": [{ "gitPr": {} }],
  "prompts": [{ "prompt": "Audit dependencies for known vulnerabilities." }],
  "gitConfig": { "repo": "https://github.com/your-org/your-repo", "branch": "main" }
}
```

The webhook trigger (`POST /automations/webhook/<id>`, `Idempotency-Key` supported) starts a cloud
agent and returns `backgroundComposerId`. The Agent SDK also has deploy-time schedules
(`bot/schedules/*` with `cron:` frontmatter, `defineSchedule({cron, run})`) and runtime reminders
(`every`, `cron`, `delay`, `at`). SDK semantics are explicit: 5-field cron in UTC, "Each scheduled
time starts at most one run, and a stopped deployment skips its fires", at most 64 schedules per
deploy, 26-minute handler budget. Dashboard semantics are thin: "Scheduled triggers may run with a
delay but will not start before the indicated time." No timezone, minimum interval, or catch-up
documented. Bugbot is PR-event driven (`frequency: everyPush | oncePerPr`), not cron.

### 3.5 Devin (Cognition)

**Exists; two generations.** "Schedules is a legacy feature — new scheduled work is created as an
automation."

**Automations** offer hourly/daily/weekly presets, "Run once" (one future time, then
auto-disables), and custom recurrence: "Under the hood, schedules use the iCalendar RRULE format",
including a raw `FREQ=WEEKLY;BYDAY=MO;BYHOUR=9;BYMINUTE=0`. "Each schedule has its own time zone,
which defaults to your browser's time zone and can be changed in the schedule editor" — and runs
are DST-safe. The API models it as event `schedule:recurring` with a condition
`{field, operator: "recurrence", value: "<RRULE>"}`.

**Overlap** is the most complete of the commercial products: optional queueing with "Concurrent
runs: the maximum number of runs of this automation at one time. Extra events wait in the queue"
and "Queue depth: the maximum number of events that can wait; events that arrive when the queue is
full are dropped." A rolling rate limit defaults to 50 runs/hour. Per-session spend/ACU caps.
Missed-run/backfill is undocumented (cloud-hosted, so the machine-off case does not arise).

**Legacy** schedules: visual presets or a standard cron in Custom mode ("`0 9 * * 1-5` for
weekdays at 9 AM UTC"), "Times are displayed in your local timezone but stored as UTC internally",
pause/resume, consecutive-failure state `Error`.

### 3.6 Google Jules

**Exists, UI only.** "Scheduled Tasks": "Jules allows you to set up recurring tasks ensuring
continuous execution of routine codebase maintenance, monitoring, or updates without the need for
manual re-prompting." Created from the task input by choosing **Scheduled Task** and setting
**Frequency** and **Cadence** (e.g. Daily, Weekly); the exact option set is not published. No
cron, RRULE, one-shot, event trigger, or API schedule field (the v1alpha sessions/activities API
has none). Status shows last run and next run; Edit/Pause/Resume arrived in Jan 2026. Overlap,
missed runs, timezone, and quota interaction are all undocumented.

### 3.7 OpenHands (All Hands AI)

**Exists.** Hosted "Automations"; the OSS web UI contains the client and type surface, backed by
an automation service at `/api/automation/v1`. Docs say: "A schedule runs the automation at set
times, such as every weekday at 9 AM" and "An event runs it when an external service sends a
webhook."

**Trigger shape.** The UI accepts a description and "The agent converts the description to a cron
schedule. You can also give a cron expression directly, such as `0 9 * * 1-5`." Cron is 5-field
plus a `start/step` extension; timezone is "UTC unless you name a timezone."

**Contract** (`src/types/automation.ts`) — one trigger object covers both kinds:

```ts
export interface AutomationTrigger {
  type: string;              // "cron" | "schedule" | "event"
  schedule?: string;         // cron expression
  schedule_human?: string;   // rendered description
  timezone?: string;         // IANA
  source?: string;           // event source, e.g. "github"
  on?: string | string[];    // "pull_request.opened", ["push", "release.*"]
  filter?: string;           // JMESPath over the webhook payload
  destination?: string;      // "dispatch_run" | "continue_conversation"
}
```

Automation fields: `name`, `enabled`, `state` (`ACTIVE|INACTIVE|DRAFT`), `run_as_kind`
(`user|service`), `visibility`, `timeout` (default 600s), `keep_alive`, `tags`, `prompt`,
`preset_metadata`. Runs carry `conversation_id`, `bash_command_id`, `sandbox_id`, `status`,
`cost`, `current_phase`, timestamps.

**Delivery.** Each run creates a conversation in the conversation list; deterministic runs expose
`sandbox_id`/`bash_command_id` instead. History is per-automation `.../runs` with status counts.

**Gaps.** Overlap and missed-run behavior are undocumented.

### 3.8 Goose (Block)

**Exists, and exposes the cleanest single-tool CRUD shape found.** One platform-extension tool,
`scheduler__manage_schedule`, plus `goose schedule` and a Desktop Scheduler page. Feature-gated
(`--enable-scheduler`, "Disabled by default").

**Tool schema** (`crates/goose/src/agents/platform_tools.rs`), abridged to the contract:

```jsonc
{
  "name": "manage_schedule",
  "description": "Manage goose's internal scheduled recipe execution. Actions: list, create, run_now, pause, unpause, delete, kill, inspect, sessions, session_content",
  "input_schema": {
    "type": "object",
    "required": ["action"],
    "properties": {
      "action": {"type": "string", "enum": ["list","create","run_now","pause","unpause","delete","kill","inspect","sessions","session_content"]},
      "job_id": {"type": "string"},
      "recipe_path": {"type": "string"},
      "cron_expression": {"type": "string", "description": "5-field (minute hour day month weekday) or 6-field (second minute hour day month weekday). 5-field expressions are automatically converted to 6-field by prepending '0' for seconds."},
      "limit": {"type": "integer", "default": 50},
      "session_id": {"type": "string"}
    }
  }
}
```

**Job model** (`scheduler/common.rs`): `id`, `source`, `cron`, `last_run`, `currently_running`,
`paused`, `current_session_id`, `process_start_time`, `parameters`, `recipe_base_dir`. The body is
a recipe file, not an inline prompt; recipe copies live in `~/.local/share/goose/scheduled_recipes`
and the job store is `~/.local/share/goose/schedule.json`.

**Execution.** `tokio_cron_scheduler` with `Job::new_async_tz(&cron, Local::now().timezone())` —
**machine-local timezone**. The scheduler tick checks `!paused`, sets `currently_running` and
persists, then runs. There is **no skip-if-running check on the cron path**; only `run_now`
refuses ("Job '{}' is already running"). Missed ticks are skipped. Stale `currently_running`
flags are cleared on load.

**History.** Each run is a goose session; `sessions` lists execution history and
`session_content` returns its messages.

**Design note.** One tool with an `action` enum plus a flat object is the most token-efficient CRUD
shape in the survey, and it maps one-to-one onto a CLI. The cost is that `update` needs the same
flat object and validation branches by action.

### 3.9 Cline

**Exists and is the most complete local scheduler found.** Docs: "Scheduled agents persist across
process restarts and run independently of any terminal session." A local "hub" process owns them.

**Surfaces.**

```shell
cline schedule create "PR summary" \
  --cron "0 9 * * MON-FRI" \
  --prompt "List all open PRs and their review status" \
  --workspace /path/to/repo
cline schedule list|get|upcoming|active|trigger|pause|resume|update|history|stats|delete|export|import
```

plus SDK methods and a file-based spec in `~/.cline/cron/` (global) or `.cline/cron/` (project):

```yaml
---
id: daily-code-review
workspaceRoot: /absolute/path/to/repo
schedule: "0 9 * * MON-FRI"
tools: run_commands,read_files
mode: act                 # act | plan | yolo (default yolo)
enabled: true
modelSelection: { providerId: cline, modelId: anthropic/claude-opus-4.7 }
timeoutSeconds: 1800
maxIterations: 20
delivery-adapter: telegram # optional: chat delivery
---
Review the open pull requests ... write a concise summary of findings.
```

`.cron.md` = recurring, `.event.md` = event-driven, plain `.md` with no `schedule` = one-shot.

**Semantics quoted from the docs.**

- "Times are in the computer's local time zone." 5-field cron, names allowed.
- "In every mode, a scheduled run approves its own tool calls, because nobody is there to approve them."
- `--max-parallel <n>`: "How many runs of this schedule can run at once (default 1). Runs that come due while it is busy wait their turn."
- "The hub runs at most 10 scheduled executions at once across all schedules."
- "If the hub was stopped when a run was due, it queues one catch-up run when it starts again, not one for each missed time."
- "At each trigger time a new session is created and the agent is run."
- "Upcoming runs — Preview the next 10 scheduled executions."

**Design note.** Cline is the only product in the survey that answers *all* of overlap, catch-up,
parallelism, and preview explicitly, and it is the only one with a reviewable file spec that lives
in the repo. Those are the two things Evener should copy.

### 3.10 Aider (watch mode)

**No clock.** `--watch-files` watches the repo and looks for `# AI!` / `// AI?` comments: "aider
looks for one-liner comments (`# …` or `// …`) that either start or end with `AI`, `AI!` or `AI?`".
The watcher starts inside the interactive prompt, accumulates a batch of changed files, returns the
synthetic prompt as the next user command, and then stops; it is restarted on the next prompt. No
retries, queue, history, or persistence. This is an event trigger with a one-shot handoff into the
agent loop, not scheduling.

### 3.11 Amp (Sourcegraph) — Orbs automations

**Exists, no cron syntax.** "Automations let an Amp thread continue working later or on a repeating
schedule." The user states timing in natural language: "You do not need to write a cron expression
or configure a separate workflow." Amp stores the schedule plus the remaining instruction as a
prompt; when it fires it "wakes the agent with a short message", and the agent reads the saved
prompt through the **`get_schedule`** tool.

A schedule can run once or repeat; a thread can hold several; a repeating one runs until paused,
deleted, ended, or cleared by a completion condition. Output is the agent's reply in the same (or a
new) thread, with an automation indicator showing title, schedule, next run, and saved prompt.
Overlap and missed runs are undocumented.

**Design note.** The read-back tool is a nice affordance: the schedule is data the agent must
re-read at fire time, so the display and the execution cannot drift apart.

### 3.12 Factory (Droid)

**Exists.** Automations with four trigger types: scheduled ("A cron-style schedule comes due"),
Slack, GitHub, and webhook.

- "Enter **Frequency** in plain words, such as `every Monday at 9am PST`, or as a five-field cron expression, such as `0 9 * * 1`."
- "Cron expressions run in UTC."
- "Factory converts a time zone in plain words to a fixed UTC schedule when you save. The schedule doesn't follow daylight saving time changes, so update it after the clocks change if the local time matters."
- "A frequency without a time, such as `daily`, runs at 9:00 UTC."

The job body is `HEARTBEAT.md` (up to 256 KiB) in the automation folder, plus `VISUAL.html` and
`reports/`; a dashboard droid builds each run's visualization. Limits: 10 automations per managed
computer, at most 5 scheduled for the same minute; auto-pause after 5 consecutive failed runs;
self-hosted automations pause after 10 days of missed runs.

**Design note.** The fixed-UTC conversion is the clearest statement of the DST bug: a "9am PST"
schedule silently becomes 10am local for half the year.

### 3.13 Kiro (AWS)

Three separate scheduling surfaces, plus event hooks.

**Agent Hooks** (event only, no cron), `.kiro/hooks/*.json`:

```json
{ "version": "v1", "hooks": [
  { "name": "example-hook", "trigger": "PostFileSave", "matcher": "\\.(ts|tsx)$",
    "action": { "type": "command", "command": "npx eslint --fix" } } ] }
```

Triggers are `PromptSubmit`, `AgentStop`, `SessionStart`, `SessionEnd`, `PreCompact`,
`PostCompact`, `PreToolUse`, `PermissionRequest`, `PostToolUse`, `FileCreate`, `FileSave`,
`FileDelete`, `PreTaskExecution`, `PostTaskExecution`, `Manual`. Action is a command (default
timeout 60s) or an agent prompt. A hook "receives the saved file path and session context via
STDIN".

**Kiro Crew cron** (local gateway):

```
kirocrew cron add "reminder" "call the vet" --at "tomorrow 9am"
kirocrew cron add ... --cron "0 9 * * 1-5" --timezone "America/Los_Angeles"
kirocrew cron add ... --every 300
kirocrew cron list|pause|resume|trigger|remove|remove-all
```

Per-job IANA timezone (else global config, else UTC), `--skip-dates`, `--timeout-secs` default 1800
max 24h, `--auto-pause-after <n>`, jitter by default (`--strict-schedule` to disable),
`persistent_session: false` for a fresh session per run. Jobs persist to
`~/.kiro/crew/crons.json`. "If the Gateway is down when a job would have fired, the scheduled run
is missed; Crew does not replay every missed interval on startup." Runs are logged with status,
duration, trigger, and summary, and a failed run offers "Ask the agent" with the last 4,000
characters of output.

**Kiro Web automations.** Presets (hourly/daily) or an EventBridge-style expression
`cron(0 */1 * * ? *)`, UTC, "at most once per hour", up to five schedules per task, prompt limit
10,000 characters. Each run opens a PR/MR and creates a session.

### 3.14 Warp (Oz)

**Exists.** `oz schedule create --name=NAME --cron=SCHEDULE --prompt=PROMPT
[--environment=ENVIRONMENT_ID]`, managed through the Automation Platform `schedule` commands;
web UI at the Schedules page.

- "Warp uses standard five-field cron syntax, evaluated in UTC."
- "Each run starts from a clean session, executes a fixed prompt, and produces its own task and session history."
- "If a scheduled run fails, it does not block future runs. Each execution is independent."

No overlap or missed-run policy documented. PRs open under the creator's GitHub identity unless an
Agent identity is configured.

### 3.15 OpenClaw (formerly Clawdbot / Moltbot)

The most elaborate scheduler found, and the best single case study for a coding agent because it
runs one persistent process with tools, shell, memory, and messaging under one identity.

**Surfaces.** One job store behind three surfaces: an agent tool `automations` (`cron` remains an
alias), `openclaw automations` / `openclaw cron`, and a Control UI Automations page. Docs: "The
scheduler persists jobs, wakes the agent at the right time, and can deliver output to a chat
channel, a webhook, or nowhere."

**Schedule kinds.** `at` (ISO-8601 or relative), `every` (interval ms), `cron` (5- or 6-field with
optional `--tz`), `on-exit` (fire when a watched command exits), `stream` (fire from batched lines
of a supervised long-lived command).

**Model-facing schema** (`src/agents/tools/cron-tool-schema.ts`), abridged:

```ts
{ action: "status"|"list"|"get"|"plan"|"add"|"update"|"remove"|"run"|"runs"|"wake"|"bind"|"scratch_get"|"scratch_set"|"record_result"|"next_check",
  jobId?, id?, limit?, offset?, includeDisabled?,
  job?: {
    name?, declarationKey?, owner?: { agentId?, sessionKey? },
    schedule?: { kind?: "at"|"every"|"cron"|"stream"|"event"|"on-exit",
                 at?, everyMs?, anchorMs?, expr?, tz?, staggerMs? },
    pacing?: { min?, max? },              // dynamic cadence bounds
    activeHours?: { start, end, timezone? }, idleOnly?: boolean,
    sessionTarget?: string,               // main | isolated | current | session:<id>
    wakeMode?: "now"|"next-heartbeat",
    payload?: { kind?: "systemEvent"|"agentTurn"|"script"|"command",
                text?, message?, script?, model?, thinking?, timeoutSeconds?,
                toolBudget?, toolsAllow? },
    delivery?: { mode?: "none"|"announce"|"webhook", target?: "owner",
                 channel?, to?, threadId?, bestEffort?,
                 failureDestination?, completionDestination? },
    deleteAfterRun?, enabled?, failureAlert? },
  runMode?: "due"|"force", runId?, contextMessages? }
```

**Time semantics, quoted from the tool description.** "{kind:"at",at:"ISO-8601"}: one-shot;
missing timezone=UTC"; "{kind:"cron",expr,tz?:"IANA"}: wall time in tz, never UTC-convert; omitted
tz=Gateway host local." The docs also call out the Vixie OR semantics: "When both the day-of-month
and day-of-week fields are non-wildcard, croner matches when **either** field matches, not both."
and note `0 9 15 * 1` fires "roughly 5-6 times a month instead of 0-1 times a month". Top-of-hour
expressions are staggered up to 5 minutes unless `--exact`.

**Overlap.** No per-job switch. Scheduler-wide slots ("Up to eight jobs run at once", extra slots
to 16 when at least 1 GiB is free), plus: "A scheduled job targeting `session:<key>` waits for that
conversation to be idle before it starts, regardless of how the job was created." A deferred job
"retains its pending occurrence and retries after 30 seconds, doubling the delay up to five
minutes... A restart preserves the wait."

**Missed runs.** Catch-up is the default: "overdue jobs that require agent execution are rescheduled
instead of replayed immediately"; `cron.skipMissedJobs: true` skips recurring slots missed while
offline. Restart recovery distinguishes a recorded terminal result (restored, not rerun) from an
active run with no terminal record (marked `interrupted`, delivery `Unknown`, one fresh retry that
asks the agent to reconcile, "arbitrary interrupted tool effects are not guaranteed exactly once").

**State.** Jobs, runtime state, and run history in SQLite; terminal history 7 days, newest 2,000
rows per job; `nextRunAtMs`, `startupCatchupAtMs`, `pacedNextRunAtMs`, `runningReceiptId`,
`lastRunStatus` persisted beside the spec.

**Design notes worth stealing.** Create enabled and immediately force one real delivered run
rather than leaving a job disabled pending approval, which the docs call "a silent non-outcome,
which is a worse failure than a job that runs and visibly complains." Also: "Never model-poll" —
the tool description explicitly sends waits back to background exec/watch instead of a short cron.

### 3.16 Letta

**Exists.** `letta cron` plus a `Wake` tool. Three selectors: `--every 5m|2h|1d`, `--at "3:00pm"`
or `"in 45m"`, and `--cron "<expr>"` (5-field, numeric only: "named days/months, seconds, `?`, `L`,
and `#` are not supported"). Minimum granularity one minute.

- Recurring expressions are evaluated in **UTC**: "Recurring `--cron` and `--every` expressions are evaluated in UTC, so `--every 1d` fires daily at midnight UTC."
- Default target: "every scheduled run starts a **new conversation**" so recurring tasks do not bloat context; `--conversation default|<id>|self|new` overrides.
- Local schedules run only while a Letta Code session is active; cloud schedules run in the cloud sandbox or on a paired computer, and fail with `TARGET_DEVICE_UNAVAILABLE` rather than falling back.
- Overdue local one-shots are marked missed after 5 minutes.
- Job record carries `status` (`active|paused|fired|missed|cancelled`), `fire_count`, `missed_count`, `failed_count`, `last_run_outcome`, `jitter_offset_ms`, `last_occurrence_id`.

**Wake** is the narrower self-bound primitive: "Schedule a future turn for the current
conversation at a time you choose", minimum interval one hour, and its description draws the
cleanest line in the survey between a reminder and a watcher: "Do not use Wake to wait for
something to happen... use Monitor: it brings you back when the thing happens, while a wake fires
at a time you guessed... Never use a wake to poll."

### 3.17 Manus

**Exists** ("Automations"; scheduled variety called "scheduled tasks"). UI-first with three
modes: Schedule, Trigger, and "Advanced automation: Describe when Manus should act and what it
should do in your own words." Natural language example used as both prompt and rendered result:
"Every weekday at 8:00 AM, read yesterday's sales in my Google Sheet and post a short daily sales
report in Slack..."

Quoted limits: "Choose a schedule that does not repeat, or one that runs daily, every weekday,
weekly, monthly, on a custom pattern, or from a Cron expression. Set the time zone, use intervals
of at least five minutes, and choose when the schedule ends." Runs can use `Same task` (one
persistent task with prior messages) or `New task`; a `Project` can supply standing instructions.
Results land in connected apps and in an Updates feed; failures offer "ask AI why it failed, let
Manus fix it". Approval is per automation ("Approval required for work that sends or publishes, or
No approval needed"). Overlap and missed runs undocumented.

### 3.18 ChatGPT scheduled tasks and Claude Cowork

**ChatGPT.** Feature page titled "Scheduled tasks in ChatGPT", UI called **Scheduled**, created by
describing the task in chat or via New task. No published grammar; UI offers one-time or recurring
with custom repeat and an end condition. Plan limits are explicit: "3 for Free and Go, 5 for Plus,
10 for Business and Edu, and 15 for Pro and Enterprise" active tasks; recurring "no more than once
per day" on Free, "up to once per hour and exact delivery times" on eligible paid plans;
event-triggered tasks "up to 30 times per hour and 720 times per day". Delivery is push/email
notification; results live in the task panel; "Actions that require approval may pause the task."

**Claude Cowork.** "Schedule recurring tasks in Claude Cowork"; cadence is an enum — "hourly,
daily, weekly, on weekdays, or manually" — with an approval mode per task and an optional working
folder. "Scheduled tasks run remotely, so they run on their cadence even when your computer is
asleep"; a folder-scoped task instead sets "Require this computer". No timezone, overlap, or
missed-run documentation.

**Design note.** Both reduce scheduling to a small enum and a notification inbox. That is the right
UX for an assistant; it is the wrong ceiling for a coding agent that needs "every weekday at 08:30
America/Los_Angeles" and a branch target.

### 3.19 LangGraph Platform (Agent Server)

**Exists, as a cron API.** `POST /runs/crons`, `POST /threads/{id}/runs/crons`,
`DELETE /runs/crons/{id}`; SDK `client.crons.create(...)`, `create_for_thread(...)`.

```http
POST /runs/crons
{
  "assistant_id": "<ASSISTANT_ID>",
  "schedule": "27 15 * * *",
  "input": {"messages": [{"role": "user", "content": "Daily report"}]},
  "on_run_completed": "keep"
}
```

The SDK field list is the authoritative contract: `schedule`, `input`, `metadata`, `config`,
`context`, `interrupt_before`, `interrupt_after`, `webhook`, `on_run_completed`, `multitask_strategy`,
`end_time`, `enabled`, `timezone` (IANA), `stream_mode`, `durability`. Docstrings: "Schedules are
interpreted in UTC unless a timezone is specified"; `on_run_completed` is `delete` (default) or
`keep`; `multitask_strategy` is `reject|interrupt|rollback|enqueue`. `Cron` records carry
`next_run_date`, `payload`, `enabled`, `timezone`. The docs still say "All cron schedules are
interpreted in UTC" while the SDK has `timezone`; treat the SDK as newer.

**Design note.** `multitask_strategy` is the best naming of overlap policy in the survey, and
`on_run_completed: delete` is a useful reminder that a scheduled run's thread is often garbage
that should not accumulate.

### 3.20 MCP cron servers

Two real implementations, both useful as shape references and both with the same timezone defect
(no timezone field; process-local time).

**`jolks/mcp-cron`** (Go). SQLite-backed poll scheduler: "it stores next_run in the database and
polls for due tasks on each tick. Optimistic locking on next_run prevents duplicate execution
across multiple instances." Tools: `list_tasks`, `get_task`, `add_task`, `add_ai_task`,
`add_http_task`, `update_task`, `remove_task`, `run_task`, `enable_task`, `disable_task`,
`get_task_result`, `query_task_result`. `add_task` fields include `name` (required), `schedule`
(optional; "Omit to create an on-demand task"), `type` (`shell_command|AI|http`), `command`,
`url`, `method`, `headers`, `body`, `enabled` ("defaults to false"), `prompt`.
**`PhialsBasement/scheduler-mcp`** (Python). `croniter` 5-field, task types `shell_command`,
`api_call`, `ai`, `reminder`, `do_only_once` default true, `get_task_executions(task_id, limit)`
with status/output/error, persisted JSON.

**Design note.** `run_task` (manual trigger of an on-demand job) is the same primitive as a
`run_now` action and is worth having in v1.

### 3.21 Cloudflare Agents / Think

A typed scheduling DSL for code-owned schedules:

> "Use `getScheduledTasks()` when code should create recurring Think turns or deterministic
> scheduled handlers. Think reconciles the declarations on startup, stores a durable one-shot
> schedule for the next occurrence, and re-arms the next occurrence after each run."

> "The DSL supports `every minutes`, `every hours`, `every day at HH:mm`, `every weekday at
> HH:mm`, and `every week on monday,wednesday at HH:mm`. Wall-clock schedules require either an
> inline timezone, a task `timezone`, or `getDefaultTimezone()`. If an alarm is late, Think runs
> the intended occurrence once and schedules the next future occurrence; it does not backfill
> missed runs."

Task fields: `schedule`, exactly one of `prompt`/`handler`, `timezone`, `metadata`,
`retry: { maxAttempts }`. The handler receives `{ taskId, scheduledFor, scheduledForDate,
 scheduleKind, timezone, idempotencyKey }`, and the docs recommend threading `idempotencyKey` into
downstream workflow creation so a re-delivered occurrence does not duplicate work.

**Design note.** This is the closest published pattern to what Evener needs: code owns the
definition, the runtime stores only the next one-shot, and each fire re-arms the next. The
`idempotencyKey` per occurrence is the dedupe primitive the durability literature demands.

### 3.22 Generic schedulers harnesses embed

**APScheduler 3.x** is the clearest articulation of the overlap/missed-run problem. Cron trigger
fields are `year, month, day, week, day_of_week, hour, minute, second, start_date, end_date,
timezone, jitter`. "By default, only one instance of each job is allowed to be run at the same
time. This means that if the job is about to be run but the previous run hasn't finished yet, then
the latest run is considered a misfire." And: "The scheduler will then check each missed execution
time against the job's misfire_grace_time option ... If this behavior is undesirable ... it is
possible to use coalescing to roll all these missed executions into one." The docs' production
example is `{'coalesce': False, 'max_instances': 3}`.

**Temporal Schedules** offer the fullest policy vocabulary, and it is worth copying the names:
`Skip` (default), `BufferOne`, `BufferAll`, `CancelOther`, `TerminateOther`, `AllowAll`; a Catchup
Window (default one year, minimum ten seconds); Pause with a notes string; Pause-on-failure; and
Backfill ("all the Actions that would have taken over a specified time period are taken now").
Calendar specs support exclusions ("each Monday at noon except for holidays") and jitter, and
"By default, calendar-based expressions are interpreted in UTC."

### 3.23 Products checked with no time-based scheduler

| Product | Checked | What it has instead |
| --- | --- | --- |
| Roo Code | docs sitemap + full repo path scan (3,573 entries) | auto-approving actions, task chaining |
| Kilo Code | docs sitemap (213 pages) + automation pages | event-driven code review, worktree setup scripts; a "Scheduled scans" bullet with no grammar |
| Codegen | docs, llms.txt, page probes | Slack/Linear/GitHub/API triggers, CI auto-fix; no cron doc |
| Sweep | repo docs, `sweep.yaml` keys | GitHub issue/PR events only |
| Zed | docs + sitemap | tasks and a `create_worktree` hook; "Zed tasks are not scheduled or cron-based" |
| JetBrains Junie | docs sitemap | CLI hooks, GitHub-event code review |
| Continue | docs | none |
| Gemini CLI | hooks docs | lifecycle/tool events (`SessionStart`, `BeforeTool`, …), no time trigger |

### 3.24 Classic job schedulers

The harnesses above mostly reinvent a problem that init systems and cluster schedulers solved decades
ago, and the older systems named the parts.

**systemd timers.** The definition is a unit file. The only mutable state is a timestamp: with
`Persistent=true`, "the time when the service unit was last triggered is stored on disk. When the
timer is activated, the service unit is triggered immediately if it would have been triggered at
least once during the time when the timer was inactive." That is catch-up once, not a replay, still
subject to `RandomizedDelaySec=`. `AccuracySec=` (default one minute) coalesces wake-ups. The timer
keeps no run log; the unit's journal is the history.

**Kubernetes CronJob.** `concurrencyPolicy` is `Allow` (default), `Forbid` ("if a new Job run is due
and the previous Job run hasn't finished, the CronJob skips the new Job run"), or `Replace` ("replaces
the currently running Job run with a new Job run"). `startingDeadlineSeconds` is a lateness deadline:
past it the occurrence is skipped and future occurrences still schedule. Retention is specified rather
than computed: `successfulJobsHistoryLimit` defaults to 3 and `failedJobsHistoryLimit` to 1.

**Quartz.** Misfire handling is a per-trigger instruction: `MISFIRE_INSTRUCTION_FIRE_ONCE_NOW`, or
`MISFIRE_INSTRUCTION_DO_NOTHING`, which moves the next fire time past the current time.

**APScheduler and Temporal** (§3.22) add `misfire_grace_time`, `coalesce`, `max_instances`, and the
`Skip`/`BufferOne`/`BufferAll` family.

Four things worth taking: a **stamp** for "the last slot handled" (systemd), a **deadline** for
lateness (`startingDeadlineSeconds`), **Forbid/Replace** as the overlap vocabulary, and **history
limits** as a field. One structural rule matters more than any of them: the schedule is text, the
runtime keeps a marker and live claims, the next fire is derived, and history is a separate,
prunable record.

---

## 4. Cross-cutting analysis

### 4.1 Seven tool shapes

| Shape | Products | What it is good at | Where it breaks |
| --- | --- | --- | --- |
| **Cron-expression CRUD tool** | Goose, OpenClaw, Cline, `mcp-cron`, Kiro Crew | Precise, compact, testable grammar; one tool covers list/create/pause/delete | Requires the model to write cron correctly; DOW names and the DOM/DOW OR trap are frequent errors |
| **Natural-language schedule** | Amp, Manus, Factory, OpenHands (NL→cron) | Matches how users speak; no grammar to learn | Timezone and DST ambiguity; resolved schedule must be shown back or it drifts |
| **Declarative spec file** | Cline `.cline/cron/*.cron.md`, Kiro `.kiro/hooks/*.json`, Cloudflare `getScheduledTasks()` | Reviewable, diffable, versioned with the repo; code owns truth | Needs a reload/reconcile path; secrets and per-machine paths in the file |
| **External CI cron** | Claude Code GitHub Action, `droid exec`, `codex exec` | Zero new scheduler code; existing secrets, runners, logs, and concurrency controls | Tied to the forge; 60-day inactivity disable on GitHub public repos; no local-session target |
| **In-session loop / interval** | Claude Code `/loop`, `job_watch repeat_seconds` | Cheap, immediate, no persistence | Dies with the process; no run history; no catch-up; tempts model polling |
| **RRULE** | Codex advanced UI, Devin | Expressive monthly/ordinal rules (`BYDAY=MO`, `BYMONTHDAY=1`) that cron cannot say | Long, hard to validate by eye; timezone still separate |
| **Event hook** | Kiro Agent Hooks, Aider watch, Gemini CLI hooks | Zero cost when nothing happens; reacts to the real world | Not a schedule; debouncing, ordering, and storms are unsolved |

### 4.2 Field-by-field comparison

The concrete contract, for the products that publish one.

| Field | OpenClaw | Cline | Goose | Kiro Crew | LangGraph | OpenHands | `mcp-cron` |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Identifier | `jobId`, `declarationKey` | `id` (front matter) | `--schedule-id` | `job_id` | `cron_id` | automation `id` | `id` |
| Trigger | `at` / `every` / `cron` / `stream` / `event` / `on-exit` | 5-field cron, names allowed; `.event.md` variant | 5/6-field cron | `--cron` / `--every` / `--at` | 5-field cron + IANA tz | 5-field cron or event | cron or on-demand |
| Timezone | `tz` IANA per job; else gateway-local | computer local | machine local (`Local::now().timezone()`) | per-job IANA, else global, else UTC | `timezone` IANA, else UTC | per-trigger IANA, else UTC | none (process local) |
| Body | `payload.kind` = systemEvent / agentTurn / script / command | inline prompt + tools + mode | recipe file | `--script` / `--command` / `--agent` | graph `input` | `prompt` | `prompt` / `command` / `url` |
| Target | `sessionTarget` main/isolated/current/session:id | new session in `workspaceRoot` | recipe session | persistent session by default, `fresh` opt-in | new thread (default) or existing thread | new conversation | none |
| Unattended approval | tool policy + approvals; explicit host-exec kill switch | "a scheduled run approves its own tool calls" | tool annotations only | "never carry per-run trust" | n/a | `run_as_kind` user/service | n/a |
| Timeout | per-payload `timeoutSeconds`; watchdog 60/10/5 min | `--timeout` seconds | — | 1800s default, 24h max | run-level | 600s default | 10 min default |
| Parallelism | 8 → 16 slots, per-provider backoff | per-schedule `max-parallel`, hub cap 10 | none (overlap possible) | none documented | `multitask_strategy` | undocumented | none |
| Retry | 30s/60s/5m, then 30s/60s/5m/15m/60m | — | — | `--auto-pause-after` failures | — | — | — |
| Missed run | catch-up by default; `skipMissedJobs` | one catch-up run | skipped | skipped, explicitly | undocumented | undocumented | overdue fires on next poll |
| Delivery | `none` / `announce` / `webhook` + failure route | session + optional chat connector | session | session + logs | webhook | conversation | none |
| History | SQLite, 7 days / 2,000 rows | `history`, `stats`, `upcoming` | `sessions` action | Logs tab per job | run rows + `next_run_date` | `.../runs` + status counts | results table + SQL query |
| Enable/pause | `enabled` + `deleteAfterRun` | `--disabled`, pause/resume | pause/unpause | pause/resume | `enabled` | `enabled` / `state` | enable/disable |
| Hard cap | slots, not job count | 10 concurrent, no job cap | — | — | no numeric cap documented | plan budgets | — |

### 4.2b Commercial cloud job contracts

| Field | Claude Code cloud | Codex API | Devin automation | Cursor automation |
| --- | --- | --- | --- | --- |
| Trigger | presets (local) or 5-field cron (UTC unless `CRON_TZ`) | 5-field cron + IANA, or `run_at` for once | RRULE or builder presets, per-schedule zone | presets or 5-field cron |
| Target | repositories + cloud environment; new cloud session | `new_session` or `existing_session` + instructions | start session, message session, triage | repo/branch + cloud agent |
| Unattended policy | auto mode + classifier; ask rules still stop | `approval_policy = "never"` when allowed | `bypass_approval` (legacy API), run-as user | approvals toggle for review actions |
| Cost control | 100 runs/hr/account, 30/hr/task | not documented | 50 runs/hr default, per-session ACU cap | cloud-agent usage |
| History | run statuses; "Succeeded" only means the session ended | invocation list | Events + Consumption tabs | run objects via API |
| Notable caveat | "Succeeded" is not proof the work succeeded | "Delivery does not mean the agent finished" | overflow events dropped when queue full | "may run with a delay" |

### 4.3 Grammar and timezone matrix

The failure-prone details, side by side.

| Product | Fields | Descriptors | Named DOW | Seconds | TZ source | DST handling | Jitter |
| --- | --- | --- | --- | --- | --- | --- | --- |
| Goose | 5 or 6 | `@daily` in CLI validator | — | 6-field | machine local | not documented | — |
| Cline | 5 | — | `MON-FRI` | — | computer local | not documented | — |
| OpenClaw | 5 or 6 | — | croner names | 6-field | per-job IANA, else gateway local | repeated time uses first occurrence; skipped time invalid in UI | 0–5 min top-of-hour + `staggerMs` |
| Kiro Crew | 5 | — | — | — | per-job IANA, else global, else UTC | not documented | on by default |
| Kiro Web | 6 (EventBridge) | — | — | — | UTC only | — | — |
| Factory | 5 | — | — | — | NL zone frozen to UTC | "doesn't follow daylight saving time changes" | — |
| Warp | 5 | — | — | — | UTC only | — | — |
| LangGraph | 5 | — | — | — | per-job IANA, else UTC | not documented | — |
| Letta | 5, numeric only | — | no names | no | UTC for recurring | not documented | internal `jitter_offset_ms` |
| OpenHands | 5 + `start/step` | — | — | — | UTC unless named | not documented | — |
| `mcp-cron` | 5 (+ optional 6) | `@hourly` | — | optional | machine local | not documented | — |
| Claude Code (session) | 5 | — | — | — | local | Vixie semantics; no catch-up | up to half the gap, capped 30 min |
| Claude Code (cloud) | 5 | — | — | — | UTC unless `CRON_TZ` | fixed DST bug in 2.1.336 changelog | — |
| Codex | 5 (API); RRULE (UI advanced) | — | — | — | API IANA; UI undocumented | not documented | small random delay |
| Copilot (gh-aw) | 5 or shorthand | `daily`, `every 10 minutes` | — | — | UTC default, optional IANA | not documented | deterministic scattered minute |
| Devin | RRULE (raw or builder) | — | — | — | per-schedule, DST-safe | DST-safe | — |
| Jules | presets | — | — | — | undocumented | — | — |
| APScheduler | 5-class fields | — | `mon`–`sun` | yes | scheduler default / per-job | via tzinfo | `jitter` |
| Temporal | calendar + interval | — | — | — | UTC default, IANA optional | tz-aware | max jitter |

Two semantics traps worth encoding as tests:

- **Day-of-month OR day-of-week** in Vixie cron and croner (OpenClaw documents it; `0 9 15 * 1`
  fires ~5–6 times a month, not once). APScheduler ANDs them. A scheduler that borrows a library
  inherits that library's answer, so it must be stated.
- **DST.** crontab(5) is explicit: "non-existent times, such as the 'missing hours' during the
  daylight savings time conversion, will never match... times that occur more than once... will
  cause matching jobs to be run twice." Every product above either inherits this or silently freezes
  a UTC offset (Factory). Neither is acceptable without a stated policy.

### 4.4 Overlap policy matrix

| Product | Default when the previous run is still going | Queue option | Concurrent option | Kill/replace |
| --- | --- | --- | --- | --- |
| OpenClaw | wait for target session to be idle, hold the occurrence, retry 30s→5m | implicit hold | 8–16 global slots | `run` cancel on remove |
| Cline | "Runs that come due while it is busy wait their turn" | yes, `max-parallel` | `--max-parallel <n>` | `trigger` on demand |
| Goose | **starts anyway** (no guard on the cron path) | no | none | `kill` action |
| LangGraph | `multitask_strategy` (`reject` default for a thread) | `enqueue` | `interrupt`/`rollback` alternatives | `interrupt` |
| Temporal | `Skip` (default) | `BufferOne`, `BufferAll` | `AllowAll` | `CancelOther`, `TerminateOther` |
| APScheduler | new occurrence becomes a misfire | `coalesce` collapses misses | `max_instances` | — |
| Kiro Crew | not documented | — | — | — |
| `mcp-cron` | **overlaps** (no guard) | — | — | `run_task` |
| Warp | "Each execution is independent" | — | — | — |
| Claude Code (session) | waits for the current turn to end, fires once | — | — | — |
| Claude Code (desktop) | skips if the previous run is in progress | — | — | — |
| Codex API | "If the target session is busy, delivery waits until it becomes available" | implicit wait | — | — |
| Devin | runs immediately unless queueing is enabled | `Enable queueing` | `Concurrent runs` | — |
| Copilot gh-aw | `cooldown` skips until a duration has elapsed since the last completed run | — | — | — |
| Cursor SDK | "Each scheduled time starts at most one run" | — | — | skipped on stopped deploy |

### 4.5 Missed-run policy matrix

| Product | Policy | Quoted evidence |
| --- | --- | --- |
| OpenClaw | catch up by default; opt-out | "The default is `false` (catch up)" for `cron.skipMissedJobs` |
| Cline | one catch-up | "queues one catch-up run when it starts again, not one for each missed time" |
| Kiro Crew | skip | "Crew does not replay every missed interval on startup" |
| Cloudflare Think | run the intended occurrence once, no backfill | "does not backfill missed runs" |
| Temporal | catchup window, default 1 year, min 10s | see §3.22 |
| APScheduler | `misfire_grace_time` then `coalesce` | see §3.22 |
| Letta | local one-shots missed after 5 min | see §3.16 |
| Goose, `mcp-cron` | next tick / next poll | code inspection |
| Claude Code (desktop) | one catch-up, latest miss only | "exactly one catch-up run for the most recently missed time and discards anything older" |
| Claude Code (session) | none | "No catch-up for missed fires" |
| Codex, Jules, Cursor dashboard | undocumented | — |
| Devin | undocumented (cloud-hosted) | — |

### 4.6 What a run produces, and where it goes

Three consistent patterns:

1. **Run = session.** OpenHands (conversation per run), Cline (new session per trigger), Kiro Crew
   (persistent or fresh session), Goose (recipe session), Letta (new conversation by default),
   Codex (new chat per standalone run). This is the pattern Evener already has the machinery for:
   a scheduled fire becomes a session/turn, and the existing transcript, attention, and connection
   rails carry the result.
2. **Run = inbox item.** ChatGPT Scheduled, Manus Updates, Codex Scheduled, Cowork Scheduled. The
   run is a row with a result and an unread indicator; the user reviews in bulk. This is a delivery
   *projection*, not a different execution model.
3. **Run = external artifact.** Warp/OpenHands/Kiro web open a PR; OpenClaw `announce` writes into
   a chat transcript; `webhook` posts a finished payload. For a coding agent, a PR is a natural
   artifact because the diff is the review surface.

### 4.7 Ten practices that separate the good designs

1. **Own the schedule outside the execution process.** Every durable scheduler is a separate
   service, hub, or store; the process-bound ones (`job_watch`, Claude Code `/loop`, Copilot CLI
   `/every`) lose runs, and the in-process ones (Goose, `mcp-cron`) can overlap them.
2. **Store one job record and reconcile at startup.** OpenClaw stores `nextRunAtMs`,
   `startupCatchupAtMs`, and a `runningReceiptId`; Cloudflare Think stores only the next one-shot and
   re-arms. Both survive a crash without replaying the whole calendar.
3. **One flat job object behind an action enum.** Goose's `manage_schedule` and OpenClaw's
   `automations` prove that create/list/update/pause/delete can be one tool without a schema per verb.
4. **Take an IANA zone per job and compute in it.** Compute the next occurrence in the zone, store
   UTC instants, and document DST: skip non-existent times, run a repeated time once.
5. **Give every occurrence an idempotency key.** Cloudflare's handler receives `idempotencyKey`
   for exactly this; the durability papers show what happens without it.
6. **State the overlap policy.** Default skip (Temporal), or queue-one (Cline), or a session-idle
   wait (OpenClaw). "It depends" is how Goose ends up overlapping itself.
7. **Bound catch-up.** One catch-up run (Cline, Cloudflare) beats replaying every missed slot
   (APScheduler with coalescing off).
8. **Create enabled and force one real run.** OpenClaw calls the disabled-pending-approval job "a
   silent non-outcome"; Manus and ChatGPT both expose a test run.
9. **Make history first-class.** Per-run status, delivery receipt, duration, trigger, and the
   output handle; retention stated (OpenClaw 7 days / 2,000 rows).
10. **Treat unattended runs as a privilege boundary.** Cline auto-approves every tool call; Kiro
    Crew says the run "never carries per-run trust"; OpenClaw has a host-exec kill switch. Decide
    explicitly what an unattended run may do.

### 4.8 Antipatterns observed in the wild

- **Timer in a live process.** `job_watch`, Claude Code `/loop`, Copilot CLI `/every`: a restart
  silently ends it; nothing re-arms it.
- **Silent local time.** Goose, Cline, `mcp-cron`: the same expression fires at different instants
  on a laptop and a server.
- **Natural language frozen to a UTC offset.** Factory: "9am PST" is wrong for half the year.
- **Overlap by construction.** Goose and `mcp-cron` start a second run regardless of the first.
- **Cron as polling.** A short interval to "check if something changed" spends tokens on nothing;
  OpenClaw's tool description counters it with "Never model-poll."
- **Context accretion.** A persistent session per job grows until compaction loses the thread;
  Letta and Manus both default to a fresh conversation for this reason.
- **A disabled job waiting for approval** that no one ever approves (OpenClaw's stated
  "silent non-outcome").

### 4.9 Many sessions, one scheduler

Most products here give one user one scheduler, so "two sessions managing the same jobs" is
answered by accident. Where it is answered, two mechanisms are separate: a **single writer** for the
store, and an **authority model** for who may see and change whose job. A scheduler can be correct
on the first and silently wrong on the second.

**Single writer.** OpenClaw's Gateway takes exclusive ownership of the state database ("Once
Gateway startup holds exclusive state ownership...") and an agent session never touches the file,
it calls `automations`. Cline does the same with a local hub process and adds a global cap: "The hub
runs at most 10 scheduled executions at once across all schedules." Evener gets this half for free
from D1. The counter-example is Goose, which shares `~/.local/share/goose/schedule.json` between
every session in one home directory, and whose cron path sets `currently_running` but never checks
it.

**Authority.** OpenClaw is the only product in the survey that documents one:

| Rule | Evidence |
| --- | --- |
| A job records a human owner and an effective agent | `ownerProfileId`, `effectiveAgentId` |
| Editing needs owner access; admins may edit anything | "An automation's owner needs automation access to edit it. Admins can also edit it." |
| An admin turn manages any job regardless of creator or channel | "Any turn admitted with `operator.admin` can ask the agent to list, inspect, update, run, or remove any existing automation on that Gateway, regardless of its creator or channel." |
| A model turn stays in its caller's scope unless policy widens it | `tools.gatewayPolicy.automations.scope: "caller"` |
| Management is a capability, not a standing right | "Each operation uses a one-use grant that expires after 60 seconds and remains bound to that exact active run"; owner membership is rechecked "immediately before a mutation commits" |
| Edits are revision-checked | "The owner checks its captured configuration revision before applying the change; a changed definition requires a fresh inspection." |
| Repeated declarations are idempotent | `declarationKey`; routine reconciliation preserves stopped jobs and failure streaks, and `enabled: true` is the explicit revive |
| Visibility follows the conversation | "Conversation automation views use the conversation's physical key and selected agent"; another agent's `global` conversation keeps its own jobs |
| Orphans are named, not dropped | "The dialog names linked jobs" before archiving a session that owns some; "A deleted owner stops the next scheduled run", and an administrator can reassign the owner |

**Targets contend too.** Two schedules pointed at one session is a concurrency problem the overlap
policy does not cover, because that policy is per job. Every product supporting an existing-session
target serializes at the session: OpenClaw waits for the conversation to be idle, the Codex API
"waits until it becomes available", LangGraph defaults a thread to `multitask_strategy: reject`.
None queues a second concurrent turn into a live session.

**What no product does.** None takes a lease on a job while a session edits it; the revision check is
the strongest mechanism found, and it only detects the conflict. None caps how many jobs one creator
may accumulate — Claude Code's 50-tasks-per-session limit is per session, so a model can schedule its
own re-entry from a new session each time.

---

## 5. Academic literature

Method: 13 arXiv API queries, 28 abstract pages loaded, every quote below machine-checked as an
exact substring of its page. Coverage verdict: **no paper evaluates a cron-scheduled coding
agent.** The closest primary work is a position paper that names "Scheduled" as a proactivity
tier and an unevaluated industrial report that runs cron-job agents on a real repository. The
transferable results are in durability and retry semantics.

### 5.1 Framing: what a schedule is for

**Proactive Agent: Shifting LLM Agents from Reactive Responses to Active Assistance** (2410.12361,
2024). Predicts a next task from real human activity events and filters it with a learned
accept/reject reward model. The mechanism is self-initiated from context, not a clock, but it is
the source of ProactiveBench and the accept/reject evaluation frame any scheduled job needs:
"In this paper, we tackle the challenge of developing proactive agents capable of anticipating
and initiating tasks without explicit human instructions."

**Foundations of Proactive Agents** (2609.37267, 2026). The only paper that treats *activation
trigger* and *processing timing* as separate design axes: "a design space organized around five
dimensions: task scope, anticipation horizon, activation trigger, processing timing, and
intervention depth". Its human study finds "participants show sharp trust declines after
intervention misalignment despite correct outcomes, and prefer sleep-time assistance, even when
imperfect, to preserve ongoing focus" — the argument for background runs and quiet delivery.

**Always-On Agents: A Survey of Persistent Memory, State, and Governance** (2606.30306, 2026).
Says the schedule itself is durable state: "the operative system includes retrievable memories,
but also task ledgers, permissions, credentials, commitments, provenance and audit records,
shared state, trigger conditions, and externally committed effects". Its finding that the field
over-invests in accumulation and under-invests in governance, recovery, and relinquishment is the
warning for a first cron implementation: firing is the easy half.

**Agentic Coding Needs Proactivity, Not Just Autonomy** (2605.06717, 2026, position paper). The
most on-target paper: "Coding agents are rapidly changing the landscape of software development,
moving from inline completion to autonomous systems that edit repositories, open pull requests,
respond to issues, and run scheduled or webhook triggered routines across the development life
cycle." It proposes a three-level taxonomy (Reactive, Scheduled, Situation Aware) and argues the
metric that matters is the insight policy, not run count.

### 5.2 Coding-agent evidence

**Instant Software Factories** (2610.36254, 2026). The only paper that runs cron-scheduled coding
agents on a real repository, and it is explicitly unevaluated: "an instant software factory uses
only two coordination inputs, a swarm of cron-job agents with standing objectives and a shared
communication board, such as GitHub, where agents coordinate through the traces they leave."
Reported associations over 15–17 days: 15x daily merges, agents filed 95% of new issues, and at
least 5.6% of "fixed" issues were later found wrongly fixed. Treat as observation, not evidence.

**Active-SWE** (2608.04682, 2026). Benchmarks proactive bug fixing without issue reports: 1,663
tasks, six bug categories, eight languages. "most state-of-the-art coding agents struggle with
proactive bug-fixing tasks". This is the task content of a nightly run, and its failure modes
(several bugs at once, false positives) are what a scheduled job will actually hit.

**Need Help? Designing Proactive AI Assistants for Programming** (2410.04596, CHI 2025) and
**Assistance or Disruption?** (2502.18658, 2025). Controlled studies of unsolicited coding help.
The latter: "proactive agents increase efficiency compared to prompt-only paradigm, but also
incur workflow disruptions" — with presence indicators and context mitigating the disruption.
Design consequence: a scheduled run should default to a digest and silence, not a notification
per fire.

**An Empirical Study of Proactive Coding Assistants** (2605.05700, 2026). 1,246 developers over
three days. "current approaches remain far from reliable under real IDE traces, suggesting that
simulation-based evaluation can overestimate real-world performance." Evaluate schedules against
real repo history, not synthetic activity.

**Deep Researcher Agent** (2604.05854, 2026). An always-on loop with a cheap non-LLM monitor that
only spends tokens when state changes: "a monitoring paradigm that incurs zero LLM API costs
during model training by relying solely on process-level checks and log file reads"; 500+
cycles over 30+ days at $0.08 per 24-hour cycle. The operational template for an overnight job.

### 5.3 Durability, retry, and scheduling semantics

**Resume Means Resume** (2608.03836, 2026). TLA+-checked conformance contract measured against
LangGraph 1.2.9, CrewAI 1.15.2, and pydantic-graph. The finding that matters: "LangGraph 1.2.9
durably records a second resume value and never consults it, persists schema-invalid state
silently, and re-executes durably recorded work after a real SIGKILL: exactly-once across
interrupts, at-least-once across crashes, on one API." And the concurrency result: "k processes
resuming one parked interrupt fire the gated effect k times, saturation 1.0 in 36 of 40 cells,
and the failure crosses hosts." Fix shape: a shared-store consume-once claim before any effect.

**Permission to Retry** (2610.31916, 2026). Separates four obligations: "Checkpoint state,
permission to dispatch, evidence of an external effect and permission to reconcile are distinct
obligations." Blind cached retry (30/336 histories) loses to revalidate-before-retry (36) and
stable-key retry (31). A scheduled job that re-runs a failed fire must check authority and
outcome separately.

**FAME** (2601.14735, ICWS 2026). Checkpoint, suspend, resume on callback instead of holding a
process: "FAME checkpoints agent and orchestrator state, suspends execution and resumes from
callbacks without billing idle waits." The cost argument for event-driven resumption.

**FlashScript** (2610.33876, 2026). Compiles a successful recurring run into a neuro-symbolic
program so repeated runs are identical: "the NSPs were correct and made identical tool calls on
every run, using about 70 times fewer input tokens and a third of the runtime." The case against
re-prompting the same agent per fire when the task is stable.

**Sleep-time Compute** (2504.13171, 2025). "models to 'think' offline about contexts before
queries are presented", with a SWE case study; the quantified version of "run it at 3am".

### 5.4 Evaluation and self-scheduling

**ProEvent** (2607.17701, 2026) scores response *timing*: "evaluates proactive agents on response
timing, single-step response correctness, and multi-step response correctness", and reports "even
GPT-5.1 only reacts correctly in 26.7% of scenarios" plus a tendency to "overact". **AutoBuddy**
(2611.12393, 2026) frames always-on work as discovering obligations in a workspace. **Proactive
Memory** (2610.36967, 2026) learns recurring regularities and validates them before acting.

**STEPS** (2608.01949, 2026, deployed at Douyin) is the clearest published alternative to cron:
"the system decides not only whether to send a push, but also when to invoke itself again". It
names the cron dilemma directly: "fixed-interval triggering methods that periodically poll the
system, creating a strict dilemma between excessive computational overhead and diminished optimal
timing capture". Reports 79.42% compute reduction from a filter agent.

### 5.5 Security and silent failure

**Sleeper Channels and Provenance Gates** (2605.13471, 2026) is the security model for a cron
feature: "an untrusted input to one surface persists as a memory, skill, scheduled job, or
filesystem patch, then fires later through a different surface with no attacker present", with a
confused-deputy cron attack walked through OpenClaw at a pinned commit. Defense keys on a
canonical action-instance digest with one-shot owner attestations.

**Channel Fracture** (2606.04896, 2026) documents silent delivery failure in a production agent
deployment, first instance "cron memory injection blocked by scheduler barriers", and reports
zero failure rates under a 13-dimension verification protocol versus 69–98% without. A cron that
fires but whose output is dropped without an error is the failure class to test for.

### 5.6 What the literature implies for Evener

- A clock is a legitimate trigger only when the task is stable; otherwise pair it with a value
  gate or an event trigger.
- Specify overlap, missed-run, and dedupe semantics before writing the scheduler.
- Keep the run history and the job definition as primary data, with provenance.
- Prefer a durable claim per slot over "the timer usually fires once".
- Deliver quietly; measure whether the run was worth doing, not how many ran.
- Treat scheduled jobs as an injection surface: a prompt saved today runs tomorrow under the
  owner's authority.

---

## 6. Failure modes to design against

| Failure | Mechanism | Guard |
| --- | --- | --- |
| **Silent stop** | Timer lived in the session process; restart cancels it (Evener's `job_watch`) | Hub owns schedule; reconcile on start |
| **Double fire** | Restart, clock jump, or two hub processes both see a due slot | Claim `(schedule_id, slot)` durably before dispatch |
| **Lost fire** | Process dies between claim and dispatch | Run record `claimed`; restart marks `interrupted` and applies a stated policy |
| **Overlap** | Run outlives its interval (Goose, `mcp-cron`) | Default `skip`, with `queue` opt-in |
| **Missed-run storm** | Catch-up replays every slot after a weekend offline | `catch_up: one`, bounded by a grace window |
| **Wrong-hour fire** | Host-local cron, or NL frozen to a UTC offset (Factory) | Store IANA zone; compute in it; test DST |
| **Unattended privilege** | Run auto-approves a destructive tool | Explicit unattended-approval mode + per-job tool allowlist |
| **Injected schedule** | Agent creates a job from untrusted content; it fires later (arXiv 2605.13471) | Provenance on `created_by`; show model-created jobs; require confirmation for first fire |
| **Context accretion** | Persistent session per job grows without bound | Fresh session default; reuse opt-in with compaction |
| **Stale work** | Run starts 40 minutes late against a changed repo | Grace window; state the intended slot in the prompt; worktree isolation |
| **Silent delivery loss** | Run completes but output never reaches the user (arXiv 2606.04896) | Delivery receipt per run; unread indicator like Codex/ChatGPT |

---

## 7. Design for Evener

The evergreen product guide describing the implemented hub-global scheduled
jobs architecture is [`docs/product/scheduled-jobs.md`](../product/scheduled-jobs.md).
This section preserves the initial design exploration and reasoning.

### 7.1 Decisions

| # | Decision | Choice | Why |
| --- | --- | --- | --- |
| D1 | Who owns schedules | The hub, in a durable store beside `hostops` | Sessions and `job_watch` timers die with the process; the hub is the only always-on owner |
| D2 | Trigger grammar | cron (5-field + descriptors) and `every <duration>` and `at <ISO-8601>`, with an IANA `timezone` | Cron covers wall-clock work; `every`/`at` cover the two cases cron expresses badly |
| D3 | Job body | inline `prompt`, optional `command`, optional `skill` | No recipe file needed for v1; a skill reference covers reuse |
| D4 | Target | `session` (fresh by default, `reuse` opt-in) or `shell` | Both are things the hub can already launch |
| D5 | Overlap | `skip` default, `queue` (one), `allow` | Temporal's default and the least surprising for coding work |
| D6 | Missed run | `one` catch-up inside a grace window, default grace = min(2 × interval, 6h) | Matches Cline/Cloudflare; avoids replay storms |
| D7 | Delivery | The run is a session; `notify: digest` (default) or `each` | Quiet by default; the product studies show unsolicited output disrupts |
| D8 | Approval | `unattended: auto` for the job's allowed tools, `ask` becomes `deny` with a recorded reason | Somebody must decide what an unattended run may do; Cline and Kiro make this explicit |
| D9 | Provenance | `created_by` distinguishes user, model, and spec file; model-created jobs are listed and badged | A schedule is a durable injection surface |
| D10 | Multi-host | v1 schedules run on the hub host; a `host` field is reserved | Remote execution is a later problem, and pretending otherwise adds failure modes |
| D11 | Multi-session authority | `Revision` on every job, checked on update; owner is the creating session; admins edit anything | Once a second Manager exists, `created_by` records provenance without restricting anything; the revision check is the only conflict detection found in the survey |
| D12 | Run history | Run = session; the scheduler keeps `last_slot` and live claims, not a log; `keep_runs` (default 20) bounds retained claims | systemd keeps one stamp per unit and the journal is the history; a scheduler-owned log duplicates the transcript and then needs compaction |
| D13 | Failure handling | A repair turn into the creating session, with a notification as the fallback | OpenClaw's design: the session that asked for the job is the one that can fix or reschedule it |
| D14 | Run worktree | `worktree: ephemeral`; delete it when the run ends and the tree is clean, keep it when dirty; the branch always survives | The branch is the review surface; the worktree is scratch, and a daily job otherwise leaves 365 of them |
| D15 | Duplicate suppression | `declaration_key` upsert, plus a same-name/same-trigger hint that returns the existing job | A model asked twice should not create twins, and the key is the reconciliation handle spec files will need |
| D16 | Schedule definitions | One TOML file per job under `schedules/`, written by the tool and watched by the hub | Crontab, systemd units, and CronJob manifests make declarative text the source of truth; a state file cannot lose intent that lives in a file |

### 7.2 Data model

```go
// schedules/<id>.toml — the source of truth for what should happen.
type Schedule struct {
    ID        string    // sch_<base32>; also the filename
    Name      string
    Enabled   bool
    Trigger   Trigger   // exactly one of Cron, Every, At
    Timezone  string    // IANA, always stored, never implied

    Target    Target    // session | shell
    Prompt    string
    Command   string
    Skill     string
    Model     string
    Effort    string
    Cwd       string
    Worktree  string    // none | ephemeral
    Session   SessionTarget // fresh | reuse:<session-ref>

    Overlap   string    // skip | queue | allow
    CatchUp   string    // none | one
    Grace     time.Duration
    Notify    string    // none | digest | each
    Approval  string    // auto | deny
    MaxRun    time.Duration
    KeepRuns  int       // run claims retained for this job, default 20

    CreatedBy string    // user:<id> | model:<session-id> | file
    CreatedAt time.Time
    UpdatedAt time.Time
    Revision  string    // content hash of the file; a hand edit changes it, so a stale update fails
}

// schedule_state.json — the only mutable runtime state. Nothing derived is stored.
type ScheduleState struct {
    ID         string
    LastSlot   time.Time // the most recent slot handled, claimed or skipped: the stamp file
    FailStreak int
    PausedBy   string    // "" | "fail_streak" | "user"
    Claims     []Claim   // unexpired in-flight runs; this is the mutex
}

type Claim struct {
    RunID          string
    Slot           time.Time // the occurrence this run stands for, UTC
    IdempotencyKey string    // sha256(schedule_id || slot)
    SessionID      string
    JobID          string    // shell target
    StartedAt      time.Time
}
```

Three stores with three jobs:

- `schedules/<id>.toml` is declarative intent, one file per job, like a systemd unit or a CronJob
  manifest: reviewable, diffable, hand-editable, and written atomically by the `schedule` tool and
  the UI. The hub watches the directory and reconciles; a file that fails to parse leaves the
  previous definition in force and shows up in doctor. Hand-written jobs get `created_by: file`.
- `schedule_state.json` is the only mutable runtime state: `last_slot` per job, the failure streak,
  and unexpired claims. A claim is one record write plus fsync before dispatch; that write is the
  mutex. Losing this file loses where we are, not what should happen: next run is derived from the
  definition and `last_slot`.
- History is the session a run creates. `runs` joins claims to `SessionID`; the scheduler writes no
  narrative. `keep_runs` bounds retained claims per job, and the sessions obey the hub's ordinary
  retention.

`next_run_at` is derived on load and after every dispatch, never stored: a stored next run rots
after a tzdata update, a clock jump, or a hand edit. systemd's timer keeps one timestamp file per
unit and derives everything else; this is the same shape.

### 7.3 Model-facing tool

One tool, `schedule`, available to Manager sessions only (same gate as `session_control`), with an
action enum. Shape follows Goose's `manage_schedule` because it is the most compact form found.

```jsonc
{
  "name": "schedule",
  "description": "Create and manage scheduled runs on this hub. A schedule fires a prompt into a new or existing session, or runs a shell command, on a cron, interval, or one-shot trigger. Times are wall-clock in the job's IANA timezone.",
  "input_schema": {
    "type": "object",
    "required": ["action"],
    "properties": {
      "action": {"type": "string",
        "enum": ["list","get","create","update","pause","resume","delete","run_now","runs"]},
      "id": {"type": "string"},
      "job": {
        "type": "object",
        "properties": {
          "name":        {"type": "string"},
          "declaration_key": {"type": "string", "description": "Upsert key: create with a key that already exists updates that job instead of adding a twin."},
          "cron":        {"type": "string", "description": "5-field cron in the job timezone, e.g. '30 8 * * MON-FRI'. Descriptors @daily, @hourly, @weekly, @monthly are accepted."},
          "every":       {"type": "string", "description": "Interval such as '15m', '6h', '1d'. Mutually exclusive with cron and at."},
          "at":          {"type": "string", "description": "One-shot ISO-8601 timestamp with offset, or a local wall time in `timezone`."},
          "timezone":    {"type": "string", "description": "IANA zone, e.g. 'America/Los_Angeles'. Defaults to the hub host zone."},
          "prompt":      {"type": "string"},
          "command":     {"type": "string"},
          "cwd":         {"type": "string"},
          "worktree":    {"type": "string", "enum": ["none","ephemeral"]},
          "session":     {"type": "string", "description": "'fresh' (default) or 'reuse:<ref>'."},
          "model":       {"type": "string"},
          "effort":      {"type": "string"},
          "overlap":     {"type": "string", "enum": ["skip","queue","allow"]},
          "catch_up":    {"type": "string", "enum": ["none","one"]},
          "grace":       {"type": "string", "description": "Max lateness for a catch-up run, e.g. '2h'."},
          "notify":      {"type": "string", "enum": ["none","digest","each"]},
          "approval":    {"type": "string", "enum": ["auto","deny"]},
          "enabled":     {"type": "boolean"},
          "max_run":     {"type": "string", "description": "Runtime cap, e.g. '45m'."}
        }
      },
      "limit":  {"type": "integer", "default": 20},
      "offset": {"type": "integer"},
      "if_revision": {"type": "string", "description": "Required on update: the revision the caller last read."}
    }
  }
}
```

Rules for `update`: omitted fields keep their value; `null` clears an optional field (OpenClaw's
convention, which avoids read-modify-write races). `update` also takes `if_revision`; a mismatch
returns the current job so the caller re-reads instead of overwriting (OpenClaw's revision check).
`create` returns the resolved next three runs so the model can show the user what it actually
scheduled — the OpenHands/Cline "preview upcoming" idea, and the fix for the natural-language
timezone drift Factory documents. `create` with a `declaration_key` is an upsert: the existing job
is updated, `enabled` and `fail_streak` survive unless the call sets them, and the response says
whether it created or updated (OpenClaw's reconciliation rule). A `create` with no key still warns
when name, target, and trigger match an existing job, returning that job so the caller can choose to
reuse it.

**Do not** expose `schedule` to every worker session. A worker that can create a durable job can
schedule its own re-entry, which turns one runaway turn into a self-sustaining loop.

### 7.4 Scheduler loop

```mermaid
flowchart TD
  Start[Hub start] --> Load[Load definitions + state]
  Load --> Recon{Unfinished runs?}
  Recon -- claimed/running --> Mark[Mark interrupted, apply policy]
  Recon -- none --> Arm
  Mark --> Arm[Compute next_run_at for each enabled job]
  Arm --> Wait[Wait on min-heap timer or store change]
  Wait --> Due{Due?}
  Due -- no --> Wait
  Due -- yes --> Claim[Write run=claimed, fsync]
  Claim --> Overlap{Previous run live?}
  Overlap -- skip --> Skipped[run=skipped]
  Overlap -- allow --> Dispatch[Dispatch: session or shell]
  Overlap -- queue --> Wait2[Wait for completion]
  Wait2 --> Dispatch
  Overlap -- previous finished --> Dispatch
  Dispatch --> Done[run=completed/failed]
  Done --> Next[Compute next occurrence]
  Next --> Wait
```

Concrete rules:

- Compute the next occurrence in the job's IANA zone, store instants in UTC. Recompute after every
  fire rather than incrementing, so a clock jump cannot drift the calendar.
- One timer for the earliest due job (min-heap), reset on store change; never a 1s poll.
- Claim before dispatch: write the claim (slot, idempotency key) into `schedule_state.json` and
  fsync. A second hub process, a restart, or a duplicate tick loses the race on that key.
- Optionally add 0–60s jitter for schedules that share a wall-clock time (OpenClaw staggers
  top-of-hour jobs by up to 5 minutes).
- On restart, a `claimed` run with no `started_at` older than 2 minutes becomes `interrupted` and
  is retried once, then `failed`. A `running` run whose session still exists is reattached, not
  restarted.
- Stop on shutdown: stop arming, let in-flight runs reach a terminal record for up to 10 seconds,
  then leave them `running` for restart reconciliation.

### 7.5 Time semantics

- 5-field POSIX cron, with `@daily`, `@hourly`, `@weekly`, `@monthly` descriptors.
- Day-of-month and day-of-week follow Vixie OR semantics; document it in the tool description
  (`0 9 15 * 1` fires on the 15th *and* every Monday) and test it.
- DST: a nonexistent local time is skipped (crontab and `robfig/cron` behavior, so a job never shifts onto a real later slot); a duplicated local time fires once, on the earlier offset. Both are unit-tested against `America/New_York` and `Australia/Lord_Howe` (30-minute
  transition).
- `every` is measured from completion, not from the previous start. OpenClaw's `pacing` measures
  from completion; a fixed-interval ticker measures from the previous start. Pick one and state it,
  because the two diverge as soon as a run is slower than its interval.
- A run records the `Slot` it stands for, not just `StartedAt`, so a late run can say "the 08:30
  run started at 09:12".

### 7.6 Execution and permissions

**Session target.** Reuse the existing start-session path used by `session_control`:
create a session with `origin: schedule:<id>`, send the prompt as the first turn, and link
`run.SessionID`. `reuse:<ref>` sends the prompt to an idle session; a closed or crashed session is
cold-resumed first. `fresh` never inherits yesterday's context, which is the Letta/Manus default
and the right one for coding hygiene. An archived session is a valid target and wakes like any
other: archive is a population and attention state, not the end of the session's life. Only a
session removed outright ends the job's ability to fire; that run records `target_missing` and the
Schedules page offers to re-point the job. Resuming an archived session leaves the archive in
place, so a run that ends needing the user surfaces through the run's notification rather than by
pulling the session back into Live.

**Worktree.** `worktree: ephemeral` creates a worktree per run under the hub's worktree root and
deletes it when the run ends: it commits any uncommitted change to the run's branch first, and keeps
the worktree instead when the tree cannot be cleaned. The branch always survives, because the branch
is what a reviewer reads; the worktree is scratch. `none` runs in `cwd`.

**Shell target.** Run through `execenv` with `cwd`, a runtime cap, and captured output; the run
record holds the job id and the transcript ref.

**Unattended approval.** `auto` grants exactly the tools the job's launch profile allows and
treats any `ask` as `deny` with `reason: approval_required`; `deny` refuses all mutating tools. No
scheduled run may answer an `ask_user` question — it records the question and ends, and the
question surfaces through the ordinary attention rail. This is the Kiro Crew rule ("Cron runs are
unattended by definition") made explicit.

**Budget.** `max_run` caps wall clock; the run records tokens/cost from the session usage. A
consecutive-failure counter pauses the job after N failures (Factory does 5; Kiro Crew has
`--auto-pause-after`) and notifies once.

### 7.7 Delivery and UI

- Every run is a session, so the transcript, attention, and connection rails need no new
  machinery. `notify: digest` adds a single hub notification when a run produced a finding (files
  changed, a question pending, or a failure); `each` notifies per run; `none` is silent.
- The session Overview gains a **Schedules** section only for sessions created by a schedule,
  showing the originating job and its next run. A hub-level Schedules page lists jobs, next five
  runs, last runs with status and duration, and pause/run-now/edit/delete.
- Model-created jobs are badged with their creating session, so the user can see what the agent
  scheduled on their behalf. This is the provenance gate the injection paper asks for.
- The job card reuses the existing job/task card vocabulary; no new widget without asking Jesse.

**Repair turn.** A job that fails terminally, or pauses itself after its failure streak, sends a
repair request into the session that created it: one hub-originated turn carrying the job id,
trigger, prompt, target, and last error, with the error marked as untrusted data. That turn can
`update` the job (revision-checked), `resume` it, or disable it. A job with no live creator, and a
repair turn that fails or finds nothing to say, fall back to the ordinary failure notification.
This is OpenClaw's design, and the reason to copy it: the creator usually knows whether the job is
wrong, the target is wrong, or the work is done.

**Doctor.** The doctor report gains a read-only Schedules section: enabled jobs whose `next_run_at`
is older than the grace window; runs stuck in `claimed` or `running` past `max_run`; jobs whose
target session no longer exists; jobs paused by the failure streak, with the count; and the segment
count with its date range. It reports and does not repair; the Schedules page or the `schedule` tool
performs the fix.

### 7.8 Tests

| Test | What it proves |
| --- | --- |
| Cron parser table (descriptors, DOW names, DOM/DOW OR, invalid, leap day) | Grammar is correct and errors are synchronous |
| DST spring-forward and fall-back per zone, including a 30-minute zone | No missed or doubled fire |
| Restart mid-run: kill the hub between claim and dispatch | Exactly one `interrupted`, at most one retry |
| Two schedulers on one store | Exactly one claim per slot |
| Two sessions update one job | `if_revision` mismatch returns the current job; no silent overwrite |
| State file lost | Definitions still load and next run is derived from `last_slot` |
| Restart after a completed run | `last_slot` stops the same slot firing twice |
| Repair turn | A failure reaches the creator with the error marked untrusted; an edit from that turn is revision-checked |
| Ephemeral worktree | A clean run's worktree is gone and its branch remains; a dirty one is kept |
| Three missed daily slots | Exactly one catch-up, standing for the latest slot |
| Long run crosses the next tick | `skip` records `skipped`, `queue` runs once after |
| `reuse` target while the session is active | Overlap policy applies, not a concurrent turn |
| Unattended tool that would `ask` | Denied with a recorded reason; run ends cleanly |
| Model creates a job from untrusted content | Badged and listed; no silent execution |
| Fake clock | All of the above without sleeping |

Evener already has a `clock` abstraction in the job manager (`jm.clock.NewTicker`), so the
scheduler should take the same interface and run these tests at 1000× speed.

### 7.9 Phasing

**Phase 1 (core, the thing to build first).** Per-job TOML definitions with directory reconcile +
state store + cron/TZ + session target (fresh) + `skip` overlap + `one` catch-up +
`list/create/pause/resume/delete/run_now/runs` + `declaration_key` + hub RPC + CLI.
~1,060–1,640 production lines including tests, if the cron parser is a small in-repo package over
`robfig/cron`'s parser or a hand-written 5-field parser.

**Phase 2.** Shell target, ephemeral worktrees, digest delivery, hub UI page, model-created jobs with
badges, failure auto-pause, repair turns, the doctor section.

**Phase 3.** Event triggers (forge webhooks, file changes), spec files in the repo, adaptive
intervals (`pacing.min/max`), and a compiled-run mode for stable jobs (FlashScript's argument).

### 7.10 Open questions for Jesse

1. **Who may create a job?** User only (UI/CLI) is safest; model-created schedules are the useful
   case but need the badge and confirmation above. Which do you want in v1?
2. **Name.** `schedule` (verb and noun collide), `cron`, `routine`, or `automation`. OpenClaw
   moved from `cron` to `automations` while keeping the alias, which suggests the noun users reach
   for is not "cron".
3. **Scope.** Resolved: hub-global, under `<HubStateRoot>/schedules/`. Per-project schedules that
   live with the project directory (the Cline model) are deferred to phase 3.
4. **Default target.** Fresh session per run (clean, costly) or reuse one session (cheap, accretes
   context). OpenClaw and Letta default to isolated/new; Cline and Kiro Crew default to persistent.

### 7.11 Scale estimate

| Piece | Lines (prod) |
| --- | --- |
| Schedule definitions (TOML, directory watch, reconcile) | 80–120 |
| Runtime state (last slot, claims, failure streak) | 80–120 |
| Trigger parsing + next-occurrence (cron, every, at, TZ, DST) | 250–400 |
| Scheduler loop, claims, restart reconciliation | 250–350 |
| Execution adapters (session fresh/reuse, shell) | 150–250 |
| Hub RPC + CLI | 150–250 |
| Tool schema + validation | 100–150 |
| Repair turn + doctor section | 80–120 |
| **Total** | **1,140–1,760** |

