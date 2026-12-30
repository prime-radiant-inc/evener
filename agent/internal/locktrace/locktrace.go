// Package locktrace instruments locks shared by owners in a session tree.
package locktrace

import (
	"sync"
	"sync/atomic"
)

// Mutex is a sync.Mutex that reports every acquire and release to the
// Tracer its owner installed, so a test observer can record which locks a
// goroutine holds and in which order. Its zero value is a plain mutex: with no
// tracer it only locks and unlocks. The owner sets the rule name and tracer
// once, before any other goroutine can reach the lock.
type Mutex struct {
	mu sync.Mutex
	Identity
}

type Access string

const (
	Write Access = "W"
	Read  Access = "R"
)

// Each lock has its own identity even when several locks share a rule name.
// The wrapper supplies its live address alongside the identity so an observer can probe the lock.
type Identity struct {
	Rule   string
	Tracer *Tracer
}

func (l *Identity) Name(rule string, tracer *Tracer) {
	l.Rule = rule
	l.Tracer = tracer
}

// Lock acquires the mutex and then reports the acquire to the installed
// observer. The report happens after the acquire so an observer sees the lock
// as held by the acquiring goroutine.
func (l *Mutex) Lock() {
	l.mu.Lock()
	l.Acquired(Write, l)
}

// Unlock reports the release to the installed observer and then unlocks the
// mutex, so the observer sees the release while the lock is still held.
func (l *Mutex) Unlock() {
	l.Released(Write, l)
	l.mu.Unlock()
}

// TryLock acquires the mutex without blocking and reports an acquire only when
// it succeeded.
func (l *Mutex) TryLock() bool {
	if !l.mu.TryLock() {
		return false
	}
	l.Acquired(Write, l)
	return true
}

func (l *Identity) Acquired(mode Access, locker sync.Locker) {
	if observer := l.observer(); observer != nil {
		observer.Acquired(l, mode, locker)
	}
}

func (l *Identity) Released(mode Access, locker sync.Locker) {
	if observer := l.observer(); observer != nil {
		observer.Released(l, mode, locker)
	}
}

// observer returns the observer this lock reports to, or nil when its tracer
// is absent or no observer is installed on it.
func (l *Identity) observer() Observer {
	if l.Tracer == nil {
		return nil
	}
	observer := l.Tracer.Observer.Load()
	if observer == nil {
		return nil
	}
	return *observer
}

// Tracer scopes lock comparisons to one session tree. The root and all
// descendants share a controller and a tracer; unrelated trees have separate
// tracers and their locks are never compared. Production installs no observer.
// The observer can attach while a startup worker holds a lock. It is never
// replaced while a lock built against the tracer is held;
// the atomic pointer lets a lock read it without a lock of its own.
type Tracer struct {
	Observer atomic.Pointer[Observer]
}

// Observer sees each acquisition and release while the lock is held.
type Observer interface {
	Acquired(lock *Identity, mode Access, locker sync.Locker)
	Released(lock *Identity, mode Access, locker sync.Locker)
}
