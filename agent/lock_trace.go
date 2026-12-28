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
	mu sync.Mutex
	lockIdentity
}

// tracedRWMutex reports shared and exclusive holds separately. Its zero
// value has the locking behavior of a sync.RWMutex.
type tracedRWMutex struct {
	mu sync.RWMutex
	lockIdentity
}

type lockAccess string

const (
	lockWrite lockAccess = "W"
	lockRead  lockAccess = "R"
)

// Each lock has its own identity even when several locks share a rule name.
// The wrapper supplies its live address alongside the identity so an observer can probe the lock.
type lockIdentity struct {
	rule   string
	tracer *lockTracer
}

func (l *lockIdentity) name(rule string, tracer *lockTracer) {
	l.rule = rule
	l.tracer = tracer
}

// Lock acquires the mutex and then reports the acquire to the installed
// observer. The report happens after the acquire so an observer sees the lock
// as held by the acquiring goroutine.
func (l *tracedMutex) Lock() {
	l.mu.Lock()
	l.acquired(lockWrite, l)
}

// Unlock reports the release to the installed observer and then unlocks the
// mutex, so the observer sees the release while the lock is still held.
func (l *tracedMutex) Unlock() {
	l.released(lockWrite, l)
	l.mu.Unlock()
}

// TryLock acquires the mutex without blocking and reports an acquire only when
// it succeeded.
func (l *tracedMutex) TryLock() bool {
	if !l.mu.TryLock() {
		return false
	}
	l.acquired(lockWrite, l)
	return true
}

func (l *tracedRWMutex) Lock() {
	l.mu.Lock()
	l.acquired(lockWrite, l)
}

func (l *tracedRWMutex) Unlock() {
	l.released(lockWrite, l)
	l.mu.Unlock()
}

func (l *tracedRWMutex) RLock() {
	l.mu.RLock()
	l.acquired(lockRead, l)
}

func (l *tracedRWMutex) RUnlock() {
	l.released(lockRead, l)
	l.mu.RUnlock()
}

func (l *lockIdentity) acquired(mode lockAccess, locker sync.Locker) {
	if observer := l.observer(); observer != nil {
		observer.lockAcquired(l, mode, locker)
	}
}

func (l *lockIdentity) released(mode lockAccess, locker sync.Locker) {
	if observer := l.observer(); observer != nil {
		observer.lockReleased(l, mode, locker)
	}
}

// observer returns the observer this lock reports to, or nil when its tracer
// is absent or no observer is installed on it.
func (l *lockIdentity) observer() lockObserver {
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
// The observer can attach while a startup worker holds a lock. It is never
// replaced while a lock built against the tracer is held;
// the atomic pointer lets a lock read it without a lock of its own.
type lockTracer struct {
	observer atomic.Pointer[lockObserver]
}

// lockObserver sees each acquisition and release while the lock is held.
type lockObserver interface {
	lockAcquired(lock *lockIdentity, mode lockAccess, locker sync.Locker)
	lockReleased(lock *lockIdentity, mode lockAccess, locker sync.Locker)
}
