package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	clockpkg "primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/internal/testwait"
)

func newTimerTestJM(t *testing.T) (*jobManager, *agenttest.FakeClock, chan delivery.JobNotification) {
	t.Helper()
	got := make(chan delivery.JobNotification, 64)
	jm, err := newJobManagerNoSync(t.TempDir(), jobtest.OwnerSessionID, func(n delivery.JobNotification) { got <- n })
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	clk := agenttest.NewFakeClockAt(time.Unix(1_700_000_000, 0))
	jm.clock = clk
	t.Cleanup(func() { jm.close() })
	return jm, clk, got
}

func recvNotification(t *testing.T, got chan delivery.JobNotification) delivery.JobNotification {
	t.Helper()
	select {
	case n := <-got:
		return n
	case <-time.After(5 * time.Second):
		t.Fatal("no notification delivered")
		return delivery.JobNotification{}
	}
}

func TestRepeatTimer_FiresEveryIntervalWithNote(t *testing.T) {
	t.Parallel()
	jm, clk, got := newTimerTestJM(t)
	res, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60, Note: "check the deploy"})
	if err != nil {
		t.Fatal(err)
	}
	clk.BlockUntil(1)
	for i := 1; i <= 3; i++ {
		clk.Advance(60 * time.Second)
		n := recvNotification(t, got)
		if !n.IsWatch() || n.Reason != "repeat" || n.WatchID != res.WatchID || n.Note != "check the deploy" || n.IntervalSeconds != 60 || n.Fires != 1 || n.Terminal {
			t.Fatalf("tick %d = %+v", i, n)
		}
		if proven, completed := jm.observeWatchCount(res.WatchID); !proven || completed {
			t.Fatalf("repeat after tick %d: proven=%t completed=%t, want active", i, proven, completed)
		}
	}
	observed, _ := jm.observeWatchByID(res.WatchID)
	if observed == nil {
		t.Fatalf("repeat timer %s left the live set", res.WatchID)
	}
	if observed.Accounting.Deliveries() != 3 {
		t.Fatalf("deliveries = %d, want 3", observed.Accounting.Deliveries())
	}
}

func TestOneShotTimer_FiresOnceAndEndsWithReasonFired(t *testing.T) {
	t.Parallel()
	jm, clk, got := newTimerTestJM(t)
	res, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 600, Note: "job_x should be done"})
	if err != nil {
		t.Fatal(err)
	}
	clk.BlockUntil(1)
	clk.Advance(600 * time.Second)
	n := recvNotification(t, got)
	if n.Reason != "after" || !n.Terminal || n.IntervalSeconds != 600 || n.Note != "job_x should be done" {
		t.Fatalf("one-shot notification = %+v", n)
	}
	if managerWatchActive(jm, res.WatchID) {
		t.Fatal("one-shot must end after firing")
	}
	clk.Advance(600 * time.Second)
	select {
	case extra := <-got:
		t.Fatalf("one-shot fired twice: %+v", extra)
	case <-time.After(200 * time.Millisecond):
	}
	recent := jm.recentWatchSummaries()
	found := false
	for _, r := range recent {
		if r.ID == res.WatchID && r.EndReason == "fired" && r.Deliveries == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("history lacks a fired row with deliveries 1: %+v", recent)
	}
}

func TestOneShotTimer_ClearBeforeDeadlineLeavesNoTimer(t *testing.T) {
	t.Parallel()
	jm, clk, got := newTimerTestJM(t)
	res, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	clk.BlockUntil(1)
	if _, err := jm.clearWatchByID(res.WatchID); err != nil {
		t.Fatal(err)
	}
	clk.Advance(120 * time.Second)
	select {
	case n := <-got:
		t.Fatalf("cleared one-shot fired: %+v", n)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestPeriodicTicks_NeverEndTheWatch(t *testing.T) {
	t.Parallel()
	jm, clk, got := newTimerTestJM(t)
	res, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	clk.BlockUntil(1)
	for range 55 {
		clk.Advance(60 * time.Second)
		recvNotification(t, got)
	}
	if !managerWatchActive(jm, res.WatchID) {
		t.Fatal("a timer must survive any number of ticks")
	}
}

// TestUnfiredWatchExcuseFollowsConditionFires pins which counter excuses a
// watched job from the undisposed-background-job announcement: "this watch has
// not matched yet". A watch with a progress interval keeps delivering forever,
// so keying the excuse on deliveries would excuse it permanently once it had
// fired.
func TestUnfiredWatchExcuseFollowsConditionFires(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	const jobID = "job_unfired_excuse"
	key := watchKey{VisibleSessionID: jm.sessionID, Target: jobID}
	cfg := &watchConfig{target: jobID}
	jm.mu.Lock()
	jm.watches.Put(key, cfg)
	jm.mu.Unlock()

	if !jm.hasLiveUnfiredWatchOnTarget(jobID) {
		t.Fatal("a watch that has never matched must excuse its target")
	}

	// Fired once, then ticked many times: no longer unfired, so not an excuse.
	jm.mu.Lock()
	cfg.accounting = watchAccounting(60)
	cfg.accounting.Match()
	jm.mu.Unlock()
	if jm.hasLiveUnfiredWatchOnTarget(jobID) {
		t.Fatalf("a watch with %d tick deliveries and one match still excused its target", cfg.accounting.Deliveries())
	}
}

// TestOneShotTimer_FailedTeardownWarnsThroughTheSession pins where a one-shot's
// failed durable teardown is reported. The job manager's warning convention is
// jm.emit, which reaches the session and the hub; stderr reaches neither. The
// fire itself is still delivered — the teardown failure does not swallow it.
func TestOneShotTimer_FailedTeardownWarnsThroughTheSession(t *testing.T) {
	t.Parallel()
	jm, clk, got := newTimerTestJM(t)
	var mu sync.Mutex
	var warnings []events.WarningData
	jm.emit = func(kind events.EventKind, data events.EventData, _ *provenance.Causal) {
		if kind != events.EventWarning {
			return
		}
		w, ok := data.(events.WarningData)
		if !ok {
			return
		}
		mu.Lock()
		warnings = append(warnings, w)
		mu.Unlock()
	}
	res, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	realAppendEvents := jm.appendEvents
	teardownErr := errors.New("one-shot teardown append failed")
	jm.appendEvents = func(evs []jobstore.Event) error {
		for _, ev := range evs {
			if ev.Kind == jobstore.EventWatchCleared {
				return teardownErr
			}
		}
		return realAppendEvents(evs)
	}

	clk.BlockUntil(1)
	clk.Advance(60 * time.Second)
	if n := recvNotification(t, got); n.Reason != "after" {
		t.Fatalf("one-shot fire = %+v, want the fire delivered despite the failed teardown", n)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(warnings) != 1 {
		t.Fatalf("warnings = %+v, want exactly one", warnings)
	}
	if !strings.Contains(warnings[0].Message, res.WatchID) || !strings.Contains(warnings[0].Message, teardownErr.Error()) {
		t.Fatalf("warning message = %q, want the watch id and the store error", warnings[0].Message)
	}
}

// TestOneShotTimer_FailedTeardownRetriesOnTheNextTick pins the ghost-timer case.
// A one-shot whose durable teardown does not persist stays registered, so its
// ticker must stay armed and retry the end on the next tick; stopping the ticker
// would leave a live watch nothing can ever end. The retry is an end, not a
// second fire — the model hears about the timer exactly once.
func TestOneShotTimer_FailedTeardownRetriesOnTheNextTick(t *testing.T) {
	t.Parallel()
	jm, clk, got := newTimerTestJM(t)
	res, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	teardownFails := true
	realAppendEvents := jm.appendEvents
	jm.appendEvents = func(evs []jobstore.Event) error {
		mu.Lock()
		fails := teardownFails
		mu.Unlock()
		for _, ev := range evs {
			if fails && ev.Kind == jobstore.EventWatchCleared {
				return errors.New("one-shot teardown append failed")
			}
		}
		return realAppendEvents(evs)
	}

	clk.BlockUntil(1)
	clk.Advance(60 * time.Second)
	if n := recvNotification(t, got); n.Reason != "after" {
		t.Fatalf("one-shot fire = %+v, want the single fire delivered", n)
	}
	if !managerWatchActive(jm, res.WatchID) {
		t.Fatal("a teardown that did not persist still dropped the one-shot from the live set")
	}
	if proven, completed := jm.observeWatchCount(res.WatchID); !proven || !completed {
		t.Fatalf("one-shot awaiting teardown: proven=%t completed=%t, want completed", proven, completed)
	}

	mu.Lock()
	teardownFails = false
	mu.Unlock()
	clk.Advance(60 * time.Second)
	// The retry runs on the tick this Advance just fired, so no further
	// fake time is needed for the watch to leave the live set.
	testwait.Until(t, "the retried one-shot teardown to end the watch", func() bool {
		return !managerWatchActive(jm, res.WatchID)
	})
	select {
	case extra := <-got:
		t.Fatalf("the retry tick delivered a second notification: %+v", extra)
	default:
	}
	recent := jm.recentWatchSummaries()
	found := false
	for _, r := range recent {
		if r.ID == res.WatchID && r.EndReason == "fired" && r.Deliveries == 1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("history lacks a fired row with deliveries 1: %+v", recent)
	}
}

func TestConfigureWatch_TimersCoexistAsSeparateWatches(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	a, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 300, Note: "a"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 300, Note: "a"})
	if err != nil {
		t.Fatal(err)
	}
	if a.WatchID == b.WatchID || b.ReplacedExisting {
		t.Fatalf("identical timer creates must be two watches: %+v %+v", a, b)
	}
	ev, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", Events: []string{"assistant.tool"}})
	if err != nil {
		t.Fatal(err)
	}
	live := jm.watchCount()
	if live != 3 || ev.ReplacedExisting {
		t.Fatalf("timers must not collide with a self event watch: live=%d ev=%+v", live, ev)
	}
}

func TestConfigureWatch_TimerCapIsEightPerManager(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	for i := range maxLiveTimers {
		if _, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60}); err != nil {
			t.Fatalf("timer %d: %v", i+1, err)
		}
	}
	_, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60})
	if err == nil || !strings.Contains(err.Error(), "too many timers (8 live); clear one first") {
		t.Fatalf("ninth timer: err = %v", err)
	}
}

func TestConfigureWatch_ConcurrentCreatesAtTheCapAdmitExactlyOne(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	for range maxLiveTimers - 1 {
		if _, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60}); err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Go(func() {
			_, errs[i] = jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 60})
		})
	}
	wg.Wait()
	failures := 0
	for _, err := range errs {
		if err != nil {
			failures++
		}
	}
	if failures != 1 {
		t.Fatalf("exactly one of two concurrent creates at the cap may succeed; failures=%d errs=%v", failures, errs)
	}
}

func TestConfigureWatch_TimerCreateDoesNotSweepOtherWatches(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if _, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", Events: []string{"assistant.tool"}}); err != nil {
		t.Fatal(err)
	}
	res, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	if res.ReplacedExisting {
		t.Fatal("a timer create must never report replacing the self event watch")
	}
}

// TestConfigureWatch_TimerConfigCarriesItsSlotAndFields pins the one-id rule: a
// timer's key Slot, its config slot and watchID, and the id the caller sees are
// all the same value. It also pins the timer fields the config carries and the
// two config-side key predicates that compare the slot.
func TestConfigureWatch_TimerConfigCarriesItsSlotAndFields(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	repeating, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 300, Note: "n"})
	if err != nil {
		t.Fatal(err)
	}
	oneShot, err := jm.configureWatch(watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 600})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		watchID string
		oneShot bool
		seconds int
		note    string
	}{
		{"repeat_seconds", repeating.WatchID, false, 300, "n"},
		{"after_seconds", oneShot.WatchID, true, 600, ""},
	} {
		// Everything the assertions read is gathered under jm.mu, so the
		// assertions themselves never touch shared state.
		var got struct {
			found              bool
			keySlot            string
			slot               string
			watchID            string
			timer              bool
			oneShot            bool
			timerSeconds       int
			progressIntervalMS int
			note               string
			matchesOwnKey      bool
			matchesSlotlessKey bool
			sendKeyMatches     bool
			slotlessSendKey    bool
		}
		jm.mu.Lock()
		for key, cfg := range jm.watches.All() {
			if cfg.watchID != tc.watchID {
				continue
			}
			slotless := key
			slotless.Slot = ""
			pending := jobstore.WatchSendKey{VisibleSessionID: key.VisibleSessionID, WatchTarget: key.Target}
			got.found = true
			got.keySlot = key.Slot
			got.slot = cfg.slot
			got.watchID = cfg.watchID
			got.timer = cfg.timer
			got.oneShot = cfg.oneShot
			got.timerSeconds = cfg.timerSeconds
			got.progressIntervalMS = cfg.progressIntervalMS
			got.note = cfg.note
			got.matchesOwnKey = watchConfigMatchesWatchKey(cfg, key)
			got.matchesSlotlessKey = watchConfigMatchesWatchKey(cfg, slotless)
			got.sendKeyMatches = watchSendKeyMatchesWatchKey(pending, key)
			got.slotlessSendKey = watchSendKeyMatchesWatchKey(pending, slotless)
		}
		jm.mu.Unlock()
		if !got.found {
			t.Fatalf("%s: no installed watch with id %q", tc.name, tc.watchID)
		}
		if got.keySlot != got.slot || got.slot != got.watchID || got.watchID != tc.watchID {
			t.Errorf("%s: one id expected; key.Slot=%q cfg.slot=%q cfg.watchID=%q result=%q",
				tc.name, got.keySlot, got.slot, got.watchID, tc.watchID)
		}
		if !got.timer {
			t.Errorf("%s: cfg.timer = false", tc.name)
		}
		if got.oneShot != tc.oneShot {
			t.Errorf("%s: cfg.oneShot = %v, want %v", tc.name, got.oneShot, tc.oneShot)
		}
		if got.timerSeconds != tc.seconds {
			t.Errorf("%s: cfg.timerSeconds = %d, want %d", tc.name, got.timerSeconds, tc.seconds)
		}
		if got.progressIntervalMS != tc.seconds*1000 {
			t.Errorf("%s: cfg.progressIntervalMS = %d, want %d", tc.name, got.progressIntervalMS, tc.seconds*1000)
		}
		if got.note != tc.note {
			t.Errorf("%s: cfg.note = %q, want %q", tc.name, got.note, tc.note)
		}
		if !got.matchesOwnKey {
			t.Errorf("%s: a timer config must match its own key", tc.name)
		}
		if got.matchesSlotlessKey {
			t.Errorf("%s: a timer config must not match the same key without its slot", tc.name)
		}
		if got.sendKeyMatches {
			t.Errorf("%s: a durable send key must never match a slotted key", tc.name)
		}
		if !got.slotlessSendKey {
			t.Errorf("%s: the same send key must still match the slot-less key", tc.name)
		}
	}
}

// watchIDMintFunc is the generator call a timer create allocates its id from.
const watchIDMintFunc = "NewWatchID"

// watchCreateValidators are the checks a create must pass before it is entitled
// to an id. validateWatchRequest runs them; configureWatchWithHooks must call
// it before the mint.
var watchCreateValidators = []string{"validateWatchTarget", "ValidateEvents", "ValidateTrigger"}

const (
	watchCreateOrchestrator   = "configureWatchWithHooks"
	watchCreateValidationStep = "validateWatchRequest"
)

// watchConfigFuncCalls parses watch_config.go and returns, for the named
// function, the position of every call it makes keyed by callee (first call
// wins) plus the positions of the calls to mintFunc.
func watchConfigFuncCalls(t *testing.T, fset *token.FileSet, file *ast.File, name, mintFunc string) (first map[string]token.Pos, mints []token.Pos) {
	t.Helper()
	var body *ast.FuncDecl
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == name {
			body = fn
		}
	}
	if body == nil {
		t.Fatalf("%s is gone from watch_config.go: this guard now checks nothing", name)
	}
	first = map[string]token.Pos{}
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		callee := calleeName(call.Fun)
		if callee == mintFunc {
			mints = append(mints, call.Pos())
		}
		if _, seen := first[callee]; !seen {
			first[callee] = call.Pos()
		}
		return true
	})
	return first, mints
}

// TestConfigureWatch_TimerIDIsMintedAfterValidation is a source scan, not a
// behavior test, because a burned watch id leaves nothing to observe: the ids
// are random UUIDv7 values from a stateless generator, so a create that mints
// one and is then rejected moves no counter and opens no gap that a later
// create's id would show. What CAN be checked is where the mint sits in
// configureWatchWithHooks — after the validation step that runs every check
// able to reject a create, so no rejected path reaches it, and the one id still
// threads into both the key and the config.
func TestConfigureWatch_TimerIDIsMintedAfterValidation(t *testing.T) {
	t.Parallel()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "watch_config.go", nil, 0)
	if err != nil {
		t.Fatalf("parse watch_config.go: %v", err)
	}
	calls, mints := watchConfigFuncCalls(t, fset, file, watchCreateOrchestrator, watchIDMintFunc)
	if len(mints) != 1 {
		t.Fatalf("%s calls %s %d times, want exactly one mint for the timer slot", watchCreateOrchestrator, watchIDMintFunc, len(mints))
	}
	stepPos, ok := calls[watchCreateValidationStep]
	if !ok {
		t.Fatalf("%s no longer calls %s: this guard now checks nothing", watchCreateOrchestrator, watchCreateValidationStep)
	}
	if mints[0] < stepPos {
		t.Errorf("%s is minted at %s, before %s at %s: a create rejected by a check burns an id",
			watchIDMintFunc, fset.Position(mints[0]), watchCreateValidationStep, fset.Position(stepPos))
	}
	stepCalls, stepMints := watchConfigFuncCalls(t, fset, file, watchCreateValidationStep, watchIDMintFunc)
	if len(stepMints) != 0 {
		t.Errorf("%s mints an id: only %s may, after validation", watchCreateValidationStep, watchCreateOrchestrator)
	}
	for _, validator := range watchCreateValidators {
		if _, ok := stepCalls[validator]; !ok {
			t.Fatalf("%s no longer calls %s: this guard now checks nothing", watchCreateValidationStep, validator)
		}
	}
}

// calleeName is the bare function name of a call: f(...) and x.f(...) both
// report "f".
func calleeName(fun ast.Expr) string {
	switch node := fun.(type) {
	case *ast.Ident:
		return node.Name
	case *ast.SelectorExpr:
		return node.Sel.Name
	}
	return ""
}

// TestWatchConfigSnapshot_CarriesTimerModeAndNote pins the durable config
// snapshot inspect and history read back: the derived interval alone cannot say
// whether the timer fires once or repeats, or what it was for.
func TestWatchConfigSnapshot_CarriesTimerModeAndNote(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	for _, tc := range []struct {
		name          string
		args          watch.Request
		afterSeconds  int
		repeatSeconds int
		note          string
	}{
		{"one_shot", watch.Request{Operation: "create", Source: "self", Target: "caller", AfterSeconds: 600, Note: "wake me"}, 600, 0, "wake me"},
		{"repeating", watch.Request{Operation: "create", Source: "self", Target: "caller", RepeatSeconds: 300}, 0, 300, ""},
	} {
		res, err := jm.configureWatch(tc.args)
		if err != nil {
			t.Fatalf("%s: configure: %v", tc.name, err)
		}
		jm.mu.Lock()
		var snapshot *jobstore.WatchConfigSnapshot
		for cfg := range jm.watches.Values() {
			if cfg.watchID == res.WatchID {
				snapshot = watchConfigSnapshot(cfg)
			}
		}
		jm.mu.Unlock()
		if snapshot == nil {
			t.Fatalf("%s: no installed watch with id %q", tc.name, res.WatchID)
		}
		if snapshot.AfterSeconds != tc.afterSeconds || snapshot.RepeatSeconds != tc.repeatSeconds || snapshot.Note != tc.note {
			t.Errorf("%s: snapshot after_seconds=%d repeat_seconds=%d note=%q, want %d/%d/%q",
				tc.name, snapshot.AfterSeconds, snapshot.RepeatSeconds, snapshot.Note, tc.afterSeconds, tc.repeatSeconds, tc.note)
		}
	}
}

type waitStartedClock struct {
	clockpkg.Clock
	started chan<- struct{}
}

func (c waitStartedClock) NewTimer(d time.Duration) clockpkg.Timer {
	c.started <- struct{}{}
	return c.Clock.NewTimer(d)
}

// TestCovWaitForJobDone covers waitForJobDone.
// It synchronizes on timer creation to prove the wait begins before completion.
func TestCovWaitForJobDone(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Job not in running — returns true immediately (already done).
	if !jm.waitForJobDone(context.Background(), "job_nonexistent", time.Second) {
		t.Fatal("non-existent job should return true (already done)")
	}

	// Create a running job and start the wait while it is still running.
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	jobID := rec.JobID
	started := make(chan struct{}, 1)
	jm.clock = waitStartedClock{Clock: jm.clock, started: started}
	result := make(chan bool, 1)
	go func() {
		result <- jm.waitForJobDone(context.Background(), jobID, 5*time.Second)
	}()
	<-started
	select {
	case got := <-result:
		t.Fatalf("wait returned %v before job completion", got)
	default:
	}

	code := 0
	if err := jm.finalize(jobID, jobstore.StatusCompleted, "done", &code); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if got := <-result; !got {
		t.Fatal("wait should return true when the running job completes")
	}
}

// TestCovWaitForJobDone_ContextCancel covers the context cancellation path.
func TestCovWaitForJobDone_ContextCancel(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	// Create a running job that never finalizes.
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatalf("createShell: %v", err)
	}
	t.Cleanup(func() {
		// Clean up the job so it doesn't hang test teardown.
		code := 0
		jm.finalize(rec.JobID, jobstore.StatusCompleted, "cleanup", &code)
	})

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately
	// With a canceled context, waitForJobDone should return false (context done).
	if jm.waitForJobDone(ctx, rec.JobID, 5*time.Second) {
		// The done channel may or may not have closed depending on timing,
		// but with a canceled context it should return false.
		// If the job finalized first, true is also acceptable — but it shouldn't.
		// The job is still running, so this should be false.
		t.Fatal("running job with canceled context should return false")
	}
}

// ---------------------------------------------------------------------------
// watchEndedUnfiredMessage
// ---------------------------------------------------------------------------

func TestWatchEndedUnfiredMessage(t *testing.T) {
	t.Parallel()
	msg := watchEndedUnfiredMessage("job_123", "completed", "exit 0", 5000)
	if !strings.Contains(msg, "job_123") {
		t.Fatalf("expected target in message: %q", msg)
	}
	if !strings.Contains(msg, "completed") {
		t.Fatalf("expected status in message: %q", msg)
	}
	if !strings.Contains(msg, "exit 0") {
		t.Fatalf("expected reason in message: %q", msg)
	}
	if !strings.Contains(msg, "5000") {
		t.Fatalf("expected output_bytes in message: %q", msg)
	}
	if !strings.Contains(msg, "never matched") {
		t.Fatalf("expected 'never matched' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchLostAtRestartMessage
// ---------------------------------------------------------------------------

func TestWatchLostAtRestartMessage(t *testing.T) {
	t.Parallel()
	msg := watchLostAtRestartMessage("job_456", "running")
	if !strings.Contains(msg, "job_456") {
		t.Fatalf("expected target in message: %q", msg)
	}
	if !strings.Contains(msg, "running") {
		t.Fatalf("expected status in message: %q", msg)
	}
	if !strings.Contains(msg, "restarted") {
		t.Fatalf("expected 'restarted' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchLostAtRestartSessionMessage
// ---------------------------------------------------------------------------

func TestWatchLostAtRestartSessionMessage(t *testing.T) {
	t.Parallel()
	msg := watchLostAtRestartSessionMessage()
	if !strings.Contains(msg, "session restarted") {
		t.Fatalf("expected 'session restarted' in message: %q", msg)
	}
	if !strings.Contains(msg, "re-arm") {
		t.Fatalf("expected 're-arm' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchLostAtRestartDelegateMessage
// ---------------------------------------------------------------------------

func TestWatchLostAtRestartDelegateMessage(t *testing.T) {
	t.Parallel()
	msg := watchLostAtRestartDelegateMessage("dlg_abc")
	if !strings.Contains(msg, "dlg_abc") {
		t.Fatalf("expected source in message: %q", msg)
	}
	if !strings.Contains(msg, "restarted") {
		t.Fatalf("expected 'restarted' in message: %q", msg)
	}
}

// ---------------------------------------------------------------------------
// watchSendStateLess
// ---------------------------------------------------------------------------

func TestWatchSendStateLess(t *testing.T) {
	t.Parallel()
	t1 := time.Now()
	t2 := t1.Add(time.Second)
	a := &jobstore.WatchSendState{CreatedAt: t1, UpdatedAt: t1, UpdateSeq: 1, Key: jobstore.WatchSendKey{VisibleSessionID: "a"}}
	b := &jobstore.WatchSendState{CreatedAt: t2, UpdatedAt: t2, UpdateSeq: 2, Key: jobstore.WatchSendKey{VisibleSessionID: "b"}}
	if !watchSendStateLess(a, b) {
		t.Fatalf("expected a < b")
	}
	if watchSendStateLess(b, a) {
		t.Fatalf("expected b >= a")
	}
}

// s1cov_baseKey is a fully-populated key whose fields tests mutate one at a time
// to walk every tie-break branch of watchSendKeyLess.
func s1cov_baseKey() jobstore.WatchSendKey {
	return jobstore.WatchSendKey{
		VisibleSessionID:        "sess",
		WatchTarget:             "target",
		ResolvedWatchedIdentity: "ident",
		ResolvedSendTo:          "sendto",
		WatchID:                 "watch",
		WatchGeneration:         "gen",
	}
}

func TestS1Cov_watchSendKeyLess(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		mut  func(k *jobstore.WatchSendKey)
	}{
		{"visible_session", func(k *jobstore.WatchSendKey) { k.VisibleSessionID = "zzz" }},
		{"watch_target", func(k *jobstore.WatchSendKey) { k.WatchTarget = "zzz" }},
		{"watched_identity", func(k *jobstore.WatchSendKey) { k.ResolvedWatchedIdentity = "zzz" }},
		{"send_to", func(k *jobstore.WatchSendKey) { k.ResolvedSendTo = "zzz" }},
		{"watch_id", func(k *jobstore.WatchSendKey) { k.WatchID = "zzz" }},
		{"generation", func(k *jobstore.WatchSendKey) { k.WatchGeneration = "zzz" }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := s1cov_baseKey()
			b := s1cov_baseKey()
			tc.mut(&b)
			if !watchSendKeyLess(a, b) {
				t.Fatalf("watchSendKeyLess(a,b) expected true when b's %s is larger", tc.name)
			}
			if watchSendKeyLess(b, a) {
				t.Fatalf("watchSendKeyLess(b,a) expected false when b's %s is larger", tc.name)
			}
		})
	}
	// Fully equal keys tie-break to the final generation compare returning false.
	if watchSendKeyLess(s1cov_baseKey(), s1cov_baseKey()) {
		t.Fatal("equal keys must not be less")
	}
}

func TestS1Cov_watchSendStateLess(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1000, 0).UTC()
	t1 := t0.Add(time.Second)
	mk := func(created, updated time.Time, seq uint64, k jobstore.WatchSendKey) *jobstore.WatchSendState {
		return &jobstore.WatchSendState{CreatedAt: created, UpdatedAt: updated, UpdateSeq: seq, Key: k}
	}
	key := s1cov_baseKey()

	// CreatedAt differs.
	if !watchSendStateLess(mk(t0, t0, 0, key), mk(t1, t0, 0, key)) {
		t.Fatal("earlier CreatedAt must be less")
	}
	// CreatedAt equal, UpdatedAt differs.
	if !watchSendStateLess(mk(t0, t0, 0, key), mk(t0, t1, 0, key)) {
		t.Fatal("earlier UpdatedAt must be less")
	}
	// CreatedAt/UpdatedAt equal, UpdateSeq differs.
	if !watchSendStateLess(mk(t0, t0, 1, key), mk(t0, t0, 2, key)) {
		t.Fatal("lower UpdateSeq must be less")
	}
	// All equal but key differs → delegates to watchSendKeyLess.
	bigKey := s1cov_baseKey()
	bigKey.WatchGeneration = "zzz"
	if !watchSendStateLess(mk(t0, t0, 0, key), mk(t0, t0, 0, bigKey)) {
		t.Fatal("must delegate to key compare")
	}
	// Fully equal → false.
	if watchSendStateLess(mk(t0, t0, 0, key), mk(t0, t0, 0, key)) {
		t.Fatal("equal states must not be less")
	}
}

// TestTerminalCatchupWithSendCoversSendPath covers the send branch of
// runTerminalCatchup: a terminal output_match-only
// watch with a Send field carries the match through the durable watch-send rail
// as a one-shot detached delivery rather than just enqueuing a notification.
func TestTerminalCatchupWithSendCoversSendPath(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jobID := terminalShellWithOutput(t, jm, "line one\nserver ready\nline three\n")

	res, err := jm.configureWatch(watch.Request{
		Target:      jobID,
		OutputMatch: "ready",
		Note:        "observe",
		Send:        &watch.Send{To: watch.Caller},
	})
	if err != nil {
		t.Fatalf("configureWatch terminal catch-up with send: %v", err)
	}
	if res.Watching {
		t.Fatalf("terminal catch-up must not install a live watch: %+v", res)
	}
	if !res.Fired || !res.TerminalCatchup {
		t.Fatalf("result = %+v, want fired+terminal_catchup", res)
	}
	if res.Status != string(jobstore.StatusCompleted) {
		t.Fatalf("status = %q, want %q", res.Status, jobstore.StatusCompleted)
	}
	// The send path records a pending watch-send delivery in the durable store.
	pending := loadWatchSendRecord(t, jm).Pending
	if len(pending) != 1 {
		t.Fatalf("send catch-up must record one pending send, got %d: %+v", len(pending), pending)
	}
	var state *jobstore.WatchSendState
	for _, p := range pending {
		state = p
	}
	if state == nil {
		t.Fatal("nil pending state")
	}
	if state.Key.ResolvedSendTo != watch.Caller {
		t.Fatalf("pending send target = %q, want caller", state.Key.ResolvedSendTo)
	}
	if !strings.Contains(state.Frame, "observe") {
		t.Fatalf("pending frame = %q, want configured note", state.Frame)
	}
	if !strings.Contains(state.TriggerReason, "output_match: server ready") {
		t.Fatalf("trigger reason = %q, want last matching line", state.TriggerReason)
	}
}

// TestClearReceiverWatchByIDTerminalFlushLookup covers the terminalFlush
// lookup branch in clearReceiverWatchByID which
// finds a watch config in the terminalFlush set when it's not in jm.watches.
func TestClearReceiverWatchByIDTerminalFlushLookup(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Create a watch config that lives only in terminalFlush (not jm.watches).
	cfg, err := newWatchConfig(watch.Request{
		Target:             "job_term",
		Events:             []string{"assistant.tool"},
		ReceiverSessionID:  "recv_session",
		ReceiverDelegateID: "dlg_recv",
		Send:               &watch.Send{To: watch.Caller},
	}, jm.now(), "")
	if err != nil {
		t.Fatalf("newWatchConfig: %v", err)
	}

	jm.mu.Lock()
	jm.watches.MarkDetached(cfg)
	jm.mu.Unlock()

	// Clearing with matching receiver should find it in terminalFlush and
	// return a non-watching result.
	res, err := jm.clearReceiverWatchByID(cfg.watchID, "recv_session", "dlg_recv")
	if err != nil {
		t.Fatalf("clearReceiverWatchByID: %v", err)
	}
	if res.Watching {
		t.Fatalf("result should not be watching: %+v", res)
	}

	// Non-matching receiver should not find it.
	res2, err := jm.clearReceiverWatchByID(cfg.watchID, "other", "other")
	if err != nil {
		t.Fatalf("clearReceiverWatchByID non-match: %v", err)
	}
	if res2.Watching {
		t.Fatalf("non-matching result should not be watching: %+v", res2)
	}
}

// TestCovRememberUnpersistedTerminalPendingWatchSend covers
// rememberUnpersistedTerminalPendingWatchSend.
func TestCovRememberUnpersistedTerminalPendingWatchSend(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// nil cfg — no-op.
	jm.rememberUnpersistedTerminalPendingWatchSend(nil, jobstore.WatchSendState{})
	// Should not panic.

	// cfg with rejectingDelivery — no-op.
	cfg := &watchConfig{rejectingDelivery: true}
	jm.rememberUnpersistedTerminalPendingWatchSend(cfg, jobstore.WatchSendState{})
	if len(cfg.pending) != 0 {
		t.Fatal("rejecting delivery should not add pending")
	}

	// closing manager — no-op.
	jm.closing = true
	cfg2 := &watchConfig{target: "job_x"}
	jm.rememberUnpersistedTerminalPendingWatchSend(cfg2, jobstore.WatchSendState{Key: jobstore.WatchSendKey{WatchTarget: "job_x"}})
	if len(cfg2.pending) != 0 {
		t.Fatal("closing manager should not add pending")
	}
	jm.closing = false

	// Normal path — adds pending entry.
	key := jobstore.WatchSendKey{
		VisibleSessionID:        jm.sessionID,
		WatchTarget:             "job_test",
		ResolvedWatchedIdentity: "job_test",
		ResolvedSendTo:          "caller",
	}
	state := jobstore.WatchSendState{
		Key:        key,
		DeliveryID: "delivery_1",
		UpdateSeq:  1,
		Frame:      "test frame",
	}
	cfg3 := &watchConfig{target: "job_test"}
	jm.rememberUnpersistedTerminalPendingWatchSend(cfg3, state)
	if cfg3.pending[key] == nil {
		t.Fatal("pending entry should be created")
	}
	if cfg3.pending[key].DeliveryID != "delivery_1" {
		t.Fatalf("delivery id = %q, want delivery_1", cfg3.pending[key].DeliveryID)
	}
	if len(cfg3.pendingOrder) != 1 || cfg3.pendingOrder[0] != key {
		t.Fatalf("pendingOrder = %+v, want [%+v]", cfg3.pendingOrder, key)
	}

	// Re-adding same key should not duplicate in pendingOrder.
	jm.rememberUnpersistedTerminalPendingWatchSend(cfg3, state)
	if len(cfg3.pendingOrder) != 1 {
		t.Fatalf("pendingOrder len = %d, want 1", len(cfg3.pendingOrder))
	}
}

// TestCovRecordWatchSendPending covers recordWatchSendPending: the retained runtime-state transition.
func TestCovRecordWatchSendPending(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Install a live watch so we can record a pending send against it.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	key := watchKey{
		VisibleSessionID: jm.sessionID,
		Target:           watch.Caller,
		SendTo:           watch.Caller,
	}
	cfg := jm.watches.Get(key)
	if cfg == nil {
		t.Fatal("watch config not installed")
	}

	// Build a delivery and record the pending state.
	wsKey := jobstore.WatchSendKey{
		VisibleSessionID:        jm.sessionID,
		WatchTarget:             watch.Caller,
		ResolvedWatchedIdentity: watch.Caller,
		ResolvedSendTo:          watch.Caller,
		WatchGeneration:         cfg.generation,
	}
	state := jobstore.WatchSendState{
		Key:        wsKey,
		DeliveryID: "delivery_test",
		UpdateSeq:  1,
		Frame:      "test frame",
	}
	d := watchSendDelivery{
		cfg:        cfg,
		key:        key,
		generation: cfg.generation,
		send:       cfg.send,
	}
	record := jm.recordWatchSendPending(state, d)
	if record.cfg == nil {
		t.Fatal("record cfg should not be nil")
	}
	// The pending entry should be in cfg.pending.
	if cfg.pending[wsKey] == nil {
		t.Fatal("pending entry should be recorded")
	}
}

// TestCovRemoveRuntimePendingWatchSend covers removeRuntimePendingWatchSend.
func TestCovRemoveRuntimePendingWatchSend(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No watches — should be a no-op.
	jm.removeRuntimePendingWatchSend(jobstore.WatchSendState{Key: jobstore.WatchSendKey{}})

	// Install a watch with pending, then remove.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	onSessionEventKD(jm, events.EventCommunicate, nil)
	key := watchKey{
		VisibleSessionID: jm.sessionID,
		Target:           watch.Caller,
		SendTo:           watch.Caller,
	}
	cfg := jm.watches.Get(key)
	if cfg == nil || len(cfg.pendingOrder) == 0 {
		t.Fatal("watch with pending not set up")
	}
	pendingKey := cfg.pendingOrder[0]
	pending := cfg.pending[pendingKey]
	jm.removeRuntimePendingWatchSend(*pending)
	if cfg.pending[pendingKey] != nil {
		t.Fatal("pending entry should be removed")
	}
}

// TestCovChildResumable covers childResumable
// and directDelegateForChildSession (lines 4411-4421).
func TestCovChildResumable(t *testing.T) {
	t.Parallel()
	// nil session / no controller — returns false.
	s := &Session{}
	if s.childResumable("child_1") {
		t.Fatal("nil controller should return false")
	}
	// Empty child session ID.
	if s.childResumable("") {
		t.Fatal("empty child ID should return false")
	}

	// A settled direct delegate whose durable descriptor is resumable is found
	// by child session ID, not by delegate ID.
	s = newSession(t)
	now := s.clock.Now()
	seedStableToolDelegate(t, s, "dlg_resumable", "", now.Add(-time.Second), now)
	if !s.childResumable("child-dlg_resumable") {
		t.Fatal("resumable direct child should return true")
	}
	if s.childResumable("dlg_resumable") {
		t.Fatal("delegate ID should not be accepted as a child session ID")
	}
}

// TestCovPruneWatchedTargetWatchesLocked covers pruneWatchedTargetWatchesLocked.
func TestCovPruneWatchedTargetWatchesLocked(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No watches — returns nil.
	now := jm.now()
	snapshots := jm.pruneWatchedTargetWatchesLocked("job_nonexistent", "pruned", now)
	if snapshots != nil {
		t.Fatalf("no watches should return nil, got %+v", snapshots)
	}

	// Install a watch targeting a concrete job.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "job_target1",
		Events: []string{"communicate"},
	})
	// Install a different watch on a different target.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "job_target2",
		Events: []string{"communicate"},
	})

	snapshots = jm.pruneWatchedTargetWatchesLocked("job_target1", "test_prune", now)
	if len(snapshots) != 1 {
		t.Fatalf("want 1 pruned snapshot, got %d", len(snapshots))
	}
	if snapshots[0].key.Target != "job_target1" {
		t.Fatalf("pruned target = %q, want job_target1", snapshots[0].key.Target)
	}
	if snapshots[0].endReason != "" {
		t.Fatalf("endReason should be empty, got %q", snapshots[0].endReason)
	}
	// Verify the pruned config is now rejecting delivery.
	if !snapshots[0].cfg.rejectingDelivery {
		t.Fatal("pruned config should be rejecting delivery")
	}

	// job_target2 should still be in watches.
	found := false
	for _, row := range jm.watchStatusSnapshots() {
		if row.cfg.Target == "job_target2" {
			found = true
		}
	}
	if !found {
		t.Fatal("job_target2 watch should still be in watches")
	}
}

// TestCovInspectWatchByID covers inspectWatchByID.
func TestCovInspectWatchByID(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// Not found.
	result := jm.inspectWatchByID("watch_nonexistent")
	if result.Watching || result.Source != "" {
		t.Fatalf("not found should be zero result, got %+v", result)
	}
	if result.WatchID != "watch_nonexistent" {
		t.Fatalf("watch_id = %q, want watch_nonexistent", result.WatchID)
	}

	// Install a watch.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: "job_inspect",
		Events: []string{"communicate"},
	})
	// Find its watchID.
	var watchID string
	for _, row := range jm.watchStatusSnapshots() {
		if row.cfg.Target == "job_inspect" {
			watchID = row.cfg.ID
			break
		}
	}
	if watchID == "" {
		t.Fatal("could not find installed watch ID")
	}

	result = jm.inspectWatchByID(watchID)
	if !result.Watching {
		t.Fatal("installed watch should be watching")
	}
	if result.Source == "" {
		t.Fatal("source should be non-empty for a live watch")
	}

	// Clear the watch so the live entry cannot mask the history lookup.
	if _, err := jm.clearWatchByID(watchID); err != nil {
		t.Fatalf("clearWatchByID: %v", err)
	}

	result = jm.inspectWatchByID(watchID)
	if result.WatchID != watchID || result.Watching || result.Source != "job_inspect" || result.EndReason != "cleared" {
		t.Fatalf("historical watch = %+v, want cleared job_inspect watch", result)
	}
}

// TestCovLiveWatchSummaries covers liveWatchSummaries.
func TestCovLiveWatchSummaries(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No watches — empty result.
	entries := jm.liveWatchSummaries()
	if len(entries) != 0 {
		t.Fatalf("no watches should yield empty, got %d", len(entries))
	}

	createdA := time.Date(2026, 8, 24, 10, 0, 0, 0, time.UTC)
	createdB := createdA.Add(time.Second)
	jm.mu.Lock()
	jm.watches.Put(watchKey{VisibleSessionID: jm.sessionID, Target: "job_b"}, &watchConfig{
		watchID: "watch_b", target: "job_b", sourcePublic: "job_b", progressIntervalMS: 5000,
		accounting: watchAccounting(2), createdAt: createdB,
	})
	jm.watches.Put(watchKey{VisibleSessionID: jm.sessionID, Target: "job_a"}, &watchConfig{
		watchID: "watch_a", target: "job_a", sourcePublic: "job_a", outputMatch: "READY",
		accounting: watchAccounting(1), createdAt: createdA,
	})
	jm.mu.Unlock()
	entries = jm.liveWatchSummaries()
	want := []watch.Summary{
		{ID: "watch_a", Source: "job_a", Condition: "output_match: READY", Deliveries: 1, CreatedAt: createdA.Format(time.RFC3339Nano)},
		{ID: "watch_b", Source: "job_b", Condition: "progress_interval_ms: 5000", Deliveries: 2, CreatedAt: createdB.Format(time.RFC3339Nano)},
	}
	if !reflect.DeepEqual(entries, want) {
		t.Fatalf("live summaries = %+v, want %+v", entries, want)
	}

	// A receiver-scoped watch (not visible to this session) should be excluded.
	recvKey := watchKey{
		VisibleSessionID:  jm.sessionID,
		Target:            "job_c",
		ReceiverSessionID: "other_session",
	}
	recvCfg := &watchConfig{
		watchID:           "watch_recv",
		target:            "job_c",
		sourcePublic:      "job_c",
		receiverSessionID: "other_session",
	}
	jm.mu.Lock()
	jm.watches.Put(recvKey, recvCfg)
	jm.mu.Unlock()

	entries = jm.liveWatchSummaries()
	if !reflect.DeepEqual(entries, want) {
		t.Fatalf("hidden receiver changed visible summaries: got %+v, want %+v", entries, want)
	}
}

// TestCovSettleWatchSendLocked covers settleWatchSendLocked: settling a key, settling with higher seq,
// and the settled-order cap eviction.
func TestCovSettleWatchSendLocked(t *testing.T) {
	t.Parallel()
	cfg := &watchConfig{}

	// Settle key with seq 1.
	key1 := jobstore.WatchSendKey{WatchTarget: "job_1"}
	settleWatchSendLocked(cfg, key1, 1)
	if cfg.settledUpdateSeq[key1] != 1 {
		t.Fatalf("settled seq = %d, want 1", cfg.settledUpdateSeq[key1])
	}
	if len(cfg.settledOrder) != 1 {
		t.Fatalf("settledOrder len = %d, want 1", len(cfg.settledOrder))
	}

	// Settle same key with lower seq — should not update.
	settleWatchSendLocked(cfg, key1, 0)
	if cfg.settledUpdateSeq[key1] != 1 {
		t.Fatalf("settled seq should remain 1, got %d", cfg.settledUpdateSeq[key1])
	}

	// Settle same key with higher seq — should update.
	settleWatchSendLocked(cfg, key1, 5)
	if cfg.settledUpdateSeq[key1] != 5 {
		t.Fatalf("settled seq = %d, want 5", cfg.settledUpdateSeq[key1])
	}

	// Settle a new key.
	key2 := jobstore.WatchSendKey{WatchTarget: "job_2"}
	settleWatchSendLocked(cfg, key2, 1)
	if len(cfg.settledOrder) != 2 {
		t.Fatalf("settledOrder len = %d, want 2", len(cfg.settledOrder))
	}

	// Fill beyond the cap with distinct keys to test actual eviction.
	for i := range defaultWatchSendPendingCap + 5 {
		k := jobstore.WatchSendKey{WatchTarget: fmt.Sprintf("job_overflow_%d", i)}
		settleWatchSendLocked(cfg, k, uint64(i))
	}
	if len(cfg.settledOrder) != defaultWatchSendPendingCap || len(cfg.settledUpdateSeq) != defaultWatchSendPendingCap {
		t.Fatalf("settled state sizes = (%d, %d), want (%d, %d)", len(cfg.settledOrder), len(cfg.settledUpdateSeq), defaultWatchSendPendingCap, defaultWatchSendPendingCap)
	}
	if _, ok := cfg.settledUpdateSeq[key1]; ok {
		t.Fatal("oldest settled key was not evicted")
	}
	if _, ok := cfg.settledUpdateSeq[key2]; ok {
		t.Fatal("second-oldest settled key was not evicted")
	}
	wantFirst := jobstore.WatchSendKey{WatchTarget: "job_overflow_5"}
	wantLast := jobstore.WatchSendKey{WatchTarget: fmt.Sprintf("job_overflow_%d", defaultWatchSendPendingCap+4)}
	if cfg.settledOrder[0] != wantFirst || cfg.settledOrder[len(cfg.settledOrder)-1] != wantLast {
		t.Fatalf("retained settled range = (%+v, %+v), want (%+v, %+v)", cfg.settledOrder[0], cfg.settledOrder[len(cfg.settledOrder)-1], wantFirst, wantLast)
	}
}

// TestCovResolveWatchSendTarget covers watch.ResolveSendTarget.
func TestCovResolveWatchSendTarget(t *testing.T) {
	t.Parallel()
	// Non-watched alias — returned as-is.
	got, err := watch.ResolveSendTarget("caller", "job_1")
	if err != nil || got != "caller" {
		t.Fatalf("watch.ResolveSendTarget(caller) = (%q, %v), want (caller, nil)", got, err)
	}

	// Watched alias with concrete job — resolves to watched job.
	got, err = watch.ResolveSendTarget(watch.Watched, "job_42")
	if err != nil || got != "job_42" {
		t.Fatalf("watch.ResolveSendTarget(watched, job_42) = (%q, %v), want (job_42, nil)", got, err)
	}

	// Watched alias with empty jobID — error.
	got, err = watch.ResolveSendTarget(watch.Watched, "")
	if err == nil || !strings.Contains(err.Error(), "watched_unresolved") {
		t.Fatalf("watch.ResolveSendTarget(watched, empty) = (%q, %v), want error", got, err)
	}

	// Watched alias with session target (caller) — error.
	got, err = watch.ResolveSendTarget(watch.Watched, watch.Caller)
	if err == nil || !strings.Contains(err.Error(), "watched_unresolved") {
		t.Fatalf("watch.ResolveSendTarget(watched, caller) = (%q, %v), want error", got, err)
	}
}

// TestCovHasPendingWatchSends covers hasPendingWatchSends.
func TestCovHasPendingWatchSends(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// No watches, no terminal flush — false.
	if jm.hasPendingWatchSends() {
		t.Fatal("empty jm should have no pending watch sends")
	}

	// Install a watch with no pending — still false.
	installWatchBelowValidation(t, jm, watch.Request{
		Target: watch.Caller,
		Events: []string{"communicate"},
		Send:   &watch.Send{To: watch.Caller},
	})
	if jm.hasPendingWatchSends() {
		t.Fatal("watch with no pending should return false")
	}

	// Fire the watch to create pending state.
	onSessionEventKD(jm, events.EventCommunicate, nil)
	if !jm.hasPendingWatchSends() {
		t.Fatal("watch with pending should return true")
	}
}

// TestZeroManagerWatchReads covers watch reads on a zero job manager: with no
// watches installed they report empty state instead of requiring construction.
func TestZeroManagerWatchReads(t *testing.T) {
	t.Parallel()
	jm := &jobManager{}
	if jm.hasArmedWatch() {
		t.Fatal("zero manager reports an armed watch")
	}
	if jm.hasLiveUnfiredWatchOnTarget("job_1") {
		t.Fatal("zero manager reports a live unfired watch on a target")
	}
	if jm.hasPendingWatchSends() {
		t.Fatal("zero manager reports pending watch sends")
	}
	if jm.watchesTargeting("dlg_1", "") {
		t.Fatal("zero manager reports a watch targeting a delegate")
	}
	if got := jm.watchStatusSnapshots(); len(got) != 0 {
		t.Fatalf("zero manager watch snapshots = %v, want empty", got)
	}
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if key, cfg, ok := jm.watchConfigByIDLocked("watch_1"); ok || cfg != nil || key != (watchKey{}) {
		t.Fatalf("zero manager watchConfigByIDLocked = (%v, %v, %t), want absent", key, cfg, ok)
	}
	if got := jm.watchConfigForKeyLocked(jobstore.WatchSendKey{}); got != nil {
		t.Fatalf("zero manager watchConfigForKeyLocked = %v, want nil", got)
	}
}

// TestCovWatchSendTokenNotification covers delivery.WatchSendTokenNotification.
func TestCovWatchSendTokenNotification(t *testing.T) {
	t.Parallel()
	state := jobstore.WatchSendState{
		Key: jobstore.WatchSendKey{
			ResolvedWatchedIdentity: "job_watched",
		},
		UpdateSeq:     3,
		DeliveryID:    "delivery_42",
		TriggerReason: "output_match: ready",
		Provenance:    &provenance.Causal{ChainTruncated: true},
	}
	notif := delivery.WatchSendTokenNotification("child_session_1", state)
	if notif.Kind != delivery.JobNotificationKindWatch {
		t.Fatalf("kind = %v, want watch", notif.Kind)
	}
	if notif.JobID != "job_watched" {
		t.Fatalf("jobID = %q, want job_watched", notif.JobID)
	}
	if notif.Status != delivery.JobNotificationEventWatch {
		t.Fatalf("status = %q, want %q", notif.Status, delivery.JobNotificationEventWatch)
	}
	if notif.Reason != "output_match: ready" {
		t.Fatalf("reason = %q", notif.Reason)
	}
	if notif.WatchSend == nil {
		t.Fatal("WatchSend token should be set")
	}
	if notif.WatchSend.ChildSessionID != "child_session_1" {
		t.Fatalf("childSessionID = %q, want child_session_1", notif.WatchSend.ChildSessionID)
	}
	if notif.WatchSend.UpdateSeq != 3 {
		t.Fatalf("updateSeq = %d, want 3", notif.WatchSend.UpdateSeq)
	}
	if notif.WatchSend.DeliveryID != "delivery_42" {
		t.Fatalf("deliveryID = %q, want delivery_42", notif.WatchSend.DeliveryID)
	}
}

// TestCovResolveWatchSendToken covers resolveWatchSendToken.
func TestCovResolveWatchSendToken(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if _, ok := jm.resolveWatchSendToken(nil); ok {
		t.Fatal("nil token should return ok=false")
	}

	// Token for non-existent config — returns ok=false.
	tok := &delivery.WatchSendToken{
		ChildSessionID: "",
		Key:            jobstore.WatchSendKey{WatchTarget: "job_none"},
		UpdateSeq:      1,
	}
	if _, ok := jm.resolveWatchSendToken(tok); ok {
		t.Fatal("non-existent config should return ok=false")
	}
}

// A watch that is mid-teardown (its final frames still flushing) is still a
// watch the owner can look up and clear by id, but only for the sessions it is
// visible to.
func TestHasWatchIDSeesAWatchWhoseFinalFramesAreStillFlushing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		receiver string
		want     bool
	}{
		{"watch with no receiver session", "", true},
		{"watch received by this session", jobtest.OwnerSessionID, true},
		{"watch received by another session", "other-session", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			cfg := &watchConfig{
				watchID:           "watch-flushing",
				sourcePublic:      "self",
				target:            "job_history",
				receiverSessionID: tc.receiver,
				createdAt:         agenttest.ClockStart(),
			}
			jm.mu.Lock()
			jm.watches.MarkDetached(cfg)
			jm.mu.Unlock()

			got, err := jm.hasWatchID(cfg.watchID)
			if err != nil || got != tc.want {
				t.Fatalf("hasWatchID = (%v, %v), want (%v, nil)", got, err, tc.want)
			}
		})
	}
}

// Clearing a watch that is not live reads the durable record. When the store
// cannot be read the clear fails with the store's error and nothing is cleared.
func TestClearWatchByIDReportsAStoreThatCannotBeRead(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if err := jm.closeStoreOnly(); err != nil {
		t.Fatal(err)
	}

	_, err := jm.clearWatchByID("watch-missing-from-runtime")
	if !errors.Is(err, jobstore.ErrStoreClosed) {
		t.Fatalf("clearWatchByID error = %v, want ErrStoreClosed", err)
	}
}

func TestW2Watch_clearWatchByIDDurableLoadError(t *testing.T) {
	t.Parallel()
	jm := newWatchManagerWithCorruptJournal(t)
	_, err := jm.clearWatchByID("w_unknown")
	if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
		t.Fatalf("clearWatchByID error = %v, want the journal parse failure", err)
	}
}

// Clearing an inactive watch is an idempotent no-op.
func TestS1Cov_clearWatchByID_NoActiveWatch(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res, err := jm.clearWatchByID("wch_missing")
	if err != nil {
		t.Fatalf("clear missing watch: %v", err)
	}
	if res.Watching {
		t.Fatalf("cleared watch must report Watching=false; got %+v", res)
	}
}

// Clearing a live watch appends its WatchCleared teardown durably. When that
// append fails the clear returns the error and the watch config stays reachable
// (the rejecting mark is rolled back), so the model can retry.
func TestW2Watch_clearWatchByIDMatchingTeardownAppendError(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	res, err := jm.configureWatch(watch.Request{Target: "*", Events: []string{"job.notification"}})
	if err != nil {
		t.Fatalf("configure: %v", err)
	}
	watchID := res.WatchID
	if watchID == "" {
		t.Fatal("install produced no watch id")
	}

	appendErr := errors.New("teardown append failed")
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchCleared, appendErr)

	if _, err := jm.clearWatchByIDMatching(watchID, func(*watchConfig) bool { return true }, false); !errors.Is(err, appendErr) {
		t.Fatalf("clear error = %v, want the teardown append failure", err)
	}

	jm.mu.Lock()
	key, cfg, found := jm.watchConfigByIDLocked(watchID)
	live := jm.watches.Get(key)
	stillLive := found && live == cfg
	rejecting := stillLive && cfg.rejectingDelivery
	jm.mu.Unlock()
	if !stillLive {
		t.Fatal("watch config was torn down after a failed teardown append")
	}
	if rejecting {
		t.Fatal("watch config stayed rejecting after a failed teardown append")
	}
}

// Clearing a watch id that has no live config but does have a detached pending
// drains that pending durably; when the drain append fails the clear returns the
// error and leaves the detached config reachable for retry (rejecting rolled back).
func TestW2Watch_clearWatchByIDMatchingDetachedAppendError(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	const watchID = "w_detached"
	detached := w2watch_seedDetachedPending(t, jm, watchID, "job_x", "dlg_obs")

	appendErr := errors.New("detached drain append failed")
	w2watch_failAppendEventsOnKind(jm, jobstore.EventWatchSendDropped, appendErr)

	if _, err := jm.clearWatchByIDMatching(watchID, func(*watchConfig) bool { return true }, false); !errors.Is(err, appendErr) {
		t.Fatalf("clear error = %v, want the detached drain append failure", err)
	}

	jm.mu.Lock()
	reachable := jm.watches.IsDetached(detached)
	rejecting := detached.rejectingDelivery
	jm.mu.Unlock()
	if !reachable {
		t.Fatal("detached config forgotten after a failed drain append")
	}
	if rejecting {
		t.Fatal("detached config stayed rejecting after a failed drain append")
	}
}

// Feeding an empty chunk to a watched job changes nothing and fires nothing.
func TestFeedJobOutputIgnoresAnEmptyChunk(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	var notified []delivery.JobNotification
	jm.enqueue = func(n delivery.JobNotification) { notified = append(notified, n) }
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready"}); err != nil {
		t.Fatal(err)
	}

	jm.feedJobOutputWithProvenance(rec.JobID, nil, 0, nil)
	if len(notified) != 0 {
		t.Fatalf("notifications = %d, want none for an empty chunk", len(notified))
	}
	jm.feedJobOutputWithProvenance(rec.JobID, []byte("ready\n"), 6, nil)
	if len(notified) != 1 {
		t.Fatalf("notifications = %d, want the watch to still fire on real output", len(notified))
	}
}

// A watch notification is not routed while the manager is closing, so a close
// does not race a half-delivered notice.
func TestRouteWatchNotificationsDeliversNothingWhileClosing(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	notice := []delivery.JobNotification{{JobID: "job_closing", Reason: "output_match: ready"}}
	if got := jm.routeWatchNotifications(notice); len(got) != 1 {
		t.Fatalf("control: routed = %d notices, want the caller's own notice returned", len(got))
	}

	jm.mu.Lock()
	jm.closing = true
	jm.mu.Unlock()
	if got := jm.routeWatchNotifications(notice); got != nil {
		t.Fatalf("routed while closing = %+v, want nothing", got)
	}
}

// The delivery claim treats an empty id as claimable by anyone and releasing
// it is harmless; real ids are exclusive.
func TestWatchSendDeliveryClaimTreatsAnEmptyIDAsUnowned(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	for range 2 {
		if !jm.claimWatchSendDelivery("") {
			t.Fatal("an empty delivery id must always be claimable")
		}
	}
	jm.releaseWatchSendDeliveryClaim("")
	if !jm.claimWatchSendDelivery("wd_one") || jm.claimWatchSendDelivery("wd_one") {
		t.Fatal("a real delivery id must be claimable exactly once")
	}
	jm.releaseWatchSendDeliveryClaim("wd_one")
	if !jm.claimWatchSendDelivery("wd_one") {
		t.Fatal("a released delivery id must be claimable again")
	}
}

// A watch whose final frames are still flushing keeps the session from being
// treated as quiet.
func TestHasPendingWatchSendsCountsAWatchWhoseFinalFramesAreFlushing(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	if jm.hasPendingWatchSends() {
		t.Fatal("control: a fresh manager has no pending sends")
	}
	w2watch_seedDetachedPending(t, jm, "w_flushing", "job_target", watch.Caller)
	if !jm.hasPendingWatchSends() {
		t.Fatal("a flushing watch's pending frame was not counted")
	}
}

// Installing a watch where an earlier watch left flushing frames drops those
// frames durably and then installs, when nobody else took the key meanwhile.
func TestConfigureWatchDropsResidueOfAnEarlierWatchAndInstalls(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	w2watch_seedDetachedPending(t, jm, "w_old", watch.Caller, watch.Caller)

	res, err := jm.configureWatch(watch.Request{Target: watch.Caller, Events: []string{"job.notification"}})
	if err != nil || !res.Watching {
		t.Fatalf("configureWatch = (%+v, %v), want the watch installed", res, err)
	}
	if jm.watchCount() != 1 {
		t.Fatalf("live watches = %d, want 1", jm.watchCount())
	}
	if len(storedWatchSendEvents(t, jm, jobstore.EventWatchSendDropped)) == 0 {
		t.Fatal("the earlier watch's flushing frame was not dropped durably")
	}
	if jm.hasPendingWatchSends() {
		t.Fatal("the earlier watch's frames are still pending")
	}
}

// A watch frame recorded but not yet delivered when the watched job ends is
// still owed to its receiver: the watch goes away and the frame stays pending.
func TestJobFinishKeepsAFiredWatchesUndeliveredFramePending(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)
	jm.enqueue = func(delivery.JobNotification) {}
	rec, err := jm.createShell(createShellOpts{Command: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := jm.configureWatch(watch.Request{Target: rec.JobID, OutputMatch: "ready", Send: &watch.Send{To: watch.Caller}}); err != nil {
		t.Fatal(err)
	}
	jm.feedJobOutputWithProvenance(rec.JobID, []byte("ready\n"), 6, nil)
	before := jm.pendingWatchSendDeliveries()
	if len(before) != 1 {
		t.Fatalf("precondition: pending frames = %d, want the fired frame", len(before))
	}

	code := 0
	if err := jm.finalize(rec.JobID, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatal(err)
	}
	if jm.watchCount() != 0 {
		t.Fatalf("live watches = %d, want the ended job's watch removed", jm.watchCount())
	}
	after := jm.pendingWatchSendDeliveries()
	if len(after) != 1 || after[0].state.DeliveryID != before[0].state.DeliveryID {
		t.Fatalf("pending frames after the job ended = %+v, want the same undelivered frame", after)
	}
}
