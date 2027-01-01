package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

type frontierFileGate struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newFrontierFileGate(t *testing.T) *frontierFileGate {
	t.Helper()
	g := &frontierFileGate{entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(g.resume)
	return g
}

func (g *frontierFileGate) resume() { g.once.Do(func() { close(g.release) }) }

func (g *frontierFileGate) wait() {
	close(g.entered)
	<-g.release
}

// frontierTestFS gates real file operations at the commit and recovery edges.
// The writer, session, event stream and transcript bytes remain production code.
type frontierTestFS struct {
	afero.Fs
	mu               sync.Mutex
	writeGate        *frontierFileGate
	continuationOnly bool
	recoveryGate     *frontierFileGate
	failSyncs        int
	failTruncate     bool
}

func (fs *frontierTestFS) OpenFile(name string, flags int, mode os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flags, mode)
	if err != nil {
		return nil, err
	}
	return &frontierTestFile{File: f, fs: fs}, nil
}

type frontierTestFile struct {
	afero.File
	fs *frontierTestFS
}

var errFrontierFileFault = errors.New("injected frontier file operation failure")

func (f *frontierTestFile) Write(p []byte) (int, error) {
	f.fs.mu.Lock()
	gate := f.fs.writeGate
	if gate != nil && f.fs.continuationOnly {
		var entry transcript.Entry
		if err := json.NewDecoder(bytes.NewReader(p)).Decode(&entry); err != nil || entry.Turn.GoalContinuation == nil {
			gate = nil
		}
	}
	if gate != nil {
		f.fs.writeGate = nil
	}
	f.fs.mu.Unlock()
	if gate != nil {
		gate.wait()
	}
	return f.File.Write(p)
}

func (f *frontierTestFile) Sync() error {
	f.fs.mu.Lock()
	if f.fs.failSyncs > 0 {
		f.fs.failSyncs--
		f.fs.mu.Unlock()
		return errFrontierFileFault
	}
	gate := f.fs.recoveryGate
	f.fs.recoveryGate = nil
	f.fs.mu.Unlock()
	if gate != nil {
		gate.wait()
	}
	return f.File.Sync()
}

func (f *frontierTestFile) Truncate(n int64) error {
	f.fs.mu.Lock()
	fail := f.fs.failTruncate
	f.fs.failTruncate = false
	f.fs.mu.Unlock()
	if fail {
		return errFrontierFileFault
	}
	return f.File.Truncate(n)
}

func installFrontierTestWriter(t *testing.T, s *Session) *frontierTestFS {
	t.Helper()
	if err := s.closeAttachedTranscript(); err != nil {
		t.Fatal(err)
	}
	fs := &frontierTestFS{Fs: afero.NewOsFs()}
	w, _, err := transcript.OpenWriterForSessionWithFS(fs, s.TranscriptPath(), s.ID())
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.setTranscriptLocked(w)
	s.mu.Unlock()
	return fs
}

func newFrontierWriterSession(t *testing.T) (*Session, *frontierTestFS) {
	t.Helper()
	s, _ := newExecutionSession(t)
	return s, installFrontierTestWriter(t, s)
}

func awaitFrontierGate(t *testing.T, gate *frontierFileGate) {
	t.Helper()
	select {
	case <-gate.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("file operation did not reach its barrier")
	}
}

// FrontierGoalWireHarness exposes only test-owned producer gates to the
// external agent_test package, which can import server without an import cycle.
type FrontierGoalWireHarness struct {
	Session         *Session
	RecordEntered   <-chan struct{}
	ProviderEntered <-chan struct{}
	ResumeRecord    func()
	ResumeProvider  func()
}

func NewFrontierGoalWireHarness(t *testing.T) FrontierGoalWireHarness {
	t.Helper()
	s, adapter := newExecutionSession(t)
	fs := installFrontierTestWriter(t, s)
	record, provider := newFrontierFileGate(t), newFrontierFileGate(t)
	fs.mu.Lock()
	fs.writeGate = record
	fs.continuationOnly = true
	fs.mu.Unlock()
	s.getOrCreateGoalStore().Set("opaque-frontier-goal", time.Now())
	adapter.Script(
		func(context.Context) (llm.Response, error) {
			return agenttest.ToolCallResponse(writeFileCall("frontier-work", "frontier-progress.txt", "opaque-work")), nil
		},
		func(context.Context) (llm.Response, error) {
			return agenttest.FinalResponse("opaque-first-answer"), nil
		},
		func(context.Context) (llm.Response, error) {
			provider.wait()
			return agenttest.ToolCallResponse(updateGoalCall("frontier-complete", "complete")), nil
		},
		func(context.Context) (llm.Response, error) { return agenttest.FinalResponse("opaque-last-answer"), nil },
	)
	return FrontierGoalWireHarness{Session: s, RecordEntered: record.entered, ProviderEntered: provider.entered, ResumeRecord: record.resume, ResumeProvider: provider.resume}
}

type FrontierAttentionWireHarness struct {
	Session         *Session
	ProviderEntered <-chan struct{}
	ResumeProvider  func()
	AppendAttention func() error
	ReadBackReads   func() int32
}

func NewFrontierAttentionWireHarness(t *testing.T, mode string) FrontierAttentionWireHarness {
	t.Helper()
	s, adapter := newExecutionSession(t)
	priorRuns := 1
	if mode == "compaction" {
		priorRuns = 8
	}
	for range priorRuns {
		if _, err := s.ProcessInput(t.Context(), "opaque-wire-prior-input", nil); err != nil {
			t.Fatal(err)
		}
	}
	armOneRootAttention(t, s, "dlg_wire_first", "delegate:wire-first-frontier")
	if mode == "compaction" {
		s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return "", nil }
		s.contextMgr.CheckpointThreshold = 0.5
		s.contextMgr.SummarizeThreshold = 2.0
		s.contextMgr.PreserveRecentTurns = 6
		forcePressureAbove(t, s, 0.85)
	}
	provider := newFrontierFileGate(t)
	adapter.Script(func(context.Context) (llm.Response, error) {
		provider.wait()
		return agenttest.FinalResponse("opaque-wire-attention-answer"), nil
	})
	var reads atomic.Int32
	appendAttention := func() error {
		if mode == "failed-read-back" {
			updateSessionTestConfig(s, func(cfg *testConfig) {
				cfg.delegateAttentionReadFold = func(path, id string) (attentionfold.Fold, error) {
					if reads.Add(1) == 2 {
						return attentionfold.Fold{}, errFrontierFileFault
					}
					return attentionfold.Read(path, id)
				}
			})
		}
		_, err := s.appendDelegateNotificationDurably("delegate:wire-second-frontier", "opaque-wire-second-attention")
		return err
	}
	return FrontierAttentionWireHarness{Session: s, ProviderEntered: provider.entered, ResumeProvider: provider.resume,
		AppendAttention: appendAttention, ReadBackReads: reads.Load}
}

// FrontierResolutionWireHarness exposes test-owned gates and actual producer
// calls to agent_test, which can wire a real server without an import cycle.
type FrontierResolutionWireHarness struct {
	Session            *Session
	TargetAttentionID  string
	ProviderEntered    <-chan struct{}
	ResumeProvider     func()
	Produce            func() error
	RunningExecutionID func() string
	RecordedTurns      func() []schema.Turn
	ReopenCalls        func() int32
	FaultsRemaining    func() (int, bool)
}

func NewFrontierResolutionWireHarness(t *testing.T, stabilize, retained bool) FrontierResolutionWireHarness {
	t.Helper()
	s, adapter := newExecutionSession(t)
	if _, err := s.ProcessInput(t.Context(), "opaque-resolution-prior-input", nil); err != nil {
		t.Fatal(err)
	}
	const target = "delegate:frontier-unarmed-resolution-target"
	if _, err := s.appendDelegateNotificationDurably(target, "opaque-unarmed-resolution-target"); err != nil {
		t.Fatal(err)
	}
	// Only the other item arms this attention-only wake. Resolving target must
	// not cancel the model request or consume the wake that admitted it.
	armOneRootAttention(t, s, "dlg_resolution_trigger", "delegate:frontier-resolution-trigger")
	provider := newFrontierFileGate(t)
	adapter.Script(func(context.Context) (llm.Response, error) {
		provider.wait()
		return agenttest.FinalResponse("opaque-resolution-answer"), nil
	})
	var fs *frontierTestFS
	if retained {
		if stabilize {
			fs = &frontierTestFS{Fs: afero.NewOsFs()}
		} else {
			fs = installFrontierTestWriter(t, s)
		}
	}
	armFaults := func() {
		if fs != nil {
			fs.mu.Lock()
			fs.failSyncs = 2 // The append's own Sync and its recovery barrier both fail.
			fs.failTruncate = true
			fs.mu.Unlock()
		}
	}
	var reopens atomic.Int32
	if stabilize {
		updateSessionTestConfig(s, func(cfg *testConfig) {
			cfg.delegateAttentionOpenWriter = func(path, id string) (*transcript.Writer, []transcript.Entry, error) {
				var writer *transcript.Writer
				var entries []transcript.Entry
				var err error
				if fs == nil {
					writer, entries, err = transcript.OpenWriterForSession(path, id)
				} else {
					writer, entries, err = transcript.OpenWriterForSessionWithFS(fs, path, id)
				}
				if err == nil {
					reopens.Add(1)
					// Opening and validating must not spend the write's faults.
					armFaults()
				}
				return writer, entries, err
			}
		})
	}
	produce := func() error {
		if stabilize {
			// Exercise stop's real stabilization write, not Stop cancellation.
			return s.stabilizeAttentionForStop(target)
		}
		armFaults()
		// This goes through the free appendDelegateAttentionResolutions helper.
		return s.resolveAttentionDurably([]string{target}, attentionfold.Discarded)
	}
	return FrontierResolutionWireHarness{
		Session: s, TargetAttentionID: target, ProviderEntered: provider.entered, ResumeProvider: provider.resume, Produce: produce,
		RunningExecutionID: func() string {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.execution.turnID
		},
		RecordedTurns: func() []schema.Turn { return transcriptTurnsOf(t, s) },
		ReopenCalls:   reopens.Load,
		FaultsRemaining: func() (int, bool) {
			if fs == nil {
				return 0, false
			}
			fs.mu.Lock()
			defer fs.mu.Unlock()
			return fs.failSyncs, fs.failTruncate
		},
	}
}

func TestGoalContinuationEventFollowsItsRecord(t *testing.T) {
	t.Parallel()
	s, fs := newFrontierWriterSession(t)
	s.beginExecution("turn_m401")
	gate := newFrontierFileGate(t)
	fs.mu.Lock()
	fs.writeGate = gate
	fs.mu.Unlock()
	done := make(chan struct{})
	go func() {
		s.acceptContinuationInput(context.Background(), "opaque-continuation", "turn_m401")
		close(done)
	}()
	awaitFrontierGate(t, gate)
	for {
		select {
		case ev := <-s.Events():
			if ev.Kind == events.EventGoalContinuation {
				t.Error("continuation event escaped before its transcript write")
			}
		default:
			if got := s.LatestExecutionTurnID(); got != "" {
				t.Errorf("frontier before continuation write = %q", got)
			}
			gate.resume()
			<-done
			if got := s.LatestExecutionTurnID(); got != "turn_m401" {
				t.Errorf("frontier after continuation write = %q", got)
			}
			return
		}
	}
}

func TestExecutionFirstRecordSignalPrecedesRecoverySync(t *testing.T) {
	t.Parallel()
	s, fs := newFrontierWriterSession(t)
	s.beginExecution("turn_m402")
	gate := newFrontierFileGate(t)
	fs.mu.Lock()
	fs.failSyncs = 1
	fs.failTruncate = true
	fs.recoveryGate = gate
	fs.mu.Unlock()
	type outcome struct {
		rec transcript.Record
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		rec, err := s.attachedTranscript().Record(schema.Turn{Kind: schema.TurnCheckpoint}, transcript.RecordOptions{Door: transcript.DoorSynced, Place: transcript.PlaceSession})
		done <- outcome{rec, err}
	}()
	awaitFrontierGate(t, gate)
	if got := s.LatestExecutionTurnID(); got != "turn_m402" {
		t.Errorf("frontier while recovery Sync blocked = %q", got)
	}
	for {
		select {
		case ev := <-s.Events():
			if ev.Kind != events.EventExecutionFirstRecorded {
				continue
			}
			data := ev.Data.(events.ExecutionFirstRecordedData)
			if data.TurnID != "turn_m402" {
				t.Errorf("signal execution = %q", data.TurnID)
			}
			gate.resume()
			got := <-done
			if !got.rec.Recorded || got.err != nil {
				t.Fatalf("settled retained record = %+v, %v", got.rec, got.err)
			}
			warnings := s.attachedTranscript().DrainWarnings()
			if len(warnings) != 0 {
				t.Fatalf("settled synced record left diagnostics = %v", warnings)
			}
			return
		case <-time.After(30 * time.Second):
			t.Fatal("first-record signal waited for recovery Sync")
		}
	}
}

func TestExecutionFrontierRetainedRecordsThroughEveryDoor(t *testing.T) {
	t.Parallel()
	for _, door := range []transcript.Door{transcript.DoorBuffered, transcript.DoorDurable, transcript.DoorSynced} {
		t.Run([]string{"buffered", "durable", "synced"}[door], func(t *testing.T) {
			s, fs := newFrontierWriterSession(t)
			w := s.attachedTranscript()
			w.SyncInterval = 0
			s.beginExecution("turn_m403")
			fs.mu.Lock()
			fs.failSyncs = 1
			if door == transcript.DoorSynced {
				fs.failSyncs = 2
			}
			fs.failTruncate = true
			fs.mu.Unlock()
			turn := schema.NewTurn(schema.TurnSteering, llm.User("opaque-retained-input"))
			var record transcript.Record
			var writeErr error
			err := s.appendTurnAfterTranscriptWrite(turn, func() error {
				record, writeErr = s.recordTranscriptLocked(turn, door, transcript.PlaceSession)
				return writeErr
			}, func() { s.history = append(s.history, turn) })
			if err != nil || !record.Recorded {
				t.Fatalf("adopted record = %+v, write %v, pair %v", record, writeErr, err)
			}
			if errors.Is(writeErr, transcript.ErrRetainedUnsynced) != (door == transcript.DoorSynced) {
				t.Fatalf("door %d retained outcome = %v", door, writeErr)
			}
			if got := s.LatestExecutionTurnID(); got != "turn_m403" {
				t.Errorf("retained frontier = %q", got)
			}
			entries := transcriptTurnsOf(t, s)
			var matching int
			for _, persisted := range entries {
				if persisted.TurnID == "turn_m403" && persisted.Kind == schema.TurnSteering {
					matching++
				}
			}
			if matching != 1 {
				t.Fatalf("adopted persisted entries = %d, want 1", matching)
			}
			s.Close()
			var signals, diagnostics int
			for ev := range s.Events() {
				switch ev.Kind {
				case events.EventExecutionFirstRecorded:
					signals++
				case events.EventWarning:
					diagnostics++
				}
			}
			if signals != 1 || diagnostics == 0 {
				t.Fatalf("retained record signals = %d, diagnostics = %d", signals, diagnostics)
			}
		})
	}
}

func TestExecutionFrontierIgnoresUnrecordedWriterOutcomes(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"nil", "closed", "rollback"} {
		t.Run(mode, func(t *testing.T) {
			s, fs := newFrontierWriterSession(t)
			w := s.attachedTranscript()
			s.beginExecution("turn_m404")
			switch mode {
			case "nil":
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				w = nil
			case "closed":
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
			case "rollback":
				fs.mu.Lock()
				fs.failSyncs = 1
				fs.mu.Unlock()
			}
			rec, err := w.Record(schema.Turn{Kind: schema.TurnSteering}, transcript.RecordOptions{Door: transcript.DoorDurable, Place: transcript.PlaceSession})
			if rec.Recorded || (err != nil) != (mode == "rollback") {
				t.Fatalf("unrecorded %s outcome = %+v, %v", mode, rec, err)
			}
			if got := s.LatestExecutionTurnID(); got != "" {
				t.Errorf("unrecorded %s frontier = %q", mode, got)
			}
			s.Close()
			for ev := range s.Events() {
				if ev.Kind == events.EventExecutionFirstRecorded {
					t.Fatalf("unrecorded %s emitted a first-record signal", mode)
				}
			}
		})
	}
}

func TestExecutionFrontierListenerDoesNotAcquireSessionLock(t *testing.T) {
	t.Parallel()
	s, _ := newExecutionSession(t)
	s.beginExecution("turn_m405")
	w := s.attachedTranscript()
	done := make(chan error, 1)
	s.mu.Lock()
	go func() {
		_, err := w.Record(schema.Turn{Kind: schema.TurnSteering}, transcript.RecordOptions{Place: transcript.PlaceAsync})
		done <- err
	}()
	select {
	case err := <-done:
		s.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		s.mu.Unlock()
		<-done
		t.Fatal("recorded listener waited for Session.mu")
	}
	if got := s.LatestExecutionTurnID(); got != "turn_m405" {
		t.Fatalf("leaf stamp = %q", got)
	}
}

func TestExecutionFrontierAttentionFirstPersistDuringHeldProvider(t *testing.T) {
	t.Parallel()
	for _, failReadBack := range []bool{false, true} {
		name := "clean"
		if failReadBack {
			name = "failed-read-back"
		}
		t.Run(name, func(t *testing.T) {
			s, adapter := newExecutionSession(t)
			if _, err := s.ProcessInput(t.Context(), "opaque-prior-input", nil); err != nil {
				t.Fatal(err)
			}
			previous := s.LatestExecutionTurnID()
			if previous == "" {
				t.Fatal("fixture recorded no previous execution")
			}
			armOneRootAttention(t, s, "dlg_first", "delegate:first-frontier")
			gate := newFrontierFileGate(t)
			adapter.Script(func(context.Context) (llm.Response, error) {
				gate.wait()
				return agenttest.FinalResponse("opaque-attention-response"), nil
			})
			done := make(chan error, 1)
			go func() {
				_, err := s.ProcessInputKind(t.Context(), "", nil, EntryNotification)
				done <- err
			}()
			awaitFrontierGate(t, gate)
			s.mu.Lock()
			current := s.execution.turnID
			s.mu.Unlock()
			if current == "" || current == previous || s.LatestExecutionTurnID() != previous {
				t.Fatal("attention wake did not reach an unrecorded running execution")
			}
			var reads atomic.Int32
			if failReadBack {
				updateSessionTestConfig(s, func(cfg *testConfig) {
					cfg.delegateAttentionReadFold = func(path, id string) (attentionfold.Fold, error) {
						if reads.Add(1) == 2 {
							return attentionfold.Fold{}, errFrontierFileFault
						}
						return attentionfold.Read(path, id)
					}
				})
			}
			_, err := s.appendDelegateNotificationDurably("delegate:second-frontier", "opaque-second-attention")
			if failReadBack != errors.Is(err, errFrontierFileFault) || (!failReadBack && err != nil) {
				t.Fatalf("attention append outcome = %v, failed read-back %t", err, failReadBack)
			}
			if failReadBack && reads.Load() != 2 {
				t.Fatalf("read-back fault was not triggered, reads = %d", reads.Load())
			}
			if got := s.LatestExecutionTurnID(); got != current {
				t.Errorf("attention first-persist frontier = %q, want %q", got, current)
			}
			var first *schema.Turn
			for _, turn := range transcriptTurnsOf(t, s) {
				if turn.TurnID == current {
					snapshot := turn
					first = &snapshot
					break
				}
			}
			if first == nil || first.TurnKind != schema.TurnSpanExecution {
				t.Fatalf("attention wake's first recorded entry = %+v", first)
			}
		waitForSignal:
			for {
				select {
				case ev := <-s.Events():
					if data, ok := ev.Data.(events.ExecutionFirstRecordedData); !ok || data.TurnID != current {
						continue
					}
					break waitForSignal
				case <-time.After(30 * time.Second):
					t.Fatal("attention first persist emitted no signal while provider held")
				}
			}
			updateSessionTestConfig(s, func(cfg *testConfig) { cfg.delegateAttentionReadFold = nil })
			if failReadBack {
				if _, err := s.appendDelegateNotificationDurably("delegate:second-frontier", "opaque-second-attention"); err != nil {
					t.Fatal(err)
				}
			}
			gate.resume()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			s.Close()
			for ev := range s.Events() {
				if data, ok := ev.Data.(events.ExecutionFirstRecordedData); ok && data.TurnID == current {
					t.Fatal("attention retry emitted a second first-record signal")
				}
			}
		})
	}
}

func TestExecutionFrontierAutomaticCompactionFirstPersist(t *testing.T) {
	t.Parallel()
	s, adapter := newExecutionSession(t)
	for range 8 {
		if _, err := s.ProcessInput(t.Context(), "opaque-compaction-history", nil); err != nil {
			t.Fatal(err)
		}
	}
	previous := s.LatestExecutionTurnID()
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return "", nil }
	s.contextMgr.CheckpointThreshold = 0.5
	s.contextMgr.SummarizeThreshold = 2.0
	s.contextMgr.PreserveRecentTurns = 6
	forcePressureAbove(t, s, 0.85)
	armOneRootAttention(t, s, "dlg_compact", "delegate:compact-frontier")
	gate := newFrontierFileGate(t)
	adapter.Script(func(context.Context) (llm.Response, error) {
		gate.wait()
		return agenttest.FinalResponse("opaque-compaction-response"), nil
	})
	done := make(chan error, 1)
	go func() {
		_, err := s.ProcessInputKind(t.Context(), "", nil, EntryNotification)
		done <- err
	}()
	awaitFrontierGate(t, gate)
	s.mu.Lock()
	current := s.execution.turnID
	s.mu.Unlock()
	if current == "" || current == previous {
		t.Fatal("compaction fixture did not open a new attention execution")
	}
	var first *schema.Turn
	var preservedExecutions int
	for _, turn := range transcriptTurnsOf(t, s) {
		if first == nil && turn.TurnID == current && turn.OriginalOrdinal == nil {
			snapshot := turn
			first = &snapshot
		}
		if turn.OriginalOrdinal != nil && turn.TurnKind == schema.TurnSpanExecution && turn.TurnID != current {
			preservedExecutions++
		}
	}
	if first == nil || first.Kind != schema.TurnCheckpoint || first.TurnKind != schema.TurnSpanExecution {
		t.Fatalf("attention execution's first persisted entry = %+v, want checkpoint", first)
	}
	if preservedExecutions == 0 {
		t.Fatal("automatic compaction replayed no older first-execution entries")
	}
	if got := s.LatestExecutionTurnID(); got != current {
		t.Errorf("frontier after real checkpoint and old execution copies = %q, want %q", got, current)
	}
	for {
		select {
		case ev := <-s.Events():
			data, ok := ev.Data.(events.ExecutionFirstRecordedData)
			if !ok || data.TurnID != current {
				continue
			}
			gate.resume()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			s.Close()
			for ev := range s.Events() {
				if data, ok := ev.Data.(events.ExecutionFirstRecordedData); ok && data.TurnID == current {
					t.Fatal("preserved execution copy emitted another first-record signal")
				}
			}
			return
		case <-time.After(30 * time.Second):
			t.Fatal("automatic checkpoint emitted no first-record signal")
		}
	}
}

func TestExecutionFrontierAdvancesAtFirstRecordedEntry(t *testing.T) {
	t.Parallel()
	s, _ := newExecutionSession(t)
	s.beginExecution("turn_m101")
	if got := s.LatestExecutionTurnID(); got != "" {
		t.Fatalf("unrecorded execution frontier = %q", got)
	}
	rec, err := s.attachedTranscript().Record(schema.Turn{Kind: schema.TurnSteering}, transcript.RecordOptions{Place: transcript.PlaceAsync})
	if err != nil || !rec.Recorded || rec.Turn.TurnKind != schema.TurnSpanExecution {
		t.Fatalf("first async record = %+v, %v", rec, err)
	}
	if got := s.LatestExecutionTurnID(); got != rec.Turn.TurnID {
		t.Fatalf("recorded frontier = %q, want committed execution %q", got, rec.Turn.TurnID)
	}
}

func TestExecutionFirstRecordSignalOncePerExecution(t *testing.T) {
	t.Parallel()
	for _, door := range []transcript.Door{transcript.DoorBuffered, transcript.DoorDurable, transcript.DoorSynced} {
		t.Run([]string{"buffered", "durable", "synced"}[door], func(t *testing.T) {
			s, _ := newExecutionSession(t)
			s.beginExecution("turn_m102")
			w := s.attachedTranscript()
			for i := range 2 {
				rec, err := w.Record(schema.Turn{Kind: schema.TurnCheckpoint}, transcript.RecordOptions{Door: door, Place: transcript.PlaceSession})
				if err != nil || !rec.Recorded {
					t.Fatalf("record %d = %+v, %v", i, rec, err)
				}
			}
			s.completeExecution(schema.TurnCompleted)
			s.Close()
			var signals int
			for ev := range s.Events() {
				if ev.Kind == events.EventExecutionFirstRecorded {
					signals++
				}
			}
			if signals != 1 {
				t.Fatalf("first-record signals = %d, want 1", signals)
			}
			if got := s.LatestExecutionTurnID(); got != "turn_m102" {
				t.Fatalf("completed execution frontier = %q", got)
			}
		})
	}
}

func TestExecutionFrontierPreservesInternalListenerOnHookReplacement(t *testing.T) {
	t.Parallel()
	s, _ := newExecutionSession(t)
	var oldCalls, newCalls int
	s.SetTranscriptRecordedFunc(func(transcript.Record) { oldCalls++ })
	s.SetTranscriptRecordedFunc(func(transcript.Record) { newCalls++ })
	s.beginExecution("turn_m103")
	if rec, err := s.attachedTranscript().Record(schema.Turn{Kind: schema.TurnSteering}, transcript.RecordOptions{Place: transcript.PlaceAsync}); err != nil || !rec.Recorded {
		t.Fatalf("record = %+v, %v", rec, err)
	}
	if oldCalls != 0 || newCalls != 1 {
		t.Fatalf("replaced hook calls = %d, current calls = %d", oldCalls, newCalls)
	}
	s.SetTranscriptRecordedFunc(nil)
	s.completeExecution(schema.TurnCompleted)
	s.beginExecution("turn_m104")
	if rec, err := s.attachedTranscript().Record(schema.Turn{Kind: schema.TurnSteering}, transcript.RecordOptions{Place: transcript.PlaceAsync}); err != nil || !rec.Recorded {
		t.Fatalf("record = %+v, %v", rec, err)
	}
	if got := s.LatestExecutionTurnID(); got != "turn_m104" || newCalls != 1 {
		t.Fatalf("frontier after removing external hook = %q, calls = %d", got, newCalls)
	}
}

func TestExecutionFrontierIgnoresPreservedFirstEntryCopies(t *testing.T) {
	t.Parallel()
	s, _ := newExecutionSession(t)
	s.beginExecution("turn_m105")
	w := s.attachedTranscript()
	if rec, err := w.Record(schema.Turn{Kind: schema.TurnCheckpoint}, transcript.RecordOptions{Place: transcript.PlaceSession}); err != nil || !rec.Recorded {
		t.Fatalf("first record = %+v, %v", rec, err)
	}
	ordinal := uint64(1)
	preserved := schema.Turn{Kind: schema.TurnSteering, TurnID: "turn_m99", TurnKind: schema.TurnSpanExecution, OriginalOrdinal: &ordinal}
	if rec, err := w.Record(preserved, transcript.RecordOptions{Place: transcript.PlaceVerbatim}); err != nil || !rec.Recorded {
		t.Fatalf("preserved record = %+v, %v", rec, err)
	}
	if got := s.LatestExecutionTurnID(); got != "turn_m105" {
		t.Fatalf("frontier after preserved copy = %q", got)
	}
}

func TestExecutionFrontierPairSeedAndCommitOrder(t *testing.T) {
	t.Parallel()
	s, _ := newExecutionSession(t)
	seed := []transcript.Entry{{Turn: schema.Turn{TurnID: "turn_m501", TurnKind: schema.TurnSpanExecution}}}
	s.announcements.Seed(transcript.EntriesOf(seed))
	want := events.ExecutionFrontier{TurnID: "turn_m501", Sequence: 1}
	if got := s.LatestExecutionFrontier(); got != want {
		t.Fatalf("seed pair=%+v want=%+v", got, want)
	}
	s.announcements.Seed(transcript.EntriesOf([]transcript.Entry{{Turn: schema.Turn{TurnID: "stale-seed", TurnKind: schema.TurnSpanExecution}}}))
	fs := installFrontierTestWriter(t, s)
	s.beginExecution("turn_m502")
	fs.mu.Lock()
	fs.failSyncs = 1 // Successful rollback, so no whole line is recorded.
	fs.mu.Unlock()
	w := s.attachedTranscript()
	rec, err := w.Record(schema.Turn{Kind: schema.TurnSteering}, transcript.RecordOptions{Door: transcript.DoorSynced, Place: transcript.PlaceAsync})
	if rec.Recorded || !errors.Is(err, errFrontierFileFault) {
		t.Fatalf("failed record did not exercise rollback: rec=%+v err=%v", rec, err)
	}
	if got := s.LatestExecutionFrontier(); got != want {
		t.Fatalf("seed retry, unrecorded execution or rollback advanced pair: got=%+v want=%+v", got, want)
	}
	rec, err = w.Record(schema.Turn{Kind: schema.TurnSteering}, transcript.RecordOptions{Place: transcript.PlaceAsync})
	if err != nil || !rec.Recorded || rec.Turn.TurnKind != schema.TurnSpanExecution {
		t.Fatalf("retry first record=%+v err=%v", rec, err)
	}
	want = events.ExecutionFrontier{TurnID: "turn_m502", Sequence: 2}
	if got := s.LatestExecutionFrontier(); got != want {
		t.Fatalf("commit pair=%+v want=%+v", got, want)
	}
	ordinal := uint64(1)
	for _, turn := range []schema.Turn{
		{Kind: schema.TurnSteering},
		{Kind: schema.TurnSteering, TurnID: "copied-old", TurnKind: schema.TurnSpanExecution, OriginalOrdinal: &ordinal},
		{Kind: schema.TurnSteering, TurnID: "gap", TurnKind: schema.TurnSpanGap},
	} {
		if rec, err := w.Record(turn, transcript.RecordOptions{Place: transcript.PlaceVerbatim}); err != nil || !rec.Recorded {
			t.Fatalf("non-first record=%+v err=%v", rec, err)
		}
	}
	s.completeExecution(schema.TurnCompleted)
	s.beginExecution("turn_m503")
	s.announcements.Seed(transcript.EntriesOf(seed))
	if got := s.LatestExecutionFrontier(); got != want {
		t.Fatalf("copy, gap, completion, unrecorded start or stale seed changed pair: got=%+v want=%+v", got, want)
	}
}

func TestExecutionFrontierPairConcurrentCommits(t *testing.T) {
	t.Parallel()
	s, _ := newExecutionSession(t)
	w := s.attachedTranscript()
	for round := 1; round <= 4; round++ {
		id := fmt.Sprintf("turn_m%d", 510+round)
		s.beginExecution(id)
		start := make(chan struct{})
		errors := make(chan error, 8)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				<-start
				rec, err := w.Record(schema.Turn{Kind: schema.TurnSteering}, transcript.RecordOptions{Place: transcript.PlaceAsync})
				if err != nil || !rec.Recorded {
					errors <- fmt.Errorf("record=%+v err=%w", rec, err)
					return
				}
				want := events.ExecutionFrontier{TurnID: id, Sequence: uint64(round)}
				if got := s.LatestExecutionFrontier(); got != want {
					errors <- fmt.Errorf("atomic pair=%+v want=%+v", got, want)
				}
			})
		}
		close(start)
		wg.Wait()
		close(errors)
		for err := range errors {
			t.Error(err)
		}
		s.completeExecution(schema.TurnCompleted)
	}
}
