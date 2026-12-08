package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

var (
	jobRefTokenRe      = regexp.MustCompile(`job:job_[A-Za-z0-9_]+`)
	offsetBytesTokenRe = regexp.MustCompile(`offset_bytes=(\d+)`)
)

func TestToolOutputFold_ShellDeliversOneTurnPreviewThenFoldsWithRecoverableJobRef(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var lines []string
	for i := range 320 {
		marker := "row"
		if i == 160 {
			marker = "MIDDLE_SENTINEL_7741"
		}
		lines = append(lines, fmt.Sprintf("%04d %s %s", i, marker, strings.Repeat("x", 36)))
	}
	if err := os.WriteFile(filepath.Join(dir, "big.log"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := llm.NewClient()
	adapter := newFakeAdapter("anthropic",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "sh_big",
				Name:      "shell",
				Arguments: json.RawMessage(`{"command":"cat big.log","intent":"Inspecting full log"}`),
				Type:      "function",
			})
		},
		func(llm.Request) llm.Response {
			// Issue a second tool call so Turn k+1's folded wire request is captured.
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "ls_check",
				Name:      "list_dir",
				Arguments: json.RawMessage(`{"intent":"Checking workspace"}`),
				Type:      "function",
			})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("done", "ok"))
		},
	)
	c.Register(adapter)

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{
		StateDir:        t.TempDir(),
		MemoryStateRoot: t.TempDir(),
		MemoryProjectID: "fold-shell-test",
		AgentsDocPath:   filepath.Join(t.TempDir(), "no-AGENTS.md"),
	}))
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "inspect big.log", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := adapter.Requests()
	if len(reqs) < 3 {
		t.Fatalf("requests = %d, want >= 3", len(reqs))
	}

	// Turn k (reqs[1]): full ~14 KiB output rides uncached with middle sentinel + read_transcript schema.
	turnK := reqs[1]
	if turnK.UncachedTailMessages < 1 {
		t.Fatalf("Turn k UncachedTailMessages = %d, want >= 1", turnK.UncachedTailMessages)
	}
	turnKOut := toolResultTextForCall(turnK, "sh_big")
	if !strings.Contains(turnKOut, "MIDDLE_SENTINEL_7741") {
		t.Fatalf("Turn k output missing middle sentinel (len=%d)", len(turnKOut))
	}
	if strings.Contains(turnKOut, `"name":"read_transcript"`) {
		t.Fatalf("Turn k tool_result must stay free of inline schema JSON; steering owns disclosure")
	}
	hasSteeringSchema := false
	for _, m := range turnK.Messages {
		if m.Role == llm.RoleUser && strings.Contains(m.Text(), `"name":"read_transcript"`) {
			hasSteeringSchema = true
			break
		}
	}
	if !hasSteeringSchema {
		t.Fatalf("Turn k request missing read_transcript schema in post-round steering turn")
	}

	// Turn k+1 (reqs[2]): sh_big is folded in place to ~1 KiB digest, UncachedTailMessages == 0,
	// and the folded output carries a concrete job: ref + offset_bytes that recovers MIDDLE_SENTINEL_7741.
	turnKPlus1 := reqs[2]
	if turnKPlus1.UncachedTailMessages != 0 {
		t.Fatalf("Turn k+1 UncachedTailMessages = %d, want 0", turnKPlus1.UncachedTailMessages)
	}
	foldedOut := toolResultTextForCall(turnKPlus1, "sh_big")
	if strings.Contains(foldedOut, "MIDDLE_SENTINEL_7741") {
		t.Fatalf("Turn k+1 output was not folded (len=%d)", len(foldedOut))
	}
	if len(foldedOut) >= len(turnKOut)/2 {
		t.Fatalf("Turn k+1 folded len = %d, want compact digest << Turn k len %d", len(foldedOut), len(turnKOut))
	}
	jobRef := jobRefTokenRe.FindString(foldedOut)
	if jobRef == "" {
		t.Fatalf("folded output missing concrete job: transcript_ref:\n%s", foldedOut)
	}
	match := offsetBytesTokenRe.FindStringSubmatch(foldedOut)
	if len(match) != 2 {
		t.Fatalf("folded output missing offset_bytes parameter:\n%s", foldedOut)
	}
	var offset int
	_, _ = fmt.Sscanf(match[1], "%d", &offset)

	readArgs, _ := json.Marshal(map[string]any{
		"transcript_ref": jobRef,
		"offset_bytes":   offset,
		"intent":         "Recovering omitted middle slice",
	})
	recovered := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "recover_1",
		Name:      "read_transcript",
		Arguments: readArgs,
	})
	if recovered.IsError || !strings.Contains(recovered.Output, "MIDDLE_SENTINEL_7741") {
		t.Fatalf("read_transcript(%s, offset=%d) failed to recover middle sentinel: err=%v out=%q", jobRef, offset, recovered.IsError, recovered.Output)
	}
}

func TestToolOutputFold_GrepMintsArtifactAndFoldsAfterOneTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var lines []string
	for i := range 240 {
		tag := "NEEDLE_ROW"
		if i == 120 {
			tag = "NEEDLE_ROW GREP_MIDDLE_8821"
		}
		lines = append(lines, fmt.Sprintf("%s %04d %s", tag, i, strings.Repeat("y", 34)))
	}
	if err := os.WriteFile(filepath.Join(dir, "corpus.txt"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := llm.NewClient()
	adapter := newFakeAdapter("anthropic",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "gr_1",
				Name:      "grep",
				Arguments: json.RawMessage(`{"pattern":"NEEDLE_ROW","max_results":300,"intent":"Searching corpus"}`),
				Type:      "function",
			})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "ls_2",
				Name:      "list_dir",
				Arguments: json.RawMessage(`{"intent":"Checking dir"}`),
				Type:      "function",
			})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("done", "ok"))
		},
	)
	c.Register(adapter)

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{
		StateDir:        t.TempDir(),
		MemoryStateRoot: t.TempDir(),
		MemoryProjectID: "fold-grep-test",
		AgentsDocPath:   filepath.Join(t.TempDir(), "no-AGENTS.md"),
	}))
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "grep NEEDLE_ROW", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := adapter.Requests()
	if len(reqs) < 3 {
		t.Fatalf("requests = %d, want >= 3", len(reqs))
	}
	turnKOut := toolResultTextForCall(reqs[1], "gr_1")
	if !strings.Contains(turnKOut, "GREP_MIDDLE_8821") || reqs[1].UncachedTailMessages < 1 {
		t.Fatalf("Turn k grep preview missing middle sentinel or UncachedTailMessages=%d", reqs[1].UncachedTailMessages)
	}

	foldedOut := toolResultTextForCall(reqs[2], "gr_1")
	if strings.Contains(foldedOut, "GREP_MIDDLE_8821") || reqs[2].UncachedTailMessages != 0 {
		t.Fatalf("Turn k+1 grep did not fold cleanly (UncachedTailMessages=%d, len=%d)", reqs[2].UncachedTailMessages, len(foldedOut))
	}
	artRef := retainedArtifactRefPattern.FindString(foldedOut)
	if artRef == "" {
		t.Fatalf("folded grep output missing artifact:<hex> ref:\n%s", foldedOut)
	}
	readArgs, _ := json.Marshal(map[string]any{
		"transcript_ref": artRef,
		"output_match":   "GREP_MIDDLE_8821",
		"intent":         "Searching retained grep artifact",
	})
	recovered := sess.reg.ExecuteCall(context.Background(), sess.env, llm.ToolCallData{
		ID:        "recover_gr",
		Name:      "read_transcript",
		Arguments: readArgs,
	})
	if recovered.IsError || !strings.Contains(recovered.Output, "GREP_MIDDLE_8821") {
		t.Fatalf("read_transcript(%s) failed to recover GREP_MIDDLE_8821: err=%v out=%q", artRef, recovered.IsError, recovered.Output)
	}
}

func TestToolOutputFold_BatchCapPreservesNaturalToolOrder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for idx, sentinel := range []string{"BATCH_MID_1", "BATCH_MID_2", "BATCH_MID_3"} {
		var lines []string
		for i := range 420 {
			tag := "pad"
			if i == 210 {
				tag = sentinel
			}
			lines = append(lines, fmt.Sprintf("%04d %s %s", i, tag, strings.Repeat("z", 38)))
		}
		name := fmt.Sprintf("f%d.log", idx+1)
		if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	c := llm.NewClient()
	adapter := newFakeAdapter("anthropic",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(
				llm.ToolCallData{ID: "c1", Name: "shell", Arguments: json.RawMessage(`{"command":"cat f1.log","intent":"Read 1"}`), Type: "function"},
				llm.ToolCallData{ID: "c2", Name: "shell", Arguments: json.RawMessage(`{"command":"cat f2.log","intent":"Read 2"}`), Type: "function"},
				llm.ToolCallData{ID: "c3", Name: "shell", Arguments: json.RawMessage(`{"command":"cat f3.log","intent":"Read 3"}`), Type: "function"},
			)
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("done", "ok"))
		},
	)
	c.Register(adapter)

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{
		StateDir:        t.TempDir(),
		MemoryStateRoot: t.TempDir(),
		MemoryProjectID: "fold-batch-test",
		AgentsDocPath:   filepath.Join(t.TempDir(), "no-AGENTS.md"),
	}))
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "read all three", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	reqs := adapter.Requests()
	if len(reqs) < 2 {
		t.Fatalf("requests = %d, want >= 2", len(reqs))
	}
	var gotOrder []string
	for _, m := range reqs[1].Messages {
		if m.Role == llm.RoleTool {
			gotOrder = append(gotOrder, m.ToolCallID)
		}
	}
	if strings.Join(gotOrder, ",") != "c1,c2,c3" {
		t.Fatalf("tool result order = %v, want [c1 c2 c3]", gotOrder)
	}
	// Each file is ~20 KiB; 2 fit inside the 48 KiB batch cap while c3 (~60 KiB cumulative) falls back immediately to digest.
	if !strings.Contains(toolResultTextForCall(reqs[1], "c1"), "BATCH_MID_1") ||
		!strings.Contains(toolResultTextForCall(reqs[1], "c2"), "BATCH_MID_2") {
		t.Fatal("c1 and c2 within 48 KiB batch cap should retain Turn-k preview")
	}
	if strings.Contains(toolResultTextForCall(reqs[1], "c3"), "BATCH_MID_3") {
		t.Fatal("c3 exceeding 48 KiB batch cap should fall back immediately to compact digest")
	}

	t.Run("grep_batch_overflow_preserves_saved_transcript", func(t *testing.T) {
		t.Parallel()
		gdir := t.TempDir()
		stateDir := t.TempDir()
		for idx, sentinel := range []string{"GREP_BATCH_1", "GREP_BATCH_2", "GREP_OVERFLOW_SAVED_3"} {
			var glines []string
			for i := range 180 {
				tag := "MATCH_ROW"
				if i == 90 {
					tag = "MATCH_ROW " + sentinel
				}
				glines = append(glines, fmt.Sprintf("%s %04d %s", tag, i, strings.Repeat("m", 80)))
			}
			if err := os.WriteFile(filepath.Join(gdir, fmt.Sprintf("g%d.txt", idx+1)), []byte(strings.Join(glines, "\n")+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		gc := llm.NewClient()
		ga := newFakeAdapter("anthropic",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(
					llm.ToolCallData{ID: "g1", Name: "grep", Arguments: json.RawMessage(`{"pattern":"MATCH_ROW","path":"g1.txt","max_results":250,"intent":"Grep 1"}`), Type: "function"},
					llm.ToolCallData{ID: "g2", Name: "grep", Arguments: json.RawMessage(`{"pattern":"MATCH_ROW","path":"g2.txt","max_results":250,"intent":"Grep 2"}`), Type: "function"},
					llm.ToolCallData{ID: "g3", Name: "grep", Arguments: json.RawMessage(`{"pattern":"MATCH_ROW","path":"g3.txt","max_results":250,"intent":"Grep 3"}`), Type: "function"},
				)
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("done", "ok"))
			},
		)
		gc.Register(ga)

		gsess := newSession(t, withClient(gc), withProfile(newAnthropicProfile("claude-test")), withDir(gdir), withConfig(SessionConfig{
			StateDir:        stateDir,
			MemoryStateRoot: t.TempDir(),
			MemoryProjectID: "fold-grep-overflow-transcript",
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-AGENTS.md"),
		}))
		if _, err := gsess.ProcessInput(tripwireCtx(t), "grep all three", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		gsess.Close()

		matches, err := filepath.Glob(filepath.Join(stateDir, "sessions", "*.transcript.jsonl"))
		if err != nil || len(matches) != 1 {
			t.Fatalf("transcript files = %v, err=%v", matches, err)
		}
		savedBytes, err := os.ReadFile(matches[0])
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(savedBytes), "GREP_OVERFLOW_SAVED_3") {
			t.Fatalf("saved transcript lost untruncated 18 KiB grep output on 3rd batch item")
		}
	})
}

func TestToolOutputFold_ExpandHistoryReplayRespectsConsumptionBoundary(t *testing.T) {
	t.Parallel()
	turns := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("run")},
		{
			Kind: schema.TurnAssistant,
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "tc1", Name: "shell", Arguments: []byte(`{}`)}},
				},
			},
		},
		{
			Kind: schema.TurnToolResults,
			Message: llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{
					{
						Kind: llm.ContentToolResult,
						ToolResult: &llm.ToolResultData{
							ToolCallID: "tc1",
							Name:       "shell",
							Content:    "COMPACT_DIGEST_BODY",
						},
					},
				},
			},
		},
	}

	previews := map[string]string{"tc1": "FULL_PREVIEW_BODY"}
	var uncachedBefore int
	beforeMsgs := expandHistory(turns, replayScope{unfoldedPreviews: previews, uncachedTailOut: &uncachedBefore})
	if uncachedBefore != 1 {
		t.Fatalf("unconsumed uncachedBefore = %d, want 1", uncachedBefore)
	}
	if got := beforeMsgs[len(beforeMsgs)-1].Content[0].ToolResult.Content; got != "FULL_PREVIEW_BODY" {
		t.Fatalf("unconsumed replay content = %v, want FULL_PREVIEW_BODY", got)
	}

	consumedTurns := append(append([]schema.Turn(nil), turns...), schema.Turn{
		Kind:          schema.TurnAssistant,
		AcceptedReply: true,
		Message:       llm.Assistant("inspected"),
	})
	var uncachedAfter int
	afterMsgs := expandHistory(consumedTurns, replayScope{unfoldedPreviews: previews, uncachedTailOut: &uncachedAfter})
	if uncachedAfter != 0 {
		t.Fatalf("consumed uncachedAfter = %d, want 0", uncachedAfter)
	}
	if got := afterMsgs[2].Content[0].ToolResult.Content; got != "COMPACT_DIGEST_BODY" {
		t.Fatalf("consumed replay content = %v, want COMPACT_DIGEST_BODY", got)
	}

	// Non-accepted assistant text (e.g. Anthropic pause_turn or unaccepted draft) must NOT fold.
	pausedTurns := append(append([]schema.Turn(nil), turns...), schema.Turn{
		Kind:          schema.TurnAssistant,
		AcceptedReply: false,
		Message:       llm.Assistant("partial pause_turn prose"),
	})
	var uncachedPaused int
	pausedMsgs := expandHistory(pausedTurns, replayScope{unfoldedPreviews: previews, uncachedTailOut: &uncachedPaused})
	if uncachedPaused != 2 {
		t.Fatalf("paused uncachedPaused = %d, want 2 (tool + partial assistant)", uncachedPaused)
	}
	if got := pausedMsgs[2].Content[0].ToolResult.Content; got != "FULL_PREVIEW_BODY" {
		t.Fatalf("pause_turn / unaccepted text prematurely folded preview to %v", got)
	}
}

func TestToolOutputFold_PreviewStaysWithin32KiBOnLongSingleLine(t *testing.T) {
	t.Parallel()
	raw := strings.Repeat("A", 40_000)
	footer := `[exit 0 · output windowed · read_transcript(transcript_ref="job:job_0123456789abcdef_0123456789ab")]`
	got := formatOneTurnPreview(raw, int64(len(raw)), 0, "job:job_0123456789abcdef_0123456789ab", footer)
	if len(got) > oneTurnPreviewItemMaxBytes {
		t.Fatalf("preview len = %d, want <= %d", len(got), oneTurnPreviewItemMaxBytes)
	}
}

func TestToolOutputFold_LocalContextBudgetAdmissionRetriesWithDigest(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var lines []string
	for i := range 600 {
		marker := "row"
		if i == 300 {
			marker = "TIGHT_BUDGET_MIDDLE_9912"
		}
		lines = append(lines, fmt.Sprintf("%04d %s %s", i, marker, strings.Repeat("w", 38)))
	}
	if err := os.WriteFile(filepath.Join(dir, "tight.log"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := llm.NewClient()
	var sess *Session
	adapter := newFakeAdapter("anthropic",
		func(req llm.Request) llm.Response {
			// Size context window right above current baseline + ~1 KiB digest (+3,000 tokens),
			// but strictly below the ~30 KiB (~7,500-token) preview so local route.admit
			// returns *llm.ContextBudgetError unless the preview folds to its digest.
			baseEst := llm.EstimateInputTokens(req).Tokens
			sess.profile = withContextWindow(sess.currentProfile(), baseEst+3_500)
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "sh_tight",
				Name:      "shell",
				Arguments: json.RawMessage(`{"command":"cat tight.log","intent":"Inspecting tight log"}`),
				Type:      "function",
			})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("done", "ok"))
		},
	)
	c.Register(adapter)

	sess = newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{
		StateDir:        t.TempDir(),
		MemoryStateRoot: t.TempDir(),
		MemoryProjectID: "fold-tight-budget",
		AgentsDocPath:   filepath.Join(t.TempDir(), "no-AGENTS.md"),
	}))
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "inspect tight.log", nil); err != nil {
		t.Fatalf("ProcessInput failed under tight local budget instead of folding preview to digest: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 2 {
		t.Fatalf("requests = %d, want >= 2", len(reqs))
	}
	delivered := toolResultTextForCall(reqs[1], "sh_tight")
	if strings.Contains(delivered, "TIGHT_BUDGET_MIDDLE_9912") {
		t.Fatal("tight-budget retry unexpectedly delivered full preview")
	}
	if jobRefTokenRe.FindString(delivered) == "" {
		t.Fatalf("tight-budget digest missing recoverable job ref:\n%s", delivered)
	}

	t.Run("fallback_route_retries_with_digest", func(t *testing.T) {
		t.Parallel()
		fbDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(fbDir, "tight.log"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		fbc := llm.NewClient()
		permErr := llm.ErrorFromHTTPStatus("lunaroute", 403, "primary quota exceeded", nil, nil)
		primaryCalls := 0
		var fbDelivered string
		fbAdapter := &agenttest.ModelTrackingAdapter{
			Provider: "lunaroute",
			Respond: func(req llm.Request) (llm.Response, error) {
				if req.Model == "tiny-fallback" {
					fbDelivered = toolResultTextForCall(req, "sh_fb")
					return agenttest.ToolCallResponse(communicateCall("done_fb", "ok")), nil
				}
				primaryCalls++
				if primaryCalls == 1 {
					return agenttest.ToolCallResponse(llm.ToolCallData{
						ID:        "sh_fb",
						Name:      "shell",
						Arguments: json.RawMessage(`{"command":"cat tight.log","intent":"Inspecting tight log"}`),
						Type:      "function",
					}), nil
				}
				return llm.Response{}, permErr
			},
		}
		fbc.Register(fbAdapter)

		primary := resolveTestProfile("lunaroute", lunarouteInstance(map[string]registry.Model{
			"tiny-fallback": {
				Caps: registry.Caps{Reasoning: new(false), ContextWindow: new(9_500)},
			},
		}), "glm-5.2-nvfp4")

		policy := llm.RetryPolicy{MaxRetries: 0}
		fbSess, err := NewSession(fbc, withTestSessionNamer(fbc, primary), execenv.NewLocalExecutionEnvironment(fbDir), SessionConfig{
			StateDir:        t.TempDir(),
			MemoryStateRoot: t.TempDir(),
			MemoryProjectID: "fold-fb-tight",
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-AGENTS.md"),
			LLMRetryPolicy:  &policy,
			ModelFallbacks:  []string{"tiny-fallback"},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer fbSess.Close()

		if _, err := fbSess.ProcessInput(tripwireCtx(t), "inspect tight.log", nil); err != nil {
			t.Fatalf("ProcessInput failed on smaller fallback instead of retrying with digest: %v", err)
		}
		if primaryCalls != 2 {
			t.Fatalf("primaryCalls = %d, want 2 (fallback must admit digest directly without compacting and re-hitting failed primary)", primaryCalls)
		}
		if fbDelivered == "" || strings.Contains(fbDelivered, "TIGHT_BUDGET_MIDDLE_9912") {
			t.Fatalf("fallback request missing digest or still carried preview (len=%d)", len(fbDelivered))
		}
		if jobRefTokenRe.FindString(fbDelivered) == "" {
			t.Fatalf("fallback digest missing recoverable job ref:\n%s", fbDelivered)
		}
	})

	t.Run("anthropic_budget_thinking_min_output_retries_with_digest", func(t *testing.T) {
		t.Parallel()
		btDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(btDir, "tight.log"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		btc := llm.NewClient()
		var btSess *Session
		btAdapter := newFakeAdapter("anthropic",
			func(req llm.Request) llm.Response {
				// Preview request totals ~14,731 tokens (including tool schemas);
				// window=15,200 leaves ~469 output tokens (1..1024), so route.admit
				// succeeds while starving Anthropic budget thinking unless retried with digest.
				btSess.profile = withContextWindow(btSess.currentProfile(), 15_200)
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "sh_bt",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"cat tight.log","intent":"Inspecting tight log"}`),
					Type:      "function",
				})
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("done_bt", "ok"))
			},
		)
		btc.Register(btAdapter)

		prof := newAnthropicProfile("claude-opus-4-5")
		res := prof.Resolved()
		res.Caps.ThinkingShape = new("budget")
		res.Caps.Reasoning = new(true)
		prof = prof.WithResolved(res)

		btSess = newSession(t, withClient(btc), withProfile(prof), withDir(btDir), withConfig(SessionConfig{
			StateDir:         t.TempDir(),
			MemoryStateRoot:  t.TempDir(),
			MemoryProjectID:  "fold-bt-min-out",
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-AGENTS.md"),
			ReasoningEffort:  "medium",
			CompactAtPercent: 99,
		}))
		defer btSess.Close()

		if _, err := btSess.ProcessInput(tripwireCtx(t), "inspect tight.log", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		btReqs := btAdapter.Requests()
		if len(btReqs) < 2 {
			t.Fatalf("requests = %d, want >= 2", len(btReqs))
		}
		if btReqs[1].MaxTokens == nil || *btReqs[1].MaxTokens <= llm.MinimumThinkingBudgetTokens {
			gotMT := 0
			if btReqs[1].MaxTokens != nil {
				gotMT = *btReqs[1].MaxTokens
			}
			t.Fatalf("Turn k MaxTokens = %d, want > %d so Anthropic budget thinking does not reject", gotMT, llm.MinimumThinkingBudgetTokens)
		}
		if strings.Contains(toolResultTextForCall(btReqs[1], "sh_bt"), "TIGHT_BUDGET_MIDDLE_9912") {
			t.Fatal("budget-thinking starvation should have fallen back to digest")
		}
	})
}

func TestToolOutputFold_CompactionPreservesSurvivingPendingPreview(t *testing.T) {
	t.Parallel()
	sess, _ := newCompactableSession(t)
	drainSessionEvents(sess)

	seedNumberedSessionHistory(t, sess, 12)
	sess.mu.Lock()
	inFlightBase := len(sess.history)
	sess.history = append(sess.history,
		schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("inspect latest")},
		schema.Turn{
			Kind: schema.TurnAssistant,
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "surviving_call", Name: "shell", Arguments: []byte(`{}`)}},
				},
			},
		},
		schema.Turn{
			Kind: schema.TurnToolResults,
			Message: llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "surviving_call", Name: "shell", Content: "COMPACT_DIGEST"}},
				},
			},
		},
	)
	sess.turnHistoryBaseline = inFlightBase
	sess.pendingToolPreviews = map[string]string{
		"evicted_old_call": "OLD_PREVIEW_DROPPED",
		"surviving_call":   "SURVIVING_FULL_PREVIEW_BODY",
	}
	sess.mu.Unlock()

	if err := sess.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	_, _, _, req, _, _, err := sess.prepareModelRequestWithError(tripwireCtx(t), 1, &events.RoundTimings{})
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	got := toolResultTextForCall(req, "surviving_call")
	if got != "SURVIVING_FULL_PREVIEW_BODY" {
		t.Fatalf("surviving tool result after compaction = %q, want SURVIVING_FULL_PREVIEW_BODY", got)
	}
	if req.UncachedTailMessages < 1 {
		t.Fatalf("UncachedTailMessages after compaction = %d, want >= 1", req.UncachedTailMessages)
	}
	sess.mu.Lock()
	_, keptEvicted := sess.pendingToolPreviews["evicted_old_call"]
	sess.mu.Unlock()
	if keptEvicted {
		t.Fatal("evicted_old_call was not pruned from pendingToolPreviews during compaction")
	}
}
