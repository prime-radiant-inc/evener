package children

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

type runLease struct {
	id  string
	run uint64
}

func (l runLease) DelegateRun() (string, uint64) { return l.id, l.run }

func TestGenerationRequiresOpenRunAndExactBinding(t *testing.T) {
	t.Parallel()
	lease := runLease{"child", 1}
	gen := Bind(lease, new(int), false)
	run := &delegatestore.Aggregate{Generation: 1, CurrentRunOpen: true}
	var missing *Generation[runLease, *int]
	if gen.Check(lease, run) != Exact || gen.Check(lease, nil) != Expired || missing.Check(lease, run) != Unbound || gen.Check(runLease{"other", 1}, run) != Unbound {
		t.Fatal("lease must name the open run and its bound delegate")
	}
	run.CurrentRunOpen = false
	if gen.Check(lease, run) != Expired {
		t.Fatal("accepted a closed run")
	}
	run.CurrentRunOpen = true
	run.Generation++
	if gen.Check(lease, run) != Expired || gen.Check(runLease{"child", 2}, run) != Unbound {
		t.Fatal("treated a previous generation as the current binding")
	}
}

func TestGenerationInputClaimFollowsRuntime(t *testing.T) {
	t.Parallel()
	var claims InputClaims[runLease]
	lease := runLease{"child", 1}
	gen := Bind(lease, (*int)(nil), false)
	runtime := new(int)
	if gen.ClaimInput(&claims, 1) || !gen.Attach(runtime) || gen.Attach(new(int)) {
		t.Fatal("input must bind to one runtime")
	}
	if !gen.ClaimInput(&claims, 1) || gen.ClaimInput(&claims, 2) || gen.CompleteInput(&claims, 2, true) != StaleInput || !claims.Holds(1, lease) {
		t.Fatal("the exact first input claim must survive other attempts")
	}
	gen.AbandonInput(&claims)
	if claims.Len() != 0 || gen.CompleteInput(&claims, 1, true) != StaleInput || gen.Ready() {
		t.Fatal("released claim still active")
	}
	if !gen.ClaimInput(&claims, 2) {
		t.Fatal("could not reclaim input")
	}
	gen.Detach(runtime)
	if gen.CompleteInput(&claims, 2, true) != InputUnavailable || gen.Ready() || claims.Len() != 0 {
		t.Fatal("detached input must be consumed without publishing readiness")
	}
	if !gen.Attach(runtime) || !gen.ClaimInput(&claims, 3) || gen.CompleteInput(&claims, 3, true) != InputAccepted || !gen.Ready() || gen.ClaimInput(&claims, 4) {
		t.Fatal("committed input must mark the generation ready exactly once")
	}
}

type completionPacket []byte

func (p completionPacket) Clone() completionPacket { return slices.Clone(p) }

func TestDelegateGenerationEvidenceEscalationIsMonotonic(t *testing.T) {
	t.Parallel()
	evidence := NewEvidence[completionPacket](delegatestore.TriggerAttention)
	if !evidence.RequireReport() || evidence.RequireReport() || evidence.RecordNoAction() {
		t.Fatal("report escalation must change evidence once and preclude no-action")
	}
	if snapshot := evidence.Facts(); snapshot.Requirement != ReportRequired || snapshot.Outcome != NoOutcome || snapshot.TerminalSeen {
		t.Fatalf("escalated evidence = %#v, want report-required with no outcome", snapshot)
	}
}

func TestGenerationTerminalSupersedesNoAction(t *testing.T) {
	t.Parallel()
	evidence := NewEvidence[completionPacket](delegatestore.TriggerAttention)
	if evidence.Facts().Decision() != NeedsNudge || !evidence.RecordNoAction() || evidence.Facts().Decision() != FinishNoAction {
		t.Fatal("no-action did not authorize an attention finish")
	}
	packet := completionPacket{1}
	evidence.RetainFallback(packet)
	packet[0] = 2
	got := evidence.Fallback()
	if (*got)[0] != 1 {
		t.Fatal("fallback changed with its source")
	}
	(*got)[0] = 3
	if (*evidence.Fallback())[0] != 1 {
		t.Fatal("fallback changed through its reader")
	}
	if !evidence.RecordTerminal() || evidence.RecordTerminal() || evidence.RecordNoAction() || evidence.Facts().Decision() != UseExistingTerminal {
		t.Fatal("terminal must take precedence and latch once")
	}
}
