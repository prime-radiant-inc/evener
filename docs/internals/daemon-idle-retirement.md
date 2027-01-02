# Daemon idle retirement

A daemon that the Hub launches retires itself after an hour of *proven*
inactivity, so long-running idle sessions stop holding a process, a listener and
a runtime tree. For native sessions, the saved root stays resumable, and
the next message to the same session starts a replacement that restores the same
identity.

[ACP workers](../../cmd/evener/serve_acp_retirement.go) use the same timer,
admission rules and ownership checks. An unarchived live vendor session
requires advertised resume support and a saved vendor ID to retire. The
Hub sends the timeout and archive decision to the exact owner over AppWire
after start or resume rendezvous. Only an explicit
archive decision lifts that requirement; unarchiving restores it. Before
giving up a live root or child that cannot resume, the worker verifies its
exact generation against the Hub's saved archive decision. A missing or
unconfirmed decision reopens admission and rearms the idle timer. Turns,
queued input, questions and unfinished delegate work still block retirement.
Tools hosts retain startup hook context and stops until the first prompt.
A parent-driven child can leave queued job completions for resume when its
journal can replay each exact generation. Pending current-task and tasks-done
reminders must match the steering queue that resume restores. Other steering,
watches and retries still block.
Retirement preserves the journal for resume or history-only access.

The mechanism is daemon-owned. The daemon runs its own idle timer; the Hub
observes and recovers, and never signals a process to retire it. Detached
external processes (shell jobs, delegates' worktrees) keep their existing
independent lifetime — retirement does not sweep them away. Session scratch is
kept across retirement and the resumed session reopens it; the temp directory,
with the redirected caches in it, goes. Scratch is deleted when the hub archives
or deletes the session.

## Configuration

The Hub's timeout lives in `hub.toml`:

```toml
# hub.toml; affects subsequently spawned or resumed daemons only.
daemon_idle_timeout = "1h"
# Set "0s" to disable automatic retirement, not to select the default.
```

A directly-run `evener serve` defaults to *disabled* and stays resident:

```sh
# Standalone remains resident by default.
evener serve --daemon-idle-timeout=0s
# Explicit standalone opt-in.
evener serve --daemon-idle-timeout=30m
```

Both surfaces accept a Go duration string. Negative or malformed values are
rejected before the daemon opens its listener.

Settings → Hub shows both the Hub default and each daemon's reported *effective*
timeout, which is what the daemon actually armed. A Hub TOML change affects
subsequently spawned or resumed daemons; it does not retune a daemon that is
already running. One runtime adjustment applies to running compatible daemons:
archiving a session sends `evener/daemon/idle-timeout/set` to shorten its
compatible daemon's idle timeout to 1 minute (or keeps the hub default if
already shorter — even overriding `daemon_idle_timeout = "0s"`), and
unarchiving restores the hub's configured timeout. The decision belongs to the
conversation: after a `/clear` it reaches the daemon that serves the replacement
session, also when that daemon was started later. An older daemon of the replaced
session that is still ending keeps its timeout. `0s` means "no timer", never
"use the default": an omitted field and an explicit `0s` stay distinct.

The snippets above illustrate the lifecycle flags only. In a reader's
environment they supplement the normal `evener serve` invocation (which also
needs model/provider configuration); they are not claimed to be credential-free
runtime tests.

## What counts as inactivity

Retirement requires an hour of *continuous proven* inactivity — eligibility is
measured from the most recent settled instant, and any admitted work restarts
the full interval rather than consuming the remainder.

Work that resets the interval:

- turn execution, including provider and tool rounds, compaction, cancellation
  and settlement still in progress;
- accepted input: durable starts, pending executions, steering, queue/drain
  operations, reserved mutations;
- autonomous work: goals and continuations, notifications, naming and
  maintenance tasks, delivery/attention retries;
- human decisions: outstanding questions and sandbox escalations;
- shell jobs, watches, delegate work and environment work (worktree and sandbox
  operations) that are not yet settled;
- persistence that is unsaved, unflushable or unreadable.

Recorded `SessionStart` startup reminders are history, so an idle native root
can retire before its first prompt. Unrecorded reminders and a pending
`continue: false` stop still block retirement until consumed.

Passive viewing is ignored. Discovery, status, transcript/history reads, list
calls, subscriptions and polling a mounted Settings → Hub section never extend
residency. A long-lived subscription receives closure when retirement commits;
it does not pin the daemon.

Automatic checks for idle delegate runtimes block retirement while they inspect
the subtree. A refused check, including one that aborts a provisional claim,
keeps the original idle deadline. For example, an ended watch can reserve a
delegate runtime for a terminal flush without having any sends pending.
Retirement still checks the whole tree for work, including pending watch sends,
at expiry. Releasing a runtime or accepting other work starts a fresh interval
once work settles.

Delegate attention a Stop parked does not count. A Stop parks the root's
delegate attention until you send your next message; nothing in the process
can deliver it before then, and both the attention and the park are saved, so
the daemon retires and the resumed session comes back with the same attention
waiting. Your next message releases the park and the attention is delivered
after your own turn. Messages a Stop left queued and steering it parked are
still accepted input and keep the daemon resident.

Questions and watches **can** pin the daemon indefinitely. An unanswered
`ask_user` question is a human-decision blocker, and an active watch is a watch
blocker; neither is a timeout that expires on its own. That is deliberate: the
session has work a person asked for, so it is not idle.

When a delegate releases its runtime, a stable watch on that delegate's events
can remain in the journal without a live source. This registration and elapsed
one-shot self timers on a cold delegate do not block retirement. Restore ends
them rather than rearming them. Pending sends still block, as do live watches,
future timers, repeating timers and registrations with uncertain timing.

Idle delegates and worktrees are preserved. An idle, resumable delegate does not
block retirement once its whole subtree is settled and its descriptor,
transcript, environment and lane ownership can be preserved; the delegate's
worktree is kept so a later resume finds it, and so is its scratch. A missing runtime
pointer is never treated as proof of eligibility — uncertain state blocks.

The [full evidence check](../../agent/internal/retirement/evidence.go) reads
`jobs.jsonl` through the last byte without repairing it. A live job manager
requires a complete journal whose identity, size and modification time stay
the same throughout the read. A delegate without a live runtime can lack the
journal only if its `jobs/` output directory is also absent. The check also
reads that delegate's saved client mutations and tasks so corrupt snapshots
block retirement before the next restore.

## Recovery

The next message to a retired session resumes the same saved root. The retry
uses the same client mutation ID, so the mutation produces exactly one accepted
turn with the same stable turn ID, whether the caller reached the old daemon,
the retirement wait, or the replacement. Concurrent senders produce one daemon
and one accepted turn.

Reads, probes, shutdown and stale background retries never resurrect a daemon.

## Retired versus unavailable versus incompatible

- **Retired** — the daemon exited after a clean, committed retirement. Its
  rendezvous record is gone; the saved root is intact and resumes on demand.
- **Unavailable** — a live daemon refused a mutation because it is retiring (or
  its exit could not yet be confirmed). The caller gets a typed,
  lifecycle-unavailable result; retrying the same request after the confirmed
  exit resumes the replacement.
- **Incompatible** — a daemon whose reported protocol does not match this Hub's.
  It is visible in the resident inventory but has unknown eligibility and no
  safe-retirement capability. It is never presumed idle.

## Settings → Hub: the resident inventory

The resident section lists one row per *discovered process identity* — not per
delegate or session alias, and not a machine-wide process scan. Discovery is the
configured rendezvous scope: a process this Hub cannot see is not a row, and the
list must not be read as a complete inventory of OS processes. Incompatible
(and unprobed or stale) rows remain visible with explicitly unknown status and
lifecycle and `CanRetire: false`. Compatible archived rows retain their live
lifecycle (reflecting the shortened archive timeout) while showing
`Archived: true` and `CanRetire: false`, because archived sessions retire
automatically on their shortened timeout. The daemon of a cleared conversation
is archived when that conversation is; a decision on the replacement session
itself counts only while the conversation has none.

Rows show status, name, exceptional state chips (archived, incompatible, stale
probe, retiring), PID, uptime, and live retirement or blocker summary. Inline
row-level quick actions expose **Retire** on idle retirable rows and **Force
stop** on incompatible rows. Clicking any row opens a detail sheet with the
full root reference, start timestamp, reported protocol and compatibility,
effective timeout, retirement phase and deadline, exact blocker identifiers,
and the **Retire now** and **Force stop…** controls. Tokens and raw process
environments are never exposed, and there is no arbitrary-PID targeting: an
action addresses a rendered identity and rechecks it, so a changed or reused
PID refuses the stale target instead of stopping a replacement.

Controls:

- **Retire now** skips the elapsed-time requirement but keeps every safety
  check, and works even when automatic retirement is disabled (`0s`). It is safe
  at zero. If the daemon refuses, the UI shows the *fresh* blockers from that
  attempt and the daemon keeps running. One exception: when the session namer
  (which names a new session in the background) is the only work in flight,
  the daemon waits for it to finish, up to its 15-second timeout, and then
  retires; a namer still running after that refuses the retire as above. The
  wait looks only at work in flight, and work that holds no lease shuts it off:
  an open question, a pending job notification, an active goal between goal
  turns, the shared tree's in-memory owner state, a running job, a watch, a
  journal-only pending notification, or pending attention beside the namer is
  reported at once, not once the namer settles. Those sources are read without
  waiting on the locks admitted work holds: the job and watch counters under a
  try-lock, a bounded scan of the job journal (4 MiB), and the attention
  registry under a try-lock. A source that cannot be read, a larger or
  concurrently changing journal, or a busy owner lock contributes no evidence,
  so a retire beside only that work still waits the namer out rather than
  treating contention as clear. A refusal's fresh blockers may name an unread
  source as a caution.
  While the daemon
  waits, the session stays usable from the Hub, and a resume, force stop,
  deletion or archive can overlap the retire: a force stop cancels it and stops
  the daemon, a deletion skips the still-running session, and a resume or an
  archive leaves the retire to finish.
- **Force stop** (inline on incompatible rows, or **Force stop…** inside the
  detail sheet) is the explicit destructive operation. It uses the existing
  verified-identity path, requires a confirmation naming the session and
  process and warning that work and watches may be interrupted, and preserves
  the explicit **Resume** requirement — a force-stopped session does not resume
  automatically; the next action must be an explicit resume.
- **Automatic polling:** the resident inventory polls automatically every 2
  seconds while visible and pauses when hidden or during an in-progress hub
  restart (there is no manual refresh button). Refresh and action errors
  surface as system toasts rather than inline error blocks. Polls reuse
  discovery snapshots and never count as activity.

## Failures an operator should report

A retirement that fails before committing leaves the daemon resident and records
one of these on its lifecycle diagnostics:

- `prepare_failed` — the daemon could not validate and preserve its runtime tree
  (unreadable durable evidence, a failed required flush, a delegate whose
  reconstruction could not be proved). Nothing was released; the daemon keeps
  serving.
- `release_failed` — preparation and commit succeeded but the non-terminal
  release hit an error. Admission never reopens and the process is never killed
  to force the issue: the daemon stays retiring, and a later resume must not be
  attempted until its exit is confirmed.
- `reader_drain_failed` — in-flight readers did not leave within the bounded
  drain. As above, admission stays closed and the process stays retiring.

An empty failure field with a resident phase is the healthy case.

Every automatic attempt that does not retire the process also leaves its
reason in the lifecycle's `lastAttempt`: when it ran, the blockers that refused
it and the error that failed it. The blockers there come from the full
evidence read, so they include obligations that hold no admission lease (a
running shell job, an active watch, pending job notifications or delegate
attention) and never appear in the live `blockers` list. A refused attempt
re-arms a fresh full interval, and the daemon log gets one line per distinct
reason (`automatic retirement refused: …` or `automatic retirement failed:
…`), so a daemon that keeps retrying for the same reason logs it once.

## Rollout and compatibility

- Already-running daemons are unchanged by `hub.toml` edits. A config change
  applies to daemons spawned or resumed after it changed; an existing process
  keeps the timeout it armed unless archiving or unarchiving its session
  adjusts it via `evener/daemon/idle-timeout/set` (shortening to 1 minute — or
  the hub default if shorter — on archive even when `daemon_idle_timeout =
  "0s"`, and restoring the hub's configured timeout on unarchive).
- There is no legacy upgrade and no automatic kill. An old binary that does not
  report the current protocol stays visible but cannot be safely retired: an
  operator must explicitly stop the verified process and then explicitly resume
  it under the current binary. Age, parent PID and apparent idleness are never
  grounds for stopping a process.
- Provider stream idle timeout and archive retention are separate features with
  their own configuration and lifetimes. Retirement does not change either, and
  it never deletes an archived session.
