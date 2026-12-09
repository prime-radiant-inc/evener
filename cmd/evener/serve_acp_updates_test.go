package main

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	acp "github.com/coder/acp-go-sdk"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appoverlay"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

func TestACPUpdatesLiveAndColdOrder(t *testing.T) {
	const turnID = "turn_m1"
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: "external"})
	if err != nil {
		t.Fatal(err)
	}
	overlay := appoverlay.New(appoverlay.NewBudget(64 << 10))
	defer overlay.Close()
	overlay.Event(events.SessionEvent{Kind: events.EventExecutionStarted, Data: events.ExecutionStartedData{TurnID: turnID}})
	record := func(id string, row schema.Turn) error {
		if id != turnID || row.TurnID != turnID {
			t.Fatalf("wrong execution: %s %+v", id, row)
		}
		rec, err := writer.Record(row, transcript.RecordOptions{Door: transcript.DoorBuffered})
		if err == nil {
			overlay.Recorded(rec)
		}
		return err
	}
	if err := record(turnID, schema.Turn{Kind: schema.TurnUserInput, TurnKind: schema.TurnSpanExecution, Format: schema.TurnFormatIdentity, TurnID: turnID, Message: llm.User("inspect")}); err != nil {
		t.Fatal(err)
	}
	var settled []appwire.ThreadItem
	var announcements int
	p := newACPUpdates(turnID, func(ev events.SessionEvent) {
		if _, ok := ev.Data.(events.ToolCallStartData); ok {
			announcements++
		}
		for _, ch := range overlay.Event(ev) {
			if up, ok := ch.Params.(appwire.OverlayUpsertedParams); ok && up.Item.Kind == appwire.OverlayTool && up.Item.Item.Status != appwire.TurnStatusInProgress {
				settled = append(settled, up.Item.Item)
			}
		}
	}, record)
	apply := func(updates ...acp.SessionUpdate) {
		t.Helper()
		for _, u := range updates {
			if err := p.Apply(u); err != nil {
				t.Fatal(err)
			}
		}
	}
	private := acp.TextBlock("hidden")
	private.Text.Annotations = &acp.Annotations{Audience: []acp.Role{acp.RoleAssistant}}
	apply(acp.UpdateAgentMessageText("one"), acp.UpdateAgentThoughtText("reasoning"), acp.UpdateAgentMessage(private),
		acp.UpdateAgentMessage(acp.ImageBlock("AA==", "image/png")), acp.UpdateAgentMessageText(" two"))
	if got := overlay.Snapshot(); len(got) != 1 || got[0].Item.Text != "one two" || got[0].TurnID != turnID {
		t.Fatalf("stream: %+v", got)
	}
	apply(
		acp.StartToolCall("a", "first", acp.WithStartName("read")),
		acp.UpdateAgentMessageText("while running"),
		acp.StartToolCall("b", "second"),
		acp.UpdateToolCall("b", acp.WithUpdateStatus(acp.ToolCallStatusFailed), acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock("missing"))})),
		acp.UpdateToolCall("a", acp.WithUpdateStatus(acp.ToolCallStatusInProgress), acp.WithUpdateRawInput(map[string]string{"path": "a.go"}), acp.WithUpdateRawOutput("draft")),
		acp.UpdateToolCall("a", acp.WithUpdateRawOutput("working")),
		acp.UpdateToolCall("a", acp.WithUpdateStatus(acp.ToolCallStatusCompleted), acp.WithUpdateRawOutput("final")),
		acp.UpdateToolCall("unknown", acp.WithUpdateStatus(acp.ToolCallStatusCompleted)),
		acp.UpdateAgentMessageText("done"),
	)
	if announcements != 3 { // Two calls and the additional input observed for a.
		t.Fatalf("tool announcements: %d", announcements)
	}
	if len(settled) != 2 || settled[0].CallID != "b" || settled[0].Status != appwire.TurnStatusFailed || settled[1].CallID != "a" || settled[1].Status != appwire.TurnStatusCompleted || settled[1].ArgumentsJSON != `{"path":"a.go"}` || settled[1].Output != "final" {
		t.Fatalf("live results: %+v", settled)
	}
	if err := p.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := p.Flush(); err != nil {
		t.Fatal(err)
	}
	if got := overlay.Snapshot(); len(got) != 0 {
		t.Fatalf("ended overlay: %+v", got)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	reg := apptranscript.NewToolCallRegistry()
	proj, err := apptranscript.ItemTurnProjectionFromFile(path, 1<<20, func(row schema.Turn, id string, idx int) []appwire.ThreadItem {
		items, _ := apptranscript.ProjectTurnParts(id, idx, row, reg, nil, nil)
		return items
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(proj.Turns) != 1 || proj.Turns[0].ID != turnID {
		t.Fatalf("cold turns: %+v", proj.Turns)
	}
	items := proj.Turns[0].Items
	if len(items) != 6 || items[1].Text != "one two" || items[2].CallID != "a" || items[2].Status != appwire.TurnStatusCompleted || items[2].ArgumentsJSON != `{"path":"a.go"}` || items[2].Output != "final" || items[3].Text != "while running" || items[4].CallID != "b" || items[4].Status != appwire.TurnStatusFailed || items[4].Error != "missing" || items[5].Text != "done" {
		t.Fatalf("cold items: %+v", items)
	}
}

func TestACPUpdatesFlushIncomplete(t *testing.T) {
	var rows []schema.Turn
	p := newACPUpdates("turn", func(events.SessionEvent) {}, func(_ string, row schema.Turn) error { rows = append(rows, row); return nil })
	for _, u := range []acp.SessionUpdate{acp.StartToolCall("c", "working"), acp.UpdateAgentMessageText("half"), acp.UpdateAgentMessageText("way")} {
		if err := p.Apply(u); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Flush(); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Message.Content[0].ToolCall.ID != "c" || rows[1].Message.Text() != "halfway" {
		t.Fatalf("partial transcript: %+v", rows)
	}
}

func TestACPUpdatesBoundsAndStoreFailure(t *testing.T) {
	cause := errors.New("write failed")
	p := newACPUpdates("turn", func(events.SessionEvent) {}, func(string, schema.Turn) error { return cause })
	if err := p.Apply(acp.UpdateAgentMessageText("partial")); err != nil {
		t.Fatal(err)
	}
	if err := p.Apply(acp.UpdateAgentMessageText(strings.Repeat("a", 4<<20))); !errors.Is(err, cause) {
		t.Fatalf("segment write error: %v", err)
	}
	if err := p.Flush(); !errors.Is(err, cause) {
		t.Fatalf("flush error: %v", err)
	}
}

func TestACPUpdatesToolSnapshot(t *testing.T) {
	var rows []schema.Turn
	p := newACPUpdates("turn", func(events.SessionEvent) {}, func(_ string, row schema.Turn) error { rows = append(rows, row); return nil })
	start := acp.StartToolCall("x", "send", acp.WithStartName("communicate"), acp.WithStartRawInput(map[string]int{"draft": 1}))
	end := acp.UpdateToolCall("x", acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock("formatted"))}), acp.WithUpdateRawOutput(map[string]int{"count": 2}), acp.WithUpdateStatus(acp.ToolCallStatusCompleted))
	end.ToolCallUpdate.RawInput = acp.PatchNull[json.RawMessage]()
	for _, update := range []acp.SessionUpdate{start, end} {
		if err := p.Apply(update); err != nil {
			t.Fatal(err)
		}
	}
	if len(rows) != 2 {
		t.Fatalf("rows: %d", len(rows))
	}
	tool := rows[0].Message.Content[0].ToolCall
	if tool.ID != "x" || apptranscript.IsCommunicateTool(tool.Name, rows[0].ResultToolName) || string(tool.Arguments) != `{"draft":1}` {
		t.Fatalf("call: %+v", tool)
	}
	result := rows[1].Message.Content[0].ToolResult
	var state struct {
		ACP acp.ToolCall `json:"acp"`
	}
	if err := json.Unmarshal(result.ToolState, &state); err != nil || result.Content != "formatted" || state.ACP.Status != acp.ToolCallStatusCompleted {
		t.Fatalf("result: %+v, state: %+v, err: %v", result, state, err)
	}
	var output map[string]int
	if err := json.Unmarshal(state.ACP.RawOutput, &output); err != nil || output["count"] != 2 {
		t.Fatalf("raw output: %s, err: %v", state.ACP.RawOutput, err)
	}
}

func TestACPUpdatesMessageBoundaries(t *testing.T) {
	var rows []schema.Turn
	var ends []string
	p := newACPUpdates("turn", func(ev events.SessionEvent) {
		if end, ok := ev.Data.(events.AssistantTextEndData); ok {
			ends = append(ends, end.Text)
		}
	}, func(_ string, row schema.Turn) error { rows = append(rows, row); return nil })
	for i, fragment := range []string{"ab", "cd", "ef"} {
		u := acp.UpdateAgentMessageText(fragment)
		id := acp.MessageId("m1")
		if i == 2 {
			id = "m2"
		}
		u.AgentMessageChunk.MessageId = &id
		if err := p.Apply(u); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Flush(); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Message.Text() != "abcd" || rows[1].Message.Text() != "ef" || len(ends) != 2 || ends[0] != "abcd" || ends[1] != "ef" {
		t.Fatalf("message boundary: rows=%+v, ends=%v", rows, ends)
	}
}

func TestACPUpdatesToolLimits(t *testing.T) {
	count := 0
	p := newACPUpdates("turn", func(events.SessionEvent) {}, func(string, schema.Turn) error { count++; return nil })
	for n := range acpPendingCalls {
		if err := p.Apply(acp.StartToolCall(acp.ToolCallId(strconv.Itoa(n)), "read")); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Apply(acp.StartToolCall("overflow", "read")); !errors.Is(err, errACPItemLimit) {
		t.Fatalf("call bound: %v", err)
	}
	block := func(n int) acp.SessionUpdate {
		return acp.UpdateToolCall("0", acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock(strings.Repeat("x", n)))}))
	}
	if err := p.Apply(block(acpItemBytes)); err != nil {
		t.Fatal(err)
	}
	if err := p.Apply(block(acpItemBytes + 1)); err != nil {
		t.Fatalf("output bound: %v", err)
	}
	if err := p.Flush(); err != nil || count != acpPendingCalls {
		t.Fatalf("flush: %d calls, %v", count, err)
	}
}

func TestACPUpdatesLargeProse(t *testing.T) {
	var live, saved strings.Builder
	p := newACPUpdates("turn", func(e events.SessionEvent) {
		if d, ok := e.Data.(events.AssistantTextDeltaData); ok {
			if !utf8.ValidString(d.Delta) || len(d.Delta) > acpItemBytes {
				t.Fatal("invalid or oversized live segment")
			}
			live.WriteString(d.Delta)
		}
	}, func(_ string, row schema.Turn) error {
		text := row.Message.Text()
		if !utf8.ValidString(text) || len(text) > acpItemBytes {
			t.Fatal("invalid or oversized saved segment")
		}
		saved.WriteString(text)
		return nil
	})
	payload := strings.Repeat("界", acpItemBytes)
	for _, text := range []string{"a", payload, "after"} {
		if err := p.Apply(acp.UpdateAgentMessageText(text)); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Flush(); err != nil || live.String() != "a"+payload+"after" || saved.String() != live.String() {
		t.Fatalf("live/saved bytes %d/%d, err %v", live.Len(), saved.Len(), err)
	}
}

func TestACPUpdatesLargeToolResults(t *testing.T) {
	payload := strings.Repeat("界", acpItemBytes/3+2)
	for _, tc := range []struct {
		name string
		end  acp.SessionUpdate
	}{
		{"raw", acp.UpdateToolCall("x", acp.WithUpdateRawOutput(map[string]string{"body": payload}), acp.WithUpdateStatus(acp.ToolCallStatusCompleted))},
		{"rawString", acp.UpdateToolCall("x", acp.WithUpdateRawOutput(payload), acp.WithUpdateStatus(acp.ToolCallStatusCompleted))},
		{"text", acp.UpdateToolCall("x", acp.WithUpdateContent([]acp.ToolCallContent{acp.ToolContent(acp.TextBlock(payload))}), acp.WithUpdateStatus(acp.ToolCallStatusCompleted))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rows []schema.Turn
			p := newACPUpdates("turn", func(events.SessionEvent) {}, func(_ string, row schema.Turn) error { rows = append(rows, row); return nil })
			for _, u := range []acp.SessionUpdate{acp.StartToolCall("x", "read"), tc.end, acp.UpdateAgentMessageText("after")} {
				if err := p.Apply(u); err != nil {
					t.Fatal(err)
				}
			}
			if err := p.Flush(); err != nil || len(rows) != 3 || rows[2].Message.Text() != "after" {
				t.Fatalf("rows %d, err %v", len(rows), err)
			}
			result := rows[1].Message.Content[0].ToolResult
			output := result.Content.(string)
			if output == "" || len(output) > acpItemBytes || !utf8.ValidString(output) || strings.HasPrefix(payload, output) || len(result.ToolState) >= len(payload) {
				t.Fatalf("result lacks bounded, marked observation: output/state bytes %d/%d", len(output), len(result.ToolState))
			}
			if tc.name != "raw" && !strings.HasPrefix(output, payload[:6]) {
				t.Fatal("lost readable text preview")
			}
			var state struct {
				ACP struct {
					RawOutput        *json.RawMessage
					RawOutputOmitted bool
					Status           acp.ToolCallStatus
				}
			}
			if err := json.Unmarshal(result.ToolState, &state); err != nil || state.ACP.RawOutput != nil || state.ACP.RawOutputOmitted != (tc.name != "text") || state.ACP.Status != acp.ToolCallStatusCompleted {
				t.Fatalf("tool state: %s, err: %v", result.ToolState, err)
			}
		})
	}
}

func TestACPUpdatesSequentialCompletedCalls(t *testing.T) {
	var rows []schema.Turn
	p := newACPUpdates("turn", func(events.SessionEvent) {}, func(_ string, row schema.Turn) error { rows = append(rows, row); return nil })
	for n := range acpPendingCalls + 3 {
		id := acp.ToolCallId(strconv.Itoa(n))
		for _, u := range []acp.SessionUpdate{acp.StartToolCall(id, "read"), acp.UpdateToolCall(id, acp.WithUpdateStatus(acp.ToolCallStatusCompleted), acp.WithUpdateRawOutput(string(id)))} {
			if err := p.Apply(u); err != nil {
				t.Fatalf("call %d: %v", n, err)
			}
		}
		if len(rows) != 2*(n+1) || rows[2*n].Message.Content[0].ToolCall.ID != string(id) || rows[2*n+1].Message.Content[0].ToolResult.Content != string(id) {
			t.Fatalf("call %d: %d rows", n, len(rows))
		}
	}
	for _, u := range []acp.SessionUpdate{acp.StartToolCall("0", "duplicate"), acp.UpdateToolCall("0", acp.WithUpdateStatus(acp.ToolCallStatusFailed)), acp.UpdateAgentMessageText("after")} {
		if err := p.Apply(u); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Flush(); err != nil || len(rows) != 2*(acpPendingCalls+3)+1 || rows[len(rows)-1].Message.Text() != "after" {
		t.Fatalf("final rows %d, err %v", len(rows), err)
	}
}

func TestACPUpdatesBlockedCompletedCallsStayBounded(t *testing.T) {
	p := newACPUpdates("turn", func(events.SessionEvent) {}, func(string, schema.Turn) error { t.Fatal("row passed open call"); return nil })
	if err := p.Apply(acp.StartToolCall("open", "read")); err != nil {
		t.Fatal(err)
	}
	for n := range acpPendingCalls - 1 {
		id := acp.ToolCallId(strconv.Itoa(n))
		if err := p.Apply(acp.StartToolCall(id, "read", acp.WithStartStatus(acp.ToolCallStatusCompleted))); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Apply(acp.StartToolCall("overflow", "read")); !errors.Is(err, errACPItemLimit) {
		t.Fatalf("blocked calls: %v", err)
	}
}

func TestACPUpdatesBlockedProseBoundsToolStart(t *testing.T) {
	p := newACPUpdates("turn", func(events.SessionEvent) {}, func(string, schema.Turn) error { t.Fatal("row passed open call"); return nil })
	if err := p.Apply(acp.StartToolCall("open", "read")); err != nil {
		t.Fatal(err)
	}
	for i := range 3*acpPendingCalls - 1 {
		id := acp.MessageId(strconv.Itoa(i))
		u := acp.UpdateAgentMessageText("text")
		u.AgentMessageChunk.MessageId = &id
		if err := p.Apply(u); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Apply(acp.StartToolCall("overflow", "read")); !errors.Is(err, errACPItemLimit) {
		t.Fatalf("blocked rows: %v", err)
	}
}

func TestACPUpdatesReplaceLargeToolSnapshot(t *testing.T) {
	payload := strings.Repeat("界", acpItemBytes/3+1)
	start := acp.StartToolCall("x", payload, acp.WithStartName(payload), acp.WithStartRawInput(payload), acp.WithStartRawOutput(payload))
	var rows []schema.Turn
	p := newACPUpdates("turn", func(events.SessionEvent) {}, func(_ string, row schema.Turn) error { rows = append(rows, row); return nil })
	for _, u := range []acp.SessionUpdate{start, acp.UpdateToolCall("x", acp.WithUpdateRawOutput("replacement"), acp.WithUpdateStatus(acp.ToolCallStatusCompleted))} {
		if err := p.Apply(u); err != nil {
			t.Fatal(err)
		}
	}
	if len(rows) != 2 {
		t.Fatalf("rows: %d", len(rows))
	}
	tool := rows[0].Message.Content[0].ToolCall
	if len(tool.Name) > acpItemBytes || !utf8.ValidString(tool.Name) || !json.Valid(tool.Arguments) || len(tool.Arguments) >= len(payload) || len(start.ToolCall.RawInput) < len(payload) {
		t.Fatalf("observed name/input bytes %d/%d, source input %d", len(tool.Name), len(tool.Arguments), len(start.ToolCall.RawInput))
	}
	result := rows[1].Message.Content[0].ToolResult
	var state struct {
		ACP struct {
			RawOutput        string
			RawOutputOmitted bool
		}
	}
	if err := json.Unmarshal(result.ToolState, &state); err != nil || result.Content != "replacement" || result.Content != state.ACP.RawOutput || state.ACP.RawOutputOmitted {
		t.Fatal("replacement snapshot did not clear omission", err)
	}
}
