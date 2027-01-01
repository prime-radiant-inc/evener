package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/tool/repair"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

// widgetSchema is a custom tool schema with additionalProperties:false so a
// model call using the "path" alias (instead of the declared "file_path")
// fails schema validation and must go through repair before it can execute.
func widgetSchema() map[string]any {
	return map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"file_path": map[string]any{"type": "string"},
		},
		"required": []any{"file_path"},
	}
}

// drainRepairedEvents collects EventToolCallRepaired payloads from a session's
// event stream until it closes (i.e. after sess.Close()).
func drainRepairedEvents(sess *Session) <-chan []events.ToolCallRepairedData {
	out := make(chan []events.ToolCallRepairedData, 1)
	go func() {
		var repaired []events.ToolCallRepairedData
		for ev := range sess.Events() {
			if d, ok := ev.Data.(events.ToolCallRepairedData); ok {
				repaired = append(repaired, d)
			}
		}
		out <- repaired
	}()
	return out
}

// execWidgetCallForEvents registers a widget tool with params, runs call while
// draining the session's event stream, and returns the result and ToolCallStart
// payloads emitted before Close.
func execWidgetCallForEvents(t *testing.T, params map[string]any, call llm.ToolCallData) (tool.ExecResult, []events.ToolCallStartData) {
	t.Helper()
	s := newSession(t)
	s.stateDir = t.TempDir()
	s.registerTool("widget", "does a thing", params, func(ctx context.Context, args any) (any, error) {
		return "ok", nil
	})
	collect := drainEvents(s)
	res := s.execTool(context.Background(), call, "")
	s.Close()
	var starts []events.ToolCallStartData
	for _, ev := range collect() {
		if d, ok := ev.Data.(events.ToolCallStartData); ok {
			starts = append(starts, d)
		}
	}
	return res, starts
}

// TestExecTool_RepairableMalformedArgsPreserveOriginalInEvents proves that when
// toolexec.PrepareToolCall repairs malformed (but repairable) tool arguments, the live
// tool-call events carry the model's ORIGINAL argument bytes, not the repaired
// form -- so live display matches reload (SentArguments). The Description (intent)
// must also be empty for invalid-JSON originals, matching reload which skips
// intent extraction when RawArguments is set.
func TestExecTool_RepairableMalformedArgsPreserveOriginalInEvents(t *testing.T) {
	t.Parallel()
	const originalArgs = `{file_path: "/x", intent: "editing"}` // bare keys -- repairable
	res, starts := execWidgetCallForEvents(t, map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"file_path": map[string]any{"type": "string"},
			"intent":    map[string]any{"type": "string"},
		},
		"required": []any{"file_path"},
	}, llm.ToolCallData{
		ID:        "call_repairable",
		Name:      "widget",
		Arguments: json.RawMessage(originalArgs),
	})
	if res.IsError {
		t.Fatalf("execTool failed: %s", res.FullOutput)
	}
	if len(starts) != 1 {
		t.Fatalf("got %d ToolCallStart events, want 1", len(starts))
	}
	if starts[0].ArgumentsJSON != originalArgs {
		t.Fatalf("ArgumentsJSON = %q, want original %q (live must match reload SentArguments)", starts[0].ArgumentsJSON, originalArgs)
	}
	if starts[0].Description != "" {
		t.Fatalf("Description = %q, want empty for invalid-JSON-original call (reload skips intent when RawArguments is set)", starts[0].Description)
	}
}

// TestExecTool_InvalidJSONWithValidLeadingMemberHidesIntent is a regression
// guard for finding A direction 1: invalid JSON with a valid leading member (a
// missing comma after "intent"). Go's json.Unmarshal discards the map on any
// syntax error (no partial population), so live does NOT show intent today --
// which already agrees with reload (RawArguments is set, intent skipped). The
// json.Valid gate the fix adds preserves this: it skips the unmarshal of
// known-invalid bytes entirely, keeping the two paths semantically identical.
func TestExecTool_InvalidJSONWithValidLeadingMemberHidesIntent(t *testing.T) {
	// Missing comma between members: {"intent":"foo" "bar":"baz"}.
	// json.Unmarshal stores "intent" then errors at the missing separator.
	const originalArgs = `{"intent":"foo" "bar":"baz"}`
	_, starts := execWidgetCallForEvents(t, map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"intent": map[string]any{"type": "string"},
			"bar":    map[string]any{"type": "string"},
		},
		"required": []any{"intent"},
	}, llm.ToolCallData{
		ID:        "call_invalid_leading",
		Name:      "widget",
		Arguments: json.RawMessage(originalArgs),
	})
	// The call is correctly rejected (invalid JSON is not repairable), but
	// execTool still emits a ToolCallStart event before the PrevalErr dispatch.
	if len(starts) != 1 {
		t.Fatalf("got %d ToolCallStart events, want 1", len(starts))
	}
	// Reload keys intent off RawArguments != "" (set only when !json.Valid).
	// These bytes are not valid JSON, so RawArguments is set on the durable
	// record and reload shows NO intent. The live path must agree: a partial
	// unmarshal that happens to populate "intent" before the syntax error
	// must NOT surface it.
	if starts[0].Description != "" {
		t.Fatalf("Description = %q, want empty: invalid-JSON original must not show intent (reload shows none when RawArguments is set)", starts[0].Description)
	}
}

// TestExecTool_OversizedValidJSONSuppressesIntent proves finding 4: oversized
// VALID JSON is rejected by ValidateRawArguments (byte length), so the live path
// suppresses intent (Description=""). The reload side now applies the same
// size gate via tool.ValidateRawArguments in the projection (see
// TestProjectTurn_OversizedValidJSONSuppressesIntent) and in the markdown
// rendering (see TestRenderMarkdown_OversizedValidJSONSuppressesIntent), so
// both paths suppress intent consistently. This test pins the live safety
// suppression (no intent) that the fix preserves.
func TestExecTool_OversizedValidJSONSuppressesIntent(t *testing.T) {
	t.Parallel()
	// Valid JSON object but over the 2 MiB MaxToolArgumentBytes limit.
	large := strings.Repeat("x", 2*1024*1024+10)
	originalArgs := []byte(`{"intent":"a","bar":"` + large + `"}`)
	res, starts := execWidgetCallForEvents(t, map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"intent": map[string]any{"type": "string"},
			"bar":    map[string]any{"type": "string"},
		},
		"required": []any{"intent"},
	}, llm.ToolCallData{
		ID:        "call_oversized",
		Name:      "widget",
		Arguments: json.RawMessage(originalArgs),
	})
	// Oversized bytes are rejected pre-validation; execTool returns an error result.
	if !res.IsError {
		t.Fatalf("expected oversized args to be rejected, got success: %s", res.FullOutput)
	}
	if len(starts) != 1 {
		t.Fatalf("got %d ToolCallStart events, want 1", len(starts))
	}
	// Live suppresses intent for rejected bytes (RawArgumentsRejected). The
	// finding notes reload diverges (RawArguments == "" for oversized valid
	// JSON, so reload shows intent). This assertion pins the live suppression
	// the fix must preserve.
	if starts[0].Description != "" {
		t.Fatalf("Description = %q, want empty: RawArgumentsRejected must suppress intent", starts[0].Description)
	}
}

// TestExecTool_ValidNoncanonicalArgsCanonicalizeLikeTranscript proves finding B:
// VALID but noncanonical arguments (extra whitespace, HTML-sensitive chars in a
// string value) must render the same live as reload. The transcript persistence
// path compacts and HTML-escapes valid JSON (json.Marshal of json.RawMessage),
// so the live ArgumentsJSON must too -- emitting raw original bytes diverges.
func TestExecTool_ValidNoncanonicalArgsCanonicalizeLikeTranscript(t *testing.T) {
	t.Parallel()
	// Valid JSON with extra whitespace and HTML-sensitive chars: < > &.
	const originalArgs = `{  "intent" : "b<c & d" , "x" : 1  }`
	// The canonical form is compact + HTML-escaped. Hard-coded (not computed
	// via json.Marshal) so the test is independent of the same function the
	// production code uses — a no-op json.Marshal would not hide behind the
	// expected value matching itself.
	const wantCanonical = `{"intent":"b\u003cc \u0026 d","x":1}`
	if wantCanonical == originalArgs {
		t.Fatalf("fixture is already canonical; test cannot prove non-trivial canonicalization")
	}
	res, starts := execWidgetCallForEvents(t, map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"intent": map[string]any{"type": "string"},
			"x":      map[string]any{"type": "number"},
		},
		"required": []any{"intent"},
	}, llm.ToolCallData{
		ID:        "call_noncanonical",
		Name:      "widget",
		Arguments: json.RawMessage(originalArgs),
	})
	if res.IsError {
		t.Fatalf("execTool failed: %s", res.FullOutput)
	}
	if len(starts) != 1 {
		t.Fatalf("got %d ToolCallStart events, want 1", len(starts))
	}
	if starts[0].ArgumentsJSON != wantCanonical {
		t.Fatalf("ArgumentsJSON = %q\nwant canonical (matches reload transcript): %q", starts[0].ArgumentsJSON, wantCanonical)
	}
}

// aliasedWidgetRepairTurn runs one ProcessInput round whose fake model calls a
// custom widget with the aliased "path" argument and then communicates; it
// returns the repaired-event payloads emitted before Close.
func aliasedWidgetRepairTurn(t *testing.T, configure func(*Session), onCall func(any)) []events.ToolCallRepairedData {
	t.Helper()
	aliasedCall := llm.ToolCallData{ID: "call1", Name: "widget", Arguments: json.RawMessage(`{"path":"/x"}`)}
	comm := communicateCall("c1", "done")
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(aliasedCall) }, func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(comm) })
	sess := newSession(t, withAdapter(f))

	sess.registerTool("widget", "does a thing", widgetSchema(), func(ctx context.Context, args any) (any, error) {
		if onCall != nil {
			onCall(args)
		}
		return "done", nil
	})
	if configure != nil {
		configure(sess)
	}

	repairedCh := drainRepairedEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "call widget", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	return <-repairedCh
}

// TestSession_RepairsAliasedArgAndEmitsEvent drives a full ProcessInput round
// where the fake model calls a custom tool using an off-distribution alias
// ("path" instead of the declared "file_path"). execTool must heal the args
// before dispatch (so the executor sees "file_path", not "path") and must
// emit EventToolCallRepaired recording the change.
func TestSession_RepairsAliasedArgAndEmitsEvent(t *testing.T) {
	var gotArgs map[string]any
	repaired := aliasedWidgetRepairTurn(t, nil, func(args any) {
		gotArgs, _ = args.(map[string]any)
	})

	if gotArgs == nil {
		t.Fatal("tool executor never ran")
	}
	if gotArgs["file_path"] != "/x" {
		t.Fatalf("tool did not receive healed file_path: %v", gotArgs)
	}
	if _, ok := gotArgs["path"]; ok {
		t.Fatalf("unhealed 'path' key reached the tool: %v", gotArgs)
	}
	if len(repaired) == 0 || repaired[0].ToolName != "widget" {
		t.Fatalf("EventToolCallRepaired not emitted: %+v", repaired)
	}
	if len(repaired[0].Changes) == 0 {
		t.Fatalf("expected repair changes recorded: %+v", repaired[0])
	}
}

// TestSession_RepairedThenDeniedCallStillEmitsRepairedEvent covers the
// telemetry guard: EventToolCallRepaired must fire even when a PreToolUse hook
// denies the (already-healed) call, since repair happens before the hook
// block runs.
func TestSession_RepairedThenDeniedCallStillEmitsRepairedEvent(t *testing.T) {
	t.Parallel()
	var toolRan bool
	repaired := aliasedWidgetRepairTurn(t, func(sess *Session) {
		runner := hooks.NewRunner(nil, "")
		runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
			Matcher: "widget",
			Type:    "command",
			Command: `printf '%s' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"denied for test"}}'`,
			Timeout: 5,
		})
		sess.hookRunner = runner
	}, func(any) {
		toolRan = true
	})

	if toolRan {
		t.Fatal("denied tool call must not execute")
	}
	if len(repaired) == 0 || repaired[0].ToolName != "widget" {
		t.Fatalf("EventToolCallRepaired not emitted for repaired-then-denied call: %+v", repaired)
	}
}

// TestExecTool_RejectedCommunicateLiveVsReload drives a REAL ProcessInput session
// through a REJECTED communicate call (malformed args that RepairJSON cannot heal →
// PrevalOnly rejection) and pins BOTH sides of the contract:
//
//	(a) LIVE: execTool rejects the call before dispatch (PrevalErr), so the
//	    communicate Exec function never runs and the session emits NO
//	    EventCommunicate for the rejected call (live suppression). A second,
//	    valid communicate call in the same turn DOES emit EventCommunicate,
//	    proving the suppression is call-specific, not a blanket block.
//
//	(b) RELOAD: the persisted transcript, projected through ProjectTurn (the
//	    hub's reload/projection path), renders the rejected communicate as a
//	    commandExecution tool/error item — NOT an agentMessage — with the raw
//	    bytes surfaced in ArgumentsJSON per the IsError && PrevalOnly gate at
//	    apptranscript.go:670. This fails if the projection regresses to the old
//	    agentMessage behavior or the gate widens back to IsError alone.
//
// No fabricated live side, no mocks beyond the scripted in-process adapter, no
// synthetic ProjectTurn construction: the transcript is written by the real
// session and read back from disk.
func TestExecTool_RejectedCommunicateLiveVsReload(t *testing.T) {
	t.Parallel()
	// Trailing comma is unrepairable by RepairJSON (it deliberately does not fix
	// trailing commas), so toolexec.PrepareToolCall sets PrevalErr → execTool returns a
	// PrevalOnly error result without calling the communicate Exec function.
	const malformedArgs = `{"content":"hi","next":"send_and_end_turn",}`
	rejectedCall := llm.ToolCallData{
		ID:        "call_rej_comm",
		Name:      "communicate",
		Arguments: json.RawMessage(malformedArgs),
		Type:      "function",
	}
	// Sanity: confirm RepairJSON cannot heal these bytes, so the test exercises
	// a genuine PrevalOnly rejection (not a healed call).
	if repaired, changes := repair.RepairJSON([]byte(malformedArgs)); len(changes) != 0 || json.Valid(repaired) {
		t.Fatalf("test seed %q must be unrepairable (RepairJSON changes=%d valid=%v)", malformedArgs, len(changes), json.Valid(repaired))
	}

	// Step 0: the model emits the malformed communicate call (rejected).
	// Step 1: the model emits a valid communicate (end_turn=true) so the turn
	// ends cleanly and the live side emits exactly one EventCommunicate — for
	// the recovered call, NOT the rejected one.
	recoveredCall := communicateCall("call_ok_comm", "recovered")
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(rejectedCall) }, func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(recoveredCall) })
	sess := newSession(t, withAdapter(f), withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		StateDir:         t.TempDir(), // enables transcript persistence for reload
	}))

	collect := drainEvents(sess)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "call communicate", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()

	var commEvents []events.CommunicateData
	for _, ev := range collect() {
		if ev.Kind == events.EventCommunicate {
			if d, ok := ev.Data.(events.CommunicateData); ok {
				commEvents = append(commEvents, d)
			}
		}
	}

	// (a) LIVE: no EventCommunicate for the rejected call. The recovered call
	// (end_turn=true) DID deliver, so exactly one EventCommunicate is expected.
	for _, d := range commEvents {
		if d.CallID == "call_rej_comm" {
			t.Fatalf("live emitted EventCommunicate for rejected call (must be suppressed): %+v", d)
		}
	}
	if len(commEvents) != 1 {
		t.Fatalf("want exactly 1 EventCommunicate (for the recovered call), got %d: %+v", len(commEvents), commEvents)
	}
	if commEvents[0].CallID != "call_ok_comm" {
		t.Fatalf("EventCommunicate CallID = %q, want call_ok_comm (the recovered call)", commEvents[0].CallID)
	}

	// (b) RELOAD: read the persisted transcript from disk and project it through
	// ProjectTurn — the hub's reload/projection path. The rejected communicate
	// must render as a commandExecution tool/error item, NOT an agentMessage.
	transcriptPath := sess.TranscriptPath()
	if transcriptPath == "" {
		t.Fatal("session has no transcript path; StateDir was not set")
	}
	// The registry must be shared across all turns: the assistant turn seeds
	// CommRawArgs (the raw malformed bytes) and the tool-results turn reads
	// them to render the rejected communicate. A per-turn registry would lose
	// that cross-turn linkage.
	reg := apptranscript.NewToolCallRegistry()
	proj, err := apptranscript.ItemTurnProjectionFromFile(transcriptPath, 128<<20, func(turn schema.Turn, turnID string, turnIndex int) []appwire.ThreadItem {
		items, _ := apptranscript.ProjectTurnParts(turnID, turnIndex, turn, reg, nil, apptranscript.ToolResultOutputImages)
		return items
	})
	if err != nil {
		t.Fatalf("ItemTurnProjectionFromFile: %v", err)
	}
	turns := proj.Turns

	// Find the rejected communicate item across all projected turns. It must
	// be a commandExecution (tool/error), not an agentMessage.
	var rejItem *appwire.ThreadItem
	for i := range turns {
		for j := range turns[i].Items {
			item := &turns[i].Items[j]
			if item.CallID == "call_rej_comm" {
				rejItem = item
			}
		}
	}
	if rejItem == nil {
		t.Fatalf("rejected communicate (call_rej_comm) not found in projected turns; turns=%+v", turns)
	}
	if rejItem.Type != "commandExecution" {
		t.Fatalf("rejected communicate Type = %q, want commandExecution (not agentMessage) — the IsError && PrevalOnly gate must render it as a tool/error item", rejItem.Type)
	}
	if rejItem.Status != appwire.TurnStatusFailed {
		t.Errorf("rejected communicate Status = %q, want %q", rejItem.Status, appwire.TurnStatusFailed)
	}
	if !rejItem.PrevalOnly {
		t.Error("rejected communicate PrevalOnly = false, want true (the gate is IsError && PrevalOnly)")
	}
	// The raw malformed bytes must surface in ArgumentsJSON — that is the
	// "raw bytes surfaced per the IsError && PrevalOnly gate" contract.
	if rejItem.ArgumentsJSON != malformedArgs {
		t.Errorf("rejected communicate ArgumentsJSON = %q, want raw malformed bytes %q", rejItem.ArgumentsJSON, malformedArgs)
	}
	if rejItem.ToolName != "communicate" {
		t.Errorf("rejected communicate ToolName = %q, want communicate", rejItem.ToolName)
	}
	// F5 (Low): rejected communicate items must carry a rejection diagnostic
	// in Error and a CompletedAt stamp, matching ordinary tool-result items.
	if rejItem.Error == "" {
		t.Error("rejected communicate Error = empty, want a non-empty rejection diagnostic")
	}
	if rejItem.CompletedAt == nil {
		t.Error("rejected communicate CompletedAt = nil, want a non-nil timestamp stamp")
	}

	// The recovered (healed) communicate must render as an agentMessage — the
	// same message live delivered — proving the gate distinguishes rejected
	// from healed, not a blanket tool-error render. A healed communicate
	// renders as agentMessage (not commandExecution), so it carries Text, not
	// CallID — match on the delivered message text instead.
	var recoveredAgentMsg bool
	for i := range turns {
		for j := range turns[i].Items {
			item := &turns[i].Items[j]
			if item.Type == "agentMessage" && item.Text == "recovered" {
				recoveredAgentMsg = true
			}
		}
	}
	if !recoveredAgentMsg {
		t.Errorf("recovered communicate did not render as agentMessage{Text: %q}; the healed call should deliver the same message live delivered", "recovered")
	}
}

// A Chat Completions tool call may execute a repaired form of its arguments
// while the model's original argument bytes must still be what the next
// request replays. Here the model sends valid, non-canonical JSON whose offset
// is a string, so the schema rejects it and toolexec.PrepareToolCall coerces the offset
// for local execution. The replay must not adopt that execution
// representation.

// argumentReplayDial is pxDial without the discarded event stream: a session
// event channel has exactly one consumer, so this test hands it to the
// repaired-call collector instead.
func argumentReplayDial(t *testing.T, instance, ref string, instances map[string]registry.Provider, opts ...sessionOpt) (*Session, <-chan []events.ToolCallRepairedData) {
	t.Helper()
	stateDir := t.TempDir()
	client := registryClientAt(t, stateDir, instances, []string{instance})
	profile := withTestSessionNamer(client, resolveClientProfile(t, client, ref))
	sess := newSession(t, append([]sessionOpt{withClient(client), withProfile(profile), withStateDir(stateDir)}, opts...)...)
	return sess, drainRepairedEvents(sess)
}

func TestChatWarmToolLoopReplaysOriginalArgumentsAfterRepair(t *testing.T) {
	t.Parallel()

	const firstLine = "replay guard first line"
	const secondLine = "replay guard second line"
	work := t.TempDir()
	file := filepath.Join(work, "argument_replay.txt")
	pxMust(t, os.WriteFile(file, []byte(firstLine+"\n"+secondLine+"\n"), 0o644))

	// The model's own argument bytes: valid JSON, spaced so canonical encoding
	// differs, with the path JSON-escaped and offset sent as a string.
	quotedPath, err := json.Marshal(file)
	pxMust(t, err)
	originalArgs := fmt.Sprintf(`{ "file_path" : %s, "offset" : "0" }`, quotedPath)

	readCall, err := json.Marshal(map[string]any{
		"role": "assistant",
		"tool_calls": []any{map[string]any{
			"index": 0,
			"id":    "call_1",
			"type":  "function",
			"function": map[string]any{
				"name":      "read_file",
				"arguments": originalArgs,
			},
		}},
	})
	pxMust(t, err)

	w := pxServe(t, func(n int, rw http.ResponseWriter) {
		if n == 1 {
			pxSSE(rw, pxChatFrame, "resp_1", readCall)
			return
		}
		pxSSE(rw, pxChatFrame, fmt.Sprintf("resp_%d", n), pxDone(n, true))
	})
	instances := map[string]registry.Provider{"tooldial": {
		Base: "openai-compatible", APIKey: "test", DefaultModel: "dial-model", InheritModels: new(false),
		Transport: registry.Transport{BaseURL: w.url},
		Models:    map[string]registry.Model{"dial-model": {}},
	}}
	sess, repairedCh := argumentReplayDial(t, "tooldial", "tooldial/dial-model", instances, withDir(work))

	pxTurn(t, sess, "read the guard file")

	bodies := w.reqs(t, 2) // a retry must not be able to mask a rejected call
	repaired := closeAndDrainRepairedEvents(sess, repairedCh)
	replay := pxDecode(t, bodies[1])

	// One pass over the warm request recovers the executed result and the
	// replayed call.
	var toolOutput, replayedArgs string
	var sawToolResult, sawReplayedCall bool
	for _, raw := range replay.Messages {
		var msg struct {
			Role       string `json:"role"`
			ToolCallID string `json:"tool_call_id"`
			Content    string `json:"content"`
			ToolCalls  []struct {
				ID       string `json:"id"`
				Function struct {
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		}
		if err := json.Unmarshal(raw, &msg); err != nil {
			continue
		}
		if msg.Role == "tool" && msg.ToolCallID == "call_1" {
			toolOutput, sawToolResult = msg.Content, true
		}
		for _, call := range msg.ToolCalls {
			if call.ID == "call_1" {
				replayedArgs, sawReplayedCall = call.Function.Arguments, true
			}
		}
	}

	// (a) The repaired call really executed: the tool result carries the file.
	if !sawToolResult {
		t.Fatalf("request 2 has no tool result for call_1:\n%s", bodies[1])
	}
	if !strings.Contains(toolOutput, firstLine) || !strings.Contains(toolOutput, secondLine) {
		t.Fatalf("tool result for call_1 = %q, want the file contents", toolOutput)
	}

	// (b) The invalid input is diagnosed: a coerce_type repair on offset.
	wantChange := string(repair.ChangeCoerceType) + ":offset:"
	var sawRepair bool
	for _, event := range repaired {
		if event.ToolName != "read_file" || event.CallID != "call_1" {
			continue
		}
		for _, change := range event.Changes {
			if strings.HasPrefix(change, wantChange) {
				sawRepair = true
			}
		}
	}
	if !sawRepair {
		t.Fatalf("no %q repair for call_1, got %+v", wantChange, repaired)
	}

	// (c) The exact model bytes replay on the assistant tool call.
	if !sawReplayedCall {
		t.Fatalf("request 2 has no assistant tool call with id call_1:\n%s", bodies[1])
	}
	if replayedArgs != originalArgs {
		t.Fatalf("replayed arguments = %q, want the model's original bytes %q", replayedArgs, originalArgs)
	}
}
