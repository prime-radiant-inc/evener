package agent

import (
	"sync"
	"testing"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/model"
)

// A parent may bind a child to its next run while a turn of the child's last run
// still reports, plans requests or saves its config. Nothing orders the two, so
// under the race detector each pair fails if they share an unguarded field.
func TestDelegateReportBindingMayChangeDuringAChildTurn(t *testing.T) {
	// Not parallel: the detector blames a race on whichever tests are running.
	for name, turn := range map[string]func(*Session){
		"activity report":    func(s *Session) { s.noteParentJobActivity(jobPhaseToolRunning) },
		"intent report":      func(s *Session) { s.noteParentJobIntent("reading files") },
		"human partner test": func(s *Session) { s.isInteractiveRoot(); s.hasHumanPartnerToAsk() },
		"continuation plan":  func(s *Session) { model.SelectContinuationAnchor(s.configSnapshot().SystemPromptAsUser, nil) },
		"config snapshot":    func(s *Session) { _ = s.cfg.toSnapshot() },
	} {
		t.Run(name, func(t *testing.T) {
			f := newWedgedDelegateFixture(t, "dlg_rebound")
			bind := func() { bindDelegateActivityToOwner(f.child, f.root.delegateController, f.lease, f.root) }
			bind()
			start := make(chan struct{})
			var both sync.WaitGroup
			both.Go(func() { <-start; turn(f.child) })
			both.Go(func() { <-start; bind() })
			close(start)
			both.Wait()
		})
	}
}

// A report whose binding was read just before the child was bound to its next run
// still names the old run, so it cannot change what the new run shows. Not
// parallel: the fixture shortens the close budget of the whole process.
func TestDelegateReportFromAnEarlierBindingLeavesTheNewRunAlone(t *testing.T) {
	f := newWedgedDelegateFixture(t, "dlg_rebound")
	c := f.root.delegateController
	bindDelegateActivityToOwner(f.child, c, f.lease, f.root)
	f.child.noteParentJobIntent("first run")
	c.mu.Lock()
	if got := c.durable[f.delegateID].LatestIntent; got != "first run" {
		c.mu.Unlock()
		t.Fatalf("intent while the run is current = %q, want the reported one", got)
	}
	next := delegateLease{delegateID: f.delegateID, generation: f.lease.generation + 1}
	aggregate, live := c.durable[f.delegateID], c.live[f.delegateID]
	aggregate.Generation, aggregate.Phase = next.generation, delegatestore.PhaseRunning
	live.binding = &delegateRuntimeBinding{lease: next, runtime: f.child, cancel: func() {}, ready: true}
	c.mu.Unlock()

	f.child.noteParentJobIntent("late from the first run")
	c.mu.Lock()
	got := c.durable[f.delegateID].LatestIntent
	c.mu.Unlock()
	if got != "first run" {
		t.Fatalf("intent after a late report = %q, want it unchanged", got)
	}
	bindDelegateActivityToOwner(f.child, c, next, f.root)
	f.child.noteParentJobIntent("second run")
	c.mu.Lock()
	defer c.mu.Unlock()
	if got := c.durable[f.delegateID].LatestIntent; got != "second run" {
		t.Fatalf("intent after the new binding = %q, want the new run's report", got)
	}
}
