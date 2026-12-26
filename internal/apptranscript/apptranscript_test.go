package apptranscript

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/llm"
)

func TestMemoryContextProjection(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "memory.transcript.jsonl")
	w, err := transcript.NewWriter(path, transcript.Header{SessionID: "memory-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	msg := llm.UserMachinery("opaque-memory-display-78")
	if _, err := w.Record(schema.Turn{Kind: schema.TurnMemoryContext, Message: msg}, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	w, entries, err := transcript.OpenWriterForSession(path, "memory-fixture")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Turn.Message.Role != llm.RoleUser || !entries[0].Turn.Message.Content[0].Machinery {
		t.Fatalf("restored=%+v", entries)
	}
	items, _ := ProjectTurnParts("memory-turn", 0, entries[0].Turn, NewToolCallRegistry(), nil, nil)
	if len(items) != 1 {
		t.Fatalf("items=%+v", items)
	}
	item := items[0]
	if item.Type != "systemMessage" || item.ID != "item_memory_context_0" || item.TurnID != "memory-turn" || item.Text != msg.Text() || item.Status != appwire.TurnStatusCompleted {
		t.Fatalf("item=%+v", item)
	}
}

// TestProjectTurnToolOnlyAssistantTurnHasNoAgentMessage pins the reload half of
// the live projector's lazy agent-message materialization (kata yjyn): a round
// that answered with tool calls alone -- empty text part included -- must
// re-project to tool items only, so a reloaded transcript carries the same items
// the live envelope did.
func TestProjectTurnToolOnlyAssistantTurnHasNoAgentMessage(t *testing.T) {
	items, _ := ProjectTurnParts("turn_1", 1, schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: ""},
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
				ID:        "call_read",
				Name:      "read_file",
				Arguments: []byte(`{"path":"README.md"}`),
			}},
		}},
	}, NewToolCallRegistry(), nil, nil)

	if len(items) != 1 || items[0].Type != "commandExecution" {
		t.Fatalf("items=%+v, want only the tool call", items)
	}
}

func TestProjectTurnMapsToolCallsAndResults(t *testing.T) {
	toolNames := NewToolCallRegistry()
	start, _ := ProjectTurnParts("turn_1", 1, schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{
				ID:        "call_read",
				Name:      "read_file",
				Arguments: []byte(`{"path":"README.md","intent":"inspect docs"}`),
			},
		}}},
	}, toolNames, nil, nil)

	if len(start) != 1 || start[0].Type != "commandExecution" || start[0].Description != "inspect docs" {
		t.Fatalf("tool start=%+v", start)
	}
	done, _ := ProjectTurnParts("turn_2", 2, schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_read",
				Content:    "ok",
				ToolState:  json.RawMessage(`{"job_id":"job_1"}`),
			},
		}}},
	}, toolNames, nil, nil)

	if len(done) != 1 || done[0].ToolName != "read_file" || done[0].Output != "ok" {
		t.Fatalf("tool result=%+v", done)
	}
	if string(done[0].Raw) != `{"job_id":"job_1"}` {
		t.Fatalf("tool result Raw = %s, want tool_state", done[0].Raw)
	}
}

// TestProjectTurnStampsFailedStatusOnErroredToolResult (Go follow-up: the
// projector/transcript hardcoded Status:"completed" on every settled item
// regardless of IsError, so clients had to infer error state by checking
// Error's presence instead of trusting Status). Reload must stamp
// TurnStatusFailed when the persisted tool result carries IsError, matching
// the live path.
func TestProjectTurnStampsFailedStatusOnErroredToolResult(t *testing.T) {
	toolNames := NewToolCallRegistry()
	done, _ := ProjectTurnParts("turn_2", 2, schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_fail",
				Name:       "shell",
				Content:    "boom",
				IsError:    true,
			},
		}}},
	}, toolNames, nil, nil)

	if len(done) != 1 {
		t.Fatalf("items=%+v, want 1", done)
	}
	if done[0].Status != appwire.TurnStatusFailed {
		t.Fatalf("errored tool result Status=%q, want %q", done[0].Status, appwire.TurnStatusFailed)
	}
	if done[0].Error != "boom" {
		t.Fatalf("errored tool result Error=%q, want %q", done[0].Error, "boom")
	}
}

// TestProjectTurnKeepsCompletedStatusOnSuccessfulToolResult pins the
// non-error branch alongside the failed-status test above so both sides of
// the status decision are exercised.
func TestProjectTurnKeepsCompletedStatusOnSuccessfulToolResult(t *testing.T) {
	toolNames := NewToolCallRegistry()
	done, _ := ProjectTurnParts("turn_2", 2, schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_ok",
				Name:       "shell",
				Content:    "ok",
			},
		}}},
	}, toolNames, nil, nil)

	if len(done) != 1 {
		t.Fatalf("items=%+v, want 1", done)
	}
	if done[0].Status != appwire.TurnStatusCompleted {
		t.Fatalf("successful tool result Status=%q, want %q", done[0].Status, appwire.TurnStatusCompleted)
	}
}

// TestProjectTurnCarriesPrevalOnlyOnReload (kata hgm1) pins the reload path
// alongside the live one (TestAppEventProjectorToolCallEndCarriesPrevalOnly,
// internal/appprojector): a persisted tool result whose IsError came from a
// pre-dispatch rejection must still say so after a page reload.
func TestProjectTurnCarriesPrevalOnlyOnReload(t *testing.T) {
	toolNames := NewToolCallRegistry()
	done, _ := ProjectTurnParts("turn_2", 2, schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_bad",
				Name:       "ask_user",
				Content:    "missing required field: header",
				IsError:    true,
				PrevalOnly: true,
			},
		}}},
	}, toolNames, nil, nil)

	if len(done) != 1 {
		t.Fatalf("items=%+v, want 1", done)
	}
	if !done[0].PrevalOnly {
		t.Fatal("expected PrevalOnly to survive reload")
	}
}

// TestProjectTurnOmitsPrevalOnlyOnRealFailureReload pins the other direction:
// a real execution failure's persisted result carries no PrevalOnly, and
// reload must not default it true.
func TestProjectTurnOmitsPrevalOnlyOnRealFailureReload(t *testing.T) {
	toolNames := NewToolCallRegistry()
	done, _ := ProjectTurnParts("turn_2", 2, schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_fail",
				Name:       "shell",
				Content:    "boom",
				IsError:    true,
			},
		}}},
	}, toolNames, nil, nil)

	if len(done) != 1 {
		t.Fatalf("items=%+v, want 1", done)
	}
	if done[0].PrevalOnly {
		t.Fatal("a real execution failure must not carry PrevalOnly after reload")
	}
}

// TestProjectTurnMapsToolResultExitCode (wire-honesty spec Part A): reload
// promotes a shell tool's exit code from the persisted ToolState the same way
// the live projector does.
func TestProjectTurnMapsToolResultExitCode(t *testing.T) {
	toolNames := NewToolCallRegistry()
	done, _ := ProjectTurnParts("turn_2", 2, schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_shell",
				Name:       "shell",
				Content:    "ok",
				ToolState:  json.RawMessage(`{"type":"shell","status":"completed","exit_code":1}`),
			},
		}}},
	}, toolNames, nil, nil)

	if len(done) != 1 || done[0].ExitCode == nil || *done[0].ExitCode != 1 {
		t.Fatalf("tool result ExitCode=%v, want *1", done[0].ExitCode)
	}
}

// TestProjectTurnMapsToolResultZeroExitCode (wire-honesty spec Part A, review
// Minor) pins the boundary that makes the pointer field honest on reload too:
// a successful shell run's persisted ToolState literally contains
// "exit_code":0, which must produce a non-nil *int64 pointing at 0 —
// distinguishable from the "no exit_code in ToolState at all" case
// (TestProjectTurnOmitsExitCodeForNonShellToolState below), which leaves it
// nil. Go's json only touches the pointer when the key is present, so this
// already holds by construction; pinned here so it can never silently
// regress.
func TestProjectTurnMapsToolResultZeroExitCode(t *testing.T) {
	toolNames := NewToolCallRegistry()
	done, _ := ProjectTurnParts("turn_2", 2, schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_shell_zero",
				Name:       "shell",
				Content:    "ok",
				ToolState:  json.RawMessage(`{"type":"shell","status":"completed","exit_code":0}`),
			},
		}}},
	}, toolNames, nil, nil)

	if len(done) != 1 || done[0].ExitCode == nil {
		t.Fatalf("tool result ExitCode=nil, want a non-nil pointer to 0 (present-and-zero, not absent)")
	}
	if *done[0].ExitCode != 0 {
		t.Fatalf("tool result ExitCode=%v, want *0", *done[0].ExitCode)
	}
}

// TestProjectTurnOmitsExitCodeForNonShellToolState (wire-honesty spec Part A):
// a non-shell tool's ToolState carries no exit_code, so reload must leave
// ExitCode nil rather than fabricating zero.
func TestProjectTurnOmitsExitCodeForNonShellToolState(t *testing.T) {
	toolNames := NewToolCallRegistry()
	done, _ := ProjectTurnParts("turn_2", 2, schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_read",
				Name:       "read_file",
				Content:    "ok",
				ToolState:  json.RawMessage(`{"job_id":"job_1"}`),
			},
		}}},
	}, toolNames, nil, nil)

	if len(done) != 1 || done[0].ExitCode != nil {
		t.Fatalf("tool result ExitCode=%v, want nil for a non-shell ToolState", done[0].ExitCode)
	}
}

func TestProjectTurnProjectsToolResultOutputImages(t *testing.T) {
	png := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	turn := schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID:     "call_img",
				Name:           "screenshot",
				Content:        "captured image",
				ImageData:      png,
				ImageMediaType: "image/png",
			},
		}}},
	}

	items, _ := ProjectTurnParts("turn_1", 1, turn, NewToolCallRegistry(), nil, func(result *llm.ToolResultData) []appwire.OutputImage {
		if result == nil || len(result.ImageData) == 0 {
			return nil
		}
		return []appwire.OutputImage{{
			Source:    "tool-result",
			Name:      result.Name,
			MediaType: result.ImageMediaType,
			Size:      int64(len(result.ImageData)),
			SHA:       "sha-img",
			URL:       "/s/01IMG/images/sha-img",
		}}
	})
	if len(items) != 1 || items[0].Type != "commandExecution" {
		t.Fatalf("items=%+v", items)
	}
	if len(items[0].OutputImages) != 1 || items[0].OutputImages[0].SHA != "sha-img" || items[0].OutputImages[0].URL != "/s/01IMG/images/sha-img" {
		t.Fatalf("OutputImages=%+v", items[0].OutputImages)
	}
}

func TestProjectTurnPreservesDelegateToolStateForColdReconciliation(t *testing.T) {
	turn := schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_delegate",
				Name:       "delegate",
				Content:    `{"job_id":"job_A","delegate_id":"dlg_A","status":"running","task":"inspect billing","transcript_ref":"local:child"}`,
				ToolState:  json.RawMessage(`{"job_id":"job_A","delegate_id":"dlg_A","status":"running","task":"inspect billing","transcript_ref":"local:child"}`),
			},
		}}},
	}

	items, _ := ProjectTurnParts("turn_1", 1, turn, &ToolCallRegistry{Names: map[string]string{"call_delegate": "delegate"}}, nil, nil)
	if len(items) != 1 || items[0].Type != "commandExecution" || items[0].CallID != "call_delegate" {
		t.Fatalf("items=%+v", items)
	}
	if !strings.Contains(string(items[0].Raw), `"delegate_id":"dlg_A"`) || !strings.Contains(string(items[0].Raw), `"transcript_ref":"local:child"`) {
		t.Fatalf("delegate raw = %s", items[0].Raw)
	}
}

func TestProjectTurnProjectsWebSearchCall(t *testing.T) {
	items, _ := ProjectTurnParts("turn_1", 1, schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Content: []llm.ContentPart{
			{Kind: llm.ContentWebSearch, WebSearch: &llm.WebSearchData{
				Query: "go context cancellation",
				Raw:   json.RawMessage(`{"type":"web_search_call","status":"completed"}`),
			}},
		}},
	}, NewToolCallRegistry(), nil, nil)
	if len(items) != 1 {
		t.Fatalf("expected 1 web_search item, got %+v", items)
	}
	got := items[0]
	if got.Type != "commandExecution" || got.ToolName != "web_search" {
		t.Fatalf("web_search item=%+v", got)
	}
	if !strings.Contains(got.ArgumentsJSON, "go context cancellation") {
		t.Fatalf("args missing query: %s", got.ArgumentsJSON)
	}
	if got.Status != appwire.TurnStatusCompleted {
		t.Fatalf("status=%q", got.Status)
	}
}

func TestProjectTurnProjectsWebSearchResultsFromRaw(t *testing.T) {
	anthropic, _ := ProjectTurnParts("turn_1", 1, schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Content: []llm.ContentPart{
			{Kind: llm.ContentWebSearch, WebSearch: &llm.WebSearchData{Raw: json.RawMessage(
				`{"type":"web_search_tool_result","content":[{"type":"web_search_result","url":"https://go.dev/blog/err","title":"Error Handling"},{"type":"web_search_result","url":"https://go.dev/ctx","title":"Context"}]}`)}},
		}},
	}, NewToolCallRegistry(), nil, nil)
	if len(anthropic) != 1 || anthropic[0].Output == "" {
		t.Fatalf("anthropic web_search results=%+v", anthropic)
	}
	for _, want := range []string{"Error Handling", "https://go.dev/blog/err", "Context"} {
		if !strings.Contains(anthropic[0].Output, want) {
			t.Fatalf("output missing %q: %q", want, anthropic[0].Output)
		}
	}

	gemini, _ := ProjectTurnParts("turn_1", 1, schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Content: []llm.ContentPart{
			{Kind: llm.ContentWebSearch, WebSearch: &llm.WebSearchData{Raw: json.RawMessage(
				`{"webSearchQueries":["golang generics"],"groundingChunks":[{"web":{"uri":"https://go.dev/generics","title":"Generics"}}]}`)}},
		}},
	}, NewToolCallRegistry(), nil, nil)
	if len(gemini) != 1 {
		t.Fatalf("gemini web_search=%+v", gemini)
	}
	if !strings.Contains(gemini[0].ArgumentsJSON, "golang generics") {
		t.Fatalf("gemini query missing: %s", gemini[0].ArgumentsJSON)
	}
	if !strings.Contains(gemini[0].Output, "Generics") || !strings.Contains(gemini[0].Output, "https://go.dev/generics") {
		t.Fatalf("gemini output=%q", gemini[0].Output)
	}
}

// Images carries pictures only. An audio or document part alongside them
// contributes nothing to it: the array is the client's thumbnail source, and
// the client has no way to render a part it cannot resolve to an image.
func TestProjectTurnKeepsNonImagePartsOutOfImages(t *testing.T) {
	content := []llm.ContentPart{
		{Kind: llm.ContentText, Text: "summarize these"},
		{Kind: llm.ContentDocument, Document: &llm.DocumentData{FileName: "report.pdf", MediaType: "application/pdf"}},
		{Kind: llm.ContentAudio, Audio: &llm.AudioData{MediaType: "audio/wav"}},
		{Kind: llm.ContentImage, Image: &llm.ImageData{MediaType: "image/png", Data: []byte("png")}},
	}
	for _, tc := range []struct {
		kind schema.TurnKind
		want string
	}{
		{schema.TurnUserInput, "userMessage"},
		{schema.TurnSteering, "steering"},
	} {
		items, _ := ProjectTurnParts("turn_1", 1, schema.Turn{
			Kind:    tc.kind,
			Message: llm.Message{Content: content},
		}, NewToolCallRegistry(), nil, nil)
		if len(items) != 1 || items[0].Type != tc.want {
			t.Fatalf("%s: expected 1 %s, got %+v", tc.kind, tc.want, items)
		}
		images := items[0].Images
		if len(images) != 1 {
			t.Fatalf("%s: expected the picture alone, got %+v", tc.kind, images)
		}
		if images[0].Type != "input_image" || images[0].MediaType != "image/png" {
			t.Fatalf("%s: image=%+v", tc.kind, images[0])
		}
	}
}

func TestProjectTurnTagsCompactionSystemMessages(t *testing.T) {
	items, _ := ProjectTurnParts("turn_1", 1, schema.Turn{
		Kind:    schema.TurnSummary,
		Message: llm.Assistant("kept useful context"),
	}, NewToolCallRegistry(), nil, nil)

	if len(items) != 1 {
		t.Fatalf("summary items=%+v, want 1", items)
	}
	item := items[0]
	if item.Type != "systemMessage" || item.EventKind != appwire.ThreadItemEventKindCompaction {
		t.Fatalf("summary item=%+v", item)
	}
}

func TestDefaultImageProjector(t *testing.T) {
	img := llm.ImageData{MediaType: "image/png", Data: []byte("secret")}
	item := DefaultImageProjector(img)
	if item.Type != "input_image" || item.MediaType != "image/png" || item.Name != "" {
		t.Errorf("DefaultImageProjector = %+v", item)
	}
}

func TestCompactionDescription(t *testing.T) {
	tests := []struct {
		kind string
		want string
	}{
		{"SUMMARY", "Context summary"},
		{"summary", "Context summary"},
		{"  summary  ", "Context summary"},
		{"CHECKPOINT", "Context checkpoint"},
		{"checkpoint", "Context checkpoint"},
		{"unknown", "Context checkpoint"},
		{"", "Context checkpoint"},
	}
	for _, tc := range tests {
		got := CompactionDescription(tc.kind)
		if got != tc.want {
			t.Errorf("CompactionDescription(%q) = %q, want %q", tc.kind, got, tc.want)
		}
	}
}

func TestImagePlaceholder(t *testing.T) {
	tests := []struct {
		count int
		want  string
	}{
		{0, ""},
		{1, "[image]"},
		{2, "[2 images]"},
		{5, "[5 images]"},
	}
	for _, tc := range tests {
		got := ImagePlaceholder(tc.count)
		if got != tc.want {
			t.Errorf("ImagePlaceholder(%d) = %q, want %q", tc.count, got, tc.want)
		}
	}
}

func TestCommunicateMessageFromArguments(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"message", `{"message":"hello"}`, "hello"},
		{"contents", `{"contents":"hello"}`, "hello"},
		{"contents beats output", `{"contents":"direct","output":{"message":"nested"}}`, "direct"},
		{"content beats contents", `{"content":"explicit","contents":"alias","output":{"message":"nested"}}`, "explicit"},
		{"output nested", `{"output":{"message":"nested"}}`, "nested"},
		{"message wins", `{"message":"direct","output":{"message":"nested"}}`, "direct"},
		{"empty object", `{}`, ""},
		{"invalid json", `not json`, ""},
		{"empty string", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := CommunicateMessageFromArguments(json.RawMessage(tc.raw))
			if got != tc.want {
				t.Errorf("CommunicateMessageFromArguments(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestStringifyToolContent(t *testing.T) {
	tests := []struct {
		name string
		v    any
		want string
	}{
		{"nil", nil, ""},
		{"string", "hello", "hello"},
		{"map", map[string]any{"ok": true}, `{"ok":true}`},
		{"int", 42, "42"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := StringifyToolContent(tc.v)
			if got != tc.want {
				t.Errorf("StringifyToolContent(%v) = %q, want %q", tc.v, got, tc.want)
			}
		})
	}
}

func TestWebSearchProjection(t *testing.T) {
	tests := []struct {
		name        string
		ws          *llm.WebSearchData
		wantQuery   string
		wantResults string
	}{
		{
			name:        "nil",
			ws:          nil,
			wantQuery:   "",
			wantResults: "",
		},
		{
			name:        "query only",
			ws:          &llm.WebSearchData{Query: "go generics"},
			wantQuery:   "go generics",
			wantResults: "",
		},
		{
			name:        "anthropic content",
			ws:          &llm.WebSearchData{Raw: json.RawMessage(`{"content":[{"type":"web_search_result","url":"https://go.dev","title":"Go"}]}`)},
			wantQuery:   "",
			wantResults: "Go — https://go.dev",
		},
		{
			name:        "gemini grounding",
			ws:          &llm.WebSearchData{Raw: json.RawMessage(`{"webSearchQueries":["golang"],"groundingChunks":[{"web":{"uri":"https://go.dev","title":"Go"}}]}`)},
			wantQuery:   "golang",
			wantResults: "Go — https://go.dev",
		},
		{
			name:        "openai action",
			ws:          &llm.WebSearchData{Raw: json.RawMessage(`{"action":{"query":"rust"}}`)},
			wantQuery:   "rust",
			wantResults: "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q, r := WebSearchProjection(tc.ws)
			if q != tc.wantQuery {
				t.Errorf("query = %q, want %q", q, tc.wantQuery)
			}
			if r != tc.wantResults {
				t.Errorf("results = %q, want %q", r, tc.wantResults)
			}
		})
	}
}

func TestWebSearchResultLine(t *testing.T) {
	tests := []struct {
		title string
		url   string
		want  string
	}{
		{"Go", "https://go.dev", "Go — https://go.dev"},
		{"Go", "", "Go"},
		{"", "https://go.dev", "https://go.dev"},
		{"", "", ""},
		{"  Go  ", "  https://go.dev  ", "Go — https://go.dev"},
	}
	for _, tc := range tests {
		got := webSearchResultLine(tc.title, tc.url)
		if got != tc.want {
			t.Errorf("webSearchResultLine(%q, %q) = %q, want %q", tc.title, tc.url, got, tc.want)
		}
	}
}

func TestWebSearchProjection_PrefersSourcesAndFallsBackToLegacyGroundingChunks(t *testing.T) {
	const searchSuggestionsHTML = `<div class="search-suggestions"><a href="https://go.dev">Go</a></div>`
	ws := &llm.WebSearchData{
		Query:   "go 1.24",
		Sources: []llm.WebSearchSource{{Title: "Go", URL: "https://go.dev"}},
		Raw:     json.RawMessage(`{"result":[{"search_suggestions":"` + searchSuggestionsHTML + `"}]}`),
	}
	q, r := WebSearchProjection(ws)
	if q != "go 1.24" {
		t.Errorf("query = %q, want %q", q, "go 1.24")
	}
	if r != "Go — https://go.dev" {
		t.Errorf("results = %q, want the Sources citation %q", r, "Go — https://go.dev")
	}

	legacyGroundingChunks := json.RawMessage(`{"groundingChunks":[{"web":{"uri":"https://go.dev","title":"Go"}}]}`)
	q, r = WebSearchProjection(&llm.WebSearchData{Raw: legacyGroundingChunks})
	if q != "" {
		t.Errorf("legacy query = %q, want empty", q)
	}
	if r != "Go — https://go.dev" {
		t.Errorf("legacy results = %q, want the Raw grounding-chunk fallback %q", r, "Go — https://go.dev")
	}
}

func TestFirstNonEmpty(t *testing.T) {
	tests := []struct {
		values []string
		want   string
	}{
		{[]string{"a", "b"}, "a"},
		{[]string{"", "b", "c"}, "b"},
		{[]string{"", "", ""}, ""},
		{[]string{}, ""},
		{[]string{"  ", "x"}, "x"},
	}
	for _, tc := range tests {
		got := envvars.FirstNonEmpty(tc.values...)
		if got != tc.want {
			t.Errorf("firstNonEmpty(%v) = %q, want %q", tc.values, got, tc.want)
		}
	}
}

func TestMetadataOnlyResponsesReasoning_GoogleSignatureOnlyThought(t *testing.T) {
	signatureOnly := llm.ContentPart{
		Kind:     llm.ContentThinking,
		Thinking: &llm.ThinkingData{GoogleInteraction: true, Signature: "sig_abc"},
	}
	if !MetadataOnlyResponsesReasoning(signatureOnly) {
		t.Fatal("signature-only Google thought = visible, want metadata-only")
	}

	// A metadata-only thought between two text parts leaves them in one bubble.
	splitEntry := schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "t_1", Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "before"},
		signatureOnly,
		{Kind: llm.ContentText, Text: "after"},
	}}}
	items, parts := ProjectEntryParts("t_1", 0, splitEntry, nil, nil, nil)
	if len(items) != 1 || items[0].Type != "agentMessage" || items[0].Text != "beforeafter" || !reflect.DeepEqual(parts, []int{0}) {
		t.Fatalf("items = %+v parts = %v, want one agentMessage \"beforeafter\" at part 0", items, parts)
	}

	thoughtWithText := llm.ContentPart{
		Kind:     llm.ContentThinking,
		Thinking: &llm.ThinkingData{GoogleInteraction: true, Text: "plan", Summary: []string{"plan"}, Signature: "sig_abc"},
	}
	if MetadataOnlyResponsesReasoning(thoughtWithText) {
		t.Fatal("Google thought carrying text = metadata-only, want visible")
	}

	textEntry := schema.Turn{Format: schema.TurnFormatIdentity, TurnID: "t_1", Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{thoughtWithText}}}
	items, parts = ProjectEntryParts("t_1", 0, textEntry, nil, nil, nil)
	if len(items) != 1 || items[0].Type != "reasoning" || items[0].Text != "plan" || !reflect.DeepEqual(parts, []int{0}) {
		t.Fatalf("items = %+v parts = %v, want one reasoning item \"plan\" at part 0", items, parts)
	}
}

// ScanPrelude validates the full semantic transcript and returns its v2 header.
func ScanPrelude(path string, maxLineBytes int) (transcript.Header, error) {
	return scanSemanticTranscript(path, maxLineBytes, nil)
}

// itemTurnsFromEntries projects already-decoded transcript entries for
// in-package tests without a file scan; callers projecting a saved file go
// through ItemTurnProjectionFromFile.
func itemTurnsFromEntries(header transcript.Header, entries []transcript.Entry, project EntryProjector) ([]appwire.Turn, error) {
	var acc logicalTurnAccumulator
	for i := range entries {
		appendProjectedEntry(&acc, project, entries[i].Turn, i+1)
	}
	projection, err := groupedAppTurnProjection(&acc, header, "")
	return projection.Turns, err
}

func TestScanPrelude(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "test.jsonl")

	content := `{"kind":"header","format_version":2,"system_prompt":"You are Evener."}
{"kind":"entry","turn":{}}
`
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	header, err := ScanPrelude(path, 1<<20)
	if err != nil {
		t.Fatalf("ScanPrelude: %v", err)
	}
	if strings.TrimSpace(header.SystemPrompt) != "You are Evener." {
		t.Errorf("header.SystemPrompt = %q", header.SystemPrompt)
	}
	if _, err := ScanPrelude(filepath.Join(dir, "missing"), 1<<20); err == nil {
		t.Fatal("missing file error = nil")
	}
}

// writeProjectionFixture writes header and turns through the real transcript
// writer, so ItemTurnProjectionFromFile reads the on-disk shape production
// sessions have.
func writeProjectionFixture(t testing.TB, header transcript.Header, turns ...schema.Turn) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "session.transcript.jsonl")
	w, err := transcript.NewWriter(path, header)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	for _, turn := range turns {
		if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return path
}

func writeRawProjectionFixture(t testing.TB, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// independentTurnProjector projects each entry with its own ToolCallRegistry,
// leaving no cross-entry tool-name state.
func independentTurnProjector(turn schema.Turn, turnID string, turnIndex int) []appwire.ThreadItem {
	items, _ := ProjectTurnParts(turnID, turnIndex, turn, NewToolCallRegistry(), nil, nil)
	return items
}

func staticItemProjector(itemType, text string) EntryProjector {
	return func(schema.Turn, string, int) []appwire.ThreadItem {
		return []appwire.ThreadItem{{Type: itemType, Text: text}}
	}
}

func sameTextUserTurn(stableTurnID, mutationID string) schema.Turn {
	return schema.Turn{
		Kind:             schema.TurnUserInput,
		Message:          llm.User("same text"),
		ClientMutationID: mutationID,
		StableTurnID:     stableTurnID,
	}
}

func sameTextSteeringTurn(stableTurnID, mutationID string) schema.Turn {
	return schema.Turn{
		Kind:             schema.TurnSteering,
		Message:          llm.User("same text"),
		ClientMutationID: mutationID,
		StableTurnID:     stableTurnID,
		SteeringSource:   events.SteeringSourceUser,
	}
}

// TestItemTurnsFromFileProjection holds the file projection's behavior cases:
// prelude-only and custom projection, reconstructed metadata, grouping and
// identities, tool-call intent fallback, and rejected inputs.
func TestItemTurnsFromFileProjection(t *testing.T) {
	const preludeEntry = `{"kind":"header","format_version":2,"system_prompt":"You are Evener."}
{"kind":"entry","turn":{}}
`
	const usageEntry = `{"kind":"header","format_version":2,"system_prompt":"You are Evener."}
{"kind":"entry","turn":{"usage":{"input_tokens":100,"output_tokens":50}}}
`
	ts := time.Unix(1_700_000_000, 0).UTC()
	preludeFixture := func(t *testing.T) string {
		return writeRawProjectionFixture(t, "session.jsonl", preludeEntry)
	}
	var capturedTurn schema.Turn
	calls := 0
	captureProjector := func(turn schema.Turn, turnID string, turnIndex int) []appwire.ThreadItem {
		calls++
		capturedTurn = turn
		return independentTurnProjector(turn, turnID, turnIndex)
	}
	tests := []struct {
		name         string
		maxLineBytes int
		fixture      func(t *testing.T) string
		project      EntryProjector
		wantErr      bool
		check        func(t *testing.T, turns []appwire.Turn)
	}{
		{
			name:         "nil projector emits prelude only",
			maxLineBytes: testMaxLineBytes,
			fixture:      preludeFixture,
			check: func(t *testing.T, turns []appwire.Turn) {
				if len(turns) != 1 || turns[0].ID != "turn_system" {
					t.Errorf("turns = %+v", turns)
				}
			},
		},
		{
			name:         "custom projector emits entry turn",
			maxLineBytes: testMaxLineBytes,
			fixture:      preludeFixture,
			project:      staticItemProjector("userMessage", "hello"),
			check: func(t *testing.T, turns []appwire.Turn) {
				if len(turns) != 2 {
					t.Fatalf("expected 2 turns, got %d: %+v", len(turns), turns)
				}
				if turns[0].ID != "turn_system" {
					t.Errorf("first turn = %+v", turns[0])
				}
				if turns[1].ID != "turn_1" || len(turns[1].Items) != 1 {
					t.Errorf("second turn = %+v", turns[1])
				}
			},
		},
		{
			name:         "started at from entry timestamp",
			maxLineBytes: 128 << 20,
			fixture: func(t *testing.T) string {
				return writeProjectionFixture(t, transcript.Header{SessionID: "th_1"}, schema.Turn{
					Kind:      schema.TurnUserInput,
					Message:   llm.User("hello"),
					Timestamp: ts,
				})
			},
			project: independentTurnProjector,
			check: func(t *testing.T, turns []appwire.Turn) {
				if len(turns) != 1 {
					t.Fatalf("turns=%+v, want 1", turns)
				}
				turn := turns[0]
				if turn.StartedAt == nil {
					t.Fatalf("turn.StartedAt is nil, want %d", ts.UnixMilli())
				}
				if *turn.StartedAt != ts.UnixMilli() {
					t.Fatalf("turn.StartedAt=%d, want %d", *turn.StartedAt, ts.UnixMilli())
				}
				if turn.DurationMS != nil {
					t.Fatalf("turn.DurationMS=%v, want nil (message records cannot span a duration)", *turn.DurationMS)
				}
			},
		},
		{
			name:         "usage from entry",
			maxLineBytes: testMaxLineBytes,
			fixture: func(t *testing.T) string {
				return writeRawProjectionFixture(t, "session.jsonl", usageEntry)
			},
			project: staticItemProjector("agentMessage", "hi"),
			check: func(t *testing.T, turns []appwire.Turn) {
				if len(turns) != 2 {
					t.Fatalf("expected 2 turns, got %d: %+v", len(turns), turns)
				}
				turn := turns[1]
				if turn.Usage == nil {
					t.Fatalf("turn.Usage=nil, want stamped usage")
				}
				if turn.Usage.InputTokens != 100 || turn.Usage.OutputTokens != 50 {
					t.Fatalf("turn.Usage=%+v, want InputTokens=100 OutputTokens=50", turn.Usage)
				}
			},
		},
		{
			name:         "grouped legacy turn stamps usage and start",
			maxLineBytes: testMaxLineBytes,
			fixture: func(t *testing.T) string {
				return writeSinglePassFixture(t)
			},
			project: singlePassProjector,
			check: func(t *testing.T, turns []appwire.Turn) {
				var stamped *appwire.Turn
				for i := range turns {
					if turns[i].Usage != nil {
						stamped = &turns[i]
					}
				}
				if stamped == nil {
					t.Fatalf("no turn carried usage; ids=%v", turnIDs(turns))
				}
				if len(turns) != 2 {
					t.Fatalf("grouped turns=%d want 2 (prelude + the one logical turn); ids=%v", len(turns), turnIDs(turns))
				}
				if stamped.Usage.TotalTokens != 7 {
					t.Fatalf("usage total tokens=%d, want 7", stamped.Usage.TotalTokens)
				}
				if stamped.StartedAt == nil || *stamped.StartedAt <= ts.UnixMilli() {
					t.Fatalf("usage turn StartedAt=%v, want the group opener's own timestamp", stamped.StartedAt)
				}
			},
		},
		{
			name:         "projector receives decoded turn",
			maxLineBytes: 128 << 20,
			fixture: func(t *testing.T) string {
				return writeProjectionFixture(t, transcript.Header{SessionID: "th_1"}, schema.Turn{
					Kind:         schema.TurnSteering,
					Message:      llm.User("steering decoded once"),
					Timestamp:    ts,
					SteeringKind: events.SteeringKindInterrupted,
				})
			},
			project: captureProjector,
			check: func(t *testing.T, turns []appwire.Turn) {
				if calls != 1 {
					t.Fatalf("projector called %d times, want 1", calls)
				}
				if capturedTurn.Kind != schema.TurnSteering || !capturedTurn.Timestamp.Equal(ts) {
					t.Fatalf("projector's turn = %+v, want the written entry's own Kind/Timestamp", capturedTurn)
				}
				if capturedTurn.SteeringKind != events.SteeringKindInterrupted {
					t.Fatalf("projector's SteeringKind = %q, want %q", capturedTurn.SteeringKind, events.SteeringKindInterrupted)
				}
				if len(capturedTurn.Message.Content) == 0 {
					t.Fatalf("projector's turn carries no message content: %+v", capturedTurn)
				}
				if len(turns) != 1 || turns[0].StartedAt == nil || *turns[0].StartedAt != ts.UnixMilli() {
					t.Fatalf("turns=%+v, want 1 turn stamped with the same timestamp the projector saw", turns)
				}
				if len(turns[0].Items) != 1 || turns[0].Items[0].SteeringKind != events.SteeringKindInterrupted {
					t.Fatalf("projected steering items=%+v, want interrupted kind", turns[0].Items)
				}
			},
		},
		{
			name:         "falls back to purpose for pre-rename tool calls",
			maxLineBytes: 128 << 20,
			fixture: func(t *testing.T) string {
				return writeProjectionFixture(t, transcript.Header{SessionID: "th_1"}, schema.Turn{
					Kind: schema.TurnAssistant,
					Message: llm.Message{Content: []llm.ContentPart{{
						Kind: llm.ContentToolCall,
						ToolCall: &llm.ToolCallData{
							ID:        "call_read",
							Name:      "read_file",
							Arguments: []byte(`{"path":"README.md","purpose":"inspect docs"}`),
						},
					}}},
				})
			},
			project: independentTurnProjector,
			check: func(t *testing.T, turns []appwire.Turn) {
				if len(turns) != 1 || len(turns[0].Items) != 1 {
					t.Fatalf("turns=%+v, want 1 turn with 1 item", turns)
				}
				if got := turns[0].Items[0].Description; got != "inspect docs" {
					t.Errorf("Description = %q, want %q (pre-rename purpose value)", got, "inspect docs")
				}
			},
		},
		{
			name:         "preserves distinct client mutation identities for same text",
			maxLineBytes: 128 << 20,
			fixture: func(t *testing.T) string {
				return writeProjectionFixture(t, transcript.Header{SessionID: "th_1"},
					sameTextUserTurn("stable-user-a", "user-mutation-a"),
					sameTextUserTurn("stable-user-b", "user-mutation-b"),
					sameTextSteeringTurn("stable-steer-a", "steer-mutation-a"),
					sameTextSteeringTurn("stable-steer-b", "steer-mutation-b"),
				)
			},
			project: independentTurnProjector,
			check: func(t *testing.T, turns []appwire.Turn) {
				if len(turns) != 2 || len(turns[0].Items) != 1 || len(turns[1].Items) != 3 {
					t.Fatalf("grouped turns = %#v, want 2 turns with item counts 1 and 3", turns)
				}
				if turns[0].ID != "stable-user-a" || turns[1].ID != "stable-user-b" {
					t.Fatalf("grouped turn IDs = %q/%q, want stable-user-a/stable-user-b", turns[0].ID, turns[1].ID)
				}
				for _, item := range append(turns[0].Items, turns[1].Items...) {
					if item.Text != "same text" {
						t.Errorf("item text = %q, want same text", item.Text)
					}
				}
				wantTurnIDs := []string{"stable-user-a", "stable-user-b", "stable-user-b", "stable-user-b"}
				gotTurnIDs := []string{turns[0].Items[0].TurnID, turns[1].Items[0].TurnID, turns[1].Items[1].TurnID, turns[1].Items[2].TurnID}
				if !reflect.DeepEqual(gotTurnIDs, wantTurnIDs) {
					t.Fatalf("item turn IDs = %v, want %v", gotTurnIDs, wantTurnIDs)
				}
				wantMutations := []string{"user-mutation-a", "user-mutation-b", "steer-mutation-a", "steer-mutation-b"}
				gotMutations := []string{turns[0].Items[0].ClientMutationID, turns[1].Items[0].ClientMutationID, turns[1].Items[1].ClientMutationID, turns[1].Items[2].ClientMutationID}
				if !reflect.DeepEqual(gotMutations, wantMutations) {
					t.Fatalf("item mutation IDs = %v, want %v", gotMutations, wantMutations)
				}
			},
		},
		{
			name:         "missing file errors",
			maxLineBytes: testMaxLineBytes,
			fixture: func(t *testing.T) string {
				return filepath.Join(t.TempDir(), "missing")
			},
			wantErr: true,
		},
		{
			name:         "oversize line errors",
			maxLineBytes: 32,
			fixture: func(t *testing.T) string {
				header, err := json.Marshal(transcript.Header{Kind: "header", SessionID: "th_over"})
				if err != nil {
					t.Fatal(err)
				}
				entry, err := json.Marshal(schema.NewTurn(schema.TurnUserInput, llm.User("hi")))
				if err != nil {
					t.Fatal(err)
				}
				big := append([]byte(nil), entry...)
				for len(big) < 64 {
					big = append(big, 'x')
				}
				return writeRawProjectionFixture(t, "oversize.transcript.jsonl", string(header)+"\n"+string(big)+"\n")
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			proj, err := ItemTurnProjectionFromFile(tt.fixture(t), tt.maxLineBytes, tt.project)
			if tt.wantErr {
				if err == nil {
					t.Fatal("ItemTurnProjectionFromFile succeeded, want error")
				}
				return
			}
			if err != nil {
				t.Fatalf("ItemTurnProjectionFromFile: %v", err)
			}
			tt.check(t, proj.Turns)
		})
	}
}

func mustJSON(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// TestProjectTurnStampsToolItemTimestamps (issue #37): a replayed tool row's
// hover meta (timestamp · runtime) must come from REAL recorded times. The
// transcript stamps every entry with when it was recorded, so an assistant
// entry's tool-call item carries StartedAt (when the call was issued) and a
// tool-results entry's item carries CompletedAt (when the result landed).
// Zero timestamps stay unset — no epoch-0 fakes.
func TestProjectTurnStampsToolItemTimestamps(t *testing.T) {
	start := time.Unix(1_700_000_000, 0).UTC()
	end := start.Add(3 * time.Second)
	toolNames := NewToolCallRegistry()

	items, _ := ProjectTurnParts("turn_1", 1, schema.Turn{
		Kind:      schema.TurnAssistant,
		Timestamp: start,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{
				ID:        "call_read",
				Name:      "read_file",
				Arguments: []byte(`{"path":"README.md"}`),
			},
		}}},
	}, toolNames, nil, nil)
	if len(items) != 1 || items[0].Type != "commandExecution" {
		t.Fatalf("tool start items=%+v", items)
	}
	if items[0].StartedAt == nil || *items[0].StartedAt != start.UnixMilli() {
		t.Fatalf("tool call item StartedAt=%v, want %d (entry timestamp)", items[0].StartedAt, start.UnixMilli())
	}

	items, _ = ProjectTurnParts("turn_2", 2, schema.Turn{
		Kind:      schema.TurnToolResults,
		Timestamp: end,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_read",
				Content:    "ok",
			},
		}}},
	}, toolNames, nil, nil)
	if len(items) != 1 || items[0].Type != "commandExecution" {
		t.Fatalf("tool result items=%+v", items)
	}
	if items[0].CompletedAt == nil || *items[0].CompletedAt != end.UnixMilli() {
		t.Fatalf("tool result item CompletedAt=%v, want %d (entry timestamp)", items[0].CompletedAt, end.UnixMilli())
	}

	// A zero entry timestamp mints no stamps.
	items, _ = ProjectTurnParts("turn_3", 3, schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{
				ID:        "call_notime",
				Name:      "read_file",
				Arguments: []byte(`{"path":"x"}`),
			},
		}}},
	}, toolNames, nil, nil)
	if len(items) != 1 || items[0].StartedAt != nil {
		t.Fatalf("zero-timestamp tool call item StartedAt=%v, want nil", items[0].StartedAt)
	}
}

// TestProjectTurn_RepairedCommunicateRendersDeliveredMessage proves that a
// healed-and-executed communicate (Arguments={}, RawArguments=malformed,
// IsError=false) recovers its delivered message on reload. The durable record
// stores Arguments={} + RawArguments, so CommunicateMessageFromArguments
// returns "" — but repairing RawArguments with the same RepairJSON machinery
// the live path used recovers the message, so reload renders the same text
// live delivered. Before the fix the assistant turn emitted the raw malformed
// bytes; after phase B it rendered nothing; this round fixes it to render the
// healed message.
func TestProjectTurn_RepairedCommunicateRendersDeliveredMessage(t *testing.T) {
	const rawArgs = `{message: "hello"}` // malformed JSON — bare key (healed to {"message":"hello"})
	reg := NewToolCallRegistry()
	assistantItems, _ := ProjectTurnParts("turn_1", 1, schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{
				ID:           "call_comm_healed",
				Name:         "communicate",
				Arguments:    []byte(`{}`),
				RawArguments: rawArgs,
			},
		}}},
	}, reg, nil, nil)

	// The assistant turn alone cannot distinguish rejected from healed, so it
	// renders nothing — the raw bytes are deferred to the result turn.
	if len(assistantItems) != 0 {
		t.Fatalf("want 0 items from assistant turn (raw bytes deferred to result), got %d: %+v", len(assistantItems), assistantItems)
	}

	// The paired result confirms success (IsError=false). The raw bytes are
	// repaired with RepairJSON, yielding {"message":"hello"}, and the message
	// "hello" is rendered as an agentMessage — matching what live delivered.
	resultItems, _ := ProjectTurnParts("turn_2", 2, schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_comm_healed",
				Name:       "communicate",
				IsError:    false,
			},
		}}},
	}, reg, nil, nil)

	if len(resultItems) != 1 {
		t.Fatalf("want 1 item (agentMessage with healed message), got %d: %+v", len(resultItems), resultItems)
	}
	if resultItems[0].Type != "agentMessage" {
		t.Fatalf("Type = %q, want agentMessage", resultItems[0].Type)
	}
	if resultItems[0].Text != "hello" {
		t.Errorf("Text = %q, want %q (the healed message, not the raw bytes)", resultItems[0].Text, "hello")
	}
	// The recorded message carries its originating call id, so the app's
	// communicate preview (keyed by that call) keeps its row when history
	// records the message (issue #3173).
	if resultItems[0].CallID != "call_comm_healed" {
		t.Errorf("CallID = %q, want %q (the originating call)", resultItems[0].CallID, "call_comm_healed")
	}
}

// TestProjectTurn_HealedCommunicateWithoutRecoverableMessageRendersRawBytes
// pins the corner where a healed communicate's raw bytes repair to valid JSON
// that carries no message field. The hub's markdown fallback
// (agent/transcript_render.go writeResultToolMessage) surfaces the raw bytes
// the model sent; the reload projection must do the same instead of dropping
// the call. Live never reaches this corner (a healed call carries a message),
// so the raw-arguments fallback is the same defense-in-depth the hub keeps.
func TestProjectTurn_HealedCommunicateWithoutRecoverableMessageRendersRawBytes(t *testing.T) {
	// Malformed JSON (unquoted key) that RepairJSON heals to {"foo":"bar"} — a
	// valid object with no "message" (or output.message) to recover.
	const rawArgs = `{foo: "bar"}`
	reg := NewToolCallRegistry()
	assistantItems, _ := ProjectTurnParts("turn_1", 1, schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{
				ID:           "call_comm_unrecoverable",
				Name:         "communicate",
				Arguments:    []byte(`{}`),
				RawArguments: rawArgs,
			},
		}}},
	}, reg, nil, nil)
	if len(assistantItems) != 0 {
		t.Fatalf("want 0 items from assistant turn (raw bytes deferred to result), got %d: %+v", len(assistantItems), assistantItems)
	}

	resultItems, _ := ProjectTurnParts("turn_2", 2, schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_comm_unrecoverable",
				Name:       "communicate",
				IsError:    false,
			},
		}}},
	}, reg, nil, nil)

	if len(resultItems) != 1 {
		t.Fatalf("want 1 item (agentMessage with the raw-arguments fallback), got %d: %+v", len(resultItems), resultItems)
	}
	if resultItems[0].Type != "agentMessage" {
		t.Fatalf("Type = %q, want agentMessage", resultItems[0].Type)
	}
	if resultItems[0].Text != rawArgs {
		t.Errorf("Text = %q, want the raw bytes %q (mirroring the hub's fallback)", resultItems[0].Text, rawArgs)
	}
	if resultItems[0].CallID != "call_comm_unrecoverable" {
		t.Errorf("CallID = %q, want %q (the originating call)", resultItems[0].CallID, "call_comm_unrecoverable")
	}
}

// TestProjectTurn_HealedCommunicateFallbackIsBoundedAndOneLine pins the
// bounding and one-line contract of the raw-arguments fallback. A pathological
// payload is truncated to communicateRawFallbackMaxRunes runes (the hub's
// truncRunes appends the ellipsis after the cut, so the result may be one rune
// longer), and newlines collapse to spaces with carriage returns stripped —
// the same rendering the hub's oneLine(truncRunes(...)) produces.
func TestProjectTurn_HealedCommunicateFallbackIsBoundedAndOneLine(t *testing.T) {
	// Not valid JSON (repair cannot recover a message), so the fallback runs.
	longPayload := "line1\nline2\r\n" + strings.Repeat("x", 400)
	items := projectHealedCommunicateFallback(t, longPayload)
	if len(items) != 1 {
		t.Fatalf("want 1 item, got %d: %+v", len(items), items)
	}
	got := items[0].Text
	if got != "" && len([]rune(got)) > communicateRawFallbackMaxRunes+1 {
		t.Errorf("fallback rune length = %d, want at most %d (bound plus the ellipsis)", len([]rune(got)), communicateRawFallbackMaxRunes+1)
	}
	if !strings.HasSuffix(got, "…") {
		t.Errorf("fallback %q must end in an ellipsis", got)
	}
	if strings.ContainsAny(got, "\n\r") {
		t.Errorf("fallback %q must be one line (no newline or carriage return)", got)
	}
	if !strings.HasPrefix(got, "line1 line2 ") {
		t.Errorf("fallback %q must collapse newlines to spaces and strip CR", got)
	}

	// A short, newline-and-CR payload renders exactly collapsed.
	short := projectHealedCommunicateFallback(t, "line1\nline2\r")
	if len(short) != 1 || short[0].Text != "line1 line2" {
		t.Errorf("short fallback = %+v, want one item with text %q", short, "line1 line2")
	}

	// Whitespace-only raw bytes are skipped whether short or longer than the
	// bound: truncating first would leave a stray ellipsis and emit a spurious
	// whitespace item, so the check runs on the raw input.
	for _, blankRaw := range []string{"\r \r", strings.Repeat(" ", communicateRawFallbackMaxRunes+20)} {
		if blank := projectHealedCommunicateFallback(t, blankRaw); len(blank) != 0 {
			t.Errorf("blank fallback for %q = %+v, want no items", blankRaw, blank)
		}
	}
}

// projectHealedCommunicateFallback projects a healed communicate whose raw
// bytes cannot recover a message, returning the result turn's items.
func projectHealedCommunicateFallback(t *testing.T, rawArgs string) []appwire.ThreadItem {
	t.Helper()
	reg := NewToolCallRegistry()
	ProjectTurnParts("turn_1", 1, schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{
				ID: "call_comm_fallback", Name: "communicate", Arguments: []byte(`{}`), RawArguments: rawArgs,
			},
		}}},
	}, reg, nil, nil)
	items, _ := ProjectTurnParts("turn_2", 2, schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{ToolCallID: "call_comm_fallback", Name: "communicate", IsError: false},
		}}},
	}, reg, nil, nil)
	return items
}

// TestProjectTurn_RejectedCommunicateRendersAsToolError verifies that a
// rejected communicate (IsError=true, PrevalOnly=true) renders as a
// commandExecution tool/error item, NOT an agentMessage. Live suppresses
// rejected communicates entirely (no EventCommunicate), so reload must not
// show an "assistant message" the assistant never said. The raw bytes appear
// in the commandExecution's ArgumentsJSON, not as message text.
func TestProjectTurn_RejectedCommunicateRendersAsToolError(t *testing.T) {
	const rawArgs = `{message: "hello"}` // malformed JSON — bare key
	reg := NewToolCallRegistry()
	assistantItems, _ := ProjectTurnParts("turn_1", 1, schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{
				ID:           "call_comm_rej",
				Name:         "communicate",
				Arguments:    []byte(`{}`),
				RawArguments: rawArgs,
			},
		}}},
	}, reg, nil, nil)

	// The assistant turn renders nothing — raw bytes are deferred.
	if len(assistantItems) != 0 {
		t.Fatalf("want 0 items from assistant turn, got %d: %+v", len(assistantItems), assistantItems)
	}

	// The result confirms rejection (IsError=true, PrevalOnly=true). The raw
	// bytes surface as a commandExecution with TurnStatusFailed, not as an
	// agentMessage.
	resultItems, _ := ProjectTurnParts("turn_2", 2, schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_comm_rej",
				Name:       "communicate",
				IsError:    true,
				PrevalOnly: true,
			},
		}}},
	}, reg, nil, nil)

	if len(resultItems) != 1 {
		t.Fatalf("want 1 item (commandExecution tool error), got %d: %+v", len(resultItems), resultItems)
	}
	if resultItems[0].Type != "commandExecution" {
		t.Fatalf("Type = %q, want commandExecution (not agentMessage)", resultItems[0].Type)
	}
	if resultItems[0].Status != appwire.TurnStatusFailed {
		t.Errorf("Status = %q, want %q", resultItems[0].Status, appwire.TurnStatusFailed)
	}
	if resultItems[0].ArgumentsJSON != rawArgs {
		t.Errorf("ArgumentsJSON = %q, want %q", resultItems[0].ArgumentsJSON, rawArgs)
	}
	if resultItems[0].ToolName != "communicate" {
		t.Errorf("ToolName = %q, want communicate", resultItems[0].ToolName)
	}
	if !resultItems[0].PrevalOnly {
		t.Error("PrevalOnly = false, want true")
	}
}

// TestProjectTurn_RejectedCommunicateNameOmittedStillResolves proves that a
// communicate result with Name="" (omitempty) still resolves to "communicate"
// via the Names map, not to deferred raw bytes. This is the core of finding 1:
// the old code overloaded toolNames, so a Name="" result resolved to raw
// malformed JSON and missed the communicate branch, rendering as a bogus
// commandExecution with ToolName set to malformed JSON.
func TestProjectTurn_RejectedCommunicateNameOmittedStillResolves(t *testing.T) {
	const rawArgs = `{message: "hi"}` // malformed JSON — bare key
	reg := NewToolCallRegistry()
	// Project the assistant turn to seed the registry.
	_, _ = ProjectTurnParts("turn_1", 1, schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{
				ID:           "call_comm_noname",
				Name:         "communicate",
				Arguments:    []byte(`{}`),
				RawArguments: rawArgs,
			},
		}}},
	}, reg, nil, nil)

	// The result has Name="" (omitempty). The Names map (set on the assistant
	// turn) resolves it to "communicate", not to the raw bytes in CommRawArgs.
	resultItems, _ := ProjectTurnParts("turn_2", 2, schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_comm_noname",
				Name:       "", // omitempty — not set on the wire
				IsError:    true,
				PrevalOnly: true,
			},
		}}},
	}, reg, nil, nil)

	if len(resultItems) != 1 {
		t.Fatalf("want 1 item, got %d: %+v", len(resultItems), resultItems)
	}
	if resultItems[0].Type != "commandExecution" {
		t.Fatalf("Type = %q, want commandExecution (communicate branch reached via Names map)", resultItems[0].Type)
	}
	if resultItems[0].ToolName != "communicate" {
		t.Errorf("ToolName = %q, want communicate (not raw bytes from CommRawArgs)", resultItems[0].ToolName)
	}
}

// TestProjectTurn_RuntimeFailedCommunicateDoesNotShowRawArgs verifies that a
// runtime execution failure (IsError=true, PrevalOnly=false) does NOT surface
// the raw bytes. A runtime failure executed and returned an error; the raw
// bytes are not the delivered message, and live did not emit them either.
func TestProjectTurn_RuntimeFailedCommunicateDoesNotShowRawArgs(t *testing.T) {
	const rawArgs = `{message: "hi"}` // malformed JSON — bare key
	reg := NewToolCallRegistry()
	_, _ = ProjectTurnParts("turn_1", 1, schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{
				ID:           "call_comm_runtimefail",
				Name:         "communicate",
				Arguments:    []byte(`{}`),
				RawArguments: rawArgs,
			},
		}}},
	}, reg, nil, nil)

	// Runtime failure: IsError=true but PrevalOnly=false. The raw fallback
	// must NOT fire — the call executed and failed, it was not rejected.
	resultItems, _ := ProjectTurnParts("turn_2", 2, schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_comm_runtimefail",
				Name:       "communicate",
				IsError:    true,
				PrevalOnly: false, // runtime failure, not pre-dispatch rejection
			},
		}}},
	}, reg, nil, nil)

	if len(resultItems) != 0 {
		t.Fatalf("want 0 items (runtime failure must not surface raw args), got %d: %+v", len(resultItems), resultItems)
	}
}

// TestProjectTurn_OversizedValidJSONSuppressesIntent verifies finding 4: an
// oversized valid JSON tool call (within MaxToolArgumentBytes but over the cap)
// must suppress intent on reload, matching the live path's suppression. Live
// rejects oversized args via ValidateRawArguments (suppressing Description),
// but the durable record has RawArguments="" for valid JSON, so without a
// size-gate check on the projection side, reload would show intent.
func TestProjectTurn_OversizedValidJSONSuppressesIntent(t *testing.T) {
	// Build valid JSON over the MaxToolArgumentBytes cap with an "intent" key.
	// Use argrepair.MaxToolArgumentBytes to avoid importing agent/internal.
	large := strings.Repeat("x", 2*1024*1024+10)
	oversizedArgs := []byte(`{"intent":"secret","bar":"` + large + `"}`)
	reg := NewToolCallRegistry()
	items, _ := ProjectTurnParts("turn_1", 1, schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{
				ID:           "call_oversized",
				Name:         "widget",
				Arguments:    oversizedArgs,
				RawArguments: "", // valid JSON — RawArguments not set
			},
		}}},
	}, reg, nil, nil)

	// The item must NOT contain the intent "secret": the live path suppresses
	// Description for oversized valid JSON, so reload must too.
	for _, item := range items {
		if item.Description != "" {
			t.Errorf("oversized valid JSON must suppress intent (Description=%q), got item: %+v", item.Description, item)
		}
	}
}

// TestProjectTurn_HealedCommunicateStringOutputRendersMessage (F2 round 5):
// when the model sends a communicate call with output as a JSON-object string
// (e.g. {"output":"{\"message\":\"hello\"}"}), the live path promotes the
// string to an object and copies output.message into message, delivering
// "hello". The reload path must replay the same normalization on the healed
// bytes before extracting the message — CommunicateMessageFromArguments
// alone only decodes output as an object, so a string-valued output yields
// "" without the promotion.
func TestProjectTurn_HealedCommunicateStringOutputRendersMessage(t *testing.T) {
	// Malformed JSON (bare key) that RepairJSON heals. The healed form has
	// output as a JSON-object string — the shape the live path promotes.
	const rawArgs = `{output: "{\"message\":\"hello\"}"}`
	reg := NewToolCallRegistry()
	ProjectTurnParts("turn_1", 1, schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{
				ID:           "call_comm_str_out",
				Name:         "communicate",
				Arguments:    []byte(`{}`),
				RawArguments: rawArgs,
			},
		}}},
	}, reg, nil, nil)

	resultItems, _ := ProjectTurnParts("turn_2", 2, schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "call_comm_str_out",
				Name:       "communicate",
				IsError:    false,
			},
		}}},
	}, reg, nil, nil)

	if len(resultItems) != 1 {
		t.Fatalf("want 1 item (agentMessage with promoted message), got %d: %+v", len(resultItems), resultItems)
	}
	if resultItems[0].Type != "agentMessage" {
		t.Fatalf("Type = %q, want agentMessage", resultItems[0].Type)
	}
	if resultItems[0].Text != "hello" {
		t.Errorf("Text = %q, want %q (output string promoted and message extracted)", resultItems[0].Text, "hello")
	}
}

func TestRootBareTextFallbackProjection(t *testing.T) {
	for _, format := range []int{0, schema.TurnFormatIdentity} {
		var turn schema.Turn
		if err := json.Unmarshal([]byte(`{"accepted_reply":true}`), &turn); err != nil {
			t.Fatal(err)
		}
		turn.Format = format
		turn.Kind, turn.Message, turn.CausalKnown = schema.TurnAssistant, llm.Assistant("Root answer"), true
		items, _ := ProjectEntryParts("turn", 2, turn, nil, nil, nil)
		if len(items) != 1 || items[0].Type != "agentMessage" || items[0].Text != "Root answer" {
			t.Fatalf("format %d: items=%+v", format, items)
		}
		obs := items[0].Observation
		if obs == nil || obs.TurnID != "turn" || !obs.CausalKnown || !obs.EndTurn || obs.TerminalAccepted == nil || !*obs.TerminalAccepted {
			t.Fatalf("format %d: observation=%+v", format, obs)
		}
	}
}

func TestRootBareTextFallbackQuietProjection(t *testing.T) {
	for _, tc := range []struct {
		raw, state    string
		wantType      string
		wantEventKind appwire.ThreadItemEventKind
	}{
		{`{}`, `{"communicate_accepted":true,"communicate_end_turn":true,"communicate_quiet":true}`, "systemMessage", appwire.ThreadItemEventKindQuietYield},
		{`{}`, ``, "", ""},
		{`{"end_turn":true,"message":" ","output":{"message":""}}`, ``, "", ""},
		{`not valid JSON`, ``, "agentMessage", ""},
		{`not valid JSON`, `{"communicate_quiet":true}`, "systemMessage", appwire.ThreadItemEventKindQuietYield},
	} {
		reg := NewToolCallRegistry()
		ProjectTurnParts("turn", 1, schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "call", Name: "communicate", Arguments: json.RawMessage(`{}`), RawArguments: tc.raw},
		}}}}, reg, nil, nil)
		items, _ := ProjectTurnParts("turn", 2, schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call", Name: "communicate", ToolState: json.RawMessage(tc.state)},
		}}}}, reg, nil, nil)
		if tc.wantType == "" {
			if len(items) != 0 {
				t.Errorf("args=%q state=%q: items=%+v, want 0", tc.raw, tc.state, items)
			}
			continue
		}
		if len(items) != 1 || items[0].Type != tc.wantType || items[0].EventKind != tc.wantEventKind {
			t.Errorf("args=%q state=%q: items=%+v, want type=%q eventKind=%q", tc.raw, tc.state, items, tc.wantType, tc.wantEventKind)
		}
		if tc.wantType == "agentMessage" && items[0].Text != tc.raw {
			t.Errorf("args=%q state=%q: text=%q, want %q", tc.raw, tc.state, items[0].Text, tc.raw)
		}
	}
}

func TestDisplayHTMLResultProjectsOnlySnapshotMetadata(t *testing.T) {
	state := json.RawMessage(`{"version":1,"display_id":"id","snapshot_ref":"html:id","path":"a.html","blob_oid":"oid","size_bytes":0,"source":"private"}`)
	done, _ := ProjectTurnParts("turn", 2, schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "call", Name: "display_html", Content: "private", ToolState: state}}}}}, NewToolCallRegistry(), nil, nil)
	if len(done) != 1 || done[0].Output != "" || string(done[0].Raw) != `{"version":1,"display_id":"id","snapshot_ref":"html:id","path":"a.html","blob_oid":"oid","size_bytes":0}` {
		t.Fatalf("items = %+v", done)
	}
}

func TestPreludeTurnProjection(t *testing.T) {
	for _, tc := range []struct {
		name          string
		header        transcript.Header
		wantNil       bool
		wantText      string
		wantEventKind appwire.ThreadItemEventKind
	}{
		{name: "empty_header", header: transcript.Header{}, wantNil: true},
		{
			name:          "header_system_prompt",
			header:        transcript.Header{SystemPrompt: "You are Evener."},
			wantText:      "You are Evener.",
			wantEventKind: appwire.ThreadItemEventKindSystemPrompt,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turn := PreludeTurn(tc.header, "")
			if tc.wantNil {
				if turn != nil {
					t.Fatalf("prelude = %+v, want nil", turn)
				}
				return
			}
			if turn == nil || len(turn.Items) != 1 {
				t.Fatalf("prelude = %+v, want only system prompt", turn)
			}
			if turn.Items[0].Text != tc.wantText || turn.Items[0].EventKind != tc.wantEventKind {
				t.Fatalf("item = %+v, want text %q eventKind %q", turn.Items[0], tc.wantText, tc.wantEventKind)
			}
		})
	}
}

func TestProjectTurnSteeringMetadata(t *testing.T) {
	for _, tc := range []struct {
		name       string
		turn       schema.Turn
		turnID     string
		turnIndex  int
		wantSource string
		wantKind   string
	}{
		{
			name: "user_source",
			turn: schema.Turn{
				Kind:           schema.TurnSteering,
				Message:        llm.User("focus on the tests"),
				Timestamp:      time.Unix(1_700_000_000, 0).UTC(),
				SteeringSource: "user",
			},
			turnID:     "turn_1",
			turnIndex:  1,
			wantSource: "user",
		},
		{
			name: "system_source",
			turn: schema.Turn{
				Kind:      schema.TurnSteering,
				Message:   llm.User("<SYSTEM-REMINDER>nudge</SYSTEM-REMINDER>"),
				Timestamp: time.Unix(1_700_000_000, 0).UTC(),
			},
			turnID:     "turn_2",
			turnIndex:  2,
			wantSource: "",
		},
		{
			name: "tasks_done_kind",
			turn: func() schema.Turn {
				turn := schema.NewTurn(schema.TurnSteering, llm.User("done"))
				turn.SteeringKind = events.SteeringKindTasksDone
				return turn
			}(),
			turnID:    "turn_0",
			turnIndex: 0,
			wantKind:  string(events.SteeringKindTasksDone),
		},
		{
			name: "interrupted_direct_kind",
			turn: func() schema.Turn {
				turn := schema.NewTurn(schema.TurnSteering, llm.User("<SYSTEM-REMINDER>The user interrupted the previous turn before it completed.</SYSTEM-REMINDER>"))
				turn.SteeringKind = events.SteeringKindInterrupted
				return turn
			}(),
			turnID:    "turn_0",
			turnIndex: 0,
			wantKind:  string(events.SteeringKindInterrupted),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items, _ := ProjectTurnParts(tc.turnID, tc.turnIndex, tc.turn, NewToolCallRegistry(), nil, nil)
			if len(items) != 1 || items[0].Type != "steering" {
				t.Fatalf("items = %+v, want one steering item", items)
			}
			if items[0].Source != tc.wantSource {
				t.Fatalf("item.Source = %q, want %q", items[0].Source, tc.wantSource)
			}
			if items[0].SteeringKind != tc.wantKind {
				t.Fatalf("SteeringKind = %q, want %q", items[0].SteeringKind, tc.wantKind)
			}
		})
	}
}

func TestProjectTurnMapsThinking(t *testing.T) {
	for _, tc := range []struct {
		name              string
		parts             []llm.ContentPart
		wantReasoningText string
		wantNonEmpty      bool
	}{
		{
			name: "thinking_text",
			parts: []llm.ContentPart{
				{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "Let me plan this out."}},
				{Kind: llm.ContentText, Text: "The answer is 42."},
			},
			wantReasoningText: "Let me plan this out.",
		},
		{
			name: "redacted_thinking",
			parts: []llm.ContentPart{
				{Kind: llm.ContentRedThinking, Thinking: &llm.ThinkingData{Redacted: true}},
				{Kind: llm.ContentText, Text: "The answer is 42."},
			},
			wantNonEmpty: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items, _ := ProjectTurnParts("turn_1", 1, schema.Turn{
				Kind:    schema.TurnAssistant,
				Message: llm.Message{Content: tc.parts},
			}, NewToolCallRegistry(), nil, nil)
			if len(items) != 2 {
				t.Fatalf("items = %+v, want 2 items", items)
			}
			if items[0].Type != "reasoning" || (tc.wantNonEmpty && items[0].Text == "") || (!tc.wantNonEmpty && items[0].Text != tc.wantReasoningText) {
				t.Fatalf("reasoning item = %+v, want text %q nonEmpty=%v", items[0], tc.wantReasoningText, tc.wantNonEmpty)
			}
			if items[1].Type != "agentMessage" || items[1].Text != "The answer is 42." {
				t.Fatalf("agent message item = %+v", items[1])
			}
		})
	}
}

func TestProjectTurnRendersMarker(t *testing.T) {
	for _, tc := range []struct {
		name          string
		turn          schema.Turn
		wantNil       bool
		wantText      string
		wantEventKind appwire.ThreadItemEventKind
	}{
		{
			name: "model_switch",
			turn: schema.Turn{
				Kind:    schema.TurnModelSwitch,
				Message: llm.System("Switched model: openai/gpt-5.4 → anthropic/claude-opus-4-6"),
			},
			wantText:      "Switched model: openai/gpt-5.4 → anthropic/claude-opus-4-6",
			wantEventKind: appwire.ThreadItemEventKindModelSwitch,
		},
		{
			name:    "model_switch_blank",
			turn:    schema.Turn{Kind: schema.TurnModelSwitch, Message: llm.System("   ")},
			wantNil: true,
		},
		{
			name: "environment",
			turn: schema.Turn{
				Kind:    schema.TurnEnvironment,
				Message: llm.User("<environment_context>\ncwd: \"/tmp\"\n</environment_context>"),
			},
			wantText:      "<environment_context>\ncwd: \"/tmp\"\n</environment_context>",
			wantEventKind: appwire.ThreadItemEventKindEnvironment,
		},
		{
			name:    "environment_blank",
			turn:    schema.Turn{Kind: schema.TurnEnvironment, Message: llm.User("   ")},
			wantNil: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, _ := ProjectTurnParts("turn_9", 9, tc.turn, NewToolCallRegistry(), nil, nil)
			if tc.wantNil {
				if out != nil {
					t.Fatalf("items = %+v, want nil for blank marker text", out)
				}
				return
			}
			if len(out) != 1 {
				t.Fatalf("items = %+v, want exactly one", out)
			}
			item := out[0]
			if item.Type != "systemMessage" || item.TurnID != "turn_9" || item.TranscriptEntryIndex != 9 {
				t.Fatalf("item = %+v, want systemMessage at turn_9/9", item)
			}
			if item.Text != tc.wantText || item.Status != appwire.TurnStatusCompleted || item.EventKind != tc.wantEventKind {
				t.Fatalf("item = %+v, want text %q status completed eventKind %q", item, tc.wantText, tc.wantEventKind)
			}
		})
	}
}

func TestProjectTurnCommunicateEcho(t *testing.T) {
	mkAssistantTurn := func(text, communicate string) schema.Turn {
		return schema.Turn{
			Kind: schema.TurnAssistant,
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentText, Text: text},
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
						ID:        "c1",
						Name:      "communicate",
						Arguments: json.RawMessage(`{"message":` + mustJSON(communicate) + `}`),
					}},
				},
			},
		}
	}
	mkResultTurn := func(callID string) schema.Turn {
		return schema.Turn{
			Kind: schema.TurnToolResults,
			Message: llm.Message{Content: []llm.ContentPart{{
				Kind: llm.ContentToolResult,
				ToolResult: &llm.ToolResultData{
					ToolCallID: callID,
					Name:       "communicate",
					IsError:    false,
				},
			}}},
		}
	}
	for _, tc := range []struct {
		name                          string
		assistantText, communicate    string
		assistantTurnID, resultTurnID string
		want                          []string
	}{
		{name: "same_turn_echo_suppressed", assistantText: "Done.", communicate: "Done.", assistantTurnID: "t1", resultTurnID: "t1", want: []string{"Done."}},
		{name: "distinct_keeps_both", assistantText: "Working...", communicate: "All set.", assistantTurnID: "t3", resultTurnID: "t3", want: []string{"Working...", "All set."}},
		{name: "cross_turn_echo_kept", assistantText: "Done.", communicate: "Done.", assistantTurnID: "t5", resultTurnID: "t6", want: []string{"Done.", "Done."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := NewToolCallRegistry()
			items, _ := ProjectTurnParts(tc.assistantTurnID, 0, mkAssistantTurn(tc.assistantText, tc.communicate), reg, nil, nil)
			result, _ := ProjectTurnParts(tc.resultTurnID, 1, mkResultTurn("c1"), reg, nil, nil)
			items = append(items, result...)
			var got []string
			for _, it := range items {
				if it.Type == "agentMessage" {
					got = append(got, it.Text)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("agentMessages = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestProjectTurnCallArguments(t *testing.T) {
	for _, tc := range []struct {
		name         string
		callID       string
		toolName     string
		arguments    []byte
		rawArguments string
		wantArgs     string
		wantDesc     string
	}{
		{
			name:         "rejected_raw_arguments",
			callID:       "call_rejected",
			toolName:     "shell",
			arguments:    []byte(`{}`),
			rawArguments: `{command: "ls", }`,
			wantArgs:     `{command: "ls", }`,
			wantDesc:     "",
		},
		{
			name:      "well_formed_call",
			callID:    "call_ok",
			toolName:  "read_file",
			arguments: []byte(`{"path":"README.md","intent":"inspect docs"}`),
			wantArgs:  `{"path":"README.md","intent":"inspect docs"}`,
			wantDesc:  "inspect docs",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items, _ := ProjectTurnParts("turn_1", 1, schema.Turn{
				Kind: schema.TurnAssistant,
				Message: llm.Message{Content: []llm.ContentPart{{
					Kind: llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{
						ID:           tc.callID,
						Name:         tc.toolName,
						Arguments:    tc.arguments,
						RawArguments: tc.rawArguments,
					},
				}}},
			}, NewToolCallRegistry(), nil, nil)
			if len(items) != 1 {
				t.Fatalf("items = %+v, want 1 item", items)
			}
			if items[0].ArgumentsJSON != tc.wantArgs {
				t.Fatalf("ArgumentsJSON = %q, want %q", items[0].ArgumentsJSON, tc.wantArgs)
			}
			if items[0].Description != tc.wantDesc {
				t.Fatalf("Description = %q, want %q", items[0].Description, tc.wantDesc)
			}
		})
	}
}

func toolResultTurn(result *llm.ToolResultData) schema.Turn {
	return schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Content: []llm.ContentPart{{
			Kind:       llm.ContentToolResult,
			ToolResult: result,
		}}},
	}
}

// TestProjectTurnToolResults covers result-side projection: status, error,
// PrevalOnly, exit code, output images, retained tool state, and the
// display_html snapshot metadata whitelist.
func TestProjectTurnToolResults(t *testing.T) {
	type row struct {
		name         string
		turnID       string
		turnIndex    int
		result       *llm.ToolResultData
		registry     *ToolCallRegistry
		outputImages OutputImageProjector
		check        func(t *testing.T, done []appwire.ThreadItem)
	}
	for _, tc := range []row{
		{
			name:      "failed_status_on_errored_result",
			turnID:    "turn_2",
			turnIndex: 2,
			result: &llm.ToolResultData{
				ToolCallID: "call_fail",
				Name:       "shell",
				Content:    "boom",
				IsError:    true,
			},
			check: func(t *testing.T, done []appwire.ThreadItem) {
				if len(done) != 1 {
					t.Fatalf("items=%+v, want 1", done)
				}
				if done[0].Status != appwire.TurnStatusFailed {
					t.Fatalf("errored tool result Status=%q, want %q", done[0].Status, appwire.TurnStatusFailed)
				}
				if done[0].Error != "boom" {
					t.Fatalf("errored tool result Error=%q, want %q", done[0].Error, "boom")
				}
			},
		},
		{
			name:      "completed_status_on_successful_result",
			turnID:    "turn_2",
			turnIndex: 2,
			result: &llm.ToolResultData{
				ToolCallID: "call_ok",
				Name:       "shell",
				Content:    "ok",
			},
			check: func(t *testing.T, done []appwire.ThreadItem) {
				if len(done) != 1 {
					t.Fatalf("items=%+v, want 1", done)
				}
				if done[0].Status != appwire.TurnStatusCompleted {
					t.Fatalf("successful tool result Status=%q, want %q", done[0].Status, appwire.TurnStatusCompleted)
				}
			},
		},
		{
			name:      "preval_only_survives_reload",
			turnID:    "turn_2",
			turnIndex: 2,
			result: &llm.ToolResultData{
				ToolCallID: "call_bad",
				Name:       "ask_user",
				Content:    "missing required field: header",
				IsError:    true,
				PrevalOnly: true,
			},
			check: func(t *testing.T, done []appwire.ThreadItem) {
				if len(done) != 1 {
					t.Fatalf("items=%+v, want 1", done)
				}
				if !done[0].PrevalOnly {
					t.Fatal("expected PrevalOnly to survive reload")
				}
			},
		},
		{
			name:      "preval_only_omitted_on_real_failure",
			turnID:    "turn_2",
			turnIndex: 2,
			result: &llm.ToolResultData{
				ToolCallID: "call_fail",
				Name:       "shell",
				Content:    "boom",
				IsError:    true,
			},
			check: func(t *testing.T, done []appwire.ThreadItem) {
				if len(done) != 1 {
					t.Fatalf("items=%+v, want 1", done)
				}
				if done[0].PrevalOnly {
					t.Fatal("a real execution failure must not carry PrevalOnly after reload")
				}
			},
		},
		{
			name:      "maps_tool_result_exit_code",
			turnID:    "turn_2",
			turnIndex: 2,
			result: &llm.ToolResultData{
				ToolCallID: "call_shell",
				Name:       "shell",
				Content:    "ok",
				ToolState:  json.RawMessage(`{"type":"shell","status":"completed","exit_code":1}`),
			},
			check: func(t *testing.T, done []appwire.ThreadItem) {
				if len(done) != 1 || done[0].ExitCode == nil || *done[0].ExitCode != 1 {
					t.Fatalf("tool result ExitCode=%v, want *1", done[0].ExitCode)
				}
			},
		},
		{
			name:      "maps_tool_result_zero_exit_code",
			turnID:    "turn_2",
			turnIndex: 2,
			result: &llm.ToolResultData{
				ToolCallID: "call_shell_zero",
				Name:       "shell",
				Content:    "ok",
				ToolState:  json.RawMessage(`{"type":"shell","status":"completed","exit_code":0}`),
			},
			check: func(t *testing.T, done []appwire.ThreadItem) {
				if len(done) != 1 || done[0].ExitCode == nil {
					t.Fatalf("tool result ExitCode=nil, want a non-nil pointer to 0 (present-and-zero, not absent)")
				}
				if *done[0].ExitCode != 0 {
					t.Fatalf("tool result ExitCode=%v, want *0", *done[0].ExitCode)
				}
			},
		},
		{
			name:      "omits_exit_code_for_non_shell_tool_state",
			turnID:    "turn_2",
			turnIndex: 2,
			result: &llm.ToolResultData{
				ToolCallID: "call_read",
				Name:       "read_file",
				Content:    "ok",
				ToolState:  json.RawMessage(`{"job_id":"job_1"}`),
			},
			check: func(t *testing.T, done []appwire.ThreadItem) {
				if len(done) != 1 || done[0].ExitCode != nil {
					t.Fatalf("tool result ExitCode=%v, want nil for a non-shell ToolState", done[0].ExitCode)
				}
			},
		},
		{
			name:      "projects_tool_result_output_images",
			turnID:    "turn_1",
			turnIndex: 1,
			result: &llm.ToolResultData{
				ToolCallID:     "call_img",
				Name:           "screenshot",
				Content:        "captured image",
				ImageData:      []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'},
				ImageMediaType: "image/png",
			},
			outputImages: func(result *llm.ToolResultData) []appwire.OutputImage {
				if result == nil || len(result.ImageData) == 0 {
					return nil
				}
				return []appwire.OutputImage{{
					Source:    "tool-result",
					Name:      result.Name,
					MediaType: result.ImageMediaType,
					Size:      int64(len(result.ImageData)),
					SHA:       "sha-img",
					URL:       "/s/01IMG/images/sha-img",
				}}
			},
			check: func(t *testing.T, items []appwire.ThreadItem) {
				if len(items) != 1 || items[0].Type != "commandExecution" {
					t.Fatalf("items=%+v", items)
				}
				if len(items[0].OutputImages) != 1 || items[0].OutputImages[0].SHA != "sha-img" || items[0].OutputImages[0].URL != "/s/01IMG/images/sha-img" {
					t.Fatalf("OutputImages=%+v", items[0].OutputImages)
				}
			},
		},
		{
			name:      "preserves_delegate_tool_state",
			turnID:    "turn_1",
			turnIndex: 1,
			result: &llm.ToolResultData{
				ToolCallID: "call_delegate",
				Name:       "delegate",
				Content:    `{"job_id":"job_A","delegate_id":"dlg_A","status":"running","task":"inspect billing","transcript_ref":"local:child"}`,
				ToolState:  json.RawMessage(`{"job_id":"job_A","delegate_id":"dlg_A","status":"running","task":"inspect billing","transcript_ref":"local:child"}`),
			},
			registry: &ToolCallRegistry{Names: map[string]string{"call_delegate": "delegate"}},
			check: func(t *testing.T, items []appwire.ThreadItem) {
				if len(items) != 1 || items[0].Type != "commandExecution" || items[0].CallID != "call_delegate" {
					t.Fatalf("items=%+v", items)
				}
				if !strings.Contains(string(items[0].Raw), `"delegate_id":"dlg_A"`) || !strings.Contains(string(items[0].Raw), `"transcript_ref":"local:child"`) {
					t.Fatalf("delegate raw = %s", items[0].Raw)
				}
			},
		},
		{
			name:      "display_html_projects_only_snapshot_metadata",
			turnID:    "turn",
			turnIndex: 2,
			result: &llm.ToolResultData{
				ToolCallID: "call",
				Name:       "display_html",
				Content:    "private",
				ToolState:  json.RawMessage(`{"version":1,"display_id":"id","snapshot_ref":"html:id","path":"a.html","blob_oid":"oid","size_bytes":0,"source":"private"}`),
			},
			check: func(t *testing.T, done []appwire.ThreadItem) {
				if len(done) != 1 || done[0].Output != "" || string(done[0].Raw) != `{"version":1,"display_id":"id","snapshot_ref":"html:id","path":"a.html","blob_oid":"oid","size_bytes":0}` {
					t.Fatalf("items = %+v", done)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := tc.registry
			if registry == nil {
				registry = NewToolCallRegistry()
			}
			done, _ := ProjectTurnParts(tc.turnID, tc.turnIndex, toolResultTurn(tc.result), registry, nil, tc.outputImages)
			tc.check(t, done)
		})
	}
}

// TestProjectTurnToolCalls covers assistant tool-call projection and its
// result pairing: tool-only rounds, description and output mapping,
// timestamps, and suppression of intent on oversized valid JSON.
func TestProjectTurnToolCalls(t *testing.T) {
	start := time.Unix(1_700_000_000, 0).UTC()
	end := start.Add(3 * time.Second)
	type row struct {
		name  string
		turns func() []schema.Turn
		check func(t *testing.T, items [][]appwire.ThreadItem)
	}
	for _, tc := range []row{
		{
			name: "tool_only_assistant_turn_has_no_agent_message",
			turns: func() []schema.Turn {
				return []schema.Turn{{
					Kind: schema.TurnAssistant,
					Message: llm.Message{Content: []llm.ContentPart{
						{Kind: llm.ContentText, Text: ""},
						{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
							ID:        "call_read",
							Name:      "read_file",
							Arguments: []byte(`{"path":"README.md"}`),
						}},
					}},
				}}
			},
			check: func(t *testing.T, items [][]appwire.ThreadItem) {
				got := items[0]
				if len(got) != 1 || got[0].Type != "commandExecution" {
					t.Fatalf("items=%+v, want only the tool call", got)
				}
			},
		},
		{
			name: "maps_tool_calls_and_results",
			turns: func() []schema.Turn {
				return []schema.Turn{
					{
						Kind: schema.TurnAssistant,
						Message: llm.Message{Content: []llm.ContentPart{{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "call_read",
								Name:      "read_file",
								Arguments: []byte(`{"path":"README.md","intent":"inspect docs"}`),
							},
						}}},
					},
					toolResultTurn(&llm.ToolResultData{
						ToolCallID: "call_read",
						Content:    "ok",
						ToolState:  json.RawMessage(`{"job_id":"job_1"}`),
					}),
				}
			},
			check: func(t *testing.T, items [][]appwire.ThreadItem) {
				start, done := items[0], items[1]
				if len(start) != 1 || start[0].Type != "commandExecution" || start[0].Description != "inspect docs" {
					t.Fatalf("tool start=%+v", start)
				}
				if len(done) != 1 || done[0].ToolName != "read_file" || done[0].Output != "ok" {
					t.Fatalf("tool result=%+v", done)
				}
				if string(done[0].Raw) != `{"job_id":"job_1"}` {
					t.Fatalf("tool result Raw = %s, want tool_state", done[0].Raw)
				}
			},
		},
		{
			name: "stamps_tool_item_timestamps",
			turns: func() []schema.Turn {
				result := toolResultTurn(&llm.ToolResultData{
					ToolCallID: "call_read",
					Content:    "ok",
				})
				result.Timestamp = end
				return []schema.Turn{
					{
						Kind:      schema.TurnAssistant,
						Timestamp: start,
						Message: llm.Message{Content: []llm.ContentPart{{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "call_read",
								Name:      "read_file",
								Arguments: []byte(`{"path":"README.md"}`),
							},
						}}},
					},
					result,
					{
						Kind: schema.TurnAssistant,
						Message: llm.Message{Content: []llm.ContentPart{{
							Kind: llm.ContentToolCall,
							ToolCall: &llm.ToolCallData{
								ID:        "call_notime",
								Name:      "read_file",
								Arguments: []byte(`{"path":"x"}`),
							},
						}}},
					},
				}
			},
			check: func(t *testing.T, items [][]appwire.ThreadItem) {
				call, result, noTime := items[0], items[1], items[2]
				if len(call) != 1 || call[0].Type != "commandExecution" {
					t.Fatalf("tool start items=%+v", call)
				}
				if call[0].StartedAt == nil || *call[0].StartedAt != start.UnixMilli() {
					t.Fatalf("tool call item StartedAt=%v, want %d (entry timestamp)", call[0].StartedAt, start.UnixMilli())
				}
				if len(result) != 1 || result[0].Type != "commandExecution" {
					t.Fatalf("tool result items=%+v", result)
				}
				if result[0].CompletedAt == nil || *result[0].CompletedAt != end.UnixMilli() {
					t.Fatalf("tool result item CompletedAt=%v, want %d (entry timestamp)", result[0].CompletedAt, end.UnixMilli())
				}
				if len(noTime) != 1 || noTime[0].StartedAt != nil {
					t.Fatalf("zero-timestamp tool call item StartedAt=%v, want nil", noTime[0].StartedAt)
				}
			},
		},
		{
			name: "oversized_valid_json_suppresses_intent",
			turns: func() []schema.Turn {
				large := strings.Repeat("x", 2*1024*1024+10)
				oversizedArgs := []byte(`{"intent":"secret","bar":"` + large + `"}`)
				return []schema.Turn{{
					Kind: schema.TurnAssistant,
					Message: llm.Message{Content: []llm.ContentPart{{
						Kind: llm.ContentToolCall,
						ToolCall: &llm.ToolCallData{
							ID:           "call_oversized",
							Name:         "widget",
							Arguments:    oversizedArgs,
							RawArguments: "",
						},
					}}},
				}}
			},
			check: func(t *testing.T, items [][]appwire.ThreadItem) {
				for _, item := range items[0] {
					if item.Description != "" {
						t.Errorf("oversized valid JSON must suppress intent (Description=%q), got item: %+v", item.Description, item)
					}
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			toolNames := NewToolCallRegistry()
			var items [][]appwire.ThreadItem
			for i, turn := range tc.turns() {
				projected, _ := ProjectTurnParts(fmt.Sprintf("turn_%d", i+1), i+1, turn, toolNames, nil, nil)
				items = append(items, projected)
			}
			tc.check(t, items)
		})
	}
}

// TestProjectTurnCommunicate covers reload rendering of communicate results:
// repaired deliveries, the raw-bytes fallback, rejected and runtime-failed
// calls, omitted result names, and string-valued output normalization.
func TestProjectTurnCommunicate(t *testing.T) {
	type row struct {
		name    string
		callID  string
		rawArgs string
		result  *llm.ToolResultData
		check   func(t *testing.T, assistantItems, resultItems []appwire.ThreadItem)
	}
	for _, tc := range []row{
		{
			name:    "repaired_communicate_renders_delivered_message",
			callID:  "call_comm_healed",
			rawArgs: `{message: "hello"}`,
			result: &llm.ToolResultData{
				ToolCallID: "call_comm_healed",
				Name:       "communicate",
				IsError:    false,
			},
			check: func(t *testing.T, assistantItems, resultItems []appwire.ThreadItem) {
				if len(assistantItems) != 0 {
					t.Fatalf("want 0 items from assistant turn (raw bytes deferred to result), got %d: %+v", len(assistantItems), assistantItems)
				}
				if len(resultItems) != 1 {
					t.Fatalf("want 1 item (agentMessage with healed message), got %d: %+v", len(resultItems), resultItems)
				}
				if resultItems[0].Type != "agentMessage" {
					t.Fatalf("Type = %q, want agentMessage", resultItems[0].Type)
				}
				if resultItems[0].Text != "hello" {
					t.Errorf("Text = %q, want %q (the healed message, not the raw bytes)", resultItems[0].Text, "hello")
				}
				if resultItems[0].CallID != "call_comm_healed" {
					t.Errorf("CallID = %q, want %q (the originating call)", resultItems[0].CallID, "call_comm_healed")
				}
			},
		},
		{
			name:    "healed_communicate_without_recoverable_message_renders_raw_bytes",
			callID:  "call_comm_unrecoverable",
			rawArgs: `{foo: "bar"}`,
			result: &llm.ToolResultData{
				ToolCallID: "call_comm_unrecoverable",
				Name:       "communicate",
				IsError:    false,
			},
			check: func(t *testing.T, assistantItems, resultItems []appwire.ThreadItem) {
				if len(assistantItems) != 0 {
					t.Fatalf("want 0 items from assistant turn (raw bytes deferred to result), got %d: %+v", len(assistantItems), assistantItems)
				}
				if len(resultItems) != 1 {
					t.Fatalf("want 1 item (agentMessage with the raw-arguments fallback), got %d: %+v", len(resultItems), resultItems)
				}
				if resultItems[0].Type != "agentMessage" {
					t.Fatalf("Type = %q, want agentMessage", resultItems[0].Type)
				}
				if resultItems[0].Text != `{foo: "bar"}` {
					t.Errorf("Text = %q, want the raw bytes %q (mirroring the hub's fallback)", resultItems[0].Text, `{foo: "bar"}`)
				}
				if resultItems[0].CallID != "call_comm_unrecoverable" {
					t.Errorf("CallID = %q, want %q (the originating call)", resultItems[0].CallID, "call_comm_unrecoverable")
				}
			},
		},
		{
			name:    "rejected_communicate_renders_as_tool_error",
			callID:  "call_comm_rej",
			rawArgs: `{message: "hello"}`,
			result: &llm.ToolResultData{
				ToolCallID: "call_comm_rej",
				Name:       "communicate",
				IsError:    true,
				PrevalOnly: true,
			},
			check: func(t *testing.T, assistantItems, resultItems []appwire.ThreadItem) {
				if len(assistantItems) != 0 {
					t.Fatalf("want 0 items from assistant turn, got %d: %+v", len(assistantItems), assistantItems)
				}
				if len(resultItems) != 1 {
					t.Fatalf("want 1 item (commandExecution tool error), got %d: %+v", len(resultItems), resultItems)
				}
				if resultItems[0].Type != "commandExecution" {
					t.Fatalf("Type = %q, want commandExecution (not agentMessage)", resultItems[0].Type)
				}
				if resultItems[0].Status != appwire.TurnStatusFailed {
					t.Errorf("Status = %q, want %q", resultItems[0].Status, appwire.TurnStatusFailed)
				}
				if resultItems[0].ArgumentsJSON != `{message: "hello"}` {
					t.Errorf("ArgumentsJSON = %q, want %q", resultItems[0].ArgumentsJSON, `{message: "hello"}`)
				}
				if resultItems[0].ToolName != "communicate" {
					t.Errorf("ToolName = %q, want communicate", resultItems[0].ToolName)
				}
				if !resultItems[0].PrevalOnly {
					t.Error("PrevalOnly = false, want true")
				}
			},
		},
		{
			name:    "rejected_communicate_name_omitted_still_resolves",
			callID:  "call_comm_noname",
			rawArgs: `{message: "hi"}`,
			result: &llm.ToolResultData{
				ToolCallID: "call_comm_noname",
				IsError:    true,
				PrevalOnly: true,
			},
			check: func(t *testing.T, _, resultItems []appwire.ThreadItem) {
				if len(resultItems) != 1 {
					t.Fatalf("want 1 item, got %d: %+v", len(resultItems), resultItems)
				}
				if resultItems[0].Type != "commandExecution" {
					t.Fatalf("Type = %q, want commandExecution (communicate branch reached via Names map)", resultItems[0].Type)
				}
				if resultItems[0].ToolName != "communicate" {
					t.Errorf("ToolName = %q, want communicate (not raw bytes from CommRawArgs)", resultItems[0].ToolName)
				}
			},
		},
		{
			name:    "runtime_failed_communicate_does_not_show_raw_args",
			callID:  "call_comm_runtimefail",
			rawArgs: `{message: "hi"}`,
			result: &llm.ToolResultData{
				ToolCallID: "call_comm_runtimefail",
				Name:       "communicate",
				IsError:    true,
				PrevalOnly: false,
			},
			check: func(t *testing.T, _, resultItems []appwire.ThreadItem) {
				if len(resultItems) != 0 {
					t.Fatalf("want 0 items (runtime failure must not surface raw args), got %d: %+v", len(resultItems), resultItems)
				}
			},
		},
		{
			name:    "healed_communicate_string_output_renders_message",
			callID:  "call_comm_str_out",
			rawArgs: `{output: "{\"message\":\"hello\"}"}`,
			result: &llm.ToolResultData{
				ToolCallID: "call_comm_str_out",
				Name:       "communicate",
				IsError:    false,
			},
			check: func(t *testing.T, _, resultItems []appwire.ThreadItem) {
				if len(resultItems) != 1 {
					t.Fatalf("want 1 item (agentMessage with promoted message), got %d: %+v", len(resultItems), resultItems)
				}
				if resultItems[0].Type != "agentMessage" {
					t.Fatalf("Type = %q, want agentMessage", resultItems[0].Type)
				}
				if resultItems[0].Text != "hello" {
					t.Errorf("Text = %q, want %q (output string promoted and message extracted)", resultItems[0].Text, "hello")
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg := NewToolCallRegistry()
			assistantItems, _ := ProjectTurnParts("turn_1", 1, schema.Turn{
				Kind: schema.TurnAssistant,
				Message: llm.Message{Content: []llm.ContentPart{{
					Kind: llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{
						ID:           tc.callID,
						Name:         "communicate",
						Arguments:    []byte(`{}`),
						RawArguments: tc.rawArgs,
					},
				}}},
			}, reg, nil, nil)
			resultItems, _ := ProjectTurnParts("turn_2", 2, toolResultTurn(tc.result), reg, nil, nil)
			tc.check(t, assistantItems, resultItems)
		})
	}
}
