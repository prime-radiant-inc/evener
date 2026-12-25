package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

// A delegate whose files cannot be read is set aside, and nobody else is: the
// parent opens and works, its agent learns which delegate is away and that
// nothing about it is finished, and once the files are back the delegate
// returns by itself with the work it owed.
func TestDelegateStorage_UnreadableFilesSetOnlyTheirDelegateAside(t *testing.T) {
	damages := []struct {
		name   string
		damage func(t *testing.T, fixture idleDelegateRestoreInputFixture, journal string) (heal func())
	}{
		{"journal damaged inside a line", func(t *testing.T, _ idleDelegateRestoreInputFixture, journal string) func() {
			return replaceFileForTest(t, journal, zeroMiddle)
		}},
		{"transcript damaged inside a line", func(t *testing.T, fixture idleDelegateRestoreInputFixture, _ string) func() {
			return replaceFileForTest(t, fixture.transcriptPath, zeroMiddle)
		}},
		{"journal cannot be opened as a file", func(t *testing.T, _ idleDelegateRestoreInputFixture, journal string) func() {
			away := journal + ".away"
			if err := os.Rename(journal, away); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(journal, 0o700); err != nil {
				t.Fatal(err)
			}
			return func() {
				if err := os.Remove(journal); err != nil {
					t.Fatal(err)
				}
				if err := os.Rename(away, journal); err != nil {
					t.Fatal(err)
				}
			}
		}},
	}
	for _, tc := range damages {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newReturnableDelegateFixture(t)
			journal, attentionID := oweDelegateShellReport(t, fixture)
			heal := tc.damage(t, fixture, journal)
			damaged, _ := os.ReadFile(journal)

			// Two starts with a clean end between them: neither the start nor
			// the end may settle anything for the delegate.
			for range 2 {
				restored := restoreWithDelegateStorage(t, fixture, agenttest.NewFakeClock())
				assertDelegateSetAside(t, restored, fixture)
				restored.Close()
				after, _ := os.ReadFile(journal)
				if !bytes.Equal(after, damaged) {
					t.Fatal("the unreadable journal was rewritten")
				}
				if got, err := os.ReadFile(fixture.storePath); err != nil || !bytes.Equal(got, fixture.storeBytes) {
					t.Fatalf("the delegate's lifecycle changed while it was away (read error %v)", err)
				}
			}

			clk := agenttest.NewFakeClock()
			restored := restoreWithDelegateStorage(t, fixture, clk)
			defer restored.Close()
			assertDelegateSetAside(t, restored, fixture)
			result := restored.createDelegate(context.Background(), delegateArgs{Task: "independent work", DelegationAllowance: new(0)})
			if result.Err != nil {
				t.Fatalf("independent work beside the unavailable delegate: %v", result.Err)
			}
			clk.Advance(2 * delegateStorageRetryMaxDelay)
			clk.Drain()
			if !restored.delegateController.storageUnavailable(fixture.delegateID) {
				t.Fatal("the delegate returned while its files were still unreadable")
			}
			told := len(delegateStorageNotices(restored, fixture.delegateID))

			heal()
			clk.Advance(2 * delegateStorageRetryMaxDelay)
			clk.Drain()
			if restored.delegateController.storageUnavailable(fixture.delegateID) {
				t.Fatal("the delegate did not return after its files could be read again")
			}
			if got := len(delegateStorageNotices(restored, fixture.delegateID)); got != told+1 {
				t.Fatalf("notices about the delegate = %d after its return, want %d", got, told+1)
			}
			if ids := restored.delegateController.unheldDelegateAttentionIDs(fixture.delegateID); len(ids) != 1 || ids[0] != attentionID {
				t.Fatalf("owed attention after the return = %v, want %q", ids, attentionID)
			}
		})
	}
}

// newReturnableDelegateFixture is an idle delegate that can run again.
func newReturnableDelegateFixture(t *testing.T) idleDelegateRestoreInputFixture {
	t.Helper()
	return returnableDelegateFixture(t, newColdDelegateFixture(t, ""))
}

func returnableDelegateFixture(t *testing.T, cold coldDelegateFixture) idleDelegateRestoreInputFixture {
	t.Helper()
	storePath := delegateResourceStorePath(cold.stateDir, cold.meta.ID)
	storeBytes, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatal(err)
	}
	return idleDelegateRestoreInputFixture{
		meta:           cold.meta,
		client:         cold.client,
		profile:        cold.profile,
		stateDir:       cold.stateDir,
		rootWorkingDir: cold.workspace,
		delegateID:     cold.delegateID,
		storePath:      storePath,
		storeBytes:     storeBytes,
		workingDir:     cold.workspace,
		metaPath:       schema.SessionMetaPath(cold.stateDir, cold.childID),
		transcriptPath: transcriptPath(cold.stateDir, cold.childID),
	}
}

func assertDelegateSetAside(t *testing.T, restored *Session, fixture idleDelegateRestoreInputFixture) {
	t.Helper()
	if got := delegateStorageNotices(restored, fixture.delegateID); len(got) != 1 {
		t.Fatalf("parent agent has %d notices naming the unavailable delegate, want 1", len(got))
	}
	_, err := restored.delegateController.ReserveStart(rootDelegateActor(restored.id), fixture.delegateID)
	if unavailable, ok := errors.AsType[*delegateUnavailableError](err); !ok || unavailable.delegateID != fixture.delegateID || unavailable.reason == "" {
		t.Fatalf("start of the unavailable delegate = %v, want its unavailability with a reason", err)
	}
	restored.delegateController.mu.Lock()
	defer restored.delegateController.mu.Unlock()
	aggregate := restored.delegateController.durable[fixture.delegateID]
	if aggregate == nil || aggregate.Phase != delegatestore.PhaseIdle || !aggregate.Resumable || aggregate.LatestOutcome != nil {
		t.Fatalf("unavailable delegate = %+v, want it idle, resumable and without an outcome", aggregate)
	}
}

// delegateStorageNotices are the messages queued for the agent that name the
// delegate.
func delegateStorageNotices(s *Session, delegateID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var notices []string
	for _, entry := range s.steeringQueue {
		if entry.Kind == events.SteeringKindNotification && strings.Contains(entry.Text, delegateID) {
			notices = append(notices, entry.Text)
		}
	}
	return notices
}

func restoreWithDelegateStorage(t *testing.T, fixture idleDelegateRestoreInputFixture, clk *agenttest.FakeClock) *Session {
	t.Helper()
	restored, err := restoreDelegateResourceBootstrapSessionWithClock(fixture.client, fixture.profile, fixture.rootWorkingDir, fixture.meta, fixture.stateDir,
		testConfig{disableRestoredDelegateNotifyDrive: true, sandboxProber: bwrapCapableProber(fixture.rootWorkingDir)}, clk)
	if err != nil {
		t.Fatalf("restore beside an unreadable delegate: %v", err)
	}
	return restored
}

// oweDelegateShellReport writes a finished command whose report the delegate
// has not received, and returns the journal and the report's attention ID.
func oweDelegateShellReport(t *testing.T, fixture idleDelegateRestoreInputFixture) (string, string) {
	t.Helper()
	childID := strings.TrimSuffix(filepath.Base(fixture.transcriptPath), ".transcript.jsonl")
	journal := filepath.Join(jobsDir(fixture.stateDir, childID), "jobs.jsonl")
	started := time.Unix(1_700_000_200, 0).UTC()
	ended := started.Add(time.Second)
	appendDelegateShellEventsAt(t, journal,
		jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: "job-owed", Type: jobstore.JobShell, OwnerSessionID: childID, ParentDelegateID: fixture.delegateID, StartedAt: &started},
		jobstore.Event{Kind: jobstore.EventJobFinished, TS: ended, JobID: "job-owed", Status: jobstore.StatusCompleted, EndedAt: &ended, TerminalGen: "terminal-owed"},
		jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: ended, JobID: "job-owed", TerminalGen: "terminal-owed"},
	)
	return journal, stableShellAttentionID("job-owed", "terminal-owed")
}

// zeroMiddle damages a text the way a failing disk does: its length stays, and
// a complete line stops being one.
func zeroMiddle(text []byte) []byte {
	damaged := bytes.Clone(text)
	middle := bytes.IndexByte(text, '\n') / 2
	clear(damaged[middle : middle+8])
	return damaged
}

func replaceFileForTest(t *testing.T, path string, change func([]byte) []byte) (heal func()) {
	t.Helper()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	write := func(text []byte) {
		t.Helper()
		if err := os.WriteFile(path, text, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(change(before))
	return func() { write(before) }
}

// A delegate runs only under its parent, so it waits with an unavailable
// parent, while a damaged child leaves its parent free to work.
func TestDelegateStorage_BlocksBelowAndNotAbove(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 3)
	seedDelegateControllerIdle(t, c, "dlg_parent", "")
	seedDelegateControllerIdle(t, c, "dlg_middle", "dlg_parent")
	seedDelegateControllerIdle(t, c, "dlg_leaf", "dlg_middle")
	seedDelegateControllerIdle(t, c, "dlg_sibling", "dlg_parent")
	if !c.noteStorageUnavailable("dlg_middle", os.ErrPermission) {
		t.Fatal("the delegate was not set aside")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, blocked := range map[string]bool{"dlg_parent": false, "dlg_middle": true, "dlg_leaf": true, "dlg_sibling": false} {
		unavailable, ok := errors.AsType[*delegateUnavailableError](c.storageBlockLocked(id))
		if ok != blocked {
			t.Errorf("%s blocked = %t, want %t", id, ok, blocked)
		}
		if ok && unavailable.delegateID != "dlg_middle" {
			t.Errorf("%s names %s as the cause, want dlg_middle", id, unavailable.delegateID)
		}
	}
}

// appendToDelegateJournal adds events to the fixture's lifecycle journal, as an
// earlier process left them, and keeps the fixture's expected bytes with it.
func appendToDelegateJournal(t *testing.T, fixture *idleDelegateRestoreInputFixture, events ...delegatestore.Event) {
	t.Helper()
	store, err := delegatestore.Open(fixture.storePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	stored, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	state, err := delegatestore.Fold(stored)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.AppendBatch(state, events); err != nil {
		t.Fatal(err)
	}
	if fixture.storeBytes, err = os.ReadFile(fixture.storePath); err != nil {
		t.Fatal(err)
	}
}

// addDelegateBelow adds an idle delegate that can run again below parentID.
func addDelegateBelow(t *testing.T, fixture *idleDelegateRestoreInputFixture, delegateID, parentID string) idleDelegateRestoreInputFixture {
	t.Helper()
	store, err := delegatestore.Open(fixture.storePath)
	if err != nil {
		t.Fatal(err)
	}
	stored, err := store.Load()
	_ = store.Close()
	if err != nil {
		t.Fatal(err)
	}
	descriptor := cloneDelegateStartDescriptor(stored[0].Created.Descriptor)
	firstID, childID := descriptor.ChildSessionID, identifier.MustNewSessionID()
	descriptor.ChildSessionID = childID
	descriptor.TranscriptRef = encodeRef("", childID)
	descriptor.ParentDelegateID = parentID
	appendToDelegateJournal(t, fixture, delegatestore.Event{
		Kind:       delegatestore.EventDelegateCreated,
		TS:         stored[0].TS.Add(time.Second),
		DelegateID: delegateID,
		Created:    &delegatestore.DelegateCreated{Descriptor: descriptor},
	})
	meta, err := schema.LoadSessionMeta(fixture.stateDir, firstID)
	if err != nil {
		t.Fatal(err)
	}
	meta.ID = childID
	if err := schema.SaveSessionMeta(fixture.stateDir, meta); err != nil {
		t.Fatal(err)
	}
	writer, err := transcript.NewWriter(transcriptPath(fixture.stateDir, childID), transcript.Header{
		SessionID:       childID,
		ParentSessionID: fixture.meta.ID,
		Task:            descriptor.Task,
		ProfileID:       descriptor.ResolvedProfileID,
		Model:           descriptor.ResolvedModel,
		WorkingDir:      descriptor.WorkingDir,
		Depth:           1,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	below := *fixture
	below.delegateID = delegateID
	below.transcriptPath = transcriptPath(fixture.stateDir, childID)
	appendDelegateShellEventsAt(t, delegateCommandJournal(below))
	return below
}

func delegateCommandJournal(fixture idleDelegateRestoreInputFixture) string {
	return filepath.Join(jobsDir(fixture.stateDir, delegateChildSession(fixture)), "jobs.jsonl")
}

func delegateChildSession(fixture idleDelegateRestoreInputFixture) string {
	return strings.TrimSuffix(filepath.Base(fixture.transcriptPath), ".transcript.jsonl")
}

// finishedRunEvents are a delegate's first run and its report, which its owner
// has not received.
func finishedRunEvents(delegateID, report string) []delegatestore.Event {
	at := time.Unix(1_700_000_300, 0).UTC()
	text, _ := json.Marshal(report)
	terminal, finish := terminalFinishBatch(delegateLease{delegateID: delegateID, generation: 1}, delegatestore.OutcomeCompleted, "", at, delegatestore.TerminalPacket{
		Kind:    delegatestore.PacketReported,
		Message: text,
	})
	finish.RunFinished.Disposition = delegatestore.DispositionReported
	return []delegatestore.Event{delegateControllerRunStartedEvent(delegateID, 1, delegatestore.TriggerInitial, at), terminal, finish}
}

func stopRequestedEvent(delegateID string) delegatestore.Event {
	return delegatestore.Event{
		Kind:                 delegatestore.EventDelegateSubtreeStopRequested,
		TS:                   time.Unix(1_700_000_500, 0).UTC(),
		DelegateID:           delegateID,
		SubtreeStopRequested: &delegatestore.SubtreeStopRequested{TargetDelegateID: delegateID},
	}
}

func retryDelegateStorage(clk *agenttest.FakeClock) {
	clk.Advance(2 * delegateStorageRetryMaxDelay)
	clk.Drain()
}

func pendingDeliveryCount(s *Session, ownerDelegateID string) int {
	c := s.delegateController
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for _, aggregate := range c.durable {
		for _, delivery := range aggregate.PendingDeliveries {
			if delivery.OwnerDelegateID == ownerDelegateID {
				count++
			}
		}
	}
	return count
}

// Every report to an unavailable delegate waits in the journal, however many
// there are, and all of them reach the delegate when it returns.
func TestDelegateStorage_ReportsWaitForTheirUnavailableOwner(t *testing.T) {
	fixture := newReturnableDelegateFixture(t)
	owner := delegateChildSession(fixture)
	appendDelegateShellEventsAt(t, delegateCommandJournal(fixture))
	for _, id := range []string{"dlg_first", "dlg_second"} {
		addDelegateBelow(t, &fixture, id, fixture.delegateID)
		appendToDelegateJournal(t, &fixture, finishedRunEvents(id, "report of "+id)...)
	}
	var refuse atomic.Bool
	refuse.Store(true)
	clk := agenttest.NewFakeClock()
	testOnly := testConfig{
		disableRestoredDelegateNotifyDrive: true,
		sandboxProber:                      bwrapCapableProber(fixture.rootWorkingDir),
		delegateAttentionOpenWriter: func(path, sessionID string) (*transcript.Writer, []transcript.Entry, error) {
			if sessionID == owner && refuse.Load() {
				return nil, nil, &os.PathError{Op: "open", Path: path, Err: syscall.EIO}
			}
			return transcript.OpenWriterForSession(path, sessionID)
		},
	}
	restored, err := restoreDelegateResourceBootstrapSessionWithClock(fixture.client, fixture.profile, fixture.rootWorkingDir, fixture.meta, fixture.stateDir, testOnly, clk)
	if err != nil {
		t.Fatalf("restore with two reports for a delegate that cannot take them: %v", err)
	}
	defer restored.Close()
	if !restored.delegateController.storageUnavailable(fixture.delegateID) {
		t.Fatal("the owner that takes no report was not set aside")
	}
	if got := pendingDeliveryCount(restored, fixture.delegateID); got != 2 {
		t.Fatalf("reports waiting for the unavailable owner = %d, want 2", got)
	}
	// Another reader can find the damage after a report was planned for the
	// owner's transcript.
	c := restored.delegateController
	c.mu.Lock()
	entry := c.unavailable[fixture.delegateID]
	delete(c.unavailable, fixture.delegateID)
	planned := c.replayDeliveriesForOwnerLocked(fixture.delegateID)
	c.unavailable[fixture.delegateID] = entry
	c.mu.Unlock()
	if len(planned) == 0 {
		t.Fatal("no report was planned")
	}
	for _, plan := range planned {
		if _, err := restored.deliverDelegatedPlan(plan); err != nil {
			t.Fatalf("a report planned before the damage was found stops its sender: %v", err)
		}
	}
	refuse.Store(false)
	retryDelegateStorage(clk)
	if got := pendingDeliveryCount(restored, fixture.delegateID); got != 0 {
		t.Fatalf("reports still waiting after the owner's return = %d", got)
	}
	fold, err := readDelegateAttentionFold(fixture.transcriptPath, owner)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(fold.order); got != 2 {
		t.Fatalf("reports in the owner's transcript = %d, want 2", got)
	}
	for _, id := range []string{"dlg_first", "dlg_second"} {
		if _, err := restored.delegateController.ReserveStart(rootDelegateActor(restored.id), id); errors.As(err, new(*delegateUnavailableError)) {
			t.Errorf("%s is still held back after its parent's return: %v", id, err)
		}
	}
}

// A stop that completes over an unavailable delegate also settles what it could
// not see: the delegate comes back idle and owes nothing from before the stop.
func TestDelegateStorage_StopOverAnUnavailableDelegateHoldsAfterItsReturn(t *testing.T) {
	routes := []struct {
		name string
		// before is what the earlier process left; during acts on the restored root.
		before func(t *testing.T, fixture *idleDelegateRestoreInputFixture, parentID string)
		during func(t *testing.T, restored *Session, parentID string)
	}{
		{"restart in the middle of a stop of the delegate", func(t *testing.T, fixture *idleDelegateRestoreInputFixture, _ string) {
			appendToDelegateJournal(t, fixture, stopRequestedEvent(fixture.delegateID))
		}, func(*testing.T, *Session, string) {}},
		{"restart in the middle of a stop above it", func(t *testing.T, fixture *idleDelegateRestoreInputFixture, parentID string) {
			appendToDelegateJournal(t, fixture, stopRequestedEvent(parentID))
		}, func(*testing.T, *Session, string) {}},
		{"stop above it while it is away", func(*testing.T, *idleDelegateRestoreInputFixture, string) {}, func(t *testing.T, restored *Session, parentID string) {
			result, _, _, err := restored.delegateController.StopSubtreeAndDrive(context.Background(), rootDelegateActor(restored.id), parentID)
			if err != nil {
				t.Fatal(err)
			}
			waitForTestSignal(t, result.done, "the stop above the unavailable delegate")
		}},
	}
	for _, route := range routes {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, restart before the return %t", route.name, restart), func(t *testing.T) {
				parent := newReturnableDelegateFixture(t)
				appendDelegateShellEventsAt(t, delegateCommandJournal(parent))
				parentID := parent.delegateID
				fixture := addDelegateBelow(t, &parent, "dlg_damaged", parentID)
				journal, _ := oweDelegateShellReport(t, fixture)
				appendColdAttentionRow(t, fixture.transcriptPath, delegateChildSession(fixture), "watch:owed", "owed before the stop")
				route.before(t, &fixture, parentID)
				heal := replaceFileForTest(t, journal, zeroMiddle)

				clk := agenttest.NewFakeClock()
				restored := restoreWithDelegateStorage(t, fixture, clk)
				defer func() { restored.Close() }()
				route.during(t, restored, parentID)
				if !restored.delegateController.storageUnavailable(fixture.delegateID) {
					t.Fatal("the delegate was not set aside")
				}
				heal()
				if restart {
					restored.Close()
					restored = restoreWithDelegateStorage(t, fixture, clk)
				} else {
					retryDelegateStorage(clk)
				}
				c := restored.delegateController
				if c.storageUnavailable(fixture.delegateID) {
					t.Fatal("the delegate did not return")
				}
				if ids := c.unheldDelegateAttentionIDs(fixture.delegateID); len(ids) != 0 {
					t.Fatalf("the stopped delegate owes itself a turn for %v", ids)
				}
				records, err := loadJobRecordsForTest(journal)
				if err != nil {
					t.Fatal(err)
				}
				if state := records["job-owed"].NotifyState; state != jobstore.NotifyConsumed {
					t.Fatalf("report of the command the stop covered = %q, want it settled", state)
				}
				if notices := delegateStorageNotices(restored, fixture.delegateID); !restart && len(notices) != 2 {
					t.Fatalf("notices about the delegate = %d, want one for each change", len(notices))
				}
			})
		}
	}
}

func loadJobRecordsForTest(path string) (map[string]*jobstore.JobRecord, error) {
	events, err := jobstore.ReadEvents(path)
	return jobstore.Fold(events), err
}

// Work a delegate gets after a stop is new work, so a start does not drop it.
func TestDelegateStorage_WorkAfterACompletedStopIsKept(t *testing.T) {
	fixture := newReturnableDelegateFixture(t)
	request := stopRequestedEvent(fixture.delegateID)
	appendToDelegateJournal(t, &fixture, request)
	stored, err := delegatestoreEventsForTest(fixture.storePath)
	if err != nil {
		t.Fatal(err)
	}
	appendToDelegateJournal(t, &fixture, delegatestore.Event{
		Kind:                 delegatestore.EventDelegateSubtreeStopCompleted,
		TS:                   request.TS.Add(time.Second),
		DelegateID:           fixture.delegateID,
		SubtreeStopCompleted: &delegatestore.SubtreeStopCompleted{RequestSeq: stored[len(stored)-1].Seq},
	})
	after := request.TS.Add(time.Minute)
	if _, err := appendColdDelegateNotificationDurablyWithOpen(fixture.transcriptPath, delegateChildSession(fixture), "watch:new", "after the stop", after, transcript.OpenWriterForSession); err != nil {
		t.Fatal(err)
	}
	restored := restoreWithDelegateStorage(t, fixture, agenttest.NewFakeClock())
	defer restored.Close()
	c := restored.delegateController
	c.mu.Lock()
	rows := slices.Clone(c.durable[fixture.delegateID].PendingAttention)
	c.mu.Unlock()
	if len(rows) != 1 || rows[0].AttentionID != "watch:new" {
		t.Fatalf("owed attention = %+v, want the message sent after the stop", rows)
	}
	if ids := c.unheldDelegateAttentionIDs(fixture.delegateID); len(ids) != 0 {
		t.Fatalf("attention that wakes the stopped delegate = %v", ids)
	}
}

func delegatestoreEventsForTest(path string) ([]delegatestore.Event, error) {
	store, err := delegatestore.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = store.Close() }()
	return store.Load()
}

// A stop aimed at an unavailable delegate cannot settle its commands, so it is
// refused and recorded nowhere.
func TestDelegateStorage_StopOfAnUnavailableDelegateIsRefused(t *testing.T) {
	fixture := newReturnableDelegateFixture(t)
	journal, _ := oweDelegateShellReport(t, fixture)
	replaceFileForTest(t, journal, zeroMiddle)
	restored := restoreWithDelegateStorage(t, fixture, agenttest.NewFakeClock())
	defer restored.Close()
	_, _, _, err := restored.delegateController.StopSubtreeAndDrive(context.Background(), rootDelegateActor(restored.id), fixture.delegateID)
	if !errors.As(err, new(*delegateUnavailableError)) {
		t.Fatalf("stop of the unavailable delegate = %v, want its unavailability", err)
	}
	if got, err := os.ReadFile(fixture.storePath); err != nil || !bytes.Equal(got, fixture.storeBytes) {
		t.Fatalf("the refused stop was recorded (read error %v)", err)
	}
}

// While the root retries, a file can be missing only because someone is putting
// it back. Nothing about the delegate is decided from its absence.
func TestDelegateStorage_AMissingFileDuringARetryDecidesNothing(t *testing.T) {
	for name, pathOf := range map[string]func(fixture idleDelegateRestoreInputFixture) string{
		"command journal":   delegateCommandJournal,
		"transcript":        func(fixture idleDelegateRestoreInputFixture) string { return fixture.transcriptPath },
		"session metadata":  func(fixture idleDelegateRestoreInputFixture) string { return fixture.metaPath },
		"working directory": func(fixture idleDelegateRestoreInputFixture) string { return fixture.workingDir },
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newReturnableDelegateFixture(t)
			journal, attentionID := oweDelegateShellReport(t, fixture)
			heal := replaceFileForTest(t, journal, zeroMiddle)
			clk := agenttest.NewFakeClock()
			restored := restoreWithDelegateStorage(t, fixture, clk)
			defer restored.Close()
			heal()
			path := pathOf(fixture)
			if err := os.Rename(path, path+".away"); err != nil {
				t.Fatal(err)
			}
			retryDelegateStorage(clk)
			assertDelegateSetAside(t, restored, fixture)
			if err := os.Rename(path+".away", path); err != nil {
				t.Fatal(err)
			}
			retryDelegateStorage(clk)
			if ids := restored.delegateController.unheldDelegateAttentionIDs(fixture.delegateID); len(ids) != 1 || ids[0] != attentionID {
				t.Fatalf("owed attention after the return = %v, want %q", ids, attentionID)
			}
		})
	}
}

// A delegate set aside for its metadata or working directory returns like one
// set aside for its journal.
func TestDelegateStorage_ReturnsAfterARefusedRestoreInput(t *testing.T) {
	for _, name := range []string{"metadata", "working directory"} {
		t.Run(name, func(t *testing.T) {
			fixture := newReturnableDelegateFixture(t)
			_, attentionID := oweDelegateShellReport(t, fixture)
			refused := map[string]string{"metadata": fixture.metaPath, "working directory": fixture.workingDir}[name]
			var refuse atomic.Bool
			refuse.Store(true)
			fault := func(op, path string) error {
				if refuse.Load() && path == refused {
					return &os.PathError{Op: op, Path: path, Err: syscall.EACCES}
				}
				return nil
			}
			clk := agenttest.NewFakeClock()
			restored, err := restoreDelegateResourceBootstrapSessionWithClock(fixture.client, fixture.profile, fixture.rootWorkingDir, fixture.meta, fixture.stateDir, testConfig{
				disableRestoredDelegateNotifyDrive: true,
				sandboxProber:                      bwrapCapableProber(fixture.rootWorkingDir),
				delegateRestoreStat: func(path string) (os.FileInfo, error) {
					if err := fault("stat", path); err != nil {
						return nil, err
					}
					return os.Stat(path)
				},
				delegateRestoreReadFile: func(path string) ([]byte, error) {
					if err := fault("open", path); err != nil {
						return nil, err
					}
					return os.ReadFile(path)
				},
			}, clk)
			if err != nil {
				t.Fatal(err)
			}
			defer restored.Close()
			assertDelegateSetAside(t, restored, fixture)
			refuse.Store(false)
			retryDelegateStorage(clk)
			if restored.delegateController.storageUnavailable(fixture.delegateID) {
				t.Fatal("the delegate did not return")
			}
			if ids := restored.delegateController.unheldDelegateAttentionIDs(fixture.delegateID); len(ids) != 1 || ids[0] != attentionID {
				t.Fatalf("owed attention after the return = %v, want %q", ids, attentionID)
			}
		})
	}
}

// A return that meets more damage half way leaves the delegate away with the
// damage that holds now, and nobody hears that it is back until it is.
func TestDelegateStorage_AFailedReturnIsNotAnnounced(t *testing.T) {
	fixture := newReturnableDelegateFixture(t)
	journal, _ := oweDelegateShellReport(t, fixture)
	heal := replaceFileForTest(t, journal, zeroMiddle)
	clk := agenttest.NewFakeClock()
	restored := restoreWithDelegateStorage(t, fixture, clk)
	defer restored.Close()
	reason := func() string {
		c := restored.delegateController
		c.mu.Lock()
		defer c.mu.Unlock()
		if entry := c.unavailable[fixture.delegateID]; entry != nil {
			return entry.reason
		}
		return ""
	}
	first := reason()
	healTranscript := replaceFileForTest(t, fixture.transcriptPath, zeroMiddle)
	heal()
	retryDelegateStorage(clk)
	assertDelegateSetAside(t, restored, fixture)
	second := reason()
	if second == first {
		t.Fatalf("the delegate is refused for the damage that was repaired: %q", first)
	}
	if err := os.Rename(fixture.metaPath, fixture.metaPath+".away"); err != nil {
		t.Fatal(err)
	}
	retryDelegateStorage(clk)
	assertDelegateSetAside(t, restored, fixture)
	if got := reason(); got == second {
		t.Fatalf("the delegate is refused for the damage found before: %q", got)
	}
	if err := os.Rename(fixture.metaPath+".away", fixture.metaPath); err != nil {
		t.Fatal(err)
	}
	healTranscript()
	retryDelegateStorage(clk)
	if restored.delegateController.storageUnavailable(fixture.delegateID) {
		t.Fatal("the delegate did not return")
	}
	if got := len(delegateStorageNotices(restored, fixture.delegateID)); got != 2 {
		t.Fatalf("notices about the delegate = %d after its return, want 2", got)
	}
}

// Only files keep a delegate away. A delegate that cannot be opened for another
// reason is back, takes the reports that waited for it, and can be started.
func TestDelegateStorage_ADelegateThatCannotBeOpenedIsBack(t *testing.T) {
	fixture := newReturnableDelegateFixture(t)
	journal, _ := oweDelegateShellReport(t, fixture)
	addDelegateBelow(t, &fixture, "dlg_below", fixture.delegateID)
	appendToDelegateJournal(t, &fixture, finishedRunEvents("dlg_below", "report")...)
	heal := replaceFileForTest(t, journal, zeroMiddle)
	clk := agenttest.NewFakeClock()
	restored := restoreWithDelegateStorage(t, fixture, clk)
	defer restored.Close()
	plan := filepath.Join(fixture.stateDir, "tasks", delegateChildSession(fixture)+".json")
	if err := os.MkdirAll(filepath.Dir(plan), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plan, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	heal()
	retryDelegateStorage(clk)
	c := restored.delegateController
	if c.storageUnavailable(fixture.delegateID) {
		t.Fatal("the delegate is still refused for files that can be read")
	}
	if got := len(delegateStorageNotices(restored, fixture.delegateID)); got != 2 {
		t.Fatalf("notices about the delegate = %d after its return, want 2", got)
	}
	if got := pendingDeliveryCount(restored, fixture.delegateID); got != 0 {
		t.Fatalf("reports still waiting after the return = %d", got)
	}
	reservation, err := c.ReserveStart(rootDelegateActor(restored.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("start of the returned delegate: %v", err)
	}
	if err := c.AbortStart(reservation); err != nil {
		t.Fatal(err)
	}
}

// A message can start the delegate while its return is under way.
func TestDelegateStorage_ADelegateStartedDuringItsReturnIsBack(t *testing.T) {
	fixture := newReturnableDelegateFixture(t)
	journal, _ := oweDelegateShellReport(t, fixture)
	addDelegateBelow(t, &fixture, "dlg_below", fixture.delegateID)
	appendToDelegateJournal(t, &fixture, finishedRunEvents("dlg_below", "report")...)
	heal := replaceFileForTest(t, journal, zeroMiddle)
	clk := agenttest.NewFakeClock()
	restored := restoreWithDelegateStorage(t, fixture, clk)
	defer restored.Close()
	c := restored.delegateController
	started := false
	emit := c.emitUpdate
	c.emitUpdate = func(plan delegateUpdatePlan) {
		if !started && !c.storageUnavailable(fixture.delegateID) {
			started = true
			reservation, err := c.ReserveStart(rootDelegateActor(restored.id), fixture.delegateID)
			if err == nil {
				_, err = c.CommitStart(reservation)
			}
			if err != nil {
				t.Errorf("start during the return: %v", err)
			}
		}
		emit(plan)
	}
	heal()
	retryDelegateStorage(clk)
	if !started {
		t.Fatal("the return gave no moment for a start")
	}
	if c.storageUnavailable(fixture.delegateID) {
		t.Fatal("the delegate that has started is listed as away")
	}
}

// A return is no reason to run: a delegate whose run was lost rests afterwards,
// as it does after any start, with the ends of its commands in its journal. The
// watch news it had for others goes out all the same.
func TestDelegateStorage_ADelegateThatLostItsRunRestsAfterItsReturn(t *testing.T) {
	fixture := newReturnableDelegateFixture(t)
	at := time.Unix(1_700_000_300, 0).UTC()
	appendToDelegateJournal(t, &fixture, delegateControllerRunStartedEvent(fixture.delegateID, 1, delegatestore.TriggerInitial, at))
	journal, childID := delegateCommandJournal(fixture), delegateChildSession(fixture)
	shell := func(jobID string) jobstore.Event {
		return jobstore.Event{Kind: jobstore.EventJobStarted, TS: at, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: childID, ParentDelegateID: fixture.delegateID, StartedAt: &at}
	}
	appendDelegateShellEventsAt(t, journal, shell("job-running"), shell("job-ended"),
		jobstore.Event{Kind: jobstore.EventJobFinished, TS: at, JobID: "job-ended", Status: jobstore.StatusCompleted, EndedAt: &at, TerminalGen: "terminal-ended"})
	news := watchSendOwedTo(fixture, "for-root", 0)
	news.Key.VisibleSessionID, news.Key.ResolvedSendTo = childID, fixture.meta.ID
	news.SourceDelegateID, news.SourceDelegateGeneration = fixture.delegateID, 1
	news.ReceiverDelegateID, news.ReceiverSessionID = "", fixture.meta.ID
	saveWatchSend(t, journal, news)
	heal := replaceFileForTest(t, journal, zeroMiddle)
	clk := agenttest.NewFakeClock()
	restored := restoreWithDelegateStorage(t, fixture, clk)
	defer restored.Close()
	c := restored.delegateController
	if !c.storageUnavailable(fixture.delegateID) {
		t.Fatal("the delegate was not set aside")
	}
	heal()
	retryDelegateStorage(clk)
	if c.storageUnavailable(fixture.delegateID) {
		t.Fatal("the delegate did not return")
	}
	if ids := c.unheldDelegateAttentionIDs(fixture.delegateID); len(ids) != 0 {
		t.Errorf("the return wakes the resting delegate for %v", ids)
	}
	if c.residentDelegateRuntime(fixture.delegateID) != nil {
		t.Error("the return opened a delegate that owes nothing")
	}
	records, err := loadJobRecordsForTest(journal)
	if err != nil {
		t.Fatal(err)
	}
	if !records["job-running"].Status.IsTerminal() {
		t.Error("the lost command has no end")
	}
	if got := countAttentionEntries(t, transcriptPath(fixture.stateDir, fixture.meta.ID), stableWatchAttentionID(news)); got != 1 {
		t.Errorf("the root has the news of the returned delegate %d times, want once", got)
	}
}

// An unavailable delegate, the ones below it and what waits for them do no work
// in this process, so they do not keep it alive.
func TestDelegateStorage_UnavailableSubtreeDoesNotHoldRetirement(t *testing.T) {
	fixture := newReturnableDelegateFixture(t)
	journal, _ := oweDelegateShellReport(t, fixture)
	below := addDelegateBelow(t, &fixture, "dlg_below", fixture.delegateID)
	appendToDelegateJournal(t, &fixture, finishedRunEvents(below.delegateID, "waits for its owner")...)
	oweDelegateShellReport(t, below)
	replaceFileForTest(t, journal, zeroMiddle)
	restored := restoreWithDelegateStorage(t, fixture, agenttest.NewFakeClock())
	defer restored.Close()
	c := restored.delegateController
	if len(c.unheldDelegateAttentionIDs(below.delegateID)) == 0 || pendingDeliveryCount(restored, fixture.delegateID) != 1 {
		t.Fatal("the delegate below owes nothing, so the test shows nothing")
	}
	full, _, err := c.retirementEvidence()
	if err != nil {
		t.Fatal(err)
	}
	for _, blocker := range append(full, c.retirementNonBlockingEvidenceRead(true)...) {
		if blocker.DelegateID != "" {
			t.Errorf("retirement is held by %+v", blocker)
		}
	}
}

// Neither the looks at the damaged files nor the notice that waits for the next
// turn is work, so an idle root with an unavailable delegate retires on time.
func TestDelegateStorage_AnUnavailableDelegateLetsTheProcessRetire(t *testing.T) {
	fixture := newReturnableDelegateFixture(t)
	appendDelegateShellEventsAt(t, delegateCommandJournal(fixture))
	replaceFileForTest(t, fixture.transcriptPath, zeroMiddle)
	clk := agenttest.NewFakeClock()
	root := restoreWithDelegateStorage(t, fixture, clk)
	defer root.Close()
	if len(delegateStorageNotices(root, fixture.delegateID)) != 1 {
		t.Fatal("no notice waits, so the test shows nothing")
	}
	const idle = time.Hour
	c, err := NewRetirementController(idle, clk)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	// The one sweep of the worktree lanes after a start is work and comes first.
	clk.Advance(idle)
	clk.Drain()
	c.mu.Lock()
	since := clk.Now()
	c.eligibleSince = since
	c.mu.Unlock()
	for range 4 {
		retryDelegateStorage(clk)
	}
	clk.Advance(2 * idle)
	clk.Drain()
	if !root.delegateController.storageUnavailable(fixture.delegateID) {
		t.Fatal("the delegate returned, so the test shows nothing")
	}
	c.mu.Lock()
	kept := c.eligibleSince.Equal(since)
	c.mu.Unlock()
	if !kept {
		t.Error("a look at the damaged files started the idle time again")
	}
	claim, state, err := c.TryClaim(false)
	if err != nil || claim == nil {
		t.Fatalf("the idle process does not retire: %+v %v", state, err)
	}
}

// A closed delegate takes no more work, so its unreadable files keep neither
// the retry running nor the end of the root from settling its relatives.
func TestDelegateStorage_ClosedDelegateHoldsNothingBack(t *testing.T) {
	parent := newReturnableDelegateFixture(t)
	appendDelegateShellEventsAt(t, delegateCommandJournal(parent))
	fixture := addDelegateBelow(t, &parent, "dlg_closed", parent.delegateID)
	journal, _ := oweDelegateShellReport(t, fixture)
	appendToDelegateJournal(t, &fixture, delegatestore.Event{
		Kind:               delegatestore.EventDelegateResumabilityClosed,
		DelegateID:         fixture.delegateID,
		ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: "test"},
	})
	replaceFileForTest(t, journal, zeroMiddle)
	restored := restoreWithDelegateStorage(t, fixture, agenttest.NewFakeClock())
	c := restored.delegateController
	c.mu.Lock()
	retrying := c.storageRetry.active
	c.mu.Unlock()
	if retrying {
		t.Error("the root keeps looking at the files of a closed delegate")
	}
	if got := len(delegateStorageNotices(restored, fixture.delegateID)); got != 0 {
		t.Errorf("notices about a closed delegate = %d", got)
	}
	restored.Close()
	stored, err := delegatestoreEventsForTest(fixture.storePath)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(stored, func(event delegatestore.Event) bool {
		return event.SubtreeStopCompleted != nil && event.DelegateID == parent.delegateID
	}) {
		t.Error("the end of the root did not settle the healthy parent of a closed delegate")
	}
}

// A return reconciles a live tree. A row whose message is not in the transcript
// yet was queued a moment ago, so only a start may resolve it.
func TestDelegateStorage_ReturnNeverResolvesARow(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 4, 3)
	seedDelegateControllerIdle(t, c, "dlg_back", "")
	appendColdAttentionRow(t, transcriptPath(c.stateDir, "child-dlg_back"), "child-dlg_back", "watch:written", "written")
	c.seedAttentionRowForTest("dlg_back", "watch:queued", true)
	if err := c.reconcileDelegateAttentionFromTranscriptsPreserving(nil, map[string]struct{}{"dlg_back": {}}); err != nil {
		t.Fatal(err)
	}
	ids := c.unheldDelegateAttentionIDs("dlg_back")
	if !slices.Contains(ids, "watch:queued") || !slices.Contains(ids, "watch:written") {
		t.Fatalf("rows after the return = %v, want both the queued and the written one", ids)
	}
}

// The agent above hears of the damage once for as long as it remembers it, also
// when the root starts again.
func TestDelegateStorage_TheSameDamageIsToldOnce(t *testing.T) {
	cold := newColdDelegateFixture(t, "")
	cold.adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "noted") },
	})
	fixture := returnableDelegateFixture(t, cold)
	journal, _ := oweDelegateShellReport(t, fixture)
	replaceFileForTest(t, journal, zeroMiddle)
	restored := restoreWithDelegateStorage(t, fixture, agenttest.NewFakeClock())
	assertDelegateSetAside(t, restored, fixture)
	if _, err := restored.ProcessInput(context.Background(), "go on", nil); err != nil {
		t.Fatal(err)
	}
	if err := schema.SaveSessionMeta(fixture.stateDir, restored.Meta()); err != nil {
		t.Fatal(err)
	}
	fixture.meta = restored.Meta()
	restored.Close()
	again := restoreWithDelegateStorage(t, fixture, agenttest.NewFakeClock())
	defer again.Close()
	if !again.delegateController.storageUnavailable(fixture.delegateID) {
		t.Fatal("the delegate was not set aside again")
	}
	if got := len(delegateStorageNotices(again, fixture.delegateID)); got != 0 {
		t.Fatalf("the agent was told the same thing %d more times", got)
	}
}

// lastStorageNoticeIsReturn reports whether the latest message the agent has or
// will read about the delegate's files says what is so once it is back.
func lastStorageNoticeIsReturn(t *testing.T, s *Session, delegateID string) bool {
	t.Helper()
	s.delegateController.mu.Lock()
	name := s.delegateController.durable[delegateID].Descriptor.Name
	s.delegateController.mu.Unlock()
	back := delegateAvailableNotice(delegateID, name)
	return back.lastIn(s.heardDelegateStorage()) == back.text
}

// An agent that was told to go on without a delegate hears that it is back,
// also when the files were repaired while no process ran.
func TestDelegateStorage_AReturnBetweenTwoStartsIsToldOnce(t *testing.T) {
	cold := newColdDelegateFixture(t, "")
	cold.adapter.setSteps(slices.Repeat([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "noted") },
	}, 4))
	fixture := returnableDelegateFixture(t, cold)
	heal := replaceFileForTest(t, fixture.transcriptPath, zeroMiddle)
	turnAndClose := func(root *Session) {
		t.Helper()
		if _, err := root.ProcessInput(tripwireCtx(t), "go on", nil); err != nil {
			t.Fatal(err)
		}
		fixture.meta = root.Meta()
		if err := schema.SaveSessionMeta(fixture.stateDir, fixture.meta); err != nil {
			t.Fatal(err)
		}
		root.Close()
	}
	away := restoreWithDelegateStorage(t, fixture, agenttest.NewFakeClock())
	assertDelegateSetAside(t, away, fixture)
	turnAndClose(away)
	heal()

	back := restoreWithDelegateStorage(t, fixture, agenttest.NewFakeClock())
	if got := len(delegateStorageNotices(back, fixture.delegateID)); got != 1 || !lastStorageNoticeIsReturn(t, back, fixture.delegateID) {
		t.Fatalf("notices of the return = %d, want 1 that says so", got)
	}
	turnAndClose(back)

	again := restoreWithDelegateStorage(t, fixture, agenttest.NewFakeClock())
	defer again.Close()
	if got := len(delegateStorageNotices(again, fixture.delegateID)); got != 0 {
		t.Fatalf("the return was told %d more times", got)
	}
}

// A delegate that waits for one below it hears of the return when it is opened
// again, because nothing can be told to it while it is closed.
func TestDelegateStorage_AClosedListenerHearsOfTheReturnWhenOpened(t *testing.T) {
	cold := newColdDelegateFixture(t, "")
	fixture := returnableDelegateFixture(t, cold)
	appendDelegateShellEventsAt(t, delegateCommandJournal(fixture))
	below := addDelegateBelow(t, &fixture, "dlg_below", fixture.delegateID)
	var told atomic.Bool
	cold.adapter.setSteps(slices.Repeat([]func(llm.Request) llm.Response{func(req llm.Request) llm.Response {
		if requestContainsText(req, below.delegateID) {
			told.Store(true)
		}
		return agenttest.CommunicateResponse(true, "noted")
	}}, 4))
	heal := replaceFileForTest(t, below.transcriptPath, zeroMiddle)
	root := restoreWithDelegateStorage(t, fixture, agenttest.NewFakeClock())
	if out := (delegateRuntime{owner: root}).send(tripwireCtx(t), fixture.delegateID, "go on", 0); out.result.Err != nil {
		t.Fatal(out.result.Err)
	}
	c := root.delegateController
	testwait.Until(t, "the delegate above to end its run", func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		return !c.durable[fixture.delegateID].CurrentRunOpen
	})
	if !told.Load() {
		t.Fatal("the delegate above did not read that the one below is away")
	}
	root.Close()
	heal()

	root = restoreWithDelegateStorage(t, fixture, agenttest.NewFakeClock())
	defer root.Close()
	_, listener, err := root.restoreColdDelegateAttentionRuntime(fixture.delegateID)
	if err != nil {
		t.Fatal(err)
	}
	if !lastStorageNoticeIsReturn(t, listener.sess, below.delegateID) {
		t.Fatal("the delegate above still believes the returned one is away")
	}
}

// Files that turn out to be damaged when their owner's parent returns are told
// like damage that a start finds.
func TestDelegateStorage_DamageFoundAtTheParentsReturnIsTold(t *testing.T) {
	fixture := newReturnableDelegateFixture(t)
	appendDelegateShellEventsAt(t, delegateCommandJournal(fixture))
	below := addDelegateBelow(t, &fixture, "dlg_below", fixture.delegateID)
	heal := replaceFileForTest(t, fixture.transcriptPath, zeroMiddle)
	clk := agenttest.NewFakeClock()
	root := restoreWithDelegateStorage(t, fixture, clk)
	defer root.Close()
	replaceFileForTest(t, below.transcriptPath, zeroMiddle)
	heal()
	retryDelegateStorage(clk)
	if root.delegateController.storageUnavailable(fixture.delegateID) || !root.delegateController.storageUnavailable(below.delegateID) {
		t.Fatal("the test needs the parent back and the delegate below it away")
	}
	if got := len(delegateStorageNotices(root, below.delegateID)); got != 1 {
		t.Fatalf("notices of the damage below = %d, want 1", got)
	}
}

// A row without a time may have come after the stop, so no stop settles it.
func TestDelegateStopHistory_ARowWithoutATimeIsKept(t *testing.T) {
	h := delegateStopHistory{completedAt: map[string]time.Time{"dlg": time.Unix(100, 0)}}
	if h.covers("dlg", time.Time{}) || !h.covers("dlg", time.Unix(99, 0)) {
		t.Fatal("a stop settles the rows that came before it and no others")
	}
}

// The returned delegate takes the turn it owed, and its parent hears the report.
func TestDelegateStorage_ParentHearsTheReturnedDelegate(t *testing.T) {
	cold := newColdDelegateFixture(t, "")
	fixture := returnableDelegateFixture(t, cold)
	journal, _ := oweDelegateShellReport(t, fixture)
	heal := replaceFileForTest(t, journal, zeroMiddle)
	const report = "report-of-the-returned-delegate"
	var heard atomic.Bool
	// The notice can start a turn of the parent before the delegate has run.
	turn := func(req llm.Request) llm.Response {
		if !offersTools(req) {
			return agenttest.CommunicateResponse(true, report)
		}
		if requestContainsText(req, report) {
			heard.Store(true)
		}
		return agenttest.CommunicateResponse(true, "thanks")
	}
	cold.adapter.setSteps(slices.Repeat([]func(llm.Request) llm.Response{turn}, 10))
	clk := agenttest.NewFakeClock()
	restored, err := restoreDelegateResourceBootstrapSessionWithClock(fixture.client, fixture.profile, fixture.rootWorkingDir, fixture.meta, fixture.stateDir,
		testConfig{sandboxProber: bwrapCapableProber(fixture.rootWorkingDir)}, clk)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if cold.adapter.cursor() != 0 {
		t.Fatal("the unavailable delegate ran")
	}
	heal()
	retryDelegateStorage(clk)
	// The wake that a return sends starts such a turn.
	if _, err := restored.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
		t.Fatal(err)
	}
	waitForRootAttention(t, restored, 1)
	if _, err := restored.ProcessInput(tripwireCtx(t), "go on", nil); err != nil {
		t.Fatal(err)
	}
	if !heard.Load() {
		t.Fatal("the parent's turn does not show the report of the returned delegate")
	}
}

// A closed delegate never returns, so nothing waits for its journal: the copies
// of its commands end when it is closed, and at a start that finds it closed.
func TestDelegateStorage_CopiesOfAClosedDelegatesCommandsEnd(t *testing.T) {
	for _, atStart := range []bool{true, false} {
		t.Run(fmt.Sprintf("closed before the start=%t", atStart), func(t *testing.T) {
			fixture := newReturnableDelegateFixture(t)
			below := addDelegateBelow(t, &fixture, "dlg_below", fixture.delegateID)
			started := time.Unix(1_700_000_200, 0).UTC()
			command := func(visible string) jobstore.Event {
				return jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: "job-below", Type: jobstore.JobShell, OwnerSessionID: delegateChildSession(below),
					ParentDelegateID: below.delegateID, VisibleToSession: visible, StartedAt: &started}
			}
			appendDelegateShellEventsAt(t, delegateCommandJournal(below), command(""))
			appendDelegateShellEventsAt(t, delegateCommandJournal(fixture), command(delegateChildSession(fixture)))
			appendDelegateShellEventsAt(t, rootCommandJournal(fixture), command(fixture.meta.ID))
			replaceFileForTest(t, delegateCommandJournal(below), zeroMiddle)
			closure := delegatestore.Event{Kind: delegatestore.EventDelegateResumabilityClosed, TS: started.Add(time.Hour), DelegateID: below.delegateID,
				ResumabilityClosed: &delegatestore.ResumabilityClosed{Reason: sharedWorkspaceLaneRemovalReason}}
			if atStart {
				appendToDelegateJournal(t, &fixture, closure)
			}
			root := restoreWithDelegateStorage(t, fixture, agenttest.NewFakeClock())
			defer root.Close()
			c := root.delegateController
			if !c.storageUnavailable(below.delegateID) {
				t.Fatal("the delegate was not set aside")
			}
			if !atStart {
				_, sub, err := root.restoreColdDelegateAttentionRuntime(fixture.delegateID)
				if err != nil {
					t.Fatal(err)
				}
				plans, err := c.closeSharedDelegateResumability(sub.sess, below.delegateID, sharedWorkspaceLaneRemovalReason)
				if err != nil {
					t.Fatal(err)
				}
				c.emitDelegateUpdates(plans)
			}
			for _, journal := range []string{delegateCommandJournal(fixture), rootCommandJournal(fixture)} {
				records, err := loadJobRecordsForTest(journal)
				if err != nil {
					t.Fatal(err)
				}
				if records["job-below"].Status == jobstore.StatusRunning {
					t.Errorf("the command of the closed delegate still runs in %s", journal)
				}
			}
		})
	}
}

// The agent can dispose of the lane of a delegate whose files cannot be read.
func TestDelegateStorage_DisposalEndsTheCopiesOfTheDelegatesCommands(t *testing.T) {
	r := newWorktreeRepo(t)
	delegateID, _, _ := r.seedIsolationLane(t)
	c := r.s.delegateController
	owner := delegateAggregateSnapshot(t, c, delegateID).Descriptor.ChildSessionID
	started := time.Unix(1_700_000_200, 0).UTC()
	if err := r.s.jobManager.store.Append(jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: "job-lane", Type: jobstore.JobShell,
		OwnerSessionID: owner, ParentDelegateID: delegateID, VisibleToSession: r.s.ID(), StartedAt: &started}); err != nil {
		t.Fatal(err)
	}
	c.noteStorageUnavailable(delegateID, errors.New("damaged"))
	if _, err := r.s.reg.Get("manage_worktree").Exec(t.Context(), r.s.currentEnv(), map[string]any{"operation": "dispose", "id": delegateID}); err != nil {
		t.Fatalf("dispose: %v", err)
	}
	if !r.stableDisposalClosurePresent(t, delegateID) {
		t.Fatal("the disposal did not close the delegate")
	}
	record, err := r.s.jobManager.store.LoadJob("job-lane")
	if err != nil {
		t.Fatal(err)
	}
	if record.Status == jobstore.StatusRunning {
		t.Error("the command of the disposed delegate still runs in the journal above it")
	}
}

// Sessions above a delegate hold copies of its commands. While the delegate is
// set aside nobody knows how those ended, so the copies stay as they are, and
// the delegate that holds some of them works on. Its return settles them all.
func TestDelegateStorage_CopiesOfItsCommandsWaitForItsReturn(t *testing.T) {
	fixture := newReturnableDelegateFixture(t)
	below := addDelegateBelow(t, &fixture, "dlg_below", fixture.delegateID)
	started := time.Unix(1_700_000_200, 0).UTC()
	command := func(jobID string, owner idleDelegateRestoreInputFixture, visible string) jobstore.Event {
		return jobstore.Event{Kind: jobstore.EventJobStarted, TS: started, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: delegateChildSession(owner),
			ParentDelegateID: owner.delegateID, VisibleToSession: visible, StartedAt: &started}
	}
	rootJournal := filepath.Join(jobsDir(fixture.stateDir, fixture.meta.ID), "jobs.jsonl")
	appendDelegateShellEventsAt(t, delegateCommandJournal(below), command("job-below", below, ""))
	appendDelegateShellEventsAt(t, delegateCommandJournal(fixture), command("job-own", fixture, ""), command("job-below", below, delegateChildSession(fixture)))
	appendDelegateShellEventsAt(t, rootJournal, command("job-own", fixture, fixture.meta.ID), command("job-below", below, fixture.meta.ID))
	running := func(path, jobID string) bool {
		t.Helper()
		records, err := loadJobRecordsForTest(path)
		if err != nil {
			t.Fatal(err)
		}
		if records[jobID] == nil {
			t.Fatalf("%s is not in %s", jobID, path)
		}
		return records[jobID].Status == jobstore.StatusRunning
	}
	heal := replaceFileForTest(t, delegateCommandJournal(below), zeroMiddle)

	clk := agenttest.NewFakeClock()
	restored := restoreWithDelegateStorage(t, fixture, clk)
	defer restored.Close()
	if !restored.delegateController.storageUnavailable(below.delegateID) || len(delegateStorageNotices(restored, below.delegateID)) != 1 {
		t.Fatal("the delegate with the damaged journal was not set aside with one notice")
	}
	if restored.delegateController.storageUnavailable(fixture.delegateID) {
		t.Fatal("a delegate was set aside for the files of the one below it")
	}
	for _, journal := range []string{delegateCommandJournal(fixture), rootJournal} {
		if !running(journal, "job-below") {
			t.Errorf("the copy in %s got an end that its owner's journal does not record", journal)
		}
		if running(journal, "job-own") {
			t.Errorf("a lost command of the readable delegate has no end in %s", journal)
		}
	}

	heal()
	clk.Advance(2 * delegateStorageRetryMaxDelay)
	clk.Drain()
	if restored.delegateController.storageUnavailable(below.delegateID) {
		t.Fatal("the delegate did not return after its files could be read again")
	}
	for _, journal := range []string{delegateCommandJournal(below), delegateCommandJournal(fixture), rootJournal} {
		if running(journal, "job-below") {
			t.Errorf("the command still has no end in %s after its owner returned", journal)
		}
	}
}
