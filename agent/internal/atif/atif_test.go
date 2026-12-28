package atif

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// testHeader builds the transcript.Header the ATIF conversion tests carry:
// the given session id, model, build version and profile id.
func testHeader(session, model, build, profile string) transcript.Header {
	return transcript.Header{SessionID: session, Model: model, BuildVersion: build, ProfileID: profile}
}

// testEntries wraps turns as the ordered transcript entries the ATIF
// conversion tests feed to Convert.
func testEntries(turns ...schema.Turn) []transcript.Entry {
	entries := make([]transcript.Entry, len(turns))
	for i, turn := range turns {
		entries[i] = transcript.Entry{Kind: "entry", Seq: i, Turn: turn}
	}
	return entries
}

// toolCallContent builds an assistant tool-call content part for tests.
func toolCallContent(id, name, arguments string) llm.ContentPart {
	return llm.ContentPart{
		Kind:     llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{ID: id, Name: name, Arguments: json.RawMessage(arguments)},
	}
}

// toolResultContent builds a tool-result content part for tests.
func toolResultContent(id, content string, durationMS int64, isError bool) llm.ContentPart {
	return llm.ContentPart{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID: id,
			Content:    content,
			IsError:    isError,
			DurationMS: durationMS,
		},
	}
}

// foldCopy marks a turn as a compaction fold copy of the entry ordinal it
// copies.
func foldCopy(turn schema.Turn, ordinal uint64) schema.Turn {
	turn.OriginalOrdinal = &ordinal
	return turn
}

func TestConvertToATIF_SimpleConversation(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	header := transcript.Header{
		SessionID:    "sess-001",
		Model:        "gpt-5.3-codex",
		BuildVersion: "v0.1.0-abc1234",
		ProfileID:    "openai",
		WorkingDir:   "/app",
		CreatedAt:    ts,
	}

	entries := testEntries(
		schema.Turn{
			Kind:      schema.TurnUserInput,
			Message:   llm.User("Hello, world!"),
			Timestamp: ts,
		},
		schema.Turn{
			Kind:      schema.TurnAssistant,
			Message:   llm.Assistant("Hi there! How can I help?"),
			Timestamp: ts.Add(2 * time.Second),
			Usage: llm.Usage{
				InputTokens:  100,
				OutputTokens: 50,
			},
		},
	)

	traj := Convert(header, entries, Options{})

	// --- Root trajectory fields ---
	if traj.SchemaVersion != "ATIF-v1.7" {
		t.Errorf("SchemaVersion = %q, want %q", traj.SchemaVersion, "ATIF-v1.7")
	}
	if traj.SessionID != "sess-001" {
		t.Errorf("SessionID = %q, want %q", traj.SessionID, "sess-001")
	}

	// --- Agent fields ---
	if traj.Agent.Name != "evener" {
		t.Errorf("Agent.Name = %q, want %q", traj.Agent.Name, "evener")
	}
	if traj.Agent.Version != "v0.1.0-abc1234" {
		t.Errorf("Agent.Version = %q, want %q", traj.Agent.Version, "v0.1.0-abc1234")
	}
	if traj.Agent.ModelName != "gpt-5.3-codex" {
		t.Errorf("Agent.ModelName = %q, want %q", traj.Agent.ModelName, "gpt-5.3-codex")
	}
	if traj.Agent.Extra == nil {
		t.Fatal("Agent.Extra is nil")
	}
	if traj.Agent.Extra["profile_id"] != "openai" {
		t.Errorf("Agent.Extra[profile_id] = %v, want %q", traj.Agent.Extra["profile_id"], "openai")
	}

	// --- Steps ---
	if len(traj.Steps) != 2 {
		t.Fatalf("len(Steps) = %d, want 2", len(traj.Steps))
	}

	// Step 1: user
	s1 := traj.Steps[0]
	if s1.StepID != 1 {
		t.Errorf("Step[0].StepID = %d, want 1", s1.StepID)
	}
	if s1.Source != "user" {
		t.Errorf("Step[0].Source = %q, want %q", s1.Source, "user")
	}
	if s1.Message != "Hello, world!" {
		t.Errorf("Step[0].Message = %q, want %q", s1.Message, "Hello, world!")
	}
	if s1.Timestamp != "2026-03-01T10:00:00Z" {
		t.Errorf("Step[0].Timestamp = %q, want %q", s1.Timestamp, "2026-03-01T10:00:00Z")
	}
	if s1.Extra == nil {
		t.Error("Step[0].Extra is nil")
	}

	// Step 2: agent
	s2 := traj.Steps[1]
	if s2.StepID != 2 {
		t.Errorf("Step[1].StepID = %d, want 2", s2.StepID)
	}
	if s2.Source != "agent" {
		t.Errorf("Step[1].Source = %q, want %q", s2.Source, "agent")
	}
	if s2.Message != "Hi there! How can I help?" {
		t.Errorf("Step[1].Message = %q, want %q", s2.Message, "Hi there! How can I help?")
	}
	if s2.Timestamp != "2026-03-01T10:00:02Z" {
		t.Errorf("Step[1].Timestamp = %q, want %q", s2.Timestamp, "2026-03-01T10:00:02Z")
	}
	if s2.Metrics == nil {
		t.Fatal("Step[1].Metrics is nil")
	}
	if s2.Metrics.PromptTokens != 100 {
		t.Errorf("Step[1].Metrics.PromptTokens = %d, want 100", s2.Metrics.PromptTokens)
	}
	if s2.Metrics.CompletionTokens != 50 {
		t.Errorf("Step[1].Metrics.CompletionTokens = %d, want 50", s2.Metrics.CompletionTokens)
	}

	// --- FinalMetrics ---
	if traj.FinalMetrics == nil {
		t.Fatal("FinalMetrics is nil")
	}
	if traj.FinalMetrics.TotalPromptTokens != 100 {
		t.Errorf("FinalMetrics.TotalPromptTokens = %d, want 100", traj.FinalMetrics.TotalPromptTokens)
	}
	if traj.FinalMetrics.TotalCompletionTokens != 50 {
		t.Errorf("FinalMetrics.TotalCompletionTokens = %d, want 50", traj.FinalMetrics.TotalCompletionTokens)
	}
	if traj.FinalMetrics.TotalSteps != 2 {
		t.Errorf("FinalMetrics.TotalSteps = %d, want 2", traj.FinalMetrics.TotalSteps)
	}

	// --- Root Extra ---
	if traj.Extra == nil {
		t.Fatal("Extra is nil")
	}
	if traj.Extra["working_dir"] != "/app" {
		t.Errorf("Extra[working_dir] = %v, want %q", traj.Extra["working_dir"], "/app")
	}

	// --- JSON round-trip: Extra maps should not be null ---
	data, err := json.Marshal(traj)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	// Step extras should be objects, not null
	steps := raw["steps"].([]any)
	for i, step := range steps {
		stepMap := step.(map[string]any)
		if stepMap["extra"] == nil {
			t.Errorf("Step[%d].extra is null in JSON", i)
		}
	}
}

func TestConvertToATIF_AttentionResolutionIsTransparentToToolRound(t *testing.T) {
	t.Parallel()
	const (
		callID      = "call-through-private-marker"
		attentionID = "private-attention-id"
	)
	marker := schema.NewTurn(schema.TurnAttentionResolution, llm.System("Attention resolved."))
	marker.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: attentionID, Disposition: "consumed"}
	entries := testEntries(
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{
			Kind:     llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{ID: callID, Name: "probe", Arguments: json.RawMessage(`{"value":"visible"}`)},
		}}}),
		marker,
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(callID, "probe", "visible result", false)),
	)

	traj := Convert(transcript.Header{SessionID: "session-private-marker"}, entries, Options{})
	if len(traj.Steps) != 1 {
		t.Fatalf("steps = %#v, want one assistant/tool-result step", traj.Steps)
	}
	step := traj.Steps[0]
	if len(step.ToolCalls) != 1 || step.ToolCalls[0].ToolCallID != callID || step.Observation == nil || len(step.Observation.Results) != 1 || step.Observation.Results[0].Content != "visible result" {
		t.Fatalf("projected tool round = %#v", step)
	}
	encoded, err := json.Marshal(traj)
	if err != nil {
		t.Fatalf("marshal trajectory: %v", err)
	}
	for _, private := range []string{attentionID, "Attention resolved.", "attention_resolution"} {
		if strings.Contains(string(encoded), private) {
			t.Fatalf("ATIF leaked private resolution metadata %q: %s", private, encoded)
		}
	}
}

func TestConvertToATIF_OrphanedToolResults(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)

	header := testHeader("sess-orphan", "gpt-5.3-codex", "v0.3.0", "openai")

	// TOOL_RESULTS without a preceding ASSISTANT turn
	entries := testEntries(schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{
			Role:    llm.RoleTool,
			Content: []llm.ContentPart{toolResultContent("orphan-call-1", "orphaned result", 100, false)},
		},
		Timestamp: ts,
	})

	traj := Convert(header, entries, Options{})

	if len(traj.Steps) != 1 {
		t.Fatalf("len(Steps) = %d, want 1", len(traj.Steps))
	}

	step := traj.Steps[0]
	if step.StepID != 1 {
		t.Errorf("StepID = %d, want 1", step.StepID)
	}
	// ATIF forbids an observation on a non-agent step and requires every
	// observation source_call_id to reference a tool_call in the same step.
	// An orphaned tool result has no originating tool_call, so it is emitted as
	// an agent step with the source_call_id nulled; the original ids are kept
	// in extra for traceability.
	if step.Source != "agent" {
		t.Errorf("Source = %q, want %q", step.Source, "agent")
	}
	if step.Extra["evener_kind"] != "orphaned_tool_results" {
		t.Errorf("Extra[evener_kind] = %v, want %q", step.Extra["evener_kind"], "orphaned_tool_results")
	}
	if step.Observation == nil {
		t.Fatal("Observation is nil")
	}
	if len(step.Observation.Results) != 1 {
		t.Fatalf("len(Observation.Results) = %d, want 1", len(step.Observation.Results))
	}
	if step.Observation.Results[0].SourceCallID != "" {
		t.Errorf("Results[0].SourceCallID = %q, want empty (nulled)", step.Observation.Results[0].SourceCallID)
	}
	origIDs, ok := step.Extra["orphaned_source_call_ids"].([]string)
	if !ok {
		t.Fatalf("Extra[orphaned_source_call_ids] type = %T, want []string", step.Extra["orphaned_source_call_ids"])
	}
	if len(origIDs) != 1 || origIDs[0] != "orphan-call-1" {
		t.Errorf("Extra[orphaned_source_call_ids] = %v, want [orphan-call-1]", origIDs)
	}
	if step.Observation.Results[0].Content != "orphaned result" {
		t.Errorf("Results[0].Content = %q, want %q", step.Observation.Results[0].Content, "orphaned result")
	}

	// Duration should be captured
	durMap, ok := step.Extra["tool_durations_ms"].(map[string]int64)
	if !ok {
		t.Fatalf("Extra[tool_durations_ms] type = %T, want map[string]int64", step.Extra["tool_durations_ms"])
	}
	if durMap["orphan-call-1"] != 100 {
		t.Errorf("tool_durations_ms[orphan-call-1] = %d, want 100", durMap["orphan-call-1"])
	}
}

func TestConvertToATIF_MultiRound(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	cacheRead := 20

	header := testHeader("sess-multi", "gpt-5.3-codex", "v0.3.0", "openai")

	entries := testEntries(
		// Round 1: USER
		schema.Turn{
			Kind:      schema.TurnUserInput,
			Message:   llm.User("List files"),
			Timestamp: ts,
		},
		// Round 1: ASSISTANT with tool call
		schema.Turn{
			Kind: schema.TurnAssistant,
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentText, Text: "Listing files."},
					toolCallContent("mc-1", "shell", `{"command":"ls"}`),
				},
			},
			Timestamp: ts.Add(1 * time.Second),
			Usage: llm.Usage{
				InputTokens:     100,
				OutputTokens:    40,
				CacheReadTokens: &cacheRead,
			},
		},
		// Round 1: TOOL_RESULTS (merged with preceding ASSISTANT)
		schema.Turn{
			Kind: schema.TurnToolResults,
			Message: llm.Message{
				Role:    llm.RoleTool,
				Content: []llm.ContentPart{toolResultContent("mc-1", "main.go\ngo.mod\n", 50, false)},
			},
			Timestamp: ts.Add(2 * time.Second),
		},
		// Round 2: ASSISTANT (follow-up, no tool call)
		schema.Turn{
			Kind: schema.TurnAssistant,
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentText, Text: "Found 2 files: main.go and go.mod."},
				},
			},
			Timestamp: ts.Add(3 * time.Second),
			Usage:     llm.Usage{InputTokens: 150, OutputTokens: 25},
		},
	)

	traj := Convert(header, entries, Options{})

	// USER + ASSISTANT/TOOL_RESULTS (merged) + ASSISTANT = 3 steps
	if len(traj.Steps) != 3 {
		t.Fatalf("len(Steps) = %d, want 3", len(traj.Steps))
	}

	// Verify sequential step IDs
	for i, step := range traj.Steps {
		expected := i + 1
		if step.StepID != expected {
			t.Errorf("Steps[%d].StepID = %d, want %d", i, step.StepID, expected)
		}
	}

	// Step 1: user
	if traj.Steps[0].Source != "user" {
		t.Errorf("Steps[0].Source = %q, want %q", traj.Steps[0].Source, "user")
	}

	// Step 2: agent with tool call + observation
	s2 := traj.Steps[1]
	if s2.Source != "agent" {
		t.Errorf("Steps[1].Source = %q, want %q", s2.Source, "agent")
	}
	if len(s2.ToolCalls) != 1 {
		t.Fatalf("Steps[1] len(ToolCalls) = %d, want 1", len(s2.ToolCalls))
	}
	if s2.Observation == nil {
		t.Fatal("Steps[1].Observation is nil")
	}
	if s2.Metrics.CachedTokens != 20 {
		t.Errorf("Steps[1].Metrics.CachedTokens = %d, want 20", s2.Metrics.CachedTokens)
	}

	// Step 3: agent follow-up (no tools)
	s3 := traj.Steps[2]
	if s3.Source != "agent" {
		t.Errorf("Steps[2].Source = %q, want %q", s3.Source, "agent")
	}
	if s3.Message != "Found 2 files: main.go and go.mod." {
		t.Errorf("Steps[2].Message = %q, want follow-up text", s3.Message)
	}
	if len(s3.ToolCalls) != 0 {
		t.Errorf("Steps[2] len(ToolCalls) = %d, want 0", len(s3.ToolCalls))
	}
	if s3.Observation != nil {
		t.Errorf("Steps[2].Observation should be nil")
	}

	// FinalMetrics: totals from both assistant turns
	fm := traj.FinalMetrics
	if fm == nil {
		t.Fatal("FinalMetrics is nil")
	}
	if fm.TotalSteps != 3 {
		t.Errorf("FinalMetrics.TotalSteps = %d, want 3", fm.TotalSteps)
	}
	// Inclusive prompt tokens: 100 + 20 cache-read + 150 = 270.
	if fm.TotalPromptTokens != 270 {
		t.Errorf("FinalMetrics.TotalPromptTokens = %d, want 270 inclusive prompt tokens", fm.TotalPromptTokens)
	}
	// 40 + 25 = 65 completion tokens
	if fm.TotalCompletionTokens != 65 {
		t.Errorf("FinalMetrics.TotalCompletionTokens = %d, want 65", fm.TotalCompletionTokens)
	}
	// Only step 2 has cached tokens: 20
	if fm.TotalCachedTokens != 20 {
		t.Errorf("FinalMetrics.TotalCachedTokens = %d, want 20", fm.TotalCachedTokens)
	}
}

// TestConvertToATIF_FinalMetricsPromptWireVolume pins ATIF's inclusive prompt
// token definition: prompt_tokens / total_prompt_tokens count every prompt
// token including cached ones, and cached_tokens / total_cached_tokens are the
// cache-read subset. The cache-miss figure the exporter used to publish as
// total_prompt_tokens stays available as final_metrics.extra.cache_miss_tokens.
func TestConvertToATIF_FinalMetricsPromptWireVolume(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	cacheRead1, cacheRead2 := 500, 300
	cacheWrite, cacheWrite1h := 40, 10

	header := transcript.Header{SessionID: "sess-wire", Model: "claude-sonnet"}
	entries := testEntries(
		schema.Turn{
			Kind:      schema.TurnAssistant,
			Message:   llm.Assistant("first"),
			Timestamp: ts,
			Usage: llm.Usage{
				InputTokens:        1000,
				OutputTokens:       100,
				TotalTokens:        1650,
				CacheReadTokens:    &cacheRead1,
				CacheWriteTokens:   &cacheWrite,
				CacheWrite1hTokens: &cacheWrite1h,
			},
		},
		schema.Turn{
			Kind:      schema.TurnAssistant,
			Message:   llm.Assistant("second"),
			Timestamp: ts.Add(time.Second),
			Usage: llm.Usage{
				InputTokens:     200,
				OutputTokens:    50,
				TotalTokens:     550,
				CacheReadTokens: &cacheRead2,
			},
		},
	)

	traj := Convert(header, entries, Options{})
	fm := traj.FinalMetrics
	if fm == nil {
		t.Fatal("FinalMetrics is nil")
	}
	// Prompt totals are inclusive: cache-miss + cache-read + cache-write +
	// cache-write-1h across both steps.
	if fm.TotalPromptTokens != 2050 {
		t.Errorf("FinalMetrics.TotalPromptTokens = %d, want 2050 inclusive prompt tokens", fm.TotalPromptTokens)
	}
	if fm.TotalCompletionTokens != 150 {
		t.Errorf("FinalMetrics.TotalCompletionTokens = %d, want 150", fm.TotalCompletionTokens)
	}
	if fm.TotalCachedTokens != 800 {
		t.Errorf("FinalMetrics.TotalCachedTokens = %d, want 800 cache-read tokens (a subset of prompt)", fm.TotalCachedTokens)
	}
	// The documented non-cached split must stay non-negative and cover every
	// prompt token that was not a cache read: cache-miss plus both cache writes.
	if nonCached := fm.TotalPromptTokens - fm.TotalCachedTokens; nonCached != 1250 {
		t.Errorf("TotalPromptTokens - TotalCachedTokens = %d, want 1250", nonCached)
	}

	// Per-step metrics use the same inclusive definition, so the final totals
	// are the sums of the steps and cached_tokens stays a subset of
	// prompt_tokens at both levels.
	wantStepPrompt := []int{1550, 500}
	wantStepCached := []int{500, 300}
	for i, want := range wantStepPrompt {
		metrics := traj.Steps[i].Metrics
		if metrics == nil {
			t.Fatalf("Steps[%d].Metrics is nil", i)
		}
		if metrics.PromptTokens != want {
			t.Errorf("Steps[%d].Metrics.PromptTokens = %d, want %d inclusive prompt tokens", i, metrics.PromptTokens, want)
		}
		if metrics.CachedTokens != wantStepCached[i] {
			t.Errorf("Steps[%d].Metrics.CachedTokens = %d, want %d", i, metrics.CachedTokens, wantStepCached[i])
		}
		if metrics.CachedTokens > metrics.PromptTokens {
			t.Errorf("Steps[%d].Metrics.CachedTokens = %d exceeds PromptTokens %d", i, metrics.CachedTokens, metrics.PromptTokens)
		}
	}

	// The cache-miss split and the #4562 aliases are reported as their own
	// final-metrics keys. prompt_wire_tokens is now the same number as
	// total_prompt_tokens.
	extra := fm.Extra
	if extra == nil {
		t.Fatal("FinalMetrics.Extra is nil; want cache_miss_tokens, cache_read_tokens and prompt_wire_tokens")
	}
	if got := extra["cache_miss_tokens"]; got != 1200 {
		t.Errorf("FinalMetrics.Extra[cache_miss_tokens] = %v, want 1200", got)
	}
	if got := extra["cache_read_tokens"]; got != 800 {
		t.Errorf("FinalMetrics.Extra[cache_read_tokens] = %v, want 800", got)
	}
	if got := extra["prompt_wire_tokens"]; got != 2050 {
		t.Errorf("FinalMetrics.Extra[prompt_wire_tokens] = %v, want 2050", got)
	}

	// The exported JSON carries the same values under final_metrics.
	data, err := json.Marshal(traj)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var raw struct {
		FinalMetrics struct {
			TotalPromptTokens int            `json:"total_prompt_tokens"`
			TotalCachedTokens int            `json:"total_cached_tokens"`
			Extra             map[string]int `json:"extra"`
		} `json:"final_metrics"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if raw.FinalMetrics.TotalPromptTokens != 2050 || raw.FinalMetrics.TotalCachedTokens != 800 {
		t.Errorf("JSON final_metrics = %+v, want prompt 2050 and cached 800", raw.FinalMetrics)
	}
	if raw.FinalMetrics.Extra["cache_miss_tokens"] != 1200 || raw.FinalMetrics.Extra["cache_read_tokens"] != 800 || raw.FinalMetrics.Extra["prompt_wire_tokens"] != 2050 {
		t.Errorf("JSON final_metrics.extra = %v, want cache_miss_tokens 1200, cache_read_tokens 800 and prompt_wire_tokens 2050", raw.FinalMetrics.Extra)
	}

	// A trajectory with no usage reports explicit zeros rather than omitting
	// the keys, so an absent key always means an older exporter.
	empty := Convert(header, nil, Options{})
	if empty.FinalMetrics == nil || empty.FinalMetrics.Extra == nil {
		t.Fatal("empty trajectory FinalMetrics.Extra is nil; want explicit zero keys")
	}
	if got := empty.FinalMetrics.Extra["cache_miss_tokens"]; got != 0 {
		t.Errorf("empty trajectory cache_miss_tokens = %v, want 0", got)
	}
	if got := empty.FinalMetrics.Extra["cache_read_tokens"]; got != 0 {
		t.Errorf("empty trajectory cache_read_tokens = %v, want 0", got)
	}
	if got := empty.FinalMetrics.Extra["prompt_wire_tokens"]; got != 0 {
		t.Errorf("empty trajectory prompt_wire_tokens = %v, want 0", got)
	}
	emptyData, err := json.Marshal(empty)
	if err != nil {
		t.Fatalf("json.Marshal empty: %v", err)
	}
	var emptyRaw struct {
		FinalMetrics struct {
			Extra map[string]int `json:"extra"`
		} `json:"final_metrics"`
	}
	if err := json.Unmarshal(emptyData, &emptyRaw); err != nil {
		t.Fatalf("json.Unmarshal empty: %v", err)
	}
	for _, key := range []string{"cache_miss_tokens", "cache_read_tokens", "prompt_wire_tokens"} {
		got, ok := emptyRaw.FinalMetrics.Extra[key]
		if !ok {
			t.Errorf("empty trajectory JSON final_metrics.extra missing %q; want explicit zero", key)
			continue
		}
		if got != 0 {
			t.Errorf("empty trajectory JSON final_metrics.extra[%q] = %d, want 0", key, got)
		}
	}
}

// TestConvertToATIF_SkipsCompactionFoldCopies pins the fold-copy rule
// internal/apptranscript applies to usage totals: a compaction fold re-appends
// copies of the turns recorded during the fold after its markers, and those
// copies carry OriginalOrdinal. A trajectory has one step and one usage
// contribution per real turn, so the copies are neither steps nor spend.
func TestConvertToATIF_SkipsCompactionFoldCopies(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	cacheRead, cacheWrite := 300, 10

	assistant := schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentText, Text: "working"},
			toolCallContent("fold-call", "shell", `{"command":"ls"}`),
		}},
		Timestamp: ts.Add(time.Second),
		Usage: llm.Usage{
			InputTokens:      100,
			OutputTokens:     20,
			CacheReadTokens:  &cacheRead,
			CacheWriteTokens: &cacheWrite,
		},
	}
	results := schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			toolResultContent("fold-call", "out", 0, false),
		}},
		Timestamp: ts.Add(2 * time.Second),
	}

	// The fold copies its post-snapshot pairs after its markers, stamping each
	// with the entry ordinal it copies.
	assistantCopy := foldCopy(assistant, 2)
	resultsCopy := foldCopy(results, 3)

	entries := testEntries(
		schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("start"), Timestamp: ts},
		assistant,
		results,
		schema.Turn{Kind: schema.TurnCheckpoint, Message: llm.User("fold checkpoint"), Timestamp: ts.Add(3 * time.Second)},
		schema.Turn{Kind: schema.TurnSummary, Message: llm.User("fold summary"), Timestamp: ts.Add(4 * time.Second)},
		assistantCopy,
		resultsCopy,
		// A real turn recorded after the fold is written after the markers with
		// no OriginalOrdinal, and must survive. It also keeps the test from
		// passing for an exporter that drops everything after a marker.
		schema.Turn{
			Kind:      schema.TurnAssistant,
			Message:   llm.Assistant("after the fold"),
			Timestamp: ts.Add(5 * time.Second),
			Usage:     llm.Usage{InputTokens: 50, OutputTokens: 5},
		},
	)

	traj := Convert(transcript.Header{SessionID: "sess-fold", Model: "claude-sonnet"}, entries, Options{})

	// user, the assistant/tool-result round, checkpoint, summary, the real turn
	// after the fold. The copied assistant and tool results are not a second
	// round.
	if len(traj.Steps) != 5 {
		t.Fatalf("len(Steps) = %d, want 5 with fold copies skipped: %+v", len(traj.Steps), traj.Steps)
	}
	if got := traj.Steps[1]; got.Source != "agent" || got.Observation == nil || len(got.Observation.Results) != 1 {
		t.Fatalf("Steps[1] = %+v, want the original assistant/tool-result round", got)
	}
	if got := traj.Steps[4]; got.Message != "after the fold" || got.Metrics == nil || got.Metrics.PromptTokens != 50 {
		t.Fatalf("Steps[4] = %+v, want the unmarked turn after the fold preserved", got)
	}

	fm := traj.FinalMetrics
	if fm == nil {
		t.Fatal("FinalMetrics is nil")
	}
	if fm.TotalSteps != 5 {
		t.Errorf("FinalMetrics.TotalSteps = %d, want 5", fm.TotalSteps)
	}
	// The copy carries the same usage as its original; counting it would double
	// all three totals. Prompt is inclusive: 100 cache-miss + 300 cache-read +
	// 10 cache-write, plus the post-fold turn's 50.
	if fm.TotalPromptTokens != 460 {
		t.Errorf("FinalMetrics.TotalPromptTokens = %d, want 460 counted once", fm.TotalPromptTokens)
	}
	if fm.TotalCompletionTokens != 25 {
		t.Errorf("FinalMetrics.TotalCompletionTokens = %d, want 25 counted once", fm.TotalCompletionTokens)
	}
	if fm.TotalCachedTokens != 300 {
		t.Errorf("FinalMetrics.TotalCachedTokens = %d, want 300 counted once", fm.TotalCachedTokens)
	}
	if got := fm.Extra["cache_miss_tokens"]; got != 150 {
		t.Errorf("FinalMetrics.Extra[cache_miss_tokens] = %v, want 150 counted once", got)
	}
}

// TestConvertToATIF_SkipsFoldCopyInSplitToolRound pins the split ordering a
// fold can leave behind: the original assistant is recorded before the markers,
// its copy lands after them, and its original tool results land after the copy
// because that write queued behind the fold. Skipping the copy leaves the
// results on the existing orphaned-tool-results path, which keeps the original
// call id in extra; the copy's usage is not counted.
func TestConvertToATIF_SkipsFoldCopyInSplitToolRound(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	assistant := schema.Turn{
		Kind: schema.TurnAssistant,
		Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			toolCallContent("split-call", "shell", `{"command":"ls"}`),
		}},
		Timestamp: ts.Add(time.Second),
		Usage:     llm.Usage{InputTokens: 10, OutputTokens: 1},
	}
	assistantCopy := foldCopy(assistant, 2)
	results := schema.Turn{
		Kind: schema.TurnToolResults,
		Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			toolResultContent("split-call", "out", 0, false),
		}},
		Timestamp: ts.Add(2 * time.Second),
	}

	entries := testEntries(
		schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("start"), Timestamp: ts},
		assistant,
		schema.Turn{Kind: schema.TurnCheckpoint, Message: llm.User("fold checkpoint"), Timestamp: ts.Add(3 * time.Second)},
		schema.Turn{Kind: schema.TurnSummary, Message: llm.User("fold summary"), Timestamp: ts.Add(4 * time.Second)},
		assistantCopy,
		results,
	)

	traj := Convert(transcript.Header{SessionID: "sess-split-fold"}, entries, Options{})

	// user, the original assistant, checkpoint, summary, orphaned results. The
	// copy adds no step.
	if len(traj.Steps) != 5 {
		t.Fatalf("len(Steps) = %d, want 5 with the copy skipped: %+v", len(traj.Steps), traj.Steps)
	}
	if got := traj.Steps[1]; got.Observation != nil || len(got.ToolCalls) != 1 || got.ToolCalls[0].ToolCallID != "split-call" {
		t.Fatalf("Steps[1] = %+v, want the original assistant and no observation", got)
	}
	orphan := traj.Steps[4]
	if orphan.Extra["evener_kind"] != "orphaned_tool_results" || orphan.Observation == nil || len(orphan.Observation.Results) != 1 {
		t.Fatalf("Steps[4] = %+v, want orphaned tool results", orphan)
	}
	if got := orphan.Observation.Results[0].SourceCallID; got != "" {
		t.Errorf("orphaned result source_call_id = %q, want empty", got)
	}
	ids, ok := orphan.Extra["orphaned_source_call_ids"].([]string)
	if !ok || len(ids) != 1 || ids[0] != "split-call" {
		t.Errorf("orphaned_source_call_ids = %v, want [split-call]", orphan.Extra["orphaned_source_call_ids"])
	}
	if fm := traj.FinalMetrics; fm.TotalPromptTokens != 10 || fm.TotalCompletionTokens != 1 {
		t.Errorf("FinalMetrics = %+v, want the original turn's usage counted once", fm)
	}
}

func TestConvertToATIF_RawUsage(t *testing.T) {
	t.Parallel()
	header := transcript.Header{SessionID: "sess-raw", Model: "gpt-5.3-codex"}
	entries := testEntries(
		schema.Turn{
			Kind: schema.TurnAssistant,
			Message: llm.Message{
				Role:    llm.RoleAssistant,
				Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "hello"}},
			},
			Timestamp: time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC),
			Usage: llm.Usage{
				InputTokens:  50,
				OutputTokens: 10,
				Raw: map[string]any{
					"prompt_tokens_details": map[string]any{"cached_tokens": 25},
					"some_provider_field":   "custom_value",
				},
			},
		},
	)

	traj := Convert(header, entries, Options{})
	if len(traj.Steps) != 1 {
		t.Fatalf("len(Steps) = %d, want 1", len(traj.Steps))
	}
	m := traj.Steps[0].Metrics
	if m == nil {
		t.Fatal("Metrics is nil")
	}
	if m.Extra == nil {
		t.Fatal("Metrics.Extra is nil")
	}
	rawUsage, ok := m.Extra["raw_usage"].(map[string]any)
	if !ok {
		t.Fatalf("raw_usage type = %T, want map[string]any", m.Extra["raw_usage"])
	}
	if rawUsage["some_provider_field"] != "custom_value" {
		t.Errorf("raw_usage[some_provider_field] = %v", rawUsage["some_provider_field"])
	}
}

func TestConvertToATIF_CountsToolResultsSubLMUsageAndCodeCalls(t *testing.T) {
	t.Parallel()
	header := transcript.Header{SessionID: "sess-sublm", Model: "gpt-5.5"}
	cr := 10
	cw := 5
	entries := testEntries(
		schema.Turn{
			Kind:      schema.TurnAssistant,
			Model:     "gpt-5.5",
			Timestamp: time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC),
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{{
					Kind: llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{
						ID:        "rc-1",
						Name:      "run_code",
						Type:      "function",
						Arguments: json.RawMessage(`{"code":"return await llm.query('hi');"}`),
					},
				}},
			},
			Usage: llm.Usage{InputTokens: 100, OutputTokens: 20, TotalTokens: 120},
		},
		schema.Turn{
			Kind:      schema.TurnToolResults,
			Timestamp: time.Date(2026, 3, 1, 10, 0, 1, 0, time.UTC),
			Message: llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{{
					Kind: llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{
						ToolCallID: "rc-1",
						Name:       "run_code",
						Content:    `"hello"`,
					},
				}},
			},
			CodeCalls: schema.NewCodeCalls([]schema.CodeCallEvidence{{
				OuterCallID: "rc-1",
				CellID:      "cell-1",
				Status:      "completed",
				LLMCalls: []schema.CodeLLMCallRecord{{
					QueryID:          "q-1",
					ActualRoute:      "openai/gpt-mini",
					InputTokens:      60,
					OutputTokens:     15,
					CacheReadTokens:  cr,
					CacheWriteTokens: cw,
					TotalTokens:      90,
					Status:           "ok",
				}},
			}}),
			Usage: llm.Usage{
				InputTokens:      60,
				OutputTokens:     15,
				CacheReadTokens:  &cr,
				CacheWriteTokens: &cw,
				TotalTokens:      90,
			},
		},
	)

	traj := Convert(header, entries, Options{})
	if len(traj.Steps) != 1 {
		t.Fatalf("len(Steps) = %d, want 1", len(traj.Steps))
	}
	step := traj.Steps[0]
	if traj.Agent.ModelName != "gpt-5.5" || step.ModelName != "" {
		t.Fatalf("model identity altered: agent=%q step=%q, want agent=gpt-5.5 step=\"\"", traj.Agent.ModelName, step.ModelName)
	}
	if step.Metrics == nil {
		t.Fatal("step.Metrics = nil")
	}
	// PromptTokens = 100 (assistant) + 60 (sublm input) + 10 (cache read) + 5 (cache write) = 175
	if step.Metrics.PromptTokens != 175 || step.Metrics.CompletionTokens != 35 || step.Metrics.CachedTokens != 10 {
		t.Fatalf("step.Metrics = %+v, want prompt=175 completion=35 cached=10", step.Metrics)
	}
	if traj.FinalMetrics.TotalPromptTokens != 175 || traj.FinalMetrics.TotalCompletionTokens != 35 || traj.FinalMetrics.TotalCachedTokens != 10 {
		t.Fatalf("FinalMetrics = %+v, want prompt=175 completion=35 cached=10", traj.FinalMetrics)
	}
	if got := traj.FinalMetrics.Extra["cache_miss_tokens"]; got != 160 {
		t.Fatalf("cache_miss_tokens = %#v, want 160", got)
	}
}

// TestConvertToATIF_TurnKindMapping checks the system step each mapped turn
// kind produces.
func TestConvertToATIF_TurnKindMapping(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	type mappedStep struct {
		stepID     int
		source     string
		message    string
		timestamp  string
		evenerKind string
		noKind     bool
	}
	for _, tc := range []struct {
		name           string
		header         transcript.Header
		turns          []schema.Turn
		wantSteps      []mappedStep
		wantTotalSteps int
	}{
		{
			name:   "checkpoint and summary",
			header: testHeader("sess-compact", "gpt-5.3-codex", "v0.3.0", "openai"),
			turns: []schema.Turn{
				{Kind: schema.TurnCheckpoint, Message: llm.User("Checkpoint: 5 tool calls executed, 3 files modified."), Timestamp: ts},
				{Kind: schema.TurnSummary, Message: llm.User("Summary: The agent refactored the auth module."), Timestamp: ts.Add(time.Second)},
			},
			wantSteps: []mappedStep{
				{stepID: 1, source: "system", evenerKind: "checkpoint", message: "Checkpoint: 5 tool calls executed, 3 files modified."},
				{stepID: 2, source: "system", evenerKind: "summary", message: "Summary: The agent refactored the auth module."},
			},
		},
		{
			name:   "model switch",
			header: testHeader("sess-switch", "gpt-5.5", "v0.3.0", "openai"),
			turns:  []schema.Turn{{Kind: schema.TurnModelSwitch, Message: llm.User("Switched model: anthropic/claude-opus-4-6 → openai/gpt-5.5"), Timestamp: ts}},
			wantSteps: []mappedStep{
				{stepID: 1, source: "system", evenerKind: "model_switch", message: "Switched model: anthropic/claude-opus-4-6 → openai/gpt-5.5"},
			},
		},
		{
			name:   "steering turn",
			header: testHeader("sess-steer", "gpt-5.3-codex", "v0.3.0", "openai"),
			turns:  []schema.Turn{{Kind: schema.TurnSteering, Message: llm.User("You are now in verification mode."), Timestamp: ts}},
			wantSteps: []mappedStep{
				{stepID: 1, source: "system", message: "You are now in verification mode.", timestamp: "2026-03-01T10:00:00Z", noKind: true},
			},
		},
		{
			name:   "system turn",
			header: testHeader("sess-sys", "gpt-5.3-codex", "", ""),
			turns:  []schema.Turn{{Kind: schema.TurnSystem, Message: llm.User("System message content"), Timestamp: time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)}},
			wantSteps: []mappedStep{
				{stepID: 1, source: "system", message: "System message content", noKind: true},
			},
		},
		{
			name:   "unknown turn kind",
			header: testHeader("sess-unknown", "gpt-5.5", "", ""),
			turns:  []schema.Turn{{Kind: schema.TurnKind("SOME_FUTURE_KIND"), Message: llm.System("a kind this exporter has never heard of"), Timestamp: ts}},
			wantSteps: []mappedStep{
				{stepID: 1, source: "system", evenerKind: "some_future_kind", message: "a kind this exporter has never heard of"},
			},
			wantTotalSteps: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			traj := Convert(tc.header, testEntries(tc.turns...), Options{})
			if len(traj.Steps) != len(tc.wantSteps) {
				t.Fatalf("len(Steps) = %d, want %d", len(traj.Steps), len(tc.wantSteps))
			}
			for i, want := range tc.wantSteps {
				step := traj.Steps[i]
				if step.StepID != want.stepID || step.Source != want.source || step.Message != want.message {
					t.Errorf("Steps[%d] = step %d %q %q, want step %d %q %q", i, step.StepID, step.Source, step.Message, want.stepID, want.source, want.message)
				}
				if want.timestamp != "" && step.Timestamp != want.timestamp {
					t.Errorf("Steps[%d].Timestamp = %q, want %q", i, step.Timestamp, want.timestamp)
				}
				if want.noKind {
					if _, has := step.Extra["evener_kind"]; has {
						t.Errorf("Steps[%d].Extra[evener_kind] = %v, want absent", i, step.Extra["evener_kind"])
					}
				} else if step.Extra["evener_kind"] != want.evenerKind {
					t.Errorf("Steps[%d].Extra[evener_kind] = %v, want %q", i, step.Extra["evener_kind"], want.evenerKind)
				}
			}
			if tc.wantTotalSteps != 0 && traj.FinalMetrics.TotalSteps != tc.wantTotalSteps {
				t.Errorf("FinalMetrics.TotalSteps = %d, want %d", traj.FinalMetrics.TotalSteps, tc.wantTotalSteps)
			}
		})
	}
}

// TestConvertToATIF_TurnDiagnostics checks that turn kinds carried through the
// exporter's default arm keep their typed diagnostic payload across
// marshalling.
func TestConvertToATIF_TurnDiagnostics(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name           string
		header         transcript.Header
		turn           schema.Turn
		wantKind       string
		wantMessage    string
		extraKey       string
		wantPayload    any
		checkRoundTrip func(t *testing.T, extra map[string]any)
	}{
		{
			name:   "turn failure",
			header: testHeader("sess-fail", "gpt-5.5", "", ""),
			turn: schema.Turn{
				Kind: schema.TurnFailure, Message: llm.System("provider error (status=529): overloaded"), Timestamp: ts,
				Error: &schema.TurnFailureInfo{
					Message: "provider error (status=529): overloaded", Source: "provider", Title: "Provider error", Hint: "Retry the turn.",
					Cause: &schema.TurnFailureCause{Kind: "provider", Provider: "anthropic", Model: "claude-opus-4-6", Status: 529},
				},
			},
			wantKind: "turn_failure", wantMessage: "provider error (status=529): overloaded", extraKey: "turn_error",
			wantPayload: &schema.TurnFailureInfo{
				Message: "provider error (status=529): overloaded", Source: "provider", Title: "Provider error", Hint: "Retry the turn.",
				Cause: &schema.TurnFailureCause{Kind: "provider", Provider: "anthropic", Model: "claude-opus-4-6", Status: 529},
			},
			checkRoundTrip: func(t *testing.T, extra map[string]any) {
				if extra["source"] != "provider" {
					t.Errorf("round-tripped turn_error[source] = %v, want %q", extra["source"], "provider")
				}
				cause, ok := extra["cause"].(map[string]any)
				if !ok || cause["status"] != float64(529) {
					t.Errorf("round-tripped turn_error[cause] = %#v, want status 529", extra["cause"])
				}
			},
		},
		{
			name:   "hook completed",
			header: testHeader("sess-hook", "gpt-5.5", "", ""),
			turn: schema.Turn{
				Kind: schema.TurnHookCompleted, Message: llm.System("PreToolUse hook finished"), Timestamp: ts,
				Hook: &schema.HookInfo{Event: "PreToolUse", HookType: "command", PluginName: "superpowers", ExitCode: 0, DurationMS: 12},
			},
			wantKind: "hook_completed", wantMessage: "PreToolUse hook finished", extraKey: "hook",
			wantPayload: &schema.HookInfo{Event: "PreToolUse", HookType: "command", PluginName: "superpowers", ExitCode: 0, DurationMS: 12},
			checkRoundTrip: func(t *testing.T, extra map[string]any) {
				if _, present := extra["exit_code"]; !present {
					t.Errorf("round-tripped hook dropped exit_code: %#v", extra)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			traj := Convert(tc.header, testEntries(tc.turn), Options{})
			if len(traj.Steps) != 1 {
				t.Fatalf("len(Steps) = %d, want 1", len(traj.Steps))
			}
			step := traj.Steps[0]
			if step.Source != "system" || step.Extra["evener_kind"] != tc.wantKind || step.Message != tc.wantMessage {
				t.Errorf("step = source %q kind %v message %q, want system %q %q", step.Source, step.Extra["evener_kind"], step.Message, tc.wantKind, tc.wantMessage)
			}
			if got := step.Extra[tc.extraKey]; !reflect.DeepEqual(got, tc.wantPayload) {
				t.Fatalf("Extra[%s] = %#v, want %#v", tc.extraKey, got, tc.wantPayload)
			}
			blob, err := json.Marshal(traj)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}
			var round Trajectory
			if err := json.Unmarshal(blob, &round); err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}
			extra, ok := round.Steps[0].Extra[tc.extraKey].(map[string]any)
			if !ok {
				t.Fatalf("round-tripped Extra[%s] = %#v, want object", tc.extraKey, round.Steps[0].Extra[tc.extraKey])
			}
			tc.checkRoundTrip(t, extra)
		})
	}
}

// TestConvertToATIF_ThinkingVariants checks how assistant thinking content
// maps to reasoning content, signature, and the redacted marker.
func TestConvertToATIF_ThinkingVariants(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	header := testHeader("sess-think", "claude-sonnet-4-20250514", "v0.3.0", "anthropic")
	for _, tc := range []struct {
		name          string
		content       []llm.ContentPart
		wantMessage   string
		wantReasoning string
		wantSignature string
		wantRedacted  bool
	}{
		{
			name: "thinking text with signature",
			content: []llm.ContentPart{
				{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "Let me think about how to explain recursion clearly...", Signature: "sig-abc"}},
				{Kind: llm.ContentText, Text: "Recursion is when a function calls itself."},
			},
			wantMessage: "Recursion is when a function calls itself.", wantReasoning: "Let me think about how to explain recursion clearly...", wantSignature: "sig-abc",
		},
		{
			name: "redacted thinking content kind",
			content: []llm.ContentPart{
				{Kind: llm.ContentRedThinking},
				{Kind: llm.ContentText, Text: "Here is the answer."},
			},
			wantMessage: "Here is the answer.", wantRedacted: true,
		},
		{
			name: "redacted thinking flag",
			content: []llm.ContentPart{
				{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Redacted: true}},
				{Kind: llm.ContentText, Text: "Answer with redacted flag."},
			},
			wantMessage: "Answer with redacted flag.", wantRedacted: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := testEntries(
				schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("Explain recursion"), Timestamp: ts},
				schema.Turn{
					Kind:      schema.TurnAssistant,
					Message:   llm.Message{Role: llm.RoleAssistant, Content: tc.content},
					Timestamp: ts.Add(2 * time.Second),
					Usage:     llm.Usage{InputTokens: 50, OutputTokens: 30},
				},
			)
			traj := Convert(header, entries, Options{})
			if len(traj.Steps) != 2 {
				t.Fatalf("len(Steps) = %d, want 2", len(traj.Steps))
			}
			agentStep := traj.Steps[1]
			if agentStep.Source != "agent" || agentStep.Message != tc.wantMessage || agentStep.ReasoningContent != tc.wantReasoning {
				t.Errorf("step = source %q message %q reasoning %q, want agent %q %q", agentStep.Source, agentStep.Message, agentStep.ReasoningContent, tc.wantMessage, tc.wantReasoning)
			}
			if tc.wantSignature != "" {
				if agentStep.Extra["thinking_signature"] != tc.wantSignature {
					t.Errorf("Extra[thinking_signature] = %v, want %q", agentStep.Extra["thinking_signature"], tc.wantSignature)
				}
			}
			if tc.wantRedacted {
				if agentStep.Extra["has_redacted_thinking"] != true {
					t.Errorf("Extra[has_redacted_thinking] = %v, want true", agentStep.Extra["has_redacted_thinking"])
				}
			} else if _, ok := agentStep.Extra["has_redacted_thinking"]; ok {
				t.Errorf("non-redacted thinking should not set has_redacted_thinking")
			}
		})
	}
}

// TestConvertToATIF_ToolRounds checks the merged assistant and tool-result
// step for both successful calls and calls that report errors.
func TestConvertToATIF_ToolRounds(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name                string
		header              transcript.Header
		entries             []transcript.Entry
		wantSteps           int
		wantMessage         string
		wantToolCalls       []ToolCall
		wantResults         []ObservationResult
		wantDurations       map[string]int64
		wantToolErrors      map[string]bool
		wantMetrics         *StepMetrics
		wantFinalSteps      int
		wantFinalPrompt     int
		wantFinalCompletion int
	}{
		{
			name:   "successful tool calls",
			header: testHeader("sess-tool", "gpt-5.3-codex", "v0.2.0", "openai"),
			entries: testEntries(
				schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("List files in /app"), Timestamp: ts},
				schema.Turn{
					Kind: schema.TurnAssistant,
					Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
						{Kind: llm.ContentText, Text: "I'll list the files for you."},
						toolCallContent("call-1", "shell", `{"command":"ls /app"}`),
						toolCallContent("call-2", "read_file", `{"path":"/app/main.go","offset":0}`),
					}},
					Timestamp: ts.Add(time.Second),
					Usage:     llm.Usage{InputTokens: 200, OutputTokens: 80},
				},
				schema.Turn{
					Kind: schema.TurnToolResults,
					Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
						toolResultContent("call-1", "main.go\ngo.mod\n", 150, false),
						toolResultContent("call-2", "package main\n", 45, false),
					}},
					Timestamp: ts.Add(2 * time.Second),
				},
			),
			wantSteps:   2,
			wantMessage: "I'll list the files for you.",
			wantToolCalls: []ToolCall{
				{ToolCallID: "call-1", FunctionName: "shell", Arguments: map[string]any{"command": "ls /app"}},
				{ToolCallID: "call-2", FunctionName: "read_file", Arguments: map[string]any{"path": "/app/main.go", "offset": float64(0)}},
			},
			wantResults: []ObservationResult{
				{SourceCallID: "call-1", Content: "main.go\ngo.mod\n"},
				{SourceCallID: "call-2", Content: "package main\n"},
			},
			wantDurations:       map[string]int64{"call-1": 150, "call-2": 45},
			wantMetrics:         &StepMetrics{PromptTokens: 200, CompletionTokens: 80},
			wantFinalSteps:      2,
			wantFinalPrompt:     200,
			wantFinalCompletion: 80,
		},
		{
			name:   "tool error flags only the errored call",
			header: testHeader("sess-err", "gpt-5.3-codex", "v0.2.0", "openai"),
			entries: testEntries(
				schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("Delete the file"), Timestamp: ts},
				schema.Turn{
					Kind: schema.TurnAssistant,
					Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
						{Kind: llm.ContentText, Text: "Deleting the file."},
						toolCallContent("call-ok", "shell", `{"command":"ls"}`),
						toolCallContent("call-err", "shell", `{"command":"rm /protected"}`),
					}},
					Timestamp: ts.Add(time.Second),
				},
				schema.Turn{
					Kind: schema.TurnToolResults,
					Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
						toolResultContent("call-ok", "file1.txt\nfile2.txt\n", 50, false),
						toolResultContent("call-err", "permission denied", 12, true),
					}},
					Timestamp: ts.Add(2 * time.Second),
				},
			),
			wantSteps:   2,
			wantMessage: "Deleting the file.",
			wantToolCalls: []ToolCall{
				{ToolCallID: "call-ok", FunctionName: "shell", Arguments: map[string]any{"command": "ls"}},
				{ToolCallID: "call-err", FunctionName: "shell", Arguments: map[string]any{"command": "rm /protected"}},
			},
			wantResults: []ObservationResult{
				{SourceCallID: "call-ok", Content: "file1.txt\nfile2.txt\n"},
				{SourceCallID: "call-err", Content: "permission denied"},
			},
			wantDurations:       map[string]int64{"call-ok": 50, "call-err": 12},
			wantToolErrors:      map[string]bool{"call-err": true},
			wantFinalSteps:      2,
			wantFinalPrompt:     0,
			wantFinalCompletion: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			traj := Convert(tc.header, tc.entries, Options{})
			if len(traj.Steps) != tc.wantSteps {
				t.Fatalf("len(Steps) = %d, want %d", len(traj.Steps), tc.wantSteps)
			}
			agentStep := traj.Steps[1]
			if agentStep.Source != "agent" || agentStep.Message != tc.wantMessage {
				t.Errorf("agentStep = source %q message %q, want agent %q", agentStep.Source, agentStep.Message, tc.wantMessage)
			}
			if len(agentStep.ToolCalls) != len(tc.wantToolCalls) {
				t.Fatalf("len(ToolCalls) = %d, want %d", len(agentStep.ToolCalls), len(tc.wantToolCalls))
			}
			if !reflect.DeepEqual(agentStep.ToolCalls, tc.wantToolCalls) {
				t.Errorf("ToolCalls = %#v, want %#v", agentStep.ToolCalls, tc.wantToolCalls)
			}
			if agentStep.Observation == nil {
				t.Fatal("agentStep.Observation is nil")
			}
			if len(agentStep.Observation.Results) != len(tc.wantResults) {
				t.Fatalf("len(Observation.Results) = %d, want %d", len(agentStep.Observation.Results), len(tc.wantResults))
			}
			if !reflect.DeepEqual(agentStep.Observation.Results, tc.wantResults) {
				t.Errorf("Observation.Results = %#v, want %#v", agentStep.Observation.Results, tc.wantResults)
			}
			durMap, ok := agentStep.Extra["tool_durations_ms"].(map[string]int64)
			if !ok {
				t.Fatalf("Extra[tool_durations_ms] type = %T, want map[string]int64", agentStep.Extra["tool_durations_ms"])
			}
			if !reflect.DeepEqual(durMap, tc.wantDurations) {
				t.Errorf("tool_durations_ms = %#v, want %#v", durMap, tc.wantDurations)
			}
			if tc.wantToolErrors != nil {
				errFlags, ok := agentStep.Extra["tool_errors"].(map[string]bool)
				if !ok {
					t.Fatalf("Extra[tool_errors] type = %T, want map[string]bool", agentStep.Extra["tool_errors"])
				}
				if !reflect.DeepEqual(errFlags, tc.wantToolErrors) {
					t.Errorf("tool_errors = %#v, want %#v", errFlags, tc.wantToolErrors)
				}
			} else if _, hasErrors := agentStep.Extra["tool_errors"]; hasErrors {
				t.Errorf("Extra[tool_errors] should not be present for successful tool calls")
			}
			if tc.wantMetrics == nil {
				if agentStep.Metrics != nil {
					t.Errorf("agentStep.Metrics = %+v, want nil", agentStep.Metrics)
				}
			} else {
				if agentStep.Metrics == nil {
					t.Fatal("agentStep.Metrics is nil")
				}
				if !reflect.DeepEqual(agentStep.Metrics, tc.wantMetrics) {
					t.Errorf("Metrics = %+v, want %+v", agentStep.Metrics, tc.wantMetrics)
				}
			}
			if traj.FinalMetrics == nil {
				t.Fatal("FinalMetrics is nil")
			}
			if traj.FinalMetrics.TotalSteps != tc.wantFinalSteps || traj.FinalMetrics.TotalPromptTokens != tc.wantFinalPrompt || traj.FinalMetrics.TotalCompletionTokens != tc.wantFinalCompletion {
				t.Errorf("FinalMetrics = %+v, want steps %d prompt %d completion %d", traj.FinalMetrics, tc.wantFinalSteps, tc.wantFinalPrompt, tc.wantFinalCompletion)
			}
		})
	}
}

// TestConvertToATIF_WebSearchEntries checks assistant web search content maps
// to the step's web_searches extra with its query and optional raw payload.
func TestConvertToATIF_WebSearchEntries(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name        string
		header      transcript.Header
		entries     []transcript.Entry
		wantSteps   int
		wantMessage string
		wantQuery   string
		wantRaw     json.RawMessage
	}{
		{
			name:   "search query with assistant text",
			header: testHeader("sess-web", "gpt-5.3-codex", "v0.3.0", "openai"),
			entries: testEntries(
				schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("Search for Go testing best practices"), Timestamp: ts},
				schema.Turn{
					Kind: schema.TurnAssistant,
					Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
						{Kind: llm.ContentWebSearch, WebSearch: &llm.WebSearchData{Query: "Go testing best practices 2026"}},
						{Kind: llm.ContentText, Text: "Here are the results from my search."},
					}},
					Timestamp: ts.Add(3 * time.Second),
					Usage:     llm.Usage{InputTokens: 80, OutputTokens: 40},
				},
			),
			wantSteps:   2,
			wantMessage: "Here are the results from my search.",
			wantQuery:   "Go testing best practices 2026",
		},
		{
			name:   "search raw payload",
			header: testHeader("sess-ws-raw", "gpt-5.3-codex", "", ""),
			entries: testEntries(
				schema.Turn{
					Kind: schema.TurnAssistant,
					Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
						{Kind: llm.ContentText, Text: "searching"},
						{Kind: llm.ContentWebSearch, WebSearch: &llm.WebSearchData{Query: "golang testing", Raw: json.RawMessage(`{"provider_data":"test123"}`)}},
					}},
					Timestamp: time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC),
				},
			),
			wantSteps:   1,
			wantMessage: "searching",
			wantQuery:   "golang testing",
			wantRaw:     json.RawMessage(`{"provider_data":"test123"}`),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			traj := Convert(tc.header, tc.entries, Options{})
			if len(traj.Steps) != tc.wantSteps {
				t.Fatalf("len(Steps) = %d, want %d", len(traj.Steps), tc.wantSteps)
			}
			agentStep := traj.Steps[tc.wantSteps-1]
			if agentStep.Message != tc.wantMessage {
				t.Errorf("Message = %q, want %q", agentStep.Message, tc.wantMessage)
			}
			wsRaw, ok := agentStep.Extra["web_searches"]
			if !ok {
				t.Fatal("Extra[web_searches] not present")
			}
			wsList, ok := wsRaw.([]any)
			if !ok {
				t.Fatalf("Extra[web_searches] type = %T, want []any", wsRaw)
			}
			if len(wsList) != 1 {
				t.Fatalf("len(web_searches) = %d, want 1", len(wsList))
			}
			wsEntry, ok := wsList[0].(map[string]any)
			if !ok {
				t.Fatalf("web_searches[0] type = %T, want map[string]any", wsList[0])
			}
			if wsEntry["query"] != tc.wantQuery {
				t.Errorf("web_searches[0].query = %v, want %q", wsEntry["query"], tc.wantQuery)
			}
			if tc.wantRaw != nil {
				rawMsg, ok := wsEntry["raw"].(json.RawMessage)
				if !ok {
					t.Fatalf("raw type = %T, want json.RawMessage", wsEntry["raw"])
				}
				if string(rawMsg) != string(tc.wantRaw) {
					t.Errorf("raw = %s, want %s", rawMsg, tc.wantRaw)
				}
			}
		})
	}
}

// TestConvertToATIF_ProviderHandleMetadata checks how response handles and
// request attribution reach the assistant step extra for each provider handle
// mode.
func TestConvertToATIF_ProviderHandleMetadata(t *testing.T) {
	t.Parallel()
	ts := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		header    transcript.Header
		turn      schema.Turn
		opts      Options
		wantExtra map[string]string
		forbid    []string
	}{
		{
			name:   "redacted export",
			header: testHeader("sess-responses-redacted", "gpt-5.3-codex", "", ""),
			turn: schema.Turn{
				Kind: schema.TurnAssistant, Message: llm.Assistant("done"), ResponseID: "resp_raw_phase11",
				ResponseIDHash: "cont-handle-v1:response_id:phase11", ResponseEndpoint: "https://api.openai.com/v1/responses",
				ResponseStorageScopeFingerprint: "scope-phase11", ResponseRequestFingerprint: "request-phase11",
				ResponseContextMarker: "ctx-phase11", Timestamp: ts,
			},
			wantExtra: map[string]string{
				"response_id_hash": "cont-handle-v1:response_id:phase11", "response_endpoint": "https://api.openai.com/v1/responses",
				"response_storage_scope_fingerprint": "scope-phase11", "response_request_fingerprint": "request-phase11",
				"response_context_marker": "ctx-phase11",
			},
			forbid: []string{"response_id"},
		},
		{
			name:   "raw local export",
			header: testHeader("sess-responses-raw-local", "gpt-5.3-codex", "", ""),
			turn: schema.Turn{
				Kind: schema.TurnAssistant, Message: llm.Assistant("done"), ResponseID: "resp_raw_phase11",
				ResponseIDHash: "cont-handle-v1:response_id:phase11", Timestamp: ts,
			},
			opts:      Options{ProviderHandles: ProviderHandleModeRawLocal},
			wantExtra: map[string]string{"response_id": "resp_raw_phase11", "response_id_hash": "cont-handle-v1:response_id:phase11"},
		},
		{
			name:   "semantic attempt attribution",
			header: testHeader("sess-responses-request", "gpt-5.3-codex", "", ""),
			turn: schema.Turn{
				Kind: schema.TurnAssistant, Message: llm.Assistant("continued"), ResponseID: "resp_raw_phase11",
				ResponseIDHash: "cont-handle-v1:response_id:phase11", AttemptGroupID: "ag_phase11",
				ResponseEndpointFamily: string(llm.ResponsesEndpointFamilyOpenAIPublic), Timestamp: ts,
			},
			opts: Options{ProviderHandles: ProviderHandleModeRedacted},
			wantExtra: map[string]string{
				"attempt_group_id": "ag_phase11", "response_endpoint_family": string(llm.ResponsesEndpointFamilyOpenAIPublic),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			traj := Convert(tc.header, testEntries(tc.turn), tc.opts)
			if len(traj.Steps) != 1 {
				t.Fatalf("len(Steps) = %d, want 1", len(traj.Steps))
			}
			extra := traj.Steps[0].Extra
			for _, key := range tc.forbid {
				if _, ok := extra[key]; ok {
					t.Fatalf("extra[%s] = %#v, want absent", key, extra[key])
				}
			}
			for key, want := range tc.wantExtra {
				if got := extra[key]; got != want {
					t.Fatalf("extra[%s] = %#v, want %q", key, got, want)
				}
			}
		})
	}
}

// TestConvertToATIF_HeaderDefaults checks the root trajectory fields for an
// empty transcript and for a header that recorded no build version.
func TestConvertToATIF_HeaderDefaults(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		header      transcript.Header
		wantSession string
		wantVersion string
	}{
		{name: "empty transcript", header: testHeader("sess-empty", "gpt-5.3-codex", "v0.1.0", "openai"), wantSession: "sess-empty", wantVersion: "v0.1.0"},
		{name: "missing build version", header: testHeader("sess-noversion", "gpt-5.3-codex", "", "openai"), wantSession: "sess-noversion", wantVersion: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			traj := Convert(tc.header, nil, Options{})
			if traj.SchemaVersion != "ATIF-v1.7" {
				t.Errorf("SchemaVersion = %q, want %q", traj.SchemaVersion, "ATIF-v1.7")
			}
			if traj.SessionID != tc.wantSession {
				t.Errorf("SessionID = %q, want %q", traj.SessionID, tc.wantSession)
			}
			if traj.Agent.Version != tc.wantVersion {
				t.Errorf("Agent.Version = %q, want %q", traj.Agent.Version, tc.wantVersion)
			}
			if len(traj.Steps) != 0 {
				t.Errorf("len(Steps) = %d, want 0", len(traj.Steps))
			}
			if traj.FinalMetrics == nil {
				t.Fatal("FinalMetrics is nil")
			}
			if traj.FinalMetrics.TotalSteps != 0 || traj.FinalMetrics.TotalPromptTokens != 0 {
				t.Errorf("FinalMetrics = %+v, want zero totals", traj.FinalMetrics)
			}
			data, err := json.Marshal(traj)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			var raw map[string]any
			if err := json.Unmarshal(data, &raw); err != nil {
				t.Fatalf("json.Unmarshal: %v", err)
			}
			if raw["agent"] == nil || raw["extra"] == nil {
				t.Errorf("JSON agent/extra = %v/%v, want objects", raw["agent"], raw["extra"])
			}
		})
	}
}
