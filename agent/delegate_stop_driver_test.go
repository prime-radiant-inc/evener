package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func stopOwnershipHeld(stateDir, sessionID string) (apiHeld, livelockHeld bool, err error) {
	contender, err := llm.NewSessionOwnershipAPILogger(stateDir)
	if err != nil {
		return false, false, fmt.Errorf("ownership contender: %w", err)
	}
	defer func() { _ = contender.Close() }()
	switch err := contender.ReserveSession(sessionID); {
	case err == nil:
		if releaseErr := contender.ReleaseSession(sessionID); releaseErr != nil {
			return false, false, fmt.Errorf("release ownership probe: %w", releaseErr)
		}
	case errors.Is(err, llm.ErrAPILogTargetLocked):
		apiHeld = true
	default:
		return false, false, fmt.Errorf("reserve ownership probe: %w", err)
	}
	livelockHeld, _, err = schema.SessionLivelockHeld(stateDir, sessionID)
	if err != nil {
		return false, false, fmt.Errorf("probe session livelock: %w", err)
	}
	return apiHeld, livelockHeld, nil
}

func countDelegateDeliveryAcks(t *testing.T, stateDir, rootSessionID, deliveryID string) int {
	t.Helper()
	events, err := delegatestore.ReadEvents(schema.SessionDelegateJournalPath(stateDir, rootSessionID))
	if err != nil {
		t.Fatalf("read delegate journal: %v", err)
	}
	acks := 0
	for _, event := range events {
		if event.DeliveryAcknowledged != nil && event.DeliveryAcknowledged.DeliveryID == deliveryID {
			acks++
		}
	}
	return acks
}

// checkPublicTranscriptBytes verifies the public transcript equals the exact
// bytes pinned from the original file at the paused open.
func checkPublicTranscriptBytes(publicPath string, want []byte) error {
	got, err := os.ReadFile(publicPath)
	if err != nil {
		return fmt.Errorf("read public transcript: %w", err)
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("public transcript differs: got %d bytes, want %d", len(got), len(want))
	}
	return nil
}

// TestStopDriverColdDeliveryClose exercises the ordinary stop reconciliation
// driver outside the input loop. A pending report to an idle delegate parent
// has no resident receiver, so the driver plans and executes a cold transcript
// delivery itself. The test pauses that delivery at its real transcript open,
// holds the writer open until natural close releases both root locks, and
// requires the recorded delivery entry to remain exactly once before any retry
// and after recovery, independently of its journal acknowledgement.
func TestStopDriverColdDeliveryClose(t *testing.T) {
	// Not parallel: close cascade budget and the stop-join observer are shared.
	const (
		parentDelegate = "dlg_parent"
		childDelegate  = "dlg_child"
		stopTarget     = "dlg_stop"
		waitLimit      = 10 * time.Second
	)
	shortenCloseCascadeBudget(t, 500*time.Millisecond)
	stateDir := realTempDirForTest(t)
	workspace := realTempDirForTest(t)

	ownerLog, err := llm.NewSessionOwnershipAPILogger(stateDir)
	if err != nil {
		t.Fatalf("create session ownership logger: %v", err)
	}
	client := llm.NewClient()
	client.Use(ownerLog)
	client.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}})

	parentSessionID := "child-" + parentDelegate
	parentPath := transcriptPath(stateDir, parentSessionID)
	deliveryID := delegateDeliveryID(childDelegate, 1)
	attentionID := delegateAttentionID(deliveryID)

	type coldOpenObservation struct {
		path, sessionID, stack string
		fromDriver             bool
		prefix                 []byte
		pinned                 *os.File
		writer                 *transcript.Writer
		err                    error
	}
	opened := make(chan coldOpenObservation, 1)
	sendOpen := func(obs coldOpenObservation) {
		select {
		case opened <- obs:
		default:
		}
	}
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblockOpen := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(unblockOpen)

	records := make(chan transcript.Record, 4)

	open := func(path, sessionID string) (*transcript.Writer, []transcript.Entry, error) {
		w, entries, err := transcript.OpenWriterForSession(path, sessionID)
		if err != nil || sessionID != parentSessionID {
			return w, entries, err
		}
		stack := string(debug.Stack())
		fromDriver := strings.Contains(stack, "runStopReconcileDriver")
		pinned, pinErr := os.Open(path)
		if pinErr != nil {
			cause := errors.Join(w.Close(), fmt.Errorf("pin parent transcript: %w", pinErr))
			sendOpen(coldOpenObservation{err: cause})
			return nil, nil, cause
		}
		prefix, prefixErr := io.ReadAll(pinned)
		if prefixErr != nil {
			cause := errors.Join(w.Close(), pinned.Close(), fmt.Errorf("read pinned prefix: %w", prefixErr))
			sendOpen(coldOpenObservation{err: cause})
			return nil, nil, cause
		}
		w.OnRecorded(func(rec transcript.Record) {
			select {
			case records <- rec:
			default:
			}
		})
		sendOpen(coldOpenObservation{
			path:       path,
			sessionID:  sessionID,
			stack:      stack,
			fromDriver: fromDriver,
			prefix:     prefix,
			pinned:     pinned,
			writer:     w,
		})
		if !fromDriver {
			return nil, nil, errors.Join(w.Close(), pinned.Close(), errors.New("cold open outside the stop reconcile driver"))
		}
		select {
		case <-release:
		case <-time.After(waitLimit):
			return nil, nil, errors.Join(w.Close(), pinned.Close(), errors.New("cold open release timeout"))
		}
		return w, entries, nil
	}

	s, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(workspace), SessionConfig{
		StateDir:                stateDir,
		MaxSubagentDepth:        2,
		ForceRealIO:             true,
		AcquireSessionOwnership: ownerLog.ReserveSession,
		testOnly: testConfig{
			skipGitSnapshot:             true,
			minimalSystemPrompt:         true,
			sandboxProber:               bwrapCapableProber(workspace),
			delegateAttentionOpenWriter: open,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { _ = ownerLog.Close() })
	t.Cleanup(func() {
		if c := s.delegateController; c != nil && c.store != nil {
			_ = c.store.Close()
		}
	})
	previousObserver := ObserveCloseStopJoinBudget
	t.Cleanup(func() { ObserveCloseStopJoinBudget = previousObserver })
	t.Cleanup(s.Close)
	t.Cleanup(func() {
		unblockOpen()
		c := s.delegateController
		c.mu.Lock()
		driver := c.stopDriver
		c.mu.Unlock()
		if driver != nil {
			select {
			case <-driver.done:
			case <-time.After(waitLimit):
			}
		}
	})

	c := s.delegateController
	seedDelegateControllerIdle(t, c, parentDelegate, "")
	seedDelegateControllerIdle(t, c, childDelegate, parentDelegate)
	seedDelegateControllerIdle(t, c, stopTarget, "")
	for _, delegateID := range []string{parentDelegate, childDelegate, stopTarget} {
		transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{ID: "child-" + delegateID})
	}
	seedDelegateControllerDelivery(t, c, childDelegate)

	requireRootOwnership := func(when string, held bool) {
		t.Helper()
		api, livelock, err := stopOwnershipHeld(stateDir, s.ID())
		if err != nil {
			t.Fatal(err)
		}
		if api != held || livelock != held {
			t.Fatalf("root ownership %s: api=%t livelock=%t, want both held=%t", when, api, livelock, held)
		}
		t.Logf("root ownership %s: api=%t livelock=%t", when, api, livelock)
	}
	requireRootOwnership("before stop", true)

	stop, cancelPlan, plans, err := c.StopSubtreeAndDrive(context.Background(), rootDelegateActor(s.ID()), stopTarget)
	if err != nil {
		t.Fatalf("StopSubtreeAndDrive: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)
	if err := s.executeDelegateMutationPlans(plans); err != nil {
		t.Fatalf("execute stop admission plans: %v", err)
	}
	c.mu.Lock()
	driver := c.stopDriver
	c.mu.Unlock()
	if driver == nil || stop.requestSeq == 0 {
		t.Fatal("StopSubtreeAndDrive started no stop reconcile driver")
	}

	openObs := testwait.Receive(t, "stop driver cold open", opened)
	if openObs.err != nil {
		t.Fatal(openObs.err)
	}
	if openObs.path != parentPath || openObs.sessionID != parentSessionID {
		t.Fatalf("cold open target = (%q, %q), want (%q, %q)", openObs.path, openObs.sessionID, parentPath, parentSessionID)
	}
	if !openObs.fromDriver {
		t.Fatalf("cold open was not on the stop reconcile driver:\n%s", openObs.stack)
	}
	defer func() { _ = openObs.pinned.Close() }()

	stopDeadlines := make(chan time.Time, 1)
	ObserveCloseStopJoinBudget = func(stopDeadline, _ time.Time, _ time.Duration) {
		select {
		case stopDeadlines <- stopDeadline:
		default:
		}
	}

	// The stop deadline leaves time for a separate driver join. Keep the
	// cold open gated through both waits and the root's actual lock release.
	closeStart := time.Now()
	closeDone := make(chan time.Time, 1)
	go func() {
		s.Close()
		closeDone <- time.Now()
	}()

	var closeReturnedAt time.Time
	select {
	case closeReturnedAt = <-closeDone:
	case <-time.After(waitLimit):
		t.Fatal("root close exceeded its finite timeout")
	}
	select {
	case stopDeadline := <-stopDeadlines:
		if closeReturnedAt.Before(stopDeadline) {
			t.Fatal("root close returned before its stop deadline elapsed")
		}
	default:
		t.Fatal("root close returned before minting a stop-join deadline")
	}

	requireRootOwnership("after close with cold open paused", false)
	pausedAcks := countDelegateDeliveryAcks(t, stateDir, s.ID(), deliveryID)
	stat, err := openObs.writer.Stat()
	if err != nil {
		t.Fatalf("writer no longer open when root ownership released: %v; records=%d ack=%d", err, len(records), pausedAcks)
	}
	pinned, err := openObs.pinned.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(stat, pinned) || stat.Size() != int64(len(openObs.prefix)) {
		t.Fatalf("paused cold writer: same file=%t bytes=%d want=%d", os.SameFile(stat, pinned), stat.Size(), len(openObs.prefix))
	}
	if err := checkPublicTranscriptBytes(parentPath, openObs.prefix); err != nil {
		t.Fatalf("before releasing cold open: %v", err)
	}
	if len(records) != 0 || pausedAcks != 0 {
		t.Fatalf("before releasing cold open: records=%d ack=%d, want neither", len(records), pausedAcks)
	}
	if supervision.ChannelClosed(driver.done) {
		t.Fatal("stop driver ended before releasing cold open")
	}
	t.Logf("cold open %s on stop reconcile driver; close returned after %s; writer open bytes=%d records=%d ack=%d",
		parentSessionID, closeReturnedAt.Sub(closeStart).Round(time.Millisecond), stat.Size(), len(records), pausedAcks)
	unblockOpen()

	rec := testwait.Receive(t, "cold delivery record", records)
	if !rec.Recorded || rec.Length <= 0 {
		t.Fatalf("cold delivery recorded no entry: recorded=%t length=%d", rec.Recorded, rec.Length)
	}
	select {
	case <-driver.done:
	case <-time.After(waitLimit):
		t.Fatal("stop driver did not end after its cold open was released")
	}

	recordBytes := make([]byte, rec.Length)
	if _, err := openObs.pinned.ReadAt(recordBytes, rec.Offset); err != nil {
		t.Fatalf("read recorded bytes from pinned descriptor: %v", err)
	}
	if rec.Offset != int64(len(openObs.prefix)) {
		t.Fatalf("record offset = %d, want original prefix length %d", rec.Offset, len(openObs.prefix))
	}
	var recordedEntry transcript.Entry
	if err := json.Unmarshal(recordBytes, &recordedEntry); err != nil {
		t.Fatalf("decode pinned record: %v", err)
	}
	stableTurnID := rec.Turn.StableTurnID
	if stableTurnID == "" || recordedEntry.Turn.StableTurnID != stableTurnID || recordedEntry.Turn.AttentionID != attentionID {
		t.Fatalf("pinned record identity = stable:%q attention:%q, want stable:%q attention:%q",
			recordedEntry.Turn.StableTurnID, recordedEntry.Turn.AttentionID, stableTurnID, attentionID)
	}
	expected := append(append([]byte(nil), openObs.prefix...), recordBytes...)
	requirePublic := func(what string) {
		t.Helper()
		if err := checkPublicTranscriptBytes(parentPath, expected); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	requirePublic("before replay")
	acks := countDelegateDeliveryAcks(t, stateDir, s.ID(), deliveryID)

	recoveryWriter, entries, err := transcript.OpenWriterForSession(parentPath, parentSessionID)
	if err != nil {
		t.Fatalf("recovery open parent transcript: %v", err)
	}
	if err := recoveryWriter.Close(); err != nil {
		t.Fatalf("close recovery writer: %v", err)
	}
	if len(entries) != 1 || entries[0].Turn.AttentionID != attentionID || entries[0].Turn.StableTurnID != stableTurnID {
		t.Fatalf("recovered entries = %d, want the single attention %q stable turn %q", len(entries), attentionID, stableTurnID)
	}
	requirePublic("after recovery")

	fold, err := attentionfold.Read(parentPath, parentSessionID)
	if err != nil {
		t.Fatalf("read recovered attention fold: %v", err)
	}
	content, ok := fold.Content[attentionID]
	if !ok {
		t.Fatalf("recovered attention fold missing %q", attentionID)
	}
	appended, err := delivery.AppendColdNotification(parentPath, parentSessionID, attentionID, content.Text(), time.Unix(200, 0).UTC(), transcript.OpenWriterForSession)
	if err != nil || appended {
		t.Fatalf("idempotent retry = appended:%t err:%v, want no-op", appended, err)
	}
	requirePublic("after idempotent retry")

	if acks != 1 {
		t.Fatalf("delegate delivery acknowledgements = %d, want 1", acks)
	}
	requireRootOwnership("after driver completion", false)
	t.Logf("verified pinned record stableID=%q attentionID=%q offset=%d length=%d bytes=%d before replay, after recovery and after idempotent retry; ack=%d",
		stableTurnID, attentionID, rec.Offset, rec.Length, len(expected), acks)
}

// refuseDelegateEvents makes c's journal refuse every batch that holds an event
// of kind until the returned heal runs.
func refuseDelegateEvents(c *delegateTreeController, kind delegatestore.EventKind) (heal func()) {
	set := func(fault func([]delegatestore.Event) error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.appendFault = fault
	}
	set(func(events []delegatestore.Event) error {
		if slices.ContainsFunc(events, func(e delegatestore.Event) bool { return e.Kind == kind }) {
			return syscall.ENOSPC
		}
		return nil
	})
	return func() { set(nil) }
}

// replaceWithDirectory puts a directory in the place of the file at path until
// the returned restore runs.
func replaceWithDirectory(t *testing.T, path string) (restore func()) {
	t.Helper()
	if err := errors.Join(os.Rename(path, path+".aside"), os.Mkdir(path, 0o700)); err != nil {
		t.Fatalf("replace %s: %v", path, err)
	}
	return func() {
		if err := errors.Join(os.Remove(path), os.Rename(path+".aside", path)); err != nil {
			t.Errorf("restore %s: %v", path, err)
		}
	}
}

// stopDriverEnd waits for the driver of c's pending stop to end and returns it.
func stopDriverEnd(t *testing.T, c *delegateTreeController) *delegateStopDriver {
	t.Helper()
	c.mu.Lock()
	driver := c.stopDriver
	c.mu.Unlock()
	select {
	case <-driver.done:
	case <-time.After(30 * time.Second):
		t.Fatal("the stop's driver never ended")
	}
	return driver
}

// stopUnsettledDelegate stops u's delegate the way job_stop does.
func stopUnsettledDelegate(t *testing.T, u *unsettledDelegate) delegateStopResult {
	t.Helper()
	stop, cancelPlan, plans, err := u.s.delegateController.StopSubtreeAndDrive(context.Background(), rootDelegateActor(u.s.id), u.delegateID)
	if err != nil {
		t.Fatalf("StopSubtreeAndDrive: %v", err)
	}
	if err := u.s.executeDelegateMutationPlans(plans); err != nil {
		t.Fatalf("execute the stop's plans: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)
	return stop
}

// A stop whose reconciliation fails goes on by itself once what failed works
// again: the stopped run ends once, its owner hears of it once, other delegates
// can be stopped again and the daemon can retire. Whoever waits for the driver
// hears of its failure at once.
func TestDelegateStopDriverGoesOnOnceItsFailurePasses(t *testing.T) {
	t.Parallel()
	for name, fail := range map[string]func(*testing.T, *unsettledDelegate) (heal func()){
		"the stopped run's end": func(_ *testing.T, u *unsettledDelegate) func() {
			return refuseDelegateEvents(u.s.delegateController, delegatestore.EventDelegateRunFinished)
		},
		"the stop's completion": func(_ *testing.T, u *unsettledDelegate) func() {
			return refuseDelegateEvents(u.s.delegateController, delegatestore.EventDelegateSubtreeStopCompleted)
		},
		"the discard of owed attention": func(t *testing.T, u *unsettledDelegate) func() {
			if appended, err := u.child.appendDelegateNotificationDurably("attention:owed", "inspect"); err != nil || !appended {
				t.Fatalf("append attention = %t, %v", appended, err)
			}
			return refuseDelegateEvents(u.s.delegateController, delegatestore.EventDelegateAttentionResolved)
		},
		"the stopped transcript": func(t *testing.T, u *unsettledDelegate) func() {
			return replaceWithDirectory(t, transcriptPath(u.s.stateDir, u.child.ID()))
		},
		"a lost shell command's repair": func(t *testing.T, u *unsettledDelegate) func() {
			started := u.clock.Now()
			if err := u.child.jobManager.store.Append(jobstore.Event{
				Kind: jobstore.EventJobStarted, TS: started, StartedAt: &started, JobID: "job_lost", Type: jobstore.JobShell, OwnerSessionID: u.child.ID(),
			}); err != nil {
				t.Fatalf("append the lost command: %v", err)
			}
			// Once the run has ended, the repair is the next to read the clock:
			// it finds the journal gone that its evidence came from.
			c := u.s.delegateController
			c.mu.Lock()
			defer c.mu.Unlock()
			now := c.now
			restore := func() { t.Error("the stop never came to the repair") }
			replaced := false
			c.now = func() time.Time {
				if !replaced && len(u.finishes(t)) != 0 {
					replaced = true
					restore = replaceWithDirectory(t, filepath.Join(jobsDir(u.s.stateDir, u.child.ID()), "jobs.jsonl"))
				}
				return now()
			}
			return func() { restore() }
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			u := newUnsettledDelegate(t, delegatestore.EventDelegateTerminalPrepared)
			u.full.Store(false)
			c := u.s.delegateController
			seedDelegateControllerIdle(t, c, "dlg_other", "")
			heal := fail(t, u)
			drainWarningEvents(u.s.Events())

			stop := stopUnsettledDelegate(t, u)
			failed := stopDriverEnd(t, c)
			if failed.err == nil || supervision.ChannelClosed(stop.done) {
				t.Fatalf("driver error = %v, stop done = %t; want the failure and a pending stop", failed.err, supervision.ChannelClosed(stop.done))
			}
			t.Logf("the driver failed with %v", failed.err)
			var warnings int
			testwait.Until(t, "the failure's warning", func() bool {
				warnings += len(drainWarningEvents(u.s.Events()))
				return warnings != 0
			})
			for range 3 {
				u.retry()
				next := stopDriverEnd(t, c)
				if next == failed || next.err == nil {
					t.Fatalf("driver after one longest pause = %p (error %v), want one that followed %p and failed", next, next.err, failed)
				}
				failed = next
			}
			if warnings += len(drainWarningEvents(u.s.Events())); warnings != 1 {
				t.Fatalf("warnings = %d, want the first failure's alone", warnings)
			}
			other := func() (delegateStopResult, error) {
				result, _, _, err := c.StopSubtreeAndDrive(context.Background(), rootDelegateActor(u.s.id), "dlg_other")
				return result, err
			}
			if _, err := other(); !errors.Is(err, errDelegateTargetBusy) {
				t.Fatalf("another delegate's stop meanwhile = %v, want busy", err)
			}
			if blockers := delegateOwnerBlockers(c); len(blockers) == 0 {
				t.Fatal("the pending stop does not hold the daemon")
			}

			heal()
			u.retry()
			if driver := stopDriverEnd(t, c); driver.err != nil || !supervision.ChannelClosed(stop.done) {
				t.Fatalf("driver error = %v, stop done = %t; want the stop complete", driver.err, supervision.ChannelClosed(stop.done))
			}
			if got := u.finishes(t); len(got) != 1 || got[0].Outcome.Status != delegatestore.OutcomeStopped {
				t.Fatalf("finishes = %#v, want the stop's alone", got)
			}
			testwait.Until(t, "the report's acknowledgment", func() bool {
				return len(delegateAggregateSnapshot(t, c, u.delegateID).PendingDeliveries) == 0
			})
			if got := u.reports(t); got != 1 {
				t.Fatalf("reports in the parent's transcript = %d, want 1", got)
			}
			assertStartAdmitted(t, c, u.delegateID, "after its stop completed")
			if blockers := delegateOwnerBlockers(c); len(blockers) != 0 {
				t.Fatalf("delegates that hold the daemon after the stop = %v, want none", blockers)
			}
			result, err := other()
			if err != nil {
				t.Fatalf("another delegate's stop afterwards: %v", err)
			}
			if driver := stopDriverEnd(t, c); driver.err != nil || !supervision.ChannelClosed(result.done) {
				t.Fatalf("another delegate's stop did not complete: %v", driver.err)
			}
		})
	}
}

// delegateOwnerBlockers returns what in c keeps the daemon from retiring.
func delegateOwnerBlockers(c *delegateTreeController) []RetirementBlocker {
	c.mu.Lock()
	defer c.mu.Unlock()
	members := make(map[string]struct{}, len(c.durable))
	for id := range c.durable {
		members[id] = struct{}{}
	}
	blockers, _, _, _, _ := c.retirementOwnerScanLocked(members)
	return blockers
}

// A close takes a stop over that waits for its next driver: the stop completes
// with the close, and no driver follows it.
func TestDelegateStopDriverRetryEndsWithItsSession(t *testing.T) {
	t.Parallel()
	u := newUnsettledDelegate(t, delegatestore.EventDelegateTerminalPrepared)
	u.full.Store(false)
	c := u.s.delegateController
	heal := refuseDelegateEvents(c, delegatestore.EventDelegateRunFinished)
	stop := stopUnsettledDelegate(t, u)
	stopDriverEnd(t, c)
	heal()

	u.s.Close()
	if !supervision.ChannelClosed(stop.done) {
		t.Fatal("the close left the stop pending")
	}
	u.retry()
	c.mu.Lock()
	driver := c.stopDriver
	c.mu.Unlock()
	if driver != nil {
		t.Fatalf("driver after the close = %#v, want none", driver)
	}
	if got := u.finishes(t); len(got) != 1 || got[0].Outcome.Status != delegatestore.OutcomeStopped {
		t.Fatalf("finishes = %#v, want the stop's alone", got)
	}
}

// A pass that fails after it planned a delivery leaves that delivery to the next
// pass.
func TestDelegateStopPassThatFailsKeepsTheDeliveriesItPlanned(t *testing.T) {
	t.Parallel()
	f := newStrandedStopFixture(t, strandedStopOptions{updates: 1, retryable: true, topLevel: true, realRoot: true, otherPending: true})
	c := f.controller
	heal := refuseDelegateEvents(c, delegatestore.EventDelegateSubtreeStopCompleted)
	if err := f.drain(t, 30*time.Second); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("stop drain error = %v, want the refused completion", err)
	}
	c.mu.Lock()
	claims := len(c.deliveryClaims)
	c.mu.Unlock()
	if claims != 0 {
		t.Fatalf("delivery claims the failed pass kept = %d, want none", claims)
	}
	heal()
	if err := f.drain(t, 30*time.Second); err != nil {
		t.Fatalf("stop drain after the journal recovered: %v", err)
	}
	if other := delegateDeliveryID("dlg_other", 1); !f.acknowledged(t)[other] {
		t.Fatalf("delivery %q was never made", other)
	}
}

// seedStopAttentionMembers seeds the member tree a scoped stop reads
// attention for, leaving each delegate idle.
func seedStopAttentionMembers(t *testing.T, c *delegateTreeController) {
	t.Helper()
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerIdle(t, c, "dlg_child", "dlg_target")
	seedDelegateControllerIdle(t, c, "dlg_unrelated", "")
}

// A root's stop must not repeatedly parse every unrelated root's transcript.
// The general reconciliation path still validates the full attention set.
func TestDelegateStopDrainScopesAttentionToMembers(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedStopAttentionMembers(t, c)
	unrelatedPath := filepath.Join(c.stateDir, schema.SessionsSubdir, "child-dlg_unrelated.transcript.jsonl")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_target", "target-attention")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_child", "child-attention")
	// A complete invalid record makes an unwanted read observable, without
	// timing assertions or replacing transcript/reconciliation internals.
	corrupt := []byte("not-json\n")
	if err := os.WriteFile(unrelatedPath, corrupt, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements()); err == nil {
		t.Fatal("general reconciliation omitted unrelated corrupt attention")
	}
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatal(err)
	}
	stop := c.stopForResult(result)
	if err := c.drainStopForClose(context.Background(), stop); err != nil {
		t.Fatalf("stop read attention outside its subtree: %v", err)
	}
	c.mu.Lock()
	aggregates := make(map[string]*delegatestore.Aggregate, 3)
	for _, id := range []string{"dlg_target", "dlg_child", "dlg_unrelated"} {
		aggregates[id] = c.durable[id]
	}
	c.mu.Unlock()
	for _, input := range []struct{ id, attentionID string }{{"dlg_target", "target-attention"}, {"dlg_child", "child-attention"}} {
		aggregate := aggregates[input.id]
		if aggregate == nil {
			t.Fatalf("stop dropped delegate %q from the journal", input.id)
		}
		if _, resolved := aggregate.ResolvedAttention[input.attentionID]; !resolved {
			t.Fatalf("stop left member attention %q unresolved in delegatestore", input.attentionID)
		}
		for _, row := range aggregate.PendingAttention {
			if row.AttentionID == input.attentionID {
				t.Fatalf("stop left member attention %q pending in delegatestore", input.attentionID)
			}
		}
		if aggregate.NeedsAttention {
			t.Fatalf("stop left delegate %q needing attention", input.id)
		}
	}
	if c.stop != nil {
		t.Fatal("stop did not complete")
	}
	if a := aggregates["dlg_unrelated"]; a == nil || a.Phase != delegatestore.PhaseIdle || !a.Resumable {
		t.Fatal("stop changed unrelated delegate status")
	}
	got, err := os.ReadFile(unrelatedPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, corrupt) {
		t.Fatal("stop modified unrelated transcript")
	}
	if _, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements()); err == nil {
		t.Fatal("general reconciliation no longer checks unrelated attention")
	}
}

func TestDelegateStopDrainStillCollectsAllShellEvidence(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 2, 1)
	seedDelegateControllerIdle(t, c, "dlg_target", "")
	seedDelegateControllerIdle(t, c, "dlg_unrelated", "")
	storePath := filepath.Join(jobsDir(c.stateDir, "child-dlg_unrelated"), "jobs.jsonl")
	if err := os.MkdirAll(filepath.Dir(storePath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(storePath, []byte("not-json\n"), 0600); err != nil {
		t.Fatal(err)
	}
	result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.drainStopForClose(context.Background(), c.stopForResult(result)); err == nil {
		t.Fatal("stop omitted unrelated shell evidence")
	}
}

func TestDelegateStopReconcileRejectsScopedEvidence(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*delegateTreeController, *delegateReconcileEvidence)
	}{
		{"request sequence mismatch", func(_ *delegateTreeController, evidence *delegateReconcileEvidence) {
			evidence.stopRequestSeq++
		}},
		{"same count different member", func(_ *delegateTreeController, evidence *delegateReconcileEvidence) {
			delete(evidence.attention, "dlg_child")
			evidence.attention["dlg_unrelated"] = nil
		}},
		{"missing member", func(_ *delegateTreeController, evidence *delegateReconcileEvidence) {
			delete(evidence.attention, "dlg_child")
		}},
		{"stale evidence version", func(c *delegateTreeController, _ *delegateReconcileEvidence) {
			c.mu.Lock()
			c.evidenceVersion++
			c.mu.Unlock()
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, storePath := newDelegateControllerTestHarness(t, 2, 1)
			seedStopAttentionMembers(t, c)
			writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_child", "child-attention")
			result, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
			if err != nil {
				t.Fatal(err)
			}
			stop := c.stopForResult(result)
			requirements, current := c.stopReconcileRequirements(stop)
			if !current || requirements.stopRequestSeq == 0 || requirements.stopRequestSeq != stop.requestSeq {
				t.Fatal("requirements are not bound to the current stop")
			}
			evidence, err := collectDelegateReconcileEvidence(c.stateDir, requirements)
			if err != nil {
				t.Fatal(err)
			}
			if len(evidence.shells) != 3 || len(evidence.attention) != 2 {
				t.Fatal("scoped evidence omitted shells or included unrelated attention")
			}
			if _, included := evidence.attention["dlg_unrelated"]; included {
				t.Fatal("scoped evidence included unrelated attention")
			}
			test.change(c, &evidence)
			before := cloneDelegateControllerState(t, c.durable)
			if !reflect.DeepEqual(c.durable, before) {
				t.Fatal("snapshot differs before Reconcile")
			}
			beforeBytes := readDelegateControllerFile(t, storePath)
			beforeVersion := c.evidenceVersion
			plans, err := c.Reconcile(evidence)
			if !errors.Is(err, errDelegateTargetBusy) || !reflect.DeepEqual(plans, delegateMutationPlans{}) {
				t.Fatalf("invalid scoped evidence: error=%v plans=%#v", err, plans)
			}
			if c.stop != stop || delegateStopDone(stop) || c.evidenceVersion != beforeVersion || !reflect.DeepEqual(c.durable, before) || !bytes.Equal(readDelegateControllerFile(t, storePath), beforeBytes) {
				t.Fatal("rejected scoped evidence changed controller or durable state")
			}
			// Fresh, complete evidence must reach the scoped attention branch,
			// proving rejection above is not an invalid fixture or blanket refusal.
			requirements, current = c.stopReconcileRequirements(stop)
			if !current {
				t.Fatal("rejection displaced the active stop")
			}
			evidence, err = collectDelegateReconcileEvidence(c.stateDir, requirements)
			if err != nil {
				t.Fatal(err)
			}
			plans, err = c.Reconcile(evidence)
			if err != nil || len(plans.attention) != 1 || plans.attention[0].delegateID != "dlg_child" || plans.attention[0].attentionID != "child-attention" {
				t.Fatalf("fresh scoped evidence: error=%v attention=%#v", err, plans.attention)
			}
		})
	}
}
