# Behavior contracts: composer, queue, pending/optimistic, attachments, drafts, ask_user, escalations

> Historical migration checklist. Use [Harbor](../design-system.md) and the [web hub guide](../README.md) for the current interface.

> The queue strip, optimistic send chips and steering ghosts are one
> identity-keyed pending-message stack at the transcript's trailing row. The
> behavior lines below remain the contract the stack preserves; their old
> surface names describe where the behavior came from.

Mined from `cmd/evener-hub/jstest/`. Each line is a behavior a new Vitest suite must
re-cover, tagged with the jstest file it currently comes from. CSS/template-token-only
files (no runtime/DOM-interaction behavior, just regex assertions over `style.css` /
`templates/`) are listed by name only, per instructions. Files matched on `ask` that
were actually about `task` (`test-task-updated-subscription.js`, `test-tasks-panel.js`)
were excluded as filename false positives, not part of ask_user.

**Staged attachments are tiles, not chips (kata `jm81`).** The legacy surface
these lines were mined from rendered a staged image as a text chip — one row
reading `📎 <name> (<W>×<H>)`. The rewrite renders an 80×80 `AttachmentTile`
instead: one box in both states, an empty slot while the PNG re-encode is in
flight and the thumbnail once it lands. The session composer has drawn it
since kata `39xe`, Spawn since kata `kbg7`. The lines below say tile because
that is what a suite has to find; every behavior is otherwise unchanged
except where a line says so itself.

## Composer

### Accepted-read recovery ownership

- Both browser clients use the shared threads store's recovery admission. A
  fresh accepted repository end/final read reconciles mutation authority and
  arms the same recovery obligation as a tracked hydration when the server
  requires resume. Send parks its durable input until the shared resume flow
  completes, preserving mutation identity and the expected-instance fence
  across same-identity completion or an authorized changed-ref handoff.
- Repository reads do not clear recovery obligations or prove uncertain outbox
  rows absent. Tracked mutation reconciliation keeps that responsibility,
  including Stop ownership, FIFO and foldable/non-foldable recovery rules.
- A readiness wake racing a retiring gated dispatch is retained. Dispatch stays
  serialized per ref, and a still-closed gate does not spin. This handoff does
  not retry transient refusals or uncertain transport outcomes inside the same
  drive; pacing and authoritative reconciliation retain ownership of those.
- Stale, canceled, retired and suppressed responses supply no recovery
  authority. Cache opening and generic model publication alone neither arm nor
  clear recovery obligations. Existing status-fold rules remain unchanged.
- Reopening behavior is unchanged: same-connection reacquisition can cancel an
  outgoing final read and reuse retained history without a new read. Opening
  never starts or resumes a daemon and does not create an unconditional refresh
  barrier. A genuine current-owner read is needed to learn changed recovery
  state from the server.

### Attention history retention

- A browser attention entry binds a runtime generation and entry token to the
  exact retained reader placement; it stores no composer contents. Back/Forward
  restores the same living pane lifetime, so structured selections, mentions,
  staged image bytes and pending image work remain owned by that reader.
- Attention Back/Forward preserves the existing draft and attachment work of
  the exact reader being restored. Do not add live cross-view draft
  synchronization; keep ordinary draft/cache behavior unchanged and do not
  promise permanently independent same-session drafts.
- Mount autofocus is suppressed only for the reader owned by the current
  attention entry. Explicit editor focus, the composer-focus shortcut and
  ordinary session-opening autofocus keep their existing behavior.
- Explicit Close, destructive navigation, discarded Forward branches with no
  surviving history reference, and page teardown release retained work. Reload
  creates no runtime binding and does not promise binary attachment recovery.

### Stop and Send placement

- At every web width, an ordinary composer with Stop available and an empty
  draft shows Stop in Send's slot, never both. Whitespace alone is empty.
  Text, images (including preparation), selected skills or selected commands
  restore Send. Idle, finished and otherwise non-stoppable sessions retain
  Send with its existing eligibility and recovery behavior.
- Session actions offers Stop whenever session controls permit it, with or
  without a draft, at every width. An empty composer stays folded on manual
  focus and session-opening autofocus; text, images, selected skills or selected
  commands expand it. Clearing after content arrives keeps the card expanded while
  focused, so Send-to-Stop cannot move under a press; leaving the empty editor folds it.
  Attach remains in the folded row, while the folded empty row hides inline Steer.
  Above a 399px composer content box, Steer is inline with content and keeps its
  slot through a focused clear; at or below it, content-bearing Steer stays in
  the menu. Queued follow-ups also keep menu Steer available with an empty
  editor, so draining remains reachable. Its draft and queue behavior does not change.
- At and below the 559px compact pane boundary, Send and Stop hide their words
  and keep their glyphs and accessible names. Stop uses a stop-sign outline in
  the existing dangerQuiet variant.
- The message field stays left of the session menu. Attach, the menu, and
  Send/Stop keep their positions as content expands the card: folded Steer keeps
  a hidden reserved slot, Stop measures against Send's existing label width, and Steer
  enters to the primary action's left. On phones the returning activity line
  sits above the card rather than pushing the controls up.
- A Send-to-Stop swap shows a distinct Stop button immediately, disabled for
  500 ms to reject accidental double-taps. A Stop present when the composer
  opens needs no delay. The delay expires automatically and cannot outlive
  its slot or session. Existing pending gates can keep Stop disabled longer;
  menu Stop is not subject to the inline delay.
- A pointer press begun on Send cannot finish on its replacement Stop.
  The swap preserves editor focus and Send's existing focus handoff. Empty
  form, Enter and keyboard-chord submissions never interrupt a turn.
- Stop uses the existing interrupt owner, capabilities and pending gates.
  Refused or failed Stop preserves the draft and leaves healthy actions usable.
  Cancellation and durable-input ownership do not change.
- Pending questions still hide the ordinary input card and menu. Returning
  restores the primary slot for the preserved current draft.

### Recovery selection ownership

- Conversation seats remain as pane identity: placement mints a fresh seat for
  every new pane, the pane keeps its seat across parking, transcript retypes
  and live resume round trips, and seats are never part of shared layout
  geometry. Seats are stored per tab under the pane id only; a restored
  layout validates a saved pane's seat against the conversation it names
  before reusing it, and every other restored pane mints fresh, so a
  restarted pane id cannot lend another conversation's seat. There is no
  maintained conversation mapping: a mobile route reconstruction mints a
  fresh seat, and restoring the previous pane's work there takes one tap. A
  resumed nested session carries the authoring pane's seat to its
  replacement. Seats do not scope user selections, so no selection ever
  migrates between seats. A recovery row records the seat that last wrote it
  as its composition owner, and an empty composer at mount restores only the
  newest rejected row its own seat owns; explicit queue-strip actions reach
  every row regardless of owner, and rows recorded before owners existed are
  never restored automatically.

### Atomic skill, command, and file selections

- Session and launcher composers share the real ProseMirror editor. Explicit
  completion creates distinct indivisible skill or command atoms anywhere in
  the prompt. Plain inline typed/pasted references remain prose.
- A file picked from the `@` completion menu creates a distinct indivisible
  file atom whose serialized label is the exact mention text a plain splice
  would have produced (`@path`, or `@"path with spaces"`), including the same
  trailing-space rule before non-punctuation suffixes. Directory picks keep
  the drill-down splice and the menu stays open. Typed or pasted `@path`
  prose remains prose.
- Backspace/Delete remove a file atom in one step, undo restores it, and
  the integrity rule that separates a chip from joined typing covers file atoms:
  text typed against a pill's label gains a space on the colliding side only,
  while punctuation that already bounds the mention is left as typed. The
  integrity rule distinguishes a pick from a keystroke: a fresh pick answers
  the splice's own suffix rule, so punctuation that already bounds the
  mention - an enclosing closer, an ellipsis - keeps the pick byte-identical
  to the plain splice, and a saved draft restores it as a pill. Text the
  person then types against the label is judged by the token parser's own
  scan against the text the edit replaced, so an extension like `.bak` or
  an em dash gains a separator, while a sentence-ending period bounds by
  the parser's trailing rule and stays adjacent. A surviving pill separates
  only when its suffix crosses from bounded to extending, so an edit inside
  an already-extending suffix keeps the spacing the pick earned.
- File mention identity is editing-layer only. Structured drafts persist it
  (a reload restores the pill), while wire input, server queue state and
  dehydrated recovery records never carry it, so a queued message, a recovered
  composition, or an attachment-batch restore puts the mention back as
  ordinary text. Submitting sends the mention text with no file mention
  metadata.
- A recorded attachment marker ("[image 1]", "[file 2]") is an indivisible
  attachment atom like the skill, command, and file chips: the caret cannot
  enter it, Backspace removes it whole, and undo restores it with its
  provenance. Its serialized label is the exact literal, so wire text and
  queue entries are byte-identical; the node view hides the brackets and
  capitalizes the rest, so the chip reads "Image 1". The record, not the
  spelling, decides: an identical typed literal beside it stays prose, and
  Send still refuses while an atom names bytes the composer does not hold.
  A marker change patches the atom surgically - a whole-document rebuild
  would collapse interior positions and erase undo history.
- Backspace/Delete remove an atom in one step. Undo/redo restore its kind and
  canonical name. IME composition refuses completion without dismissing the menu.
- Command atoms submit `{type: "command", name}` with empty arguments, while
  leading typed commands and built-in controls keep their existing behavior.
- Structured drafts and durable recovery retain kind and mention locations when
  needed to distinguish same-spelling atoms from prose. Attachments preserve
  selection intent while inserting/removing anchors and renumbering recovery.
- Removing submitted image markers preserves each retained atom between them,
  including its UTF-16 location, concurrent edits and same-spelling prose. The
  session pane's source owns text, command/skill selections and mention locations
  across editor remounts, cascade promotion and Return. It restores those mapped
  identities during each exact submitted-marker cleanup, retaining the shared
  draft ownership and source-lifetime fences for detached continuations.
  The launch draft owns its restoration signal so a remounted editor receives
  the same mapped selections in the same render as the cleaned prompt.
- A send never carries an image marker whose bytes the composer does not hold.
  Draft text persists but image bytes do not, so a draft adopted from another
  writer - on mount after a reload, or on a rebind under a live source - names
  anchors whose attachments cannot arrive with it. The draft record marks which
  markers a writer STAGED with that revision; a marker a person typed is absent
  from that mark and stays ordinary prose, sending as the literal text it is.
  While the outgoing text still spells a staged marker this composer holds no
  image for, Send and Steer both refuse and the draft is kept. The refusal is
  live against the text rather than remembered: deleting the reference clears
  it, and any edit that restores the occurrence brings it back. The composer
  offers the repair in place beside the draft - attach the replacement beside
  the missing reference first, wait for its preview, then use Remove the
  reference, before sending. Removing first drops the original reference and
  the refusal that guards it, so a replacement that then fails to decode would
  leave nothing to catch it.
- Recovery updates retain stored mention locations when composer text is omitted.
  Replacing composer text replaces its locations too; omitted locations then
  clear the old set, and an explicit empty set clears all selections.
- Accepted text items retain validated UTF-16 mention locations in daemon-owned
  input. Queue reads, push events and edits preserve those locations even in a
  new client without the original local outbox; deleting a chosen atom does not
  select another same-spelling prose token.
- The launcher uses the selected target's pre-session catalog, keeps plain
  Enter as newline/completion and submits only on Mod+Enter. Failed creation,
  project navigation, remount and reload retain unsent selections and attachments.
- Session commands require `commandInput` at submission/resend. Unsupported
  targets preserve the draft rather than silently sending only its prose.

### test-composer-shortcuts.js
- in the main workspace, Cmd+Enter submits the composer and Shift+Enter triggers steer (test-composer-shortcuts.js)
- with the enterToSend preference off (default), Cmd+Enter still submits and Shift+Enter still steers, identical to the unset default (test-composer-shortcuts.js)
- with enterToSend on, bare Enter submits and Shift+Enter no longer steers — it inserts a newline (default keydown behavior is left unprevented) (test-composer-shortcuts.js)
- inside a side-pane iframe, Cmd+Enter, Ctrl+Enter, and Shift+Enter are all no-ops — no submit and no steer (test-composer-shortcuts.js)
- the kbd hint next to the send/steer buttons switches between "⌘↵"/"⇧↵" and "↵"/hidden to match the current enterToSend setting (test-composer-shortcuts.js)

### test-composer-image-markers.js
- pasting an image inserts literal "[image N]" text at the textarea cursor and moves the cursor past it, with N starting at 1 (test-composer-image-markers.js)
- sequential attachments via paste, drop, and the file picker all draw from the same monotonically-increasing marker counter (test-composer-image-markers.js)
- removing an attachment tile strips only that image's "[image N]" substring from the textarea, leaving sibling markers untouched (test-composer-image-markers.js)
- marker numbering never reuses a removed number — the next attachment always gets highest-ever-assigned + 1, even immediately after removing the highest marker (test-composer-image-markers.js)
- resetting the marker counter (e.g. after send) restarts a fresh composer's numbering at 1 (test-composer-image-markers.js)
- removing a tile when no textarea is wired to the pending state still splices the item out without throwing (test-composer-image-markers.js)
- the "[image N]" marker is inserted synchronously at the original cursor position on paste, with the pending item flagged `pending:true` until async decode resolves and assigns the marker; typing elsewhere afterward doesn't relocate the already-placed marker (test-composer-image-markers.js)
- images over 8MB are rejected before decode — no item or marker is added, and an inline banner reads "maximum 8 MB" (test-composer-image-markers.js)
- a 9th attachment is rejected before decode (8-image cap) — no item or marker is added, and an inline banner reads "maximum 8 images" (test-composer-image-markers.js)

### test-input-area.js (input area: layout, auto-grow, capabilities, steer, slash — attachment-integration contracts are under Attachments below)
- after init, the composer's model display and tasks trigger render outside the button row and outside the htmx-swap `#input-status` target, with no standalone task-status-row or model-chip element (test-input-area.js)
- the textarea auto-grows to track its content's scrollHeight as the user types, starting from a fixed baseline height when empty (test-input-area.js)
- textarea auto-grow height clamps at 50% of the viewport height for very long content instead of growing unbounded (test-input-area.js)
- a successful submit clears the textarea and resets its auto-grown height back to the empty baseline (test-input-area.js)
- a failed submit leaves the textarea's text (and its grown height) untouched so the user can retry (test-input-area.js)
- composer send/queue capability attributes exactly mirror the session's server-reported capabilities (never assumed), gating whether the send button actually submits (test-input-area.js)
- a status transition (e.g. idle→active) does not carry over the previous status's cached capabilities — capabilities reset to a disabled/safe default until a fresh capability read resolves for the new status (test-input-area.js)
- a capability refresh that resolves after a NEWER status change has already superseded it is discarded as stale and must not overwrite the newer status's capability state (test-input-area.js)
- a capability refresh that resolves after a same-session hydration has already started a newer generation is likewise discarded as stale rather than overwriting the hydration's capability state (test-input-area.js)
- sending on a session with no currently-open live stream (e.g. after the daemon ended it) transparently reopens exactly one AppWire subscription on send success, so the new turn's events render live without a page reload, using the server's authoritative turn index (test-input-area.js)
- a failed send on a stream-less session does not open a new live stream (test-input-area.js)
- clicking steer with an empty textarea does not POST /steer — it is a focus-only action (test-input-area.js)
- clicking steer with text POSTs to /steer and clears the textarea on success (test-input-area.js)
- if the active turn ends while a steer request is still in flight, the steer button stays disabled once the request settles rather than re-enabling for a turn that's already gone (test-input-area.js)
- "/" as the very first character of an empty textarea opens the command palette (EvenerSearch.openWith); "/" anywhere else — mid-text, or with a modifier key held — is always literal and never opens the palette (test-input-area.js)

### CSS/template-token-only (name only, no runtime behavior to port)
- test-composer-layout-css.js
- test-composer-status-compact.js

## Queue (edit / cancel / promote / drain)

- Authoritative queue rows name selected skills and commands once. Named markers
  replace synthetic selection-only previews such as `[skill]`, `[command]` or
  `[2 commands]` when the row has no user prose.
- User prose, including literal `[skill]` or `[command]`, and image placeholders
  stay visible beside the named selections.
- Queued skill-only and command-only inputs count as user work even without text
  or images. After the current turn completes, the session drain runs them as
  distinct turns, records their selections in the transcript and settles their
  durable mutations rather than leaving them claimed without dispatch.

### test-queue-and-drain.js
- the queue preview panel starts hidden with depth 0 and an empty list on init (test-queue-and-drain.js)
- when send capability is off and queue capability is on, submitting the composer (Enter) POSTs the text to `/s/<id>/queue` and clears the textarea immediately, ahead of daemon confirmation (test-queue-and-drain.js)
- a second queued message reflects as depth=2 with 2 preview rows once the daemon's `thread/queueChanged` confirms it — the renderer never mirrors queue state locally (test-queue-and-drain.js)
- when the daemon pops the queue head into a turn, the queue preview shrinks to depth=1, dropping the consumed head entry (test-queue-and-drain.js)
- clicking steer while the queue is non-empty posts to `/drain-as-steer` carrying the textarea's current text; the preview hides once the daemon confirms depth=0, and the textarea clears (test-queue-and-drain.js)
- clicking steer with an empty queue but non-empty textarea posts to `/steer` (not `/drain-as-steer`) and clears the textarea (test-queue-and-drain.js)
- clicking steer with both an empty queue and an empty textarea fires no fetch at all (test-queue-and-drain.js)
- Shift+Enter with a non-empty queue triggers the same drain-as-steer path as clicking the steer button (test-queue-and-drain.js)
- when the `/queue` POST fails, queue state is left unchanged (depth 0) and a "queue failed" error banner appears (test-queue-and-drain.js)

### test-queue-edit-cancel.js
- each queue-preview row renders edit, cancel, AND promote buttons, each carrying that row's index in a data attribute (test-queue-edit-cancel.js)
- clicking cancel POSTs `{index, entry_id}` to `/s/<id>/cancel-queued`; the row itself doesn't disappear locally — it waits for the daemon's authoritative `queueChanged`, and surviving rows re-key their index on re-render (test-queue-edit-cancel.js)
- when cancel fails (409 conflict), queue state and the row stay unchanged and a "cancel failed" banner appears (test-queue-edit-cancel.js)
- clicking edit appends the FULL untruncated queued text (not the truncated preview line) to any existing composer text (separated by a blank line), persists it through the same sticky-draft path as real typing, focuses the composer, and cancels the queued copy by index+entry_id — the composer text then survives the queue's re-render once the daemon confirms (test-queue-edit-cancel.js)
- if the edit's underlying cancel fails (409, already consumed), the restored text still stays in the composer (never silently duplicated) with an honest banner ("in composer" + "could not be removed"), and queue state is unchanged (test-queue-edit-cancel.js)
- if canceling a queued entry that had image attachments succeeds, a banner warns the user to re-attach the images since they aren't restored automatically (test-queue-edit-cancel.js)
  - **Implementation note (wave 5 close):** confirmed as implemented — the pending row's edit path (`onRestoreToComposer`) restores text only; dropped image attachments surface via its own `reportRemovedImages` warning toast, never auto-restored. See `w5-integration-wiring-report.md`'s "Seam contradictions found" §1 for why the task brief's own literal wording (merge attachments into pending state too) was not implemented as written.
- an image-only queued entry (no text) has its edit button disabled — clicking it fires no fetch and doesn't touch the composer — while cancel still works normally (test-queue-edit-cancel.js)
- if the daemon's `queueChanged` payload lacks the full `texts` array (old daemon), edit does not restore the truncated preview line as if it were the real message — it no-ops with an "edit not available" banner, while cancel is unaffected (test-queue-edit-cancel.js)
- while an edit/cancel request for a row is in flight, both its edit and cancel buttons are disabled so a double-click can't duplicate the composer text or fire a second conflicting request; both re-enable once the request settles (test-queue-edit-cancel.js)
- after an in-flight cancel settles, the cancel button re-enables but an image-only row's edit button stays disabled (still nothing to recompose) (test-queue-edit-cancel.js)

### test-queue-promote.js
- each queue-preview row has a promote button carrying its row index (test-queue-promote.js)
- clicking promote POSTs `{index, entry_id}` to `/s/<id>/promote-queued`; the row stays until the daemon's `queueChanged` confirms and removes it, and surviving rows re-key their promote index (test-queue-promote.js)
- after a re-render, promoting a row sends that row's CURRENT entry_id, never a stale id carried over from an earlier snapshot (test-queue-promote.js)
- a failed promote (409, queue shifted under the snapshot) leaves queue state and the row unchanged and shows a "promote failed" banner (test-queue-promote.js)

## Pending / Optimistic UI

### test-pending-registry.js
- registering a pending intent renders one `.optimistic-pending` chip containing its text and returns a handle with an id (test-pending-registry.js)
- marking a pending handle failed removes the pending chip and renders a `.optimistic-failed` element showing the failure reason plus a retry affordance (test-pending-registry.js)
- reconciliation matches on whitespace-normalized text and removes the pending chip when the authoritative text matches (test-pending-registry.js)
- reconciliation returns false and leaves the chip in place when the text doesn't match (test-pending-registry.js)
- an image-only `turn/start` submission (empty text, image items) renders a pending chip labeled "[image]" and reconciles against a matching authoritative image-only item (test-pending-registry.js)
- failing an image-only `turn/start` keeps a "[image]"-labeled failed placeholder rather than a blank one (test-pending-registry.js)
- a pending entry not reconciled within its timeout auto-transitions to failed with a "did not confirm" reason (test-pending-registry.js)
- a late-arriving authoritative match still reconciles (removes) an already-failed placeholder (test-pending-registry.js)
- when a failed entry and a live retry share the same text, reconciliation resolves the live pending retry first and leaves the older failed duplicate in place (test-pending-registry.js)
- a `turn/drainAsSteer` pending entry reconciles on ANY matching authoritative event for that method regardless of text, since drain merges multiple queued texts into one (test-pending-registry.js)
- a `turn/queue` pending chip renders as an `<li>` inside the queue list (not the conversation pane), unhides the queue preview, and `tryReconcileQueue` removes chips whose text appears in the daemon's authoritative preview array (test-pending-registry.js)
- `tryReconcileQueue` only removes chips whose text is present in the given preview list, leaving unmatched chips queued (test-pending-registry.js)
- when two pending queue chips share identical text, a single matching preview entry reconciles exactly one of them (one-for-one), not both (test-pending-registry.js)
- the live-retry-over-failed-duplicate preference also applies to queue reconciliation (test-pending-registry.js)
- image-only queue chips use the synthetic "[image]" preview text to match the daemon's authoritative preview (test-pending-registry.js)
- without a `queueList` option, `turn/queue` pending chips fall back to rendering in the conversation pane instead of crashing (test-pending-registry.js)
- clicking a failed chip's retry link removes the failed DOM element BEFORE invoking the `onRetry` callback, so a second failure can't stack duplicate chips (test-pending-registry.js)
- retrying a failed queue or drain-as-steer entry passes its original attachment items back to `onRetry` as a snapshot copy, not the same array reference (test-pending-registry.js)

### test-optimistic-rendering.js
- when the daemon's `turn/steer` RPC returns a JSON-RPC error (e.g. "steer is not available"), the associated pending chip flips to `.optimistic-failed` (test-optimistic-rendering.js)
- a successful `turn/steer` RPC response does NOT itself reconcile the pending chip — it stays `.optimistic-pending` until a later notification triggers reconciliation (test-optimistic-rendering.js)
- with no pending registry installed, `EvenerAppwire.steer()` still propagates RPC errors normally — optimistic UI is purely additive (test-optimistic-rendering.js)
- the pending chip is removed once the registry's `tryReconcile` runs with a matching `turn/steer` text (simulating the daemon's STEERING_INJECTED notification), even though RPC success alone didn't reconcile it (test-optimistic-rendering.js)

### test-appwire-queue-reconcile.js (queue-preview + turn optimistic reconciliation, driven through the renderer)
- registering a queued optimistic turn (`turn/queue`) shows a pending chip in `[data-queue-pending-list]` (test-appwire-queue-reconcile.js)
- a `thread/queueChanged` notification whose string preview matches a pending queue chip's text reconciles (removes) that chip (test-appwire-queue-reconcile.js)
- registering an image-only pending user turn (`turn/start`) shows an optimistic pending chip in the conversation (test-appwire-queue-reconcile.js)
- an `item/completed` notification with a matching image-only authoritative user item reconciles the pending `turn/start` chip (test-appwire-queue-reconcile.js)
- multiple pending turns registered before a frame flush accumulate multiple optimistic chips; reconciliation is deferred until `EvenerRenderer.flush()`, then runs once per notification IN QUEUE ORDER within that single batched flush, resolving all matching placeholders (test-appwire-queue-reconcile.js)

## Attachments

### test-drag-drop-image.js
- dropping image file(s) onto the composer drop zone queues them as image attachment items (type/mediaType/ArrayBuffer data) and renders one tile per image (test-drag-drop-image.js)
- dropping multiple images at once synchronously inserts one "[image N]" marker per file into the textarea (test-drag-drop-image.js)
- dropping a mix of image + non-image files queues only the images and surfaces one inline rejection banner naming the skipped file(s) (test-drag-drop-image.js)
- dropping only non-image files queues nothing and shows the rejection banner (test-drag-drop-image.js)
- `dragenter` toggles a `.drop-active` class on the drop zone; `dragleave` and `drop` both clear it (test-drag-drop-image.js)
- a drop event is `preventDefault`'d so the browser doesn't navigate to the dropped file (test-drag-drop-image.js)
- selecting image file(s) via the hidden file input queues one item per image and renders tiles, matching drop behavior (test-drag-drop-image.js)
- the attach handler defensively sets `accept="image/*"` on a file input missing that attribute, but never overwrites an already-set accept value (test-drag-drop-image.js)
- selecting a non-image file via the picker is rejected (0 items queued) with the same rejection banner as drag-drop (test-drag-drop-image.js)
- clicking the visible attach button programmatically triggers the hidden file input's click, and the attach button itself is keyboard-reachable (real `<button>` or has `tabindex`) (test-drag-drop-image.js)
- a stale rejection banner from an earlier bad drop clears automatically the moment a subsequent paste or drop succeeds cleanly (test-drag-drop-image.js)
- a second rejecting drop REPLACES the banner's message with the latest rejection (naming its own files), never stacking or appending old text (test-drag-drop-image.js)
- rejecting multiple non-image files in one gesture still renders exactly one banner DOM element, not one per file (test-drag-drop-image.js)

### test-paste-image.js
- pasting an image from the clipboard queues one item (type=image, mediaType=image/png, ArrayBuffer data, name "paste-<ts>.png", positive width/height) (test-paste-image.js)
- a text-only paste is left untouched — no attachment is queued, and the event's default (browser text insertion) is not prevented (test-paste-image.js)
- pasting an image alongside text extracts only the image as an attachment, leaving the text to the browser's normal paste handling (event not prevented) (test-paste-image.js)
- the rendered attachment tile shows the image's WxH dimensions, as an overlay across the bottom of its thumbnail; the filename is the accessible name of the tile's own controls and the title of the lightbox it opens, NOT visible text — the legacy chip printed both on one line, and a suite that queries for a filename as text will not find it (test-paste-image.js)
- clicking a tile's remove button empties the pending item and removes the tile from the DOM (test-paste-image.js)
- a pasted non-PNG image (e.g. JPEG) is transparently re-encoded to image/png before being stored (test-paste-image.js)

### test-submit-attachments.js
- `startTurn` base64-encodes an image attachment's binary data into the `turn/start` RPC's `input` array (type=image, mediaType, base64 string, name) — never raw ArrayBuffer/binary in the JSON body (test-submit-attachments.js)
- multiple image attachments each encode to their own `input` entry, in order (test-submit-attachments.js)
- an empty attachments array sends no image entries — the turn stays text-only (test-submit-attachments.js)
- `queueTurn` (`turn/queue`) base64-encodes attachments the same way as `startTurn` (test-submit-attachments.js)
- `drainAsSteer` sends attachments + text as ONE atomic `turn/drainAsSteer` call and registers a single optimistic pending intent that preserves the text and attachment metadata for retry (test-submit-attachments.js)

### test-appwire-attachments-websearch-hydration.js
- non-image input attachments (documents, audio) hydrate from a reloaded thread as labeled file chips, never as broken `<img>` elements (test-appwire-attachments-websearch-hydration.js)
  - **Closed as unreachable, not built (katas `jm81`, `5pqz`):** there is nothing to hydrate. Evener cannot write the data this line is about: the only builders of a persisted user/steering message are `buildUserInputMessage` and `steeringMessageToLLM` (`agent/input_message.go:37`, `agent/session_queue.go:891`), which emit text and `ContentImage` parts only; the sole non-test `ContentDocument` construction (`agent/session_tools.go:156`) goes into a side-channel vision `llm.Request` and is never persisted; and the live event payload `events.UserInputData` has no field for an audio or document attachment at all. Staging one is impossible in the other direction too (a non-image file is refused at the picker, and a recovered draft only lifts image items). The replay projector was the last thing keeping the case alive — it appended `input_audio`/`input_document` items into the same `images` array the client resolves to a single `src` and hands to `ImageGallery`, which drops whatever the browser will not load, so such a part surfaced as nothing anyway. That append is deleted, with `TestProjectTurnKeepsNonImagePartsOutOfImages` and `TestAppItemsFromReplayTurnKeepsNonImagePartsOutOfImages` pinning that replay emits pictures and only pictures. A labeled-file rendering can be built the day a producer exists.
- provider-native `web_search` content hydrates through the existing web_search tool card, showing the query and its result (test-appwire-attachments-websearch-hydration.js)

### test-input-area.js (attachment-integration subset of the input-area harness)
- selecting an image via the composer's file picker queues it as a pending attachment and renders one tile carrying its filename as the accessible name of the tile's controls (test-input-area.js)
- dropping multiple images at once queues each as a pending attachment and renders one tile per image (test-input-area.js)
- clicking a tile's remove button removes exactly that attachment from the pending queue and its tile from the DOM (test-input-area.js)
- submitting with both text and a pending image attachment POSTs a body with `text` plus an `items` array carrying the image's type/mediaType/base64 `data`/name (test-input-area.js)
- a successful submit clears the pending attachment queue and its rendered tiles (test-input-area.js)
- attachments added while an earlier submit is still in flight are excluded from that in-flight request's snapshot, but survive as the new pending queue/tiles/draft once that submit succeeds — no data loss, no double-send (test-input-area.js)
- navigating to a different session while an old session's send is still in flight prevents that stale send's eventual completion from rendering a local echo into either the old or the new session's conversation (test-input-area.js)
- submitting while a pasted/picked image is still synchronously pending (async decode unfinished) is blocked — no fetch fires and a "still processing" banner explains why (test-input-area.js)
- submitting an empty textarea with no attachments fires no fetch (test-input-area.js)
- submitting while the send capability is marked unavailable fires no fetch and leaves the send button disabled (test-input-area.js)
- picking a non-image file is rejected (not queued) and shows the shared attachment-error banner naming the offending file (test-input-area.js)

## Drafts

### test-drafts.js
- typing in the composer persists the draft to localStorage under a per-session key (`evener-hub.draft.<sessionId>`) on every input event (test-drafts.js)
- a fresh page load seeded with the same localStorage restores the draft text into the composer (test-drafts.js)
- each session's draft is isolated: switching sessions shows an empty composer rather than another session's draft, typing in one session never touches another's stored draft, and swapping back restores the original session's draft (test-drafts.js)
- a composer with no session id (e.g. the home/new-session view) falls back to a stable shared draft key (`evener-hub.draft.new`) that also persists and restores (test-drafts.js)
- a successful send clears only that session's stored draft (other sessions' drafts are untouched), and the composer stays empty after a subsequent reload (test-drafts.js)
- a successful steer also clears the draft and empties the textarea (test-drafts.js)
- clearing the textarea to empty removes the stored draft; whitespace-only content is likewise never persisted as a draft (test-drafts.js)
- when a composer DOM element is reused across a session swap (element survives, session id attribute changes), rebinding clears the stale prior-session text from the textarea before restoring the new session's draft, writes nothing under the new key until the user types, and a same-session rebind mid-typing preserves the in-progress text (test-drafts.js)
- if the browser's own form-autofill pre-fills a fresh composer with text that verbatim matches another session's stored draft, that foreign text is detected and cleared; text matching no known stored draft is treated as the user's own fresh typing and is preserved (test-drafts.js)

## Ask User

> Use the [current web form](../../product/session-questions.md#answer-a-question-in-the-browser)
> for new tests. The cases below describe the old JavaScript renderer.
> The web app now keeps the form at the end of the transcript and
> [recovers refused answers](../../product/session-questions.md#an-answer-that-is-taken-back)
> through the outbox.

### test-ask-card.js
- a completed-but-unanswered ask_user call leaves a compact transcript anchor (`[data-ask-anchor]`) in place of any interactive card — no retired `.ask-card` renders in the transcript (test-ask-card.js)
- the one interactive response form renders as `[data-ask-response-dock]` owned by `form[data-input-form]`, with a shared footer that is a form-owned sibling of the dock rather than something that scrolls with the question list (test-ask-card.js)
- while an ask is pending, the composer's normal surface and textarea are both hidden AND inert (not just visually hidden), so they can't be typed into or tabbed to (test-ask-card.js)
- the dock renders normal answer options together with the "Something else" (free-text) and "let evener decide" alternatives as one radiogroup; the option marked `recommended` always renders FIRST regardless of input order and is visually tagged, non-recommended options are untagged (test-ask-card.js)
- each alternative (free-text / decide-leaning) option's radio label wraps exactly its own radio control; its editor (free-text input or leaning field) is a DOM sibling in the same row, explicitly labelled via aria-labelledby pointing at that alternative's own option text (test-ask-card.js)
- a fallback button showing the model's literal `if_unanswered` text renders only when `if_unanswered` is present; skip is always offered; the optional note field is visible immediately with no disclosure toggle (test-ask-card.js)
- answer progress is announced through an aria-live="polite" region, and the question's `why` explanation renders verbatim in the dock (test-ask-card.js)
- entering ask-response mode auto-focuses the first usable answer control and announces the mode switch via a concise aria-live="polite" status message; free-answer/decide-leaning/note inputs are all programmatically named via aria-labelledby pointing at real question-text elements (test-ask-card.js)
- activating the free-answer alternative moves focus into its free-text input; a later ask_user call that adds more questions does not steal focus from an answer input currently being edited; resolving the pending ask announces the composer's restoration through the same live region (test-ask-card.js)
- option labels that collide after sanitization (duplicates, or labels colliding with the "free"/"decide" alternative suffixes) still receive globally unique DOM ids, and each alternative's editor resolves its aria-labelledby to its OWN alternative's label, never a colliding regular option (test-ask-card.js)
- two ask_user calls whose call ids collide after sanitization still produce globally unique DOM ids across the dock, and every aria-labelledby reference resolves to a label element within its own owning question (test-ask-card.js)
- when the dock rebuilds (e.g. a new question arrives), focus on any enabled control — option input, free/decide radio, fallback/skip/send button, visible note field — is restored to the equivalent control after the rebuild rather than dropped; a control that becomes hidden or removed by the rebuild is never refocused (test-ask-card.js)
- clicking an already-checked free-text or decide-leaning alternative radio again toggles it off and clears the pending resolution — unlike normal single-select radios, these alternatives are tri-state (test-ask-card.js)
- while an ask is pending, an implicit/leftover form submission is prevented outright — it never sends the composer's stale draft through the normal startTurn path, the ask dock stays active, and the gated composer's draft text is left untouched (test-ask-card.js)
- both a transcript-replay reset and a SESSION_START for a different/replaced session fully tear down an active pending-ask dock (not just clear its internal state) and restore the normal composer (test-ask-card.js)
- no fallback button renders when the question carries no `if_unanswered` text (test-ask-card.js)
- multiple ask_user calls posted with no intervening reply accumulate into a single shared transcript anchor and a single shared response dock, with questions globally numbered in call-then-question posting order rather than restarting per call (test-ask-card.js)
- the user's actual reply (USER_INPUT) removes both the response dock and the compact pending anchor, replacing them with a neutral settled line that names the question and echoes the reply, and restores the normal (unhidden, non-inert) composer (test-ask-card.js)
- clicking the dock's shared Send-answers button composes the picked answers into the `[answers]` text and submits it through the SAME normal startTurn path as typed messages; a successful send resolves the pending ask (dock replaced by settled line) and restores the normal composer (test-ask-card.js)
- a `multi_select` question renders checkboxes rather than radios; checking multiple boxes accumulates all their labels into one resolution, unchecking one removes just that label, unchecking the last clears the resolution entirely (test-ask-card.js)
- pressing Escape while the ask dock is open does not hide, collapse, or discard it (no legacy "collapsed chip"), and preserves any in-progress answer selection (test-ask-card.js)
- on a cold attach (replaying a transcript from scratch), the renderer reconstructs the same state live behavior would: a completed-but-unanswered ask gets both anchor and dock; an ask followed by a reply gets only the settled line; an ack-less/interrupted ask_user call (no END event) produces no anchor, dock, or settled line; a denied ask_user call (END with an error) likewise produces neither anchor nor dock (test-ask-card.js)

### test-ask-compose.js
- the `[answers]` reply format is byte-exact per spec: numbered `N. [Header] → <resolution>` lines for each of the option/decide/skip/free-text resolution kinds, each optionally suffixed with `— note: "..."` (test-ask-compose.js)
- an untouched/unresolved question composes identically to an explicit skip — there is no distinct "unanswered" wire state (test-ask-compose.js)
- the "fallback" resolution composes as `do your stated fallback ("<if_unanswered text>")`, embedding the model's own if_unanswered text verbatim (test-ask-compose.js)
- a multi-select answer joins each picked label as its own quoted string, so a comma inside a label can't be mistaken for the list separator (test-ask-compose.js)
- the quoting helper escapes embedded quotes, backslashes, \n, \t, \r, and other C0 control characters (`\xHH`) exactly like Go's `%q` (test-ask-compose.js)
- through the real dock UI: picking a regular option after free-text was active clears/hides the free-text row, and picking free-text after an option was checked clears the option — exactly one resolution is live per question at a time (mutual exclusion) (test-ask-compose.js)
- the per-question note field attaches to whichever resolution was ultimately chosen — a picked option, an explicit skip, or "you decide" (with its own optional leaning) — and rides along in the composed reply text (test-ask-compose.js)
- after a successful Send, the normal composer returns and both the response dock and its footer are removed from the DOM; a USER_INPUT resolving the ask from another client does the same and leaves a settled transcript line (test-ask-compose.js)
- if the send races and loses (a `conflict` error), the dock tears down, the normal composer returns, and the already-composed `[answers]` text is placed into the visible composer for the user to decide rather than being discarded or auto-retried (test-ask-compose.js)
  - **Implementation note (wave 5 close):** the rewrite preserves any composer draft typed before the question arrived (merges the composed `[answers]` text after it, separated by a blank line) rather than porting legacy's own `dropComposedTextIntoComposer` overwrite behavior (`renderer.js:6238-6245`) — see `w5-integration-wiring-report.md`'s "Seam contradictions found" §2 for the full reasoning. This divergence from the one legacy citation found is approved by Jesse, 2026-07-21.

### test-ask-submit.js
- if the ask was already resolved by the time a stale Send click lands (e.g. a suspended tab waking up, or another client's reply arriving first), the dock re-checks before sending and does not call `startTurn` at all (test-ask-submit.js)
- a `turn/start` Conflict (another client's reply won the daemon's atomic reservation) is never auto-retried: the composed answer text drops into the normal composer, the pending ask and its transcript anchor are discarded rather than settled (no authoritative USER_INPUT confirmed them), and a later acknowledged ask_user call starts a completely fresh pending set instead of merging into the stale conflicted one (test-ask-submit.js)
- sending ask answers calls the exact same `EvenerAppwire.startTurn(ref, text)` function the ordinary composer uses — never a parallel ask-only RPC — with the session's real ref and the composed text verbatim (test-ask-submit.js)
- the shared Send button disables the instant a send is in flight, stays disabled even if the dock rebuilds mid-flight (a new question arrives), and re-enables once a non-terminal (retryable) send error occurs (test-ask-submit.js)
- when two ask_user calls are pending with one send in flight, that send's success settles only its own questions in the transcript — a second, later-arrived question keeps its independently-entered answer, note draft, and focus untouched, and remains independently sendable with a payload containing only its own answers (test-ask-submit.js)
- a late-arriving question queued after an earlier send is now in flight still gets torn down by an authoritative USER_INPUT from another client, even though it was never sent locally (test-ask-submit.js)
- an older in-flight send settling does not spuriously re-enable a newer, still-in-flight send button for a different, later ask (test-ask-submit.js)

### test-notifications-ask-awaiting-broadcast.js
- a genuine ask_user-produced SessionAwaiting normalizes to attention level "needs_you" exactly like any other awaiting/warning producer, reaching the browser as an ordinary `evener/attention/changed` broadcast (test-notifications-ask-awaiting-broadcast.js)
- the default "asks" notification loudScope keys off the wire's `askPending` flag (from hubcore's DeriveAttention) rather than any ask-specific branch inside notifications.js itself (test-notifications-ask-awaiting-broadcast.js)

## Escalations

### test-sandbox-escalation.js
- a `evener/sandbox/escalation/requested` notification maps to exactly one `SANDBOX_ESCALATION_REQUESTED` client event carrying `escalationId`, the full `deniedPath`, and the card `kind` (test-sandbox-escalation.js)
- an escalation renders as a HARNESS-framed approval card (never styled as a model message), showing the full denied path and the denied tool name; a file-tool card never shows the shell "partially ran" caveat (test-sandbox-escalation.js)
- clicking Allow posts exactly one resolve call with `{escalationId, approve:true}`; the card only settles to "Allowed once" and drops its controls after the resolve request actually succeeds, never optimistically (test-sandbox-escalation.js)
- clicking Deny posts a resolve with `approve:false` — denial is never silently dropped (test-sandbox-escalation.js)
- a CONFLICT resolve rejection (already resolved elsewhere) renders a distinct terminal "expired" state and never shows a success confirmation (test-sandbox-escalation.js)
- a transport-level resolve rejection (no error code) does not mark the card expired — it re-enables Allow/Deny for retry and shows a transient retry note (test-sandbox-escalation.js)
- a coded-but-non-conflict resolve rejection (e.g. daemon temporarily unavailable) also re-enables the card for retry rather than terminally expiring it — only a genuine conflict is terminal (test-sandbox-escalation.js)

### test-sandbox-escalation-snapshot.js
- entering a session whose thread snapshot carries `pendingEscalations` surfaces those as harness-framed card(s) immediately on hydration (test-sandbox-escalation-snapshot.js)
- a live escalation-requested notification for an id already surfaced from the snapshot does not double-render — it's de-duped by escalation id (test-sandbox-escalation-snapshot.js)
- a live notification for an escalation id NOT in the snapshot still renders its own additional card (test-sandbox-escalation-snapshot.js)
- after a reconnect reset wipes the DOM, re-hydrating with a still-pending escalation in the fresh snapshot re-renders its card — reset must clear the de-dupe set or the card never returns until a full page reload (test-sandbox-escalation-snapshot.js)
- after a reconnect reset, re-hydrating with a fresh snapshot that no longer lists a given escalation (now settled) renders no card for it — settled escalations never reappear (test-sandbox-escalation-snapshot.js)
