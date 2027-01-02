package hosts

import (
	"sync"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/sshconn"
)

// AttachRecord is one host's retained attach state: what the lifecycle events
// say about an in-progress or failed attach, plus the last-known facts of the
// last row that rendered attached.
type AttachRecord struct {
	midAttach      bool
	lastErr        string
	lastDiagnostic *appwire.HostDiagnostic
	known          appwire.HostRow
	retiredThrough uint64
}

// AttachState retains per-host attach records from the SSH manager's lifecycle
// events and from attached rows this surface renders, so offline and
// in-progress rows keep the metadata the wire contract promises. It is
// generation-scoped, not merely name-keyed: an update retires the identity a
// name's record describes, and only rows above the retired mark are served or
// may write back.
type AttachState struct {
	mu      sync.Mutex
	records map[string]*AttachRecord
}

// NewAttachState constructs an empty AttachState.
func NewAttachState() *AttachState {
	return &AttachState{records: map[string]*AttachRecord{}}
}

// LastDiagnostic returns a copy of the name's last attach failure
// classification without dialing, respecting retired entry generations.
func (s *AttachState) LastDiagnostic(name string, generation uint64) *appwire.HostDiagnostic {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.records[name]
	if rec == nil || (generation != 0 && generation <= rec.retiredThrough) {
		return nil
	}
	return CloneDiagnostic(rec.lastDiagnostic)
}

// HasRecord reports whether state currently holds a record for name.
func (s *AttachState) HasRecord(name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.records[name] != nil
}

// RetiredThrough returns the highest entry generation retired for name, or 0
// when no identity has been retired.
func (s *AttachState) RetiredThrough(name string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.records[name]
	if rec == nil {
		return 0
	}
	return rec.retiredThrough
}

// Observe records one SSH lifecycle event. It only writes the map: it runs
// from sshconn's OnEvent with the per-host lock held, so it must never call
// back into the manager.
func (s *AttachState) Observe(ev sshconn.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.records[ev.Host]
	if rec == nil {
		rec = &AttachRecord{}
		s.records[ev.Host] = rec
	}
	switch ev.Kind {
	case sshconn.EventAttached:
		rec.midAttach = false
		rec.lastErr = ""
		rec.lastDiagnostic = nil
	case sshconn.EventFailed:
		rec.midAttach = false
		if ev.Err != nil {
			diag := ClassifyError(ev.Host, ev.Err)
			rec.lastErr = attachErrorMessage(diag)
			rec.lastDiagnostic = &diag
		}
	case sshconn.EventDetached:
		// A reconnecting detach does not end the in-progress attach: the
		// supervisor's link-drop path emits StateReconnecting immediately
		// before this event and keeps retrying through its backoff.
		if ev.State != sshconn.StateReconnecting {
			rec.midAttach = false
		}
	case sshconn.EventState:
		switch ev.State {
		case sshconn.StatePreflighting, sshconn.StateDeploying, sshconn.StateRestarting,
			sshconn.StateAttaching, sshconn.StateReconnecting:
			rec.midAttach = true
		default:
			rec.midAttach = false
		}
		if ev.Err != nil {
			diag := ClassifyError(ev.Host, ev.Err)
			rec.lastErr = attachErrorMessage(diag)
			rec.lastDiagnostic = &diag
		}
	}
}

func attachErrorMessage(diag appwire.HostDiagnostic) string {
	if diag.Detail != "" {
		return diag.Detail
	}
	return diag.Summary
}

// FactsValidity records which of an attached row's fact fields the live
// lookups actually refreshed: the handshake seam owns the server identity
// pair, the facts seam the hub/os/arch triple.
type FactsValidity struct {
	Handshake bool
	Facts     bool
}

// RecordKnown keeps the facts of the last row that rendered attached, so the
// host's later offline rows still render them. Only fields whose live lookup
// succeeded are written, and rows at or below the name's retired mark write
// nothing.
func (s *AttachState) RecordKnown(row appwire.HostRow, validity FactsValidity, gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.records[row.Name]
	if rec != nil && gen <= rec.retiredThrough {
		return
	}
	if rec == nil {
		rec = &AttachRecord{}
		s.records[row.Name] = rec
	}
	if validity.Handshake {
		rec.known.ServerName = row.ServerName
		rec.known.ServerVersion = row.ServerVersion
	}
	if validity.Facts {
		rec.known.HubVersion = row.HubVersion
		rec.known.OS = row.OS
		rec.known.Arch = row.Arch
	}
}

// Apply folds the retained record into row: the attach state always, the
// last-known facts only when the row is not attached. Rows at or below the
// name's retired mark fold nothing.
func (s *AttachState) Apply(row *appwire.HostRow, gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.records[row.Name]
	if rec == nil || gen <= rec.retiredThrough {
		return
	}
	row.MidAttach = rec.midAttach
	row.LastAttachErr = rec.lastErr
	row.LastAttachDiagnostic = CloneDiagnostic(rec.lastDiagnostic)
	if !row.Attached {
		row.ServerName = rec.known.ServerName
		row.ServerVersion = rec.known.ServerVersion
		row.HubVersion = rec.known.HubVersion
		row.OS = rec.known.OS
		row.Arch = rec.known.Arch
	}
}

// Retire drops the record's content for name and marks every row whose entry
// generation is <= gen as retired. The mark is monotonic.
func (s *AttachState) Retire(name string, gen uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.records[name]
	if rec == nil {
		rec = &AttachRecord{}
		s.records[name] = rec
	}
	if gen > rec.retiredThrough {
		rec.retiredThrough = gen
	}
	rec.midAttach = false
	rec.lastErr = ""
	rec.lastDiagnostic = nil
	rec.known = appwire.HostRow{}
}

// Remove drops name's record; a removed or re-added host starts clean.
func (s *AttachState) Remove(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.records, name)
}

// Detach sweeps name's record and hands it back, so a caller whose commit fails
// can restore it unchanged.
func (s *AttachState) Detach(name string) *AttachRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec := s.records[name]
	delete(s.records, name)
	return rec
}

// Restore puts back the record Detach handed out — or leaves the entry absent
// when there was none.
func (s *AttachState) Restore(name string, rec *AttachRecord) {
	if rec == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.records[name] = rec
}
