# Product friction punchlist

This is the open product queue for places where Evener makes the user manage
its machinery, loses the ability to recover, or imposes a restriction that needs
a product justification. Use the [principles](principles.md) to assess the user
cost and the [subsystem map](subsystems.md) to find the owning code.

Cases with agreed behavior changes remain open until implemented and verified.
**Decision** records an agreed product outcome; **Discuss** describes an unresolved
proposal. **Deferred** cases retain their evidence and any agreed direction but
are not selected for implementation unless their deferral condition changes or
the user explicitly resumes the work. None is an implementation plan
or a claim that behavior has changed.
Discuss cases individually before changing their behavior. Preserve the user's
work and chosen boundaries while deciding how the product restores capability.

High priority means blocked work, lost content, duplicate-operation risk, or lost
ongoing intent. Medium means repeated intervention or a substantial capability
restriction. Low means avoidable attention or diagnosis overhead. These are
discussion priorities, not a claim about incident frequency.

Evidence comes from traced production paths and the contracts expressed by
existing tests. A named test is a pointer to that contract, not a claim that it
has been executed or that a user journey has been observed. Execution results
belong in the change's validation evidence. The acceptance scenarios describe
the desired evidence for a future change. Live provider, SSH, device, and visual
behavior require the qualification listed under
[coverage](#coverage-and-qualification). Conditional findings name the condition
and should not be presented as reproduced production incidents.

## Case index

| Case | Priority | User-visible consequence | Owning subsystems |
| --- | --- | --- | --- |
| [C02](#c02-uncertain-session-creation) | High (deferred) | Retry-safe `thread/start` shipped, also after a reload; background auto-retry, multi-draft queues, and cancel tombstones deferred | S02, S03, S05, S06 |
| [C03](#c03-transcript-repair-rereads) | Medium | A retained transcript can stay failed after its backing condition heals | S02, S03, S10 |
| [C06](#c06-rejected-image-message-recovery) | Medium | Rejected image messages cannot be restored intact for correction | S03, S11 |
| [C07](#c07-model-discovery-and-default-launch) | Medium | Model discovery delays default launch and stays failed in an open form | S02, S03, S16 |
| [C08](#c08-remote-provider-setup-at-launch) | Medium | Remote setup sends the user away from an otherwise usable setup path | S02, S07, S15 |
| [C10](#c10-quiet-task-panels) | Medium | A quiet Tasks panel remains failed until Try again | S02, S03, S05, S12 |
| [C12](#c12-remote-credential-transfer-outcomes) | Medium | Reconnecting hides a completed credential-transfer report; uncertain transfers require manual investigation | S02, S05, S07, S15 |
| [C13](#c13-storage-unavailable-send-fallback-ordering-and-stop-fence) | High (deferred) | A storage wedge lets a web or phone send reorder, escape a Stop, or duplicate | S02, S11 |
| [C14](#c14-staged-image-attachments-across-identity-changes) | Medium | An image staged in the composer is lost silently when the session identity changes, while the typed draft survives | S02, S11 |
| [C15](#c15-session-actions-after-a-clear-elsewhere) | Medium | An action on Android can change the conversation that replaced the one on screen | S03, S05, S08 |
| [C16](#c16-list-actions-after-a-forced-stop) | Low | After a forced stop, another client cannot rename the session from its list until it opens a session | S02, S03, S05 |
| [C17](#c17-the-reason-a-session-cannot-start) | Medium | A message to a session that cannot start waits without a reason | S03, S11 |
| [R02](#r02-finished-turn-ownership) | High | A finished turn continues blocking new messages | S09, S11 |
| [R03](#r03-watch-intent-after-restart) | High | Restart can end monitoring without informing the owning agent | S08, S12 |
| [R04](#r04-idle-child-blocks-parent-restore) | High | A child whose saved metadata is damaged is closed instead of waiting for repair | S08, S12, S13 |
| [R05](#r05-goal-blocking-after-transient-failure) | Medium | A temporary execution failure leaves an authorized goal blocked | S09, S15 |
| [R07](#r07-restored-goals-without-a-wake) | Medium | An active restored goal can remain idle until another turn arrives | S08, S09 |
| [R08](#r08-compaction-with-a-pending-question) | Low (deferred) | A pending question prevents explicit compaction | S09, S10 |
| [R09](#r09-a-crashed-session-the-hub-gave-up-on) | Medium | Messages read as waiting although nothing will run them | S03, S08, S11 |
| [R10](#r10-sessions-stopped-without-a-crash-or-a-message) | Medium | Work stops with the machine and does not go on when it is back | S08, S09 |
| [R11](#r11-a-session-whose-own-job-file-is-damaged) | Medium | A session with a damaged job file does not open, and its messages wait for ever | S08, S12 |
| [H01](#h01-credential-store-failure-scope) | High | A credential-file problem prevents the entire hub from starting | S01, S06, S15 |
| [H02](#h02-live-daemons-after-api-key-repair) | High | Saving a corrected API key leaves running sessions using the old key | S08, S15 |
| [H03](#h03-host-journal-failure-scope) | High | Incomplete host-journal quarantine prevents unrelated local work | S06, S07 |
| [H04](#h04-retaining-explicit-connect-intent) | High | A transient first Connect failure has no continuing retry owner | S02, S03, S07 |
| [H07](#h07-proven-no-op-teardown-remnants) | Medium | Already-harmless teardown remnants still require manual recovery | S07 |
| [H08](#h08-oauth-refresh-across-processes) | Medium | Shared rotating credentials can race and provoke another sign-in | S08, S15 |
| [H09](#h09-issued-credentials-awaiting-persistence) | Medium | A local save failure discards successfully issued credentials | S06, S15 |
| [H10](#h10-update-outcome-after-the-response) | Medium | An update says restarting before a failure that only reaches logs | S06, S20 |
| [H11](#h11-remote-bootstrap-diagnostics) | Low | First-start output is discarded when it would explain a failed connection | S07, S20, S21 |
| [H12](#h12-dormant-host-notices) | Low | An unused disconnected host becomes a recovery notice | S03, S06, S07 |
| [H13](#h13-wind-down-for-an-incompatible-session-daemon) | Medium | A fenced session's active work can only be moved by an immediate kill | S08 |
| [H14](#h14-the-rest-of-an-item-on-another-hub-after-a-clear) | Low | An assistant cannot load the rest of a long item from a cleared conversation on another host | S07, S10 |
| [H15](#h15-empty-list-until-a-host-attaches-again) | Low | After a hub restart another machine's sessions are missing from the list for some seconds | S02, S06, S07 |
| [H16](#h16-a-connection-for-every-page-read-from-an-older-daemon) | Low | Reading a busy session of an older daemon opens a connection for every page | S07, S08 |
| [H17](#h17-confirmed-list-changes-and-a-power-cut) | Low | A pin, archive or favorite the hub confirmed can be gone after a power cut | S02, S03, S06 |
| [H18](#h18-one-slow-session-holds-up-the-client) | Low | While one session answers slowly, everything else the same client asks the hub waits, and Start stays off | S02, S08, S11 |
| [T01](#t01-tool-call-parking) | High | Repeated failure parks an operation even after the dependency heals | S14 |
| [T02](#t02-mcp-initial-discovery-recovery) | High (resolved) | An initially unavailable MCP server contributes no tools until the session redials it at a round boundary | S18, S19 |
| [T04](#t04-read-only-directory-symlinks) | Medium (deferred) | A derived read-only delegate cannot browse an allowed target through a symlink | S12, S14 |
| [T05](#t05-approval-scope-and-lifetime) | Medium (deferred) | Narrow one-call approval paths repeatedly interrupt authorized work | S12, S14 |
| [T06](#t06-global-git-excludes-files-in-restricted-mode) | Medium (accepted limitation) | A global excludes or attributes file the config names does not apply in restricted mode | S14 |
| [D01](#d01-diagnostic-repair-authority) | Medium (deferred) | Bundled repair instructions prohibit product fixes and require byte-identical voting | S21 |

## Clients and everyday work

### C02 Uncertain session creation

**Current behavior.** Keyed `thread/start` deduplicates retries by optional
`clientMutationId` across local hubs and capable remote hubs. `CreationStore`
(`<HubStateRoot>/creations/state.json`) coalesces concurrent requests, persists
`spawning`/`spawned`/`completed`/`uncertain` records plus one
`initialTurnMutationId` so Turn 1 executes at most once, replays completed
results, finishes `spawned` partial errors without re-spawning, rolls back
`preExecSpawnError` refusals as `notAccepted`, and marks post-exec spawn
failures or pre-spawn crashes `uncertain` (`retryDisposition: "blocked"`).
Browser (`pendingStart` in the [saved form](message-recovery.md#the-new-session-form)) and mobile-native (`CreationDraft.clientMutationId`
in `creation_drafts`) reuse the key across transport drops and transient errors
while the draft stays unchanged, clear or refresh it on edits or host switches,
clear it on `notAccepted` and `blocked`, and leave older hubs and older or offline
remote hosts keyless using `features.threadStartIdempotency` and
`hubapi.Source.threadStartIdempotency` (keyed remote forwarding refuses
unsupported or offline remote hosts as `notAccepted`). A `sessionUnavailable`
refusal speaks only for the press it answers: after an earlier press under the
same key whose outcome is unknown, the browser, native and iPhone clients keep
the key and the start stays unconfirmed, so the next Start reuses the key.

Keyed `thread/fork` uses the same store, announced by
`features.threadForkIdempotency`. The hub records the new session's id before it
writes the session, and a session's saved metadata is the last file a fork
writes, so after a restart the same request finds the finished fork, or clears a
half-written one and makes it again under the same id. A deleted fork answers
`targetDeleted`. A remote fork's key is forwarded only to a hub that announces the
feature; an older one receives the request without it. The browser and the iPhone
app keep an unanswered fork's key in memory and the Expo app keeps a message
fork's in its saved fork request; each reuses it while the request is unchanged
and drops it on an answer, `notAccepted` or `targetDeleted`. An aside copies the
parent as it stands, so its key also goes once another message has reached the
parent; agent output and a reread of the parent keep it. On a hub without the
feature a repeated fork makes another session, and the Expo app asks first.

**Evidence.** [ThreadStartParams and ValidateOptionalClientMutationID](../../appwire/types_turn.go),
[CreationStore](../../cmd/evener-hub/internal/hubcore/creation_store.go),
[hubThreadStart](../../cmd/evener-hub/app_threadlifecycle.go),
[RemoteHubSource.StartThread](../../cmd/evener-hub/internal/appsource/remote_hub_mutations.go),
[apiTreeSources](../../cmd/evener-hub/web_api_tree.go),
browser [Spawn.tsx](../../cmd/evener-hub/frontend/src/panes/spawn/Spawn.tsx) and
[spawnDrafts.ts](../../cmd/evener-hub/frontend/src/panes/spawn/spawnDrafts.ts), and
native [newSession.ts](../../mobile-native/src/newSession.ts). Covered by
deterministic unit and integration tests (`creation_store_test.go`,
`app_threadstart_idempotency_test.go`, `Spawn.submit.test.tsx`, `Spawn.savedForm.test.tsx`,
`creationDraftRepository.test.ts`, and `newSession.test.ts`).

**Resolved — retry-safe manual recovery.** Retrying Start on the unchanged
browser or native New session form against a capable hub and target host
recovers the exact created session and Turn 1 without creating duplicates. Both
keep the key with the saved form, across a reload of the page or a restart of
the app, until the form is edited or cleared.

**Deferred.** Background auto-retry after closing the new-session form, a
multi-draft pending-launches queue or UI, `evener/thread/start/cancel`
tombstones, and controller-side fallback caching for older remote hubs remain
deferred unless real-world usage shows manual form retry is not enough.

**Acceptance if revisited.** Background auto-retry and multi-draft queuing
complete or cancel pending submissions independently of editing another draft or
closing the form, and reconcile any already-created session without duplicating
the initial turn.

### C03 Transcript repair rereads

**Current behavior.** Browser hydration retries ordinary failures, but suppresses
its retry for a structured history failure when a base transcript already exists.
A quiet session can remain incomplete until a later event, reopen or reconnect.
Native open-session rehydration also retains open status on failure, outside its
initial-read retry loop. The server can repair a projection on a later read.

**Evidence.** Browser
[refreshTrackedThread](../../cmd/evener-hub/frontend/src/stores/threads.ts),
native [rehydrate](../../mobile-native/src/conversation/state/conversation.ts) and
[entry read actor](../../mobile-native/src/session/nativeConversationSessions.ts#L417), and server
[recoverForRead](../../server/thread_history.go#L355) expose the ownership gap.
Shared `reducer.history.test.ts` specifies that a later success clears history failure.

**Decision.** Keep the retained transcript, reading position and draft while
automatic recovery remains owned by the open or otherwise needed chat, including
after structured history failures and failed refreshes of an already-open chat.
Retry with backoff without an attempt limit. Arm recovery only after a failed
read and retire it on authoritative success: a healthy chat incurs no additional
polling, network requests or disk reads for this mechanism. A server read can
rebuild a failed projection, so deduplicate concurrent recovery and pace
expensive rebuilds as well as network retries. Restore missing content and clear
the error on success. Classify persistent source damage separately; preserving
its diagnostic need not prohibit a later appropriate health check or justify
discarding the recorded history. The Swift iPhone client implements this for an
open conversation's [latest read](../../ios/Packages/EvenerKit/Sources/EvenerCore/Thread/ThreadStore.swift);
implementation remains pending elsewhere.

**Acceptance.** Fail an already-open transcript read, repair its backing
condition, and leave the session idle. Content recovers without reopening or
losing the reader's position. A healthy idle chat emits no recovery reads or
rebuilds; after a failure recovers, advancing the retry clock produces no further
recovery requests.

### C06 Rejected image message recovery

**Current behavior.** Native can restore rejected text-only input to the draft,
but image-bearing rejection offers Discard instead. The recovery record survives,
yet correcting and resending requires rebuilding the composition manually.

**Evidence.** [MutationRecoveryPanel](../../mobile-native/src/MutationRecoveryPanel.tsx#L105)
limits restore to attachment-free text;
[ghost actions](../../mobile-native/src/session/ghosts.ts#L185) explicitly make
image rejection discard-only. `MutationRecoveryPanel.test.tsx` pins the behavior.
Other native draft flows already preserve media; browser attachment parity is
not established by this case.

**Decision.** Make a genuinely rejected message recoverable as a complete
editable draft: preserve its text, images, attachment order and references to
images in the text. Preserve any newer draft independently. Keep the original
recovery record until the restored draft is durably saved, so interruption
during restoration cannot lose the composition. If an image is genuinely
unavailable, retain everything else and identify the missing attachment so the
user can replace or remove it. Do not silently omit it. Transient failures and
uncertain delivery [settle by themselves](message-recovery.md); this editing path
is for a confirmed rejection that requires correction. Implementation remains
pending.

**Acceptance.** Reject input containing text and two images, correct the cause,
and restore it. The exact composition survives restart and can be sent once.
Interrupt restoration before the durable draft save: the original remains
recoverable. Restore while a newer draft exists: both compositions survive.
Make one image unavailable: the rest remains editable and the missing image is
represented until the user replaces or removes it.

### C07 Model discovery and default launch

**Current behavior.** Native includes model loading in the form's busy gate even
for Hub default, and an open picker has no continuing retry after discovery
fails. A previously selected model also cannot start after a listing failure;
the form tells the user to choose Hub default. Refresh clears the displayed
catalog before its replacement arrives. Hub startup warms only the
empty-working-directory cache entry, while web and native project pickers
request their project directory. Those first reads can still wait for discovery;
later stale entries already refresh in background.

**Evidence.** Native [form busy state](../../mobile-native/src/newSession/NewSessionForm.tsx#L74),
[loadModels/submit](../../mobile-native/src/newSession.ts#L321), and
[ModelPicker](../../mobile-native/src/newSession/ModelPicker.tsx#L23); hub
[fetchLaunchModels](../../cmd/evener-hub/app_models.go#L136) and
[warmLaunchModels](../../cmd/evener-hub/app_models.go#L316).
`app_models_test.go` separately tests directory-scoped caching and startup warmup;
that does not establish a warm first project picker. The native form's
[chosen-model test](../../mobile-native/src/newSession/NewSessionForm.test.tsx#L545)
pins the requirement to change to Hub default after a listing failure.

**Decision.** Let a valid default or already-chosen model launch proceed without
requiring a successful catalog lookup first; the hub still resolves and
validates the requested launch configuration. Retain usable catalogs during
refresh and keep retrying failed discovery while the picker needs it, with
backoff and no attempt limit. Preserve an explicitly selected provider/model;
discovery failure must not substitute the default. Keep cached choices scoped
to the selected host and project configuration. Use existing caches rather than
adding a broad prefetch loop across projects; retire failure recovery after a
successful lookup. A genuine launch rejection preserves the draft and selected
configuration for correction. Implementation remains pending.

**Acceptance.** Delay model listing: Hub default still launches promptly. Fail
listing with a specific model already chosen: submit that same configuration
without switching models. Keep the picker open through an outage: retained
choices stay usable and discovery recovers automatically. Host/project changes
never reuse another context's default or configuration. An actual launch
rejection leaves the draft and model choice intact, and successful discovery
retires the failure retry timer.

### C08 Remote provider setup at launch

**Current behavior.** Browser launch on a remote host without a provider says to
configure one on that host and offers a retry check. Existing host-scoped
credential push and remote Codex sign-in live in Settings, so the user must find
that route and return to the draft.

**Evidence.** [Spawn provider gate](../../cmd/evener-hub/frontend/src/panes/spawn/Spawn.tsx#L2582)
differs from the available
[remote sign-in](../../cmd/evener-hub/frontend/src/panes/settings/sections/credentials/CredentialsHostScope.tsx#L188)
and [credential transfer](../../cmd/evener-hub/frontend/src/panes/settings/sections/credentials/CredentialsHostScope.tsx#L432)
actions. `useProviderSetup` already preserves exact-host scope. The
[transfer implementation](../../cmd/evener-hub/app_host_credentials.go#L38)
copies eligible API keys to matching remote instances; it does not create
missing custom provider instances or transfer stored credential JSON.

**Decision.** Connect the launch blockage to supported setup for the selected
host, preserving prompt, images, project and model choice. Offer the existing
remote sign-in and credential-transfer actions in that flow, clearly naming
the destination and what a transfer copies. Refresh readiness automatically
after setup. If Start has already been requested, continue that same pending
launch once its prerequisites are satisfied, subject to cancellation or changed
intent; otherwise leave the preserved form ready. Some custom providers still
require setup on the host, which needs a specific next step. A failed readiness
read is an unresolved check to retry, not proof that setup must be repeated.
Implementation remains pending.

**Acceptance.** Complete a supported remote sign-in or chosen credential transfer
from the blocked launch without route hunting or accidental local-host
substitution. The original composition and settings survive. A pending Start
continues once on the selected host after readiness is confirmed; cancellation
prevents it, and a form without a pending Start remains ready for submission.

### C10 Quiet task panels

**Current behavior.** Web and native task surfaces retain rows on snapshot
failure but wait for a task notification, reconnect, reopen or Try again. An idle
session supplies no such event. Browser can also toast the same error shown
inline.

**Evidence.** Shared [taskPanelState](../../appwire-client/typescript/taskPanelState.ts#L256)
owns snapshots and notifications without a failed-read timer; browser
[TasksPanel](../../cmd/evener-hub/frontend/src/panes/session/chrome/TasksPanel.tsx#L388)
and native [TasksSheet](../../mobile-native/src/TasksSheet.tsx#L75) provide manual
retry. `TasksPanel.test.tsx` explicitly tests the quiet-session Try again path.

**Decision.** Recover a failed task-list read automatically for as long as the
panel remains open. Pace retries with backoff and no attempt limit. Retain the
last list, expanded rows and reading position, with a quiet indication that the
display is out of date and recovery is underway. Avoid duplicate error toasts or
requests for intervention when the product can perform the recovery. If no list
has loaded, show that retrieval is still pending rather than claiming there are
no tasks. Clear the recovery indication and retire retries after success;
healthy panels continue using their existing notifications without added
polling. Actual failed tasks retain their normal status. A confirmed unsupported
source or deleted session gets an accurate explanation. Implementation remains
pending.

**Acceptance.** Fail a task snapshot, then restore reads without task updates or
reconnect, including after a prolonged outage. The open panel recovers by itself
and keeps previously expanded rows and reading position. An initial read failure
does not present an empty task list, repeated attempts do not produce repeated
alerts, and successful recovery retires the retry timer. A healthy panel adds no
polling, and closing the panel ends its recovery reads.

### C12 Remote credential transfer outcomes

**Current behavior.** The remote Settings action retains a credential-transfer
report in component state but hides it whenever the browser's connection
generation changes. Even a completed successful transfer becomes a warning that
the replacement connection never saw its outcome. A timed-out or interrupted
transfer also has no automatic reconciliation owner; the user is told to inspect
the host and decide whether to send the credentials again.

The separate host-provisioning flow already owns its reports durably:
`evener/host/provision/run` records a `hostops.KindProvision` operation carrying
a secret-free per-item `ProvisionReport`, and the browser's `hostOpsStore` reads
it back through `evener/host/operations`, so a provision report survives a
browser reconnect. The standalone `evener/host/pushCredentials` action in
[CredentialsHostScope.tsx](../../cmd/evener-hub/frontend/src/panes/settings/sections/credentials/CredentialsHostScope.tsx)
still ties its report to the transport generation, so this case remains open for
that action.

**Evidence.** [PushCredentials](../../cmd/evener-hub/frontend/src/panes/settings/sections/credentials/CredentialsHostScope.tsx#L432)
ties reports to the transport generation;
[staleOutcome](../../cmd/evener-hub/frontend/src/panes/settings/sections/credentials/CredentialsHostScope.tsx#L465)
hides a settled report after replacement, and the unknown-outcome branch asks
for manual investigation. `CredentialsHostScope.push.test.tsx` pins timeout,
in-flight connection replacement and settled-then-replaced presentation. The
server's [conditional credential writes](../../cmd/evener-hub/app_host_credentials.go)
check the remote source and configuration revision before changing an entry.

**Decision.** Keep completed results available with their actual originating hub
and host identity through transport reconnection. Give genuinely unconfirmed
transfers a recovery owner that checks authoritative remote state and preserves
the transfer identity and per-entry progress independently of the socket.
Establish what landed and complete any still-needed part of the original request
when authoritative state establishes that doing so is appropriate. Respect newer
credentials, changed host registration and cancellation. A socket replacement
alone must not turn known success into an unresolved operation. Prioritize
everyday chat recovery ahead of this narrower workflow. Setup navigation is
covered separately by C08. Implementation remains pending.

**Acceptance.** Complete a transfer and reconnect to the same hub and host: its
report remains available. Lose the response after a remote write: recovery
recognizes the applied result without requiring manual investigation or
rewriting it. A partially applied transfer preserves its completed entries and
finishes still-needed entries once their outcomes are established. A genuinely
changed destination is represented accurately, and newer remote credentials are
not overwritten by recovery of an older operation. Cancellation prevents further
transfer while retaining the record of what already happened.

### C13 Storage-unavailable send fallback ordering and Stop fence

**Current behavior.** When the mutation outbox cannot be written, a composer
send (`turn/start`, `turn/queue`, `turn/steer`, `turn/drainAsSteer`) is
dispatched directly as a plain RPC instead of failing closed. A write the
storage watchdog gave up on (`MutationStorageTimeoutError`) is retried once
first; a write the browser refuses outright — a full origin's
`QuotaExceededError`, a browser that denies this origin storage
(`SecurityError`), a `VersionError`, a retired connection, an upgrade another
tab's older schema blocks — falls back at once. So sends keep working in a storage wedge or a full origin, and the
composer's draft follows the send's own outcome. A failure that judges the
record rather than the storage (the outbox's own validation, an uncloneable
payload, a duplicate id) or that only a bug in the outbox raises (a missing
store, a request on a finished transaction, a schema upgrade that throws) stays
an ordinary send failure. The same storage
failure also fails the ref's reconciliation (its outbox read), and that failure
is classified apart from a genuine one: the ref is recorded as storage-blocked -
at the reconcile's rejection, or earlier when the send fallback's own storage
failure observes it while that reconcile is still pending - and the send
fallback admits it, including the reconcile still pending on the same failure, while the durable dispatcher, a queued record's Retry press and the recovery
banner stay fenced until discovery's retry reconciles once storage answers, so
a storage-blocked ref shows no recovery banner. The fallback re-earns the
dispatcher's admission and refuses when this tab can see an earlier undelivered
or in-flight durable send for the same ref, but it carries none of the durable
row's guarantees. Three gaps remain. (1) Per-ref ordering: the guard reads this
tab's in-memory snapshot — its own enqueues plus any non-canceled rows a
successful outbox read has observed — so a durable row another tab wrote after
this page's last successful read, a row from a previous session this page never
read, or a concurrent enqueue in another tab still in flight is invisible, and a
later send can reach the daemon ahead of an earlier undelivered one for the ref.
(2) The cross-tab Stop fence: a fallback send carries no click-time stop epoch.
The epoch is a commit-order comparison inside the enqueue transaction against
the durable row that would have been written, not a wire parameter, so a send
with no row has nothing to compare and a Stop landing in another tab during the
wedge cannot cancel it. (3) Duplicate suppression across a human retry: the
fallback's automatic wire retry reuses one `clientMutationId`, but if the RPC
lands and its reply is lost the composer reports a failure and keeps the draft,
and the person's re-send is a new intent with a new id, so the daemon can apply
the send twice.

The phone follows the same rule over its SQLite outbox. A composer send whose
durable write fails because SQLite reports the storage itself failing (a full
disk, an I/O error, a database that cannot be opened or written) is dispatched
as a plain request on the target's ready connection, and a failed request
rejects so the draft stays. It makes one attempt; the web retries once. The send is remembered as this phone's for coordinator messages, and a direct drain settles the queued messages it consumed once a write succeeds. The consumed ids are also retained durably (#4674) - re-attempted from the drain's receipt through every authoritative read, reloaded and settled at start, so a restart reconciles the consumed rows instead of leaving them pending - but quitting before storage accepts any write since the drain still loses them, because their only durable seat is the storage that is failing. A direct send has no row, and the composer's pending projection and send routing read durable records for provenance, so the composer shows no pending ghost for it and treats it as another client's: the turn appears when the daemon applies it, and a second message sent before then can go out as a start the daemon refuses (the draft stays). The web's fallback has the same gap. Constraint violations, a missing table, syntax errors and the outbox's own
validation stay ordinary send failures, as do Stop and promote. The phone has
no in-memory ordering guard, so the per-ref ordering gap applies without
a refusal, and its dispatch gate does not apply to the fallback. With no
ready connection the storage error is the send's failure.

**Evidence.** [enqueueMutationIntent](../../cmd/evener-hub/frontend/src/stores/threads.ts)
and its [direct-fallback branch and ordering guard](../../cmd/evener-hub/frontend/src/stores/threads.ts);
[dispatchMutationDirectly](../../cmd/evener-hub/frontend/src/stores/threads.ts)
mints one `clientMutationId` before its retry ladder; the missing fence is the
[click-time stop epoch](../../appwire-client/typescript/state/mutation/outbox.ts#L73)
the enqueue compares against. The [reconcile
classification](../../cmd/evener-hub/frontend/src/stores/threads.ts)
splits the storage-caused failure from a genuine one, and
[currentDispatchClient](../../cmd/evener-hub/frontend/src/stores/threads.ts)
fences a storage-blocked ref everywhere except the send fallback's own re-earn.
[NativeMutationRuntime.submit](../../mobile-native/src/nativeMutationRuntime.ts)
and `isSqliteStorageFailure` in
[sqliteSync](../../mobile-native/src/sqliteSync.ts) are the phone's side;
`nativeMutationRuntime.test.ts` pins the direct send through a read-only
database and a real full disk, the rejection that keeps the draft, and the
bug and Stop cases that stay failures. `threads.test.ts` pins the direct dispatch through a wedge and a full origin, the retry ladder, the refusal to
jump an undelivered or concurrent durable send, the storage-blocked
classification, the wedged-reconcile journey (a send still delivers when the
same wedge failed the reconcile), the still-pending variant, and the refusal a
genuine reconcile failure keeps; `Session.test.tsx` pins the absent recovery
banner. Issue #3969 observed the stranded-send shape on a phone browser: the
reconcile failure fenced the fallback itself, so every send failed with the
watchdog error until a page reload. The cross-tab, prior-session and
human-retry cases above still need the storage the wedge makes unreadable; the
accepted behavior keeps the in-memory guard and accepts the three gaps
(issue #3313).

**Deferred.** Keep the existing behavior: sends keep working through every
storage failure, at the cost of a possible reorder, an unhonoured cross-tab Stop, or a
duplicate on human retry in the narrow cases above. Revisit when the outbox can
be read again but not written, or if a reorder, a duplicated send, or an
unhonoured cross-tab Stop is observed in practice.

**Acceptance if revisited.** Hold the mutation outbox's write path unavailable
while a send is issued from one tab, a durable row for the same ref exists in
another tab or an earlier session, and a Stop lands in the other tab. The send
reaches the daemon at most once, in per-ref order, and the unhonoured Stop is
either honored or reported rather than silently applied.

### C14 Staged image attachments across identity changes

**Current behavior.** Staged image attachments in a web composer live in the
pane's per-mount state: they survive none of a reload, an inactive-tab
unmount, or a session identity change. When Send auto-resumes a
recovery-fenced session and the daemon returns a different identity, the
pane follows it carrying the newer stored draft (text, skill selections,
command names, mentions), so an image staged while the resume was in flight
is dropped, silently, while the text typed beside it survives. Attachments
already submitted with the send ride the durable outbox row and are
unaffected; the loss is bounded to content staged after the press.

The text half is not lost silently any more. When a carried draft still
spells a staged image marker whose bytes did not travel, the composer states
it in place beside the draft: an inline notice naming the missing reference,
and Send stays refused until the draft no longer carries it. The notice offers
the repair - **Remove the reference** - which edits the draft itself, so the
prose around it, the person's selections and every other attachment survive.
Provenance follows the occurrence rather than the number: it is a mark on the
exact marker text in the document, carried by the editor's own history. So
deleting the occurrence clears the refusal on its own, an undo that restores
it restores the refusal with it (even when the deletion blanked the draft),
and a marker the person retypes is plain prose that sends. A retained
composer's tile whose number an incoming draft spells as prose is moved to
the next free number without touching that text, so the literal is never
paired with the older tile's bytes.

**Evidence.** The attachment store is created per composer mount
([sourceState.ts](../../cmd/evener-hub/frontend/src/panes/session/composer/sourceState.ts))
and the carry moves only the persisted draft record
([draft.ts](../../cmd/evener-hub/frontend/src/panes/session/composer/draft.ts));
a queued entry's edit likewise keeps image attachments out of the composer
([Composer.tsx](../../cmd/evener-hub/frontend/src/panes/session/composer/Composer.tsx)),
so ephemerality is the composer's existing boundary. The Send-resumes
journey made the inconsistency user-visible by preserving the text half of
the payload. The notice and its repair are Composer's
`composer-unbacked-image` surface, gated on the same `askPending` as the
editor it sits beside; the provenance is the `stagedAnchor` mark in
[skillDocument.ts](../../cmd/evener-hub/frontend/src/panes/session/composer/skillDocument.ts),
and the refusal itself is
[submitProtocol's unbackedImageMarkersIn](../../cmd/evener-hub/frontend/src/panes/session/composer/submitProtocol.ts),
read at the moment of sending.

**Discuss.** Whether the image BYTES should persist per session (or per ref)
like the text draft, surviving reloads and identity-following navigation under
the same newer-wins carry rule, or whether the boundary stays and the
composer's stated refusal plus its repair is the whole answer. The carried
text's provenance question is settled; what remains open is whether a missing
image is ever brought back rather than removed.

**When discussed.** Record the accepted behavior with its acceptance
scenario here.

### C15 Session actions after a Clear elsewhere

**Current behavior.** On Android, a model or vision model change, a reasoning
effort, a rename, a compaction, a goal and a shutdown name the session by its ref
alone. A Clear keeps the ref and replaces the conversation behind it. When
another client cleared the session and the phone has not heard of it yet, such an
action reaches the replacement, which the person has not seen. Messages, Stop,
Clear and queue cancellation carry the instance they were meant for, and the
daemon refuses them.

**Evidence.** The requests in
[conversation.ts](../../mobile-native/src/conversation/services/conversation.ts)
send `ref` without an instance, and their parameters in
[types_turn.go](../../appwire/types_turn.go) have no field for one. The daemon
checks them with `requireRootMutationTarget` in
[appwire_thread_settings.go](../../server/appwire_thread_settings.go), which
accepts the stable ref for whatever conversation it serves;
`requireRootMutationIdentity` beside it also compares the instance.

**Discuss.** Whether these requests carry an expected instance that the daemon
compares, which is what closes the gap, and what a client shows when the action
is refused for it.

**When discussed.** Record the accepted behavior with its acceptance scenario
here.

### C16 List actions after a forced stop

**Current behavior.** A client that stayed connected through a forced stop gets
its controls back when it [reads a session](message-recovery.md#while-a-stopped-session-cannot-start).
Until then an action it takes on the stopped session from the list, such as
Rename, is refused, also once somebody resumed that session. Opening any session,
or a reconnect, ends this.

**Evidence.** `sessionConnectionRecoveryError` in
[app_sources.go](../../cmd/evener-hub/app_sources.go) compares the connection
with the stop, [Rename](../../cmd/evener-hub/app_rename.go) asks it, and only a
session's read calls `renewSessionConnection`.

**Discuss.** Whether reading the list renews the connection as well.

**When discussed.** Record the accepted behavior with its acceptance scenario
here.

### C17 The reason a session cannot start

**Current behavior.** A message to a stopped session that cannot start, for
example because one of its own files is damaged, stays an unsent one and is
[offered again](message-recovery.md#while-a-stopped-session-cannot-start). The
person can take it back, but nothing in the conversation says why it waits. Both
phones show it as being sent, for as long as the cause lasts, and the browser as
waiting for the hub, although the hub answers. Only the session list marks the
session as failed.

**Evidence.** The hub's refusal carries the reason. The browser keeps only which
message was refused last (`transientRefusalPaces` in
[threads.ts](../../cmd/evener-hub/frontend/src/stores/threads.ts)), and the
phones keep the message as one that has not gone out.

**Discuss.** Whether the waiting message names the reason, in the place where a
refused message already shows one, while it goes on being offered.

**When discussed.** Record the accepted behavior with its acceptance scenario
here.

## Runtime and continuing intent

### R02 Finished turn ownership

**Current behavior.** If persisting a finished turn's release fails through eight
retries, its `ActiveTurnID` can keep rejecting new messages after storage heals.
Snapshot loading already removes demonstrably orphaned running-only IDs, but
normal admission does not. Restart or an interrupt-style clear can recover it.

**Evidence.** [release and scheduled retry](../../agent/session_active_turn.go#L242),
the [retry budget](../../agent/session.go#L1056), and load-time
[forgetRunningTurnNoOneOwns](../../agent/session_client_mutation_persist.go#L100).
Existing `TestReleaseRunningTurnIDRecoversFromARefusedWrite`,
`TestReleaseRunningTurnIDGivesUpLoudlyWhenTheStoreNeverRecovers` and
`TestReleaseRunningTurnIDResetsRetryBudgetOnExhaustion` specify those recovery
and exhaustion contracts.

**Decision.** Recover a finished turn's stale ownership automatically, continuing
the release repair with backoff and checking ownership on ordinary admission.
A message submitted during repair stays pending with its original identity and
runs once the chat is ready, unless canceled or superseded. Do not require the
user to resend, interrupt or restart. Serialize repair with accepted queue/start
claims and keep compare-and-clear semantics; a late release must not clear a
newer live turn. Silence or elapsed time alone does not establish that an owner
has finished. Implementation remains pending.

**Acceptance.** Fail release persistence past eight retries, submit a message,
then heal the store without another user action. The pending message starts
exactly once with its original identity. Cancellation during recovery prevents
later execution, and a genuinely running or accepted pending turn retains its
ownership.

### R03 Watch intent after restart

**Current behavior.** The job manager restores pending watch sends, then ends
every active saved registration with `runtime_lost`. Future monitoring stops,
including declarative repeating timers whose configuration is saved. A repeating
send watch that has already spoken can also skip an individual restart-end
notice. Saved pending deliveries and future registrations have different lifetimes.
Manager is an immutable session-start role. Its local and remote hub watches use
the shared human/Manager subscription path, with independent subscriber lifetimes.
They retain pending notices across interruption and resume only after checking
the caller's ref and instance and the target's ref, instance and generation.
Resync re-reads authoritative state; replacement or exhausted recovery ends the
watch with re-registration guidance. Runtime restart also ends a continuing watch
with an explicit re-registration notice, even after prior event delivery. This
does not restore ordinary watches or repeating timers. The ordinary release of a
resting delegate's runtime does not end a timer the delegate armed for itself, so
for such a timer the restart of the daemon is what remains of this case.

**Evidence.** [newJobManagerWithStoreOpen](../../agent/jobs.go) and
[clearUnrestoredActiveWatches](../../agent/jobs.go) clear all active records;
[watchConfigSnapshot](../../agent/watch_registry.go) retains filters, identities
and intervals. [noticeUnrestoredWatchEnds](../../agent/watch_expiry.go) handles
the end notices. The [job-control contract](../internals/job-control.md) distinguishes
durable registration and delivery records from process-local observation,
timers and callbacks.

**Decision — shell-job lifetime.** Ordinary session-owned shell jobs stop when
their owning execution runtime shuts down. Watch recovery must not keep those
processes alive or automatically rerun commands merely to recreate their watches.
Retain the stopped/interrupted outcome and available output; a watch tied to that
ended execution settles rather than continuing to wait for it. A hub-only restart
does not shut down the independent session runtimes. Explicitly detached processes
have a separately chosen lifetime outside session-owned job supervision.

The normal shutdown path already marks and signals owned jobs in
[closeRuntimeState](../../agent/jobs.go), followed by tracked process-group
[cleanup](../../agent/execenv/local.go#L485). After an abrupt loss, the restored
job record's `runtime_lost` status describes lost supervision; it does not by
itself prove that every OS process was terminated.

**Decision — recovery outcome.** Either automatically restore a continuing timer
or watch, or reliably notify its owning agent session that it was canceled and
requires explicit re-registration. The agent can decide whether to restart it
while continuing the user's task. Cancellation with that handoff is acceptable;
silent loss of monitoring is not. A watch having fired before does not remove
the need to communicate that future observation ended. Preserve enough watch
identity and intent for the session to act on the notification, and respect
explicit Stop and the watched target's lifetime. Automatic restoration is not
required where reliable cancellation notification provides the simpler recovery.
Implementation remains pending for ordinary watches and repeating timers.

**Acceptance.** Restart with active timers and watches, including a repeating
watch that has already delivered a result. Each continuing intent either resumes
or reaches its owning agent as an actionable cancellation requiring
re-registration. Already-pending deliveries retain their identities and are not
duplicated. Watches of ended jobs settle with the job outcome; canceled work or
replaced target generations are not silently rearmed.

### R04 Idle child blocks parent restore

**Current behavior.** A delegate whose command journal, transcript, metadata or
working directory cannot be read is set aside, and its parent and the other
delegates restore ([lifecycle rule](lifecycles.md#delegate)). Two cases remain
outside that rule: a delegate whose session metadata can be read but not parsed
is closed as not resumable, and does not return if the file is repaired later;
and a resident agent below the root learns of an unavailable delegate of its own
only when it is restored or when it sends to that delegate.

**Evidence.** [Setting aside and recovery](../../agent/delegate_storage.go) and
the [restore-input classification](../../agent/delegate_bootstrap.go) that
closes a delegate for corrupt metadata.

**Decision.** Restore the parent and healthy delegates while the affected idle
child remains temporarily unavailable. Preserve that child's identity, files,
history and unfinished obligations, and tell the parent agent which delegate is
unavailable and why. The system owns recovery and retries recoverable failures;
independent parent work can continue. When a step needs the unavailable child's
result, the parent agent can wait, investigate or choose an alternative within
the user's task. Temporary unavailability does not mean the child is finished,
deleted or forgotten. Distinguish an idle child from an active process that may
still change the workspace, and preserve required authoritative scratch.

**Acceptance.** Make one idle child's storage unreadable. The parent opens and
can continue independent work, other children remain usable, and the parent
agent receives the affected child's status and reason. Its identity, data and
unfinished obligations remain intact. After storage heals, the child becomes
available with its original state without requiring the user to repair the
parent chat. An unavailable dependency is never reported as completed. The same
holds for metadata that cannot be parsed.

### R05 Goal blocking after transient failure

**Current behavior.** Provider calls already retry, but a final execution error
can change an active goal to blocked. A temporary outage that outlasts those
attempts can therefore end authorized continuation. Later ordinary messages do
not reactivate the goal; a new goal action is required.

**Evidence.** [Model-call retry exhaustion](../../agent/session_model_call.go#L820)
feeds [goal failure handling](../../agent/session_goal.go#L408); continuation
requires active status. User interrupt and root shutdown already have distinct
handling and should retain their meaning.

**Decision.** A temporary provider failure leaves the authorized goal waiting
rather than blocked. Continue retrying with backoff and honor provider retry
timing; a fixed attempt count or elapsed time must not abandon the objective.
Preserve the goal and completed work, show a quiet and accurate waiting status,
and automatically continue when the provider recovers, even after a long outage.
Waiting alone does not expire the user's instruction. Recheck cancellation,
applicable budgets and newer instructions before resuming, so recovery continues
the user's current intent.

A usage limit that names its reset time is handled end to end: the model call
waits for the reset inside its turn, with the goal active, and every surface
says so - the session pane's liveness line at level `quota`, answering first
and outside any quiet gate, counting down to the resume time and, once it has
passed, saying the retry is pending while the daemon still holds the wait;
the rail row and the phone Board read the same shared rule. The wait's
lifetime is the daemon's, never the client's clock: only the retry going out,
a turn boundary, or a read showing no wait ends it (see S09 in the
[subsystem map](subsystems.md)).

**Still pending.** Other temporary provider failures (an outage outlasting the
transport retries, or a usage limit with no reset time) still block the goal.

**Acceptance.** Let a temporary scripted provider failure persist well beyond
normal retries, then heal it. Requests remain paced during the outage,
and the authorized goal continues with its preserved progress without a repair
click or re-entering the objective. Canceled and budget-exhausted goals do not
resume; newer instructions take precedence over the objective that was waiting.

### R07 Restored goals without a wake

**Current behavior.** A restored active goal loads its persisted state but has no
independent startup continuation kick. A pending input or notification may wake
it; absent those, it can remain idle until another turn arrives. Active goals
already pin against ordinary idle retirement, so this concerns runtime
replacement/crash restoration rather than every idle transition.

**Evidence.** [Goal restoration](../../agent/session_init.go#L1271),
[continuation callback wiring](../../agent/session_goal.go#L18), and daemon
[wiring](../../cmd/evener/serve_bridge.go#L174) load and wire without a restore wake.
Existing goal/ask tests distinguish persisted state from pending-question holds.

**Decision.** Automatically resume an unfinished active goal when its runtime
finishes restoring and is ready. Schedule one continuation, accounting for work
already queued or running, without requiring another user message. Preserve a
legitimate wait for a necessary answer or dependency, and honor cancellation,
applicable limits and newer instructions. Give the agent restored history and
actual job outcomes so it can reconcile interrupted work before repeating an
action and decide what work needs restarting. Restoring the goal continues the
objective; session-owned shell jobs retain their agreed shutdown lifetime.
Implementation remains pending.

**Acceptance.** Restore an idle active goal with no queue or external event. It
continues once without a user nudge. Necessary answer/dependency waits remain
intact, canceled and budget-exhausted goals do not resume, and an already-pending
continuation is not duplicated. The agent receives actual job outcomes and
reconciles uncertain results before repeating interrupted work.

### R08 Compaction with a pending question

**Current behavior.** Explicit Compact refuses while an ask is pending, telling
the user to reply or clear it first. The user cannot reduce older context while
preserving an unanswered question.

**Evidence.** [Compact](../../agent/session_compaction.go#L50) checks pending asks
before compaction, and the [explicit command
callback](../../cmd/evener/serve_wiring.go#L59) uses that entry point. Automatic
[context management](../../agent/internal/contextmgr/context_strategy.go#L68)
calls the context manager separately. Existing `session_ask_test.go` tests the
explicit-compaction refusal.

**Deferred.** Keep the existing behavior. This narrow explicit-compaction case
does not justify implementation work without evidence of material user impact.
Revisit if a concrete workflow needs to reclaim context before answering a
pending question and the refusal obstructs useful work.

**Acceptance if revisited.** Compact a large session while a question is pending,
answer it afterward, and continue once with the same question identity and
preserved required context.

### R09 A crashed session the hub gave up on

**Current behavior.** A session whose daemons keep dying before they finish a
message gets seven of them, and one whose start fails for a reason that cannot
pass gets no other try. The session then stays stopped until a person sends a
message or resumes it. Nobody is told: the hub writes one log line, and the
messages' rows still read as waiting for the next turn, as they do while the hub
is still trying.

**Evidence.** `restartUntilServed` in
[crash_restart.go](../../cmd/evener-hub/crash_restart.go) logs and returns. The
[saved read](message-recovery.md#input-a-stopped-session-still-holds) reports the
journal's input, not whether anything will run it.

**Discuss.** Whether and where the person learns that the hub stopped trying,
and whether the rows and the session's status tell that apart from a restart
that is still to come.

**When discussed.** Record the accepted behavior with its acceptance scenario
here.

### R10 Sessions stopped without a crash or a message

**Current behavior.** The hub starts a session again by itself only when its
daemon crashed with accepted messages to run. An ordinary restart of the machine
ends the daemons with `SIGTERM`, which is not a crash, so their sessions stay
stopped even with messages waiting. A session that crashed with nothing but an
active goal stays stopped as well. `resume_killed_sessions_on_boot` covers both
at the hub's next start, and is off by default.

**Evidence.** `inputToRun` in
[crash_restart.go](../../cmd/evener-hub/crash_restart.go) counts journaled input
alone, and a daemon that shuts down removes the rendezvous file that a crash
leaves. The [boot resume](../../cmd/evener-hub/boot_resume.go) runs only with the
setting. [R07](#r07-restored-goals-without-a-wake) covers what a goal does once
its session runs again.

**Discuss.** Whether waiting messages, a cut-off turn or an active goal bring a
session back after an ordinary restart of the machine, and what becomes of the
setting then.

**When discussed.** Record the accepted behavior with its acceptance scenario
here.

### R11 A session whose own job file is damaged

**Current behavior.** A session whose own `jobs.jsonl` is damaged before its last
line does not start. Messages sent to it keep waiting, and nothing in the client
says why. No file changes: the conversation and the job file stay whole on disk.
A cut-off last line and zero bytes at the end do not count as damage; the next
append cuts them. A delegate's damaged job file sets only that delegate aside
([R04](#r04-idle-child-blocks-parent-restore)).

**Evidence.** The start reads the file twice and fails on either read:
`repairStableWatchStoreForBootstrap` in
[delegate_tree_watch.go](../../agent/delegate_tree_watch.go), and the job manager
that [session_init.go](../../agent/session_init.go) opens.

**Discuss.** How the conversation opens while the damaged file stays as it is.
Two ways are known:

- A second file takes the new commands. Background work goes on, but every
  reader of the job file, older daemons among them, has to know the second file,
  and it needs a rule for the day the first one is repaired.
- The session opens without its job list. The conversation goes on and the saved
  form stays the same, but the session can start no background command, watch or
  delegate until the file is repaired, and every caller that expects a job
  manager has to handle its absence.

**When discussed.** Record the accepted behavior with its acceptance scenario
here.

## Hub, hosts and provider setup

### H01 Credential-store failure scope

**Current behavior.** Credential-store permission, read or parse failure prevents
the whole hub from starting. A permissive file mode alone can make healthy
history, local navigation and unrelated provider instances unavailable. Provider
configuration has a separate degraded path, so failure scope is inconsistent.

**Evidence.** [Credential loading](../../internal/credentials/store.go#L58) rejects
the file; [hub startup](../../cmd/evener-hub/hub_startup.go#L374) returns the error.
`TestStore_PermissionsEnforced` specifies the store's permission refusal.
Separately, `TestAuth_UnreadableCredentialsStoreRefusesInsteadOfPanicking` tests
an auth controller that keeps reads working while refusing writes; it does not
test whole-hub startup.

**Decision — file permissions.** Automatically repair over-permissive modes on
Evener's own, user-owned credentials file and continue. If permission repair
cannot succeed but the file remains readable and valid, keep the hub and its
credentials usable. Retain responsibility for retrying the repair and expose the
condition in credential diagnostics. A file-mode problem alone must not disable
the product or prevent valid credentials from being used. Implementation remains
pending.

**Acceptance — file permissions.** Start with an owned over-permissive credentials
file containing valid keys. Repair its mode without changing its contents and
continue normally. When mode repair fails, the hub and credentials remain usable;
repair retries converge after the filesystem condition heals without a restart.

**Decision — unreadable or malformed data.** Keep the hub running when the
credentials file cannot be read or parsed. History, navigation and work with
usable authentication remain available. The product owns recovery: retry
temporary read failures, recover available credential data while preserving the
original file, and adopt recovered credentials without requiring a hub restart.
Do not replace an unreadable or malformed store as though it were empty. Only
work that lacks usable authentication waits, retaining its task and pending
requests. Request replacement authentication when required credential material
cannot be recovered. Implementation remains pending.

**Acceptance — unreadable or malformed data.** Start with an unreadable or
malformed credentials file. History, navigation and independently authenticated
work remain usable, and existing credential data is preserved. Heal a temporary
read failure or repair the credential data: recovery discovers the usable
credentials and lets affected pending work resume without a hub restart. A
request that still needs replacement authentication retains its original task.

### H02 Live daemons after API-key repair

**Current behavior.** Saving a corrected API key updates the hub's credential
store and registry, but existing daemons retain a store/registry/client snapshot
loaded at startup. A live session can continue failing with the old key after
the settings UI reports the repair. OAuth has a different per-request refresh
path; this case concerns API-key snapshots.

**Evidence.** [LoadRegistry](../../cmdutil/registry.go#L64),
[Store.Get](../../internal/credentials/store.go#L86),
[daemon client construction](../../cmd/evener/serve.go#L615),
[session client retention](../../agent/session_init.go#L1116), and
[hub credential save](../../cmd/evener-hub/app_auth.go#L613) have different
lifetimes. A new runtime reloads configuration; a running one lacks that repair
propagation path.

**Decision.** Saving a corrected API key updates running sessions configured to
use that credential at their next model request. Work waiting on the affected
authentication failure retries automatically in the same chat, without a manual
Retry or runtime replacement. Preserve active work and session-owned shell jobs;
credential repair must not require restarting their execution runtime. Continue
to respect each session's selected credential source and explicit project
configuration. Implementation remains pending.

**Acceptance.** Start a daemon with a rejected scripted API key and let work wait
on authentication. Save its replacement through provider settings. The same
session automatically retries with the new key at the next eligible request,
without a user nudge or runtime replacement. Existing shell jobs remain intact,
and a session configured to use a different credential retains that selection.

### H03 Host-journal failure scope

**Current behavior.** A host-operations journal whose corrupt state cannot reach
complete quarantine custody aborts hub startup. Remote host administration can
therefore block unrelated local sessions and history. Complete quarantine and
some other IO failures already have degraded recovery paths.

**Evidence.** [openHostOpsStore](../../cmd/evener-hub/main.go#L394) and its
[startup handling](../../cmd/evener-hub/hub_startup.go#L461);
`TestOpenHostOpsStoreRefusesStartupOnIncompleteCustody` pins the global
refusal. This does not justify discarding the journal or following untrusted
stash paths.

**Decision.** Keep the hub usable during host-journal recovery. Local work,
history, navigation and other capabilities independent of the damaged records
remain available. Preserve the journal and recovery records while the product
automatically investigates, reconciles actual host state and repairs the
bookkeeping. Only operations that depend on unresolved state wait; recovery
resumes their intent according to the reconciled outcome. If the affected hosts
cannot be identified, the temporary limitation may cover remote deployment or
restart operations more broadly, while independent hub capabilities remain
usable. Implementation remains pending.

**Acceptance.** Start with a truncated journal or incomplete custody. Local
navigation and unrelated work remain available, and original/recovery bytes are
preserved. Operations whose prior outcomes are uncertain wait for reconciliation
without being blindly repeated. Once recovery establishes the relevant state,
affected work proceeds according to that outcome without a user repair click.

### H04 Retaining explicit Connect intent

**Current behavior.** Established remote attachments have automatic supervision.
A transient failure in the first explicit Connect happens before that supervisor
starts, and both clients issue only one attach request. A user who has already
asked to connect must click again.

**Evidence.** [Manager.Ensure](../../cmd/evener-hub/internal/sshconn/ensure.go#L25)
starts supervision after attachment; [host attach](../../cmd/evener-hub/app_host_attach.go#L108)
returns the initial failure. Browser
[connect](../../cmd/evener-hub/frontend/src/stores/hosts.ts#L627) and native
[hostsController](../../mobile-native/src/hosts/hostsController.ts#L136) add no
continuing first-attempt retry owner.

**Decision.** An explicit Connect establishes continuing intent until it succeeds
or the user cancels it. Retry temporary failures with backoff, even through a
long outage, and show an accurate waiting/connecting state with cancellation
available. Navigating away from host settings does not cancel the request, and
one attempt's timeout does not discard it. If required authentication is missing,
retain the request while obtaining it and continue automatically when available.
Explicit Disconnect or cancellation ends the request; intentionally disconnected
hosts remain dormant. Implementation remains pending.

**Acceptance.** Click Connect once while SSH is unavailable, navigate away, then
restore SSH after a prolonged outage. Attempts remain paced and the host attaches
without another click. Disconnect or cancellation during recovery prevents later
attachment. Supplying required authentication resumes the retained request
without another Connect, while an intentionally disconnected host stays dormant.

### H07 Proven no-op teardown remnants

**Current behavior.** A teardown record can fence Connect before its already
harmless remnant is reconciled. Recovery can prove certain paths are a no-op, yet
the user must select retry/recover to clear the obstruction. Ambiguous live
workers and provably absent/already-restored artifacts are distinct cases.

**Evidence.** [Attach fencing](../../cmd/evener-hub/app_host_attach.go#L86),
[teardown no-op handling](../../cmd/evener-hub/app_host_teardown_ops.go#L585), and
[cleanup handle resolution](../../cmd/evener-hub/app_host_teardown_ops.go#L747) show the
ordering. Provenance checks still protect unrelated or foreign cleanup targets.

**Decision.** Automatically reconcile teardown leftovers as part of Connect
before refusing the connection. When the recovery evidence establishes that the
old target is gone or the relevant state is already restored, settle the
bookkeeping and continue the original connection request without a separate
retry/recover action. A stale record alone does not justify stopping a new
process, removing unrelated files or treating uncertain cleanup as complete;
those cases still require investigation. Implementation remains pending.

**Acceptance.** Leave a teardown journal whose artifacts are demonstrably
already restored/absent. One normal Connect establishes the completed state,
settles the record and succeeds without another user action. Ambiguous live
ownership and foreign artifacts remain preserved while recovery investigates;
the reconciliation does not stop a replacement process or repeat finished work.

### H08 OAuth refresh across processes

**Current behavior.** Refresh coalescing is process-local. Two daemons sharing
one expired auth file can redeem the same rotating refresh token concurrently;
the loser may report sign-in required while another process has saved valid new
credentials. Record-bound rejection markers already avoid overwriting newer
auth, and a later retry can reread it, so this is not necessarily a permanent
false failure.

**Evidence.** [Refresh synchronization](../../auth/openai/service.go#L45) and
[refresh path](../../auth/openai/service.go#L507),
[atomic auth save](../../auth/openai/storage.go#L125), and
[rejection binding](../../auth/openai/refresh_rejection.go#L46).
`TestResolveRuntimeCredentialsCoalescesConcurrentRefresh` exercises one
process; cross-process rotation remains a conditional source finding.

**Decision.** Coordinate sign-in renewal across all session processes sharing the
same credential record. One process refreshes while other callers reuse its
result. Re-read the record after acquiring refresh authority and check for newer
usable credentials before treating a rejection as requiring sign-in. Recover
coordination when its owner crashes, and honor cancellation while callers wait.
Preserve the selected account identity and accurately request sign-in for
genuinely revoked credentials. Implementation remains pending.

**Acceptance.** Two subprocesses use one expired record and a scripted rotating
issuer. One redemption occurs and both requests receive the committed replacement
without a sign-in prompt. A rejected older attempt discovers a newer usable
record automatically. A process exiting while holding refresh coordination does
not leave other callers waiting permanently; cancellation remains effective. A
genuinely revoked unchanged record still requests sign-in.

### H09 Issued credentials awaiting persistence

**Current behavior.** Authorization or refresh can succeed at the issuer and
then fail while saving locally. The issued result is discarded; retry repeats
redemption of a code/token that may already be consumed, turning a temporary disk
problem into another sign-in.

**Evidence.** Hub [LoginComplete](../../cmd/evener-hub/app_auth.go#L463) and
[DevicePoll](../../cmd/evener-hub/app_auth.go#L1142), and
[runtime refresh save](../../auth/openai/service.go#L554) return save failure
without retaining the issued result for a persistence retry.
`TestResolveRuntimeCredentialsSaveFailureAfterRefresh` verifies error
propagation, not successful continuation after storage repair.

**Decision.** Retain successfully issued credentials in memory and make them
usable while valid, even when the local save fails. Automatically retry saving
that issued result rather than redeeming the original code or token again.
Distinguish usable authentication with saving pending from durably saved sign-in.
A pending save must respect sign-out, account changes and newer credentials;
it must not restore removed credentials or overwrite their replacement. If the
holding process exits before persistence succeeds, the unsaved credentials may
be lost and sign-in may be needed again. That limitation is acceptable.
Implementation remains pending.

**Acceptance.** A scripted issuer accepts one exchange and the first save fails.
The issued credentials remain usable while valid; storage repair persists the
same result without a second redemption. Preserve the previous durable record
until its replacement is saved atomically. Sign-out, account changes and newer
credentials prevent a pending older save from restoring or overwriting them.
Pending persistence is never reported as durably saved, including when the
holding process exits before saving succeeds.

### H10 Update outcome after the response

**Current behavior.** Install succeeds and the hub replies `Restarting: true`.
A later install-lock, digest or exec failure only reaches stderr; the old hub
keeps serving and the user lacks a precise final update result. The browser stops
waiting after 30 seconds and asks the user to check logs, even when the old hub
never stopped. Repeating apply begins a fresh update operation.

**Evidence.** [Update response](../../cmd/evener-hub/app_update.go#L198) precedes
[scheduleHubRestartAfterResponse](../../cmd/evener-hub/app_update.go#L344), whose
abort path logs without publishing an operation outcome. Browser
[restart polling](../../cmd/evener-hub/frontend/src/stores/hubUpdate.ts#L71)
and [timeout presentation](../../cmd/evener-hub/frontend/src/panes/settings/sections/hubUpdates.tsx#L99)
do not identify the failed restart step.
`TestHubUpdateApplyReleasesLockWhenRestartExecFails` protects lock
release, not client-visible final status.

**Decision.** Keep an update request pending until the requested version is
confirmed running. Keep the working old hub available and accurately distinguish
completed installation from a pending restart. Automatically retry recoverable
restart failures, even when recovery occurs later than the initial attempt; the
original update request authorizes that continuation. Retry the outstanding
restart without downloading or installing again when the installed artifact
still matches. Retain digest and installation-lock validation. If another update
has replaced the file, reconcile the newer operation before restarting.
Cancellation or a superseding request takes precedence over the pending update.
Implementation remains pending.

**Progress (2026-10-21).** The Settings split now distinguishes an installed
build from the running one, keeps the old hub reachable when a restart does not
complete, and retains digest and install-lock validation. Restart confirmation
uses the process incarnation. Automatic retry of a recoverable restart failure
remains open.

**Acceptance.** Fail delayed restart after a successful response. The client
learns the installed-but-not-restarted outcome and retains access to the working
hub. Recovery after the initial polling window automatically completes the same
request without a redundant download when the installed artifact still matches.
Only confirmation of the requested running version completes the update. An
artifact replaced by another update is reconciled before execution; cancellation
or a newer request prevents stale restart attempts.
The native app observes the same outcome only after reconnecting, through the
Hub home's update footer.

### H11 Remote bootstrap diagnostics

**Current behavior.** First attach without an existing log path/supervisor can
start a detached hub with output redirected to `/dev/null`. A startup failure
then loses the original explanation before the health check reports failure.

**Evidence.** [bootstrapHub](../../cmd/evener-hub/internal/sshconn/ensure.go#L940)
starts detached hubs through
[detachedStartCommand](../../cmd/evener-hub/internal/sshconn/version.go#L174) with stdout/stderr redirected to `/dev/null`.
Manual host access or a separate supervisor/log setup is the remaining diagnosis
path; an existing configured log path does not have this issue.

**Decision.** Retain bounded startup diagnostics with automatic cleanup or
rotation. When remote startup fails, automatically retrieve the relevant output
and associate it with that connection attempt. Make the actual cause available
to Evener's recovery logic and the agent so they can investigate and pursue
repair without requiring the user to find logs manually. Any user-facing
explanation describes the specific unresolved problem. Avoid recording
credential material. Implementation remains pending.

**Acceptance.** Fail remote startup with a malformed configuration. Connect
automatically retrieves the startup explanation for the failed attempt and makes
it available for recovery, rather than reporting only a readiness failure or
requiring manual log collection. Retained output and its diagnostic location are
accessible, bounded and free of credential material. Cleanup or rotation keeps
repeated attempts from accumulating unbounded logs.

### H12 Dormant host notices

**Current behavior.** The notice backend emits `hostOffline` for every offline
nonlocal source, including one with zero affected sessions and no pending Connect
intent. Native independently derives the same condition: an unused offline host
gets an attention row on Board, and a newly appearing offline notice can produce
a temporary banner elsewhere. Initial baseline and held-alert rules suppress
some banners. This is additional attention, not a blocking connection wall.

**Evidence.** Backend [hostNotices](../../cmd/evener-hub/app_notices.go#L123) and
native [notice derivation](../../mobile-native/src/board/notices.ts#L35) do not
require affected work. [BoardNotices](../../mobile-native/src/board/BoardNotices.tsx#L59)
renders attention; [alert events](../../mobile-native/src/alerts/alertEvents.ts#L63)
and [alert policy](../../mobile-native/src/alerts/alertCenter.ts#L345) determine
temporary presentation. Device/visual prominence remains unqualified. This
native path does not establish browser banner behavior.

**Decision.** Keep unused offline hosts quietly listed in Hosts, with their
availability discoverable there. Host-offline notices require affected work or a
pending Connect request; being registered and offline alone does not warrant an
attention row or a general warning. Show relevant connection and recovery status
alongside the affected work, continue automatic recovery, and request input only
when the user needs to supply information or make a decision. Implementation
remains pending.

**Acceptance.** A registered unused host causes no attention row or offline
banner. Its availability remains visible in Hosts. Losing a host needed by work,
or awaiting an explicit Connect request, produces relevant recovery status that
clears on recovery or cancellation. Determine affected work independently of
which session pages the client has loaded, so an incomplete local view cannot
suppress a relevant notice. Routine recovery requires no user action.

### H13 Wind-down for an incompatible session daemon

**Current behavior.** A daemon running a different appwire protocol than the
hub has no wire channel to it: the roster probe classifies its session
restart-required, the hub refuses every session action, and graceful Shut
down is disabled for these rows. The only lever that moves the session to the
hub's version is Force shutdown, which verifies the process and delivers
SIGKILL, interrupting any turn or job mid-flight. Work in the fenced session
cannot finish first, and the daemon cannot learn it is obsolete and retire
itself, because the hub dials daemons and the probe is one-way.

**Evidence.** The prober's mismatch verdict
([prober.go](../../cmd/evener-hub/internal/hubcore/prober.go)) and
[daemonRestartRequiredError](../../cmd/evener-hub/app_restart_required.go)
name the fence. The rail row disables Shut down for restart-required sessions
([RailRow.tsx](../../cmd/evener-hub/frontend/src/shell/rail/RailRow.tsx#L350))
and the session menu offers Force shutdown
([SessionMenu.tsx](../../cmd/evener-hub/frontend/src/shell/sessionMenu/SessionMenu.tsx#L197)).
Force stop signals SIGKILL and waits at most 10 seconds for the exit
([app_force_stop.go](../../cmd/evener-hub/app_force_stop.go);
[process_linux.go](../../internal/daemonprocess/process_linux.go#L41)).
The pane presents the fence as a degraded state and recovery stays in the
session menu; this case concerns only the stop path's destructiveness.

**Discuss.** Whether a fenced daemon can be asked to wind down instead of
being killed: an OS signal the daemon treats as finish-the-turn-then-exit
with a bounded grace before a harder signal, and whether a daemon should
retire itself once it can establish its hub moved on. SIGKILL remains the
fallback; the question is whether the mid-flight work can be spared.

**When discussed.** Decide the wind-down semantics (graceful signal, bounded
grace, self-retirement) and record the accepted behavior with its acceptance
scenario here.

### H14 The rest of an item on another hub after a Clear

**Current behavior.** An assistant that reads a conversation of another host
through its session tools is shown the beginning of a long item and a cursor for
the rest. Once somebody resumes and clears that conversation, the cursor is
refused as stale, although the session that holds the item is still saved over
there. The same fetch works for a conversation of the assistant's own hub.

**Evidence.** `FetchTranscriptItem` in
[remote_hub_source.go](../../cmd/evener-hub/internal/appsource/remote_hub_source.go)
asks the owning hub with the conversation's ref, and with the thread ID only when
the first read named one. A thread ID that repeats the ref asks for the
conversation, so the owning hub answers from the replacement in both cases, as
the [history guide](history-content.md#manager-bounded-transcript-reads)
describes.

**Discuss.** Whether the first hub keeps the session that answered its read and
names it alone in the fetch. A read that named no thread would then stay with
that session instead of following the conversation, and a hub that has not
learned to answer such a request must still be handled.

**When discussed.** Record the accepted behavior with its acceptance scenario
here.

### H15 Empty list until a host attaches again

**Current behavior.** A hub that has just started does not know the sessions of
another machine until that host is attached again, which the hub does by itself.
Until then the web list has nothing where those sessions were, and the host
itself reads only as offline. The gap lasts a few seconds on a quick line and
longer on a slow one, because every step of the attach crosses it. No work is
lost: the sessions run on their own host and come back with it. A person who
looks at the list in that time cannot tell a host that is being attached from
one that has no sessions, or from sessions that are gone.

**Evidence.** The first navigation snapshot of a new hub generation is built
from the attached sources ([navigation service](../../cmd/evener-hub/navigation_service.go)),
and the manifest names the unattached host with `online: false`. The
hub [dials the hosts that were attached when it stopped](../../cmd/evener-hub/app_host_reconnect.go),
and an invalidation then brings their rows.

**Discuss.** Whether the list says that a host is being attached and that its
sessions follow, in the place where they stood.

**When discussed.** Record what the list shows between the start of the hub and
the first answer of the host, and how that differs from a host that stays away.

### H16 A connection for every page read from an older daemon

**Current behavior.** The hub opens a new connection to a session's daemon for
every call that a read makes, and closes it afterwards. A daemon that cannot
answer a window in one response makes the hub walk its older pages, one call
each. Several pages open on a busy session then cost many short connections, and
the daemon projects its transcript again for each of them. The content is right;
the cost is processor time and memory churn on the machine that runs the session.

**Evidence.** `withClientCallMapper` in
[local_daemon.go](../../cmd/evener-hub/internal/appsource/local_daemon.go) dials,
initializes and closes around each call; `localDaemonHiddenHistory` in
[source.go](../../cmd/evener-hub/internal/appsource/source.go) makes one
`ListTurns` call per page, each after the one before. In a simulated run with an
older daemon and 58 background jobs that finished within seconds, about 175 reads
by clients became 978 connections to one daemon, up to 413 of them within one
simulated second.

**Discuss.** Whether the calls of one page walk share a connection: they follow
one another, so nothing in the walk itself needs more than one. Whether reads of
the same session that arrive together also share one answer needs its own look,
because each reader names the history it already holds.

**When discussed.** Record the accepted behavior with its acceptance scenario
here.

### H17 Confirmed list changes and a power cut

**Current behavior.** The hub answers a pin, a pin section, an archive, a
favorite or a read mark as done once the change is in the write-ahead log of
`index.db`, without waiting for the disk. When the hub or a session dies, nothing
is lost. When the machine loses its power, or the operating system crashes, the
changes since the last checkpoint can be gone although the person saw them
confirmed. Archives, favorites, pins and read marks are stored nowhere else, so
nothing brings them back. Session titles and messages are kept in other files
and are not affected.

**Evidence.** [`sqliteDSN`](../../cmd/evener-hub/internal/hubcore/sqlite_dsn.go)
opens the database with `synchronous=NORMAL` and gives the reason: these are
navigation state, and a commit is not to wait for the disk. The voice journal in
the same package opens its database with `FULL`. The log reaches the disk with
a checkpoint, which comes after a number of written pages and not after a time,
so on a quiet hub the loss can go back much further than a second. One insert
measured on a cloud machine took 0.01 ms with `NORMAL` and 0.19 ms with `FULL`
(median of 200; 1 ms at the 95th percentile). Other disks can be much slower.

**Discuss.** Whether a person's own decisions (archive, favorite, pin, pin
section) are to be on disk before the hub confirms them, while read marks, which
the hub writes far more often, keep the cheaper commit.

**When discussed.** Record which of these stores may lose a confirmed change in a
power cut, and how much of the last time that can be.

### H18 One slow session holds up the client

**Current behavior.** The hub answers the requests of one connection in order.
When a session's daemon answers a Stop or a message slowly, or hangs, everything
else that client asks the hub waits behind it. The person sees the session list
and the activity stop refreshing. The New session form shows no models or folders,
and Start stays off. Other clients are not affected. Nothing is lost: once the
daemon answers, the lists and the form fill by themselves and Start comes on.

**Evidence.** `runWorker` in [dispatch.go](../../internal/appserver/dispatch.go)
lets nothing overtake an earlier request that changes something, and a Stop and a
message are such requests. The hub answers them only when the daemon has.

**Discuss.** Whether the hub answers reads, and commands to other sessions, beside
a command that still waits for its daemon. A repair has to keep the order of the
commands to one and the same session.

**When discussed.** Record the accepted behavior with its acceptance scenario
here.

## Agent capabilities and terminal workflow

### T01 Tool-call parking

**Current behavior.** After two actual failures of the same semantic tool call
and failure class, dispatch parks the third and subsequent attempts of a tool
that can change state. Read-only tools are never parked on repeated failures: a
read cannot make a failed retry worse, and the call must be able to observe
that a file, server or dependency has healed. A parked result cannot discover
that a file, server or dependency has healed. Elapsed time and successful
different calls do not clear a park. Repeated successful calls are explicitly
never parked.

**Evidence.** [Registry dispatch](../../agent/internal/tool/registry.go#L719) and
[breaker state](../../agent/internal/tool/breaker.go#L280) own the fingerprint and
park. The production bypass is a
[sandbox-approved rerun](../../agent/session_tools.go#L403). Existing
`TestBreakerDispatch_IdenticalFailureNudgesThenParks`,
`TestBreakerDispatch_ParkedResultDoesNotUnparkTheNextCall` and
`TestBreakerDispatch_IdenticalSuccessLoopIsNeverParked` specify those contracts.

**Decision.** Retain failure evidence and prompt diagnosis and reassessment when
equivalent calls repeatedly fail. Pace retries while keeping the still-needed
operation recoverable. A relevant repair permits another attempt with identical
inputs; temporary external failures permit later attempts after backoff. Old
failure history must not require the agent to invent different arguments or ask
the user to unlock an otherwise authorized operation. Suspected loops follow
the [goal progress evaluation](subsystems.md#hub-hosts-and-sessions) contract: allow an opportunity
to recover and establish a concrete unresolved impediment before declaring work
blocked. Preserve explicit resource limits and cancellation. Implementation
remains pending.

**Acceptance.** Fail the same operation twice, heal its dependency, and request
the still-needed operation with identical inputs. The tool executes and succeeds
without changed arguments or user intervention. Continued temporary failure
paces further attempts rather than creating a tight loop or permanently refusing
the operation; a later attempt can discover recovery. Unrelated successful work
alone is not proof that the failed dependency healed. Explicit limits and
cancellation remain effective.

### T02 MCP initial discovery recovery

**Current behavior.** A server unavailable during session MCP initialization
registers no tools at construction, and lazy reconnect — which lives inside
previously registered tool closures — cannot recover that initial absence. The
session redials such servers at the head of each round instead: a server that
answers is registered into the same registry as a startup connection, subject to
the same tool-name policy, and its tools are advertised from that round's
request on. A still-down server is retried at most once per backoff window, and
a recovery emits an informational notice naming the server. Other servers
continue working throughout.

**Evidence.** [Manager initialization](../../agent/internal/mcp/manager.go#L108)
and [RegisterTools](../../agent/internal/mcp/manager.go#L391) leave a
first-connect failure unregistered; [RetryFailed](../../agent/internal/mcp/manager.go#L560)
redials it and reports the recovery.
[retryFailedMCP](../../agent/session_init.go#L2719) applies the tool policy and
rebuilds the caches, and the round loop calls it before each round's request.
`TestIntgMCP_NewManager_SiblingSurvivesFailure` is a useful isolation control;
the recovery itself is covered by the session-level tests against the stdio
fixture server's failing first start.

**Decision.** Automatically retry discovery for enabled MCP servers that were
unavailable at session startup, using backoff. When a server recovers, register
its discovered tools and make the agent aware of the recovered capabilities in
the existing chat. Work waiting on those tools can continue without a new chat,
restart or manual reload. Preserve the selected server identity and keep healthy
tools usable throughout recovery. Disabling or removing the server ends its
recovery attempts. Implemented at the round boundary; retries are bounded by the
turn's context, so a cancelled turn stops them.

**Resolved — registration design.** A registration made after startup is
ordinary: the registry accepts it at any time. Visibility is the session's
cached definition set, which `prepareModelRequestWithError` snapshots under
`s.mu` at the top of every round, so a rebuild before a round is prepared is
what that round advertises. The boundary is therefore the round, never mid-round:
the model in a round never sees its tool list change under it, and the agent's
visible set stays equal to the callable registrations.

**Acceptance.** Start with one MCP server down, then restore it. Automatic
discovery makes its tools visible and callable in the same session, and the
agent can continue work waiting on them. Existing tools remain available
throughout. A prolonged outage paces discovery without abandoning recovery;
disabling or removing the server stops retries and prevents late registration.

### T04 Read-only directory symlinks

**Deferred.** Restricted-mode and permission refinements are outside the active
work queue. Everyday use is predominantly unsandboxed, so prioritize recovery and
usability in that mode. Preserve the agreed direction below for resumed work.

**Current behavior.** An automatically derived read-only delegate refuses
directory symlink traversal even when the resolved target is inside its allowed
tree. Browsing can map that refusal to not-exist and omit usable content. The
agent may fail to discover ordinary linked project data.

**Evidence.** [Derived delegate scope](../../agent/sandbox_delegate.go#L230),
[secure path traversal](../../agent/execenv/securepath_fdops_unix.go#L107), and
[browse error translation](../../agent/execenv/securepath_browse_fdops_unix.go#L80).
This is separate from the existing useful fallback when an automatic derived
scope lacks an OS sandbox backend.

**Decision.** Read-only agents can follow directory symlinks when the resolved
destination is within their existing allowed read scope. Judge the destination
against those permissions and preserve the read-only constraint. Handle loops
and concurrent link changes without redirecting reads into prohibited content.
When traversal cannot proceed, report the actual access limitation rather than
presenting omitted content as nonexistent. The additional filesystem handling
needed to support ordinary permitted links is an accepted cost. Implementation
remains pending.

**Acceptance.** Read and browse permitted content through a directory symlink,
including an in-project alias to another allowed directory. Retain the allowed
read scope and read-only constraint under loops and concurrent retargeting to a
prohibited destination. A refused or incomplete traversal accurately identifies
the limitation and does not imply that the unexamined content is absent.

### T05 Approval scope and lifetime

**Deferred.** Approval-system work is outside the active work queue. Everyday use
is predominantly unsandboxed, so retain the decisions below without scheduling
their implementation or further approval-design discussion.

**Current behavior.** Sandbox escalation grants one invocation and only supports
read_file, write_file and edit_file on a root session with an active subscriber.
Batch patch, browsing and shell operations have no equivalent path here;
delegates cannot escalate to the parent through it. Repeated approved file work
can require repeated decisions. A batch patch applies its operations in order,
so a permission error on a later one can follow successful earlier edits.

**Evidence.** [Invocation grant](../../agent/session_escalation.go#L60),
[eligibility/tool gates](../../agent/session_escalation.go#L107), and
[rerun](../../agent/session_escalation.go#L231) define the limit.
The [ApplyPatch loop](../../agent/internal/tool/apply_patch.go#L28) applies each
operation in order and returns on the first error. Consecutive update sections
on one file are applied together, so a later section's error follows the
earlier sections' edits having been written.
This is a scoped mechanism, not a claim that every Evener permission flow has
these restrictions.

**Decision — scope and lifetime.** When approval is needed, default to a
revocable grant for a named file or directory and an explicit access level,
lasting for that chat. A read grant supports the required investigation; a
read-and-edit grant supports the ordinary edit-and-verify sequence. Retain the
grant across ordinary reconnects and resumes of the same chat. The approval UI
states the resource, access level and duration before approval. Keep a single-use
option, and preserve the original meaning of existing single-use decisions.
Later turns reusing the named access until revocation is an accepted tradeoff.
Implementation remains pending.

**Decision — delegation.** Route a delegate's unmet access request through its
owning chat. Reuse an existing grant when its resource, access level and the
delegate's assigned role permit the operation. Otherwise, present the necessary
approval in the owning chat and automatically continue the delegate when access
is granted. Preserve the child's assignment: a parent's edit grant does not
implicitly authorize a read-only child to edit. Implementation remains pending.

**Decision — unattended managed chats.** An absent client does not reject an
access request or grant new permission. Reuse applicable existing access;
otherwise, retain the request as waiting for access across disconnects and
ordinary chat resumes, and present it when the user returns. Continue independent
work within its existing access and resume the affected work automatically after
approval. Honor cancellation and newer instructions. Waiting for the user when
new permission is genuinely needed is an accepted tradeoff. Implementation
remains pending.

**Decision — file-tool coverage.** Apply a named file or directory grant
consistently across file tools, including listing, search and batch patches. A
read grant supports browsing and searching; a read-and-edit grant supports the
corresponding mutations within the named resource. Identify a batch patch's
required access before writes and request missing permissions together, then
proceed automatically after approval. If an operation has already partially
applied, inspect and reconcile its effects before retrying completed work.
Implementation remains pending.

**Decision — shell tools.** Apply the same named resource and access level to
subsequent shell commands and their child processes. Request newly needed access
through the chat. After approval, inspect the command's output and resulting
state, then continue or repair the operation without blindly repeating completed
effects. Arbitrary commands may discover their needed paths while running, so
file-patch permission preflight does not establish safe whole-command replay.
Implementation is deferred with the rest of this case.

**Discuss when resumed — one-shot commands.** Decide how a one-shot command
without a channel for receiving approval reports an unmet access need. The
managed-chat decision does not require such a command to wait indefinitely.

**Acceptance.** A grant with clearly presented scope permits the intended
read/edit/read sequence without repeated prompts, including after reconnect or
resume of the same chat. Revocation ends subsequent use. Access outside the
named resource or beyond the approved operation is not implicitly granted. A
single-use approval still applies only to its original invocation. A delegate
reuses applicable access without another prompt, routes a genuinely new request
to its owning chat and resumes automatically after approval. A read-only child
retains that constraint even when its parent can edit. An access need first
encountered without an attached client remains pending, is visible on return and
survives an ordinary chat resume. Independent permitted work can continue;
approval resumes the affected work without a new user instruction. Cancellation
or superseding instructions prevent obsolete work from restarting. Listing,
search and patches honor the same resource and access level. A batch with missing
permission requests the necessary access together before making changes; recovery
does not blindly replay its already-completed edits. Shell commands and their
children receive the stated filesystem access; recovery reconciles partial
effects before resuming or retrying. One-shot command acceptance criteria depend
on the remaining product decision.

### D01 Diagnostic repair authority

**Deferred.** Diagnostic repair authority is outside the active work queue.
Keep the bundled repair policy unchanged and retain this evidence for a later
discussion. Do not schedule changes to the doctor's authority or validation
workflow unless the user resumes this case.

**Current behavior.** The bundled doctor repair guide prohibits product-code
fixes within its healing authority. Even proposed fixes to the doctor's own Go
tools require independently generated edits with at least two byte-identical
normalized sources. An authorized repair can become a report/handoff or redundant
voting exercise instead of a concrete tested patch.

**Evidence.** [Doctor repair guardrails](../../internal/bundled/skills/doctoring-evener/references/repair-guardrails.md#L36)
define the voting gate and
[product-code exclusion](../../internal/bundled/skills/doctoring-evener/references/repair-guardrails.md#L61).
The read-only forensic APIs remain useful; the question concerns repair workflow
authority and validation, not mutating evidence during diagnosis.

**When revisited.** Keep diagnosis inspectable while allowing a clear handoff to a
repair-capable workflow within the user's authorization. Decide whether behavioral
evidence and review provide a better acceptance criterion than byte agreement
between generated candidates. These bundled instructions remain unchanged until
the policy is decided.

**Acceptance.** An authorized, diagnosed defect yields a concrete reviewable
repair with meaningful validation and preserved source evidence, without
unnecessary repeated permission or duplicate implementation rituals.

### T06 Global git excludes files in restricted mode

**Accepted limitation (2026-10-13).** Not a work item; recorded so the promise is
explicit. A resumed attempt would need a backend-verifiable way to keep a granted
pathname from being re-pointed, which six review rounds did not find.

**Current behavior.** `restricted` grants the user's global git config FILES
read-only (`$XDG_CONFIG_HOME/git/config`, `~/.gitconfig`, or the file
`GIT_CONFIG_GLOBAL` names instead, plus a non-default `GIT_CONFIG_SYSTEM` unless
`GIT_CONFIG_NOSYSTEM` is set) so git can run at all on a host that has one. It
grants nothing of its own for the files those configs NAME
through `core.excludesFile` or `core.attributesFile`: such a file is readable only
where it already sits under a root the mode grants — the project worktree, `/etc`,
`/opt`, `/nix/store` and the other system read roots — and not elsewhere, typically
under `$HOME`. git reads those files on ordinary commands (`status`, `add`, `commit`),
so where one is not readable the effect differs by host: macOS/Seatbelt reports

    warning: unable to access '<path>': Operation not permitted

on every such command, while Linux/bubblewrap hides the ungranted path, so git applies
no excludes or attributes file at all and says nothing. The project's own rules are
unaffected: `.gitignore`, `.gitattributes` and `.git/info/exclude` live in the
worktree and stay readable.

**Evidence.** The owning guide's [modes section](../sandboxing.md#modes) and the
restricted branch of [the resolver](../../agent/sandbox/resolve.go). Reached from
[#4234](https://github.com/prime-radiant-inc/evener/issues/4234); PR #4474's history
holds the retired design and every review round it went through.

**Decision.** Do not grant the files a global git config names. Such a grant is a
pathname a spawned process resolves by its literal name at every spawn, so anything
the session can write along that path can re-point the name at another file. Six
review rounds each closed one shape of that — a symlink, a `..` the kernel resolves
after one, a writable alias, a letter case, a directory in place of the file — and each
exposed another, and the last one is backend-specific: Seatbelt canonicalizes a read
root when it builds its policy per spawn, so a file swapped for a directory would grant
that directory's tree, and that path cannot be verified where CI runs (no macOS host).
The honest end is to promise less: `restricted` reads the developer's git configuration
and the project's own ignore and attribute files, not ignore files elsewhere on the
host. A session that needs the global ones can run `--sandbox off` or move the rules
into the repository. #4234 stays open as the record; three adjacent defects from the
same route are filed: [#4467](https://github.com/prime-radiant-inc/evener/issues/4467)
(an unreadable `include.path` is fatal rather than a warning),
[#4468](https://github.com/prime-radiant-inc/evener/issues/4468)
(`GIT_CONFIG_GLOBAL`/`GIT_CONFIG_SYSTEM` are ignored by the config grant) and
[#4479](https://github.com/prime-radiant-inc/evener/issues/4479) (the config-FILE grant
can be re-pointed the same way).

**Acceptance.** A restricted session runs `git status` and `git commit` against the
developer's real global configuration, and the
[owning guide's modes section](../sandboxing.md#modes) states, where the readable set
is described, that a global `core.excludesFile`/`core.attributesFile` outside the
project does not apply inside the sandbox, naming both host behaviors. No grant code
for the files a config names exists in the tree.

## Recovery that already works

These are useful patterns and preservation checks, rather than new fix requests.

- Browser and native older-history demand uses
  [`HistoryPaging`](../../appwire-client/typescript/historyPaging.ts), through
  browser [`useTranscript`](../../cmd/evener-hub/frontend/src/panes/session/transcript/useTranscript.ts)
  and native [`useOlderHistory`](../../mobile-native/src/session/useOlderHistory.ts).
  Transient failures and unresolved reads retain demand with capped backoff and
  no attempt limit. Hidden browser panes and inactive native screens retain
  demand; active, connected readers resume it. Loaded content and reading
  position remain with the existing stores and scroll owners. Find stays
  incomplete until a match or confirmed history end; proven permanent failures
  keep their explanations. Closing Find or jumping live cancels only that
  consumer's demand. Browser Find is its own consumer beside the pane's reader:
  it reads older pages only when the user steps older past the loaded matches,
  reads back to its current match when a refresh or resync drops that page, and
  is withdrawn alone by closing Find or changing the words. Fulfilled reads without cursor progress remain quiet and
  paced rather than reporting a fetch failure. Native session memory also retains pending demand
  across route disposal without holding a closed store or service. Mounted native views keep independent demand; a detached pending owner is
  adopted once when the reader commits, preserving its requested page and Find
  match boundary. Committed native adoption retires superseded detached intent;
  mounted readers remain independent. Browser revisit retains demand; Jump to live cancels the
  returned pane and its removed predecessors while another open pane retains
  its own.
- Browser [`loadOlderTurns`](../../cmd/evener-hub/frontend/src/stores/threads.ts)
  refreshes tracked history when `isStaleCursorError` identifies a stale cursor.
  Native first connection and initial transcript reads have separate retry owners.
  A fallback button by itself does not establish a manual-only experience.
- Browser [IndexedDB recovery](../../cmd/evener-hub/frontend/src/stores/mutationOutboxIndexedDB.ts#L717)
  bounds opening and transaction stalls, retires stale handles and rejects late
  owners. Unknown mutations trigger discovery and reconciliation in every client.
  Native storage-startup backoff and ordinary offline flush exist.
- Server [history reads](../../server/history_read.go#L85) can rebuild a failed
  display projection. [Transcript indexing](../../internal/transcriptindex/index.go#L797)
  quarantines one unreadable display entry and continues. Authoritative transcript
  corruption has different requirements from a broken projection.
- [Task-tool loading](../../agent/session_tools_task.go#L340) retries after a
  transient load failure without replacing malformed source with an empty plan.
- [History repair](../../agent/history_repair.go#L127) records interrupted tool
  execution honestly; [lost-job reconciliation](../../agent/jobs.go) ends
  lost owned runtime with retained output and delivery. Neither blindly restarts
  commands with unknown effects. Explicit Force stop has deliberate resume rules.
- Tool dispatch repairs supported malformed arguments before execution, and
  repeated successful tool calls are never parked. [Plugin loading](../../agent/plugin)
  isolates broken instances; [plugin storage](../../internal/plugins) recovers
  interrupted marketplace rename state and isolates auto-upgrade failures.
  Fresh skill invocations can [recover collected source revisions](../../agent/session_skill_source.go).
- MCP connection recovery carries the structured `mcp_reconnected` code.
  [Shared warning classification](../../appwire-client/typescript/warnings.ts)
  keeps direct warnings and overlay notices quiet at Full and hides them at
  normal detail. The [connection notice](../../agent/session_init.go) describes
  only restored connectivity; failed retries, interruptions and required
  sign-in remain independently visible. The [MCP architecture](../internals/architecture.md)
  describes the producer and presentation contract.
- The hub's [provider-file observer](../../cmd/evener-hub/app_provider_reload.go)
  adopts valid repairs and retains the last usable configuration during invalid
  edits. When a user file was successfully loaded, an observed invalid edit
  makes new launches, model lists and credential checks use a private retained
  copy while preserving the edited source and project/credential precedence. The owning child or probe keeps the
  copy until it exits. [Provider configuration](../llm-providers.md#providerstoml)
  describes the observation interval, startup fallback and filesystem limits.
- Established remote connections own reconnect loops.
  Host-scoped provider operations do not substitute local credentials for a
  failed remote read. Installed-artifact digest checks and update rollback protect
  working software. Improve recovery ownership without removing those guarantees.

## Coverage and qualification

The map covers the repository's major product responsibilities. Review depth is
recorded here so a subsystem inventory is not mistaken for line-by-line proof of
every branch. A gap is not evidence that the subsystem is correct or broken.

| Map entries | Source paths and behavior reviewed | Further qualification |
| --- | --- | --- |
| S01 Launch and S06 hub | Executable/module wiring, startup state, RPC routing, auth/config loads, host notices and update responses | Whole-hub fault injection and observing unaffected user journeys |
| S02 Browser | Startup/reconnect, creation, transcript paging/projection, mutation recovery, tasks, job log, warnings, launch/setup; settings/navigation sampled through owners | Browser outage journeys, actual IndexedDB lifecycle, keyboard/accessibility, responsive layout and difficult content |
| S03 Native | Connection lifecycle, durable draft/outbox, read/page/Find, rejection actions, model gate, task sheets, warning projection; Board/Projects recovery controls | iOS/Android lifecycle and storage on devices, media retention, touch/accessibility, long-content scroll and complete settings parity |
| S05 AppWire/shared clients | Request/notification ownership, connection states, mutation authority, history/task reducers, shared warning projection and creation schema | Cross-client end-to-end lost-response, stale-generation and reconnect qualification |
| S07 Hosts | Attach/supervision, deployment compatibility, scoped config, teardown journals, quarantine and bootstrap | Real SSH interruptions, OS/architecture combinations and exact client notice severity |
| S08 Daemons and S09 sessions/goals | Restore/admission, persistence failure, turn release, goal failure/progress/wake, pending asks and compaction | Crash/restart schedules, concurrent fault/stress testing and chosen goal recovery semantics |
| S10 History | Authoritative transcript versus derived projection, rebuild/quarantine, reader demand and job-log access | Very large histories, rebuild cost, scroll stability and complete read-model corruption matrix |
| S11 Input queues | Accepted/unknown/failed input, durable native/browser recovery | Cross-process/device durability, accepted-but-unacknowledged outcomes and stop barriers under races |
| S12 Jobs/delegates/watches | Constructor recovery, watch journal/config/delivery, child restore, terminal attention and task snapshots | Missed-tick/cursor policies, long-running monitors and delegate-generation races |
| S13 Workspace/scratch | Scratch kept at each end and removed on archive, shared-scratch ownership and idle-child interaction; host workspace cleanup seams | Full mount/platform topology and every concurrent workspace allocation/cleanup path |
| S14 Tools/sandbox | Dispatch breaker, argument repair, file/shell scope, read-only symlink handling and escalation lifetime | Native sandbox backend matrix, race-resistant traversal and real multi-repository workflows |
| S15 Providers/credentials | Snapshot lifetime, API-key repair, OAuth process coordination, save failure and malformed configuration | Scripted subprocess rotation and live provider-specific API/authentication behavior |
| S16 Model catalog | Directory-scoped cache, warmup, stale refresh and client loading gates | Cold project latency and project overrides with slow/live catalog sources |
| S17 Plugins and S18 skills/hooks | Fail-soft loading, interrupted store recovery, auto-upgrade isolation, source revision recovery, hook deny/error distinction | Every marketplace/schema form and extension-specific runtime; no claim that all extensions recover |
| S19 MCP | Initial discovery, round-boundary retry of a failed first connect, registered-tool reconnect, sibling isolation and recovery presentation | Real transport/server-schema changes, and cancellation during a stalled handshake on a real server |
| S20 Install/update | Single executable, archive/build resolution, remote bootstrap, installed-file versus running-process state | Real install/restart/rollback on each supported platform |
| S21 Diagnostics | Read-only doctor construction, source evidence and operative repair instructions | A complete authorized diagnosis-to-repair journey and diagnostic presentation |
| S22 Shared foundations and S23 development | Workspace/module inventory, process/identity primitives and owning callers, documented gates and meaningful existing tests | Full lint/vet/test, race/fuzz/stress suites and generated/platform qualification when implementing changes |

Existing deterministic tests cover selected failure contracts and recovery
controls; no live account, provider, SSH, install, UI or device failure is implied
by that evidence. Agreed product outcomes remain open gaps until their acceptance
scenarios are exercised for an implemented change. Unresolved proposals and
deferred cases retain their separate decision status.

## Maintaining the punchlist

Keep one case per meaningful product decision, with the trigger, current owner,
existing recovery, evidence, proposed direction and acceptance scenario together.
Merge duplicate symptoms when they share a cause; keep different owners distinct
when their recovery choices differ. Recheck source links and named symbols as
code moves. Do not infer a current defect from a historical design document or a
search hit containing "fail closed".

Record a decision only after discussion. When a case is implemented and verified,
move its lasting behavior into the owning guide and remove the resolved case and
index row. Preserve other IDs; Git retains the history. Keep this an open product
queue, not a dated audit log or a second implementation plan.
