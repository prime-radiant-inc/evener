# Projects across hosts: one identity per git repository

**Status: approach, reply route and the decisions below approved by Jesse. What remains my call is listed under [Choices to review](#choices-to-review).**

Resolves the open question in [Peer sessions](2026-12-24-peer-session-messaging-design.md#connected-hosts) about replies from connected hosts.

## Intent

Jesse runs one repository on several machines, through one or more hubs. Today Evener knows a project as a directory on one host, so the same repository is a different project everywhere it is cloned, and nothing that acts on "the project" can mean the repository. The navigation rail already merges such projects for display, and nothing else can use that merge.

Give a repository one identity wherever git names it, so that every project-wide operation reaches the same set of sessions: showing a project, and messaging a project's sessions.

## Decisions

Jesse decided:

- **Directory identity stays.** Project memory, history, state, favorites and archive keep their current per-directory keys. The repository identity is added beside them for grouping and addressing across hosts (approach A below).
- **Replies cross hubs.** A hub sends session messages back over the bridge another hub already opened to it, so a session on a connected host can answer (reverse requests below).
- **No exchange limit.** The existing cap of 10 session messages between sessions without a user turn is removed, for direct peer messages as well as project sends. Jesse ruled out limits of that kind.
- **Running sessions only.** A project message reaches the sessions of the project that are running when it is sent. It never resumes an exited session; a direct message to one session still does.
- **The existing rate window stays, and a project send counts once.** Each session keeps its 20 messages per 10 minutes. A project send counts as one of them however many receivers it has. There is no cap on receivers and no per-hub limit.
- **No probing of remote hosts for a missing origin.** A host session with no recorded origin is not probed for one.

Everything else here is my proposal.

## Scope

**Goals**

- A session can ask "who else is working in my repository?" and get every running session of that repository its hub can reach, on any host, and can tell which project that answer covers.
- A session can send one message to those sessions and get one receipt that says what happened to each.
- A session on a connected host can reply to a message that came from the controller hub, and can message a controller session directly.
- The rail's project row and the project-wide operations agree on which projects belong to one repository.

**Not included**

- Renaming or migrating any per-directory project identity or storage key.
- Sharing project memory or history between hosts.
- A web or phone control that messages a project. The agent tool comes first; a client can reuse the hub operation later.
- Merging two different repositories that hold the same code, such as a fork and its upstream, or a repository and a mirror.
- Coalescing repositories whose only remote is a local path or a loopback address, which `identifier.NormalizeRepository` rejects because they mean a different place on every machine.
- Probing git for a session that recorded no origin, on any host. The session's own record is the only source; a session launched before origins were recorded joins its repository when it restarts.

**Must not happen**

- A project message counts as Jesse speaking, answers a question, approves a request or releases a Stop.
- A message is dropped or shortened without the sender being told.
- A project message wakes a session that is not running. Only a message addressed to one session resumes an exited session, as today.
- The per-directory identity of any session, project or stored decision changes.

## Approaches considered

| Approach | Result |
|---|---|
| **A. A hub-side resolver, with directory identity kept** | Chosen. One index maps a repository to its projects on every source. Coalescing, peer rows and project messaging read it. No storage changes. |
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
    A->>A: resolve the repository to members on every source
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

**One normalization, in one function.** Two projects are one repository when `identifier.NormalizeRepository` returns the same value for their origin remotes. That function already removes credentials, default ports and a trailing `.git`, folds case for hosted forges, keeps SSH users apart for home-relative paths on generic servers, and rejects local paths and loopback hosts. It has two defects, fixed once in `identifier/repository.go` so every caller gets the fix: a scheme-less remote keeps a `?query` or `#fragment` in its identity, so a token in a remote URL can end up in the repository value, and a loopback host spelled with a trailing dot (`localhost.`) is not recognized as loopback. After the fix the value never carries a credential, and a hub never needs to clean an origin before normalizing it. The sanitized, link-shaped origin `sanitizeGitRemote` puts on thread rows (`cmd/evener-hub/app_git_head.go`) stays what it is for display.

**Who normalizes an origin.** Each hub normalizes the origins of its own sessions, which it holds raw. A hub never normalizes another host's origin: the thread rows another hub serves carry that hub's normalized `repository` for the session (`appwire.GitInfo` gains the field), computed where the raw origin lives. Short host names such as tailnet aliases keep their identity that way, where the link-shaped origin would be empty.

**Facts are kept per source.** The tree builder (`hubcore/tree.go`, `groupTopLevel`) groups sessions by project and applies the disagreement rule, and today it does so over one flat list of the hub's own sessions and every host's rows, so two hosts with the same directory path can clear each other's repository or lend one. The grouping and the disagreement rule run per source first: a directory's repository is decided among the sessions of that directory on that host only. The rail's later merge of the same path across hosts is display only, and a merged row carries a repository only when every member's repository agrees.

**The resolver.** One index per navigation capture maps a repository to its members. A member is a (source, project key) pair with that host's repository value, ordered local first then by source and key; two clones on one host are two members of one repository, and two hosts with the same directory path but different repositories are members of different repositories. The index is built once from the per-source rows of the published navigation snapshot and the roster, and coalescing, peer rows and project sends read it. For a connected host the hub also asks that host's hub for its project roster when a repository-scoped send is made (Part 4), because the snapshot's rows for a host are its last-known ones and would miss a clone created since, or every host, right after a hub restart. Two configured host names that reach one hub are one source. A session whose working directory was deleted keeps the project its hub recorded for it. A session with no recorded directory has no project: a project send from it is refused, and no send reaches it.

**Coalescing reads the index.** `navigationCoalesceRepositoryProjectsContext` (`cmd/evener-hub/navigation_projection.go`) groups by the index instead of grouping by repository itself, so display and addressing cannot drift. Its display rule is unchanged: a row merges only when its members span more than one source, and a repository with more than `maxNavigationProjectMembers` members stays as separate rows. Two clones on one host stay two rows and are one addressable project.

**Showing a project.** The merged row and its project page already hold the sessions of every member. The row's `repository` joins `NavigationProjectSummary` (`hubapi/navigation.go`), so a client can label a merged row by its repository instead of by one member's directory name. No client is required to change.

## Part 2: Seeing it

`SessionPeer` (`appwire/session_peers.go`) gains `repository` (the directory project's, omitted when there is none), `projectKey` and `instanceId`. `SessionPeersResponse` gains `scope`, the caller's own project: its repository, or its directory and host when there is none, so a session can tell which project a list of peers was drawn from. The project receipt (Part 3) reuses that `scope` field. The two `unreachable` lists have different shapes: a peer listing keeps its list of host names, and a project receipt lists each host with the reason it could not be reached. Peer search matches `repository` like the other fields. A session can then tell that a peer in `~/src/evener` and one in `~/work/evener-qICYX` share its repository, which the basename in `project` cannot say.

## Part 3: Messaging a project's sessions

**The call.**

```json
{"to": "project", "content": "Heads up: I'm rewriting session_queue.go on branch queue-split. Are you touching it?"}
```

`to: "project"` means "the other running sessions in my project": the sessions of my repository on every host when git names one, otherwise the sessions beside me in this directory on this host. A directory-scoped send ends receiver discovery at the local roster: it asks no peer hub, lists no unreachable host, and is decided by that roster alone, whatever the state of the hub's hosts. `delegate_send` resolves `project` before it tries a delegate ID or a session ref; a delegate is never named that way. `max_wait_ms` is refused as it is for any peer.

**Wire.** `SessionMessageRequest` gains `toProject` (bool). With it set, `ref` must be empty. The agent side sends the request shape it sends today (`agent/session_tools_peer_send.go`) with `toProject` instead of `ref`.

**Who receives.** For each member, the top-level sessions that the owning hub reports as running, minus the caller: the roster for a local member and the host's project roster for a remote one. Each receiver is recorded as the session instance the owning hub named, because a Clear keeps a ref and changes the session behind it. A host that does not answer, or that has `peer_messaging` off so it will not report its projects, is reported as unreachable with that reason, and the send continues with the hosts that answered; the delivery-side switch check still applies to every receiver already listed. A session that was a receiver when the list was taken but cannot accept at delivery, because it exited, crashed, was archived or was cleared since, is listed as not delivered with that reason. A session waiting on a question, or stopped by its user, is a receiver and follows the existing delivery table. Reads of every host and deliveries to every receiver run together, within the request's budget.

**A project delivery never resumes a session.** The single-message path delivers inside `withSessionResume` (`cmd/evener-hub/app_session_resume.go`), which holds the receiver's action ownership and deletion fence, then resumes an exited session and retries. A project delivery calls `withDeletionTargetOwnership` directly, so the fence holds and nothing is resumed. The list can be stale; the delivery rule is what holds.

**Delivery IDs.** The agent creates one client mutation ID per call, as today. The hub derives each delivery's ID from that ID, the receiver's ref as its own hub spells it, and the owning hub's verified hub ID, in the client mutation ID format; two configured names for one hub therefore derive one ID for a receiver. The derived ID is the daemon's deduplication key, the record key at every hub and the `message_id` the receiver sees, so a retry derives the same IDs and no receiver sees a delivery twice.

**Receipt.** `SessionMessageResponse` gains a project receipt:

```json
{"project": {
  "delivered": [{"ref": "local:035K...", "delivery": "next_step"}],
  "notDelivered": [{"ref": "local:035Q...", "reason": "that session is archived"}],
  "unknown": ["sfo:035R..."],
  "unreachable": [{"host": "sfo", "reason": "that host has peer messaging off"}],
  "counts": {"delivered": 4, "notDelivered": 1, "unknown": 1, "unreachable": 1},
  "scope": {"repository": "github.com/prime-radiant-inc/evener"},
  "messageId": "035Nk..."
}}
```

The lists come first and the summary last, because the tool result cap keeps the end of a long result: `messageId`, the caller's client mutation ID for a retry; `scope`, which rung `project` resolved to, so a sender whose project lost its repository is told that its send reached one directory; and `counts`, exact for every bucket. `delivery` uses the four values a single message uses. `notDelivered` names why each receiver did not accept. `unknown` lists receivers whose delivery was sent and whose outcome is unresolved: the message may have arrived. `unreachable` names each host the sending hub could not reach, with the reason: offline, peer messaging off, or an older Evener that cannot report its projects. Their sessions are not listed one by one. When the receipt is too long for the tool result, the tool layer's existing retention keeps the whole text and names where to read it. The single-session receipt stays as it is when `toProject` is not set.

**Limits.** These are Jesse's decisions and the only limits. A project send is charged once, at entry, at the sender's own hub; no later step of the send charges the sender again:

| Rule | Behaviour |
|---|---|
| Rate | A project send counts once against the caller's 20 messages per 10 minutes at the caller's own hub. A hub that receives deliveries of that send for its own sessions admits each one on its own merits and counts none against the sender's window. There is no cap on receivers and no per-hub limit. |
| Exchange | Session messages have no exchange limit: the 10-message cap is removed for every peer message. A runaway exchange is bounded by each session's rate window and by `peer_messaging` off. |
| Lineage | Each delivery carries the caller's lineage with one `message` entry, as a single message does, so a receiver can tell which send it answers and its reply carries the exchange's history. |
| Hub switch | `peer_messaging` off on the sending hub refuses the send. A receiving hub with it off reports that receiver as not delivered with that reason. |

**Refusals that name the whole send.** A caller with no directory and no repository; no receivers, when every source in the resolved scope answered and none had one, which is the local roster alone for a directory-scoped send and the roster and every peer hub for a repository-scoped one; rate exhausted; switch off. When the caller alone is running in its repository and a host did not answer, the send is accepted and the receipt names that host as unreachable, so an outage is never reported as an empty project. Each refusal is `notAccepted`.

**Records, and retries.** Every hub that attempts a delivery keeps one record for it, keyed by the delivery ID: the sender, the receiver instance and the outcome (accepted with how the session read it, refused with the reason, or unknown). The sending hub keeps the envelope it sent, the text and lineage, under the caller's message ID with the list of delivery IDs. Both live as long as the hub's rate window, as extensions of the in-memory rate record (`sessionMessageRates`, `cmd/evener-hub/session_messages.go`). The first attempt runs to completion in the hub even when the caller's connection drops. One rule covers every retry: a request whose client mutation ID the hub knows is that send, answered from its records and delivered again only to receivers recorded as unknown or not yet attempted, with the recorded envelope; an unknown ID is a first attempt of that ID when it carries text. The tool gains `retryMessageId`, which sets the call's client mutation ID to an earlier receipt's `messageId`, so a later retry never needs a new ID; its `content` must be empty or the same text, and an empty `content` is accepted only while the hub still holds the envelope for that ID, because there is nothing else to replay. A retry whose ID the hub no longer knows, after the rate window or a hub restart, and that carries the original text, is a first attempt of that ID: it lists the sessions running then, the deliveries it repeats to receivers that accepted before are dropped by each receiving hub's record, so they see nothing twice, and sessions that started since may receive the message. The receipt says whether the hub found a record. A retry by ID with no text, whose record is gone, is refused rather than run as a first attempt: its result says the first attempt's outcome remains unresolved and that a fresh attempt needs the original text. The agent never replaces an uncertain first outcome with a later definite one: when the first attempt's answer was lost and the retry is refused or finds no receivers, the tool result reports both, the refusal and that the first attempt may have delivered.

**What the receiver sees.** The same `<session-notification>` as today, with the sender's authenticated ref, name and project, plus `from_hub` when the sender is on another hub: that hub's display name as the receiving hub knows it, the controller's name from its identify on a host, or the configured host name on the controller. Nothing says "project" to the receiver: it is one message from one session, and its authority label stays `peer`. A receiver replies with `from`, as today, through the session message path whether or not it is a Manager.

**What Jesse sees of a cross-hub sender.** The "From session" row links the sender's ref when the ref's source is `local`, the serving hub's own hub ID, or a host name the client knows from its sources; the hub's own ID joins the initialize response so a client can recognize it. Any other ref is shown as text with the sender's name and the `from_hub` name, so the stored frame is never rewritten and the row needs no table of hubs.

## Part 4: Across hubs

Sessions on a hub and on its connected hosts already see and message each other in both directions ([Peer sessions, Connected hosts](2026-12-24-peer-session-messaging-design.md#connected-hosts)). The controller dials a host's hub and identifies itself with its durable hub ID and a signed peer key; each hub keeps every live bridge a peer hub has to it and treats a host it also dials as one hub when both directions prove the same key (`cmd/evener-hub/session_peer_hubs.go`); a host's hub asks the controller over the bridge the controller opened; `peers` lists the sessions of every connected hub, page by hub, and names the hubs it could not reach; and a direct message to a session on another hub goes through the hub that owns it (`messageAcross`). This design adds to that machinery and replaces none of it.

### Hub identity

The identify exchange already carries each hub's ID and a verified key. It gains the dialing hub's display name, which the receiving hub keeps beside the peer's hub ID for the sender row. Two configured host names that reach one hub are already one source for listing and messaging.

### The host's project roster

`peers` between hubs is one operation a hub answers for another (`answerHub`): it lists the answering hub's own running sessions, page by page. The request gains a `projects` member, answered from the hub's roster and the repository index: project rows (`key`, `source`, `working directory`, `repository`) and session rows (`appwire.SessionPeer` with the fields Part 2 adds), qualified with the same `source` the asking hub names and paged with the same cursor as `peers`. A session row carries the facts a send needs and skips the branch and whiteboard a listing shows, so a send does not run git on every host; a listing that shows those stays `peers`. The controller uses the read for membership and for receivers, following each page. The thread list another hub serves is not the source: it omits the whiteboard and the current directory, carries the branch saved at launch, caps its past rows, and knows nothing of the host's kept projects.

### Delivering a message from another hub

A message that arrives from another hub and a local message go through one delivery path at the receiving hub, `deliverMessage` (`cmd/evener-hub/session_messages.go`). What that path already does stays: the sender's hub is the connection's, never a field on the wire; the sender ref must be local to that hub and is re-qualified to it; the target is a session of the receiving hub, which keeps two hosts of one controller from reaching each other; the actor is `peer`; the sender's name and project come from the sending hub; and the receiving hub's switch, size, rate and archive checks apply. The design changes three things there:

1. **A delivery the hub's records already hold is settled from the record before any admission check.** An accepted or refused delivery is answered as recorded, so a retry is not refused by a later archive or switch change. A delivery recorded unknown is sent again to the listed instance with the same delivery ID, and the daemon's own keyed replay answers it; when that retry yields only a new refusal, the outcome stays unknown, because the earlier attempt may have delivered.
2. **A project delivery never resumes, is not counted, and lands on the listed instance.** The message says whether it is a direct message or a project delivery. A direct message resumes an exited receiver and counts against the sender's window at the receiving hub, as today. A project delivery names the session instance the sender's hub listed; the receiving hub delivers behind the deletion fence without resuming, refuses a receiver whose instance changed as cleared, and does not count the delivery, because the sending hub charged the send once at entry.
3. **A lost answer is resent with the same delivery ID** within the request's budget. A hub that knows the ID answers from its record and otherwise delivers. Only a hub still unreachable after that budget reports the receiver unknown.

### Replies

A host session replies to the `from` it was shown, `<controller hub ID>:<session>`, over the bridge the controller opened, and the controller delivers it through the same path above. The design changes one thing there: a top-level Manager gets the peer form of `delegate_send` whenever peer messaging is on, so a Manager that receives a project message can answer through the session message path like any session. Its Manager tools are unchanged, and its replies carry the `peer` authority label like any session's.

### What each side can reach

A controller session can reach every host its hub dials. A host session can reach its own hub's sessions and the controller's sessions, and two hosts of one controller cannot reach each other. `peers` on the host lists the controller's sessions by their hub-qualified refs.

### Mixed versions

An older host hub answers a cross-hub message with method-not-found, which today's send already maps to a refusal naming that host as needing an update (`messageAcross`). An older host hub answers a well-formed roster request with `appwire.CodeInvalidParams` (-32602): `SessionOperationRequest.UnmarshalJSON` rejects the `projects` member it does not know. A send reports that host as unreachable with that reason rather than guessing its projects, and continues with the hosts that answered.

## Security

- **Origin is a claim.** Any repository can set its `origin` to another repository's URL and join that repository's members on a hub, receiving project messages meant for it. Every host and hub in a bridge relationship belongs to the person who configured it, so this grants nothing they could not already read on their own machines. A repository that wants privacy from a hub's other sessions cannot have it through git identity; the limit is written here rather than hidden.
- **A repository value never carries a credential.** The normalization fix in `identifier.NormalizeRepository` removes a query string or fragment from a remote before the value exists, and a hub publishes only its own normalized value.
- **Cross-hub access is the access Jesse already approved for connected hosts.** A host's sessions can list and message the controller's sessions and no other host's. This design adds project deliveries to that channel. What a peer message can do is bounded: it is text, it carries the `peer` authority label, it cannot approve, answer or release a Stop, and the receiver's sandbox and approvals govern what it does next. The cost is tokens and attention, bounded by each session's own rate window and by `peer_messaging` off on the receiving hub, which stops the channel entirely. There is no numeric stop at the receiving hub for a peer hub that presents unlimited senders.
- **The dialer is authenticated and identified.** A cross-hub request rides only a connection that completed the bridge handshake and identify, and a hub answers it only for the hub that connection proved it is. A token alone authenticates access and never identifies a hub, which is why every hub fact comes from the identify exchange rather than from any request field.
- **A peer hub cannot fan out on another hub.** Each hub fans out only for its own sessions and sends one single-target message per remote receiver.

## Failures

| Failure | Result |
|---|---|
| A host cannot be reached when the fan-out runs | The receipt names that host as unreachable and lists none of its sessions; other hosts' sessions are delivered |
| A receiver exits or is cleared between listing and delivery | Not delivered, with that reason; nothing is resumed, and the session that replaced a cleared one receives nothing |
| A forward's answer is lost | Sent again with the same delivery ID within the request's budget; a host that knows the ID answers from its record; a bridge still down after the budget leaves the receiver unknown |
| The caller's answer is lost and the agent retries | The hub answers from its records and redelivers only to receivers recorded as unknown or not yet attempted; if the records are gone, a retry that carries the original text is a first attempt and the result says so |
| A retry by ID with no text, after the records are gone | Refused: the first attempt's outcome remains unresolved and a fresh attempt needs the original text |
| The retry is refused, or finds no receivers, after an uncertain first attempt | The tool result reports the refusal and that the first attempt may have delivered; the first outcome is not replaced |
| A reply from a host cannot be sent because the bridge is down | The reply is refused as unreachable, with the controller's hub named |
| The answer to a reply is lost | Sent again with the same delivery ID within the budget; the controller answers a known ID from its record, so an accepted reply is not delivered twice |
| Receiver crashes after accepting | Delivered after restart, once, as today |
| The caller has no receivers and every source in scope answered | Refused: no other running session in that project |
| The caller alone is running in its repository and a host did not answer | Accepted; the receipt names that host as unreachable and lists no receivers |
| A directory-scoped send while a configured host is offline | The host is neither asked nor listed; the send is accepted or refused on the local roster alone |

## Testing

Tests use the scripted provider with real hub and daemon code, assert behaviour rather than wording, and use real two-hub bridges where a rule depends on one.

- **Normalization:** a scheme-less remote with a query string and a remote with credentials normalize to the same value as their clean forms; a loopback host with a trailing dot is rejected; a table test in `identifier/repository_test.go` covers each shape.
- **Per-source facts:** two hosts with the same directory path and different repositories each keep their own; a host's directory with an origin does not lend it to the controller's directory at the same path; a directory whose sessions disagree has no repository; a session whose worktree was deleted keeps its project.
- **Resolver and rail:** two clones on one host and one clone on another host with the same origin resolve to three members and the rail row merges the hosts' clones; a clone created on a host since the rail last refreshed it is a member and its sessions receive a project send; two host names for one hub list each session once.
- **Peers:** a row carries its directory project's repository and the caller's `scope` names its own; a connected host's running sessions appear as rows with the host's current directory, branch and whiteboard; an unreachable host is reported.
- **Fan-out:** two clones on one host each receive the message once; sessions that were not running when the list was taken are not receivers and are not listed; a receiver cleared before delivery is reported not delivered and the replacement session receives nothing; a receiver being deleted at delivery is not reported as delivered; a host that does not answer is reported as unreachable; a send from a directory with no repository lists the local roster only, reports no host and is refused when the caller alone runs there, with a host offline.
- **Limits:** a project send counts once against the caller's rate window; a hub receiving more than twenty deliveries of one send delivers every one and counts none; two sessions exchange more than ten messages without a user turn and the next is delivered.
- **Records and retries:** after the caller's answer is lost, the same request is answered from the records, a receiver that exited since is still reported delivered and no accepting receiver sees the message twice; a retry carrying the original text after a hub restart is a first attempt, repeats nothing to a receiver that accepted, reaches a session that started since and says no record was found; a retry by ID with no text after the record expired is refused, sends nothing and says the first outcome remains unresolved; a retry refused after an uncertain first attempt reports both; a delivery recorded unknown stays unknown when a later attempt would be refused; a later call with `retryMessageId` replays the recorded text and refuses different text.
- **Not Jesse:** a project message leaves a pending question pending, before and after a restart, and never releases a Stop.
- **Forward:** a direct message to a host session ref reaches it, resumes an exited receiver and names no instance; a message from a controller session shows the controller's hub ID in `from` and its display name in `from_hub`; the host hub's switch off reports that receiver as not delivered; the bridge refuses a message whose target is not one of the receiving hub's sessions; a project delivery to a host receiver that exited is not delivered and not resumed; a host hub answers a delivery its records hold from the record.
- **Replies:** a host session's reply reaches the controller session through the existing cross-hub path, and the controller answers a reply whose answer was lost from its record rather than delivering twice; a top-level Manager with peer messaging on has the peer form of `delegate_send` and its reply arrives with actor `peer`.
- **Clients:** a cross-hub sender whose ref the serving hub cannot resolve is shown as text with its `from_hub` name; the controller's own view of a remote transcript links a controller session as the viewer's own.
- **Mixed versions:** an older remote hub's method-not-found on the forward names the host's hub as needing an upgrade; an older remote hub's `CodeInvalidParams` on the roster read names that host as unreachable and the send continues; the daemon's own method-not-found keeps the message that the session must restart; an older controller's refusal becomes the controller-needs-update message.

## Delivery

Estimates are production lines.

| PR | Contents | Estimate |
|---|---|---|
| **Resolve and show** | The normalization fix in `identifier`, per-source grouping and disagreement in the tree builder, the owner's normalized `repository` on thread rows, the repository index built from per-source rows, coalescing through it, `repository` on the project summary | 350 |
| **See across hubs** | The display name in identify, the `projects` member on the existing cross-hub operation, `peers` fields and the caller's `scope` | 300 |
| **Message a project** | `toProject` on the wire and the tool, delivery IDs, the delivery kind and instance on both message paths, the records with the known-ID gate, the fan-out including remote receivers through the existing cross-hub send, the receipt with scope and unreachable hosts, `retryMessageId`, the 10-message exchange cap removed for every peer message, agent retry reporting, client rows for the receipt | 550 |
| **Sender name and Manager replies** | `from_hub` from the receiving hub through the daemon, the hub's own ID for clients, cross-hub sender rows on web and phone, the peer form of `delegate_send` for top-level Managers | 250 |

About 1,450 lines. Each PR updates the docs it touches: the subsystem map rows for navigation and session input, [session input](../../product/session-input.md), [remote session actions](../../product/remote-sessions.md), the AppWire protocol reference, the generated clients, and the hub settings reference. The peer messaging design's Connected hosts section describes the machinery this design builds on.

## Left to the builder

- Where the per-capture repository index lives and how coalescing, `peers` and the send read it without a second pass.
- How the tree builder partitions its grouping by source before the rail's path merge.
- The delivery ID derivation, and how the `facts` selector maps onto the existing `localPeers` row builder.

## Choices to review

1. **Two clones on one host are one addressable project and two rail rows.** A project message from either clone reaches the sessions in both; the rail keeps showing two projects, each with its own working directory, so nothing changes in how the rail looks or launches. Jesse did not rule on this; it stands as my call.
2. **No origin is probed for, on any host.** Jesse ruled out probing remote hosts; I dropped the controller's own git probe too, so a session's record is the only source everywhere. A session launched before origins were recorded joins its repository when it restarts.
