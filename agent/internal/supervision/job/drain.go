package job

import "primeradiant.com/evener/agent/internal/jobstore"

// OwnedShell includes promoted shells. The journal does not preserve a shell's
// execution mode. Forwarded copies belong to the descendant that launched them.
func OwnedShell(rec *jobstore.JobRecord, sessionID string) bool {
	return rec != nil && rec.Type == jobstore.JobShell &&
		(rec.OwnerSessionID == "" || rec.OwnerSessionID == sessionID)
}

// PendingShell selects the owned notifications that can keep the drain open
// after a run leaves the manager, even if the delivery queue is empty.
func PendingShell(rec *jobstore.JobRecord, sessionID string) bool {
	return OwnedShell(rec, sessionID) && rec.NotifyState == jobstore.NotifyPending
}

// Drain joins one journal selection to the manager's live runs. The manager
// holds its lock from LoadDrain through AddRunning and Outstanding so a run
// cannot disappear between the two halves of the count.
type Drain struct {
	sessionID      string
	stableParentID string
	records        map[string]*jobstore.JobRecord
	ids            []string
	background     []string
	attention      map[string]string
}

// LoadDrain needs the durable notification state for every running ID, plus
// owned pendings that may already have left the manager. running is a lookup
// under the store lock. An empty stableParentID disables attention handoff.
func LoadDrain(store *jobstore.Store, sessionID, stableParentID string, running func(string) bool) (*Drain, error) {
	records, err := store.LoadJobsWhere(func(rec *jobstore.JobRecord) bool {
		return running(rec.JobID) || PendingShell(rec, sessionID)
	})
	if err != nil {
		return nil, err
	}
	return &Drain{
		sessionID:      sessionID,
		stableParentID: stableParentID,
		records:        records,
		attention:      make(map[string]string),
	}, nil
}

// AddRunning borrows the live record and its terminal generation, if any.
// A finalizing run takes precedence over its pending copy. Only delivery or
// consumption of that exact generation settles it before removal.
func (d *Drain) AddRunning(id string, rec *jobstore.JobRecord, stopStatus jobstore.Status, terminalGen *string) {
	if !OwnedShell(rec, d.sessionID) {
		return
	}
	stored := d.records[id]
	delete(d.records, id)
	if terminalGen != nil && stored != nil && stored.TerminalGen == *terminalGen &&
		(stored.NotifyState == jobstore.NotifyDelivered || stored.NotifyState == jobstore.NotifyConsumed) {
		return
	}
	d.ids = append(d.ids, id)
	if terminalGen != nil && d.stableParentID != "" && rec.ParentDelegateID == d.stableParentID {
		d.attention[id] = *terminalGen
	}
	// Stopping and finalizing shells still owe a completion, but neither is
	// live background work to announce to the model.
	if rec.Background && stopStatus == "" && terminalGen == nil {
		d.background = append(d.background, id)
	}
}

// Outstanding lists live runs first, then durable-only pendings. The returned
// generations identify completions to check for handoff after unlocking.
func (d *Drain) Outstanding() (ids, background []string, attention map[string]string) {
	ids = d.ids
	for id, rec := range d.records {
		if !PendingShell(rec, d.sessionID) {
			continue
		}
		ids = append(ids, id)
		if d.stableParentID != "" && rec.ParentDelegateID == d.stableParentID && rec.TerminalGen != "" {
			d.attention[id] = rec.TerminalGen
		}
	}
	return ids, d.background, d.attention
}
