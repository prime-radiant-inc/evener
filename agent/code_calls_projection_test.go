package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/atif"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
)

func TestExpandHistory_ExcludesTurnCodeCalls(t *testing.T) {
	t.Parallel()

	sentinels := []string{
		"SENTINEL_CELL_ID_999",
		"SENTINEL_MANIFEST_XYZ",
		"SENTINEL_ARGS_PREVIEW_ABC",
		"SENTINEL_SUBLM_ROUTE_DEF",
		"SENTINEL_AGENT_INTENT_GHI",
	}

	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("run code")),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{{
				Kind:     llm.ContentToolCall,
				ToolCall: &llm.ToolCallData{ID: "call_rc_1", Name: "run_code", Arguments: json.RawMessage(`{"code":"return 42"}`)},
			}},
		}),
		{
			Kind:      schema.TurnToolResults,
			Timestamp: time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC),
			Message: llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{{
					Kind: llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{
						ToolCallID: "call_rc_1",
						Name:       "run_code",
						Content:    "VISIBLE_TOOL_OUTPUT_42",
					},
				}},
			},
			CodeCalls: []schema.CodeCallEvidence{{
				OuterCallID:       "call_rc_1",
				ResultOrdinal:     0,
				CellID:            sentinels[0],
				WorkspaceManifest: sentinels[1],
				ToolCalls:         []schema.CodeToolCallRecord{{Tool: "read_file", ArgsPreview: sentinels[2], OK: true}},
				LLMCalls:          []schema.CodeLLMCallRecord{{ActualRoute: sentinels[3], InputTokens: 10, OutputTokens: 5}},
				AgentCalls:        []schema.CodeAgentCallRecord{{Intent: sentinels[4], Status: "completed"}},
			}},
		},
	}

	msgs := expandHistory(turns, replayScope{})
	wire, err := json.Marshal(msgs)
	if err != nil {
		t.Fatalf("marshal expanded history: %v", err)
	}
	if !bytes.Contains(wire, []byte("VISIBLE_TOOL_OUTPUT_42")) {
		t.Fatal("expanded history missing expected tool result content")
	}
	for _, sentinel := range sentinels {
		if bytes.Contains(wire, []byte(sentinel)) {
			t.Fatalf("expanded provider history leaked CodeCalls sentinel %q", sentinel)
		}
	}
}

func TestCompleteSingleShot_EmitsSubLMUsageEventIncludingSchemaError(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	cacheRead1 := 12
	cacheRead2 := 7
	cacheWrite2 := 4
	openai := newFakeAdapter(
		"openai",
		func(req llm.Request) llm.Response {
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant(`{"ok":true}`),
				Usage:    llm.Usage{InputTokens: 100, OutputTokens: 25, CacheReadTokens: &cacheRead1, TotalTokens: 137},
			}
		},
		func(req llm.Request) llm.Response {
			return llm.Response{
				Provider: "openai",
				Model:    req.Model,
				Message:  llm.Assistant("not-json"),
				Usage:    llm.Usage{InputTokens: 80, OutputTokens: 15, CacheReadTokens: &cacheRead2, CacheWriteTokens: &cacheWrite2, TotalTokens: 106},
			}
		},
	)

	client := llm.NewClient()
	client.Register(openai)
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir: dir,
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	seen, stop := captureEvents(sess)
	t.Cleanup(stop)

	okSchema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           map[string]any{"ok": map[string]any{"type": "boolean"}},
		"required":             []any{"ok"},
	}

	res1 := sess.completeSingleShot(context.Background(), singlecall.Request{
		Prompt:       "first",
		Schema:       okSchema,
		QueryID:      "q-ok",
		CellID:       "cell-1",
		ParentCallID: "outer-1",
	})
	if res1.Err != nil {
		t.Fatalf("res1.Err = %v", res1.Err)
	}
	res2 := sess.completeSingleShot(context.Background(), singlecall.Request{
		Prompt:       "second",
		Schema:       okSchema,
		QueryID:      "q-bad-schema",
		CellID:       "cell-1",
		ParentCallID: "outer-1",
	})
	if _, ok := errors.AsType[*singlecall.SchemaValidationError](res2.Err); !ok {
		t.Fatalf("res2.Err = %v, want *singlecall.SchemaValidationError", res2.Err)
	}
	stop()

	var subEvents []events.SubLMUsageData
	for _, ev := range *seen {
		if ev.Kind == events.EventSubLMUsage {
			if d, ok := ev.Data.(events.SubLMUsageData); ok {
				subEvents = append(subEvents, d)
			}
		}
	}
	if len(subEvents) != 2 {
		t.Fatalf("EventSubLMUsage count = %d, want 2", len(subEvents))
	}
	if subEvents[0].QueryID != "q-ok" || subEvents[0].OuterCallID != "outer-1" || subEvents[0].CellID != "cell-1" || subEvents[0].Status != "ok" || subEvents[0].Usage.TotalTokens != 137 {
		t.Fatalf("subEvents[0] = %+v", subEvents[0])
	}
	if subEvents[1].QueryID != "q-bad-schema" || subEvents[1].Status != "schema_error" || subEvents[1].Usage.TotalTokens != 106 {
		t.Fatalf("subEvents[1] = %+v", subEvents[1])
	}
}

func TestATIFAndEvalCollector_CountSubLMUsageOnToolResults(t *testing.T) {
	t.Parallel()

	ts := time.Date(2026, 11, 28, 13, 0, 0, 0, time.UTC)
	assistCache := 30
	sub1Cache := 15
	sub2Cache := 25
	sub2CacheWrite := 10
	subTotalCache := sub1Cache + sub2Cache
	subTotalCacheWrite := sub2CacheWrite

	assistUsage := llm.Usage{InputTokens: 200, OutputTokens: 50, CacheReadTokens: &assistCache, TotalTokens: 280}
	sub1Usage := llm.Usage{InputTokens: 60, OutputTokens: 20, CacheReadTokens: &sub1Cache, TotalTokens: 95}
	sub2Usage := llm.Usage{InputTokens: 40, OutputTokens: 30, CacheReadTokens: &sub2Cache, CacheWriteTokens: &sub2CacheWrite, TotalTokens: 105}
	wantWireUsage := appwire.EvenerUsage{InputTokens: 300, OutputTokens: 100, CacheReadTokens: 70, TotalTokens: 480}

	// 1. evalCollector and contextmgr.Manager observe assistant turn + two multi-model sub-LM calls.
	collector := newEvalCollector("code-mode", "openai/gpt-5.2", "multi-model-task")
	collector.ProcessEvent(events.New(events.AssistantTextEndData{
		Model: "openai/gpt-5.2",
		Usage: assistUsage,
	}))
	collector.ProcessEvent(events.New(events.SubLMUsageData{
		QueryID:        "q-1",
		RequestedRoute: "fast",
		ActualRoute:    "openai/gpt-mini",
		Usage:          sub1Usage,
		Status:         "ok",
	}))
	collector.ProcessEvent(events.New(events.SubLMUsageData{
		QueryID:        "q-2",
		RequestedRoute: "anthropic/claude-haiku-4-5-20251001",
		ActualRoute:    "anthropic/claude-haiku-4-5-20251001",
		Usage:          sub2Usage,
		Status:         "schema_error",
	}))
	metrics := collector.Metrics()
	if metrics.TurnCount != 1 {
		t.Fatalf("evalCollector TurnCount = %d, want 1 (sub-LM events must not inflate TurnCount)", metrics.TurnCount)
	}
	if metrics.TotalInputTokens != 300 || metrics.TotalOutputTokens != 100 || metrics.TotalTokens != int(wantWireUsage.TotalTokens) || metrics.CacheReadTokens != 70 || metrics.CacheWriteTokens != 10 {
		t.Fatalf("evalCollector metrics = %+v, want in=300 out=100 total=%d cacheRead=70 cacheWrite=10", metrics, wantWireUsage.TotalTokens)
	}

	cm := contextmgr.NewManager(NewOpenAIProfile("gpt-5.2"), nil, nil)
	cm.AddUsage(assistUsage)
	cm.AddUsage(sub1Usage)
	cm.AddUsage(sub2Usage)
	cmUsage := cm.CumulativeUsage()
	if cmUsage.InputTokens != 300 || cmUsage.OutputTokens != 100 || cmUsage.TotalTokens != int(wantWireUsage.TotalTokens) || cmUsage.CacheReadTokens == nil || *cmUsage.CacheReadTokens != 70 || cmUsage.CacheWriteTokens == nil || *cmUsage.CacheWriteTokens != 10 {
		t.Fatalf("contextmgr CumulativeUsage = %+v, want in=300 out=100 total=%d cacheRead=70 cacheWrite=10", cmUsage, wantWireUsage.TotalTokens)
	}

	// 2. Same scenario persisted to transcript: check ATIF, apptranscript, and transcriptindex all align
	// and keep transcriptindex turn r.Model intact.
	dir := t.TempDir()
	tPath := transcriptPath(dir, "sess-align")
	header := transcript.Header{SessionID: "sess-align", Model: "openai/gpt-5.2", ProfileID: "openai", CreatedAt: ts}
	w, err := transcript.NewWriter(tPath, header)
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	entries := []schema.Turn{
		{
			Format:    schema.TurnFormatIdentity,
			TurnID:    "t1",
			TurnKind:  schema.TurnSpanExecution,
			Kind:      schema.TurnUserInput,
			Timestamp: ts,
			Message:   llm.User("analyze"),
		},
		{
			Format:    schema.TurnFormatIdentity,
			TurnID:    "t1",
			Kind:      schema.TurnAssistant,
			Model:     "openai/gpt-5.2",
			Timestamp: ts.Add(time.Second),
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{{
					Kind:     llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{ID: "call_1", Name: "run_code", Arguments: json.RawMessage(`{"code":"return 1"}`)},
				}},
			},
			Usage: assistUsage,
		},
		{
			Format:    schema.TurnFormatIdentity,
			TurnID:    "t1",
			Kind:      schema.TurnToolResults,
			Timestamp: ts.Add(2 * time.Second),
			Message: llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{{
					Kind: llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{
						ToolCallID: "call_1",
						Name:       "run_code",
						Content:    "ok",
					},
				}},
			},
			Usage: llm.Usage{
				InputTokens:      100,
				OutputTokens:     50,
				CacheReadTokens:  &subTotalCache,
				CacheWriteTokens: &subTotalCacheWrite,
				TotalTokens:      200,
			},
			CodeCalls: []schema.CodeCallEvidence{{
				OuterCallID:   "call_1",
				ResultOrdinal: 0,
				Status:        "ok",
				LLMCalls: []schema.CodeLLMCallRecord{
					{QueryID: "q-1", ActualRoute: "openai/gpt-mini", InputTokens: 60, OutputTokens: 20, CacheReadTokens: 15, TotalTokens: 95, Status: "ok"},
					{QueryID: "q-2", ActualRoute: "anthropic/claude-haiku-4-5-20251001", InputTokens: 40, OutputTokens: 30, CacheReadTokens: 25, CacheWriteTokens: 10, TotalTokens: 105, Status: "schema_error"},
				},
			}},
		},
	}
	for _, tr := range entries {
		if _, err := w.Record(tr, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("Record: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// ATIF
	td, err := readTranscriptFull(context.Background(), tPath, "")
	if err != nil {
		t.Fatalf("readTranscriptFull: %v", err)
	}
	traj := atif.Convert(td.Header, td.Entries, atif.Options{})
	if traj.FinalMetrics.TotalPromptTokens != 380 || traj.FinalMetrics.TotalCompletionTokens != 100 || traj.FinalMetrics.TotalCachedTokens != 70 {
		t.Fatalf("ATIF FinalMetrics = %+v, want Prompt=380 (300+70+10) Completion=100 Cached=70", traj.FinalMetrics)
	}
	if traj.FinalMetrics.Extra["cache_miss_tokens"] != 300 {
		t.Fatalf("ATIF cache_miss_tokens = %v, want 300", traj.FinalMetrics.Extra["cache_miss_tokens"])
	}

	// apptranscript + transcriptindex alignment
	appUsage, err := apptranscript.NewTurnCache().UsageTotalFromFile(tPath, transcript.DefaultMaxLineBytes, 0)
	if err != nil {
		t.Fatalf("UsageTotalFromFile: %v", err)
	}
	if appUsage == nil || *appUsage != wantWireUsage {
		t.Fatalf("apptranscript UsageTotalFromFile = %+v, want %+v", appUsage, wantWireUsage)
	}

	idx, err := transcriptindex.Open(tPath, t.TempDir())
	if err != nil {
		t.Fatalf("transcriptindex.Open: %v", err)
	}
	defer idx.Close() //nolint:errcheck
	idxUsage, _, err := idx.DerivedTotals(0)
	if err != nil {
		t.Fatalf("DerivedTotals: %v", err)
	}
	if idxUsage == nil || *idxUsage != wantWireUsage {
		t.Fatalf("transcriptindex DerivedTotals = %+v, want %+v", idxUsage, wantWireUsage)
	}
}

func TestAppendToolResults_BoundsCodeCallsWhilePreservingFullUsage(t *testing.T) {
	t.Parallel()

	var llmCalls []schema.CodeLLMCallRecord
	for range 350 {
		llmCalls = append(llmCalls, schema.CodeLLMCallRecord{
			QueryID:          "q",
			Intent:           strings.Repeat("x", 120),
			RequestedRoute:   "fast",
			ActualRoute:      "openai/gpt-mini",
			InputTokens:      10,
			OutputTokens:     5,
			CacheReadTokens:  2,
			CacheWriteTokens: 1,
			TotalTokens:      18,
			Status:           "error",
			Error:            strings.Repeat("e", 200),
		})
	}
	results := []tool.ExecResult{{
		ToolName: "run_code",
		CallID:   "call_huge",
		Output:   "ok",
		CodeCallEvidence: &schema.CodeCallEvidence{
			OuterCallID:       "call_huge",
			ResultOrdinal:     0,
			CellID:            "cell_huge",
			WorkspaceManifest: strings.Repeat("m", 2048),
			Status:            "ok",
			LLMCalls:          llmCalls,
		},
	}}

	boundedCalls, usage, _ := codeCallsAndUsageFromResults(results)
	raw, err := json.Marshal(boundedCalls)
	if err != nil {
		t.Fatalf("marshal boundedCalls: %v", err)
	}
	if len(raw) > schema.MaxCodeCallsTurnBytes {
		t.Fatalf("bounded CodeCalls size = %d, want <= %d", len(raw), schema.MaxCodeCallsTurnBytes)
	}
	if boundedCalls[0].OmittedCalls == 0 {
		t.Fatal("expected OmittedCalls > 0 for oversized CodeCallEvidence")
	}
	// Usage MUST reflect 100% of all 350 unbounded LLMCalls even though oldest records were omitted.
	if usage.InputTokens != 3500 || usage.OutputTokens != 1750 || usage.TotalTokens != 6300 {
		t.Fatalf("usage = %+v, want in=3500 out=1750 total=6300", usage)
	}
	if usage.CacheReadTokens == nil || *usage.CacheReadTokens != 700 {
		t.Fatalf("usage.CacheReadTokens = %v, want 700", usage.CacheReadTokens)
	}
	if usage.CacheWriteTokens == nil || *usage.CacheWriteTokens != 350 {
		t.Fatalf("usage.CacheWriteTokens = %v, want 350", usage.CacheWriteTokens)
	}
}
