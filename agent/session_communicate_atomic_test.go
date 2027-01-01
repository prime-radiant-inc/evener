package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// Issue #570: one assistant round may contain multiple terminal communicate
// calls. The terminal result capture must be atomic per call — a call's
// message/reply/output and its structured value are accepted together, so no
// call can populate another call's structured slot and no captured result can
// mix one call's message with another's structured output.
//
// The communicate tool is deliberately not ReadOnly (it mutates session
// terminal state), so same-round calls execute serially in assistant content
// order through execToolBatch's ordered-group algorithm (session_tool_round.go).
// The tables below drive the real session registry (ExecuteCall — argument
// validation, middleware, the actual handler) in that deterministic order; no
// sleeps and no timing races. A concurrent case exercises handler completion
// racing through the same setter under s.mu.

// communicateOutputShapes enumerates the structured-output shapes competing
// terminal calls can carry: absent (default envelope, nothing meaningful),
// object, array, scalar, and explicit null (the acceptance-criteria table from
// the issue). A non-nil custom schema replaces communicate's output schema the
// way provider.WithCommunicateOutputSchema does for delegates, enabling the
// non-object shapes; valueFor renders a per-call value of that shape, tagged
// with the call's identity so a mix is directly observable.
var communicateOutputShapes = []struct {
	name     string
	custom   map[string]any
	valueFor func(call string) any
}{
	{name: "absent"},
	{name: "object", custom: map[string]any{"type": "object"}, valueFor: func(call string) any { return map[string]any{"source": call} }},
	{name: "array", custom: map[string]any{"type": "array"}, valueFor: func(call string) any { return []any{call} }},
	{name: "scalar", custom: map[string]any{"type": "string"}, valueFor: func(call string) any { return call }},
	{name: "explicit null", custom: map[string]any{"type": "null"}, valueFor: func(call string) any { return json.RawMessage(`null`) }},
}

// newCompetingCommunicateSession builds a session whose communicate tool
// carries customSchema (when non-nil), exactly as the delegate runtime builds
// result-schema delegates (WithCommunicateOutputSchema before NewSession, so
// registerCommunicateTool captures the custom definition).
func newCompetingCommunicateSession(t *testing.T, custom map[string]any) *Session {
	t.Helper()
	profile := provider.NewOpenAIProfile("gpt-5.2")
	if custom != nil {
		bound, err := provider.WithCommunicateOutputSchema(profile, custom)
		if err != nil {
			t.Fatalf("bind custom communicate output schema: %v", err)
		}
		profile = bound
	}
	return newSession(t, withProfile(profile))
}

// execCommunicateCall drives one terminal communicate call through the real
// session registry path and returns its decoded response.
func execCommunicateCall(t *testing.T, sess *Session, id string, args map[string]any) map[string]any {
	t.Helper()
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        id,
		Name:      "communicate",
		Arguments: mustMarshalJSON(t, args),
		Type:      "function",
	})
	if res.IsError {
		t.Fatalf("communicate %s error: %s", id, res.Output)
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(res.Output), &resp); err != nil {
		t.Fatalf("communicate %s response not JSON: %v (%s)", id, err, res.Output)
	}
	return resp
}

// communicateArgsFor builds terminal communicate arguments carrying message
// and, under the default envelope, output as given (the envelope is required,
// so callers pass the empty envelope for "no structured output"); under a
// custom schema output is passed through verbatim.
func communicateArgsFor(custom map[string]any, message string, value any) map[string]any {
	args := map[string]any{"content": message, "next": "send_and_end_turn"}
	if custom == nil {
		if envelope, ok := value.(map[string]any); ok {
			args["output"] = envelope
		} else {
			args["output"] = communicateDefaultEnvelope("", nil)
		}
		return args
	}
	args["output"] = value
	return args
}

// communicateDefaultEnvelope builds a default-envelope output value.
func communicateDefaultEnvelope(message string, data map[string]any) map[string]any {
	if data == nil {
		data = map[string]any{}
	}
	return map[string]any{"message": message, "data": data, "artifacts": []string{}}
}

// TestCommunicate_CompetingCallsNeverMixCapture drives the core #570 scenario
// through the real execution path in BOTH orderings: two terminal calls where
// one carries no explicit structured output (default-envelope empty) and the
// other carries each structured-output shape. Whichever call completes first
// must win BOTH slots — its message and its structured value (or none) — and
// the loser's structured value must never fill the winner's slot. It also
// asserts the per-call tool responses: the first terminal call reports
// accepted:true, the loser accepted:false.
func TestCommunicate_CompetingCallsNeverMixCapture(t *testing.T) {
	t.Parallel()
	for _, shape := range communicateOutputShapes {
		for _, reverse := range []bool{false, true} {
			name := shape.name
			if reverse {
				name += "/reversed"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				sess := newCompetingCommunicateSession(t, shape.custom)

				// Under the default envelope, the plain call carries the empty
				// envelope (no explicit structured value) and the structured
				// call's value must be a meaningful envelope; under a custom
				// schema both calls carry the shape's values.
				var plainValue, structValue any
				if shape.custom == nil {
					structValue = communicateDefaultEnvelope("B", map[string]any{"source": "B"})
				} else {
					plainValue = shape.valueFor("A")
					structValue = shape.valueFor("B")
				}

				firstID, firstMsg, firstVal := "callA", "A", plainValue
				secondID, secondMsg, secondVal := "callB", "B", structValue
				if reverse {
					firstID, firstMsg, firstVal = "callB", "B", structValue
					secondID, secondMsg, secondVal = "callA", "A", plainValue
				}

				respFirst := execCommunicateCall(t, sess, firstID, communicateArgsFor(shape.custom, firstMsg, firstVal))
				if accepted, _ := respFirst["accepted"].(bool); !accepted {
					t.Fatalf("first call %s reported accepted=false, want true (first terminal call wins): %v", firstID, respFirst)
				}
				respSecond := execCommunicateCall(t, sess, secondID, communicateArgsFor(shape.custom, secondMsg, secondVal))
				if accepted, _ := respSecond["accepted"].(bool); accepted {
					t.Fatalf("second call %s reported accepted=true, want false (a rejected call must not report accepted): %v", secondID, respSecond)
				}

				if !sess.communicated() {
					t.Fatal("Communicated() = false, want true after a terminal communicate")
				}
				// The captured message must be the FIRST call's, the canonical
				// output the FIRST call's canonicalization, and the structured
				// slot the FIRST call's value (absent when it carried none) —
				// never the loser's.
				sess.mu.Lock()
				capturedText := sess.comm.text
				capturedOutput := sess.comm.output
				capturedStructured, capturedPresent := sess.comm.structured, sess.comm.structured != nil
				sess.mu.Unlock()
				if capturedText != firstMsg {
					t.Fatalf("captured message = %q, want %q (first call wins the message slot)", capturedText, firstMsg)
				}
				wantOutput := `{"message":"` + firstMsg + `","data":{},"artifacts":[]}`
				if reverse && shape.custom == nil {
					wantOutput = `{"message":"B","data":{"source":"B"},"artifacts":[]}`
				}
				if capturedOutput != wantOutput {
					t.Fatalf("captured canonical output = %q, want %q (first call's canonicalization)", capturedOutput, wantOutput)
				}
				if got := sess.communicateOutput(); got != capturedOutput {
					t.Fatalf("CommunicateOutput() = %q, want the first call's canonical output %q", got, capturedOutput)
				}
				if firstVal == nil {
					// absent row: the first call carried no explicit structured
					// output (default envelope), so the slot must stay empty —
					// the loser's value must not fill it.
					if capturedPresent {
						t.Fatalf("captured structured = %#v, want absent (first call carried no explicit structured output; the loser's value must not fill its slot)", capturedStructured)
					}
				} else if !capturedPresent || !communicateJSONEqual(capturedStructured, firstVal) {
					t.Fatalf("captured structured = %#v (present=%v), want first call's value %#v", capturedStructured, capturedPresent, firstVal)
				}
			})
		}
	}
}

// TestCommunicate_SingleCallSemanticsPreserved pins the single-call contract
// the atomic setter must preserve exactly: message, reply/canonical output,
// and the raw structured value with its present flag.
func TestCommunicate_SingleCallSemanticsPreserved(t *testing.T) {
	t.Parallel()
	const withData = `{"message":"with data","data":{"k":1},"artifacts":[]}`
	cases := []struct {
		name        string
		custom      map[string]any
		message     string
		output      any
		wantPresent bool
		// wantReply is the handler's reply: the canonical output text when the
		// node output is meaningful, else the message.
		wantReply  string
		wantOutput string
	}{
		{
			name:        "default envelope with data",
			message:     "with data",
			output:      communicateDefaultEnvelope("with data", map[string]any{"k": 1}),
			wantPresent: true, // meaningful node output → raw output captured
			// meaningful node output → reply is the canonical output text
			wantReply:  withData,
			wantOutput: withData,
		},
		{
			name:    "default envelope empty",
			message: "plain",
			output:  communicateDefaultEnvelope("", nil),
			// all envelope fields empty → not meaningful → structured not captured
			wantPresent: false,
			// node output not meaningful → reply falls back to the message
			wantReply:  "plain",
			wantOutput: `{"message":"plain","data":{},"artifacts":[]}`,
		},
		{
			name:        "custom schema object",
			custom:      map[string]any{"type": "object"},
			message:     "obj",
			output:      map[string]any{"source": "single"},
			wantPresent: true,
			// non-envelope object under a custom schema: message is not
			// defaulted into the node output (no message field present), and
			// hasMeaningfulNodeOutput is false for a map without
			// decision/message/data/artifacts keys → reply stays the message
			wantReply:  "obj",
			wantOutput: `{"message":"obj","data":{},"artifacts":[]}`,
		},
		{
			name:        "custom schema explicit null",
			custom:      map[string]any{"type": "null"},
			message:     "null",
			output:      json.RawMessage(`null`),
			wantPresent: true,
			wantReply:   "null",
			wantOutput:  `{"message":"null","data":{},"artifacts":[]}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := newCompetingCommunicateSession(t, tc.custom)
			execCommunicateCall(t, sess, "c1", communicateArgsFor(tc.custom, tc.message, tc.output))
			if !sess.communicated() {
				t.Fatal("Communicated() = false, want true")
			}
			// Pin the exact captured text, reply, and canonical output — the
			// single-call contract the atomic setter must preserve exactly.
			sess.mu.Lock()
			text, reply, output := sess.comm.text, sess.comm.reply, sess.comm.output
			sess.mu.Unlock()
			if text != tc.message {
				t.Fatalf("captured text = %q, want %q", text, tc.message)
			}
			if wantReply := tc.wantReply; reply != wantReply {
				t.Fatalf("captured reply = %q, want %q", reply, wantReply)
			}
			if output != tc.wantOutput {
				t.Fatalf("captured canonical output = %q, want %q", output, tc.wantOutput)
			}
			if got := sess.communicateOutput(); got != output {
				t.Fatalf("CommunicateOutput() = %q, want %q", got, output)
			}
			structured, present := sess.communicateStructuredResult()
			if present != tc.wantPresent {
				t.Fatalf("structured present = %v, want %v (value %#v)", present, tc.wantPresent, structured)
			}
			if present {
				if eq, ab, bb := jsonEqual(t, structured, tc.output); !eq {
					t.Fatalf("structured = %s, want %s", ab, bb)
				}
			}
		})
	}
}

func TestCommunicateRenamedResultPersistsTypedAcceptance(t *testing.T) {
	t.Parallel()
	profile := provider.NewOpenAIProfile("gpt-5.2")
	sess, err := newResultToolSession(t, profile, SessionConfig{ResultToolName: "deliver_result"})
	if err != nil {
		t.Fatal(err)
	}
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID: "renamed-call", Name: "deliver_result",
		Arguments: mustMarshalJSON(t, communicateArgsFor(nil, "done", communicateDefaultEnvelope("", nil))), Type: "function",
	})
	if res.IsError {
		t.Fatalf("renamed result tool error: %s", res.Output)
	}
	var state schema.CommunicateToolState
	if err := json.Unmarshal(res.ToolState, &state); err != nil {
		t.Fatalf("decode ToolState %q: %v", res.ToolState, err)
	}
	if state.Accepted == nil || !*state.Accepted || state.EndTurn == nil || !*state.EndTurn {
		t.Fatalf("typed result verdict = %+v, want accepted terminal completion", state)
	}
}

// TestCommunicate_CrossShapeCompetingCallsNeverMix drives the two shapes that
// are otherwise indistinguishable in a same-shape pair — explicit null and an
// object value — against each other in BOTH orderings, asserting the winner's
// exact captured value. A same-shape explicit-null pair cannot detect a mix
// (both values are the identical null); pairing it with a distinguishable value
// makes any cross-call leak observable. A session carries one communicate
// definition, so the schema accepts both shapes (object|null union).
func TestCommunicate_CrossShapeCompetingCallsNeverMix(t *testing.T) {
	t.Parallel()
	schema := map[string]any{"type": []any{"object", "null"}}
	nullValue := json.RawMessage(`null`)
	objectValue := map[string]any{"source": "O"}

	for _, reverse := range []bool{false, true} {
		name := "null first"
		if reverse {
			name = "object first"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sess := newCompetingCommunicateSession(t, schema)

			nullArgs := map[string]any{"content": "N", "next": "send_and_end_turn", "output": nullValue}
			objectArgs := map[string]any{"content": "O", "next": "send_and_end_turn", "output": objectValue}

			firstID, firstArgs, firstMsg := "callN", nullArgs, "N"
			secondID, secondArgs := "callO", objectArgs
			if reverse {
				firstID, firstArgs, firstMsg = "callO", objectArgs, "O"
				secondID, secondArgs = "callN", nullArgs
			}

			respFirst := execCommunicateCall(t, sess, firstID, firstArgs)
			if accepted, _ := respFirst["accepted"].(bool); !accepted {
				t.Fatalf("first call %s reported accepted=false, want true: %v", firstID, respFirst)
			}
			respSecond := execCommunicateCall(t, sess, secondID, secondArgs)
			if accepted, _ := respSecond["accepted"].(bool); accepted {
				t.Fatalf("second call %s reported accepted=true, want false: %v", secondID, respSecond)
			}

			sess.mu.Lock()
			capturedText := sess.comm.text
			capturedStructured := sess.comm.structured
			sess.mu.Unlock()
			if capturedText != firstMsg {
				t.Fatalf("captured message = %q, want %q (first call wins the message slot)", capturedText, firstMsg)
			}
			if firstMsg == "N" {
				// the null call won: explicit null must be captured verbatim,
				// not the loser's object value and not "absent"
				if !communicateJSONEqual(capturedStructured, nullValue) {
					t.Fatalf("captured structured = %#v, want the winner's explicit null", capturedStructured)
				}
			} else if !communicateJSONEqual(capturedStructured, objectValue) {
				t.Fatalf("captured structured = %#v, want the winner's object value %#v", capturedStructured, objectValue)
			}
		})
	}
}

// TestCommunicate_ConcurrentTerminalCaptureIsAtomic exercises concurrent
// handler completion against one session (race-enabled runs stress the same
// lock): many goroutines drive terminal communicate handlers whose structured
// values embed their call identity; afterwards the captured result must pair
// a message with that same call's structured value, never a mix. Every call
// carries a structured value (the custom object schema requires output), so
// the winner's capture is always present and identity-checkable.
func TestCommunicate_ConcurrentTerminalCaptureIsAtomic(t *testing.T) {
	t.Parallel()
	const rounds = 32
	sess := newCompetingCommunicateSession(t, map[string]any{"type": "object"})

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range rounds {
		wg.Go(func() {
			<-start
			args := map[string]any{
				"content": strconv.Itoa(i),
				"next":    "send_and_end_turn",
				"output":  map[string]any{"call": strconv.Itoa(i)},
			}
			res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
				ID:        "c" + strconv.Itoa(i),
				Name:      "communicate",
				Arguments: mustMarshalJSON(t, args),
				Type:      "function",
			})
			if res.IsError {
				t.Errorf("communicate c%d error: %s", i, res.Output)
			}
		})
	}
	close(start)
	wg.Wait()

	sess.mu.Lock()
	text := sess.comm.text
	structured := sess.comm.structured
	sess.mu.Unlock()
	if text == "" {
		t.Fatal("no terminal communicate result captured")
	}
	// Every call carries a structured value (the object schema requires
	// output), so the winner's capture is present and must carry the same
	// call identity as the message.
	m, ok := structured.(map[string]any)
	if !ok {
		t.Fatalf("structured = %#v, want map with call identity", structured)
	}
	if call, _ := m["call"].(string); call != text {
		t.Fatalf("captured mix: message %q paired with structured %v (call %q)", text, structured, call)
	}
}

// --- helpers ---

// mustMarshalJSON marshals v or fails the test. (The same package's mustJSON
// returns string; this returns the json.RawMessage ExecuteCall takes.)
func mustMarshalJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return b
}

// communicateJSONEqual compares two values by their JSON encodings so
// json.RawMessage and map[string]any representations of the same value
// compare equal.
func communicateJSONEqual(a, b any) bool {
	ab, err := json.Marshal(a)
	if err != nil {
		return false
	}
	bb, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return bytes.Equal(ab, bb)
}
func TestCommunicateRejectsLegacyAwaitReply(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	rawArgs, _ := json.Marshal(map[string]any{
		"content":     "legacy",
		"await_reply": false,
		"output": map[string]any{
			"message":   "",
			"data":      map[string]any{},
			"artifacts": []string{},
		},
	})
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "communicate",
		Arguments: rawArgs,
		Type:      "function",
	})
	if !res.IsError {
		t.Fatalf("legacy await_reply call succeeded: %s", res.Output)
	}
}

func TestCommunicateRejectsLegacyEndTurn(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args string
	}{
		{name: "end_turn_false", args: `{"content":"progress","end_turn":false}`},
		{name: "end_turn_true", args: `{"content":"done","end_turn":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t, withStateDir(t.TempDir()))
			call := llm.ToolCallData{ID: "legacy-" + tc.name, Name: "communicate", Arguments: json.RawMessage(tc.args), Type: "function"}
			if regRes := s.reg.ExecuteCall(context.Background(), s.env, call); !regRes.IsError {
				t.Fatalf("ExecuteCall accepted legacy %s: %s", tc.args, regRes.Output)
			}
			if execRes := s.execTool(context.Background(), call, ""); !execRes.IsError {
				t.Fatalf("execTool accepted legacy %s: %s", tc.args, execRes.FullOutput)
			}
			if s.communicated() || s.communicateUpdate() {
				t.Fatal("rejected legacy end_turn call mutated session communication state")
			}
		})
	}
}

func TestCommunicate_StructuredOutputExitsLoop(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	comm := communicateCallArgs("c1", map[string]any{
		"next": tool.CommunicateNextSendAndEndTurn,
		"output": map[string]any{
			"message": "Structured final answer.",
			"data": map[string]any{
				"z": 1,
				"a": "x",
			},
		},
	})
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(comm)
	}, func(req llm.Request) llm.Response {
		t.Fatalf("should not reach second LLM call after communicate")
		return llm.Response{}
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	want := `{"message":"Structured final answer.","data":{"a":"x","z":1},"artifacts":[]}`
	if strings.TrimSpace(out) != want {
		t.Fatalf("ProcessInput returned %q, want %q", out, want)
	}
	sess.Close()

	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests: got %d want 1", got)
	}
}

func TestCommunicate_FirstTerminalResultWins(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()

	first := communicateCallArgs("c1", map[string]any{
		"next": tool.CommunicateNextSendAndEndTurn,
		"output": map[string]any{
			"message": "First final answer.",
			"data": map[string]any{
				"winner": "first",
			},
		},
	})
	second := communicateCallArgs("c2", map[string]any{
		"next": tool.CommunicateNextSendAndEndTurn,
		"output": map[string]any{
			"message": "Second final answer.",
			"data": map[string]any{
				"winner": "second",
			},
		},
	})
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(first, second)
	}, func(req llm.Request) llm.Response {
		t.Fatalf("should not reach second LLM call after terminal communicate")
		return llm.Response{}
	})
	c.Register(f)

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	want := `{"message":"First final answer.","data":{"winner":"first"},"artifacts":[]}`
	if strings.TrimSpace(out) != want {
		t.Fatalf("ProcessInput returned %q, want %q", out, want)
	}
	sess.Close()

	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests: got %d want 1", got)
	}
}

func TestCommunicateCapturesRawStructuredOutput(t *testing.T) {
	t.Parallel()
	var captured any
	deps := &toolDeps{
		emit:               func(events.EventData) {},
		deliverCommunicate: func(events.CommunicateData) error { return nil },
		abort: func(context.Context) error {
			return nil
		},
		drainSteering: func() []steeringMessage {
			return nil
		},
		prependSteering: func([]steeringMessage) {},
		resultToolName: func() string {
			return "communicate"
		},
		setCommunicateTerminal: func(_ context.Context, _, _, _ string, raw any) bool {
			captured = raw
			return true
		},
	}
	reg := tool.NewRegistry()
	_ = registerCommunicateTool(reg, deps)
	rt := reg.Get("communicate")
	if rt == nil {
		t.Fatal("communicate not registered")
	}

	args := map[string]any{
		"content": "report",
		"next":    tool.CommunicateNextSendAndEndTurn,
		"output": map[string]any{
			"summary": "did the thing",
			"files":   []any{"a.go", "b.go"},
		},
	}
	if _, err := rt.Exec(context.Background(), execenv.ExecutionEnvironment(nil), args); err != nil {
		t.Fatalf("exec: %v", err)
	}

	want := map[string]any{"summary": "did the thing", "files": []any{"a.go", "b.go"}}
	if !reflect.DeepEqual(captured, want) {
		got, _ := json.Marshal(captured)
		t.Fatalf("captured structured = %s, want raw output preserved", got)
	}
}

// A structured-result integer outside binary64's exact range must reach the
// terminal capture unchanged. This goes through Registry.ExecuteCall, the real
// decode-and-dispatch path, so a handler-only test cannot hide an argument
// ingestion that rounds the value first.
func TestCommunicateRegistryDispatchPreservesExactStructuredIntegers(t *testing.T) {
	t.Parallel()
	var captured any
	deps := &toolDeps{
		emit:               func(events.EventData) {},
		deliverCommunicate: func(events.CommunicateData) error { return nil },
		abort:              func(context.Context) error { return nil },
		drainSteering:      func() []steeringMessage { return nil },
		prependSteering:    func([]steeringMessage) {},
		resultToolName:     func() string { return "communicate" },
		setCommunicateTerminal: func(_ context.Context, _, _, _ string, raw any) bool {
			captured = raw
			return true
		},
	}
	reg := tool.NewRegistry()
	if err := registerCommunicateTool(reg, deps); err != nil {
		t.Fatalf("register communicate: %v", err)
	}
	call := communicateCallArgs("comm-exact", map[string]any{
		"content": "report",
		"output": map[string]any{
			"message":   "report",
			"data":      map[string]any{"large_id": uint64(9007199254740993)},
			"artifacts": []any{},
		},
	})
	res := reg.ExecuteCall(context.Background(), nil, call)
	if res.IsError {
		t.Fatalf("execute communicate: %s", res.Output)
	}
	encoded, err := json.Marshal(captured)
	if err != nil {
		t.Fatalf("marshal captured output: %v", err)
	}
	if !strings.Contains(string(encoded), `"large_id":9007199254740993`) {
		t.Fatalf("captured output = %s, want the exact integer 9007199254740993", encoded)
	}
	const rounded = `"large_id":9007199254740992`
	if strings.Contains(string(encoded), rounded) {
		t.Fatalf("captured output = %s, rounded through float64", encoded)
	}

	// The terminal packet re-decodes the structured value for schema
	// validation. exclusiveMinimum 9007199254740992 accepts the exact value
	// and rejects the float64-rounded 9007199254740992, so a float64 re-decode
	// marks a report the model got past communicate validation as invalid.
	finish := delegateFinishFromRun(delegateTerminalRunInputs{
		result:                  "report",
		communicated:            true,
		structuredResult:        captured,
		structuredResultPresent: true,
		descriptor: delegatestore.Descriptor{
			ResultSchema: json.RawMessage(`{"type":"object","properties":{"data":{"type":"object","properties":{"large_id":{"type":"integer","exclusiveMinimum":9007199254740992}}}},"required":["data"]}`),
		},
	})
	packet := finish.packet
	if packet == nil {
		t.Fatal("no terminal packet")
	}
	valid := packet.StructuredResultValid != nil && *packet.StructuredResultValid
	if !valid || packet.StructuredResultReason != "" {
		t.Fatalf("terminal packet marked the exact value invalid: valid=%v reason=%q result=%s", valid, packet.StructuredResultReason, packet.StructuredResult)
	}
	if !strings.Contains(string(packet.StructuredResult), `"large_id":9007199254740993`) {
		t.Fatalf("terminal structured result = %s, want the exact integer 9007199254740993", packet.StructuredResult)
	}
}
func TestCommunicateCapturesEmptyRawStructuredOutputForCustomSchema(t *testing.T) {
	t.Parallel()
	var captured any
	deps := &toolDeps{
		emit:               func(events.EventData) {},
		deliverCommunicate: func(events.CommunicateData) error { return nil },
		abort: func(context.Context) error {
			return nil
		},
		drainSteering: func() []steeringMessage {
			return nil
		},
		prependSteering: func([]steeringMessage) {},
		resultToolName: func() string {
			return "communicate"
		},
		setCommunicateTerminal: func(_ context.Context, _, _, _ string, raw any) bool {
			captured = raw
			return true
		},
	}
	reg := tool.NewRegistry()
	def := tool.DefCommunicateNamed("communicate")
	params := tool.CloneSchemaMap(def.Parameters)
	props := params["properties"].(map[string]any)
	props["output"] = map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{},
	}
	def.Parameters = params
	if err := reg.Register(tool.RegisteredTool{
		Definition: def,
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return nil, nil
		},
	}); err != nil {
		t.Fatalf("pre-register communicate: %v", err)
	}
	_ = registerCommunicateTool(reg, deps)
	rt := reg.Get("communicate")
	if rt == nil {
		t.Fatal("communicate not registered")
	}

	output := map[string]any{}
	args := map[string]any{
		"content": "report",
		"next":    tool.CommunicateNextSendAndEndTurn,
		"output":  output,
	}
	if _, err := rt.Exec(context.Background(), execenv.ExecutionEnvironment(nil), args); err != nil {
		t.Fatalf("exec: %v", err)
	}

	if !reflect.DeepEqual(captured, output) {
		got, _ := json.Marshal(captured)
		t.Fatalf("captured structured = %s, want empty raw output preserved", got)
	}
}

func TestCommunicate_SchemaRejectsMalformedOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	rawArgs, _ := json.Marshal(map[string]any{
		"content": "output.message must be a string",
		"next":    tool.CommunicateNextSendAndEndTurn,
		"output": map[string]any{
			"message": false,
		},
	})
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "communicate",
		Arguments: rawArgs,
		Type:      "function",
	})
	if !res.IsError {
		t.Fatalf("expected schema error, got success: %s", res.Output)
	}
	if !strings.Contains(res.Output, "schema validation failed") {
		t.Fatalf("expected schema validation error, got: %s", res.Output)
	}
}

func TestCommunicate_SchemaRejectsIntentInsideOutput(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	rawArgs, _ := json.Marshal(map[string]any{
		"content": "RESULT_LIST_DIR visible-item.txt",
		"next":    tool.CommunicateNextSendAndEndTurn,
		"output": map[string]any{
			"message":   "RESULT_LIST_DIR visible-item.txt",
			"data":      map[string]any{},
			"artifacts": []any{},
			"intent":    "final_result",
		},
	})
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "communicate",
		Arguments: rawArgs,
		Type:      "function",
	})
	if !res.IsError {
		t.Fatalf("expected schema error, got success: %s", res.Output)
	}
	if !strings.Contains(res.Output, "additionalProperties") || !strings.Contains(res.Output, "intent") {
		t.Fatalf("expected output.intent schema error, got: %s", res.Output)
	}
}

func TestCommunicate_SchemaRejectsTopLevelIntent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	rawArgs, _ := json.Marshal(map[string]any{
		"content": "RESULT_LIST_DIR visible-item.txt",
		"next":    tool.CommunicateNextSendAndEndTurn,
		"intent":  "final_result",
		"output": map[string]any{
			"message":   "",
			"data":      map[string]any{},
			"artifacts": []any{},
		},
	})
	res := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "c1",
		Name:      "communicate",
		Arguments: rawArgs,
		Type:      "function",
	})
	if !res.IsError {
		t.Fatalf("expected schema error, got success: %s", res.Output)
	}
	if !strings.Contains(res.Output, "additionalProperties") || !strings.Contains(res.Output, "intent") {
		t.Fatalf("expected top-level intent schema error, got: %s", res.Output)
	}
}

func TestCommunicate_ModelFacingSchemaOmitsIntent(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	var communicate *llm.ToolDefinition
	var readFile *llm.ToolDefinition
	defs := sess.ToolDefinitions()
	for i := range defs {
		switch defs[i].Name {
		case "communicate":
			communicate = &defs[i]
		case "read_file":
			readFile = &defs[i]
		}
	}
	if communicate == nil {
		t.Fatal("communicate tool not advertised")
	}
	props, _ := communicate.Parameters["properties"].(map[string]any)
	if _, ok := props["intent"]; ok {
		t.Fatalf("communicate should not advertise intent: %#v", props["intent"])
	}
	output, _ := props["output"].(map[string]any)
	outProps, _ := output["properties"].(map[string]any)
	if _, ok := outProps["intent"]; ok {
		t.Fatalf("communicate.output should not advertise intent: %#v", outProps["intent"])
	}
	if readFile == nil {
		t.Fatal("read_file tool not advertised")
	}
	readProps, _ := readFile.Parameters["properties"].(map[string]any)
	if _, ok := readProps["intent"]; !ok {
		t.Fatal("read_file should still advertise intent")
	}
}

func TestCommunicate_ModelFacingSchemaOmitsIntentForResultAlias(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		ResultToolName: "respond",
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	var respond *llm.ToolDefinition
	defs := sess.ToolDefinitions()
	for i := range defs {
		if defs[i].Name == "respond" {
			respond = &defs[i]
			break
		}
	}
	if respond == nil {
		t.Fatal("result alias not advertised")
	}
	props, _ := respond.Parameters["properties"].(map[string]any)
	if _, ok := props["intent"]; ok {
		t.Fatalf("result alias should not advertise intent: %#v", props["intent"])
	}
}

// issue627OutputArgs is the exact communicate argument shape recorded in
// session 034FxZS24JiHCpndeJz7Xr turn 91 (and retried identically at turns
// 93/95/97): output carries data and artifacts but no nested `message` key.
// The schema's output.required rejected it with the generic
// `argument "output" has the wrong type or value` — even though the call
// followed the documented envelope and the executor treats a missing
// output.message as an empty string.
const issue627OutputArgs = `{"next":"send_and_end_turn","content":"ADVERSARIAL TEST-QUALITY REVIEW — final report","output":{"artifacts":[],"data":{"command":"go test ./agent","must_fix":["inject testOnly.sandboxProber"]}}}`

// issue627ArgsMap is the same shape as a parsed argument map, for tests that
// call repair.ExplainSchemaError directly.
func issue627ArgsMap() map[string]any {
	return map[string]any{
		"next":    "send_and_end_turn",
		"content": "final report",
		"output": map[string]any{
			"artifacts": []any{},
			"data":      map[string]any{"command": "go test"},
		},
	}
}

// registerCommunicateForIssue627 registers the default communicate tool the
// way a real session does, returning the registry and the resolved tool.
func registerCommunicateForIssue627(t *testing.T) (*tool.Registry, *tool.RegisteredTool) {
	t.Helper()
	reg := tool.NewRegistry()
	if err := reg.Register(regTool(tool.DefCommunicate())); err != nil {
		t.Fatalf("register communicate: %v", err)
	}
	rt := reg.Get("communicate")
	return reg, rt
}

// TestPrepareToolCall_CommunicateOutputEnvelopeHealed is the red test for
// issue #627: an output object that follows the documented envelope but omits
// a nested default-envelope key (here `message`) must be healed before schema
// validation — the runtime treats those keys as optional with defaults, so
// the schema's required list must not strand a call whose visible text rides
// in the top-level message.
func TestPrepareToolCall_CommunicateOutputEnvelopeHealed(t *testing.T) {
	t.Parallel()
	_, rt := registerCommunicateForIssue627(t)

	call := llm.ToolCallData{ID: "issue627", Name: "communicate", Arguments: json.RawMessage(issue627OutputArgs)}
	res := toolexec.PrepareToolCall(call, rt, []string{"communicate"}, "communicate", "communicate", "")
	if res.PrevalErr != "" {
		t.Fatalf("documented-shape communicate call rejected (issue #627): %s", res.PrevalErr)
	}
	if len(res.Changes) != 0 {
		t.Fatalf("schema-valid partial output recorded spurious repairs: %+v", res.Changes)
	}
	var got map[string]any
	if err := json.Unmarshal(res.Call.Arguments, &got); err != nil {
		t.Fatalf("unmarshal args: %v", err)
	}
	out, ok := got["output"].(map[string]any)
	if !ok {
		t.Fatalf("args lost the output object: %v", got)
	}
	for _, key := range []string{"data", "artifacts"} {
		if _, ok := out[key]; !ok {
			t.Fatalf("output missing %q key: %v", key, out)
		}
	}
}

// TestPrepareToolCall_CommunicateOutputExampleShowsFullShape: when a
// communicate call still fails validation (a custom output schema that
// genuinely requires a key the model omitted), the model-facing error must
// state the actual violated constraint — which nested key is missing — and
// show the full accepted output shape, not the generic `wrong type or value`
// with an example that renders `output` as a bare `{}`.
func TestPrepareToolCall_CommunicateOutputExampleShowsFullShape(t *testing.T) {
	t.Parallel()
	reg := tool.NewRegistry()
	def := tool.DefCommunicateNamed("communicate")
	params := tool.CloneSchemaMap(def.Parameters)
	props := params["properties"].(map[string]any)
	outputSchema := props["output"].(map[string]any)
	outProps := outputSchema["properties"].(map[string]any)
	// `decision` is enum-constrained, so the fill must not invent a value for
	// it; the call must be rejected with the missing key named.
	outProps["decision"] = map[string]any{"type": "string", "enum": []string{"approved", "rejected"}}
	outputSchema["required"] = []string{"decision"}
	if err := reg.Register(regTool(llm.ToolDefinition{Name: "communicate", Description: "d", Parameters: params})); err != nil {
		t.Fatalf("register: %v", err)
	}
	rt := reg.Get("communicate")

	call := llm.ToolCallData{ID: "issue627-custom", Name: "communicate",
		Arguments: json.RawMessage(issue627OutputArgs)}
	res := toolexec.PrepareToolCall(call, rt, []string{"communicate"}, "communicate", "communicate", "")
	if res.PrevalErr == "" {
		t.Fatal("expected prevalidation failure for enum-constrained missing decision")
	}
	if !strings.Contains(res.PrevalErr, "output.decision") {
		t.Fatalf("error does not name the missing nested key output.decision: %s", res.PrevalErr)
	}
}

// TestPrepareToolCall_CustomOutputSchemaNotSilentlyFilled pins the fill's
// blast radius: only the default communicate envelope (whose missing keys the
// executor documents as empty defaults) may be zero-filled. A custom output
// schema — the shape a delegate's result_schema takes via
// WithCommunicateOutputSchema — that requires a key the model omitted must
// fail loudly, never be healed into validity with invented content.
func TestPrepareToolCall_CustomOutputSchemaNotSilentlyFilled(t *testing.T) {
	t.Parallel()
	reg := tool.NewRegistry()
	def := tool.DefCommunicateNamed("communicate")
	params := tool.CloneSchemaMap(def.Parameters)
	props := params["properties"].(map[string]any)
	props["output"] = map[string]any{
		"type":       "object",
		"properties": map[string]any{"summary": map[string]any{"type": "string"}},
		"required":   []string{"summary"},
	}
	if err := reg.Register(regTool(llm.ToolDefinition{Name: "communicate", Description: "d", Parameters: params})); err != nil {
		t.Fatalf("register: %v", err)
	}
	rt := reg.Get("communicate")

	call := llm.ToolCallData{ID: "issue627-custom-plain", Name: "communicate",
		Arguments: json.RawMessage(`{"next":"send_and_end_turn","content":"report","output":{"detail":"x"}}`)}
	res := toolexec.PrepareToolCall(call, rt, []string{"communicate"}, "communicate", "communicate", "")
	if res.PrevalErr == "" {
		t.Fatalf("custom output schema was silently healed (missing required summary): changes %+v", res.Changes)
	}
	if !strings.Contains(res.PrevalErr, "output.summary") {
		t.Fatalf("error does not name the missing custom key: %s", res.PrevalErr)
	}
}

// TestExplainSchemaError_CommunicateOutputNamesMissingNestedKey pins the
// model-facing message for the issue #627 failure shape: a present `output`
// object that omits a nested required property must be explained as exactly
// that — never as a wrong type or value on `output` itself. Use the
// default envelope with an explicit constraint, like a custom result schema.
func TestExplainSchemaError_CommunicateOutputNamesMissingNestedKey(t *testing.T) {
	t.Parallel()
	params := tool.DefCommunicateNamed("communicate").Parameters
	params["properties"].(map[string]any)["output"].(map[string]any)["required"] = []string{"message"}
	msg := repair.ExplainSchemaError("communicate", params, issue627ArgsMap(), "output", "required")
	if !strings.Contains(msg, "output.message") {
		t.Fatalf("message does not name the missing nested key: %q", msg)
	}
}

// TestExplainSchemaError_ExampleShowsNestedOutputShape pins the Example tail:
// for a schema whose required `output` property is itself an object with
// required keys, the example must show that nested shape rather than a bare
// `{}`. It also checks that rendering does not sort the caller's
// required list in place.
func TestExplainSchemaError_ExampleShowsNestedOutputShape(t *testing.T) {
	t.Parallel()
	params := tool.DefCommunicateNamed("communicate").Parameters
	outputSchema := params["properties"].(map[string]any)["output"].(map[string]any)
	required := []string{"message", "data", "artifacts"}
	params["required"] = []string{"output"}
	outputSchema["required"] = required
	before := strings.Join(required, ",")

	msg := repair.ExplainSchemaError("communicate", params, issue627ArgsMap(), "output", "required")
	var example struct{ Output map[string]any }
	start := strings.IndexByte(msg, '{')
	if start < 0 || json.NewDecoder(strings.NewReader(msg[start:])).Decode(&example) != nil {
		t.Fatalf("no JSON object in diagnostic: %q", msg)
	}
	for _, key := range []string{"message", "data", "artifacts"} {
		if _, ok := example.Output[key]; !ok {
			t.Errorf("nested output example is missing key %q: %+v", key, example.Output)
		}
	}
	if after := strings.Join(required, ","); after != before {
		t.Fatalf("schema's required list mutated by example rendering: %s -> %s", before, after)
	}
}

// TestPrepareToolCall_SameShapeNonResultToolNotFilled pins the identity half
// of the fill gate: a tool that is NOT the session's result tool is refused an
// output the result tool would have repaired, even when its schema is
// byte-identical to the default communicate envelope. The fill is a property
// of the result tool's documented contract, not of any schema that happens to
// share its shape (an MCP or plugin tool could plausibly look like this).
func TestPrepareToolCall_SameShapeNonResultToolNotFilled(t *testing.T) {
	t.Parallel()
	reg := tool.NewRegistry()
	// submit_report: envelope-shaped schema on a differently-named tool.
	if err := reg.Register(regTool(tool.DefCommunicateNamed("submit_report"))); err != nil {
		t.Fatalf("register: %v", err)
	}
	rt := reg.Get("submit_report")
	call := llm.ToolCallData{ID: "r2-identity", Name: "submit_report",
		Arguments: json.RawMessage(`{"next":"send_and_end_turn","content":"m","output":"{\"data\":{\"a\":1}}"}`)}

	if res := toolexec.PrepareToolCall(call, rt, []string{"submit_report"}, "submit_report", "submit_report", ""); res.PrevalErr != "" || len(res.Changes) == 0 {
		t.Fatalf("result tool's stringified output was not repaired: %+v", res)
	}
	// The session's result tool is communicate, not submit_report.
	res := toolexec.PrepareToolCall(call, rt, []string{"submit_report"}, "submit_report", "communicate", "")
	if res.PrevalErr == "" || len(res.Changes) != 0 || string(res.Call.Arguments) != string(call.Arguments) {
		t.Fatalf("non-result tool changed: %+v", res)
	}
}

// TestPrepareToolCall_SupersetEnvelopeNotFilled pins the exact-match half of
// the fill gate: a superset envelope (the WithAllowedDecisions shape:
// message/data/artifacts plus an enum-constrained decision) is not filled, so
// those calls keep failing loudly on the key the model was required to choose.
func TestPrepareToolCall_SupersetEnvelopeNotFilled(t *testing.T) {
	t.Parallel()
	def := tool.DefCommunicateNamed("communicate")
	params := tool.CloneSchemaMap(def.Parameters)
	props := params["properties"].(map[string]any)
	outputSchema := props["output"].(map[string]any)
	outProps := outputSchema["properties"].(map[string]any)
	outProps["decision"] = map[string]any{"type": "string", "enum": []string{"approved", "rejected"}}
	outputSchema["required"] = []string{"decision"}

	reg := tool.NewRegistry()
	if err := reg.Register(regTool(llm.ToolDefinition{Name: "communicate", Description: "d", Parameters: params})); err != nil {
		t.Fatalf("register: %v", err)
	}
	rt := reg.Get("communicate")
	if _, filled := toolexec.CommunicateEnvelopeFor(rt, "communicate"); filled {
		t.Fatal("superset envelope must not pass the envelope fill gate")
	}

	call := llm.ToolCallData{ID: "r2-superset", Name: "communicate",
		Arguments: json.RawMessage(`{"next":"send_and_end_turn","content":"m","output":{"data":{"a":1}}}`)}
	res := toolexec.PrepareToolCall(call, rt, []string{"communicate"}, "communicate", "communicate", "")
	if res.PrevalErr == "" {
		t.Fatalf("superset envelope was silently filled: changes %+v args %s", res.Changes, res.Call.Arguments)
	}
	if !strings.Contains(res.PrevalErr, "decision") {
		t.Fatalf("error does not name the enum-constrained key: %s", res.PrevalErr)
	}
}

// TestExplainSchemaError_NestedFieldExampleUsesContainerSchema pins the
// container-collision fix: when a nested object property (tasks[0].meta) is
// missing required keys, the Example must render that nested field's own
// shape — never a same-named top-level property's.
func TestExplainSchemaError_NestedFieldExampleUsesContainerSchema(t *testing.T) {
	t.Parallel()
	params := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"meta": map[string]any{"type": "object", "required": []string{"top_level_marker"}, "properties": map[string]any{"top_level_marker": map[string]any{"type": "string"}}},
			"tasks": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"meta": map[string]any{"type": "object", "required": []string{"nested_marker"}, "properties": map[string]any{"nested_marker": map[string]any{"type": "string"}}},
					},
					"required": []string{"meta"},
				},
			},
		},
		"required": []string{"tasks"},
	}
	args := map[string]any{"tasks": []any{map[string]any{"meta": map[string]any{}}}}
	msg := repair.ExplainSchemaError("probe_tool", params, args, "tasks/0/meta", "required")
	if strings.Contains(msg, "top_level_marker") {
		t.Fatalf("example rendered the top-level meta's shape for a nested field: %q", msg)
	}
	if !strings.Contains(msg, `"meta": {"nested_marker": "..."}`) {
		t.Fatalf("example does not show the nested field's own shape: %q", msg)
	}
}
func TestPrepareToolCall_HealsDefaultCommunicateEnvelopeIssue831(t *testing.T) {
	t.Parallel()
	_, rt := registerCommunicateForIssue627(t)

	outputString := `{"message":"output-only text","data":{"status":"ok"},"artifacts":["artifact:result"]}`
	// Exact output string from session 034HvTCI5LrwbM2ZZpBMqN, where the
	// provider encoded the object required at communicate.output as a string.
	observedDoubleEncoded := `{"data":{"baseline_tests":"go test ./agent/ -run 'SessionName|SessionNamer|Rename' -count=1 — ok","files":["agent/session_namer.go","agent/internal/contextmgr/context_manager.go (read-only, root-cause evidence)","cmd/evener-tui/ (terminal title feature)"],"worktree":"session-auto-namer"}}`

	for _, tc := range []struct {
		name              string
		arguments         string
		wantMessage       string
		wantOutputPresent bool
		wantOutputMsg     string
		wantChanges       bool
	}{
		{
			name:              "complete object",
			arguments:         `{"next":"send_and_end_turn","content":"top-level","output":{"message":"nested","data":{},"artifacts":[]}}`,
			wantMessage:       "top-level",
			wantOutputPresent: true,
			wantOutputMsg:     "nested",
		},
		{
			name:              "object omits optional defaults without repair",
			arguments:         `{"next":"send_and_end_turn","content":"top-level","output":{}}`,
			wantMessage:       "top-level",
			wantOutputPresent: true,
		},
		{
			name:        "absent output valid without repair",
			arguments:   `{"next":"send_and_end_turn","content":"top-level"}`,
			wantMessage: "top-level",
		},
		{
			name:              "null output",
			arguments:         `{"next":"send_and_end_turn","content":"top-level","output":null}`,
			wantMessage:       "top-level",
			wantOutputPresent: true,
			wantChanges:       true,
		},
		{
			name:              "output-only object text",
			arguments:         `{"next":"send_and_end_turn","output":{"message":"output-only text","data":{},"artifacts":[]}}`,
			wantMessage:       "output-only text",
			wantOutputPresent: true,
			wantOutputMsg:     "output-only text",
			wantChanges:       true,
		},
		{
			name:              "clean JSON object string",
			arguments:         `{"next":"send_and_end_turn","output":` + jsonQuote(outputString) + `}`,
			wantMessage:       "output-only text",
			wantOutputPresent: true,
			wantOutputMsg:     "output-only text",
			wantChanges:       true,
		},
		{
			name:              "observed double encoded shape",
			arguments:         `{"next":"send_and_end_turn","content":"top-level","output":` + jsonQuote(observedDoubleEncoded) + `}`,
			wantMessage:       "top-level",
			wantOutputPresent: true,
			wantChanges:       true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := toolexec.PrepareToolCall(llm.ToolCallData{ID: "issue831", Name: "communicate", Arguments: json.RawMessage(tc.arguments)}, rt, []string{"communicate"}, "communicate", "communicate", "")
			if res.PrevalErr != "" {
				t.Fatalf("toolexec.PrepareToolCall rejected default envelope: %s", res.PrevalErr)
			}
			if got := len(res.Changes) > 0; got != tc.wantChanges {
				t.Fatalf("has changes = %t, want %t: %+v", got, tc.wantChanges, res.Changes)
			}
			var got map[string]any
			if err := json.Unmarshal(res.Call.Arguments, &got); err != nil {
				t.Fatalf("unmarshal call: %v", err)
			}
			if got["content"] != tc.wantMessage {
				t.Fatalf("content = %#v, want %q", got["content"], tc.wantMessage)
			}
			rawOut, present := got["output"]
			if present != tc.wantOutputPresent {
				t.Fatalf("output present = %t, want %t (%#v)", present, tc.wantOutputPresent, rawOut)
			}
			if tc.wantOutputPresent {
				output, ok := rawOut.(map[string]any)
				if !ok {
					t.Fatalf("output = %#v, want object", rawOut)
				}
				if msg, _ := output["message"].(string); msg != tc.wantOutputMsg {
					t.Fatalf("output.message = %#v, want %q", output["message"], tc.wantOutputMsg)
				}
			}
		})
	}
}

func TestPrepareToolCall_RejectsInvalidDefaultCommunicateOutputStringsIssue831(t *testing.T) {
	t.Parallel()
	_, rt := registerCommunicateForIssue627(t)
	const depthBeyondLimit = 65
	tooDeep := strings.Repeat(`{"nested":`, depthBeyondLimit) + `{}` + strings.Repeat(`}`, depthBeyondLimit)

	for _, tc := range []struct {
		name          string
		output        string
		arguments     []byte
		wantSubstring string
	}{
		{name: "malformed", output: `{"message":`, wantSubstring: "passed as an object"},
		{name: "trailing", output: `{"message":"x","data":{},"artifacts":[]} trailing`, wantSubstring: "passed as an object"},
		{name: "scalar", output: `true`, wantSubstring: "passed as an object"},
		{name: "array", output: `[]`, wantSubstring: "passed as an object"},
		{name: "unknown nested field", output: `{"message":"x","data":{},"artifacts":[],"secret":"do not log"}`, wantSubstring: "passed as an object"},
		{name: "wrong nested type", output: `{"message":"x","data":[],"artifacts":[]}`, wantSubstring: "passed as an object"},
		{name: "oversized", output: strings.Repeat(" ", 2*1024*1024+1), wantSubstring: "tool arguments too large"},
		{name: "over depth", output: tooDeep, wantSubstring: "passed as an object"},
		{name: "invalid UTF-8", arguments: []byte("{\"next\":\"send_and_end_turn\",\"content\":\"top-level\",\"output\":\"{\xff}\"}"), wantSubstring: "not valid UTF-8"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			arguments := tc.arguments
			if arguments == nil {
				arguments = []byte(`{"next":"send_and_end_turn","content":"top-level","output":` + jsonQuote(tc.output) + `}`)
			}
			res := toolexec.PrepareToolCall(llm.ToolCallData{ID: "issue831-invalid", Name: "communicate", Arguments: arguments}, rt, []string{"communicate"}, "communicate", "communicate", "")
			if res.PrevalErr == "" {
				t.Fatalf("invalid output string was accepted: arguments %q changes %+v", arguments, res.Changes)
			}
			if !strings.Contains(res.PrevalErr, tc.wantSubstring) {
				t.Fatalf("error lacks %q guidance: %q", tc.wantSubstring, res.PrevalErr)
			}
			if len(res.Changes) != 0 {
				t.Fatalf("failed repair recorded changes %+v", res.Changes)
			}
		})
	}
}

func TestPrepareToolCall_PromotedCommunicateOutputGuidanceOnlyNamesOutputFailuresIssue831(t *testing.T) {
	t.Parallel()
	_, rt := registerCommunicateForIssue627(t)
	const outputGuidance = "the decoded object did not satisfy the communicate output schema"

	for _, tc := range []struct {
		name         string
		arguments    string
		wantGuidance bool
	}{
		{
			name:         "unrelated top-level schema failure",
			arguments:    `{"next":"not-a-valid-next","content":"top-level","output":"{\"message\":\"valid nested\",\"data\":{},\"artifacts\":[]}"}`,
			wantGuidance: false,
		},
		{
			name:         "output descendant schema failure",
			arguments:    `{"next":"send_and_end_turn","content":"top-level","output":"{\"message\":\"nested\",\"data\":[],\"artifacts\":[]}"}`,
			wantGuidance: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := toolexec.PrepareToolCall(llm.ToolCallData{ID: "issue831-guidance", Name: "communicate", Arguments: json.RawMessage(tc.arguments)}, rt, []string{"communicate"}, "communicate", "communicate", "")
			if res.PrevalErr == "" {
				t.Fatalf("invalid call was accepted: %s", tc.arguments)
			}
			if got := strings.Contains(res.PrevalErr, outputGuidance); got != tc.wantGuidance {
				t.Fatalf("output guidance = %t, want %t: %q", got, tc.wantGuidance, res.PrevalErr)
			}
		})
	}
}

func TestPrepareToolCall_DefaultCommunicateObjectStillRejectsInvalidNestedFieldsIssue831(t *testing.T) {
	t.Parallel()
	_, rt := registerCommunicateForIssue627(t)
	for _, arguments := range []string{
		`{"next":"send_and_end_turn","content":"top-level","output":{"message":"nested","data":{},"artifacts":[],"unexpected":true}}`,
		`{"next":"send_and_end_turn","content":"top-level","output":{"message":"nested","data":[],"artifacts":[]}}`,
	} {
		res := toolexec.PrepareToolCall(llm.ToolCallData{ID: "issue831-invalid-object", Name: "communicate", Arguments: json.RawMessage(arguments)}, rt, []string{"communicate"}, "communicate", "communicate", "")
		if res.PrevalErr == "" {
			t.Fatalf("invalid output object was accepted: %s", arguments)
		}
	}
}

func TestPrepareToolCall_SameKeysStricterCommunicateOutputSchemaIsNotHealedIssue831(t *testing.T) {
	t.Parallel()
	def := tool.DefCommunicateNamed("communicate")
	params := tool.CloneSchemaMap(def.Parameters)
	output := params["properties"].(map[string]any)["output"].(map[string]any)
	output["properties"].(map[string]any)["message"] = map[string]any{"type": "string", "enum": []string{"allowed"}}
	output["required"] = []string{"message"}

	reg := tool.NewRegistry()
	if err := reg.Register(regTool(llm.ToolDefinition{Name: "communicate", Description: def.Description, Parameters: params})); err != nil {
		t.Fatalf("register: %v", err)
	}
	rt := reg.Get("communicate")
	for _, arguments := range []string{
		`{"next":"send_and_end_turn","content":"top-level","output":null}`,
		`{"next":"send_and_end_turn","output":{"data":{},"artifacts":[]}}`,
		`{"next":"send_and_end_turn","output":"{\"message\":\"allowed\",\"data\":{},\"artifacts\":[]}"}`,
	} {
		res := toolexec.PrepareToolCall(llm.ToolCallData{ID: "issue831-strict", Name: "communicate", Arguments: json.RawMessage(arguments)}, rt, []string{"communicate"}, "communicate", "communicate", "")
		if res.PrevalErr == "" {
			t.Fatalf("same-keys stricter schema was healed: %s", arguments)
		}
		if len(res.Changes) != 0 {
			t.Fatalf("same-keys stricter schema recorded repairs: %+v", res.Changes)
		}
	}
}

func TestSession_DefaultCommunicateEnvelopeRepairsEmitBoundedTelemetryIssue831(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	sess.stateDir = t.TempDir()
	repairedCh := drainRepairedEvents(sess)

	res := sess.execTool(context.Background(), llm.ToolCallData{
		ID:        "issue831-telemetry",
		Name:      "communicate",
		Arguments: json.RawMessage(`{"next":"send_and_continue","output":"{\"message\":\"sensitive message\",\"data\":{},\"artifacts\":[]}"}`),
	}, "")
	if res.IsError {
		t.Fatalf("communicate: %s", res.FullOutput)
	}
	sess.Close()
	repaired := <-repairedCh
	if len(repaired) != 1 {
		t.Fatalf("repaired events = %+v, want one", repaired)
	}
	if repaired[0].ToolName != "communicate" || len(repaired[0].Changes) == 0 {
		t.Fatalf("repair event = %+v, want communicate changes", repaired[0])
	}
	for _, change := range repaired[0].Changes {
		if strings.Contains(change, "sensitive message") || !strings.Contains(change, "output") {
			t.Fatalf("telemetry leaked a value or lacks path: %q", change)
		}
	}
}

func TestSession_FailedCommunicateOutputPromotionDoesNotEmitUnappliedJSONRepairIssue831(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	sess.stateDir = t.TempDir()
	observed := make(chan struct {
		repaired []events.ToolCallRepairedData
		end      *events.ToolCallEndData
	}, 1)
	go func() {
		var got struct {
			repaired []events.ToolCallRepairedData
			end      *events.ToolCallEndData
		}
		for event := range sess.Events() {
			switch data := event.Data.(type) {
			case events.ToolCallRepairedData:
				if data.CallID == "issue831-unapplied" {
					got.repaired = append(got.repaired, data)
				}
			case events.ToolCallEndData:
				if data.CallID == "issue831-unapplied" {
					data := data
					got.end = &data
				}
			}
		}
		observed <- got
	}()

	// The broken outer escape is repairable, but the promoted nested output has
	// trailing text and must be rejected. No repaired bytes reach dispatch.
	arguments := json.RawMessage(`{"next":"send_and_end_turn","content":"\uX","output":"{\"message\":\"nested\",\"data\":{},\"artifacts\":[]} trailing"}`)
	res := sess.execTool(context.Background(), llm.ToolCallData{ID: "issue831-unapplied", Name: "communicate", Arguments: arguments}, "")
	if !res.IsError || !strings.Contains(res.FullOutput, "passed as an object") {
		t.Fatalf("result = %+v, want nested output promotion failure", res)
	}

	sess.Close()
	got := <-observed
	if len(got.repaired) != 0 {
		t.Fatalf("unapplied JSON repair emitted ToolCallRepaired: %+v", got.repaired)
	}
	if got.end == nil {
		t.Fatal("missing ToolCallEnd event")
	}
	if !got.end.PrevalOnly || got.end.Error != res.FullOutput {
		t.Fatalf("end = %+v, want prevalidation failure %q", got.end, res.FullOutput)
	}
	if got.end.ArgumentsJSON != string(arguments) {
		t.Fatalf("end arguments = %q, want original unapplied bytes %q", got.end.ArgumentsJSON, arguments)
	}
}

func TestPrepareToolCall_RepairsCommitArgumentsAndChangesAtomicallyIssue831(t *testing.T) {
	t.Parallel()
	def := issue831NumericRepairDefinition()
	reg := tool.NewRegistry()
	if err := reg.Register(regTool(def)); err != nil {
		t.Fatalf("register: %v", err)
	}
	raw := json.RawMessage(`{"s":"\uX","n":"NaN"}`)
	res := toolexec.PrepareToolCall(llm.ToolCallData{ID: "issue831-nan", Name: def.Name, Arguments: raw}, reg.Get(def.Name), []string{def.Name}, def.Name, "communicate", "")
	if res.PrevalErr == "" {
		t.Fatal("non-finite numeric repair was accepted")
	}
	if len(res.Changes) != 0 {
		t.Fatalf("uncommitted repair changes = %+v", res.Changes)
	}
	if string(res.Call.Arguments) != string(raw) {
		t.Fatalf("arguments = %q, want original raw bytes %q", res.Call.Arguments, raw)
	}
}

func TestSession_NonFiniteNumericRepairDoesNotEmitUnappliedChangesIssue831(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	sess.stateDir = t.TempDir()
	def := issue831NumericRepairDefinition()
	if err := sess.reg.Register(regTool(def)); err != nil {
		t.Fatalf("register: %v", err)
	}
	repairedCh := drainRepairedEvents(sess)

	res := sess.execTool(context.Background(), llm.ToolCallData{
		ID:        "issue831-nan-session",
		Name:      def.Name,
		Arguments: json.RawMessage(`{"s":"\uX","n":"NaN"}`),
	}, "")
	if !res.IsError || !res.PrevalOnly || !strings.Contains(res.FullOutput, `"n"`) {
		t.Fatalf("result = %+v, want prevalidation type failure for n", res)
	}

	sess.Close()
	if repaired := <-repairedCh; len(repaired) != 0 {
		t.Fatalf("unapplied non-finite repair emitted ToolCallRepaired: %+v", repaired)
	}
}

func TestPrepareToolCall_RejectsInvalidRawCommunicateArgumentsBeforeHealingIssue831(t *testing.T) {
	t.Parallel()
	_, rt := registerCommunicateForIssue627(t)
	for _, output := range []struct {
		name string
		tail string
	}{
		{name: "absent output", tail: `}`},
		{name: "null output", tail: `,"output":null}`},
	} {
		for _, tc := range []struct {
			name string
			args func(string) []byte
			want func([]byte) string
		}{
			{
				name: "over limit",
				args: func(tail string) []byte {
					base := `{"next":"send_and_end_turn","content":"top-level"` + tail
					return []byte(base + strings.Repeat(" ", tool.MaxToolArgumentBytes+1-len(base)))
				},
				want: func(args []byte) string {
					return fmt.Sprintf("tool arguments too large: %d bytes exceeds the %d byte limit", len(args), tool.MaxToolArgumentBytes)
				},
			},
			{
				name: "invalid UTF-8",
				args: func(tail string) []byte {
					args := append([]byte(`{"next":"send_and_end_turn","content":"`), 0xff)
					return append(args, []byte(`"`+tail)...)
				},
				want: func([]byte) string { return "invalid tool arguments JSON: input is not valid UTF-8" },
			},
		} {
			t.Run(output.name+"/"+tc.name, func(t *testing.T) {
				args := tc.args(output.tail)
				res := toolexec.PrepareToolCall(llm.ToolCallData{ID: "issue831-raw", Name: "communicate", Arguments: args}, rt, []string{"communicate"}, "communicate", "communicate", "")
				if res.PrevalErr != tc.want(args) {
					t.Fatalf("prevalidation error = %q, want %q", res.PrevalErr, tc.want(args))
				}
				if len(res.Changes) != 0 {
					t.Fatalf("invalid raw arguments recorded repairs: %+v", res.Changes)
				}
				if string(res.Call.Arguments) != string(args) {
					t.Fatalf("arguments = %q, want original bytes %q", res.Call.Arguments, args)
				}
			})
		}
	}
}

func TestPrepareToolCall_ValidRawCommunicateArgumentsAtLimitAndUTF8StillHealIssue831(t *testing.T) {
	t.Parallel()
	_, rt := registerCommunicateForIssue627(t)
	for _, output := range []struct {
		name        string
		tail        string
		wantChanges bool
	}{
		{name: "absent output", tail: `}`, wantChanges: false},
		{name: "null output", tail: `,"output":null}`, wantChanges: true},
	} {
		t.Run(output.name, func(t *testing.T) {
			base := `{"next":"send_and_end_turn","content":"top-level"` + output.tail
			for _, args := range [][]byte{
				[]byte(base + strings.Repeat(" ", tool.MaxToolArgumentBytes-len(base))),
				[]byte(`{"next":"send_and_end_turn","content":"✓"` + output.tail),
			} {
				res := toolexec.PrepareToolCall(llm.ToolCallData{ID: "issue831-raw-valid", Name: "communicate", Arguments: args}, rt, []string{"communicate"}, "communicate", "communicate", "")
				if res.PrevalErr != "" {
					t.Fatalf("valid arguments (%d bytes) rejected: %q", len(args), res.PrevalErr)
				}
				if got := len(res.Changes) > 0; got != output.wantChanges {
					t.Fatalf("has changes = %t, want %t (%d bytes): %+v", got, output.wantChanges, len(args), res.Changes)
				}
			}
		})
	}
}

func TestSession_InvalidRawCommunicateArgumentsDoNotHealOrEmitTelemetryIssue831(t *testing.T) {
	t.Parallel()
	for _, output := range []struct {
		name string
		tail string
	}{
		{name: "absent output", tail: `}`},
		{name: "null output", tail: `,"output":null}`},
	} {
		for _, tc := range []struct {
			name string
			args func(string) []byte
			want func([]byte) string
		}{
			{
				name: "over limit",
				args: func(tail string) []byte {
					base := `{"next":"send_and_end_turn","content":"top-level"` + tail
					return []byte(base + strings.Repeat(" ", tool.MaxToolArgumentBytes+1-len(base)))
				},
				want: func(args []byte) string {
					return fmt.Sprintf("tool arguments too large: %d bytes exceeds the %d byte limit", len(args), tool.MaxToolArgumentBytes)
				},
			},
			{
				name: "invalid UTF-8",
				args: func(tail string) []byte {
					args := append([]byte(`{"next":"send_and_end_turn","content":"`), 0xff)
					return append(args, []byte(`"`+tail)...)
				},
				want: func([]byte) string { return "invalid tool arguments JSON: input is not valid UTF-8" },
			},
		} {
			t.Run(output.name+"/"+tc.name, func(t *testing.T) {
				sess := newSession(t)
				sess.stateDir = t.TempDir()
				repairedCh := drainRepairedEvents(sess)
				args := tc.args(output.tail)
				res := sess.execTool(context.Background(), llm.ToolCallData{ID: "issue831-raw-session", Name: "communicate", Arguments: args}, "")
				if !res.IsError || !res.PrevalOnly || res.FullOutput != tc.want(args) {
					t.Fatalf("result = %+v, want bounded prevalidation error %q", res, tc.want(args))
				}
				if len(res.FullOutput) > 256 {
					t.Fatalf("error was not bounded: %d bytes", len(res.FullOutput))
				}

				sess.Close()
				if repaired := <-repairedCh; len(repaired) != 0 {
					t.Fatalf("invalid raw arguments emitted repairs: %+v", repaired)
				}
			})
		}
	}
}

func TestPrepareToolCall_RejectsLegacyCommunicateMessageBeforeRepairIssue831(t *testing.T) {
	t.Parallel()
	_, rt := registerCommunicateForIssue627(t)
	raw := json.RawMessage(`{"next":"send_and_end_turn","message":"actual reply","output":{"message":"structured summary","data":{},"artifacts":[]}}`)
	res := toolexec.PrepareToolCall(llm.ToolCallData{ID: "issue831-legacy-message", Name: "communicate", Arguments: raw}, rt, []string{"communicate"}, "communicate", "communicate", "")
	if res.PrevalErr == "" || !strings.Contains(res.PrevalErr, "uses content, not message") {
		t.Fatalf("PrevalErr = %q, want content-not-message rejection", res.PrevalErr)
	}
	if string(res.Call.Arguments) != string(raw) {
		t.Fatalf("rejected call arguments changed: %s", res.Call.Arguments)
	}
	// Omitting both top-level spellings still lets output.message supply content.
	raw = json.RawMessage(`{"next":"send_and_end_turn","output":{"message":"structured summary","data":{},"artifacts":[]}}`)
	res = toolexec.PrepareToolCall(llm.ToolCallData{ID: "issue831-output-message", Name: "communicate", Arguments: raw}, rt, []string{"communicate"}, "communicate", "communicate", "")
	if res.PrevalErr != "" {
		t.Fatalf("output.message fallback rejected: %q", res.PrevalErr)
	}
	if !strings.Contains(string(res.Call.Arguments), `"content":"structured summary"`) {
		t.Fatalf("output.message fallback did not fill content: %s", res.Call.Arguments)
	}
}

func TestPrepareToolCall_ResolvesContentAliasBeforeOutputMessageFallback(t *testing.T) {
	t.Parallel()
	_, rt := registerCommunicateForIssue627(t)
	raw := json.RawMessage(`{"next":"send_and_end_turn","contents":"actual reply","output":{"message":"structured summary","data":{},"artifacts":[]}}`)
	res := toolexec.PrepareToolCall(llm.ToolCallData{ID: "contents-alias", Name: "communicate", Arguments: raw}, rt, []string{"communicate"}, "communicate", "communicate", "")
	if res.PrevalErr != "" {
		t.Fatalf("PrevalErr = %q", res.PrevalErr)
	}
	if !strings.Contains(string(res.Call.Arguments), `"content":"actual reply"`) || strings.Contains(string(res.Call.Arguments), `"contents"`) {
		t.Fatalf("contents alias not resolved before output.message fallback: %s", res.Call.Arguments)
	}
	if !strings.Contains(string(res.Call.Arguments), `"output":{"artifacts":[],"data":{},"message":"structured summary"`) {
		t.Fatalf("output envelope changed: %s", res.Call.Arguments)
	}
	raw = json.RawMessage(`{"next":"send_and_end_turn","content":"explicit","contents":"other","output":{"message":"summary","data":{},"artifacts":[]}}`)
	res = toolexec.PrepareToolCall(llm.ToolCallData{ID: "content-wins", Name: "communicate", Arguments: raw}, rt, []string{"communicate"}, "communicate", "communicate", "")
	if res.PrevalErr != "" || !strings.Contains(string(res.Call.Arguments), `"content":"explicit"`) || strings.Contains(string(res.Call.Arguments), `"contents"`) {
		t.Fatalf("explicit content not authoritative: PrevalErr=%q args=%s", res.PrevalErr, res.Call.Arguments)
	}
}

func TestPrepareToolCall_WhitespaceOutputMessageDoesNotBecomeTopLevelMessageIssue831(t *testing.T) {
	t.Parallel()
	_, rt := registerCommunicateForIssue627(t)
	raw := json.RawMessage(`{"next":"send_and_end_turn","output":"{\"message\":\"   \",\"data\":{},\"artifacts\":[]}"}`)
	res := toolexec.PrepareToolCall(llm.ToolCallData{ID: "issue831-whitespace", Name: "communicate", Arguments: raw}, rt, []string{"communicate"}, "communicate", "communicate", "")
	if res.PrevalErr == "" || !strings.Contains(res.PrevalErr, `"content"`) {
		t.Fatalf("expected missing required content error without copying whitespace output.message: %+v", res)
	}
	if len(res.Changes) != 0 {
		t.Fatalf("rejected whitespace promotion emitted repair telemetry: %+v", res.Changes)
	}
}

func TestSession_InvalidWhitespaceOutputCallDoesNotEmitRepairIssue831(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	sess.stateDir = t.TempDir()
	repairedCh := drainRepairedEvents(sess)
	raw := json.RawMessage(`{"next":{"invalid":true},"output":"{\"message\":\"   \",\"data\":{},\"artifacts\":[]}"}`)
	res := sess.execTool(context.Background(), llm.ToolCallData{ID: "issue831-whitespace-session", Name: "communicate", Arguments: raw}, "")
	if !res.IsError || !res.PrevalOnly {
		t.Fatalf("result = %+v, want prevalidation failure", res)
	}
	sess.Close()
	if repaired := <-repairedCh; len(repaired) != 0 {
		t.Fatalf("uncommitted whitespace repair emitted telemetry: %+v", repaired)
	}
}

func issue831NumericRepairDefinition() llm.ToolDefinition {
	return llm.ToolDefinition{
		Name:        "issue831_numeric_repair",
		Description: "Accept a string and number to exercise argument repair.",
		Parameters: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"s": map[string]any{"type": "string"},
				"n": map[string]any{"type": "number"},
			},
			"required": []string{"s", "n"},
		},
	}
}

func jsonQuote(s string) string {
	return string(mustMarshalIssue831JSON(s))
}

func mustMarshalIssue831JSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
