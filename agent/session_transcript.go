package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/transcriptsearch"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// SessionStart hooks can produce turns before the prompt and initial task
// list are ready for the transcript header. Until attachment the recorder
// holds those turns; a write that requires sync must instead report failure.
// Once attached, even a nil writer is a decision: a stateless session can
// discard its transcript entries without retaining them for its lifetime.

// writeTranscriptLocked records t in the transcript through the buffered door
// with attentionMu held, holding t if the transcript writer is not yet
// attached. Callers such as the fold publication transaction commit entries
// under the same attentionMu hold that decided the publish, so no other
// writer's entry can interleave between the publish and the fold's compaction
// markers.
func (s *Session) writeTranscriptLocked(t schema.Turn) error {
	_, err := s.recordTranscriptLocked(t, transcript.DoorBuffered, transcript.PlaceSession)
	return err
}

// recordedUsage is the part of a turn's usage that the transcript keeps. The
// per-item attribution OpenAI attaches names every item in the context, and only
// the ATIF export reads it, so only a session that exports records it. The raw
// map is shared with the response, so it is copied before the key is dropped.
func (s *Session) recordedUsage(u llm.Usage) llm.Usage {
	if _, ok := u.Raw["attribution"]; !ok || s.exportsATIF() {
		return u
	}
	u.Raw = maps.Clone(u.Raw)
	delete(u.Raw, "attribution")
	return u
}

// recordTranscriptLocked is the one door every session write to its transcript
// but a compaction's (recordCommitLocked) goes through, with attentionMu held:
// it stamps the entry with the session's configured model, holds a write
// through any door but the synced one made before the writer is attached (see
// holdTurnUntilTranscriptReady; the synced door refuses one instead), and
// otherwise appends through door with the given placement, reporting whether
// the entry was recorded. A held turn reports not recorded, with no error.
// Results the disk still refuses refuse the entry too: it is written behind
// them or not at all.
func (s *Session) recordTranscriptLocked(t schema.Turn, door transcript.Door, place transcript.Placement) (transcript.Record, error) {
	t = s.withEntryModel(t)
	t.Usage = s.recordedUsage(t.Usage)
	if door == transcript.DoorSynced {
		s.mu.Lock()
		ready := s.recorder.Ready()
		s.mu.Unlock()
		if !ready {
			return transcript.Record{}, errors.New("transcript not ready: a synced write cannot be held before attach")
		}
	} else if s.holdTurnUntilTranscriptReady(t) {
		return transcript.Record{}, nil
	}
	if err := s.recordOwedResultsLocked(); err != nil {
		if refused, ok := errors.AsType[refusedEntryError](err); ok {
			err = refusedEntryError{error: refused, entry: t}
		}
		return transcript.Record{}, err
	}
	return s.appendTranscriptLocked(t, door, place)
}

// appendTranscriptLocked is the append of recordTranscriptLocked: it writes t to
// the attached writer and keeps the session's account of what is recorded. The
// caller holds attentionMu.
func (s *Session) appendTranscriptLocked(t schema.Turn, door transcript.Door, place transcript.Placement) (transcript.Record, error) {
	writer := s.attachedTranscript()
	rec, err := writer.Record(t, transcript.RecordOptions{Door: door, Place: place})
	if err != nil && writer.Poisoned() {
		// The writer refuses everything from here: a served session stops.
		_ = s.failClosed(errTranscriptRefusesRecords())
	}
	if err != nil && !rec.Recorded && !writer.Closed() && !errors.Is(err, transcript.ErrUnencodable) {
		err = refusedEntryError{error: err, entry: t}
	}
	if door == transcript.DoorSynced && rec.Recorded && err == nil {
		s.diskTookEntry()
	}
	s.mu.Lock()
	s.noteRecordedLocked(rec)
	s.mu.Unlock()
	if rec.Recorded {
		s.publishTranscriptLocked(rec.Offset + rec.Length)
	}
	return rec, err
}

// recordCommitLocked records a compaction's turns through the transcript's
// commit door: all of them or none. The caller holds attentionMu and publishes
// the recorded length.
func (s *Session) recordCommitLocked(turns []transcript.Placed) error {
	ready := make([]transcript.Placed, 0, len(turns))
	for _, placed := range turns {
		placed.Turn = s.withEntryModel(placed.Turn)
		placed.Turn.Usage = s.recordedUsage(placed.Turn.Usage)
		if !s.holdTurnUntilTranscriptReady(placed.Turn) {
			ready = append(ready, placed)
		}
	}
	if len(ready) == 0 {
		return nil
	}
	writer := s.attachedTranscript()
	records, err := writer.RecordCommit(ready)
	if err != nil && writer.Poisoned() {
		// The writer refuses everything from here: a served session stops.
		_ = s.failClosed(errTranscriptRefusesRecords())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range records {
		s.noteRecordedLocked(rec)
	}
	return err
}

// withEntryModel stamps t with the model the session is configured with, so
// the entry's usage can be priced from the entry alone, unless t already
// names one.
func (s *Session) withEntryModel(t schema.Turn) schema.Turn {
	// TurnToolResults carrying code-mode sub-LM usage leave Model empty so
	// transcriptindex sums Usage without clobbering the span's model identity.
	if t.Kind == schema.TurnToolResults && len(t.CodeCalls.Slice()) > 0 {
		return t
	}
	if t.Model == "" {
		if profile := s.currentProfile(); profile != nil {
			t.Model = profile.Model()
		}
	}
	return t
}

// writeTranscriptDurableLocked records t in the transcript through the durable
// door with attentionMu held, fsyncing an attached writer before returning (and
// holding t if the transcript writer is not yet attached). Callers such as
// appendTurnAfterTranscriptWrite invoke it inside their attentionMu hold and
// drain retained-entry warnings once the lock releases.
func (s *Session) writeTranscriptDurableLocked(t schema.Turn) error {
	_, err := s.recordTranscriptLocked(t, transcript.DoorDurable, transcript.PlaceSession)
	return err
}

// writeTranscriptDeferredLocked records a turn whose fsync is left to the
// writer's SyncInterval gate: a failed write still rolls back and reports, so
// the turn is recorded or not recorded exactly as through the durable door,
// but a recorded turn is not fsynced on its own. It is the per-round door —
// the assistant turn — because a turn with many tool rounds would otherwise
// pay one fsync per round. The debt is settled by the end of the interval, an
// earlier synced write (the turn's completion, a delivered message, a terminal
// job result), or Close. A power crash can drop what the interval
// still covers; a process crash drops nothing handed to the OS.
//
// A turn whose loss a reader would see needs the durable or synced door
// instead: this one promises recorded, not durable.
func (s *Session) writeTranscriptDeferredLocked(t schema.Turn) error {
	_, err := s.recordTranscriptLocked(t, transcript.DoorDeferred, transcript.PlaceSession)
	return err
}

// writeTranscriptSyncedLocked is the durability owner's write: it records AND
// establishes durability, returning an error unless the entry is both a record
// and synced. Durability owners (the environment producer, skill carriers,
// delivery-commit records, client-mutation recovery, steering, the delegate
// seed) use it through the pair helper; ordinary producers use
// writeTranscriptDurableLocked and never inspect durability.
//
// Unlike the other doors it does NOT hold a turn before the transcript is
// attached: a held turn is neither recorded nor synced, and the flush at attach
// is a buffered append, so returning nil would tell an owner a turn is durable
// that a crash before attach would lose. A pre-attach synced write is an error
// the owner keeps its obligation pending on. (No production owner runs before
// attach — the tracker guard and the delegate seed's read-back both preclude it
// — so this is a fail-closed guard, not a live path.)
func (s *Session) writeTranscriptSyncedLocked(t schema.Turn) error {
	_, err := s.recordTranscriptLocked(t, transcript.DoorSynced, transcript.PlaceSession)
	return err
}

func (s *Session) attachedTranscript() *transcript.Writer {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.transcript
}

// drainTranscriptWarnings formats every pending retained-entry diagnostic and
// hands it to sink. A retained entry (whole line in the file, no fsync) is a
// record the durable append committed and returned nil for, so its sync failure
// reaches a client only here. The one formatter serves all three sinks (the two
// write-site emits and the pre-SESSION_START buffer). Emitting MUST run outside
// attentionMu and s.mu: an EventWarning fires the notification hook, which takes
// locks a transcript write is holding — the emit sinks call this after the
// locks release.
func (s *Session) drainTranscriptWarnings(sink func(events.WarningData)) {
	for _, err := range s.attachedTranscript().DrainWarnings() {
		sink(events.WarningData{Message: fmt.Sprintf("transcript write failed: %v", err)})
	}
}

// surfaceTranscriptWarnings emits every pending retained-entry diagnostic. Its
// callers have already released the transcript locks.
func (s *Session) surfaceTranscriptWarnings() {
	s.drainTranscriptWarnings(func(w events.WarningData) { s.emit(w) })
	s.announceFailClosed()
}

// surfaceTranscriptWarningsOn is surfaceTranscriptWarnings for a caller that owns
// the sink its diagnostics must reach.
//
// A poisoned transcript retains a diagnostic for every append it refused, so a
// hook completion recorded on a close publication bound would publish a burst of
// warnings -- and the ordinary warning path fires the Notification hook for each
// of them, re-entering the dispatcher whose own write just failed. The sink the
// caller supplied is the diagnostic path, which cannot do that.
func (s *Session) surfaceTranscriptWarningsOn(bound context.Context, warn func(events.WarningData)) {
	s.drainTranscriptWarnings(warn)
	s.announceFailClosedOn(bound)
}

func (s *Session) closeAttachedTranscript() error {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	// The last chance to record what a turn did and how it ended: resume would
	// call its results unknown, and a turn left open interrupted. A poisoned
	// writer refuses this too, and leaves that turn to the next restore.
	_ = s.recordOwedResultsLocked()
	_ = s.recordOwedCompletionLocked()
	if s.clientMutations != nil {
		_ = s.clientMutations.SaveUnsaved()
	}
	return s.attachedTranscript().Close()
}

// holdTurnUntilTranscriptReady queues t and reports true when the session has
// not yet reached attachTranscript, or is served and waits to create the
// transcript it lacks: it runs no turn meanwhile, so what it queues is little.
// The caller snapshots the attached writer under the same session lock after
// this readiness check.
func (s *Session) holdTurnUntilTranscriptReady(t schema.Turn) bool {
	served := s.servedByDaemon()
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.recorder.Hold(t, served)
}

// attachTranscript installs the session's transcript writer and releases the
// turns recorded before it existed. It is the single readiness transition and
// must run on every construction path, including the ones that produce no
// writer: w is nil for a session with no state directory and for one whose
// writer could not be opened, and marking those ready is what stops their turns
// accumulating for the session's lifetime.
func (s *Session) attachTranscript(w *transcript.Writer, existing *transcript.Entries) {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	// Buffered, not emitted directly (kata et0x): construction always attaches
	// before its caller's emitSessionStartEnvelope, so SESSION_START has not
	// fired yet — same reasoning as the NewSession transcript-create-failed
	// warning above it in the buffer's doc comment.
	s.attachTranscriptLocked(w, existing, func(warning events.WarningData) {
		s.pendingTranscriptWarnings = append(s.pendingTranscriptWarnings, warning)
	})
}

// attachTranscriptLocked is attachTranscript with attentionMu held. It tells
// warn about every write that failed. What was recorded before a transcript that
// could not be created stays held for the one createMissingTranscript creates.
func (s *Session) attachTranscriptLocked(w *transcript.Writer, existing *transcript.Entries, warn func(events.WarningData)) {
	s.mu.Lock()
	s.setTranscriptLocked(w)
	s.announcements.Seed(existing)
	held := s.recorder.Attach()
	s.mu.Unlock()
	s.registerTranscriptFrontier()
	for _, t := range held {
		rec, err := w.Record(t, transcript.RecordOptions{Door: transcript.DoorBuffered, Place: transcript.PlaceSession})
		s.mu.Lock()
		s.noteRecordedLocked(rec)
		s.mu.Unlock()
		if err != nil {
			warn(events.WarningData{Message: fmt.Sprintf("transcript write failed: %v", err)})
		}
	}
	s.publishTranscriptLocked(w.RecordedLength())
	// A replayed append whose whole line landed but did not sync returned nil
	// and queued its diagnostic on the writer.
	s.drainTranscriptWarnings(warn)
}

// createMissingTranscript creates the transcript that could not be created at
// launch, as launch would have, with what the session recorded since. It does
// nothing for a session that lacks none.
func (s *Session) createMissingTranscript() error {
	var warnings []events.WarningData
	err := func() error {
		s.attentionMu.Lock()
		defer s.attentionMu.Unlock()
		s.mu.Lock()
		hdr, missing := s.recorder.MissingHeader()
		s.mu.Unlock()
		if !missing {
			return nil
		}
		w, err := s.createNewTranscript(hdr)
		if err != nil {
			return fmt.Errorf("create transcript: %w", err)
		}
		s.mu.Lock()
		s.recorder.Created()
		s.mu.Unlock()
		s.attachTranscriptLocked(w, nil, func(w events.WarningData) { warnings = append(warnings, w) })
		return nil
	}()
	for _, warning := range warnings {
		s.emit(warning)
	}
	return err
}

// transcriptPath builds the path to a transcript JSONL file.
func transcriptPath(bucketDir, sessionID string) string {
	return schema.SessionTranscriptPath(bucketDir, sessionID)
}

// ResumeHistory extracts the history needed for session resume from transcript entries.
// If a compaction turn (CHECKPOINT or SUMMARY) exists, returns [last compaction turn, ...subsequent turns].
// Otherwise returns all turns.
func ResumeHistory(entries []transcript.Entry) []schema.Turn {
	all := transcript.EntriesOf(entries)
	return conversation.Resume(all, verifiedAttention(all)).Turns
}

// A corrupt ledger cannot authorize any omissions from history. The ledger's
// own reader reports the error. Skip the fold entirely for ordinary histories.
func verifiedAttention(entries *transcript.Entries) conversation.VerifiedAttention {
	for _, entry := range entries.All() {
		if entry.Turn.AttentionID == "" {
			continue
		}
		fold, err := attentionfold.Extend(attentionfold.New(), entries.All())
		if err != nil {
			break
		}
		return conversation.VerifiedAttention{Generations: fold.ResumeGenerations, Messages: fold.Content}
	}
	return conversation.VerifiedAttention{}
}

// DelegateFamilyEdge is one committed delegate descriptor from a root session's
// delegates journal. A failed initial construction can explain an absent
// child, but never removes its descriptor or ownership claim.
type DelegateFamilyEdge struct {
	DelegateID                string
	OwnerSessionID            string
	ChildSessionID            string
	ParentDelegateID          string
	VisibleSessionID          string
	TranscriptRef             string
	ACPHarness                string
	InitialConstructionFailed bool
}

// DelegateFamilyJournal is the committed portion of one root's delegates
// journal. Torn reports an unterminated trailing batch: the committed prefix
// is still decoded, but the file is incomplete and must not be treated as a
// complete membership record.
type DelegateFamilyJournal struct {
	Edges []DelegateFamilyEdge
	Torn  bool
}

// DelegateTranscriptRefChildID decodes a committed delegate descriptor's
// transcript ref and returns the child session ID it names. It applies the
// same linkage check as bootstrap restore: the ref must parse and name the
// descriptor's child session.
func DelegateTranscriptRefChildID(ref string) (string, bool) {
	_, childID, err := transcriptsearch.DecodeRef(ref)
	if err != nil {
		return "", false
	}
	return childID, true
}

// ReadDelegateFamilyJournal reads the committed delegate descriptors of rootID's
// journal without creating, repairing, truncating or appending to it. A missing
// journal is an empty complete journal. A torn trailing batch returns the
// committed edges with Torn set. Unreadable journals, malformed committed
// batches and invalid transitions are errors.
func ReadDelegateFamilyJournal(ctx context.Context, stateDir, rootID string) (DelegateFamilyJournal, error) {
	return ScanDelegateFamilyJournal(ctx, stateDir, rootID, nil)
}

// ScanDelegateFamilyJournal lets background discovery pause even within a wide
// batch while keeping the same journal descriptor and private fold state.
// With a non-nil pause it can return a verified prefix of a growing journal.
// Use ReadDelegateFamilyJournal for the final ownership check.
func ScanDelegateFamilyJournal(ctx context.Context, stateDir, rootID string, pause func()) (DelegateFamilyJournal, error) {
	if err := schema.ValidateSessionID(rootID); err != nil {
		return DelegateFamilyJournal{}, err
	}
	if strings.TrimSpace(stateDir) == "" {
		return DelegateFamilyJournal{}, errors.New("delegate family journal requires a state directory")
	}
	if err := ctx.Err(); err != nil {
		return DelegateFamilyJournal{}, err
	}
	path := schema.SessionDelegateJournalPath(stateDir, rootID)
	f, err := execenv.OpenRegularBeneathRoot(path, stateDir)
	if errors.Is(err, os.ErrNotExist) {
		return DelegateFamilyJournal{}, nil
	}
	if err != nil {
		return DelegateFamilyJournal{}, fmt.Errorf("delegate family journal %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	state, diagnostics, err := delegatestore.FoldFamilyFile(ctx, f, pause)
	if err != nil {
		return DelegateFamilyJournal{}, fmt.Errorf("delegate family journal %s: %w", path, err)
	}
	edges := make([]DelegateFamilyEdge, 0, len(state))
	for delegateID, aggregate := range state {
		if err := ctx.Err(); err != nil {
			return DelegateFamilyJournal{}, err
		}
		if aggregate == nil {
			return DelegateFamilyJournal{}, fmt.Errorf("delegate family journal %s has an empty delegate aggregate", path)
		}
		descriptor := aggregate.Descriptor
		outcome := aggregate.LatestOutcome
		packet := aggregate.LatestPacket
		edges = append(edges, DelegateFamilyEdge{
			DelegateID:       delegateID,
			OwnerSessionID:   descriptor.OwnerSessionID,
			ChildSessionID:   descriptor.ChildSessionID,
			ParentDelegateID: descriptor.ParentDelegateID,
			VisibleSessionID: descriptor.VisibleSessionID,
			TranscriptRef:    descriptor.TranscriptRef,
			ACPHarness:       descriptor.ACPHarness,
			InitialConstructionFailed: descriptor.ACPHarness == "" && aggregate.Generation == 1 &&
				aggregate.Trigger == delegatestore.TriggerInitial && aggregate.Phase == delegatestore.PhaseClosed &&
				aggregate.NotResumableReason == "construction_failed" && packet != nil && packet.Kind == delegatestore.PacketTerminalError &&
				outcome != nil && outcome.Status == delegatestore.OutcomeFailed && outcome.Reason == "construction_failed",
		})
	}
	slices.SortFunc(edges, func(a, b DelegateFamilyEdge) int {
		return cmp.Or(cmp.Compare(a.ChildSessionID, b.ChildSessionID), cmp.Compare(a.DelegateID, b.DelegateID))
	})
	return DelegateFamilyJournal{Edges: edges, Torn: diagnostics.TornTail}, nil
}

// refuseOnCurrentUnhealthyTranscript decides the refusal on the writer attached
// now, and treats a refusal as final only when that writer is still attached at
// a fresh s.mu read.
//
// A reopen publishes its replacement under s.mu and closes the writer it
// replaced after releasing s.mu, so a gate that sampled the old writer can read
// it closed or still poisoned from a partial tail the reopen already cut off.
// Discarding a refusal from a writer that is no longer attached is what keeps
// that stale sample from refusing a healthy session.
//
// Each retry requires a completed replacement: reopens install freshly opened
// writers and never re-attach an old one, so each pass decides on a new writer
// generation, and the gate never reopens anything itself. The decision reads the
// writer's own lock outside s.mu; a close after a healthy decision is the
// pre-existing stale read that the next round's gate re-samples.
func (s *Session) refuseOnCurrentUnhealthyTranscript() error {
	writer := s.attachedTranscript()
	for {
		if hook := s.cfg.testOnly.turnGateSampledTranscript; hook != nil {
			hook(writer)
		}
		refusal := s.refuseOnUnhealthyTranscript(writer)
		if refusal == nil {
			return nil
		}
		current := s.attachedTranscript()
		if current != writer {
			writer = current
			continue
		}
		if errors.Is(refusal, transcript.ErrWriterPoisoned) {
			if failedClosed := s.failClosed(refusal); failedClosed != nil {
				refusal = failedClosed
			}
		}
		return refusal
	}
}

// refuseBeforeClaimingOnUnhealthyTranscript reports why a durable claim must not
// be taken when the transcript has stopped accepting records. The turn loop's
// own gate refuses too, but by then the caller has already claimed its mutation
// or taken the queue head, and a claim spent on a turn that never runs has to be
// given back before its message can run once the transcript records again. This
// is the first of two guards: poisoning can land between this read and that
// gate, which is why both callers also give the claim back when the loop refuses.
//
// Unlike the loop's gate it settles nothing and emits no end of input: at these
// entry points no turn has begun and no input has been published, so there is
// no processing boundary to close and no subscriber waiting to hear this input
// end. A session that failed closed does show its one diagnostic here, since a
// refused claim never reaches the loop's gate. Its callers only reach it when
// they have work in hand, so an idle wake against a dead transcript still
// stands down quietly.
func (s *Session) refuseBeforeClaimingOnUnhealthyTranscript() error {
	s.failClosedOnUnhealthyTranscript()
	refusal := s.refuseOnUnhealthyTranscript(s.attachedTranscript())
	s.announceFailClosed()
	return refusal
}

// refuseOnUnhealthyTranscript is refuseBeforeClaimingOnUnhealthyTranscript for a
// writer the caller already sampled: it reports why a durable claim must not be
// taken when the writer will not accept the turn's records -- poisoned, or
// closed, whose ordinary appends are silent no-ops. It reads only the writer's
// own lock, so a claim inside the mutation-store serializer can decide the
// refusal without waiting on Session.mu: the serializer never waits on s.mu, and
// a Session.mu holder that then reaches the serializer would deadlock. Nil-safe,
// like the writer's own doors -- a session with no state directory has no writer
// and so nothing to refuse.
//
// Both facts are decided here rather than only at the announcement, because the
// claim commits durable state -- the active turn, the queue entry, the budget
// slot -- before that. A closed writer refused only at the announcement would be
// claimed, handed back and woken on every wake, committing and fsyncing twice
// each time.
//
// The read is as tight as the lock order allows, but it is not atomic with the
// claim's commit: the writer's lock and the store's are different resources, and
// holding the writer's across the commit would invert their order. A poisoning
// that lands between this read and the commit is therefore still possible; what
// the claim guarantees is that the refusal and the claim decision see one
// generation, and both claim callers give the claim back when the turn loop then
// refuses it.
//
// A session that failed closed refuses first, with its own reason. Deciding to
// fail closed happens elsewhere (failClosedOnUnhealthyTranscript, the write
// door): this read is lock-free, so it stays safe inside the serializer.
func (s *Session) refuseOnUnhealthyTranscript(writer *transcript.Writer) error {
	if refusal := s.failedClosedRefusal(); refusal != nil {
		return refusal
	}
	if writer.Poisoned() {
		return errTranscriptRefusesRecords()
	}
	if writer.Closed() {
		return errTranscriptClosed()
	}
	return nil
}

// errTranscriptRefusesRecords is the single answer both poisoned-transcript
// guards give, so a caller sees one error whichever guard produced it.
func errTranscriptRefusesRecords() error {
	return fmt.Errorf("session transcript stopped accepting records: %w", transcript.ErrWriterPoisoned)
}

// transcriptRefusal is the single decision every site that a transcript can
// refuse makes: it maps the writer's own refusal -- poisoned or closed, from a
// door that returned one or from a sampled writer -- to the session's answer, and
// returns nil for anything else, including a store failure.
//
// One function, deliberately. This change has needed it three times: a claim
// boundary that refused a closed writer without the matching gate, two post-run
// give-backs that knew only poison, and now the user-input append. Each instance
// was the same class, and each was found only after the previous one was fixed,
// because the sites asked the question in their own words. There is one answer
// now: ask this.
func transcriptRefusal(cause error) error {
	if cause == nil {
		return nil
	}
	if errors.Is(cause, ErrTranscriptFailedClosed) {
		return cause
	}
	if errors.Is(cause, transcript.ErrWriterPoisoned) {
		return errTranscriptRefusesRecords()
	}
	if errors.Is(cause, transcript.ErrWriterClosed) {
		return errTranscriptClosed()
	}
	return nil
}

// errWhileHealthyRefuses is transcriptRefusal under the name the writer door's
// callers use, kept because the door hands back the writer's own sentinel.
func errWhileHealthyRefuses(cause error) error {
	return transcriptRefusal(cause)
}

// errTranscriptClosed is the closed-writer answer: the writer will not record
// the turn, but nothing was poisoned, so it is not reported as if it had been.
func errTranscriptClosed() error {
	return fmt.Errorf("session transcript is closed: %w", transcript.ErrWriterClosed)
}

// transcriptRefusedClaim reports whether a claim's error is the transcript's own
// refusal rather than a store failure. It is transcriptRefusal as a predicate, so
// a site that only branches cannot ask a different question than a site that
// reports: a claim site that classified only the poisoned one would take a closed
// writer's refusal for a write failure, stand down quietly, and leave the claim
// to be retried on every wake.
func transcriptRefusedClaim(err error) bool {
	return transcriptRefusal(err) != nil
}

// transcriptRefusalForWrite is transcriptRefusal for a write that has just run.
// The door's error is the writer's refusal when the writer was already refusing,
// but when THIS write is what broke the writer the error carries the cause (a
// partial line), not the sentinel -- a partial append poisons the writer rather
// than returning ErrWriterPoisoned. The post-write state is therefore part of the
// same decision, asked the same way: refusing. It is stable by then, because the
// failed write is what set it, under the writer's own lock.
func (s *Session) transcriptRefusalForWrite(writeErr error) error {
	if refusal := transcriptRefusal(writeErr); refusal != nil {
		return refusal
	}
	if writeErr == nil {
		return nil
	}
	return s.refuseOnUnhealthyTranscript(s.attachedTranscript())
}

// appendTurnWithTranscriptMessage keeps the live model context and the durable
// semantic transcript distinct when a tool exposes explicitly private evidence.
func (s *Session) appendTurnWithTranscriptMessage(kind schema.TurnKind, live, persisted llm.Message) {
	t := schema.NewTurn(kind, live)
	persistedTurn := t
	persistedTurn.Message = persisted
	s.recordTurn(t, persistedTurn)
}

// appendTurnAfterTranscriptWrite runs one durability-first history-append/
// transcript-write pair atomically under attentionMu: write commits the
// turn's transcript entry (attentionMu already held — use the Locked write
// variants), and appendLocked appends it to s.history, plus any flags that
// must travel with the append, under s.mu. Holding attentionMu across the
// pair keeps it whole relative to a fold's publication transaction: the pair
// lands either entirely before the publish — the turn is in the fold's
// snapshot or merged tail, and its pre-marker entry
// gets a post-marker copy — or entirely after it, where its entry follows
// the markers on its own. A half-done pair could otherwise leave a
// pre-marker entry for a turn the publish never saw (lost on restart) or a
// post-marker entry racing the transaction's own tail rewrite (duplicated on
// restart). On write error nothing is appended; the error returns for the
// caller to report outside the locks.
//
// persisted is the exact transcript form write commits. It is recorded in
// the session's pair log so a fold publication can re-append that same form
// after its compaction markers — never the live turn, whose tool results
// deliberately retain the private evidence the persisted projection replaces
// with a placeholder.
func (s *Session) appendTurnAfterTranscriptWrite(persisted schema.Turn, write func() error, appendLocked func()) error {
	err := func() error {
		s.attentionMu.Lock()
		defer s.attentionMu.Unlock()
		return s.appendTurnAfterTranscriptWriteLocked(persisted, write, appendLocked)
	}()
	// A durable write whose whole line landed but did not sync returns nil —
	// the entry is a record, appended above — and leaves its sync failure on
	// the writer's warning queue. Surface it here, outside attentionMu: a
	// warning fires the notification hook, which must not run while this
	// session holds the transcript lock that hook's own records need.
	s.surfaceTranscriptWarnings()
	return err
}

func (s *Session) appendTurnAfterTranscriptWriteLocked(persisted schema.Turn, write func() error, appendLocked func()) error {
	// A write reports one of three things (see transcript.AppendSynced, and the
	// ordinary doors' recorded-or-nil): nil is recorded; ErrRetainedUnsynced is
	// ALSO recorded — the whole line is in the file — but not yet durable, so
	// the turn is adopted here (never re-appended, which would duplicate it on
	// restart) and the next fsync settles the debt; any other error recorded
	// nothing, so nothing is appended. Returning nil for the adopted case is
	// what keeps an owner from discarding its state and re-appending; the
	// retained diagnostic is on the writer's warning queue, surfaced outside the
	// lock by the caller's surfaceTranscriptWarnings.
	s.mu.Lock()
	s.recorder.BeginWrite()
	s.mu.Unlock()
	if err := write(); err != nil && !errors.Is(err, transcript.ErrRetainedUnsynced) {
		return err
	}
	s.mu.Lock()
	appendLocked()
	if s.stateDir != "" {
		s.recorder.LogPair(persisted)
		s.recorder.SettlePair()
	}
	s.recorder.StampStored(s.history, len(s.history)-1, persisted.Message)
	s.mu.Unlock()
	return nil
}

func (s *Session) appendTurnWithDurableTranscriptMessage(kind schema.TurnKind, live, persisted llm.Message) error {
	return s.appendPairedTurnVia(kind, live, persisted, s.writeTranscriptDurableLocked)
}

func (s *Session) appendPairedTurnVia(kind schema.TurnKind, live, persisted llm.Message, write func(schema.Turn) error) error {
	t := schema.NewTurn(kind, live)
	persistedTurn := t
	persistedTurn.Message = persisted
	err := s.appendTurnAfterTranscriptWrite(
		persistedTurn,
		func() error { return write(persistedTurn) },
		func() { s.history = append(s.history, t) },
	)
	if err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("transcript write failed: %v", err)})
	}
	return err
}

// recordTurn adds a turn to the live model history and writes its persisted
// counterpart to the durable transcript — one atomic pair under attentionMu
// (append first, then the entry), for the same publication-transaction
// wholeness appendTurnAfterTranscriptWrite documents. The two turns differ
// only when a tool exposes explicitly private evidence; every other caller
// passes the same turn twice. It reports the entry's record.
func (s *Session) recordTurn(live, persisted schema.Turn) transcript.Record {
	return s.recordTurnOn(delivery.NoBound{}, func(w events.WarningData) { s.emit(w) }, live, persisted)
}

// recordTurnOn is recordTurn with the sink a recording failure is reported on.
// A hook completion recorded on a close publication bound passes a sink that
// publishes on that bound AND cannot redispatch the hook: the failure is an
// EventWarning, and the ordinary warning path fires the Notification hook, so a
// writer that keeps refusing would dispatch that hook again on every completion
// it could not record. Diagnosis, not a fresh dispatch.
//
// bound is the publication bound the caller's record runs under, nil on the
// ordinary path. It reaches the fail-closed announcement too: a poisoned writer
// latches a refusal, and announcing it on the ordinary path would hold a full
// authoritative buffer until the whole close cascade expired.
func (s *Session) recordTurnOn(bound context.Context, warn func(events.WarningData), live, persisted schema.Turn) transcript.Record {
	rec, _ := s.recordTurnVia(bound, transcript.DoorBuffered, false, warn, live, persisted)
	return rec
}

// recordToolResults is recordTurn for a tool round's results, through door. The
// turn goes on with them, so an entry the disk refused is owed until it takes
// one. It returns the write's error.
func (s *Session) recordToolResults(door transcript.Door, live, persisted schema.Turn) error {
	_, err := s.recordTurnVia(delivery.NoBound{}, door, true, func(w events.WarningData) { s.emit(w) }, live, persisted)
	return err
}

// recordTurnVia is recordTurnOn through door, reporting the write's error too.
// owed makes persisted a debt when the disk refuses it.
func (s *Session) recordTurnVia(bound context.Context, door transcript.Door, owed bool, warn func(events.WarningData), live, persisted schema.Turn) (transcript.Record, error) {
	live.SkillState = live.SkillState.Clone()
	persisted.SkillState = persisted.SkillState.Clone()
	s.attentionMu.Lock()
	s.mu.Lock()
	index := len(s.history)
	s.history = append(s.history, live)
	if s.stateDir != "" {
		s.recorder.LogPair(persisted)
	}
	s.recorder.BeginWrite()
	s.mu.Unlock()
	rec, err := s.recordTranscriptLocked(persisted, door, transcript.PlaceSession)
	if err == nil {
		s.mu.Lock()
		s.recorder.SettlePair()
		s.recorder.StampStored(s.history, index, persisted.Message)
		s.mu.Unlock()
	} else if owed && !errors.Is(err, transcript.ErrUnencodable) {
		s.oweResultsLocked(persisted)
	} else {
		// The write recorded nothing and failed: the ordinary Append door
		// returns an error only when no complete line was recorded (a whole
		// line that landed but did not sync returns nil and is retained), so
		// the ref is emptied as a tombstone — it must not ride the fold
		// rewrite tail back in after the markers as durable state the live
		// side never settled. The live turn stays for the caller's own
		// failure handling.
		s.mu.Lock()
		s.recorder.DiscardPair()
		s.mu.Unlock()
	}
	s.attentionMu.Unlock()
	if err != nil {
		warn(events.WarningData{Message: fmt.Sprintf("transcript write failed: %v", err)})
	}
	s.surfaceTranscriptWarningsOn(bound, warn)
	return rec, err
}

// oweResultsLocked keeps persisted, the pair just logged, until
// recordOwedResultsLocked records it. An entry no line can hold must not be
// owed: it would stand in the way of every later one. The caller holds
// attentionMu.
func (s *Session) oweResultsLocked(persisted schema.Turn) {
	persisted = s.withEntryModel(persisted)
	persisted.Usage = s.recordedUsage(persisted.Usage)
	running := s.attachedTranscript().RunningTurnID()
	s.mu.Lock()
	s.recorder.OweResults(persisted, running)
	s.mu.Unlock()
}

// recordOwedResultsLocked records the results the disk refused, once each and in
// order. An error leaves them owed, and nothing else may be recorded before
// them. The caller holds attentionMu.
func (s *Session) recordOwedResultsLocked() error {
	for {
		turn, place, ok := s.recorder.Owed()
		if !ok {
			return nil
		}
		rec, err := s.appendTranscriptLocked(turn, transcript.DoorDeferred, place)
		if err != nil && !errors.Is(err, transcript.ErrUnencodable) {
			return err
		}
		s.mu.Lock()
		s.recorder.SettleOwed(rec)
		s.mu.Unlock()
	}
}

// appendAssistantTurn appends an assistant turn that carries the full response
// metadata (usage stats and response ID) alongside the message content.
func (s *Session) appendAssistantTurn(resp llm.Response, finalAttempt ModelAttemptMetadata) error {
	return s.appendAssistantTurnWithAcceptance(resp, finalAttempt, false, false, false)
}

func (s *Session) appendAssistantTurnWithAcceptance(resp llm.Response, finalAttempt ModelAttemptMetadata, acceptedReply, quietYield, quietCompanion bool) error {
	t := schema.Turn{
		AcceptedReply:                   acceptedReply,
		QuietYield:                      quietYield,
		QuietCompanion:                  quietCompanion,
		Kind:                            schema.TurnAssistant,
		Message:                         conversation.AssistantHistoryMessage(resp.Message),
		Timestamp:                       s.sclock().Now().UTC(),
		Usage:                           resp.Usage,
		ResponseID:                      resp.ID,
		ResponseIDHash:                  finalAttempt.ResponseIDHash,
		ResponseProvider:                resp.Provider,
		ResponseModel:                   resp.Model,
		ResponseRequestModel:            finalAttempt.RequestModel,
		AttemptGroupID:                  finalAttempt.AttemptGroupID,
		ResponseEndpointFamily:          finalAttempt.EndpointFamily,
		ResponseProtocol:                finalAttempt.Protocol,
		ResponseEndpoint:                finalAttempt.EndpointURL,
		ResponseFinishReason:            resp.Finish.Reason,
		ResponseStorageScopeFingerprint: finalAttempt.StorageScopeFingerprint,
		ResponseRequestFingerprint:      finalAttempt.RequestFingerprint,
		ResponseContextMarker:           finalAttempt.ContextMarker,
		ResponseContextBoundary:         finalAttempt.ContextBoundary,
		ResultToolName:                  s.resultToolNameOverride(),
		RoundID:                         s.roundIDForModelCall(),
	}
	t.Authorship = s.roundTranscriptAuthorship()
	if !quietYield && !quietCompanion {
		t.AnswerToTurnIDs = s.executionAwaitingAnswerLinks()
	}
	if acceptedReply {
		t.CausalKnown, t.Causal = true, s.activeCausalProvenance()
	}
	err := func() error {
		s.attentionMu.Lock()
		defer s.attentionMu.Unlock()
		if request := finalAttempt.conversation; request != nil {
			// Compaction may publish while the provider is running. Base the
			// delta on the current canonical frontier under the transcript door,
			// but keep exactly the inputs that this request actually presented.
			s.mu.Lock()
			t.ConversationFrontier, t.ConversationProvenance = s.conversation.OutputForRequest(request)
			s.mu.Unlock()
		}
		return s.appendTurnAfterTranscriptWriteLocked(
			t,
			func() error { return s.writeTranscriptDeferredLocked(t) },
			func() { s.adoptReplyLocked(t) },
		)
	}()
	s.surfaceTranscriptWarnings()
	if err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("transcript write failed: %v", err)})
	}
	return err
}

// adoptReplyLocked adds the model's recorded reply t to the live history.
// Callers hold s.mu.
func (s *Session) adoptReplyLocked(t schema.Turn) {
	s.history = append(s.history, t)
	s.proseBeforeTurn = s.runProse
	if t.Message.Text() != "" {
		s.runProse = true
	}
	// The round's entry is recorded: the next model call is a new round (a
	// pause_turn continuation, a bare-text retry, the next tool round).
	s.roundID = ""
	s.noteAgentMessageLocked(lastAgentText(t.Message))
}

// lastAgentText is the text of the agent message an assistant response records
// last: its last text part that says something, the one the transcript shows
// last (internal/apptranscript projects each text part as its own agentMessage
// item). Reasoning, redacted reasoning and tool calls are not agent messages,
// so none of them reaches a row.
func lastAgentText(message llm.Message) string {
	for _, part := range slices.Backward(message.Content) {
		if part.Kind == llm.ContentText && strings.TrimSpace(part.Text) != "" {
			return part.Text
		}
	}
	return ""
}

// noteAgentMessageLocked records the opening of an agent message the session
// just wrote to its transcript, which its Finished row shows (S1d): one line
// cut to the wire's bound. A message with no text leaves the last one
// standing. The caller holds s.mu.
func (s *Session) noteAgentMessageLocked(text string) {
	if excerpt := appwire.Excerpt(text, appwire.MaxMessageExcerptRunes); excerpt != "" {
		s.lastMessage = excerpt
	}
}

type internalTranscriptInputKey struct{}

// Call before session/transcript leaf locks. The descriptor's physical store
// owner is not necessarily the delegate's logical parent.
func (s *Session) transcriptAuthor() schema.TranscriptAuthor {
	if s.delegateController != nil && s.owningDelegateID != "" {
		c := s.delegateController
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.durable.TranscriptAuthor(s.owningDelegateID, c.rootSessionID)
	}
	if s.id == "" {
		return schema.TranscriptAuthor{Kind: schema.TranscriptAuthorUnknown}
	}
	return schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: s.id}
}

func (c *delegateTreeController) transcriptActorAuthorLocked(actor delegateActor) schema.TranscriptAuthor {
	if actor.lease != nil {
		return c.durable.TranscriptAuthor(actor.lease.delegateID, c.rootSessionID)
	}
	return schema.TranscriptAuthor{Kind: schema.TranscriptAuthorAgent, SessionID: actor.rootSessionID}
}

func (s *Session) roundTranscriptAuthorship() *schema.TranscriptAuthorship {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.roundAuthorship.Clone()
}
