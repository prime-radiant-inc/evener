package job

import (
	"context"
	"errors"
	"sync"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
)

// ShellAdmission reserves work in the generation that admits the start.
type ShellAdmission func(jobID string) (*ShellReceipt, error)

// ShellReceipt settles a reservation once, even if teardown races the start
// or the manager binds to a different generation before the shell finishes.
type ShellReceipt struct {
	mu        sync.Mutex
	commit    func(context.CancelFunc) (bool, error)
	abort     func()
	finish    func()
	committed bool
	resolved  bool
}

// NewShellReceipt binds all three operations to the same reservation.
// Commit's result says whether a stop already requested cancellation.
func NewShellReceipt(commit func(context.CancelFunc) (bool, error), abort, finish func()) *ShellReceipt {
	return &ShellReceipt{commit: commit, abort: abort, finish: finish}
}

func (receipt *ShellReceipt) Commit(cancel context.CancelFunc) error {
	receipt.mu.Lock()
	defer receipt.mu.Unlock()
	if receipt.resolved || receipt.committed {
		return nil
	}
	cancelNow, err := receipt.commit(cancel)
	if err != nil {
		return err
	}
	receipt.committed = true
	if cancelNow {
		cancel()
	}
	return nil
}

func (receipt *ShellReceipt) Abort() {
	receipt.mu.Lock()
	defer receipt.mu.Unlock()
	if receipt.resolved || receipt.committed {
		return
	}
	receipt.abort()
	receipt.resolved = true
}

func (receipt *ShellReceipt) Finish() {
	receipt.mu.Lock()
	defer receipt.mu.Unlock()
	if receipt.resolved {
		return
	}
	if receipt.committed {
		receipt.finish()
	} else {
		receipt.abort()
	}
	receipt.resolved = true
}

// StableParent accounts for its jobs and receives their attention even when
// a different ancestor takes over event forwarding.
type StableParent struct {
	Started              func()
	Finished             func()
	ArmShellAttention    func(attentionID string, n delivery.JobNotification) error
	CoversShellAttention func(delegateID, attentionID string) bool
	WarnForwardFailure   func(error)
}

func ShellAttentionID(jobID, terminalGeneration string) string {
	return "shell:" + jobID + ":" + terminalGeneration
}

// ArmCompletion returns the record to acknowledge, or nil for a shell with
// no stable parent. A failed arm must leave delivery pending for retry.
func (parent *StableParent) ArmCompletion(store *jobstore.Store, delegateID, jobID string) (*jobstore.JobRecord, error) {
	if parent == nil || delegateID == "" {
		return nil, nil
	}
	record, err := store.LoadJob(jobID)
	if err != nil {
		return nil, err
	}
	if record == nil || record.Type != jobstore.JobShell || record.ParentDelegateID != delegateID || record.TerminalGen == "" || !record.Status.IsTerminal() {
		return nil, errors.New("stable shell attention source is incomplete")
	}
	attentionID := ShellAttentionID(record.JobID, record.TerminalGen)
	if err := parent.ArmShellAttention(attentionID, delivery.FromRecord(record)); err != nil {
		return nil, err
	}
	return record, nil
}

// Uncovered filters the drain snapshot in place. A committed or already
// presented wake covers the exact terminal generation before acknowledgement.
func (parent *StableParent) Uncovered(delegateID string, ids []string, finalizing map[string]string) []string {
	if parent == nil || len(finalizing) == 0 {
		return ids
	}
	kept := ids[:0]
	for _, id := range ids {
		if generation, ok := finalizing[id]; ok && parent.CoversShellAttention(delegateID, ShellAttentionID(id, generation)) {
			continue
		}
		kept = append(kept, id)
	}
	return kept
}
