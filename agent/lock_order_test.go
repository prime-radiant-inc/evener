package agent

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/internal/testwait"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

func (l *tracedRWMutex) TryLock() bool {
	if !l.mu.TryLock() {
		return false
	}
	l.acquired(lockWrite)
	return true
}

// lockOrderRule names one pair of locks whose acquisition order is fixed: a
// goroutine that holds the inner lock must never acquire the outer lock, and a
// goroutine that holds the outer lock may acquire the inner one.
type lockOrderRule struct {
	outer string
	inner string
}

// lockOrderRules are the lock-order rules the recorder checks.
var lockOrderRules = []lockOrderRule{
	// retirementDelegateBlockers holds the manager mutex while locking each child.
	{outer: "subagentManager.mu", inner: "subagent.mu"},
	// admitReconstructed holds the manager mutex while its bind closure calls AttachRuntime.
	{outer: "subagentManager.mu", inner: "delegateTreeController.mu"},
	// routeWatchNotifications, closeRuntimeState and releaseQuiescentRuntime take watchNotifyMu first.
	{outer: "jobManager.watchNotifyMu", inner: "jobManager.mu"},
	// publishDelegateHold and drainHoldForDelegateLocked call sampleDrainHoldLocked
	// to read a descendant's job manager while holding the controller mutex.
	{outer: "delegateTreeController.mu", inner: "jobManager.mu"},
	// routeWatchNotifications holds watchNotifyMu while forwarding to the receiving
	// session's holdJobNotificationWake and enqueueJobNotificationAndNotify callbacks.
	{outer: "jobManager.watchNotifyMu", inner: "Session.pendingJobNotifsMu"},
}

// lockOrderPair is one acquisition of inner while the same goroutine held outer.
type lockOrderPair struct {
	outer *lockIdentity
	inner *lockIdentity
}

type lockHold struct {
	*lockIdentity
	mode lockAccess
}

// lockObservation identifies a nesting path independently of any rule.
type lockObservation struct {
	outer  lockHold
	inner  lockHold
	frames [3]string
}

// lockRecorder implements lockObserver for the lock-order tests. It records,
// for each goroutine, the locks that goroutine holds, and for each lock, the
// writer or set of readers. On an acquire it walks the acquiring goroutine's
// held set and records each nesting path, even when no rule names it. It
// records a violation for each held lock that a rule names as the
// inner partner of the acquired lock, and an ordered acquisition for each held
// lock a rule names as the outer partner. Only locks of one tracer are compared.
//
// Go's mutex rules hold: a lock may be released by a goroutine other than its
// acquirer, which is recorded as a handoff, and a release of a lock no
// goroutine holds is recorded as an imbalance. A handoff is not attributed to
// the receiving goroutine: the recorder does not put the lock in that
// goroutine's held set, so an outer acquire by that goroutine is not reported.
// A handoff on a monitored path is therefore a finding to investigate, and the
// tests expect none. The recorder cannot observe a goroutine ending, so the
// tests check that every held set is empty once every goroutine has joined.
type lockRecorder struct {
	mu         sync.Mutex
	held       map[string]map[lockHold]int  // goroutine -> count of each hold
	holders    map[lockHold]map[string]bool // hold -> writer or readers
	acquired   map[string]int               // acquisitions by lock name
	observed   map[lockObservation]int      // acquisitions by nesting path
	ordered    []lockOrderPair              // inner acquired under outer
	violations []lockOrderPair              // outer acquired while inner held
	handoffs   int
	imbalances int
	faults     []error // goroutine headers the recorder could not read
}

// lockRecorderSnapshot is the recorder's state at one moment. A test reads it
// for its assertions and does not keep it past the scenario it describes.
type lockRecorderSnapshot struct {
	goroutines int                        // distinct goroutines attributed a lock
	held       map[string][]*lockIdentity // goroutine -> locks, once per hold; empty sets omitted
	acquired   map[string]int
	observed   map[lockObservation]int
	ordered    []lockOrderPair
	violations []lockOrderPair
	handoffs   int
	imbalances int
	faults     []error
}

func newLockRecorder() *lockRecorder {
	return &lockRecorder{
		held:     map[string]map[lockHold]int{},
		holders:  map[lockHold]map[string]bool{},
		acquired: map[string]int{},
		observed: map[lockObservation]int{},
	}
}

// observe installs the recorder as the observer of every lock built against
// tracer and fails the test when the tracer already holds an observer. An
// observer is installed once, before any monitored activity starts and with
// no lock held.
func (r *lockRecorder) observe(t *testing.T, tracer *lockTracer) {
	t.Helper()
	var observer lockObserver = r
	if !tracer.observer.CompareAndSwap(nil, &observer) {
		t.Fatal("the tracer already holds an observer")
	}
}

// reset drops what the recorder remembers about finished scenarios, so a
// recorder shared by several scenarios does not grow: the counts, the ordered pairs, the
// violations, the attribution faults and the goroutines' held sets, which
// stay (empty) until this point so distinct acquirers can be counted. The
// handoff and imbalance counters keep their counts. Every goroutine of the
// finished scenarios has joined, so the held sets are empty.
func (r *lockRecorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.held)
	clear(r.holders)
	clear(r.acquired)
	clear(r.observed)
	r.ordered = nil
	r.violations = nil
	r.faults = nil
}

func (r *lockRecorder) lockAcquired(lock *lockIdentity, mode lockAccess) {
	goroutine, err := lockOrderGoroutineID()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.faults = append(r.faults, err)
		return
	}
	r.acquired[lock.rule]++
	hold := lockHold{lock, mode}
	held := r.held[goroutine]
	for other := range held {
		if other.lockIdentity == lock || other.tracer != lock.tracer {
			continue
		}
		r.observed[lockObservation{outer: other, inner: hold, frames: lockCallers()}]++
		switch {
		case matchesLockOrderRule(lock.rule, other.rule):
			r.violations = append(r.violations, lockOrderPair{outer: lock, inner: other.lockIdentity})
		case matchesLockOrderRule(other.rule, lock.rule):
			r.ordered = append(r.ordered, lockOrderPair{outer: other.lockIdentity, inner: lock})
		}
	}
	if held == nil {
		held = map[lockHold]int{}
		r.held[goroutine] = held
	}
	held[hold]++
	if r.holders[hold] == nil {
		r.holders[hold] = map[string]bool{}
	}
	r.holders[hold][goroutine] = true
}

func lockCallers() [3]string {
	var pcs [32]uintptr
	// Skip runtime.Callers, lockCallers, lockAcquired, acquired and the wrapper.
	n := runtime.Callers(5, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	var callers [3]string
	for i := 0; i < len(callers); {
		frame, more := frames.Next()
		if name, ok := strings.CutPrefix(frame.Function, agentPackagePath+"."); ok {
			callers[i] = fmt.Sprintf("%s %s:%d", name, filepath.Base(frame.File), frame.Line)
			i++
		}
		if !more {
			break
		}
	}
	return callers
}

func (r *lockRecorder) lockReleased(lock *lockIdentity, mode lockAccess) {
	goroutine, err := lockOrderGoroutineID()
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.faults = append(r.faults, err)
		return
	}
	hold := lockHold{lock, mode}
	holders := r.holders[hold]
	if len(holders) == 0 {
		r.imbalances++
		return
	}
	if !holders[goroutine] {
		r.handoffs++
		// With multiple readers the lender is unknowable. Remove one hold.
		for goroutine = range holders {
			break
		}
	}
	held := r.held[goroutine]
	held[hold]--
	if held[hold] == 0 {
		delete(held, hold)
		delete(holders, goroutine)
		if len(holders) == 0 {
			delete(r.holders, hold)
		}
	}
}

// snapshot copies the recorder's state for assertions.
func (r *lockRecorder) snapshot() lockRecorderSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	snap := lockRecorderSnapshot{
		goroutines: len(r.held),
		held:       map[string][]*lockIdentity{},
		acquired:   maps.Clone(r.acquired),
		observed:   maps.Clone(r.observed),
		ordered:    slices.Clone(r.ordered),
		violations: slices.Clone(r.violations),
		handoffs:   r.handoffs,
		imbalances: r.imbalances,
		faults:     slices.Clone(r.faults),
	}
	for goroutine, locks := range r.held {
		if len(locks) == 0 {
			continue
		}
		for hold, count := range locks {
			for range count {
				snap.held[goroutine] = append(snap.held[goroutine], hold.lockIdentity)
			}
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
		t.Errorf("recorded %d handoffs; later observations on a handed-off lock are unreliable", s.handoffs)
	}
	if s.imbalances != 0 {
		t.Errorf("recorded %d imbalances, want none", s.imbalances)
	}
	if len(s.held) != 0 {
		t.Errorf("%d goroutine(s) still hold a lock: %v", len(s.held), s.held)
	}
}

// heldTogether reports whether exactly one goroutine holds exactly the given
// locks, and no other, at the moment of the snapshot.
func (s lockRecorderSnapshot) heldTogether(want ...*tracedMutex) bool {
	for _, held := range s.held {
		if len(held) != len(want) {
			continue
		}
		every := true
		for _, lock := range want {
			every = every && slices.Contains(held, &lock.lockIdentity)
		}
		if every {
			return true
		}
	}
	return false
}

// heldLocks lists every lock held at the moment of the snapshot, once per hold.
func (s lockRecorderSnapshot) heldLocks() []*lockIdentity {
	var locks []*lockIdentity
	for _, held := range s.held {
		locks = append(locks, held...)
	}
	return locks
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

// newObservedSession returns a session whose subagent manager reports to the
// session's own tracer, with rec installed on that tracer before the manager
// exists, so no lock built against the tracer is touched before the observer
// is in place. The session runs no goroutines of its own; the test drives its
// manager directly.
func newObservedSession(t *testing.T, rec *lockRecorder, id string) *Session {
	t.Helper()
	s := &Session{id: id, lockTracer: &lockTracer{}}
	rec.observe(t, s.lockTracer)
	s.subagents = newSubagentManager(1, s.lockTracer)
	return s
}

// newNamedChild returns a tracked terminal child whose lock reports to m's
// tracer. The fixtures that use it run no session close, so the child stays
// tracked for the life of the manager.
func newNamedChild(m *subagentManager, id string) *subagent {
	sub := &subagent{id: id, status: SubagentCompleted, resultConsumed: true, mu: m.childLock()}
	m.track(sub)
	return sub
}

// joinBarrier is a rendezvous the lock-order tests use so their goroutines
// hold their locks at the same moment. Each worker runs body, reports its
// arrival, waits for the release and then runs afterRelease. Every wait on
// the barrier is bounded, and a cleanup releases the workers and joins them
// when a test fails between the two.
type joinBarrier struct {
	t         *testing.T
	workers   int
	arrived   chan struct{}
	release   chan struct{}
	released  sync.Once
	wg        sync.WaitGroup
	allExited chan struct{}
}

func newJoinBarrier(t *testing.T, workers int) *joinBarrier {
	t.Helper()
	b := &joinBarrier{
		t:         t,
		workers:   workers,
		arrived:   make(chan struct{}, workers),
		release:   make(chan struct{}),
		allExited: make(chan struct{}),
	}
	t.Cleanup(b.releaseAndWait)
	return b
}

func (b *joinBarrier) spawn(body, afterRelease func()) {
	b.wg.Go(func() {
		body()
		b.arrived <- struct{}{}
		<-b.release
		if afterRelease != nil {
			afterRelease()
		}
	})
}

// waitArrived blocks until every worker has reached the barrier.
func (b *joinBarrier) waitArrived() {
	for range b.workers {
		testwait.Receive(b.t, "a lock-order worker to reach the barrier", b.arrived)
	}
}

// releaseAndWait lets every worker exit and waits for all of them. Calling it
// again, from the cleanup after a failing test or after a successful wait,
// returns at once.
func (b *joinBarrier) releaseAndWait() {
	b.released.Do(func() {
		close(b.release)
		go func() {
			b.wg.Wait()
			close(b.allExited)
		}()
	})
	testwait.Receive(b.t, "the lock-order workers to exit", b.allExited)
}

// A job finalizer can lock its manager after signaling completion. Check the
// same snapshot that shows every lock released, since another lock can follow.
func (r *lockRecorder) requireScenario(t *testing.T, names ...string) lockRecorderSnapshot {
	t.Helper()
	var snap lockRecorderSnapshot
	testwait.UntilSeen(t, "all scenario locks to be released", func() (bool, string) {
		snap = r.snapshot()
		return len(snap.held) == 0, fmt.Sprint(snap.held)
	})
	snap.requireClean(t)
	for _, name := range names {
		if snap.acquired[name] == 0 {
			t.Errorf("no acquisition of %s", name)
		}
	}
	return snap
}

func (s lockRecorderSnapshot) requireOrdered(t *testing.T, outer, inner *tracedMutex) {
	t.Helper()
	if !slices.Contains(s.ordered, lockOrderPair{outer: &outer.lockIdentity, inner: &inner.lockIdentity}) {
		t.Errorf("did not observe %s %p under %s %p", inner.rule, inner, outer.rule, outer)
	}
}

func requireSessionLockNames(t *testing.T, s *Session) {
	t.Helper()
	for name, lock := range map[string]*lockIdentity{
		"Session.mu":                    &s.mu.lockIdentity,
		"Session.readFilesMu":           &s.readFilesMu.lockIdentity,
		"Session.responseSideEffectsMu": &s.responseSideEffectsMu.lockIdentity,
		"Session.delegateDeliveryMu":    &s.delegateDeliveryMu.lockIdentity,
		"Session.metaSaveMu":            &s.metaSaveMu.lockIdentity,
		"Session.goalUpdateMu":          &s.goalUpdateMu.lockIdentity,
		"Session.notesUpdateMu":         &s.notesUpdateMu.lockIdentity,
		"Session.queueEventsMu":         &s.queueEventsMu.lockIdentity,
		"Session.queuePersistMu":        &s.queuePersistMu.lockIdentity,
		"Session.modelSwitchPublishMu":  &s.modelSwitchPublishMu.lockIdentity,
		"Session.attentionMu":           &s.attentionMu.lockIdentity,
		"Session.executionFrontierMu":   &s.executionFrontierMu.lockIdentity,
		"Session.pendingJobNotifsMu":    &s.pendingJobNotifsMu.lockIdentity,
	} {
		if lock.rule != name || lock.tracer != s.lockTracer {
			t.Errorf("%s: got %q on tracer %p, want session tracer %p", name, lock.rule, lock.tracer, s.lockTracer)
		}
	}
}

type lockOrderGraph map[string]map[string]bool

func (g lockOrderGraph) add(outer, inner string) {
	if g[outer] == nil {
		g[outer] = map[string]bool{}
	}
	g[outer][inner] = true
}

// Start each simple cycle at its least name, so rotations count only once.
func (g lockOrderGraph) cycles() [][]string {
	var cycles [][]string
	var visit func([]string)
	visit = func(path []string) {
		for _, next := range slices.Sorted(maps.Keys(g[path[len(path)-1]])) {
			if next == path[0] {
				cycles = append(cycles, append(slices.Clone(path), next))
			} else if next > path[0] && !slices.Contains(path, next) {
				visit(append(path, next))
			}
		}
	}
	for _, start := range slices.Sorted(maps.Keys(g)) {
		visit([]string{start})
	}
	return cycles
}

func TestLockOrderCycles(t *testing.T) {
	t.Parallel()
	g := lockOrderGraph{
		"a": {"b": true},
		"b": {"a": true, "c": true},
		"c": {"a": true, "d": true},
	}
	want := [][]string{{"a", "b", "a"}, {"a", "b", "c", "a"}}
	if got := g.cycles(); !slices.EqualFunc(got, want, slices.Equal[[]string]) {
		t.Errorf("cycles: got %v, want %v", got, want)
	}
}

func TestLockOrderScenarios(t *testing.T) {
	t.Parallel()
	scenarios := []struct {
		name string
		run  func(*testing.T) lockRecorderSnapshot
	}{
		{"SessionClose", observeSessionClose},
		{"RootJobWatch", observeRootJobWatch},
		{"ChildJobWatch", observeChildJobWatch},
		{"RestoredChild", observeRestoredChild},
		{"SpawnedChild", observeSpawnedChild},
		{"Attention", observeAttention},
		{"NotesGoal", observeNotesGoal},
		{"ModelSwitch", observeModelSwitch},
		{"QueuePop", observeQueuePop},
		{"Fold", observeFold},
		{"Frontier", observeFrontier},
		{"DelegateDrive", observeDelegateDrive},
	}
	// Classification of unnamed edges follows in the next step. The recorder
	// still checks every declared rule and rejects inversions in requireClean.
	type report struct {
		name     string
		observed map[lockObservation]int
	}
	reports := make(chan report, len(scenarios))
	for _, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			reports <- report{scenario.name, scenario.run(t).observed}
		})
	}
	t.Cleanup(func() {
		close(reports)
		graph := lockOrderGraph{}
		for _, rule := range lockOrderRules {
			graph.add(rule.outer, rule.inner)
		}
		for result := range reports {
			paths := map[string]bool{}
			for edge := range result.observed {
				graph.add(edge.outer.rule, edge.inner.rule)
				pair := fmt.Sprintf("%s(%s) -> %s(%s) %s", edge.outer.rule, edge.outer.mode, edge.inner.rule, edge.inner.mode, result.name)
				paths["EDGE "+pair] = true
				paths[fmt.Sprintf("PATH %s %v", pair, edge.frames)] = true
			}
			for _, path := range slices.Sorted(maps.Keys(paths)) {
				t.Log(path)
			}
		}
		t.Logf("cycles: %v", graph.cycles())
	})
}

func observeAttention(t *testing.T) lockRecorderSnapshot {
	s, _ := newPickSession(t)
	rec := newLockRecorder()
	rec.observe(t, s.lockTracer)
	if appended, err := s.appendDelegateNotificationDurably("delegate:report", "done"); err != nil || !appended {
		t.Fatalf("delegate notification: appended=%t, err=%v", appended, err)
	}
	return rec.requireScenario(t, "Session.attentionMu", "Session.mu")
}

func observeNotesGoal(t *testing.T) lockRecorderSnapshot {
	var s *Session
	s, _ = newPickSession(t, func(llm.Request) llm.Response {
		if _, err := s.SetGoal(t.Context(), "record progress"); err != nil {
			t.Error(err)
		}
		if _, changed, _, _, err := s.mutateAgentNoteSerialized("complete"); err != nil || !changed {
			t.Errorf("agent note: changed=%t, err=%v", changed, err)
		}
		if err := s.ClearGoal(); err != nil {
			t.Error(err)
		}
		return agenttest.CommunicateResponse(true, "done")
	})
	rec := newLockRecorder()
	rec.observe(t, s.lockTracer)
	if _, err := s.ProcessInput(t.Context(), "go", nil); err != nil {
		t.Fatal(err)
	}
	return rec.requireScenario(t, "Session.notesUpdateMu", "Session.goalUpdateMu", "Session.metaSaveMu", "Session.mu")
}

func observeModelSwitch(t *testing.T) lockRecorderSnapshot {
	s, _ := newPickSession(t)
	rec := newLockRecorder()
	rec.observe(t, s.lockTracer)
	pickModel(t, s, "anthropic", "claude-opus-4-6")
	return rec.requireScenario(t, "Session.modelSwitchPublishMu", "Session.mu")
}

func observeQueuePop(t *testing.T) lockRecorderSnapshot {
	s := newQueuePersistTestSession(t, t.TempDir())
	if err := s.Steer("nudge"); err != nil {
		t.Fatal(err)
	}
	rec := newLockRecorder()
	rec.observe(t, s.lockTracer)
	if msg, ok := s.popSteeringHead(); !ok || msg.ClientMutationID != "" {
		t.Fatalf("queue pop: ok=%t, mutation ID=%q", ok, msg.ClientMutationID)
	}
	return rec.requireScenario(t, "Session.queueEventsMu", "Session.queuePersistMu", "Session.mu")
}

func observeFold(t *testing.T) lockRecorderSnapshot {
	dir := t.TempDir()
	path := filepath.Join(dir, "notes.txt")
	pinReadFile(t, path, "one\ntwo\nthree\n", time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC))
	s := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))
	read := func(id string) bool {
		return repeatReadFile(t, s, id, path, map[string]any{"offset": 1}).UnchangedSinceTurn != nil
	}
	if read("c1") || !read("c2") {
		t.Fatal("expected a fresh read followed by a repeat")
	}
	rec := newLockRecorder()
	rec.observe(t, s.lockTracer)
	if err := s.Compact(t.Context()); err != nil {
		t.Fatal(err)
	}
	snap := rec.requireScenario(t, "Session.attentionMu", "Session.mu", "Session.readFilesMu")
	if read("c3") {
		t.Fatal("a repeat survived the fold")
	}
	return snap
}

func observeFrontier(t *testing.T) lockRecorderSnapshot {
	s := newSession(t)
	rec := newLockRecorder()
	rec.observe(t, s.lockTracer)
	s.LatestExecutionFrontier()
	return rec.requireScenario(t, "Session.mu", "Session.executionFrontierMu")
}

func observeDelegateDrive(t *testing.T) lockRecorderSnapshot {
	f := newOwnTimerFixture(t)
	f.root.SetNotifyFunc(nil)
	d := f.rest(t, "")
	sub := f.root.subagents.get(d.ChildSessionID)
	settled := f.adapter.requestCount()
	rec := newLockRecorder()
	rec.observe(t, f.root.lockTracer)
	enqueueCompletedJobNotification(t, sub.sess, "job_drive")
	if !f.root.driveSubagentNotificationTurn(sub) {
		t.Fatal("the notification turn did not start")
	}
	testwait.Until(t, "the notification turn to call the model", func() bool { return f.adapter.requestCount() > settled })
	f.awaitRest(t, d)
	return rec.requireScenario(t, "subagent.mu", "Session.mu")
}

func observeSessionClose(t *testing.T) lockRecorderSnapshot {
	root := newOwnTimerFixture(t).root
	requireSessionLockNames(t, root)
	rec := newLockRecorder()
	rec.observe(t, root.lockTracer)
	root.Close()
	snap := rec.requireScenario(t, "jobManager.mu", "jobManager.watchNotifyMu", "delegateTreeController.mu", "Session.responseSideEffectsMu", "Session.delegateDeliveryMu", "Session.mu")
	snap.requireOrdered(t, &root.jobManager.watchNotifyMu, &root.jobManager.mu)
	return snap
}

func observeRootJobWatch(t *testing.T) lockRecorderSnapshot {
	root := newOwnTimerFixture(t).root
	root.SetNotifyFunc(nil)
	rec := newLockRecorder()
	rec.observe(t, root.lockTracer)
	finish := startWatchedShell(t, root, root)
	finish()
	requireWatchDelivered(t, root)
	return rec.requireScenario(t, "jobManager.mu", "jobManager.watchNotifyMu", "Session.pendingJobNotifsMu")
}

func observeChildJobWatch(t *testing.T) lockRecorderSnapshot {
	fixture := newOwnTimerFixture(t)
	root := fixture.root
	// DrainJobTree owns the root wake instead of the fixture's serve loop.
	root.SetNotifyFunc(nil)
	rec := newLockRecorder()
	rec.observe(t, root.lockTracer)
	endTurn := fixture.adapter.holdTurns(t)
	d := fixture.start(t, "")
	testwait.Until(t, "the child turn", func() bool { return fixture.adapter.requestCount() > 0 })
	child := root.subagents.get(d.ChildSessionID).sess
	finish := startWatchedShell(t, root, child)
	endTurn()
	testwait.Until(t, "the child drain to park on the shell", child.drainHeld.Load)
	if busy, err := root.treeHasOutstandingWork(); err != nil || !busy {
		t.Fatalf("root drain over live child: busy=%t, err=%v", busy, err)
	}
	row := requireDelegateActivityRow(t, delegateActivityRows(t, root), d.DelegateID)
	if !row.DrainHeldByJobs || row.RunningJobCount != 1 {
		t.Fatalf("root activity for child: drain held by jobs=%t, running jobs=%d, want true, 1", row.DrainHeldByJobs, row.RunningJobCount)
	}
	finish()
	fixture.awaitRest(t, d)
	requireWatchDelivered(t, root)
	snap := rec.requireScenario(t, "jobManager.mu", "jobManager.watchNotifyMu", "Session.pendingJobNotifsMu", "delegateTreeController.mu")
	snap.requireOrdered(t, &root.delegateController.mu, &child.jobManager.mu)
	snap.requireOrdered(t, &child.jobManager.watchNotifyMu, &root.pendingJobNotifsMu)
	return snap
}

// startWatchedShell keeps the job live until the root holds its watch. The
// returned function waits for that watch's notice, not just the shell's exit.
func startWatchedShell(t *testing.T, root, owner *Session) func() {
	t.Helper()
	env := newHeldJobEnvironment(t.TempDir())
	t.Cleanup(env.releaseJob)
	jm := owner.jobManager
	job := runShell(t.Context(), jm, env, shellArgs{Command: "watched shell", Background: true})
	if !job.RunningInBackground {
		t.Fatalf("shell did not start: %+v", job)
	}
	if owner != root && !shellReceiptHeld(jm, job.JobID) {
		t.Fatal("the controller holds no child shell receipt")
	}
	out, err := jobWatchTool(root, map[string]any{
		"operation":    "create",
		"source":       job.JobID,
		"output_match": ".",
	}, 20000)
	if err != nil {
		t.Fatal(err)
	}
	watch := out.(tooldefs.StateResult).State.(jobWatchToolResult)
	if !watch.Watching || watch.Source != job.JobID || watch.WatchID == "" {
		t.Fatalf("watch for %s: %+v", job.JobID, watch)
	}
	return func() {
		t.Helper()
		releaseHeldJobs(t, env, owner)
		testwait.Until(t, "the root to receive the watch", func() bool {
			return slices.ContainsFunc(queuedJobNotifications(t, root), func(n jobNotification) bool {
				return n.isWatch() && n.JobID == job.JobID && n.OriginWatchID == watch.WatchID
			})
		})
	}
}

func requireWatchDelivered(t *testing.T, root *Session) {
	t.Helper()
	pending := root.peekNotifications()
	before := root.jobNotificationsDelivered()
	if _, err := root.DrainJobTree(tripwireCtx(t)); err != nil {
		t.Fatal(err)
	}
	delivered := root.jobNotificationsDelivered() - before
	if left := root.peekNotifications(); delivered == 0 || delivered != uint64(pending) || left != 0 {
		t.Fatalf("root delivered %d of %d job notifications; %d still pending", delivered, pending, left)
	}
}

// observeRestoredChild drives
// the production path that nests the locks on a real session. A send to a
// cold delegate restores it through delegateRuntime.restoreIdle, which names
// the child's lock from the session's manager, and the send admits the child
// through admitReconstructed. retirementDelegateBlockers then holds the
// manager mutex while it takes the child's mutex. The recorder is installed
// on the session's tracer before the send.
func observeRestoredChild(t *testing.T) lockRecorderSnapshot {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	t.Cleanup(root.Close)
	requireSessionLockNames(t, root)
	rec := newLockRecorder()
	rec.observe(t, root.lockTracer)

	fixture.adapter.setSteps([]func(llm.Request) llm.Response{func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}})
	outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "first turn", 10_000)
	if outcome.result.Err != nil {
		t.Fatalf("send to the cold delegate: %v", outcome.result.Err)
	}
	settleSendDelivery(t, root, outcome)
	sub := root.subagents.get(fixture.childID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("delegate %s is not tracked after its cold restore", fixture.childID)
	}
	if sub.sess.lockTracer != root.lockTracer {
		t.Error("the cold-restored child does not share the root's lock tracer")
	}
	requireSessionLockNames(t, sub.sess)
	for name, lock := range map[string]*tracedMutex{
		"jobManager.mu":            &sub.sess.jobManager.mu,
		"jobManager.watchNotifyMu": &sub.sess.jobManager.watchNotifyMu,
	} {
		if lock.tracer != root.lockTracer || lock.rule != name {
			t.Errorf("cold-restored %s: got %q on tracer %p, want root tracer %p", name, lock.rule, lock.tracer, root.lockTracer)
		}
	}

	root.retirementDelegateBlockers()

	snap := rec.snapshot()
	snap.requireOrdered(t, &root.subagents.mu, &sub.mu)
	snap.requireOrdered(t, &root.subagents.mu, &root.delegateController.mu)
	root.Close()
	return rec.requireScenario(t, "delegateTreeController.mu", "jobManager.mu", "Session.pendingJobNotifsMu", "jobManager.watchNotifyMu")
}

// observeSpawnedChild drives
// the same retirement path after a spawn: createDelegate builds the child
// through prepareDelegateRun, which names the child's lock from the session's
// manager, and retirementDelegateBlockers nests the locks once the child is
// at rest. The recorder is installed on the session's tracer before the
// spawn.
func observeSpawnedChild(t *testing.T) lockRecorderSnapshot {
	fixture := newOwnTimerFixture(t)
	fixture.root.SetNotifyFunc(nil)
	rec := newLockRecorder()
	rec.observe(t, fixture.root.lockTracer)

	result := fixture.rest(t, "")
	sub := fixture.root.subagents.get(result.ChildSessionID)
	if sub == nil || sub.sess == nil {
		t.Fatalf("the spawned delegate %s is not tracked", result.ChildSessionID)
	}
	if sub.sess.lockTracer != fixture.root.lockTracer {
		t.Error("the spawned child does not share the root's lock tracer")
	}
	requireSessionLockNames(t, sub.sess)
	fixture.root.retirementDelegateBlockers()

	snap := rec.requireScenario(t, "delegateTreeController.mu", "jobManager.mu", "Session.pendingJobNotifsMu")
	snap.requireOrdered(t, &fixture.root.subagents.mu, &sub.mu)
	return snap
}

// TestLockOrderInvertedAcquisitionIsReported takes the manager mutex while
// holding a child's lock and expects the recorder to report exactly that pair.
func TestLockOrderInvertedAcquisitionIsReported(t *testing.T) {
	t.Parallel()
	m, _ := newLockOrderManager(0)
	child := newNamedChild(m, "child")
	requireInversionReported(t, &m.mu, &child.mu)
}

func TestLockOrderInvertedManagerController(t *testing.T) {
	t.Parallel()
	m, tracer := newLockOrderManager(0)
	controller := &tracedMutex{rule: "delegateTreeController.mu", tracer: tracer}
	requireInversionReported(t, &m.mu, controller)
}

func TestLockOrderInvertedWatchJobManager(t *testing.T) {
	t.Parallel()
	var jm jobManager
	jm.nameLocks(&lockTracer{})
	requireInversionReported(t, &jm.watchNotifyMu, &jm.mu)
}

func TestLockOrderInvertedControllerJobManager(t *testing.T) {
	t.Parallel()
	tracer := &lockTracer{}
	var jm jobManager
	jm.nameLocks(tracer)
	controller := &tracedMutex{rule: "delegateTreeController.mu", tracer: tracer}
	requireInversionReported(t, controller, &jm.mu)
}

func TestLockOrderInvertedWatchPendingNotifications(t *testing.T) {
	t.Parallel()
	tracer := &lockTracer{}
	var jm jobManager
	jm.nameLocks(tracer)
	pending := &tracedMutex{rule: "Session.pendingJobNotifsMu", tracer: tracer}
	requireInversionReported(t, &jm.watchNotifyMu, pending)
}

func requireInversionReported(t *testing.T, outer, inner *tracedMutex) {
	t.Helper()
	rec := newLockRecorder()
	rec.observe(t, outer.tracer)

	barrier := newJoinBarrier(t, 1)
	barrier.spawn(func() {
		inner.Lock() //nolint:gocritic // the barrier releases the inner mutex after the rendezvous
		outer.Lock()
		defer outer.Unlock()
	}, inner.Unlock)
	barrier.waitArrived()
	{
		atBarrier := rec.snapshot()
		if len(atBarrier.violations) != 1 {
			t.Fatalf("recorded %d violations for %s under %s, want 1", len(atBarrier.violations), outer.rule, inner.rule)
		}
		if got := atBarrier.violations[0]; got.outer != &outer.lockIdentity || got.inner != &inner.lockIdentity {
			t.Errorf("violation names outer %p inner %p, want %s %p and %s %p", got.outer, got.inner, outer.rule, outer, inner.rule, inner)
		}
		if held := atBarrier.heldLocks(); !slices.Equal(held, []*lockIdentity{&inner.lockIdentity}) {
			t.Errorf("at the barrier the goroutine holds %v, want only %s", held, inner.rule)
		}
	}
	barrier.releaseAndWait()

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
	child := newNamedChild(m, "child")
	rec := newLockRecorder()
	rec.observe(t, tracer)

	barrier := newJoinBarrier(t, 2)
	barrier.spawn(func() {
		child.mu.Lock() //nolint:gocritic // the child mutex is released by the barrier after the rendezvous, not in this scope
	}, child.mu.Unlock)
	barrier.spawn(func() { m.mu.Lock(); defer m.mu.Unlock() }, nil)
	barrier.waitArrived()
	{
		atBarrier := rec.snapshot()
		if atBarrier.goroutines != 2 {
			t.Errorf("recorder attributed locks to %d goroutines, want 2", atBarrier.goroutines)
		}
		if !atBarrier.heldTogether(&child.mu) {
			t.Errorf("at the barrier the goroutines hold %v, want one goroutine holding only the child mutex", atBarrier.held)
		}
	}
	barrier.releaseAndWait()
	rec.snapshot().requireClean(t)
}

func TestLockOrderRecorderObservesNestingAcrossParentAndChild(t *testing.T) {
	t.Parallel()
	rec := newLockRecorder()
	parent := newObservedSession(t, rec, "parent")
	var childJobs jobManager
	childJobs.nameLocks(parent.lockTracer)
	sample := func() {
		parent.subagents.mu.Lock()
		defer parent.subagents.mu.Unlock()
		childJobs.runningOwnedShellJobs()
	}
	sample()
	childJobs.runningOwnedShellJobs()

	snap := rec.snapshot()
	snap.requireClean(t)
	if snap.acquired["subagentManager.mu"] != 1 || snap.acquired["jobManager.mu"] != 2 {
		t.Errorf("acquisitions = %v, want one parent and two child acquisitions", snap.acquired)
	}
	if len(snap.observed) != 1 {
		t.Fatalf("observed %d nesting paths, want 1: %v", len(snap.observed), snap.observed)
	}
	for edge, n := range snap.observed {
		if n != 1 || edge.outer.rule != "subagentManager.mu" || edge.inner.rule != "jobManager.mu" {
			t.Errorf("observed %v %d times, want the child job manager under the parent manager once", edge, n)
		}
		if !strings.HasPrefix(edge.frames[0], "(*jobManager).runningOwnedShellJobs") || !strings.HasPrefix(edge.frames[2], t.Name()) {
			t.Errorf("callers = %v, want the job sample through the test", edge.frames)
		}
	}
}

// TestLockOrderRecorderServesTwoSessions shares one recorder between two
// sessions, each with its own tracer. First both sessions hold their manager
// mutex and one child mutex at the same moment; then one goroutine holds a
// child lock of the first session while taking the second session's manager
// mutex. The sessions' locks belong to different tracers, so nothing is
// reported.
func TestLockOrderRecorderServesTwoSessions(t *testing.T) {
	t.Parallel()
	rec := newLockRecorder()
	sessions := []*Session{newObservedSession(t, rec, "first"), newObservedSession(t, rec, "second")}
	children := make([]*subagent, len(sessions))
	for i, s := range sessions {
		children[i] = newNamedChild(s.subagents, "terminal")
	}

	barrier := newJoinBarrier(t, len(sessions))
	for i, s := range sessions {
		child := children[i]
		barrier.spawn(func() {
			s.subagents.mu.Lock()
			child.mu.Lock()
		}, func() {
			child.mu.Unlock()
			s.subagents.mu.Unlock()
		})
	}
	barrier.waitArrived()
	{
		atBarrier := rec.snapshot()
		if len(atBarrier.held) != len(sessions) {
			t.Errorf("at the barrier %d goroutines hold a lock, want one per session: %v", len(atBarrier.held), atBarrier.held)
		}
		for i, s := range sessions {
			if !atBarrier.heldTogether(&s.subagents.mu, &children[i].mu) {
				t.Errorf("at the barrier no goroutine holds session %s's manager mutex and child mutex together: %v", s.id, atBarrier.held)
			}
			if !slices.Contains(atBarrier.ordered, lockOrderPair{outer: &s.subagents.mu.lockIdentity, inner: &children[i].mu.lockIdentity}) {
				t.Errorf("recorder did not observe session %s's child lock under its manager mutex", s.id)
			}
		}
	}
	barrier.releaseAndWait()
	rec.snapshot().requireClean(t)
	rec.reset()

	barrier = newJoinBarrier(t, 1)
	barrier.spawn(func() {
		children[0].mu.Lock() //nolint:gocritic // the child mutex is released by the barrier after the rendezvous, not in this scope
		sessions[1].subagents.mu.Lock()
		defer sessions[1].subagents.mu.Unlock()
	}, children[0].mu.Unlock)
	barrier.waitArrived()
	barrier.releaseAndWait()
	snap := rec.snapshot()

	for _, err := range snap.faults {
		t.Errorf("the recorder could not attribute a lock: %v", err)
	}
	if len(snap.violations) != 0 {
		t.Errorf("recorded %d violations across two sessions' tracers, want none: %v", len(snap.violations), snap.violations)
	}
	if len(snap.observed) != 0 {
		t.Errorf("observed nesting across unrelated tracers: %v", snap.observed)
	}
	snap.requireClean(t)
}

// TestLockOrderTwoChildrenOneManager has two goroutines each take the manager
// mutex, lock a different child, and release the manager mutex before the
// barrier. At the barrier two distinct goroutines hold one child lock each.
func TestLockOrderTwoChildrenOneManager(t *testing.T) {
	t.Parallel()
	m, tracer := newLockOrderManager(0)
	children := []*subagent{newNamedChild(m, "first"), newNamedChild(m, "second")}
	rec := newLockRecorder()
	rec.observe(t, tracer)

	barrier := newJoinBarrier(t, len(children))
	for _, child := range children {
		barrier.spawn(func() {
			m.mu.Lock()
			child.mu.Lock()
			m.mu.Unlock()
		}, child.mu.Unlock)
	}
	barrier.waitArrived()
	{
		atBarrier := rec.snapshot()
		if atBarrier.goroutines != len(children) {
			t.Errorf("recorder attributed locks to %d goroutines, want %d", atBarrier.goroutines, len(children))
		}
		for goroutine, locks := range atBarrier.held {
			if len(locks) != 1 {
				t.Errorf("goroutine %s holds %d locks at the barrier, want one child lock", goroutine, len(locks))
			}
		}
		want := []*lockIdentity{&children[0].mu.lockIdentity, &children[1].mu.lockIdentity}
		held := atBarrier.heldLocks()
		if len(held) != len(want) || !slices.Contains(held, want[0]) || !slices.Contains(held, want[1]) {
			t.Errorf("at the barrier the goroutines hold %v, want one goroutine on each of %v", held, want)
		}
		if len(atBarrier.ordered) != len(children) {
			t.Errorf("recorder observed %d child locks taken under the manager mutex, want %d", len(atBarrier.ordered), len(children))
		}
	}
	barrier.releaseAndWait()
	rec.snapshot().requireClean(t)
}

// TestLockOrderHandoffReleasesOnAnotherGoroutine has one goroutine acquire a
// child's lock and the test goroutine release it. The recorder records one
// handoff and nothing else.
func TestLockOrderHandoffReleasesOnAnotherGoroutine(t *testing.T) {
	t.Parallel()
	m, tracer := newLockOrderManager(0)
	child := newNamedChild(m, "child")
	rec := newLockRecorder()
	rec.observe(t, tracer)

	barrier := newJoinBarrier(t, 1)
	barrier.spawn(child.mu.Lock, nil)
	barrier.waitArrived()
	child.mu.Unlock()
	barrier.releaseAndWait()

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
	rec.observe(t, tracer)
	lock := &tracedMutex{rule: subagentLockRule, tracer: tracer}

	rec.lockReleased(&lock.lockIdentity, lockWrite)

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
	rec.observe(t, tracer)

	barrier := newJoinBarrier(t, 1)
	barrier.spawn(m.mu.Lock, m.mu.Unlock)
	barrier.waitArrived()
	if m.mu.TryLock() {
		// The holder releases the mutex; the test goroutine leaves it alone.
		t.Fatal("TryLock succeeded on a lock another goroutine holds")
	}
	snap := rec.snapshot()
	if snap.goroutines != 1 {
		t.Errorf("after the failed TryLock the recorder attributed locks to %d goroutines, want only the holder", snap.goroutines)
	}
	if len(snap.ordered) != 0 || snap.handoffs != 0 || snap.imbalances != 0 || len(snap.faults) != 0 {
		t.Errorf("the failed TryLock reported something: %d ordered, %d handoffs, %d imbalances, %d faults", len(snap.ordered), snap.handoffs, snap.imbalances, len(snap.faults))
	}
	barrier.releaseAndWait()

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

func TestLockOrderConcurrentReaders(t *testing.T) {
	t.Parallel()
	lock := tracedRWMutex{rule: "shared", tracer: &lockTracer{}}
	rec := newLockRecorder()
	rec.observe(t, lock.tracer)
	barrier := newJoinBarrier(t, 2)
	for range 2 {
		barrier.spawn(lock.RLock, lock.RUnlock)
	}
	barrier.waitArrived()
	if lock.TryLock() {
		t.Fatal("writer acquired a lock held by readers")
	}
	snap := rec.snapshot()
	if len(snap.held) != 2 || !slices.Equal(snap.heldLocks(), []*lockIdentity{&lock.lockIdentity, &lock.lockIdentity}) {
		t.Errorf("recorded %d holders, want both readers: %v", len(snap.held), snap.held)
	}
	if got := snap.acquired[lock.rule]; got != 2 {
		t.Errorf("recorded %d acquisitions, want only the reads", got)
	}
	barrier.releaseAndWait()
	if !lock.TryLock() {
		t.Fatal("writer failed to acquire a free lock")
	}
	lock.Unlock()
	snap = rec.snapshot()
	snap.requireClean(t)
	if got := snap.acquired[lock.rule]; got != 3 {
		t.Errorf("recorded %d acquisitions, want two reads and a write", got)
	}
}

func TestLockOrderReadUnderWrite(t *testing.T) {
	t.Parallel()
	m, tracer := newLockOrderManager(0)
	inner := tracedRWMutex{rule: subagentLockRule, tracer: tracer}
	rec := newLockRecorder()
	rec.observe(t, tracer)
	m.mu.Lock()
	inner.RLock()
	inner.RUnlock()
	m.mu.Unlock()
	snap := rec.snapshot()
	snap.requireClean(t)
	if len(snap.observed) != 1 || len(snap.ordered) != 1 {
		t.Fatalf("recorded %d paths and %d ordered pairs, want one each", len(snap.observed), len(snap.ordered))
	}
	for edge, n := range snap.observed {
		if n != 1 || edge.outer != (lockHold{&m.mu.lockIdentity, lockWrite}) || edge.inner != (lockHold{&inner.lockIdentity, lockRead}) {
			t.Errorf("recorded %d occurrences of %v -> %v, want one write -> read", n, edge.outer, edge.inner)
		}
	}
	inner.RLock()
	m.mu.Lock()
	m.mu.Unlock()
	inner.RUnlock()
	if got := rec.snapshot().violations; !slices.Equal(got, []lockOrderPair{{&m.mu.lockIdentity, &inner.lockIdentity}}) {
		t.Errorf("inversion under a read hold: %v", got)
	}
}

func TestLockOrderRepeatedRead(t *testing.T) {
	t.Parallel()
	lock := tracedRWMutex{rule: "shared", tracer: &lockTracer{}}
	other := tracedRWMutex{rule: "other", tracer: lock.tracer}
	rec := newLockRecorder()
	rec.observe(t, lock.tracer)
	// No writer competes with the second read.
	other.Lock()
	lock.RLock()
	lock.RLock()
	lock.RUnlock()
	other.Unlock()
	if got := rec.snapshot().heldLocks(); !slices.Equal(got, []*lockIdentity{&lock.lockIdentity}) {
		t.Errorf("after one read release, held %v, want the first read", got)
	}
	lock.RUnlock()
	snap := rec.snapshot()
	snap.requireClean(t)
	if len(snap.observed) != 2 || snap.acquired[lock.rule] != 2 {
		t.Errorf("want both reads and two distinct-lock paths: %v, %v", snap.acquired, snap.observed)
	}
}

func TestLockOrderReadHandoff(t *testing.T) {
	t.Parallel()
	lock := tracedRWMutex{rule: "shared", tracer: &lockTracer{}}
	rec := newLockRecorder()
	rec.observe(t, lock.tracer)
	barrier := newJoinBarrier(t, 1)
	barrier.spawn(lock.RLock, nil)
	barrier.waitArrived()
	lock.RUnlock()
	barrier.releaseAndWait()
	snap := rec.snapshot()
	if snap.handoffs != 1 || snap.imbalances != 0 || len(snap.held) != 0 || len(snap.faults) != 0 {
		t.Errorf("read handoff: %+v", snap)
	}
}

func BenchmarkLockOrder(b *testing.B) {
	b.Run("sync.RWMutex", func(b *testing.B) {
		var lock sync.RWMutex
		for b.Loop() {
			lock.Lock()
			lock.Unlock()
		}
	})
	b.Run("tracedRWMutex", func(b *testing.B) {
		var lock tracedRWMutex
		lock.name("Session.mu", &lockTracer{})
		for b.Loop() {
			lock.Lock()
			lock.Unlock()
		}
	})
}
