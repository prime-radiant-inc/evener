//go:build evenerfuzz

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/llm"
)

// FuzzCommunicateDispatchDeterminism drives communicate through both the real
// tool.Registry ExecuteCall boundary and the registered handler boundary using
// byte-derived multi-step programs (varying next modes, abort checkpoints,
// structured output shapes, steering queues, wake-source availability, and
// partner-await permissions), asserting that two independent runs over the same
// bytes produce identical outputs and side-effect traces.
func FuzzCommunicateDispatchDeterminism(f *testing.F) {
	for _, seed := range [][]byte{
		nil,
		{0},
		{1, 2, 3, 4},
		{3, 0, 2, 7, 11, 19},
		{255, 0, 128, 64, 32, 16, 8, 4},
		// Registry dispatch + first-check abort + omitted content (schema validation rejects pre-handler).
		{0, 0, 0, 0, 1, 1, 1, 0, 0, 0, 0, 1, 1, 0},
		// Registry dispatch + valid content + send_and_end_turn (successful ExecuteCall path).
		{0, 0, 0, 0, 1, 0, 1, 0, 0, 0, 2, 3, 0, 0, 0, 0, 1, 1, 0},
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		first := runCommunicateDispatchProgram(t, data)
		second := runCommunicateDispatchProgram(t, data)
		if first != second {
			t.Fatalf("communicate dispatch was nondeterministic:\nfirst =%#v\nsecond=%#v", first, second)
		}
	})
}

type communicateDispatchTrace struct {
	WireOutputs    string
	TypedStates    string
	Captured       string
	Delivered      string
	DeferredCounts string
	NormalizedJSON string
}

func runCommunicateDispatchProgram(t *testing.T, data []byte) communicateDispatchTrace {
	t.Helper()
	r := &communicateByteCursor{data: data}
	steps := int(r.next()%6) + 1

	var wireOutputs, typedStates, capturedLog, deliveredLog, deferredLog, normLog strings.Builder
	errAbort := errors.New("fuzz-abort")
	errNoWake := errors.New("fuzz-no-wake")

	for step := range steps {
		canAwait := r.bool()
		quietAllowed := r.bool()
		stopPending := r.bool()
		terminalWins := r.next()%4 != 0
		abortAt := int(r.next() % 4) // 0 = never, 1 = first check, 2 = second check, 3 = never
		if abortAt == 3 {
			abortAt = 0
		}
		useRegistryWire := r.bool()
		hasRunningJob := r.bool()
		oneShot := r.bool()

		var abortCalls, deliveredCount, terminalCaptures, quietRecords int
		var deferred []steeringMessage
		var lastDelivered events.CommunicateData
		var lastCapturedMsg, lastCapturedReply, lastCapturedStructured string
		var lastCapturedHasRaw bool

		steerQueue := buildFuzzSteeringQueue(r)
		deps := &toolDeps{
			emit: func(ev events.EventData) {
				t.Fatalf("step %d: communicate emitted unexpected direct event %q", step, events.KindOf(ev))
			},
			deliverCommunicate: func(d events.CommunicateData) error {
				deliveredCount++
				lastDelivered = d
				return nil
			},
			abort: func(context.Context) error {
				abortCalls++
				if abortAt > 0 && abortCalls == abortAt {
					return errAbort
				}
				return nil
			},
			canAwaitAnswer: func() bool { return canAwait },
			canQuietlyYield: func(context.Context) error {
				if !quietAllowed {
					return errNoWake
				}
				return nil
			},
			recordQuietYield: func() { quietRecords++ },
			drainSteering: func() []steeringMessage {
				out := steerQueue
				steerQueue = nil
				return out
			},
			prependSteering: func(entries []steeringMessage) {
				deferred = append(deferred, entries...)
			},
			resultToolName:         func() string { return "communicate" },
			communicateStopPending: func() bool { return stopPending },
			turnEndsProcess:        oneShot,
			setCommunicateTerminalAwaitAnswer: func(_ context.Context, msg, reply, structured string, raw any, _ bool) bool {
				terminalCaptures++
				lastCapturedMsg = msg
				lastCapturedReply = reply
				lastCapturedStructured = structured
				lastCapturedHasRaw = raw != nil
				return terminalWins
			},
		}
		if hasRunningJob {
			deps.runningJobIDs = func() []string { return []string{"job_1"} }
		}

		reg := tool.NewRegistry()
		if err := registerCommunicateTool(reg, deps); err != nil {
			t.Fatalf("registerCommunicateTool: %v", err)
		}

		args := buildFuzzCommunicateArgs(r)
		if useRegistryWire {
			raw, err := json.Marshal(args)
			if err != nil {
				t.Fatalf("marshal communicate args: %v", err)
			}
			res := reg.ExecuteCall(context.Background(), &agenttest.DenyEnv{}, llm.ToolCallData{
				ID:        "call-fuzz",
				Name:      "communicate",
				Arguments: raw,
				Type:      "function",
			})
			if res.IsError {
				if abortAt == 1 && abortCalls > 0 && !errors.Is(res.Err, errAbort) {
					t.Fatalf("step %d: expected first-check abort, got %v", step, res.Err)
				}
				if deliveredCount != 0 || terminalCaptures != 0 || quietRecords != 0 {
					t.Fatalf("step %d: errored communicate produced side effects (delivered=%d captured=%d quiet=%d)",
						step, deliveredCount, terminalCaptures, quietRecords)
				}
				wireOutputs.WriteString("err|")
			} else {
				if !json.Valid([]byte(res.FullOutput)) {
					t.Fatalf("step %d: non-JSON communicate output %q", step, res.FullOutput)
				}
				if len(res.ToolState) > 0 && !json.Valid(res.ToolState) {
					t.Fatalf("step %d: non-JSON ToolState %q", step, res.ToolState)
				}
				wireOutputs.WriteString(res.FullOutput)
				wireOutputs.WriteByte('|')
				typedStates.Write(res.ToolState)
				typedStates.WriteByte('|')
			}
		} else {
			out, err := reg.Get("communicate").Exec(context.Background(), nil, args)
			if err != nil {
				if deliveredCount != 0 || terminalCaptures != 0 || quietRecords != 0 {
					t.Fatalf("step %d: errored handler produced side effects (delivered=%d captured=%d quiet=%d)",
						step, deliveredCount, terminalCaptures, quietRecords)
				}
				wireOutputs.WriteString("herr|")
			} else {
				sr, ok := out.(tool.StateResult)
				if !ok || !json.Valid([]byte(sr.Output)) {
					t.Fatalf("step %d: handler returned %#v, want valid JSON StateResult", step, out)
				}
				stateJSON, err := json.Marshal(sr.State)
				if err != nil {
					t.Fatalf("step %d: marshal state: %v", step, err)
				}
				wireOutputs.WriteString(sr.Output)
				wireOutputs.WriteByte('|')
				typedStates.Write(stateJSON)
				typedStates.WriteByte('|')
			}
		}

		if terminalCaptures > 0 {
			capturedLog.WriteString(lastCapturedMsg + "/" + lastCapturedReply + "/" + lastCapturedStructured)
			if lastCapturedHasRaw {
				capturedLog.WriteString("/raw")
			}
			capturedLog.WriteByte('|')
		}
		if deliveredCount > 0 {
			deliveredLog.WriteString(lastDelivered.Message)
			if lastDelivered.EndTurn {
				deliveredLog.WriteString(":end")
			}
			if lastDelivered.AwaitAnswer {
				deliveredLog.WriteString(":await")
			}
			deliveredLog.WriteByte('|')
		}
		if len(deferred) > 0 || quietRecords > 0 {
			deferredLog.WriteByte('0' + byte(len(deferred)))
			deferredLog.WriteByte('0' + byte(quietRecords))
			deferredLog.WriteByte('|')
		}

		rawOut := buildFuzzRawOutputValue(r)
		call, err := toolexec.ParseCommunicate(map[string]any{"content": "fallback", "output": rawOut}, false, false)
		if err != nil {
			t.Fatal(err)
		}
		if !json.Valid([]byte(call.StructuredText)) {
			t.Fatalf("invalid canonical output: %q", call.StructuredText)
		}
		if call.Reply != call.Message {
			normLog.WriteByte('N')
		}
		if call.CapturedOutput != nil {
			normLog.WriteByte('R')
		}
		normLog.WriteString(call.StructuredText)
		normLog.WriteByte('|')
	}

	if _, ok := toolexec.UnboundDefaultCommunicateEnvelope(tool.DefCommunicateNamed("communicate"), false); !ok {
		t.Fatal("default communicate definition was not recognized as canonical envelope")
	}
	if _, ok := toolexec.UnboundDefaultCommunicateEnvelope(tool.DefCommunicateNamed("communicate"), true); ok {
		t.Fatal("bound communicate definition was treated as unbound default envelope")
	}

	return communicateDispatchTrace{
		WireOutputs:    wireOutputs.String(),
		TypedStates:    typedStates.String(),
		Captured:       capturedLog.String(),
		Delivered:      deliveredLog.String(),
		DeferredCounts: deferredLog.String(),
		NormalizedJSON: normLog.String(),
	}
}

func buildFuzzCommunicateArgs(r *communicateByteCursor) map[string]any {
	args := map[string]any{}
	switch r.next() % 5 {
	case 0:
		// omit content
	case 1:
		args["content"] = "   "
	case 2:
		args["content"] = r.token()
	default:
		args["content"] = " " + r.token() + " "
	}

	nextModes := []any{
		nil,
		tool.CommunicateNextSendAndEndTurn,
		tool.CommunicateNextSendAndContinue,
		tool.CommunicateNextLogQuietlyAndEndTurn,
		tool.CommunicateNextSendAndAwaitAnswer,
		"invalid_mode",
		42,
	}
	if mode := nextModes[int(r.next())%len(nextModes)]; mode != nil {
		args["next"] = mode
	}
	if r.next()%8 == 0 {
		args["end_turn"] = r.bool()
	}
	if r.bool() {
		args["output"] = buildFuzzRawOutputValue(r)
	}
	return args
}

func buildFuzzRawOutputValue(r *communicateByteCursor) any {
	tok := r.token()
	switch r.next() % 8 {
	case 0:
		return nil
	case 1:
		return map[string]any{}
	case 2:
		return map[string]any{"message": tok}
	case 3:
		return map[string]any{
			"decision":  "continue",
			"message":   tok,
			"data":      map[string]any{"n": int(r.next())},
			"artifacts": []any{"art-" + tok, int(r.next() % 10)},
		}
	case 4:
		return map[string]any{"message": "   ", "data": map[string]any{}, "artifacts": []any{}}
	case 5:
		return map[string]any{"message": int(r.next()), "artifacts": []string{tok}}
	case 6:
		return map[string]any{"custom": tok}
	default:
		return tok
	}
}

func buildFuzzSteeringQueue(r *communicateByteCursor) []steeringMessage {
	count := int(r.next() % 4)
	if count == 0 {
		return nil
	}
	out := make([]steeringMessage, 0, count)
	for range count {
		var msg steeringMessage
		if r.bool() {
			msg.Text = "steer-" + r.token()
		}
		if r.bool() {
			msg.Images = []ImageAttachment{{Data: []byte("img-" + r.token()), MediaType: "image/png"}}
		}
		out = append(out, msg)
	}
	return out
}

type communicateByteCursor struct {
	data []byte
	pos  int
}

func (r *communicateByteCursor) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	v := r.data[r.pos]
	r.pos++
	return v
}

func (r *communicateByteCursor) bool() bool { return r.next()&1 != 0 }

func (r *communicateByteCursor) token() string {
	var out strings.Builder
	n := int(r.next()%16) + 1
	for range n {
		out.WriteByte('a' + r.next()%26)
	}
	return out.String()
}
