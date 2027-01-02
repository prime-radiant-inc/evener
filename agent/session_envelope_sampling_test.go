package agent

import (
	"reflect"
	"runtime"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/locktrace"
	"primeradiant.com/evener/agent/internal/mcp"
	"primeradiant.com/evener/agent/internal/memoryview"
	"primeradiant.com/evener/agent/internal/notes"
	"primeradiant.com/evener/agent/internal/supervision/children"
)

// These tests enforce the rule stated on EnvelopeSampling
// (session_envelope_sampling.go): a sample the daemon's authoritative event
// consumer takes runs on the drain goroutine, so it may block only on Session.mu
// and the execution-frontier leaf, whose listener never takes Session.mu.
//
// Session.mu is exempt because the emit path re-acquires it, which makes
// "held across an emit" a self-deadlock rather than a convention
// (session_emit_lock_guard_test.go). Apart from the frontier leaf, every mutex here is treated as
// forbidden whether or not it is held across an emit TODAY — four of them are
// (responseSideEffectsMu, queueEventsMu, queuePersistMu, subagent.mu), and for
// the rest nothing would announce it if a future emit moved inside their
// critical section. A sampler that takes one is one refactor away from wedging
// the daemon, and the refactor would be in a different file from the sampler.
//
// Boundary, stated rather than implied: these tests classify sync.Mutex and
// sync.RWMutex fields. A sync.Once whose body emitted would be the same hazard
// through a different primitive (taskStoreOnce and goalStoreOnce are both
// reachable from a sampler); the cb1k audit verified neither body emits, and
// there is no way to park inside a Once from outside it, so that half is
// carried by that audit rather than by this file.

// samplerBudget bounds one sampling call. A healthy sample reads memory, or at
// worst one small file, so this is a wedge detector with four orders of
// magnitude of headroom rather than a latency assertion. It bounds how long a
// FAILING run holds a goroutine; it never decides whether a value was produced.
const samplerBudget = 10 * time.Second

// envelopeSamplingLock is one lock an envelope sample must not block on, with a
// way to hold it. owner/field name the struct field so the classification test
// can prove the table still covers every mutex those structs declare.
type envelopeSamplingLock struct {
	owner string
	field string
	hold  func(*Session) (release func())
}

func (l envelopeSamplingLock) String() string { return l.owner + "." + l.field }

// envelopeSamplingForbiddenLocks is every agent mutex an envelope sample must
// never block on. eventStream.mu is held as a READER because that is what the emit
// path holds at the blocking send; a sampler taking it for reading is harmless,
// one taking it for writing wedges exactly like the rest.
var envelopeSamplingForbiddenLocks = []envelopeSamplingLock{
	{owner: "Session", field: "childCommittedSendMu", hold: func(s *Session) func() {
		s.childCommittedSendMu.Lock()
		return s.childCommittedSendMu.Unlock
	}},
	{owner: "closeDeadline", field: "budgetMu", hold: func(s *Session) func() {
		s.shutdown.budgetMu.Lock()
		return s.shutdown.budgetMu.Unlock
	}},
	{owner: "eventStream", field: "mu", hold: func(s *Session) func() {
		s.stream.mu.RLock()
		return s.stream.mu.RUnlock
	}},
	{owner: "goalRuntime", field: "mu", hold: func(s *Session) func() {
		return s.goal.HoldLock()
	}},
	{owner: "notesRuntime", field: "mu", hold: func(s *Session) func() {
		return s.notes.HoldLock()
	}},
	{owner: "Session", field: "metaSaveMu", hold: func(s *Session) func() {
		s.metaSaveMu.Lock()
		return s.metaSaveMu.Unlock
	}},
	{owner: "memoryRuntime", field: "mu", hold: func(s *Session) func() {
		return s.memory.HoldLock()
	}},
	{owner: "Session", field: "modelSwitchPublishMu", hold: func(s *Session) func() {
		s.modelSwitchPublishMu.Lock()
		return s.modelSwitchPublishMu.Unlock
	}},
	{owner: "Session", field: "responseSideEffectsMu", hold: func(s *Session) func() {
		s.responseSideEffectsMu.Lock()
		return s.responseSideEffectsMu.Unlock
	}},
	{owner: "admissionRuntime", field: "queueEventsMu", hold: func(s *Session) func() {
		return s.admission.HoldQueueEventsLock()
	}},
	{owner: "admissionRuntime", field: "queuePersistMu", hold: func(s *Session) func() {
		return s.admission.HoldQueuePersistLock()
	}},
	{owner: "Session", field: "clientMutationsInitMu", hold: func(s *Session) func() {
		s.clientMutationsInitMu.Lock()
		return s.clientMutationsInitMu.Unlock
	}},
	{owner: "Session", field: "uploadsInitMu", hold: func(s *Session) func() {
		s.uploadsInitMu.Lock()
		return s.uploadsInitMu.Unlock
	}},
	{owner: "Session", field: "pendingJobNotifsMu", hold: func(s *Session) func() {
		s.pendingJobNotifsMu.Lock()
		return s.pendingJobNotifsMu.Unlock
	}},
	{owner: "Session", field: "readFilesMu", hold: func(s *Session) func() {
		s.readFilesMu.Lock()
		return s.readFilesMu.Unlock
	}},
	{owner: "Session", field: "attentionMu", hold: func(s *Session) func() {
		s.attentionMu.Lock()
		return s.attentionMu.Unlock
	}},
	{owner: "Session", field: "delegateDeliveryMu", hold: func(s *Session) func() {
		s.delegateDeliveryMu.Lock()
		return s.delegateDeliveryMu.Unlock
	}},
	{owner: "Session", field: "turnNameRetryMu", hold: func(s *Session) func() {
		s.turnNameRetryMu.Lock()
		return s.turnNameRetryMu.Unlock
	}},
	{owner: "Session", field: "releaseRetryMu", hold: func(s *Session) func() {
		s.releaseRetryMu.Lock()
		return s.releaseRetryMu.Unlock
	}},
	{owner: "Session", field: "delegateAttentionWarnMu", hold: func(s *Session) func() {
		s.delegateAttentionWarnMu.Lock()
		return s.delegateAttentionWarnMu.Unlock
	}},
	{owner: "Session", field: "externalSessionStartMu", hold: func(s *Session) func() {
		s.externalSessionStartMu.Lock()
		return s.externalSessionStartMu.Unlock
	}},
	{owner: "Session", field: "outputReductionMu", hold: func(s *Session) func() {
		s.outputReductionMu.Lock()
		return s.outputReductionMu.Unlock
	}},
	{owner: "children.Drain", field: "Mutex", hold: func(s *Session) func() {
		s.delegateDrain.Lock()
		return s.delegateDrain.Unlock
	}},
	{owner: "Session", field: "laneEvidenceMu", hold: func(s *Session) func() {
		s.laneEvidenceMu.Lock()
		return s.laneEvidenceMu.Unlock
	}},
	{owner: "subagent", field: "mu", hold: func(s *Session) func() {
		sub := &subagent{id: "envelope-sampling-probe", done: make(chan struct{})}
		s.subagents.track(sub)
		sub.mu.Lock()
		return func() {
			sub.mu.Unlock()
			s.subagents.mu.Lock()
			s.subagents.children.Remove(sub.id)
			s.subagents.mu.Unlock()
		}
	}},
}

// envelopeSamplingPermittedLocks are the locks a sample MAY block on, each with
// the reason it is safe. Nothing belongs here without a structural argument;
// "no emit is inside it today" is not one.
var envelopeSamplingPermittedLocks = map[string]string{
	"Session.mu": "the emit path re-acquires it (emit -> activeCausalProvenance), " +
		"so holding it across an emit self-deadlocks on the first execution; its read " +
		"lock is a leaf that never emits (TestSessionReadLockIsALeaf)",
	"executionAnnouncements.mu": "the recorded listener takes only this leaf and releases it before emitting; " +
		"sampling takes Session.mu then this leaf, so no reverse edge can cycle",
	"mcpRuntime.exclusionsMu": "it guards the tool sets the delegate tool ceiling subtracts, " +
		"the MCP tool cache, and the roster decision rendered from them, which no envelope sample reads or derives " +
		"from: the exclusion is applied when a ceiling is built, never while sampling an envelope. " +
		"Every hold is a field read or write, and no I/O or channel wait happens inside one",
	"mcpRuntime.probesMu": "it guards only the in-flight workspace-key set for MCP freshness probes, " +
		"which no envelope sample reads or derives from. Every hold is a map lookup, insert, or delete, " +
		"with no I/O, emit, or channel wait inside one",
}

// TestEnvelopeSamplingNeverBlocksOnAnEmitHeldLock runs every method the daemon's
// sampling surface declares while each forbidden lock is held, and requires them
// all to return.
//
// A facet author adding a value to EnvelopeSampling gets this coverage with no
// test edit: the method set is read off the interface type, so a method added
// tomorrow is exercised tomorrow.
func TestEnvelopeSamplingNeverBlocksOnAnEmitHeldLock(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if sess.subagents == nil {
		t.Fatal("test session has no subagent manager; the subagent.mu case cannot be set up")
	}

	methods := envelopeSamplingMethodNames()
	if len(methods) == 0 {
		t.Fatal("EnvelopeSampling declares no methods; this test has stopped checking anything")
	}
	// Descendant installation is not an envelope consumer, but its atomic pair
	// accessor owes the identical Session.mu then frontier-leaf safety proof.
	methods = append(methods, "LatestExecutionFrontier")

	for _, lock := range envelopeSamplingForbiddenLocks {
		func() {
			release := lock.hold(sess)
			defer release()
			for _, method := range methods {
				if !callSamplerUnderHeldLock(t, sess, method, lock.String()) {
					// The next method would just spend another budget parking on
					// the same lock; one wedge names the problem.
					return
				}
			}
		}()
	}
}

func TestEnvelopeSamplingUsesAtomicPendingAskSnapshot(t *testing.T) {
	t.Parallel()
	iface := reflect.TypeFor[EnvelopeSampling]()
	if _, ok := iface.MethodByName("PendingAskSnapshot"); !ok {
		t.Fatal("EnvelopeSampling does not exercise the atomic pending-ask accessor")
	}
	for _, separate := range []string{"PendingQuestion", "PendingAskCalls"} {
		if _, ok := iface.MethodByName(separate); ok {
			t.Errorf("EnvelopeSampling exposes separate %s read instead of the atomic pair", separate)
		}
	}
	if _, ok := iface.MethodByName("AwaitingAnswerState"); !ok {
		t.Fatal("EnvelopeSampling does not exercise the atomic awaiting-answer accessor")
	}
	for _, separate := range []string{"AwaitingAnswer", "AwaitingAnswerTurnID"} {
		if _, ok := iface.MethodByName(separate); ok {
			t.Errorf("EnvelopeSampling exposes separate %s read instead of the atomic pair", separate)
		}
	}
}

// TestEverySamplingRelevantMutexIsClassified is the completeness half. The test
// above can only check the locks the table names, so a mutex added to Session or
// subagent must be classified as permitted or forbidden before it can be
// silently uncovered.
func TestEverySamplingRelevantMutexIsClassified(t *testing.T) {
	t.Parallel()
	forbidden := map[string]bool{}
	for _, lock := range envelopeSamplingForbiddenLocks {
		forbidden[lock.String()] = true
	}

	owners := []struct {
		name string
		typ  reflect.Type
	}{
		{"Session", reflect.TypeFor[Session]()},
		{"closeDeadline", reflect.TypeFor[closeDeadline]()},
		{"children.Drain", reflect.TypeFor[children.Drain]()},
		{"eventStream", reflect.TypeFor[eventStream]()},
		{"executionAnnouncements", reflect.TypeFor[conversation.ExecutionAnnouncements]()},
		{"admissionRuntime", reflect.TypeFor[admission.Runtime]()},
		{"goalRuntime", reflect.TypeFor[goal.Runtime]()},
		{"mcpRuntime", reflect.TypeFor[mcp.Runtime]()},
		{"memoryRuntime", reflect.TypeFor[memoryview.Runtime]()},
		{"notesRuntime", reflect.TypeFor[notes.Runtime]()},
		{"subagent", reflect.TypeFor[subagent]()},
	}

	declared := map[string]bool{}
	for _, owner := range owners {
		for _, field := range mutexFieldNames(owner.typ) {
			key := owner.name + "." + field
			declared[key] = true
			if forbidden[key] {
				continue
			}
			if _, ok := envelopeSamplingPermittedLocks[key]; ok {
				continue
			}
			t.Errorf("%s is a mutex no envelope-sampling rule classifies: add it to "+
				"envelopeSamplingForbiddenLocks, or to envelopeSamplingPermittedLocks with the "+
				"structural reason a sample may block on it", key)
		}
	}

	for key := range forbidden {
		if !declared[key] {
			t.Errorf("envelopeSamplingForbiddenLocks names %s, which is not a mutex field on that "+
				"struct any more: the table has drifted and is holding nothing", key)
		}
	}
	for key := range envelopeSamplingPermittedLocks {
		if !declared[key] {
			t.Errorf("envelopeSamplingPermittedLocks names %s, which is not a mutex field on that "+
				"struct any more: the exemption is stale", key)
		}
	}
}

// callSamplerUnderHeldLock invokes one sampling method and reports whether it
// returned inside the budget. It never touches t from the sampling goroutine, so
// a wedged sampler that finishes after the test cannot log into a finished test.
func callSamplerUnderHeldLock(t *testing.T, sess *Session, method, lockName string) bool {
	t.Helper()
	type outcome struct{ panicked any }
	done := make(chan outcome, 1)
	go func() {
		var out outcome
		defer func() {
			out.panicked = recover()
			done <- out
		}()
		callEnvelopeSamplingMethod(sess, method)
	}()

	select {
	case out := <-done:
		if out.panicked != nil {
			t.Errorf("EnvelopeSampling.%s panicked while %s was held: %v", method, lockName, out.panicked)
		}
		return true
	case <-time.After(samplerBudget):
		t.Errorf("EnvelopeSampling.%s did not return within %s while %s was held.\n\n"+
			"That is the daemon wedge: this method runs on the authoritative consumer's drain "+
			"goroutine, so a sample that waits on a lock an emitter holds stops the drain, fills "+
			"the event buffer, blocks the emitter inside that same critical section, and leaves "+
			"the session unclosable (the blocked send holds eventStream.mu.RLock; Close needs "+
			"eventStream.mu.Lock). Sample a value the session already published, or move the read out "+
			"from under %s.\n\n%s", method, samplerBudget, lockName, lockName, goroutineDump())
		return false
	}
}

// envelopeSamplingMethodNames reads the sampling surface off the interface type
// rather than a list, so the coverage tracks the contract.
func envelopeSamplingMethodNames() []string {
	iface := reflect.TypeFor[EnvelopeSampling]()
	names := make([]string, 0, iface.NumMethod())
	for method := range iface.Methods() {
		names = append(names, method.Name)
	}
	return names
}

// callEnvelopeSamplingMethod calls method on sess with zero-valued arguments.
// Every method on the interface is a read, so the arguments only have to be
// well-typed; what is under test is whether the call returns at all.
func callEnvelopeSamplingMethod(sess *Session, method string) {
	fn := reflect.ValueOf(sess).MethodByName(method)
	args := make([]reflect.Value, fn.Type().NumIn())
	for i := range args {
		args[i] = reflect.New(fn.Type().In(i)).Elem()
	}
	if fn.Type().IsVariadic() {
		fn.CallSlice(args)
		return
	}
	fn.Call(args)
}

func mutexFieldNames(typ reflect.Type) []string {
	mutex := reflect.TypeFor[sync.Mutex]()
	rwMutex := reflect.TypeFor[sync.RWMutex]()
	// Blocking on a traced lock is blocking on the mutex it wraps.
	traced := reflect.TypeFor[locktrace.Mutex]()
	tracedRW := reflect.TypeFor[tracedRWMutex]()
	var names []string
	for field := range typ.Fields() {
		switch field.Type {
		case mutex, rwMutex, traced, tracedRW:
			names = append(names, field.Name)
		}
	}
	return names
}

// goroutineDump is the evidence a wedge failure needs: the parked goroutine's
// stack names the exact mutex and the exact frame that reached it.
//
// It grows until the whole dump fits. runtime.Stack TRUNCATES at the buffer it
// is given and reports only what it wrote, so a fixed buffer silently drops the
// tail — which in a full-package run is most of the goroutines, including the
// one being looked for. A caller searching a truncated dump concludes the
// goroutine is not there.
func goroutineDump() string {
	for size := 1 << 20; ; size *= 2 {
		buf := make([]byte, size)
		if n := runtime.Stack(buf, true); n < size {
			return string(buf[:n])
		}
	}
}
