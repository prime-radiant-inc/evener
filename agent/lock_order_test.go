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

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/internal/testwait"

	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/llm"
)

func (l *tracedRWMutex) TryLock() bool {
	if !l.mu.TryLock() {
		return false
	}
	l.Acquired(locktrace.Write, l)
	return true
}

// lockOrderRule allows acquiring the inner lock under the outer lock.
// Distinct names fix the order; equal names need an identity-level cycle check.
type lockOrderRule struct {
	outer string
	inner string
}

// lockOrderRules are the lock-order rules the recorder checks.
var lockOrderRules = []lockOrderRule{
	// admitReconstructed holds the manager mutex while its bind closure calls AttachRuntime.
	{outer: "subagentManager.mu", inner: "delegateTreeController.mu"},
	// routeWatchNotifications, closeRuntimeState and releaseQuiescentRuntime take watchNotifyMu first.
	{outer: "jobManager.watchNotifyMu", inner: "jobManager.mu"},
	// jobManager methods hold jm.mu while calling the registry's leaf mutex.
	{outer: "jobManager.mu", inner: "job.Registry.mu"},
	// closeRuntimeState holds watchNotifyMu while snapshotting the registry.
	{outer: "jobManager.watchNotifyMu", inner: "job.Registry.mu"},
	// publishDelegateHold and drainHoldForDelegateLocked call sampleDrainHoldLocked
	// to read a descendant's job manager while holding the controller mutex.
	{outer: "delegateTreeController.mu", inner: "jobManager.mu"},
	// sampleDrainHoldLocked reads the descendant manager's live shells under the controller mutex.
	{outer: "delegateTreeController.mu", inner: "job.Registry.mu"},
	// routeWatchNotifications holds watchNotifyMu while forwarding to the receiving
	// session's holdJobNotificationWake and enqueueJobNotificationAndNotify callbacks.
	{outer: "jobManager.watchNotifyMu", inner: "Session.pendingJobNotifsMu"},
	// routeWatchNotifications releases the wake held by holdJobNotificationWake through notify.
	{outer: "jobManager.watchNotifyMu", inner: "Session.mu"},
	// driveSubagentNotificationTurn checks the session under the child's mutex.
	{outer: "subagent.mu", inner: "Session.mu"},

	// appendDelegateAttentionMessageDurably holds the descendant's attention mutex while
	// ensureDelegateAttentionQueuedIfUnresolved calls retryDelegateAttentionLater and
	// scheduleDelegateAttentionRetry takes the root's. Both orders match: the locks carry
	// one name, so there is no rule inversion and the cycle check uses identities for direction.
	{outer: "Session.attentionMu", inner: "Session.attentionMu"},
	// pendingDelegateAttentionIDsLocked calls unheldDelegateAttentionIDs.
	{outer: "Session.attentionMu", inner: "delegateTreeController.mu"},
	// announceSessionEnd calls onSessionEvent.
	{outer: "Session.attentionMu", inner: "jobManager.mu"},
	// publishFoldTransaction publishes the transcript and advances the announcement leaf.
	{outer: "Session.attentionMu", inner: "executionAnnouncements.mu"},
	// appendDelegateAttentionMessageDurably takes mu for writing and currentProfile for reading.
	{outer: "Session.attentionMu", inner: "Session.mu"},
	// publishFoldTransaction reaches clearPriorReads through publishFoldedHistory.
	{outer: "Session.attentionMu", inner: "Session.readFilesMu"},

	// deliverDelegatePacket calls BeginDelivery.
	{outer: "Session.delegateDeliveryMu", inner: "delegateTreeController.mu"},
	// armDelegateAttentionsOnce calls pendingDelegateAttentionIDs.
	{outer: "Session.delegateDeliveryMu", inner: "Session.attentionMu"},
	// acceptDelegateDeliveryPlan checks turnInFlight; withEntryModel reads currentProfile.
	{outer: "Session.delegateDeliveryMu", inner: "Session.mu"},
	// Goal events pass through emitWithProvenance to onSessionEvent.
	{outer: "Session.goalUpdateMu", inner: "jobManager.mu"},
	// SetGoal writes under mu; emitCurrentGoalState reads activeCausalProvenance.
	{outer: "Session.goalUpdateMu", inner: "Session.mu"},
	// saveSessionMetaLocked calls metaWithNotes and extractOriginalPrompt.
	{outer: "Session.metaSaveMu", inner: "Session.mu"},

	// applyModelSwitch emits the model change through emitWithProvenance to onSessionEvent.
	{outer: "Session.modelSwitchPublishMu", inner: "jobManager.mu"},
	// applyModelSwitch calls resumeRootAttentionAfterModelSwitch.
	{outer: "Session.modelSwitchPublishMu", inner: "Session.attentionMu"},
	// appendTranscriptLocked publishes the switch and advances the announcement leaf.
	{outer: "Session.modelSwitchPublishMu", inner: "executionAnnouncements.mu"},
	// applyModelSwitch reaches autoSaveMeta through maybeAutoSave.
	{outer: "Session.modelSwitchPublishMu", inner: "Session.metaSaveMu"},
	// applyModelSwitch writes under mu; emit reads activeCausalProvenance.
	{outer: "Session.modelSwitchPublishMu", inner: "Session.mu"},
	// LatestExecutionFrontier samples the frontier under mu.
	{outer: "Session.mu", inner: "executionAnnouncements.mu"},
	// publishFoldedHistory calls clearPriorReads under publishFoldTransaction's mu.
	{outer: "Session.mu", inner: "Session.readFilesMu"},
	// closeTerminal calls drainForClose.
	{outer: "Session.mu", inner: "subagentManager.mu"},

	// Note events pass through emitWithProvenance to onSessionEvent.
	{outer: "Session.notesUpdateMu", inner: "jobManager.mu"},
	// recordTurn reaches recordTurnVia through recordTurnOn.
	{outer: "Session.notesUpdateMu", inner: "Session.attentionMu"},
	// appendTranscriptLocked publishes the note and advances the announcement leaf.
	{outer: "Session.notesUpdateMu", inner: "executionAnnouncements.mu"},
	// mutateAgentNoteSerialized takes metaSaveMu to persist the note.
	{outer: "Session.notesUpdateMu", inner: "Session.metaSaveMu"},
	// stageAgentNote writes under mu; withEntryModel reads currentProfile.
	{outer: "Session.notesUpdateMu", inner: "Session.mu"},
	// popSteering takes mu to remove the head.
	{outer: "Session.queueEventsMu", inner: "Session.mu"},
	// popSteering calls persistQueuesSnapshot.
	{outer: "Session.queueEventsMu", inner: "Session.queuePersistMu"},
	// persistQueuesSnapshot takes mu to snapshot the queues.
	{outer: "Session.queuePersistMu", inner: "Session.mu"},

	// flushPendingDelegateDeliveries calls isRootDelegateAttentionReceiver.
	{outer: "Session.responseSideEffectsMu", inner: "delegateTreeController.mu"},
	// Response events pass through emitWithProvenance to onSessionEvent.
	{outer: "Session.responseSideEffectsMu", inner: "jobManager.mu"},
	// Response side effects consult the job manager's registry under the same lock.
	{outer: "Session.responseSideEffectsMu", inner: "job.Registry.mu"},
	// appendToolResults calls recordToolResults and recordTurnVia.
	{outer: "Session.responseSideEffectsMu", inner: "Session.attentionMu"},
	// appendToolResults calls takeDelegateDeliveryCommits.
	{outer: "Session.responseSideEffectsMu", inner: "Session.delegateDeliveryMu"},
	// appendTranscriptLocked publishes the turn and advances the announcement leaf.
	{outer: "Session.responseSideEffectsMu", inner: "executionAnnouncements.mu"},
	// appendToolResults reaches autoSaveMeta through maybeAutoSave.
	{outer: "Session.responseSideEffectsMu", inner: "Session.metaSaveMu"},
	// closeTerminal writes under mu in beginClosing; emit reads activeCausalProvenance.
	{outer: "Session.responseSideEffectsMu", inner: "Session.mu"},
	// injectPostToolSteering calls maybeAppendNotesContext.
	{outer: "Session.responseSideEffectsMu", inner: "Session.notesUpdateMu"},
	// closeTerminal drains the subagent manager through drainForClose.
	{outer: "Session.responseSideEffectsMu", inner: "subagentManager.mu"},
}

// lockOrderPair is one acquisition of inner while the same goroutine held outer.
type lockOrderPair struct {
	outer *locktrace.Identity
	inner *locktrace.Identity
}

type lockHold struct {
	*locktrace.Identity
	mode locktrace.Access
}

// lockObservation identifies a nesting path independently of any rule.
type lockObservation struct {
	outer      lockHold
	inner      lockHold
	frames     [3]string
	production bool // both locks acquired from production files
}

// lockRecorder implements locktrace.Observer for the lock-order tests. It records,
// for each goroutine, the locks that goroutine holds, and for each lock, the
// writer or set of readers. On an acquire it walks the acquiring goroutine's
// held set and records each nesting path, even when no rule names it. It
// records a declared order as an ordered acquisition and a pair that matches
// only in reverse as a violation. Only locks of one tracer are compared.
//
// A release by a goroutine without a hold records a handoff if another
// goroutine holds the lock. The recorder cannot track nesting on the receiving
// goroutine, so the tests expect no handoffs. A reader's release is attributed
// to that reader, so an exchange of holds between two readers goes undetected.
// A hold that predates observation is invisible until release, so the final
// check probes each lock directly.
type lockRecorder struct {
	mu         sync.Mutex
	seen       map[*locktrace.Identity]sync.Locker
	held       map[string]map[lockHold][]bool // goroutine -> hold -> production flag per acquisition
	holders    map[lockHold]map[string]bool   // hold -> writer or readers
	acquired   map[string]int                 // acquisitions by lock name
	observed   map[lockObservation]int        // acquisitions by nesting path
	ordered    []lockOrderPair                // inner acquired under outer
	violations []lockOrderPair                // outer acquired while inner held
	handoffs   int
	faults     []error // goroutine headers the recorder could not read
}

// lockRecorderSnapshot is the recorder's state at one moment. A test reads it
// for its assertions and does not keep it past the scenario it describes.
type lockRecorderSnapshot struct {
	goroutines int                              // distinct goroutines attributed a lock
	held       map[string][]*locktrace.Identity // goroutine -> locks, once per hold; empty sets omitted
	seen       map[*locktrace.Identity]sync.Locker
	acquired   map[string]int
	observed   map[lockObservation]int
	ordered    []lockOrderPair
	violations []lockOrderPair
	handoffs   int
	faults     []error
}

func newLockRecorder() *lockRecorder {
	return &lockRecorder{
		seen:     map[*locktrace.Identity]sync.Locker{},
		held:     map[string]map[lockHold][]bool{},
		holders:  map[lockHold]map[string]bool{},
		acquired: map[string]int{},
		observed: map[lockObservation]int{},
	}
}

// observe installs the recorder as the observer of every lock built against
// tracer and fails the test when the tracer already holds an observer.
func (r *lockRecorder) observe(t *testing.T, tracer *locktrace.Tracer) *lockRecorder {
	t.Helper()
	var observer locktrace.Observer = r
	if !tracer.Observer.CompareAndSwap(nil, &observer) {
		t.Fatal("the tracer already holds an observer")
	}
	return r
}

func (r *lockRecorder) Acquired(lock *locktrace.Identity, mode locktrace.Access, locker sync.Locker) {
	goroutine, err := lockOrderGoroutineID()
	frames, production := lockCallers()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen[lock] = locker
	if err != nil {
		r.faults = append(r.faults, err)
		return
	}
	r.acquired[lock.Rule]++
	hold := lockHold{lock, mode}
	held := r.held[goroutine]
	for other, sites := range held {
		if other.Identity == lock || other.Tracer != lock.Tracer {
			continue
		}
		r.observed[lockObservation{
			outer: other, inner: hold, frames: frames,
			production: production && slices.Contains(sites, true),
		}]++
		switch {
		case slices.Contains(lockOrderRules, lockOrderRule{other.Rule, lock.Rule}):
			r.ordered = append(r.ordered, lockOrderPair{outer: other.Identity, inner: lock})
		case slices.Contains(lockOrderRules, lockOrderRule{lock.Rule, other.Rule}):
			r.violations = append(r.violations, lockOrderPair{outer: lock, inner: other.Identity})
		}
	}
	if held == nil {
		held = map[lockHold][]bool{}
		r.held[goroutine] = held
	}
	held[hold] = append(held[hold], production)
	if r.holders[hold] == nil {
		r.holders[hold] = map[string]bool{}
	}
	r.holders[hold][goroutine] = true
}

func lockCallers() ([3]string, bool) {
	var pcs [32]uintptr
	// Skip runtime.Callers, lockCallers, the observer, Identity.Acquired and the wrapper.
	n := runtime.Callers(5, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	frame, more := frames.Next()
	for more && strings.HasPrefix(frame.Function, "sync.") {
		frame, more = frames.Next()
	}
	production := frame.File != "" && !strings.HasSuffix(frame.File, "_test.go")
	var callers [3]string
	for i := 0; i < len(callers); {
		name, ok := strings.CutPrefix(frame.Function, agentPackagePath+".")
		if !ok {
			name, ok = strings.CutPrefix(frame.Function, agentPackagePath+"/internal/")
		}
		if ok {
			callers[i] = fmt.Sprintf("%s %s:%d", name, filepath.Base(frame.File), frame.Line)
			i++
		}
		if !more {
			break
		}
		frame, more = frames.Next()
	}
	return callers, production
}

func (r *lockRecorder) Released(lock *locktrace.Identity, mode locktrace.Access, locker sync.Locker) {
	goroutine, err := lockOrderGoroutineID()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen[lock] = locker
	if err != nil {
		r.faults = append(r.faults, err)
		return
	}
	hold := lockHold{lock, mode}
	holders := r.holders[hold]
	if len(holders) == 0 {
		// This hold predates observation. The mutex itself rejects unmatched unlocks.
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
	held[hold] = held[hold][:len(held[hold])-1]
	if len(held[hold]) == 0 {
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
		held:       map[string][]*locktrace.Identity{},
		seen:       maps.Clone(r.seen),
		acquired:   maps.Clone(r.acquired),
		observed:   maps.Clone(r.observed),
		ordered:    slices.Clone(r.ordered),
		violations: slices.Clone(r.violations),
		handoffs:   r.handoffs,
		faults:     slices.Clone(r.faults),
	}
	for goroutine, locks := range r.held {
		for hold, sites := range locks {
			for range sites {
				snap.held[goroutine] = append(snap.held[goroutine], hold.Identity)
			}
		}
	}
	return snap
}

// requireClean fails the test when the recorder could not attribute a lock,
// recorded a violation or a handoff, or any goroutine still holds a lock.
func (s lockRecorderSnapshot) requireClean(t *testing.T) {
	t.Helper()
	for _, err := range s.faults {
		t.Errorf("the recorder could not attribute a lock: %v", err)
	}
	for _, pair := range s.violations {
		t.Errorf("acquired outer lock %s %p while holding inner lock %s %p of the same tracer", pair.outer.Rule, pair.outer, pair.inner.Rule, pair.inner)
	}
	if s.handoffs != 0 {
		t.Errorf("recorded %d handoffs; later observations on a handed-off lock are unreliable", s.handoffs)
	}
	if len(s.held) != 0 {
		t.Errorf("%d goroutine(s) still hold a lock: %v", len(s.held), s.held)
	}
}

// heldTogether reports whether exactly one goroutine holds exactly the given
// locks, and no other, at the moment of the snapshot.
func (s lockRecorderSnapshot) heldTogether(want ...*locktrace.Mutex) bool {
	for _, held := range s.held {
		if len(held) != len(want) {
			continue
		}
		every := true
		for _, lock := range want {
			every = every && slices.Contains(held, &lock.Identity)
		}
		if every {
			return true
		}
	}
	return false
}

// heldLocks lists every lock held at the moment of the snapshot, once per hold.
func (s lockRecorderSnapshot) heldLocks() []*locktrace.Identity {
	var locks []*locktrace.Identity
	for _, held := range s.held {
		locks = append(locks, held...)
	}
	return locks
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
func newLockOrderManager() (*subagentManager, *locktrace.Tracer) {
	tracer := &locktrace.Tracer{}
	return newSubagentManager(tracer), tracer
}

// newObservedSession returns a session whose subagent manager reports to the
// session's own tracer, with rec installed on that tracer before the manager
// exists, so no lock built against the tracer is touched before the observer
// is in place. The session runs no goroutines of its own; the test drives its
// manager directly.
func newObservedSession(t *testing.T, rec *lockRecorder, id string) *Session {
	t.Helper()
	s := &Session{id: id, lockTracer: &locktrace.Tracer{}}
	rec.observe(t, s.lockTracer)
	s.subagents = newSubagentManager(s.lockTracer)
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

func (r *lockRecorder) requireAcquired(t *testing.T, names ...string) lockRecorderSnapshot {
	t.Helper()
	snap := r.snapshot()
	for _, name := range names {
		if snap.acquired[name] == 0 {
			t.Errorf("no acquisition of %s", name)
		}
	}
	return snap
}

func (s lockRecorderSnapshot) requireOrdered(t *testing.T, outer, inner *locktrace.Mutex) {
	t.Helper()
	if !slices.Contains(s.ordered, lockOrderPair{outer: &outer.Identity, inner: &inner.Identity}) {
		t.Errorf("did not observe %s %p under %s %p", inner.Rule, inner, outer.Rule, outer)
	}
}

func requireSessionLockNames(t *testing.T, s *Session) {
	t.Helper()
	for name, lock := range map[string]*locktrace.Identity{
		"Session.mu":                    &s.mu.Identity,
		"Session.readFilesMu":           &s.readFilesMu.Identity,
		"Session.responseSideEffectsMu": &s.responseSideEffectsMu.Identity,
		"Session.delegateDeliveryMu":    &s.delegateDeliveryMu.Identity,
		"Session.metaSaveMu":            &s.metaSaveMu.Identity,
		"Session.goalUpdateMu":          &s.goalUpdateMu.Identity,
		"Session.notesUpdateMu":         &s.notesUpdateMu.Identity,
		"Session.queueEventsMu":         &s.queueEventsMu.Identity,
		"Session.queuePersistMu":        &s.queuePersistMu.Identity,
		"Session.modelSwitchPublishMu":  &s.modelSwitchPublishMu.Identity,
		"Session.attentionMu":           &s.attentionMu.Identity,
		"executionAnnouncements.mu":     s.announcements.LockIdentity(),
		"Session.pendingJobNotifsMu":    &s.pendingJobNotifsMu.Identity,
	} {
		if lock.Rule != name || lock.Tracer != s.lockTracer {
			t.Errorf("%s: got %q on tracer %p, want session tracer %p", name, lock.Rule, lock.Tracer, s.lockTracer)
		}
	}
}

// Each vertex is one lock, even when several sessions give their locks the same name.
func lockOrderCycles(pairs []lockOrderPair) [][]*locktrace.Identity {
	graph := map[*locktrace.Identity][]*locktrace.Identity{}
	for _, pair := range pairs {
		if !slices.Contains(graph[pair.outer], pair.inner) {
			graph[pair.outer] = append(graph[pair.outer], pair.inner)
		}
	}
	var cycles [][]*locktrace.Identity
	var visit func([]*locktrace.Identity)
	visit = func(path []*locktrace.Identity) {
		for _, next := range graph[path[len(path)-1]] {
			if next == path[0] {
				cycles = append(cycles, append(slices.Clone(path), next))
			} else if !slices.Contains(path, next) {
				visit(append(path, next))
			}
		}
	}
	for _, pair := range pairs {
		visit([]*locktrace.Identity{pair.outer})
		// Every cycle through this start is accounted for, including its rotations.
		delete(graph, pair.outer)
	}
	return cycles
}

func TestLockOrderCycles(t *testing.T) {
	t.Parallel()
	var a, b, c, d locktrace.Identity
	pairs := []lockOrderPair{{&a, &b}, {&b, &a}, {&b, &c}, {&c, &a}, {&c, &d}}
	want := [][]*locktrace.Identity{{&a, &b, &a}, {&a, &b, &c, &a}}
	if got := lockOrderCycles(pairs); !slices.EqualFunc(got, want, slices.Equal[[]*locktrace.Identity]) {
		t.Errorf("cycles: got %v, want %v", got, want)
	}
	child := &locktrace.Identity{Rule: "Session.attentionMu"}
	root := &locktrace.Identity{Rule: child.Rule}
	pairs = []lockOrderPair{{child, root}}
	if got := lockOrderCycles(pairs); len(got) != 0 {
		t.Errorf("descendant to root alone forms a cycle: %v", got)
	}
	pairs = append(pairs, lockOrderPair{root, child})
	if got := lockOrderCycles(pairs); len(got) != 1 || !slices.Equal(got[0], []*locktrace.Identity{child, root, child}) {
		t.Errorf("opposite orders must close one two-lock cycle: %v", got)
	}
}

func TestLockOrderRuleCycles(t *testing.T) {
	t.Parallel()
	// Share one vertex per name so paths can span independent session trees.
	vertices := map[string]*locktrace.Identity{}
	vertex := func(name string) *locktrace.Identity {
		if vertices[name] == nil {
			vertices[name] = &locktrace.Identity{Rule: name}
		}
		return vertices[name]
	}
	var pairs []lockOrderPair
	for _, rule := range lockOrderRules {
		if rule.outer != rule.inner {
			pairs = append(pairs, lockOrderPair{vertex(rule.outer), vertex(rule.inner)})
		}
	}
	for _, cycle := range lockOrderCycles(pairs) {
		var path []string
		for _, lock := range cycle {
			path = append(path, lock.Rule)
		}
		t.Errorf("rule cycle: %s", strings.Join(path, " -> "))
	}
}

func (s lockRecorderSnapshot) productionWitnesses() map[lockOrderRule]bool {
	witnesses := map[lockOrderRule]bool{}
	for edge := range s.observed {
		if edge.production {
			witnesses[lockOrderRule{edge.outer.Rule, edge.inner.Rule}] = true
		}
	}
	return witnesses
}

func TestLockOrderProductionWitness(t *testing.T) {
	t.Parallel()
	s, _ := newPickSession(t)
	rec := newLockRecorder().observe(t, s.lockTracer)
	rule := lockOrderRule{"Session.attentionMu", "Session.mu"}
	s.attentionMu.Lock()
	s.currentProfile()
	s.mu.RLock()
	snap := rec.snapshot()
	s.mu.RUnlock()
	s.attentionMu.Unlock()
	if !slices.Contains(snap.ordered, lockOrderPair{&s.attentionMu.Identity, &s.mu.Identity}) {
		t.Fatal("the fixture did not exercise the ordered pair")
	}
	if snap.productionWitnesses()[rule] {
		t.Errorf("test-held %s witnessed %s", rule.outer, rule.inner)
	}
	if err := s.withResponseSideEffects(t.Context(), func() {
		s.attentionMu.Lock()
		snap = rec.snapshot()
		s.attentionMu.Unlock()
	}); err != nil {
		t.Fatal(err)
	}
	snap.requireOrdered(t, &s.responseSideEffectsMu, &s.attentionMu)
	if snap.productionWitnesses()[lockOrderRule{"Session.responseSideEffectsMu", "Session.attentionMu"}] {
		t.Error("test acquisition under a production hold counted as a witness")
	}
	if appended, err := s.appendDelegateNotificationDurably("delegate:report", "done"); err != nil || !appended {
		t.Fatalf("delegate notification: appended=%t, err=%v", appended, err)
	}
	if !rec.snapshot().productionWitnesses()[rule] {
		t.Errorf("delegate notification did not witness %s -> %s", rule.outer, rule.inner)
	}
}

func TestLockOrderConditionWaitWitness(t *testing.T) {
	t.Parallel()
	s := &Session{lockTracer: &locktrace.Tracer{}}
	s.nameLocks()
	s.deferSessionStartHooks(plugin.SessionStartKindResume)
	if _, ok := s.beginPendingSessionStartHooksForRestoreSideEffects(); !ok {
		t.Fatal("restore did not start")
	}
	rec := newLockRecorder().observe(t, s.lockTracer)
	rule := lockOrderRule{"Session.mu", "executionAnnouncements.mu"}
	signal := func() {
		go func() {
			s.mu.Lock()
			s.pendingSessionStartCond.Signal()
			s.mu.Unlock()
		}()
	}
	s.mu.Lock()
	signal()
	s.pendingSessionStartCond.Wait()
	s.announcements.AdvanceReadable()
	s.mu.Unlock()
	snap := rec.snapshot()
	if !slices.Contains(snap.ordered, lockOrderPair{&s.mu.Identity, s.announcements.LockIdentity()}) {
		t.Fatal("test wait did not exercise the ordered pair")
	}
	if snap.productionWitnesses()[rule] {
		t.Error("test condition wait counted as a production witness")
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s.pendingSessionStartWaitEntered = func() {
		// Only the second trip through the loop holds the lock reacquired by Wait.
		s.pendingSessionStartWaitEntered = func() {
			s.announcements.AdvanceReadable()
			cancel()
		}
		signal()
	}
	s.pendingSessionStartForUserTurn(ctx)
	if !rec.snapshot().productionWitnesses()[rule] {
		t.Error("production condition wait did not witness the ordered pair")
	}
}

func TestLockOrderScenarios(t *testing.T) {
	t.Parallel()
	scenarios := []struct {
		name string
		run  func(*testing.T, *lockRecorder)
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
	witnesses := make([]map[lockOrderRule]bool, len(scenarios))
	for i, scenario := range scenarios {
		t.Run(scenario.name, func(t *testing.T) {
			t.Parallel()
			rec := newLockRecorder()
			// Fixture cleanups run first, so Close joins session senders before the snapshot.
			t.Cleanup(func() {
				snap := rec.checkScenario(t, scenario.name)
				witnesses[i] = snap.productionWitnesses()
				if scenario.name == "QueuePop" && !witnesses[i][lockOrderRule{"Session.responseSideEffectsMu", "Session.mu"}] {
					t.Error("QueuePop did not observe closeTerminal acquiring Session.mu under Session.responseSideEffectsMu")
				}
			})
			scenario.run(t, rec)
		})
	}
	t.Cleanup(func() {
		all := map[lockOrderRule]bool{}
		for _, seen := range witnesses {
			if seen == nil {
				return // A filtered run cannot prove coverage of the whole table.
			}
			maps.Copy(all, seen)
		}
		for rule := range all {
			t.Logf("EDGE %s -> %s", rule.outer, rule.inner)
		}
		for _, rule := range lockOrderRules {
			if !all[rule] {
				t.Errorf("no scenario witnesses %s -> %s", rule.outer, rule.inner)
			}
		}
	})
}

func (s lockRecorderSnapshot) locksFree() (bool, string) {
	if len(s.held) != 0 {
		return false, fmt.Sprint(s.held)
	}
	for id, locker := range s.seen {
		probe, ok := locker.(interface{ TryLock() bool })
		if !ok || !probe.TryLock() {
			return false, fmt.Sprintf("%s %p", id.Rule, id)
		}
		locker.Unlock()
	}
	return true, ""
}

func (r *lockRecorder) checkScenario(t *testing.T, name string) lockRecorderSnapshot {
	t.Helper()
	var snap lockRecorderSnapshot
	// Close does not join the shell finalizer, so its last hold can follow this snapshot.
	testwait.UntilSeen(t, "all scenario locks to be released", func() (bool, string) {
		before := r.snapshot()
		if free, held := before.locksFree(); !free {
			return false, held
		}
		snap = r.snapshot()
		return len(snap.held) == 0 && len(snap.seen) == len(before.seen), fmt.Sprint(snap.held)
	})
	snap.requireClean(t)
	var pairs []lockOrderPair
	for edge := range snap.observed {
		pair := lockOrderPair{edge.outer.Identity, edge.inner.Identity}
		pairs = append(pairs, pair)
		if !slices.Contains(snap.ordered, pair) {
			t.Errorf("undeclared pair %s(%s) -> %s(%s): %v", edge.outer.Rule, edge.outer.mode, edge.inner.Rule, edge.inner.mode, edge.frames)
		}
	}
	cycles := lockOrderCycles(pairs)
	t.Logf("%s cycles: %d", name, len(cycles))
	for _, cycle := range cycles {
		var path []string
		for _, lock := range cycle {
			path = append(path, fmt.Sprintf("%s %p", lock.Rule, lock))
		}
		t.Errorf("lock cycle: %s", strings.Join(path, " -> "))
	}
	return snap
}

func observeAttention(t *testing.T, rec *lockRecorder) {
	s, _ := newPickSession(t)
	rec.observe(t, s.lockTracer)
	if appended, err := s.appendDelegateNotificationDurably("delegate:report", "done"); err != nil || !appended {
		t.Fatalf("delegate notification: appended=%t, err=%v", appended, err)
	}
	rec.requireAcquired(t, "Session.attentionMu", "Session.mu")
}

func observeNotesGoal(t *testing.T, rec *lockRecorder) {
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
	rec.observe(t, s.lockTracer)
	if _, err := s.ProcessInput(t.Context(), "go", nil); err != nil {
		t.Fatal(err)
	}
	rec.requireAcquired(t, "Session.notesUpdateMu", "Session.goalUpdateMu", "Session.metaSaveMu", "Session.mu")
}

func observeModelSwitch(t *testing.T, rec *lockRecorder) {
	s, _ := newPickSession(t)
	rec.observe(t, s.lockTracer)
	pickModel(t, s, "anthropic", "claude-opus-4-6")
	rec.requireAcquired(t, "Session.modelSwitchPublishMu", "Session.mu")
}

func observeQueuePop(t *testing.T, rec *lockRecorder) {
	s := newQueuePersistTestSession(t, t.TempDir())
	t.Cleanup(s.Close)
	if err := s.Steer("nudge"); err != nil {
		t.Fatal(err)
	}
	rec.observe(t, s.lockTracer)
	if msg, ok := s.popSteeringHead(); !ok || msg.ClientMutationID != "" {
		t.Fatalf("queue pop: ok=%t, mutation ID=%q", ok, msg.ClientMutationID)
	}
	rec.requireAcquired(t, "Session.queueEventsMu", "Session.queuePersistMu", "Session.mu")
}

func observeFold(t *testing.T, rec *lockRecorder) {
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
	rec.observe(t, s.lockTracer)
	if err := s.Compact(t.Context()); err != nil {
		t.Fatal(err)
	}
	rec.requireAcquired(t, "Session.attentionMu", "Session.mu", "Session.readFilesMu")
	if read("c3") {
		t.Fatal("a repeat survived the fold")
	}
}

func observeFrontier(t *testing.T, rec *lockRecorder) {
	s := newSession(t)
	rec.observe(t, s.lockTracer)
	s.LatestExecutionFrontier()
	rec.requireAcquired(t, "Session.mu", "executionAnnouncements.mu")
}

func observeDelegateDrive(t *testing.T, rec *lockRecorder) {
	f := newOwnTimerFixture(t)
	f.root.SetNotifyFunc(nil)
	d := f.rest(t, "")
	sub := f.root.subagents.get(d.ChildSessionID)
	settled := f.adapter.requestCount()
	rec.observe(t, f.root.lockTracer)
	enqueueCompletedJobNotification(t, sub.sess, "job_drive")
	if !f.root.driveSubagentNotificationTurn(sub) {
		t.Fatal("the notification turn did not start")
	}
	testwait.Until(t, "the notification turn to call the model", func() bool { return f.adapter.requestCount() > settled })
	f.awaitRest(t, d)
	rec.requireAcquired(t, "subagent.mu", "Session.mu")
}

func observeSessionClose(t *testing.T, rec *lockRecorder) {
	root := newOwnTimerFixture(t).root
	requireSessionLockNames(t, root)
	rec.observe(t, root.lockTracer)
	root.Close()
	snap := rec.requireAcquired(t, "jobManager.mu", "jobManager.watchNotifyMu", "delegateTreeController.mu", "Session.responseSideEffectsMu", "Session.delegateDeliveryMu", "Session.mu")
	snap.requireOrdered(t, &root.jobManager.watchNotifyMu, &root.jobManager.mu)
}

func observeRootJobWatch(t *testing.T, rec *lockRecorder) {
	root := newOwnTimerFixture(t).root
	root.SetNotifyFunc(nil)
	rec.observe(t, root.lockTracer)
	finish := startWatchedShell(t, root, root)
	finish()
	requireWatchDelivered(t, root)
	rec.requireAcquired(t, "jobManager.mu", "jobManager.watchNotifyMu", "Session.pendingJobNotifsMu")
}

func observeChildJobWatch(t *testing.T, rec *lockRecorder) {
	fixture := newOwnTimerFixture(t)
	root := fixture.root
	// DrainJobTree owns the root wake instead of the fixture's serve loop.
	root.SetNotifyFunc(nil)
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
	snap := rec.requireAcquired(t, "jobManager.mu", "jobManager.watchNotifyMu", "Session.pendingJobNotifsMu", "delegateTreeController.mu")
	snap.requireOrdered(t, &root.delegateController.mu, &child.jobManager.mu)
	snap.requireOrdered(t, &child.jobManager.watchNotifyMu, &root.pendingJobNotifsMu)
}

// startWatchedShell keeps the job live until the root holds its watch. The
// returned function waits for that watch's notice, not just the shell's exit.
func startWatchedShell(t *testing.T, root, owner *Session) func() {
	t.Helper()
	env := newHeldJobEnvironment(t.TempDir())
	t.Cleanup(env.releaseJob)
	jm := owner.jobManager
	job := runShell(t.Context(), jm, env, shelltool.Request{Command: "watched shell", Background: true})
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
	watch := out.(tooldefs.StateResult).State.(watch.ToolResult)
	if !watch.Watching || watch.Source != job.JobID || watch.WatchID == "" {
		t.Fatalf("watch for %s: %+v", job.JobID, watch)
	}
	return func() {
		t.Helper()
		releaseHeldJobs(t, env, owner)
		testwait.Until(t, "the root to receive the watch", func() bool {
			return slices.ContainsFunc(queuedJobNotifications(t, root), func(n delivery.JobNotification) bool {
				return n.IsWatch() && n.JobID == job.JobID && n.OriginWatchID == watch.WatchID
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

func (r *lockRecorder) checkRetirement(t *testing.T, root *Session, sub *subagent) lockRecorderSnapshot {
	t.Helper()
	before := r.snapshot().acquired
	root.retirementDelegateBlockers()
	snap := r.snapshot()
	manager, child := &root.subagents.mu.Identity, &sub.mu.Identity
	for _, name := range []string{manager.Rule, child.Rule} {
		if snap.acquired[name] == before[name] {
			t.Errorf("retirement did not acquire %s", name)
		}
	}
	for edge := range snap.observed {
		outer, inner := edge.outer.Identity, edge.inner.Identity
		if (outer == manager && inner == child) || (outer == child && inner == manager) {
			t.Errorf("undeclared retirement pair %s -> %s: %v", outer.Rule, inner.Rule, edge.frames)
		}
	}
	return snap
}

// A send to a cold delegate restores it through delegateRuntime.restoreIdle,
// which names the child's lock from the session's manager, and admits it
// through admitReconstructed.
func observeRestoredChild(t *testing.T, rec *lockRecorder) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	t.Cleanup(root.Close)
	requireSessionLockNames(t, root)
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
	for name, lock := range map[string]*locktrace.Mutex{
		"jobManager.mu":            &sub.sess.jobManager.mu,
		"jobManager.watchNotifyMu": &sub.sess.jobManager.watchNotifyMu,
	} {
		if lock.Tracer != root.lockTracer || lock.Rule != name {
			t.Errorf("cold-restored %s: got %q on tracer %p, want root tracer %p", name, lock.Rule, lock.Tracer, root.lockTracer)
		}
	}

	snap := rec.checkRetirement(t, root, sub)
	snap.requireOrdered(t, &root.subagents.mu, &root.delegateController.mu)
	root.Close()
	rec.requireAcquired(t, "delegateTreeController.mu", "jobManager.mu", "Session.pendingJobNotifsMu", "jobManager.watchNotifyMu")
}

// createDelegate builds the child through prepareDelegateRun, which names
// the child's lock from the session's manager.
func observeSpawnedChild(t *testing.T, rec *lockRecorder) {
	fixture := newOwnTimerFixture(t)
	fixture.root.SetNotifyFunc(nil)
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
	rec.checkRetirement(t, fixture.root, sub)
	rec.requireAcquired(t, "delegateTreeController.mu", "jobManager.mu", "Session.pendingJobNotifsMu")
}

func TestLockOrderInversions(t *testing.T) {
	t.Parallel()
	for _, rule := range lockOrderRules {
		t.Run(rule.outer+"/"+rule.inner, func(t *testing.T) {
			tracer := &locktrace.Tracer{}
			outer := &locktrace.Mutex{Rule: rule.outer, Tracer: tracer}
			inner := &locktrace.Mutex{Rule: rule.inner, Tracer: tracer}
			if rule.outer != rule.inner {
				requireInversionReported(t, outer, inner)
				return
			}
			rec := newLockRecorder().observe(t, tracer)
			nest := func(first, second *locktrace.Mutex) {
				first.Lock()
				defer first.Unlock()
				second.Lock()
				defer second.Unlock()
			}
			nest(inner, outer)
			nest(outer, inner)
			snap := rec.snapshot()
			snap.requireClean(t)
			snap.requireOrdered(t, inner, outer)
			snap.requireOrdered(t, outer, inner)
		})
	}
}

func requireInversionReported(t *testing.T, outer, inner *locktrace.Mutex) {
	t.Helper()
	rec := newLockRecorder().observe(t, outer.Tracer)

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
			t.Fatalf("recorded %d violations for %s under %s, want 1", len(atBarrier.violations), outer.Rule, inner.Rule)
		}
		if got := atBarrier.violations[0]; got.outer != &outer.Identity || got.inner != &inner.Identity {
			t.Errorf("violation names outer %p inner %p, want %s %p and %s %p", got.outer, got.inner, outer.Rule, outer, inner.Rule, inner)
		}
		if held := atBarrier.heldLocks(); !slices.Equal(held, []*locktrace.Identity{&inner.Identity}) {
			t.Errorf("at the barrier the goroutine holds %v, want only %s", held, inner.Rule)
		}
	}
	barrier.releaseAndWait()

	after := rec.snapshot()
	if after.handoffs != 0 || len(after.faults) != 0 || len(after.held) != 0 {
		t.Errorf("after the goroutine exited the recorder holds %d handoffs, %d faults and %d held sets, want none", after.handoffs, len(after.faults), len(after.held))
	}
}

// TestLockOrderRecorderKeepsGoroutinesSeparate runs two goroutines on one
// recorder: one holds a child's lock across the barrier, the other takes and
// releases the manager mutex. The recorder attributes each acquisition to its
// own goroutine and reports nothing.
func TestLockOrderRecorderKeepsGoroutinesSeparate(t *testing.T) {
	t.Parallel()
	m, tracer := newLockOrderManager()
	child := newNamedChild(m, "child")
	rec := newLockRecorder().observe(t, tracer)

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
	childJobs := jobManager{runs: job.NewRegistry()}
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
	if snap.acquired["subagentManager.mu"] != 1 || snap.acquired["jobManager.mu"] != 2 || snap.acquired["job.Registry.mu"] != 2 {
		t.Errorf("acquisitions = %v, want one parent and two child manager and registry acquisitions", snap.acquired)
	}
	// The observation key carries the caller frames, so one lock pair observed
	// from two call sites counts as two paths; compare by pair instead.
	want := map[lockOrderRule]int{
		{outer: "subagentManager.mu", inner: "jobManager.mu"}:   1,
		{outer: "subagentManager.mu", inner: "job.Registry.mu"}: 1,
		{outer: "jobManager.mu", inner: "job.Registry.mu"}:      2,
	}
	got := map[lockOrderRule]int{}
	for edge, n := range snap.observed {
		got[lockOrderRule{outer: edge.outer.Rule, inner: edge.inner.Rule}] += n
		if !strings.HasPrefix(edge.frames[0], "(*jobManager).runningOwnedShellJobs") && !strings.HasPrefix(edge.frames[1], "(*jobManager).runningOwnedShellJobs") ||
			!strings.HasPrefix(edge.frames[2], t.Name()) {
			t.Errorf("observed %v from %v, want the job sample through the test", edge, edge.frames)
		}
	}
	if !maps.Equal(got, want) {
		t.Errorf("observed nesting = %v, want %v", got, want)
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
		}
		if len(atBarrier.observed) != len(sessions) {
			t.Errorf("observed %d nesting paths, want one per session", len(atBarrier.observed))
		}
	}
	barrier.releaseAndWait()
	before := rec.snapshot()
	before.requireClean(t)

	barrier = newJoinBarrier(t, 1)
	barrier.spawn(func() {
		children[0].mu.Lock() //nolint:gocritic // the child mutex is released by the barrier after the rendezvous, not in this scope
		sessions[1].subagents.mu.Lock()
		defer sessions[1].subagents.mu.Unlock()
	}, children[0].mu.Unlock)
	barrier.waitArrived()
	barrier.releaseAndWait()
	after := rec.snapshot()
	after.requireClean(t)
	if !maps.Equal(before.observed, after.observed) {
		t.Errorf("observed nesting across unrelated tracers: before %v, after %v", before.observed, after.observed)
	}
}

// TestLockOrderTwoChildrenOneManager has two goroutines each take the manager
// mutex, lock a different child, and release the manager mutex before the
// barrier. At the barrier two distinct goroutines hold one child lock each.
func TestLockOrderTwoChildrenOneManager(t *testing.T) {
	t.Parallel()
	m, tracer := newLockOrderManager()
	children := []*subagent{newNamedChild(m, "first"), newNamedChild(m, "second")}
	rec := newLockRecorder().observe(t, tracer)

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
		want := []*locktrace.Identity{&children[0].mu.Identity, &children[1].mu.Identity}
		held := atBarrier.heldLocks()
		if len(held) != len(want) || !slices.Contains(held, want[0]) || !slices.Contains(held, want[1]) {
			t.Errorf("at the barrier the goroutines hold %v, want one goroutine on each of %v", held, want)
		}
		if len(atBarrier.observed) != len(children) {
			t.Errorf("recorder observed %d child locks taken under the manager mutex, want %d", len(atBarrier.observed), len(children))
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
	m, tracer := newLockOrderManager()
	child := newNamedChild(m, "child")
	rec := newLockRecorder().observe(t, tracer)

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
	if len(snap.violations) != 0 || len(snap.held) != 0 {
		t.Errorf("handoff recorded %d violations and %d goroutines still holding a lock, want none", len(snap.violations), len(snap.held))
	}
}

func TestLockOrderReleaseOfHoldBeforeObservation(t *testing.T) {
	t.Parallel()
	tracer := &locktrace.Tracer{}
	lock := &locktrace.Mutex{Rule: "executionAnnouncements.mu", Tracer: tracer}
	lock.Lock()
	rec := newLockRecorder().observe(t, tracer)
	lock.Unlock()
	snap := rec.snapshot()
	snap.requireClean(t)
	if snap.goroutines != 0 || snap.acquired[lock.Rule] != 0 {
		t.Errorf("recorded an acquisition before observation: %+v", snap)
	}
}

func TestLockOrderProbeFindsReaderBeforeObservation(t *testing.T) {
	t.Parallel()
	lock := tracedRWMutex{Rule: "shared", Tracer: &locktrace.Tracer{}}
	barrier := newJoinBarrier(t, 1)
	barrier.spawn(lock.RLock, lock.RUnlock)
	barrier.waitArrived()
	rec := newLockRecorder().observe(t, lock.Tracer)
	lock.RLock()
	rec.requireAcquired(t, lock.Rule)
	lock.RUnlock()
	snap := rec.snapshot()
	snap.requireClean(t)
	if free, _ := snap.locksFree(); free {
		t.Error("probe missed a reader that predates observation")
	}
	barrier.releaseAndWait()
	if free, held := rec.snapshot().locksFree(); !free {
		t.Errorf("probe after reader release: %s still held", held)
	}
	snap = rec.snapshot()
	snap.requireClean(t)
	if got := snap.acquired[lock.Rule]; got != 2 {
		t.Errorf("recorded %d acquisitions, want one read and one successful write probe", got)
	}
}

// TestLockOrderTryLockReportsOnlySuccess holds the manager mutex on one
// goroutine and calls TryLock on the test goroutine. The failed attempt
// reports nothing; the successful one, after the holder releases, reports an
// acquire and its release.
func TestLockOrderTryLockReportsOnlySuccess(t *testing.T) {
	t.Parallel()
	m, tracer := newLockOrderManager()
	rec := newLockRecorder().observe(t, tracer)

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
	if len(snap.ordered) != 0 || snap.handoffs != 0 || len(snap.faults) != 0 {
		t.Errorf("the failed TryLock reported something: %d ordered, %d handoffs, %d faults", len(snap.ordered), snap.handoffs, len(snap.faults))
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
	lock := tracedRWMutex{Rule: "shared", Tracer: &locktrace.Tracer{}}
	rec := newLockRecorder().observe(t, lock.Tracer)
	barrier := newJoinBarrier(t, 2)
	for range 2 {
		barrier.spawn(lock.RLock, lock.RUnlock)
	}
	barrier.waitArrived()
	if lock.TryLock() {
		t.Fatal("writer acquired a lock held by readers")
	}
	snap := rec.snapshot()
	if len(snap.held) != 2 || !slices.Equal(snap.heldLocks(), []*locktrace.Identity{&lock.Identity, &lock.Identity}) {
		t.Errorf("recorded %d holders, want both readers: %v", len(snap.held), snap.held)
	}
	if got := snap.acquired[lock.Rule]; got != 2 {
		t.Errorf("recorded %d acquisitions, want only the reads", got)
	}
	barrier.releaseAndWait()
	if !lock.TryLock() {
		t.Fatal("writer failed to acquire a free lock")
	}
	lock.Unlock()
	snap = rec.snapshot()
	snap.requireClean(t)
	if got := snap.acquired[lock.Rule]; got != 3 {
		t.Errorf("recorded %d acquisitions, want two reads and a write", got)
	}
}

func TestLockOrderReadUnderWrite(t *testing.T) {
	t.Parallel()
	s := &Session{lockTracer: &locktrace.Tracer{}}
	s.nameLocks()
	rec := newLockRecorder().observe(t, s.lockTracer)
	s.attentionMu.Lock()
	s.mu.RLock()
	snap := rec.snapshot()
	s.mu.RUnlock()
	s.attentionMu.Unlock()
	rec.snapshot().requireClean(t)
	if len(snap.observed) != 1 || len(snap.ordered) != 1 {
		t.Fatalf("recorded %d paths and %d ordered pairs, want one each", len(snap.observed), len(snap.ordered))
	}
	for edge, n := range snap.observed {
		if n != 1 || edge.outer != (lockHold{&s.attentionMu.Identity, locktrace.Write}) || edge.inner != (lockHold{&s.mu.Identity, locktrace.Read}) {
			t.Errorf("recorded %d occurrences of %v -> %v, want one write -> read", n, edge.outer, edge.inner)
		}
	}
	s.mu.RLock()
	s.attentionMu.Lock()
	got := rec.snapshot().violations
	s.attentionMu.Unlock()
	s.mu.RUnlock()
	if !slices.Equal(got, []lockOrderPair{{&s.attentionMu.Identity, &s.mu.Identity}}) {
		t.Errorf("inversion under a read hold: %v", got)
	}
}

func TestLockOrderRepeatedRead(t *testing.T) {
	t.Parallel()
	lock := tracedRWMutex{Rule: "shared", Tracer: &locktrace.Tracer{}}
	other := tracedRWMutex{Rule: "other", Tracer: lock.Tracer}
	rec := newLockRecorder().observe(t, lock.Tracer)
	// No writer competes with the second read.
	other.Lock()
	lock.RLock()
	lock.RLock()
	if held := rec.snapshot().heldLocks(); len(held) != 3 {
		t.Errorf("held %v, want the write and both reads", held)
	}
	lock.RUnlock()
	other.Unlock()
	if got := rec.snapshot().heldLocks(); !slices.Equal(got, []*locktrace.Identity{&lock.Identity}) {
		t.Errorf("after one read release, held %v, want the first read", got)
	}
	lock.RUnlock()
	snap := rec.snapshot()
	snap.requireClean(t)
	if len(snap.observed) != 2 || snap.acquired[lock.Rule] != 2 {
		t.Errorf("want both reads and two distinct-lock paths: %v, %v", snap.acquired, snap.observed)
	}
}

func TestLockOrderReadHandoff(t *testing.T) {
	t.Parallel()
	lock := tracedRWMutex{Rule: "shared", Tracer: &locktrace.Tracer{}}
	rec := newLockRecorder().observe(t, lock.Tracer)
	barrier := newJoinBarrier(t, 1)
	barrier.spawn(lock.RLock, nil)
	barrier.waitArrived()
	lock.RUnlock()
	barrier.releaseAndWait()
	snap := rec.snapshot()
	if snap.handoffs != 1 || len(snap.held) != 0 || len(snap.faults) != 0 {
		t.Errorf("read handoff: %+v", snap)
	}
}

func BenchmarkLockOrder(b *testing.B) {
	b.Run("sync.RWMutex", func(b *testing.B) {
		b.ReportAllocs()
		var lock sync.RWMutex
		var count int
		for b.Loop() {
			lock.Lock()
			count++
			lock.Unlock()
		}
		if count != b.N {
			b.Fatalf("guarded %d increments, want %d", count, b.N)
		}
	})
	b.Run("tracedRWMutex", func(b *testing.B) {
		b.ReportAllocs()
		var lock tracedRWMutex
		lock.Name("Session.mu", &locktrace.Tracer{})
		var count int
		for b.Loop() {
			lock.Lock()
			count++
			lock.Unlock()
		}
		if count != b.N {
			b.Fatalf("guarded %d increments, want %d", count, b.N)
		}
	})
}
