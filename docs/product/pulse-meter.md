# Session pulse meter

Use `evener/activity/read` to find a working session that may need
a closer look. Each sample covers a live top-level session and its
in-process descendants. Each [chunk of a tool result](../../agent/session_tools.go)
adds a count. A running shell can print without moving the meter.
A streaming reply can reset quiet time without adding a count.
The meter cannot tell you whether the work succeeded.

The iPhone Board uses the counts for its trace. Both the Board and
the browser can warn about silence. The browser also uses motion
to update seen marks. For delegate, job, and watch rows, use the
[scoped activity reads](session-activity.md#apis-and-ownership).
Polling the meter leaves navigation unchanged.

## Read and payload

Send refs from the Live rows to the hub. An omitted or empty
`refs` list requests all live roots, including those on attached
hosts. The hub checks the 500-entry limit before parsing refs.
One malformed ref rejects the request. The response lists samples
in `sessions`, sorted by `ref`.

A valid ref can have no sample. The local roster skips crashed
sessions and roots with no activity data. A remote host can miss
the read. Treat an absent entry as unknown. Use the row's own facts
until a sample arrives.

| Field | Meaning | Absent when |
| --- | --- | --- |
| `ref` | The session's navigation ref, the one its Live row carries. | Never |
| `minutes` | Seven one-minute counts over the session's whole tree, oldest first. The last minute ends when the hub last probed the daemon. | Never |
| `runningSubagents` | Subagents at every depth whose run is open, the same running count the session's Live row shows. | Never |
| `quietForMs` | How long the tree has gone without transcript motion, as of this read. | The session is not working, or any of its subagents runs |
| `latestIntent` | What the session's own root turn last set out to do, one line of at most 200 code points. | This turn stated none, or the daemon predates the field |
| `lastMovedAt` | Unix milliseconds of the tree's newest transcript motion. A client compares it with the session's `seen_through` to tell whether anything moved since the person last looked, mid-turn included. | No motion since service began, an older peer omits it, or the hub drops an invalid remote time |

## What the meter counts

The daemon's [`activityMeter`](../../server/activity_meter.go) keeps ten-second
slots, six to a bar. That makes seven trailing one-minute bars, not clock-aligned
minutes: the newest bar ends when the hub last probed the daemon.
The root session and its in-process descendants all feed the meter, so a root's
bars cover its whole tree.

A finished user input, finished assistant text, finished tool call, delivered
`communicate`, and every tool output event each count toward the current bar. A
turn or item starting and a message or reasoning summary streaming prove the
tree is moving without finishing anything, so they only advance the quiet
clock. Session lifecycle, environment, retry, task, goal, note, job, delegate
and notice events move neither: a retry loop that makes no progress reads as
quiet rather than busy.

`latestIntent` is the one fact that is not tree-wide. It is the newest tool-call
intent the meter's own root session stated, because the row names the root; a
subagent's tool calls never put their words there. A turn beginning clears it.
A tool call that states no intent leaves the previous line standing rather than
blanking the row mid-turn.

## Quiet time

`quietForMs` measures from the later of the newest transcript motion and
the moment the daemon began serving the session. It is
present only while the session is working and none of its subagents runs. An
agent waiting on subagents is never quiet or stuck: a subagent inside one long
model call can emit nothing for minutes without the tree stalling.

`lastMovedAt` counts only real motion, not the start of serving. A daemon
restart is therefore not news to a client comparing the value with what the
person last saw.

## Hub aggregation

The hub queries the named sources, or all sources for an unfiltered
read. It gives each attached host three seconds in parallel. It skips
unattached hosts. A timeout or a failed read on one host leaves the
other answers intact.

The [relay](../../cmd/evener-hub/internal/appsource/remote_hub_source.go)
translates refs in both directions. It drops rows the controller
cannot address. The hub bounds each intent to 200 code points.
If a remote `lastMovedAt` is negative or more than
[24 hours ahead](../../cmd/evener-hub/app_session_seen.go) of the hub,
it omits that field and keeps the row.

## Clients

The [TypeScript decoder](../../appwire-client/typescript/sessionActivity.ts)
throws if `sessions` is missing or is not an array. It skips individual
invalid rows. The iPhone runs its own
[validation](../../ios/Packages/EvenerKit/Sources/EvenerCore/Board/SessionActivityRules.swift)
after Swift decodes the response. Both accept one to 60 counts.
Both add elapsed time since the read to `quietForMs`. The hints
require that field and no running subagents. **Quiet** starts at
three minutes. **May be stuck** starts at ten.

The [Board](../../ios/Packages/EvenerKit/Sources/EvenerCore/Board/BoardStore.swift)
polls when it has observers, readers, and a ready connection and
isn't paused. [ActivityPoll](../../ios/Packages/EvenerKit/Sources/EvenerCore/Board/ActivityPoll.swift)
asks for all sessions on start and every ten seconds. Only the
latest request can replace the samples. Stopping retires in-flight
reads. The Board ignores samples at least twenty seconds old when
it rebuilds a row. Stopping the poll also stops its refresh ticks,
so a disconnected phone can keep showing the last trace until the
row refreshes.
A method-not-found reply disables that poller. Other failures leave
it free to try again.

On the web, working Live rows and open title cards share a sample per ref.
The visible rail asks on first demand and every ten seconds, grouping refs
by source in batches of up to 500. It skips pending refs and never asks with
an empty filter, which would read every session. A missing entry falls back
to the row's own facts. A failed or hung read cannot keep a sample on screen
past twenty seconds.

The rail drops a sample when its last reader leaves. It stops sampling when
hidden, disconnected or out of readers. This includes the mounted rail that
slides offscreen to make room for Overview. Returning or reconnecting starts
a fresh read. A method-not-found answer stops polling for that connection.
Seen marks take their own sample after the pane becomes visible.

For a working session, a usage-limit wait can take precedence.
Otherwise the [web row](../../appwire-client/typescript/state/navigation/liveAttention.ts)
and [Board row](../../ios/Packages/EvenerKit/Sources/EvenerCore/Board/BoardRow.swift)
look for running subagents, silence, then `latestIntent`. If
there's no sample, both can still name running subagents from the
navigation tally. The web title card skips that fallback. If none
of these supplies a line, both rows try the running job's intent
and then its command. With neither, the web row shows **Working**.
The iPhone Board omits the second line. VoiceOver still says
“Working.”

The [iPhone row](../../ios/Packages/EvenerUI/Sources/EvenerUI/Board/BoardSessionRow.swift)
shows a [trace](../../ios/Packages/EvenerUI/Sources/EvenerDesign/PulseTrace.swift)
for a working signal, including a session waiting on running
subagents. The trace has seven positions. A zero count draws a dot.
Positive counts use a fixed logarithmic scale, full at 64 events,
with older marks fading. A missing sample hides the trace.
VoiceOver uses the row's words. A stuck warning highlights the
text and moves the row to the front of Working. It leaves the
counts intact.

On the web,
[`useMarkSessionSeenOnOpen`](../../cmd/evener-hub/frontend/src/panes/session/markSeen.ts)
reads the session's `lastMovedAt` for an open, visible pane whose row carries a
`seen_through` mark. The marking rule, its visibility re-reads and its
fallbacks belong to [session activity](session-activity.md).

## Contracts

- [AppWire types](../../appwire/types_session.go): `ActivityReadParams`,
  `ActivityReadResponse`, `SessionActivity`. The
  [generated catalog](../appwire-protocol.md#activityreadresponse) carries the
  fields, with [`SessionActivity`](../appwire-protocol.md#sessionactivity) as
  its own section.
- [Daemon meter](../../server/activity_meter.go): slots, bars, counting,
  quiet clock and root intent.
- [Hub read](../../cmd/evener-hub/app_activity.go): local roster, quiet time and
  host fan-out.
- [Remote relay](../../cmd/evener-hub/internal/appsource/remote_hub_source.go):
  attached-host answer forwarding.
- [Shared decoder](../../appwire-client/typescript/sessionActivity.ts): row
  browser validation and thresholds.
- [Phone poll](../../ios/Packages/EvenerKit/Sources/EvenerCore/Board/ActivityPoll.swift) and
  [meter levels](../../ios/Packages/EvenerKit/Sources/EvenerCore/PulseLevels.swift).
- [Web rail](../../cmd/evener-hub/frontend/src/shell/rail/railActivity.ts):
  shared samples for working rows and cards, and working-status precedence.
- [Web seen mark](../../cmd/evener-hub/frontend/src/panes/session/markSeen.ts).

## Check a change

Run `go test ./internal/appwiredoc -run TestBuildIncludesActivityReadSessionActivity`
to check that the catalog includes the nested session type and its
six fields. Check [event counts](../../server/activity_meter_test.go),
[host filtering](../../cmd/evener-hub/app_activity_test.go), and
[rail sampling](../../cmd/evener-hub/frontend/src/shell/rail/railActivity.hook.test.tsx)
when changing the read. Test silence with an active subagent and
with a missing sample before adding a new warning.
