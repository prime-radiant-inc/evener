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
	"unicode/utf8"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

var (
	jobRefTokenRe        = regexp.MustCompile(`job:job_[A-Za-z0-9_]+`)
	artifactRefTokenRe   = regexp.MustCompile(`artifact:[A-Za-z0-9_]+`)
	offsetBytesTokenRe   = regexp.MustCompile(`offset_bytes=(\d+)`)
	expandTurnTokenRe    = regexp.MustCompile(`expand_turn=(\d+)`)
	readTranscriptCallRe = regexp.MustCompile(`read_transcript\([^)]*\)`)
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
	beforeMsgs, uncachedBefore := overlayPendingToolPreviewsMessages(expandHistory(turns, replayScope{}), turns, previews)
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
	afterMsgs, uncachedAfter := overlayPendingToolPreviewsMessages(expandHistory(consumedTurns, replayScope{}), consumedTurns, previews)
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
	pausedMsgs, uncachedPaused := overlayPendingToolPreviewsMessages(expandHistory(pausedTurns, replayScope{}), pausedTurns, previews)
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

func TestToolOutputFold_DigestWithRefPreserves500ByteFinalDiagnosticLine(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	for i := range 60 {
		fmt.Fprintf(&b, "build step %02d ok %s\n", i, strings.Repeat("p", 40))
	}
	finalDiag := "FINAL_DIAG_500: " + strings.Repeat("d", 483) + "\n"
	b.WriteString(finalDiag)
	raw := b.String()

	got := shellInlineDigestWithinWithRef(raw, int64(len(raw)), 0, 0, shellToolResultDefaultMaxChars, "job:job_0123456789abcdef_0123456789ab")
	if !strings.Contains(got, "FINAL_DIAG_500:") {
		t.Fatalf("digest with transcriptRef dropped 500-byte final diagnostic line:\n%s", got)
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
			sess.mu.Lock()
			sess.profile = withContextWindow(sess.profile, baseEst+3_500)
			sess.mu.Unlock()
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
				btSess.mu.Lock()
				btSess.profile = withContextWindow(btSess.profile, 15_200)
				btSess.mu.Unlock()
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

	t.Run("tight_primary_declines_preview_while_larger_fallback_still_receives_it", func(t *testing.T) {
		t.Parallel()
		fbDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(fbDir, "tight.log"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		fbc := llm.NewClient()
		permErr := llm.ErrorFromHTTPStatus("lunaroute", 403, "primary quota exceeded", nil, nil)
		primaryCalls := 0
		var primaryTurnK string
		var primaryUncached int
		var fbDelivered string
		var fbUncached int
		fbAdapter := &agenttest.ModelTrackingAdapter{
			Provider: "lunaroute",
			Respond: func(req llm.Request) (llm.Response, error) {
				if req.Model == "large-fallback" {
					fbDelivered = toolResultTextForCall(req, "sh_fb_large")
					fbUncached = req.UncachedTailMessages
					return agenttest.ToolCallResponse(communicateCall("done_fb_large", "ok")), nil
				}
				primaryCalls++
				if primaryCalls == 1 {
					return agenttest.ToolCallResponse(llm.ToolCallData{
						ID:        "sh_fb_large",
						Name:      "shell",
						Arguments: json.RawMessage(`{"command":"cat tight.log","intent":"Inspecting tight log"}`),
						Type:      "function",
					}), nil
				}
				primaryTurnK = toolResultTextForCall(req, "sh_fb_large")
				primaryUncached = req.UncachedTailMessages
				return llm.Response{}, permErr
			},
		}
		fbc.Register(fbAdapter)

		primary := resolveTestProfile("lunaroute", lunarouteInstance(map[string]registry.Model{
			"tiny-primary": {
				Caps: registry.Caps{Reasoning: new(false), ContextWindow: new(9_500)},
			},
			"large-fallback": {
				Caps: registry.Caps{Reasoning: new(false), ContextWindow: new(200_000)},
			},
		}), "tiny-primary")

		policy := llm.RetryPolicy{MaxRetries: 0}
		fbSess, err := NewSession(fbc, withTestSessionNamer(fbc, primary), execenv.NewLocalExecutionEnvironment(fbDir), SessionConfig{
			StateDir:        t.TempDir(),
			MemoryStateRoot: t.TempDir(),
			MemoryProjectID: "fold-fb-large",
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-AGENTS.md"),
			LLMRetryPolicy:  &policy,
			ModelFallbacks:  []string{"large-fallback"},
		})
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer fbSess.Close()

		if _, err := fbSess.ProcessInput(tripwireCtx(t), "inspect tight.log", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		if strings.Contains(primaryTurnK, "TIGHT_BUDGET_MIDDLE_9912") || primaryUncached != 0 {
			t.Fatalf("tight primary should have dispatched digest (uncached=%d len=%d)", primaryUncached, len(primaryTurnK))
		}
		if !strings.Contains(fbDelivered, "TIGHT_BUDGET_MIDDLE_9912") {
			t.Fatalf("larger fallback lost one-turn preview after tight primary declined (len=%d)", len(fbDelivered))
		}
		if fbUncached < 1 {
			t.Fatalf("larger fallback UncachedTailMessages = %d, want >= 1", fbUncached)
		}
	})

	t.Run("appended_skill_reload_overflowing_preview_falls_back_to_digest", func(t *testing.T) {
		t.Parallel()
		skDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(skDir, "tight.log"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		skillsRoot := t.TempDir()
		heavySkillDir := filepath.Join(skillsRoot, "heavy-skill")
		if err := os.MkdirAll(heavySkillDir, 0o755); err != nil {
			t.Fatal(err)
		}
		skillFile := filepath.Join(heavySkillDir, "SKILL.md")
		skillBody := "---\nname: heavy-skill\ndescription: Heavy reload test skill\n---\nHEAVY_SKILL_SENTINEL_9911\n" + strings.Repeat("skill guidance line with padding words\n", 360)
		if err := os.WriteFile(skillFile, []byte(skillBody), 0o644); err != nil {
			t.Fatal(err)
		}

		skc := llm.NewClient()
		var skSess *Session
		skAdapter := newFakeAdapter("anthropic",
			func(llm.Request) llm.Response {
				// Window=18,500 fits the ~14,731-token preview BEFORE skill reload
				// (leaving ~3,769 > 1,024 thinking tokens), while appending the ~3,500-token
				// reloaded skill pushes preview total to ~18,231 (leaving < 1,024 tokens).
				skSess.mu.Lock()
				skSess.profile = withContextWindow(skSess.profile, 18_500)
				skSess.skillLifecycle.Obligations = append(skSess.skillLifecycle.Obligations, schema.SkillDeliveryObligation{
					InvocationID: "inv-skill-overflow",
					Identity:     schema.SkillContentIdentity{Name: "heavy-skill", DeclaredName: "heavy-skill", Source: skillFile},
					Route:        "model_tool",
				})
				skSess.skillLifecycle.Revision++
				skSess.mu.Unlock()
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "sh_skill_ov",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"cat tight.log","intent":"Inspecting tight log"}`),
					Type:      "function",
				})
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("done_sk", "ok"))
			},
		)
		skc.Register(skAdapter)

		prof := newAnthropicProfile("claude-opus-4-5")
		res := prof.Resolved()
		res.Caps.ThinkingShape = new("budget")
		res.Caps.Reasoning = new(true)
		prof = prof.WithResolved(res)

		skSess = newSession(t, withClient(skc), withProfile(prof), withDir(skDir), withConfig(SessionConfig{
			StateDir:         t.TempDir(),
			MemoryStateRoot:  t.TempDir(),
			MemoryProjectID:  "fold-skill-overflow",
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-AGENTS.md"),
			SkillsDirs:       []string{skillsRoot},
			ReasoningEffort:  "medium",
			CompactAtPercent: 99,
		}))
		defer skSess.Close()

		if _, err := skSess.ProcessInput(tripwireCtx(t), "inspect tight.log", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		skReqs := skAdapter.Requests()
		if len(skReqs) < 2 {
			t.Fatalf("requests = %d, want >= 2", len(skReqs))
		}
		if skReqs[1].MaxTokens == nil || *skReqs[1].MaxTokens <= llm.MinimumThinkingBudgetTokens {
			gotMT := 0
			if skReqs[1].MaxTokens != nil {
				gotMT = *skReqs[1].MaxTokens
			}
			t.Fatalf("Turn k MaxTokens after skill rebuild = %d, want > %d", gotMT, llm.MinimumThinkingBudgetTokens)
		}
		if !requestContainsText(skReqs[1], "HEAVY_SKILL_SENTINEL_9911") {
			t.Fatal("Turn k request missing reloaded skill body")
		}
		if strings.Contains(toolResultTextForCall(skReqs[1], "sh_skill_ov"), "TIGHT_BUDGET_MIDDLE_9912") {
			t.Fatal("skill-rebuild overflow should have fallen back to digest")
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

func TestToolOutputFold_ForkContextAndResumeFoldConsumedGrepWithWorkingTranscriptRef(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateDir := t.TempDir()
	memDir := t.TempDir()
	noAgents := filepath.Join(t.TempDir(), "no-AGENTS.md")

	// ~10 KiB across 150 lines: above oneTurnGrepFoldMinBytes (6 KiB) and below
	// defaultToolLimit("grep") (20 KiB / 200 lines), so persisted transcript keeps
	// the raw untruncated grep result.
	var grepLines []string
	for i := range 150 {
		sentinel := "row"
		if i == 75 {
			sentinel = "GREP_CONSUMED_MID_4419"
		}
		grepLines = append(grepLines, fmt.Sprintf("NEEDLE_4419 %04d %s %s", i, sentinel, strings.Repeat("g", 44)))
	}
	if err := os.WriteFile(filepath.Join(dir, "corpus.txt"), []byte(strings.Join(grepLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	type childCapture struct {
		firstReq  llm.Request
		secondReq llm.Request
	}
	childDone := make(chan childCapture, 1)
	step := 0
	var capturedFirst llm.Request
	parentClient := llm.NewClient()
	parentAdapter := newFakeAdapter("anthropic",
		func(llm.Request) llm.Response {
			step++
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "grep_parent",
				Name:      "grep",
				Arguments: json.RawMessage(`{"pattern":"NEEDLE_4419","intent":"Searching corpus"}`),
				Type:      "function",
			})
		},
		func(llm.Request) llm.Response {
			step++
			return agenttest.ToolCallResponse(communicateCall("done_parent", "parent done"))
		},
		func(req llm.Request) llm.Response {
			step++
			capturedFirst = req
			inherited := toolResultTextForCall(req, "grep_parent")
			m := expandTurnTokenRe.FindStringSubmatch(inherited)
			expandTurn := 0
			if len(m) == 2 {
				_, _ = fmt.Sscanf(m[1], "%d", &expandTurn)
			}
			readArgs, _ := json.Marshal(map[string]any{
				"transcript_ref": "current",
				"expand_turn":    expandTurn,
				"intent":         "Recovering inherited grep output",
			})
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "child_read_tx",
				Name:      "read_transcript",
				Arguments: readArgs,
				Type:      "function",
			})
		},
		func(req llm.Request) llm.Response {
			step++
			childDone <- childCapture{firstReq: capturedFirst, secondReq: req}
			return agenttest.ToolCallResponse(communicateCall("done_child", "child ok"))
		},
	)
	parentClient.Register(parentAdapter)

	parentSess := newSession(t, withClient(parentClient), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{
		StateDir:         stateDir,
		MemoryStateRoot:  memDir,
		MemoryProjectID:  "fold-grep-rebuild",
		AgentsDocPath:    noAgents,
		MaxSubagentDepth: 2,
	}))
	defer parentSess.Close()

	if _, err := parentSess.ProcessInput(tripwireCtx(t), "search corpus", nil); err != nil {
		t.Fatalf("parent ProcessInput: %v", err)
	}

	// Saved parent transcript on disk must retain the full untruncated grep output.
	rawParentTranscript, err := os.ReadFile(filepath.Join(stateDir, "sessions", parentSess.ID()+".transcript.jsonl"))
	if err != nil {
		t.Fatalf("read parent transcript: %v", err)
	}
	if !strings.Contains(string(rawParentTranscript), "GREP_CONSUMED_MID_4419") {
		t.Fatal("saved parent transcript lost full grep output")
	}

	t.Run("restore_session", func(t *testing.T) {
		savedMeta, err := schema.LoadSessionMeta(stateDir, parentSess.ID())
		if err != nil {
			t.Fatalf("LoadSessionMeta: %v", err)
		}
		restoreClient := llm.NewClient()
		restoreAdapter := newFakeAdapter("anthropic",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("done_restored", "restored ok"))
			},
		)
		restoreClient.Register(restoreAdapter)

		restored, err := RestoreSessionFromMetaWithConfig(
			restoreClient,
			newAnthropicProfile("claude-test"),
			execenv.NewLocalExecutionEnvironment(dir),
			savedMeta,
			RestoreSessionConfig{
				StateDir:        stateDir,
				MemoryStateRoot: memDir,
			},
		)
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		defer restored.Close()

		if _, err := restored.ProcessInput(tripwireCtx(t), "continue after resume", nil); err != nil {
			t.Fatalf("restored ProcessInput: %v", err)
		}
		rReqs := restoreAdapter.Requests()
		if len(rReqs) < 1 {
			t.Fatal("restored session issued no requests")
		}
		resumedGrep := toolResultTextForCall(rReqs[0], "grep_parent")
		if strings.Contains(resumedGrep, "GREP_CONSUMED_MID_4419") {
			t.Fatalf("resumed session replayed full 10 KiB grep instead of digest (len=%d)", len(resumedGrep))
		}
		if len(resumedGrep) >= 3500 {
			t.Fatalf("resumed grep len = %d, want compact digest < 3500", len(resumedGrep))
		}
		calls := readTranscriptCallRe.FindAllString(resumedGrep, -1)
		if len(calls) != 1 || strings.Contains(resumedGrep, "offset_bytes=") || strings.Contains(resumedGrep, "<ref>") {
			t.Fatalf("resumed grep digest should advertise sole current+expand_turn recovery call, got calls=%v:\n%s", calls, resumedGrep)
		}
		m := expandTurnTokenRe.FindStringSubmatch(calls[0])
		if len(m) != 2 {
			t.Fatalf("resumed grep digest missing expand_turn recovery ref:\n%s", resumedGrep)
		}
		var expandTurn int
		_, _ = fmt.Sscanf(m[1], "%d", &expandTurn)
		readArgs, _ := json.Marshal(map[string]any{
			"transcript_ref": "current",
			"expand_turn":    expandTurn,
			"intent":         "Recovering consumed grep turn after cold resume",
		})
		recovered := restored.reg.ExecuteCall(context.Background(), restored.env, llm.ToolCallData{
			ID:        "restore_read_tx",
			Name:      "read_transcript",
			Arguments: readArgs,
		})
		if recovered.IsError || !strings.Contains(recovered.Output, "GREP_CONSUMED_MID_4419") {
			t.Fatalf("restored read_transcript(current, expand_turn=%d) failed: err=%v out=%q", expandTurn, recovered.IsError, recovered.Output)
		}
	})

	t.Run("fork_context_delegate", func(t *testing.T) {
		dArgs, err := decodeDelegateArgs(map[string]any{
			"prompt":               "inspect inherited grep context",
			"delegation_allowance": float64(0),
			"fork_context":         true,
		})
		if err != nil {
			t.Fatal(err)
		}
		dRes := parentSess.createDelegate(tripwireCtx(t), dArgs)
		if dRes.Err != nil {
			t.Fatalf("createDelegate: %v", dRes.Err)
		}

		var capRes childCapture
		select {
		case capRes = <-childDone:
		case <-tripwireCtx(t).Done():
			t.Fatal("timed out waiting for fork_context child turns")
		}

		inheritedGrep := toolResultTextForCall(capRes.firstReq, "grep_parent")
		if strings.Contains(inheritedGrep, "GREP_CONSUMED_MID_4419") {
			t.Fatalf("fork_context child replayed full 10 KiB grep instead of digest (len=%d)", len(inheritedGrep))
		}
		if len(inheritedGrep) >= 3500 {
			t.Fatalf("fork_context inherited grep len = %d, want compact digest < 3500", len(inheritedGrep))
		}
		childCalls := readTranscriptCallRe.FindAllString(inheritedGrep, -1)
		if len(childCalls) != 1 || strings.Contains(inheritedGrep, "offset_bytes=") || strings.Contains(inheritedGrep, "<ref>") {
			t.Fatalf("fork_context grep digest should advertise sole current+expand_turn recovery call, got calls=%v:\n%s", childCalls, inheritedGrep)
		}
		if expandTurnTokenRe.FindString(childCalls[0]) == "" {
			t.Fatalf("fork_context grep digest missing expand_turn recovery ref:\n%s", inheritedGrep)
		}
		recoveredInChild := toolResultTextForCall(capRes.secondReq, "child_read_tx")
		if !strings.Contains(recoveredInChild, "GREP_CONSUMED_MID_4419") {
			t.Fatalf("child read_transcript(current, expand_turn) failed to recover grep output:\n%s", recoveredInChild)
		}
	})

	t.Run("truncated_grep_keeps_live_artifact_on_fork_and_falls_back_when_expired", func(t *testing.T) {
		bigDir := t.TempDir()
		bigStateDir := t.TempDir()
		var bigLines []string
		for i := range 260 {
			tag := "row"
			if i == 50 {
				tag = "SAVED_PREFIX_SENTINEL_8801"
			}
			if i == 165 {
				tag = "BEYOND_CUTOFF_SENTINEL_8803"
			}
			bigLines = append(bigLines, fmt.Sprintf("BIGROW_88 %04d %s %s", i, tag, strings.Repeat("b", 96)))
		}
		if err := os.WriteFile(filepath.Join(bigDir, "bigcorpus.txt"), []byte(strings.Join(bigLines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		type forkBigCapture struct {
			firstReq  llm.Request
			secondReq llm.Request
		}
		forkDone := make(chan forkBigCapture, 1)
		var firstChildReq llm.Request
		bc := llm.NewClient()
		ba := newFakeAdapter("anthropic",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "grep_big_parent",
					Name:      "grep",
					Arguments: json.RawMessage(`{"pattern":"BIGROW_88","max_results":180,"intent":"Searching 30 KiB corpus"}`),
					Type:      "function",
				})
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("done_big_parent", "parent done"))
			},
			func(req llm.Request) llm.Response {
				firstChildReq = req
				inherited := toolResultTextForCall(req, "grep_big_parent")
				artRef := artifactRefTokenRe.FindString(inherited)
				readArgs, _ := json.Marshal(map[string]any{
					"transcript_ref": artRef,
					"output_match":   "BEYOND_CUTOFF_SENTINEL_8803",
					"intent":         "Searching live shared artifact beyond registry cutoff",
				})
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "child_read_art",
					Name:      "read_transcript",
					Arguments: readArgs,
					Type:      "function",
				})
			},
			func(req llm.Request) llm.Response {
				forkDone <- forkBigCapture{firstReq: firstChildReq, secondReq: req}
				return agenttest.ToolCallResponse(communicateCall("done_big_child", "child ok"))
			},
		)
		bc.Register(ba)

		bigParent := newSession(t, withClient(bc), withProfile(newAnthropicProfile("claude-test")), withDir(bigDir), withConfig(SessionConfig{
			StateDir:         bigStateDir,
			MemoryStateRoot:  memDir,
			MemoryProjectID:  "fold-grep-big-fork",
			AgentsDocPath:    noAgents,
			MaxSubagentDepth: 2,
		}))

		if _, err := bigParent.ProcessInput(tripwireCtx(t), "search bigcorpus", nil); err != nil {
			t.Fatalf("bigParent ProcessInput: %v", err)
		}

		// Cold restore BEFORE spawning delegate: fresh artifactStore does not hold parent's artifact,
		// so restored digest must fall back to current + expand_turn.
		savedBigMeta, err := schema.LoadSessionMeta(bigStateDir, bigParent.ID())
		if err != nil {
			t.Fatalf("LoadSessionMeta: %v", err)
		}
		rc := llm.NewClient()
		ra := newFakeAdapter("anthropic",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("done_big_restore", "ok"))
			},
		)
		rc.Register(ra)
		coldRestored, err := RestoreSessionFromMetaWithConfig(
			rc,
			newAnthropicProfile("claude-test"),
			execenv.NewLocalExecutionEnvironment(bigDir),
			savedBigMeta,
			RestoreSessionConfig{StateDir: bigStateDir, MemoryStateRoot: memDir},
		)
		if err != nil {
			t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
		}
		if _, err := coldRestored.ProcessInput(tripwireCtx(t), "resume after restart", nil); err != nil {
			t.Fatalf("coldRestored ProcessInput: %v", err)
		}
		coldRestored.Close()
		coldDigest := toolResultTextForCall(ra.Requests()[0], "grep_big_parent")
		if artifactRefTokenRe.FindString(coldDigest) != "" || expandTurnTokenRe.FindString(coldDigest) == "" {
			t.Fatalf("cold restore with expired artifact should fall back to expand_turn:\n%s", coldDigest)
		}

		// Live fork_context delegate shares parent's artifactStore, so rebuilt digest must keep artifact:<id>.
		dArgs, err := decodeDelegateArgs(map[string]any{
			"prompt":               "find match beyond 20k cutoff",
			"delegation_allowance": float64(0),
			"fork_context":         true,
		})
		if err != nil {
			t.Fatal(err)
		}
		dRes := bigParent.createDelegate(tripwireCtx(t), dArgs)
		if dRes.Err != nil {
			t.Fatalf("createDelegate: %v", dRes.Err)
		}
		var fc forkBigCapture
		select {
		case fc = <-forkDone:
		case <-tripwireCtx(t).Done():
			t.Fatal("timed out waiting for fork_context big grep child")
		}
		bigParent.Close()

		forkDigest := toolResultTextForCall(fc.firstReq, "grep_big_parent")
		if artifactRefTokenRe.FindString(forkDigest) == "" {
			t.Fatalf("fork_context digest stripped live artifact:<id> reference:\n%s", forkDigest)
		}
		artRecovered := toolResultTextForCall(fc.secondReq, "child_read_art")
		if !strings.Contains(artRecovered, "BEYOND_CUTOFF_SENTINEL_8803") {
			t.Fatalf("fork_context child failed to recover beyond-cutoff match from live artifact:\n%s", artRecovered)
		}
	})
}

func TestToolOutputFold_StrategyOnlyOutputLimitPreservesRegistryResultAcrossLiveAndRebuild(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateDir := t.TempDir()
	memDir := t.TempDir()
	noAgents := filepath.Join(t.TempDir(), "no-AGENTS.md")

	// ~25 KiB across 160 lines (< 200 line cap, > 20,000 char cap):
	// Strategy: tail drops HEAD_ONLY_SENTINEL_1102 and keeps TAIL_ONLY_SENTINEL_9904.
	var grepLines []string
	for i := range 160 {
		tag := "row"
		if i == 2 {
			tag = "HEAD_ONLY_SENTINEL_1102"
		}
		if i == 157 {
			tag = "TAIL_ONLY_SENTINEL_9904"
		}
		grepLines = append(grepLines, fmt.Sprintf("TAILMATCH %04d %s %s", i, tag, strings.Repeat("t", 140)))
	}
	if err := os.WriteFile(filepath.Join(dir, "tailcorpus.txt"), []byte(strings.Join(grepLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := llm.NewClient()
	adapter := newFakeAdapter("anthropic",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "grep_tail",
				Name:      "grep",
				Arguments: json.RawMessage(`{"pattern":"TAILMATCH","max_results":180,"intent":"Searching tail corpus"}`),
				Type:      "function",
			})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("done_tail", "ok"))
		},
	)
	c.Register(adapter)

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{
		StateDir:        stateDir,
		MemoryStateRoot: memDir,
		MemoryProjectID: "fold-grep-tail-strategy",
		AgentsDocPath:   noAgents,
		ToolOutputLimits: map[string]schema.ToolOutputLimit{
			"grep": {Strategy: schema.TruncTail},
		},
	}))
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "search tailcorpus", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 2 {
		t.Fatalf("requests = %d, want >= 2", len(reqs))
	}
	liveOut := toolResultTextForCall(reqs[1], "grep_tail")
	if strings.Contains(liveOut, "HEAD_ONLY_SENTINEL_1102") || !strings.Contains(liveOut, "TAIL_ONLY_SENTINEL_9904") {
		t.Fatalf("live request ignored Strategy=tail override (len=%d)", len(liveOut))
	}
	if reqs[1].UncachedTailMessages != 0 {
		t.Fatalf("live request UncachedTailMessages = %d, want 0 when explicit Strategy override is set", reqs[1].UncachedTailMessages)
	}

	savedMeta, err := schema.LoadSessionMeta(stateDir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	rc := llm.NewClient()
	ra := newFakeAdapter("anthropic",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("done_resumed_tail", "ok"))
		},
	)
	rc.Register(ra)
	restored, err := RestoreSessionFromMetaWithConfig(
		rc,
		newAnthropicProfile("claude-test"),
		execenv.NewLocalExecutionEnvironment(dir),
		savedMeta,
		RestoreSessionConfig{StateDir: stateDir, MemoryStateRoot: memDir},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer restored.Close()

	if _, err := restored.ProcessInput(tripwireCtx(t), "follow up", nil); err != nil {
		t.Fatalf("restored ProcessInput: %v", err)
	}
	rReqs := ra.Requests()
	if len(rReqs) < 1 {
		t.Fatal("restored session issued no requests")
	}
	resumedOut := toolResultTextForCall(rReqs[0], "grep_tail")
	if resumedOut != liveOut {
		t.Fatalf("resumed grep output changed under Strategy=tail override: got len=%d want len=%d", len(resumedOut), len(liveOut))
	}
}

func TestToolOutputFold_LineWindowedShortShellDeliversOneTurnPreviewThenFolds(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// 150 short lines (~2.4 KiB < 6 KiB shellRideWholeBytes, > 120 default MaxLines):
	// disp.Keep windows rendered into a job digest, so Turn k must still deliver
	// the full 150 lines uncached rather than forcing an extra read_transcript round.
	var lines []string
	for i := range 150 {
		tag := "item"
		if i == 75 {
			tag = "SHORT_LINE_MID_5501"
		}
		lines = append(lines, fmt.Sprintf("%03d %s", i, tag))
	}
	if err := os.WriteFile(filepath.Join(dir, "short150.txt"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := llm.NewClient()
	adapter := newFakeAdapter("anthropic",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "sh_150",
				Name:      "shell",
				Arguments: json.RawMessage(`{"command":"cat short150.txt","intent":"Listing 150 short lines"}`),
				Type:      "function",
			})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "ls_after_150",
				Name:      "list_dir",
				Arguments: json.RawMessage(`{"intent":"Checking workspace"}`),
				Type:      "function",
			})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("done_150", "ok"))
		},
	)
	c.Register(adapter)

	sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{
		StateDir:        t.TempDir(),
		MemoryStateRoot: t.TempDir(),
		MemoryProjectID: "fold-short-150-lines",
		AgentsDocPath:   filepath.Join(t.TempDir(), "no-AGENTS.md"),
	}))
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "cat short150.txt", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 3 {
		t.Fatalf("requests = %d, want >= 3", len(reqs))
	}
	if !strings.Contains(toolResultTextForCall(reqs[1], "sh_150"), "SHORT_LINE_MID_5501") {
		t.Fatal("Turn k dropped middle lines of 150-line <6 KiB disp.Keep shell result")
	}
	if strings.Contains(toolResultTextForCall(reqs[2], "sh_150"), "SHORT_LINE_MID_5501") {
		t.Fatal("Turn k+1 failed to fold 150-line shell result to digest")
	}
}

func TestToolOutputFold_ProviderContextLengthRetryDropsPendingPreview(t *testing.T) {
	t.Parallel()
	ctxLenErr := llm.ErrorFromHTTPStatus("anthropic", 400,
		"prompt is too long: 90000 tokens > 40000 maximum", nil, nil)
	if llm.Kind(ctxLenErr) != llm.KindContextLength {
		t.Fatalf("fixture kind = %v, want KindContextLength", llm.Kind(ctxLenErr))
	}

	t.Run("repeated_preview_rejections_retry_digest_without_compacting", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		var lines []string
		for i := range 260 {
			tag := "row"
			if i == 130 {
				tag = "CTXLEN_RETRY_MID_8490"
			}
			lines = append(lines, fmt.Sprintf("CTXLEN_8490 %04d %s %s", i, tag, strings.Repeat("x", 84)))
		}
		if err := os.WriteFile(filepath.Join(dir, "corpus.txt"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		c := llm.NewClient()
		secondIssued := false
		adapter := &agenttest.ModelTrackingAdapter{
			Provider: "anthropic",
			Respond: func(req llm.Request) (llm.Response, error) {
				if toolResultTextForCall(req, "gr_ctxlen_1") == "" {
					return agenttest.ToolCallResponse(llm.ToolCallData{
						ID:        "gr_ctxlen_1",
						Name:      "grep",
						Arguments: json.RawMessage(`{"pattern":"CTXLEN_8490","max_results":300,"intent":"Searching corpus first pass"}`),
						Type:      "function",
					}), nil
				}
				if strings.Contains(toolResultTextForCall(req, "gr_ctxlen_1"), "CTXLEN_RETRY_MID_8490") {
					return llm.Response{}, ctxLenErr
				}
				if !secondIssued {
					secondIssued = true
					return agenttest.ToolCallResponse(llm.ToolCallData{
						ID:        "gr_ctxlen_2",
						Name:      "grep",
						Arguments: json.RawMessage(`{"pattern":"CTXLEN_8490","max_results":300,"intent":"Searching corpus second pass"}`),
						Type:      "function",
					}), nil
				}
				if strings.Contains(toolResultTextForCall(req, "gr_ctxlen_2"), "CTXLEN_RETRY_MID_8490") {
					return llm.Response{}, ctxLenErr
				}
				return agenttest.ToolCallResponse(communicateCall("done_ctxlen", "ok")), nil
			},
		}
		c.Register(adapter)

		sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{
			StateDir:        t.TempDir(),
			MemoryStateRoot: t.TempDir(),
			MemoryProjectID: "fold-ctxlen-retry",
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-AGENTS.md"),
		}))
		defer sess.Close()

		if _, err := sess.ProcessInput(tripwireCtx(t), "search corpus twice", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		reqs := adapter.Requests()
		if len(reqs) != 5 {
			t.Fatalf("requests = %d, want 5 (grep1, rejected preview1, digest1->grep2, rejected preview2, digest2->done)", len(reqs))
		}
		for _, pair := range []struct {
			rejectedIdx int
			retryIdx    int
			callID      string
		}{
			{rejectedIdx: 1, retryIdx: 2, callID: "gr_ctxlen_1"},
			{rejectedIdx: 3, retryIdx: 4, callID: "gr_ctxlen_2"},
		} {
			if reqs[pair.rejectedIdx].UncachedTailMessages < 1 || !strings.Contains(toolResultTextForCall(reqs[pair.rejectedIdx], pair.callID), "CTXLEN_RETRY_MID_8490") {
				t.Fatalf("request %d (%s) did not carry the one-turn preview (uncached=%d)", pair.rejectedIdx, pair.callID, reqs[pair.rejectedIdx].UncachedTailMessages)
			}
			retryOut := toolResultTextForCall(reqs[pair.retryIdx], pair.callID)
			if strings.Contains(retryOut, "CTXLEN_RETRY_MID_8490") {
				t.Fatalf("retry %d (%s) re-dispatched the rejected preview instead of the compact digest:\n%s", pair.retryIdx, pair.callID, retryOut)
			}
			if artifactRefTokenRe.FindString(retryOut) == "" && jobRefTokenRe.FindString(retryOut) == "" {
				t.Fatalf("retry %d (%s) digest missing recoverable ref:\n%s", pair.retryIdx, pair.callID, retryOut)
			}
		}
		sess.mu.Lock()
		remaining := len(sess.pendingToolPreviews)
		var compacted bool
		for _, turn := range sess.history {
			if turn.Kind == schema.TurnSummary {
				compacted = true
			}
		}
		sess.mu.Unlock()
		if compacted {
			t.Fatal("preview-only context-length rejection ran destructive context compaction before trying the compact digest")
		}
		if remaining != 0 {
			t.Fatalf("pendingToolPreviews kept %d entries after provider context-length rejections", remaining)
		}
	})

	t.Run("declined_preview_does_not_reoverlay_after_digest_compaction", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		var lines []string
		for i := range 260 {
			tag := "row"
			if i == 130 {
				tag = "DECLINED_MID_8490"
			}
			lines = append(lines, fmt.Sprintf("DECLINED_8490 %04d %s %s", i, tag, strings.Repeat("d", 82)))
		}
		if err := os.WriteFile(filepath.Join(dir, "corpus.txt"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		c := llm.NewClient()
		digestRejected := false
		adapter := &agenttest.ModelTrackingAdapter{
			Provider: "anthropic",
			Respond: func(req llm.Request) (llm.Response, error) {
				if toolResultTextForCall(req, "gr_declined") == "" {
					// Compaction calls the client with zero tools; let it summarize cleanly.
					if len(req.Tools) == 0 {
						return llm.Response{Message: llm.Assistant("summary")}, nil
					}
					resp := agenttest.ToolCallResponse(llm.ToolCallData{
						ID:        "gr_declined",
						Name:      "grep",
						Arguments: json.RawMessage(`{"pattern":"DECLINED_8490","max_results":300,"intent":"Searching corpus"}`),
						Type:      "function",
					})
					resp.Usage = llm.Usage{InputTokens: 46_000}
					return resp, nil
				}
				if !digestRejected {
					digestRejected = true
					return llm.Response{}, ctxLenErr
				}
				return agenttest.ToolCallResponse(communicateCall("done_declined", "ok")), nil
			},
		}
		c.Register(adapter)

		sess := newSession(t, withClient(c), withProfile(withContextWindow(newAnthropicProfile("claude-test"), 50_000)), withDir(dir), withConfig(SessionConfig{
			StateDir:         t.TempDir(),
			MemoryStateRoot:  t.TempDir(),
			MemoryProjectID:  "fold-ctxlen-declined",
			AgentsDocPath:    filepath.Join(t.TempDir(), "no-AGENTS.md"),
			CompactAtPercent: 99,
		}))
		defer sess.Close()

		if _, err := sess.ProcessInput(tripwireCtx(t), "search corpus under tight headroom", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		var toolReqs []llm.Request
		for _, r := range adapter.Requests() {
			if len(r.Tools) > 0 {
				toolReqs = append(toolReqs, r)
			}
		}
		if len(toolReqs) != 3 {
			t.Fatalf("tool-bearing requests = %d, want 3 (grep, rejected digest, post-compaction digest retry)", len(toolReqs))
		}
		if toolReqs[1].UncachedTailMessages != 0 || strings.Contains(toolResultTextForCall(toolReqs[1], "gr_declined"), "DECLINED_MID_8490") {
			t.Fatalf("first post-grep request unexpectedly carried the preview over 46k/50k measured headroom (uncached=%d)", toolReqs[1].UncachedTailMessages)
		}
		if toolReqs[2].UncachedTailMessages != 0 || strings.Contains(toolResultTextForCall(toolReqs[2], "gr_declined"), "DECLINED_MID_8490") {
			t.Fatalf("post-compaction retry re-overlaid the declined preview after compaction cleared LastInputTokens (uncached=%d)", toolReqs[2].UncachedTailMessages)
		}
	})

	t.Run("final_allowed_round_retries_digest_within_round_cap", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		var lines []string
		for i := range 260 {
			tag := "row"
			if i == 130 {
				tag = "FINAL_ROUND_MID_8490"
			}
			lines = append(lines, fmt.Sprintf("FINAL_ROUND_8490 %04d %s %s", i, tag, strings.Repeat("r", 84)))
		}
		if err := os.WriteFile(filepath.Join(dir, "corpus.txt"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		c := llm.NewClient()
		adapter := &agenttest.ModelTrackingAdapter{
			Provider: "anthropic",
			Respond: func(req llm.Request) (llm.Response, error) {
				if toolResultTextForCall(req, "gr_final") == "" {
					return agenttest.ToolCallResponse(llm.ToolCallData{
						ID:        "gr_final",
						Name:      "grep",
						Arguments: json.RawMessage(`{"pattern":"FINAL_ROUND_8490","max_results":300,"intent":"Searching corpus"}`),
						Type:      "function",
					}), nil
				}
				if strings.Contains(toolResultTextForCall(req, "gr_final"), "FINAL_ROUND_MID_8490") {
					return llm.Response{}, ctxLenErr
				}
				return agenttest.ToolCallResponse(communicateCall("done_final_round", "completed_within_cap")), nil
			},
		}
		c.Register(adapter)

		sess := newSession(t, withClient(c), withProfile(newAnthropicProfile("claude-test")), withDir(dir), withConfig(SessionConfig{
			StateDir:              t.TempDir(),
			MemoryStateRoot:       t.TempDir(),
			MemoryProjectID:       "fold-ctxlen-final-round",
			AgentsDocPath:         filepath.Join(t.TempDir(), "no-AGENTS.md"),
			MaxToolRoundsPerInput: 2,
		}))
		defer sess.Close()

		got, err := sess.ProcessInput(tripwireCtx(t), "search corpus within 2 rounds", nil)
		if err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		if got != "completed_within_cap" {
			t.Fatalf("ProcessInput result = %q, want %q (digest retry skipped at MaxToolRoundsPerInput cap)", got, "completed_within_cap")
		}
		reqs := adapter.Requests()
		if len(reqs) != 3 {
			t.Fatalf("requests = %d, want 3 (round 0 grep, round 1 rejected preview, round 1 digest retry)", len(reqs))
		}
	})

	t.Run("http_413_with_pdf_and_preview_retries_digest_preserving_pdf", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "spec.pdf"), validPDFFixture(t), 0o644); err != nil {
			t.Fatal(err)
		}
		var lines []string
		for i := range 260 {
			tag := "row"
			if i == 130 {
				tag = "PDF_PREVIEW_MID_8490"
			}
			lines = append(lines, fmt.Sprintf("PDF_PREVIEW_8490 %04d %s %s", i, tag, strings.Repeat("p", 84)))
		}
		if err := os.WriteFile(filepath.Join(dir, "corpus.txt"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		err413 := llm.ErrorFromHTTPStatus("anthropic", 413, "request_too_large: request exceeds maximum size", nil, nil)
		if llm.Kind(err413) != llm.KindContextLength || !isDocumentPayloadSizeRejection(err413) {
			t.Fatalf("fixture err413 kind=%v docSize=%v, want KindContextLength and document size rejection", llm.Kind(err413), isDocumentPayloadSizeRejection(err413))
		}

		c := llm.NewClient()
		firstTurnSettled := false
		adapter := &agenttest.ModelTrackingAdapter{
			Provider: "anthropic",
			Respond: func(req llm.Request) (llm.Response, error) {
				if len(req.Tools) == 0 {
					return llm.Response{Message: llm.Assistant("pdf search")}, nil
				}
				if toolResultTextForCall(req, "gr_pdf_413") == "" {
					return agenttest.ToolCallResponse(
						llm.ToolCallData{
							ID:        "rd_pdf_413",
							Name:      "read_file",
							Arguments: json.RawMessage(`{"file_path":"spec.pdf","intent":"Reading PDF"}`),
							Type:      "function",
						},
						llm.ToolCallData{
							ID:        "gr_pdf_413",
							Name:      "grep",
							Arguments: json.RawMessage(`{"pattern":"PDF_PREVIEW_8490","max_results":300,"intent":"Searching corpus"}`),
							Type:      "function",
						},
					), nil
				}
				if strings.Contains(toolResultTextForCall(req, "gr_pdf_413"), "PDF_PREVIEW_MID_8490") {
					return llm.Response{}, err413
				}
				if !firstTurnSettled {
					firstTurnSettled = true
					return agenttest.ToolCallResponse(communicateCall("done_pdf_turn1", "ok1")), nil
				}
				return agenttest.ToolCallResponse(communicateCall("done_pdf_turn2", "ok2")), nil
			},
		}
		c.Register(adapter)

		profile := newAnthropicProfile("claude-opus-4-6")
		if !profile.SeesToolResultMedia("application/pdf") {
			t.Fatal("test premise: Anthropic profile must see native PDF tool results")
		}
		sess := newSession(t, withClient(c), withProfile(profile), withDir(dir), withConfig(SessionConfig{
			StateDir:        t.TempDir(),
			MemoryStateRoot: t.TempDir(),
			MemoryProjectID: "fold-ctxlen-pdf-413",
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-AGENTS.md"),
		}))
		defer sess.Close()

		if _, err := sess.ProcessInput(tripwireCtx(t), "read pdf and search corpus", nil); err != nil {
			t.Fatalf("first ProcessInput: %v", err)
		}
		if _, err := sess.ProcessInput(tripwireCtx(t), "follow up on pdf", nil); err != nil {
			t.Fatalf("second ProcessInput: %v", err)
		}
		var reqs []llm.Request
		for _, r := range adapter.Requests() {
			if len(r.Tools) > 0 {
				reqs = append(reqs, r)
			}
		}
		if len(reqs) != 4 {
			t.Fatalf("requests = %d, want 4 (tools, 413 preview+pdf, digest+pdf retry, turn 2 with pdf intact)", len(reqs))
		}
		if !docRejectionHasDocument(reqs[1]) || reqs[1].UncachedTailMessages < 1 {
			t.Fatalf("request 1 missing native PDF or preview (hasDoc=%v uncached=%d)", docRejectionHasDocument(reqs[1]), reqs[1].UncachedTailMessages)
		}
		if !docRejectionHasDocument(reqs[2]) {
			t.Fatal("413 recovery stripped the PDF before trying the compact grep digest")
		}
		if strings.Contains(toolResultTextForCall(reqs[2], "gr_pdf_413"), "PDF_PREVIEW_MID_8490") {
			t.Fatal("413 recovery resent the rejected preview instead of the compact digest")
		}
		if !docRejectionHasDocument(reqs[3]) {
			t.Fatal("follow-up turn suppressed the PDF even though the compact digest resolved the 413")
		}
	})
}

func TestToolOutputFold_ColdRestoreInvalidatesAnchorOverExpiredArtifactGrepDigest(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		lineCount  int
		wantFooter bool
	}{
		{
			name:       "truncated_artifact_footer",
			lineCount:  260, // ~27 KiB: truncated past 20,000 chars with "Full output: artifact:"
			wantFooter: true,
		},
		{
			name:       "complete_within_limit",
			lineCount:  110, // ~11 KiB: >6 KiB fold threshold, <20,000-char/200-line cap (no persisted footer, live ephemeral artifact)
			wantFooter: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			stateDir := t.TempDir()
			memDir := t.TempDir()
			noAgents := filepath.Join(t.TempDir(), "no-AGENTS.md")

			midIdx := tc.lineCount / 2
			var grepLines []string
			for i := range tc.lineCount {
				tag := "row"
				if i == midIdx {
					tag = "ANCHOR_MID_8491"
				}
				grepLines = append(grepLines, fmt.Sprintf("ANCHOR_GREP_8491 %04d %s %s", i, tag, strings.Repeat("a", 80)))
			}
			if err := os.WriteFile(filepath.Join(dir, "corpus.txt"), []byte(strings.Join(grepLines, "\n")+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			c := llm.NewClient()
			anchorResp := agenttest.ToolCallResponse(communicateCall("done_anchor_8491", "ok"))
			anchorResp.ID = "resp_anchor_8491"
			anchorResp.Raw = map[string]any{
				"id_hash":      "resp-anchor-8491-hash",
				"endpoint_url": "https://api.openai.com/v1/responses",
			}
			adapter := &agenttest.FakeAdapter{
				Provider: "openai",
				PlanResponsesContinuationFunc: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
					return phase4DIContinuationPlan(req), nil
				},
			}
			adapter.SetSteps([]func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{
						ID:        "gr_anchor_8491",
						Name:      "grep",
						Arguments: json.RawMessage(`{"pattern":"ANCHOR_GREP_8491","max_results":300,"intent":"Searching corpus"}`),
						Type:      "function",
					})
				},
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(llm.ToolCallData{
						ID:        "ls_anchor_8491",
						Name:      "list_dir",
						Arguments: json.RawMessage(`{"intent":"Checking workspace"}`),
						Type:      "function",
					})
				},
				func(llm.Request) llm.Response { return anchorResp },
			})
			c.Register(adapter)

			sess := newSession(t, withClient(c), withProfile(NewOpenAIProfile("gpt-5.4")), withDir(dir), withConfig(SessionConfig{
				StateDir:                    stateDir,
				MemoryStateRoot:             memDir,
				MemoryProjectID:             "fold-anchor-restore-" + tc.name,
				AgentsDocPath:               noAgents,
				OpenAIResponsesContinuation: "auto",
			}))
			defer sess.Close()

			if _, err := sess.ProcessInput(tripwireCtx(t), "search corpus", nil); err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}
			liveReqs := adapter.Requests()
			if len(liveReqs) != 3 {
				t.Fatalf("live requests = %d, want 3", len(liveReqs))
			}
			anchorPrefixGrep := toolResultTextForCall(liveReqs[2], "gr_anchor_8491")
			if artifactRefTokenRe.FindString(anchorPrefixGrep) == "" {
				t.Fatalf("live anchor-recording request did not carry an ephemeral artifact ref in its folded grep digest:\n%s", anchorPrefixGrep)
			}

			rawTranscript, err := os.ReadFile(filepath.Join(stateDir, "sessions", sess.ID()+".transcript.jsonl"))
			if err != nil {
				t.Fatalf("read transcript: %v", err)
			}
			hasFooter := strings.Contains(string(rawTranscript), "Full output: artifact:")
			if hasFooter != tc.wantFooter {
				t.Fatalf("persisted grep result artifact footer = %v, want %v", hasFooter, tc.wantFooter)
			}

			savedMeta, err := schema.LoadSessionMeta(stateDir, sess.ID())
			if err != nil {
				t.Fatalf("LoadSessionMeta: %v", err)
			}
			rc := llm.NewClient()
			ra := &agenttest.FakeAdapter{
				Provider: "openai",
				PlanResponsesContinuationFunc: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
					return phase4DIContinuationPlan(req), nil
				},
			}
			ra.SetSteps([]func(llm.Request) llm.Response{
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(communicateCall("done_restored_8491", "ok"))
				},
			})
			rc.Register(ra)
			restored, err := RestoreSessionFromMetaWithConfig(
				rc,
				NewOpenAIProfile("gpt-5.4"),
				execenv.NewLocalExecutionEnvironment(dir),
				savedMeta,
				RestoreSessionConfig{
					StateDir:                    stateDir,
					MemoryStateRoot:             memDir,
					OpenAIResponsesContinuation: "auto",
				},
			)
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			defer restored.Close()

			if _, err := restored.ProcessInput(tripwireCtx(t), "continue after resume", nil); err != nil {
				t.Fatalf("restored ProcessInput: %v", err)
			}
			rReqs := ra.Requests()
			if len(rReqs) < 1 {
				t.Fatal("restored session issued no requests")
			}
			req := rReqs[0]
			if req.PreviousResponseID != "" {
				t.Fatalf("resumed request continued from stored anchor %q whose server prefix predates the rewritten expand_turn grep digest", req.PreviousResponseID)
			}
			resumedGrep := toolResultTextForCall(req, "gr_anchor_8491")
			if expandTurnTokenRe.FindString(resumedGrep) == "" {
				t.Fatalf("resumed request missing the expand_turn grep digest:\n%s", resumedGrep)
			}
			if artifactRefTokenRe.FindString(resumedGrep) != "" {
				t.Fatalf("resumed digest kept the expired artifact ref:\n%s", resumedGrep)
			}
			if strings.Contains(resumedGrep, "ANCHOR_MID_8491") {
				t.Fatalf("resumed digest replayed the full grep output:\n%s", resumedGrep)
			}
		})
	}
}

func TestToolOutputFold_MeasuredBaselineHeadroomDeclinesPreview(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// ~26 KiB across 260 lines: the staged one-turn preview is ~6,500 tokens,
	// above the measured headroom left by the 44,000/45,000 provider counts.
	var lines []string
	for i := range 260 {
		tag := "row"
		if i == 130 {
			tag = "MEASURED_MID_8492"
		}
		lines = append(lines, fmt.Sprintf("MEASURED_GREP_8492 %04d %s %s", i, tag, strings.Repeat("m", 82)))
	}
	if err := os.WriteFile(filepath.Join(dir, "corpus.txt"), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := llm.NewClient()
	adapter := newFakeAdapter("anthropic",
		func(req llm.Request) llm.Response {
			resp := agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "gr_measured_1",
				Name:      "grep",
				Arguments: json.RawMessage(`{"pattern":"MEASURED_GREP_8492","max_results":300,"intent":"Searching corpus round 1"}`),
				Type:      "function",
			})
			resp.Usage = llm.Usage{InputTokens: 44_000}
			return resp
		},
		func(llm.Request) llm.Response {
			// Settling the first digest round records fresh provider usage
			// (45,000) and then cleans up gr_measured_1's pending preview;
			// cleanup must not wipe that measurement before gr_measured_2.
			resp := agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "gr_measured_2",
				Name:      "grep",
				Arguments: json.RawMessage(`{"pattern":"MEASURED_GREP_8492","max_results":300,"intent":"Searching corpus round 2"}`),
				Type:      "function",
			})
			resp.Usage = llm.Usage{InputTokens: 45_000}
			return resp
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("done_measured", "ok"))
		},
	)
	c.Register(adapter)

	sess := newSession(t, withClient(c), withProfile(withContextWindow(newAnthropicProfile("claude-test"), 50_000)), withDir(dir), withConfig(SessionConfig{
		StateDir:         t.TempDir(),
		MemoryStateRoot:  t.TempDir(),
		MemoryProjectID:  "fold-measured-baseline",
		AgentsDocPath:    filepath.Join(t.TempDir(), "no-AGENTS.md"),
		CompactAtPercent: 99,
	}))
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "search corpus twice", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) != 3 {
		t.Fatalf("requests = %d, want 3", len(reqs))
	}
	for _, check := range []struct {
		reqIdx int
		callID string
	}{
		{reqIdx: 1, callID: "gr_measured_1"},
		{reqIdx: 2, callID: "gr_measured_2"},
	} {
		if reqs[check.reqIdx].UncachedTailMessages != 0 {
			t.Fatalf("request %d (%s) admitted the preview over a measured baseline with less headroom than the preview's incremental cost (uncached=%d)", check.reqIdx, check.callID, reqs[check.reqIdx].UncachedTailMessages)
		}
		delivered := toolResultTextForCall(reqs[check.reqIdx], check.callID)
		if strings.Contains(delivered, "MEASURED_MID_8492") {
			t.Fatalf("request %d (%s) carried the preview past the measured headroom (len=%d)", check.reqIdx, check.callID, len(delivered))
		}
		if artifactRefTokenRe.FindString(delivered) == "" && jobRefTokenRe.FindString(delivered) == "" {
			t.Fatalf("request %d (%s) declined preview left no recoverable digest ref:\n%s", check.reqIdx, check.callID, delivered)
		}
	}
}

func TestToolOutputFold_TruncatedPreviewRescuesMiddleFailuresWithoutDuplicatingHeadOrTail(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var lines []string
	lines = append(lines, "ERROR: visible in head only")
	for i := range 600 {
		switch i {
		case 300:
			lines = append(lines, "--- FAIL: TestWidgetCrash (0.01s)")
		case 301:
			lines = append(lines, "panic: nil pointer dereference")
		case 302:
			lines = append(lines, "ERROR: visible in head only")
		case 303:
			lines = append(lines, "ERROR: visible in tail only")
		default:
			lines = append(lines, fmt.Sprintf("ok  \tprimeradiant.com/evener/pkg%03d\t0.01s\t%s", i, strings.Repeat("p", 40)))
		}
	}
	lines = append(lines, "ERROR: visible in tail only")
	fullLog := strings.Join(lines, "\n") + "\n"
	if len(fullLog) < 40*1024 {
		t.Fatalf("fixture len = %d, want >= 40 KiB", len(fullLog))
	}
	if err := os.WriteFile(filepath.Join(dir, "test.log"), []byte(fullLog), 0o644); err != nil {
		t.Fatal(err)
	}

	c := llm.NewClient()
	adapter := newFakeAdapter("anthropic",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "sh_fail_mid",
				Name:      "shell",
				Arguments: json.RawMessage(`{"command":"cat test.log","intent":"Running test suite"}`),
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
		MemoryProjectID: "fold-middle-fail-test",
		AgentsDocPath:   filepath.Join(t.TempDir(), "no-AGENTS.md"),
	}))
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "inspect test.log", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 2 {
		t.Fatalf("requests = %d, want >= 2", len(reqs))
	}
	preview := toolResultTextForCall(reqs[1], "sh_fail_mid")
	if len(preview) > oneTurnPreviewItemMaxBytes {
		t.Fatalf("preview len = %d, want <= %d", len(preview), oneTurnPreviewItemMaxBytes)
	}
	if !strings.Contains(preview, "TestWidgetCrash") || !strings.Contains(preview, "panic: nil pointer dereference") {
		t.Fatalf("preview did not rescue middle failure lines:\n%s", preview)
	}
	if strings.Count(preview, "ERROR: visible in head only") != 1 {
		t.Fatalf("head failure line duplicated in preview:\n%s", preview)
	}
	if strings.Count(preview, "ERROR: visible in tail only") != 1 {
		t.Fatalf("tail failure line duplicated in preview:\n%s", preview)
	}

	t.Run("tail_repeated_failures_do_not_starve_distinct_middle_failure", func(t *testing.T) {
		t.Parallel()
		var rlines []string
		for i := range 600 {
			switch {
			case i >= 250 && i < 258:
				rlines = append(rlines, fmt.Sprintf("ERROR: repeated tail failure %d %s", i-250, strings.Repeat("r", 300)))
			case i == 260:
				rlines = append(rlines, "--- FAIL: TestRescuedAfterTailRepeats (0.03s)")
			case i >= 590 && i < 598:
				rlines = append(rlines, fmt.Sprintf("ERROR: repeated tail failure %d %s", i-590, strings.Repeat("r", 300)))
			default:
				rlines = append(rlines, fmt.Sprintf("ok  \tpkg%03d\t0.01s\t%s", i, strings.Repeat("p", 50)))
			}
		}
		raw := strings.Join(rlines, "\n") + "\n"
		footer := `[exit 0 · output windowed · read_transcript(transcript_ref="job:job_0123456789abcdef_0123456789ab")]`
		got := formatOneTurnPreview(raw, int64(len(raw)), 0, "job:job_0123456789abcdef_0123456789ab", footer)
		if !strings.Contains(got, "TestRescuedAfterTailRepeats") {
			t.Fatalf("repeated long tail failures starved TestRescuedAfterTailRepeats:\n%s", got)
		}
		if strings.Count(got, "ERROR: repeated tail failure 0") != 1 {
			t.Fatalf("long tail failure line leaked duplicate into rescued hints:\n%s", got)
		}
	})

	t.Run("shrink_retry_rescues_failure_pushed_out_of_tail", func(t *testing.T) {
		t.Parallel()
		// Build a 16 KiB input with maxBytes=8192 so iteration 0's tail holds an
		// inner-edge failure line that gets pushed into omitted when ~1.2 KiB of
		// middle excerpts force a second sizing iteration.
		var slines []string
		for i := range 220 {
			switch {
			case i >= 80 && i < 85:
				slines = append(slines, fmt.Sprintf("ERROR: middle filler %d %s", i, strings.Repeat("m", 220)))
			case i == 152:
				slines = append(slines, "ERROR: EDGE_FAILURE_ON_SHRINK")
			default:
				slines = append(slines, fmt.Sprintf("ok  \tline%03d\t%s", i, strings.Repeat("s", 60)))
			}
		}
		raw := strings.Join(slines, "\n") + "\n"
		got := boundOneTurnPreview(raw, int64(len(raw)), 0, "job:job_0123456789abcdef_0123456789ab", 8192, false)
		if !strings.Contains(got, "EDGE_FAILURE_ON_SHRINK") {
			t.Fatalf("failure line pushed from tail into omitted on retry disappeared:\n%s", got)
		}
	})
}

func TestToolOutputFold_TruncatedJSONPreviewIncludesShapeAndRejectsLogText(t *testing.T) {
	t.Parallel()
	var items []string
	for i := range 150 {
		_ = i
		items = append(items, fmt.Sprintf(`{"identifier":"ISS","createdAt":"2026-12-09T00:00:00Z","title":"row","body":%q}`, strings.Repeat("b", 320)))
	}
	jsonPayload := "[" + strings.Join(items, ",") + "]"
	if len(jsonPayload) < 40*1024 {
		t.Fatalf("jsonPayload len = %d, want >= 40 KiB", len(jsonPayload))
	}
	footer := `[exit 0 · output windowed · read_transcript(transcript_ref="job:job_0123456789abcdef_0123456789ab")]`
	preview := formatOneTurnPreview(jsonPayload, int64(len(jsonPayload)), 0, "job:job_0123456789abcdef_0123456789ab", footer)
	if len(preview) > oneTurnPreviewItemMaxBytes {
		t.Fatalf("preview len = %d, want <= %d", len(preview), oneTurnPreviewItemMaxBytes)
	}
	if !strings.Contains(preview, "150") {
		t.Fatalf("JSON preview missing item count 150 (absent from retained payload):\n%s", preview)
	}

	// Object with a key in the middle that is absent from retained head and tail.
	objPayload := fmt.Sprintf(`{"headKey":%q,"secretMidKey_9941":"val","tailKey":%q}`, strings.Repeat("h", 20_000), strings.Repeat("t", 25_000))
	objPreview := formatOneTurnPreview(objPayload, int64(len(objPayload)), 0, "job:job_0123456789abcdef_0123456789ab", footer)
	if !strings.Contains(objPreview, "secretMidKey_9941") {
		t.Fatalf("JSON object preview missing elided middle key secretMidKey_9941:\n%s", objPreview)
	}

	// Large JSON keys (~32 KiB across 12 keys) must cap shape slack at hint budget
	// so head+tail retain >16 KiB of payload instead of collapsing to ~512 bytes.
	var bigKeys []string
	for i := range 12 {
		bigKeys = append(bigKeys, fmt.Sprintf(`%q:%q`, fmt.Sprintf("stack_%02d_%s", i, strings.Repeat("k", 2700)), strings.Repeat("v", 500)))
	}
	bigKeyJSON := "{" + strings.Join(bigKeys, ",") + "}"
	bigKeyPreview := boundOneTurnPreview(bigKeyJSON, int64(len(bigKeyJSON)), 0, "job:job_0123456789abcdef_0123456789ab", oneTurnPreviewItemMaxBytes, false)
	if len(bigKeyPreview) > oneTurnPreviewItemMaxBytes {
		t.Fatalf("bigKeyPreview len = %d, want <= %d", len(bigKeyPreview), oneTurnPreviewItemMaxBytes)
	}
	if len(bigKeyPreview) < 16*1024 {
		t.Fatalf("bigKeyPreview collapsed to %d bytes due to uncapped shape slack, want >= 16 KiB", len(bigKeyPreview))
	}

	// Plain log text starting with "[INFO]" must emit no JSON shape hint.
	logText := "[INFO] " + strings.Repeat("ordinary line without json or errors\n", 1400)
	logPreview := formatOneTurnPreview(logText, int64(len(logText)), 0, "job:job_0123456789abcdef_0123456789ab", footer)
	_, rest, hasMarker := strings.Cut(logPreview, "]…\n")
	if !hasMarker || !strings.HasPrefix(rest, "ordinary line without json or errors\n") {
		t.Fatalf("plain [INFO] log unexpectedly emitted JSON hint:\n%s", logPreview)
	}

	// Single-line 50 KiB minified log with "error" and multi-byte runes stays <= 32 KiB and valid UTF-8.
	singleLine := strings.Repeat("x語", 10_000) + ` {"msg":"error 🚀"} ` + strings.Repeat("y🚀", 10_000)
	singlePreview := formatOneTurnPreview(singleLine, int64(len(singleLine)), 0, "job:job_0123456789abcdef_0123456789ab", footer)
	if len(singlePreview) > oneTurnPreviewItemMaxBytes {
		t.Fatalf("single-line preview len = %d, want <= %d", len(singlePreview), oneTurnPreviewItemMaxBytes)
	}
	if !utf8.ValidString(singlePreview) {
		t.Fatalf("single-line preview is not valid UTF-8")
	}
	if !strings.Contains(singlePreview, "error") {
		t.Fatalf("single-line preview dropped error excerpt")
	}
}

func TestToolOutputFold_GrepDigestRescuesMiddleFailureAndPreservesTranscript(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	stateDir := t.TempDir()
	var lines []string
	for i := range 160 {
		line := fmt.Sprintf("MATCH_FOLD %04d %s", i, strings.Repeat("k", 60))
		lines = append(lines, line)
	}
	// Put 10 ordinary matches in error.log before the real failure in app.log so
	// filename matches cannot crowd out the middle failure excerpt.
	if err := os.WriteFile(filepath.Join(dir, "error.log"), []byte(strings.Join(lines[:80], "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	appLines := append([]string(nil), lines[80:]...)
	appLines[0] = "MATCH_FOLD --- FAIL: TestGrepMiddleCrash (0.02s)"
	if err := os.WriteFile(filepath.Join(dir, "grepfail.log"), []byte(strings.Join(appLines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	c := llm.NewClient()
	adapter := newFakeAdapter("anthropic",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "gr_fail",
				Name:      "grep",
				Arguments: json.RawMessage(`{"pattern":"MATCH_FOLD","max_results":200,"intent":"Searching grepfail.log"}`),
				Type:      "function",
			})
		},
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "ls_after_gr",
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
		StateDir:        stateDir,
		MemoryStateRoot: t.TempDir(),
		MemoryProjectID: "fold-grep-middle-fail",
		AgentsDocPath:   filepath.Join(t.TempDir(), "no-AGENTS.md"),
	}))
	defer sess.Close()

	if _, err := sess.ProcessInput(tripwireCtx(t), "grep MATCH_FOLD", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) < 3 {
		t.Fatalf("requests = %d, want >= 3", len(reqs))
	}
	folded := toolResultTextForCall(reqs[2], "gr_fail")
	if !strings.Contains(folded, "TestGrepMiddleCrash") {
		t.Fatalf("folded grep digest dropped middle failure line:\n%s", folded)
	}

	// Saved transcript must preserve full untruncated output byte-for-byte.
	matches, err := filepath.Glob(filepath.Join(stateDir, "sessions", "*.transcript.jsonl"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("transcript files = %v, err=%v", matches, err)
	}
	savedBytes, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(savedBytes), "MATCH_FOLD 0081") || !strings.Contains(string(savedBytes), "TestGrepMiddleCrash") {
		t.Fatal("saved transcript did not preserve full grep output")
	}

	t.Run("one_turn_preview_over_32kib_ignores_error_filename", func(t *testing.T) {
		t.Parallel()
		gdir := t.TempDir()
		var errLines []string
		for i := range 220 {
			errLines = append(errLines, fmt.Sprintf("MATCH_BIG %04d %s", i, strings.Repeat("e", 80)))
		}
		if err := os.WriteFile(filepath.Join(gdir, "error.log"), []byte(strings.Join(errLines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		var appLines []string
		for i := range 220 {
			line := fmt.Sprintf("MATCH_BIG %04d %s", i+220, strings.Repeat("a", 80))
			if i == 0 {
				line = "MATCH_BIG --- FAIL: TestOneTurnGrepMiddleCrash (0.02s)"
			}
			appLines = append(appLines, line)
		}
		if err := os.WriteFile(filepath.Join(gdir, "z_app.log"), []byte(strings.Join(appLines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		gc := llm.NewClient()
		ga := newFakeAdapter("anthropic",
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "gr_big_one_turn",
					Name:      "grep",
					Arguments: json.RawMessage(`{"pattern":"MATCH_BIG","max_results":500,"intent":"Searching >32 KiB logs"}`),
					Type:      "function",
				})
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("done", "ok"))
			},
		)
		gc.Register(ga)
		gsess := newSession(t, withClient(gc), withProfile(newAnthropicProfile("claude-test")), withDir(gdir), withConfig(SessionConfig{
			StateDir:        t.TempDir(),
			MemoryStateRoot: t.TempDir(),
			MemoryProjectID: "fold-grep-big-one-turn",
			AgentsDocPath:   filepath.Join(t.TempDir(), "no-AGENTS.md"),
		}))
		defer gsess.Close()

		if _, err := gsess.ProcessInput(tripwireCtx(t), "grep MATCH_BIG", nil); err != nil {
			t.Fatalf("ProcessInput: %v", err)
		}
		gReqs := ga.Requests()
		if len(gReqs) < 2 {
			t.Fatalf("requests = %d, want >= 2", len(gReqs))
		}
		preview := toolResultTextForCall(gReqs[1], "gr_big_one_turn")
		if !strings.Contains(preview, "TestOneTurnGrepMiddleCrash") {
			t.Fatalf("one-turn >32 KiB grep preview dropped middle failure behind error.log rows:\n%s", preview)
		}
	})
}
