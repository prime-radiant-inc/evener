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

func TestCompletingInputKeepsSiblingClaim(t *testing.T) {
	t.Parallel()
	var claims InputClaims[runLease]
	first := Bind(runLease{"first", 1}, new(int), false)
	second := Bind(runLease{"second", 1}, new(int), false)
	if !first.ClaimInput(&claims, 1) || !second.ClaimInput(&claims, 2) {
		t.Fatal("could not start both children")
	}
	if first.CompleteInput(&claims, 1, false) != InputAccepted || first.Ready() {
		t.Fatal("failed input must release its claim without publishing readiness")
	}
	if claims.Intersects(map[string]struct{}{"first": {}}) || !claims.Intersects(map[string]struct{}{"second": {}}) {
		t.Fatal("only the sibling still writing input should block reclamation")
	}
	if second.CompleteInput(&claims, 2, true) != InputAccepted || !second.Ready() || claims.Len() != 0 {
		t.Fatal("committed sibling input must publish readiness and release the final claim")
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
