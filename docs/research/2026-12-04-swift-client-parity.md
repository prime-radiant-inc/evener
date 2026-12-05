# Swift iPhone parity audit

The Swift client installed as build 5 was based on `ac2fa892ce`. The comparison runs from that common ancestor through upstream `3e3dff8f1d`, inclusive of all 120 intervening commits. The native version examined is build 5 at `12012fdb87` plus the changes made for build 6. The Swift app in `ios/` and the hosted iPhone app in `mobile-native/` are separate clients. Changes to the latter do not automatically ship in the former.

## What to test against

- The [entity parser](../../appwire-client/typescript/entityLinks.ts), [entity IDs](../../appwire-client/typescript/entityIds.ts) and [web click handler](../../cmd/evener-hub/frontend/src/panes/session/transcript/EntityRef.tsx) define supported destinations and owner selection. The [file reference parser](../../appwire-client/typescript/fileReferences.ts) distinguishes prose, inline code and explicit URLs. Source locations such as `:18:2` identify the file. The web parser drops the line and column when opening it.
- The [Go catalog](../../appwire/protocol.go) is the wire authority. The native generated types and round-trip corpus were regenerated from that revision. Compilation of a method establishes its shape. A feature needs a real caller, routing and capability handling to count as available.
- The [reference reducer](../../appwire-client/typescript/reducer.ts), [history merge](../../appwire-client/typescript/transcriptHistory.ts), and [mutation dispatcher](../../appwire-client/typescript/state/mutation/dispatcher.ts) define behavior that generated field definitions alone cannot capture.

## Baseline workflows outside the release-delta inventory

The 120-commit comparison missed workflows that existed before its starting
point. This pass follows the web document pane, path fields, launcher, command
palette and settings at `3e3dff8f1d` and compares their user-facing actions
with the Swift app. A wire type by itself does not establish a native workflow.

| Workflow | Swift iPhone |
| --- | --- |
| Find a file without a link | **… → Browse files** or **Session details → About → Working directory** opens the session’s folder. Browse immediate children, reveal hidden entries, and search recursively by name or path. The web provides contextual document opens, project search and host path pickers. The standalone session browser is a native addition. [Web documents](../../cmd/evener-hub/frontend/src/panes/doc/DocPane.tsx) · [Native browser](../../ios/Packages/EvenerUI/Sources/EvenerUI/Evidence/WorkspaceFilesView.swift) |
| Open, save or share a working file | The reader previews text, Markdown and supported images, including image zoom. Both saving and sharing request the complete original. A document retains its session and path while the user navigates back to a folder, search or conversation. [Session document reads](../../ios/Packages/EvenerKit/Sources/EvenerCore/App/SessionScope.swift) |
| Choose paths in settings | Project overrides, launch paths and MCP config files have native file or folder pickers for the selected machine. Manual entry remains available for new output paths. [Web path field](../../cmd/evener-hub/frontend/src/widgets/pathfield/index.tsx) · [Native picker](../../ios/Packages/EvenerUI/Sources/EvenerUI/Settings/HostPathPicker.swift) |
| Repository in session details | The repository opens on recognized public forges. A local checkout supplements recorded session facts. Remote sessions use their own recorded metadata. [Native repository lookup](../../ios/Packages/EvenerKit/Sources/EvenerCore/App/SessionRepository.swift) |
| Remove downloaded conversations | Settings clears the on-device transcript history across paired hubs. The open conversation, unsent drafts and queued input remain usable. [Native history cache](../../ios/Packages/EvenerKit/Sources/EvenerCore/App/ConversationCache.swift) |
| Steer with the current queue | The waiting-message sheet offers one action for all queued entries. It targets the revision shown, preserves the composer draft, and keeps Stop available. [Web command](../../cmd/evener-hub/frontend/src/shell/palette/commands.ts) · [Swift waiting messages](../../ios/Packages/EvenerUI/Sources/EvenerUI/Composer/WaitingMessages.swift) |
| Change options for one launch | New Session exposes advanced options the selected host advertises for one run. The effective-config preview resolves them against the project and the draft retains its choices. [Web advanced options](../../cmd/evener-hub/frontend/src/panes/spawn/AdvancedOptions.tsx) · [Native advanced options](../../ios/Packages/EvenerUI/Sources/EvenerUI/NewSession/AdvancedLaunchView.swift) |
| Inspect the controller | Manage hub shows build information, storage paths, session-index information and the agent definitions the controller actually reports. [Hub overview](../../cmd/evener-hub/app_rpc_settings_overview.go) · [Native hub details](../../ios/Packages/EvenerUI/Sources/EvenerUI/Settings/HubDetailsView.swift) |
| Choose which events interrupt reading | Session alerts has independent failure, question/approval and haptics switches. Alerts can wait while a document is open or the composer is being edited. Release checks current Board state before showing a held alert. [Hosted phone settings](../../cmd/evener-hub/frontend/src/panes/settings/sections/notifications.tsx) · [Native alert delivery](../../ios/Packages/EvenerKit/Sources/EvenerCore/App/AppModel.swift) |
| Quote a selected range | A message’s **Select text…** action uses native selection handles. **Quote in reply** inserts the selected range into that conversation’s saved draft. The quick block quote remains available. [Web selection](../../cmd/evener-hub/frontend/src/panes/session/transcript/SelectionQuote.tsx) · [Native selection](../../ios/Packages/EvenerUI/Sources/EvenerUI/Transcript/QuoteSelectionSheet.swift) |

### Native hub operations and shared settings

- **Controller operations.** Manage hub checks the release or snapshot channel, installs updates and verifies the running process after a restart. Resident daemons exposes process information, blockers, safe retirement and confirmed force-stop. [Native updates](../../ios/Packages/EvenerKit/Sources/EvenerCore/App/HubUpdates.swift) · [Resident processes](../../ios/Packages/EvenerKit/Sources/EvenerCore/App/ResidentDaemons.swift)
- **Transcript display.** The native editor reads and writes the same revisioned mobile and desktop defaults as the web. The phone also retains a local override and preserves unsaved edits across conflicting hub updates. [Native display store](../../ios/Packages/EvenerKit/Sources/EvenerCore/App/TranscriptDisplayStore.swift) · [Web display controls](../../cmd/evener-hub/frontend/src/panes/settings/sections/TranscriptDisplayCard.tsx)
- **Pair another client.** The native settings screen issues invitation QR codes, shareable text and setup sound. The operator compares the selected receiver’s code. A direct sign-in link is also available for a trusted device. [Native pairing](../../ios/Packages/EvenerUI/Sources/EvenerUI/Pairing/PairClientView.swift) · [Wire protocol](../device-pairing.md)
- **Keyboard shortcuts.** Native Settings edits the shared bindings. A hardware keyboard can open the command palette, navigate sessions and operate the active conversation. The phone can also edit next/previous workspace-pane bindings for desktop. Return-to-send is a device preference. [Native bindings](../../ios/Packages/EvenerKit/Sources/EvenerCore/App/KeyboardShortcuts.swift) · [Web editor](../../cmd/evener-hub/frontend/src/panes/settings/sections/keybindings.tsx)

The web palette’s transcript command searches the active session. Project
creation already works in the native launcher. Neither is counted as a newly
discovered gap. Browsing the host filesystem needs a connection. The 100 MB
offline budget is for conversation history.

### Verification of these workflows

The live Swift tests listed files, directories and hidden entries and narrowed
a listing against a disposable hub with a temporary workspace. The native
remote-routing tests inspect requests to the selected host. Go tests exercise
single-hop remote search and verify that a missing remote document never opens
the same-named controller file.

The folded and unfolded Duo simulator journeys opened a nested file, searched
for it by name, returned to the results and restored the original unsent draft.
They also opened a hidden file through the inspector and saved a selected MCP
configuration file. Pro simulator journeys opened the full-file system share
sheet, delivered two queued messages together, reopened an advanced launch
override from the saved draft, inspected the hub roster and cleared history
after confirmation. Alert preferences survived reopening Settings and tapping
a banner opened the requesting conversation. On Duo, selecting words in both
a user message and an assistant reply appended the exact selection to the
existing draft. These interaction tests use the demo hub.

Two Swift clients on a disposable hub exercise shared transcript preferences,
keyboard edits and revision conflicts. Pairing tests use two receivers and
verify that only the approved receiver can collect the credentials, including
after the sending screen closes. The live hub tests also read the update status
and resident daemon inventory. Simulator journeys exercise installation,
restart and retirement against the demo hub. The pairing QR displayed by the
app decodes with both Core Image and the web receiver's QR decoder.

## Build 7 follow-up

The inventory below records what the build 6 audit found. The native follow-up covers the same upstream range.

| Area | Native behavior |
| --- | --- |
| Whole-transcript Find | The query first searches downloaded content. Opening the result list scans older outlines and fetches omitted bodies in batches. Results identify individual occurrences in messages, thoughts and tool output, including detail hidden by the reading preset. Selecting one reveals the passage. |
| History and transport | A capable hub serves up to 1,000 outlines per page. Reading and opening evidence fetch the needed bodies. A released reader can be superseded while other holders retain their subscription. The request’s reply deadline starts after the outgoing frame finishes sending. |
| On-device history | The 100 MB cache keeps ordered manifests and item files. An edit writes the changed body and reuses unchanged files. Reopening an ordinary outline window also reuses an already downloaded body when its identity and version still match. Offline Find covers the history retained on the phone. |
| Incoming shares | Files, images, URLs and text arrive through a Swift Share extension. A shared container holds them until the selected conversation or new-session draft persists the import. The same receipt protects against duplicate insertion after interruption. |
| Tool evidence | Note updates, added and removed URLs, compaction fields, intent, unrecognized arguments and diagnostics have native presentations. A note’s stored value takes precedence over its requested value. Long Markdown evidence can be expanded and copied. |
| Board and launch | Manager sessions have a marker. Project lists can order sessions by recent activity across pages when the hub advertises support, or within the loaded sessions on earlier hubs. Long-press previews show task progress and both note authors. Launch plugin details show components and resolver diagnostics. |
| Remote hosts | The native host settings screen opens the controller’s provisioning plan, accepts per-resource selections and shows the durable operation result. Credential transfers and conflict replacements require explicit selection. |
| Files and reading | The expanded Duo can keep the working file beside its source conversation. The file detail distinguishes recorded write input from the host’s current content. Each system notice has a stable identity, so prepending older notices preserves the reader’s place. Native Markdown keeps long table cells within a bounded column, preserves heading accessibility levels and uses smaller headings inside evidence. |

Whole-conversation search needs a connection to retrieve any missing history.
Swift keeps scanned bodies in the open session. The web search retains bodies
that match and records the identities and versions of nonmatches. A search
with few hits can therefore retain more transcript data on iPhone. Peak search
memory on a production-scale transcript has not been measured on either client.

The Duo simulator received a URL and a separate share containing a PNG and a
text file through Safari’s system share sheet. Evener was terminated and
reopened before import. Its new-session composer retained the previous text
and attachments. Store tests also cover import into an existing conversation,
duplicate receipts, attachment limits and interrupted saves. A Pro simulator
journey edited a query in the results list and selected two different occurrences
inside one older tool result. The unfolded Duo simulator displayed recorded write
input and the current file together, returned to the recorded write after closing
the file, and preserved a conversation draft across a separate file open.

The cache test admitted five 24 MB bodies into a 100,000,000-byte budget and
measured 96,030,720 allocated bytes after eviction. Cold-read, hub-removal,
and failed-write tests check the resulting contents. The provisioning tests
use controller responses and exercise selection, guarded resources and
operation recovery without applying changes to a real remote host.

## Build 6 findings by area

Each commit appears once under its main subject. These are source-level findings unless a test is identified below. The list covers changes in this revision range; features introduced before the common ancestor are outside the inventory.

### Authored destinations and agent guidance

Qualified sessions open a conversation, tasks open against their source session, and jobs use the owner encoded in the job ID. On a delegate tap, Swift checks the known child identities and pages the source session’s subtree until it finds the child or exhausts the available result. It verifies the parent chain for a descendant. An unresolved or ambiguous ID opens the source roster. Bare canonical watch IDs open Watches. The four explicit schemes are `session:`, `task:`, `job:` and `agent:`. External URLs and session files have separate destinations.

Upstream commits `db0565eeed`, `95181f006a`.

### Files and write evidence

Swift already reads a current file, saves the full file with its display name, and suppresses opening an inherited attachment. This pass matches literal versus encoded Markdown paths and preserves the whole-file size of binary previews. Completed `write_file` evidence now prefers the arguments the hub recorded after recovery, including during the transition from live output to saved history. The desktop also has a beside-pane preview.

Upstream commits `4332315f79`, `72e5ef1c04`, `b9197635b6`, `1359293ae6`, `b6966e8238`, `6dcd845138`.

### Questions and their choices

Repaired the live dock and settled transcript readers. The canonical option field is `description`. Recorded `detail` is still readable. Questions, explanations and option text use session-aware Markdown. The Board preview receives the first question, option labels and question count. Opening the session subscription supplies the call identity, full prompts, recommended options and multi-select rules used to submit an answer.

Upstream commits `8470e8bcc5`, `4606471195`.

### Mutation proof and retained-item ownership

Cold mutation status must consult the correct execution journal when multiple thread identities share a ref. The Swift dispatcher now carries the recorded thread ID on that lookup. Relay routing and retained fetch-cursor journal resolution run on the hub.

Two transport differences remain. If a first subscription is slow, another Swift holder can wait on that request until it settles. The reference client can retire an individual holder’s request. Swift also times the send and reply together, while the newer Go client can start its response timer after the frame is sent. A slow upload can therefore enter mutation reconciliation earlier on iPhone. [Native subscription registry](../../ios/Packages/EvenerKit/Sources/EvenerCore/Thread/ThreadSubscriptionRegistry.swift)

Upstream commits `bf88ebf1e9`, `f8af042dbc`, `331d67dc11`, `e2c3c6f031`.

### Outline sync, search and offline storage

Swift paints its 100 MB cache before an online read and resumes a validated snapshot. The committed length now advances with live history. A slim response can omit completed delegates, so Swift retains proven child identities within the same session generation. An uncached open still requests up to 40 transcript items with bodies. On a warm open, Swift fetches every changed body in the returned window, including collapsed tools. The web loads larger outlines, fetches bodies on demand and searches in two phases. Native Find operates on loaded rows and can page backward. [Native transcript reader](../../ios/Packages/EvenerKit/Sources/EvenerCore/Thread/ThreadStore.swift)

The audit reproduced a stale-row bug that predates this range. After the phone read an authoritative page, an older saved window from an unavailable daemon could reinsert an item the newer page omitted. A delayed history update could do the same. Swift now tracks which ranges the live source has settled for each history generation. The native cache still rewrites the retained window on disk for each save. [Native history merge](../../ios/Packages/EvenerKit/Sources/EvenerCore/Thread/HistoryMerge.swift)

Upstream commits `e19745c6b1`, `29e22a56b1`, `aa81fe15d9`, `790788efa7`, `95c4140fe5`, `ed52199353`, `5a728b9c80`, `5da2a091b4`, `54968bc708`, `595efd7305`, `d95d854078`, `876b7564f7`, `c7ecf61c23`.

### Transcript housekeeping and stated intent

The hub and reference clients now distinguish URL edits, note updates, typed compact-context changes and stated intent from incidental tool arguments. Native shows generic tool evidence for several of those operations. It does not implement the full specialized URL/note/compaction presentation or all of the web clipping and leftover-argument rules. Swift strings avoid splitting surrogate pairs when sliced by Character. Native activity cards already trim whitespace before falling back to an identity.

Upstream commits `a616b872ef`, `bda0be1cea`, `07d7344b7b`, `cda88bd3a9`, `eae890c20d`, `836ecad553`, `163d5c6821`, `e62a9276fb`, `eea392dc07`, `69e4175993`, `7c3c7cf982`, `79b381bf22`, `ea2eb53131`, `110bf2520e`, `0a1491cc5c`.

### Watch reports and job discovery

Native activity directories page the session-activity endpoint. The agent’s `job_list` tool has its own pagination. The Swift classifier now recognizes a watch notification dropped by the runaway guard. Its headline and severity distinguish a delivery failure from a watch firing or the monitored job failing. Tests use the daemon’s delivery payloads.

Upstream commits `99beacb8a7`, `7563840014`, `dd5641424f`.

### Board, projects and session previews

Swift has unread state, a session context menu, separate scoped detail directories and project browsing. The new Manager marker and opt-in recent-activity order within project sessions have no native controls. Native users open session details for the notes and task progress that the web exposes in row previews. [Native Board row](../../ios/Packages/EvenerUI/Sources/EvenerUI/Board/BoardSessionRow.swift)

Upstream commits `503c77fa9a`, `ba275a8aa9`, `d990895072`, `9047231dae`, `cc979c40dd`, `dcf8cc875b`, `1e87897e11`.

### Queue previews, shares and paste

Swift steers by queue entry ID. The waiting list shows attachment names and available file sizes. The transcript also shows image previews when supplied. Queue promotion retains that evidence. Editing restores supported skill and command selections. An entry whose inputs cannot be reconstructed stays in the queue. The two native composers share a Paste action for images, text and URL-only clipboards. The Swift target has in-app attachment pickers but has no Share extension to receive and retarget an external file. [Native queue presentation](../../ios/Packages/EvenerKit/Sources/EvenerCore/Transcript/PendingRows.swift)

The Go serializer can return `null` for the selection or mention list of a single queue entry. The generated Swift decoder now reads it as an empty list at that index. If a steer is rejected after an app restart, the phone restores the text and supported selections from its saved copy. When it cannot reconstruct every input, it keeps the original entry available.

Upstream commits `376f3c5a2e`, `10e7b8dad9`, `0ba2625f96`, `ee2f56f67c`, `b22e7aa9d7`, `d533784cd6`, `f5a9224ef3`, `51261825f4`, `eb712dd599`, `b6855ca447`, `394e0998e2`.

### Launch and provider selection

Swift has a provider-grouped picker and a per-plugin launch switch. An open session picker now observes its owning host, withholds stale choices while that host is offline and reloads its catalog on return. The launch screen lacks the new inline component inventory and plugin diagnostics. The CLI’s qualified model output and the hub’s credential-write rules run at their respective owners. [Native launch options](../../ios/Packages/EvenerUI/Sources/EvenerUI/NewSession/LaunchOptionsView.swift)

Upstream commits `ac55953164`, `63ca24f771`, `a9568df663`, `b1aa4b5e3e`.

### Host setup, operations and protocol inventory

The updated Swift catalog includes the provisioning feature bit, controller plan/run, bridge inspect/applyConfig, report types and the independent document-chunk RPC. Host inventory offers connection, deployment and credential operations. Native lacks the plan, per-resource selection, run and durable provisioning report UI. The bridge methods are hub-to-hub calls. Existing native operation refresh rebuilds latest/history for the current generation. [Native host inventory](../../ios/Packages/EvenerUI/Sources/EvenerUI/Settings/HostInventory.swift)

Upstream commits `e88f707ae3`, `8340fed4ff`, `3d4dc0a226`, `49907e245d`, `5ceca7e7ae`, `b3565d7428`, `9cee1de1c4`, `a3d7b623b2`, `f4d53b50e7`, `4367231d20`, `aece89f89c`.

### Transcript layout, document lifetime and shell

The Swift app uses its own native scrolling, Markdown table layout, passage tracking, disclosures and Duo navigation. DOM-node cleanup, browser shell measurement and WebView edge-rail changes do not update that implementation. The web’s notice-alias scroll restoration, per-match navigation in tall groups, and caption-host heading and long-table layout have no established one-for-one Swift behavioral verification in this audit.

Upstream commits `3d012f7df5`, `bd3b301ae2`, `47744487d0`, `51c7105886`, `6ca81e7103`, `df33703f68`, `f9a1567127`, `cbbc35df74`, `f61edddd7c`, `30c5dadd0e`, `3c85a0ec58`, `d14092219d`.

### Hub lifecycle and execution behavior

Build-stamp checks, lifecycle hooks, provider retry/schema behavior, compaction title retention, daemon priority, CLI resume resolution and the optional boot-resume sweep run in Evener’s services or CLI. Pairing the phone to a hub running those changes supplies the applicable behavior. Installing the phone client does not upgrade a hub, change `hub.toml`, or enable automatic boot recovery.

Upstream commits `19112e5f2c`, `f19cbacd7f`, `222e66fe7d`, `7964c33357`, `1daf74cbe2`, `9dc48dbbb2`, `75d30a79c5`, `ee8e032867`, `343d5b159b`, `c817e0a270`, `e60a3a5da0`, `47063b2a8d`, `611e81002b`, `5b205b8058`, `c93554930a`, `be8b8d9cd2`, `5f6093e87a`, `3e3dff8f1d`.

### Testing, research and documentation

Scenario anchors, browser test infrastructure and waits, probe isolation, workflow guidance and research have no new iOS runtime entry point. They were included in the range inventory.

Upstream commits `d5d032925a`, `62f2b370dc`, `244fbb0d34`, `34a5f5b4f8`, `42fa43f55f`, `0a539cc3fc`, `1613134e97`, `ffd1cb5dbe`, `db2ded551a`, `db681e211b`, `330a287096`, `9b1f2a1369`.

## Verification

- `go test ./internal/appwireswift ./appwire` checks the generated Swift files against the Go catalog. Swift conformance tests also decode the mixed queue fixture produced by the Go serializer.
- `ios/scripts/test-kit.sh` exercises the parser, owner and generation checks, paged delegate resolution, cache reconciliation, pending inputs, file reads and model selection. The transcript suite distinguishes retained canonical child identities from similarly named or ambiguous rows.
- `ios/scripts/test-live.sh` starts a disposable hub built from this checkout. Seven tests passed against its actual transport and APIs. It uses local disposable state.
- The Pro simulator journey taps two links in the same assistant paragraph and verifies independent destinations and Back. Duo journeys cover opening a file from a Board question, opening the current file from recorded edit evidence, steering and editing a queued message, stopping a turn and pasting two URL-only clipboard items. The provider-qualified model choice survives closing and reopening the picker on both devices. New Session model grouping and search were also exercised on Pro. Simulator UI tests use the app’s demo hub.
