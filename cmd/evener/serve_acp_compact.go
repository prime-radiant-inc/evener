package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/internal/acpclient"
)

const acpCompactionLatchFilename = "acp-compaction.json"

// acpPendingCompaction is the durable turn-seam compaction latch written when
// a full-mode harness calls Evener's compact_context tool during a live turn.
type acpPendingCompaction struct {
	TurnID                 string   `json:"turn_id"`
	NoteToSelf             string   `json:"note_to_self,omitempty"`
	CompactionInstructions string   `json:"compaction_instructions,omitempty"`
	ReloadSkills           []string `json:"reload_skills,omitempty"`
	ReloadSkillsState      string   `json:"reload_skills_state,omitempty"`
	ReloadSkillsError      string   `json:"reload_skills_error,omitempty"`
	Phase                  string   `json:"phase"`
}

func (w *acpWorker) compactionLatchPath() (string, error) {
	dir, err := schema.SessionDir(w.stateDir, w.id)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, acpCompactionLatchFilename), nil
}

func (w *acpWorker) writeCompactionLatch(pending *acpPendingCompaction) error {
	path, err := w.compactionLatchPath()
	if err != nil {
		return err
	}
	data, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	return fsatomic.Write(path, data, 0o600)
}

func (w *acpWorker) clearCompactionLatchFile() {
	path, err := w.compactionLatchPath()
	if err != nil {
		return
	}
	_ = os.Remove(path)
}

// recoverStaleCompactionLatch clears any compaction latch left behind by a
// previous worker that exited mid-turn or mid-compaction so it never fires
// against a future unrelated turn.
func (w *acpWorker) recoverStaleCompactionLatch() {
	path, err := w.compactionLatchPath()
	if err != nil {
		return
	}
	if _, statErr := os.Stat(path); statErr != nil {
		return
	}
	_ = os.Remove(path)
	if w.store != nil {
		_ = w.store.RecordSystemObservation("cleared an unfinished ACP context compaction request from the previous run")
	}
}

func (w *acpWorker) observeAvailableCommands(upd *acp.SessionAvailableCommandsUpdate) {
	if upd == nil {
		return
	}
	hasCompact := false
	for _, cmd := range upd.AvailableCommands {
		if strings.TrimSpace(cmd.Name) == "compact" {
			hasCompact = true
			break
		}
	}
	w.compactCommandAvailable.Store(hasCompact)
}

func (w *acpWorker) observeCompactionUpdate(upd *acp.SessionCompactionUpdate) {
	if upd == nil {
		return
	}
	w.mu.Lock()
	active := w.active
	inInternal := active != nil && active.internalCompaction
	if inInternal {
		switch upd.Status {
		case acp.CompactionStatusCompleted, acp.CompactionStatusFailed, acp.CompactionStatusCancelled:
			active.compactionStatus = upd.Status
		}
	}
	shouldEmit := false
	if upd.Status == acp.CompactionStatusCompleted {
		if upd.CompactionId != "" {
			if w.seenCompactions == nil {
				w.seenCompactions = map[acp.CompactionId]struct{}{}
			}
			if _, seen := w.seenCompactions[upd.CompactionId]; !seen {
				if len(w.seenCompactions) >= 256 {
					clear(w.seenCompactions)
				}
				w.seenCompactions[upd.CompactionId] = struct{}{}
				shouldEmit = true
			}
		} else {
			shouldEmit = true
		}
		if shouldEmit && inInternal {
			active.compactionEventEmitted.Store(true)
		}
	}
	w.mu.Unlock()
	if shouldEmit {
		w.emit(events.New(events.ContextCompactionData{Layer: "acp"}))
	}
}

// handleExternalCompaction handles Phase A of turn-seam ACP compaction when
// the vendor model invokes Evener's compact_context MCP tool. It validates
// capability and turn ownership, durably latches the request, and instructs
// the model to yield cleanly so Phase B can run /compact at the turn seam.
func (w *acpWorker) handleExternalCompaction(_ context.Context, req agent.ExternalCompactionRequest) (string, error) {
	if req.ClearOnly {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.unavailableLocked() || w.active == nil || w.active.internalCompaction {
			return "", errors.New("compact_context requires an active turn")
		}
		if w.pendingCompaction != nil {
			// Match native compact_context: clearing the note clears the note
			// text without cancelling an already-scheduled compaction, and
			// keeps in-memory state untouched if disk persistence fails.
			updated := *w.pendingCompaction
			updated.NoteToSelf = ""
			if err := w.writeCompactionLatch(&updated); err != nil {
				return "", fmt.Errorf("persist cleared compaction note: %w", err)
			}
			w.pendingCompaction.NoteToSelf = ""
			return "Note cleared. The earlier compaction request remains scheduled for the end of this turn.", nil
		}
		if !w.active.compactedThisTurn {
			w.clearCompactionLatchFile()
		}
		return "Note cleared. No compaction requested.", nil
	}
	if !w.compactCommandAvailable.Load() {
		return "", errors.New("this ACP harness has not advertised /compact; context compaction is unavailable")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.unavailableLocked() || w.active == nil || w.active.internalCompaction {
		return "", errors.New("compact_context requires an active turn")
	}
	if w.pendingCompaction != nil {
		return "", errors.New("a compaction is already scheduled for this turn")
	}
	if w.active.compactedThisTurn {
		return "", errors.New("context compaction already ran during this turn")
	}
	pending := &acpPendingCompaction{
		TurnID:                 w.active.id,
		NoteToSelf:             req.NoteToSelf,
		CompactionInstructions: req.CompactionInstructions,
		ReloadSkills:           slices.Clone(req.ReloadSkills),
		ReloadSkillsState:      req.ReloadSkillsState,
		ReloadSkillsError:      req.ReloadSkillsError,
		Phase:                  "latched",
	}
	if err := w.writeCompactionLatch(pending); err != nil {
		return "", fmt.Errorf("persist compaction request: %w", err)
	}
	w.pendingCompaction = pending
	out := "Compaction scheduled for the end of this turn. Yield now without calling further tools; Evener will compact context and immediately resume you with your note and any requested skills."
	if req.ReloadSkillsState == "invalid" {
		out += " The reload_skills selection was invalid (" + req.ReloadSkillsError + ") and authorizes no reload."
	}
	return out, nil
}

func acpTransportClosed(child *acpclient.Session) bool {
	if child == nil {
		return true
	}
	select {
	case <-child.TransportDone():
		return true
	default:
		return false
	}
}

// maybeRunTurnSeamCompaction executes Phase B of turn-seam ACP compaction
// inside the active turn goroutine before settleLocked closes the turn:
//  1. Run an internal "/compact [instructions]" prompt with transcript
//     updates suppressed so /compact chatter never creates a user turn.
//  2. Send an internal continuation prompt carrying note_to_self and any
//     reloaded skills so the model resumes and finishes the user's request.
//
// Stop wins at every boundary: any cancellation, shutdown, or non-end_turn
// outcome clears the latch without firing subsequent steps.
func (w *acpWorker) maybeRunTurnSeamCompaction(run *acpRun, result acpclient.PromptResult, stop <-chan struct{}) acpclient.PromptResult {
	w.mu.Lock()
	pending := w.pendingCompaction
	if pending != nil && pending.TurnID == run.id {
		w.pendingCompaction = nil
	} else {
		pending = nil
	}
	stopRequested := run.stop == nil
	eligible := pending != nil &&
		!stopRequested &&
		result.Err == nil &&
		result.Reason == acp.StopReasonEndTurn &&
		!w.dead &&
		!w.shuttingDown.Load() &&
		w.ctx.Err() == nil &&
		!acpTransportClosed(w.child)
	if !eligible {
		w.mu.Unlock()
		if pending != nil {
			w.clearCompactionLatchFile()
		}
		return result
	}
	// Seal any pre-compaction prose/tool rows cleanly before suppressing
	// /compact's internal response stream.
	if flushErr := run.updates.Flush(); flushErr != nil {
		w.mu.Unlock()
		w.clearCompactionLatchFile()
		return acpclient.PromptResult{Err: flushErr}
	}
	run.compactedThisTurn = true
	run.suppressUpdates = true
	run.internalCompaction = true
	run.compactionStatus = ""
	run.compactionEventEmitted.Store(false)
	pending.Phase = "compacting"
	_ = w.writeCompactionLatch(pending)

	compactPrompt := "/compact"
	if instr := strings.TrimSpace(pending.CompactionInstructions); instr != "" {
		compactPrompt = "/compact " + instr
	}
	step1Ch, err := w.child.StartPrompt(w.ctx, compactPrompt)
	w.mu.Unlock()
	if err != nil {
		w.mu.Lock()
		run.suppressUpdates = false
		run.internalCompaction = false
		w.mu.Unlock()
		w.clearCompactionLatchFile()
		return acpclient.PromptResult{Err: err}
	}

	step1Res := w.awaitPrompt(step1Ch, stop, 5*time.Second)

	w.mu.Lock()
	run.suppressUpdates = false
	run.internalCompaction = false
	observedStatus := run.compactionStatus
	stopRequested = run.stop == nil
	aborted := stopRequested ||
		step1Res.Reason == acp.StopReasonCancelled ||
		w.dead ||
		w.shuttingDown.Load() ||
		w.ctx.Err() != nil ||
		acpTransportClosed(w.child)
	fatalCompactErr := step1Res.Err != nil && (w.dead || acpTransportClosed(w.child) || errors.Is(step1Res.Err, acpclient.ErrAuthenticationRequired))
	if aborted || fatalCompactErr {
		w.mu.Unlock()
		w.clearCompactionLatchFile()
		if stopRequested && step1Res.Err == nil {
			return acpclient.PromptResult{Reason: acp.StopReasonCancelled}
		}
		return step1Res
	}
	compactSucceeded := step1Res.Err == nil &&
		step1Res.Reason == acp.StopReasonEndTurn &&
		observedStatus != acp.CompactionStatusFailed &&
		observedStatus != acp.CompactionStatusCancelled
	if compactSucceeded && run.compactionEventEmitted.CompareAndSwap(false, true) {
		w.emit(events.New(events.ContextCompactionData{Layer: "acp"}))
	}
	fullHost := w.fullHost
	w.mu.Unlock()

	handoff := buildCompactionContinuationPrompt(w.ctx, fullHost, pending, compactSucceeded)

	w.mu.Lock()
	if run.stop == nil || w.dead || w.shuttingDown.Load() || w.ctx.Err() != nil || acpTransportClosed(w.child) {
		stopped := run.stop == nil
		w.mu.Unlock()
		w.clearCompactionLatchFile()
		if stopped {
			return acpclient.PromptResult{Reason: acp.StopReasonCancelled}
		}
		return acpclient.PromptResult{Err: errors.New("ACP harness became unavailable before post-compaction continuation")}
	}
	pending.Phase = "continuing"
	_ = w.writeCompactionLatch(pending)
	step2Ch, err := w.child.StartPrompt(w.ctx, handoff)
	w.mu.Unlock()
	if err != nil {
		w.clearCompactionLatchFile()
		return acpclient.PromptResult{Err: err}
	}

	step2Res := w.awaitPrompt(step2Ch, stop, 5*time.Second)
	w.clearCompactionLatchFile()
	return step2Res
}

func buildCompactionContinuationPrompt(ctx context.Context, fullHost *acpFullHost, pending *acpPendingCompaction, compactSucceeded bool) string {
	var parts []string
	if compactSucceeded {
		parts = append(parts, "Context compaction completed. Continue the task from where you left off.")
	} else {
		parts = append(parts, "Context compaction did not shrink the conversation context. Continue the task from where you left off.")
	}
	if fullHost != nil && fullHost.session != nil {
		if rendered := strings.TrimSpace(fullHost.session.RenderExternalPostCompactionHandoff(
			ctx,
			pending.NoteToSelf,
			pending.ReloadSkills,
			pending.ReloadSkillsState,
			pending.ReloadSkillsError,
		)); rendered != "" {
			parts = append(parts, rendered)
		}
	} else if note := strings.TrimSpace(pending.NoteToSelf); note != "" {
		parts = append(parts, "Here's your note to yourself from before compaction:\n"+note)
	}
	return strings.Join(parts, "\n\n")
}
