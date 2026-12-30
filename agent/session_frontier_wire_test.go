package agent_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/server"
)

// Only the execution frontier is under test. Unused display facets are empty,
// while execution, queue, metadata and work values come from the real runtime.
type frontierWireSource struct{ s *agent.Session }

func (s frontierWireSource) LatestExecutionTurnID() string { return s.s.LatestExecutionTurnID() }
func (s frontierWireSource) ContextStatus() (server.ContextMetrics, float64) {
	return server.ContextMetrics{}, 0
}
func (s frontierWireSource) DetailedStatus() server.DetailedStatus { return server.DetailedStatus{} }
func (s frontierWireSource) ClientMutationProjectionSnapshot() (appwire.QueueState, []appwire.PendingMutation, uint64) {
	return s.s.ClientMutationProjectionSnapshot()
}
func (s frontierWireSource) TaskAggregate() *appwire.TaskAggregate { return nil }
func (s frontierWireSource) WorkMetrics() (int64, *appwire.EvenerUsage, int64) {
	return s.s.WorkMillisSnapshot(), nil, s.s.ActiveTurnStartedAtMillis()
}
func (s frontierWireSource) PendingAskSnapshot() (*appwire.PendingQuestion, *appwire.PendingAskState) {
	return s.s.PendingAskSnapshot()
}

func (s frontierWireSource) AwaitingAnswerState() (bool, string)                      { return s.s.AwaitingAnswerState() }
func (s frontierWireSource) FailedToolCalls() (int, bool)                             { return s.s.FailedToolCallsSnapshot() }
func (s frontierWireSource) RestingFailure() *appwire.ThreadFailure                   { return nil }
func (s frontierWireSource) PendingEscalations() []appwire.SandboxEscalationRequested { return nil }
func (s frontierWireSource) ReasoningInfo() (string, []string, bool, string) {
	return "", nil, false, ""
}
func (s frontierWireSource) VisionModel() string             { return s.s.VisionModel() }
func (s frontierWireSource) SessionMeta() schema.SessionMeta { return s.s.Meta() }

func newFrontierWire(t *testing.T, s *agent.Session) (*server.Server, func(bool) appwire.ThreadHistoryReadResponse, func() []events.SessionEvent) {
	t.Helper()
	srv := server.NewServer(server.ServerConfig{})
	t.Cleanup(srv.Close)
	prepared, err := server.PrepareAppIdentityForRef("local", s.ID(), "local:"+s.ID(), s.TranscriptPath())
	if err != nil {
		t.Fatal(err)
	}
	srv.WireTranscriptHistory(s)
	srv.ReplaceAppIdentity(prepared.WithRecordedLength(s.TranscriptRecordedLength()).WithBootGeneration("1"), nil)
	srv.SetThreadEnvelopeSource(frontierWireSource{s: s})
	// While the producer is held, drain every queued real event through Bridge.
	// The first-record backstop is withheld so it cannot mask an early goal row.
	drain := func() []events.SessionEvent {
		var recorded []events.SessionEvent
		if len(s.Events()) == cap(s.Events()) {
			t.Error("fixture filled the event buffer before its controlled drain")
		}
		for {
			select {
			case ev, open := <-s.Events():
				if !open {
					return recorded
				}
				if ev.Kind == events.EventExecutionFirstRecorded {
					recorded = append(recorded, ev)
				} else {
					server.BridgeEvent(srv, ev, nil)
				}
			default:
				return recorded
			}
		}
	}
	s.SetExecutionStartedFunc(func(id string) {
		drain()
		srv.SetProcessingTurn(id)
	})
	conn := srv.AppServer().NewConnection("goal-gap-wire")
	response := conn.HandleMessage(t.Context(), appwire.RequestMessage(appwire.NewIntID(1), appwire.MethodInitialize,
		appwire.InitializeParams{ProtocolVersion: appwire.ProtocolVersion}))
	if response.Kind() != appwire.MessageResponse {
		t.Fatalf("initialization outcome = %v", response.Kind())
	}
	read := func(includeTurns bool) appwire.ThreadHistoryReadResponse {
		t.Helper()
		message := conn.HandleMessage(t.Context(), appwire.RequestMessage(appwire.NewIntID(2), appwire.MethodThreadHistoryRead,
			appwire.ThreadReadParams{Ref: "local:" + s.ID(), IncludeTurns: includeTurns}))
		if message.Kind() != appwire.MessageResponse {
			t.Fatalf("versioned read outcome = %+v", message)
		}
		encoded, err := json.Marshal(message.Response.Result)
		if err != nil {
			t.Fatal(err)
		}
		var result appwire.ThreadHistoryReadResponse
		if err := json.Unmarshal(encoded, &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	drain()
	return srv, read, drain
}

func awaitFrontierWireBarrier(t *testing.T, entered <-chan struct{}) {
	t.Helper()
	select {
	case <-entered:
	case <-time.After(30 * time.Second):
		t.Fatal("frontier producer did not reach its barrier")
	}
}

func TestGoalContinuationFrontierWireAcrossEmitToRecordGap(t *testing.T) {
	t.Parallel()
	h := agent.NewFrontierGoalWireHarness(t)
	s := h.Session
	_, read, drain := newFrontierWire(t, s)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		_, err := s.ProcessInput(t.Context(), "opaque-goal-input", nil)
		done <- err
	}()
	t.Cleanup(func() { h.ResumeRecord(); h.ResumeProvider(); <-done })
	awaitFrontierWireBarrier(t, h.RecordEntered)
	previous := s.LatestExecutionTurnID()
	if previous == "" {
		t.Fatal("goal fixture recorded no previous execution")
	}
	drain()
	if metadata := read(false); metadata.LatestExecutionTurnID != previous {
		t.Fatalf("pre-record metadata frontier = %q, previous = %q", metadata.LatestExecutionTurnID, previous)
	}
	h.ResumeRecord()
	awaitFrontierWireBarrier(t, h.ProviderEntered)
	drain()
	metadata, history := read(false), read(true)
	if history.LatestExecutionTurnID == "" || history.LatestExecutionTurnID == previous {
		t.Fatalf("held goal history did not advance: previous = %q, history = %q", previous, history.LatestExecutionTurnID)
	}
	if metadata.LatestExecutionTurnID != history.LatestExecutionTurnID {
		t.Errorf("held goal metadata = %q, recorded history = %q", metadata.LatestExecutionTurnID, history.LatestExecutionTurnID)
	}
	h.ResumeProvider()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s.Close()
	drain()
}

func TestExecutionFrontierFirstPersistWireBeforeAndAfterSignal(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"attention", "failed-read-back", "compaction"} {
		t.Run(mode, func(t *testing.T) {
			h := agent.NewFrontierAttentionWireHarness(t, mode)
			s := h.Session
			srv, read, drain := newFrontierWire(t, s)
			previous := s.LatestExecutionTurnID()
			done := make(chan error, 1)
			go func() {
				defer close(done)
				_, err := s.ProcessInputKind(t.Context(), "", nil, agent.EntryNotification)
				done <- err
			}()
			t.Cleanup(func() { h.ResumeProvider(); <-done })
			awaitFrontierWireBarrier(t, h.ProviderEntered)
			pending := drain()
			if got := read(false).LatestExecutionTurnID; previous == "" || got != previous {
				t.Fatalf("before-signal metadata = %q, previous = %q", got, previous)
			}
			if mode != "compaction" {
				if got := read(true).LatestExecutionTurnID; got != previous {
					t.Fatalf("unrecorded attention execution moved history to %q", got)
				}
				err := h.AppendAttention()
				if mode == "failed-read-back" {
					if err == nil || h.ReadBackReads() != 2 {
						t.Fatalf("read-back fault not reached: reads = %d, error = %v", h.ReadBackReads(), err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				pending = append(pending, drain()...)
			}
			history := read(true)
			current := history.LatestExecutionTurnID
			if current == "" || current == previous || s.LatestExecutionTurnID() != current {
				t.Fatalf("first persisted execution did not advance: previous = %q, runtime = %q, history = %q", previous, s.LatestExecutionTurnID(), current)
			}
			if got := read(false).LatestExecutionTurnID; got != previous {
				t.Fatalf("another event masked the signal: metadata = %q, previous = %q", got, previous)
			}
			var signal *events.SessionEvent
			for _, ev := range pending {
				if data, ok := ev.Data.(events.ExecutionFirstRecordedData); ok && data.TurnID == current {
					snapshot := ev
					signal = &snapshot
				}
			}
			for signal == nil {
				select {
				case ev := <-s.Events():
					if data, ok := ev.Data.(events.ExecutionFirstRecordedData); ok {
						if data.TurnID == current {
							signal = &ev
						}
					} else {
						server.BridgeEvent(srv, ev, nil)
					}
				case <-time.After(30 * time.Second):
					t.Fatalf("recorded history = %q, metadata = %q, first-record signal absent", current, read(false).LatestExecutionTurnID)
				}
			}
			server.BridgeEvent(srv, *signal, nil)
			if got := read(false).LatestExecutionTurnID; got != current {
				t.Errorf("after-signal metadata = %q, history = %q", got, current)
			}
			h.ResumeProvider()
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			s.Close()
			drain()
		})
	}
}

func TestExecutionFrontierResolutionProducersWire(t *testing.T) {
	t.Parallel()
	for _, producer := range []struct {
		name      string
		stabilize bool
	}{
		{name: "resolution-helper"},
		{name: "stop-stabilization", stabilize: true},
	} {
		for _, retained := range []bool{false, true} {
			name := producer.name + "/clean"
			if retained {
				name = producer.name + "/retained"
			}
			t.Run(name, func(t *testing.T) {
				h := agent.NewFrontierResolutionWireHarness(t, producer.stabilize, retained)
				s := h.Session
				srv, read, drain := newFrontierWire(t, s)
				previous := s.LatestExecutionTurnID()
				done := make(chan error, 1)
				go func() {
					defer close(done)
					_, err := s.ProcessInputKind(t.Context(), "", nil, agent.EntryNotification)
					done <- err
				}()
				t.Cleanup(func() { h.ResumeProvider(); <-done })
				awaitFrontierWireBarrier(t, h.ProviderEntered)
				pending := drain()
				current := h.RunningExecutionID()
				if previous == "" || current == "" || current == previous {
					t.Fatalf("held attention execution = %q, previous = %q", current, previous)
				}
				if metadata, history := read(false), read(true); metadata.LatestExecutionTurnID != previous || history.LatestExecutionTurnID != previous {
					t.Fatalf("unrecorded wake metadata/history = %q/%q, want previous %q", metadata.LatestExecutionTurnID, history.LatestExecutionTurnID, previous)
				}
				for _, turn := range h.RecordedTurns() {
					if turn.TurnID == current {
						t.Fatalf("wake recorded an entry before the resolution producer: kind=%s, span=%s", turn.Kind, turn.TurnKind)
					}
				}

				err := h.Produce()
				if retained {
					if !errors.Is(err, transcript.ErrRetainedUnsynced) {
						t.Fatalf("retained producer outcome = %v, want ErrRetainedUnsynced", err)
					}
					if syncs, truncate := h.FaultsRemaining(); syncs != 0 || truncate {
						t.Fatalf("fault face did not run: unspent Sync failures=%d, truncate failure=%t", syncs, truncate)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				wantReopens := int32(0)
				if producer.stabilize {
					wantReopens = 1
				}
				if got := h.ReopenCalls(); got != wantReopens {
					t.Fatalf("actual writer reopens = %d, want %d", got, wantReopens)
				}
				var execution []schema.Turn
				for _, turn := range h.RecordedTurns() {
					if turn.TurnID == current {
						execution = append(execution, turn)
					}
				}
				if len(execution) != 1 {
					t.Fatalf("held execution has %d recorded entries, want only the resolution", len(execution))
				}
				first := execution[0]
				if first.Kind != schema.TurnAttentionResolution || first.TurnKind != schema.TurnSpanExecution || first.OriginalOrdinal != nil {
					t.Fatalf("actual first record kind/span/copy = %s/%s/%v", first.Kind, first.TurnKind, first.OriginalOrdinal)
				}
				if resolution := first.AttentionResolution; resolution == nil || resolution.AttentionID != h.TargetAttentionID || resolution.Disposition != "discarded" || resolution.ResumeGeneration != 0 {
					t.Fatalf("actual resolution metadata = %+v", resolution)
				}

				// Observe every real event so retained-write diagnostics are not lost
				// inside the shared harness's convenience drain. First-record events
				// stay withheld until the previous/new wire disagreement is checked.
				seen := append([]events.SessionEvent(nil), pending...)
				observe := func(ev events.SessionEvent) {
					seen = append(seen, ev)
					if ev.Kind == events.EventExecutionFirstRecorded {
						pending = append(pending, ev)
					} else {
						server.BridgeEvent(srv, ev, nil)
					}
				}
				observeAvailable := func() {
					for {
						select {
						case ev, open := <-s.Events():
							if !open {
								return
							}
							observe(ev)
						default:
							return
						}
					}
				}
				observeAvailable()
				if metadata, history := read(false), read(true); metadata.LatestExecutionTurnID != previous || history.LatestExecutionTurnID != current || s.LatestExecutionTurnID() != current {
					t.Fatalf("before typed bridge metadata/history/runtime = %q/%q/%q, want previous/new %q/%q", metadata.LatestExecutionTurnID, history.LatestExecutionTurnID, s.LatestExecutionTurnID(), previous, current)
				}
				var signal *events.SessionEvent
				for signal == nil {
					for _, ev := range pending {
						if data, ok := ev.Data.(events.ExecutionFirstRecordedData); ok && data.TurnID == current {
							snapshot := ev
							signal = &snapshot
							break
						}
					}
					if signal != nil {
						break
					}
					select {
					case ev := <-s.Events():
						observe(ev)
					case <-time.After(30 * time.Second):
						t.Fatal("resolution committed without delivering its first-record event")
					}
				}
				server.BridgeEvent(srv, *signal, nil)
				if metadata, history := read(false), read(true); metadata.LatestExecutionTurnID != current || metadata.Thread.Evener.LatestExecutionTurnID != current || history.LatestExecutionTurnID != current {
					t.Fatalf("after actual typed bridge metadata/row/history = %q/%q/%q, want %q", metadata.LatestExecutionTurnID, metadata.Thread.Evener.LatestExecutionTurnID, history.LatestExecutionTurnID, current)
				}
				h.ResumeProvider()
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				s.Close()
				observeAvailable()
				var signals, diagnostics int
				for _, ev := range seen {
					if data, ok := ev.Data.(events.ExecutionFirstRecordedData); ok && data.TurnID == current {
						signals++
					}
					if _, ok := ev.Data.(events.WarningData); ok {
						diagnostics++
					}
				}
				if signals != 1 {
					t.Fatalf("actual first-record events = %d, want one", signals)
				}
				if retained && !producer.stabilize && diagnostics == 0 {
					t.Fatal("retained resident resolution produced no warning event")
				}
				t.Logf("producer=%s retained=%t, first=ATTENTION_RESOLUTION execution, reopens=%d, signals=%d, warningEvents=%d", producer.name, retained, h.ReopenCalls(), signals, diagnostics)
			})
		}
	}
}

func TestExecutionFrontierSequenceNeverEntersEventJSON(t *testing.T) {
	t.Parallel()
	for _, sequence := range []uint64{0, 42} {
		start := events.SessionStartData{LatestExecutionTurnID: "turn_m520", LatestExecutionSequence: sequence}
		encoded, err := json.Marshal(start)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &fields); err != nil {
			t.Fatal(err)
		}
		if len(fields) != 3 || string(fields["latest_execution_turn_id"]) != `"turn_m520"` || string(fields["profile"]) != `""` || string(fields["model"]) != `""` {
			t.Fatalf("sequence=%d changed SessionStart JSON keys: %s", sequence, encoded)
		}
		pair, err := json.Marshal(events.ExecutionFrontier{TurnID: "turn_m520", Sequence: sequence})
		if err != nil || string(pair) != `{"turn_id":"turn_m520"}` {
			t.Fatalf("sequence=%d escaped pair: %s err=%v", sequence, pair, err)
		}
	}
}
