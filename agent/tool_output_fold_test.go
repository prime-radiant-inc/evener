package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/model"
	"primeradiant.com/evener/agent/internal/retainedoutput"
	"primeradiant.com/evener/agent/internal/skillstate"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/identifier"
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
		var fbSess *Session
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
					// Size tiny-fallback relative to Turn 1's actual baseline so
					// it always admits the digest while rejecting the preview,
					// regardless of prompt or temp-dir path length.
					baseEst := llm.EstimateInputTokens(req).Tokens
					tightFallback := withTestSessionNamer(fbc, resolveTestProfile("lunaroute", lunarouteInstance(map[string]registry.Model{
						"tiny-fallback": {
							Caps: registry.Caps{Reasoning: new(false), ContextWindow: new(baseEst + 3_500)},
						},
					}), "glm-5.2-nvfp4"))
					fbSess.mu.Lock()
					fbSess.profile = tightFallback
					fbSess.mu.Unlock()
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
				Caps: registry.Caps{Reasoning: new(false), ContextWindow: new(200_000)},
			},
		}), "glm-5.2-nvfp4")

		policy := llm.RetryPolicy{MaxRetries: 0}
		var err error
		fbSess, err = NewSession(fbc, withTestSessionNamer(fbc, primary), execenv.NewLocalExecutionEnvironment(fbDir), SessionConfig{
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

		previewText := strings.Join(lines, "\n") + "\n"
		// 120 bytes covers shell's OneTurnPreview footer (~108 bytes) so the
		// Turn k window estimate stays within a few tokens of the real preview.
		previewWithFooter := previewText + strings.Repeat("x", 120)
		btc := llm.NewClient()
		var btSess *Session
		var btPreview string
		btAdapter := newFakeAdapter("anthropic",
			func(llm.Request) llm.Response {
				// First large shell call surfaces one-time disclosures (scratch
				// dir, reading-transcripts skill, deferred tool schemas).
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "sh_bt_warm1",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"cat tight.log","intent":"Warming up disclosures"}`),
					Type:      "function",
				})
			},
			func(llm.Request) llm.Response {
				// Second small turn consumes the warmup preview so its folded
				// digest and all disclosures are settled in req before measuring.
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "sh_bt_warm2",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"echo settled","intent":"Settling warmup preview"}`),
					Type:      "function",
				})
			},
			func(req llm.Request) llm.Response {
				// Size the window so the preview request (settled baseline +
				// shell call + preview + footer + safety reserve) passes admission
				// with ~512 output tokens (1..MinimumThinkingBudgetTokens), forcing
				// previewStarvesThinkingBudget to retry with digest regardless of
				// prompt or temp-dir path length.
				shellCall := llm.ToolCallData{
					ID:        "sh_bt",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"cat tight.log","intent":"Inspecting tight log"}`),
					Type:      "function",
				}
				resp := agenttest.ToolCallResponse(shellCall)
				previewCand := req
				previewCand.Messages = append(append([]llm.Message(nil), req.Messages...),
					resp.Message,
					llm.ToolResultNamed("sh_bt", "shell", previewWithFooter, false),
				)
				previewEst := llm.EstimateInputTokens(previewCand).Tokens
				btSess.mu.Lock()
				btSess.profile = withContextWindow(btSess.profile, windowForHeadroom(previewEst, llm.MinimumThinkingBudgetTokens/2))
				btSess.mu.Unlock()
				return resp
			},
			func(llm.Request) llm.Response {
				btSess.mu.Lock()
				btPreview = btSess.pendingToolPreviews["sh_bt"]
				btSess.mu.Unlock()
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
		if len(btReqs) < 4 {
			t.Fatalf("requests = %d, want >= 4", len(btReqs))
		}
		btTurnK := btReqs[3]
		if btTurnK.MaxTokens == nil || *btTurnK.MaxTokens <= llm.MinimumThinkingBudgetTokens {
			gotMT := 0
			if btTurnK.MaxTokens != nil {
				gotMT = *btTurnK.MaxTokens
			}
			t.Fatalf("Turn k MaxTokens = %d, want > %d so Anthropic budget thinking does not reject", gotMT, llm.MinimumThinkingBudgetTokens)
		}
		if strings.Contains(toolResultTextForCall(btTurnK, "sh_bt"), "TIGHT_BUDGET_MIDDLE_9912") {
			t.Fatal("budget-thinking starvation should have fallen back to digest")
		}
		if btPreview == "" {
			t.Fatal("missing staged one-turn preview for sh_bt")
		}
		btPreviewReq := btTurnK
		btPreviewReq.Messages = replaceToolResultTextForCall(btTurnK.Messages, "sh_bt", btPreview)
		btPreviewReq.MaxTokens = nil
		btPreviewReq.InputTokensEstimate = 0
		btPreviewReq.FullHistoryInputTokensEstimate = 0
		btAdmitted, btBudget, btErr := llm.ApplyTokenBudget(btPreviewReq, btSess.profile.Resolved())
		if btErr != nil {
			t.Fatalf("preview request should pass admission so previewStarvesThinkingBudget fires, got err: %v", btErr)
		}
		if btAdmitted.MaxTokens == nil || *btAdmitted.MaxTokens < 1 || *btAdmitted.MaxTokens > llm.MinimumThinkingBudgetTokens {
			t.Fatalf("preview AdmittedOutput = %d, want in [1, %d]", btBudget.AdmittedOutput, llm.MinimumThinkingBudgetTokens)
		}
		if *btTurnK.MaxTokens <= btBudget.AdmittedOutput {
			t.Fatalf("digest MaxTokens = %d, want > preview AdmittedOutput %d", *btTurnK.MaxTokens, btBudget.AdmittedOutput)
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
		var fbSess *Session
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
					// Tighten primary relative to Turn 1's actual baseline so
					// Turn 1 never hits context budget from prompt or temp-dir
					// path length, while Turn 2 rejects the preview and sends digest.
					baseEst := llm.EstimateInputTokens(req).Tokens
					fbSess.mu.Lock()
					fbSess.profile = withContextWindow(fbSess.profile, baseEst+3_500)
					fbSess.mu.Unlock()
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
				Caps: registry.Caps{Reasoning: new(false), ContextWindow: new(200_000)},
			},
			"large-fallback": {
				Caps: registry.Caps{Reasoning: new(false), ContextWindow: new(200_000)},
			},
		}), "tiny-primary")

		policy := llm.RetryPolicy{MaxRetries: 0}
		var err error
		fbSess, err = NewSession(fbc, withTestSessionNamer(fbc, primary), execenv.NewLocalExecutionEnvironment(fbDir), SessionConfig{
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

		previewText := strings.Join(lines, "\n") + "\n"
		// 120 bytes covers shell's OneTurnPreview footer (~108 bytes).
		previewWithFooter := previewText + strings.Repeat("x", 120)
		skc := llm.NewClient()
		var skSess *Session
		var skPreview string
		skAdapter := newFakeAdapter("anthropic",
			func(llm.Request) llm.Response {
				// First large shell call surfaces one-time disclosures (scratch
				// dir, reading-transcripts skill, deferred tool schemas).
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "sh_sk_warm1",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"cat tight.log","intent":"Warming up disclosures"}`),
					Type:      "function",
				})
			},
			func(llm.Request) llm.Response {
				// Second small turn consumes the warmup preview so its folded
				// digest and all disclosures are settled in req before measuring.
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "sh_sk_warm2",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"echo settled","intent":"Settling warmup preview"}`),
					Type:      "function",
				})
			},
			func(req llm.Request) llm.Response {
				// Leave headroom strictly above MinimumThinkingBudgetTokens before
				// skill reload, while appending the reloaded skill drops headroom
				// into [1, MinimumThinkingBudgetTokens] and forces digest fallback.
				shellCall := llm.ToolCallData{
					ID:        "sh_skill_ov",
					Name:      "shell",
					Arguments: json.RawMessage(`{"command":"cat tight.log","intent":"Inspecting tight log"}`),
					Type:      "function",
				}
				resp := agenttest.ToolCallResponse(shellCall)
				previewCand := req
				previewCand.Messages = append(append([]llm.Message(nil), req.Messages...),
					resp.Message,
					llm.ToolResultNamed("sh_skill_ov", "shell", previewWithFooter, false),
				)
				previewEst := llm.EstimateInputTokens(previewCand).Tokens
				skillEst := llm.EstimateMessagesInputTokens([]llm.Message{llm.User(skillBody)}).Tokens
				skSess.mu.Lock()
				skSess.profile = withContextWindow(skSess.profile, windowForHeadroom(previewEst, skillEst+llm.MinimumThinkingBudgetTokens/2))
				skSess.skills.Lifecycle().Obligations = append(skSess.skills.Lifecycle().Obligations, schema.SkillDeliveryObligation{
					InvocationID: "inv-skill-overflow",
					Identity:     schema.SkillContentIdentity{Name: "heavy-skill", DeclaredName: "heavy-skill", Source: skillFile},
					Route:        "model_tool",
				})
				skSess.skills.Lifecycle().Revision++
				skSess.mu.Unlock()
				return resp
			},
			func(llm.Request) llm.Response {
				skSess.mu.Lock()
				skPreview = skSess.pendingToolPreviews["sh_skill_ov"]
				skSess.mu.Unlock()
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
		if len(skReqs) < 4 {
			t.Fatalf("requests = %d, want >= 4", len(skReqs))
		}
		skTurnK := skReqs[3]
		if skTurnK.MaxTokens == nil || *skTurnK.MaxTokens <= llm.MinimumThinkingBudgetTokens {
			gotMT := 0
			if skTurnK.MaxTokens != nil {
				gotMT = *skTurnK.MaxTokens
			}
			t.Fatalf("Turn k MaxTokens after skill rebuild = %d, want > %d", gotMT, llm.MinimumThinkingBudgetTokens)
		}
		if !requestContainsText(skTurnK, "HEAVY_SKILL_SENTINEL_9911") {
			t.Fatal("Turn k request missing reloaded skill body")
		}
		if strings.Contains(toolResultTextForCall(skTurnK, "sh_skill_ov"), "TIGHT_BUDGET_MIDDLE_9912") {
			t.Fatal("skill-rebuild overflow should have fallen back to digest")
		}
		if skPreview == "" {
			t.Fatal("missing staged one-turn preview for sh_skill_ov")
		}
		skPreviewReq := skTurnK
		skPreviewReq.Messages = replaceToolResultTextForCall(skTurnK.Messages, "sh_skill_ov", skPreview)
		skPreviewReq.MaxTokens = nil
		skPreviewReq.InputTokensEstimate = 0
		skPreviewReq.FullHistoryInputTokensEstimate = 0
		skAdmitted, skBudget, skErr := llm.ApplyTokenBudget(skPreviewReq, skSess.profile.Resolved())
		if skErr != nil {
			t.Fatalf("skill-reload preview request should pass admission with starved thinking budget, got err: %v", skErr)
		}
		if skAdmitted.MaxTokens == nil || *skAdmitted.MaxTokens < 1 || *skAdmitted.MaxTokens > llm.MinimumThinkingBudgetTokens {
			t.Fatalf("skill-reload preview AdmittedOutput = %d, want in [1, %d]", skBudget.AdmittedOutput, llm.MinimumThinkingBudgetTokens)
		}
		if *skTurnK.MaxTokens <= skBudget.AdmittedOutput {
			t.Fatalf("skill-reload digest MaxTokens = %d, want > preview AdmittedOutput %d", *skTurnK.MaxTokens, skBudget.AdmittedOutput)
		}
		skWithoutSkill := skPreviewReq
		var noSkillMsgs []llm.Message
		for _, m := range skPreviewReq.Messages {
			if strings.Contains(m.Text(), "HEAVY_SKILL_SENTINEL_9911") {
				continue
			}
			noSkillMsgs = append(noSkillMsgs, m)
		}
		skWithoutSkill.Messages = noSkillMsgs
		skNoSkillAdmitted, skNoSkillBudget, skNoSkillErr := llm.ApplyTokenBudget(skWithoutSkill, skSess.profile.Resolved())
		if skNoSkillErr != nil || skNoSkillAdmitted.MaxTokens == nil || *skNoSkillAdmitted.MaxTokens <= llm.MinimumThinkingBudgetTokens {
			t.Fatalf("preview without reloaded skill should fit above MinimumThinkingBudgetTokens (%d), got err=%v admitted=%d",
				llm.MinimumThinkingBudgetTokens, skNoSkillErr, skNoSkillBudget.AdmittedOutput)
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
	sess.turnBoundaries.InFlight = inFlightBase
	sess.pendingToolPreviews = map[string]string{
		"evicted_old_call": "OLD_PREVIEW_DROPPED",
		"surviving_call":   "SURVIVING_FULL_PREVIEW_BODY",
	}
	sess.mu.Unlock()

	if err := sess.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	prepared, err := sess.prepareModelRequestWithError(tripwireCtx(t), 1, &events.RoundTimings{})
	req := prepared.request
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

	// ~10 KiB across 150 lines: above the 6 KiB grep fold threshold and below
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
		if err := os.WriteFile(filepath.Join(dir, "spec.pdf"), agenttest.PDF(t), 0o644); err != nil {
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
		if llm.Kind(err413) != llm.KindContextLength || !model.IsDocumentPayloadSizeRejection(err413) {
			t.Fatalf("fixture err413 kind=%v docSize=%v, want KindContextLength and document size rejection", llm.Kind(err413), model.IsDocumentPayloadSizeRejection(err413))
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

// TestToolOutputFold_NoConsumingTurnSkipsOrdinalProjection pins the restored-history
// work boundary: history that stops before the consuming-turn check returns
// without projecting public transcript ordinals. Each projection allocates a
// per-entry ordinal table and retained-history slice, so zero allocations
// proves the early exit still precedes the scan.
//
// Not parallel: testing.AllocsPerRun reads the process-wide allocator counters.
func TestToolOutputFold_NoConsumingTurnSkipsOrdinalProjection(t *testing.T) {
	const entryCount = 256
	entries := make([]transcript.Entry, entryCount)
	for i := range entries {
		entries[i].Turn = schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("run")}
	}
	recovered := conversation.Resume(transcript.EntriesOf(entries), conversation.VerifiedAttention{})
	if len(recovered.Turns) != entryCount {
		t.Fatalf("fixture recovered turns = %d, want %d", len(recovered.Turns), entryCount)
	}
	if ordinals := recovered.PublicOrdinals(); len(ordinals) != entryCount {
		t.Fatalf("fixture public ordinals = %d, want %d", len(ordinals), entryCount)
	}
	var wrongLength bool
	allocs := testing.AllocsPerRun(20, func() {
		if got := foldTranscriptGrepResults(recovered, false, nil, nil); len(got) != entryCount {
			wrongLength = true
		}
	})
	if wrongLength {
		t.Fatalf("foldTranscriptGrepResults did not return the %d recovered turns", entryCount)
	}
	if allocs != 0 {
		t.Fatalf("foldTranscriptGrepResults allocated %.0f times before the consuming-turn early exit, want 0", allocs)
	}
}

func replaceToolResultTextForCall(messages []llm.Message, callID, text string) []llm.Message {
	out := make([]llm.Message, len(messages))
	for i, msg := range messages {
		if msg.Role != llm.RoleTool {
			out[i] = msg
			continue
		}
		parts := append([]llm.ContentPart(nil), msg.Content...)
		for j, p := range parts {
			if p.Kind == llm.ContentToolResult && p.ToolResult != nil && p.ToolResult.ToolCallID == callID {
				tr := *p.ToolResult
				tr.Content = text
				parts[j].ToolResult = &tr
			}
		}
		msg.Content = parts
		out[i] = msg
	}
	return out
}

func windowForHeadroom(inputTokens, headroom int) int {
	w := inputTokens + headroom
	for {
		want := inputTokens + llm.SafetyReserveTokens(w) + headroom
		if w >= want {
			return w
		}
		w = want
	}
}

func task7LocalSession(t *testing.T) (*Session, string) {
	t.Helper()
	workspace := t.TempDir()
	s, err := NewSession(
		newArtifactTestClient(),
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(workspace),
		SessionConfig{
			StateDir:         t.TempDir(),
			MaxSubagentDepth: 1,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		},
	)
	if err != nil {
		t.Fatalf("new local session: %v", err)
	}
	t.Cleanup(s.Close)
	return s, workspace
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	unique := make([]string, 0, len(values))
	for _, value := range values {
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		unique = append(unique, value)
	}
	return unique
}

func task7ExecTool(t *testing.T, s *Session, name string, args map[string]any) tool.ExecResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal %s args: %v", name, err)
	}
	res := s.execTool(context.Background(), llm.ToolCallData{
		ID:        "task7-" + name,
		Name:      name,
		Arguments: raw,
	}, "")
	if res.IsError {
		t.Fatalf("%s failed: %s", name, res.Output)
	}
	return res
}

func task7ExecutedToolStarts(s *Session, toolName string) int {
	count := 0
	for {
		select {
		case event := <-s.Events():
			if event.Kind != events.EventToolCallStart {
				continue
			}
			data, ok := event.Data.(events.ToolCallStartData)
			if ok && data.ToolName == toolName {
				count++
			}
		default:
			return count
		}
	}
}

func TestRecoverableGrepReceiptReplayEndToEnd(t *testing.T) {
	t.Parallel()
	s, workspace := task7LocalSession(t)
	const pattern = `RECOVER_[0-9]{3}`
	const matchCount = 70
	const lastMatch = "RECOVER_069"
	// Padding pushes the output past the registry character cap, the limit a
	// raised max_results cannot lift.
	pad := strings.Repeat("p", 40)
	var fixture strings.Builder
	for i := range matchCount {
		for before := range 3 {
			fmt.Fprintf(&fixture, "before-%03d-%d-%s\n", i, before, pad)
		}
		fmt.Fprintf(&fixture, "RECOVER_%03d\n", i)
		for after := range 3 {
			fmt.Fprintf(&fixture, "after-%03d-%d-%s\n", i, after, pad)
		}
	}
	path := filepath.Join(workspace, "recoverable-grep.txt")
	if err := os.WriteFile(path, []byte(fixture.String()), 0o600); err != nil {
		t.Fatalf("write grep fixture: %v", err)
	}

	grep := task7ExecTool(t, s, "grep", map[string]any{
		"pattern":          pattern,
		"path":             "recoverable-grep.txt",
		"output_mode":      "content",
		"context_lines":    3,
		"case_insensitive": false,
		"max_results":      1000,
	})
	if !grep.Truncated {
		t.Fatalf("grep was not generically truncated; output lines=%d", strings.Count(grep.Output, "\n")+1)
	}
	receiptPattern := regexp.MustCompile(`(artifact:[0-9a-f]{32})(?:[^0-9a-f]|$)`)
	if matches := receiptPattern.FindAllStringSubmatch("artifact:"+strings.Repeat("a", 33), -1); len(matches) != 0 {
		t.Fatalf("receipt matcher accepted longer token: %#v", matches)
	}
	var receiptOccurrences []string
	for _, match := range receiptPattern.FindAllStringSubmatch(grep.Output, -1) {
		receiptOccurrences = append(receiptOccurrences, match[1])
	}
	receipts := uniqueStrings(receiptOccurrences)
	if len(receipts) != 1 {
		t.Fatalf("grep unique receipt count = %d from %d occurrences, want exactly one; output tail=%q", len(receipts), len(receiptOccurrences), grep.Output[max(0, len(grep.Output)-500):])
	}
	if strings.Contains(grep.Output, lastMatch) {
		t.Fatal("grep preview unexpectedly contains the match selected to prove replay of omitted output")
	}

	replayed := task7ExecTool(t, s, "read_transcript", map[string]any{
		"transcript_ref": receipts[0],
		"output_match":   pattern,
		"context_lines":  3,
	})
	if replayed.Truncated {
		t.Fatalf("artifact search was generically truncated: %s", replayed.Output)
	}
	var search liveRetainedSearch
	if err := json.Unmarshal(toolResultJSON(replayed), &search); err != nil {
		t.Fatalf("decode artifact replay: %v (output: %s)", err, replayed.Output)
	}
	if !search.SearchComplete || search.Continuation != nil {
		t.Fatalf("artifact replay incomplete: %+v", search)
	}
	if len(search.Matches) != matchCount {
		t.Fatalf("artifact replay matches = %d, want %d", len(search.Matches), matchCount)
	}
	for i, match := range search.Matches {
		firstLine := i*7 + 1
		wantLine := fmt.Sprintf("%d:RECOVER_%03d", firstLine+3, i)
		wantBefore := []string{
			fmt.Sprintf("%d-before-%03d-0-%s", firstLine, i, pad),
			fmt.Sprintf("%d-before-%03d-1-%s", firstLine+1, i, pad),
			fmt.Sprintf("%d-before-%03d-2-%s", firstLine+2, i, pad),
		}
		wantAfter := []string{
			fmt.Sprintf("%d-after-%03d-0-%s", firstLine+4, i, pad),
			fmt.Sprintf("%d-after-%03d-1-%s", firstLine+5, i, pad),
			fmt.Sprintf("%d-after-%03d-2-%s", firstLine+6, i, pad),
		}
		if match.Line != wantLine || !slices.Equal(match.Before, wantBefore) || !slices.Equal(match.After, wantAfter) {
			t.Fatalf("match %d = %+v, want line %q before %v after %v", i, match, wantLine, wantBefore, wantAfter)
		}
	}
	if search.Matches[matchCount-1].Line != fmt.Sprintf("%d:%s", (matchCount-1)*7+4, lastMatch) {
		t.Fatalf("omitted grep match was not recovered: last=%+v", search.Matches[matchCount-1])
	}
	if got := task7ExecutedToolStarts(s, "grep"); got != 1 {
		t.Fatalf("executed grep calls = %d, want exactly one after artifact replay", got)
	}
}

func task7RunningOutput(t *testing.T, s *Session, jobID string) *jobstore.OutputStore {
	t.Helper()
	run, _, _ := s.jobManager.recordForRead(jobID)
	if run == nil || run.Output == nil {
		t.Fatalf("running job %q has no live output store", jobID)
	}
	return run.Output
}

// task7AwaitOutputBytes polls OutputStore.Len rather than awaiting a signal
// because jobstore.OutputStore emits no "bytes appended" event of its own: the
// only production notification path for new job output is the output_match
// watch matcher (feedJobOutputWithProvenance), which fires on a
// regex match against content, not on reaching an exact lifetime byte count.
// Rigging a watch here to stand in for a byte-count wait would test the watch
// subsystem instead of the output store, so this stays a bounded poll per
// docs/developing-evener/testing.md's condition-watching fallback.
func task7AwaitOutputBytes(t *testing.T, output *jobstore.OutputStore, want int64) {
	t.Helper()
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		if got := output.Len(); got >= want {
			if got != want {
				t.Fatalf("output bytes = %d, want exactly %d", got, want)
			}
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("output bytes = %d, want %d", output.Len(), want)
		case <-tick.C:
		}
	}
}

type liveRetainedPage struct {
	JobStatus    string                       `json:"job_status"`
	Page         retainedoutput.Page          `json:"page"`
	Continuation *retainedoutput.Continuation `json:"continuation"`
}

type liveRetainedSearch struct {
	retainedoutput.SearchEnvelope
	JobStatus string `json:"job_status"`
}

func task7DecodeRetainedPage(t *testing.T, res tool.ExecResult) liveRetainedPage {
	t.Helper()
	var page liveRetainedPage
	if err := json.Unmarshal(toolResultJSON(res), &page); err != nil {
		t.Fatalf("decode retained page: %v (output: %s)", err, res.Output)
	}
	return page
}

func TestRecoverableRunningJobEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("scripted running-job fixture uses POSIX shell syntax")
	}
	s, dir := task7LocalSession(t)
	initialPath := filepath.Join(dir, "initial")
	appendRelease := filepath.Join(dir, "append-release")
	exitRelease := filepath.Join(dir, "exit-release")
	const priorMatch = "needle complete\n"
	initial := priorMatch + strings.Repeat("x", retainedoutput.PageBytes-len(priorMatch)) + "before\nneedle"
	const appended = " complete\n"
	partialLineStart := int64(retainedoutput.PageBytes + len("before\n"))
	if err := os.WriteFile(initialPath, []byte(initial), 0o600); err != nil {
		t.Fatalf("write initial output: %v", err)
	}
	command := "cat " + shellquote.Literal(initialPath) +
		"; while [ ! -e " + shellquote.Literal(appendRelease) + " ]; do sleep 0.01; done" +
		"; printf ' complete\\n'" +
		"; while [ ! -e " + shellquote.Literal(exitRelease) + " ]; do sleep 0.01; done"
	startedRes := task7ExecTool(t, s, "shell", map[string]any{"command": command, "mode": "background"})
	var started struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(startedRes), &started); err != nil || started.JobID == "" {
		t.Fatalf("decode started job: job=%q err=%v output=%s", started.JobID, err, startedRes.Output)
	}
	t.Cleanup(func() {
		_, _ = s.jobManager.stop(started.JobID)
		waitForShellDone(t, s.jobManager, started.JobID)
	})
	output := task7RunningOutput(t, s, started.JobID)
	task7AwaitOutputBytes(t, output, int64(len(initial)))

	ref := "job:" + started.JobID
	first := task7DecodeRetainedPage(t, task7ExecTool(t, s, "read_transcript", map[string]any{
		"transcript_ref": ref,
		"offset_bytes":   0,
	}))
	if first.JobStatus != "running" || first.Page.Data != initial[:retainedoutput.PageBytes] || first.Continuation == nil || first.Continuation.OffsetBytes != retainedoutput.PageBytes {
		t.Fatalf("first running page = %+v", first)
	}
	continuation := first.Continuation.OffsetBytes

	deferredRes := task7ExecTool(t, s, "read_transcript", map[string]any{
		"transcript_ref": ref,
		"output_match":   "^needle complete$",
	})
	var deferred liveRetainedSearch
	if err := json.Unmarshal(toolResultJSON(deferredRes), &deferred); err != nil {
		t.Fatalf("decode deferred search: %v", err)
	}
	if deferred.JobStatus != "running" || deferred.OffsetBytes != 0 || deferred.TotalBytes != int64(len(initial)) ||
		!deferred.SearchComplete || len(deferred.Matches) != 1 || deferred.Matches[0].Line != "needle complete" ||
		deferred.Matches[0].LineStartByte != 0 || deferred.Continuation == nil || deferred.Continuation.OffsetBytes != partialLineStart {
		t.Fatalf("partial-line search was not deferred: %+v", deferred)
	}
	searchContinuation := deferred.Continuation.OffsetBytes

	if err := os.WriteFile(appendRelease, nil, 0o600); err != nil {
		t.Fatalf("release append: %v", err)
	}
	task7AwaitOutputBytes(t, output, int64(len(initial)+len(appended)))
	second := task7DecodeRetainedPage(t, task7ExecTool(t, s, "read_transcript", map[string]any{
		"transcript_ref": ref,
		"offset_bytes":   continuation,
	}))
	if second.JobStatus != "running" || second.Page.OffsetBytes != continuation || second.Page.TotalBytes != int64(len(initial)+len(appended)) ||
		second.Page.Data != initial[continuation:]+appended || second.Continuation != nil {
		t.Fatalf("continued page = %+v, want exact appended suffix", second)
	}
	if reconstructed := first.Page.Data + second.Page.Data; reconstructed != initial+appended {
		t.Fatalf("page reconstruction differs at byte stream boundary: got %d bytes want %d", len(reconstructed), len(initial)+len(appended))
	}

	completedLineRes := task7ExecTool(t, s, "read_transcript", map[string]any{
		"transcript_ref": ref,
		"output_match":   "^needle complete$",
		"offset_bytes":   searchContinuation,
	})
	var completedLine liveRetainedSearch
	if err := json.Unmarshal(toolResultJSON(completedLineRes), &completedLine); err != nil {
		t.Fatalf("decode completed-line search: %v", err)
	}
	if completedLine.JobStatus != "running" || completedLine.OffsetBytes != partialLineStart ||
		completedLine.TotalBytes != int64(len(initial)+len(appended)) || !completedLine.SearchComplete || completedLine.Continuation != nil ||
		len(completedLine.Matches) != 1 || completedLine.Matches[0].Line != "needle complete" ||
		completedLine.Matches[0].LineStartByte != partialLineStart {
		t.Fatalf("completed partial line was not evaluated exactly once: %+v", completedLine)
	}
	if status := readJobStatus(t, s, started.JobID); status.Status != "running" {
		t.Fatalf("job_status before exit = %+v, want running", status)
	}

	if err := os.WriteFile(exitRelease, nil, 0o600); err != nil {
		t.Fatalf("release exit: %v", err)
	}
	waitForShellDone(t, s.jobManager, started.JobID)
	if status := readJobStatus(t, s, started.JobID); status.Status != "completed" {
		t.Fatalf("job_status after exit = %+v, want completed", status)
	}
	terminal := task7DecodeRetainedPage(t, task7ExecTool(t, s, "read_transcript", map[string]any{
		"transcript_ref": ref,
		"offset_bytes":   int64(len(initial) + len(appended)),
	}))
	if terminal.JobStatus != "terminal" || terminal.Page.OffsetBytes != int64(len(initial)+len(appended)) ||
		terminal.Page.TotalBytes != int64(len(initial)+len(appended)) || terminal.Page.BytesReturned != 0 ||
		terminal.Page.Data != "" || terminal.Continuation != nil {
		t.Fatalf("terminal EOF page = %+v", terminal)
	}
	if !slices.Equal([]string{first.JobStatus, second.JobStatus, terminal.JobStatus}, []string{"running", "running", "terminal"}) {
		t.Fatalf("dishonest retained status transition: %q -> %q -> %q", first.JobStatus, second.JobStatus, terminal.JobStatus)
	}
}

func TestSessionPreToolUseUpdatedInputNormalizesRetainedDefaultsAtExecution(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newSession(t, withConfig(SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	jobID := identifier.MustNewJobID(sess.ID())
	jobtest.SeedRecord(t, stateDir, sess.ID(), jobID, "/decoy", "ready\n", job.MaxOutputRetentionBytes, true, int64(len("ready\n")), nil)
	hookClient := llm.NewClient()
	hookClient.Register(&agenttest.ScriptedAdapter{Provider: "openai", Responder: func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant(`{"hookSpecificOutput":{"updatedInput":{"range":"","expand_turn":"0","format":"","output_match":"","context_lines":"0"}}}`)}
	}})
	runner := hooks.NewRunner(hookClient, "gpt-5.2")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "read_transcript", Type: "prompt", Prompt: "supply defaults"})
	sess.hookRunner = runner
	repairedCh := drainRepairedEvents(sess)

	result := execReadTranscriptThroughSession(t, sess, "hook-updated-defaults", map[string]any{"transcript_ref": "job:" + jobID})
	if result.IsError {
		t.Fatalf("hook-updated default read failed: %s", result.Output)
	}
	if strings.Contains(result.FullOutput, `"output_match"`) || strings.Contains(result.FullOutput, `"search_complete"`) {
		t.Fatalf("hook-updated defaults selected search instead of default view: %s", result.FullOutput)
	}
	if repaired := closeAndDrainRepairedEvents(sess, repairedCh); len(repaired) != 0 {
		t.Fatalf("execution-boundary normalization emitted repair telemetry: %+v", repaired)
	}
}

func TestSessionRetainedReadNormalizationTelemetrySurvivesFinalSchemaFailure(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newSession(t, withConfig(SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	jobID := identifier.MustNewJobID(sess.ID())
	jobtest.SeedRecord(t, stateDir, sess.ID(), jobID, "/decoy", "ready\n", job.MaxOutputRetentionBytes, true, int64(len("ready\n")), nil)
	eventsCh := make(chan retainedReadEventCapture, 1)
	go func() {
		var captured retainedReadEventCapture
		for event := range sess.Events() {
			switch data := event.Data.(type) {
			case events.ToolCallRepairedData:
				captured.repaired = append(captured.repaired, data)
			case events.ToolCallStartData:
				if data.CallID == "normalized-then-invalid" {
					captured.startArgs = data.ArgumentsJSON
				}
			}
		}
		eventsCh <- captured
	}()

	result := execReadTranscriptThroughSession(t, sess, "normalized-then-invalid", map[string]any{
		"transcript_ref": "job:" + jobID,
		"output_match":   "",
		"context_lines":  float64(0),
		"offset_bytes":   float64(-1),
	})
	if !result.IsError {
		t.Fatalf("invalid offset read succeeded: %#v", result)
	}
	if !strings.Contains(result.Output, "offset_bytes") {
		t.Fatalf("final schema failure = %q, want remaining offset_bytes error", result.Output)
	}
	sess.Close()
	captured := <-eventsCh
	assertReadRepairTelemetry(t, captured.repaired, "normalized-then-invalid", "output_match", "context_lines")
	var startArgs map[string]any
	if err := json.Unmarshal([]byte(captured.startArgs), &startArgs); err != nil {
		t.Fatalf("unmarshal normalized start args %q: %v", captured.startArgs, err)
	}
	// The start event carries the model's original argument bytes (before
	// normalization) so live display matches reload, which uses
	// SentArguments() = the original valid-JSON bytes. The normalization
	// itself is still recorded via ToolCallRepaired (asserted above).
	for _, field := range []string{"output_match", "context_lines"} {
		if _, present := startArgs[field]; !present {
			t.Fatalf("start arguments missing original field %q: %#v", field, startArgs)
		}
	}
	if got := startArgs["offset_bytes"]; got != float64(-1) {
		t.Fatalf("start arguments offset_bytes = %#v, want -1", got)
	}
}

func TestSessionSecondPassRetainedNormalizationTelemetryAppliesFinalArgs(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sess := newSession(t, withConfig(SessionConfig{
		StateDir:         stateDir,
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	jobID := identifier.MustNewJobID(sess.ID())
	jobtest.SeedRecord(t, stateDir, sess.ID(), jobID, "/decoy", "ready\n", job.MaxOutputRetentionBytes, true, int64(len("ready\n")), nil)
	eventsCh := make(chan retainedReadEventCapture, 1)
	go func() {
		var captured retainedReadEventCapture
		for event := range sess.Events() {
			switch data := event.Data.(type) {
			case events.ToolCallRepairedData:
				captured.repaired = append(captured.repaired, data)
			case events.ToolCallStartData:
				if data.CallID == "second-pass-normalized-then-invalid" {
					captured.startArgs = data.ArgumentsJSON
				}
			}
		}
		eventsCh <- captured
	}()

	result := execReadTranscriptThroughSession(t, sess, "second-pass-normalized-then-invalid", map[string]any{
		"transcript_ref": "job:" + jobID,
		"expand_turn":    "0",
		"offset_bytes":   float64(-1),
	})
	if !result.IsError {
		t.Fatalf("invalid offset read succeeded: %#v", result)
	}
	if !strings.Contains(result.Output, "offset_bytes") {
		t.Fatalf("final schema failure = %q, want remaining offset_bytes error", result.Output)
	}
	sess.Close()
	captured := <-eventsCh
	assertReadRepairTelemetry(t, captured.repaired, "second-pass-normalized-then-invalid", "expand_turn")
	var startArgs map[string]any
	if err := json.Unmarshal([]byte(captured.startArgs), &startArgs); err != nil {
		t.Fatalf("unmarshal normalized start args %q: %v", captured.startArgs, err)
	}
	// The start event carries the model's original argument bytes (before
	// normalization) so live display matches reload. The normalization is
	// still recorded via ToolCallRepaired (asserted above).
	if _, present := startArgs["expand_turn"]; !present {
		t.Fatalf("start arguments missing original expand_turn: %#v", startArgs)
	}
	if got := startArgs["offset_bytes"]; got != float64(-1) {
		t.Fatalf("start arguments offset_bytes = %#v, want -1", got)
	}
}

type retainedReadEventCapture struct {
	repaired  []events.ToolCallRepairedData
	startArgs string
}

func TestSessionExecToolRepairsMaterializedRetainedReadDefaults(t *testing.T) {
	t.Parallel()
	t.Run("job defaults reach the registered executor", func(t *testing.T) {
		stateDir := t.TempDir()
		sess := newSession(t, withConfig(SessionConfig{
			StateDir:         stateDir,
			MaxSubagentDepth: 1,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		}))
		jobID := identifier.MustNewJobID(sess.ID())
		jobtest.SeedRecord(t, stateDir, sess.ID(), jobID, "/decoy", "ready\n", job.MaxOutputRetentionBytes, true, int64(len("ready\n")), nil)
		repairedCh := drainRepairedEvents(sess)

		result := execReadTranscriptThroughSession(t, sess, "job-defaults", map[string]any{
			"transcript_ref": "job:" + jobID,
			"range":          "",
			"expand_turn":    float64(0),
			"format":         "markdown",
			"output_match":   "",
			"context_lines":  float64(0),
		})
		if result.IsError {
			t.Fatalf("registered job read failed: %s", result.Output)
		}
		nullableResult := execReadTranscriptThroughSession(t, sess, "job-null-defaults", map[string]any{
			"transcript_ref": "job:" + jobID,
			"range":          nil,
			"expand_turn":    nil,
			"format":         nil,
		})
		if nullableResult.IsError {
			t.Fatalf("registered nullable job read failed: %s", nullableResult.Output)
		}
		repaired := closeAndDrainRepairedEvents(sess, repairedCh)
		assertReadRepairTelemetry(t, repaired, "job-defaults", "range", "expand_turn", "format", "output_match", "context_lines")
		assertReadRepairTelemetry(t, repaired, "job-null-defaults", "range", "expand_turn", "format")
	})

	t.Run("artifact defaults reach the registered executor while format remains explicit", func(t *testing.T) {
		sess := newArtifactTestRoot(t)
		ref, err := sess.artifactStore.Put([]byte("ready\n"))
		if err != nil {
			t.Fatalf("put artifact: %v", err)
		}
		repairedCh := drainRepairedEvents(sess)
		result := execReadTranscriptThroughSession(t, sess, "artifact-defaults", map[string]any{
			"transcript_ref": ref,
			"range":          nil,
			"expand_turn":    nil,
			"output_match":   "",
			"context_lines":  float64(0),
		})
		if result.IsError {
			t.Fatalf("registered artifact read failed: %s", result.Output)
		}
		formatResult := execReadTranscriptThroughSession(t, sess, "artifact-null-format", map[string]any{"transcript_ref": ref, "format": nil})
		if !formatResult.IsError || !strings.Contains(formatResult.Output, "format is not supported for artifact") {
			t.Fatalf("artifact explicit null format = %#v, want artifact format rejection", formatResult)
		}
		assertReadRepairTelemetry(t, closeAndDrainRepairedEvents(sess, repairedCh), "artifact-defaults", "range", "expand_turn", "output_match", "context_lines")
	})
}

// TestSessionExecToolTreatsNullSessionOptionsAsAbsent covers #4085: a model
// that sends an optional field as null on a session ref means to leave it out,
// so the read must return what the omitted call returns.
func TestSessionExecToolTreatsNullSessionOptionsAsAbsent(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withConfig(SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 1,
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	omitted := execReadTranscriptThroughSession(t, sess, "session-omitted", map[string]any{"transcript_ref": "current"})
	if omitted.IsError {
		t.Fatalf("omitted session read failed: %s", omitted.Output)
	}
	for _, field := range []string{"format", "range", "expand_turn", "output_match", "context_lines"} {
		result := execReadTranscriptThroughSession(t, sess, "session-null-"+field, map[string]any{"transcript_ref": "current", field: nil})
		if result.IsError {
			t.Errorf("session %s=null failed: %s", field, result.Output)
			continue
		}
		if got, want := firstJSONValue(t, result.Output), firstJSONValue(t, omitted.Output); !reflect.DeepEqual(got, want) {
			t.Errorf("session %s=null changed result:\nomitted=%#v\nnull=%#v", field, want, got)
		}
	}
}

// firstJSONValue decodes the read result itself. The repeat breaker appends a
// nudge after the JSON once the same result comes back twice in a row.
func firstJSONValue(t *testing.T, output string) any {
	t.Helper()
	var value any
	if err := json.NewDecoder(strings.NewReader(output)).Decode(&value); err != nil {
		t.Fatalf("decode read result: %v\n%s", err, output)
	}
	return value
}

func TestSessionExecToolNormalizesCoercedRetainedReadDefaults(t *testing.T) {
	t.Parallel()
	t.Run("job", func(t *testing.T) {
		stateDir := t.TempDir()
		sess := newSession(t, withConfig(SessionConfig{
			StateDir:         stateDir,
			MaxSubagentDepth: 1,
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		}))
		jobID := identifier.MustNewJobID(sess.ID())
		jobtest.SeedRecord(t, stateDir, sess.ID(), jobID, "/decoy", "ready\n", job.MaxOutputRetentionBytes, true, int64(len("ready\n")), nil)
		ref := "job:" + jobID
		repairedCh := drainRepairedEvents(sess)

		defaults := execReadTranscriptThroughSession(t, sess, "job-string-zeros", map[string]any{"transcript_ref": ref, "expand_turn": "0", "output_match": "", "context_lines": "0"})
		if defaults.IsError {
			t.Fatalf("stringified job defaults failed: %s", defaults.Output)
		}
		search := execReadTranscriptThroughSession(t, sess, "job-string-search-context", map[string]any{"transcript_ref": ref, "output_match": "ready", "context_lines": "1"})
		if search.IsError {
			t.Fatalf("stringified job search context failed: %s", search.Output)
		}
		nullContext := execReadTranscriptThroughSession(t, sess, "job-null-search-context", map[string]any{"transcript_ref": ref, "output_match": "ready", "context_lines": nil})
		if nullContext.IsError {
			t.Fatalf("null job search context failed: %s", nullContext.Output)
		}
		nullOutputMatch := execReadTranscriptThroughSession(t, sess, "job-null-output-match", map[string]any{"transcript_ref": ref, "output_match": nil})
		if nullOutputMatch.IsError {
			t.Fatalf("null job output match failed: %s", nullOutputMatch.Output)
		}
		meaningful := execReadTranscriptThroughSession(t, sess, "job-string-nonzero-expand", map[string]any{"transcript_ref": ref, "expand_turn": "1"})
		if !meaningful.IsError {
			t.Fatal("nonzero job expand_turn succeeded")
		}
		repaired := closeAndDrainRepairedEvents(sess, repairedCh)
		assertReadRepairChanges(t, repaired, "job-string-zeros", "coerce_type:expand_turn:", "coerce_type:context_lines:", "normalize_default:output_match:", "normalize_default:expand_turn:", "normalize_default:context_lines:")
		assertReadRepairChanges(t, repaired, "job-null-search-context", "normalize_default:context_lines:")
		assertReadRepairChanges(t, repaired, "job-null-output-match", "normalize_default:output_match:")
	})

	t.Run("artifact", func(t *testing.T) {
		sess := newArtifactTestRoot(t)
		ref, err := sess.artifactStore.Put([]byte("ready\n"))
		if err != nil {
			t.Fatalf("put artifact: %v", err)
		}
		repairedCh := drainRepairedEvents(sess)

		defaults := execReadTranscriptThroughSession(t, sess, "artifact-string-zeros", map[string]any{"transcript_ref": ref, "expand_turn": "0", "output_match": "", "context_lines": "0"})
		if defaults.IsError {
			t.Fatalf("stringified artifact defaults failed: %s", defaults.Output)
		}
		search := execReadTranscriptThroughSession(t, sess, "artifact-string-search-context", map[string]any{"transcript_ref": ref, "output_match": "ready", "context_lines": "1"})
		if search.IsError {
			t.Fatalf("stringified artifact search context failed: %s", search.Output)
		}
		nullContext := execReadTranscriptThroughSession(t, sess, "artifact-null-search-context", map[string]any{"transcript_ref": ref, "output_match": "ready", "context_lines": nil})
		if nullContext.IsError {
			t.Fatalf("null artifact search context failed: %s", nullContext.Output)
		}
		nullOutputMatch := execReadTranscriptThroughSession(t, sess, "artifact-null-output-match", map[string]any{"transcript_ref": ref, "output_match": nil})
		if nullOutputMatch.IsError {
			t.Fatalf("null artifact output match failed: %s", nullOutputMatch.Output)
		}
		meaningful := execReadTranscriptThroughSession(t, sess, "artifact-string-nonzero-expand", map[string]any{"transcript_ref": ref, "expand_turn": "1"})
		if !meaningful.IsError {
			t.Fatal("nonzero artifact expand_turn succeeded")
		}
		repaired := closeAndDrainRepairedEvents(sess, repairedCh)
		assertReadRepairChanges(t, repaired, "artifact-string-zeros", "coerce_type:expand_turn:", "coerce_type:context_lines:", "normalize_default:output_match:", "normalize_default:expand_turn:", "normalize_default:context_lines:")
		assertReadRepairChanges(t, repaired, "artifact-null-search-context", "normalize_default:context_lines:")
		assertReadRepairChanges(t, repaired, "artifact-null-output-match", "normalize_default:output_match:")
	})
}

func execReadTranscriptThroughSession(t *testing.T, sess *Session, id string, args map[string]any) tool.ExecResult {
	t.Helper()
	encoded, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	return sess.execTool(context.Background(), llm.ToolCallData{ID: id, Name: "read_transcript", Arguments: encoded}, "")
}

func closeAndDrainRepairedEvents(sess *Session, repairedCh <-chan []events.ToolCallRepairedData) []events.ToolCallRepairedData {
	sess.Close()
	return <-repairedCh
}

func assertReadRepairTelemetry(t *testing.T, repaired []events.ToolCallRepairedData, callID string, fields ...string) {
	t.Helper()
	for _, event := range repaired {
		if event.ToolName != "read_transcript" || event.CallID != callID {
			continue
		}
		if len(event.Changes) != len(fields) {
			t.Fatalf("repair changes = %v, want one per field %v", event.Changes, fields)
		}
		for _, field := range fields {
			found := false
			for _, change := range event.Changes {
				if strings.HasPrefix(change, "normalize_default:"+field+":") {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("repair changes = %v, want normalized %q", event.Changes, field)
			}
		}
		return
	}
	t.Fatalf("no read_transcript repair event for %q: %+v", callID, repaired)
}

func assertReadRepairChanges(t *testing.T, repaired []events.ToolCallRepairedData, callID string, want ...string) {
	t.Helper()
	for _, event := range repaired {
		if event.ToolName != "read_transcript" || event.CallID != callID {
			continue
		}
		if len(event.Changes) != len(want) {
			t.Fatalf("repair changes = %v, want one change per %v", event.Changes, want)
		}
		for _, prefix := range want {
			count := 0
			for _, change := range event.Changes {
				if strings.HasPrefix(change, prefix) {
					count++
				}
			}
			if count != 1 {
				t.Fatalf("repair changes = %v, want exactly one %q", event.Changes, prefix)
			}
		}
		return
	}
	t.Fatalf("no read_transcript repair event for %q: %+v", callID, repaired)
}

func TestTaskListTool_UpdateShowsAllComplete(t *testing.T) {
	t.Parallel()
	sess := newReminderSession(t)
	executeTaskList(t, sess, "c1", `{"add":[{"type":"research","description":"Only task","prompt":"Do it"}]}`)
	executeTaskList(t, sess, "c2", `{"update":[{"id":1,"status":"done"}]}`)
	assertTaskListDone(t, sess)
	completion := singleTaskCompletionLLMPayload(t, sess)
	if completion.CompletionState != "ready_for_final_output" {
		t.Fatalf("completion state = %q, want ready_for_final_output", completion.CompletionState)
	}
	if len(completion.BlockingDelegateIDs) != 0 {
		t.Fatalf("blocking delegate IDs = %v, want none", completion.BlockingDelegateIDs)
	}
}

func TestTaskTool_CancelledTerminalListUsesOutcomeSummary(t *testing.T) {
	t.Parallel()
	update := func(sess *Session, status taskpkg.TaskStatus) string {
		t.Helper()
		executeTaskList(t, sess, "add", `{"add":[{"description":"stop","prompt":"stop"}]}`)
		res := executeTaskList(t, sess, "update", fmt.Sprintf(`{"update":[{"id":1,"status":%q}]}`, status))
		if tasks := sess.Tasks(); len(tasks) != 1 || tasks[0].Status != status {
			t.Fatalf("%s update left tasks %+v", status, tasks)
		}
		return res.FullOutput
	}
	numbers := regexp.MustCompile(`#?\d+`)
	terminal := func(status taskpkg.TaskStatus, done, cancelled int) string {
		t.Helper()
		ready := newReminderSession(t)
		out := update(ready, status)
		summary := taskpkg.Summarize(ready.Tasks())
		if !summary.NoActionableTasks() || summary.AllDone() != (status == taskpkg.TaskDone) || summary.Done != done || summary.Cancelled != cancelled {
			t.Fatalf("%s list summary: %+v", status, summary)
		}
		parts := strings.Split(out, ". ")
		if len(parts) != 3 || parts[1] == "" || strings.Count(out, ".") != 3 || strings.Contains(out, "\n") {
			t.Fatalf("%s terminal report: %q", status, out)
		}
		wantNumbers := []string{"1", strconv.Itoa(done), strconv.Itoa(cancelled), "0", "1"}
		if !slices.Equal(numbers.FindAllString(out, -1), wantNumbers) {
			t.Fatalf("%s acknowledgment and progress: %q, want %v", status, out, wantNumbers)
		}

		// A live inline waiter adds a dependency to the report without
		// changing which outcome the task list reached.
		const id = "dlg_blocking"
		blocked := newReminderSession(t)
		seedDelegateControllerIdle(t, blocked.delegateController, id, "")
		lease, _ := startDelegateDeliveryGeneration(t, blocked.delegateController, id, true)
		waiting := update(blocked, status)
		finishDelegateDeliveryGeneration(t, blocked.delegateController, lease, "resolved")
		if !strings.HasPrefix(waiting, parts[0]+". "+parts[1]+"; ") || !strings.HasSuffix(waiting, id+". "+parts[2]) {
			t.Errorf("%s outcome changed with a blocker: ready=%q waiting=%q", status, out, waiting)
		}
		return parts[1]
	}
	cancelled := terminal(taskpkg.TaskCancelled, 0, 1)
	done := terminal(taskpkg.TaskDone, 1, 0)
	if cancelled == done {
		t.Fatalf("cancelled and done reported the same outcome: %q", done)
	}
}

func TestTaskListTool_UpdateNamesBlockingDelegateDependency(t *testing.T) {
	root, fixture, entered, release := newBlockingColdDelegateRuntime(t)

	outcomes := make(chan delegateSendOutcome, 1)
	go func() {
		outcomes <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "resolve the open question", 60_000)
	}()
	<-entered

	finishDelegateOwnerTask(t, root)
	if got := root.delegateController.blockingDelegateIDs(root.delegateRootSessionID, root.owningDelegateID); !reflect.DeepEqual(got, []string{fixture.delegateID}) {
		t.Fatalf("live blocking delegate IDs = %v, want [%s]", got, fixture.delegateID)
	}
	completion := singleTaskCompletionLLMPayload(t, root)
	if completion.CompletionState != "waiting_for_blocking_delegates" {
		t.Fatalf("completion state = %q, want waiting_for_blocking_delegates", completion.CompletionState)
	}
	if !reflect.DeepEqual(completion.BlockingDelegateIDs, []string{fixture.delegateID}) {
		t.Fatalf("model completion payload = %+v, want blocking delegate %s", completion, fixture.delegateID)
	}

	close(release)
	outcome := <-outcomes
	if outcome.result.Err != nil || outcome.result.Status != "completed" || outcome.commit == nil {
		t.Fatalf("blocking delegate outcome = %#v", outcome.result)
	}
	abortUnpersistedDelegateOutcome(t, outcome)
}

func TestTaskListTool_UpdateLeavesBackgroundDelegateOutOfDependencyReminder(t *testing.T) {
	root, fixture, entered, release := newBlockingColdDelegateRuntime(t)

	outcomes := make(chan delegateSendOutcome, 1)
	go func() {
		outcomes <- (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "resolve in background", 0)
	}()
	<-entered

	finishDelegateOwnerTask(t, root)
	if got := root.delegateController.blockingDelegateIDs(root.delegateRootSessionID, root.owningDelegateID); len(got) != 0 {
		t.Fatalf("live blocking delegate IDs = %v, want none", got)
	}
	completion := singleTaskCompletionLLMPayload(t, root)
	if completion.CompletionState != "ready_for_final_output" || len(completion.BlockingDelegateIDs) != 0 {
		t.Fatalf("model completion payload = %+v, want ready with no blocking delegates", completion)
	}

	close(release)
	outcome := <-outcomes
	if outcome.result.Err != nil || outcome.result.Action != "started" {
		t.Fatalf("background delegate outcome = %#v", outcome.result)
	}
}

func TestTaskListTool_UpdateIgnoresTerminalDelegates(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failed bool
	}{
		{name: "completed"},
		{name: "failed", failed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newColdDelegateFixture(t, "")
			if tc.failed {
				fixture.client.Register(newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){
					func(llm.Request) (llm.Response, error) {
						return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 403, "scripted delegate failure", nil, nil)
					},
				}))
			} else {
				fixture.adapter.setSteps([]func(llm.Request) llm.Response{
					func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "done") },
				})
			}
			root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
			if err != nil {
				t.Fatalf("restore root: %v", err)
			}
			defer root.Close()

			outcome := (delegateRuntime{owner: root}).send(context.Background(), fixture.delegateID, "resolve terminally", 60_000)
			if outcome.result.Err != nil {
				t.Fatalf("terminal delegate error: %v", outcome.result.Err)
			}
			wantStatus := "completed"
			if tc.failed {
				wantStatus = "failed"
			}
			if got := string(outcome.result.Status); got != wantStatus {
				t.Fatalf("terminal delegate status = %q, want %q", got, wantStatus)
			}
			abortUnpersistedDelegateOutcome(t, outcome)

			finishDelegateOwnerTask(t, root)
			if got := root.delegateController.blockingDelegateIDs(root.delegateRootSessionID, root.owningDelegateID); len(got) != 0 {
				t.Fatalf("live blocking delegate IDs = %v, want none", got)
			}
			completion := singleTaskCompletionLLMPayload(t, root)
			if completion.CompletionState != "ready_for_final_output" || len(completion.BlockingDelegateIDs) != 0 {
				t.Fatalf("model completion payload = %+v, want ready with no blocking delegates", completion)
			}
		})
	}
}

func finishDelegateOwnerTask(t *testing.T, root *Session) {
	t.Helper()
	executeTaskList(t, root, "task-append", `{"add":[{"type":"research","description":"Finish the answer","prompt":"Finish it"}]}`)
	executeTaskList(t, root, "task-done", `{"update":[{"id":1,"status":"done"}]}`)
	assertTaskListDone(t, root)
}

func assertTaskListDone(t *testing.T, sess *Session) {
	t.Helper()
	tasks := sess.getOrCreateTaskStore().View()
	if len(tasks) != 1 || tasks[0].Status != taskpkg.TaskDone {
		t.Fatalf("task list = %v, want one done task", tasks)
	}
}

type taskCompletionLLMPayload struct {
	CompletionState     string   `json:"completion_state"`
	BlockingDelegateIDs []string `json:"blocking_delegate_ids"`
}

func singleTaskCompletionLLMPayload(t *testing.T, sess *Session) taskCompletionLLMPayload {
	t.Helper()
	sess.mu.Lock()
	var matches []steeringMessage
	for _, message := range sess.inbox.SteeringSnapshot() {
		if message.Kind == events.SteeringKindTasksDone {
			matches = append(matches, message)
		}
	}
	sess.mu.Unlock()
	if len(matches) != 1 {
		t.Fatalf("tasks-done steering count = %d, want 1", len(matches))
	}
	return parseTaskCompletionLLMPayload(t, sess.steeringMessageToLLM(matches[0]))
}

func parseTaskCompletionLLMPayload(t *testing.T, message llm.Message) taskCompletionLLMPayload {
	t.Helper()
	const (
		start = "<evener-task-completion>"
		end   = "</evener-task-completion>"
	)
	text := message.Text()
	if strings.Count(text, start) != 1 || strings.Count(text, end) != 1 {
		t.Fatalf("model-consumed tasks-done message has no unique machine payload")
	}
	jsonStart := strings.Index(text, start) + len(start)
	jsonEnd := strings.Index(text[jsonStart:], end)
	if jsonEnd < 0 {
		t.Fatal("model-consumed tasks-done message has an unterminated machine payload")
	}
	raw := text[jsonStart : jsonStart+jsonEnd]
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &fields); err != nil {
		t.Fatalf("decode model-consumed task completion payload: %v", err)
	}
	for _, field := range []string{"completion_state", "blocking_delegate_ids"} {
		if _, ok := fields[field]; !ok {
			t.Fatalf("model-consumed task completion payload missing machine field %q", field)
		}
	}
	var payload taskCompletionLLMPayload
	if err := json.Unmarshal([]byte(raw), &payload); err != nil {
		t.Fatalf("decode typed model-consumed task completion payload: %v", err)
	}
	return payload
}

func TestTaskTool_UpdateCompletionUsesLegacySteerFallback(t *testing.T) {
	t.Parallel()
	store := taskpkg.NewTaskStore(t.TempDir(), "task-tool")
	if _, err := store.Append([]taskpkg.TaskInput{{Description: "finish", Prompt: "finish"}}); err != nil {
		t.Fatalf("append tasks: %v", err)
	}
	if _, err := store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
		t.Fatalf("seed task 1 in_progress: %v", err)
	}
	var steers []string
	deps := &toolDeps{
		emit: func(events.EventData) {},
		steer: func(text, _ string) error {
			steers = append(steers, text)
			return nil
		},
		resultToolName: func() string { return "communicate" },
		taskGuard: taskGuard{
			getOrCreateTaskStore: func() *taskpkg.TaskStore { return store },
			markUsed:             func() {},
		},
	}
	reg := tool.NewRegistry()
	if err := registerTaskTools(reg, deps); err != nil {
		t.Fatal(err)
	}
	result := reg.ExecuteCall(context.Background(), nil, llm.ToolCallData{
		ID:        "task-call",
		Name:      "task_list",
		Arguments: json.RawMessage(`{"update":[{"id":1,"status":"done"}]}`),
	})
	if result.IsError {
		t.Fatalf("done update failed: %s", result.Output)
	}
	if len(steers) != 1 {
		t.Fatalf("legacy completion steering count = %d, want 1", len(steers))
	}
	payload := parseTaskCompletionLLMPayload(t, llm.User(steers[0]))
	if payload.CompletionState != "ready_for_final_output" || len(payload.BlockingDelegateIDs) != 0 {
		t.Fatalf("legacy completion payload = %+v, want ready with no blocking delegates", payload)
	}
}

// compactWireCall builds a compact_context call from the model's raw argument
// bytes, so an explicit null reaches schema validation and Exec.
func compactWireCall(id, wireArgs string) llm.ToolCallData {
	return llm.ToolCallData{ID: id, Name: "compact_context", Arguments: json.RawMessage(wireArgs)}
}

// TestCompactContext_AcceptsDocumentedNullArguments drives compact_context
// through the registry: the descriptions promise that an omitted or null note
// and instructions are the empty string, and that an omitted or null
// reload_skills is no selection. Each documented shape must reach Exec and act
// as its description says, instead of being rejected as invalid arguments.
func TestCompactContext_AcceptsDocumentedNullArguments(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		wireArgs   string
		wantNote   string
		wantForced bool
	}{
		{"null note clears the pending note", `{"note_to_self":null}`, "", false},
		{"no arguments at all clear the pending note", `{}`, "", false},
		{"null instructions keep the note and ask for a compaction", `{"note_to_self":"keep me","compaction_instructions":null}`, "keep me", true},
		{"null reload_skills is no selection", `{"note_to_self":"","reload_skills":null}`, "", false},
		{"empty reload_skills still compacts without a note", `{"reload_skills":[]}`, "", true},
		{"every null together is the same clear", `{"note_to_self":null,"compaction_instructions":null,"reload_skills":null}`, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newTestSession(t)
			s.setPinnedNote("stale note")

			res := s.reg.ExecuteCall(context.Background(), nil, compactWireCall("call_compact_context", tc.wireArgs))
			if res.IsError {
				t.Fatalf("compact_context rejected documented arguments %s: %s", tc.wireArgs, res.Output)
			}
			if got := s.pinnedNote(); got != tc.wantNote {
				t.Fatalf("pinned note after %s = %q, want %q", tc.wireArgs, got, tc.wantNote)
			}
			_, forced := s.takeForceRequest()
			if forced != tc.wantForced {
				t.Fatalf("compaction requested after %s = %v, want %v", tc.wireArgs, forced, tc.wantForced)
			}
		})
	}
}

// TestCompactContext_RejectsWrongArgumentTypes keeps validation strict where a
// value cannot be read as the zero value the descriptions name: a wrong note or
// instructions type is still a rejected call that mutates nothing. An invalid
// reload_skills shape is pinned in TestSkillReloadSelection_CompactToolSchemaInvalidSchedulesNothing.
func TestCompactContext_RejectsWrongArgumentTypes(t *testing.T) {
	t.Parallel()

	s := newTestSession(t)
	s.setPinnedNote("stale note")
	for _, wireArgs := range []string{
		`{"note_to_self":7}`,
		`{"note_to_self":true}`,
		`{"note_to_self":{}}`,
		`{"note_to_self":"","compaction_instructions":7}`,
		`{"note_to_self":"","compaction_instructions":[]}`,
	} {
		t.Run(wireArgs, func(t *testing.T) {
			res := s.reg.ExecuteCall(context.Background(), nil, compactWireCall("call_compact_context", wireArgs))
			if !res.IsError {
				t.Fatalf("compact_context accepted wrong-typed arguments %s: %s", wireArgs, res.Output)
			}
			if got := s.pinnedNote(); got != "stale note" {
				t.Fatalf("rejected call %s mutated the note: got %q", wireArgs, got)
			}
			if _, forced := s.takeForceRequest(); forced {
				t.Fatalf("rejected call %s requested a compaction", wireArgs)
			}
		})
	}
}

func TestCompactTool_PinsAndRequests(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	rt := s.reg.Get("compact_context")
	if rt == nil {
		t.Fatal("compact tool not registered")
	}
	_, err := rt.Exec(context.Background(), nil, map[string]any{
		"note_to_self":            "keep the migration plan",
		"compaction_instructions": "drop the build logs",
	})
	if err != nil {
		t.Fatalf("compact exec: %v", err)
	}
	if s.pinnedNote() != "keep the migration plan" {
		t.Fatalf("note not pinned: got %q", s.pinnedNote())
	}
	instr, ok := s.takeForceRequest()
	if !ok || instr != "drop the build logs" {
		t.Fatalf("force not requested: %q %v", instr, ok)
	}
}

func TestCompactTool_ClearNote_NoForce(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.setPinnedNote("old")
	rt := s.reg.Get("compact_context")
	if rt == nil {
		t.Fatal("compact tool not registered")
	}
	if _, err := rt.Exec(context.Background(), nil, map[string]any{"note_to_self": ""}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if s.pinnedNote() != "" {
		t.Fatalf("empty note should clear, got %q", s.pinnedNote())
	}
	if _, ok := s.takeForceRequest(); ok {
		t.Fatal("clearing a note must not force a compaction")
	}
}

func TestCompactTool_DoubleCompact_Errors(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	rt := s.reg.Get("compact_context")
	if _, err := rt.Exec(context.Background(), nil, map[string]any{"note_to_self": "a"}); err != nil {
		t.Fatalf("first compact: %v", err)
	}
	if _, err := rt.Exec(context.Background(), nil, map[string]any{"note_to_self": "b"}); err == nil {
		t.Fatal("second compact in the same round must error")
	}
	// The rejected second call must not have clobbered the accepted first note.
	if got := s.pinnedNote(); got != "a" {
		t.Fatalf("rejected double-call mutated the note: got %q, want %q", got, "a")
	}
}

func TestCompactTool_LowPressurePredictionReflectsFoldableHistory(t *testing.T) {
	t.Parallel()
	// 1. With empty history (no foldable turns) and light pressure, it matches predictionMessage for non-foldable light context.
	sLight := newTestSession(t)
	if sLight.hasFoldableHistory() {
		t.Fatal("expected empty history to report no foldable turns")
	}
	rtLight := sLight.reg.Get("compact_context")
	if rtLight == nil {
		t.Fatal("compact tool not registered")
	}
	resLight, err := rtLight.Exec(context.Background(), nil, map[string]any{"note_to_self": "pinned note"})
	if err != nil {
		t.Fatalf("compact exec: %v", err)
	}
	srLight, ok := resLight.(tool.StateResult)
	if !ok {
		t.Fatalf("expected StateResult, got %T", resLight)
	}
	wantLight := skillstate.PredictionMessage(false, sLight.contextPressure(), false)
	if srLight.Output != wantLight {
		t.Fatalf("srLight.Output = %q, want %q", srLight.Output, wantLight)
	}

	// 2. With history larger than PreserveRecentTurns (e.g. 10 turns > 6), even at low pressure (< 0.30),
	// it must match predictionMessage for seam compaction and differ from the light non-foldable prediction.
	sHeavy := newTestSession(t)
	sHeavy.mu.Lock()
	for i := range 10 {
		sHeavy.history = append(sHeavy.history, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("turn %d", i))))
	}
	sHeavy.mu.Unlock()
	if !sHeavy.hasFoldableHistory() {
		t.Fatal("expected 10-turn history to report foldable turns")
	}

	rtHeavy := sHeavy.reg.Get("compact_context")
	if rtHeavy == nil {
		t.Fatal("compact tool not registered")
	}
	resHeavy, err := rtHeavy.Exec(context.Background(), nil, map[string]any{"note_to_self": "pinned note 2"})
	if err != nil {
		t.Fatalf("compact exec: %v", err)
	}
	srHeavy, ok := resHeavy.(tool.StateResult)
	if !ok {
		t.Fatalf("expected StateResult, got %T", resHeavy)
	}
	if srHeavy.Output == srLight.Output {
		t.Fatalf("foldable history output must differ from non-foldable output: %q", srHeavy.Output)
	}
	wantHeavy := skillstate.PredictionMessage(false, 0.50, true)
	if srHeavy.Output != wantHeavy {
		t.Fatalf("srHeavy.Output = %q, want seam compaction prediction %q", srHeavy.Output, wantHeavy)
	}
}

func TestCompactTool_LowPressurePredictionAtPreserveRecentBoundary(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	// Exactly 6 turns (equal to PreserveRecentTurns):
	// During tool execution, TurnAssistant is turn 6, and TurnToolResults will be turn 7
	// before compaction runs at the seam. hasFoldableHistory must account for it.
	s.mu.Lock()
	for i := range 6 {
		s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("turn %d", i))))
	}
	s.mu.Unlock()

	if !s.hasFoldableHistory() {
		t.Fatal("expected 6-turn history to report foldable turns accounting for in-flight tool result")
	}

	rt := s.reg.Get("compact_context")
	if rt == nil {
		t.Fatal("compact tool not registered")
	}
	res, err := rt.Exec(context.Background(), nil, map[string]any{"note_to_self": "boundary note"})
	if err != nil {
		t.Fatalf("compact exec: %v", err)
	}
	sr, ok := res.(tool.StateResult)
	if !ok {
		t.Fatalf("expected StateResult, got %T", res)
	}
	want := skillstate.PredictionMessage(false, 0.50, true)
	if sr.Output != want {
		t.Fatalf("at boundary len==6, sr.Output = %q, want seam compaction prediction %q", sr.Output, want)
	}
}
