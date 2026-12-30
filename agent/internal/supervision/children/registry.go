// Package children tracks a parent's resident children, in-flight restores and drain state.
package children

import (
	"errors"
	"iter"
	"maps"
)

var errClosing = errors.New("session is closed")

// Registry uses the parent's lock. Callers hold it for every registry operation
// and release it before waiting for a reconstruction or closing a child.
// The zero registry is ready to use. A zero C means no child.
type Registry[C comparable] struct {
	members map[string]C
	pending map[string]*Reconstruction[C]
	closing bool
}

func (r *Registry[C]) Len() int { return len(r.members) }

func (r *Registry[C]) Get(id string) C { return r.members[id] }

// All iterates the live registry under the parent's lock.
func (r *Registry[C]) All() iter.Seq2[string, C] { return maps.All(r.members) }

// Snapshot copies the membership for use outside the parent's lock.
func (r *Registry[C]) Snapshot() []C {
	children := make([]C, 0, len(r.members))
	for _, child := range r.members {
		children = append(children, child)
	}
	return children
}

// Track publishes an already admitted child.
func (r *Registry[C]) Track(id string, child C) {
	if r.members == nil {
		r.members = make(map[string]C)
	}
	r.members[id] = child
}

func (r *Registry[C]) Remove(id string) { delete(r.members, id) }

func (r *Registry[C]) RemoveIf(id string, matches func(C) bool) {
	var zero C
	if child := r.members[id]; child != zero && matches(child) {
		r.Remove(id)
	}
}

// TrackIfAbsent returns the resident on collision. The caller disposes of
// the rejected candidate after releasing the lock.
func (r *Registry[C]) TrackIfAbsent(id string, child C) (C, bool, error) {
	var zero C
	if r.closing {
		return zero, false, errClosing
	}
	if existing := r.members[id]; existing != zero {
		return existing, false, nil
	}
	r.Track(id, child)
	return child, true, nil
}

// AdmitReconstructed binds the winning child before publication so close can
// observe only fully bound children. A failed bind leaves membership intact.
func (r *Registry[C]) AdmitReconstructed(id string, candidate C, bind func(C) error) (C, bool, error) {
	var zero C
	if r.closing {
		return zero, false, errClosing
	}
	if candidate == zero {
		return zero, false, errors.New("restored delegate runtime is unavailable")
	}
	winner := r.members[id]
	inserted := winner == zero
	if inserted {
		winner = candidate
	}
	if err := bind(winner); err != nil {
		return zero, false, err
	}
	if inserted {
		r.Track(id, winner)
	}
	return winner, inserted, nil
}

func (r *Registry[C]) Closing() bool { return r.closing }

// DrainForClose stops admission but leaves in-flight reconstructions for the
// parent to join separately.
func (r *Registry[C]) DrainForClose() []C {
	r.closing = true
	children := r.Snapshot()
	clear(r.members)
	return children
}
