package agent

import (
	"context"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func (jm *jobManager) setParentJobID(jobID string) {
	jm.mu.Lock()
	jm.parentJobID = jobID
	jm.mu.Unlock()
}

func projectStableLiveActivityTree(clock *supervision.JobActivityClock, rootID string, load func() (*activitySessionSnapshot, int, int, error)) (appwire.JobActivityTree, error) {
	return projectStableLiveActivityTreeAt(clock, rootID, time.Now().UTC(), load)
}

func projectActivitySession(snapshot activitySessionSnapshot, budget *activityBudget) appwire.JobActivitySession {
	return projectActivitySessionAt(snapshot, budget, 0, nil, 0)
}

func delegateQuietAttentionID(lease delegateLease) string {
	return delegateQuietAttentionIDForStretch(lease, 1)
}

func (c *delegateTreeController) completionSnapshot(lease delegateLease) (delegateCompletionSnapshot, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	evidence, err := c.completionEvidenceLocked(lease)
	if err != nil {
		return delegateCompletionSnapshot{}, err
	}
	facts := evidence.Facts()
	return delegateCompletionSnapshot{
		requirement:  facts.Requirement,
		outcome:      facts.Outcome,
		terminalSeen: facts.TerminalSeen,
		fallback:     evidence.Fallback(),
	}, nil
}

func (c *delegateTreeController) capacityInUse() (int, int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.turnsInUse, c.drivesInUse
}

func (s *Session) communicateStructuredResult() (any, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.comm.structured, s.comm.structured != nil
}

func (c *delegateTreeController) noteDelegateAttention(delegateID, attentionID string) bool {
	if c == nil {
		return false
	}
	release, err := c.beginRetirementMutation()
	if err != nil {
		return false
	}
	defer release()
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.noteDelegateAttentionLockedForTest(delegateID, attentionID)
}

func (c *delegateTreeController) nextIdleDelegateAttention() (string, string, bool) {
	if c == nil {
		return "", "", false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.nextIdleDelegateAttentionLocked()
}

func jobWatchTool(s *Session, args map[string]any, maxChars int) (any, error) {
	return jobWatchToolWithContext(context.Background(), s, args, maxChars)
}

func (s *Session) completeClientMutationInterruptedTurn(clientMutationID string) error {
	_, err := s.completeClientMutationTurnWithState(clientMutationID, "interrupted")
	return err
}

func (jm *jobManager) shellTerminal(run *job.Run, exitCode int, timedOut bool, waitErr error) (jobstore.Status, string, *int) {
	return jm.shellTerminalWithSignal(run, exitCode, "", timedOut, waitErr)
}

func (jm *jobManager) watchCount() int {
	return len(jm.watchStatusSnapshots())
}

// resolveLiveModelProfile fills profile's live model metadata (context window,
// reasoning support, etc.) from client's model listing when available.
// Fails open (returns profile unchanged) on a nil client/profile or any
// enumeration error — used by callers that don't need the enumerated list or
// fetch result; resolveLiveModelProfileValidated is the membership-checking
// counterpart used by NewSession.
func resolveLiveModelProfile(ctx context.Context, client *llm.Client, profile *provider.Profile) *provider.Profile {
	filled, _ := fillLiveModelMetadata(ctx, client, profile)
	return filled
}

// writeTranscript records a turn in the durable transcript, holding it if the
// session has not yet decided whether it has one.
func (s *Session) writeTranscript(t schema.Turn) error {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	return s.writeTranscriptLocked(t)
}

// writeTranscriptDurable is writeTranscript with an fsync before returning.
func (s *Session) writeTranscriptDurable(t schema.Turn) error {
	err := func() error {
		s.attentionMu.Lock()
		defer s.attentionMu.Unlock()
		return s.writeTranscriptDurableLocked(t)
	}()
	s.surfaceTranscriptWarnings()
	return err
}
