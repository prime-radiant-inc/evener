package agent

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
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
