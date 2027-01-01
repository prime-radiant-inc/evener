package acpdelegate

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/identifier"
)

// driverStub supplies the ChildDriver methods a test driver does not vary.
type driverStub struct{}

func (driverStub) Cancel(context.Context, string) error { return nil }
func (driverStub) Close(context.Context, string) error  { return nil }
func (driverStub) ReconcileChild(context.Context, Child, bool) (bool, error) {
	return false, nil
}
func (driverStub) CheckAdmission(context.Context, string) (LaunchCheck, error) {
	return LaunchCheck{State: LaunchReady}, nil
}

// settledDriver reports one completed run with fixed text and no vendor session.
type settledDriver struct {
	driverStub
	text string
}

func (d settledDriver) Spawn(context.Context, Child) (Ending, error) {
	return Ending{Status: OutcomeCompleted, Text: d.text}, nil
}

func (d settledDriver) Send(context.Context, Child) (Ending, error) {
	return Ending{Status: OutcomeCompleted, Text: d.text}, nil
}

// resumeGateDriver re-establishes a session only when the test releases it.
type resumeGateDriver struct {
	driverStub
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (d *resumeGateDriver) Spawn(context.Context, Child) (Ending, error) {
	return Ending{Status: OutcomeCompleted, Text: "generation one"}, nil
}

func (d *resumeGateDriver) Send(context.Context, Child) (Ending, error) {
	return Ending{Status: OutcomeCompleted, Text: "generation two"}, nil
}

func (d *resumeGateDriver) ResumeChild(ctx context.Context, _ Child) (bool, error) {
	d.once.Do(func() { close(d.entered) })
	select {
	case <-d.release:
		return true, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// blockingSpawnDriver holds every run open except the child named idle-first.
type blockingSpawnDriver struct {
	driverStub
	entered chan struct{}
	release chan struct{}
}

func (d *blockingSpawnDriver) Spawn(ctx context.Context, child Child) (Ending, error) {
	if child.Name == "idle-first" {
		return Ending{Status: OutcomeCompleted, Text: "done"}, nil
	}
	select {
	case d.entered <- struct{}{}:
	default:
	}
	select {
	case <-d.release:
		return Ending{Status: OutcomeCompleted, Text: "released"}, nil
	case <-ctx.Done():
		return Ending{Status: OutcomeCancelled, Reason: "parent_interrupt"}, nil
	}
}

func (d *blockingSpawnDriver) Send(context.Context, Child) (Ending, error) {
	return Ending{Status: OutcomeCompleted, Text: "gen2"}, nil
}

func (d *blockingSpawnDriver) ReconcileChild(context.Context, Child, bool) (bool, error) {
	return true, nil
}

// closeTrackingResumeDriver records every vendor close.
type closeTrackingResumeDriver struct {
	resumeGateDriver
	mu     sync.Mutex
	closed []string
}

func newCloseTrackingResumeDriver() *closeTrackingResumeDriver {
	d := &closeTrackingResumeDriver{}
	d.entered = make(chan struct{})
	d.release = make(chan struct{})
	return d
}

func (d *closeTrackingResumeDriver) Close(_ context.Context, childID string) error {
	d.mu.Lock()
	d.closed = append(d.closed, childID)
	d.mu.Unlock()
	return nil
}

func (d *closeTrackingResumeDriver) closedCount(childID string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, id := range d.closed {
		if id == childID {
			n++
		}
	}
	return n
}

func controllerOptions(t *testing.T, driver ChildDriver) Options {
	t.Helper()
	return Options{
		StateDir:       t.TempDir(),
		OwnerSessionID: identifier.MustNewSessionID(),
		WorkingDir:     t.TempDir(),
		Allowlist:      []string{"probe-harness"},
		Driver:         driver,
	}
}

// testContext bounds one test's controller calls at the shared deadline.
func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// startProbe admits one child and waits for its settlement.
func startProbe(t *testing.T, c *Controller) Receipt {
	t.Helper()
	ctx := testContext(t)
	receipt, err := c.Start(ctx, StartRequest{
		Harness:      "probe-harness",
		Name:         "probe",
		Brief:        "report something",
		RequestID:    "req-probe-1",
		ParentTurnID: "t_probe",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	report, ok := c.Read(ctx, receipt.Run)
	if !ok {
		t.Fatalf("Read(%q) found no run", receipt.Run)
	}
	if report.Outcome != string(OutcomeCompleted) {
		t.Fatalf("settled outcome = %q, want %q", report.Outcome, OutcomeCompleted)
	}
	return receipt
}

// isRefusal reports whether err is the named typed delegation refusal.
func isRefusal(err error, code string) bool {
	var refusal *RefusalError
	return errors.As(err, &refusal) && refusal.Code == code
}

// receiveTransition consumes published transitions until one matches.
func receiveTransition(t *testing.T, transitions <-chan events.DelegateUpdatedData, match func(events.DelegateUpdatedData) bool) events.DelegateUpdatedData {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case data := <-transitions:
			if match(data) {
				return data
			}
		case <-deadline:
			t.Fatalf("no matching delegate transition was published")
		}
	}
}

// TestStartRefusesFencedWork: interrupted turns and begun shutdowns refuse starts.
func TestStartRefusesFencedWork(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, requestID, code, turn string
		fence                       func(*Controller)
		thenAdmit                   bool
	}{
		{"interrupted parent turn", "req-interrupted", "parent_interrupted", "t_interrupted",
			func(c *Controller) { c.InterruptParentTurn("t_interrupted") }, true},
		{"shutdown begins", "req-shutdown", "shutting_down", "t_probe",
			func(c *Controller) { c.BeginShutdown() }, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(controllerOptions(t, settledDriver{text: "still admitted"}))
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer func() { _ = c.Close() }()

			tc.fence(c)
			if _, err := c.Start(testContext(t), StartRequest{
				Harness:      "probe-harness",
				Name:         "fenced",
				Brief:        "must be fenced",
				RequestID:    tc.requestID,
				ParentTurnID: tc.turn,
			}); !isRefusal(err, tc.code) {
				t.Fatalf("Start with %s = %v, want the typed %q refusal", tc.name, err, tc.code)
			}
			if tc.thenAdmit {
				startProbe(t, c)
			}
		})
	}
}

// TestStartNamesHostedSessionSeparatelyFromDelegate: delegate and hosted ids differ.
func TestStartNamesHostedSessionSeparatelyFromDelegate(t *testing.T) {
	t.Parallel()
	c, err := New(controllerOptions(t, settledDriver{text: "hello"}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = c.Close() }()

	receipt := startProbe(t, c)
	if err := identifier.ValidateDelegateID(receipt.ChildID); err != nil {
		t.Fatalf("receipt child id %q is not a delegate id: %v", receipt.ChildID, err)
	}
	childSessionID, ok := strings.CutPrefix(receipt.ThreadRef, "local:")
	if !ok || childSessionID == "" {
		t.Fatalf("receipt thread ref = %q, want the local: prefix a hosted session carries", receipt.ThreadRef)
	}
	if err := identifier.ValidateSessionID(childSessionID); err != nil {
		t.Fatalf("thread ref session %q is not a minted session id: %v", childSessionID, err)
	}
	if childSessionID == receipt.ChildID {
		t.Fatalf("child session id and delegate id are both %q, want separate identities", childSessionID)
	}
	descriptor := c.children[receipt.ChildID]
	if descriptor == nil {
		t.Fatalf("controller holds no child record for %q", receipt.ChildID)
	}
	if got := descriptor.descriptor.ChildSessionID; got != childSessionID {
		t.Fatalf("descriptor child session id = %q, want the thread ref session %q", got, childSessionID)
	}
	if got := descriptor.descriptor.TranscriptRef; got != receipt.ThreadRef {
		t.Fatalf("descriptor transcript ref = %q, want the receipt's %q", got, receipt.ThreadRef)
	}
}

// TestReadAfterReloadKeepsSettledReport: a reload reads the journaled packet.
func TestReadAfterReloadKeepsSettledReport(t *testing.T) {
	t.Parallel()
	const text = "the reloaded report"
	opts := controllerOptions(t, settledDriver{text: text})

	first, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	receipt := startProbe(t, first)
	if err := first.Close(); err != nil {
		t.Fatalf("close the first controller: %v", err)
	}

	reloaded, err := New(opts)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reloaded.Close() }()

	report, ok := reloaded.Read(testContext(t), receipt.Run)
	if !ok {
		t.Fatalf("reloaded controller found no run %q", receipt.Run)
	}
	if report.Outcome != string(OutcomeCompleted) {
		t.Fatalf("reloaded outcome = %q, want %q", report.Outcome, OutcomeCompleted)
	}
	if report.Text != text {
		t.Fatalf("reloaded report text = %q, want %q", report.Text, text)
	}
	if want := string(delegatestore.PhaseIdle); report.Phase != want {
		t.Fatalf("reloaded phase = %q, want the settled idle phase %q", report.Phase, want)
	}
	if !report.Resumable {
		t.Fatalf("reloaded run reports resumable = false, want the resident child's resumability")
	}
}

// TestReadUsesThePreparedPacketWhenTheFinishOmitsIt: a finish keeps the prepared packet.
func TestReadUsesThePreparedPacketWhenTheFinishOmitsIt(t *testing.T) {
	t.Parallel()
	const text = "prepared before the finish"
	opts := controllerOptions(t, settledDriver{text: ""})
	childID := identifier.MustNewDelegateID()

	message, err := json.Marshal(text)
	if err != nil {
		t.Fatalf("encode the packet text: %v", err)
	}
	appendJournal(t, opts, append(journalChildCreation(opts, childID, "probe", "report something", time.Now()),
		delegatestore.Event{
			Kind:       delegatestore.EventDelegateTerminalPrepared,
			DelegateID: childID,
			TerminalPrepared: &delegatestore.TerminalPrepared{
				Generation: 1,
				Packet:     delegatestore.TerminalPacket{Kind: delegatestore.PacketReported, Message: message},
			},
		},
		delegatestore.Event{
			Kind:       delegatestore.EventDelegateRunFinished,
			DelegateID: childID,
			RunFinished: &delegatestore.RunFinished{
				Generation:  1,
				Outcome:     delegatestore.Outcome{Status: delegatestore.OutcomeCompleted, EndedAt: time.Now()},
				Disposition: delegatestore.DispositionReported,
				DeliveryID:  runDeliveryID(childID, 1),
			},
		},
	))

	reloaded, err := New(opts)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = reloaded.Close() }()
	report, ok := reloaded.Read(testContext(t), runReceipt(childID, 1))
	if !ok {
		t.Fatalf("reloaded controller found no run for %q", childID)
	}
	if report.Text != text {
		t.Fatalf("reloaded report text = %q, want the prepared packet's %q", report.Text, text)
	}
	if report.Outcome != string(OutcomeCompleted) {
		t.Fatalf("reloaded outcome = %q, want %q", report.Outcome, OutcomeCompleted)
	}
}

// TestTransitionKeepsLifecycleRunningWhileStopping: the phase rides in Phase alone.
func TestTransitionKeepsLifecycleRunningWhileStopping(t *testing.T) {
	t.Parallel()
	d := newGatedStopDriver()
	transitions := make(chan events.DelegateUpdatedData, 64)
	opts := controllerOptions(t, d)
	opts.OnTransition = func(data events.DelegateUpdatedData) {
		select {
		case transitions <- data:
		default:
		}
	}
	c, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := c.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
	})
	t.Cleanup(d.releaseAll)

	child := startGated(t, c, d, "req-lifecycle-stop")
	if stop, err := c.StopChild(context.Background(), child.ChildID, 0); err != nil || stop.Status != string(delegatestore.PhaseStopping) {
		t.Fatalf("StopChild(%s) = %+v with error %v, want the stopping phase", child.ChildID, stop, err)
	}

	stopping := receiveTransition(t, transitions, func(data events.DelegateUpdatedData) bool {
		return data.DelegateID == child.ChildID && data.Phase == string(delegatestore.PhaseStopping)
	})
	if stopping.Lifecycle != "running" || stopping.Status != "running" {
		t.Fatalf("stopping child published Lifecycle=%q Status=%q, want both %q with Phase %q",
			stopping.Lifecycle, stopping.Status, "running", stopping.Phase)
	}
}

// TestTransitionPublishesTheFoldedProjection: frames carry the journal's folded revision.
func TestTransitionPublishesTheFoldedProjection(t *testing.T) {
	t.Parallel()
	d := newGatedStopDriver()
	var mu sync.Mutex
	frames := make(map[string][]events.DelegateUpdatedData)
	opts := controllerOptions(t, d)
	opts.OnTransition = func(data events.DelegateUpdatedData) {
		mu.Lock()
		frames[data.DelegateID] = append(frames[data.DelegateID], data)
		mu.Unlock()
	}
	c, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := c.Close(); closeErr != nil {
			t.Errorf("Close: %v", closeErr)
		}
	})
	t.Cleanup(d.releaseAll)

	child := startGated(t, c, d, "req-projection")

	// A committed batch's frames carry the revision the whole batch produced.
	assertFramesMatchAggregate := func(step string, from int) int {
		t.Helper()
		c.mu.Lock()
		aggregate := c.state[child.ChildID]
		var revision uint64
		var runStartedAt string
		if aggregate != nil {
			revision = aggregate.ProjectionRevision
			if !aggregate.RunStartedAt.IsZero() {
				runStartedAt = aggregate.RunStartedAt.UTC().Format(time.RFC3339Nano)
			}
		}
		c.mu.Unlock()
		if aggregate == nil || runStartedAt == "" {
			t.Fatalf("%s: child %s aggregate carries no run start", step, child.ChildID)
		}
		mu.Lock()
		captured := append([]events.DelegateUpdatedData(nil), frames[child.ChildID]...)
		mu.Unlock()
		if len(captured) == from {
			t.Fatalf("%s: child %s published no new transitions", step, child.ChildID)
		}
		for _, frame := range captured[from:] {
			if frame.ProjectionRevision != revision {
				t.Fatalf("%s: pushed frame revision = %d, want the journal's folded %d", step, frame.ProjectionRevision, revision)
			}
			if frame.RunStartedAt != runStartedAt {
				t.Fatalf("%s: pushed run_started_at = %q, want the journal's %q", step, frame.RunStartedAt, runStartedAt)
			}
		}
		return len(captured)
	}
	seen := assertFramesMatchAggregate("after admission", 0)

	d.releaseRun(child.ChildID)
	waitChildPhase(t, c, child.ChildID, delegatestore.PhaseIdle)
	assertFramesMatchAggregate("after settlement", seen)
}

// TestSendResumeDoesNotHoldTheControllerLock: reads answer while ResumeChild blocks.
func TestSendResumeDoesNotHoldTheControllerLock(t *testing.T) {
	t.Parallel()
	base := controllerOptions(t, settledDriver{text: "generation one"})
	first, err := New(base)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	receipt := startProbe(t, first)
	if err := first.Close(); err != nil {
		t.Fatalf("close the first controller: %v", err)
	}

	driver := &resumeGateDriver{entered: make(chan struct{}), release: make(chan struct{})}
	opts := base
	opts.Driver = driver
	controller, err := New(opts)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = controller.Close() }()

	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(driver.release) }) }
	defer release()

	sendDone := make(chan error, 1)
	go func() {
		_, sendErr := controller.Send(context.Background(), SendRequest{
			ChildID:   receipt.ChildID,
			AfterRun:  receipt.Run,
			Brief:     "generation two",
			RequestID: "req-send-resume-lock",
		})
		sendDone <- sendErr
	}()
	select {
	case <-driver.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("Send never reached the resume path for a child from an earlier controller")
	}
	if !controller.RetirementBlocked() {
		t.Fatal("retirement admitted during child rebind")
	}

	readDone := make(chan struct{})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = controller.Read(ctx, receipt.Run)
		close(readDone)
	}()
	select {
	case <-readDone:
	case <-time.After(10 * time.Second):
		t.Fatal("Read blocked for 10s while ResumeChild was blocked: Send held the controller lock across resume")
	}

	release()
	select {
	case err := <-sendDone:
		if err != nil {
			t.Fatalf("Send: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Send did not finish after the resume was released")
	}
}

// TestSendEnforcesConcurrencyLimit: delegate_send respects the running-child limit.
func TestSendEnforcesConcurrencyLimit(t *testing.T) {
	t.Parallel()
	driver := &blockingSpawnDriver{
		entered: make(chan struct{}, 4),
		release: make(chan struct{}),
	}
	c, err := New(controllerOptions(t, driver))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() {
		close(driver.release)
		_ = c.Close()
	}()

	idle, err := c.Start(context.Background(), StartRequest{
		Harness: "probe-harness", Name: "idle-first", Brief: "finish", RequestID: "req-idle", ParentTurnID: "t1",
	})
	if err != nil {
		t.Fatalf("Start idle: %v", err)
	}
	waitCtx := testContext(t)
	if rep, ok := c.Read(waitCtx, idle.Run); !ok || rep.Outcome == "" {
		t.Fatalf("idle child did not settle: %+v ok=%t", rep, ok)
	}
	for _, id := range []string{"req-run-1", "req-run-2"} {
		if _, err := c.Start(context.Background(), StartRequest{
			Harness: "probe-harness", Name: id, Brief: "hold", RequestID: id, ParentTurnID: "t1",
		}); err != nil {
			t.Fatalf("Start %s: %v", id, err)
		}
		<-driver.entered
	}

	_, err = c.Send(context.Background(), SendRequest{
		ChildID: idle.ChildID, AfterRun: idle.Run, Brief: "third concurrent", RequestID: "req-send-3rd", ParentTurnID: "t1",
	})
	if !isRefusal(err, RefusalConcurrencyLimit) {
		t.Fatalf("Send with 2 children running = %v, want %q", err, RefusalConcurrencyLimit)
	}
}

// TestSendReChecksAdmissionAfterResume: a post-resume refusal closes the resumed child.
func TestSendReChecksAdmissionAfterResume(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		fault func(*Controller)
		code  string
	}{
		{"shutdown begins", func(c *Controller) { c.BeginShutdown() }, RefusalShuttingDown},
		{"parent turn interrupted", func(c *Controller) { c.InterruptParentTurn("t-int") }, RefusalParentInterrupted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			base := controllerOptions(t, settledDriver{text: "generation one"})
			first, err := New(base)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			receipt := startProbe(t, first)
			if err := first.Close(); err != nil {
				t.Fatalf("close first: %v", err)
			}

			driver := newCloseTrackingResumeDriver()
			base.Driver = driver
			second, err := New(base)
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			defer func() { _ = second.Close() }()

			errCh := make(chan error, 1)
			go func() {
				_, sendErr := second.Send(context.Background(), SendRequest{
					ChildID: receipt.ChildID, AfterRun: receipt.Run, Brief: "follow up",
					RequestID: "req-admission-race", ParentTurnID: "t-int",
				})
				errCh <- sendErr
			}()
			<-driver.entered
			tc.fault(second)
			close(driver.release)

			err = <-errCh
			if !isRefusal(err, tc.code) {
				t.Fatalf("Send across %s = %v, want %q", tc.name, err, tc.code)
			}
			if got := driver.closedCount(receipt.ChildID); got != 1 {
				t.Fatalf("driver.Close calls for leaked resumed child = %d, want 1", got)
			}
		})
	}
}

// notInstalledDriver refuses every harness as not installed with a next step.
type notInstalledDriver struct {
	settledDriver
	nextStep string
}

func (d notInstalledDriver) CheckAdmission(context.Context, string) (LaunchCheck, error) {
	return LaunchCheck{State: LaunchNotInstalled, NextStep: d.nextStep}, nil
}

// TestStartNotInstalledRefusalCarriesTheDriversNextStep: the refusal answers
// not_installed and its message carries the driver's next step.
func TestStartNotInstalledRefusalCarriesTheDriversNextStep(t *testing.T) {
	t.Parallel()
	const sentinel = "NEXT-STEP-SENTINEL"
	c, err := New(controllerOptions(t, notInstalledDriver{nextStep: sentinel}))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	_, err = c.Start(testContext(t), StartRequest{
		Harness: "probe-harness", Name: "probe", Brief: "report something",
		RequestID: "req-not-installed", ParentTurnID: "t_probe",
	})
	var refusal *RefusalError
	if !errors.As(err, &refusal) || refusal.Code != RefusalNotInstalled {
		t.Fatalf("Start error = %v, want a %q refusal", err, RefusalNotInstalled)
	}
	if !strings.Contains(refusal.Message, sentinel) {
		t.Fatalf("refusal message %q does not carry the driver's next step", refusal.Message)
	}
}
