package main

import (
	"slices"

	"primeradiant.com/evener/agent"
)

func (d *acpDelegateDriver) BeginChildRun(sessionID string) (func(), error) {
	if d.worker != nil {
		if retirement := d.worker.retirement.Load(); retirement != nil {
			return retirement.BeginMutation(sessionID, "delegate_drive")
		}
	}
	return func() {}, nil
}

func (w *acpWorker) delegateRetirementBlocked(archived bool) bool {
	if c := w.delegates.Load(); c != nil && c.RetirementBlocked() {
		return true
	}
	d := w.driver
	if d == nil {
		return false
	}
	if slices.ContainsFunc(d.liveChildFullHosts(), agent.ExternalChildRetirementBlocked) {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.spawning) != 0 {
		return true
	}
	// Archive permits releasing a resident that cannot resume, but never
	// interrupts an active turn, job, watch or pending teardown.
	if archived {
		return false
	}
	for _, child := range d.children {
		if child.live() && (!child.store.SupportsResumeRecorded() || child.store.VendorID() == "") {
			return true
		}
	}
	return false
}
