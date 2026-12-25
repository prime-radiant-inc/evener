# Peer Session Messaging Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every top-level session can list the other running sessions on its hub and send one of them a text message.

**Architecture:** The runtime-to-hub binding every local daemon already holds gains two operations, `peers` and `message`, open to sessions that are not Managers. The hub authenticates the sender from the binding, applies limits, resumes an exited receiver and delivers over a new daemon-scoped method. The receiver journals the message as a client mutation with a `peer` source, so it shares retry and crash recovery with steering without counting as the user's words.

**Tech Stack:** Go (agent, server, hub), AppWire JSON-RPC, TypeScript (web, AppWire client, mobile-native).

**Spec:** [Peer sessions design](../specs/2026-12-24-peer-session-messaging-design.md)

## Global Constraints

- Hub switch: `peer_messaging` in `hub.toml`, default `true`, effective on hub restart, enforced by the hub.
- Limits: 10 session messages in a lineage; 20 messages per 10 minutes per sender; 20 unread per receiver; 16 KiB of text; 25 peers per page.
- A peer message never answers `ask_user`, resolves an approval, releases a Stop, runs a command or loads a skill.
- The sender's identity comes from the authenticated binding. The caller never supplies it.
- No new widgets or widget props. No compatibility layer. No Windows work.
- Tests: red first; scripted provider with real Evener code below it; assert behavior, never copy; `t.Parallel()` unless state is process-wide; no sleeps.
- Every PR updates the product docs it affects and regenerates generated protocol files.

## Settled while planning

| Question in the spec | Answer |
|---|---|
| Can an older daemon open a journal holding the new method? | Yes. `validateClientMutationSnapshot` requires a non-empty method and doesn't check it against a list. Sender facts stay in `payload`, because unknown record fields are refused. |
| Can harness sessions outside full mode take part? | They can be listed. They have no Evener tool host to call the tools from, and the hub refuses a message to them with that reason. |
| How does peer `delegate_send` fit beside the ACP one? | `appendACPMCPDelegationTools` already merges a native `delegate_send` with the ACP form and routes on `child_id` versus `to`. The peer form uses that route. |
| Does resume refuse archived sessions? | No. The message path checks `hubcore.SessionArchived` before it resumes. |

**Changes from the spec**

- **Prompt rule:** guidance goes into the `job_list` and `delegate_send` descriptions. The repository requires paired eval evidence before a system prompt line is added, and `job_list` and `delegate_send` are loaded on demand in ordinary sessions, so a prompt line would name tools the session hasn't loaded.
- **Peer rows** come from the hub's roster rather than `discover`. Adding the whiteboard to `threadFromEntry` would send it to every browser thread list.
- **Managers** keep their existing `job_list` discovery and `delegate_send`. They gain only receiving.

## Review Focus

1. A session that was renamed or cleared since it was listed: its ref still reaches it, or the send is refused. It never reaches a different session.
2. Whiteboard or name text containing markup or control characters: it stays data in the row and in the frame attributes.
3. A message sent as the receiver is retiring: delivered once after resume, or refused.
4. Clear on a session with an unread peer message: Clear doesn't silently drop it.
5. A page boundary while sessions start and exit: no row repeats, and an exited cursor row still resumes in place.

---

# PR 1: See

### Task 1: Whiteboard in the hub roster

**Files:** Modify `cmd/evener-hub/internal/hubcore/roster.go`, `prober.go`, `roster_fingerprint.go`. Test: `prober_wire_test.go`.

**Interfaces:** Produces `ProbeResult.AgentNote string` and `LiveEntry.AgentNote string`.

- [ ] Failing test: probing a daemon whose root thread has `Evener.AgentNote = "Now: x"` yields that value on the `LiveEntry` built by `LiveEntryThreadFacts`.
- [ ] Add the field to both structs, `ProbeResultFromThread` and `LiveEntryThreadFacts`. Classify it in `rosterNotShownFields`: no navigation row shows it, so a whiteboard edit must not invalidate navigation.
- [ ] `go test ./cmd/evener-hub/internal/hubcore/` passes. Commit.

### Task 2: Hub switch and launch parameter

**Files:** Modify `cmd/evener-hub/config.go`, `hub_startup.go`, `spawn.go`, `internal/hubcore/config.go`; `internal/launchconfig/types.go`, `args.go`; `cmd/evener/serve.go`, `serve_acp.go`, `serve_acp_full.go`; `agent/session_config.go`, `subagents.go`, `delegate_create.go`. Tests: `config_test.go`, `args_test.go`, spawn tests.

**Interfaces:** Produces `Config.PeerMessaging bool` (`toml:"peer_messaging"`), `hubcore.WebConfig.PeerMessaging bool`, `launchconfig.Resolved.PeerMessaging bool`, flag `--peer-messaging`, `agent.SessionConfig.PeerMessaging bool` (`json:"-"`, false for every child).

- [ ] Failing tests: the default is true; `peer_messaging = false` parses to false; `Resolved{PeerMessaging: true}` renders `--peer-messaging` and false renders nothing; spawn and resume both carry the hub's value.
- [ ] Implement along the path `DaemonIdleTimeout` already takes. Commit.

### Task 3: `peers` hub operation

**Files:** Create `appwire/session_peers.go`, `cmd/evener-hub/session_peers.go`, `cmd/evener-hub/session_peers_test.go`. Modify `appwire/session_tools.go`, `cmd/evener-hub/session_tools.go`.

**Interfaces:** Produces

```go
type SessionPeersRequest struct { Search, Cursor string }
type SessionPeer struct { Ref, Name, Project, CWD, Branch, Status string; Tasks *SessionPeerTasks; Whiteboard string }
type SessionPeerTasks struct { Done, Total int; Current string }
type SessionPeersResponse struct { Notice string; Peers []SessionPeer; NextCursor string }
func (o *sessionOperations) peers(caller appwire.ManagerView, p appwire.SessionPeersRequest) (appwire.SessionPeersResponse, error)
```

`SessionOperationRequest.Peers` and `SessionOperationResponse.Peers` carry them. `Invoke` handles `peers` before the Manager check.

- [ ] Failing tests: an ordinary caller gets the other running session and not itself; crashed entries are absent; search matches name, project, directory, branch and whiteboard without regard to case; 26 sessions page as 25 then 1 with no repeats, including when the cursor row has exited; every other operation is still refused to an ordinary caller; the switch off refuses `peers`.
- [ ] Implement from `cfg.Roster.List()`, with name and branch from the saved row. Newest start first, then ref. Commit.

### Task 4: `job_list` peers argument

**Files:** Create `agent/session_tools_peers.go`, `agent/session_tools_peers_test.go`. Modify `agent/session_tools_jobs.go`, `session_hub.go`, `session_tool_definitions.go`, `agent/internal/tool/definitions.go`; one real-daemon test in `cmd/evener-hub/session_tools_test.go`.

**Interfaces:** Consumes Task 2's `SessionConfig.PeerMessaging` and Task 3's types. Produces `(s *Session) peerMessagingEnabled() bool` (switch on, top-level, not a Manager) and `tool.DefJobListPeers(resultTool string) llm.ToolDefinition`.

- [ ] Failing tests: the advertised `job_list` schema has `peers` exactly when enabled; `peers` with any ordinary filter is refused; a call reaches the hub client with search and cursor intact; a call made before the binding lands waits for it; a real daemon and hub return a second session's row.
- [ ] Implement. Commit.

### Task 5: Docs and PR

- [ ] Update the subsystem map, daily work, `config-knobs.md` and `operating-evener/references/hub.md`; run `make generate`.
- [ ] Run targeted tests, `make lint`, review, push, open the PR. Stop at the merge queue: a tool schema changed without a live-model eval, which is Jesse's gate.

---

# PR 2: Message

### Task 6: Peer source for steering

**Files:** Modify `agent/events/steering*.go`, `agent/session_notes_selfecho.go`, `session_client_mutation*.go`, `session_queue.go`, compaction and message search. Create `agent/session_peer_message.go` and its test.

**Interfaces:** Produces `events.SteeringSourcePeer = "peer"`, `events.SteeringKindSessionMessage = "session-message"`, `clientMutationMethodSessionMessage = "evener/session/message"`, and `steeringSourceForRecord(record clientMutationRecord) events.SteeringSource`, which replaces every hard-coded `SteeringSourceUser` on a journal path.

- [ ] Failing tests, one per row of the spec's "It must not look like Jesse" table, each before and after a restart where the row involves the journal.
- [ ] Implement. Commit.

### Task 7: Accepting a message

**Interfaces:** Produces

```go
type PeerMessage struct { ID, FromRef, FromName, FromProject, Text string; Provenance *provenance.Causal }
func (s *Session) AcceptPeerMessage(ctx context.Context, m PeerMessage) (appwire.SessionMessageDelivery, error)
```

Delivery is one of `next_step`, `woken`, `waiting_for_user`, `stopped_by_user`. The frame is built here from the hub's facts and escaped with the `job_notify.go` helpers. `<agent-peer-message` joins `HarnessFrameOpeners`, `harnessTagPrefixes` and the fabrication runbook.

- [ ] Failing tests: one per row of "When it is read" that the daemon owns; hostile body and name can't close or forge a frame; the same ID twice gives one transcript entry; a crash between acceptance and reading gives one entry; the 21st unread message is refused; Clear with an unread message is blocked. Native and headless.
- [ ] Implement. Commit.

### Task 8: Hub delivery

**Files:** Modify `appwire/protocol.go`, `appwire/session_peers.go`, `server/appwire_session_tools.go`, `server/appwire_turn_handlers.go`, `cmd/evener/serve_wiring.go`, `serve_acp.go`, `cmd/evener-hub/internal/appsource/local_daemon.go`. Create `cmd/evener-hub/session_messages.go` and its test.

**Interfaces:** Produces `SessionMessageRequest{Ref, ClientMutationID, Text string; Provenance *provenance.Causal}`, `SessionMessageResponse{Delivery, MessageID string}`, and daemon-scoped `evener/session/message` carrying a `SessionActorProof` of kind `peer`.

- [ ] Failing tests: the frame names the authenticated sender; a sender in the request is an error; self, delegate, archived, crashed and remote refs are refused; an exited receiver is resumed and gets the message; the 21st message in 10 minutes is refused; the 11th message in a lineage is refused; text over 16 KiB is refused; the switch off refuses a session launched while it was on; an older daemon's method-not-found becomes a restart-required refusal.
- [ ] Implement. Commit.

### Task 9: `delegate_send` to a peer

- [ ] Failing tests: own delegate names win over refs; `max_wait_ms` with a ref is refused; a lost connection is retried once with the same ID; the tool exists with delegation off and in full-mode harness sessions; two-session and three-session loops stop at the lineage limit through real daemons.
- [ ] Implement in `agent/session_tools_peers.go`. Commit.

### Task 10: Client rows, docs and PR

- [ ] Failing tests in the web and native projections: a `session-message` steer renders as a notification from the named session and links to it; an unknown sender still shows the text.
- [ ] Implement in `appwire-client/typescript/steeringNotifications.ts`, `SteeringItem.tsx` and `mobile-native/src/projectedRows.ts`. Update session input, session questions and browser data flows. Review, push, open the PR, stop at the merge queue.

---

# PR 3: Connected hosts

### Task 11: Bridge and remote listing

The design is in "Connected hosts". Jesse approved both directions.

**Files:** Modify `internal/appserver/session_tools_connection.go` (reverse client for an identified hub), `cmd/evener-hub/internal/sshconn/ensure.go` (serve reverse requests), `cmd/evener-hub/session_tools.go`, `session_peers.go`, `session_messages.go`, `appwire/session_tools.go`.

- [ ] Failing tests with two real hubs: `peers` includes the connected host's sessions and names a host that couldn't be reached; a message crosses and its reply routes back; each side sees a sender ref it can reply to; the controller refuses every reverse operation except `peers` and `message`; two hosts cannot reach each other; the bridge sets kind `peer` and never Manager; either hub's switch off refuses.
- [ ] Implement. Update docs, review, push, open the PR, stop at the merge queue.
