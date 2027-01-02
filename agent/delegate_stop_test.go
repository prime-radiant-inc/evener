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
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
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
			if err := u.child.jobManager.Store().Append(jobstore.Event{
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
					restore = replaceWithDirectory(t, filepath.Join(jobmgr.JobsDir(u.s.stateDir, u.child.ID()), "jobs.jsonl"))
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
	storePath := filepath.Join(jobmgr.JobsDir(c.stateDir, "child-dlg_unrelated"), "jobs.jsonl")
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

// startDelegateCommand starts a command the way a running helper does, with a
// receipt for its process in the tree's controller.
func startDelegateCommand(t *testing.T, jm *jobmgr.Manager, jobID string) *job.Run {
	t.Helper()
	jm.SetTestHooks(jobmgr.TestHooks{NewJobID: func(string) (string, error) { return jobID, nil }})
	createDelegateShell(t, jm, jobID)
	_, _, begin := jm.TestCurrentJobParent()
	receipt, err := begin(jobID)
	if err != nil {
		t.Fatalf("begin the receipt of %s: %v", jobID, err)
	}
	if err := receipt.Commit(func() {}); err != nil {
		t.Fatalf("commit the receipt of %s: %v", jobID, err)
	}
	var run *job.Run
	jm.TestMutateRun(jobID, func(r *job.Run) {
		r.DelegateShell = receipt
		run = r
	})
	return run
}

func delegateJournalEvents(t *testing.T, jm *jobmgr.Manager) []jobstore.Event {
	t.Helper()
	events, err := jobstore.ReadEvents(filepath.Join(jm.Dir(), "jobs.jsonl"))
	if err != nil {
		t.Fatalf("read the journal of %s: %v", jm.SessionID(), err)
	}
	return events
}

// requireOneWriter fails when the numbers of a journal do not rise from record
// to record, which only a second writer can cause.
func requireOneWriter(t *testing.T, jms ...*jobmgr.Manager) {
	t.Helper()
	for _, jm := range jms {
		last := int64(0)
		for _, event := range delegateJournalEvents(t, jm) {
			if event.Seq <= last {
				t.Fatalf("journal of %s: %s of %s has number %d after %d", jm.SessionID(), event.Kind, event.JobID, event.Seq, last)
			}
			last = event.Seq
		}
	}
}

// recordedEnds lists every end the journal holds for the job.
func recordedEnds(t *testing.T, jm *jobmgr.Manager, jobID string) []jobstore.Status {
	t.Helper()
	var ends []jobstore.Status
	for _, event := range delegateJournalEvents(t, jm) {
		if event.Kind == jobstore.EventJobFinished && event.JobID == jobID {
			ends = append(ends, event.Status)
		}
	}
	return ends
}

// reconcileStopOnce runs one pass of the stop's drain.
func reconcileStopOnce(t *testing.T, c *delegateTreeController, stop *delegateStopState) {
	t.Helper()
	requirements, current := c.stopReconcileRequirements(stop)
	if !current {
		t.Fatal("the stop is over")
	}
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, requirements)
	if err != nil {
		t.Fatalf("collect the stop's evidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if plans.retirementRelease != nil {
		defer plans.retirementRelease()
	}
	if err != nil {
		t.Fatalf("reconcile the stop: %v", err)
	}
	for _, plan := range plans.shellRepairs {
		if err := executeDelegateShellRepair(plan, c.now()); err != nil {
			t.Fatalf("repair the journal of %s: %v", plan.delegateID, err)
		}
	}
}

func beginDelegateStop(t *testing.T, tree *delegateShellTree, id string) *delegateStopState {
	t.Helper()
	result, _, _, err := tree.controller.StopSubtree(rootDelegateActor(tree.root.ID()), id)
	if err != nil {
		t.Fatalf("stop %s: %v", id, err)
	}
	stop := tree.controller.stopForResult(result)
	if stop == nil {
		t.Fatalf("stop of %s is not under way", id)
	}
	return stop
}

func TestStoppingAHelperLeavesTheCommandsOfOthersRunning(t *testing.T) {
	tree := newDelegateShellTree(t)
	seedDelegateControllerIdle(t, tree.controller, "dlg_other", "")
	answered := startDelegateCommand(t, tree.childJM, "job_answered")
	code := 0
	// The helper has this command's whole result already, so no notice is due.
	if err := tree.childJM.FinalizeKeptSync(answered, jobstore.StatusCompleted, "exit_zero", &code); err != nil {
		t.Fatalf("finish the answered command: %v", err)
	}
	startDelegateCommand(t, tree.childJM, "job_of_child")
	startDelegateCommand(t, tree.grandJM, "job_of_grandchild")
	journals := []*jobmgr.Manager{tree.childJM, tree.grandJM}
	before := [][]jobstore.Event{delegateJournalEvents(t, tree.childJM), delegateJournalEvents(t, tree.grandJM)}

	stop := beginDelegateStop(t, tree, "dlg_other")
	if err := tree.controller.drainStop(context.Background(), stop, nil); err != nil {
		t.Fatalf("drain the stop: %v", err)
	}

	for i, jm := range journals {
		if after := delegateJournalEvents(t, jm); !reflect.DeepEqual(after, before[i]) {
			t.Errorf("the stop of another helper wrote to the journal of %s: %+v", jm.SessionID(), after[len(before[i]):])
		}
	}
	finishDelegateShell(t, tree.grandJM, "job_of_grandchild")
	finishDelegateShell(t, tree.childJM, "job_of_child")
	requireOneWriter(t, tree.childJM, tree.grandJM)
	for _, end := range []struct {
		jm    *jobmgr.Manager
		jobID string
	}{{tree.childJM, "job_of_child"}, {tree.childJM, "job_of_grandchild"}, {tree.grandJM, "job_of_grandchild"}} {
		if ends := recordedEnds(t, end.jm, end.jobID); !reflect.DeepEqual(ends, []jobstore.Status{jobstore.StatusCompleted}) {
			t.Errorf("journal of %s: ends of %s = %v, want the one it had", end.jm.SessionID(), end.jobID, ends)
		}
	}
}

func TestStoppingAHelperSettlesEachCommandBelowItOnce(t *testing.T) {
	tree := newDelegateShellTree(t)
	c := tree.controller
	startDelegateCommand(t, tree.childJM, "job_stopped")
	startDelegateCommand(t, tree.grandJM, "job_completed")

	stop := beginDelegateStop(t, tree, "dlg_child")
	reconcileStopOnce(t, c, stop) // both processes still run

	finishDelegateShell(t, tree.grandJM, "job_completed")
	reconcileStopOnce(t, c, stop)
	if err := tree.childJM.Finalize("job_stopped", jobstore.StatusStopped, "cancelled", nil); err != nil {
		t.Fatalf("finish the stopped command: %v", err)
	}
	for _, id := range []string{"dlg_grandchild", "dlg_child"} {
		if _, err := c.FinishGeneration(delegateLease{delegateID: id, generation: 1}, delegateFinish{}); err != nil {
			t.Fatalf("finish the run of %s: %v", id, err)
		}
	}
	if err := c.drainStop(context.Background(), stop, nil); err != nil {
		t.Fatalf("drain the stop: %v", err)
	}

	requireOneWriter(t, tree.childJM, tree.grandJM)
	for _, end := range []struct {
		jm     *jobmgr.Manager
		jobID  string
		status jobstore.Status
		reason string
	}{
		{tree.childJM, "job_stopped", jobstore.StatusStopped, "cancelled"},
		{tree.childJM, "job_completed", jobstore.StatusCompleted, "exit_zero"},
		{tree.grandJM, "job_completed", jobstore.StatusCompleted, "exit_zero"},
	} {
		if ends := recordedEnds(t, end.jm, end.jobID); !reflect.DeepEqual(ends, []jobstore.Status{end.status}) {
			t.Errorf("journal of %s: ends of %s = %v, want one", end.jm.SessionID(), end.jobID, ends)
		}
		if rec := loadStableShellRecord(t, end.jm, end.jobID); rec.Status != end.status || rec.Reason != end.reason {
			t.Errorf("journal of %s: %s ended %s/%s, want %s/%s", end.jm.SessionID(), end.jobID, rec.Status, rec.Reason, end.status, end.reason)
		}
	}
}

// A command is admitted before its job is known, and its parent's journal can
// hold the start by then.
func TestStoppingAHelperWaitsForACommandThatIsStarting(t *testing.T) {
	tree := newDelegateShellTree(t)
	c := tree.controller
	_, _, begin := tree.grandJM.TestCurrentJobParent()
	receipt, err := begin("job_starting")
	if err != nil {
		t.Fatalf("begin the receipt: %v", err)
	}
	tree.grandJM.SetTestHooks(jobmgr.TestHooks{NewJobID: func(string) (string, error) { return "job_starting", nil }})
	createDelegateShell(t, tree.grandJM, "starting")
	before := delegateJournalEvents(t, tree.childJM)

	stop := beginDelegateStop(t, tree, "dlg_child")
	reconcileStopOnce(t, c, stop)
	if after := delegateJournalEvents(t, tree.childJM); !reflect.DeepEqual(after, before) {
		t.Fatalf("the stop settled a command that is starting: %+v", after[len(before):])
	}
	receipt.Abort()
}

func TestStoppingAHelperKeepsTheOneWriterOfALiveJournal(t *testing.T) {
	tree := newDelegateShellTree(t)
	c := tree.controller
	startDelegateCommand(t, tree.childJM, "job_running")
	// The helper that ran this one is gone, and nothing will report its end.
	started := c.now()
	if err := tree.childJM.ForwardEvent(jobstore.Event{
		Kind: jobstore.EventJobStarted, TS: started, JobID: "job_lost", Type: jobstore.JobShell,
		OwnerSessionID: "child-dlg_gone", ParentDelegateID: "dlg_gone", StartedAt: &started,
	}); err != nil {
		t.Fatalf("record the lost command: %v", err)
	}

	stop := beginDelegateStop(t, tree, "dlg_child")
	reconcileStopOnce(t, c, stop)
	if rec := loadStableShellRecord(t, tree.childJM, "job_lost"); !rec.Status.IsTerminal() {
		t.Fatalf("the lost command is %s after the stop, want an end", rec.Status)
	}
	finishDelegateShell(t, tree.childJM, "job_running")
	requireOneWriter(t, tree.childJM)
	if ends := recordedEnds(t, tree.childJM, "job_running"); !reflect.DeepEqual(ends, []jobstore.Status{jobstore.StatusCompleted}) {
		t.Fatalf("ends of the running command = %v, want the one it had", ends)
	}
}

// A construct failure that races a stop settles the delegate as stopped, and
// failCommittedStart takes its stop-won exit. Nothing else ever disposes what
// the isolation step built for the construction: the lane's clone environment
// (whose scratch the construction's own git snapshot mints) and the isolation
// worktree itself. That exit has to run the isolation cleanup like every other
// failure exit, or a stop that lands mid-construct leaves a directory, a held
// lease, and a registered lane behind.
func TestDelegateResourceCreate_StopWinningConstructFailureCleansIsolation(t *testing.T) {
	r := newWorktreeRepo(t)
	root := r.s
	ctx := context.Background()
	runtime, reservation, project := reserveWorktreeIsolatedDelegate(t, root, "stop mid-construct")
	isolation, err := runtime.prepareIsolation(ctx, reservation, project, nil)
	if err != nil {
		t.Fatalf("prepareIsolation: %v", err)
	}
	if !isolation.ownsFreshEnv || isolation.worktreePath == "" || !worktree.CheckoutPresent(isolation.worktreePath) {
		t.Fatalf("isolation = %+v, want an owned lane clone on a present worktree", isolation)
	}
	// The construction's git snapshot is what mints the lane clone's scratch;
	// one command on the clone stands in for it.
	lane, ok := isolation.env.(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatalf("isolation env = %T, want a local environment", isolation.env)
	}
	if _, err := lane.ExecCommand(ctx, "true", 5000, "", nil); err != nil {
		t.Fatalf("ExecCommand on the lane clone: %v", err)
	}
	scratch := lane.SessionScratchDir()
	if scratch == "" {
		t.Fatal("the lane clone minted no session scratch, so there is nothing to clean up")
	}
	t.Cleanup(func() { _ = os.RemoveAll(scratch) })
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	_, cancelPlan, _, err := root.delegateController.StopSubtree(rootDelegateActor(root.ID()), started.lease.delegateID)
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)

	constructErr := errors.New("construct failed under the stop")
	result := runtime.failCommittedStart(started, isolation, nil, false, constructErr, "construction_failed")

	if !errors.Is(result.Err, constructErr) {
		t.Fatalf("failed create error = %v, want the construct failure %v", result.Err, constructErr)
	}
	// The stop won: the generation settled as stopped with resumability retained,
	// where a plain construct failure would have closed it.
	aggregate := delegateAggregateSnapshot(t, root.delegateController, started.lease.delegateID)
	if !aggregate.Resumable || aggregate.CurrentRunOpen {
		t.Fatalf("stop-racing delegate = %#v, want settled with durable resumability retained", aggregate)
	}
	// The stopped delegate stays resumable, so its named scratch is kept for
	// that resume and its root's archive.
	if _, err := os.Stat(scratch); err != nil {
		t.Errorf("the stop-won construct failure removed the resumable delegate's scratch %s: %v", scratch, err)
	}
	if worktree.CheckoutPresent(isolation.worktreePath) {
		t.Errorf("the isolation lane %s survived the stop-won construct failure", isolation.worktreePath)
	}
}

// Stopping a subagent ends that subagent's own run and nothing else (S6,
// Jesse's ruling): its run context is cancelled, while a subagent it started
// keeps running under a context of its own.
func TestUserStopCancelsOnlyTheTargetsRun(t *testing.T) {
	root := newTestSession(t)
	parentSession := newTestSession(t)
	childSession := newTestSession(t)
	parentCtx, cancelParent := context.WithCancel(context.Background())
	defer cancelParent()
	childCtx, cancelChild := context.WithCancel(context.Background())
	defer cancelChild()
	parent := &subagent{id: "child-session-a", sess: parentSession, running: true, cancel: cancelParent}
	child := &subagent{id: "child-session-b", sess: childSession, running: true, cancel: cancelChild}
	root.subagents.track(parent)
	parentSession.subagents.track(child)

	if found := root.subagentForChild("child-session-b"); found != child {
		t.Fatalf("subagentForChild found %p, want the nested subagent %p", found, child)
	}
	if _, got := root.subagentForChild("child-session-a").requestRunCancel(true); got != nil {
		t.Fatalf("requestRunCancel = %v, want the run stopping", got)
	}
	if parentCtx.Err() == nil {
		t.Fatal("the target's run context is still live")
	}
	if childCtx.Err() != nil {
		t.Fatal("stopping the target cancelled the subagent it started")
	}
	parent.mu.Lock()
	requested := parent.cancelRequested
	parent.mu.Unlock()
	child.mu.Lock()
	childRequested := child.cancelRequested
	child.mu.Unlock()
	if !requested || childRequested {
		t.Fatalf("cancelRequested target=%v child=%v, want only the target", requested, childRequested)
	}
}

// A run that is not running, or is already settling, has nothing to stop.
func TestUserStopRefusesARunThatIsNotRunning(t *testing.T) {
	idle := &subagent{id: "idle"}
	if _, err := idle.requestRunCancel(true); !errors.Is(err, errSubagentNotRunning) {
		t.Fatalf("idle requestRunCancel = %v, want errSubagentNotRunning", err)
	}
	settling := &subagent{id: "settling", running: true, settlementClaimed: true}
	if _, err := settling.requestRunCancel(true); !errors.Is(err, errSubagentSettling) {
		t.Fatalf("settling requestRunCancel = %v, want errSubagentSettling", err)
	}
	// A second stop while the first is still unwinding the run finds it
	// already stopping, so a retry answers notRunning rather than stopping.
	_, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopping := &subagent{id: "stopping", running: true, cancel: cancel}
	if _, err := stopping.requestRunCancel(true); err != nil {
		t.Fatalf("first requestRunCancel = %v", err)
	}
	if _, err := stopping.requestRunCancel(true); !errors.Is(err, errSubagentSettling) {
		t.Fatalf("repeated requestRunCancel = %v, want errSubagentSettling", err)
	}
}

// requestRunCancel captures the run's own done channel under the same lock
// as its admission check, so a caller cannot be handed a channel a
// concurrent run reset invalidates between the check and the wait. Found by
// RoboRev on this PR: the caller used to read sub.done separately, before
// this admission check, which can race a settle-and-resume in between.
func TestRequestRunCancelReturnsTheAdmittedRunsDoneChannelAtomically(t *testing.T) {
	original := make(chan struct{})
	sub := &subagent{id: "atomic", running: true, done: original, cancel: func() {}}
	done, err := sub.requestRunCancel(false)
	if err != nil {
		t.Fatalf("requestRunCancel = %v", err)
	}
	if done != original {
		t.Fatal("requestRunCancel returned a different channel than the run it admitted")
	}
	// Simulate a concurrent reset for a new run (resetSubagentForRunLocked):
	// the channel already handed back must stay this run's own, not track
	// whatever sub.done now holds.
	sub.mu.Lock()
	sub.done = make(chan struct{})
	sub.mu.Unlock()
	select {
	case <-done:
		t.Fatal("the returned channel must not be the reset run's channel")
	default:
	}
}

// A cancellation is credited to the user in the coordinator's packet only
// when the caller marks it a direct user stop (S6, StopDelegateRun):
// any other cancel leaves the run error's own text, so it is never
// misattributed as "Stopped by the user." Found by RoboRev on this PR.
func TestDelegateFinish_OnlyADirectUserStopReadsStoppedByTheUser(t *testing.T) {
	readPacketMessage := func(t *testing.T, finish delegateFinish) string {
		t.Helper()
		var message string
		if finish.packet == nil || json.Unmarshal(finish.packet.Message, &message) != nil {
			t.Fatalf("packet = %+v, want a decodable message", finish.packet)
		}
		return message
	}

	notUserStop := &subagent{id: "not-user-stop", sess: newTestSession(t), running: true, done: make(chan struct{}), cancel: func() {}}
	if _, err := notUserStop.requestRunCancel(false); err != nil {
		t.Fatalf("requestRunCancel(false) = %v", err)
	}
	if got := readPacketMessage(t, notUserStop.buildDelegateFinish("", context.Canceled, nil)); got != context.Canceled.Error() {
		t.Fatalf("cancelled without a direct user stop = %q, want the run error's own text %q", got, context.Canceled.Error())
	}

	userStop := &subagent{id: "user-stop", sess: newTestSession(t), running: true, done: make(chan struct{}), cancel: func() {}}
	if _, err := userStop.requestRunCancel(true); err != nil {
		t.Fatalf("requestRunCancel(true) = %v", err)
	}
	if got := readPacketMessage(t, userStop.buildDelegateFinish("", context.Canceled, nil)); got != delegateUserStopMessage {
		t.Fatalf("cancelled with a direct user stop = %q, want %q", got, delegateUserStopMessage)
	}
}

// End to end on a stable delegate: the stop ends its run as cancelled, with
// no durable subtree stop, the delegate idle and still resumable, and the
// coordinator told the user stopped it. A second stop finds nothing running,
// and an unknown delegate is an error.
func TestStopDelegateRunEndsTheRunAsCancelledByTheUser(t *testing.T) {
	harness := newStableStopRuntimeHarness(t)
	root, delegateID := harness.root, harness.fixture.delegateID

	got, err := root.StopDelegateRun(delegateID)
	if err != nil || got != appwire.DelegateStopStopping {
		t.Fatalf("StopDelegateRun = %q, %v; want stopping", got, err)
	}
	harness.release()
	testwait.Until(t, "the stopped run to settle", func() bool {
		root.delegateController.mu.Lock()
		defer root.delegateController.mu.Unlock()
		aggregate := root.delegateController.durable[delegateID]
		return aggregate != nil && !aggregate.CurrentRunOpen && aggregate.LatestOutcome != nil
	})

	root.delegateController.mu.Lock()
	aggregate := *root.delegateController.durable[delegateID]
	root.delegateController.mu.Unlock()
	if aggregate.LatestOutcome.Status != delegatestore.OutcomeCancelled || aggregate.Phase != delegatestore.PhaseIdle || !aggregate.Resumable || aggregate.PendingStopSeq != 0 {
		t.Fatalf("stopped delegate = outcome %+v phase %q resumable %v pending stop %d; want cancelled, idle, resumable, no stop fence",
			aggregate.LatestOutcome, aggregate.Phase, aggregate.Resumable, aggregate.PendingStopSeq)
	}
	var message string
	if aggregate.LatestPacket == nil || json.Unmarshal(aggregate.LatestPacket.Message, &message) != nil || message != delegateUserStopMessage {
		t.Fatalf("the coordinator's packet = %+v, want %q", aggregate.LatestPacket, delegateUserStopMessage)
	}
	events, err := root.delegateController.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, event := range events {
		if event.SubtreeStopRequested != nil {
			t.Fatalf("a user stop wrote a durable subtree stop: %+v", event)
		}
	}

	if again, err := root.StopDelegateRun(delegateID); err != nil || again != appwire.DelegateStopNotRunning {
		t.Fatalf("second StopDelegateRun = %q, %v; want notRunning", again, err)
	}
	if _, err := root.StopDelegateRun("dlg_unknown"); !errors.Is(err, ErrUnknownDelegate) {
		t.Fatalf("unknown delegate = %v, want ErrUnknownDelegate", err)
	}
}

// Stopping a delegate ends only its own run: the subagents it started keep
// working and report to it. What one of them sent while the stopped turn was
// still running, and the report it sends afterwards, both reach the stopped
// delegate, whose next run presents them in the order they were sent.
func TestStoppedDelegateStillReceivesWhatItsSubagentSends(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		adapter := newMessagingAdapter("COORD-BRIEF", "WORKER-BRIEF")
		coordinatorWorking, updateDeferred, reportGate := make(chan struct{}), make(chan struct{}), make(chan struct{})
		releaseReport := sync.OnceFunc(func() { close(reportGate) })
		defer releaseReport()
		var root *Session
		var deferOnce sync.Once
		stopCoordinator := func() {
			rows := root.delegateController.snapshotsForChildSession(root.subagents.sessions()[0].ID())
			if len(rows) != 1 {
				t.Errorf("the root holds %d rows for its coordinator, want 1", len(rows))
				return
			}
			if got, err := root.StopDelegateRun(rows[0].id); err != nil || got != appwire.DelegateStopStopping {
				t.Errorf("StopDelegateRun = %q, %v; want stopping", got, err)
			}
		}
		adapter.script("root",
			func(llm.Request) llm.Response {
				return delegateToolResponse("coord", "COORD-BRIEF: start one worker delegate and keep working.")
			},
			func(llm.Request) llm.Response { return agenttest.FinalResponse("waiting on the coordinator") },
		)
		adapter.script("COORD-BRIEF",
			func(llm.Request) llm.Response {
				return delegateToolResponse("worker", "WORKER-BRIEF: send an update, then finish.")
			},
			// The user's stop lands while this turn still runs, after the
			// worker's update was put aside for the turn's end.
			func(llm.Request) llm.Response {
				close(coordinatorWorking)
				awaitSignal(t, updateDeferred, "the worker's update to wait for the coordinator's turn")
				stopCoordinator()
				return jobListResponse("cut")
			},
		)
		adapter.script("WORKER-BRIEF",
			func(llm.Request) llm.Response {
				awaitSignal(t, coordinatorWorking, "the coordinator's second request")
				return updateResponse("upd", "WORKER_UPDATE")
			},
			func(llm.Request) llm.Response {
				awaitSignal(t, reportGate, "the coordinator's stopped run to settle")
				return agenttest.FinalResponse("WORKER_REPORT")
			},
		)
		root = newMessagingRoot(t, adapter, func(cfg *SessionConfig) {
			cfg.testOnly.delegateDeliveryClassified = func(s *Session, isDeferred bool) {
				if s != root && isDeferred {
					deferOnce.Do(func() { close(updateDeferred) })
				}
			}
		})
		serveSupervisionRootWakes(t, root)
		if _, err := root.ProcessInput(tripwireCtx(t), "start", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		adapter.waitForRequests(t, "COORD-BRIEF", 2)
		synctest.Wait()
		releaseReport()
		time.Sleep(drainRecheckInterval)
		synctest.Wait()

		coordinator := root.subagents.sessions()[0]
		worker := coordinator.subagents.sessions()[0]
		root.delegateController.mu.Lock()
		waiting := len(root.delegateController.durable[worker.owningDelegateID].PendingDeliveries)
		root.delegateController.mu.Unlock()
		if waiting != 0 {
			t.Errorf("%d deliveries of the worker still wait for the stopped coordinator", waiting)
		}
		requests := adapter.requestsFor("COORD-BRIEF")
		last := messagesText(requests[len(requests)-1].Messages)
		update, report := strings.Index(last, "WORKER_UPDATE"), strings.Index(last, "WORKER_REPORT")
		if len(requests) < 3 || update < 0 || report < update {
			t.Fatalf("the coordinator made %d requests; the last holds the update at %d and the report at %d, want a later run showing both in order:\n%s", len(requests), update, report, last)
		}
	})
}

// silentRecheckClock is a real clock whose job-tree drain ticker never fires,
// so a parked drain moves only when something wakes it.
type silentRecheckClock struct{ clock.Clock }

type silentTicker struct{ clock.Ticker }

func (silentTicker) C() <-chan time.Time { return nil }

func (c silentRecheckClock) NewTicker(d time.Duration) clock.Ticker {
	ticker := c.Clock.NewTicker(d)
	if d == drainRecheckInterval {
		return silentTicker{ticker}
	}
	return ticker
}

// heldReleaseTree is a one-shot run whose finished delegates have announced
// their result and wait for the test to release them. Its tests run in a
// synctest bubble.
type heldReleaseTree struct {
	adapter *messagingAdapter
	root    *Session
	// quietRow leaves a finished delegate's delegate an attention row that a
	// stop quieted: it stays queued, and nothing drives the delegate for it.
	quietRow bool
	// beforeScan and parked observe the drains of sessions with a live shell.
	beforeScan func()
	parked     atomic.Int32
	mu         sync.Mutex
	held       []chan struct{}
}

func newHeldReleaseTree(t *testing.T, markers ...string) *heldReleaseTree {
	t.Helper()
	tree := &heldReleaseTree{adapter: newMessagingAdapter(markers...), beforeScan: func() {}}
	env := newHeldJobEnvironment(t.TempDir())
	stopped := make(chan struct{})
	tree.root = newMessagingRootIn(t, tree.adapter, env, func(cfg *SessionConfig) {
		cfg.TurnEndsProcess = true
		cfg.clock = silentRecheckClock{clock.Real()}
		cfg.testOnly.subagentBeforeGenerationReleased = func(a *subagent, lease delegateLease) {
			if tree.quietRow && a.stableDescriptor.ParentDelegateID != "" {
				c := a.sess.delegateController
				c.mu.Lock()
				_, err := c.appendLocked(
					attentionQueuedEvent(lease.delegateID, "quiet", true),
					attentionHeldEvent(lease.delegateID, "quiet", lease.generation),
				)
				c.mu.Unlock()
				if err != nil {
					t.Errorf("queue the quiet row: %v", err)
				}
			}
			letGo := make(chan struct{})
			tree.mu.Lock()
			tree.held = append(tree.held, letGo)
			tree.mu.Unlock()
			select {
			case <-letGo:
			case <-stopped:
			}
		}
		cfg.testOnly.jobTreeDrainBeforeOutstanding = func(s *Session) {
			if s.jobManager.HasRunningDrainJob() {
				tree.beforeScan()
			}
		}
		cfg.testOnly.jobTreeDrainParked = func(s *Session) {
			if s.jobManager.HasRunningDrainJob() {
				tree.parked.Add(1)
			}
		}
	})
	t.Cleanup(func() {
		env.releaseJob()
		close(stopped)
	})
	return tree
}

// start runs the root's turn and waits until every delegate is blocked.
func (h *heldReleaseTree) start(t *testing.T) {
	t.Helper()
	if _, err := h.root.ProcessInput(t.Context(), "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	synctest.Wait()
}

// release lets go every finished delegate that waits, waits until everything is
// blocked again, and returns how many it let go.
func (h *heldReleaseTree) release() int {
	h.mu.Lock()
	held := h.held
	h.held = nil
	h.mu.Unlock()
	for _, letGo := range held {
		close(letGo)
	}
	synctest.Wait()
	return len(held)
}

func startShellResponse(llm.Request) llm.Response {
	args, _ := json.Marshal(map[string]any{"command": idleShellCommand, "mode": "background"})
	return agenttest.ToolCallResponse(llm.ToolCallData{ID: "shell", Name: "shell", Arguments: args, Type: "function"})
}

func reportResponse(llm.Request) llm.Response {
	return agenttest.CommunicateResponse(true, "report")
}

func startDelegate(marker string) func(llm.Request) llm.Response {
	return func(llm.Request) llm.Response { return delegateToolResponse(marker, marker+": work") }
}

// A drain waits for a delegate until the delegate's finished generation is
// released, which can come after the drain has handled the result. The release
// must wake it, whether it is the root's drain or a delegate's own.
func TestDelegateReleaseWakesParkedDrains(t *testing.T) {
	t.Parallel()
	for name, quietRow := range map[string]bool{"nothing owed": false, "a quiet row": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				tree := newHeldReleaseTree(t, "HOLDER", "WORKER")
				tree.quietRow = quietRow
				tree.adapter.script("root", startDelegate("HOLDER"), reportResponse)
				tree.adapter.script("HOLDER", startDelegate("WORKER"), reportResponse)
				tree.start(t)
				drained := make(chan error, 1)
				go func() {
					_, err := tree.root.DrainJobTree(t.Context())
					drained <- err
				}()
				synctest.Wait()
				released := 0
				for n := tree.release(); n != 0; n = tree.release() {
					released += n
				}
				select {
				case err := <-drained:
					if err != nil {
						t.Fatalf("DrainJobTree: %v", err)
					}
				default:
					t.Fatalf("the root's drain is still parked after %d releases, and no delegate is left to release", released)
				}
			})
		})
	}
}

// A model hears about its background job only once the job has outlasted a
// whole park of the drain. The release of a delegate the drain does not wait
// for must leave that park alone.
func TestDelegateReleaseLeavesUnrelatedDrainsParked(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tree := newHeldReleaseTree(t, "HOLDER", "SIBLING")
		tree.adapter.script("root", startDelegate("HOLDER"), startDelegate("SIBLING"), reportResponse)
		tree.adapter.script("HOLDER", startShellResponse, reportResponse)
		tree.start(t)
		calls, parked := len(tree.adapter.requestsFor("HOLDER")), tree.parked.Load()
		if parked != 1 {
			t.Fatalf("the holder's drain parked %d times before the release, want once", parked)
		}
		if n := tree.release(); n != 1 {
			t.Fatalf("%d delegates were released, want only the sibling", n)
		}
		if got := len(tree.adapter.requestsFor("HOLDER")); got != calls {
			t.Errorf("the sibling's release cost the holder %d model calls, want none", got-calls)
		}
		if got := tree.parked.Load(); got != parked {
			t.Errorf("the sibling's release woke the holder's drain %d times, want none", got-parked)
		}
	})
}

// A release can land inside a pass of the drain that waits for it, after the
// pass took its wake and before it looked at the tree. The pass then finds only
// the background job, and the pending wake ends the next park at once. The job
// has not outlasted a whole park, so the model must not hear about it.
func TestDelegateReleaseDoesNotCutTheBackgroundJobsPark(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tree := newHeldReleaseTree(t, "HOLDER", "WORKER")
		tree.adapter.script("root", startDelegate("HOLDER"), reportResponse)
		tree.adapter.script("HOLDER", startDelegate("WORKER"), startShellResponse, reportResponse)
		tree.start(t)
		calls := len(tree.adapter.requestsFor("HOLDER"))

		released := make(chan int, 1)
		tree.beforeScan = sync.OnceFunc(func() { released <- tree.release() })
		for _, holder := range tree.root.subagents.sessions() {
			holder.notify()
		}
		if n := <-released; n != 1 {
			t.Fatalf("%d delegates were released inside the pass, want only the worker", n)
		}
		synctest.Wait()
		if got := len(tree.adapter.requestsFor("HOLDER")); got != calls {
			t.Fatalf("the worker's release cost the holder %d model calls, want none", got-calls)
		}
	})
}

func TestAcceptDelegateDeliveryPlanWhileProcessing(t *testing.T) {
	t.Run("claimed inline waiter resolves immediately", func(t *testing.T) {
		controller, _ := newDelegateControllerTestHarness(t, 1, 1)
		root := &Session{id: "root-session", state: SessionProcessing, delegateController: controller}
		controller.rootRuntime = root
		seedDelegateControllerIdle(t, controller, "dlg_target", "")
		lease, waiter := startDelegateDeliveryGeneration(t, controller, "dlg_target", true)
		plan := finishDelegateDeliveryGeneration(t, controller, lease, "finished inline").deliveries[0]

		plans, deferred, err := root.acceptDelegateDeliveryPlan(plan)
		if err != nil {
			t.Fatalf("acceptDelegateDeliveryPlan: %v", err)
		}
		if deferred {
			t.Fatal("waiter-bearing delivery was deferred behind its own processing turn")
		}
		root.delegateDeliveryMu.Lock()
		queued := len(root.pendingDelegateDeliveries)
		root.delegateDeliveryMu.Unlock()
		if queued != 0 {
			t.Fatalf("pending deliveries = %d, want no queued inline plan", queued)
		}
		select {
		case resolution := <-waiter.resolution:
			if resolution.fallback || resolution.packet == nil || resolution.commit == nil {
				t.Fatalf("inline resolution = %#v", resolution)
			}
			if _, err := resolution.commit.Complete(false); err != nil {
				t.Fatalf("abort inline commit: %v", err)
			}
		default:
			t.Fatal("accepted inline waiter was not resolved synchronously")
		}
		if len(plans.updates) != 0 || len(plans.deliveries) != 0 {
			t.Fatalf("inline acceptance plans = %#v, want handoff only", plans)
		}
	})

	t.Run("ordinary delivery remains deferred", func(t *testing.T) {
		controller, _ := newDelegateControllerTestHarness(t, 1, 1)
		root := &Session{id: "root-session", state: SessionProcessing, delegateController: controller}
		controller.rootRuntime = root
		seedDelegateControllerIdle(t, controller, "dlg_target", "")
		lease, _ := startDelegateDeliveryGeneration(t, controller, "dlg_target", false)
		plan := finishDelegateDeliveryGeneration(t, controller, lease, "finished in background").deliveries[0]

		plans, deferred, err := root.acceptDelegateDeliveryPlan(plan)
		if err != nil {
			t.Fatalf("acceptDelegateDeliveryPlan: %v", err)
		}
		if !deferred {
			t.Fatal("ordinary delivery bypassed processing-turn deferral")
		}
		root.delegateDeliveryMu.Lock()
		defer root.delegateDeliveryMu.Unlock()
		if len(root.pendingDelegateDeliveries) != 1 || root.pendingDelegateDeliveries[0].deliveryID != plan.deliveryID {
			t.Fatalf("pending deliveries = %#v, want ordinary plan queued", root.pendingDelegateDeliveries)
		}
		if len(plans.updates) != 0 || len(plans.deliveries) != 0 {
			t.Fatalf("deferred acceptance plans = %#v", plans)
		}
	})
}

func TestCanceledToolResultPersistenceAbortsClaimedInlineDelivery(t *testing.T) {
	controller, _ := newDelegateControllerTestHarness(t, 1, 1)
	root := &Session{id: "root-session", state: SessionProcessing, delegateController: controller}
	controller.rootRuntime = root
	seedDelegateControllerIdle(t, controller, "dlg_target", "")
	lease, waiter := startDelegateDeliveryGeneration(t, controller, "dlg_target", true)
	plan := finishDelegateDeliveryGeneration(t, controller, lease, "finished inline").deliveries[0]
	if _, err := deliverDelegatePacket(plan, root); err != nil {
		t.Fatalf("deliverDelegatePacket: %v", err)
	}
	resolution := <-waiter.resolution
	if resolution.commit == nil {
		t.Fatalf("inline resolution = %#v, want a delivery commit", resolution)
	}
	t.Cleanup(func() { _, _ = resolution.commit.Complete(false) })
	root.queueDelegateDeliveryCommit("send-call", resolution.commit)

	call := llm.ToolCallData{ID: "send-call", Name: "delegate_send", Type: "function"}
	result := tool.ExecResult{ToolName: "delegate_send", CallID: call.ID, Output: "finished inline", FullOutput: "finished inline"}
	part := llm.ContentPart{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID: call.ID,
			Name:       call.Name,
			Content:    result.Output,
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := root.appendToolResults(ctx, []llm.ToolCallData{call}, []tool.ExecResult{result}, []llm.ContentPart{part}); !errors.Is(err, context.Canceled) {
		t.Fatalf("appendToolResults error = %v, want context canceled", err)
	}

	root.delegateDeliveryMu.Lock()
	queuedCommits := len(root.delegateDeliveryCommits[call.ID])
	root.delegateDeliveryMu.Unlock()
	if queuedCommits != 0 {
		t.Fatalf("queued commits after canceled persistence = %d, want none", queuedCommits)
	}
	controller.mu.Lock()
	admissions := len(controller.deliveries)
	pending := len(controller.durable["dlg_target"].PendingDeliveries)
	controller.mu.Unlock()
	if admissions != 0 {
		t.Fatalf("delivery admissions after canceled persistence = %d, want aborted", admissions)
	}
	if pending != 1 {
		t.Fatalf("durable pending deliveries = %d, want delivery retained for replay", pending)
	}
	replay := controller.ReplayDeliveries()
	if len(replay) != 1 || replay[0].deliveryID != plan.deliveryID || replay[0].waiter != nil {
		t.Fatalf("replay after canceled persistence = %#v, want one ordinary delivery", replay)
	}
}

func TestCanceledAfterTakingInlineCommitAbortsBeforeDurableToolResult(t *testing.T) {
	controller, _ := newDelegateControllerTestHarness(t, 1, 1)
	root := &Session{id: "root-session", state: SessionProcessing, delegateController: controller}
	controller.rootRuntime = root
	path := transcriptPath(controller.stateDir, root.ID())
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: root.ID()})
	if err != nil {
		t.Fatalf("create root transcript: %v", err)
	}
	root.attachTranscript(writer, nil)
	t.Cleanup(func() { _ = writer.Close() })

	seedDelegateControllerIdle(t, controller, "dlg_target", "")
	lease, waiter := startDelegateDeliveryGeneration(t, controller, "dlg_target", true)
	plan := finishDelegateDeliveryGeneration(t, controller, lease, "finished inline").deliveries[0]
	if _, err := deliverDelegatePacket(plan, root); err != nil {
		t.Fatalf("deliverDelegatePacket: %v", err)
	}
	resolution := <-waiter.resolution
	if resolution.commit == nil {
		t.Fatalf("inline resolution = %#v, want a delivery commit", resolution)
	}
	t.Cleanup(func() { _, _ = resolution.commit.Complete(false) })
	root.queueDelegateDeliveryCommit("send-call", resolution.commit)

	controller.mu.Lock()
	beforeEvidence := controller.evidenceVersion
	controller.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	hookCalls := 0
	root.cfg.testOnly.delegateDeliveryCommitsTaken = func() {
		hookCalls++
		cancel()
	}
	call := llm.ToolCallData{ID: "send-call", Name: "delegate_send", Type: "function"}
	result := tool.ExecResult{ToolName: call.Name, CallID: call.ID, Output: "finished inline", FullOutput: "finished inline"}
	part := llm.ContentPart{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID: call.ID,
			Name:       call.Name,
			Content:    result.Output,
		},
	}
	appendErr := root.appendToolResults(ctx, []llm.ToolCallData{call}, []tool.ExecResult{result}, []llm.ContentPart{part})
	if !errors.Is(appendErr, context.Canceled) {
		t.Errorf("appendToolResults error = %v, want context canceled", appendErr)
	}
	if hookCalls != 1 {
		t.Errorf("post-take hook calls = %d, want 1", hookCalls)
	}

	controller.mu.Lock()
	evidenceDelta := controller.evidenceVersion - beforeEvidence
	admissions := len(controller.deliveries)
	pending := len(controller.durable["dlg_target"].PendingDeliveries)
	controller.mu.Unlock()
	if evidenceDelta != 1 {
		t.Errorf("controller evidence delta = %d, want one exact abort", evidenceDelta)
	}
	if admissions != 0 {
		t.Errorf("delivery admissions after cancellation = %d, want none", admissions)
	}
	if pending != 1 {
		t.Errorf("durable pending deliveries = %d, want delivery retained", pending)
	}
	fold, err := attentionfold.Read(path, root.ID())
	if err != nil {
		t.Fatalf("read root transcript fold: %v", err)
	}
	if callID := fold.DeliveryCommits[plan.deliveryID]; callID != "" {
		t.Errorf("persisted delivery commit = %q for %q, want none", callID, plan.deliveryID)
	}
	replay := controller.ReplayDeliveries()
	if len(replay) != 1 || replay[0].deliveryID != plan.deliveryID || replay[0].waiter != nil {
		t.Errorf("replay after post-take cancellation = %#v, want one ordinary delivery", replay)
	}
}

// lostCrew is what a daemon leaves behind that died while a delegate and that
// one's own delegate were at work, each with commands in the background.
type lostCrew struct {
	coldDelegateFixture
	outer, inner lostDelegate
}

// lostDelegate is one delegate of a lostCrew. running has no end in any
// journal. ended has one its delegate was told of, in the delegate's own
// journal alone: the daemon died before the parent's copy got it.
type lostDelegate struct {
	delegateID, sessionID, parentSessionID string
	running, ended                         string
}

func newLostCrew(t *testing.T) *lostCrew {
	t.Helper()
	crew := &lostCrew{coldDelegateFixture: newColdDelegateFixture(t, "")}
	crew.outer = lostDelegate{delegateID: crew.delegateID, sessionID: crew.childID, parentSessionID: crew.meta.ID}
	crew.inner = lostDelegate{delegateID: identifier.MustNewDelegateID(), sessionID: identifier.MustNewSessionID(), parentSessionID: crew.childID}
	at := time.Unix(1_700_000_300, 0).UTC()

	stored, err := delegatestore.ReadEvents(delegateResourceStorePath(crew.stateDir, crew.meta.ID))
	if err != nil {
		t.Fatalf("read delegate journal: %v", err)
	}
	state, err := delegatestore.Fold(stored)
	if err != nil {
		t.Fatalf("fold delegate journal: %v", err)
	}
	descriptor := cloneDelegateStartDescriptor(state[crew.outer.delegateID].Descriptor)
	descriptor.ChildSessionID = crew.inner.sessionID
	descriptor.TranscriptRef = bucketref.RefFor("", crew.inner.sessionID)
	descriptor.OwnerSessionID = crew.outer.sessionID
	descriptor.ParentDelegateID = crew.outer.delegateID
	started := func(delegateID string) delegatestore.Event {
		return delegatestore.Event{
			Kind: delegatestore.EventDelegateRunStarted, TS: at, DelegateID: delegateID,
			RunStarted: &delegatestore.RunStarted{Generation: 1, Trigger: delegatestore.TriggerInitial, StartedAt: at},
		}
	}
	appendColdFixtureEvents(t, crew.coldDelegateFixture,
		started(crew.outer.delegateID),
		delegatestore.Event{
			Kind: delegatestore.EventDelegateCreated, TS: at, DelegateID: crew.inner.delegateID,
			Created: &delegatestore.DelegateCreated{Descriptor: descriptor},
		},
		started(crew.inner.delegateID),
	)
	meta := crew.meta
	meta.ID, meta.ParentSessionID, meta.IsSubagent = crew.inner.sessionID, crew.outer.sessionID, true
	if err := schema.SaveSessionMeta(crew.stateDir, meta); err != nil {
		t.Fatalf("save inner session meta: %v", err)
	}
	writer, err := transcript.NewWriter(transcriptPath(crew.stateDir, crew.inner.sessionID), transcript.Header{
		SessionID: crew.inner.sessionID, ParentSessionID: crew.outer.sessionID, Task: descriptor.Task,
		ProfileID: descriptor.ResolvedProfileID, Model: descriptor.ResolvedModel, WorkingDir: crew.workspace, Depth: 2,
	})
	if err != nil {
		t.Fatalf("create inner transcript: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close inner transcript: %v", err)
	}

	crew.startCommands(t, &crew.outer, &crew.inner)
	return crew
}

// startCommands gives every delegate its commands, each copied to the parent.
// Parents come before their own delegates.
func (crew *lostCrew) startCommands(t *testing.T, delegates ...*lostDelegate) {
	t.Helper()
	at := time.Unix(1_700_000_300, 0).UTC()
	journals := make(map[string]*jobmgr.Manager)
	open := func(sessionID, delegateID string) *jobmgr.Manager {
		jm, err := jobmgr.NewNoSync(crew.stateDir, sessionID, nil)
		if err != nil {
			t.Fatalf("open the journal of %s: %v", sessionID, err)
		}
		jm.SetTestHooks(jobmgr.TestHooks{Now: func() time.Time { return at }})
		jm.BindDelegateParent(nil, delegateID, nil, nil, nil)
		journals[sessionID] = jm
		return jm
	}
	open(crew.meta.ID, "")
	for _, delegate := range delegates {
		jm := open(delegate.sessionID, delegate.delegateID)
		jm.BindDelegateParent(nil, delegate.delegateID, nil, journals[delegate.parentSessionID].ForwardEvent, nil)
		delegate.startCommands(t, jm)
	}
	for _, jm := range journals {
		if err := jm.CloseStoreOnly(); err != nil {
			t.Fatalf("close a journal: %v", err)
		}
	}
}

// damageJournal leaves of a session's record of its commands one line that is
// no record.
func (crew *lostCrew) damageJournal(t *testing.T, sessionID string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(jobmgr.JobsDir(crew.stateDir, sessionID), "jobs.jsonl"), []byte("damaged\n{}\n"), 0o600); err != nil {
		t.Fatalf("damage the journal of %s: %v", sessionID, err)
	}
}

func (d *lostDelegate) startCommands(t *testing.T, jm *jobmgr.Manager) {
	t.Helper()
	for _, id := range []*string{&d.running, &d.ended} {
		rec, err := createTestShell(jm, createShellOpts{Command: "sleep 600"})
		if err != nil {
			t.Fatalf("start a command: %v", err)
		}
		*id = rec.JobID
		run, _, _ := jm.RecordForRead(rec.JobID)
		if err := run.Output.Close(); err != nil {
			t.Fatalf("close a command's output: %v", err)
		}
	}
	at := jm.Now()
	const generation = "seen-end"
	for _, event := range []jobstore.Event{
		{Kind: jobstore.EventJobFinished, TS: at, JobID: d.ended, Status: jobstore.StatusCompleted, EndedAt: &at, TerminalGen: generation},
		{Kind: jobstore.EventJobNotificationPending, TS: at, JobID: d.ended, TerminalGen: generation},
		{Kind: jobstore.EventJobNotificationDelivered, TS: at, JobID: d.ended, TerminalGen: generation},
	} {
		if err := jm.Store().Append(event); err != nil {
			t.Fatalf("record a command's end: %v", err)
		}
	}
}

// recorded returns what the journal of a session says of a job, and how often
// it says that the job ended.
func (crew *lostCrew) recorded(t *testing.T, sessionID, jobID string) (*jobstore.JobRecord, int) {
	t.Helper()
	events, err := jobstore.ReadEvents(filepath.Join(jobmgr.JobsDir(crew.stateDir, sessionID), "jobs.jsonl"))
	if err != nil {
		t.Fatalf("read the journal of %s: %v", sessionID, err)
	}
	rec := jobstore.Fold(events)[jobID]
	if rec == nil {
		t.Fatalf("the journal of %s has no job %s", sessionID, jobID)
	}
	ends := 0
	for _, event := range events {
		if event.JobID == jobID && event.Kind == jobstore.EventJobFinished {
			ends++
		}
	}
	return rec, ends
}

// requireSettled requires that each command of the crew ended once, in its
// delegate's journal and in the copy the parent has, and that nobody is woken for it.
func (crew *lostCrew) requireSettled(t *testing.T, root *Session) {
	t.Helper()
	for name, delegate := range map[string]lostDelegate{"outer": crew.outer, "inner": crew.inner} {
		for jobID, want := range map[string]jobstore.Status{delegate.running: jobstore.StatusStopped, delegate.ended: jobstore.StatusCompleted} {
			for journal, sessionID := range map[string]string{"own": delegate.sessionID, "parent's": delegate.parentSessionID} {
				if rec, ends := crew.recorded(t, sessionID, jobID); rec.Status != want || ends != 1 {
					t.Errorf("%s delegate's %s journal has a command as %s with %d ends, want %s with one", name, journal, rec.Status, ends, want)
				}
			}
		}
		if rec, _ := crew.recorded(t, delegate.sessionID, delegate.running); rec.Reason != "runtime_lost" {
			t.Errorf("%s delegate's lost command ended for the reason %q", name, rec.Reason)
		}
		if root.subagents.get(delegate.sessionID) != nil {
			t.Errorf("the restart opened the %s delegate", name)
		}
		// What the outer delegate is owed is the report on its own lost delegate.
		for _, id := range root.delegateController.unheldDelegateAttentionIDs(delegate.delegateID) {
			if !strings.HasPrefix(id, delegateAttentionID("")) {
				t.Errorf("the restart owes the %s delegate a wake for %s", name, id)
			}
		}
	}
	if got := len(crew.adapter.Requests()); got != 0 {
		t.Errorf("the restart made %d model requests", got)
	}
}

// A daemon that settles the delegates its predecessor lost ends their commands
// too, whichever start gets that far, and the next one finds nothing to do.
func TestRestartEndsTheCommandsOfLostDelegates(t *testing.T) {
	t.Parallel()
	for _, interrupted := range []bool{false, true} {
		t.Run(fmt.Sprintf("a start died behind the runs=%v", interrupted), func(t *testing.T) {
			t.Parallel()
			crew := newLostCrew(t)
			if interrupted {
				crew.settleRunsOnly(t)
			}
			for range 2 {
				root := restoreSupervisionRoot(t, crew.coldDelegateFixture, nil)
				crew.requireSettled(t, root)
				root.Close()
			}
		})
	}
}

// settleRunsOnly is a start that settled the lost runs and got no further.
func (crew *lostCrew) settleRunsOnly(t *testing.T) {
	t.Helper()
	store, err := delegatestore.Open(delegateResourceStorePath(crew.stateDir, crew.meta.ID))
	if err != nil {
		t.Fatalf("open delegate journal: %v", err)
	}
	defer func() { _ = store.Close() }()
	controller, err := openDelegateTreeController(delegateTreeControllerConfig{store: store, rootSessionID: crew.meta.ID, stateDir: crew.stateDir})
	if err != nil {
		t.Fatalf("open delegate controller: %v", err)
	}
	evidence, err := collectDelegateReconcileEvidence(crew.stateDir, controller.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collect evidence: %v", err)
	}
	plans, err := controller.Reconcile(evidence)
	if err != nil {
		t.Fatalf("settle the lost runs: %v", err)
	}
	if plans.retirementRelease != nil {
		plans.retirementRelease()
	}
}

// A session takes the ends its copies missed from every owner it can read. One
// that the delegate journal does not name, and whose commands cannot be read,
// keeps neither these back nor the session, which says so once at each start.
func TestSessionOpensBesideAnOwnerWhoseCommandsCannotBeRead(t *testing.T) {
	t.Parallel()
	crew := &lostCrew{coldDelegateFixture: newColdDelegateFixture(t, "")}
	for _, owner := range []*lostDelegate{&crew.outer, &crew.inner} {
		*owner = lostDelegate{delegateID: identifier.MustNewDelegateID(), sessionID: identifier.MustNewSessionID(), parentSessionID: crew.meta.ID}
	}
	crew.startCommands(t, &crew.outer, &crew.inner)
	crew.damageJournal(t, crew.outer.sessionID)
	for range 2 {
		root := restoreSupervisionRoot(t, crew.coldDelegateFixture, nil)
		if rec, ends := crew.recorded(t, crew.meta.ID, crew.inner.ended); rec.Status != jobstore.StatusCompleted || ends != 1 {
			t.Errorf("the copy with a readable owner is %s with %d ends, want %s with one", rec.Status, ends, jobstore.StatusCompleted)
		}
		if rec, ends := crew.recorded(t, crew.meta.ID, crew.outer.ended); rec.Status != jobstore.StatusRunning || ends != 0 {
			t.Errorf("the copy with an unreadable owner is %s with %d ends, want it untouched", rec.Status, ends)
		}
		if warnings := drainSessionWarnings(root); len(warnings) != 1 {
			t.Errorf("the session gave the warnings %+v, want one", warnings)
		}
		root.Close()
	}
}

// A lost delegate hears of its commands when somebody writes to it, once.
func TestMessageToALostDelegateTellsItOfItsCommandsOnce(t *testing.T) {
	t.Parallel()
	crew := newLostCrew(t)
	notices := 0
	answer := func(request llm.Request) llm.Response {
		notices = 0
		for _, message := range request.Messages {
			notices += strings.Count(message.Text(), `<job-notification job_id="`+crew.outer.running+`"`)
		}
		return agenttest.CommunicateResponse(true, "done")
	}
	crew.adapter.setSteps([]func(llm.Request) llm.Response{answer, answer, answer, answer})
	root := restoreSupervisionRoot(t, crew.coldDelegateFixture, nil)
	call := root.reg.ExecuteCall(context.Background(), root.env, llm.ToolCallData{
		ID: "go-on", Name: "delegate_send",
		Arguments: json.RawMessage(fmt.Sprintf(`{"to":%q,"content":"go on"}`, crew.outer.delegateID)),
	})
	if call.IsError {
		t.Fatalf("write to the lost delegate: %s", call.Output)
	}
	waitForStableSupervisionRun(t, root, crew.outer.sessionID)
	if notices != 1 {
		t.Errorf("the delegate's last request shows its lost command's notice %d times, want once", notices)
	}
	for _, sessionID := range []string{crew.outer.sessionID, crew.meta.ID} {
		if _, ends := crew.recorded(t, sessionID, crew.outer.running); ends != 1 {
			t.Errorf("the journal of %s says %d times that the command ended, want once", sessionID, ends)
		}
	}
}
