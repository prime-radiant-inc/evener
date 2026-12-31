# @evener/appwire-client

The framework independent TypeScript client for Evener's AppWire protocol.
It uses TweetNaCl for its optional pairing subpath and exports the client, the connection seam
applications program against, the transport contract, generated protocol
types, wire errors with their session classifiers, the rejection classifier
and the user-facing message helpers every failure display goes through, the
pure question formatter, the ask_user question parser and the answered recap
it reads back out of a transcript, the live-question derivation an answering
dock renders from a thread, the batch reconciliation that keeps an in-flight
answer's questions frozen while late ones arrive, the ask-dock store that
reconciliation feeds (`createAskDockStore({ send })`, a framework-free store
each app points at its thread source with `followThreads`), the attachment count, size
and type limits every composer rejects a staged file against, the `[image N]`
marker splicing that anchors a staged image in the composer text and removes
it again, the translation that turns those markers into prose at send and
the composer input assembly that applies that translation and stages the
attached images beside the text, the thread view model and
its notification reducer, the activity tree parser, merge and disclosure
rules, the lossless job-output page codec, the ANSI escape parser both apps colour shell and job output with (`parseAnsiLines`, the byte-row parser and `AnsiTailBuffer`) the mermaid sanitize config both sanitizers apply and the mermaid fence rules both markdown renderers split on (`MERMAID_SANITIZE_CONFIG`, `fenceTokenTerminated`), the shared-notes gates (`canReadSharedNotes`, `canWriteSharedNotes`), the send/queue availability table, the
send/steer/queue/drain routing decisions a composer makes off it, the stable
delegate status rule, the delegate timing and model derivations both apps'
delegate details render from, and the continuation message a failed turn's
Retry submits in both apps (`TURN_CONTINUATION_TEXT`),
the shared slash invocation rules, and two command catalog stores with distinct
owners (`createCommandCatalog(client)`, the controller palette's global list,
and `createSessionCommandCatalog(client, ref)`, the owning session's loaded
commands and skills read only through `thread/read` diagnostics, with no global
fallback), the inline slash-completion token parser, menu merge, filter and
splice the composer's own menu is built from, the reasoning-effort labels
and picker ladders every effort chip and select share, the task-list
parser, aggregate sentence, status grouping and timestamp formatters the
tasks panel and native tasks sheet render from, and the tasks-panel store
both render out of (`createTasksPanelStore(listTasks)`: the triple plus a
coalescing `refresh` and a notification-following `watch`, over a
`TasksListRead` port so the web's reconnect-waiting read and native's direct
one both fit), the display formatters
both apps render counts, durations and clock times with (every duration and
age builds on `durationParts`, which floors to the largest whole unit:
`compactDuration`, `spokenDuration`, the rail's `relativeAge` and the task
list's `relativeTime` all agree that 90 minutes is 1h; `formatSpan` words a
caller-supplied span of seconds), the text and
argument helpers a tool call's rendering is built from, the marketplace
source label both apps show beside a registered marketplace,
the short lowercase session-state gloss a session row's second line leads
with, the browser's [pulse meter](https://github.com/prime-radiant-inc/evener/blob/main/docs/product/pulse-meter.md)
decoder and quiet thresholds (`decodeActivityRead`, `quietState`), the
credential labels both apps describe a provider instance's active
credential source, shadowed layers and test outcome with, the path picker's
flat row builder with the path helpers both apps' path fields share, the
model catalog view helpers both apps' model pickers are built from (searchable
options, provider grouping, per-row metadata and the flat picker row list),
the launch-config engine's pure half both apps' launch settings are built on
(option grouping, layer filtering, the form state populate/collect pair, the
inherited entries a collection control ghosts in, and the add-a-path decision
every path list gates on) with its wire gateway - `createLaunchConfigStore(client)`,
a framework-free store over the schema/layer/resolve/trust/path-validate
methods with a per-instance schema cache - and the per-layer draft editor
(`LaunchSettings`) the native settings screen drives over it, the new-session form's pure trio both apps' spawn
surfaces share (the per-launch option filter and override collection with the
schema-wins model/effort precedence, the plugin selection state and its
launchOverrides merge, and the harness rules: which harnesses take evener
models and which take a plugin selection), the built-in slash invocation
matcher and argument lookup both composers run a draft through before sending
it, the transcript display configuration both apps resolve (local over hub
over shipped), encode for local storage and summarize a transcript's content
level and advanced toggles with, the transcript projector
(`projectThread(model, config)`) that turns a thread's turns and items into
the rows a transcript renders - content-level filtering, the critical/intent/
thinking/hidden decision per item, disclosure eligibility and anchors - over
the same config, framework-free and with no host global, the keybinding group both apps' shortcut settings are built on (the action
ids, the chord AST with its overlap predicate, the default binding map, the
display rows, the override primitives and the semantic override validation) -
its registry is a framework-free store factory, `createKeybindingsRegistry(parse)`
returning a `getState`/`setState`/`subscribe` triple each app wraps for its
own view layer, and its chord parsing goes through a `KeybindingParser` port
the host supplies (tinykeys' `parseKeybinding` in both apps), so the package
names neither a store library nor a parser; that triple is
`createFrameworkFreeStore`, the base every shared store here is built on; the
disclosure store both transcripts keep a row's open/closed choice in across a
remount (`createDisclosureStore()`, the triple plus store-bound actions, read
reactively through the `isDisclosureOpenIn` selector); the keybindings
overrides store both apps' shortcut settings run on
(`createKeybindingsStore({ client, registry?, characterKeyTriggers?, drafts? })`:
one hub's `evener/settings/keybindings` get/patch/changed posture, reconciled
into the host's registry as a delta when it has one, with a checkpointed draft
editor over an injected storage port for a host that edits offline; the host
drives the connection lifecycle through `setSupport`, `beginReadyGeneration`,
`endReadyGeneration` and `detachHub`); the ready-generation fence that store
fences every await on (`createReadyGenerationFence(isSupported)`: the
generation, read-serial and write-token bookkeeping behind `liveHub`,
`readStillMine` and `writeStillMine`, so a reply arriving after the generation
ended, support dropped or the hub was replaced lands nothing) - and the doc-pane
URL builders, which hang their hrefs off a base origin the host supplies (empty
for a same-origin web
page). The doc-pane data layer is published at the `./docContent` subpath as
well, where `readDocFile` takes the host's `DocPort` - that base origin paired
with a fetch: the package issues no request of its own and names neither an
origin nor a credentials policy. `createDocumentReadDemand(read)` is the shared,
framework-free lifetime for later web and native readers: hosts drive active,
refresh, replacement and disposal demand while it keeps at most one physical
read in flight, rejects stale publication through `attempt.isCurrent()`, and
retries transient outcomes after 1, 2, 4, 8 and then 15 seconds, capped at 15
seconds. Each attempt's viewer-unique generation is a cache discriminator, not
a credential; `docImageReadURL` appends it only to an active reader's image
request. Ordinary `docImageURL` transcript previews keep their existing URL and
cache behavior. The module stores demand, timers and publication identity, not
file bytes. Platform visibility/foreground/source events and HTTP outcome
classification remain host-adapter responsibilities. This feature adds no
version fallback or alternate protocol. That subpath also exports the pure
file-reference contract described below. The hub overview store,
`createHubOverviewStore(client)`, is the same framework-free triple over a
`request`-only client port; it holds the fetch-once settings-overview read
both apps' hub settings render from. The archived list store,
`createArchivedListStore(client)`, is the same triple plus store-bound
actions (`refresh`, `loadMore`, `refreshLoaded`, `invalidated`, `reset`) over a
`request`-only port: each opened project's archived sessions from
`evener/archived/list`, paged by cursor and refreshed in place (a refresh
sends the list's revision and keeps its rows when the hub answers
unchanged); the host resets it when its connection is replaced or recovers.
`invalidated(targets)` marks the lists of the projects a navigation
invalidation names `stale` without reading them; the host refreshes the stale
lists it shows.
The scoped host read store, `createScopedHostReadStore()`, is the debounced
read about one host and project behind the New session plugin preview and the
web slash catalog: `start(inputs)` begins a read and returns its cancel,
`view(inputs)` reports the state for the inputs now (keeping the last response
for the same client, host and project, never another request's), and `retry()`
asks again. `pluginPreviewReadInputs` builds the plugin preview's inputs; each
app binds the store with a thin React hook.
The hub's own update check, install, and restart,
`createHubUpdateController({ client, awaitRestart })`, is the same triple
with the restart wait as a port: each app says how it notices the new hub.
`install()` writes the channel's verified artifact and re-checks;
`restart()` execs the binary already on disk. `awaitRestart` receives
`{ version, incarnation }` and resolves true when a different process answers,
which is what makes a same-version rebuild visible. `currentIncarnation()`
captures the process immediately before the restart so a lost response still
has a fresh baseline; a host without a health read may return null and fall
back to the check. The deprecated `apply()` still calls the combined
`evener/update/apply` RPC for older hubs.

The slash-completion module is ported from Beautiful UI's prompt-bar
completion affordance and ships its MIT attribution at
`LICENSES/beautiful-ui.txt`, inside the tarball.

## Automatic memory refreshes

The root export provides `MEMORY_CONTEXT_EVENT_KIND`, `parseMemoryContext` and
the shared display labels used by web and native refresh disclosures.
`parseMemoryContext` validates `raw.memoryContext` without reading files or
changing the recorded text. An invalid payload returns `undefined`; clients
then show the complete original text. Keep that source independently available
even when validation succeeds, because formatted Markdown can omit source content.

## Document file references

Use `@evener/appwire-client/docContent` to recognize a path and
capture its source. For working files, bind and rebind only after
you have the session's trusted, nonempty absolute working directory.
Pass any advertised `artifactsDir` and `scratchDir`. The functions inspect strings.
The owning hub checks the actual file when the reader opens it.

| Input | Function | Example |
| --- | --- | --- |
| Structured path, including spaces | `bindFilePath` for the working directory or `bindServedPath` for all three roots | `docs/first pass.md` |
| Prose | `findFileReferences` for a block or `parseFileReference` with `"prose"` for a candidate | `docs/skills.md:12:3` |
| Inline code | `parseFileReference` with `"code"` | `README.md` |
| Markdown destination | `parseFileReference` with `"link"` | `./Makefile` |
| Link that may also be a local file URL | `resolveFileLink` | `file:///repo/docs/skills.md` |

Prose needs a slash and an extension. Inline code accepts a bare
filename. Its extension must start with an ASCII letter followed
by zero or more ASCII letters, digits or plus signs, or be exactly
`7z`. Leave commands and extensionless code spans alone. For both
literal forms, drop a trailing `:line` or `:line:column` of digits.
Keep percent sequences literal.

For a Markdown path, remove the raw query and fragment, then the
numeric location. Decode once. `./README.md:12#note` names `README.md`.
`./README.md%3A12` names `README.md:12`. The leading `./` avoids a
scheme. Reject encoded separators. The separate `file://` parser
accepts an empty host or `localhost` and decodes the absolute path
without stripping a numeric location.

The binders reject `..` segments and collapse interior dots and
repeated slashes. Keep the resulting fields together.

- `path` names the file under the selected root. `cwd` holds that
  root. `readTarget` names the absolute file to request.
- `provenance` records whether the path was absolute or relative. On a working directory
  change, call `rebindFileReference`. A relative path follows the new
  directory. An absolute target stays fixed and may become unreadable.
- `root` identifies a special binding. Artifacts and scratch use
  absolute targets under the advertised directories. For a staged
  upload use `bindAttachedFilePath` with the absolute stage target,
  display name, and any `expectedSha` and `forceFile` options. It sets
  `cwd` to the empty string. Rebinding leaves all three kinds alone.

## Generated results

`MethodTypes` correlates each method's parameters and result. Fixed result
discriminators come from Go's `StringDiscriminators` catalog: host plans narrow
on `outcome`, and teardown retry results narrow on `outcome` and `hostKind`.
Use those generated unions directly when consuming results; the failure arms
carry `seam`, and planned results carry `plan` and `token`. The public Go arm
structs and their wire fields remain the protocol authority.

## Recorded transcript items

`encodeTranscriptItem` and `decodeTranscriptItem` reuse the reducer's cache
codec for one item. They preserve omitted text separately from explicit empty
text, identity-only markers, images, reasoning summaries, tool output and
errors. `mergeTranscriptItemVersioned` ignores an older item version and uses
the reducer's omission-tolerant replacement rules for equal or newer versions.
`mergeTranscriptTurnVersioned` applies the same recorded version precedence to
turn scalars while retaining the already-owned item array. These helpers do not
establish range coverage or own persisted turn metadata.

## Transcript reader reducer helpers

The transcript reducer is split by responsibility. The warning fold (`foldWarningParams`,
`joinWarningParts`, the bounded raw-frame fallback) lives in `warningFold.ts`, a
leaf module the reducer imports and that imports nothing from it. The cache
and checkpoint shape validators (`valid*`, the persisted-record types they
check) live in `transcriptValidators.ts`, and wire-item hydration (image mapping,
the omitted-text and identity-only marks, `wireItemToModel`, the tool-id
predicates) in `transcriptItems.ts`; both are leaves over `model` and
`types.gen`. The tool-call fold and turn/page history merge
(`mergeTurnHistory*`, `mergeOlderItemPageWithFolds`, `itemIdentityMatches`) live in
`turnHistoryMerge.ts`, which imports `transcriptItems` only. Versioned history and
the live overlay (history state, versioned merges, overlay display, read dispositions,
`applyReadResponse`/`applyReadModel`, `hydrateThread`) live in `transcriptHistory.ts`,
which imports `turnHistoryMerge` and `transcriptItems`. The persisted session record
codec (`cachedSessionRecord`, `threadModelFromCache`, the current-transcript
checkpoint) lives in `transcriptCache.ts`, which imports the validators and
`transcriptHistory`. `reducer.ts` is the notification fold and imports all of
them; no split-out module imports `reducer.ts`.

`mergeTranscriptReaderWindow(model, turns)` folds actual bounded local reader
rows into `model.history` with the reducer's ordinary versioned merge rules.
Equal/newer cached item versions can restore payload over identity-only history
records; older versions do not regress accepted content. It preserves the
model's other state, including its live overlay. It is a merge primitive, not a
coverage proof or a local-storage query.

`pruneBackgroundHistoryBodies(model)` returns an idle background model with
completed item bodies compacted to identity-only records. It retains identity,
version, position, round, call and completion fields needed for later upserts
and overlay handoff. Active overlays are projected through the normal display
fold and are not persisted by this helper. Call it only for the background
owner after writes settle; mounted readers retain their own full model. It does
not write cache rows, prove disk persistence, or compact a reader's displayed
history.

`applyOverlayEndForTranscriptHandoff(model, notification, now)` is the narrow
entry-backed repository path for `overlay/end`. It uses the reducer's normal
display fold, removes ended-round overlays already covered by recorded history,
and keeps uncovered ended-round slots until their recorded replacement arrives.
It leaves notices and overlays from other rounds alone. Use it only for the
entry-backed transcript handoff; ordinary `applyNotification` intentionally
retains its established end behavior for existing consumers.

## Host-scoped requests

`hostRequest(client, host, method, params, opts)` sends a typed request to the
selected host. Its method is limited to the generated `HostRequestMethod`
catalog, retaining the method's precise parameter and result types. An absent,
empty, or `local` host uses the plain client request;
other hosts use `evener/host/request`. Parameters, results, errors, and caller
timeouts pass through unchanged. AppWire owns the explicit forwarding catalog;
the hub enforces it and owns retry-safety classification. `LOCAL_HOST`,
`isLocalHost`, and `normalizeHost` provide the shared host spelling rules, and
`HOST_DEPENDENT_DISCOVERY_METHODS` lists the host-dependent browser calls: the
new-session discovery and validation calls, plus the Settings MCP servers
overview and OAuth sign-in, completion, and sign-out calls.

`RequestPort<Methods>` is the shared structural request interface, including
per-call timeouts. `LaunchConfigClient`, `MarketplacesClient`, `PluginsClient`,
and `LaunchLayerClient` combine `RequestPort<HostRequestMethod>` with
notifications, so browser adapters can bind them to a remote host without
advertising unsupported operations. A full `AppwireClient` or
`AppwireClientLike` satisfies these ports and retains every protocol method.
Use its plain `request` for local operations outside the forwarding catalog,
including `evener/instance/refreshModels` and `evener/instance/setModelDisabled`;
the credential store keeps its broad local client for those operations.

## Forwarded method catalog

`HOST_REQUEST_METHODS` and its `HostRequestMethod` type are generated from
AppWire's explicit host-request allow-list. The hub checks that same catalog
before forwarding; registering a new RPC never grants forwarding permission.
Retry classification remains with the hub because session mutations and admin
mutations have different replay guarantees.

## Job output pages

`evener/jobs/output` returns six raw-page fields: `offsetBytes`,
`bytesReturned`, `totalBytes`, `retainedStartBytes`, `encoding` and `data`.
Omit `beforeBytes` for latest output; supply it for a backward page ending at
that lifetime byte offset. Explicit zero remains zero. The default limit is
4 KiB and positive `maxBytes` limits are capped at 64 KiB.

The root exports `parseJobOutputPage(data)`, which returns a validated page
with `bytes: Uint8Array`, or `null` for invalid input. It accepts lossless `utf8`
and standard base64 without Node globals. `decodeJobOutputText(bytes)` renders
raw bytes; join contiguous pages before decoding split UTF-8 scalars.
`forEachJobOutputScalar` supplies source-byte spans for bounded rendering;
its callback returns `false` to stop the walk early.
`jobOutputPrunedBounds(error)` extracts the structured `jobOutputPruned`
floor and total from error code `-32014`.

A page can also carry `job`. Read that optional metadata from
`response.data.job`. The codec returns only the page fields and
the decoded bytes. Each application chooses when to read, how
much to keep, and how to resume.
The [output guide](https://github.com/prime-radiant-inc/evener/blob/main/docs/product/session-activity.md#job-output-pages)
defines snapshot selection, floor/EOF semantics and the current protocol.

## Session attention

Use `attentionState(wireState, facts)` to classify a raw `ThreadStatus.type`
or a normalized navigation state. `normalizeWireState` maps `closed` to
`ended` and `systemError` to `errored`. `approvalWaiting` mirrors
`hubapi.ApprovalWaiting`. See [the shared cases](https://github.com/prime-radiant-inc/evener/tree/main/testdata/attention).
`attentionNeedsYou` excludes failures. The Needs you band includes them.

For navigation rows, `boardState` uses `wakeFacts(row)`. A true
`wake_pending`, a positive running-job or armed-watch count, or a running
subagent on a live session can explain why a finished turn reads
`waiting`. A warning with a wake source reads `working` unless it also
carries a question, approval, or awaited reply.

Keep `Band` and `LiveBands` compatible with three-band consumers.
`liveBands` puts `waiting` rows after `working` rows in Working, newest
turn end first among waits. The [web rail](https://github.com/prime-radiant-inc/evener/blob/main/docs/product/attention-navigation.md#live-bands-on-the-rail)
splits out Waiting before it sorts each group. The iPhone Board implements
the classification in Swift. Waiting needs no new wire state or alert.
A Waiting row on the web shows a working indicator only when its
running-subagent count is positive. The hub can set `wake_pending`
from a child's state alone. That flag can put the row in Waiting
without giving it a status dot.

## Search grouping

The root exports `groupSearchResults(live, past)`, which orders a
`evener/search` response's rows for grouped rendering: a Past result carrying
`topLevel` (a matching subagent) nests under its top-level session's own row —
in the live section when that session is a matched live row, else in the past
section — and when the response carries no row for that session, a greyed
anchor is synthesized from the child's `topLevel` (a session that matched but
was cut from the page included). Each returned `GroupedSearchRow` says
`nested` (render indented) or `indirect` (grey it; the match came from its
subagents, and the row stays activatable). `countSearchMatches(rows)` answers
how many of the rows are the response's own matches: an indirect anchor is
context for its subagents' matches, not a match itself. Groups render contiguously at their
first member's position, children in match order; rows without `topLevel`
render flat exactly as before, and the helper resolves nothing and dedups
nothing — lineage is the hub's, and an older hub's response must render
unchanged. The web command palette and the native Board search both render
from this one implementation.

The root also exports the facts a session-details surface reads off a thread
(`sessionFacts.ts`): `hostIdOf(ref)`, `sessionHosts(sources, hubName,
hubConnected)` for a host's name and connection, `accessFacts(session)` for the
sandbox mode and network setting, and `loadedPluginNames(session)` and
`sessionToolNames(session)`, which return `null` for an unknown inventory and
an empty array for an empty one. `sessionToolNames` includes MCP tools under
their namespaced names (`server__tool`).

`sessionTitle(...names)` (`sessionTitle.ts`) picks what to call a session from
the names its sources give, best source first. The hub's stand-in for a session
without a name or a first message (`isStandInTitle`) counts only while no source
knows better.

## Find in session

`findInSession.ts` holds what every client's Find agrees on: `findNeedle` and
`textMatchesFind` (case and whitespace never decide a match), and
`findMatches`, `stepMatch` and `matchPosition` for stepping through matching
rows. Each client supplies the
text of its own rows and its own older-history demand.

## Older-history demand

`HistoryPaging` retains a requested older page until history advances. Attach
active readers with `activate()` and observe `getSnapshot()`/`subscribe()`;
release readers while their view is inactive. `request()` coalesces concurrent
reads and retries unresolved pages with exponential backoff capped at 30 seconds,
without an attempt or duration limit. `retryNow()` is the explicit retry affordance.
Pass a view or Find consumer identity to `request()`/`retryNow()`; `cancel()` with
that identity drops only its demand. Inactivity releases the reader, preserving
pending demand; explicitly leaving history cancels it. An in-flight page can still
merge, but a late failure cannot revive cancelled demand.
A fulfilled read without cursor progress remains pending without an error; only
a rejected read publishes its failure. Repeated error-free demand respects the
existing backoff; explicit retry after a failure can start immediately.
The supplied page key is an opaque cursor (including any trim boundary), `null`
for confirmed history end, or `undefined` while history is unavailable. Adapters
translate their store's end marker: the browser's loaded model has an absent
optional `olderCursor` at history end, while an unavailable model stays `undefined`. The
existing history store remains responsible for merging pages and scroll anchors.
Typed client-upgrade and deleted-target rejections remain explained failures.

### Entry-backed older pages and the baseline authority

The browser's entry repository — now the ordinary production route for every
session — extends the same reader intent with a persistent cache. The server
transcript remains authoritative; the entry repository is the browser's single
owner of recorded-history ingestion and persistence and the source of truth for
a session's cached transcript, writing keyed item, turn and coverage rows to the
existing `evener-session-cache` IndexedDB. It
mints an opaque *baseline identity* from its tab-local binding lifetime and its
source revision. The identity changes when an authoritative read, an identity
change, or the store's own reconciliation of an ambiguous frontier advances the
source revision, and the store explicitly retires it at a connection/reconnect
boundary (the same boundary that invalidates held histories), because a
reconnect can report the same boot generation, epoch and incarnation across a
gap. A same-connection reader close/reopen keeps the old
identity. The per-installation lifetime counter is bookkeeping, not a durable
connection identifier. Callers treat the identity as opaque and never decode it.

Every accepted older page is recorded as a page certificate under
`page:<readId>:<boundary>`, carrying the captured request cursor (the opaque
cursor the page answered, kept only as the successor edge to the certificate
whose `serverCursor` it equals), the page's request boundary, its returned
range and the baseline identity as `authority`. A cursor is never decoded or
invented. `mergeOlderItemPage` remains the versioned page merge, so a page's
older copy never wins over a newer held item.

The cache's older-window query anchors only certificates belonging to the
caller's authority, so one connection's baseline can never be stitched onto
another's chain. A **connected but unverified (ambiguous) frontier** is
uncertainty: it returns a distinct reconciliation result and the caller runs the
existing bounded authoritative reconciliation, never an ordinary cursor request
the server might accept, then re-certifies the fresh boundary. A baseline with
**no local certificate below the oldest row** is not uncertainty; it is an
ordinary network continuation and takes the existing server request. Only a
certified chain that ends with no remaining cursor is true history end. A page
is certified only when the shared reducer actually merged it, and only under the
authority captured when the request went out.

This contract is verified against the accepted cache at the store level. The
production browser cutover that selects this repository for all sessions has
since landed, so the ordinary browser is on this route. A local open with
complete cached coverage paints without an activation read; one without it
reconciles from the server through the existing bounded recovery (the 250 ms
lookup deadline before ordinary recovery can proceed). Active unfinished output
is memory-only and may exceed the background budget, and charged ended-body
overage is an accepted exception. Clear suppresses persistence for the existing
cache lifetime, renewed only by a new explicit foreground acquisition and
authoritative read or a new browser lifetime. The legacy client-side cache is not
migrated: old cached transcripts are discarded on upgrade and rebuilt from the
server.

## Session activity demand and subscriptions

`SessionActivityStore` owns typed activity for one connection, public session ref,
and ownership scope. It reads the session summary independently of collection
pages. `start()` observes only that summary; `observe("delegates" | "jobs" |
"watches")` acquires a collection's demand and returns an idempotent release.
`load` performs a one-shot read; `loadMore` reads the next keyset page when a
visible list approaches its boundary. Empty incomplete scan pages advance
without a repair action. `refresh(resource?)` wakes a read immediately; omitting
the resource refreshes summary and observed collections. `dispose` releases the
owner and ignores late results. Create a new owner when client, ref or scope
changes.

Consumers sharing a client, ref and scope lifetime share one store binding.
That owner coalesces collection demand and reads. Separate store instances
share wire subscription membership through leases; they do not share a second
collection cache or RPC registry.

The [session activity guide](https://github.com/prime-radiant-inc/evener/blob/main/docs/product/session-activity.md) describes
current browser and native binding lifetimes, collection demand and navigation
ownership. Keep those consumers on the same subscription lease as their
transcripts; importing the activity store alone does not migrate an application's
existing unsubscribe or replacing-read behavior.

`projectSessionActivity(snapshot)` is a pure projection of loaded activity into
the shared `ActivityTree` rendering model. It returns `tree`, `context`,
`summary`, domain `watches`, `complete`, `pending`, and `issues`. Summary known
counts remain independent of the tree's loaded-row counts. Missing parents
leave loaded descendants visible with incomplete evidence until their parent
arrives. Optional logical session IDs are preserved when supplied; opaque refs
are never parsed into IDs. The tree's revision is rendering-only, never a
response ordering authority.

`activityNodeID` qualifies session identity by ref, delegate identity by child
ref plus delegate ID, and job identity by owner ref plus job ID.
`indexActivityEntities` and `buildEntityView` use those same IDs. Entity views
also carry their original `logicalId` and `ownerRef` for actions and transcript
resolution. `findEntityView(entities, kind, logicalId, ownerRef)` finds a
transcript reference within its owning session and returns no result for
ambiguous evidence. API actions use the raw IDs/refs held by the row.

Watch presentation consumes `SessionWatch`, preserving receiver identity and
explicit `armed`, `ended`, or `unknown` state. Required `sourceRef` identifies
the physical source manager and scopes a resolved job target; `ownerRef` and
`receiverRef` retain logical recipient ownership. Readable target labels use
only already loaded entities qualified by that exact source ref and job ID,
with the raw target preserved when metadata is missing. The nested `watch` contains the
domain `EvenerWatchInfo` cadence, delivery ring/count, note, source/target and end
reason. Cadence functions take `EvenerWatchCadence`; `watchArmedLabel` takes
`SessionWatchState`. `buildWatchRows` namespaces row IDs by receiver ref and watch
ID. Unknown runtime state remains unknown even if retained watch data carries
an inactive boolean.

`getSnapshot()` returns `context`, `summary`, `summaryState`, and collection
states `delegates`, `jobs`, `watches`. Collection states expose typed `rows`,
`context`, `loading`, `pending`, `complete`, `hasMore`, `issues`, `error`,
`unavailable`, and `permanent`. Counts come from the summary, never the length of
loaded rows. Check `known` before displaying a count. `context.ancestryKnown`
distinguishes proven ancestry from bounded retained-source progress; an empty
ancestor list is root evidence only when ancestry is known. Observed pending
ancestry is paced without treating useful progress as a failure. `clock` options
inject timeout scheduling for deterministic tests.

Useful rows survive transient failures, stale cursors, and reconnects. Transient
failure retries continue while observed after 1, 2, 4, 8, 16, then 30 seconds,
capped at 30 seconds. A typed `sessionActivityCursorStale` rejection restarts only
the affected collection. Invalid inputs, deleted resources and unsupported
methods do not retry automatically. A source read `actionUnavailable` with an
explicit `retryDisposition: "automatic"` uses the same paced retry owner and can
heal on typed activity invalidation; definitive absence and unsupported resources
remain parked. Typed activity invalidations revalidate only
observed resources; subtree owners accept descendant changes routed to their
subscription. Collection pages merge stable identities only within the current
source epoch and root read lifetime. A thread resync fences all pre-resync
replies, including those emitted by the server before a workspace clear. The
requested routing ref and lease remain stable when an alias resolves to another
session. A changed resolved session identity retires former summary and
collection rows, issues, cursors and completeness together; observed demand
rebuilds only the replacement session. An opaque cache epoch change within the
same session keeps unrelated useful evidence. A resync retries demanded resources
against the current target even if its former target was unavailable.

Useful collection progress refreshes an observed unknown summary count at a
bounded pace, so retained index reconstruction can make its authoritative count
known. An unknown badge count alone does not start a collection scan.

Activity and transcript owners share wire membership through
`acquireThreadSubscription(client, ref)`. Its lease has `ensure`, `read`, and
idempotent `release`. `ensure` makes a lean additive `thread/read`.
`read(params)` preserves the caller's hydration fields and makes its rich read
acquire absent membership directly; it does not need a separate lean request on
that healthy path. After membership exists, independent rich reads run without
waiting on one another. Only membership acquisition/release is serialized.
Reconnect retires old membership generations. The helper owns no history,
mutation state, or retry loop.

Every pane, watch, outbox, conversation and followed session link on that
connection must acquire a lease, use `lease.read` for subscribed reads, and
release its own lifetime. Raw replacing subscriptions or direct
`thread/unsubscribe` bypass this ownership and can remove another mounted
owner's subscription. The final lease releases the wire membership; releasing
an activity view cannot unsubscribe a transcript that holds its own lease.

## Published subpaths

Besides the root, `package.json` `exports` publishes these subpaths:

- `@evener/appwire-client/palette` exposes the [Harbor web color roles](../../cmd/evener-hub/frontend/src/styles/tokens.css)
  as `webPalettes`, plus `mix` for OKLab tints. The extended `palettes` include
  `NativeExtras`. Both records are keyed by `light` and `dark`. The Swift app
  owns its [native theme](../../ios/design/README.md).
- `@evener/appwire-client/docContent` - the doc-pane data layer, where
  `readDocFile` takes the host's `DocPort`, and the path helpers both apps'
  document surfaces share (`filenameOf`, `isMarkdownPath`, `isImagePath`,
  `fileURLToPath`, `cwdRelative`). It also exports the pure source-bound file
  reference helpers (`bindFilePath`, `parseFileReference`,
  `findFileReferences`, `rebindFileReference`) and their types.
- `@evener/appwire-client/state/connection` - the connection state layer:
  `createConnectionStore()` is a framework-free store holding one host's wired
  `AppwireClientLike`, the `ConnectionState` mirror that follows it, and the
  negotiated `serverInfo`/`features`. Each ready generation publishes its
  matching metadata in the same store write, including automatic reconnect.
  `AppwireClient.initializeResult` exposes the most recent successfully
  negotiated response, cached before ready dispatch and null before the first
  handshake. Attaching an already-ready client adopts its cached metadata;
  attaching an idle client never dials. Every `AppwireClientLike` adapter provides
  `initializeResult`, null before its first handshake.
  Unknown additive feature flags are retained. `connect(client)` swaps the
  wired client with a reentrancy
  guard and a detach of the outgoing client's connection-state listener, so a
  replaced client never keeps a live subscription; `onConnectionNotification(store, handler)`
  follows whichever client the store holds across a swap. Replacement drops
  the outgoing metadata and terminal close clears it. The transport owns
  handshake/reconnect; this binding adopts results and has no view binding.
  Resolves to `state/connection/index.ts`, a barrel.
- `@evener/appwire-client/state/navigation` - the navigation state layer the
  web app's navigation store is built on, adoptable by native if it ever
  gains one: the resource-key vocabulary and
  classifiers (`types`), the snapshot and delta codec (`codec`), which
  validates every key it knows and drops a value-record key it does not, so a
  field a newer hub adds never fails an older app's read, the graph
  merge (`merge`), the deep-freeze helpers they share (`immutable`), the rule
  matching a hub invalidation target to a loaded resource and the revision it
  obliges it to reach (`invalidation`), and the revalidator that re-reads
  loaded resources on the hub's invalidations through injected request
  callbacks (`revalidator`), and the store itself (`store`):
  `createNavigationStore({ persistence })` is a framework-free store holding
  one hub connection's navigation state - capability and generation, the
  revalidator's loaded resources, the attention summary, the boot fan-out and
  the rail's expand state - over a `connect`/`request`/`onNotification`/`onReady`
  client port handed to `init(client)` and a `NavigationPersistence` port
  (`readExpansion`/`writeExpansion`) for expansion, with `projectNodeExpansionKey`
  naming a project's row, and the selectors the web app reads that state
  through (`selectors`): launch sources, section rows with their remaining
  count and next offset, whether a section may ask for another page,
  pin-section summaries, the project catalog and a
  session summary found by ref, each pure over `NavigationStoreState` and
  adoptable by native if it ever gains a store, and host grouping
  (`hostGrouping`): where a row, and a project whose rows live on several
  hosts, sit when a client organizes sessions by host (the web rail's
  Organize by and the phone Board's Hosts section), and the live attention
  model (`liveAttention`): Live's Needs you, Working and Idle bands with each
  band's order (`liveBands`), and the line that says why a row sits in its
  band (`whyLine`), read by the phone Board and the web rail, which part the
  Working band's waiting rows into a Waiting band of their own. The subpath
  resolves to `state/navigation/index.ts`, a barrel that names each module's
  exports.
- `@evener/appwire-client/state/extensions` - the extensions state layer both
  apps' plugin settings surfaces are built on: the marketplaces store
  (`createMarketplacesStore(client, gate)`, a framework-free store over a
  `request`/`onNotification` client port holding a hub's marketplace list and
  one cached browse result per marketplace), the installed-plugins store
  (`createPluginsStore(client, gate)`, the same port, holding a hub's installed
  plugins, their six mutations and a `pluginRevision` that moves as the hub
  announces a change). `gate` is the `HubWriteGate` those two stores share
  (`createHubWriteGate`), which serializes their writes the way the hub
  serializes them under one lock; a write that finds it held rejects with
  `HubWriteBusyError`. The global launch-layer store
  (`createLaunchLayerStore(client)`, the one `LaunchConfigLayer` the plugin and
  skill directory lists and the MCP server list are four fields of, read and
  written at cwd `/` and layer `global`), and `createHubWriteGate`, the one
  write gate the marketplaces and plugins stores share. Every store follows
  the same lifecycle: a notification subscription, debounced refetch,
  `connectionChanged` recovery (a list a host has read is read again when the
  connection is ready again, because the hub's broadcast only reaches clients
  that were connected) and the `start`/`reset`/`dispose` trio a host drives
  from its screen. The revision fence and lifecycle helpers the stores are
  built over are internal to the package. In every store fetches record their failure in state and
  mutations reject. `REFETCH_DEBOUNCE_MS` is the one debounce every store uses,
  exported from this subpath and from `state/credentials`. The subpath resolves
  to `state/extensions/index.ts`, a barrel that names its exports.
- `@evener/appwire-client/state/credentials` - the credentials state layer:
  `createCredentialInstancesStore({ ownClientId })` is the framework-free
  store core (`instances`) each app's Providers & credentials store adapts:
  the instance listing and its writes, the API-key, credential-file, sign-out,
  sign-in, status (`authStatus`) and probe RPCs, and the `evener/auth/updated` refetch with its
  own-echo correlation, over a `request`/`onNotification` client port; with
  the stale-listing refusal and its `staleListingHeld` predicate, the
  `foreignListingChange` predicate both hosts gate a credential probe on, and
  `listingEstablished` in the state. `createAuthStatusesStore(client)` is the
  hub's credential statuses (`evener/auth/list`) by provider, each with the
  error the hub found with its credential, over the extensions stores'
  lifecycle (it follows `evener/auth/updated` and re-reads on reconnect).
  Resolves to `state/credentials/index.ts`, a barrel that names its exports.
- `@evener/appwire-client/state/mutation` - the mutation state layer: the
  durable record shapes both apps' outboxes store (`MutationIntent`,
  `MutationRecord`, `MutationOutboxRecord`, `MutationOptimisticRecord`,
  `MutationRecoveryRecord`), generic over the attachment type so a host's own
  attachment bytes (the web's `Blob`) never enter the package, and the client
  provenance a shared outbox's readers need. `createClientIdentity(storage,
  randomSource)` is a factory, not a module singleton - the package names no
  browser global, so a host builds one instance over its own
  `ClientIdentityStorage` port (the web passes a lazy `sessionStorage`
  adapter; a host with none gets a per-process identity) and gets back
  `{ ownClientId, isOwnMutationRecord }`, each memoized per instance.
  `isOwnMutationRecord` claims an unattributed record (written before the
  field existed) as well as this instance's own. `createSecureUUID(source)`
  is the strong identifier source both the record shapes' `clientMutationId`
  convention and a generated client identity use; both take their
  `SecureRandomSource` (`randomUUID?`/`getRandomValues?`, both optional) as a
  required parameter with no default - `globalThis.crypto` is named nowhere
  in the package, so a host with no global Web Crypto passes its own source (the web's
  lazily-read, guarded `crypto`) rather than the package assuming one exists.
  `createSecureUUID` documents its own fallback for a source with neither
  method: a non-cryptographic id, not UUID-shaped, rather than a throw. The
  layer also carries `MutationOutbox`, the discovery half of an outbox: a class
  that enqueues through a `MutationOutboxStorage` port (the 14 calls this layer
  and the dispatcher make; the web's IndexedDB adapter implements it and stays
  in the app), announces a commit to sibling clients, and re-scans when a host
  says a scan is worth doing. Every host-shaped capability is an option - the
  channel, the lifecycle and visibility targets, the timer - and none defaults
  to a browser global, so no DOM type lives here. It carries
  `MutationDispatcher` too: one attempt at a time per target ref over the same
  port, a receipt reconciled into storage before the next attempt, a refusal
  turned into a recovery record with the daemon's own reason, and an outcome
  nobody can vouch for left `blockedUnknown` rather than replayed - the rule a
  client must not break after a lost connection. Every reaction to an outcome (a
  blocked mutation, a clear's response, a shared note's authority) is a callback
  the app supplies. `COMPOSER_METHODS` states the composer verbs and their wire
  methods once (with `PENDING_TURN_METHODS`, `DIRECT_FALLBACK_METHODS` and
  `composerVerb` derived from it). Its pure reconciliation (`reconcilePendingEntries`) turns
  those durable records plus a live `ThreadModel` into the `PendingTurnEntry`
  rows a composer's queue renders - identity-based, so an authoritative
  projection replaces the same outbox entry rather than duplicating it - and
  the pending-turns projection store built on that reconciliation:
  `createPendingTurnsStore({ threads, draft, identity })` is a framework-free
  store holding a host's own outbox/optimistic/recovery records plus the
  submission bookkeeping (`submittingRefs`, `submittedHere`) over a
  `PendingTurnsThreadsPort` (a ref's current `ThreadModel`), a
  `PendingTurnsDraftPort` (a ref's composer-draft revision, content and
  clear) and the host's own `ClientIdentity` (`isOwnMutationRecord`),
  generic over the attachment type like the records above. No storage
  adapter lives here either - just the shapes, the identity, the rules, the
  attempts, the reconciliation and the store built on them. Resolves to
  `state/mutation/index.ts`, a barrel.

A module is a root export when it is part of the client surface a consumer
takes to talk to a hub: the client, the wire types, the errors, and the pure
formatters and derivations a view renders wire data with. A module gets its own
subpath when it is a layer a consumer adopts as a whole or not at all - a data
layer that needs a host port (`docContent`), or a state layer the apps build a
store on (`state/navigation`). Later state layers go under `state/<name>/` with
an `index.ts` barrel, one `exports` entry, one qualification-manifest entry of
hand-written type uses and smoke calls, and one alias in each resolver (the frontend's `tsconfig` `paths` and its Vite and
vitest configs). The runner derives each specifier's surface from its entry.

Build and qualify from this directory with `npm run qualification`. The runner
packs the package and its installed runtime dependencies, installs those tarballs
offline into a temporary consumer with an empty npm cache, and then,
for every specifier the `exports` map publishes, checks ESM and CommonJS
TypeScript resolution and runs both runtime import forms against the names that
specifier promises. A subpath with no entry in the runner's qualification
manifest is not qualified, so the manifest and the `exports` map must name the
same specifiers. The runner also calls at least one export of every shipped
module on a trivial input, and checks the tarball contains each shipped module
and no source files or dependencies. It also runs the installed inspection and
discovery examples against a scripted local WebSocket server, verifying the
handshake, read-only requests, structured readback, and private output file.
The qualification command is run with the repository's configured Node 22
runtime.

The package carries the reusable mutation policy: the durable record shapes,
the outbox's discovery half, the pure reconciliation, and the
`MutationDispatcher` that serializes one attempt per target ref, reconciles a
receipt into storage before the next attempt, and leaves an outcome nobody can
vouch for `blockedUnknown` rather than replaying it. Applications own
credentials, caches, transcript storage, subscriptions, the transport (the
WebSocket and any authenticated `socketFactory`), the platform's own durable
storage adapter, and the per-platform authoritative-read and lifecycle
orchestration that drives the dispatcher. Connection loss during a mutation
leaves its outcome uncertain; callers must follow the protocol mutation
identity rules before retrying. The examples use Node 22's platform WebSocket
and therefore require Node 22 or newer. For a hub requiring an Authorization
header, provide an authenticated `socketFactory` from the host application's
WebSocket implementation.


## Read-only discovery

The installed `examples/discovery.mjs` program runs one selected hub read. Set
`EVENER_RPC_URL` and `EVENER_CWD` for the shared example connection, then choose
an action with `EVENER_DISCOVERY_ACTION`:

| Action | Read | JSON parameters |
| --- | --- | --- |
| `paths` | Complete a filesystem path | `prefix` (required), `limit`, `includeFiles` |
| `projects` | Recent project directories | `limit` |
| `validatePath` | Validate a path | `path` (required), `kind` |
| `gitHead` | Current Git head | `cwd` (required) |
| `search` | Find live and past sessions | `query` |
| `harnesses` | Available harnesses | None |
| `settings` | Settings overview | None |

Pass a JSON object through `EVENER_DISCOVERY_PARAMS_FILE`; omitted parameters
use an empty object. For example, from a consumer with the package installed:

```sh
EVENER_RPC_URL=ws://127.0.0.1:9180/rpc \
EVENER_CWD=/path/to/project \
EVENER_DISCOVERY_ACTION=paths \
EVENER_DISCOVERY_PARAMS_FILE=/private/path/discovery-params.json \
EVENER_DISCOVERY_OUTPUT_FILE=/private/path/discovery-result.json \
node node_modules/@evener/appwire-client/examples/discovery.mjs
```

For that example, the parameters file could contain
`{"prefix":"/path/to","limit":10,"includeFiles":false}`. Paths and URLs above
are placeholders; choose an appropriate hub and local private directory.

Standard output contains only the action, outcome, and result count when
available. To retain the full structured response, set
`EVENER_DISCOVERY_OUTPUT_FILE` to an absolute, nonexistent file path. The example
creates it exclusively with mode `0600`; it refuses to overwrite an existing
file. On a failed read, it closes and leaves the reserved incomplete file in
place so a concurrent replacement can never be deleted through a pathname
race. If no output path is set, the full response is not written to disk.
Known response fields are validated and unknown fields are retained in the
readback.

The shared connection example uses the platform WebSocket. If your hub requires
an Authorization header, adapt `clientFromEnvironment` to the authenticated
`socketFactory` described above before using these examples.

`@evener/appwire-client/pairing` owns temporary device invitation encoding,
comparison fingerprints, claim requests and encrypted credential decoding.
It is a separate subpath so ordinary AppWire consumers do not load NaCl. See
[the device pairing protocol](https://github.com/prime-radiant-inc/evener/blob/main/docs/device-pairing.md) for the wire contract.

`@evener/appwire-client/hubOrigin` exports `parseHubOrigin(raw)` and
`hubRPCURL(origin)` for HTTP(S) hub origins and their root `/rpc` WebSocket
endpoint. It rejects credentials, wildcard hosts, ambiguous numeric addresses,
query, fragment and non-root paths before URL normalization. Validation errors
are `HubOriginError` with `code` and `field`, never the supplied URL. Callers
retain their own reachability and credential policies; this module does not
change the low-level WebSocket transport URL API.
