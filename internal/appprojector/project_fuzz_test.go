package appprojector

import (
	"encoding/json"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
)

// projectorCase pairs a SessionEvent kind with a constructor that decodes
// fuzzed bytes into that kind's concrete payload. Pairing keeps Kind consistent
// with the payload type so the projector's per-kind eventData[T] assertions
// succeed and the data-dependent branches (formatters, dedup, skill tracking)
// are actually reached rather than always landing on the zero value.
type projectorCase struct {
	kind  events.EventKind
	build func([]byte) events.EventData
}

func projectorCaseFor[T events.EventData](kind events.EventKind) projectorCase {
	return projectorCase{
		kind: kind,
		build: func(b []byte) events.EventData {
			var d T
			_ = json.Unmarshal(b, &d)
			return d
		},
	}
}

var projectorCases = []projectorCase{
	projectorCaseFor[events.SessionStartData](events.EventSessionStart),
	projectorCaseFor[events.SessionEndData](events.EventSessionEnd),
	projectorCaseFor[events.UserInputData](events.EventUserInput),
	projectorCaseFor[events.EnvironmentData](events.EventEnvironment),
	projectorCaseFor[events.AssistantTextStartData](events.EventAssistantTextStart),
	projectorCaseFor[events.AssistantTextDeltaData](events.EventAssistantTextDelta),
	projectorCaseFor[events.AssistantTextEndData](events.EventAssistantTextEnd),
	projectorCaseFor[events.AssistantTextResetData](events.EventAssistantTextReset),
	projectorCaseFor[events.CommunicatePreviewStartData](events.EventCommunicatePreviewStart),
	projectorCaseFor[events.CommunicatePreviewDeltaData](events.EventCommunicatePreviewDelta),
	projectorCaseFor[events.CommunicatePreviewResetData](events.EventCommunicatePreviewReset),
	projectorCaseFor[events.ReasoningSummaryDeltaData](events.EventReasoningSummaryDelta),
	projectorCaseFor[events.ToolCallStartData](events.EventToolCallStart),
	projectorCaseFor[events.ToolCallOutputDeltaData](events.EventToolCallOutputDelta),
	projectorCaseFor[events.ToolCallEndData](events.EventToolCallEnd),
	projectorCaseFor[events.SteeringInjectedData](events.EventSteeringInjected),
	projectorCaseFor[events.QueueChangedData](events.EventQueueChanged),
	projectorCaseFor[events.TurnLimitData](events.EventTurnLimit),
	projectorCaseFor[events.LoopDetectionData](events.EventLoopDetection),
	projectorCaseFor[events.CommunicateData](events.EventCommunicate),
	projectorCaseFor[events.SkillActivatedData](events.EventSkillActivated),
	projectorCaseFor[events.ContextCompactionData](events.EventContextCompaction),
	projectorCaseFor[events.CompactionTurnData](events.EventCompactionTurn),
	projectorCaseFor[events.WarningData](events.EventWarning),
	projectorCaseFor[events.ErrorData](events.EventError),
	projectorCaseFor[events.JobStartedData](events.EventJobStarted),
	projectorCaseFor[events.JobFinishedData](events.EventJobFinished),
	projectorCaseFor[events.DelegateUpdatedData](events.EventDelegateUpdated),
	projectorCaseFor[events.PluginLoadedData](events.EventPluginLoaded),
	projectorCaseFor[events.HookStartData](events.EventHookStart),
	projectorCaseFor[events.HookEndData](events.EventHookEnd),
	projectorCaseFor[events.ForkSummaryData](events.EventForkSummary),
	projectorCaseFor[events.PromptLoadedData](events.EventPromptLoaded),
	projectorCaseFor[events.RoundTimings](events.EventRoundTimings),
	projectorCaseFor[events.TurnStartedData](events.EventTurnStarted),
	projectorCaseFor[events.GoalContinuationData](events.EventGoalContinuation),
	projectorCaseFor[events.GoalEndedData](events.EventGoalEnded),
	projectorCaseFor[events.ExecutionStartedData](events.EventExecutionStarted),
	projectorCaseFor[events.ExecutionEndedData](events.EventExecutionEnded),
	projectorCaseFor[events.ModelRetryData](events.EventModelRetry),
	projectorCaseFor[events.SessionNameChangedData](events.EventSessionNameChanged),
	projectorCaseFor[events.ToolCallRepairedData](events.EventToolCallRepaired),
}

// FuzzProject drives the real AppEventProjector.Project state machine over a
// fuzzed *sequence* of session events. The fuzz input is a compact script —
// repeated [kindIndex][payloadLen][payload] records — applied to one projector
// so the stateful transitions (the running execution, task publication
// fencing, delegate revision merging) are exercised, not just isolated single
// events. Each record's payload is decoded
// into the concrete payload type matching its kind. The oracle is floor "no
// panic" plus re-serializability of every emitted notification's params, since
// the projector's whole job is producing wire-bound AppWire notifications.
func FuzzProject(f *testing.F) {
	f.Add([]byte{0, 2, '{', '}'})                   // session start
	f.Add([]byte{0, 0, 2, 2, '{', '}', 3, 0, 5, 0}) // start, user input, assistant start, end
	f.Add([]byte{2, 5, '{', '"', 'x', '"', '}'})    // user input, malformed payload
	f.Add([]byte{8, 0, 9, 0, 10, 0})                // tool call start/delta/end with empty payloads
	f.Add([]byte{16, 0, 30, 0})                     // skill activated, goal ended

	f.Fuzz(func(t *testing.T, script []byte) {
		p := NewAppEventProjector("thread-fuzz", "ref-fuzz")

		const maxRecords = 96
		i := 0
		for records := 0; i < len(script) && records < maxRecords; records++ {
			kindIdx := int(script[i])
			i++
			if i >= len(script) {
				// Trailing kind byte with no length: apply with empty payload.
				applyEvent(t, p, kindIdx, nil, records)
				break
			}
			n := int(script[i])
			i++
			end := min(i+n, len(script))
			payload := script[i:end]
			i = end
			applyEvent(t, p, kindIdx, payload, records)
		}
	})
}

func applyEvent(t *testing.T, p *AppEventProjector, kindIdx int, payload []byte, record int) {
	t.Helper()
	idx := kindIdx % len(projectorCases)
	c := projectorCases[idx]

	// Alternate the timestamp between zero and a fixed instant so both the
	// "StartedAt unset" and "StartedAt set" turn-projection branches are hit,
	// deterministically (no time.Now).
	var ts time.Time
	if record%2 == 1 {
		ts = time.Unix(1_700_000_000, 0).UTC()
	}

	event := events.SessionEvent{
		Kind:      c.kind,
		Timestamp: ts,
		SessionID: "thread-fuzz",
		Data:      c.build(payload),
	}
	for _, n := range p.Project(event) {
		if _, err := json.Marshal(n.Params); err != nil {
			t.Fatalf("notification params failed to marshal: %v\n kind=%s\n payload=%q", err, c.kind, payload)
		}
	}
}
