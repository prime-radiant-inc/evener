package agent

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
)

// lockOrderRule names one pair of locks whose acquisition order is fixed: a
// goroutine that holds the inner lock must never acquire the outer lock, and a
// goroutine that holds the outer lock may acquire the inner one.
type lockOrderRule struct {
	outer string
	inner string
}

// lockOrderRules are the lock-order rules the recorder checks.
var lockOrderRules = []lockOrderRule{
	{outer: "subagentManager.mu", inner: "subagent.mu"},
}

// lockOrderPair is one acquisition of inner while the same goroutine held outer.
type lockOrderPair struct {
	outer *tracedMutex
	inner *tracedMutex
}

// lockRecorder implements lockObserver for the lock-order tests. It records,
// for each goroutine, the locks that goroutine holds, and for each lock, the
// goroutine that acquired it. On an acquire it walks the acquiring goroutine's
// held set and records a violation for each held lock that a rule names as the
// inner partner of the acquired lock, and an ordered acquisition for each held
// lock a rule names as the outer partner. Only locks of one tracer are compared.
//
// Go's mutex rules hold: a lock may be released by a goroutine other than its
// acquirer, which is recorded as a handoff, and a release of a lock no
// goroutine holds is recorded as an imbalance. The recorder cannot observe a
// goroutine ending, so the tests check that every held set is empty once every
// goroutine has joined.
type lockRecorder struct {
	mu         sync.Mutex
	goroutines map[string]bool                  // every goroutine identity attributed a lock
	held       map[string]map[*tracedMutex]bool // goroutine -> the locks it holds
	holder     map[*tracedMutex]string          // lock -> the goroutine that acquired it
	ordered    []lockOrderPair                  // inner acquired under outer
	violations []lockOrderPair                  // outer acquired while inner held
	handoffs   int
	imbalances int
	faults     []error // goroutine headers the recorder could not read
}

// lockRecorderSnapshot is the recorder's state at one moment.
type lockRecorderSnapshot struct {
	goroutines int                       // distinct goroutines attributed a lock
	held       map[string][]*tracedMutex // goroutine -> the locks it holds; empty sets omitted
	ordered    []lockOrderPair
	violations []lockOrderPair
	handoffs   int
	imbalances int
	faults     []error
}

func newLockRecorder() *lockRecorder {
	return &lockRecorder{
		goroutines: map[string]bool{},
		held:       map[string]map[*tracedMutex]bool{},
		holder:     map[*tracedMutex]string{},
	}
}

// observe installs the recorder as the observer of every lock built against tracer.
func (r *lockRecorder) observe(tracer *lockTracer) {
	var observer lockObserver = r
	tracer.observer.Store(&observer)
}

func (r *lockRecorder) lockAcquired(lock *tracedMutex) {
	goroutine, err := lockOrderGoroutineID()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.faults = append(r.faults, err)
		return
	}
	held := r.held[goroutine]
	for other := range held {
		if other.tracer != lock.tracer {
			continue
		}
		switch {
		case matchesLockOrderRule(lock.rule, other.rule):
			r.violations = append(r.violations, lockOrderPair{outer: lock, inner: other})
		case matchesLockOrderRule(other.rule, lock.rule):
			r.ordered = append(r.ordered, lockOrderPair{outer: other, inner: lock})
		}
	}
	if held == nil {
		held = map[*tracedMutex]bool{}
		r.held[goroutine] = held
	}
	held[lock] = true
	r.holder[lock] = goroutine
	r.goroutines[goroutine] = true
}

func (r *lockRecorder) lockReleased(lock *tracedMutex) {
	goroutine, err := lockOrderGoroutineID()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.faults = append(r.faults, err)
		return
	}
	holder, ok := r.holder[lock]
	if !ok {
		r.imbalances++
		return
	}
	if holder != goroutine {
		r.handoffs++
	}
	delete(r.held[holder], lock)
	if len(r.held[holder]) == 0 {
		delete(r.held, holder)
	}
	delete(r.holder, lock)
}

// snapshot copies the recorder's state for assertions.
func (r *lockRecorder) snapshot() lockRecorderSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	snap := lockRecorderSnapshot{
		goroutines: len(r.goroutines),
		held:       map[string][]*tracedMutex{},
		ordered:    slices.Clone(r.ordered),
		violations: slices.Clone(r.violations),
		handoffs:   r.handoffs,
		imbalances: r.imbalances,
		faults:     slices.Clone(r.faults),
	}
	for goroutine, locks := range r.held {
		for lock := range locks {
			snap.held[goroutine] = append(snap.held[goroutine], lock)
		}
	}
	return snap
}

// requireClean fails the test when the recorder could not attribute a lock,
// recorded a violation, a handoff or an imbalance, or any goroutine still holds
// a lock.
func (s lockRecorderSnapshot) requireClean(t *testing.T) {
	t.Helper()
	for _, err := range s.faults {
		t.Errorf("the recorder could not attribute a lock: %v", err)
	}
	for _, pair := range s.violations {
		t.Errorf("acquired outer lock %s %p while holding inner lock %s %p of the same tracer", pair.outer.rule, pair.outer, pair.inner.rule, pair.inner)
	}
	if s.handoffs != 0 {
		t.Errorf("recorded %d handoffs, want none", s.handoffs)
	}
	if s.imbalances != 0 {
		t.Errorf("recorded %d imbalances, want none", s.imbalances)
	}
	if len(s.held) != 0 {
		t.Errorf("%d goroutine(s) still hold a lock: %v", len(s.held), s.held)
	}
}

// matchesLockOrderRule reports whether a rule names outer and inner as a pair.
func matchesLockOrderRule(outer, inner string) bool {
	return slices.ContainsFunc(lockOrderRules, func(rule lockOrderRule) bool {
		return rule.outer == outer && rule.inner == inner
	})
}

// lockOrderGoroutineID returns the identity of the current goroutine, read
// from the first line of its stack, which names the goroutine. A line the
// parser cannot read is an error: the recorder never guesses an identity.
func lockOrderGoroutineID() (string, error) {
	buf := make([]byte, 128)
	line, _, _ := strings.Cut(string(buf[:runtime.Stack(buf, false)]), "\n")
	const prefix = "goroutine "
	if !strings.HasPrefix(line, prefix) {
		return "", fmt.Errorf("goroutine header %q does not name a goroutine", line)
	}
	id, _, _ := strings.Cut(strings.TrimPrefix(line, prefix), " ")
	if id == "" || strings.IndexFunc(id, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
		return "", fmt.Errorf("goroutine header %q does not name a goroutine", line)
	}
	return id, nil
}

// newLockOrderManager returns a manager with its own tracer, on which a
// recorder is installed with observe once the test has seeded its children.
// Children the manager names through childLock share the tracer.
func newLockOrderManager(limit int) (*subagentManager, *lockTracer) {
	tracer := &lockTracer{}
	return newSubagentManager(limit, tracer), tracer
}

// newNamedChild returns a tracked terminal child whose lock reports to m's
// tracer, and removes it again when the test ends so the owner's close never
// sees a child without a session.
func newNamedChild(t *testing.T, m *subagentManager, id string) *subagent {
	t.Helper()
	sub := &subagent{id: id, status: SubagentCompleted, resultConsumed: true, mu: m.childLock()}
	m.track(sub)
	t.Cleanup(func() { m.remove(id) })
	return sub
}

// joinBarrier is a rendezvous the lock-order tests use so their goroutines
// hold their locks at the same moment. Each goroutine runs body, reports its
// arrival, waits for the release and then runs afterRelease.
type joinBarrier struct {
	arrived chan struct{}
	release chan struct{}
	wg      sync.WaitGroup
}

func newJoinBarrier(n int) *joinBarrier {
	return &joinBarrier{arrived: make(chan struct{}, n), release: make(chan struct{})}
}

func (b *joinBarrier) spawn(body, afterRelease func()) {
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		body()
		b.arrived <- struct{}{}
		<-b.release
		if afterRelease != nil {
			afterRelease()
		}
	}()
}

// waitArrived blocks until n goroutines have arrived at the barrier.
func (b *joinBarrier) waitArrived(n int) {
	for range n {
		<-b.arrived
	}
}

// releaseAndWait lets every goroutine exit and waits for all of them.
func (b *joinBarrier) releaseAndWait() {
	close(b.release)
	b.wg.Wait()
}

// heldLocks lists every lock held at the moment of the snapshot, once per
// goroutine holding it.
func (s lockRecorderSnapshot) heldLocks() []*tracedMutex {
	var locks []*tracedMutex
	for _, held := range s.held {
		locks = append(locks, held...)
	}
	return locks
}

// TestLockOrderReserveSlotNestsChildLockUnderManagerLock drives the real
// reserveSlot path on a manager at its retention limit and checks that the
// recorder observes each child's lock acquired while the manager mutex was
// held, with nothing reported.
func TestLockOrderReserveSlotNestsChildLockUnderManagerLock(t *testing.T) {
	t.Parallel()
	m, tracer := newLockOrderManager(1)
	children := []*subagent{newNamedChild(t, m, "older"), newNamedChild(t, m, "newer")}
	rec := newLockRecorder()
	rec.observe(tracer)

	if _, err := m.reserveSlot(); err != nil {
		t.Fatalf("reserveSlot with reclaimable children: %v", err)
	}
	snap := rec.snapshot()
	for _, child := range children {
		if !slices.Contains(snap.ordered, lockOrderPair{outer: &m.mu, inner: &child.mu}) {
			t.Errorf("recorder did not observe child %s locked under the manager mutex", child.id)
		}
	}
	snap.requireClean(t)
}

// TestLockOrderInvertedAcquisitionIsReported takes the manager mutex while
// holding a child's lock and expects the recorder to report exactly that pair.
func TestLockOrderInvertedAcquisitionIsReported(t *testing.T) {
	t.Parallel()
	m, tracer := newLockOrderManager(0)
	child := newNamedChild(t, m, "child")
	rec := newLockRecorder()
	rec.observe(tracer)

	barrier := newJoinBarrier(1)
	barrier.spawn(func() {
		child.mu.Lock()
		m.mu.Lock()
		m.mu.Unlock()
	}, child.mu.Unlock)
	barrier.waitArrived(1)
	atBarrier := rec.snapshot()
	barrier.releaseAndWait()

	if len(atBarrier.violations) != 1 {
		t.Fatalf("recorded %d violations for one inverted acquisition, want 1", len(atBarrier.violations))
	}
	if got := atBarrier.violations[0]; got.outer != &m.mu || got.inner != &child.mu {
		t.Errorf("violation names outer %p inner %p, want the manager mutex %p and the child mutex %p", got.outer, got.inner, &m.mu, &child.mu)
	}
	if held := atBarrier.heldLocks(); !slices.Equal(held, []*tracedMutex{&child.mu}) {
		t.Errorf("at the barrier the goroutine holds %v, want only the child mutex", held)
	}
	after := rec.snapshot()
	if after.handoffs != 0 || after.imbalances != 0 || len(after.faults) != 0 || len(after.held) != 0 {
		t.Errorf("after the goroutine exited the recorder holds %d handoffs, %d imbalances, %d faults and %d held sets, want none", after.handoffs, after.imbalances, len(after.faults), len(after.held))
	}
}

// TestLockOrderRecorderKeepsGoroutinesSeparate runs two goroutines on one
// recorder: one holds a child's lock across the barrier, the other takes and
// releases the manager mutex. The recorder attributes each acquisition to its
// own goroutine and reports nothing.
func TestLockOrderRecorderKeepsGoroutinesSeparate(t *testing.T) {
	t.Parallel()
	m, tracer := newLockOrderManager(0)
	child := newNamedChild(t, m, "child")
	rec := newLockRecorder()
	rec.observe(tracer)

	barrier := newJoinBarrier(2)
	barrier.spawn(func() { child.mu.Lock() }, child.mu.Unlock)
	barrier.spawn(func() { m.mu.Lock(); m.mu.Unlock() }, nil)
	barrier.waitArrived(2)
	atBarrier := rec.snapshot()
	barrier.releaseAndWait()

	if atBarrier.goroutines != 2 {
		t.Errorf("recorder attributed locks to %d goroutines, want 2", atBarrier.goroutines)
	}
	if len(atBarrier.held) != 1 {
		t.Fatalf("at the barrier %d goroutines hold a lock, want only the child's holder: %v", len(atBarrier.held), atBarrier.held)
	}
	for _, held := range atBarrier.held {
		if !slices.Equal(held, []*tracedMutex{&child.mu}) {
			t.Errorf("at the barrier a goroutine holds %v, want only the child mutex", held)
		}
	}
	rec.snapshot().requireClean(t)
}

// TestLockOrderRecorderServesTwoSessions shares one recorder between two
// sessions, runs their manager paths at the same time, and then takes the
// second session's manager mutex while holding a child lock of the first
// session. The two sessions' locks belong to different tracers, so nothing is
// reported.
func TestLockOrderRecorderServesTwoSessions(t *testing.T) {
	t.Parallel()
	rec := newLockRecorder()
	sessions := []*Session{newTestSession(t), newTestSession(t)}
	children := make([]*subagent, len(sessions))
	for i, s := range sessions {
		rec.observe(&s.lockTracer)
		children[i] = newNamedChild(t, s.subagents, "terminal")
	}

	barrier := newJoinBarrier(len(sessions))
	for _, s := range sessions {
		barrier.spawn(func() { _, _ = s.subagents.reserveSlot() }, nil)
	}
	barrier.waitArrived(len(sessions))
	barrier.releaseAndWait()
	snap := rec.snapshot()
	for i, s := range sessions {
		if !slices.Contains(snap.ordered, lockOrderPair{outer: &s.subagents.mu, inner: &children[i].mu}) {
			t.Errorf("recorder did not observe session %s's child lock under its manager mutex", s.id)
		}
	}

	barrier = newJoinBarrier(1)
	barrier.spawn(func() {
		children[0].mu.Lock()
		sessions[1].subagents.mu.Lock()
		sessions[1].subagents.mu.Unlock()
	}, children[0].mu.Unlock)
	barrier.waitArrived(1)
	barrier.releaseAndWait()
	snap = rec.snapshot()

	for _, err := range snap.faults {
		t.Errorf("the recorder could not attribute a lock: %v", err)
	}
	if len(snap.violations) != 0 {
		t.Errorf("recorded %d violations across two sessions' tracers, want none: %v", len(snap.violations), snap.violations)
	}
	if snap.imbalances != 0 {
		t.Errorf("recorded %d imbalances across two sessions, want none", snap.imbalances)
	}
	for _, lock := range snap.heldLocks() {
		if lock == &children[0].mu || lock == &sessions[1].subagents.mu {
			t.Errorf("a test goroutine still holds lock %s %p after it exited", lock.rule, lock)
		}
	}
}

// TestLockOrderTwoChildrenOneManager has two goroutines each take the manager
// mutex, lock a different child, and release the manager mutex before the
// barrier. At the barrier two distinct goroutines hold one child lock each.
func TestLockOrderTwoChildrenOneManager(t *testing.T) {
	t.Parallel()
	m, tracer := newLockOrderManager(0)
	children := []*subagent{newNamedChild(t, m, "first"), newNamedChild(t, m, "second")}
	rec := newLockRecorder()
	rec.observe(tracer)

	barrier := newJoinBarrier(len(children))
	for _, child := range children {
		barrier.spawn(func() {
			m.mu.Lock()
			child.mu.Lock()
			m.mu.Unlock()
		}, child.mu.Unlock)
	}
	barrier.waitArrived(len(children))
	atBarrier := rec.snapshot()
	barrier.releaseAndWait()

	if atBarrier.goroutines != len(children) {
		t.Errorf("recorder attributed locks to %d goroutines, want %d", atBarrier.goroutines, len(children))
	}
	var held []*tracedMutex
	for goroutine, locks := range atBarrier.held {
		if len(locks) != 1 {
			t.Errorf("goroutine %s holds %d locks at the barrier, want one child lock", goroutine, len(locks))
		}
		held = append(held, locks...)
	}
	want := []*tracedMutex{&children[0].mu, &children[1].mu}
	oneOnEach := len(held) == 2 && slices.Contains(held, want[0]) && slices.Contains(held, want[1])
	if !oneOnEach {
		t.Errorf("at the barrier the goroutines hold %v, want one goroutine on each of %v", held, want)
	}
	if len(atBarrier.ordered) != len(children) {
		t.Errorf("recorder observed %d child locks taken under the manager mutex, want %d", len(atBarrier.ordered), len(children))
	}
	rec.snapshot().requireClean(t)
}

// TestLockOrderHandoffReleasesOnAnotherGoroutine has one goroutine acquire a
// child's lock and a second release it. The recorder records one handoff and
// nothing else.
func TestLockOrderHandoffReleasesOnAnotherGoroutine(t *testing.T) {
	t.Parallel()
	m, tracer := newLockOrderManager(0)
	child := newNamedChild(t, m, "child")
	rec := newLockRecorder()
	rec.observe(tracer)

	arrived := make(chan struct{})
	go func() {
		child.mu.Lock()
		close(arrived)
	}()
	<-arrived
	child.mu.Unlock()

	snap := rec.snapshot()
	if snap.handoffs != 1 {
		t.Errorf("recorded %d handoffs, want 1", snap.handoffs)
	}
	for _, err := range snap.faults {
		t.Errorf("the recorder could not attribute a lock: %v", err)
	}
	if len(snap.violations) != 0 || snap.imbalances != 0 || len(snap.held) != 0 {
		t.Errorf("handoff recorded %d violations, %d imbalances and %d goroutines still holding a lock, want none", len(snap.violations), snap.imbalances, len(snap.held))
	}
}

// TestLockOrderReleaseOfUnheldLockIsImbalance calls the recorder's release
// callback for a lock no goroutine holds. The lock is never unlocked, because
// unlocking an unheld mutex is fatal.
func TestLockOrderReleaseOfUnheldLockIsImbalance(t *testing.T) {
	t.Parallel()
	tracer := &lockTracer{}
	rec := newLockRecorder()
	rec.observe(tracer)
	lock := &tracedMutex{rule: subagentLockRule, tracer: tracer}

	rec.lockReleased(lock)

	snap := rec.snapshot()
	if snap.imbalances != 1 {
		t.Errorf("recorded %d imbalances, want 1", snap.imbalances)
	}
	if snap.goroutines != 0 || snap.handoffs != 0 || len(snap.violations) != 0 || len(snap.faults) != 0 || len(snap.held) != 0 {
		t.Errorf("an unheld release recorded %d goroutines, %d handoffs, %d violations, %d faults, %d held sets; want only the imbalance", snap.goroutines, snap.handoffs, len(snap.violations), len(snap.faults), len(snap.held))
	}
}

// TestLockOrderTryLockReportsOnlySuccess holds the manager mutex on one
// goroutine and calls TryLock on the test goroutine. The failed attempt
// reports nothing; the successful one, after the holder releases, reports an
// acquire and its release.
func TestLockOrderTryLockReportsOnlySuccess(t *testing.T) {
	t.Parallel()
	m, tracer := newLockOrderManager(0)
	rec := newLockRecorder()
	rec.observe(tracer)

	held := make(chan struct{})
	release := make(chan struct{})
	holderDone := make(chan struct{})
	go func() {
		defer close(holderDone)
		m.mu.Lock()
		close(held)
		<-release
		m.mu.Unlock()
	}()
	<-held
	if m.mu.TryLock() {
		m.mu.Unlock()
		t.Fatal("TryLock succeeded on a lock another goroutine holds")
	}
	snap := rec.snapshot()
	if snap.goroutines != 1 {
		t.Errorf("after the failed TryLock the recorder attributed locks to %d goroutines, want only the holder", snap.goroutines)
	}
	if len(snap.ordered) != 0 || snap.handoffs != 0 || snap.imbalances != 0 || len(snap.faults) != 0 {
		t.Errorf("the failed TryLock reported something: %d ordered, %d handoffs, %d imbalances, %d faults", len(snap.ordered), snap.handoffs, snap.imbalances, len(snap.faults))
	}
	close(release)
	<-holderDone

	if !m.mu.TryLock() {
		t.Fatal("TryLock failed on a free lock")
	}
	m.mu.Unlock()
	snap = rec.snapshot()
	if snap.goroutines != 2 {
		t.Errorf("after a successful TryLock the recorder attributed locks to %d goroutines, want the holder and the test goroutine", snap.goroutines)
	}
	snap.requireClean(t)
}
