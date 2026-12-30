package server

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm/registry"
)

// metersRead is what a client that opens the thread now shows.
func metersRead(t *testing.T, srv *Server, ref string) appwire.ThreadMeters {
	t.Helper()
	evener := readThreadOverWire(t, srv, ref).Evener
	return appwire.ThreadMeters{
		ContextPressure: evener.ContextPressure, ContextUsed: evener.ContextUsed, ContextWindow: evener.ContextWindow,
		ContextAssumed: evener.ContextAssumed, CompactionThreshold: evener.CompactionThreshold, CompactionThresholdSource: evener.CompactionThresholdSource,
		Usage: evener.Usage, Cost: evener.Cost, WorkMillis: evener.WorkMillis, ActiveTurnStartedAt: evener.ActiveTurnStartedAt,
	}
}

// TestThreadMetersCarryCompactionThresholdSource pins both hub hand-offs of
// the threshold's source (issue #9362): the thread a read returns
// (EvenerThread) and the meters a status change announces (ThreadMeters) must
// agree with the envelope, and an empty source stays absent on the wire.
func TestThreadMetersCarryCompactionThresholdSource(t *testing.T) {
	for _, tc := range []struct {
		name     string
		source   string
		wantWire bool
	}{
		{name: "session percent won", source: "session", wantWire: true},
		{name: "model row won", source: "model row", wantWire: true},
		{name: "no source is omitted on the wire", source: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := NewServer(ServerConfig{})
			setAppIdentity(t, srv, "local", "root")
			src := publishEnvelope(srv, &stubThreadEnvelopeSource{contextMetrics: ContextMetrics{
				Window: 1_000_000, CompactionThreshold: 700_000, CompactionThresholdSource: tc.source,
			}})
			BridgeEvent(srv, threadEvent("root", events.SessionStartData{Profile: "first", Model: "cheap", State: "idle"}), nil)
			cursor := srv.appNotifier.CurrentSequence()
			src.contextMetrics.Used = 10
			BridgeEvent(srv, threadEvent("root", events.TurnEndedData{}), nil)
			srv.SetProcessing(false)

			read := metersRead(t, srv, "local:root")
			if read.CompactionThreshold != 700_000 || read.CompactionThresholdSource != tc.source {
				t.Fatalf("thread read meters = threshold %d source %q, want 700000 %q", read.CompactionThreshold, read.CompactionThresholdSource, tc.source)
			}
			announced, _ := metersAnnounced(t, srv, cursor, appwire.ThreadMeters{})
			if announced.CompactionThresholdSource != tc.source {
				t.Fatalf("announced meters source = %q, want %q", announced.CompactionThresholdSource, tc.source)
			}
			for _, status := range statusNotificationsAfter(t, srv, cursor, "root") {
				if status.Meters == nil {
					continue
				}
				wire, err := json.Marshal(status)
				if err != nil {
					t.Fatal(err)
				}
				if got := strings.Contains(string(wire), "compactionThresholdSource"); got != tc.wantWire {
					t.Fatalf("status wire carries compactionThresholdSource = %v, want %v: %s", got, tc.wantWire, wire)
				}
			}
			threadWire, err := json.Marshal(readThreadOverWire(t, srv, "local:root"))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Contains(string(threadWire), "compactionThresholdSource"); got != tc.wantWire {
				t.Fatalf("thread read wire carries compactionThresholdSource = %v, want %v: %s", got, tc.wantWire, threadWire)
			}
		})
	}
}

// metersAnnounced is what a client that read held at cursor shows once it has
// applied every frame since, and how many frames announced a status.
func metersAnnounced(t *testing.T, srv *Server, cursor uint64, held appwire.ThreadMeters) (appwire.ThreadMeters, int) {
	t.Helper()
	statuses := statusNotificationsAfter(t, srv, cursor, "root")
	for _, status := range statuses {
		if status.Meters != nil {
			held = *status.Meters
		}
	}
	return held, len(statuses)
}

// A client that is already open shows the same context, token, cost and work
// figures as one that reads the thread now: while a turn runs, after it ends,
// and after whatever moves them between turns.
func TestOpenClientHoldsTheMetersAReadReturns(t *testing.T) {
	const ref = "local:root"
	usage := func(input, output int64) *appwire.EvenerUsage {
		return &appwire.EvenerUsage{InputTokens: input, OutputTokens: output, TotalTokens: input + output}
	}
	answered := func(src *stubThreadEnvelopeSource, used int, spent *appwire.EvenerUsage) {
		src.contextMetrics.Used, src.contextPressure, src.usage = used, float64(used)/1000, spent
	}
	rested := func(src *stubThreadEnvelopeSource, work int64) { src.workMillis, src.turnStartedAt = work, 0 }
	turnEnded := threadEvent("root", events.TurnEndedData{})
	sessionEnd := threadEvent("root", events.SessionEndData{Reason: "input_complete", State: "idle"})

	steps := []struct {
		name string
		run  func(srv *Server, src *stubThreadEnvelopeSource)
		// frames is how many status frames the step publishes.
		frames int
	}{
		{"a turn starts", func(srv *Server, src *stubThreadEnvelopeSource) {
			src.turnStartedAt = 1_000
			startExecution(srv, "root", "t1")
		}, 1},
		{"the turn ends, its events first", func(srv *Server, src *stubThreadEnvelopeSource) {
			answered(src, 100, usage(100, 10))
			BridgeEvent(srv, threadEvent("root", events.AssistantTextEndData{}), nil)
			rested(src, 40)
			BridgeEvent(srv, turnEnded, nil)
			BridgeEvent(srv, sessionEnd, nil)
			srv.SetProcessing(false)
		}, 1},
		{"a turn ends before its events arrive", func(srv *Server, src *stubThreadEnvelopeSource) {
			src.turnStartedAt = 2_000
			startExecution(srv, "root", "t2")
			answered(src, 200, usage(300, 30))
			rested(src, 90)
			srv.SetProcessing(false)
		}, 2},
		{"those events arrive", func(srv *Server, _ *stubThreadEnvelopeSource) {
			BridgeEvent(srv, threadEvent("root", events.AssistantTextEndData{}), nil)
			BridgeEvent(srv, turnEnded, nil)
			BridgeEvent(srv, sessionEnd, nil)
		}, 1},
		{"a queued message's turn follows another at once", func(srv *Server, src *stubThreadEnvelopeSource) {
			src.turnStartedAt = 3_000
			startExecution(srv, "root", "t3")
			answered(src, 300, usage(600, 60))
			src.workMillis, src.turnStartedAt = 150, 4_000
			startExecution(srv, "root", "t4")
		}, 2},
		{"a turn that only reports its end", func(srv *Server, src *stubThreadEnvelopeSource) {
			rested(src, 170)
			BridgeEvent(srv, turnEnded, nil)
			srv.SetProcessing(false)
		}, 1},
		{"the history is compacted at rest", func(srv *Server, src *stubThreadEnvelopeSource) {
			answered(src, 20, src.usage)
			BridgeEvent(srv, threadEvent("root", events.ContextCompactionData{}), nil)
		}, 1},
		{"the model changes at rest", func(srv *Server, src *stubThreadEnvelopeSource) {
			src.contextMetrics.Window, src.contextMetrics.Assumed, src.contextMetrics.CompactionThreshold = 5_000, true, 4_000
			BridgeEvent(srv, threadEvent("root", events.ModelChangedData{NewProvider: "other", NewModel: "dear"}), nil)
		}, 1},
		{"a side call is billed at rest", func(srv *Server, src *stubThreadEnvelopeSource) {
			src.usage = usage(650, 65)
			BridgeEvent(srv, threadEvent("root", events.SubLMUsageData{}), nil)
		}, 1},
		{"nothing moves", func(srv *Server, _ *stubThreadEnvelopeSource) {
			BridgeEvent(srv, turnEnded, nil)
			BridgeEvent(srv, threadEvent("root", events.ContextCompactionData{}), nil)
		}, 0},
	}

	srv := NewServer(ServerConfig{})
	srv.SetCostLookupFunc(func(model string) *registry.Cost {
		if model == "other/dear" {
			return &registry.Cost{Input: 10_000, Output: 10_000}
		}
		return &registry.Cost{Input: 1_000, Output: 1_000}
	})
	setAppIdentity(t, srv, "local", "root")
	src := publishEnvelope(srv, &stubThreadEnvelopeSource{contextMetrics: ContextMetrics{Window: 1_000}})
	BridgeEvent(srv, threadEvent("root", events.SessionStartData{Profile: "first", Model: "cheap", State: "idle"}), nil)
	cursor := srv.appNotifier.CurrentSequence()
	held := metersRead(t, srv, ref)
	for _, step := range steps {
		step.run(srv, src)
		told, frames := metersAnnounced(t, srv, cursor, held)
		if read := metersRead(t, srv, ref); !reflect.DeepEqual(told, read) {
			t.Errorf("%s: an open client shows %+v (usage %+v), a read returns %+v (usage %+v)", step.name, told, told.Usage, read, read.Usage)
		}
		if frames != step.frames {
			t.Errorf("%s: published %d status frames, want %d", step.name, frames, step.frames)
		}
		cursor, held = srv.appNotifier.CurrentSequence(), told
	}
}
