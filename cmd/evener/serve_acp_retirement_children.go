package main

func (w *acpWorker) delegateRetirementBlocked(archived bool) bool {
	if c := w.delegates.Load(); c != nil && c.RetirementBlocked() {
		return true
	}
	d := w.driver
	if d == nil {
		return false
	}
	for _, host := range d.liveChildFullHosts() {
		if host.RetirementBlocked() {
			return true
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.spawning) != 0 {
		return true
	}
	// Archive permits releasing a resident that cannot resume, but never
	// interrupts an active turn, job, watch or pending teardown.
	if !archived {
		for _, child := range d.children {
			if child.live() && (!child.store.SupportsResumeRecorded() || child.store.VendorID() == "") {
				return true
			}
		}
	}
	return false
}
