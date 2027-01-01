package watch

import (
	"iter"
	"maps"
)

// Registry owns one job manager's active watch configurations and the
// configurations that have left the active set but still owe a terminal
// flush. Callers hold the manager's lock throughout each operation, including
// iteration, and release it before waiting. The zero value is ready to use.
type Registry[K comparable, V comparable] struct {
	entries  map[K]V
	detached map[V]struct{}
}

// Put stores value under key, replacing any existing entry.
func (r *Registry[K, V]) Put(key K, value V) {
	if r.entries == nil {
		r.entries = make(map[K]V)
	}
	r.entries[key] = value
}

// Get returns the value stored under key, or the zero value when absent.
func (r *Registry[K, V]) Get(key K) V { return r.entries[key] }

// Remove deletes key from the registry.
func (r *Registry[K, V]) Remove(key K) { delete(r.entries, key) }

// Len returns the number of active entries.
func (r *Registry[K, V]) Len() int { return len(r.entries) }

// Values iterates the live active values under the caller's lock.
func (r *Registry[K, V]) Values() iter.Seq[V] { return maps.Values(r.entries) }

// All iterates the live active key and value pairs under the caller's lock.
func (r *Registry[K, V]) All() iter.Seq2[K, V] { return maps.All(r.entries) }

// MarkDetached records value in the detached set.
func (r *Registry[K, V]) MarkDetached(value V) {
	if r.detached == nil {
		r.detached = make(map[V]struct{})
	}
	r.detached[value] = struct{}{}
}

// UnmarkDetached removes value from the detached set.
func (r *Registry[K, V]) UnmarkDetached(value V) { delete(r.detached, value) }

// IsDetached reports whether value is in the detached set.
func (r *Registry[K, V]) IsDetached(value V) bool {
	_, ok := r.detached[value]
	return ok
}

// LenDetached returns the number of detached values.
func (r *Registry[K, V]) LenDetached() int { return len(r.detached) }

// Detached iterates the live detached values under the caller's lock.
func (r *Registry[K, V]) Detached() iter.Seq[V] { return maps.Keys(r.detached) }
