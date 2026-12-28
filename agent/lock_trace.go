package agent

import (
	"sync"
	"sync/atomic"
)

// tracedMutex is a sync.Mutex that reports every acquire and release to the
// lockTracer its owner installed, so a test observer can record which locks a
// goroutine holds and in which order. Its zero value is a plain mutex: with no
// tracer it only locks and unlocks. The owner sets the rule name and tracer
// once, before any other goroutine can reach the lock.
type tracedMutex struct {
	mu     sync.Mutex
	rule   string
	tracer *lockTracer
}

func (l *tracedMutex) name(rule string, tracer *lockTracer) {
	l.rule = rule
	l.tracer = tracer
}

// Lock acquires the mutex and then reports the acquire to the installed
// observer. The report happens after the acquire so an observer sees the lock
// as held by the acquiring goroutine.
func (l *tracedMutex) Lock() {
	l.mu.Lock()
	if observer := l.observer(); observer != nil {
		observer.lockAcquired(l)
	}
}

// Unlock reports the release to the installed observer and then unlocks the
// mutex, so the observer sees the release while the lock is still held.
func (l *tracedMutex) Unlock() {
	if observer := l.observer(); observer != nil {
		observer.lockReleased(l)
	}
	l.mu.Unlock()
}

// TryLock acquires the mutex without blocking and reports an acquire only when
// it succeeded.
func (l *tracedMutex) TryLock() bool {
	if !l.mu.TryLock() {
		return false
	}
	if observer := l.observer(); observer != nil {
		observer.lockAcquired(l)
	}
	return true
}

// observer returns the observer this lock reports to, or nil when its tracer
// is absent or no observer is installed on it.
func (l *tracedMutex) observer() lockObserver {
	if l.tracer == nil {
		return nil
	}
	observer := l.tracer.observer.Load()
	if observer == nil {
		return nil
	}
	return *observer
}

// lockTracer scopes lock comparisons to one session tree. The root and all
// descendants share a controller and a tracer; unrelated trees have separate
// tracers and their locks are never compared. Production installs no observer.
// The observer is installed before any monitored activity starts, with no lock
// held, and is never replaced while a lock built against the tracer is held;
// the atomic pointer lets a lock read it without a lock of its own.
type lockTracer struct {
	observer atomic.Pointer[lockObserver]
}

// lockObserver receives every acquire and release of a tracedMutex whose tracer
// holds it. The wrapper identifies itself by its own address; two fields that
// share a rule name are two locks.
type lockObserver interface {
	lockAcquired(lock *tracedMutex)
	lockReleased(lock *tracedMutex)
}
