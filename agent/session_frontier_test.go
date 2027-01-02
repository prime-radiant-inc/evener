package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/transcriptindex"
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

// These leaf-worker fixtures model the constructor-owned phase explicitly;
// ordinary bare Sessions keep their zero-value, unfenced behavior.
func newStartupFrontierPhase(t *testing.T, constructing bool) *Session {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s := &Session{
		id: identifier.MustNewSessionID(), stateDir: t.TempDir(),
		stream:     newEventStream(256),
		sessionCtx: ctx, cancelFunc: cancel,
	}
	if constructing {
		s.announcements = conversation.NewExecutionAnnouncements()
	}
	w, err := transcript.NewWriter(transcriptPath(s.stateDir, s.id), transcript.Header{SessionID: s.id})
	if err != nil {
		t.Fatal(err)
	}
	s.attachTranscript(w, nil)
	t.Cleanup(func() {
		s.abortFrontierStartup()
		_ = w.Close()
	})
	return s
}

func recordStartupFrontier(t *testing.T, s *Session) {
	t.Helper()
	for _, id := range []string{"turn_m601", "turn_m602"} {
		s.beginExecution(id)
		rec, err := s.attachedTranscript().Record(schema.Turn{Kind: schema.TurnCheckpoint}, transcript.RecordOptions{Place: transcript.PlaceSession})
		if err != nil || !rec.Recorded || rec.Turn.TurnKind != schema.TurnSpanExecution {
			t.Fatalf("startup record=%+v err=%v", rec, err)
		}
		s.completeExecution(schema.TurnCompleted)
	}
	if got := s.LatestExecutionFrontier(); got != (events.ExecutionFrontier{TurnID: "turn_m602", Sequence: 2}) {
		t.Fatalf("held startup commits did not stamp frontier: %+v", got)
	}
}

func joinStartupFrontier(t *testing.T, s *Session) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		s.frontierEmitterWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-tripwireCtx(t).Done():
		t.Fatal("pre-start emitter did not finish")
	}
	// The worker has joined. Drain hides held IDs, so check that neither
	// queue retains them even if publication never opened.
	a := reflect.ValueOf(&s.announcements).Elem()
	if !a.FieldByName("stopped").Bool() || a.FieldByName("pending").Len() != 0 || a.FieldByName("deferred").Len() != 0 {
		t.Fatal("pre-start cleanup retained worker state")
	}
}

func TestExecutionFrontierStartupCleanup(t *testing.T) {
	t.Parallel()
	for _, action := range []string{"constructor-failure", "close", "cancel", "start-not-delivered", "start-after-close"} {
		t.Run(action, func(t *testing.T) {
			s := newStartupFrontierPhase(t, true)
			recordStartupFrontier(t, s)
			switch action {
			case "constructor-failure":
				s.abortFrontierStartup()
			case "close":
				s.closeEventStream(tripwireCtx(t), s.observeEventStreamJoins())
			case "start-after-close":
				s.closeEventStream(tripwireCtx(t), s.observeEventStreamJoins())
				s.descendantEvent = func(ev events.SessionEvent) { t.Errorf("closed stream forwarded event: %+v", ev) }
				s.emitSessionStartEnvelope(events.SessionStartData{CurrentWork: &events.CurrentWorkSeedData{}}, nil)
			case "cancel":
				s.cancelFunc()
			case "start-not-delivered":
				// A best-effort stream with no consumer can reject the start.
				for range cap(s.Events()) {
					s.stream.queue <- events.SessionEvent{Kind: events.EventPromptLoaded}
				}
				s.emitSessionStartEnvelope(events.SessionStartData{CurrentWork: &events.CurrentWorkSeedData{}}, nil)
			}
			joinStartupFrontier(t, s)
			for {
				select {
				case ev, open := <-s.Events():
					if !open {
						return
					}
					if ev.Kind == events.EventExecutionFirstRecorded || ev.Kind == events.EventSessionStart {
						t.Fatalf("pre-start cleanup published event: %+v", ev)
					}
				default:
					return
				}
			}
		})
	}
}

func TestExecutionFrontierStartupDescendantPublication(t *testing.T) {
	t.Parallel()
	s := newStartupFrontierPhase(t, true)
	forwarded := make(chan events.SessionEvent, 8)
	s.descendantEvent = func(ev events.SessionEvent) {
		if ev.Kind == events.EventSessionStart || ev.Kind == events.EventExecutionFirstRecorded {
			forwarded <- ev
		}
	}
	for range cap(s.Events()) {
		s.stream.queue <- events.SessionEvent{Kind: events.EventPromptLoaded}
	}
	if _, _, delivered := s.sendEventContext(context.Background(), events.PromptLoadedData{}, nil); delivered {
		t.Fatal("channel-only delivery reported success for a full local channel")
	}
	recordStartupFrontier(t, s)
	s.emitSessionStartEnvelope(events.SessionStartData{CurrentWork: &events.CurrentWorkSeedData{}}, nil)
	var first events.SessionEvent
	select {
	case first = <-forwarded:
	case <-tripwireCtx(t).Done():
		t.Fatal("descendant callback did not receive SessionStart")
	}
	if first.Kind != events.EventSessionStart {
		t.Fatalf("descendant callback did not introduce session first: %+v", first)
	}
	await := func(want string) {
		t.Helper()
		select {
		case ev := <-forwarded:
			data, ok := ev.Data.(events.ExecutionFirstRecordedData)
			if ev.Kind != events.EventExecutionFirstRecorded || !ok || data.TurnID != want {
				t.Fatalf("forwarded event=%+v want first record for %s", ev, want)
			}
		case <-tripwireCtx(t).Done():
			t.Fatalf("descendant did not receive first record for %s", want)
		}
	}
	await("turn_m601")
	await("turn_m602")
	if pending, stopped, held := s.announcements.Drain(); stopped || held || len(pending) != 0 {
		t.Fatalf("after startup delivery: stopped=%t held=%t pending=%v", stopped, held, pending)
	}
	s.beginExecution("turn_m603")
	rec, err := s.attachedTranscript().Record(schema.Turn{Kind: schema.TurnCheckpoint}, transcript.RecordOptions{Place: transcript.PlaceSession})
	if err != nil || !rec.Recorded || rec.Turn.TurnKind != schema.TurnSpanExecution {
		t.Fatalf("runtime record=%+v err=%v", rec, err)
	}
	await("turn_m603")
	s.closeEventStream(tripwireCtx(t), s.observeEventStreamJoins())
	select {
	case ev := <-forwarded:
		t.Fatalf("duplicate forwarded event after worker joined: %+v", ev)
	default:
	}
}

func TestExecutionFrontierStartupReleasePrecedesFanout(t *testing.T) {
	t.Parallel()
	s := newStartupFrontierPhase(t, true)
	jm, err := jobmgr.NewNoSync(s.stateDir, s.id, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.jobManager = jm
	t.Cleanup(func() { _ = jm.CloseStoreOnly() })
	release := jm.TestHoldState()
	started := make(chan struct{})
	go func() {
		s.emitSessionStartEnvelope(events.SessionStartData{CurrentWork: &events.CurrentWorkSeedData{}}, nil)
		close(started)
	}()
	defer func() {
		release()
		select {
		case <-started:
		case <-tripwireCtx(t).Done():
			t.Error("SessionStart did not finish after fan-out was released")
		}
	}()
	select {
	case ev := <-s.Events():
		if ev.Kind != events.EventSessionStart {
			t.Fatalf("event before runtime commit=%+v, want SessionStart", ev)
		}
	case <-tripwireCtx(t).Done():
		t.Fatal("SessionStart did not publish before job fan-out")
	}
	// Start has entered the stream, but its emitter cannot return through the
	// job-manager lock. A new commit must already have runtime publication rules.
	s.beginExecution("turn_m604")
	rec, err := s.attachedTranscript().Record(schema.Turn{Kind: schema.TurnCheckpoint}, transcript.RecordOptions{Place: transcript.PlaceSession})
	if err != nil || !rec.Recorded || rec.Turn.TurnKind != schema.TurnSpanExecution {
		t.Fatalf("runtime record=%+v err=%v", rec, err)
	}
	select {
	case ev := <-s.Events():
		data, ok := ev.Data.(events.ExecutionFirstRecordedData)
		if ev.Kind != events.EventExecutionFirstRecorded || !ok || data.TurnID != "turn_m604" {
			t.Fatalf("post-start signal=%+v", ev)
		}
	case <-tripwireCtx(t).Done():
		t.Fatal("runtime first-record publication waited behind SessionStart fan-out")
	}
}

func TestExecutionFrontierBareSessionPublishesWithoutStart(t *testing.T) {
	t.Parallel()
	s := newStartupFrontierPhase(t, false)
	s.beginExecution("turn_m605")
	rec, err := s.attachedTranscript().Record(schema.Turn{Kind: schema.TurnCheckpoint}, transcript.RecordOptions{Place: transcript.PlaceSession})
	if err != nil || !rec.Recorded || rec.Turn.TurnKind != schema.TurnSpanExecution {
		t.Fatalf("bare-session record=%+v err=%v", rec, err)
	}
	select {
	case ev := <-s.Events():
		data, ok := ev.Data.(events.ExecutionFirstRecordedData)
		if ev.Kind != events.EventExecutionFirstRecorded || !ok || data.TurnID != "turn_m605" {
			t.Fatalf("bare-session signal=%+v", ev)
		}
	case <-tripwireCtx(t).Done():
		t.Fatal("zero-phase Session incorrectly waited for SessionStart")
	}
}

func TestExecutionFrontierWithoutEventSinkDoesNotStartEmitter(t *testing.T) {
	t.Parallel()
	w, err := transcript.NewWriter(filepath.Join(t.TempDir(), "transcript.jsonl"), transcript.Header{SessionID: "frontier-no-event-sink"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	s := &Session{}
	t.Cleanup(func() { s.announcements.Stop(); s.sendersWG.Wait() })
	s.attachTranscript(w, nil)
	w.BeginExecution("turn_m406", false)
	if rec, err := w.Record(schema.Turn{Kind: schema.TurnSteering}, transcript.RecordOptions{Place: transcript.PlaceAsync}); err != nil || !rec.Recorded {
		t.Fatalf("no-sink record = %+v, %v", rec, err)
	}
	if got := s.LatestExecutionTurnID(); got != "turn_m406" {
		t.Errorf("no-sink frontier = %q", got)
	}
	wake, _ := s.announcements.EnableWake(false)
	if wake != nil {
		t.Fatal("session without an event sink started an unowned emitter")
	}
}

// Admit the second input behind a genuinely recovered and reclaimed start, then
// leave both failure transactions for the next real constructor to record.
func startupFailureSession(t *testing.T) *Session {
	t.Helper()
	dir := t.TempDir()
	original := newQueuePersistTestSession(t, dir)
	t.Cleanup(original.Close)
	first, err := original.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "startup-first", Input: []appwire.InputItem{{Type: "text", Text: "startup-input-one"}}})
	if err != nil {
		t.Fatal(err)
	}
	original.Close()
	recovered := restoreQueuePersistTestSession(t, dir, original.ID())
	t.Cleanup(recovered.Close)
	if _, claimed, err := recovered.claimClientMutationStart(); err != nil || !claimed {
		t.Fatalf("claim recovered start: claimed=%v err=%v", claimed, err)
	}
	second, err := recovered.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "startup-second", Input: []appwire.InputItem{{Type: "text", Text: "startup-input-two"}}})
	if err != nil {
		t.Fatal(err)
	}
	if first.Turn.ID == second.Turn.ID {
		t.Fatal("follow-up did not reserve an independent execution")
	}
	for _, id := range []string{"startup-first", "startup-second"} {
		if err := recovered.beginClientMutationFailure(id, errors.New("startup-fault")); err != nil {
			t.Fatal(err)
		}
	}
	recovered.Close()
	return recovered
}

func TestExecutionFrontierStartupRecoveryPublication(t *testing.T) {
	t.Parallel()
	original := startupFailureSession(t)
	meta, err := schema.LoadSessionMeta(original.stateDir, original.ID())
	if err != nil {
		t.Fatal(err)
	}
	var sample func() events.ExecutionFrontier
	var mu sync.Mutex
	var observed []events.SessionEvent
	var committed []string
	cfg := RestoreSessionConfig{StateDir: original.stateDir, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}}
	cfg.spawn.parentSessionID = "startup-owner"
	cfg.spawn.descendantPublication = func(string) TranscriptPublicationHooks {
		return TranscriptPublicationHooks{RegisterFrontier: func(fn func() events.ExecutionFrontier) { sample = fn }}
	}
	cfg.spawn.descendantEvent = func(ev events.SessionEvent) {
		mu.Lock()
		defer mu.Unlock()
		observed = append(observed, ev)
	}
	cfg.testOnly.contextStrategyOverride = restoreToolsHookStrategy{tools: func() []tool.RegisteredTool {
		if sample == nil {
			t.Fatal("constructor did not register its transcript")
		}
		onDisk, err := transcriptview.ReadTranscriptFull(context.Background(), original.TranscriptPath(), original.stateDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range onDisk.Entries {
			if entry.Turn.OriginalOrdinal == nil && entry.Turn.TurnKind == schema.TurnSpanExecution {
				committed = append(committed, entry.Turn.TurnID)
			}
		}
		if len(committed) != 2 {
			t.Fatalf("recovery recorded %d executions, want two", len(committed))
		}
		want := events.ExecutionFrontier{TurnID: committed[1], Sequence: 2}
		if got := sample(); got != want {
			t.Fatalf("pre-start committed frontier=%+v want=%+v", got, want)
		}
		index, err := transcriptindex.Open(original.TranscriptPath(), filepath.Join(t.TempDir(), "index"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = index.Close() }()
		window, err := index.Latest(40)
		if err != nil || window.LatestExecutionTurnID != want.TurnID {
			t.Fatalf("pre-start index frontier=%q want=%q err=%v", window.LatestExecutionTurnID, want.TurnID, err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(observed) != 0 {
			t.Errorf("construction published before SessionStart: %v", observed)
		}
		return nil
	}}
	restored, err := RestoreSessionFromMetaWithConfig(original.client, original.profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.Close)
	restored.Close() // The real close joins the worker, no scheduling or flush guess.
	mu.Lock()
	defer mu.Unlock()
	if len(observed) == 0 || observed[0].Kind != events.EventSessionStart {
		t.Errorf("first event did not introduce session: %v", observed)
	}
	var published []string
	for _, ev := range observed {
		if ev.Kind == events.EventExecutionFirstRecorded {
			data, ok := ev.Data.(events.ExecutionFirstRecordedData)
			if !ok {
				t.Fatalf("first-record event lost typed payload: %T", ev.Data)
			}
			published = append(published, data.TurnID)
		}
	}
	if !slices.Equal(published, committed) {
		t.Fatalf("published executions=%v committed=%v, want ordered and exactly once", published, committed)
	}
}

func TestExecutionFrontierSeedsIdleRestore(t *testing.T) {
	t.Parallel()
	s, _ := newExecutionSession(t)
	if _, err := s.ProcessInput(context.Background(), "opaque-input", nil); err != nil {
		t.Fatal(err)
	}
	var want string
	for _, turn := range transcriptTurnsOf(t, s) {
		if turn.OriginalOrdinal == nil && turn.TurnKind == schema.TurnSpanExecution {
			want = turn.TurnID
		}
	}
	if want == "" {
		t.Fatal("fixture recorded no execution")
	}
	meta := s.Meta()
	s.Close()
	restored, err := RestoreSessionFromMetaWithConfig(s.client, s.profile, execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		StateDir: s.stateDir,
		testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.Close)
	if got := restored.LatestExecutionTurnID(); got != want {
		t.Errorf("idle restored frontier = %q, want %q", got, want)
	}
	restored.Close()
	for ev := range restored.Events() {
		if ev.Kind != events.EventSessionStart {
			continue
		}
		start := ev.Data.(events.SessionStartData)
		if start.LatestExecutionSequence == 0 || (events.ExecutionFrontier{TurnID: start.LatestExecutionTurnID, Sequence: start.LatestExecutionSequence}) != restored.LatestExecutionFrontier() {
			t.Fatalf("restored start lost atomic frontier pair: start=%+v pair=%+v", start, restored.LatestExecutionFrontier())
		}
		encoded, err := json.Marshal(ev.Data)
		if err != nil {
			t.Fatal(err)
		}
		var payload struct {
			Frontier string `json:"latest_execution_turn_id"`
		}
		if err := json.Unmarshal(encoded, &payload); err != nil {
			t.Fatal(err)
		}
		if payload.Frontier != want {
			t.Errorf("restored start frontier = %q, want %q", payload.Frontier, want)
		}
		return
	}
	t.Fatal("restored session emitted no start seed")
}

type restoreToolsHookStrategy struct {
	tools func() []tool.RegisteredTool
}

func (s restoreToolsHookStrategy) Name() string { return "restore-tools-hook" }

func (s restoreToolsHookStrategy) Tools() []tool.RegisteredTool { return s.tools() }

func (restoreToolsHookStrategy) ManageContext(context.Context, *[]schema.Turn, int, func(events.EventKind, events.EventData)) error {
	return nil
}

func (restoreToolsHookStrategy) AfterAction(context.Context, []schema.Turn, *llm.Client) error {
	return nil
}

// The hook boundary observes actual construction and teardown. It does not
// replace any session, delegate controller, writer or lifecycle operation.
type frontierBindingRecorder struct {
	mu        sync.Mutex
	next      int
	current   map[string]int
	registers int
	releases  int
	samples   map[string]func() events.ExecutionFrontier
}

func (r *frontierBindingRecorder) hooks(id string) TranscriptPublicationHooks {
	var identity int
	return TranscriptPublicationHooks{
		RegisterFrontier: func(sample func() events.ExecutionFrontier) {
			_ = sample() // Registration must be outside Session.mu.
			r.mu.Lock()
			defer r.mu.Unlock()
			r.next++
			identity = r.next
			r.registers++
			if r.current == nil {
				r.current = make(map[string]int)
				r.samples = make(map[string]func() events.ExecutionFrontier)
			}
			r.current[id] = identity
			r.samples[id] = sample
		},
		ReleaseFrontier: func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.releases++
			if r.current[id] == identity {
				delete(r.current, id)
			}
		},
	}
}

func (r *frontierBindingRecorder) state(id string) (int, int, int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.current[id], r.registers, r.releases
}

func newFrontierBindingRoot(t *testing.T, recorder *frontierBindingRecorder, cfg testConfig) *Session {
	t.Helper()
	client := llm.NewClient()
	bindingStep := func(llm.Request) llm.Response { return agenttest.FinalResponse("binding-output") }
	client.Register(newFakeAdapter("openai", agenttest.RepeatSteps(bindingStep, 3)...))
	cfg.skipGitSnapshot, cfg.minimalSystemPrompt, cfg.noSyncJobStore = true, true, true
	root := newSession(t, withClient(client), withConfig(SessionConfig{StateDir: t.TempDir(), testOnly: cfg}))
	root.SetDescendantTranscriptPublicationFunc(recorder.hooks)
	return root
}

func spawnFrontierBindingChild(t *testing.T, root *Session, beforeFinish ...func(*subagent)) (*subagent, string) {
	t.Helper()
	result := root.createDelegate(tripwireCtx(t), delegateArgs{Task: "binding-input", DelegationAllowance: new(0)})
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	child := root.subagents.get(result.ChildSessionID)
	if child == nil {
		t.Fatal("real delegate has no resident child")
	}
	if len(beforeFinish) != 0 {
		beforeFinish[0](child)
	}
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	ctx := tripwireCtx(t)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return child, result.DelegateID
}

func TestTranscriptFrontierBindingRootClose(t *testing.T) {
	t.Parallel()
	r := &frontierBindingRecorder{}
	root := newFrontierBindingRoot(t, r, testConfig{disableDelegateIdleRelease: true})
	child, _ := spawnFrontierBindingChild(t, root)
	if current, registers, _ := r.state(child.sess.ID()); current == 0 || registers != 1 {
		t.Fatalf("child did not register at attach: current=%d registers=%d", current, registers)
	}
	root.Close()
	if current, _, releases := r.state(child.sess.ID()); current != 0 || releases == 0 {
		t.Fatalf("real root close retained child registration: current=%d releases=%d", current, releases)
	}
}

func TestTranscriptFrontierBindingIdleReleaseColdRestore(t *testing.T) {
	t.Parallel()
	r := &frontierBindingRecorder{}
	settled := make(chan *Session, 4)
	finalized := make(chan *subagent, 4)
	zero := time.Duration(0)
	allowFinish := make(chan struct{})
	var allowOnce sync.Once
	defer allowOnce.Do(func() { close(allowFinish) })
	root := newFrontierBindingRoot(t, r, testConfig{
		delegateIdleReleaseDelay: &zero,
		subagentAfterFinalStatePublish: func(child *subagent) {
			finalized <- child
			<-allowFinish
		},
		idleTeardownMemberSettled: func(s *Session) { settled <- s },
	})
	child, delegateID := spawnFrontierBindingChild(t, root, func(*subagent) { allowOnce.Do(func() { close(allowFinish) }) })
	if initial := <-finalized; initial != child {
		t.Fatal("initial finalization reported another child")
	}
	select {
	case old := <-settled:
		if old != child.sess {
			t.Fatal("settled wrong runtime")
		}
	case <-tripwireCtx(t).Done():
		t.Fatal("idle teardown did not settle")
	}
	if current, _, releases := r.state(child.sess.ID()); current != 0 || releases == 0 {
		t.Errorf("real idle reclamation retained registration: current=%d releases=%d", current, releases)
	}
	updateSessionTestConfig(root, func(cfg *testConfig) { cfg.disableDelegateIdleRelease = true })
	ctx := tripwireCtx(t)
	result := (delegateRuntime{owner: root}).send(ctx, delegateID, "cold-binding-input", 0).result
	if result.Err != nil {
		t.Fatal(result.Err)
	}
	var restored *subagent
	select {
	case restored = <-finalized:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if restored == nil || restored == child || restored.sess == child.sess {
		t.Fatal("send did not cold-restore a replacement runtime")
	}
	restored.mu.Lock()
	done := restored.done
	restored.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if current, registers, _ := r.state(restored.sess.ID()); current == 0 || registers != 2 {
		t.Fatalf("cold replacement did not freshly register: current=%d registers=%d", current, registers)
	}
	// Releasing A again must present A's retained closure, never a lookup by ID.
	child.sess.releaseTranscriptFrontier()
	if current, _, _ := r.state(restored.sess.ID()); current == 0 {
		t.Fatal("old runtime release removed replacement")
	}
}

func TestTranscriptFrontierBindingFailedConstructors(t *testing.T) {
	t.Parallel()
	t.Run("fresh-after-attach", func(t *testing.T) {
		r := &frontierBindingRecorder{}
		client := llm.NewClient()
		client.Register(&fakeAdapter{name: "openai"})
		cfg := SessionConfig{StateDir: t.TempDir(), ContextStrategy: "invalid-frontier-strategy", testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}}
		cfg.spawn.descendantPublication = r.hooks
		sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
		if err == nil || sess != nil {
			t.Fatalf("invalid strategy did not fail constructor: session=%p error=%v", sess, err)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.registers != 1 {
			t.Fatalf("failed before registration, registers=%d", r.registers)
		}
		if len(r.current) != 0 || r.releases != 1 {
			t.Fatalf("nil fresh return retained registration: entries=%d releases=%d", len(r.current), r.releases)
		}
	})
	t.Run("restored-after-recovery", func(t *testing.T) {
		dir := t.TempDir()
		original := newQueuePersistTestSession(t, dir)
		start, err := original.AcceptClientMutationStart(appwire.TurnStartParams{ClientMutationID: "frontier-recovery", Input: []appwire.InputItem{{Type: "text", Text: "frontier-recovery-input"}}})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok, err := original.claimClientMutationStart(); err != nil || !ok {
			t.Fatalf("claim=%t error=%v", ok, err)
		}
		if err := original.beginClientMutationFailure("frontier-recovery", errors.New("frontier-fault")); err != nil {
			t.Fatal(err)
		}
		original.Close()
		meta, err := schema.LoadSessionMeta(dir, original.ID())
		if err != nil {
			t.Fatal(err)
		}
		r := &frontierBindingRecorder{}
		recorded := make(chan events.ExecutionFrontier, 1)
		earlyPublication := make(chan events.SessionEvent, 1)
		resume, callbackCurrent := make(chan struct{}), make(chan int, 1)
		var resumeOnce sync.Once
		defer resumeOnce.Do(func() { close(resume) })
		var sampled events.ExecutionFrontier
		client := llm.NewClient()
		client.Register(&fakeAdapter{name: "openai"})
		cfg := RestoreSessionConfig{StateDir: dir, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}}
		cfg.spawn.parentSessionID = "frontier-owner"
		cfg.spawn.descendantPublication = r.hooks
		cfg.spawn.descendantEvent = func(ev events.SessionEvent) {
			if ev.Kind == events.EventExecutionFirstRecorded {
				earlyPublication <- ev
			}
		}
		cfg.testOnly.contextStrategyOverride = restoreToolsHookStrategy{tools: func() []tool.RegisteredTool {
			onDisk, err := transcriptview.ReadTranscriptFull(context.Background(), original.TranscriptPath(), original.stateDir)
			if err != nil {
				t.Fatal(err)
			}
			foundFailure := false
			for _, entry := range onDisk.Entries {
				foundFailure = foundFailure || entry.Turn.Kind == schema.TurnFailure && entry.Turn.TurnID == start.Turn.ID
			}
			if !foundFailure {
				t.Fatal("constructor callback ran before failure recovery recorded its entry")
			}
			r.mu.Lock()
			sample := r.samples[original.ID()]
			r.mu.Unlock()
			go func() {
				recorded <- sample()
				<-resume
				current, _, _ := r.state(original.ID())
				callbackCurrent <- current
			}()
			select {
			case sampled = <-recorded:
			case <-tripwireCtx(t).Done():
				t.Fatal("constructor recovery callback did not sample")
			}
			return w3init_badToolStrategy{}.Tools()
		}}
		sess, err := RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, cfg)
		if err == nil || sess != nil {
			t.Fatalf("invalid strategy did not fail restored constructor: session=%p error=%v", sess, err)
		}
		if sampled.TurnID != start.Turn.ID || sampled.Sequence == 0 {
			t.Fatalf("recovery committed frontier has wrong execution: %+v", sampled)
		}
		select {
		case ev := <-earlyPublication:
			t.Errorf("failed constructor published a held first-record signal: %+v", ev)
		default:
		}
		r.mu.Lock()
		entries, registers, releases := len(r.current), r.registers, r.releases
		r.mu.Unlock()
		if registers != 1 {
			t.Fatalf("restore failed before attach, registers=%d", registers)
		}
		if entries != 0 || releases != 1 {
			t.Fatalf("post-recovery nil return retained registration: entries=%d releases=%d", entries, releases)
		}
		resumeOnce.Do(func() { close(resume) })
		select {
		case current := <-callbackCurrent:
			if current != 0 {
				t.Fatalf("post-nil sampled callback still matched registration=%d", current)
			}
		case <-tripwireCtx(t).Done():
			t.Fatal("post-nil callback did not resume")
		}
	})
}

func TestTranscriptFrontierBindingNilHooks(t *testing.T) {
	t.Parallel()
	root := newFrontierBindingRoot(t, &frontierBindingRecorder{}, testConfig{disableDelegateIdleRelease: true})
	var mu sync.Mutex
	calls := 0
	root.SetDescendantTranscriptPublicationFunc(func(string) TranscriptPublicationHooks {
		return TranscriptPublicationHooks{ReleaseFrontier: func() { mu.Lock(); calls++; mu.Unlock() }}
	})
	child, _ := spawnFrontierBindingChild(t, root)
	teardownChildSession(context.Background(), child.sess)
	mu.Lock()
	defer mu.Unlock()
	if calls != 0 {
		t.Fatalf("nil register triggered release, calls=%d", calls)
	}
}

func TestTranscriptFrontierBindingWorktreeDispose(t *testing.T) {
	t.Parallel()
	// Real git is required: disposal must actually destroy the isolated lane.
	cfg := worktreeTestSessionConfig()
	cfg.testOnly.disableDelegateIdleRelease = true
	cfg.testOnly.minimalWorktreeToolRegistry = false
	repo := newWorktreeRepoWithConfig(t, cfg)
	writer, err := repo.s.createTranscript("frontier-dispose-fixture", repo.s.transcriptHeader(repo.s.createdAt))
	if err != nil {
		t.Fatal(err)
	}
	repo.s.attachTranscript(writer, nil)
	disposeStep := func(llm.Request) llm.Response { return agenttest.FinalResponse("dispose-result") }
	repo.s.client.Register(newFakeAdapter("openai", agenttest.RepeatSteps(disposeStep, 2)...))
	r := &frontierBindingRecorder{}
	repo.s.SetDescendantTranscriptPublicationFunc(r.hooks)
	sampled, resume, returned := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	var callbackOnce sync.Once
	defer once.Do(func() { close(resume) })
	repo.s.SetDescendantEventFunc(func(ev events.SessionEvent) {
		if ev.Kind != events.EventExecutionFirstRecorded {
			return
		}
		r.mu.Lock()
		sample := r.samples[ev.SessionID]
		r.mu.Unlock()
		if sample == nil {
			return
		}
		callbackOnce.Do(func() {
			// The receiver owns this delayed callback, not the emitter's close
			// join. The real writer, emitter and lifecycle remain unchanged.
			go func() {
				_ = sample()
				close(sampled)
				<-resume
				close(returned)
			}()
		})
	})
	ctx := tripwireCtx(t)
	created := repo.s.createDelegate(ctx, delegateArgs{Task: "frontier-dispose-input", Isolation: "worktree", DelegationAllowance: new(0)})
	if created.Err != nil {
		t.Fatal(created.Err)
	}
	child := repo.s.subagents.get(created.ChildSessionID)
	if child == nil {
		t.Fatal("isolated delegate has no runtime")
	}
	child.mu.Lock()
	done := child.done
	child.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case <-sampled:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := repo.s.DrainJobTree(ctx); err != nil {
		t.Fatal(err)
	}
	lane := child.sess.currentEnv().WorkingDirectory()
	dirty := filepath.Join(lane, "frontier-dirty")
	if err := os.WriteFile(dirty, []byte("frontier-fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.s.worktreeDispose(ctx, created.DelegateID, worktree.DisposeOptions{}); err == nil {
		t.Fatal("dirty lane was disposed")
	}
	if current, _, releases := r.state(created.ChildSessionID); current == 0 || releases != 0 {
		t.Fatalf("refused dispose released current runtime: current=%d releases=%d", current, releases)
	}
	if err := os.Remove(dirty); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.s.worktreeDispose(ctx, created.DelegateID, worktree.DisposeOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(lane); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("successful dispose left lane, error=%v", err)
	}
	if current, _, releases := r.state(created.ChildSessionID); current != 0 || releases == 0 {
		t.Errorf("actual disposal retained sampled runtime registration: current=%d releases=%d", current, releases)
	}
	once.Do(func() { close(resume) })
	select {
	case <-returned:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
}

func TestTranscriptFrontierBindingReleaseOrders(t *testing.T) {
	t.Parallel()
	for _, unhookFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("unhook-first-%t", unhookFirst), func(t *testing.T) {
			r := &frontierBindingRecorder{}
			root := newFrontierBindingRoot(t, r, testConfig{disableDelegateIdleRelease: true})
			child, _ := spawnFrontierBindingChild(t, root)
			entry := delegateRuntimeReclamationEntry{runtime: child.sess, ownerRuntime: root, childSessionID: child.sess.ID()}
			unhook := func() { unhookReclaimedRuntimeRecord(entry) }
			teardown := func() { teardownChildSession(context.Background(), child.sess) }
			if unhookFirst {
				unhook()
				teardown()
			} else {
				teardown()
				unhook()
			}
			if current, _, releases := r.state(child.sess.ID()); current != 0 || releases != 2 {
				t.Fatalf("double release: current=%d calls=%d", current, releases)
			}
		})
	}
}

func TestTranscriptFrontierBindingPostSuccessDiscards(t *testing.T) {
	t.Parallel()
	for _, restoredCandidate := range []bool{false, true} {
		t.Run(fmt.Sprintf("restore-funnel-%t", restoredCandidate), func(t *testing.T) {
			r := &frontierBindingRecorder{}
			client := llm.NewClient()
			client.Register(&fakeAdapter{name: "openai"})
			cfg := SessionConfig{StateDir: t.TempDir(), testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}}
			cfg.spawn.descendantPublication = r.hooks
			sess, err := NewSession(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(sess.Close)
			if current, registers, _ := r.state(sess.ID()); current == 0 || registers != 1 {
				t.Fatalf("successful constructor returned without registration: current=%d registers=%d", current, registers)
			}
			if restoredCandidate {
				sess.discardRestoredCandidate()
			} else {
				disposeUnadoptedSubagentSession(sess)
			}
			if current, _, releases := r.state(sess.ID()); current != 0 || releases == 0 {
				t.Fatalf("post-success discard retained binding: current=%d releases=%d", current, releases)
			}
		})
	}
}

func TestBootGenerationPublishesInstalledFrontierGeneration(t *testing.T) {
	t.Parallel()
	for _, publish := range []bool{false, true} {
		t.Run(map[bool]string{false: "without-publisher", true: "with-publisher"}[publish], func(t *testing.T) {
			s := &Session{}
			var published []string
			if publish {
				s.transcriptFrontier.publish = func(generation string) {
					if !s.mu.TryLock() {
						t.Error("frontier publication held Session.mu")
						return
					}
					s.mu.Unlock()
					if installed := s.BootGeneration(); installed != generation {
						t.Errorf("published generation=%q installed=%q", generation, installed)
					}
					published = append(published, generation)
				}
			}
			generations := []string{"7", "8"}
			for _, generation := range generations {
				s.SetBootGeneration(generation)
				if got := s.BootGeneration(); got != generation {
					t.Fatalf("installed generation=%q want=%q", got, generation)
				}
			}
			if publish && !slices.Equal(published, generations) {
				t.Fatalf("published generations=%v want=%v", published, generations)
			}
		})
	}
}
