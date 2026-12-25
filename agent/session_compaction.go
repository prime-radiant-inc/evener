package agent

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// compactionTrigger is the PreCompact/PostCompact matcher value (Claude's
// vocabulary): "manual" means the user ran /compact; everything else is "auto".
// It is threaded as a parameter, never a context value: a nested or retried
// fold must not inherit a trigger its own caller never passed.
type compactionTrigger string

const (
	// triggerManual is the /compact path (Session.Compact).
	triggerManual compactionTrigger = "manual"
	// triggerAuto is every other fold publisher: request-time ManageContext,
	// compact_context, and model-recovery ForceCompact.
	triggerAuto compactionTrigger = "auto"
)

// Compact forces context compaction regardless of current pressure.
// Runs all compaction layers (checkpoint and LLM summarization). Safe to call while idle.
func (s *Session) Compact(ctx context.Context) error {
	release, admissionErr := s.beginRetirementMutation("turn")
	if admissionErr != nil {
		return admissionErr
	}
	defer release()
	if err := s.compactionRefusal(); err != nil {
		return err
	}
	return s.compact(ctx)
}

// compactionRefusal is why the session cannot compact on request now, or nil.
func (s *Session) compactionRefusal() error {
	// Refused while a question is pending (spec §5.3): summarizing away the
	// transcript tail the pending question lives in would compact out from
	// under the user's reply. Returning before any history read/mutation
	// leaves the history and the pending question untouched — the reply or
	// Clear are the only ways forward (protecting the pending-ask tail through
	// compaction instead of refusing outright is the fast-follow). Check for
	// pending asks directly, including while the session is processing.
	if s.askPendingCount() > 0 {
		return errors.New("a question is pending; reply or clear first")
	}
	if s.contextMgr == nil {
		return errors.New("context manager not initialized")
	}
	return nil
}

// compact is Compact past its admission. The caller holds a retirement lease.
func (s *Session) compact(ctx context.Context) error {
	// Attribute the summarizer's LLM side calls to this session in the
	// per-session API log (the per-attempt context only covers turn model calls).
	ctx = llm.WithAPILogContext(ctx, s.id)
	// /compact is server-exposed while a thread is active, and the
	// askPendingCount() guard above does not check for an active round loop —
	// so this can race another ForceCompact/ManageContext publisher
	// (applyPendingForceCompact, the content-filter retry, or the round
	// loop's own ManageContext) — and any other non-append history mutation
	// that bumps historyRevision (orphan repair, attention replacement) can
	// win the publication race just the same. foldWithForceCompact retries
	// once against the current history on conflict; report the general
	// conflict to the caller rather than silently no-op'ing if both attempts
	// lose. An explicit /compact captures no compaction operation: it must
	// never adopt a pending intent its caller did not request through.
	// A transcript that has stopped accepting records is the other
	// refusal, and it is reported as itself: telling the operator to try again
	// would send them back to a fold that can only fail the same way.
	if ok, refusal := s.foldWithForceCompact(ctx, "", nil, triggerManual, false); !ok {
		if refusal != nil {
			return refusal
		}
		return errors.New("a concurrent history change won the publication race; try again")
	}

	s.maybeAutoSave()
	return nil
}

// publishFoldedHistory publishes a fold's result, merging in any turns
// appended to s.history since the caller's snapshot — ordinary session
// activity (a tool result, a steering turn) only ever appends, so anything
// past snapLen is safe to carry forward onto the fold's result, exactly as
// prepareModelRequestWithError's ManageContext merge-back always has.
//
// It refuses to publish if a COMPETING fold already published since the
// snapshot: overwriting that fold's result would silently discard its work
// (a plain length check cannot see this: a competing fold can leave
// s.history the same length or even longer while still replacing its
// content). s.historyRevision — bumped by every successful publish here AND
// by every other non-append history mutation
// (orphaned-tool-result repair, attention-turn replace/remove, via
// bumpHistoryRevisionLocked), never by an ordinary append — is the signal:
// unchanged means neither a competing fold nor any such mutation landed, so
// the length-based merge is sound; changed means one did, and this reports
// the conflict instead of publishing.
//
// snapLen/snapRevision are s.history's length and s.historyRevision, both
// captured under s.mu at the snapshot the caller's (now-completed, unlocked)
// fold was based on. folded is the fold's own result. Returns the actually
// published history and ok=true on success (s.history and s.historyRevision
// are updated); ok=false on conflict (s.history is left untouched, folded is
// discarded) — the caller decides whether to retry the fold against the
// now-current history, or abort.
//
// The merged-in turns are, by definition, appended after everything the fold
// measured, so they never move where an earlier turn lands — a caller
// computing the paired boundary shrink's arguments from the fold's own
// pre/post lengths (not the published result's) needn't adjust for them.
//
// Callers must hold s.mu across this call and, on success, whatever baseline
// correction follows, so the publish and correction stay atomic relative to
// a competing fold's own publish+correction pair.
func (s *Session) publishFoldedHistory(snapLen, snapRevision int, folded []schema.Turn) (published []schema.Turn, ok bool) {
	if s.historyRevision != snapRevision {
		return nil, false
	}
	if len(s.history) > snapLen {
		folded = append(folded, s.history[snapLen:]...)
	}
	s.history = folded
	s.bumpHistoryRevisionLocked()
	// The prior read results are no longer in the model's context, so repeat
	// reads after this fold are fresh reads. s.readFiles is deliberately kept:
	// the read-before-write guard is about the session, not its context window.
	s.clearPriorReads()
	return folded, true
}

// bumpHistoryRevisionLocked marks s.history as having changed in a way a
// concurrent fold's revision check must see: any mutation other than a pure
// append at the current end, which publishFoldedHistory's merge-back already
// tolerates safely (an appended turn can never be part of the prefix a fold
// snapshotted). Call this after replacing or removing an existing entry —
// orphaned-tool-result repair (which can splice a synthetic turn into the
// middle of history, not just the end) and attention-turn retain/remove (an
// in-place replacement or a deletion) are the two non-append mutation
// families in this codebase today. Without this, a fold snapshotted before
// such a change sees an unchanged revision, its equality check in
// publishFoldedHistory passes, and its publish either overwrites a same-length
// replacement or resurrects a deletion. Callers must hold s.mu.
func (s *Session) bumpHistoryRevisionLocked() {
	s.historyRevision++
}

// publishFoldTransaction commits one completed fold attempt atomically. The
// fold itself (the LLM calls, the layer work) stays optimistic and unlocked;
// only publication and commit serialize, in three nested phases:
//
//   - attentionMu — the transcript door every writeTranscript goes through —
//     is held across the publish decision AND the fold's own transcript
//     entries. A turn recorded concurrently (recordTurn: history append,
//     then transcript write) either completes entirely before this publish
//     (its entry precedes the fold's markers, and the fold's snapshot or
//     merge-back accounts for the turn itself) or has its transcript write
//     queue behind this transaction, sequencing its entry after the markers
//     — the order ResumeHistory needs, since it anchors on the LAST
//     compaction marker and discards every entry before it. A competing
//     fold's own transaction queues the same way, so compaction markers
//     always land in publish order. The transcript-commit phase also
//     re-appends the PERSISTED forms of the pairs recorded DURING the fold
//     (their original entries are already pre-marker) after the markers, so
//     they stay resume-visible too; the forms come from the session's pair
//     log — see the rewrite-set comment in the body — never from the live
//     turns.
//   - s.mu is nested inside (the codebase-wide attentionMu → s.mu order
//     writeTranscript itself established; no s.mu-holding caller can reach
//     attentionMu, since writeTranscript's internal s.mu use would already
//     self-deadlock such a caller) and held only for the memory-state
//     pieces: the revision check + history swap (publishFoldedHistory), the
//     caller's baseline correction, and the pinned-note claim — never
//     across file I/O.
//   - Everything else (events, session naming, hook user messages, the
//     nudge latch) runs after both locks release, via commit.flush: those
//     effects re-enter emit/steering/transcript machinery that itself takes
//     these locks, and none of them need the ordering guarantee. The lone
//     deliberate exception is appendEnvironmentContext's EventEnvironment,
//     which publishes under attentionMu. The door makes it one publication:
//     the entry is in history before the event exists, so no reader observes
//     the event ahead of the entry that explains it, and no fold commits
//     its markers between those two steps. The bridge samples the thread
//     envelope's context when it handles the event, so that refresh is a
//     trigger, not a snapshot the door ordered. It is one emit of known
//     content; this flush is unbounded work (naming, hook user messages) that
//     re-enters these very locks, so it stays out here.
//
// onPublishLocked, when non-nil, runs under s.mu immediately after a
// successful publish — the publisher's baseline correction, per
// publishFoldedHistory's contract. On conflict NOTHING is committed and
// ok=false; the caller retries against the now-current history or aborts.
//
// refusal names WHICH of the two ok=false outcomes happened. A publication
// race leaves it nil — that is the retryable one. A poisoned transcript sets
// it to ErrWriterPoisoned, which no retry can clear: the writer refuses every
// append for the rest of the session, so a caller that retries a fold against
// it burns another summarizer call to lose the same way, and a caller that
// reports the loss must not call it a race the operator can win.
//
// A third, distinct outcome keeps ok=true: a staged retained- or rewrite-tail
// copy write that fails mid-commit withholds the fold's compaction markers —
// the transaction takes its own transcript lines back out, so the file holds
// no marker that would discard originals whose replacements never landed
// (#1158). The fold still published in memory, its live effects still flush,
// and the next resume replays the transcript from before the compaction; the
// marker-dependent flush effects (compaction-turn events, naming, the
// reminder steering, PostCompact) stay with the anchor that never landed.
// The published history is reported through onPublishLocked only, which runs
// under s.mu inside the publish's own critical section. The caller must not
// keep the slice: it is s.history's backing array, and
// delegate-attention delivery goroutines overwrite its elements in place under
// s.mu (retainDelegateAttentionTurn's element write,
// removeUnverifiedDelegateAttentionTurn's element shift), so a caller reading
// it unlocked would race those writes with torn multi-word Turn reads. No
// caller needs it: both publish sites act only on ok and the refusal.
func (s *Session) publishFoldTransaction(snapLen, snapRevision, snapAppends int, folded []schema.Turn, commit *foldCommit, onPublishLocked func(published []schema.Turn, restoredAt []int)) (ok bool, refusal error) {
	s.attentionMu.Lock()
	// Fail closed on a transcript that has stopped accepting records, before
	// anything is published rather than after the markers fail to land. This
	// transaction swaps model history, resets the environment tracker and tells
	// every client the context was compacted, and only then writes the entries
	// that make the fold survive a restart; a poisoned writer refuses all of
	// them, so a fold published here is one the session announces, acts on, and
	// loses -- the restart anchors on the last marker that did land and brings
	// the pre-compaction history back. It is the turn loop's own admission rule
	// applied to the other durable write the session makes. Refusing reports the
	// publication lost, which is the answer both callers already handle: a fold
	// that did not publish runs neither commit phase.
	//
	// The read is under the transcript door, so no session append can poison the
	// writer between here and the entries below -- every one of them goes
	// through this lock.
	//
	// A closed writer is refused the same way: its ordinary appends are silent
	// no-ops, so the entries that make the fold survive a restart would not land
	// either, and the fold would be announced and lost exactly as it is under
	// poison. Both facts come from the one helper so the gate cannot know fewer
	// than the claims do.
	if refusal := s.refuseOnUnhealthyTranscript(s.attachedTranscript()); refusal != nil {
		s.attentionMu.Unlock()
		return false, refusal
	}
	// Results the disk refused belong before the markers, and the rewrite tail
	// below names their pair by its entry.
	if err := s.recordOwedResultsLocked(); err != nil {
		s.attentionMu.Unlock()
		return false, fmt.Errorf("record results the disk refused: %w", err)
	}
	var pendingAskTail, retainedTail []schema.Turn
	// The pair tail this fold's rewrite carries past its markers: refs, never
	// forms. attentionMu is held throughout the transaction, so the log can
	// neither gain nor prune entries between this slice and the commit. The
	// start clamp bounds both ends as invariant armor, not an expected path:
	// the floor keeps a negative index from panicking the slice should the
	// base invariant ever break, and the ceiling keeps a shrunk log from
	// doing the same to a stale snapshot's start.
	s.mu.Lock()
	pairTailStart := max(0, min(snapAppends-s.persistedPairLogBase, len(s.persistedPairLog)))
	pairTail := s.persistedPairLog[pairTailStart:]
	s.mu.Unlock()
	var entries []transcript.Entry
	if commit.stagedCompactionCount() > 0 && s.stateDir != "" {
		// One immutable read under the transcript door serves every selector:
		// the retained and pending-ask tails, and — below, when the fold's own
		// markers land — the recorded pair forms the rewrite re-appends. Every
		// checkpoint or summary turn is staged after a compaction event
		// (contextmgr.Compact emits before it calls back), so any fold that can
		// land a marker has already met this condition and read its forms;
		// a request-round fold that staged nothing moves no marker, so the
		// pairs' own entries are already on the surviving side of resume and
		// no read happens.
		_, readEntries, _, err := readTranscript(context.Background(), transcriptPath(s.stateDir, s.id), s.stateDir)
		if err != nil {
			s.attentionMu.Unlock()
			return false, fmt.Errorf("read retained compaction tail: %w", err)
		}
		entries = readEntries
		// Every recorded pair this fold can re-append must be present in the
		// snapshot, checked before any publication happens: a missing ordinal
		// means the transcript lost an entry its own write reported, the damage
		// class refuseOnUnhealthyTranscript gates, and the rewrite cannot
		// proceed without the forms.
		for _, ref := range pairTail {
			if ref.recorded && ref.ordinal >= uint64(len(entries)) {
				s.attentionMu.Unlock()
				return false, fmt.Errorf("transcript is missing pair entry %d for the fold rewrite tail", ref.ordinal)
			}
		}
		retainedTail = retainedFoldReplayTail(entries, folded)
		if ids := s.pendingAskTurnIDs(); len(ids) > 0 {
			pendingAskTail, err = pendingAskReplayTail(entries, ids)
		}
		if err != nil {
			s.attentionMu.Unlock()
			s.emit(bareWarningDataFromError("preserve pending ask during compaction", err))
			return false, err
		}
	}
	// A fold may summarize away the turn behind a pending attention item.
	// Attention turns are not folded content: the item stays pending until a
	// turn presents it, and a turn that cannot see it would never consume it.
	// Only a fold that dropped an attention turn reads the transcript, which
	// is the authority, under the door, for which items are pending. When that
	// read fails the pending set is unknown, so every attention turn the
	// history held stays: a resolved one is only extra history.
	//
	// Pending is the whole contract here. A generation's trigger is resolved
	// as consumed when the generation is accepted, before its first request
	// presents it, so a fold in that one request can still drop an older
	// trigger (#4300).
	var keptAttention []schema.Turn
	s.mu.Lock()
	heldAttention := attentionTurns(s.history)
	s.mu.Unlock()
	if len(attentionTurns(folded)) < len(heldAttention) {
		var err error
		if keptAttention, err = s.pendingAttentionTurnsLocked(); err != nil {
			keptAttention = heldAttention
		}
	}
	s.mu.Lock()
	previousEnvironmentIDs := environmentTurnIDs(s.history)
	voiceBefore := latestVoicePresentationTurn(s.history)
	conversationBefore := s.conversationInputsLocked(s.history[:min(snapLen, len(s.history))])
	published, publishedOK := s.publishFoldedHistory(snapLen, snapRevision, folded)
	if !publishedOK {
		s.mu.Unlock()
		s.attentionMu.Unlock()
		return false, nil
	}
	if commit.prepareConversationLocked != nil {
		commit.prepareConversationLocked(conversationBefore, published)
	}
	if commit.prepareVoicePresentationLocked != nil {
		commit.prepareVoicePresentationLocked(voiceBefore, published)
	}
	// The appended turns may reallocate, so the history takes the new slice.
	published, restoredAt := s.restoreUncoveredAttentionLocked(published, keptAttention)
	s.history = published
	// The merge-back rewrite set: every append/write pair since this fold's
	// snapshot (snapAppends), identified by its pair-log ref — never the live
	// history turns, whose tool results deliberately retain private API-log
	// evidence that the persisted projection replaces with a re-read
	// placeholder, and whose delegate delivery commits live only on the
	// persisted form. Recorded pairs' forms are re-read from the transcript
	// by their entry ordinals; a pair whose write recorded nothing (a nil
	// writer, a turn held until the transcript attaches, or a placement with
	// nothing to place) keeps its sole copy in the ref. The pairs' original
	// entries sit BEFORE the compaction markers this transaction is about
	// to write — where
	// ResumeHistory's last-marker anchor would silently drop them on
	// restart — so the transcript-commit phase below re-appends these forms
	// after the markers. Attention-retained turns and repair synthetics
	// never enter the log (they have no session-transcript pair: the
	// attention re-fold and ResumeHistory's own repair own their restart
	// stories), so the rewrite cannot manufacture entries for attention-owned
	// turns — and a turn the attention machinery deletes between publish and
	// rewrite cannot be resurrected. The log is pruned wholesale: a competing
	// fold still in flight must re-snapshot to publish after this
	// one (its revision check fails otherwise), so no older snapshot can
	// need the pruned entries — and snapAppends >= persistedPairLogBase
	// for the same reason, since only publications advance the base. A pair
	// whose write failed cleanly is emptied to a tombstone ref
	// (clearLastPairPersistedLocked) precisely so these positions stay stable across a snapshot taken
	// mid-write: the ref keeps its slot, so a pair recorded after the failed
	// one cannot shift into the dropped position. The start clamp
	// bounds both ends as invariant armor, not an expected path: the floor
	// keeps a negative index from panicking the slice should the base
	// invariant ever break, and the ceiling keeps a shrunk log from doing
	// the same to a stale snapshot's start.
	// OriginalOrdinal identifies a record, not its place in published history:
	// a concurrent input can be written before the note it follows live.
	// Keep concurrent pairs after staged steering, even when pending-ask
	// custody also selected them from the transcript.
	concurrentOrdinals := make(map[uint64]bool)
	for _, ref := range pairTail {
		if ref.recorded {
			concurrentOrdinals[ref.ordinal] = true
		}
	}
	retainedTail = mergeFoldReplayTail(retainedTail, pendingAskTail, concurrentOrdinals)
	pendingByOrdinal := make(map[uint64]schema.Turn, len(pendingAskTail))
	for _, turn := range pendingAskTail {
		pendingByOrdinal[*turn.OriginalOrdinal] = turn
	}
	// The rewrite resolves each pair's form only when the fold's own markers
	// land, in the transcript-commit phase below — the pairTail slice keeps
	// the refs past the prune, because only the log's header is dropped.
	s.persistedPairLogBase += len(s.persistedPairLog)
	s.persistedPairLog = nil
	if onPublishLocked != nil {
		onPublishLocked(published, restoredAt)
	}
	commit.resetEnvContextTrackerLocked(environmentTurnsRemoved(previousEnvironmentIDs, published))
	commit.claimNoteLocked()
	commit.publishedRevision = s.historyRevision
	// The compaction-operation claim runs in the same s.mu critical section
	// as the history swap: actualCompaction comes from the staged
	// EventContextCompaction payloads (never from the successful publication
	// itself), and the claim is generation-matched against the operation this
	// fold's requesting caller captured — so an unchanged publication, a
	// losing fold, or a fold with no captured operation claims nothing.
	commit.actualCompaction = commit.stagedCompactionCount() > 0
	// A count recorded before a fold that rewrote history covers a prefix that no
	// longer exists, so drop it in this same lock hold. A request-time fold that
	// found nothing to fold never reaches this transaction (the request path
	// publishes only a rewrite), so the resident history keeps its stubs between
	// requests, no publication advances historyRevision, and the prefix the
	// provider measured is still the one resident — by construction, not by this
	// branch keeping a count it would otherwise drop.
	if commit.actualCompaction {
		s.prunePendingToolPreviewsLocked()
		if s.contextMgr != nil {
			s.contextMgr.ResetAfterCompaction()
		}
	}
	commit.claimCompactionLocked()
	// Publication-order marker for last-write-wins effect suppression, set
	// HERE — at publish, not at flush: an older fold whose deferred flush
	// runs after this publish must find it and stay silent, even before
	// this fold's own flush has run. Publications stamp strictly increasing
	// revisions, so plain assignment is monotone.
	s.newestPublishedFoldRevision = commit.publishedRevision
	// What the transaction's own records will advance in memory: the pair
	// log's last-write slot, the latest USER_INPUT entry index, and the
	// conversation frontier the marker's record adopts — the frontier id and
	// the covered inputs, whose durable carrier is the marker line itself, so
	// a withheld marker rolls them back for later records to build on (the
	// node's own fate is the withhold branch's, below).
	lastRecordedBeforeCommit := s.lastRecorded
	userInputEntryBeforeCommit := s.userInputEntry
	frontierIDBeforeCommit := s.conversation.frontierID
	inputsBeforeCommit := slices.Clone(s.conversation.inputs)
	s.mu.Unlock()
	if hook := s.cfg.testOnly.beforeFoldTranscriptCommit; hook != nil {
		hook()
	}
	// Where this transaction's transcript records start. A staged tail write
	// that fails below leaves the fold half-applied on disk: the markers are
	// what a resume anchors on to discard every entry before them, and a
	// marker whose replacement copies did not all land would silently drop
	// the turns it folded away (#1158). Every writer on this file sits behind
	// the attentionMu this transaction holds, so the boundary stays valid
	// for the whole commit and the lines written since it are exactly this
	// transaction's own.
	writer := s.attachedTranscript()
	boundary := writer.CaptureCommitBoundary()
	// The capture also holds the file's recorded-entry notifications, and this
	// flag holds the session's per-record published-length handoffs, for the
	// whole commit: nothing the transaction records reaches a consumer until
	// the commit's fate is settled, so no consumer keeps state for entries a
	// retract may take out.
	s.holdTranscriptPublications = true
	var mergedTailWriteErrs []error
	// The staged writer invokes this only after a marker lands and before
	// new steering. Together the phases match the published history:
	// marker, retained snapshot, staged steering, concurrent append pairs.
	// The first failed copy ends the tail: every line this transaction wrote
	// is about to be taken back out with the markers, so writing the rest
	// only adds lines the retract must remove.
	commit.replayRetainedLocked = func() {
		for _, turn := range retainedTail {
			if _, err := s.recordTranscriptLocked(turn, transcript.DoorDurable, transcript.PlaceVerbatim); err != nil {
				mergedTailWriteErrs = append(mergedTailWriteErrs, err)
				commit.stagedTailWriteFailed = true
				return
			}
		}
	}
	markerLanded := commit.commitTranscriptsLocked()
	// The rewrite exists only to carry these pairs PAST a marker this fold
	// landed, because ResumeHistory anchors on the last one and discards
	// everything before it. A fold that landed no marker moved no anchor — the
	// request path publishes no fold at all when nothing folded — so the pairs'
	// own entries are already on the surviving side and a copy of them is a pure
	// duplicate: written anyway, an earlier fold's marker would make the
	// anchored read return the pair twice. A staged write that already failed
	// means the markers are coming back out, so there is no anchor to carry past
	// either.
	if markerLanded && !commit.stagedTailWriteFailed {
		for _, ref := range pairTail {
			if !ref.recorded && ref.form == nil {
				continue // a tombstone: its write recorded nothing, so nothing re-appends
			}
			var persisted schema.Turn
			if !ref.recorded {
				// The write returned nil yet recorded nothing — a turn held until
				// the transcript attaches, or a placement with nothing to place —
				// so the ref holds the sole surviving copy of the form, re-appended
				// as the in-RAM log always carried it.
				persisted = *ref.form
			} else if original, ok := pendingByOrdinal[ref.ordinal]; ok {
				persisted = original
			} else {
				// The read phase validated every recorded ref's ordinal against
				// the transcript snapshot, and attentionMu keeps the transcript
				// closed to pair writes for the transaction's whole span. The
				// placement stamps are stripped so the re-appended copy carries
				// the same identity-less shape the pre-stamp capture the log used
				// to hold produced: a post-marker duplicate must not read as a
				// span member of its original.
				persisted = entries[ref.ordinal].Turn
				persisted.Format = 0
				persisted.TurnID = ""
				persisted.TurnKind = ""
				ordinal := ref.ordinal
				persisted.OriginalOrdinal = &ordinal
			}
			place := transcript.PlaceSession
			if persisted.OriginalOrdinal != nil {
				if _, ok := pendingByOrdinal[*persisted.OriginalOrdinal]; ok {
					place = transcript.PlaceVerbatim
				}
			}
			if _, err := s.recordTranscriptLocked(persisted, transcript.DoorDurable, place); err != nil {
				mergedTailWriteErrs = append(mergedTailWriteErrs, err)
				commit.stagedTailWriteFailed = true
				break
			}
		}
	}
	// The withhold: a staged tail write failed, so the transcript commit is
	// half-applied. Take this transaction's own lines back out — markers,
	// the copies that landed, the steering — so no marker stands to discard
	// originals whose replacements are missing, and the fold either completes
	// fully or leaves the transcript as it was. The in-memory fold still
	// stands: it won publication, its live effects are real, and the next
	// resume replays the transcript from before the compaction rather than
	// losing the folded turns — keep the original readable.
	if len(mergedTailWriteErrs) > 0 {
		removed, retractErr := writer.RetractToBoundary(boundary)
		if removed {
			commit.markerWithheld = true
			s.mu.Lock()
			// The transaction's records are gone, so the bookkeeping they
			// advanced must not remember appends no reader can find: the pair
			// log's last write, the USER_INPUT entry index, and the note the
			// handoff turn was spending — its steering never landed, so the
			// note must stay durably pending for the next cycle, behind the
			// generation guard against a newer note.
			s.lastRecorded = lastRecordedBeforeCommit
			s.userInputEntry = userInputEntryBeforeCommit
			// The conversation frontier the marker's record adopted is the one
			// piece that must partly stay. The frontier ID and the covered
			// inputs go back to their pre-commit values, so no later record
			// chains onto a node whose durable carrier — the marker line — is
			// gone: a reply or fold that named it would go unknown on resume,
			// which replays the pre-compaction transcript where the node never
			// existed. The node itself stays in the chain, marked retracted:
			// the in-memory fold still stands, and its live marker references
			// the node for the folded inputs' coverage. The next node a record
			// actually carries replaces it there and inherits those
			// references (replaceRetractedFrontierLocked).
			s.conversation.frontierID = frontierIDBeforeCommit
			s.conversation.inputs = inputsBeforeCommit
			// A fold that minted no node changed no conversation state, so
			// the standing retracted head stays: the earlier fold's live
			// marker still references it for coverage, and clearing the name
			// would orphan it in the chain — the next node a record carries
			// would extend the same predecessor and fork the chain. A fold
			// that did mint a node already replaced the standing head at its
			// marker's adoption, so the assignment only ever names a node
			// that stands live in the chain.
			if commit.retractedFrontierID != "" {
				s.conversation.retractedFrontierID = commit.retractedFrontierID
			}
			if commit.restoreNoteLocked != nil {
				commit.restoreNoteLocked()
			}
			s.mu.Unlock()
		}
		if retractErr != nil {
			mergedTailWriteErrs = append(mergedTailWriteErrs, retractErr)
		}
	} else {
		// The commit stands: the held recorded-entry notifications fire, in
		// the order their entries were written.
		writer.ReleaseCommitBoundary()
	}
	// Every path ends the publication hold here and publishes the one settled
	// boundary: the published-length handoff is monotone, so a fold that
	// stands publishes its full commit, a withheld one publishes a length the
	// consumer's high-water mark already covers (and never published the
	// vanished intermediate lengths at all), and a failed retract publishes
	// the lines that are still standing.
	s.holdTranscriptPublications = false
	s.publishTranscriptLocked(writer.RecordedLength())
	s.attentionMu.Unlock()
	for _, err := range mergedTailWriteErrs {
		s.emit(events.WarningData{Message: fmt.Sprintf("transcript write failed: %v", err)})
	}
	if commit.markerWithheld {
		s.emit(events.WarningData{Message: "a staged transcript write failed, so this compaction's marker was withheld: the compaction stands in memory, and a restart replays this session's transcript from before it"})
	} else if len(mergedTailWriteErrs) > 0 {
		s.emit(events.WarningData{Message: "a staged transcript write failed and the fold's compaction marker could not be taken back out: a restart replays this session's transcript from the compaction and may lose the folded turns"})
	}
	// The fold's buffered marker/steering writes and its durable merged-tail
	// copies each queue a diagnostic when a whole line landed but did not sync;
	// this is the fold's one owner for surfacing them, outside the door.
	s.surfaceTranscriptWarnings()
	if hook := s.cfg.testOnly.beforeFoldSideEffectsFlush; hook != nil {
		hook()
	}
	commit.flush()
	// After the locks release and the events flush, the winning publication's
	// handoff completes: the claimed operation's delivery finishes, its
	// receipt's phase advances, and the metadata save persists the result.
	s.commitSkillCompactionPublication(commit)
	return true, nil
}

// retainedFoldReplayTail returns persisted forms in the fold's published order.
// Never serialize live tool results: they can contain private evidence absent
// from the durable form. An original ordinal is identity, not chronology.
func retainedFoldReplayTail(entries []transcript.Entry, folded []schema.Turn) []schema.Turn {
	type key struct {
		kind, mutation string
		timestamp      time.Time
	}
	keyOf := func(turn schema.Turn) key {
		// Persisted timestamps have no monotonic reading. Canonicalizing the
		// location and stripping that reading preserves Timestamp.Equal matching.
		return key{string(turn.Kind), turn.ClientMutationID, turn.Timestamp.Round(0).UTC()}
	}
	candidates := make(map[key][]int)
	for i, entry := range entries {
		if entry.Turn.OriginalOrdinal == nil {
			k := keyOf(entry.Turn)
			candidates[k] = append(candidates[k], i)
		}
	}
	used := make(map[uint64]bool)
	// Reserve explicit identities before fallback matching equal timestamps.
	for _, turn := range folded {
		if turn.OriginalOrdinal != nil {
			used[*turn.OriginalOrdinal] = true
		}
	}
	var tail []schema.Turn
	for _, live := range slices.Backward(folded) {
		if live.Kind.TranscriptOnly() || live.Kind.IsCompaction() {
			continue
		}
		ordinal := -1
		if live.OriginalOrdinal != nil {
			if *live.OriginalOrdinal < uint64(len(entries)) {
				ordinal = int(*live.OriginalOrdinal)
			}
		} else {
			k := keyOf(live)
			matches := candidates[k]
			for len(matches) > 0 {
				last := matches[len(matches)-1]
				matches = matches[:len(matches)-1]
				if !used[uint64(last)] {
					ordinal = last
					break
				}
			}
			candidates[k] = matches
		}
		if ordinal >= 0 {
			original := uint64(ordinal)
			used[original] = true
			persisted := entries[ordinal].Turn
			persisted.OriginalOrdinal = &original
			tail = append(tail, persisted)
		}
	}
	slices.Reverse(tail)
	return tail
}

// mergeFoldReplayTail keeps retained records in published order. Pending-only
// custody records go before their next shared retained record, or at the end.
// Concurrent pairs belong after new steering, never in this pre-steering tail.
func mergeFoldReplayTail(retained, pending []schema.Turn, concurrent map[uint64]bool) []schema.Turn {
	shared := make(map[uint64]bool, len(retained))
	for _, turn := range retained {
		shared[*turn.OriginalOrdinal] = true
	}
	before := make(map[uint64][]schema.Turn)
	var extra []schema.Turn
	seen := make(map[uint64]bool)
	for _, turn := range pending {
		id := *turn.OriginalOrdinal
		if concurrent[id] || seen[id] {
			continue
		}
		seen[id] = true
		if shared[id] {
			before[id] = extra
			extra = nil
		} else {
			extra = append(extra, turn)
		}
	}
	var merged []schema.Turn
	seen = make(map[uint64]bool)
	for _, turn := range retained {
		id := *turn.OriginalOrdinal
		if concurrent[id] || seen[id] {
			continue
		}
		seen[id] = true
		merged = append(merged, before[id]...)
		merged = append(merged, turn)
	}
	return append(merged, extra...)
}

// foldWithForceCompact snapshots s.history, runs ForceCompact with the given
// instructions, and publishes the result via publishFoldedHistory — retrying
// once (a fresh snapshot, a fresh fold) if a competing fold wins the publish
// race, since a stale fold result is worthless to re-publish. Every
// ForceCompact caller shares this exact shape: Compact,
// applyPendingForceCompact, and handleModelError's content-filter retry.
//
// captured is the compaction operation this fold's REQUESTING caller captured
// (a round-tail dispatch's pending forced operation); unrelated manual folds
// pass nil and can therefore claim nothing. On success, the winning
// publication claims the captured generation (inside the transaction) and
// applies the paired boundary shrink atomically with the publish (using the
// fold's own pre/post lengths, never the merged-in result — see
// publishFoldedHistory) and returns ok=true. On ok=false, both attempts lost
// the publish race: s.history is whatever the winning competitor left it as,
// and this fold's work — including the shrink it would have applied — is
// entirely discarded; the caller decides what that means for it. A captured
// FORCED operation is then terminally retired (forced_not_published): its own
// fold can never claim it, so leaving it pending would wedge the cycle
// forever. The retirement's terminal loss notice lands alongside any winner's
// handoff. A captured automatic intent (none exists today — the per-request
// fold owns that path) would stay pending for its next actual fold.
//
// refusal carries publishFoldTransaction's reason when ok=false: nil for the
// publication race this retries, and the poisoned-transcript error for the
// refusal it does not retry, since no second fold can make that writer accept
// the markers.
//
// automatic marks a fold the session runs on its own initiative (model
// recovery) rather than one a user or agent requested: an identical
// consecutive summary failure stays suppressed, like the pre-request pass,
// instead of always publishing.
//
// Compaction is an auxiliary provider call made on an UNLEASED turn too, so its
// input obeys THE RULE (see deferUnleasedWatchNotices): a still-pending watch
// row must not ride into a summary any more than into a request, because the
// summary is what later requests expand. Identity, not content, decides.
func (s *Session) foldWithForceCompact(ctx context.Context, instructions string, captured *schema.SkillCompactionOperation, trigger compactionTrigger, automatic bool) (ok bool, refusal error) {
	const maxAttempts = 2
	for range maxAttempts {
		s.mu.Lock()
		histCopy := append([]schema.Turn{}, s.history...)
		snapLen := len(s.history)
		snapRevision := s.historyRevision
		snapAppends := s.persistedPairLogBase + len(s.persistedPairLog)
		s.mu.Unlock()
		// The summarizer reads turn bodies, so a stubbed snapshot is hydrated
		// before it is folded. A damaged transcript refuses the fold rather than
		// summarizing turns whose payloads it could not restore.
		hydrated, hydrateErr := s.decodeCapturedTurns(ctx, histCopy)
		if hydrateErr != nil {
			return false, hydrateErr
		}
		histCopy = hydrated

		// snapLen is NOT recomputed from the filtered slice. It is the
		// PUBLICATION MERGE BOUNDARY: publishFoldedHistory appends
		// s.history[snapLen:] onto the folded result to carry turns that
		// arrived concurrently. Lowering it to the filtered length makes every
		// turn between the two look like a concurrent append, so the fold
		// re-appends history that was already in the snapshot it folded --
		// duplicated ordinary history, in exchange for withholding one notice.
		// The filter applies to what the summarizer SEES; the boundary stays
		// the length of the snapshot that was taken.
		//
		// The drop positions are kept because the turn-history boundary indexes
		// the FILTERED projection this fold uses: a drop strictly before it
		// moves it.
		histCopy, droppedAt := s.dropUnleasedWatchAttentionTurns(ctx, histCopy)
		filteredPreLen := len(histCopy)

		compactionCtx, emitFn, commit, foldInjected := s.stageCompactionEffects(ctx, &histCopy, trigger, instructions)
		commit.captured = captured
		if automatic {
			s.contextMgr.ForceCompactAutomatic(compactionCtx, &histCopy, instructions, emitFn)
		} else {
			s.contextMgr.ForceCompact(compactionCtx, &histCopy, instructions, emitFn)
		}
		if err := ctx.Err(); err != nil && trigger == triggerManual {
			// The summarizer's failure leaves the deterministic checkpoint to
			// publish. A compaction that was ended publishes nothing: the
			// history stays as it was.
			return false, err
		}
		postLen := len(histCopy)
		injected, _ := foldInjected()

		ok, refused := s.publishFoldTransaction(snapLen, snapRevision, snapAppends, histCopy, commit, func(_ []schema.Turn, restoredAt []int) {
			s.turnBoundaries.rebaseAfterFilteredFold(droppedAt, filteredPreLen, postLen, injected, restoredAt)
		})
		if ok {
			return true, nil
		}
		if refused != nil {
			return false, refused
		}
		// Conflict: loop retries against the now-current history. commit is
		// deliberately NOT run — this attempt's side effects must not take
		// effect for a fold that never published.
	}
	if captured != nil && captured.Origin == skillCompactionOriginForced {
		// Retry exhaustion cancels ONLY the forced owner's generation.
		// cancelSkillCompaction is generation-matched, emits the visible
		// terminal loss notice, records the cancelled receipt, and warns on
		// its own if the retirement cannot be persisted.
		_ = s.cancelSkillCompaction(ctx, captured.Generation, skillCompactionCancelForcedNotPublished)
	}
	return false, nil
}

// noteHandoffPrefix frames the agent's note as a message from its pre-compaction
// self when it is injected into the fresh post-compaction context.
const noteHandoffPrefix = "Here's your note to yourself from before compaction:"

func renderNoteHandoff(note string) string {
	return noteHandoffPrefix + "\n" + note
}

type steeringTurnRecord struct {
	turn schema.Turn
	text string
	kind string
}

// preCompactMessage pairs one pre-compact steering message with the
// events.SteeringKind* naming which of runPreCompactHook's three sources
// (plugin PreCompact output, the pinned-note handoff, the goal objective)
// produced it. Without this, every message merged into one batch reads as
// whatever kind the batch's caller hardcodes — a goal objective labeled as a
// plugin hook, for instance — regardless of which source actually built it.
type preCompactMessage struct {
	text string
	kind string
}

// steerCompactionTranscriptReminder queues the post-compaction transcript
// recipe unconditionally, for callers outside a fold publication.
func (s *Session) steerCompactionTranscriptReminder() {
	s.steerCompactionTranscriptReminderForFold(ungatedFoldRevision)
}

// steerCompactionTranscriptReminderForFold queues the recipe for the fold
// published at publishedRevision; the enqueue refuses it if a newer fold
// has published since.
func (s *Session) steerCompactionTranscriptReminderForFold(publishedRevision int) {
	if s.stateDir == "" || s.id == "" {
		return
	}
	// The reminder is a read_transcript call recipe end to end; a session
	// without that tool is told nothing rather than told to call it. A
	// code_mode_only session reads through run_code's tools.read_transcript,
	// so its recipe words the bridge call instead of a plain call the
	// direct interface rejects.
	reader := s.transcriptReader()
	if reader == transcriptReaderAbsent {
		return
	}
	ref := encodeRef("", s.id)
	recipe := "<SYSTEM-REMINDER>If you need the exact transcript of this session before compaction, use the transcript tool instead of reading raw transcript files directly. Default read: read_transcript({\"transcript_ref\": \"" + ref + "\", \"format\": \"markdown\"}). For long sessions, first get a turn map with read_transcript({\"transcript_ref\": \"" + ref + "\", \"format\": \"outline\"}), then read a focused range with read_transcript({\"transcript_ref\": \"" + ref + "\", \"range\": \"A-B\"}).</SYSTEM-REMINDER>"
	if reader == transcriptReaderNested {
		recipe = "<SYSTEM-REMINDER>If you need the exact transcript of this session before compaction, use the transcript reader inside run_code instead of reading raw transcript files directly. Default read: tools.read_transcript({\"transcript_ref\": \"" + ref + "\", \"format\": \"markdown\"}). For long sessions, first get a turn map with tools.read_transcript({\"transcript_ref\": \"" + ref + "\", \"format\": \"outline\"}), then read a focused range with tools.read_transcript({\"transcript_ref\": \"" + ref + "\", \"range\": \"A-B\"}).</SYSTEM-REMINDER>"
	}
	if err := s.steerKindForFold(recipe, events.SteeringKindTranscriptPointer, publishedRevision); err != nil {
		s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("steering admission failed: %v", err)})
	}
}

// foldCommit carries one fold attempt's staged side effects to its
// publisher, split by the lock each phase needs (see publishFoldTransaction
// for the transaction that runs them). claimNoteLocked consumes the pinned
// note the fold captured (generation-checked; a no-op when none was
// captured) and MUST run inside the winning publish's s.mu critical section,
// atomically with the history swap — between a publish and a deferred clear
// the note would stay globally visible, so a concurrent fold could re-inject
// it, and an unconditional clear could erase a newer note pinned mid-fold.
// commitTranscriptsLocked appends the fold's own transcript entries and MUST
// run under the same attentionMu hold that decided the publish; it reports
// whether a CHECKPOINT/SUMMARY marker actually landed, which decides whether
// the tail rewrite has an anchor to carry pairs past. After a marker lands it
// calls replayRetainedLocked before writing new steering, preserving published
// order while concurrent append pairs remain after the steering. flush commits the
// remaining deferred effects, outside the locks. A losing fold runs none of
// them.
//
// publishedRevision is the historyRevision this fold's publish produced,
// set by the publisher inside the publish's s.mu critical section: flush
// compares it against newestPublishedFoldRevision so any fold older than
// the newest PUBLICATION skips its last-write-wins effects, whichever flush
// runs first.
//
// actualCompaction reports whether this fold's layers actually compacted
// anything (staged EventContextCompaction payloads exist) — never merely
// that the history published: an unchanged publication sets it false.
//
// The PreCompact/PostCompact hooks report the fold's trigger ("manual" only for
// /compact) and, for PostCompact, the text of the fold's last summary turn (else
// its last checkpoint, else empty). Both are stageCompactionEffects' own state:
// the trigger is its parameter, and compactSummary is filled at the transcript
// commit, once every layer has reported the turns it produced. flush reads them
// only for a winning fold that actually compacted.
// captured is the explicit operation snapshot the fold's REQUESTING caller
// captured (the round-tail dispatch's forced operation, or the per-request
// fold's pending automatic operation); an unrelated manual fold captures
// nothing and can therefore claim nothing. claimCompactionLocked runs the
// generation-matched publication claim inside the winning publish's s.mu
// critical section — minting the publication identity from the persisted
// lifecycle revision it stamps — and stages the resulting handoff receipt;
// the receipt is attached to the fold's compaction turns by
// commitTranscriptsLocked and delivered (with its metadata save) by
// commitSkillCompactionPublication after the flush.
type foldCommit struct {
	prepareVoicePresentationLocked func(schema.Turn, []schema.Turn)
	prepareConversationLocked      func([]string, []schema.Turn)
	claimNoteLocked                func()
	commitTranscriptsLocked        func() bool
	replayRetainedLocked           func()
	flush                          func()
	resetEnvContextTrackerLocked   func(bool)
	publishedRevision              int
	actualCompaction               bool
	captured                       *schema.SkillCompactionOperation
	stagedCompactionCount          func() int
	claimCompactionLocked          func()
	receipt                        *schema.SkillCompactionReceipt
	// stagedTailWriteFailed records that a staged retained- or rewrite-tail
	// copy could not be written during the transcript commit: the markers
	// that already landed must be taken back out (see publishFoldTransaction),
	// and the commit writes no further records for this fold — no steering,
	// no rewrite copies. Set and read only under the publication
	// transaction's attentionMu, in the committing goroutine.
	stagedTailWriteFailed bool
	// markerWithheld records that the publisher took this fold's transcript
	// commit back out: no marker, copy or steering line of this fold's is in
	// the file, and the next resume replays the transcript from before the
	// compaction. The in-memory fold still stands, so flush keeps the effects
	// that describe the live session and skips the ones that announce the
	// durable anchor the transcript never received.
	markerWithheld bool
	// restoreNoteLocked, when a fold captured a pinned note for handoff, puts
	// the claimed note back when the transcript commit is withheld: the
	// handoff steering never landed, so the note must survive the restart the
	// next resume replays to. Generation-guarded, like the claim it reverses;
	// runs under s.mu inside the withhold branch. See restorePinnedNoteLocked.
	restoreNoteLocked func()
	// retractedFrontierID names the conversation frontier node this fold
	// minted when the transcript commit is withheld: the marker line was
	// that node's durable carrier, so the node stays in the chain as a
	// live-only head (the in-memory fold's marker still references it for
	// coverage) while the frontier ID and covered inputs go back to their
	// pre-commit values. The next node a record actually carries replaces it
	// (see replaceRetractedFrontierLocked). Empty when the fold minted no
	// node, which is also when the withhold changes no conversation state.
	// Written by prepareConversationLocked before the commit, read under s.mu
	// inside the withhold branch.
	retractedFrontierID string
}

// foldPublicationID renders the winning publication's identity from the
// PERSISTED lifecycle revision stamped at its claim: that revision is saved
// in every lifecycle snapshot and receipt, and each recorded publication
// bumps it exactly once, so the identity is unique per winning publication
// and stable across restarts. The memory-only historyRevision is never
// seeded on restore — minting the identity from it would re-mint fold-1,
// fold-2… onto a restored session's publications and collide with its
// restored handoffs.
func foldPublicationID(lifecycleRevision uint64) string {
	return fmt.Sprintf("fold-%d", lifecycleRevision)
}

func environmentTurnIDs(history []schema.Turn) map[string]int {
	ids := make(map[string]int)
	for _, turn := range history {
		if turn.Kind == schema.TurnEnvironment {
			ids[turn.StableTurnID]++
		}
	}
	return ids
}

func environmentTurnsRemoved(previous map[string]int, published []schema.Turn) bool {
	if len(previous) == 0 {
		return false
	}
	present := environmentTurnIDs(published)
	if len(present) < len(previous) {
		return true
	}
	for id, count := range previous {
		if present[id] < count {
			return true
		}
	}
	return false
}

// noteClaimRegistrarKey carries the fold staging's registrar for the
// pinned-note claim from stageCompactionEffects down to runPreCompactHook.
type noteClaimRegistrarKey struct{}

// pinnedNoteClaim pairs what a fold captured for a note handoff: the claim
// consumes the captured note when the fold wins publication, and the restore
// puts it back when the fold's transcript commit is withheld — the handoff
// turn the claim was spending never landed, so the note must stay durably
// pending for the next cycle. Both are generation-checked; both run under
// s.mu.
type pinnedNoteClaim struct {
	claim   func()
	restore func()
}

func withNoteClaimRegistrar(ctx context.Context, register func(pinnedNoteClaim)) context.Context {
	return context.WithValue(ctx, noteClaimRegistrarKey{}, register)
}

// registerNoteClaim hands the fold's note claim (with its restore) to the
// enclosing fold staging for its publication transaction. It reports false
// when no registrar is installed — a direct runPreCompactHook caller outside
// any publication transaction — in which case the claim belongs with the
// caller's own deferred commit.
func registerNoteClaim(ctx context.Context, claim pinnedNoteClaim) bool {
	register, ok := ctx.Value(noteClaimRegistrarKey{}).(func(pinnedNoteClaim))
	if !ok {
		return false
	}
	register(claim)
	return true
}

// foldInjection is the per-boundary injected-turn correction reported after a
// fold; it uses the same paired shape as turnBoundaries so a quota-wait
// divergence is carried through compaction (#7719).
type foldInjection = turnBoundaries

func (s *Session) stageCompactionEffects(ctx context.Context, history *[]schema.Turn, trigger compactionTrigger, instructions string) (context.Context, func(events.EventKind, events.EventData), *foldCommit, func() (foldInjection, bool)) {
	preCompactRan := false
	artifactProduced := false
	var existingArtifacts []schema.Turn
	if history != nil {
		for _, turn := range *history {
			if turn.Kind.IsCompaction() {
				existingArtifacts = append(existingArtifacts, turn)
			}
		}
	}
	var pendingSteering []steeringTurnRecord
	strategyInjected := foldInjection{}
	strategyReported := false

	s.mu.Lock()
	liveBoundaries := s.turnBoundaries
	// Capture before the fold runs: it can remove the turns carrying these
	// tools' recorded schema disclosures, and the next call should not have
	// to fail to relearn them.
	usedDeferredTools := s.deferredToolsCalledOrDisclosedInLocked(history)
	s.mu.Unlock()

	// Per-call compaction metadata, installed into the fold's context:
	// concurrent fold publishers must never share — or write — the
	// contextMgr.Meta field, whose unsynchronized cross-publisher use would
	// race. Every publisher stages through here, so this is the single choke
	// point.
	ctx = contextmgr.WithCompactionMeta(ctx, s.buildCompactionMeta())

	// The publication transaction claims the pinned note (if the hook below
	// captures one) atomically with the publish, and restores it when the
	// commit is withheld; the fold registers its generation-checked pair here
	// as it runs.
	var noteClaim pinnedNoteClaim
	ctx = withNoteClaimRegistrar(ctx, func(claim pinnedNoteClaim) { noteClaim = claim })

	// pendingCompactionTurns records checkpoint/summary turns the fold
	// produced; handleCompactionTurn's own side effects (transcript write,
	// EventCompactionTurn, session-naming launch, task-list steering) are
	// deferred into flush() below rather than run here, mid-fold. A losing
	// fold attempt must not have already written a transcript entry or
	// renamed the session for a compaction that gets discarded on conflict;
	// artifactProduced tracking itself is pure (compares against a snapshot,
	// no side effect) and stays inline.
	var pendingCompactionTurns []schema.Turn
	ctx = contextmgr.WithCompactionTurnCallback(ctx, func(turn schema.Turn) {
		pendingCompactionTurns = append(pendingCompactionTurns, turn)
		if turn.Kind.IsCompaction() && !consumeMatchingCompactionArtifact(&existingArtifacts, turn) {
			artifactProduced = true
		}
	})
	// A non-default Strategy (ooda) can append its own steering turn AFTER
	// its fold layers run, inside its own ManageContext — not through
	// runPreCompactHook below, so it needs its own reporting channel into the
	// same injected-turn correction (issue #634). Its marker removals are
	// counted separately per boundary because the in-flight and image-ownership
	// boundaries can diverge after a quota-wait model switch (#7719). See
	// contextmgr.WithPostFoldInjectionCallback.
	ctx = contextmgr.WithPostFoldInjectionCallback(ctx, func(injected contextmgr.TurnBoundaries) {
		strategyInjected.inFlight += injected.InFlight
		strategyInjected.image += injected.Image
		strategyReported = true
	})
	// liveBoundaries lets a self-injecting Strategy tell whether the marker
	// turn it's about to replace sits before or after each boundary — the
	// net-delta report above can't see a marker-before-baseline removal (it
	// nets to zero against the marker's own re-append), so it needs each
	// boundary's CURRENT position, translated for every fold layer this
	// compaction has already run. See contextmgr.WithBaselineQuery.
	ctx = contextmgr.WithBaselineQuery(ctx, func() (contextmgr.TurnBoundaries, bool) {
		return contextmgr.TurnBoundaries{InFlight: liveBoundaries.inFlight, Image: liveBoundaries.image}, true
	})
	// noteCommit performs runPreCompactHook's deferred side effects (plugin
	// hook user-message delivery; the note claim itself is registered above
	// and runs inside the publication transaction instead) — see there for
	// why they can't run until this fold wins. nil until the hook actually
	// runs (preCompactRan below), consistent with "nothing to commit" for a
	// fold that never got far enough to need one.
	var noteCommit func()
	// pendingCompactionEvents stages every EventContextCompaction this fold's
	// layers report. Emitting them live, mid-fold, let a LOSING attempt tell
	// every event consumer (and any metrics built on them) that a compaction
	// happened for a history change that was then discarded on conflict — so
	// they are buffered like every other staged
	// side effect and emitted by flush() only once this fold wins
	// publication. Non-compaction kinds (warnings from a failed summarize
	// layer, say) still pass through immediately: they describe the attempt
	// itself, which really did run, not a history change that may not stand.
	var pendingCompactionEvents []events.ContextCompactionData
	emitFn := func(kind events.EventKind, data events.EventData) {
		if kind == events.EventContextCompaction {
			if ccd, ok := data.(events.ContextCompactionData); ok {
				liveBoundaries.shrink(ccd.TurnsBefore, ccd.TurnsAfter, turnBoundaries{})
				pendingCompactionEvents = append(pendingCompactionEvents, ccd)
			}
			if !preCompactRan {
				preCompactRan = true
				var records []steeringTurnRecord
				records, noteCommit = s.runPreCompactHook(ctx, history, trigger, instructions)
				pendingSteering = append(pendingSteering, records...)
			}
			return
		}
		s.emit(data)
	}
	// commitTranscriptsLocked and flush are the two staged-commit phases a
	// winning publish runs, in order — a losing fold runs NEITHER: it must
	// leave the pinned note intact, write no transcript entries, emit no
	// compaction/steering events, launch no
	// session-naming, inject no task-list steering, and not reset the
	// self-compact nudge latch.
	//
	// commitTranscriptsLocked appends the fold's own transcript entries
	// (checkpoint/summary turns, retained replay, then injected steering,
	// in their published order) while the publication transaction still holds
	// attentionMu — the transcript door — so no concurrently recorded
	// turn's entry can sequence between the publish and these markers
	// (ResumeHistory anchors on the LAST compaction marker and discards
	// everything before it, so a late marker would silently drop every turn
	// recorded after the fold). It also attaches the publication's staged
	// handoff receipt to each compaction turn, so the durable transcript
	// carries the typed record a restart reconciles from. Write errors are
	// carried into flush, where emitting is safe again.
	commit := &foldCommit{}
	var compactSummary string
	commit.prepareVoicePresentationLocked = func(latest schema.Turn, published []schema.Turn) {
		if len(pendingCompactionTurns) == 0 || latest.VoicePresentation == nil {
			return
		}
		for _, turn := range published {
			if turn.VoicePresentation != nil && turn.VoicePresentationInputID == latest.VoicePresentationInputID {
				return // The owning input or an earlier marker survived the fold.
			}
		}
		last := len(pendingCompactionTurns) - 1
		marker := &pendingCompactionTurns[last]
		copyVoicePresentationAssociation(marker, latest)
		for i := len(published) - 1; i >= 0; i-- {
			if published[i].Kind == marker.Kind && published[i].Message.Text() == marker.Message.Text() {
				copyVoicePresentationAssociation(&published[i], latest)
				break
			}
		}
	}
	var conversationInputs []string
	var conversationNode *schema.ConversationFrontier
	var conversationRef string
	commit.prepareConversationLocked = func(before []string, published []schema.Turn) {
		if len(pendingCompactionTurns) == 0 {
			return
		}
		retained := s.conversationInputsLocked(published)
		for _, id := range before {
			if _, ok := slices.BinarySearch(retained, id); !ok {
				conversationInputs = append(conversationInputs, id)
			}
		}
		conversationNode = s.conversationDeltaLocked(identifier.MustNewTurnID(), conversationInputs)
		conversationRef = s.conversation.frontierID
		if conversationNode != nil {
			conversationRef = conversationNode.ID
			commit.retractedFrontierID = conversationNode.ID
		}
		last := len(pendingCompactionTurns) - 1
		pendingCompactionTurns[last].ConversationFrontier = conversationNode
		pendingCompactionTurns[last].ConversationCoverageRef = conversationRef
		marker := pendingCompactionTurns[last]
		for i := range published {
			if published[i].Kind == marker.Kind && published[i].Message.Text() == marker.Message.Text() {
				published[i].ConversationCoverageRef = conversationRef
			}
		}
	}
	var compactionTurnWriteErrs []error
	var steeringWriteErrs []error
	commitTranscriptsLocked := func() bool {
		// The text PostCompact reports as compact_summary: the fold's last
		// summary turn, else its last checkpoint, else empty. Read here, at the
		// transcript commit, because every layer has reported by now; flush only
		// ever reads the stored value.
		compactSummary = lastCompactionTurnText(pendingCompactionTurns)
		if commit.receipt != nil {
			for i := range pendingCompactionTurns {
				state := pendingCompactionTurns[i].SkillState.Clone()
				if state == nil {
					state = &schema.SkillTurnState{}
				}
				receipt := *commit.receipt
				receipt.Operation.Selection.Names = slices.Clone(commit.receipt.Operation.Selection.Names)
				state.Compaction = &receipt
				pendingCompactionTurns[i].SkillState = state
			}
		}
		compactionTurnWriteErrs = make([]error, len(pendingCompactionTurns))
		// The kinds ResumeHistory anchors on, and only those: any other
		// compaction turn kind moves no anchor, so it cannot gate the tail
		// rewrite.
		markerLanded := false
		for i, turn := range pendingCompactionTurns {
			compactionTurnWriteErrs[i] = s.writeTranscriptLocked(turn)
			if compactionTurnWriteErrs[i] == nil && turn.Kind.IsCompaction() {
				markerLanded = true
			}
		}
		if markerLanded && commit.replayRetainedLocked != nil {
			commit.replayRetainedLocked()
		}
		// The fold's steering goes with the anchor. A staged tail write that
		// failed means the markers this fold landed are coming back out, so
		// steering that describes them would be stale guidance the moment it
		// landed — and duplicate guidance on the fold's next attempt.
		if !commit.stagedTailWriteFailed {
			steeringWriteErrs = s.writeSteeringTurnRecordsLocked(pendingSteering)
		}
		return markerLanded
	}
	commit.resetEnvContextTrackerLocked = func(removed bool) {
		if removed && len(pendingCompactionTurns) > 0 {
			s.resetEnvContextTrackerLocked()
		}
	}
	flush := func() {
		// Deferred last-write-wins effects (compaction naming, task-list
		// and artifact steering) run only for the NEWEST published fold:
		// once a newer fold has published, an older fold's flush must stay
		// silent — whichever flush happens to run first. Binding the gate to
		// publication order (the marker is set at publish, inside
		// the transaction) makes both orderings one rule, and the newest
		// fold's own flush can never be suppressed: nothing newer exists at
		// its check, and any yet-newer publication's flush is itself never
		// suppressed, by induction. Additive effects — compaction events,
		// steering records, hook user messages, the nudge latch — still
		// run: they describe this fold's real, published work.
		s.mu.Lock()
		superseded := commit.publishedRevision < s.newestPublishedFoldRevision
		s.mu.Unlock()
		if hook := s.cfg.testOnly.afterFoldSupersessionCheck; hook != nil {
			hook()
		}
		for _, ccd := range pendingCompactionEvents {
			s.emit(ccd)
		}
		for i, turn := range pendingCompactionTurns {
			// A withheld marker announces nothing — no event, no session
			// naming — but the fold-dependent effects still run inside
			// handleCompactionTurnEffects: the in-memory fold stands.
			s.handleCompactionTurnEffects(turn, compactionTurnWriteErrs[i], superseded, commit.publishedRevision, commit.markerWithheld)
		}
		if !commit.markerWithheld {
			s.emitSteeringTurnRecords(pendingSteering, steeringWriteErrs)
		}
		if artifactProduced && !superseded && !commit.markerWithheld {
			// The reminders point a reader at the transcript for the detail
			// this fold compacted away; a withheld marker left no anchor
			// there to point at.
			s.steerCompactionTaskReminderForFold(commit.publishedRevision)
			s.steerCompactionTranscriptReminderForFold(commit.publishedRevision)
		}
		if commit.actualCompaction && len(usedDeferredTools) > 0 {
			// Additive like the steering records above: the fold may have
			// removed the turns carrying these tools' recorded schema
			// disclosures, so append the now-invisible ones to resident history
			// before the request being prepared takes its snapshot. The
			// visibility re-check inside drops anything the fold left visible,
			// so folds that hid nothing append nothing, superseded or not.
			s.appendFoldedSchemaRedisclosure(usedDeferredTools)
		}
		if noteCommit != nil {
			noteCommit()
		}
		if preCompactRan {
			s.mu.Lock()
			s.nudgedSinceCompact = false                // reset nudge latch on ANY compaction that actually took effect
			s.earlyCompactDisclosedSinceCompact = false // reset early disclosure latch on ANY compaction that actually took effect
			s.mu.Unlock()
		}
		if hook := s.cfg.testOnly.afterFoldSideEffectsFlush; hook != nil {
			hook()
		}
		// PostCompact fires once per WINNING fold that actually compacted:
		// actualCompaction (the staged EventContextCompaction payloads) is the
		// gate. Fairness is judged
		// HERE, not from the flag sampled above: the events, turn effects,
		// steering writes, note commit and nudge latch in between can take
		// long enough for a newer fold to publish, and this hook's
		// compact_summary would then describe a fold that is no longer the
		// newest. Re-reading the marker under the same lock the publishers
		// write it is what keeps the report current.
		//
		// It runs here, outside attentionMu and outside the publish
		// transaction, so a hook that steers or delivers re-enters the lock
		// machinery safely. It deliberately fires BEFORE
		// commitSkillCompactionPublication, which runs after flush: that
		// call finishes evener's OWN delivery bookkeeping for the compaction
		// operation (the cycle slot, the receipt's phase, the metadata save),
		// not part of the compaction the hook reports. Everything the hook
		// describes — the summary, the markers, the history swap — is
		// already durable when it fires, which a withheld marker's fold
		// cannot claim: its markers were taken back out, so the hook stays
		// silent and the fold reports through its warnings instead.
		if s.hookRunner != nil && s.hookRunner.Has(plugin.HookPostCompact) && commit.actualCompaction && !commit.markerWithheld {
			s.mu.Lock()
			supersededNow := commit.publishedRevision < s.newestPublishedFoldRevision
			s.mu.Unlock()
			if !supersededNow {
				hi := s.hookInput(plugin.HookPostCompact)
				hi.Trigger = string(trigger)
				hi.CompactSummary = compactSummary
				result := s.hookRunner.RunPostCompactFor(s.apiLogContext(s.foldHookContext(ctx)), hi, hi.Trigger)
				for _, m := range result.UserMessages {
					s.deliverHookUserMessage(m)
				}
			}
		}
	}
	// foldInjected reports how many turns were appended directly to *history
	// during this call from either source: runPreCompactHook (pinned-note
	// handoff, PreCompact plugin hook output, goal-objective steering —
	// appendSteeringMessagesToHistory above) or a Strategy's own post-fold
	// injection reported via WithPostFoldInjectionCallback (ooda). Both land
	// strictly after whatever the fold preserved, so a caller that nets them
	// against the fold's own removal (a plain before/after turn-count delta)
	// under-shrinks each boundary by exactly this many turns (issue #634
	// Finding 1) — adding this back recovers the count the fold actually
	// removed. The ooda-reported count is tracked separately for the in-flight
	// and image-ownership boundaries because their positions can diverge after
	// a quota-wait model switch (#7719). Safe to read any time after the fold
	// call returns:
	// runPreCompactHook fires at most once per compactionEmitFunc instance, on
	// the first EventContextCompaction, and the strategy-injection accumulators
	// add across however many times a strategy reports (ordinarily once).
	//
	// The second result says a strategy reported at all, which includes a
	// one-for-one marker replacement whose net delta is zero: the count alone
	// cannot tell a caller whether history content changed.
	foldInjected := func() (foldInjection, bool) {
		hookInjected := len(pendingSteering)
		return foldInjection{
			inFlight: hookInjected + strategyInjected.inFlight,
			image:    hookInjected + strategyInjected.image,
		}, strategyReported
	}
	commit.stagedCompactionCount = func() int { return len(pendingCompactionEvents) }
	commit.claimCompactionLocked = func() { s.claimCompactionLocked(commit) }
	commit.claimNoteLocked = func() {
		if noteClaim.claim != nil {
			noteClaim.claim()
		}
	}
	commit.restoreNoteLocked = func() {
		if noteClaim.restore != nil {
			noteClaim.restore()
		}
	}
	commit.commitTranscriptsLocked = commitTranscriptsLocked
	commit.flush = flush
	return ctx, emitFn, commit, foldInjected
}

// claimCompactionLocked is the generation-matched publication claim, run by
// the winning publish inside its s.mu critical section (see foldCommit).
// actualCompaction is decided by the publisher from the staged
// EventContextCompaction payloads; the claim itself matches the captured
// operation's generation AND note generation against the live pending
// operation, so a fold whose intent was superseded or cleared mid-flight
// claims nothing. The publication identity is minted from the lifecycle
// revision the claim stamps — persisted in every snapshot and receipt, and
// bumped exactly once per recorded publication, so a restored session's
// publications can never re-mint a prior publication's identity. A real
// compaction that captured no operation still records the absent-selection
// reminder handoff. Callers must hold s.mu.
func (s *Session) claimCompactionLocked(commit *foldCommit) {
	captured := commit.captured
	pending := s.skillLifecycle.PendingCompaction
	claim := commit.actualCompaction && pending != nil && captured != nil &&
		pending.Generation == captured.Generation && pending.NoteGeneration == captured.NoteGeneration
	var receipt *schema.SkillCompactionReceipt
	if claim {
		pending.Phase = skillCompactionPhasePublished
		s.skillLifecycle.Revision++
		pending.PublicationID = foldPublicationID(s.skillLifecycle.Revision)
		claimed := *pending
		claimed.Selection.Names = slices.Clone(pending.Selection.Names)
		receipt = &schema.SkillCompactionReceipt{
			Revision:  s.skillLifecycle.Revision,
			SessionID: s.id,
			Operation: claimed,
			Phase:     skillCompactionReceiptPublished,
		}
	} else if commit.actualCompaction {
		// The reminder handoff is itself a lifecycle mutation: it bumps
		// the revision like any other receipt, so a restart reconciles
		// it from the transcript even if the post-flush save never ran.
		s.skillLifecycle.Revision++
		receipt = &schema.SkillCompactionReceipt{
			Revision:  s.skillLifecycle.Revision,
			SessionID: s.id,
			Operation: schema.SkillCompactionOperation{PublicationID: foldPublicationID(s.skillLifecycle.Revision)},
			Phase:     skillCompactionReceiptPublished,
			Reason:    skillCompactionReminderNoOperation,
		}
	}
	if receipt != nil {
		s.recordSkillCompactionHandoffLocked(*receipt)
		commit.receipt = receipt
	}
}

func consumeMatchingCompactionArtifact(existing *[]schema.Turn, turn schema.Turn) bool {
	for i, candidate := range *existing {
		if reflect.DeepEqual(candidate, turn) {
			*existing = append((*existing)[:i], (*existing)[i+1:]...)
			return true
		}
	}
	return false
}

// lastCompactionTurnText is the compact_summary PostCompact reports: the text of
// the fold's last summary turn, else its last checkpoint turn, else empty. Kind
// outranks position: any summary wins over any checkpoint, even one that
// arrives later, because the summarize layer runs after the checkpoint layer
// and a fold that reports both still reports the summary as its result.
func lastCompactionTurnText(turns []schema.Turn) string {
	for _, want := range []schema.TurnKind{schema.TurnSummary, schema.TurnCheckpoint} {
		for _, turn := range slices.Backward(turns) {
			if turn.Kind == want {
				return turn.Message.Text()
			}
		}
	}
	return ""
}

// foldHookContext is the base context for a fold's hooks. base is the fold's own
// context, so an interrupted request stops waiting on its hooks instead of
// holding the turn for a hook's full timeout. A nil base (a fold with no turn
// behind it) degrades to the session's lifetime, which is what a hook that fires
// outside any turn wants.
//
// Either way the close cascade's shared budget supersedes it once one is
// published: a hook still running when shutdown starts is interrupted by that
// cancellation instead of holding the close for its full timeout (spec §5.4).
// The supersession is not a join of the two — the close budget is the shorter of
// the two deadlines, so it is the one worth honoring.
func (s *Session) foldHookContext(base context.Context) context.Context {
	ctx := base
	if ctx == nil {
		ctx = s.sessionContext()
	}
	s.closeCtxMu.RLock()
	closeCtx := s.closeCtx
	s.closeCtxMu.RUnlock()
	if closeCtx != nil {
		ctx = closeCtx
	}
	// A fold can run on a context independent of the session (Compact's caller
	// may pass its own), so sampling closeCtx once is not enough: a close that
	// starts after this read must still end the hook rather than let it run to
	// its own timeout while session resources are torn down.
	sessionCtx := s.sessionContext()
	if sessionCtx != nil && sessionCtx != ctx {
		ctx = joinCancel(ctx, sessionCtx)
	}
	return ctx
}

// runPreCompactHook gathers the steering messages re-injected once per fold
// attempt and appends them to history as TurnSteering turns — that part must
// happen unconditionally, since it's part of the content the fold produces.
// The order is plugin PreCompact output first, then the active goal
// objective last: appending the objective at the strongest recency position
// (the trailing steering turn that safeCutoff protects) is what lets it
// survive the same compaction. The goal path runs even with no plugins
// loaded; only the plugin part is guarded by a non-nil hookRunner. The three
// sources are genuinely different things, so each keeps its own
// events.SteeringKind* (precompact-hook / note-handoff / goal-objective)
// rather than being merged under one label.
//
// It also returns a separate commit func for the two side effects that must
// NOT take effect unless this fold wins publication: a losing fold must
// leave the pinned note intact (for the retry, or a competitor, to hand off)
// rather than have already consumed it, and must
// not have already delivered the plugin hook's user-facing messages for a
// compaction that never actually happened. commit is nil-safe to skip (the
// caller checks before calling) and idempotent to call at most once, since
// the caller (compactionEmitFunc's flush) only calls it on a winning
// publish.
//
// The hook's own execution (s.hookRunner.RunPreCompactFor) and the goal/note
// TEXT reads cannot be deferred: their output has to be part of the fold's
// content before publish is even attempted. A losing, retried fold re-runs
// the hook again next attempt — the same re-execution
// foldWithForceCompact's retry already accepts for the rest of the fold.
//
// trigger and instructions are the fold's own, not a context value: the hook's
// matcher and its trigger/custom_instructions inputs must describe the fold
// that is about to run, even when that fold was entered from a retry.
func (s *Session) runPreCompactHook(ctx context.Context, history *[]schema.Turn, trigger compactionTrigger, instructions string) (records []steeringTurnRecord, commit func()) {
	if history == nil {
		return nil, nil
	}
	var messages []preCompactMessage
	var deferred []func()
	if s.hookRunner != nil && s.hookRunner.Has(plugin.HookPreCompact) {
		hi := s.hookInput(plugin.HookPreCompact)
		hi.Trigger = string(trigger)
		// Claude's null custom_instructions means the user passed none, so
		// whitespace alone is absence, not an instruction.
		if strings.TrimSpace(instructions) != "" {
			hi.CustomInstructions = &instructions
		}
		compactResult := s.hookRunner.RunPreCompactFor(s.apiLogContext(ctx), hi, hi.Trigger)
		for _, m := range compactResult.ModelContext {
			messages = append(messages, preCompactMessage{text: wrapHookContext(m), kind: events.SteeringKindPrecompactHook})
		}
		for _, m := range compactResult.UserMessages {
			msg := m
			deferred = append(deferred, func() { s.deliverHookUserMessage(msg) })
		}
	}
	if note, gen := s.pinnedNoteSnapshot(); note != "" {
		messages = append(messages, preCompactMessage{text: renderNoteHandoff(note), kind: events.SteeringKindNoteHandoff})
		// One-shot handoff: consumed only once this compaction wins
		// publication, not eagerly here — see the doc comment above. The
		// claim is generation-checked so it consumes exactly the note this
		// fold captured, never a newer one pinned mid-fold; a fold publisher
		// runs it inside the publication transaction itself, while a direct
		// caller outside one commits it with the rest. The restore is the
		// claim's withheld-commit half: a fold whose transcript commit was
		// taken back out never landed the handoff turn the claim was
		// spending, so the note goes back to durably pending, behind the
		// same generation guard.
		claim := pinnedNoteClaim{
			claim:   func() { s.claimPinnedNoteLocked(gen) },
			restore: func() { s.restorePinnedNoteLocked(note, gen) },
		}
		if !registerNoteClaim(ctx, claim) {
			deferred = append(deferred, func() {
				s.mu.Lock()
				claim.claim()
				s.mu.Unlock()
			})
		}
	}
	for _, m := range s.goalCompactionSteering() {
		messages = append(messages, preCompactMessage{text: m, kind: events.SteeringKindGoalObjective})
	}
	records = appendSteeringMessagesToHistory(history, messages)
	if len(deferred) > 0 {
		commit = func() {
			for _, c := range deferred {
				c()
			}
		}
	}
	return records, commit
}

func appendSteeringMessagesToHistory(history *[]schema.Turn, messages []preCompactMessage) []steeringTurnRecord {
	var records []steeringTurnRecord
	for _, msg := range messages {
		if strings.TrimSpace(msg.text) == "" {
			continue
		}
		turn := schema.NewTurn(schema.TurnSteering, llm.User(msg.text))
		turn.SteeringKind = msg.kind
		*history = append(*history, turn)
		records = append(records, steeringTurnRecord{turn: turn, text: msg.text, kind: msg.kind})
	}
	return records
}

// writeSteeringTurnRecordsLocked appends the records' turns to the
// transcript. Callers hold attentionMu (the publication transaction's
// transcript-commit phase). The returned errors align with records; they are
// reported later by emitSteeringTurnRecords, outside the locks, where
// emitting is safe.
func (s *Session) writeSteeringTurnRecordsLocked(records []steeringTurnRecord) []error {
	if len(records) == 0 {
		return nil
	}
	errs := make([]error, len(records))
	for i, record := range records {
		if appendTurn := s.cfg.testOnly.appendCompactionTurn; appendTurn != nil {
			errs[i] = appendTurn(record.turn)
			continue
		}
		errs[i] = s.writeTranscriptLocked(record.turn)
	}
	return errs
}

// emitSteeringTurnRecords reports the records' transcript-write outcomes and
// their EventSteeringInjected events; errs aligns with records.
func (s *Session) emitSteeringTurnRecords(records []steeringTurnRecord, errs []error) {
	for i, record := range records {
		if i < len(errs) && errs[i] != nil {
			s.emit(events.WarningData{Message: fmt.Sprintf("transcript write failed: %v", errs[i])})
		}
		s.emit(events.SteeringInjectedData{Text: record.text, Kind: record.kind})
	}
}

// flushSteeringTurnRecords writes and reports records in one step, for a
// caller outside any publication transaction. No production caller remains
// since the transaction split — writeSteeringTurnRecordsLocked and
// emitSteeringTurnRecords own the fold path — so this survives as the
// one-step convenience the package tests drive directly.
func (s *Session) flushSteeringTurnRecords(records []steeringTurnRecord) {
	s.attentionMu.Lock()
	errs := s.writeSteeringTurnRecordsLocked(records)
	s.attentionMu.Unlock()
	s.emitSteeringTurnRecords(records, errs)
}

// buildCompactionMeta gathers session-level metadata for enriching compaction summaries.
func (s *Session) buildCompactionMeta() contextmgr.CompactionMeta {
	meta := contextmgr.CompactionMeta{PendingAskTurnIDs: s.pendingAskTurnIDs()}
	_, pending := s.PendingAskSnapshot()
	for _, call := range pending.Calls {
		meta.PendingAskCallIDs = append(meta.PendingAskCallIDs, call.CallID)
	}

	// Session id — only populated for persistent sessions (stateDir set), where transcript tools are available.
	if s.stateDir != "" {
		meta.SessionID = s.id
	}
	meta.TranscriptKept = s.hasTranscriptWriter()

	// A persistent session is not automatically a session that can READ its
	// transcript: a typed agent's tools: allowlist can drop either transcript
	// tool. The checkpoint's recovery instruction is worded from what is
	// actually registered here.
	for _, name := range []string{"read_transcript", "find_session_transcripts"} {
		if s.canInstructTool(name) {
			meta.AvailableTranscriptTools = append(meta.AvailableTranscriptTools, name)
		}
	}

	s.mu.Lock()
	ws := s.codeWorkspace
	lastGen := s.lastCodeWorkspaceGenID
	lastManifest := s.lastCodeWorkspaceManifest
	codeEnabled := s.cfg.CodeMode
	s.mu.Unlock()
	if ws != nil || codeEnabled {
		if headGen, _, err := s.codeWorkspaceStore().LoadHead(); err == nil && headGen != "" {
			lastGen = headGen
		}
		meta.CodeWorkspaceGenID = lastGen
		if lastGen != "" {
			meta.CodeWorkspaceManifest = lastManifest
		}
	}

	return meta
}

// joinCancel returns a context that is cancelled when either parent is. The
// first parent's values win; the second contributes only its cancellation.
func joinCancel(primary, secondary context.Context) context.Context {
	ctx, cancel := context.WithCancel(primary)
	go func() {
		defer cancel()
		select {
		case <-secondary.Done():
		case <-ctx.Done():
		}
	}()
	return ctx
}
