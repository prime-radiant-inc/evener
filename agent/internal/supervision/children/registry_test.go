package children

import (
	"errors"
	"testing"
)

type child struct{ id string }

func TestSubagentManager_TrackGetRemove(t *testing.T) {
	t.Parallel()
	var m Registry[*child]

	if got := m.Get("missing"); got != nil {
		t.Fatalf("get on empty manager: got %v, want nil", got)
	}

	a := &child{id: "a"}
	b := &child{id: "b"}
	m.Track(a.id, a)
	m.Track(b.id, b)

	if got := m.Get("a"); got != a {
		t.Fatalf("get(a): got %v, want %v", got, a)
	}
	if got := m.Get("b"); got != b {
		t.Fatalf("get(b): got %v, want %v", got, b)
	}

	m.Remove("a")
	if got := m.Get("a"); got != nil {
		t.Fatalf("get(a) after remove: got %v, want nil", got)
	}
	if got := m.Get("b"); got != b {
		t.Fatalf("get(b) after removing a: got %v, want %v", got, b)
	}
}

func TestSubagentManager_BeginReconstructionWaitsForPendingBeforePublishedChild(t *testing.T) {
	t.Parallel()
	var m Registry[*child]
	childID := "child"
	published := &child{id: childID}
	_, pending, leader, err := m.BeginReconstruction(childID)
	if err != nil || !leader {
		t.Fatalf("beginReconstruction = leader:%v err:%v, want leader", leader, err)
	}
	m.Track(childID, published)

	existing, gotPending, started, err := m.BeginReconstruction(childID)
	if err != nil {
		t.Fatalf("beginReconstruction returned error: %v", err)
	}
	if existing != nil {
		t.Fatalf("existing = %p, want nil while reconstruction is pending", existing)
	}
	if gotPending != pending {
		t.Fatalf("pending = %p, want %p", gotPending, pending)
	}
	if started {
		t.Fatal("started = true, want false while reconstruction is pending")
	}
	failure := errors.New("restore")
	m.FinishReconstruction(childID, pending, published, failure)
	if got, err := gotPending.Wait(); got != published || !errors.Is(err, failure) {
		t.Fatalf("joined reconstruction = %p, %v", got, err)
	}
}

func TestReconstructionBindsWinnerBeforePublication(t *testing.T) {
	t.Parallel()
	var m Registry[*child]
	candidate, resident := &child{id: "c"}, &child{id: "c"}
	failure := errors.New("bind")
	got, inserted, err := m.AdmitReconstructed("c", candidate, func(selected *child) error {
		if selected != candidate || m.Get("c") != nil {
			t.Fatal("binding must precede publication of the selected candidate")
		}
		return failure
	})
	if got != nil || inserted || !errors.Is(err, failure) || m.Get("c") != nil {
		t.Fatalf("failed bind = %p, %v, %v; resident = %p", got, inserted, err, m.Get("c"))
	}
	got, inserted, err = m.AdmitReconstructed("c", resident, func(*child) error { return nil })
	if err != nil || !inserted || got != resident || m.Get("c") != resident {
		t.Fatalf("successful bind = %p, %v, %v; resident = %p", got, inserted, err, m.Get("c"))
	}
	var bound *child
	got, inserted, err = m.AdmitReconstructed("c", candidate, func(selected *child) error {
		bound = selected
		return nil
	})
	if err != nil || inserted || got != resident || bound != resident || m.Get("c") != resident {
		t.Fatalf("collision = %p, %v, %v; bound = %p", got, inserted, err, bound)
	}
	m.RemoveIf("c", func(c *child) bool { return c == candidate })
	if m.Get("c") != resident {
		t.Fatal("removing the rejected candidate evicted the resident")
	}
}

func TestSubagentManager_DrainForCloseReturnsAllAndClears(t *testing.T) {
	t.Parallel()
	var m Registry[*child]

	want := map[string]*child{
		"a": {id: "a"},
		"b": {id: "b"},
		"c": {id: "c"},
	}
	for _, sub := range want {
		m.Track(sub.id, sub)
	}

	drained := m.DrainForClose()
	if len(drained) != len(want) {
		t.Fatalf("drainForClose returned %d entries, want %d", len(drained), len(want))
	}
	seen := map[string]bool{}
	for _, sub := range drained {
		if want[sub.id] != sub {
			t.Fatalf("drainForClose returned unexpected subagent for id %q", sub.id)
		}
		seen[sub.id] = true
	}
	for id := range want {
		if !seen[id] {
			t.Fatalf("drainForClose did not return subagent %q", id)
		}
	}

	// The map must be cleared: a subsequent get returns nil and a second
	// drain returns nothing.
	for id := range want {
		if got := m.Get(id); got != nil {
			t.Fatalf("get(%q) after drain: got %v, want nil", id, got)
		}
	}
	if again := m.DrainForClose(); len(again) != 0 {
		t.Fatalf("second drainForClose returned %d entries, want 0", len(again))
	}
}

func TestSubagentManager_Get(t *testing.T) {
	t.Parallel()
	var m Registry[*child]
	if got := m.Get("nonexistent"); got != nil {
		t.Fatal("expected nil for nonexistent subagent")
	}
}

func TestSubagentManager_BeginReconstruction_Closing(t *testing.T) {
	t.Parallel()
	var m Registry[*child]
	m.DrainForClose()
	_, _, _, err := m.BeginReconstruction("child1")
	if !errors.Is(err, errClosing) {
		t.Fatalf("error = %v, want errClosing", err)
	}
}

func TestSubagentManager_TrackIfAbsent_Closing(t *testing.T) {
	t.Parallel()
	var m Registry[*child]
	m.DrainForClose()
	sub := &child{id: "test"}
	_, _, err := m.TrackIfAbsent(sub.id, sub)
	if !errors.Is(err, errClosing) {
		t.Fatalf("error = %v, want errClosing", err)
	}
}

func TestSubagentManager_AdmitReconstructed_Closing(t *testing.T) {
	t.Parallel()
	var m Registry[*child]
	m.DrainForClose()
	_, _, err := m.AdmitReconstructed("", nil, func(s *child) error { return nil })
	if !errors.Is(err, errClosing) {
		t.Fatalf("error = %v, want errClosing", err)
	}
}

func TestSubagentManager_AdmitReconstructed_NilSub(t *testing.T) {
	t.Parallel()
	var m Registry[*child]
	_, _, err := m.AdmitReconstructed("", nil, func(s *child) error { return nil })
	if err == nil {
		t.Fatal("expected error for nil sub")
	}
}

func TestSubagentReconstructionWait(t *testing.T) {
	t.Parallel()
	r := &Reconstruction[*child]{done: make(chan struct{})}
	go func() {
		close(r.done)
	}()
	sub, err := r.Wait()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if sub != nil {
		t.Fatal("expected nil sub")
	}
}
