package appsource

import "testing"

// fakeSource is a registry entry that answers only ID. The embedded nil
// Source panics on any other call, so a registry that starts calling one fails
// loudly.
type fakeSource struct {
	Source
	id string
}

func (f fakeSource) ID() string { return f.id }

func TestRegistryRoutesByRefSource(t *testing.T) {
	reg := NewRegistry()
	reg.Add(fakeSource{id: "local"})
	src, err := reg.SourceForRef("local:th_1")
	if err != nil {
		t.Fatalf("SourceForRef: %v", err)
	}
	if src.ID() != "local" {
		t.Fatalf("source=%q", src.ID())
	}
}

func TestRegistryRejectsMissingSource(t *testing.T) {
	reg := NewRegistry()
	if _, err := reg.SourceForRef("remote:th_1"); err == nil {
		t.Fatal("expected missing source error")
	}
}

func TestRegistryAllReturnsSourcesInIDOrder(t *testing.T) {
	reg := NewRegistry()
	// Insert in non-lexicographic order; "evener" sorts between "daemon" and "local",
	// so all three positions must be correct — a random permutation matches in only 1/6 runs.
	reg.Add(fakeSource{id: "evener"})
	reg.Add(fakeSource{id: "daemon"})
	reg.Add(fakeSource{id: "local"})

	sources := reg.All()
	if len(sources) != 3 {
		t.Fatalf("sources=%d", len(sources))
	}
	if sources[0].ID() != "daemon" || sources[1].ID() != "evener" || sources[2].ID() != "local" {
		t.Fatalf("source order=%s,%s,%s", sources[0].ID(), sources[1].ID(), sources[2].ID())
	}
}

func TestRegistryRemove(t *testing.T) {
	r := NewRegistry()
	src := fakeSource{id: "local"}
	r.Add(src)
	if _, ok := r.Source("local"); !ok {
		t.Fatal("source not added")
	}
	r.Remove("local")
	if _, ok := r.Source("local"); ok {
		t.Fatal("source not removed")
	}
	// Removing a missing id is a no-op.
	r.Remove("nonexistent")
}
