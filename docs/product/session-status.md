# Session status and browser alerts

When a tab title and a sidebar row seem to disagree, compare the
same session at each step. The daemon reports its own turn. The hub
also knows which work can wake it, which host owns it, and whether
it belongs in [Needs you](attention-navigation.md#membership). The
browser uses the hub's totals even when it has loaded only one page
of sessions.

## What the daemon reports

[WireState](../../agent/session_state.go) can report work on a resting
session when it has input or notifications it can act on. A queue
held by Stop and a running child alone cannot start the parent's
next turn. A child finishing can give its parent new work.

- A pending `ask_user` form keeps its `awaiting` state even when a
  delegate finishes. Reporting the parent as working would hide the
  question that blocks it.
- A request for a written reply uses `awaitingAnswer`. A background
  turn can run with that flag still set. See
  [session questions](session-questions.md) for how each wait ends.
- A recorded turn failure at rest can produce `systemError`, which
  the hub normalizes to `errored`. A pending form takes precedence
  over a past failure. An interrupt records no new failure.

A parent's failure belongs to the parent. Keep a failed child's
record accessible even when the parent has returned to work. Use
the live subagent tally for activity. Counting children on loaded
pages misses work. See [navigation session status](session-activity.md#navigation-session-status)
for the sidebar and iPhone rules, including warnings during child work.

## How the hub probes a local daemon

[StatusProber](../../cmd/evener-hub/internal/hubcore/prober.go) uses
the rendezvous endpoint and hub token to open and initialize an
AppWire connection. Its pool holds up to 128 connections, keyed by
endpoint, token, PID, and protocol. The default timeout is 500 ms.
If the initial list fails at the transport layer on a pooled
connection, the probe drops it and tries one fresh connection with
a new timeout. An RPC error from the daemon ends that probe.

1. Call `thread/list` with `includeSubagents: true` and
   `statusOnly: true`. Use the listed root and descendants together
   so their diagnostics describe the same snapshot.
2. Match the rendezvous session ID. If the entry has none, use
   `thread/read` without turns to identify the root. For a thread
   without a session ID, use its thread ID. Reject a list without
   a matching root row with a nonempty thread ID.
3. Keep each distinct, identified, non-closed child once. Keep
   its watches and quota wait with it. An idle delegate lifecycle
   can correct stale activity on its child row, except while that
   child waits for quota.
4. Read `evener/daemon/status` for retirement. Failure here leaves
   the lifecycle unknown. The thread probe still counts.

A protocol mismatch with a known identity can produce
`restartRequired`. There is no HTTP status fallback. On a missed
probe the [roster](../../cmd/evener-hub/internal/hubcore/roster.go)
can retain the last good facts for the same live daemon. Check its
identity before trusting cached state. A reused PID alone proves
nothing.

### Preserve the root's facts

`ProbeResultFromThread` reads `askPending` and `awaitingAnswer`
separately. Pending sandbox escalations and ACP permissions both
count as approvals. An active thread can also signal
`waitingOnApproval` without the offer itself. Ignore that flag
on crashed threads and retained snapshots.

Use the root's bounded `evener.diagnostics.jobs`. `SplitNonAgentJobs`
omits `delegate` rows because child threads already describe that
work. It preserves order within each of two groups.

| Group | Status |
| --- | --- |
| Completed jobs | `completed`, `command_exited_nonzero`, `command_killed`, `failed`, `exhausted`, `cancelled`, `stopped` |
| Running jobs | Any other value, including empty or unknown |

Use the [job lifecycle](../../appwire/lifecycle.go) when adding
a status. The roster copies jobs for its readers. Its
[fingerprint](../../cmd/evener-hub/internal/hubcore/roster_fingerprint.go)
includes job identity, type, and status so a transition can
invalidate cached views. The [local source](../../cmd/evener-hub/internal/appsource/local_daemon.go)
lists running jobs before completed ones.

Use [`dormantFor`](../../cmd/evener-hub/internal/hubcore/tree_live.go)
to identify a session that has never run. It requires indexed
metadata with zero completed model responses and zero accepted
user inputs. The [hub's thread list](../../cmd/evener-hub/app_threadlist.go)
can fill `turnCount` and `acceptedInputTurns` from saved history.
A roster row alone can omit both. Neither missing counters nor an
empty transcript page proves the session has never run.

## From roster to attention

[DeriveAttentionFromRoots](../../cmd/evener-hub/internal/hubcore/attention.go)
uses top-level roster entries on reachable hosts. It excludes
nested originals, subagents, and sessions archived explicitly or
through their owning project. Age and read position cannot clear
a request. A session returning to the set can count again.

A failure can outlast the process. When the roster confirms a
crash and can identify the session from its rendezvous file, it
can retain an `errored` entry. The 24-hour window runs from daemon
startup. A daemon that ran longer can lose the entry at the first
refresh after the crash. A confirmed replacement supersedes it.

[The background loop](../../cmd/evener-hub/main_background.go)
uses the same local and remote snapshot for attention and the
Manager roster. Archive decisions suppress human attention. The
Manager roster still includes the archived sessions it could
otherwise see.

[The hub rules](../../hubapi/attention.go) separate `error` from
`needs_you`. The latter includes warnings, required restarts, an
awaiting session with a question or reply request, and approvals
that block work. An approval can block an active turn. A bare
`awaiting` without any of these requests counts as an ordinary
rest. A wake source can turn that rest into `waiting`. The badge
counts neither `working` nor `waiting`. A warning can still count
in the summary while a client shows work on the row.

`AttentionWatcher.Tick` saves its first map silently. It sends
`evener/attention/changed` for new entries, changes to the level
or request flags, and departures. A departure reports `idle`
with the flags cleared. A title change alone sends nothing. Use
`summary` for totals and `changed` for individual transitions.
The manifest's `attentionSummary` supplies counts before a change
arrives.

## Browser alerts

Each tab reads [its preferences](../../cmd/evener-hub/frontend/src/stores/prefs.ts).
The title prefixes the focused pane's title with `(needsYou + error)`
when the sum is positive and the count is enabled. Only this channel
starts on. The optional tab icon checks error, needs you, then
working. Waiting alone leaves the icon plain.

In navigation v3, the [notification engine](../../cmd/evener-hub/frontend/src/notifications/index.ts)
uses the first nonempty change list as a silent baseline. A manifest
alone can update the count. On reconnect the engine refreshes the
baseline silently on the next attention update. If both Live and
Needs you have settled pages for the current navigation generation,
it rebuilds the map from those pages. A reconnect with the same
generation and sequence can reuse pages from before the disconnect.
Without settled pages for both sections, the engine keeps the prior
map. It applies the changes last.

Compare the exact keys when tracing a reconnect. The [page snapshot](../../cmd/evener-hub/frontend/src/notifications/attention.ts)
uses each row's qualified `ref`. Updates use `changed.threadId`.
A local change can carry a bare ID. The same session can occupy two
keys, and a departure under one key can leave the other in the map.

[Alert detection](../../cmd/evener-hub/frontend/src/notifications/attention.ts)
looks for entries that newly qualify under **Loud for**. The
default covers questions, approvals, reply requests, and errors.
**Everything needing me** also includes warnings and required
restarts. A background turn that keeps the same reply request
open can return quietly. A new question, approval, or error can
still interrupt that wait. Changing preferences never replays
the last event.

The [leader tab](../../cmd/evener-hub/frontend/src/notifications/leader.ts)
holds the `evener-hub-os-leader` Web Lock for its lifetime. Other tabs queue for the lock.
When the leader closes, the next waiting tab takes over automatically.
If the API is missing or the request throws or rejects, each affected tab
can alert. The leader skips sound and desktop alerts while focused.
A desktop alert also requires browser permission.

For a click that opens the wrong pane or fails, compare the
change's `threadId` with the navigation row's `ref`. A local
change can carry a bare session ID. The [alert handler](../../cmd/evener-hub/frontend/src/notifications/channels.ts)
passes the identifier through, but the [session route](../../cmd/evener-hub/frontend/src/shell/routing.ts)
requires a qualified reference. Open the sidebar row to use its
current reference.

## Check a change

- Run the [single-tab scenario](../../test/scenarios/attention-needs-you-end-to-end.md)
  for a reply and an interrupt. Use the [cross-session scenario](../../test/scenarios/ask-cross-session-notify.md)
  to separate a tab update from a desktop notification request.
- Run `TestStatusProber` and `TestProbe` cases in
  `cmd/evener-hub/internal/hubcore` for identity, connection reuse,
  and partial data. Check `TestRosterCarriesRunningJobsDefensively`
  when changing job projection.
- In the installed frontend run `npm run test:unit -- /notifications/ /notifications.test.tsx /prefs.test.ts /Rail.statusJourney.test.tsx`
  to check permissions, focus, reconnects, and parent status after
  a child fails.
