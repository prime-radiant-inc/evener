package hub

import (
	"testing"

	"primeradiant.com/evener/appwire"
)

// TestAppThreadTreeEntries_ForkedRemoteThreadStampsDivergenceTurn pins issue
// #152: a remote thread with a ParentRef (forked) must not leave DivergenceTurn
// at zero. The kata 96cp invariant is ParentSessionID != "" implies DivergenceTurn
// >= 1 (every fork writer validates divergenceTurn >= 1; a zero with a parent
// implies a spawned delegate). A hub-synthesized meta with ParentSessionID set
// and DivergenceTurn 0 would be misclassified as a delegate by any consumer
// applying the invariant.
func TestAppThreadTreeEntries_ForkedRemoteThreadStampsDivergenceTurn(t *testing.T) {
	thread := appwire.Thread{
		Source:    "remote",
		ID:        "child-thread-1",
		SessionID: "child-session-1",
		Evener: appwire.EvenerThread{
			Ref:       "remote:child-thread-1",
			ParentRef: "remote:parent-thread-1",
		},
	}
	meta, _, ok := appThreadTreeEntries(thread)
	if !ok {
		t.Fatalf("appThreadTreeEntries returned ok=false for a thread with a valid ref")
	}
	if meta.ParentSessionID == "" {
		t.Fatalf("ParentSessionID is empty; the thread's ParentRef did not resolve (setup error)")
	}
	if meta.DivergenceTurn == 0 {
		t.Fatalf("issue #152: DivergenceTurn is 0 while ParentSessionID=%q is set; "+
			"the kata 96cp invariant (ParentSessionID != \"\" implies DivergenceTurn >= 1, i.e. a fork not a delegate) "+
			"is violated. A hub-synthesized meta with a parent and zero divergence would be "+
			"misclassified as a delegate by any consumer applying the invariant.", meta.ParentSessionID)
	}
	if meta.DivergenceTurn != 1 {
		t.Fatalf("DivergenceTurn=%d; the stamp must be exactly 1 — the true divergence turn is "+
			"unknowable from remote thread metadata, so 1 (the minimum legal fork turn) is the "+
			"deliberate marker value, and any other value would masquerade as real turn data",
			meta.DivergenceTurn)
	}
}

// TestAppThreadTreeEntries_SubagentKeepsDivergenceTurnZero pins the stamp's
// gate: a remote delegate (Kind "subagent") keeps DivergenceTurn 0 even though
// its ParentRef sets ParentSessionID. Parent-set-with-zero-divergence IS the
// delegate signal the 96cp invariant encodes; stamping a delegate would
// misclassify it as a fork — the same bug issue #152 fixes, mirrored.
func TestAppThreadTreeEntries_SubagentKeepsDivergenceTurnZero(t *testing.T) {
	thread := appwire.Thread{
		Source:    "remote",
		ID:        "delegate-thread-1",
		SessionID: "delegate-session-1",
		Evener: appwire.EvenerThread{
			Ref:       "remote:delegate-thread-1",
			ParentRef: "remote:parent-thread-1",
			Kind:      "subagent",
		},
	}
	meta, _, ok := appThreadTreeEntries(thread)
	if !ok {
		t.Fatalf("appThreadTreeEntries returned ok=false for a thread with a valid ref")
	}
	if !meta.IsSubagent || meta.ParentSessionID == "" {
		t.Fatalf("setup error: want a subagent with a parent, got IsSubagent=%v ParentSessionID=%q",
			meta.IsSubagent, meta.ParentSessionID)
	}
	if meta.DivergenceTurn != 0 {
		t.Fatalf("DivergenceTurn=%d on a delegate; must stay 0 — a stamped delegate would be "+
			"misclassified as a fork by any consumer applying the 96cp invariant", meta.DivergenceTurn)
	}
}

// TestAppThreadTreeEntries_NoParentLeavesDivergenceTurnZero pins the flip
// side: a thread with no ParentRef must leave DivergenceTurn at zero (it's not
// a fork).
func TestAppThreadTreeEntries_NoParentLeavesDivergenceTurnZero(t *testing.T) {
	thread := appwire.Thread{
		Source:    "remote",
		ID:        "standalone-thread",
		SessionID: "standalone-session",
		Evener: appwire.EvenerThread{
			Ref: "remote:standalone-thread",
		},
	}
	meta, _, ok := appThreadTreeEntries(thread)
	if !ok {
		t.Fatalf("appThreadTreeEntries returned ok=false for a thread with a valid ref")
	}
	if meta.ParentSessionID != "" {
		t.Fatalf("ParentSessionID=%q should be empty for a thread with no ParentRef", meta.ParentSessionID)
	}
	if meta.DivergenceTurn != 0 {
		t.Fatalf("DivergenceTurn=%d should be 0 for a thread with no parent (not a fork)", meta.DivergenceTurn)
	}
}

// TestAppThreadTreeEntries_CopiesManagerRole pins issue #8279's saved remote
// half: a remote thread's Manager bit must reach the synthesized metadata, or
// an ended or offline host's last-known row loses the badge its live row
// showed.
func TestAppThreadTreeEntries_CopiesManagerRole(t *testing.T) {
	thread := appwire.Thread{
		Source:    "remote",
		ID:        "manager-thread-1",
		SessionID: "manager-session-1",
		Evener: appwire.EvenerThread{
			Ref:     "remote:manager-thread-1",
			Manager: true,
		},
	}
	meta, _, ok := appThreadTreeEntries(thread)
	if !ok {
		t.Fatalf("appThreadTreeEntries returned ok=false for a thread with a valid ref")
	}
	if !meta.Manager {
		t.Fatal("a remote Manager's saved row loses the role: the synthesized meta does not carry Evener.Manager")
	}
}
