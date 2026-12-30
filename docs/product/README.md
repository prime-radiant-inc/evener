# Evener product guide

Evener helps people accomplish work with a coding agent. Its runtime, tools,
hub, and clients form one product: the person should be able to express an
intent, follow the work, steer it, and use the result without managing Evener's
internal machinery.

These are living references. Update the relevant page when behavior or ownership
changes; keep implementation history in Git and pull requests.

- [Product principles](principles.md): the experience changes should produce.
- [Subsystem map](subsystems.md): responsibilities, sources of truth, entry
  points, dependencies, and recovery ownership across the product.
- [Browser data flows](browser-data-flows.md): what the web client keeps locally,
  what it asks the hub for, and what triggers each update.
- [Lifecycles](lifecycles.md): the declared state machine for sessions, turns,
  jobs, delegates, watches, tasks, goals, host operations and client mutations,
  with owners, legal transitions and client classes.
- [ACP harnesses](acp-harnesses.md): register a runtime on its workspace host,
  qualify the installation, give its sessions Evener's MCP tools, and recover a
  foreign thread.
- [Session replies](session-replies.md) covers updates, final reports,
  quiet waits, and what can wake each kind of session.
- [Session activity](session-activity.md): scoped delegate, job and watch reads,
  navigation boundaries, pagination and shared recovery ownership.
- [Session questions](session-questions.md) covers the pending set,
  [web form](session-questions.md#answer-a-question-in-the-browser),
  conditional replies, and recovery.
- [Attention navigation](attention-navigation.md): the Needs-you tier's
  membership rule, the web's floating Next-needs-you control and its history
  retention, composer Stop, failed-turn Retry and where a session opens.
- [Session status and browser alerts](session-status.md) traces daemon
  probes, roster updates, attention counts, and notification delivery.
- [Manager workflow](../automation.md#manager-sessions): the hub offers this
  immutable start option for native Evener sessions. Managers discover,
  observe and act on sessions reachable through their own hub. Native Managers
  with `delegate` can start independent workers on any reachable host (local by default).
  The daemon owns status;
  web and native show a read-only indication. Ownership stays in the existing session, hub, input,
  history and watch subsystems.
- [Push-to-talk dictation](dictation.md) covers Hub transcription, LunaRoute
  setup and client-owned drafts.
- [Voice conversations](voice.md): standalone native capture and playback,
  scoped hub bindings, durable spoken input and provenance-fenced manager speech.
- [Session pulse meter](pulse-meter.md): the hub's live per-session activity
  read behind the Board meter, quiet time and newest root tool intent.
- [Remote session actions](remote-sessions.md): the effective capability a
  controller advertises for a session on another host, and the recovery
  boundary between the controller and that host.
- [History content](history-content.md): selectable conversation, reasoning, tool,
  intent, system and diagnostics content on reads, pages and subscriptions.
- [HTML app storage](html-app-storage.md) and [viewer policy](html-viewer.md): how a display survives edits and which clients may execute it.
- [Device pairing protocol](../device-pairing.md): self-hosted invitations, device comparison, encrypted credential delivery, QR and acoustic wire formats.
- [Playdate client](playdate-client.md): direct session browsing, chat transcripts,
  voice review, acoustic setup, native enrollment and device-owned draft recovery.
- [Memory](memory.md): host-owned personal/project files, lower-trust indexes,
  scoped tools, gardening, recovery and per-session opt-out.
- [Scheduled jobs](scheduled-jobs.md): hub-global cron definitions, versioned
  run state, atomic `RequireIdle` dispatch, `/schedules` page, Manager tool,
  and offline `evener doctor schedules` diagnostics.
- [Friction punchlist](friction.md): open, evidence-backed gaps, with unresolved
  proposals, agreed outcomes and deferred work identified separately. Discuss
  unresolved choices individually; an agreed outcome still needs implementation
  and verification before it describes current behavior.
- [Compatibility](#compatibility): which direction of version skew each boundary tolerates.
- [Code architecture](../internals/architecture.md): module and process structure.
- [Harbor web design system](../web-ui/design-system.md): shared visual and interaction
  contracts. The [Swift iPhone client](../../ios/README.md) owns the native
  Board, conversations and device integrations. The [iOS distribution guide](../design/mobile/ios-build-distribution.md)
  covers its TestFlight release.
- [Developing Evener](../developing-evener/README.md): how to build and verify a
  change.

## Compatibility

Users upgrade at different times and skip versions. Daemons outlive the hub
that spawned them ([`appwire/types_protocol.go`](../../appwire/types_protocol.go) explains why a
hub restart leaves older daemons attached), so version skew is routine rather
than an error state. The direction of the skew decides who adapts:

| Boundary | Must tolerate | May assume |
|---|---|---|
| Hub and its daemons | The hub works with any older daemon. | Daemon code may assume the hub is the same version or newer, and carries no fallback for an older hub. |
| Phone or web client and hub | The client works with a hub on the supported protocol floor (`evener-appwire-v7`), including the combined update/apply path. A hub older than v7 is below the floor: the client reports that the hub must be upgraded on its host, because no client action can reach it. | Hub code carries no fallback for an older phone app. |
| Local hub and remote hub over SSH | The local hub works with an older remote hub. | Remote-side code carries no fallback for a newer local hub. |
| On-disk state | Every persisted format stays readable and every migration stays, because users skip versions. | Nothing is dropped on a time window alone. |

One window runs the other way: from the installation of an update until the hub
restarts, the old hub starts new and resumed sessions with the new program
([details](../internals/evener-hub-operations.md#updating-the-hub-from-settings)). Restarting the hub
ends it.

The iPhone checks the paired hub's capabilities when offering an action.
Shared items stay on the phone until their destination draft saves them.
See [iPhone workspace recovery](message-recovery.md#iphone-workspace).

Document Download requires Evener on the session's host to serve whole files:
an older remote hub still previews a file, and the pane says to update that
host before downloading.

Code that serves no producer in any direction is dead code, not compatibility,
and is deleted. New compatibility code names the version direction it serves
and the condition that removes it in its pull request description.

## Keeping the guide useful

The principles express product intent. The map describes the implementation.
The punchlist records gaps between them. Keep those meanings distinct: adding a
case does not silently change a runtime contract, and documenting existing
behavior does not endorse it.

When changing a subsystem, follow the map to its dependent surfaces and update
its row and linked contract in the same change. When discussing a punchlist case,
record the chosen behavior beside the evidence. Once implemented and verified,
put the durable rule in the owning guide and remove the resolved case from the
open punchlist. Git retains its history. Do not renumber surviving case IDs.

Use stable filenames, present-tense explanations, source links, and named
functions or types. Do not turn these pages into release notes, dated audit
diaries, PR progress reports, or duplicate implementation plans. Recheck source
references when touching a case; a historical decision document cannot establish
what the current product does.

Delete an implementation plan in the PR that completes it; Git retains it.
