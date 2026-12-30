# Projects across hosts: one identity per git repository

**Status: approach and reply route approved by Jesse. Details are my proposal; the ones most worth a look are in [Choices to review](#choices-to-review).**

Resolves the open question in [Peer sessions](2026-12-24-peer-session-messaging-design.md#connected-hosts) about replies from connected hosts.

## Intent

Jesse runs one repository on several machines, through one or more hubs. Today Evener knows a project as a directory on one host, so the same repository is a different project everywhere it is cloned, and nothing that acts on "the project" can mean the repository. The navigation rail already merges such projects for display, and nothing else can use that merge.

Give a repository one identity wherever git names it, so that every project-wide operation reaches the same set of sessions: showing a project, and messaging a project's sessions.

## Decisions

Jesse decided:

- **Directory identity stays.** Project memory, history, state, favorites and archive keep their current per-directory keys. The repository identity is added beside them for grouping and addressing across hosts (approach A below).
- **Replies cross hubs.** A hub sends session messages back over the bridge another hub already opened to it, so a session on a connected host can answer (reverse requests below).

Everything else here is my proposal.

## Scope

**Goals**

- A session can ask "who else is working in my repository?" and get every running session of that repository its hub can reach, on any host.
- A session can send one message to those sessions and get one receipt that says what happened to each.
- A session on a connected host can reply to a message that came from the controller hub, and can message a controller session directly.
- The rail's project row and the project-wide operations agree on which projects belong to one repository.

**Not included**

- Renaming or migrating any per-directory project identity or storage key.
- Sharing project memory or history between hosts.
- A web or phone control that messages a project. The agent tool comes first; a client can reuse the hub operation later.
- Merging two different repositories that hold the same code, such as a fork and its upstream, or a repository and a mirror.
- Coalescing repositories whose only remote is a local path or a loopback address, which `identifier.NormalizeRepository` already rejects because they mean a different place on every machine.

**Must not happen**

- A project message counts as Jesse speaking, answers a question, approves a request or releases a Stop.
- A message is dropped or shortened without the sender being told.
- A project message wakes a session that is not running. Only a message addressed to one session resumes an exited session, as today.
- The per-directory identity of any session, project or stored decision changes.

## Approaches considered

| Approach | Result |
|---|---|
| **A. A hub-side resolver, with directory identity kept** | Chosen. One function maps a repository to its projects on every source. Coalescing, peer rows and project messaging call it. No storage changes. |
| B. The repository becomes the project ID everywhere | Rejected. It rewrites storage keys across hub, web and phone, and has no identity to offer a repository without a remote. |
| C. Repositories mapped to projects by hand in `hub.toml` | Rejected as the base: it ignores what git already records and is configuration to maintain. It stays available as a later escape hatch for mirrors and forks. |

## How it works

```mermaid
sequenceDiagram
    participant S as Session on hub A's host
    participant A as Hub A (controller)
    participant B as Hub B (connected host)
    participant R as Session on B's host
    S->>A: delegate_send to="project"
    A->>A: resolve A's repository to members on every source
    A->>A: deliver to A's own running sessions
    A->>B: session message, actor peer, over A's bridge
    B->>R: deliver, with A's hub-qualified sender
    A-->>S: one receipt: each receiver and its delivery
    R->>B: delegate_send to="a-hub-id:session"
    B->>A: reverse request on A's bridge
    A->>S: deliver, with B's hub-qualified sender
```

## Part 1: Repository identity and the resolver

A project's identity has two rungs. When git names a repository for the session's directory, that repository is the project's identity on every host. Otherwise the project is that directory on that host, which is today's identity and stays exactly as it is.

**What makes two projects one repository.** Both recorded the same value from `identifier.NormalizeRepository` on their origin remote. That function already removes credentials, default ports and a trailing `.git`, folds case for hosted forges, keeps SSH users apart on generic servers, and rejects local paths and loopback hosts. It is the only normalization; no second one is added. It keeps SSH users apart only for home-relative paths on generic servers; an absolute path on a generic host is one repository for every login.

**Where the origin comes from.** Each session records `EnvInfo.GitOriginURL` at launch (`agent/session_init.go`) and again when its working directory changes (`agent/session_env_swap.go`). A hub sees that value in two forms: the raw remote for sessions on its own host, and the credential-free form `sanitizeGitRemote` (`cmd/evener-hub/app_git_head.go`) puts on the thread-list rows another hub serves (`app_threadread.go`). The two forms differ for some remote shapes, so a hub that normalized one for its own sessions and the other for a host's would give one repository two identities. The tree builder therefore applies `sanitizeGitRemote` to every origin before `NormalizeRepository`, so a repository normalizes to the same value from whichever host it is seen. A remote shape that form cannot express has no repository identity on any surface; that is a limit of what may cross the wire, written here rather than hidden. A directory project whose sessions disagree drops its repository; that rule stays.

**Filling gaps on the controller's own host.** A running local session with no recorded origin (launched before the field existed, or whose git probe failed) gets one from git: once per working directory per hub process the hub runs the same `git remote get-url origin` a session runs, and puts the result through the same sanitize-then-normalize step every recorded origin goes through. The result feeds the same tree accumulator the recorded origins feed. Remote sessions are not probed: the controller cannot run git on another machine, and whether `evener/git/head` can be forwarded to a remote hub is left for the builder to confirm; a remote session without a recorded origin stays out of the repository.

**The resolver.** One function in the hub:

- Input: a repository value from `NormalizeRepository`, or a session ref (the hub then finds that session's directory project, and that project's repository).
- Output: the members, each a (source, project key) pair, ordered local first then by source and key. A member is any project with that repository on a source the hub can read. For the hub's own sessions, that is the hub's navigation inputs. For a connected host, the hub reads that host's live thread list when the send is made and takes the projects its rows name, because the rail's retained rows for a host are its last-known ones and would miss a clone created since, or every host, right after a hub restart. Two clones on one host are two members of the same repository.
- Empty repository: the member is the session's own directory on its own host, so a project message from a directory that is not in a repository, or whose repository has no remote, reaches the sessions beside it. A session whose working directory was deleted keeps the project the hub recorded for it, as the rail already shows it under that project. A session with no recorded directory at all has no project: a project send from it is refused, and no send reaches it.

Every surface reads one repository, the directory project's: the tree's `Repository` after the disagreement rule. A peer row, the resolver and coalescing never read a session's own recorded origin, so a directory whose sessions disagree shows no repository anywhere and is nobody's member, and a session the rail does not show in a merged row is never reached through one.

The addressable key for a repository is `identifier.RepositoryProjectIDForScope(repository, "")`, which exists and is stable across catalogs. Rail rows keep their catalog-scoped keys; nothing about row keys changes.

**Coalescing uses it.** `navigationCoalesceRepositoryProjectsContext` (`cmd/evener-hub/navigation_projection.go`) takes its groups from the resolver instead of grouping by repository itself, so display and addressing cannot drift. Coalescing runs once per catalog, so it takes the resolver's members for the projects in the catalog it is merging. Its display rule is unchanged: a row merges only when its members span more than one source, and a repository with more than `maxNavigationProjectMembers` members stays as separate rows. So two clones on one host stay two rows and are one addressable project. That difference is intended.

**Showing a project.** The merged row and its project page already hold the sessions of every member, because the merge combines the tiers before the row is keyed. The only change is that the row's `repository` (the normalized value) joins `NavigationProjectSummary` (`hubapi/navigation.go`), so a client can label a merged row by its repository instead of by one member's directory name. No client is required to change.

## Part 2: Seeing it

`SessionPeer` (`appwire/session_peers.go`) gains `repository`, the repository of the peer's directory project, omitted when there is none. Peer search matches it like the other fields. A session can then tell that a peer in `~/src/evener` and one in `~/work/evener-qICYX` share its repository, which the basename in `project` cannot say.

`peers` keeps listing only what the caller's hub can reach. A session on a connected host sees its own hub's sessions and the hosts that hub dials; it does not see the controller's sessions, because its hub has no roster for the controller. A reply address still works (Part 4).

## Part 3: Messaging a project's sessions

**The call.**

```json
{"to": "project", "content": "Heads up: I'm rewriting session_queue.go on branch queue-split. Are you touching it?"}
```

`to: "project"` means "the other running sessions in my project": the sessions of my repository on every host when git names one, otherwise the sessions beside me in this directory on this host. `delegate_send` resolves `project` before it tries a delegate ID or a session ref; a delegate is never named that way. `max_wait_ms` is refused as it is for any peer.

**Wire.** `SessionMessageRequest` gains `toProject` (bool). With it set, `ref` must be empty. The agent side sends the same request shape it sends today (`agent/session_tools_peer_send.go`), with `toProject` instead of `ref`.

**Who receives.** For each member from the resolver, the top-level sessions that the owning hub reports as running, minus the caller. The roster decides for a local member. For a remote member the hub asks that host's live thread list, the same read that names the members on that host, because only that read can say whether the host answered; the navigation tree keeps a host's last-known rows and cannot tell a host that is unreachable from one that answered, and its rows are capped. A host that does not answer is reported as not reached, with no sessions listed for it. A session that was not running when the list was taken is not a receiver and is not listed. A session that was a receiver when the list was taken but cannot accept at delivery, because it exited, crashed or was archived since, is listed as not delivered with that reason. A session that is waiting on a question, or stopped by its user, is a receiver and follows the existing delivery table.

**A project delivery never resumes a session.** The single-message path delivers inside `withSessionResume` (`cmd/evener-hub/app_session_resume.go`), which holds the receiver's action ownership and deletion fence, then resumes an exited session and retries. A project delivery keeps the ownership and deletion-fence part and skips only the resume-and-retry step, locally and on a connected host, so the delivering hub applies the rule and not only the hub that listed the receivers. A receiver whose daemon exited is reported as not delivered with that reason, and nothing is started. The list can be stale; the delivery rule is what holds.

**Receipt.** One `SessionMessageResponse` gains a project receipt:

```json
{"project": {
  "messageId": "035Nk...",
  "scope": {"repository": "github.com/prime-radiant-inc/evener"},
  "counts": {"delivered": 4, "notDelivered": 1, "unknown": 1, "notReached": 0},
  "notDelivered": [{"ref": "local:035Q...", "reason": "that session is archived"}],
  "unknown": [{"ref": "sfo:035R..."}],
  "notReached": [],
  "delivered": [{"ref": "local:035K...", "delivery": "next_step"}],
  "deliveredOmitted": 3
}}
```

`messageId` is the caller's client mutation ID, for the retry below. `scope` says which rung `project` resolved to: the repository, or the directory and host when there was none, so a sender whose project lost its repository is told that its send reached one directory. `counts` is exact for every bucket. `delivery` uses the four values a single message uses. `notDelivered` lists receivers that did not accept the message and names why. `unknown` means the delivery was sent and its outcome was lost, as a lost single send is reported: the message may have arrived. `notReached` names a host the sending hub could not reach, with the reason; that host's sessions are not listed one by one. `delivered` lists receivers that accepted, and when the full list would not fit under the tool result cap that cuts the sender's view of the result, whole `delivered` entries are left out and `deliveredOmitted` counts them. Every other list is complete. The single-session receipt stays as it is when `toProject` is not set.

**Limits.** No new limit. A project send counts once against the caller's existing 20 messages per 10 minutes at the caller's own hub, as one message does, however many receivers it has. A hub that receives deliveries of that send for its own sessions admits each one on its own merits (switch, archive, crash, once-only) and does not count it against the sender's window, because the sending hub already counted the send. There is no cap on receivers. Every refusal reports itself; nothing is silently dropped or shortened.

| Rule | Behaviour |
|---|---|
| Lineage | Each delivery carries the caller's lineage with one `message` entry, as a single message does. The exchange limit of 10 session messages applies between the sender and one receiver, not across every receiver of one send: the hub counts the session messages it has handled in both directions between that pair, so replies from other receivers do not use up the sender's exchanges with one of them. The sender's own lineage is unchanged. This is my call, because counting every reply against one sender would end its follow-ups after five replies. |
| Hub switch | `peer_messaging` off on the sending hub refuses the send. A receiving hub with it off reports that receiver as not delivered with that reason. |

**Once only, across retries.** The agent creates one client mutation ID per call, as today, and retries the same request when the hub's answer is lost. The hub records, under that ID and for as long as it keeps the caller's rate window, the receivers it resolved and each one's state: delivered, not accepted, unknown, or not yet attempted. The first attempt runs to completion in the hub even when the caller's connection drops, so no receiver is left unattempted by a lost answer. A retry does not list receivers again. If the first attempt is still running, the retry waits for it within the request's budget and then answers from the record; otherwise it delivers again only to receivers whose state is unknown or not yet attempted, and never to a receiver that accepted. So a receiver that exits between the two attempts is still reported as delivered, a session that starts in between is not added, and a send that delivered cannot be refused on retry because the receiver list changed. The record's life is the rate window's. A retry whose ID the hub no longer knows is refused as expired, and the agent is told that a new send reaches the sessions running now. A hub restart loses the record the same way.

**Settling an unknown outcome.** Before the sending hub reports a forwarded delivery as unknown, it asks the host hub what became of that delivery, through the mutation status query the bridge already carries (`RemoteHubSource.MutationStatus`), and reports the answer. A receiver stays unknown only when that query fails too. The agent then has a way to retry the same send: `delegate_send` gains `retryMessageId`, which carries the `messageId` of an earlier project receipt and makes the hub treat the call as that same send, so the rules above apply and no accepting receiver sees the message twice. The tool result for a receipt with unknown entries names that retry.
**What the receiver sees.** The same `<session-notification>` as today, with the sender's authenticated ref, name and project. Nothing says "project" to the receiver: it is one message from one session, and its authority label stays `peer`. A receiver replies with `from`, as today.

**What Jesse sees of a cross-hub sender.** The "From session" row links the sender's ref. A ref qualified with another hub's ID names no session on the receiving hub, so the row shows that sender as text and links a sender only when its ref resolves on the receiving hub. The text names the hub: a controller names a host by the host name it configured, and a host names the controller by the name the controller sends with its hub ID when it identifies itself (Part 4). The web and phone row changes are listed with the forward PR.

**Refusals that name the whole send.** A caller with no directory and no repository; no receivers; rate exhausted; switch off. Each is `notAccepted`, so the agent reports a definite refusal.

## Part 4: Across hubs

Two hubs talk over a bridge: the controller dials a configured host and identifies itself with its durable hub ID (`appserver.IdentifySessionToolsPeer`). The remote hub records that ID on the connection (`Connection.peerHubID`, `internal/appserver/session_tools_connection.go`). Each hub's durable ID comes from `hubcore/hub_identity.go`.

### Learning hub IDs

The remote hub already answers the identify with its own hub ID (`SessionToolsPeerResponse.HubID`, `cmd/evener-hub/session_tools.go`); the dialer discards it (`sshconn/ensure.go`). The dialer now stores that ID on the `RemoteHubSource` for that host. The identify also carries the dialing hub's display name, which the remote hub stores beside the dialer's hub ID for the sender row, so a hub has a name for every hub it talks to.

### Forward: controller to connected host

The controller forwards a session message to a receiver on a connected host through the hub-to-hub input method the bridge already carries, `evener/hub/session-tools/input`, with the session message as its inner method. The forward serves two callers: a direct message to `<host>:<session>`, and each delivery of a project fan-out to a remote receiver. A direct message to a host ref lifts today's refusals in `admitSessionMessage` that require a local source and a local top-level session, and keeps the single-message admission, receipt and refusal shapes, so a refusal from the host hub returns as the same wire error a local refusal would. The remote hub's bridge handler (`registerRemoteInput`, `cmd/evener-hub/session_tools.go`) admits the new inner method with these differences from the Manager input it carries today:

- The actor is `peer`, not `manager`. Nothing else about Manager admission changes.
- The caller ref must be local to the dialing hub; the remote qualifies it with the dialer's hub ID, as it does for a Manager, so the receiver sees `from="<controller hub ID>:<session>"`.
- The remote hub has no roster for the caller, so the sending hub supplies the caller's name and project from its own roster, and the remote hub trusts them because the bridge is authenticated and identified. A local send still refuses a request that names its sender.
- The remote hub delivers through its own local path: admission, journal write, acknowledgement. A direct message resumes an exited receiver, as a local single message does; a project delivery does not (Part 3), and the bridge message says which it is. A project delivery is not counted against the sender's rate window at the receiving hub (Part 3). Its `peer_messaging` switch and the receiver's archive and crash rules apply there.
- The target ref is translated by the controller's source, as every forwarded operation is.

### Reverse: connected host to controller

The controller's bridge connection is a client connection to the remote hub, and the attach relay between the two hubs passes frames in both directions, so a request from the remote hub reaches the controller's client without a change to the relay. Today the only requests on it travel controller to remote. This design adds one request in the other direction.

- **Method.** One new reverse method, `evener/hub/session/message`, carrying the same fields as the forward message plus the sender's ref as the remote hub's own local ref, with no hub part in it. It carries session messages and nothing else: no turn starts, no steering, no approvals.
- **Server side (remote hub).** The remote hub finds the controller's connection by the controller's hub ID. The connection records that ID today; a registry from hub ID to live identified connection is added, and a reconnect replaces the entry. The server already sends requests toward a client it serves: a bound daemon connection carries `sessionToolsConnection.request` (`internal/appserver/session_tools_connection.go`), which allocates negative request IDs, keeps a pending map and routes the response in `receiveSessionFrame`. That machinery is tied to a daemon's runtime binding, and an inbound response on any other connection is answered with an error and reaches no pending call (`Connection.HandleMessage`). The reverse request reuses that machinery for an identified peer connection: pending map, response routing and cancellation on close are generalized from a bound daemon connection to an identified peer connection, with the same budgets a daemon reply gets. This changes the RPC server every daemon and hub share, which is why it is its own PR.
- **Client side (controller).** The controller's `appwire.Client` for that host installs a handler for the reverse method. Every inbound request currently routes to the daemon binding handler (`receiveSessionRequest` in `appwire/client_session_tools.go`, dispatched from `appwire/client.go`), which refuses without a runtime binding, so a hub-level handler is added beside it. The controller accepts the method only on a connection that completed identify. It takes the sender's hub from the connection alone, the hub ID it stored for the host it dialed on that connection. The sender ref on the wire must be that host's own local ref; one carrying a hub part is refused, as the forward handler refuses a caller ref that is not local to the dialing hub. So a faulty peer hub cannot name another hub as the sender.
- **Delivery on the controller.** The controller qualifies the sender with the remote hub's ID and delivers to its own local session through the same local path, with actor `peer` and the sending hub's supplied name and project. The response is the ordinary single-message receipt.
- **A bridge-received message targets a local session.** A message that arrives over a bridge, forward or reverse, must name a session of the receiving hub; a target carrying a hub part is refused. The controller-side handler marks the request as bridge-originated, as the hub's HTTP edge does for the dialer's own bridge, so the existing guard that stops a bridged request from dispatching to another remote source (`guardRemoteDispatch`) holds there too. A host therefore cannot route a message to a second host through the controller.
- **Neither bridge path carries a project fan-out.** Each hub fans out only for its own sessions: a hub resolves its caller's members and sends one single-target message per remote receiver, whether it is the controller or a host hub dialing another host. The bridge's inner method refuses `toProject`, so a peer hub can never make another hub's sessions the receivers of a fan-out.
- **Routing a reply.** A receiver replies to the `from` it was shown, `<hub ID>:<session>`. A hub resolves that source part in one of two ways: a hub ID it stored for a host it dials resolves to that host's source and travels forward; otherwise it resolves through the registry of hubs dialed into it and travels as a reverse request. A source part that names neither is refused as unreachable.

### Reverse volume

There is no per-hub limit. A peer hub's direct messages are counted the way local sessions' are: each sender against its own rate window at the receiving hub. Deliveries of a project send are not counted there (Part 3). A hostile or faulty peer hub that presents unlimited distinct senders has no numeric stop at the receiving hub; what bounds what a peer message can do is the receiver's authority label, sandbox and approvals, and `peer_messaging` off on the receiving hub stops the channel entirely.

### Seeing across hosts

`peers` answers from the caller's hub today: the local roster alone (`cmd/evener-hub/session_peers.go`). Goal 1 needs rows from the caller's connected hosts as well. `peers` therefore gains rows from every remote source the hub can reach, read from that source's live thread list and carrying the fields a local row carries, and the response reports each source that could not be reached. The fan-out's receiver enumeration for a remote member uses the same live thread-list read.

### What each side can reach

A controller session can reach every host its hub dials. A host session can reach its own hub's sessions and the hosts that hub dials, and can reply to, or directly message, a controller session by its hub-qualified ref. `peers` on the host does not list the controller's sessions; a controller session that wants a reply has already named itself.

### Mixed versions

No compatibility layer, matching the peer messaging design. An older remote hub answers the forward with method-not-found for the inner method. That refusal names the host's hub as running an older Evener that must be upgraded, because restarting the receiver's session changes nothing; the daemon's own method-not-found keeps today's message that the session must restart. An older controller never sends reverse requests. A newer host hub that sends a reverse request to an older controller receives its "unknown runtime binding" refusal and reports the controller's hub as needing an update; the host's session is told its reply did not arrive.

## Security

- **Origin is a claim.** Any repository can set its `origin` to another repository's URL and join that repository's members on a hub, receiving project messages meant for it. Every host and hub in a bridge relationship belongs to the person who configured it, so this grants nothing they could not already read on their own machines. A repository that wants privacy from a hub's other sessions cannot have it through git identity; the limit is written here rather than hidden.
- **Reverse requests add one direction of access.** A hub that has been dialed can now send session messages into the dialing hub's sessions, and into no other host's, because a bridge-received message must target a session of the receiving hub. What a peer message can do is bounded: it is text, it carries the `peer` authority label, it cannot approve, answer or release a Stop, and the receiver's sandbox and approvals govern what it does next. The cost is tokens and attention, bounded by the receiver's own rate limit when it replies and by the lineage limit on each exchange. There is no numeric cap at the receiving hub for a peer hub that presents many senders; turning `peer_messaging` off there is the stop.
- **The dialer is authenticated and identified.** Reverse requests ride only a connection that completed the bridge handshake and identify, and the controller accepts them only for the host it dialed. A token alone authenticates access and never identifies a hub, which is why the controller stores the hub ID from the identify answer rather than from any request field.
- **A peer hub cannot fan out on another hub.** The bridge carries single-target messages only. A hub's sessions become the receivers of a project message only when a session on that hub, or on a hub that has its sessions in its navigation catalog, sends one.
- **Local direct sends are unchanged.** A direct message to one session, local or remote, follows every rule a local peer message follows. A project delivery differs in two ways: it never resumes a session, and a receiving hub does not count it against the sender's rate window.

## Failures

| Failure | Result |
|---|---|
| A host cannot be reached when the fan-out runs | The host is reported as not reached with that reason and its sessions are not listed; other hosts' sessions are delivered |
| A receiver exits between listing and delivery | Not delivered, with that reason; nothing is resumed |
| The bridge drops after a forward was sent | The sending hub asks the host hub what became of that delivery and reports the answer; only if that fails is the receiver reported as unknown, and a retry with `retryMessageId` settles it without repeating an accepted delivery |
| The hub's answer is lost and the agent retries | The hub answers from its record of the first attempt and redelivers only to receivers with an unknown outcome |
| The bridge drops before a reverse request is sent | The reply is refused as unreachable, with the controller's hub named |
| The bridge drops after a reverse request was sent | The host hub reports the outcome as unknown, never as a refusal; the agent's existing retry sends the same request with the same ID, and the controller's once-only rule makes a repeated delivery harmless |
| A reconnect replaces the controller's connection | The registry entry is replaced; a reverse request in flight on the old connection fails and the sender is told the outcome is unknown |
| Receiver crashes after accepting | Delivered after restart, once, as today |
| The caller has no receivers | Refused: no other running session in that project |

## Testing

Tests use the scripted provider with real hub and daemon code, assert behaviour rather than wording, and use real two-hub bridges where a rule depends on one.

- **Resolver:** two clones on one host and one clone on another host with the same origin resolve to three members, including a remote whose credential-free origin form differs from its raw one; a local-path origin resolves to none; a directory whose sessions disagree has no repository on any surface, so a peer there shows none and a project send does not reach it; a session whose worktree was deleted keeps its project and is reached like any other session in it; a session with no recorded directory has no project, so a send from it is refused and no send reaches it; a session with no origin gets one from git once per directory.
- **Coalescing:** the rail row and the resolver agree on membership; the row still merges only across sources.
- **Peers:** a row carries its directory project's repository; a session without one omits it; a connected host's running sessions appear as rows, and an unreachable source is reported rather than omitted silently.
- **Fan-out, local:** two clones on one host each receive the message once; the caller and sessions that were not running when the list was taken are not receivers and are not listed; a listed receiver that cannot accept at delivery is listed as not delivered with the reason. A receiver whose daemon exits before delivery is not resumed, and its delivery still holds the deletion fence: a receiver being deleted or cleared at that moment is not reported as delivered. A host that does not answer the live read is reported as not reached with its sessions unlisted. The receipt's scope names the repository, or the one directory the send fell back to. A receipt whose delivered list would not fit under the tool result cap leaves whole delivered entries out and counts them, with every count exact.
- **Limits:** a project send counts once against the caller's rate window however many receivers it has; a send past the caller's remaining window is refused as a single message would be; a hub receiving more than twenty deliveries of one send for its own sessions delivers every one and counts none against the sender's window.
- **Retries:** after the hub's answer is lost, the same request is answered from the first attempt's record: a receiver that exited since is still reported delivered, a session that started since is not added, a receiver with an unknown or unattempted outcome is delivered once more, and no accepting receiver sees the message twice. A retry that arrives while the first attempt is still delivering waits for it. A lost forward is settled from the host hub's mutation status before it is reported unknown. A later call with `retryMessageId` set to an earlier receipt's `messageId` is that same send while the hub still knows it: it delivers again only to receivers reported unknown and names no new receiver. A retry the hub no longer knows is refused as expired.
- **Remote membership:** a clone created on a host since the rail last refreshed that host is a member of its repository and its sessions receive a project send.
- **Not Jesse:** a project message leaves a pending question pending, before and after a restart, and never releases a Stop.
- **Forward:** a direct message to a host session ref reaches it and resumes an exited receiver; a message from a controller session shows the controller's hub ID in `from` and the receiver's row names the controller's hub without a link that cannot open; the host hub's switch off reports that receiver as not delivered; the bridge refuses a request carrying `toProject`; a project delivery to a host receiver that exited is not delivered and not resumed.
- **Reverse:** a host session's reply reaches the controller session, and the receiver sees the sender qualified with the hub ID the controller stored for that host; the controller refuses the reverse method from an unidentified connection, a sender ref carrying a hub part, and a target that is not one of the controller's own sessions; a reverse request whose response is lost on the bridge is reported as unknown and the agent's same-ID retry does not deliver twice.
- **Mixed versions:** an older remote hub's method-not-found on the forward names the host's hub as needing an upgrade; the daemon's own method-not-found keeps the message that the session must restart; an older controller's refusal becomes the controller-needs-update message.
- **Trust:** a repository whose origin names another repository joins that repository's members, as documented above.

## Delivery

Estimates are production lines.

| PR | Contents | Estimate |
|---|---|---|
| **Resolve and show** | Resolver, one sanitize-then-normalize step for every origin in the tree builder, origin gap-fill on the controller, coalescing through the resolver, `repository` on the project summary and peer rows | 280 |
| **See across hubs** | `peers` rows from connected sources, unreachable-source reporting | 200 |
| **Message a project** | `toProject` on the wire and the tool, fan-out without resume behind the deletion fence, per-attempt record, per-pair exchange count, receipts with scope, counts, an unknown bucket and not-reached hosts, `retryMessageId`, agent retry, client rows for the receipt; remote members are reported as not reached until the forward PR | 480 |
| **Forward across hubs** | Bridge input with actor `peer`, direct sends to host refs, deliveries not counted at the receiving hub, hub ID and name from identify, hub-qualified sender facts, cross-hub sender rows on web and phone, remote receivers from the live read, lost forwards settled by mutation status | 350 |
| **Reverse across hubs** | Reverse method, server pending requests for identified peer connections, connection registry, controller-side handler, reply routing | 450 |

About 1,760 lines, 450 of them in the reverse PR because it changes the RPC server every daemon and hub share. Each PR updates the docs it touches: the subsystem map rows for navigation and session input, [session input](../../product/session-input.md), [remote session actions](../../product/remote-sessions.md), the AppWire protocol reference, the generated clients, and the hub settings reference. The peer messaging design's Connected hosts section points here.

## Left to the builder

- The function and file for the resolver, and how the tree builder calls it without rebuilding groups twice.
- How the sending hub matches a lost forward to the host hub's mutation status answer when the delivery ID was derived per receiver.
- Where the hub keeps a project attempt's receivers and outcomes: beside the in-memory rate record, with its lifetime.
- Where the hub keeps the per-pair count of session messages for the exchange limit, and what clears it, since a turn's lineage outlives the rate window.
- Whether `evener/git/head` can be forwarded to a remote hub. If it can, remote origin gap-fill is a small follow-up; this design does not depend on it.
- The reverse method's params type and where the controller-side handler lives beside the daemon binding handler in `appwire.Client`.
- How the registry of identified connections is keyed and swept on disconnect.

## Choices to review

1. **A project message reaches running sessions only.** Waking every exited session of a repository would spend tokens without a person present. A message to one session still resumes it.
2. **A project send counts once against the sender's existing rate limit, with no cap on receivers and no per-hub limit.** Jesse ruled out limits of that kind. The remaining stop for a misbehaving peer hub is `peer_messaging` off on the receiving hub.
3. **The controller does not probe remote sessions for a missing origin.** A remote session launched before origins were recorded stays out of its repository until it restarts.
4. **Two clones on one host are one addressable project and two rail rows.**
5. **The exchange limit counts per receiver for a project send.** Today's limit of 10 session messages without a user turn would count every reply to one project message together, so five replies would end the sender's follow-ups. I count it between the sender and each receiver instead, which adds a per-pair count at the hub. The other choice is to leave the limit as it is and accept that a project exchange ends after five replies.
