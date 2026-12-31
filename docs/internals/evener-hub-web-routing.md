# Evener Hub Web Routing

Evener Hub serves the SPA shell for page navigation. The browser reads session
data and performs mutations over the authenticated AppWire connection at `/rpc`.
The [HTTP mux](../../cmd/evener-hub/web.go) retains document, image, asset, auth,
health, and subscription-debug surfaces.

- Deep-linkable page routes include `/`, `/new`, `/s/:ref`, `/thread/:ref`,
  `/settings`, `/settings/:section`, and `/credentials`.
- `/s/:ref/images/:sha` serves session images through the
  [session route handler](../../cmd/evener-hub/web_workspace.go).
- `/doc/file` serves one session document in two representations: `format=raw`
  is the capped head a doc pane renders, `format=download` is the whole file a
  client saves or hands to another app. `/doc/image` serves document images.
- `POST /api/speech/transcribe` accepts a private recording for
  [push-to-talk dictation](../product/dictation.md). It shares the voice
  transport and authentication checks and bypasses HTTP corpus recording.
- `/api/health` and `/api/debug/subscriptions` expose health and subscription
  diagnostics.

The `/_partials/*` fragment endpoints and session form-action endpoints are
unregistered. The session route handler returns 404 for unsupported
`/s/:ref/:subroute` paths, including `state`, `details`, and `tasks`. Other
unmatched paths may serve the SPA shell through the root catch-all route.

Sidebar navigation:

The sidebar is client-rendered: it reads typed navigation resources over the
authenticated AppWire connection and keeps its own keyed DOM, instead of
swapping in a server-rendered HTML partial.

- `evener/navigation/read` — the typed sidebar read surface. Its `manifest`
  resource provides the bounded descriptor/count index and attention summary;
  `section`, `pin_catalog`, `pin_section`, `catalog`, `project`,
  `project_page`, and `location` resources provide bounded rows and ownership
  details. The canonical request shapes, pagination rules, and response
  envelope are maintained in the [AppWire navigation resource matrix](../developing-evener/agentic-testing.md).
  Representation version 3 carries flat session summaries with compact activity
  counts. Session delegate, shell-job and watch collections use the session
  activity methods in the [AppWire catalog](../appwire-protocol.md); a navigation
  `location` remains a placement lookup. The separate `evener/archived/list`
  path retains bounded inline fork-original conversations and their disclosure;
  the normalized navigation graph stays flat. See the
  [session activity boundary](../product/session-activity.md#navigation-boundary).
- `evener/favorite/set` — set or clear a project's favorite (Pinned) decision;
  the typed method retains the explicit rejection for obsolete session-shaped
  favorite requests.
- `evener/project/delete` — delete every removable session under a
  path-validated local project and return detailed outcomes plus its committed
  navigation receipt.
- `evener/thread/name/set` — rename a live or ended session.

## Navigation identity and mutations

Project identity includes the full working directory; equally named directories
at different paths remain distinct projects. Source identity keeps projects on
different machines distinct. The
[navigation projection](../../cmd/evener-hub/navigation_projection.go) owns the
bounded resources and project tiers used by the client.

For a session absent from the navigation index, the
[navigation service](../../cmd/evener-hub/navigation_service.go) resolves its
placement through an indexed top-level row. A local session's current identity
can resolve to its stable workspace row, including after the daemon exits.
Child and fork locations retain their requested identity and nested placement.

A presentation surface that already knows its link names a top-level session
(the rail's row carries the navigation summary's session kind) places it in the
press's own tick. The route's location read still runs and confirms the
placement in the background; a stale hint is corrected through the ordinary
nested-owner path. Nested refs and callers without that fact keep the
location-first path, so a nested session still opens beside its owner instead
of landing in main.

The route holds its [placement](../product/browser-data-flows.md#finding-a-session)
until the requested ref changes or the route unmounts. A visible session pane
shares that placement without another read, so the parent's pin controls stay
current when a child opens beside it. A rail reveal releases its claim when
it finishes or the target changes. A pending mutation can keep
the same placement active until the affected views agree with the hub. Once
the last claim ends, a late reply cannot restore the old placement.

For a remote alias, one bounded location read asks the owning source for its
top-level placement. The controller preserves the source qualifier and uses its
own indexed root and revision; it never substitutes a local session with the
same ID. Source failure or a resolved remote root absent from the controller's
index returns unavailable, allowing a later refresh to recover. An absent
source or a source-confirmed missing session retains the gone outcome. Indexed
locations require no additional source read.

Project favorites use `evener/favorite/set`. Session pins use
`evener/session-pin/assign` and `evener/session-pin/unpin` with the navigation pin
catalog. A project deletion uses `evener/project/delete`, which validates its
working directory, reports per-session outcomes, and returns a navigation
receipt. Clients reconcile the returned invalidation targets through AppWire.
- Rename uses `evener/thread/name/set` for both live and ended sessions.

## Session snapshot and live delivery

For a live local `thread/read`,
[`mergePastThreadForRead`](../../cmd/evener-hub/app_threadread.go) fills missing
metadata from the saved session. Non-nil live tasks and diagnostics are
authoritative, including empty values: the merge does not load their saved
counterparts. In particular, live diagnostics bypass saved delegate-journal and
child attention-transcript reconstruction. Absent live fields retain their
saved fallbacks, and saved turns are projected only when requested and the live
read supplied none. Remote reads never merge this hub's local saved state.

When a local read fails because daemon ownership may have changed, the
[thread read handler](../../cmd/evener-hub/app_rpc.go) refreshes discovery. If that
refresh establishes a usable local route, the same request retries its live
read once. A child discovered by this refresh can therefore return its live
boot generation and deliver later child-qualified events on the first
subscribed read. Clients need neither a second read nor a periodic roster tick.

The retry reuses deletion-fenced source resolution and the existing subscription
admission and snapshot-to-live handoff. A descendant retains its own admission
and delivery identity even though it shares its owner's upstream connection.
Cancellation and deletion retain their typed outcomes. Incompatible owners
remain restart-required, and an unavailable owner retains the original read's
saved-history fallback eligibility, including when the one retry fails. This
recovery never launches or resumes a daemon, replays mutations, or retries a
remote ref against local saved state.

The [hub relay](../../cmd/evener-hub/app_relay.go) shares one canonical upstream
connection across a session and its descendant routes. The
[source relay](../../cmd/evener-hub/internal/appsource/relay_session.go) serializes
reads and keeps the snapshot-to-live acknowledgement barrier.

```mermaid
flowchart LR
    Admission[Admit one source read] --> Routes[Publish authoritative routes]
    Routes --> Acks[Drain pre-response acknowledgements]
    Acks --> Handoff[Install downstream subscription]
    Handoff --> Live[Resume ordered live delivery]
```

Only the admitted read owns unresolved route discovery. A queued read cannot
hold acknowledgements needed by the read ahead of it. Publishing authoritative
routes resolves that discovery and wakes parked deliveries before waiting for
their acknowledgements. Known targets retain their ordering barrier; updates
for a route that remains unbound do not enter a different session's stream.

The command stays active through downstream subscription. If the daemon
leaves while a second tab joins the same route, the hub defers that route's
announcement until the handoff ends. Both tabs can receive it together.
Other routes can receive their own announcements in the meantime.
The [relay guide](hub-relay.md) explains how the hub retains a copy without
blocking the source, limits pending deliveries, and discards stale bindings.

Cancellation releases read ownership. Connection loss fences the old epoch.
Rejoining establishes a fresh snapshot and ordered live stream. These rules
cover foreground and background reads from all AppWire clients. Reading
alone never launches or stops a daemon.

After a connection is replaced, the source relay restores each subscribed ref
separately. The first read queues a resync before the daemon answers.
A refusal can therefore precede a second hint on a successful retry.
The recovery loop leaves successful refs alone on that connection. A ref the daemon
refuses, such as a finished subagent with no runtime in a restarted daemon, is
retried with backoff while a subscription still wants it; one that no
subscription wants is read once and left. Refusals neither hold up nor
re-announce the other refs. Closing a subagent's pane does not withdraw its ref;
the hub's release of the whole tree does. Another replacement makes every
subscribed ref due again, is asked at once and starts the backoff anew.

### Stalled reads

The [dispatcher](../../internal/appserver/dispatch.go) takes a snapshot on each
connection's first slot wait, first high-water refusal and first full-queue
refusal. `refused` names the incoming method. `worker` names the serial request
or shows `idle`. `worker_phase` distinguishes handling (`handler`), waiting for
a read slot (`slot`, once the bounded off-worker wait backlog is full) and
queuing a response (`reply`). A slow read arriving while the 16 slots are
occupied waits off the worker, so later ordered requests keep dispatching.
`worker_ms` measures the whole request so far. A refusal can occur with `reads=0`.

Each slot wait that reaches 30 seconds gets one more snapshot with its wait
time (`stall_ms`). Snapshots count active reads by method and current phase,
plus queued outbound frames (`outbound`). `oldest_ms` measures
the oldest slot from admission. Each `<phase>_max_ms` measures the longest
uninterrupted stay in that phase among reads still there. The counts exclude
the request waiting for a slot. The snapshot omits completed phases.

`targets` counts distinct session addresses, including the source, across
[thread reads](../../cmd/evener-hub/session_tools.go), [turn lists](../../cmd/evener-hub/app_rpc.go)
and [item fetches](../../cmd/evener-hub/app_threadread.go). `owners` counts
distinct resolved relay roots. Unknown addresses and roots do not count.
No request IDs, session refs or message content enter the summary.

- `handler` covers work without a finer marker. `hub` covers remaining hub work.
- `resolve` finds the source, `roster` refreshes local ownership, and `source`
  reads directly from the source.
- `relay` includes waiting for the relay's command gate, `daemon` covers the
  upstream transfer, and `publish` covers route publication and acknowledgement.
- `subscribe` starts a [source subscription](../../cmd/evener-hub/app_relay_start.go).
  `relay_ready` waits for an existing relay to finish starting. For example,
  `targets=1 subscribe=1 relay_ready=15` can mean one subscription holds up
  fifteen other reads of the same session. The start belongs to the request that
  makes it. When that request goes away, one of the waiting ones starts anew.
- `fallback` includes looking up saved history and capturing a subscription.
  `saved` projects the saved history into a response.
- `reply` includes queue admission and subscription finalization.

## Session document reads

### From a reply to a file

Recognize paths without reading files. The browser enhances
[sanitized message blocks](../../cmd/evener-hub/frontend/src/panes/session/transcript/messages/fileReferenceDOM.ts)
only with a valid session ref, working directory, and source pane.
Keep authored links separate from inferred paths. Skip fenced code,
diagrams, and entity controls. Preserve modified clicks on bound
links. Before the directory arrives, [AgentMarkdown](../../cmd/evener-hub/frontend/src/panes/session/transcript/messages/AgentMarkdown.tsx)
guards eligible relative links. It blocks modified and middle clicks
and holds the last plain click to open if the path resolves.

When a reply streams or a thread changes directories, retire old callbacks and
leave one action per link. Test a path containing a delegate ID next
to a standalone ID. Only the second should open the delegate.

The [TypeScript client](../../appwire-client/typescript/fileReferences.ts)
checks the spelling and the boundaries of the advertised roots.
The [iPhone Markdown adapter](../../ios/Packages/EvenerUI/Sources/EvenerUI/Transcript/SessionMarkdownLinks.swift)
uses Swift's own scanner and link destination checks. Both recognize
`docs/web-ui/README.md` in prose and `README.md` in inline code.
Use an explicit Markdown destination for `Makefile` or a path with
spaces. A numeric location can identify a passage for the reader.
It does not scroll the pane to that line.

### From an open Markdown file

Rendered [Markdown](../../cmd/evener-hub/frontend/src/panes/doc/DocPane.tsx)
in an open document resolves a local link against that document's own
directory, then binds the result through the same file-reference checker
and served roots as a message link. A sibling path, a parent path inside a
served root, and an in-scope `file://` URL open as tabs in the session's
existing secondary group on desktop; on phone, Back walks back through the
source documents to the conversation. Local links that cannot bind to a
served root are refused in place with an alert. Web URLs, custom schemes, and
pure query or fragment links do not open a document. Modified and non-primary
clicks keep their browser behavior.

### Which file opens

The [browser opener](../../cmd/evener-hub/frontend/src/panes/doc/openDoc.ts)
checks the exact source pane first. If it cannot use that pane, it
looks for a presented session or transcript with the requested ref.
Reopening a matching document replaces its source and read binding
before focus changes. Back can then return to the latest opener.
Aliases such as `./docs/skills.md` and `docs/skills.md:12` share a
file pane in one session. An image, a file from another session,
and a same-named upload at a different target remain separate.

If a link keeps opening the previous checkout, trace the switch.
The [agent](../../agent/session_env_swap.go) installs the new directory
before emitting `EnvironmentChangedData`. The [server](../../server/appwire_record_events.go)
updates the root session's working directory or the delegate's
thread projection and requests a resync. Check the next thread read.

When [DocPane](../../cmd/evener-hub/frontend/src/panes/doc/DocPane.tsx)
learns that the directory changed, a relative file follows it. A
live absolute reference keeps its target and can fail the new root
check. The pane hides the previous result as soon as the binding
changes. A late response cannot restore it.

A saved layout keeps only the normalized relative path for a
working file, even one opened by absolute path. Restoring that pane
uses the session's current directory. A saved artifact or scratch
pane keeps its absolute target. Wait for an authoritative thread
read before concluding the new root excludes it. Staged uploads
have their own targets. On iPhone, an open working file keeps the
session identity and absolute path captured when it opened.

### Resolving the request

The [document server](../../cmd/evener-hub/doc_serve.go) resolves a file against its
owning session's current directory for each read. Live reads obtain the current
daemon descriptor. Archived reads reload session metadata from disk rather than
using the navigation index's cached directory. Remote text reads route through
the owning host with the captured absolute file target.

An absolute path may also name a file in the session's retained artifacts
directory, `<stateDir>/sessions/<sessionID>/artifacts`. Agents file reports
there and link them by `file://` URL, so the transcript turns such a link into a
document read. The artifacts directory is a second boundary beside the current
directory. The server applies the same containment check to each root.
Relative paths resolve only against the working directory. An absolute path
must fall within a served root, including the scratch directory described below.
A delegate's artifacts resolve through the live entry that reports
it as a running subagent, since they sit under its owner's project state
directory.

An absolute path may also name a file in the session's named scratch
directory, the tree its recorded meta names (`<base>/evener-<uid>/scratch/<tree
root>/<sessionID>`, under the temp base the session's daemon recorded, this
hub's own, or a world temp base; a session that has none there is served from an
older tree, `<base>/evener-scratch-<tree root>/<sessionID>`, also while an older
daemon runs it). Tools write screenshots and other
session-local output there and name those files by absolute path in messages
and tool results, so the transcript turns such a path into a document read the
same way. The `<sessionID>` in that path is the session that owns the
directory, not always the requested one: a delegate that shares its parent's
environment writes into the parent's scratch, so its meta records that owner
and serving resolves through the record. The scratch directory is a third boundary beside the other two,
never a widening of them: the same containment check resolves it, the read
opens through whichever root accepted the path, a session fenced for deletion
serves nothing from it, and a scratch directory that no longer exists on disk
answers as not-served rather than refused.

The owning hub announces `Thread.evener.scratchDir` when the session's scratch
exists and `Thread.evener.artifactsDir` when it serves an artifacts directory.
An unknown session supplies neither root. For a session on another host, the
controller forwards the roots its owner announced; it never substitutes its
own directories. A client can therefore open an absolute path from a remote
write without guessing where that session ran. The browser binds working file
links with
[docContent.ts](../../appwire-client/typescript/docContent.ts). The iPhone
uses [WorkingFile](../../ios/Packages/EvenerKit/Sources/EvenerCore/App/WorkingFile.swift).
Both resolve relative paths against the working directory and check absolute
paths against the session's roots.

Expanding a successful `write_file` in the web transcript shows the literal
text recorded with the call. If the transcript lacks the text, it shows the
tool result. [The source renderer](../../cmd/evener-hub/frontend/src/panes/session/transcript/tools/bodies.tsx)
keeps the full recorded text for copying, clips the preview by code point,
and distinguishes a successful empty write from missing input. Live and failed
calls cannot present proposed content as a completed write.
**Open beside** opens the current file from the session that
wrote it, so later edits appear in the pane without changing the transcript.
The hub sends a settled successful call's recovered literal source to clients,
with the aliases the dispatcher accepted shown under their canonical names; the
recorded call and its agent events keep the model's original bytes for audit.
For Markdown, **Raw** shows the source of the same preview; **Rendered**
switches back without another read. **Download** saves the file's original
bytes in either view, including bytes beyond the preview limit.
[Remote transfers](../product/remote-sessions.md#documents-and-downloads)
use a separate request to the owner. Preserve that boundary when adding
an opener. Never substitute a path on the controller for a missing remote
file. Test a file larger than two preview windows, a range, a short chunk,
and an unavailable host with the [route tests](../../cmd/evener-hub/session_document_route_test.go).

A missing archived metadata file returns `ResourceNotFound` (HTTP 404). Other
metadata read or decode failures return `SessionUnavailable` (HTTP 503), so the
shared document read owner keeps its paced retry demand instead of treating a
temporary metadata fault as a missing file. Raw HTTP, image HTTP and AppWire
document reads share this classification. Once metadata is readable again, the
next read uses its fresh directory without rebuilding the navigation index.

The browser DocPane retains the document's captured target and
owning session during recovery. The browser's
[document read demand](../../appwire-client/typescript/documentReadDemand.ts)
paces retries while the reader is visible and connected. Hidden or disconnected
readers preserve demand for re-entry. Transient failures delay
the next attempt by 1, 2, 4, 8 and then 15 seconds, repeating at
15. For direct raw file reads, refusal (403), a missing file or session
(404), and an unsupported host (501) end the series. Reload, reopen, visibility or connection re-entry, and reader
refresh triggers start a new series. Image load callbacks do not expose HTTP
status. If an ordinary image fails its first probe, the reader
tries a bounded raw read. It keeps probing even if that read returns
403, 404, or 501. A readable fallback offers the file for download.
If the raw fallback reports a total above the image route's
8 MiB limit, probing stops. If an ordinary image is already
on screen, a failed refresh keeps that image and retries the
probe without a raw read. For a staged upload, the raw result
decides whether to retry.

`/doc/file?format=download` serves the whole regular file through the same
three roots as a raw read. It supplies the filename in `Content-Disposition`,
supports `HEAD` and byte ranges, and uses `application/octet-stream` for an
extension outside its type table. For a host-qualified session the controller
requests bounded chunks from the owning hub. It never opens a same-named file
on the controller. If the owner disconnects or the file changes during the
transfer, the download stops. Ordinary reads still stop at 512 KiB.

On iPhone, [WorkingFileView](../../ios/Packages/EvenerUI/Sources/EvenerUI/Evidence/WorkingFileView.swift)
offers **Try again** on failure and pull to refresh after a successful read.
The [session scope](../../ios/Packages/EvenerKit/Sources/EvenerCore/App/SessionScope.swift)
checks the session identity before and after the transfer. Each
[save or share](../native-app.md#save-or-share-a-file-from-a-session)
downloads a new temporary copy. If the attachment has an expected hash,
the client verifies it before offering that copy to iOS. After the picker
or share sheet closes, the view discards its temporary export.

When the owning hub predates this method and reports method-not-found, the
controller's HTTP route answers 501, even when the owner's working preview
carried every byte; the pane's Download help tells the reader that updating
Evener on the session's host enables downloads.

### Check a change to file links

1. Run the [path cases](../../appwire-client/typescript/fileReferences.test.ts)
   and [message tests](../../cmd/evener-hub/frontend/src/panes/session/transcript/messages/agentFileLinks.test.tsx).
   Include punctuation, adjacent formatting, encoded traversal, a
   domain, and a literal percent sign. Compare the [Swift cases](../../ios/Packages/EvenerKit/Tests/EvenerCoreTests/App/WorkingFileTests.swift).
2. Use [different copies of the same file](../../cmd/evener-hub/doc_worktree_integration_test.go)
   in a checkout and a linked worktree. Enter, switch, and exit.
   Check the directory and returned bytes locally and through a
   remote owner. Test an old absolute target and a [symlink swap](../../cmd/evener-hub/doc_serve_confinement_test.go).
3. In the [reader tests](../../cmd/evener-hub/frontend/src/panes/doc/useDocumentRead.test.tsx),
   delay the old read past a failed replacement. Lose only the
   owning host, then reconnect. Check content, retry intervals,
   and cleanup after close.
4. In a browser, open a link with the keyboard from a secondary
   conversation. Reopen it from another pane, narrow the window,
   and use Back. Check the source draft and reading position.
   Overwrite an image at the same path and check the visible pixels
   after Reload on desktop. In a phone browser, go back and reopen
   the link. On iPhone, test taps, selection, refresh, Back,
   and VoiceOver separately.
5. In the [document pane tests](../../cmd/evener-hub/frontend/src/panes/doc/DocPane.test.tsx),
   click a sibling, a parent path, an in-scope file URL, a root-escaping
   relative path and outside file URL, and web and custom links in rendered
   Markdown from both local and remote sessions. Check refused paths prevent
   navigation and show the in-pane alert.
