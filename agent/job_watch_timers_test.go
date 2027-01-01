package agent

import (
	"context"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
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
