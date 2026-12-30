package hub

import (
	"encoding/json"
	"testing"

	"primeradiant.com/evener/appwire"
)

func TestSubagentPreviewEmptyItemsAreAJSONList(t *testing.T) {
	resp := subagentPreviewFromThread(appwire.Thread{}, "local:empty", 0)
	raw, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var wire map[string]any
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	items, ok := wire["items"].([]any)
	if !ok || len(items) != 0 {
		t.Fatalf("items must be an empty JSON array, got %#v", wire["items"])
	}
	if wire["ref"] != "local:empty" || wire["truncated"] != false {
		t.Fatalf("invalid empty preview metadata: %#v", wire)
	}
}

func TestSubagentPreviewBoundsLatestDirectItems(t *testing.T) {
	resp := subagentPreviewFromThread(appwire.Thread{
		Evener: appwire.EvenerThread{Ref: "local:child-preview"},
		Turns: []appwire.Turn{
			{ID: "turn_1", Items: []appwire.ThreadItem{
				{Type: "agentMessage", Text: "older item"},
				{Type: "agentMessage", Text: "found three callers"},
			}},
			{ID: "turn_2", Items: []appwire.ThreadItem{
				{Type: "commandExecution", ToolName: "grep_files", Description: "search billing", Status: "completed"},
				{Type: "agentMessage", Text: "recommended fix"},
			}},
		},
	}, "local:child-preview", 3)

	if resp.Ref != "local:child-preview" {
		t.Fatalf("ref=%q", resp.Ref)
	}
	if !resp.Truncated {
		t.Fatal("expected truncated preview when older direct items are hidden")
	}
	if len(resp.Items) != 3 {
		t.Fatalf("items=%d, want 3: %+v", len(resp.Items), resp.Items)
	}
	texts := []string{resp.Items[0].Text, resp.Items[1].Description, resp.Items[2].Text}
	want := []string{"found three callers", "search billing", "recommended fix"}
	for i := range want {
		if texts[i] != want[i] {
			t.Fatalf("item %d=%q, want %q (items=%+v)", i, texts[i], want[i], resp.Items)
		}
	}
	if resp.Items[0].ID != "" || resp.Items[0].TurnID != "" || resp.Items[0].Raw != nil {
		t.Fatalf("preview leaked non-display identity/raw fields: %+v", resp.Items[0])
	}
}

func TestSubagentPreviewClampLimit(t *testing.T) {
	thread := appwire.Thread{Turns: []appwire.Turn{{ID: "turn_1", Items: []appwire.ThreadItem{
		{Type: "agentMessage", Text: "one"},
		{Type: "agentMessage", Text: "two"},
		{Type: "agentMessage", Text: "three"},
		{Type: "agentMessage", Text: "four"},
		{Type: "agentMessage", Text: "five"},
		{Type: "agentMessage", Text: "six"},
	}}}}
	if got := len(subagentPreviewFromThread(thread, "local:child", 0).Items); got != 3 {
		t.Fatalf("default limit items=%d, want 3", got)
	}
	if got := len(subagentPreviewFromThread(thread, "local:child", 99).Items); got != 5 {
		t.Fatalf("clamped max items=%d, want 5", got)
	}
	if got := len(subagentPreviewFromThread(thread, "local:child", -2).Items); got != 3 {
		t.Fatalf("negative limit should default to 3, got %d", got)
	}
}

func TestClampSubagentPreviewLimit(t *testing.T) {
	for _, tc := range []struct{ in, want int }{
		{-1, subagentPreviewDefaultLimit},
		{0, subagentPreviewDefaultLimit},
		{1, 1},
		{2, 2},
		{subagentPreviewMaxLimit, subagentPreviewMaxLimit},
		{subagentPreviewMaxLimit + 1, subagentPreviewMaxLimit},
	} {
		if got := clampSubagentPreviewLimit(tc.in); got != tc.want {
			t.Errorf("clampSubagentPreviewLimit(%d) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestSubagentPreviewFallsBackToTheThreadRefAndReportsTruncation(t *testing.T) {
	items := []appwire.ThreadItem{
		{Type: "message", Text: "one"}, {Type: "message", Text: "two"},
		{Type: "message", Text: "three"}, {Type: "message", Text: "four"},
	}
	got := subagentPreviewFromThread(appwire.Thread{Evener: appwire.EvenerThread{Ref: "fallback"}, Turns: []appwire.Turn{{Items: items}}}, "", 2)
	if !got.Truncated || got.Ref != "fallback" || len(got.Items) != 2 || got.Items[0].Text != "three" || got.Items[1].Text != "four" {
		t.Fatalf("preview of four items with limit 2 = %+v, want the latest two, truncated, with the thread ref", got)
	}

	got = subagentPreviewFromThread(appwire.Thread{Turns: []appwire.Turn{{Items: items[:1]}}}, "explicit", 5)
	if got.Truncated || got.Ref != "explicit" || len(got.Items) != 1 {
		t.Fatalf("preview of one item = %+v, want it untruncated under the explicit ref", got)
	}
}
