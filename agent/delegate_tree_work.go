package agent

import (
	"context"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/supervision/job"
)

type delegateWorkToken struct{ processID uint64 }

type delegateShellWork struct {
	token     delegateWorkToken
	owner     delegateLease
	jobID     string
	cancel    context.CancelFunc
	committed bool
}

// Each start keeps the generation that admitted it, even after its parent
// binds the job manager to another generation.
func (c *delegateTreeController) shellAdmission(owner delegateLease) job.ShellAdmission {
	if c == nil || owner.delegateID == "" {
		return nil
	}
	return func(jobID string) (*job.ShellReceipt, error) {
		token, err := c.BeginShellWork(owner)
		if err != nil {
			return nil, err
		}
		return job.NewShellReceipt(
			func(cancel context.CancelFunc) (bool, error) { return c.CommitShellWork(token, jobID, cancel) },
			func() { _ = c.AbortShellWork(token) },
			func() { _, _ = c.ReportShellFinished(token, jobID) },
		), nil
	}
}

func (c *delegateTreeController) BeginShellWork(owner delegateLease) (delegateWorkToken, error) {
	release, err := c.beginRetirementMutation()
	if err != nil {
		return delegateWorkToken{}, err
	}
	defer release()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closing {
		return delegateWorkToken{}, errDelegateTargetBusy
	}
	if _, _, err := c.admitLeaseLocked(owner, delegatestore.PhaseRunning); err != nil {
		return delegateWorkToken{}, err
	}
	c.nextToken++
	token := delegateWorkToken{processID: c.nextToken}
	c.work[token.processID] = &delegateShellWork{token: token, owner: owner}
	c.evidenceVersion++
	return token, nil
}

func (c *delegateTreeController) CommitShellWork(token delegateWorkToken, shellJobID string, cancel context.CancelFunc) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	work := c.work[token.processID]
	if work == nil || work.token != token || work.committed || shellJobID == "" || cancel == nil {
		return false, errDelegateStaleLease
	}
	if c.closing || c.stopCoversLocked(work.owner.delegateID) {
		work.jobID = shellJobID
		work.cancel = cancel
		work.committed = true
		if c.stopCoversLocked(work.owner.delegateID) {
			c.stop.work[token] = shellJobID
		}
		c.evidenceVersion++
		return true, nil
	}
	work.jobID = shellJobID
	work.cancel = cancel
	work.committed = true
	if c.stopCoversLocked(work.owner.delegateID) {
		c.stop.work[token] = shellJobID
	}
	c.evidenceVersion++
	return false, nil
}

func (c *delegateTreeController) AbortShellWork(token delegateWorkToken) error {
	defer c.retirementChanged()
	c.mu.Lock()
	defer c.mu.Unlock()
	work := c.work[token.processID]
	if work == nil || work.token != token || work.committed {
		return errDelegateStaleLease
	}
	delete(c.work, token.processID)
	untrackStopLocked(c, func(s *delegateStopState) map[delegateWorkToken]string { return s.work }, token)
	c.evidenceVersion++
	return nil
}

func (c *delegateTreeController) ReportShellFinished(token delegateWorkToken, shellJobID string) (delegateMutationPlans, error) {
	defer c.retirementChanged()
	c.mu.Lock()
	defer c.mu.Unlock()
	work := c.work[token.processID]
	if work == nil || work.token != token || !work.committed || work.jobID != shellJobID {
		return delegateMutationPlans{}, errDelegateStaleLease
	}
	delete(c.work, token.processID)
	untrackStopLocked(c, func(s *delegateStopState) map[delegateWorkToken]string { return s.work }, token)
	c.evidenceVersion++
	return delegateMutationPlans{}, nil
}
