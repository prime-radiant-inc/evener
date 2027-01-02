# End a delegate watch with the run it observes

**Approved.** A watch on a delegate follows one run. When that run ends, stop matching events, preserve any delivery already owed, and tell the receiver if the watch never sent a frame. A later run needs a new watch. The delegate's result and the watch's end are separate events.

## What the receiver sees

A parent watches a child for a particular tool call. If the child sends a matching frame, the parent gets that frame and the child's usual result. If the child finishes without sending one, the parent gets the usual result and **one watch-end notice** identifying the watch, delegate and run. For example: “Watch ended: this delegate run finished without sending a watch frame. Register a new watch to follow another run.” Use the existing watch channel and original receiver. Never report that a job was cancelled or expired.

| At the end of this watch generation | Action |
| --- | --- |
| A normal frame was delivered, or a frame is durably pending (including a final or coalesced update) | Preserve the pending work and end quietly. |
| No such frame, and the run succeeded, failed, or finished without a reply | Queue one durable end notice, then end. A packetless finish stays packetless. |
| The source alone was explicitly stopped | Stop matching immediately. After stop completes, apply the same rule for the unaffected receiver, naming the stop. |
| Stop covers the receiver | Respect stop's discard decision. Never wake a stopped subtree to announce cleanup. |
| A clear, replacement, or other teardown already ended this registration | That disposition stands. Do not synthesize a second end. |
| Recovery finds a historical registration that never promised an end notice | Close silently on proof the run ended. Preserve any real delivery still owed. |

A trigger may have matched but been filtered, throttled or suppressed. Report the absence of a frame, not an assertion about every event. An end notice is not a match, a callback, or an extra terminal result. Preserve the ordinary owner packet, observer routing, provenance and delivery limits. A recovered failure such as `runtime_lost` ends a bound run under these same rules. Only unbound watches retain their separate restart policy.

## Why run finish owns this

The [job-control contract](../../internals/job-control.md) binds a stable delegate watch to a single generation. [Source resolution and delivery checks](../../../agent/delegate_tree_watch.go) reject stale leases. They never remove the [source registration](../../../agent/watch_registry.go). [Shell expiry](../../../agent/watch_expiry.go) runs for concrete jobs, while [delegate finish](../../../agent/delegate_tree_finish.go) closes a run without expiring its watches. The source manager can go away with the registration still on disk. On a later run, [manager restore](../../../agent/jobs.go) can mistake it for a lost runtime and enqueue an undeliverable old-generation notice ([stale lease retries](https://github.com/prime-radiant-inc/evener/issues/10558)).

[Retirement](../../../agent/internal/retirement/evidence.go) can ignore spent registrations on released children ([retirement fix](https://github.com/prime-radiant-inc/evener/pull/10514)). It cannot order a last frame, decide whom to notify, or remove the watch. Waiting for restore misses children that never run again. A timeout risks ending a valid watch on a quiet run. Use the durable run boundary, with repair for interrupted cleanup. No sweeper, daemon restart, or compression change.

## Scope and identity

Select [stable registrations on the source manager](../../../agent/session_tools_job_watch.go) with `StableReceiver` and an exact `(SourceDelegateID, SourceDelegateGeneration)` binding. This includes watching `parent` when the parent is itself a delegate. A parent at the root has no source lease. Leave root, local session, timer, hub, shell and other unbound watches alone. The stored target alone cannot distinguish these cases.

Within that run, match the original source journal, `WatchID`, watch `Generation` and receiver identity. Watch generation identifies a registration; delegate generation identifies a run. Preserve both, including on retries. Never substitute the latest lease, a new receiver or a registration sharing the same public target. Keep the [two watch states](../../product/lifecycles.md): armed or ended. An ended watch can still owe a delivery.

## Live finish

```mermaid
flowchart TD
    A[Seal this run against new mutations] --> B[Drain admitted producers and persist any final frame]
    B --> C[Commit run outcome and any ordinary terminal packet]
    C --> D{Watch owes an end notice?}
    D -->|Yes| E[Persist one pending watch-end delivery]
    D -->|No| F[Persist clear for this registration]
    E --> F
    F --> G[Hand pending sends to delivery and release the run]
    G --> H[Publish any end notice after the result to that receiver]
```

### Who wins a race with finish?

Resolution is a lookup. Under the controller lock, admit [install, replacement](../../../agent/watch_config.go) and [clear by ID](../../../agent/watch_clear.go) against the open exact run and unfenced endpoints. Include fallback lookup and any unlocked detached teardown. Finish seals admission under that same lock. A mutation admitted first completes or aborts before finish reads the journal. A losing install cannot write. A losing clear rechecks the exact registration after finish and does nothing if it ended. Never apply it to a successor.

Count [matching producers](../../../agent/watch_fire.go) from selection through persistence, including delayed final `communicate` work. Drain admitted producers before committing finish, outside the tree and manager locks. The producer initiating finish must hand off its own final frame first. Never wait for itself or receiver consumption. A failed attempt unseals a still-open run; stale or suppressed finishes end nothing.

Start cleanup when the controller commits the end of the exact bound run. Cover `FinishGeneration`, `FinishNoAction`, prepared results, exhaustion, [intent resolution](../../../agent/delegate_tree_finish.go), [start failure](../../../agent/delegate_tree_start.go), [stop](../../../agent/delegate_tree_stop.go) and [restore](../../../agent/delegate_tree_restore.go), including missing inputs and runtime loss.

The ACP child driver has no source job manager for a bound watch. Verify that [ACP completion](../../../agent/acpdelegate/controller.go) and [fencing](../../../agent/acpdelegate/fence.go) leave watches alone. Neither needs a cleanup hook.

Capture the source owner and lease before `generationFinishedPlansLocked` releases the generation. Run cleanup outside the tree lock. Keep a controller reservation for the closing run through durable handoff, even if its runtime detaches. A successor cannot overtake this handoff. A cold source uses the same journal rules as a resident one.

### Decide and persist once

Use one owner of the source's [watch persistence lock](../../../agent/watch_send_rail.go) from the final identity check through durable clear and handoff. Share the locked enqueue steps; calling `persistPendingWatchSend` while already holding its non-reentrant lock would deadlock. Keep the registration available to those steps until clear commits.

Extend [jobstore's `watchSendFold.apply`](../../../agent/internal/jobstore/fold.go), which both batch and incremental replay use. For the exact registration, retain only two facts beyond the existing cursors:

1. **Ordinary frame delivered.** A drop, eviction or `EndNotice` does not count.
2. **End notice issued.** An accepted pending or settled `EndNotice` uses the only notice slot, even if later dropped. A pending append the fold ignored uses none.

A watch is silent only if it delivered no ordinary frame and owes none. Check `record.Pending` for an exact ordinary head, including a coalesced update. The high-water mark is the largest `UpdateSeq` in `record.Pending` or `settled` across all keys for this watch ID and generation, including aliases, drops and evictions. Zero is a valid cursor. Changing the delivery ID never resets it.

Only a promised, silent watch with no issued notice gets a new send. This makes the ordinary and end sends mutually exclusive: never coalesce a notice over a pending frame. Follow [shell repair's pending-before-clear order](../../../agent/internal/supervision/delegatetree/repair.go), but allocate **above** the high-water mark instead of assuming sequence one. Reserve `BeginWatchEnqueue` with terminal-source authority for the closed, still-current run. Persist `EventWatchSendPending` with `EndNotice`, original identities, reason, provenance, content and exact cursor. Verify the fold accepts that head before clearing. A rejected or uncertain enqueue requires a reread, never a blind clear.

Persist `EventWatchCleared` for only that registration with `auto_removed_terminal`. Detach after clear, promote the enqueue receipt and hand outstanding sends to normal delivery. Finish never writes a receiver transcript. [Manager close and quiescence](../../../agent/jobs.go), later installs, replacement and manual clear must all preserve detached run-end obligations, including ordinary frames. Keep a drain owner until settlement or a recoverable transfer to another owner. Releasing a run and deleting its pending work are separate decisions.

### Deliver in order, including after a restart

The [ordinary result](../../../agent/delegate_delivery.go) can wait in memory while its parent is busy. Scheduling it first does not order the receiver's transcript. Gate **publication** of an end notice, not its source persistence or clear, on the durable disposition of the same run's ordinary packet to that receiver. Read the predecessor from the delegate journal. On packet acknowledgement, dismissal or replay, reconsider the pending notice. Check on handoff too, so an earlier acknowledgement cannot be missed. Do not hold a delivery receipt while waiting. Packetless finishes, inline results with no queued packet and packets routed elsewhere create no dependency. Never wait for a model turn.

Separate new enqueue authority from delivery of an existing head. For both normal frames and notices, live drain, lost receipt, reload and cold repair must all be able to acquire a stop-fenced delivery receipt after closure or generation advance. Require the original journal, source run, receiver session and delegate, watch generation, delivery ID and update sequence. Reserve under the controller, refold that exact head under the receipt, then use normal idempotent delivery and settlement. An older acknowledgement cannot erase a newer update. A cached receipt alone never authorizes a stale write.

[Stop](../../subagent-management/11-delegate-resource-model.md) fences both endpoints. Account for admitted mutations and publishing work alongside enqueue and delivery receipts. Drain them before cleanup. Never wait for stop inside a receipt. If only the source stops, preserve pending sends to unaffected receivers and leave any unfinished registration on disk. Reconcile after durable stop completion, before admitting a successor. If the receiver is covered, settle its sends and clear its registrations silently before lifting the fence, even if the source still runs. Honor discarded attention on replay. A timeout leaves recovery responsible for unfinished stop work.

## Recovery and upgrades

The delegate outcome and source jobs journal commit separately. Even a [jobs batch](../../../agent/internal/jobstore/store.go) can leave a prefix. Record one optional `NotifyOnRunEnd` bit as [registration event metadata](../../../agent/internal/jobstore/record.go), outside the [hashed watch configuration](../../../agent/internal/supervision/watch/identity.go). Set it for new bound registrations and preserve it in the fold. An equal re-registration retains the original promise; a new watch generation gets its own. Absence means no retrospective notice. No migration, time cutoff or new watch state is needed.

The root that owns the shared controller runs [bootstrap](../../../agent/delegate_bootstrap.go) once. Inherited children use that result. Use the resident source writer or acquire exclusive ownership of a cold journal and refold. Never open a competing writer or start a model run to inspect a watch.

1. Before [early stable repair](../../../agent/internal/supervision/watch/recovery.go) can append attention, classify old restart notices, check stop fences and apply the same packet ordering as live drain. Repair existing acknowledgements and eligible deliveries. Leave blocked heads pending.
2. Reconcile delegate outcomes and stops, including runs closed by recovery. Inspect registration-only journals too. Apply the table below. Exclude bound registrations from generic `runtime_lost` clearing and restart notices. On same-process source reload, run the same check before generic cleanup or new-run admission.
3. After ordinary packet replay, drain eligible existing and newly created heads, including cold sources that may never run again. Use the same packet-completion wakeup as live delivery for any deferred head. Preserve normal attention recovery.

| Durable evidence on reread | Recovery |
| --- | --- |
| The bound run is still open, or closure cannot be proved | Do not infer termination from missing residency. Let real interruption handling decide; retry unreadable evidence. |
| Proven closed or superseded; registration still armed | Apply the receiver rules. If a successor already exists, authorize a missing promised enqueue only on proof of that exact finish and still-armed promise, under the same stop fence. Never borrow the successor's lease. |
| End notice persisted, clear missing | Reuse the original pending or settled identity. Append only the missing clear. |
| Clear persisted, send pending | Recover the exact pending update under the replay rule below. Leave the watch ended. |
| Send already settled | Do not recreate it, including after an explicit drop. |

Before live or cold replay, classify an **obsolete restart notice** only if the journal proves all three facts: the send is an `EndNotice`, the historical registration for that watch generation was cleared with `EndReason=runtime_lost`, and the source advanced. Never infer this from message text or `stale_delegate_lease` alone. Matches and promised run-end notices never qualify.

For every eligible pending head, check the receiver's stable attention ID and content. If the exact attention is durable, restore any attention still owed before acknowledging that update. Retry uncertain reads and temporary receiver failures. Only when absence is certain do the paths differ: record a terminal drop and diagnostic for an obsolete notice's exact cursor, or deliver any other head once under the stop and packet ordering rules.

On a failed or uncertain append, refold before retrying. Keep ownership and retirement evidence for unfinished work until it transfers durably. Retry source cleanup independently of the already committed delegate outcome. Do not replay the finish or duplicate the parent result. Pending deliveries and work in flight still block retirement; spent registrations alone do not.

## Proof required before shipping

Update the job-control lifetime and `auto_removed_terminal` descriptions with the implementation. Use real journals, controller transitions and receiver attention. Assert identities, ordering and counts, not prose. Exercise the public watch path and deterministic interleavings, including under the race detector.

- Success, failure, quiet no-action and explicit stop, with and without a match. Check one ordinary outcome where applicable, no packet for no-action, no duplicate observer callback, and exactly the expected watch attention. Include a suppressed trigger.
- Drop or evict a frame, interrupt before clear, then finish. The promised notice folds above the settled cursor. A pending or settled notice never produces another. An equal reinstall preserves the promise and config hash.
- Delay a final match, coalesce an update and acknowledge the older cursor late. The pending head survives clear, manager close, lost receipts and immediate same-key registration on the next run. No old event fires the new watch.
- Hold a busy parent's result, finish a silent watch and inspect actual transcript order before and after a crash. Check the inverse race where packet acknowledgement precedes handoff, and a packet routed to someone else.
- Pause between lookup and install, during replacement, and before and after the finish commit. Race clear and stop at each receipt boundary. Exercise source-only, receiver-only and subtree stop; no deadlock, leak, or wake after discard.
- Cut after the run outcome, pending append, clear, receiver sync and source acknowledgement. Restart twice at each cut. Include append errors and uncertain success, same-process reload, an inherited controller, bootstrap-closed runs and registration-only journals. Check exactly one delivery or an explicit settled disposition.
- Recreate the historical shape: twelve closed-run watches, seven previously fired, five silent, zero pending. All end without waking anyone. Separately recover old pending matches and settle a stale restart notice after generation advance. No retry loop or false retirement blocker.
- Keep a current running source and unrelated registrations live. Cover a nested parent source and an unbound root parent, bound runtime loss versus ordinary restart, start failure, ACP without a binding, shell expiry, manual clear and retirement with a real pending send.
