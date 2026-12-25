package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/delegatestore"
)

// leaseAdmissionFixture is a controller holding one running delegate whose lease
// is current, bound to a ready runtime, and admissible.
func leaseAdmissionFixture() (*delegateTreeController, delegateLease) {
	lease := delegateLease{delegateID: "dlg_1", generation: 1}
	return &delegateTreeController{
		durable: map[string]*delegatestore.Aggregate{
			"dlg_1": {Generation: 1, CurrentRunOpen: true, Resumable: true, Phase: delegatestore.PhaseRunning},
		},
		live: map[string]*delegateLiveState{
			"dlg_1": {binding: &delegateRuntimeBinding{lease: lease, ready: true}},
		},
		reclaiming: map[string]uint64{},
	}, lease
}

// A lease is exact only while its generation is the open one and the live
// binding was made for that same lease. Each row breaks one of those facts.
func TestExactLeaseLocked(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		spoil func(*delegateTreeController)
	}{
		{"unknown delegate", func(c *delegateTreeController) { delete(c.durable, "dlg_1") }},
		{"later generation", func(c *delegateTreeController) { c.durable["dlg_1"].Generation = 2 }},
		{"run already closed", func(c *delegateTreeController) { c.durable["dlg_1"].CurrentRunOpen = false }},
		{"no live state", func(c *delegateTreeController) { delete(c.live, "dlg_1") }},
		{"no binding", func(c *delegateTreeController) { c.live["dlg_1"].binding = nil }},
		{"binding of another lease", func(c *delegateTreeController) { c.live["dlg_1"].binding.lease.generation = 2 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, lease := leaseAdmissionFixture()
			if aggregate, live, err := c.exactLeaseLocked(lease); err != nil || aggregate != c.durable["dlg_1"] || live != c.live["dlg_1"] {
				t.Fatalf("current lease = (%p, %p, %v), want the delegate's own state", aggregate, live, err)
			}
			tc.spoil(c)
			if _, _, err := c.exactLeaseLocked(lease); !errors.Is(err, errDelegateStaleLease) {
				t.Fatalf("err = %v, want errDelegateStaleLease", err)
			}
		})
	}
}

// An exact lease is still refused while anything fences new work on the
// delegate. Each row raises one fence on an otherwise admissible lease.
func TestAdmitLeaseLocked(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		fence func(*delegateTreeController)
	}{
		{"controller closing", func(c *delegateTreeController) { c.closing = true }},
		{"runtime being reclaimed", func(c *delegateTreeController) { c.reclaiming["dlg_1"] = 1 }},
		{"recovery required", func(c *delegateTreeController) { c.live["dlg_1"].recoveryRequired = true }},
		{"stop pending", func(c *delegateTreeController) { c.durable["dlg_1"].PendingStopSeq = 1 }},
		{"no longer resumable", func(c *delegateTreeController) { c.durable["dlg_1"].Resumable = false }},
		{"runtime not ready", func(c *delegateTreeController) { c.live["dlg_1"].binding.ready = false }},
		{"ancestor stopping", func(c *delegateTreeController) {
			c.durable["dlg_1"].Descriptor.ParentDelegateID = "dlg_parent"
			c.durable["dlg_parent"] = &delegatestore.Aggregate{Resumable: true, PendingStopSeq: 1}
		}},
		{"another phase", func(c *delegateTreeController) { c.durable["dlg_1"].Phase = delegatestore.PhaseStopping }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c, lease := leaseAdmissionFixture()
			if _, _, err := c.admitLeaseLocked(lease, delegatestore.PhaseRunning); err != nil {
				t.Fatalf("unfenced lease refused: %v", err)
			}
			tc.fence(c)
			if _, _, err := c.admitLeaseLocked(lease, delegatestore.PhaseRunning); !errors.Is(err, errDelegateTargetBusy) {
				t.Fatalf("err = %v, want errDelegateTargetBusy", err)
			}
		})
	}
}

// TestDelegateActorDescribe covers the describe method on delegateActor.
func TestDelegateActorDescribe(t *testing.T) {
	t.Parallel()
	t.Run("with lease", func(t *testing.T) {
		lease := delegateLease{delegateID: "dlg_1", generation: 1}
		a := delegateActor{lease: &lease}
		if got := a.describe(); got != "delegate dlg_1" {
			t.Fatalf("expected 'delegate dlg_1', got %q", got)
		}
	})
	t.Run("with root session", func(t *testing.T) {
		a := delegateActor{rootSessionID: "root-sess"}
		if got := a.describe(); got != "root session root-sess" {
			t.Fatalf("expected 'root session root-sess', got %q", got)
		}
	})
	t.Run("empty", func(t *testing.T) {
		a := delegateActor{}
		if got := a.describe(); got != "" {
			t.Fatalf("expected empty, got %q", got)
		}
	})
}
