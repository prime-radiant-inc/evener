package delegatestore

import "testing"

func TestNearestReachableAttentionAncestorLocked(t *testing.T) {
	t.Parallel()
	t.Run("empty parentID", func(t *testing.T) {
		if id := (State{}).NearestReachableAttentionAncestor(""); id != "" {
			t.Fatalf("expected empty, got %q", id)
		}
	})
	t.Run("direct parent reachable", func(t *testing.T) {
		state := State{
			"dlg_parent": &Aggregate{
				Resumable: true,
				Phase:     PhaseIdle,
			},
		}
		id := state.NearestReachableAttentionAncestor("dlg_parent")
		if id != "dlg_parent" {
			t.Fatalf("expected dlg_parent, got %q", id)
		}
	})
	t.Run("parent not resumable", func(t *testing.T) {
		state := State{
			"dlg_parent": &Aggregate{
				Resumable: false,
				Phase:     PhaseIdle,
			},
		}
		id := state.NearestReachableAttentionAncestor("dlg_parent")
		if id != "" {
			t.Fatalf("expected empty for non-resumable parent, got %q", id)
		}
	})
	t.Run("parent not idle", func(t *testing.T) {
		state := State{
			"dlg_parent": &Aggregate{
				Resumable: true,
				Phase:     PhaseRunning,
			},
		}
		id := state.NearestReachableAttentionAncestor("dlg_parent")
		if id != "" {
			t.Fatalf("expected empty for non-idle parent, got %q", id)
		}
	})
	t.Run("parent has pending stop", func(t *testing.T) {
		state := State{
			"dlg_parent": &Aggregate{
				Resumable:      true,
				Phase:          PhaseIdle,
				PendingStopSeq: 5,
			},
		}
		id := state.NearestReachableAttentionAncestor("dlg_parent")
		if id != "" {
			t.Fatalf("expected empty for parent with pending stop, got %q", id)
		}
	})
	t.Run("nil parent aggregate", func(t *testing.T) {
		state := State{
			"dlg_parent": nil,
		}
		id := state.NearestReachableAttentionAncestor("dlg_parent")
		if id != "" {
			t.Fatalf("expected empty for nil parent, got %q", id)
		}
	})
	t.Run("grandparent reachable", func(t *testing.T) {
		state := State{
			"dlg_parent": &Aggregate{
				Resumable:  false,
				Phase:      PhaseClosed,
				Descriptor: Descriptor{ParentDelegateID: "dlg_grand"},
			},
			"dlg_grand": &Aggregate{
				Resumable: true,
				Phase:     PhaseIdle,
			},
		}
		id := state.NearestReachableAttentionAncestor("dlg_parent")
		if id != "dlg_grand" {
			t.Fatalf("expected dlg_grand, got %q", id)
		}
	})
	t.Run("chain all unreachable", func(t *testing.T) {
		state := State{
			"dlg_a": &Aggregate{
				Resumable:  false,
				Phase:      PhaseClosed,
				Descriptor: Descriptor{ParentDelegateID: "dlg_b"},
			},
			"dlg_b": &Aggregate{
				Resumable:  false,
				Phase:      PhaseClosed,
				Descriptor: Descriptor{ParentDelegateID: ""},
			},
		}
		id := state.NearestReachableAttentionAncestor("dlg_a")
		if id != "" {
			t.Fatalf("expected empty for all-unreachable chain, got %q", id)
		}
	})
}
