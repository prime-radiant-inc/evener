package appsource

import (
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
)

// A delegate launch result names its child session with the remote hub's own
// "local:<child>" ref. Every carrier that can deliver that item to a
// controller client has to move the handle into the controller namespace, or a
// client watches (and opens) the wrong session and the delegate card falls
// back to "Status unavailable".
func TestRemoteHubTranslatesDelegateResultRefOnEveryItemCarrier(t *testing.T) {
	output := `{"delegate_id":"dlg_1","status":"running","transcript_ref":"local:child"}`
	item := appwire.ThreadItem{
		ID:       "delegate_item",
		Type:     "commandExecution",
		ToolName: "delegate",
		Output:   output,
	}
	source := NewRemoteHubSource("host", nil, nil)

	t.Run("TranslateItem", func(t *testing.T) {
		if got := delegateResultRef(t, source.TranslateItem(item).Output); got != "host:child" {
			t.Fatalf("transcript_ref = %q, want host:child", got)
		}
	})

	t.Run("thread/started", func(t *testing.T) {
		params, err := json.Marshal(appwire.ThreadStartedParams{
			ThreadID: "t1",
			Ref:      "local:t1",
			Thread: appwire.Thread{
				ID:     "t1",
				Source: "local",
				Evener: appwire.EvenerThread{Ref: "local:t1"},
				Turns:  []appwire.Turn{{ID: "turn-1", Status: appwire.TurnStatusCompleted, Items: []appwire.ThreadItem{item}}},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		translated, _, ok := source.translateNotification(appwire.Notification{
			Method: appwire.NotifyThreadStarted, Params: params,
		}, nil)
		if !ok {
			t.Fatal("translateNotification dropped thread/started")
		}
		started := decodeNotificationParams[appwire.ThreadStartedParams](t, translated)
		if got := delegateResultRef(t, started.Thread.Turns[0].Items[0].Output); got != "host:child" {
			t.Fatalf("transcript_ref = %q, want host:child", got)
		}
	})

	t.Run("history/updated", func(t *testing.T) {
		params, err := json.Marshal(appwire.HistoryUpdatedParams{
			ThreadID: "t1",
			Items:    []appwire.ThreadItem{item},
		})
		if err != nil {
			t.Fatal(err)
		}
		translated, _, ok := source.translateNotification(appwire.Notification{
			Method: appwire.NotifyHistoryUpdated, Params: params,
		}, nil)
		if !ok {
			t.Fatal("translateNotification dropped history/updated")
		}
		updated := decodeNotificationParams[appwire.HistoryUpdatedParams](t, translated)
		if got := delegateResultRef(t, updated.Items[0].Output); got != "host:child" {
			t.Fatalf("transcript_ref = %q, want host:child", got)
		}
	})

	t.Run("overlay/upserted", func(t *testing.T) {
		params, err := json.Marshal(appwire.OverlayUpsertedParams{
			ThreadID: "t1",
			Ref:      "local:t1",
			Item:     appwire.OverlayItem{Key: "tool:call_1", Kind: appwire.OverlayTool, Item: item},
		})
		if err != nil {
			t.Fatal(err)
		}
		translated, _, ok := source.translateNotification(appwire.Notification{
			Method: appwire.NotifyOverlayUpserted, Params: params,
		}, nil)
		if !ok {
			t.Fatal("translateNotification dropped overlay/upserted")
		}
		upserted := decodeNotificationParams[appwire.OverlayUpsertedParams](t, translated)
		if got := delegateResultRef(t, upserted.Item.Item.Output); got != "host:child" {
			t.Fatalf("transcript_ref = %q, want host:child", got)
		}
	})

	t.Run("thread/turns/list", func(t *testing.T) {
		response := &appwire.ThreadTurnsListResponse{
			Data: []appwire.Turn{{ID: "turn-1", Status: appwire.TurnStatusCompleted, Items: []appwire.ThreadItem{item}}},
		}
		if err := source.translateOutWithForwarded(response, forwardedThreadCapabilitiesForTests()); err != nil {
			t.Fatalf("translateOut: %v", err)
		}
		if got := delegateResultRef(t, response.Data[0].Items[0].Output); got != "host:child" {
			t.Fatalf("transcript_ref = %q, want host:child", got)
		}
	})

	t.Run("thread/turns/items/list", func(t *testing.T) {
		response := &appwire.ThreadTurnItemsListResponse{Data: []appwire.ThreadItem{item}}
		if err := source.translateOutWithForwarded(response, forwardedThreadCapabilitiesForTests()); err != nil {
			t.Fatalf("translateOut: %v", err)
		}
		if got := delegateResultRef(t, response.Data[0].Output); got != "host:child" {
			t.Fatalf("transcript_ref = %q, want host:child", got)
		}
	})
}

// A delegate_send output is the delegate's own reply printed ahead of a
// bracketed footer (formatDelegateSend). When that reply is itself a JSON
// report with a delegate_id and a local: transcript_ref, it is still the
// delegate's text, not hub metadata: the controller must deliver it
// byte-for-byte. Only the item's structured raw state carries the hub routing
// handle.
func TestRemoteHubPreservesDelegateSendReplyText(t *testing.T) {
	source := NewRemoteHubSource("host", nil, nil)
	report := `{"delegate_id":"dlg_reported","transcript_ref":"local:reported_child","summary":"ok"}`
	output := report + "\n[delegate_id dlg_child · sent]"
	raw, err := json.Marshal(map[string]any{
		"delegate_id":    "dlg_child",
		"action":         "sent",
		"transcript_ref": "local:child",
		"output":         report,
	})
	if err != nil {
		t.Fatal(err)
	}
	item := appwire.ThreadItem{
		ID:       "send_item",
		Type:     "commandExecution",
		ToolName: "delegate_send",
		Output:   output,
		Raw:      raw,
	}

	assertPreservedReplyAndTranslatedState(t, source.TranslateItem(item), output, report)

	t.Run("history/updated", func(t *testing.T) {
		params, err := json.Marshal(appwire.HistoryUpdatedParams{ThreadID: "t1", Items: []appwire.ThreadItem{item}})
		if err != nil {
			t.Fatal(err)
		}
		translated, _, ok := source.translateNotification(appwire.Notification{
			Method: appwire.NotifyHistoryUpdated, Params: params,
		}, nil)
		if !ok {
			t.Fatal("translateNotification dropped history/updated")
		}
		updated := decodeNotificationParams[appwire.HistoryUpdatedParams](t, translated)
		assertPreservedReplyAndTranslatedState(t, updated.Items[0], output, report)
	})
}

// Older hubs formatted a job_send_message reply as the delegate's text ahead of
// a "[message to <target> · <action>]" footer (formatSendMessageDelegate in
// b3c95bd2bc:agent/session_tools_jobs.go). Saved sessions still carry those
// outputs, so a reply that parses as a delegate-shaped report must stay
// byte-for-byte; only a complete JSON receipt is hub metadata.
func TestRemoteHubPreservesLegacySendReplyText(t *testing.T) {
	source := NewRemoteHubSource("host", nil, nil)
	report := `{"delegate_id":"dlg_reported","transcript_ref":"local:reported_child","summary":"ok"}`
	raw, err := json.Marshal(map[string]any{
		"delegate_id":    "dlg_child",
		"action":         "resumed",
		"transcript_ref": "local:child",
		"output":         report,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("reply ahead of footer", func(t *testing.T) {
		output := report + "\n[message to dlg_child · resumed]"
		item := appwire.ThreadItem{ID: "legacy_send_item", Type: "commandExecution", ToolName: "job_send_message", Output: output, Raw: raw}
		assertPreservedReplyAndTranslatedState(t, source.TranslateItem(item), output, report)
	})

	t.Run("complete receipt", func(t *testing.T) {
		output := `{"job_id":"job_new","type":"delegate","status":"running","action":"resumed","transcript_ref":"local:child"}`
		item := appwire.ThreadItem{ID: "legacy_send_receipt", Type: "commandExecution", ToolName: "job_send_message", Output: output}
		translated := source.TranslateItem(item)
		if got := delegateResultRef(t, translated.Output); got != "host:child" {
			t.Fatalf("output transcript_ref = %q, want host:child", got)
		}
	})
}

// assertPreservedReplyAndTranslatedState checks that a tool item's output is
// the reply byte-for-byte while its structured raw state qualified the routing
// ref and kept the reply field intact.
func assertPreservedReplyAndTranslatedState(t *testing.T, translated appwire.ThreadItem, wantOutput, reply string) {
	t.Helper()
	if translated.Output != wantOutput {
		t.Fatalf("send output = %q, want the reply byte-for-byte %q", translated.Output, wantOutput)
	}
	if got := delegateResultRef(t, string(translated.Raw)); got != "host:child" {
		t.Fatalf("raw transcript_ref = %q, want host:child", got)
	}
	var state struct {
		Output string `json:"output"`
	}
	if err := json.Unmarshal(translated.Raw, &state); err != nil {
		t.Fatalf("decode raw state: %v", err)
	}
	if state.Output != reply {
		t.Fatalf("raw output field = %q, want the reply byte-for-byte %q", state.Output, reply)
	}
}

// The launch card reads its child handle from the item output, but the
// delegate_send and job_status-on-a-delegate rows read the same handle from
// the item's raw state to open the child transcript. That state needs the same
// translation, on the typed item and on a notification that carries the item
// as undecoded JSON.
func TestRemoteHubTranslatesDelegateStateRefForSendAndStatus(t *testing.T) {
	source := NewRemoteHubSource("host", nil, nil)
	items := []appwire.ThreadItem{
		{
			ID:       "send_item",
			Type:     "commandExecution",
			ToolName: "delegate_send",
			Output:   `{"delegate_id":"dlg_1","action":"sent","transcript_ref":"local:child"}`,
			Raw:      json.RawMessage(`{"delegate_id":"dlg_1","action":"sent","transcript_ref":"local:child"}`),
		},
		{
			ID:       "message_item",
			Type:     "commandExecution",
			ToolName: "job_send_message",
			Output:   `{"delegate_id":"dlg_1","action":"queued","transcript_ref":"local:child"}`,
			Raw:      json.RawMessage(`{"delegate_id":"dlg_1","action":"queued","transcript_ref":"local:child"}`),
		},
		{
			ID:       "status_item",
			Type:     "commandExecution",
			ToolName: "job_status",
			Output:   `{"id":"dlg_1","type":"delegate","status":"running","transcript_ref":"local:child"}`,
			Raw:      json.RawMessage(`{"id":"dlg_1","type":"delegate","status":"running","transcript_ref":"local:child"}`),
		},
	}

	for _, item := range items {
		t.Run("TranslateItem/"+item.ToolName, func(t *testing.T) {
			translated := source.TranslateItem(item)
			// A send's output is the delegate's reply text, translated only in
			// its raw state; launch and status receipts are hub-authored JSON.
			if item.ToolName != delegateSendToolName {
				if got := delegateResultRef(t, translated.Output); got != "host:child" {
					t.Fatalf("output transcript_ref = %q, want host:child", got)
				}
			}
			if got := delegateResultRef(t, string(translated.Raw)); got != "host:child" {
				t.Fatalf("raw transcript_ref = %q, want host:child", got)
			}
		})
	}

	t.Run("history/updated", func(t *testing.T) {
		params, err := json.Marshal(appwire.HistoryUpdatedParams{ThreadID: "t1", Items: items[2:3]})
		if err != nil {
			t.Fatal(err)
		}
		translated, _, ok := source.translateNotification(appwire.Notification{
			Method: appwire.NotifyHistoryUpdated, Params: params,
		}, nil)
		if !ok {
			t.Fatal("translateNotification dropped history/updated")
		}
		updated := decodeNotificationParams[appwire.HistoryUpdatedParams](t, translated)
		if got := delegateResultRef(t, string(updated.Items[0].Raw)); got != "host:child" {
			t.Fatalf("transcript_ref = %q, want host:child", got)
		}
	})

	t.Run("overlay/upserted", func(t *testing.T) {
		params, err := json.Marshal(appwire.OverlayUpsertedParams{
			ThreadID: "t1",
			Ref:      "local:t1",
			Item:     appwire.OverlayItem{Key: "tool:call_1", Kind: appwire.OverlayTool, Item: items[2]},
		})
		if err != nil {
			t.Fatal(err)
		}
		translated, _, ok := source.translateNotification(appwire.Notification{
			Method: appwire.NotifyOverlayUpserted, Params: params,
		}, nil)
		if !ok {
			t.Fatal("translateNotification dropped overlay/upserted")
		}
		upserted := decodeNotificationParams[appwire.OverlayUpsertedParams](t, translated)
		if got := delegateResultRef(t, string(upserted.Item.Item.Raw)); got != "host:child" {
			t.Fatalf("transcript_ref = %q, want host:child", got)
		}
	})
}

// The tool runtime can append plain text after a result object (a breaker
// nudge, a truncation footer). The child handle inside the object is still the
// one the card needs, and the appended text must survive the translation.
func TestRemoteHubTranslatesDelegateResultBeforeAppendedText(t *testing.T) {
	source := NewRemoteHubSource("host", nil, nil)
	for _, suffix := range []string{
		"\n\nA tool call failed three times in a row. Reconsider the approach.",
		"\n\n[Tool output was truncated.]",
	} {
		item := appwire.ThreadItem{
			ID:       "delegate_item",
			Type:     "commandExecution",
			ToolName: "delegate",
			Output:   `{"delegate_id":"dlg_1","status":"running","transcript_ref":"local:child"}` + suffix,
		}
		translated := source.TranslateItem(item).Output
		if !strings.HasSuffix(translated, suffix) {
			t.Fatalf("appended text lost from %q", translated)
		}
		if got := delegateResultRef(t, strings.TrimSuffix(translated, suffix)); got != "host:child" {
			t.Fatalf("transcript_ref = %q, want host:child", got)
		}
	}
}

// An ordinary tool output can carry a key named transcript_ref; only the
// delegate tool's own launch result is hub-authored and translated. A
// non-delegate item whose output happens to use the same key must survive
// byte-for-byte.
func TestRemoteHubLeavesNonDelegateToolOutputUntouched(t *testing.T) {
	output := `{"delegate_id":"dlg_1","transcript_ref":"local:child"}`
	source := NewRemoteHubSource("host", nil, nil)
	item := appwire.ThreadItem{ID: "shell_item", Type: "commandExecution", ToolName: "shell", Output: output}
	translated := source.TranslateItem(item)
	if translated.Output != output {
		t.Fatalf("shell output = %q, want %q", translated.Output, output)
	}
	raw := `{"delegate_id":"dlg_1","transcript_ref":"local:child"}`
	item.Raw = json.RawMessage(raw)
	if got := string(source.TranslateItem(item).Raw); got != raw {
		t.Fatalf("shell raw = %q, want %q", got, raw)
	}
}
