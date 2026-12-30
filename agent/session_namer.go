package agent

import (
	"context"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/internal/sessionlog"
	"primeradiant.com/evener/agent/schema"
)

// sessionNamerUsable reports whether a naming call is worth making at all: the
// session must outlive the current turn (one-shot TurnEndsProcess runs have no
// persistent UI listing a generated title), the profile must resolve a naming
// model, and the session must not already have learned that the current model
// choice's allowance is spent.
//
// Every launch path asks this one question, which is why the question has one
// name. naming.Enabled answers only the model-resolution half and cannot
// see session state; a quota exhaustion is the same category of fact ("the
// namer cannot run") but is learned at runtime rather than read from config.
func (s *Session) sessionNamerUsable() bool {
	if s.cfg.TurnEndsProcess {
		return false
	}
	if !naming.Enabled(s.currentProfile()) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.naming.QuotaAllowsAttempt()
}

//go:fix inline
func (s *Session) launchInitialPromptNamer(ctx context.Context, input string, taskActor ...*schema.SessionActor) {
	if s.stateDir == "" && !s.cfg.testOnly.forceSessionNamer {
		return
	}
	if !s.sessionNamerUsable() {
		return
	}
	if strings.TrimSpace(input) == "" {
		return
	}
	release, err := s.beginNamingRetirementMutation()
	if err != nil {
		return
	}
	s.mu.Lock()
	if s.closingOrClosedLocked() || !s.naming.BeginPromptAttempt() {
		s.mu.Unlock()
		release()
		return
	}
	s.sendersWG.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.finishSessionNamer(release)
		err := s.nameSessionFromText(ctx, naming.SourcePrompt, input, taskActor...)
		s.mu.Lock()
		s.naming.ClearPromptPendingAfterAttempt(err)
		s.mu.Unlock()
	}()
}

// finishSessionNamer releases only after provider, advisory, event and autosave
// effects have settled. The pending count also represents work registered before
// process-controller attachment; promptPending retains its original sticky role.
func (s *Session) finishSessionNamer(release func()) {
	s.mu.Lock()
	s.naming.EndAttempt()
	s.mu.Unlock()
	release()
	s.sendersWG.Done()
}

func (s *Session) suppressSessionNamerIfQuotaExhausted(err error) bool {
	if !naming.QuotaExhausted(err) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.naming.SuppressQuotaExhausted()
}

// launchCompactionNamerGated launches the async naming goroutine, threading the
// launching fold's publication revision into it for the completion-side
// staleness comparison inside applySessionNameResult's locked apply. A caller
// outside a fold flush passes naming.UngatedFoldRevision.
func (s *Session) launchCompactionNamerGated(ctx context.Context, turn schema.Turn, publishedRevision int) {
	if s.stateDir == "" {
		return
	}
	if !s.sessionNamerUsable() {
		return
	}
	if !turn.Kind.IsCompaction() || strings.TrimSpace(turn.Message.Text()) == "" {
		return
	}
	if !s.shouldNameFromCompaction() {
		return
	}
	release, err := s.beginNamingRetirementMutation()
	if err != nil {
		return
	}
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		release()
		return
	}
	s.naming.BeginAttempt()
	s.sendersWG.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.finishSessionNamer(release)
		_ = s.nameSessionFromCompactionTurnGated(ctx, turn, publishedRevision)
	}()
}

func (s *Session) nameSessionFromCompactionTurnGated(ctx context.Context, turn schema.Turn, publishedRevision int) error {
	if !turn.Kind.IsCompaction() {
		return nil
	}
	text := strings.TrimSpace(turn.Message.Text())
	if text == "" {
		return nil
	}
	if !s.shouldNameFromCompaction() {
		return nil
	}
	return s.nameSessionFromTextGated(ctx, naming.SourceCompaction, text, publishedRevision)
}

func (s *Session) handleCompactionTurn(t schema.Turn) {
	s.mu.Lock()
	publishedRevision := s.newestPublishedFoldRevision
	s.mu.Unlock()
	s.attentionMu.Lock()
	writeErr := s.writeTranscriptLocked(t)
	if t.Kind.IsCompaction() {
		s.mu.Lock()
		changed := s.resetEnvContextTrackerLocked()
		s.mu.Unlock()
		s.attentionMu.Unlock()
		if changed {
			s.maybeAutoSave()
		}
	} else {
		s.attentionMu.Unlock()
	}
	s.handleCompactionTurnEffects(t, writeErr, false, publishedRevision, false)
	if t.Kind.IsCompaction() {
		s.steerCompactionTaskReminderForFold(publishedRevision)
	}
	// A retained compaction-turn write (whole line landed, sync failed) returns
	// nil and queues its diagnostic; surface it now, outside the door.
	s.surfaceTranscriptWarnings()
}

// handleCompactionTurnEffects runs a compaction turn's post-write side
// effects. writeErr is the outcome of the turn's transcript append in the
// OnCompactionTurn fallback path above. A fold publisher records its turns in
// its publication transaction's one commit (under attentionMu, where emitting
// is unsafe), reports that commit's failure itself and hands nil here. The one sanctioned emission under that door is
// appendEnvironmentContext's EventEnvironment, which publishes under the door
// so the entry is in history before the event exists, and pays a single emit
// for it; the effects this function runs stay outside because they are
// unbounded work that re-enters the locks the door holds.
// superseded reports that a NEWER fold publication has
// already flushed its deferred effects: the last-write-wins compaction naming
// is skipped so a stale parked flush cannot overwrite the newer fold's; the
// compaction-turn event still runs because it describes published work.
// withheld marks a turn whose marker the fold's failed commit left out of the
// transcript: the in-memory fold still stands, so the notes and memory projection
// resets still run — the turns the fold folded away are gone from what the
// model sees, and the change gates must forget the last projected state so
// the next request re-emits it — while the compaction-turn event and the
// session namer stay suppressed: they announce a marker the transcript
// never received.
// publishedRevision is the launching fold's publication sequence
// (historyRevision at its publish; the fallback path passes the newest
// published fold revision), re-checked at naming COMPLETION against
// newestPublishedFoldRevision so an async namer launched before a newer
// fold published cannot finish later and overwrite the newer fold's name.
func (s *Session) handleCompactionTurnEffects(t schema.Turn, writeErr error, superseded bool, publishedRevision int, withheld bool) {
	s.reportCompactionTranscriptAppend(writeErr)
	if t.Kind.IsCompaction() {
		// The projection resets are fold-dependent, not marker-dependent: the
		// change gate must forget the last projected block and re-emit the
		// current state (see resetNotesProjectionAfterCompaction), whether or
		// not the marker announcing the fold survived its staged writes.
		s.resetNotesProjectionAfterCompaction()
		s.resetMemoryProjectionAfterCompaction()
		if !withheld {
			s.emit(events.CompactionTurnData{Kind: string(t.Kind), Text: t.Message.Text()})
		}
	}
	if withheld || superseded {
		return
	}
	s.launchCompactionNamerGated(s.sessionCtx, t, publishedRevision)
}

// steerCompactionTaskReminderForFold injects the full task list once for a
// compaction published at publishedRevision; refused at enqueue time if a newer
// fold has published since this flush's supersession check.
func (s *Session) steerCompactionTaskReminderForFold(publishedRevision int) {
	if s.taskStore == nil {
		return
	}
	if reminder := taskReminderFull(s.taskStore); reminder != "" {
		if err := s.steerKindForFold(reminder, events.SteeringKindTaskList, publishedRevision); err != nil {
			s.emitDiagnosticWarning(events.WarningData{Message: fmt.Sprintf("steering admission failed: %v", err)})
		}
	}
}

func (s *Session) reportCompactionTranscriptAppend(err error) {
	if err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("transcript compaction write: %v", err)})
	}
}

func (s *Session) shouldNameFromCompaction() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.naming.AcceptsSource(naming.SourceCompaction)
}

// currentSessionName returns the session's existing title, or "" when none is
// set. The compaction namer passes it into the naming prompt so a refresh can
// preserve a goal-level title instead of re-deriving one from text that may
// have lost the original goal to compaction truncation or shedding.
func (s *Session) currentSessionName() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.naming.Status().Name
}

func (s *Session) nameSessionFromText(ctx context.Context, source, text string, taskActor ...*schema.SessionActor) error {
	return s.nameSessionFromTextGated(ctx, source, text, naming.UngatedFoldRevision, taskActor...)
}

// nameSessionFromTextGated is nameSessionFromText threading the launching
// fold's publication revision through to the completion-side staleness
// comparison in applySessionNameResult. The nameSessionFromTextFunc test
// seam replaces the naming wholesale and bypasses the gate; gated
// production callers exercise it on the real path.
func (s *Session) nameSessionFromTextGated(ctx context.Context, source, text string, publishedRevision int, taskActor ...*schema.SessionActor) error {
	source = naming.NormalizeSource(source)
	if !s.shouldApplySessionName(source) {
		return nil
	}
	ctx = s.apiLogContext(ctx)
	if s.nameSessionFromTextFunc != nil {
		return s.nameSessionFromTextFunc(ctx, source, text)
	}

	namerClient := s.client
	if s.cfg.testOnly.namerClient != nil {
		namerClient = s.cfg.testOnly.namerClient
	}
	options := naming.Options{AdapterTimeout: s.providerAdapterTimeout()}
	if len(taskActor) > 0 {
		options.TaskActor = taskActor[0]
	}
	result, err := naming.Infer(ctx, namerClient, s.currentProfile(), source, text, s.currentSessionName(), s.cfg.LLMSleep, options)
	if err != nil {
		// Record the suppression before writing the advisory: the advisory is
		// the only externally observable marker that this attempt finished, so
		// anything that waits on it must find the decision already made.
		suppressed := s.suppressSessionNamerIfQuotaExhausted(err)
		summary := fmt.Sprintf("Failed to generate %s-derived session name", naming.NormalizeSource(source))
		if suppressed {
			summary += "; session naming disabled for this session (provider allowance spent)"
		}
		s.appendSessionNamerLog(sessionlog.SessionLogEntry{
			Kind:     "advisory",
			Action:   "session_namer",
			Summary:  summary,
			Outcome:  "failure",
			Failures: []string{err.Error()},
		})
		return err
	}
	return s.applySessionNameResult(result, publishedRevision)
}

// applySessionNameResult applies a naming outcome, with a completion-side
// staleness comparison for fold-derived names: a naming attempt launched for
// publication revision publishedRevision is dropped when a newer fold has
// published since, so an asynchronous naming goroutine that finishes late
// cannot overwrite a name derived from a newer publication.
// naming.UngatedFoldRevision applies unconditionally. The
// newestPublishedFoldRevision read happens HERE,
// lexically inside the same s.mu hold that applies the name — a closure
// evaluated under this hold could not lock s.mu itself without deadlocking,
// and a read outside it would race the publish-time write.
func (s *Session) applySessionNameResult(result naming.Result, publishedRevision int) error {
	s.mu.Lock()
	if s.closingOrClosedLocked() {
		s.mu.Unlock()
		return context.Canceled
	}
	if !s.naming.AcceptsGeneratedName(result.Source, publishedRevision, s.newestPublishedFoldRevision) {
		s.mu.Unlock()
		return nil
	}
	if result.Unchanged {
		s.mu.Unlock()
		s.appendSessionNamerLog(sessionlog.SessionLogEntry{
			Kind:    "advisory",
			Action:  "session_namer",
			Summary: fmt.Sprintf("Kept existing session name after %s refresh", naming.NormalizeSource(result.Source)),
			Outcome: "success",
		})
		return nil
	}
	s.naming.ApplyGenerated(result, s.sclock().Now().UTC())
	s.mu.Unlock()
	// The hub can reread metadata as soon as it sees the new name. A user
	// rename during the save takes precedence over this announcement.
	s.maybeAutoSave()
	if s.currentSessionName() == result.Name {
		s.emit(events.SessionNameChangedData{Name: result.Name, Source: result.Source})
	}

	s.appendSessionNamerLog(sessionlog.SessionLogEntry{
		Kind:    "advisory",
		Action:  "session_namer",
		Summary: fmt.Sprintf("Suggested %s-derived session name: %s", naming.NormalizeSource(result.Source), result.Name),
		Outcome: "success",
	})
	return nil
}

func (s *Session) shouldApplySessionName(source string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.naming.AcceptsSource(source)
}

func (s *Session) appendSessionNamerLog(entry sessionlog.SessionLogEntry) {
	if s.stateDir == "" {
		return
	}
	entry.Kind = "advisory"
	entry.Action = "session_namer"
	logPath := schema.SessionLogPath(s.stateDir, s.id)
	s.reportSessionNamerLogAppend(sessionlog.AppendEntry(logPath, entry))
}

func (s *Session) reportSessionNamerLogAppend(err error) {
	if err != nil {
		s.emit(events.WarningData{Message: fmt.Sprintf("session namer log append failed: %v", err)})
	}
}
