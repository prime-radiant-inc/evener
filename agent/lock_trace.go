package agent

import (
	"sync"

	"primeradiant.com/evener/agent/internal/locktrace"
)

// tracedRWMutex reports shared and exclusive holds separately. Its zero
// value has the locking behavior of a sync.RWMutex.
type tracedRWMutex struct {
	mu sync.RWMutex
	locktrace.Identity
}

func (l *tracedRWMutex) Lock() {
	l.mu.Lock()
	l.Acquired(locktrace.Write, l)
}

func (l *tracedRWMutex) Unlock() {
	l.Released(locktrace.Write, l)
	l.mu.Unlock()
}

func (l *tracedRWMutex) RLock() {
	l.mu.RLock()
	l.Acquired(locktrace.Read, l)
}

func (l *tracedRWMutex) RUnlock() {
	l.Released(locktrace.Read, l)
	l.mu.RUnlock()
}
