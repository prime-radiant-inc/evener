package agent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/conversation/branch"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

type delegateForkSnapshot struct {
	entries            []transcript.Entry
	activeWorkspaceGen string
}

// snapshotDelegateContextWithWorkspace takes an independent, durable
// conversation snapshot of the parent's completed rounds and captures the
// latest completed-round code_workspace generation ID from that exact slice.
// attentionMu excludes both appends and compaction publication while we read;
// decoding the transcript gives the child its own message and content objects.
func (s *Session) snapshotDelegateContextWithWorkspace() (delegateForkSnapshot, error) {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	data, err := transcriptview.ReadStrictChildTranscript(transcriptPath(s.stateDir, s.id), s.stateDir, s.id, s.strictTranscriptMaxLineBytes)
	if err != nil {
		return delegateForkSnapshot{}, fmt.Errorf("fork delegate context: %w", err)
	}
	completed := branch.CompletedDelegateContext(data.Entries)
	activeGen, _ := conversation.LatestCommittedWorkspace(slices.All(completed))
	return delegateForkSnapshot{
		entries:            branch.DelegateConversationEntries(completed),
		activeWorkspaceGen: activeGen,
	}, nil
}

// applyForkedDelegateWorkspace gives a forked delegate child its own copy of the
// parent's active code_workspace generation. A child without code workspace
// access (or whose completed generation was already pruned) gets a steering
// boundary notice instead, so its inherited context cannot silently claim
// variables it cannot resolve. Any error cleans up the destination workspace.
func (s *Session) applyForkedDelegateWorkspace(child *Session, activeGenID string) error {
	if child == nil || activeGenID == "" {
		return nil
	}
	if child.codeMode.CanRunCode() && child.reg != nil && child.reg.Get("run_code") != nil {
		srcSessionDir := schema.SessionWorkDir(s.stateDir, s.id)
		dstSessionDir := schema.SessionWorkDir(child.stateDir, child.id)
		dstWorkspaceDir := filepath.Join(dstSessionDir, codemode.WorkspaceDirName)
		err := codemode.CopyGeneration(srcSessionDir, dstSessionDir, activeGenID)
		if err == nil {
			if err := child.codeMode.WorkspaceStore().PromoteHead(activeGenID); err != nil {
				_ = os.RemoveAll(dstWorkspaceDir)
				return fmt.Errorf("promote forked delegate code workspace head: %w", err)
			}
			return nil
		}
		_ = os.RemoveAll(dstWorkspaceDir)
		if !errors.Is(err, codemode.ErrPrunedGeneration) {
			return fmt.Errorf("copy parent code workspace for forked delegate: %w", err)
		}
	}
	notice := schema.NewTurn(schema.TurnSteering, llm.User("Parent code_workspace state was not copied to this delegate, so any workspace variables referenced in its inherited context are unavailable in this session."))
	if err := child.appendTurnAfterTranscriptWrite(
		notice,
		func() error { return child.writeTranscriptSyncedLocked(notice) },
		func() { child.history = append(child.history, notice) },
	); err != nil {
		return fmt.Errorf("record workspace-empty boundary notice: %w", err)
	}
	return nil
}
