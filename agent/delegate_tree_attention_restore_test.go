package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/bucketref"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

// ---------------------------------------------------------------------------
// attentionfold.Resolution constants
// ---------------------------------------------------------------------------

func TestDelegateAttentionResolutionConstants(t *testing.T) {
	t.Parallel()
	if attentionfold.Consumed != "consumed" {
		t.Fatalf("attentionfold.Consumed = %q", attentionfold.Consumed)
	}
	if attentionfold.Discarded != "discarded" {
		t.Fatalf("attentionfold.Discarded = %q", attentionfold.Discarded)
	}
}

func TestDelegateAttentionSchemaStrictRoundTrip(t *testing.T) {
	t.Parallel()
	entries := [][]byte{
		[]byte(`{"kind":"entry","seq":0,"turn":{"kind":"STEERING","message":{},"timestamp":"0001-01-01T00:00:00Z","usage":{},"attention_id":"shell:job-shell:terminal-1"}}`),
		[]byte(`{"kind":"entry","seq":1,"turn":{"kind":"ATTENTION_RESOLUTION","message":{},"timestamp":"0001-01-01T00:00:00Z","usage":{},"attention_resolution":{"attention_id":"shell:job-shell:terminal-1","disposition":"discarded"}}}`),
	}
	for _, raw := range entries {
		entry, err := transcript.DecodeEntry(raw)
		if err != nil {
			t.Fatalf("strict decode %s: %v", raw, err)
		}
		encoded, err := json.Marshal(entry)
		if err != nil {
			t.Fatalf("marshal decoded entry: %v", err)
		}
		if bytes.Contains(raw, []byte(`"attention_id"`)) && !bytes.Contains(encoded, []byte(`"attention_id"`)) {
			t.Fatalf("private attention identity was dropped: %s", encoded)
		}
	}
}

func TestDelegateControllerCloseExecutesColdAttentionCleanup(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_target", "attention-close")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Close(ctx); err != nil {
		t.Fatalf("Close with synchronously repairable attention: %v", err)
	}
	// Close resolves the cold row in delegatestore; no transcript marker is
	// written, so the journal is the record of the repair.
	c.mu.Lock()
	_, resolved := c.durable["dlg_target"].ResolvedAttention["attention-close"]
	pendingRows := append([]delegatestore.PendingAttention(nil), c.durable["dlg_target"].PendingAttention...)
	c.mu.Unlock()
	if !resolved || len(pendingRows) != 0 {
		t.Fatalf("attention after close resolved=%t pending=%#v, want the journal resolution", resolved, pendingRows)
	}
}

// A restart between a busy-class refusal and the retry that would present the
// reopened row must not read the transcript as one delegate owing two
// generations: the consume markers the failed starts left behind claim the
// same unjournaled generation — the source's claim and the reopened row's own
// claim, one reopen identity deeper per refusal — and both are superseded by
// the pending row their reopens re-delivered. The restore read skips any
// claim whose reopen row exists as pending content: the reopened row presents
// through the ordinary pending path, so admitting the superseded source would
// double-present the report, and the chain's second claim would read as a
// second owed generation — an error that recurs on every restart, because
// nothing rewrites the transcript.
func TestDelegateAttentionRestoreSkipsSupersededResumeClaims(t *testing.T) {
	t.Parallel()
	c, _ := newDelegateControllerTestHarness(t, 8, 8)
	const chainedID = "dlg_reopen_chain"
	const singleID = "dlg_reopen_single"
	seedDelegateControllerIdle(t, c, chainedID, "")
	seedDelegateControllerIdle(t, c, singleID, "")

	const report = "the retained child's report"
	chainedPath := filepath.Join(c.stateDir, schema.SessionsSubdir, "child-"+chainedID+".transcript.jsonl")
	const source = "delegate:chain-source"
	firstReopen := conversation.ReopenID(source, 1)
	secondReopen := conversation.ReopenID(firstReopen, 1)
	appendColdAttentionRow(t, chainedPath, "child-"+chainedID, source, report)
	appendColdAttentionRow(t, chainedPath, "child-"+chainedID, firstReopen, report)
	appendColdAttentionRow(t, chainedPath, "child-"+chainedID, secondReopen, report)
	appendColdConsumedClaim(t, chainedPath, "child-"+chainedID, source, 1)
	appendColdConsumedClaim(t, chainedPath, "child-"+chainedID, firstReopen, 1)

	singlePath := filepath.Join(c.stateDir, schema.SessionsSubdir, "child-"+singleID+".transcript.jsonl")
	const singleSource = "delegate:single-source"
	singleReopen := conversation.ReopenID(singleSource, 1)
	appendColdAttentionRow(t, singlePath, "child-"+singleID, singleSource, report)
	appendColdAttentionRow(t, singlePath, "child-"+singleID, singleReopen, report)
	appendColdConsumedClaim(t, singlePath, "child-"+singleID, singleSource, 1)

	owed, err := c.owedAttentionStartsFromTranscripts()
	if err != nil {
		t.Fatalf("restore read of a reopen-chain transcript: %v", err)
	}
	for _, start := range owed {
		if start.delegateID == chainedID || start.delegateID == singleID {
			t.Fatalf("restore admitted generation %d for superseded attention %q on %s; the pending reopened row owns the presentation",
				start.generation, start.attentionID, start.delegateID)
		}
	}
	// The reopened rows are what the restart presents: one pending row per
	// delegate, the deepest chain member, and the superseded sources resolved.
	chainedFold, foldErr := attentionfold.Read(chainedPath, "child-"+chainedID)
	if foldErr != nil {
		t.Fatalf("read the chained delegate's fold: %v", foldErr)
	}
	if pending := chainedFold.PendingIDs(); len(pending) != 1 || pending[0] != secondReopen {
		t.Fatalf("the chained delegate's pending attention = %#v, want only the twice-reopened row %q", pending, secondReopen)
	}
	singleFold, foldErr := attentionfold.Read(singlePath, "child-"+singleID)
	if foldErr != nil {
		t.Fatalf("read the single-reopen delegate's fold: %v", foldErr)
	}
	if pending := singleFold.PendingIDs(); len(pending) != 1 || pending[0] != singleReopen {
		t.Fatalf("the single-reopen delegate's pending attention = %#v, want only the reopened row %q", pending, singleReopen)
	}
}

func TestDelegateAttentionAppendFailureLeavesStopPending(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_target", "attention-failure")
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target"); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collect evidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil || len(plans.attention) != 1 {
		t.Fatalf("Reconcile attention plans = %#v, err=%v", plans.attention, err)
	}
	// The discard appends its resolution to delegatestore; a failed journal
	// append must leave the stop pending rather than complete it.
	journalDown := errors.New("delegate journal unavailable")
	c.appendFault = func(events []delegatestore.Event) error {
		for _, event := range events {
			if event.AttentionResolved != nil && event.AttentionResolved.AttentionID == "attention-failure" {
				return journalDown
			}
		}
		return nil
	}
	t.Cleanup(func() { c.appendFault = nil })
	if err := c.executeDelegateAttentionCleanup(plans.attention[0]); !errors.Is(err, journalDown) {
		t.Fatalf("attention cleanup with a failing journal = %v, want %v", err, journalDown)
	}
	if c.stop == nil {
		t.Fatal("attention append failure completed stop")
	}
}

func TestDelegateAttentionCleanupRejectsReplacedRuntime(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	path := filepath.Join(c.stateDir, schema.SessionsSubdir, "child-dlg_target.transcript.jsonl")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_target", "attention-stale")
	originalWriter, _, err := transcript.OpenWriterForSession(path, "child-dlg_target")
	if err != nil {
		t.Fatalf("OpenWriterForSession original runtime: %v", err)
	}
	defer func() { _ = originalWriter.Close() }()
	original := &Session{id: "child-dlg_target", stateDir: c.stateDir, transcript: originalWriter}
	original.recorder.Attach()
	c.live["dlg_target"] = &delegateLiveState{runtime: original}
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target"); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collect evidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil || len(plans.attention) != 1 || plans.attention[0].runtime != original {
		t.Fatalf("Reconcile attention plans = %#v, err=%v", plans.attention, err)
	}
	c.mu.Lock()
	c.live["dlg_target"].runtime = &Session{}
	c.evidenceVersion++
	c.mu.Unlock()
	if err := c.executeDelegateAttentionCleanup(plans.attention[0]); !errors.Is(err, errDelegateStaleLease) {
		t.Fatalf("cleanup after runtime replacement = %v, want stale lease", err)
	}
	if c.stop == nil {
		t.Fatal("stale runtime report completed stop")
	}
}

func TestDelegateAttentionCleanupRejectsNilRuntimeReplacementAndStaleEvidence(t *testing.T) {
	for _, test := range []struct {
		name   string
		mutate func(*delegateTreeController)
	}{
		{
			name: "nil runtime replaced",
			mutate: func(c *delegateTreeController) {
				c.live["dlg_target"] = &delegateLiveState{runtime: &Session{}}
				c.evidenceVersion++
			},
		},
		{
			name: "evidence version changed",
			mutate: func(c *delegateTreeController) {
				c.evidenceVersion++
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			c, _ := newControllerWithIdleDelegate(t, "dlg_target")
			writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_target", "attention-stale")
			if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target"); err != nil {
				t.Fatalf("StopSubtree: %v", err)
			}
			evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
			if err != nil {
				t.Fatalf("collect evidence: %v", err)
			}
			plans, err := c.Reconcile(evidence)
			if err != nil || len(plans.attention) != 1 || plans.attention[0].runtime != nil {
				t.Fatalf("Reconcile attention plans = %#v, err=%v", plans.attention, err)
			}
			c.mu.Lock()
			test.mutate(c)
			c.mu.Unlock()
			if err := c.executeDelegateAttentionCleanup(plans.attention[0]); !errors.Is(err, errDelegateStaleLease) {
				t.Fatalf("stale cleanup error = %v, want stale lease", err)
			}
			// A rejected cleanup resolves nothing: the journal never records the
			// stale report and the stop stays pending.
			c.mu.Lock()
			_, resolved := c.durable["dlg_target"].ResolvedAttention["attention-stale"]
			stopPending := c.stop != nil
			c.mu.Unlock()
			if resolved || !stopPending {
				t.Fatalf("stale report state resolved=%t stopPending=%t, want unresolved and pending", resolved, stopPending)
			}
		})
	}
}

func TestDelegateControllerLiveAttentionCleanupKeepsOneWriterSequence(t *testing.T) {
	c, _ := newControllerWithIdleDelegate(t, "dlg_target")
	sessionID := "child-dlg_target"
	path := schema.SessionTranscriptPath(c.stateDir, sessionID)
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	runtime := &Session{id: sessionID, stateDir: c.stateDir, transcript: writer}
	runtime.recorder.Attach()
	attention := schema.NewTurn(schema.TurnSteering, llm.User("attention"))
	attention.AttentionID = "attention-live"
	if err := runtime.writeTranscriptDurable(attention); err != nil {
		t.Fatalf("write attention: %v", err)
	}
	c.live["dlg_target"] = &delegateLiveState{runtime: runtime}
	if _, _, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target"); err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	evidence, err := collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("collect evidence: %v", err)
	}
	plans, err := c.Reconcile(evidence)
	if err != nil || len(plans.attention) != 1 || plans.attention[0].runtime != runtime {
		t.Fatalf("attention plans = %#v err=%v", plans.attention, err)
	}
	if err := c.executeDelegateAttentionCleanup(plans.attention[0]); err != nil {
		t.Fatalf("execute live cleanup: %v", err)
	}
	c.mu.Lock()
	_, resolved := c.durable["dlg_target"].ResolvedAttention["attention-live"]
	c.mu.Unlock()
	if !resolved {
		t.Fatal("live cleanup did not resolve the row in the journal")
	}
	evidence, err = collectDelegateReconcileEvidence(c.stateDir, c.ReconcileRequirements())
	if err != nil {
		t.Fatalf("recollect after live cleanup: %v", err)
	}
	if _, err := c.Reconcile(evidence); err != nil {
		t.Fatalf("complete stop after live cleanup: %v", err)
	}
	if c.stop != nil {
		t.Fatalf("stop remained after live cleanup: %#v", c.stop)
	}
	ordinary := schema.NewTurn(schema.TurnSteering, llm.User("resident write after cleanup"))
	if err := runtime.writeTranscriptDurable(ordinary); err != nil {
		t.Fatalf("resident write after cleanup: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close writer: %v", err)
	}
	reopened, entries, err := transcript.OpenWriterForSession(path, sessionID)
	if err != nil {
		t.Fatalf("reopen one-writer transcript: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("Close reopened writer: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("entry count = %d, want attention and the resident write", len(entries))
	}
	for i, entry := range entries {
		if entry.Seq != i {
			t.Fatalf("entry %d sequence = %d, want %d", i, entry.Seq, i)
		}
	}
	if entries[1].Turn.Message.Text() != "resident write after cleanup" {
		t.Fatalf("one-writer entry order = %#v", entries)
	}
}

func TestDelegateControllerStopRescansAttentionCreatedByCancellation(t *testing.T) {
	c, _ := newControllerWithRunningDelegate(t, "dlg_target")
	path := filepath.Join(c.stateDir, schema.SessionsSubdir, "child-dlg_target.transcript.jsonl")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg_target", "attention-before-cancel")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	c.live["dlg_target"].binding.cancel = func() {
		appendDelegateAttentionTurn(t, path, "child-dlg_target", "attention-from-cancel")
		if _, err := c.FinishGeneration(lease, delegateFinish{}); err != nil {
			t.Fatalf("FinishGeneration from cancellation: %v", err)
		}
	}
	result, cancelPlan, _, err := c.StopSubtree(rootDelegateActor("root-session"), "dlg_target")
	if err != nil {
		t.Fatalf("StopSubtree: %v", err)
	}
	executeDelegateCancelPlan(cancelPlan)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.drainStopForClose(ctx, c.stopForResult(result)); err != nil {
		t.Fatalf("drain cancellation attention: %v", err)
	}
	// The drain resolves both rows in delegatestore -- the one the evidence
	// snapshot carried and the one cancellation created after it -- and the
	// transcript keeps both messages because a child resolution writes no marker.
	c.mu.Lock()
	aggregate := c.durable["dlg_target"]
	stopPending := c.stop != nil
	resolved := make([]bool, 0, 2)
	for _, attentionID := range []string{"attention-before-cancel", "attention-from-cancel"} {
		_, done := aggregate.ResolvedAttention[attentionID]
		resolved = append(resolved, done)
	}
	pendingRows := append([]delegatestore.PendingAttention(nil), aggregate.PendingAttention...)
	c.mu.Unlock()
	if !resolved[0] || !resolved[1] || len(pendingRows) != 0 || stopPending {
		t.Fatalf("attention after the drain resolved=%v pending=%#v stopPending=%t, want both resolved and the stop complete", resolved, pendingRows, stopPending)
	}
}

// TestReconcileDelegateAttentionFromTranscripts_Empty covers the happy path
// with no eligible delegates (lines 70-76, 96-100).
func TestReconcileDelegateAttentionFromTranscripts_Empty(t *testing.T) {
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	if err := c.reconcileDelegateAttentionFromTranscriptsPreserving(nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// ---------------------------------------------------------------------------
// takeOwedAttentionAdmission
// ---------------------------------------------------------------------------

func TestTakeOwedAttentionAdmissionNil(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	if c.takeOwedAttentionAdmission() {
		t.Fatalf("expected false for nil controller")
	}
}

func TestTakeOwedAttentionAdmissionFalse(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{owedAdmission: false}
	if c.takeOwedAttentionAdmission() {
		t.Fatalf("expected false when owedAdmission is false")
	}
}

func TestTakeOwedAttentionAdmissionTrue(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{owedAdmission: true}
	if !c.takeOwedAttentionAdmission() {
		t.Fatalf("expected true when owedAdmission is true")
	}
	// Should be consumed
	if c.owedAdmission {
		t.Fatalf("expected owedAdmission to be consumed (set to false)")
	}
}

// ---------------------------------------------------------------------------
// owedAttentionStartsFromTranscripts nil controller
// ---------------------------------------------------------------------------

func TestOwedAttentionStartsFromTranscriptsNil(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	_, err := c.owedAttentionStartsFromTranscripts()
	if err == nil || err.Error() != "delegate controller is nil" {
		t.Fatalf("expected nil controller error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// repairPermanentlyUnreachableDelegateAttention nil controller
// ---------------------------------------------------------------------------

func TestRepairPermanentlyUnreachableDelegateAttentionNil(t *testing.T) {
	t.Parallel()
	var c *delegateTreeController
	err := repairPermanentlyUnreachableDelegateAttention(c)
	if err == nil || err.Error() != "delegate controller is nil" {
		t.Fatalf("expected nil controller error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// executeDelegateAttentionCleanup stabilize with nil runtime
// ---------------------------------------------------------------------------

func TestExecuteDelegateAttentionCleanupStabilizeNilRuntime(t *testing.T) {
	t.Parallel()
	c := &delegateTreeController{}
	plan := delegateAttentionCleanupPlan{
		stabilize: true,
		runtime:   nil,
	}
	err := c.executeDelegateAttentionCleanup(plan)
	if err == nil || !errors.Is(err, errDelegateDeliveryReceiverUnavailable) {
		t.Fatalf("expected errDelegateDeliveryReceiverUnavailable, got %v", err)
	}
}

// A daemon killed between creating a delegate's transcript and writing its
// header leaves a file without a complete first line. The root session must
// still start.
func TestDelegateAttentionRepairAcceptsTranscriptWithoutHeader(t *testing.T) {
	for name, content := range map[string]string{"empty": "", "cut header": `{"type":"hea`} {
		t.Run(name, func(t *testing.T) {
			stateDir := t.TempDir()
			const childID = "child"
			path := transcriptPath(stateDir, childID)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			controller := &delegateTreeController{
				stateDir:      stateDir,
				rootSessionID: "root",
				now:           time.Now,
				durable: delegatestore.State{"dlg": {
					Phase:      delegatestore.PhaseClosed,
					Descriptor: delegatestore.Descriptor{ChildSessionID: childID, TranscriptRef: bucketref.RefFor("", childID)},
				}},
			}
			if err := repairPermanentlyUnreachableDelegateAttention(controller); err != nil {
				t.Fatalf("a delegate that recorded nothing stops its root session: %v", err)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != content {
				t.Fatalf("the delegate's transcript changed: %q", got)
			}
		})
	}
}

// The start reads the transcript of every delegate, closes the one that never
// recorded anything and repairs what the closing fences off. It succeeds, and
// so does every later one. The delegate beside it stays usable.
func TestSessionStartsBesideADelegateThatRecordedNothing(t *testing.T) {
	t.Parallel()
	for name, content := range map[string]string{"empty": "", "cut header": `{"type":"hea`} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, journalPath := newDelegateControllerTestHarness(t, 3, 1)
			seedStableAttentionRepairDelegate(t, c, "dlg_blank", "", true)
			seedStableAttentionRepairDelegate(t, c, "dlg_sound", "", true)
			path := transcriptPath(c.stateDir, "child-dlg_blank")
			transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
			transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "child-dlg_sound"})
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			copyDelegateJournalForBootstrap(t, c, journalPath)

			for start := 1; start <= 2; start++ {
				root := newAttentionRepairRoot(c.stateDir, nil)
				if err := root.bootstrapDelegateResources(); err != nil {
					t.Fatalf("start %d: %v", start, err)
				}
				root.delegateController.mu.Lock()
				blank, sound := *root.delegateController.durable["dlg_blank"], *root.delegateController.durable["dlg_sound"]
				root.delegateController.mu.Unlock()
				if blank.Phase != delegatestore.PhaseClosed || blank.Resumable {
					t.Errorf("start %d: the delegate that recorded nothing is %q, resumable %t", start, blank.Phase, blank.Resumable)
				}
				if sound.Phase != delegatestore.PhaseIdle || !sound.Resumable {
					t.Errorf("start %d: the delegate beside it is %q, resumable %t", start, sound.Phase, sound.Resumable)
				}
				if err := root.closeOwnedDelegateStore(); err != nil {
					t.Fatal(err)
				}
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != content {
				t.Fatalf("the delegate's transcript changed: %q", got)
			}
		})
	}
}

// A damaged first line with records behind it is another matter: what the
// delegate is owed is unknown, so the start fails.
func TestSessionDoesNotStartOverADelegateRecordItCannotRead(t *testing.T) {
	t.Parallel()
	c, journalPath := newDelegateControllerTestHarness(t, 3, 1)
	seedStableAttentionRepairDelegate(t, c, "dlg", "", true)
	path := transcriptPath(c.stateDir, "child-dlg")
	writeDelegateAttentionTranscript(t, c.stateDir, "child-dlg", "delegate:owed")
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, records, _ := strings.Cut(string(whole), "\n")
	if records == "" {
		t.Fatal("the transcript holds no record behind its header")
	}
	if err := os.WriteFile(path, []byte(`{"type":"hea`+"\n"+records), 0o600); err != nil {
		t.Fatal(err)
	}
	transcripttest.SeedTranscript(t, c.stateDir, schema.SessionMeta{ID: "root-session"})
	copyDelegateJournalForBootstrap(t, c, journalPath)

	root := newAttentionRepairRoot(c.stateDir, nil)
	if err := root.bootstrapDelegateResources(); err == nil {
		_ = root.closeOwnedDelegateStore()
		t.Fatal("the start took a damaged transcript for one that holds nothing")
	}
}

// TestCovAbortOwedDelegateBootstrap covers abortOwedDelegateBootstrap: the error-cleanup path that iterates
// restored candidates in reverse, calling prepareDeferredOwedStart for each
// not-done entry.
func TestCovAbortOwedDelegateBootstrap(t *testing.T) {
	controller, _ := newDelegateControllerTestHarness(t, 3, 1)
	root := &Session{
		id:                 "root-session",
		state:              SessionProcessing,
		delegateController: controller,
		subagents:          newSubagentManager(nil),
		stream:             newEventStream(4),
	}
	controller.rootRuntime = root

	newRestored := func(delegateID string) owedBootstrapRuntime {
		t.Helper()
		seedDelegateControllerRunning(t, controller, delegateID, "")
		child := &Session{
			id:        "child-" + delegateID,
			subagents: newSubagentManager(nil),
			stream:    newEventStream(1),
		}
		sub := &subagent{id: child.id, sess: child}
		root.subagents.track(sub)
		lease := delegateLease{delegateID: delegateID, generation: 1}
		controller.mu.Lock()
		controller.live[delegateID].bindFixtureRuntime(child)
		descriptor := controller.durable[delegateID].Descriptor
		controller.mu.Unlock()
		return owedBootstrapRuntime{
			owner: root,
			sub:   sub,
			started: delegateStartCommit{
				lease:      lease,
				descriptor: descriptor,
			},
		}
	}

	first := newRestored("dlg_first")
	second := newRestored("dlg_second")
	doneChild := &Session{id: "child-done", subagents: newSubagentManager(nil), stream: newEventStream(1)}
	doneSub := &subagent{id: doneChild.id, sess: doneChild}
	root.subagents.track(doneSub)
	gate := &owedBootstrapRestore{
		restored: []owedBootstrapRuntime{first, {sub: doneSub}, second},
		done:     map[*subagent]bool{doneSub: true},
	}
	if err := root.abortOwedDelegateBootstrap(gate, errors.New("test abort")); err != nil {
		t.Fatalf("abort owed bootstrap: %v", err)
	}

	root.delegateDeliveryMu.Lock()
	gotOrder := make([]string, 0, len(root.pendingDelegateDeliveries))
	for _, delivery := range root.pendingDelegateDeliveries {
		gotOrder = append(gotOrder, delivery.delegateID)
	}
	root.delegateDeliveryMu.Unlock()
	if want := []string{"dlg_second", "dlg_first"}; !reflect.DeepEqual(gotOrder, want) {
		t.Fatalf("cleanup delivery order = %v, want reverse restored order %v", gotOrder, want)
	}
	for _, restored := range []owedBootstrapRuntime{first, second} {
		if got := root.subagents.get(restored.sub.id); got != nil {
			t.Fatalf("unfinished restored subagent %q remained tracked", restored.sub.id)
		}
		restored.sub.sess.mu.Lock()
		state := restored.sub.sess.state
		restored.sub.sess.mu.Unlock()
		if state != SessionClosed {
			t.Fatalf("unfinished restored session %q state = %v, want closed", restored.sub.id, state)
		}
	}
	if got := root.subagents.get(doneSub.id); got != doneSub {
		t.Fatalf("done restored subagent = %p, want retained %p", got, doneSub)
	}
	doneChild.mu.Lock()
	doneState := doneChild.state
	doneChild.mu.Unlock()
	if doneState == SessionClosed {
		t.Fatal("done restored session was cleaned up")
	}
}

func TestCovAdmitOwedDelegateAttentionStarts_NilSession(t *testing.T) {
	t.Parallel()
	var s *Session
	if err := s.admitOwedDelegateAttentionStarts(); err == nil {
		t.Fatal("nil session should return error")
	}
}

func TestCovAdmitOwedDelegateAttentionStarts_NilController(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if err := s.admitOwedDelegateAttentionStarts(); err == nil {
		t.Fatal("nil controller should return error")
	}
}

func TestCovAdmitOwedDelegateAttentionStarts_EmptyStateDir(t *testing.T) {
	t.Parallel()
	s := &Session{delegateController: &delegateTreeController{}}
	if err := s.admitOwedDelegateAttentionStarts(); err != nil {
		t.Fatalf("empty StateDir should return nil: %v", err)
	}
}

// TestCovOwedBootstrapRestoreOpen covers owedBootstrapRestore.open.
func TestCovOwedBootstrapRestoreOpen(t *testing.T) {
	t.Parallel()
	gate := &owedBootstrapRestore{
		held:    true,
		pending: make(map[*Session]func()),
		done:    make(map[*subagent]bool),
	}
	// Add a pending callback.
	called := false
	sess := &Session{}
	gate.pending[sess] = func() { called = true }
	gate.open()
	if gate.held {
		t.Fatal("held should be false after open")
	}
	if !called {
		t.Fatal("pending callback should be called")
	}
	if len(gate.pending) != 0 {
		t.Fatal("pending should be cleared")
	}
	if gate.restored != nil {
		t.Fatal("restored should be cleared")
	}
	if gate.done != nil {
		t.Fatal("done should be cleared")
	}

	// Open with no pending — no panic.
	gate2 := &owedBootstrapRestore{held: true, pending: make(map[*Session]func()), done: make(map[*subagent]bool)}
	gate2.open()
	if gate2.held {
		t.Fatal("held should be false")
	}
}

// TestCovOwedBootstrapRestoreAdd_NilNotify covers owedBootstrapRestore.add: nil notify callback.
func TestCovOwedBootstrapRestoreAdd_NilNotify(t *testing.T) {
	t.Parallel()
	gate := &owedBootstrapRestore{held: true, pending: make(map[*Session]func()), done: make(map[*subagent]bool)}
	sub := &subagent{sess: &Session{}}
	// sess has nil notifyFunc — should return error.
	err := gate.add(&Session{}, sub, delegateStartCommit{})
	if err == nil {
		t.Fatal("nil notifyFunc should return error")
	}
	if !strings.Contains(err.Error(), "notify callback is unavailable") {
		t.Fatalf("error: %v", err)
	}
}
