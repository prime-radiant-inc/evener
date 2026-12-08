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

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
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
							Content:    "FULL_PREVIEW_BODY",
							PostFold:   "COMPACT_DIGEST_BODY",
						},
					},
				},
			},
		},
	}

	beforeMsgs := expandHistory(turns, replayScope{})
	if got := llm.UncachedTailCount(beforeMsgs); got != 1 {
		t.Fatalf("unconsumed UncachedTailCount = %d, want 1", got)
	}
	if got := beforeMsgs[len(beforeMsgs)-1].Content[0].ToolResult.Content; got != "FULL_PREVIEW_BODY" {
		t.Fatalf("unconsumed replay content = %v, want FULL_PREVIEW_BODY", got)
	}

	consumedTurns := append(append([]schema.Turn(nil), turns...), schema.Turn{
		Kind:          schema.TurnAssistant,
		AcceptedReply: true,
		Message:       llm.Assistant("inspected"),
	})
	afterMsgs := expandHistory(consumedTurns, replayScope{})
	if got := llm.UncachedTailCount(afterMsgs); got != 0 {
		t.Fatalf("consumed UncachedTailCount = %d, want 0", got)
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
	pausedMsgs := expandHistory(pausedTurns, replayScope{})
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
