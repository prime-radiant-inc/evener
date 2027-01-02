package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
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
	// reads after this fold are fresh reads. The read markers and stamps are
	// deliberately kept: the read-before-write guard is about the session, not
	// its context window.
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
// A third, distinct outcome keeps ok=true: the fold's transcript entries are
// one write, and one that fails records none of them, so the file holds no
// marker that would discard originals whose replacements never landed. The
// fold still published in memory, its live effects still flush,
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
	pairTail := s.recorder.Tail(snapAppends)
	s.mu.Unlock()
	var pairEntries map[uint64]schema.Turn
	if commit.stagedCompactionCount() > 0 && s.stateDir != "" {
		// One streaming scan under the transcript door serves every selector:
		// the retained and pending-ask tails, and — below, when the fold's own
		// markers land — the recorded pair forms the rewrite re-appends. Every
		// checkpoint or summary turn is staged after a compaction event
		// (contextmgr.Compact emits before it calls back), so any fold that can
		// land a marker has already met this condition and read its forms;
		// a request-round fold that staged nothing moves no marker, so the
		// pairs' own entries are already on the surviving side of resume and
		// no read happens. Only matching entries are retained.
		askIDs := s.pendingAskTurnIDs()
		path := transcriptPath(s.stateDir, s.id)
		selected, err := contextmgr.SelectFoldReplayEntries(
			context.Background(),
			path,
			s.stateDir,
			pairTail,
			folded,
			askIDs,
		)
		if err == nil {
			if updatedAskIDs := s.pendingAskTurnIDs(); contextmgr.HasNewPendingAskID(askIDs, updatedAskIDs) {
				selected.PendingAsk, err = contextmgr.SelectPendingAskEntries(context.Background(), path, s.stateDir, updatedAskIDs)
			}
		}
		if err != nil {
			s.attentionMu.Unlock()
			if errors.Is(err, contextmgr.ErrPendingAskSourceMissing) {
				s.emit(delivery.BareWarningDataFromError("preserve pending ask during compaction", err))
			}
			return false, err
		}
		retainedTail = selected.RetainedTail
		pendingAskTail = selected.PendingAsk
		pairEntries = selected.PairEntries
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
	voiceBefore := conversation.LatestVoicePresentationTurn(s.history)
	conversationBefore := s.conversation.InputsForTurns(s.history[:min(snapLen, len(s.history))], nil)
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
	published, restoredAt := s.attentionCov.RestoreUncovered(published, keptAttention)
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
	// need the pruned entries, and snapAppends >= the recorder's base
	// for the same reason, since only publications advance the base. A pair
	// whose write failed cleanly is emptied to a tombstone ref
	// (Recorder.DiscardPair) so these positions stay stable across a snapshot taken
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
		if ref.Recorded() {
			concurrentOrdinals[ref.Ordinal()] = true
		}
	}
	retainedTail = contextmgr.MergeFoldReplayTail(retainedTail, pendingAskTail, concurrentOrdinals)
	pendingByOrdinal := make(map[uint64]schema.Turn, len(pendingAskTail))
	for _, turn := range pendingAskTail {
		pendingByOrdinal[*turn.OriginalOrdinal] = turn
	}
	// The rewrite resolves each pair's form only when the fold's own markers
	// land, in the transcript-commit phase below — the pairTail slice keeps
	// the refs past the prune, because only the log's header is dropped.
	s.recorder.Prune()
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
		toolexec.PrunePendingToolPreviews(s.pendingToolPreviews, s.history)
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
	s.mu.Unlock()
	if hook := s.cfg.testOnly.beforeFoldTranscriptCommit; hook != nil {
		hook()
	}
	// The fold's entries in their published order: its artifacts, the retained
	// tail, its steering, the pairs recorded during the fold.
	artifacts, steering := commit.stageTranscriptLocked()
	// The kinds ResumeHistory anchors on, and only those. A fold that writes no
	// marker moves no anchor — the request path publishes no fold at all when
	// nothing folded — so the tails' own entries are already on the surviving
	// side, and a copy of them behind an earlier marker would make the anchored
	// read return them twice.
	anchored := slices.ContainsFunc(artifacts, func(turn schema.Turn) bool { return turn.Kind.IsCompaction() })
	var records []transcript.Placed
	stage := func(place transcript.Placement, turns ...schema.Turn) {
		for _, turn := range turns {
			records = append(records, transcript.Placed{Turn: turn, Place: place})
		}
	}
	stage(transcript.PlaceSession, artifacts...)
	if anchored {
		stage(transcript.PlaceVerbatim, retainedTail...)
	}
	stage(transcript.PlaceSession, steering...)
	if anchored {
		for _, ref := range pairTail {
			if !ref.Recorded() {
				if form, held := ref.UnrecordedForm(); held {
					// The write returned nil yet recorded nothing — a turn held
					// until the transcript attaches, or a placement with nothing
					// to place — so the ref holds the sole surviving copy.
					stage(transcript.PlaceSession, form)
				}
				continue // a tombstone: its write recorded nothing, so nothing re-appends
			}
			if original, ok := pendingByOrdinal[ref.Ordinal()]; ok {
				stage(transcript.PlaceVerbatim, original)
				continue
			}
			// The read phase validated every recorded ref's ordinal against
			// the transcript snapshot, and attentionMu keeps the transcript
			// closed to pair writes for the transaction's whole span. The
			// original's placement stamps are stripped: a copy must not read
			// as a span member of its original.
			persisted := pairEntries[ref.Ordinal()]
			persisted.Format = 0
			persisted.TurnID = ""
			persisted.TurnKind = ""
			ordinal := ref.Ordinal()
			persisted.OriginalOrdinal = &ordinal
			stage(transcript.PlaceSession, persisted)
		}
	}
	// One write records them all or none: a marker is what a resume anchors on
	// to discard every entry before it, so it must never stand without the
	// copies of the entries it folded away. When none is recorded, the
	// in-memory fold still stands: it won publication, its live effects are
	// real, and the next resume replays the transcript from before it.
	commitErr := s.recordCommitLocked(records)
	if commitErr != nil {
		commit.markerWithheld = anchored
		s.mu.Lock()
		s.retainRetractedFrontierLocked(commit.frontier)
		// The handoff turn the note was spent on never landed, so the note
		// must stay durably pending for the next cycle, behind the generation
		// guard against a newer note.
		if commit.restoreNoteLocked != nil {
			commit.restoreNoteLocked()
		}
		s.mu.Unlock()
	}
	s.publishTranscriptLocked(s.attachedTranscript().RecordedLength())
	s.attentionMu.Unlock()
	if commitErr != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("transcript write failed: %v", commitErr)})
	}
	if commit.markerWithheld {
		s.emit(events.WarningData{Message: "a staged transcript write failed, so this compaction's marker was withheld: the compaction stands in memory, and a restart replays this session's transcript from before it"})
	}
	// A commit whose lines all landed but did not sync queues a diagnostic; this
	// is the fold's one owner for surfacing it, outside the door.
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
		snapAppends := s.recorder.Position()
		s.mu.Unlock()
		// The summarizer reads turn bodies, so a stubbed snapshot is hydrated
		// before it is folded. A damaged transcript refuses the fold rather than
		// summarizing turns whose payloads it could not restore.
		hydrated, hydrateErr := s.hydration.HydrateTurns(ctx, s.TranscriptPath(), s.stateDir, histCopy, false)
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
			s.turnBoundaries.RebaseAfterFilteredFold(droppedAt, filteredPreLen, postLen, injected, restoredAt)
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
	if captured != nil && captured.Origin == skillstate.OriginForced {
		// Retry exhaustion cancels ONLY the forced owner's generation.
		// cancelSkillCompaction is generation-matched, emits the visible
		// terminal loss notice, records the cancelled receipt, and warns on
		// its own if the retirement cannot be persisted.
		_ = s.cancelSkillCompaction(ctx, captured.Generation, skillstate.CancelForcedNotPublished)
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
	s.steerCompactionTranscriptReminderForFold(naming.UngatedFoldRevision)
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
	if reader == delivery.TranscriptReaderAbsent {
		return
	}
	ref := bucketref.RefFor("", s.id)
	recipe := "<SYSTEM-REMINDER>If you need the exact transcript of this session before compaction, use the transcript tool instead of reading raw transcript files directly. Default read: read_transcript({\"transcript_ref\": \"" + ref + "\", \"format\": \"markdown\"}). For long sessions, first get a turn map with read_transcript({\"transcript_ref\": \"" + ref + "\", \"format\": \"outline\"}), then read a focused range with read_transcript({\"transcript_ref\": \"" + ref + "\", \"range\": \"A-B\"}).</SYSTEM-REMINDER>"
	if reader == delivery.TranscriptReaderNested {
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
// stageTranscriptLocked returns the fold's own transcript entries, its
// compaction turns and its steering. The publisher records them, with the tails
// they need, under the same attentionMu hold that decided the publish. flush
// commits the remaining deferred effects, outside the locks. A losing fold runs
// none of them.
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
// stageTranscriptLocked and delivered (with its metadata save) by
// commitSkillCompactionPublication after the flush.
type foldCommit struct {
	prepareVoicePresentationLocked func(schema.Turn, []schema.Turn)
	prepareConversationLocked      func([]string, []schema.Turn)
	claimNoteLocked                func()
	stageTranscriptLocked          func() (artifacts, steering []schema.Turn)
	flush                          func()
	resetEnvContextTrackerLocked   func(bool)
	publishedRevision              int
	actualCompaction               bool
	captured                       *schema.SkillCompactionOperation
	stagedCompactionCount          func() int
	claimCompactionLocked          func()
	receipt                        *schema.SkillCompactionReceipt
	// markerWithheld records that the fold's transcript commit was not
	// recorded: no marker, copy or steering line of this fold's is in the
	// file, and the next resume replays the transcript from before the
	// compaction. The in-memory fold still stands, so flush keeps the effects
	// that describe the live session and skips the ones that announce the
	// durable anchor the transcript never received.
	markerWithheld bool
	// restoreNoteLocked, when a fold captured a pinned note for handoff, puts
	// the claimed note back when the transcript commit is not recorded: the
	// handoff steering never landed, so the note must survive the restart the
	// next resume replays to. Generation-guarded, like the claim it reverses;
	// runs under s.mu inside the withhold branch. See restorePinnedNoteLocked.
	restoreNoteLocked func()
	// frontier is the conversation frontier node this fold minted, nil when it
	// minted none. The marker's record adopts it; a withheld commit keeps it as
	// a live-only head (see retainRetractedFrontierLocked). Written by
	// prepareConversationLocked before the commit.
	frontier *schema.ConversationFrontier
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
// fold; it uses the same paired shape as replay.Boundaries so a quota-wait
// divergence is carried through compaction (#7719).
type foldInjection = replay.Boundaries

func (s *Session) stageCompactionEffects(ctx context.Context, history *[]schema.Turn, trigger compactionTrigger, instructions string) (context.Context, func(events.EventKind, events.EventData), *foldCommit, func() (foldInjection, bool)) {
	preCompactRan := false
	artifactProduced := false
	var historySnapshot []schema.Turn
	if history != nil {
		historySnapshot = *history
	}
	markers := contextmgr.NewFoldMarkers(historySnapshot)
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

	// Markers the fold reports are staged on markers; handleCompactionTurn's
	// own side effects (transcript write, EventCompactionTurn, session-naming
	// launch, task-list steering) are deferred into flush() below rather than
	// run here, mid-fold. A losing fold attempt must not have already written
	// a transcript entry or renamed the session for a compaction that gets
	// discarded on conflict; artifactProduced tracking itself is pure
	// (compares against a snapshot, no side effect).
	ctx = contextmgr.WithCompactionTurnCallback(ctx, func(turn schema.Turn) {
		if markers.Observe(turn) {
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
		strategyInjected.InFlight += injected.InFlight
		strategyInjected.Image += injected.Image
		strategyReported = true
	})
	// liveBoundaries lets a self-injecting Strategy tell whether the marker
	// turn it's about to replace sits before or after each boundary — the
	// net-delta report above can't see a marker-before-baseline removal (it
	// nets to zero against the marker's own re-append), so it needs each
	// boundary's CURRENT position, translated for every fold layer this
	// compaction has already run. See contextmgr.WithBaselineQuery.
	ctx = contextmgr.WithBaselineQuery(ctx, func() (contextmgr.TurnBoundaries, bool) {
		return contextmgr.TurnBoundaries{InFlight: liveBoundaries.InFlight, Image: liveBoundaries.Image}, true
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
				liveBoundaries.Shrink(ccd.TurnsBefore, ccd.TurnsAfter, replay.Boundaries{})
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
		if warning, ok := data.(events.WarningData); ok && warning.SummaryFailure != nil && trigger == triggerManual && ctx.Err() != nil {
			return // whoever asked for it, or the close, ended the summary call
		}
		s.emit(data)
	}
	// stageTranscriptLocked and flush are the two staged-commit phases a
	// winning publish runs, in order — a losing fold runs NEITHER: it must
	// leave the pinned note intact, write no transcript entries, emit no
	// compaction/steering events, launch no
	// session-naming, inject no task-list steering, and not reset the
	// self-compact nudge latch.
	//
	// stageTranscriptLocked completes the fold's own transcript entries
	// (checkpoint/summary turns and injected steering), which the publisher
	// records while the publication transaction still holds
	// attentionMu — the transcript door — so no concurrently recorded
	// turn's entry can sequence between the publish and these markers
	// (ResumeHistory anchors on the LAST compaction marker and discards
	// everything before it, so a late marker would silently drop every turn
	// recorded after the fold). It also attaches the publication's staged
	// handoff receipt to each compaction turn, so the durable transcript
	// carries the typed record a restart reconciles from.
	commit := &foldCommit{}
	var compactSummary string
	var stagedCompactionTurns []schema.Turn
	commit.prepareVoicePresentationLocked = markers.PrepareVoicePresentation
	commit.prepareConversationLocked = func(before []string, published []schema.Turn) {
		if !markers.HasPending() {
			return
		}
		conversationNode, conversationRef := s.conversation.FoldTransition(before, published)
		if conversationNode != nil {
			commit.frontier = conversationNode
		}
		markers.PrepareCoverage(conversationNode, conversationRef, published)
	}
	commit.stageTranscriptLocked = func() (artifacts, steering []schema.Turn) {
		// The text PostCompact reports as compact_summary: the fold's last
		// summary turn, else its last checkpoint, else empty. Read here, at the
		// transcript commit, because every layer has reported by now; flush only
		// ever reads the stored value.
		artifacts, compactSummary = markers.AssembleTranscript(commit.receipt)
		stagedCompactionTurns = artifacts
		for _, record := range pendingSteering {
			steering = append(steering, record.turn)
		}
		return artifacts, steering
	}
	commit.resetEnvContextTrackerLocked = func(removed bool) {
		if removed && markers.HasPending() {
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
		for _, turn := range stagedCompactionTurns {
			// A withheld marker announces nothing — no event, no session
			// naming — but the fold-dependent effects still run inside
			// handleCompactionTurnEffects: the in-memory fold stands.
			s.handleCompactionTurnEffects(turn, nil, superseded, commit.publishedRevision, commit.markerWithheld)
		}
		if !commit.markerWithheld {
			s.emitSteeringTurnRecords(pendingSteering)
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
			InFlight: hookInjected + strategyInjected.InFlight,
			Image:    hookInjected + strategyInjected.Image,
		}, strategyReported
	}
	commit.stagedCompactionCount = func() int { return len(pendingCompactionEvents) }
	commit.claimCompactionLocked = func() {
		commit.receipt = skillstate.Claim(s.skills.Lifecycle(), s.id, commit.captured, commit.actualCompaction)
	}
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
	commit.flush = flush
	return ctx, emitFn, commit, foldInjected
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
	closeCtx := s.shutdown.current()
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
	for _, m := range s.getOrCreateGoalStore().CompactionSteering() {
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

// emitSteeringTurnRecords reports the records' EventSteeringInjected events.
func (s *Session) emitSteeringTurnRecords(records []steeringTurnRecord) {
	for _, record := range records {
		s.emit(events.SteeringInjectedData{Text: record.text, Kind: record.kind})
	}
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

	ws, lastGen, lastManifest := s.codeMode.WorkspaceSnapshot()
	s.mu.Lock()
	codeEnabled := s.cfg.CodeMode
	s.mu.Unlock()
	if ws != nil || codeEnabled {
		if headGen, _, err := s.codeMode.WorkspaceStore().LoadHead(); err == nil && headGen != "" {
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

// requestedCompaction is a compaction a client asked for. It is work of the
// session: requests start it or join it, and none of them waits for its end.
type requestedCompaction struct {
	cancel context.CancelFunc
	// done is closed once nothing of the compaction runs.
	done chan struct{}
}

// SetCompactionRunningFunc installs a callback that learns when a requested
// compaction starts and when it is over. serve wires it to Server.SetCompacting.
// Install it before the session takes requests.
func (s *Session) SetCompactionRunningFunc(fn func(running bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.compactionRunning = fn
}

// RequestCompaction starts a compaction for a client, or joins the requested one
// that runs, so a session has at most one. It returns why it cannot start, and
// otherwise nil at once. The compaction goes on until it is done or fails, a Stop
// ends it, or the session closes. A failure is published as a warning; one that
// was ended publishes nothing.
func (s *Session) RequestCompaction() error {
	// The lease outlives the request, whose own ends with its handler: the
	// process stays resident until the compaction is over.
	release, err := s.beginRetirementMutation("turn")
	if err != nil {
		return err
	}
	// Read before mu, which it takes itself.
	refusal := s.compactionRefusal()
	s.mu.Lock()
	switch {
	case s.closingOrClosedLocked():
		refusal = errors.New("session is closed")
	case s.requestedCompaction != nil:
		refusal = nil
	}
	if refusal != nil || s.requestedCompaction != nil {
		s.mu.Unlock()
		release()
		return refusal
	}
	ctx, cancel := context.WithCancel(s.sessionContext())
	compaction := &requestedCompaction{cancel: cancel, done: make(chan struct{})}
	s.requestedCompaction = compaction
	report := s.compactionRunning
	s.sendersWG.Add(1) // under mu and gated on closing, so Close joins it
	s.mu.Unlock()
	if report != nil {
		// Before the answer, so the client that asked finds the work it can stop.
		report(true)
	}
	go func() {
		defer s.sendersWG.Done()
		defer cancel()
		err := s.compact(ctx)
		if report != nil {
			report(false)
		}
		s.mu.Lock()
		// Only now can the next one start, so the reports of two never cross.
		s.requestedCompaction = nil
		s.mu.Unlock()
		if err != nil && ctx.Err() == nil {
			s.emit(events.WarningData{Message: err.Error()})
		}
		release()
		close(compaction.done)
	}()
	return nil
}

// compactionRequested reports a requested compaction that is not over.
func (s *Session) compactionRequested() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requestedCompaction != nil
}

// stopRequestedCompaction ends the running requested compaction, if any, and
// returns once nothing of it runs.
func (s *Session) stopRequestedCompaction() {
	s.mu.Lock()
	compaction := s.requestedCompaction
	s.mu.Unlock()
	if compaction != nil {
		compaction.cancel()
		<-compaction.done
	}
}

// maybeElicitNoteBeforeCompaction implements Variant B of the forced-note
// mechanism: when a compaction is imminent (pressure ≥ CheckpointThreshold) and
// no note is already set, ask the model for the must-keep-verbatim details and pin
// them, so the compaction hands them forward. Runs before ManageContext folds the
// history. Best-effort: a failed elicitation just warns and lets the normal
// compaction proceed.
//
// It skips when a note is already set — the agent's own compact-tool note (or a
// note elicited earlier this cycle) wins and is never overwritten; the slot reopens
// when a winning compaction claims the note at publication
// (claimPinnedNoteLocked), so the next cycle re-elicits fresh facts. It also
// skips when any pending or published-but-undelivered compaction operation
// owns the cycle: the accepted response is recorded once per cycle, so that
// latch is also the first-wins rule for the reload selection — a later
// elicitation can never overwrite the concrete selection the cycle already
// owns, not even with an invalid one.
//
// The note generation is captured BEFORE the elicitor call; the acceptance
// (acceptAutomaticSkillCompaction) is rejected when the note changed or an
// operation appeared mid-elicitation, and persists the elicited response as a
// generation-owned automatic operation before any compaction runs.
func (s *Session) maybeElicitNoteBeforeCompaction(ctx context.Context, history []schema.Turn, sysPromptChars int) {
	if s.contextMgr == nil {
		return
	}
	if s.pinnedNote() != "" {
		return // a note is already set — don't overwrite the agent's (or this cycle's) note
	}
	if s.pendingSkillCompactionSnapshot() != nil {
		return // an operation already owns this compaction cycle — its response is recorded
	}
	_, pressure, prof := s.contextMgr.EstimateStatusFor(history, sysPromptChars)
	if pressure < s.contextMgr.CheckpointThresholdFor(prof) {
		return // no compaction imminent — nothing to capture yet
	}
	// Elicit only over the prefix the compaction will fold into a lossy summary;
	// the most-recent PreserveRecentTurns survive verbatim and need no rescuing.
	preserve := s.contextMgr.PreserveRecentTurns
	cutoff, foldableExists := contextmgr.FoldablePrefix(history, preserve)
	if !foldableExists {
		return // nothing will be folded yet — nothing to capture
	}
	foldable := history[:cutoff]

	// Capture the note generation before the actual elicitor call, so the
	// acceptance can reject a response that raced a note change.
	_, capturedNoteGen := s.pinnedNoteSnapshot()

	inventory := s.advertisedSkillInventory()
	var raw string
	var err error
	if fn := s.elicitNoteFn; fn != nil {
		raw, err = fn(ctx, foldable)
	} else {
		if !s.contextMgr.HasClient() {
			return // no elicitor available (no client) — skip silently
		}
		raw, err = s.contextMgr.ElicitNote(ctx, foldable, skillstate.InventorySummaries(inventory))
	}
	if err != nil {
		s.emit(delivery.BareWarningDataFromError("note elicitation failed", err))
		return
	}
	// Split the selection block from the free-text note and accept both as one
	// generation-owned automatic operation. An invalid selection preserves the
	// note verbatim; a rejected acceptance (stale generation, or an operation
	// that appeared mid-elicitation) records nothing, so a losing attempt
	// writes no metadata. A whitespace-only elicited note pins nothing — the
	// same visible note behavior the pre-persistence elicitor had.
	note, selection := skillstate.ParseReloadElicitation(raw, inventory)
	if strings.TrimSpace(note) == "" {
		note = ""
	}
	if _, err := s.acceptAutomaticSkillCompaction(ctx, capturedNoteGen, note, selection); err != nil {
		s.emit(events.WarningData{Message: "persisting the elicited compaction intent failed: " + err.Error()})
	}
}

func (s *Session) setPinnedNote(note string) {
	s.mu.Lock()
	s.pinnedNoteText = note
	s.pinnedNoteGen++
	s.mu.Unlock()
}

// pinnedNote returns the current agent-authored note (empty if none).
func (s *Session) pinnedNote() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pinnedNoteText
}

// hasFoldableHistory reports whether s.history holds turns older than
// PreserveRecentTurns that a compaction would fold. It simulates the
// in-flight TurnToolResults turn that persistToolResults is guaranteed to
// append before applyPendingForceCompact runs at the round seam.
func (s *Session) hasFoldableHistory() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	preserve := 6
	if s.contextMgr != nil {
		preserve = s.contextMgr.PreserveRecentTurns
	}
	return contextmgr.HasFoldableTurns(s.history, preserve)
}

// pinnedNoteSnapshot returns the current note together with its generation,
// so a fold capturing the note for handoff can later claim exactly what it
// captured (claimPinnedNoteLocked) instead of blindly clearing whatever is
// pinned by then.
func (s *Session) pinnedNoteSnapshot() (note string, gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pinnedNoteText, s.pinnedNoteGen
}

// claimPinnedNoteLocked consumes the pinned note a fold captured at
// generation gen — but only if that is still the live generation: a note set
// (or cleared and re-set) since the capture belongs to the NEXT compaction
// cycle and must survive this fold's claim. Runs inside the publication
// transaction; callers hold s.mu.
func (s *Session) claimPinnedNoteLocked(gen uint64) {
	if s.pinnedNoteGen != gen {
		return
	}
	s.pinnedNoteText = ""
	s.pinnedNoteGen++
}

// restorePinnedNoteLocked puts back the note a fold captured for handoff when
// that fold's transcript commit was withheld: the handoff steering turn the
// claim was spending never landed, so the note must stay durably pending for
// the next cycle, or the metadata save would persist the claim's cleared
// note and a restart would lose it with no surviving record. The rewind is
// guarded exactly like the claim: only the claim's own generation bump may
// be undone — anything else that moved the generation (or a note set since)
// belongs to whoever wrote it and stays theirs. Callers hold s.mu.
func (s *Session) restorePinnedNoteLocked(note string, gen uint64) {
	if s.pinnedNoteGen != gen+1 || s.pinnedNoteText != "" {
		return
	}
	s.pinnedNoteText = note
	s.pinnedNoteGen = gen
}

func (s *Session) steerCompactNotice(msg string, discloseCompact bool, failPrefix string) bool {
	var keys []string
	if discloseCompact {
		var notice string
		notice, keys = s.discloseAutomaticDeferredTools("", []string{"compact_context"}, nil)
		if notice != "" {
			msg += "\n" + notice
		}
	}
	if err := s.steerKindWithSchemaKeys(msg, events.SteeringKindCompactNudge, keys); err != nil {
		s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("%s: %v", failPrefix, err)})
		return false
	}
	return true
}

func (s *Session) fireWarnCompactNudge() bool {
	s.mu.Lock()
	if s.nudgedSinceCompact {
		s.mu.Unlock()
		return false
	}
	s.nudgedSinceCompact = true
	s.mu.Unlock()
	canCompact := s.canInstructTool("compact_context")
	nudge := contextmgr.SelfCompactNudge(canCompact, skillstate.InventoryNames(s.advertisedSkillInventory()))
	if !s.steerCompactNotice(nudge, canCompact, "compact nudge admission failed") {
		s.mu.Lock()
		s.nudgedSinceCompact = false
		s.mu.Unlock()
		return false
	}
	return true
}

func (s *Session) fireEarlyCompactDisclosure(usedTokens int) bool {
	s.mu.Lock()
	if s.nudgedSinceCompact || s.earlyCompactDisclosedSinceCompact {
		s.mu.Unlock()
		return false
	}
	s.earlyCompactDisclosedSinceCompact = true
	s.mu.Unlock()
	msg := contextmgr.EarlyCompactDisclosure(usedTokens, skillstate.InventoryNames(s.advertisedSkillInventory()))
	if !s.steerCompactNotice(msg, true, "early compact disclosure admission failed") {
		s.mu.Lock()
		s.earlyCompactDisclosedSinceCompact = false
		s.mu.Unlock()
		return false
	}
	return true
}

type compactSteerOptions struct {
	allowWarn  bool
	allowEarly bool
	taskSeam   bool
}

// taskResultsCompletedWithRemaining reports whether any successful task_list
// call in results newly transitioned a task to done while actionable tasks
// still remain.
func taskResultsCompletedWithRemaining(results []tool.ExecResult) bool {
	for _, res := range results {
		if res.IsError || res.ToolName != "task_list" {
			continue
		}
		var states []TaskToolState
		if len(res.ToolState) == 0 || json.Unmarshal(res.ToolState, &states) != nil {
			continue
		}
		completedAny := false
		actionableRemain := false
		for _, st := range states {
			if st.Status == taskpkg.TaskDone && st.Settled != nil && *st.Settled {
				completedAny = true
			}
			if st.Status != taskpkg.TaskDone && st.Status != taskpkg.TaskCancelled {
				actionableRemain = true
			}
		}
		if completedAny && actionableRemain {
			return true
		}
	}
	return false
}

// maybeSteerCompact evaluates compaction steering with one history snapshot and
// one context estimate. When allowWarn is set, crossing WarnThreshold emits the
// low-headroom warning nudge. Below that threshold, allowEarly lets foldable
// history trigger a one-time disclosure based on growth since the first
// request of this cycle. Both latches reset on compaction.
func (s *Session) maybeSteerCompact(sysPromptChars int, opts compactSteerOptions) bool {
	if s.contextMgr == nil {
		return false
	}
	if !opts.allowWarn && !s.canInstructTool("compact_context") {
		return false
	}
	s.mu.Lock()
	if s.nudgedSinceCompact {
		s.mu.Unlock()
		return false
	}
	earlyEligible := opts.allowEarly && !s.earlyCompactDisclosedSinceCompact
	if !opts.allowWarn && !earlyEligible {
		s.mu.Unlock()
		return false
	}
	var foldable bool
	if earlyEligible {
		_, foldable = contextmgr.FoldablePrefix(s.history, s.contextMgr.PreserveRecentTurns)
		if !opts.allowWarn && !foldable {
			s.mu.Unlock()
			return false
		}
	}
	hist := append([]schema.Turn{}, s.history...)
	s.mu.Unlock()

	metrics, pressure, prof := s.contextMgr.EstimateStatusFor(hist, sysPromptChars)
	if pressure >= s.contextMgr.WarnThresholdFor(prof) {
		if !opts.allowWarn {
			return false
		}
		return s.fireWarnCompactNudge()
	}
	if !earlyEligible || !foldable || !s.canInstructTool("compact_context") {
		return false
	}
	// An explicit compact_at_percent or model compaction_threshold is the
	// operator's chosen prompt point. Do not add an earlier disclosure on top
	// of it; the configured warn and checkpoint layers still run.
	if s.contextMgr.HasExplicitCompactConfig(prof) {
		return false
	}
	baseline, ok := s.contextMgr.EarlyCompactBaseline(prof, sysPromptChars)
	if !ok {
		return false
	}
	threshold := contextmgr.EarlyCompactThresholdTokens(metrics.Window, baseline, opts.taskSeam)
	if threshold <= 0 || metrics.Used < threshold {
		return false
	}
	return s.fireEarlyCompactDisclosure(metrics.Used)
}

// maybeNudgeSelfCompact injects a one-time steering nudge when pressure crosses
// WarnThreshold. Best-effort: a single large tool result can jump past the
// checkpoint threshold before this fires; the checkpoint/summary fallback is the
// guarantee. The nudge is queued via Steer; the round loop drains it into history
// at the next tool-round seam (injectPostToolSteering), so the agent acts on it at
// its next seam — if the nudging round is the turn's last, it carries to the next
// turn. The latch resets on any compaction. Returns true if it nudged.
//
// Assumes the single per-session turn goroutine: the production caller and the
// latch resets all run on that goroutine, so the unlocked pressure read between
// the latch check and set cannot double-fire.
func (s *Session) maybeNudgeSelfCompact(sysPromptChars int) bool {
	return s.maybeSteerCompact(sysPromptChars, compactSteerOptions{allowWarn: true})
}

// requestForceCompact records that a compaction was requested for the round
// tail. One per round: a second request before the transient is consumed is an
// error so distinct per-round intents are never silently clobbered. This is
// the transient trigger primitive; the compact tool's durable intent is the
// generation-owned operation requestSkillCompaction persists, and a restored
// forced operation re-arms this same transient at resume.
func (s *Session) requestForceCompact(instructions string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.forceRequested {
		return errors.New("a compaction is already pending this round")
	}
	s.forceRequested = true
	s.pendingInstructions = instructions
	return nil
}

// applyPendingForceCompact runs an agent-requested compaction at the tool-round
// tail. The transient round request is only the per-round trigger: it is cleared
// here, but the instructions come from the pending forced operation's owner
// snapshot (retained until publication or terminal cancellation) when one
// exists — never consumed from the transient — so a crash between the tool call
// and this tail cannot lose the steering. A bare transient without an
// operation (the requestForceCompact primitive) keeps its own instructions.
//
// The pending FORCED operation is captured here — this dispatch is its
// REQUESTING caller — and handed to the fold, whose winning publication claims
// exactly that generation. An automatic operation is never captured by this
// path: only the per-request fold that elicited it can claim it. On total
// publication loss, foldWithForceCompact retires the captured forced operation
// (forced_not_published); on conflict the caller's compaction_instructions are
// still intent, not pressure, and losing them without a trace hides real
// steering loss.
func (s *Session) applyPendingForceCompact(ctx context.Context) {
	s.mu.Lock()
	requested := s.forceRequested
	instructions := s.pendingInstructions
	s.forceRequested = false
	s.pendingInstructions = ""
	var captured *schema.SkillCompactionOperation
	if op := s.skills.Lifecycle().PendingCompaction; op != nil && op.Origin == skillstate.OriginForced && op.Phase == skillstate.PhasePending {
		// The persisted owner snapshot wins over the transient copy.
		instructions = op.Instructions
		captured = &schema.SkillCompactionOperation{
			Generation:     op.Generation,
			Origin:         op.Origin,
			Instructions:   op.Instructions,
			NoteGeneration: op.NoteGeneration,
			Selection:      schema.SkillReloadSelection{State: op.Selection.State, Names: slices.Clone(op.Selection.Names), ErrorCode: op.Selection.ErrorCode},
			Phase:          op.Phase,
		}
	}
	s.mu.Unlock()
	if !requested || s.contextMgr == nil {
		return
	}

	// compact_context runs mid-turn, at every round tail, so this can race
	// another ForceCompact/ManageContext publisher (Compact(), the
	// content-filter retry, or the round loop's own ManageContext).
	// foldWithForceCompact retries once against the current history on
	// conflict; on total failure this is a best-effort self-compaction, so
	// the fold's own loss stays silent
	// rather than retrying indefinitely or failing the round — a competing
	// fold already relieved whatever pressure prompted this one. The forced
	// operation's terminal retirement notice (when one was captured) is
	// emitted by the fold driver itself. The
	// caller's compaction_instructions are different: they are intent, not
	// pressure, and the competitor did not honor them, so losing them
	// without a trace hides real steering loss.
	if ok, refusal := s.foldWithForceCompact(ctx, instructions, captured, triggerAuto, false); !ok {
		if strings.TrimSpace(instructions) != "" {
			reason := "a concurrent compaction published first"
			if refusal != nil {
				// The same distinction Compact draws: naming a competitor that
				// does not exist sends the model's next attempt at the same
				// steering into a fold the transcript will refuse again.
				reason = refusal.Error()
			}
			s.emit(events.WarningData{Message: "compact_context instructions were not applied — " + reason + ": " + instructions})
		}
		return
	}

	s.maybeAutoSave()
}

// takeForceRequest consumes a pending force request (called once at the round tail).
func (s *Session) takeForceRequest() (instructions string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.forceRequested {
		return "", false
	}
	instructions = s.pendingInstructions
	s.forceRequested = false
	s.pendingInstructions = ""
	return instructions, true
}

// ctxHost adapts a *Session to the contextmgr.Host seam. contextmgr.Host
// requires exported methods (a Go interface with unexported methods can only be
// satisfied within its own package), but the session-side primitives behind
// them — emit, withResponseSideEffects — are deliberately internal. The adapter
// bridges the two: it exposes the exported method set contextmgr needs without
// growing Session's public surface.
type ctxHost struct{ s *Session }

var _ contextmgr.Host = (*ctxHost)(nil)

// Emit forwards an event to the session's emitter.
func (h *ctxHost) Emit(_ events.EventKind, data events.EventData) { h.s.emit(data) }

// WithResponseSideEffects runs fn under the session's response side-effect lock.
func (h *ctxHost) WithResponseSideEffects(ctx context.Context, fn func()) error {
	return h.s.withResponseSideEffects(ctx, fn)
}

// StateDir returns the session's configured state directory.
func (h *ctxHost) StateDir() string { return h.s.StateDir() }

// ID returns the session's identifier.
func (h *ctxHost) ID() string { return h.s.ID() }

// Profile returns the session's current provider profile.
func (h *ctxHost) Profile() *provider.Profile { return h.s.Profile() }

// ContextMetrics describes the estimated current context size, all in tokens.
// It is an alias for schema.ContextMetrics so the type that callers (the hub
// and serve.go) already consume off package agent stays identical after the
// underlying struct moved to schema.
type ContextMetrics = schema.ContextMetrics

// ContextStatus returns one snapshot's estimated context use and pressure.
//
// The history copy is shallow: the new slice shares each turn's nested values.
// That is safe under the existing invariant that published turns are replaced,
// not mutated in place. ContextStatus relies on that same invariant and does
// not introduce a stronger immutability guarantee.
//
// The snapshot is taken under s.mu's read lock and the estimate runs after the
// unlock. The lock is a reader, not a writer, because the sample must not exclude
// the emit path's provenance read: on a read/write lock a pending writer blocks new
// readers, so an exclusive sample here stalls every concurrent emit for the whole
// sample. The context manager's own lock is taken inside this one (ObserveHistory),
// and contextmgr never calls back into Session, so the pair has no reverse edge to
// cycle on.
func (s *Session) ContextStatus() (ContextMetrics, float64) {
	if s.contextMgr == nil {
		return ContextMetrics{}, 0
	}
	s.mu.RLock()
	// Copy only the turns the manager has not walked: an append leaves the
	// revision alone, so the ordinary post-append sample copies the appended
	// tail rather than the transcript. The copy was the largest part of a
	// sample's cost at scale (8.24 MB of 8.96 MB at 10,000 turns), and its only
	// purpose is to let the estimate run unlocked.
	covered, _ := s.contextMgr.ObserveHistory(s.historyRevision, len(s.history))
	var hist []schema.Turn
	if covered < len(s.history) {
		hist = append([]schema.Turn{}, s.history[covered:]...)
	}
	histLen := len(s.history)
	revision := s.historyRevision
	s.mu.RUnlock()
	// The manager holds the profile that answered the last round (a fallback
	// replaces it), so its window, usage and source come from one snapshot.
	metrics, pressure, profile, ok := s.contextMgr.EstimateStatusForHistory(hist, histLen, 0, revision)
	if !ok {
		// The memo could not answer for the whole history. Take the copy and ask
		// again rather than report a prefix.
		s.mu.RLock()
		hist = append([]schema.Turn{}, s.history...)
		histLen = len(s.history)
		revision = s.historyRevision
		s.mu.RUnlock()
		metrics, pressure, profile, _ = s.contextMgr.EstimateStatusForHistory(hist, histLen, 0, revision)
	}
	_, metrics.WindowSource = budgetingWindow(profile)
	return metrics, pressure
}

// budgetingWindow is the window a session on profile budgets against and where
// it came from: the profile's own window, or the context manager's assumed one
// when the model's is unknown.
func budgetingWindow(profile *provider.Profile) (window int, source string) {
	if profile == nil {
		return 0, ""
	}
	window, _ = contextmgr.EffectiveWindow(profile)
	return window, profile.ContextWindowSource()
}

// contextMetrics returns the estimated context use for this session. Each call
// takes one full sample.
func (s *Session) contextMetrics() ContextMetrics {
	metrics, _ := s.ContextStatus()
	return metrics
}

// repairOrphanedToolResults captures, repairs, and publishes s.history under
// ONE critical section: a turn appended concurrently is either inside the
// captured history (and so preserved by the repair) or lands after the
// publish, and a fold publishing concurrently either wins before the capture
// (so the repair operates on its result) or conflicts on the revision this
// bump moves (a snapshot/repair/replace split across two lock acquisitions
// would drop concurrent appends and clobber concurrent publishes). ctx
// scopes only the post-repair watch-send retry; boundary callers with no
// turn context pass context.Background().
func (s *Session) repairOrphanedToolResults(ctx context.Context, reason string) int {
	if hook := s.cfg.testOnly.beforeHistoryRepairPublish; hook != nil {
		hook()
	}
	s.mu.Lock()
	repaired, repairs, insertedAt := conversation.RepairOrphanedToolResults(s.history)
	if repairs > 0 {
		s.history = repaired
		// A synthetic turn spliced at or before the N4 boundary shifts every
		// in-flight turn right by one, so the boundary moves with them —
		// atomically with the mutation, in this same locked section. The
		// image-ownership baseline moves by the same rule. "At or before" is
		// deliberate: a synthetic landing exactly at the boundary completes
		// the pre-boundary call it repairs (a call at or after the boundary
		// always yields a synthetic strictly past it), so the boundary must
		// still move past the insertion. insertedAt ascends in post-repair
		// coordinates, matching this incremental comparison.
		s.turnBoundaries.Grow(insertedAt, true)
		// Repair splices a synthetic turn wherever the orphaned tool call
		// was, not just at the end — a fold snapshotted before this must not
		// be able to publish over it.
		s.bumpHistoryRevisionLocked()
	}
	s.mu.Unlock()

	if repairs > 0 {
		msg := fmt.Sprintf("Recovered %d interrupted tool call(s)", repairs)
		if reason != "" {
			msg += ": " + reason
		}
		s.emit(events.WarningData{Message: msg})
		s.maybeAutoSave()
		s.retryPendingCallerWatchSendsAfterRepair(ctx)
	}
	return repairs
}

func (s *Session) retryPendingCallerWatchSendsAfterRepair(ctx context.Context) {
	if err := s.drainPendingWatchSends(ctx); err != nil {
		s.emit(events.WarningData{Message: "watch send retry after history repair failed: " + err.Error()})
	}
}

// hydrateResidentTurns copies the resident turns a structural predicate matches
// and hydrates the copies outside the session lock. A reader that needs payloads
// captures the turns it will read instead of reading the transcript under s.mu.
func (s *Session) hydrateResidentTurns(match func(schema.Turn) bool) []schema.Turn {
	s.mu.Lock()
	var matched []schema.Turn
	for _, turn := range s.history {
		if match(turn) {
			matched = append(matched, turn)
		}
	}
	s.mu.Unlock()
	return s.hydration.HydrateTurnsBestEffort(s.TranscriptPath(), s.stateDir, matched)
}

// hydrateResidentTurn is hydrateResidentTurns for a reader that needs one turn:
// the first resident match, or the newest when newest is set.
func (s *Session) hydrateResidentTurn(newest bool, match func(schema.Turn) bool) (schema.Turn, bool) {
	s.mu.Lock()
	index := -1
	for offset := range len(s.history) {
		i := offset
		if newest {
			i = len(s.history) - 1 - offset
		}
		if match(s.history[i]) {
			index = i
			break
		}
	}
	if index < 0 {
		s.mu.Unlock()
		return schema.Turn{}, false
	}
	turn := s.history[index]
	s.mu.Unlock()
	return s.hydration.HydrateTurnsBestEffort(s.TranscriptPath(), s.stateDir, []schema.Turn{turn})[0], true
}

// stubResidentHistoryLocked releases every decoded payload from the hydration
// memo, then reduces every eligible resident turn to its priced residue through
// the context manager. Callers hold attentionMu and s.mu, the order every
// transcript writer follows; the sweep runs at the processed boundary alone, so
// a turn still in flight is either absent from history or inside the recent
// tail, and no floor argument is needed.
//
// The memo reset comes first so the turn that just finished is over and its
// decoded payloads go before the next turn's stubs arrive: what stays resident
// between turns is the stubs, and hydration re-decodes each stub once for the
// turn that asks. The returned count is how many turns were reduced.
func (s *Session) stubResidentHistoryLocked(res registry.Resolved) int {
	s.hydration.Reset()
	if s.contextMgr == nil {
		return 0
	}
	cutoff, _ := contextmgr.FoldablePrefix(s.history, s.contextMgr.PreserveRecentTurns)
	if cutoff <= 0 {
		return 0
	}
	return s.contextMgr.StubResidentHistory(s.history, cutoff, res, s.profile)
}
