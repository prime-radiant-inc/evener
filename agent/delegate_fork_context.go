package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

type delegateForkSnapshot struct {
	entries            []transcript.Entry
	activeWorkspaceGen string
}

// snapshotDelegateContext takes an independent, durable conversation snapshot.
// attentionMu excludes both appends and compaction publication while we read;
// decoding the transcript gives the child its own message and content objects.
func (s *Session) snapshotDelegateContext() ([]transcript.Entry, error) {
	snap, err := s.snapshotDelegateContextWithWorkspace()
	if err != nil {
		return nil, err
	}
	return snap.entries, nil
}

// snapshotDelegateContextWithWorkspace reads the parent's completed transcript
// prefix and captures its latest completed-round code_workspace generation ID
// before delegateContextEntries strips parent-only metadata.
func (s *Session) snapshotDelegateContextWithWorkspace() (delegateForkSnapshot, error) {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	data, err := readStrictChildTranscript(transcriptPath(s.stateDir, s.id), s.stateDir, s.id, s.strictTranscriptMaxLineBytes)
	if err != nil {
		return delegateForkSnapshot{}, fmt.Errorf("fork delegate context: %w", err)
	}
	return delegateForkSnapshot{
		entries:            delegateContextEntries(data.Entries),
		activeWorkspaceGen: latestCompletedWorkspaceGenID(data.Entries),
	}, nil
}

func latestCompletedWorkspaceGenID(entries []transcript.Entry) string {
	completed := completedDelegateContext(entries)
	var latest string
	for _, entry := range completed {
		for _, cc := range entry.Turn.CodeCalls {
			if cc.WorkspaceGenID != "" {
				latest = cc.WorkspaceGenID
			}
		}
	}
	return latest
}

// childHasCodeWorkspaceAccess reports whether a forked delegate child can use
// a copied code_workspace/. When run_code is registered on either session,
// child registry presence (and non-direct ToolMode) is authoritative. When
// neither session has a worker command configured (unit tests), fall back to
// child.cfg.CodeMode with non-direct ToolMode.
func childHasCodeWorkspaceAccess(parent, child *Session) bool {
	if child == nil {
		return false
	}
	if child.reg != nil && child.reg.Get("run_code") != nil {
		return child.effectiveToolMode() != ToolModeDirect
	}
	if parent != nil && parent.reg != nil && parent.reg.Get("run_code") != nil {
		return false
	}
	return child.cfg.CodeMode && child.effectiveToolMode() != ToolModeDirect &&
		!slices.Contains(child.cfg.spawn.deniedToolNames, "run_code") &&
		(len(child.cfg.spawn.allowedToolNames) == 0 || slices.Contains(child.cfg.spawn.allowedToolNames, "run_code"))
}

func (s *Session) applyForkedDelegateWorkspace(child *Session, activeGenID string) error {
	if child == nil || activeGenID == "" {
		return nil
	}
	if childHasCodeWorkspaceAccess(s, child) {
		srcSessionDir := schema.SessionWorkDir(s.stateDir, s.id)
		dstSessionDir := schema.SessionWorkDir(child.stateDir, child.id)
		if err := codemode.CopyPrefixGenerations(srcSessionDir, dstSessionDir, []string{activeGenID}); err != nil {
			return fmt.Errorf("copy parent code workspace for forked delegate: %w", err)
		}
		if err := child.codeWorkspaceStore().PromoteHead(activeGenID); err != nil {
			_ = os.RemoveAll(filepath.Join(dstSessionDir, codemode.WorkspaceDirName))
			return fmt.Errorf("promote forked delegate code workspace head: %w", err)
		}
		return nil
	}
	notice := schema.NewTurn(schema.TurnSteering, llm.User("Parent code_workspace state was not copied to this delegate because this session does not have code workspace access; any variables referenced in inherited context are unavailable here."))
	if err := child.appendTurnAfterTranscriptWrite(
		notice,
		func() error { return child.writeTranscriptSyncedLocked(notice) },
		func() { child.history = append(child.history, notice) },
	); err != nil {
		return fmt.Errorf("record workspace-empty boundary notice: %w", err)
	}
	return nil
}

// delegateContextEntries is the conversation a forked delegate inherits from
// its parent's entries: the completed rounds, as conversation only.
func delegateContextEntries(parent []transcript.Entry) []transcript.Entry {
	entries := completedDelegateContext(parent)
	out := make([]transcript.Entry, 0, len(entries))
	// position maps a parent entry's index to the index it takes among the
	// child's recorded entries. The child records out in order, so this is the
	// coordinate space a fold copy's OriginalOrdinal names below.
	position := make(map[uint64]int, len(entries))
	type foldedCopy struct{ at, original int }
	var copied []foldedCopy
	for i, entry := range entries {
		t := entry.Turn
		switch t.Kind {
		case schema.TurnHookCompleted, schema.TurnModelSwitch, schema.TurnFailure:
			continue
		}
		if !t.Kind.PublicTranscript() {
			continue // never conversation
		}
		// Copy conversation and content provenance, without adopting the
		// parent's delivery receipts, client mutation IDs, usage, or server
		// continuation handles. Those belong to its execution, not the child.
		entry.Turn = schema.Turn{
			Kind:                 t.Kind,
			Authorship:           inheritedTranscriptAuthorship(t.Authorship),
			Message:              t.Message,
			QuietYield:           t.QuietYield,
			QuietCompanion:       t.QuietCompanion,
			Timestamp:            t.Timestamp,
			SteeringSource:       t.SteeringSource,
			SteeringKind:         t.SteeringKind,
			ResponseProvider:     t.ResponseProvider,
			ResponseModel:        t.ResponseModel,
			ResponseRequestModel: t.ResponseRequestModel,
			ResponseProtocol:     t.ResponseProtocol,
		}
		position[uint64(i)] = len(out)
		if t.OriginalOrdinal != nil {
			copied = append(copied, foldedCopy{at: len(out), original: int(*t.OriginalOrdinal)})
		}
		out = append(out, entry)
	}
	// Preserve the replay relationship across the fork. A copy inherited
	// together with its original still names that original, in the child's own
	// entry coordinates, so the child's public view holds the inherited turn
	// once while the post-marker record its resume anchors on stays in the
	// file. A copy whose original was not inherited keeps no ordinal: it is the
	// child's only record of that content, and the inherited prelude records it
	// as conversation, so it renders once as any other inherited turn does.
	for _, folded := range copied {
		if original, ok := position[uint64(folded.original)]; ok {
			ordinal := uint64(original)
			out[folded.at].Turn.OriginalOrdinal = &ordinal
		}
	}
	return out
}

// completedDelegateContext cuts before an unfinished assistant tool round.
// In particular the call creating this delegate has no result yet, and cannot
// be inherited as a pending action for the child to resume or repair.
func completedDelegateContext(entries []transcript.Entry) []transcript.Entry {
	pending := make(map[string]bool)
	roundStart := 0
	for i, entry := range entries {
		t := entry.Turn
		switch t.Kind {
		case schema.TurnAssistant:
			clear(pending)
			roundStart = i
			for _, call := range assistantToolCalls(t.Message) {
				pending[call.ID] = true
			}
		case schema.TurnTool, schema.TurnToolResults:
			for _, part := range t.Message.Content {
				if part.ToolResult != nil {
					delete(pending, part.ToolResult.ToolCallID)
				}
			}
		case schema.TurnSteering, schema.TurnHookCompleted, schema.TurnAttentionResolution, schema.TurnModelSwitch:
			// Settings and telemetry can change while tools are executing.
		default:
			if t.Kind.TranscriptOnly() {
				continue // recorded while tools run, and not conversation
			}
			clear(pending)
		}
	}
	if len(pending) != 0 {
		return entries[:roundStart]
	}
	return entries
}
