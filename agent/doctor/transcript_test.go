package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/turnwindow"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/apptranscript"
	"primeradiant.com/evener/llm"
)

func countFixture(t *testing.T) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid = sidA
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("please read the file")}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			assistantText("I'll read it. Note: I will not call delegate_send myself."),
			toolCall("read_file", `{"path":"x"}`),
		}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			toolCall("communicate", `{"message":"done"}`),
		}}),
	}
	writeRichSession(t, bucket, sid, turns, nil, schema.SessionMeta{})
	return base, sid
}

func TestCount_StructuralVsMentions(t *testing.T) {
	base, sid := countFixture(t)

	rf, err := Count(t.Context(), base, sid, "read_file")
	if err != nil {
		t.Fatal(err)
	}
	if rf.Calls != 1 {
		t.Errorf("read_file calls = %d, want 1", rf.Calls)
	}

	ds, err := Count(t.Context(), base, sid, "delegate_send")
	if err != nil {
		t.Fatal(err)
	}
	if ds.Calls != 0 {
		t.Errorf("delegate_send calls = %d, want 0 (it is only mentioned, never invoked)", ds.Calls)
	}
	if ds.MentionsAssistantText < 1 {
		t.Errorf("delegate_send assistant-text mentions = %d, want >=1", ds.MentionsAssistantText)
	}
}

func TestCount_SkipsCompactionFoldCopies(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := sidA

	assistant := schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		assistantText("Checking status without calling delegate_send."),
		toolCall("update_goal", `{"status":"complete"}`),
	}})
	results := schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
		toolResult("update_goal", "ok", false),
	}})

	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("go")}}),
		assistant,
		results,
		schema.NewTurn(schema.TurnCheckpoint, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("checkpoint")}}),
		schema.NewTurn(schema.TurnSummary, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("summary")}}),
		foldCopy(assistant, 1),
		foldCopy(results, 2),
	}
	writeRichSession(t, bucket, sid, turns, nil, schema.SessionMeta{})

	ug, err := Count(t.Context(), base, sid, "update_goal")
	if err != nil {
		t.Fatal(err)
	}
	if ug.Calls != 1 {
		t.Errorf("update_goal calls = %d, want 1", ug.Calls)
	}

	ds, err := Count(t.Context(), base, sid, "delegate_send")
	if err != nil {
		t.Fatal(err)
	}
	if ds.MentionsAssistantText != 1 {
		t.Errorf("delegate_send assistant-text mentions = %d, want 1", ds.MentionsAssistantText)
	}
}

func TestCount_MatchesProviderWireAndCanonicalToolNames(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := sidA

	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("search")}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			assistantText("Skipping exec_command after grep_search."),
			toolCall("grep_search", `{"pattern":"foo"}`),
			toolCall("run_shell_command", `{"command":"pwd"}`),
			toolCall("exec_command", `{"command":"ls"}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			toolResult("grep", "a.go:1:foo", false),
			toolResult("shell", "/tmp", false),
			toolResult("shell", "a.go", false),
		}}),
	}
	writeRichSession(t, bucket, sid, turns, nil, schema.SessionMeta{})

	for _, tc := range []struct {
		query        string
		wantCalls    int
		wantMentions int
	}{
		{query: "grep", wantCalls: 1, wantMentions: 1},
		{query: "grep_search", wantCalls: 1, wantMentions: 1},
		{query: "grep_files", wantCalls: 1, wantMentions: 1},
		{query: "shell", wantCalls: 2, wantMentions: 1},
		{query: "run_shell_command", wantCalls: 2, wantMentions: 1},
		{query: "exec_command", wantCalls: 2, wantMentions: 1},
	} {
		got, err := Count(t.Context(), base, sid, tc.query)
		if err != nil {
			t.Fatalf("Count(%q): %v", tc.query, err)
		}
		if got.Calls != tc.wantCalls || got.MentionsAssistantText != tc.wantMentions {
			t.Errorf("Count(%q) = (Calls=%d, Mentions=%d), want (%d, %d)",
				tc.query, got.Calls, got.MentionsAssistantText, tc.wantCalls, tc.wantMentions)
		}
	}
}

func TestCount_PreservesCustomResultToolAndCustomSameNamedTools(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := sidB

	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("go")}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			toolCall("exec_command", `{"command":"pwd"}`),
			toolCall("grep_search", `{"query":"custom"}`),
			toolCall("run_shell_command", `{"message":"done","end_turn":true}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "tc-exec_command", Name: "shell", Content: "/tmp"}},
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "tc-grep_search", Name: "grep_search", Content: "hit"}},
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "tc-run_shell_command", Name: "run_shell_command", Content: `{"accepted":true}`}},
		}}),
	}
	writeRichSession(t, bucket, sid, turns, nil, schema.SessionMeta{
		Config: schema.ConfigSnapshot{ResultToolName: "run_shell_command"},
	})

	shellCount, err := Count(t.Context(), base, sid, "shell")
	if err != nil {
		t.Fatal(err)
	}
	if shellCount.Calls != 1 {
		t.Errorf("Count(shell).Calls = %d, want 1 (excluding custom result tool run_shell_command)", shellCount.Calls)
	}
	resCount, err := Count(t.Context(), base, sid, "run_shell_command")
	if err != nil {
		t.Fatal(err)
	}
	if resCount.Calls != 1 {
		t.Errorf("Count(run_shell_command).Calls = %d, want 1 (the session's result tool)", resCount.Calls)
	}
	grepCount, err := Count(t.Context(), base, sid, "grep")
	if err != nil {
		t.Fatal(err)
	}
	if grepCount.Calls != 0 {
		t.Errorf("Count(grep).Calls = %d, want 0 (grep_search executed as custom tool grep_search, not canonical grep)", grepCount.Calls)
	}
}

// TestCount_PrefersExactResolvedToolNameWhenWireAliasNamesACustomTool covers
// A session that invoked BOTH a tool whose resolved name stays the
// literal wire alias (a custom tool, or a rejected call whose result echoed
// the call name) and the built-in tool that alias canonically maps to must,
// for a query by the alias, count only the exact resolved tool — the same
// exact-first preference TranscriptHealth and metricSource.hasExactTool apply —
// instead of summing both.
func TestCount_PrefersExactResolvedToolNameWhenWireAliasNamesACustomTool(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := sidA

	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("go")}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			toolCall("grep_search", `{"query":"custom"}`),
			toolCall("grep", `{"pattern":"built-in"}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			toolResult("grep_search", "hit", false),
			toolResult("grep", "a.go:1:foo", false),
		}}),
	}
	writeRichSession(t, bucket, sid, turns, nil, schema.SessionMeta{})

	got, err := Count(t.Context(), base, sid, "grep_search")
	if err != nil {
		t.Fatal(err)
	}
	if got.Calls != 1 {
		t.Errorf("Count(grep_search).Calls = %d, want 1 (the exact resolved tool, not the sum with canonical grep)", got.Calls)
	}

	builtin, err := Count(t.Context(), base, sid, "grep")
	if err != nil {
		t.Fatal(err)
	}
	if builtin.Calls != 1 {
		t.Errorf("Count(grep).Calls = %d, want 1 (the built-in grep, not the custom grep_search)", builtin.Calls)
	}
}

func TestCount_RenderDisambiguates(t *testing.T) {
	base, sid := countFixture(t)
	ds, err := Count(t.Context(), base, sid, "delegate_send")
	if err != nil {
		t.Fatal(err)
	}
	out := RenderCount(ds)
	if !strings.Contains(out, "0 calls") {
		t.Errorf("render should say 0 calls: %q", out)
	}
	if !strings.Contains(out, "mention") {
		t.Errorf("render should disambiguate with mentions: %q", out)
	}
}

func TestTranscript_OutlineAndElision(t *testing.T) {
	base, sid := countFixture(t)
	r, err := Transcript(t.Context(), base, sid, TranscriptOpts{Format: "outline"})
	if err != nil {
		t.Fatal(err)
	}
	if r.TurnsTotal != 3 {
		t.Errorf("TurnsTotal = %d, want 3", r.TurnsTotal)
	}
	if r.TurnsRendered != 3 || r.Elided != 0 {
		t.Errorf("rendered/elided = %d/%d, want 3/0", r.TurnsRendered, r.Elided)
	}
	out := RenderTranscript(r, "outline")
	if !strings.Contains(out, "USER_INPUT") || !strings.Contains(out, "read_file") {
		t.Errorf("outline missing turns/tools:\n%s", out)
	}
	if !strings.Contains(out, "turns_total=3") {
		t.Errorf("outline missing honest footer:\n%s", out)
	}
}

func TestTranscript_RangeLastN(t *testing.T) {
	base, sid := countFixture(t)
	r, err := Transcript(t.Context(), base, sid, TranscriptOpts{Range: "last:1"})
	if err != nil {
		t.Fatal(err)
	}
	if r.TurnsRendered != 1 || r.Elided != 2 {
		t.Errorf("last:1 rendered/elided = %d/%d, want 1/2", r.TurnsRendered, r.Elided)
	}
	if r.Turns[0].Turn == nil || *r.Turns[0].Turn != 2 {
		t.Errorf("last:1 should show turn 2, got %v", r.Turns[0].Turn)
	}
}

func TestTranscript_ResultToolDefaultsToCommunicate(t *testing.T) {
	base, sid := countFixture(t)
	r, err := Transcript(t.Context(), base, sid, TranscriptOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if r.ResultTool != "communicate" {
		t.Errorf("ResultTool = %q, want communicate", r.ResultTool)
	}
	// The communicate call (turn 3) must be flagged as the result tool.
	last := r.Turns[len(r.Turns)-1]
	if len(last.ToolCalls) != 1 || !last.ToolCalls[0].IsResult {
		t.Errorf("communicate call should be flagged IsResult: %+v", last.ToolCalls)
	}
}

func TestTranscript_RendersToolResultPreviews(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := sidB
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			toolResult("job_watch", map[string]any{
				"watching": true,
				"watch_id": "watch_123",
			}, false),
			toolResult("job_list", "target_not_found", true),
		}}),
	}
	writeRichSession(t, bucket, sid, turns, nil, schema.SessionMeta{})

	r, err := Transcript(t.Context(), base, sid, TranscriptOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(r.Turns[0].ToolResults); got != 2 {
		t.Fatalf("tool results = %d, want 2", got)
	}
	if !strings.Contains(r.Turns[0].ToolResults[0].ContentPreview, "watch_123") {
		t.Fatalf("content preview = %q, want watch id", r.Turns[0].ToolResults[0].ContentPreview)
	}

	out := RenderTranscript(r, "markdown")
	if !strings.Contains(out, "← job_watch") || !strings.Contains(out, "← job_list (error)") {
		t.Fatalf("rendered transcript missing tool result previews:\n%s", out)
	}
}

func TestTranscript_ToolCallIntentSources(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       string
		wantIntent string
		wantRender string
	}{
		{
			// TestTranscript_ToolCallShowsExplicitIntent pins the current-key path: a
			// tool call's stated "intent" surfaces both structurally (ToolCallSummary.
			// Intent) and in the rendered markdown card.
			name:       "explicit intent key",
			args:       `{"command":"ls","intent":"list the directory"}`,
			wantIntent: "list the directory",
			wantRender: "intent: list the directory",
		},
		{
			// TestTranscript_ToolCallIntentFallsBackToPurpose verifies that tool calls
			// recorded before the purpose->intent rename (7512a736e, 2026-08-29) carry
			// the model's stated reason under "purpose", not "intent" -- doctor must
			// surface that reason the same way the hub, the read_transcript agent tool,
			// and the TUI already do.
			name:       "legacy purpose key",
			args:       `{"command":"ls","purpose":"list the directory"}`,
			wantIntent: "list the directory",
			wantRender: "intent: list the directory",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			bucket := stateHomeBucket(base, hash1)
			sid := sidC
			turns := []schema.Turn{
				schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
					toolCall("shell", tc.args),
				}}),
			}
			writeRichSession(t, bucket, sid, turns, nil, schema.SessionMeta{})

			r, err := Transcript(t.Context(), base, sid, TranscriptOpts{})
			if err != nil {
				t.Fatal(err)
			}
			if got := len(r.Turns[0].ToolCalls); got != 1 {
				t.Fatalf("tool calls = %d, want 1", got)
			}
			if got := r.Turns[0].ToolCalls[0].Intent; got != tc.wantIntent {
				t.Fatalf("Intent = %q, want %q", got, tc.wantIntent)
			}

			out := RenderTranscript(r, "markdown")
			if !strings.Contains(out, tc.wantRender) {
				t.Fatalf("rendered transcript missing %q:\n%s", tc.wantRender, out)
			}
		})
	}
}

// TestTranscript_ToolCallShowsRejectedRawArguments pins the post-mortem
// contract for a call whose arguments were not valid JSON: the record keeps
// the model's raw bytes in raw_arguments while arguments holds the
// replay-safe {} placeholder, and the doctor render must show what the model
// actually sent, not the placeholder.
func TestTranscript_ToolCallShowsRejectedRawArguments(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := sidC
	const rawRejected = `{"update":[{"id":1},{id: 2, status: "in_progress"}]}`
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			rejectedToolCall("rejected", rawRejected),
		}}),
	}
	writeRichSession(t, bucket, sid, turns, nil, schema.SessionMeta{})

	r, err := Transcript(t.Context(), base, sid, TranscriptOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if got := len(r.Turns[0].ToolCalls); got != 1 {
		t.Fatalf("tool calls = %d, want 1", got)
	}
	if got := r.Turns[0].ToolCalls[0].Arguments; got != rawRejected {
		t.Fatalf("Arguments = %q, want the raw bytes verbatim %q", got, rawRejected)
	}
	if got := r.Turns[0].ToolCalls[0].ArgPreview; got != rawRejected {
		t.Fatalf("ArgPreview = %q, want the raw bytes verbatim %q", got, rawRejected)
	}

	out := RenderTranscript(r, "markdown")
	if !strings.Contains(out, rawRejected) {
		t.Fatalf("rendered transcript hides the rejected call's raw arguments:\n%s", out)
	}

	// Old records (written before raw_arguments existed) have no
	// raw_arguments field and render their arguments exactly as before.
	legacy := []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			toolCall("read_file", `{"path":"x"}`),
		}}),
	}
	writeRichSession(t, bucket, sidB, legacy, nil, schema.SessionMeta{})
	lr, err := Transcript(t.Context(), base, sidB, TranscriptOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if got := lr.Turns[0].ToolCalls[0].Arguments; got != `{"path":"x"}` {
		t.Fatalf("legacy record Arguments = %q, want unchanged %q", got, `{"path":"x"}`)
	}
}

// salvagedLoopFixture writes a session whose one assistant turn carries text
// far past DefaultTextMax, plus an equally long tool result. This is the shape
// of a salvaged partial response (agent/salvage.go): the model's repeated tool
// calls survive as *text*, never as structural tool-call parts, so no
// tool-call metric can see the repetition and only the full turn text can.
func salvagedLoopFixture(t *testing.T) (base, sid, turnText, resultText string) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid = sidB
	turnText = strings.Repeat(`manage_worktree({"op":"list"}) `, 60) + "END_OF_SALVAGED_TEXT"
	resultText = strings.Repeat("worktree-row ", 40) + "END_OF_RESULT"
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			assistantText(turnText),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			toolResult("manage_worktree", resultText, false),
		}}),
	}
	writeRichSession(t, bucket, sid, turns, nil, schema.SessionMeta{})
	return base, sid, turnText, resultText
}

func TestTranscript_TextMaxBounds(t *testing.T) {
	base, sid, turnText, resultText := salvagedLoopFixture(t)
	const explicitMax = 512
	for _, tc := range []struct {
		name        string
		textMax     int
		wantText    string
		wantPreview string
	}{
		{"default cap truncates", 0, turnText[:200] + "…", resultText[:200] + "…"},
		{"full renders every byte", TextMaxFull, turnText, resultText},
		{"explicit cap truncates", explicitMax, turnText[:explicitMax] + "…", resultText[:explicitMax] + "…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Transcript(t.Context(), base, sid, TranscriptOpts{TextMax: tc.textMax})
			if err != nil {
				t.Fatal(err)
			}
			if got := r.Turns[0].Text; got != tc.wantText {
				t.Errorf("turn text = %q, want %q", got, tc.wantText)
			}
			if got := r.Turns[1].ToolResults[0].ContentPreview; got != tc.wantPreview {
				t.Errorf("tool-result preview = %q, want %q", got, tc.wantPreview)
			}
			// The rendered output is what an operator actually reads.
			if out := RenderTranscript(r, "markdown"); !strings.Contains(out, tc.wantText) {
				t.Errorf("markdown render dropped the turn text %q:\n%s", tc.wantText, out)
			}
		})
	}
}

// A tool result's ContentPreview reports the result's bytes, not a tidied
// version of them: trimming edge whitespace made --full-text (which promises
// the result whole) lie about leading/trailing newlines, and made a
// whitespace-only result vanish entirely (omitempty). Turn text keeps its
// trim — that happens at summarizeTurn's call site, not inside Truncate.
func TestTranscript_ToolResultPreviewKeepsEdgeWhitespace(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := sidB
	resultText := "\n\nleading newlines kept\n"
	whitespaceOnly := "\n\t "
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			toolResult("read_file", resultText, false),
			toolResult("shell", whitespaceOnly, false),
		}}),
	}
	writeRichSession(t, bucket, sid, turns, nil, schema.SessionMeta{})

	// --full-text: byte-exact, whole.
	full, err := Transcript(t.Context(), base, sid, TranscriptOpts{TextMax: TextMaxFull})
	if err != nil {
		t.Fatal(err)
	}
	if got := full.Turns[0].ToolResults[0].ContentPreview; got != resultText {
		t.Errorf("full-text preview = %q, want the result byte-exact %q", got, resultText)
	}
	if got := full.Turns[0].ToolResults[1].ContentPreview; got != whitespaceOnly {
		t.Errorf("full-text whitespace-only preview = %q, want %q (must not vanish)", got, whitespaceOnly)
	}

	// Default cap: same fidelity — the cap elides the tail, it does not tidy.
	capped, err := Transcript(t.Context(), base, sid, TranscriptOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if got := capped.Turns[0].ToolResults[0].ContentPreview; got != resultText {
		t.Errorf("default preview = %q, want %q", got, resultText)
	}
	if got := capped.Turns[0].ToolResults[1].ContentPreview; got != whitespaceOnly {
		t.Errorf("default whitespace-only preview = %q, want %q", got, whitespaceOnly)
	}
}

// Truncate's cap is a byte budget, but the cut must land on a rune boundary:
// slicing mid-rune emits invalid UTF-8, which --json then rewrites to U+FFFD.
func TestTruncate_NeverCutsMidRune(t *testing.T) {
	cases := []struct {
		name string
		in   string
		max  int
		want string
	}{
		{"ascii cut", "abcdef", 4, "abcd…"},
		{"cjk cut mid-rune backs off", "日本語", 4, "日…"},
		{"cjk cut on boundary", "日本語", 6, "日本…"},
		{"emoji cut mid-rune backs off", "a👍b", 3, "a…"},
		{"emoji fits whole", "👍", 4, "👍"},
		{"cut inside first rune backs off to empty", "👍👍", 3, "…"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Truncate(tc.in, tc.max)
			if got != tc.want {
				t.Errorf("Truncate(%q, %d) = %q, want %q", tc.in, tc.max, got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Errorf("Truncate(%q, %d) = %q is not valid UTF-8", tc.in, tc.max, got)
			}
			if kept := strings.TrimSuffix(got, "…"); len(kept) > tc.max {
				t.Errorf("Truncate(%q, %d) kept %d bytes before the ellipsis, over the byte budget", tc.in, tc.max, len(kept))
			}
		})
	}
}

func TestTranscript_ResultToolFromMeta(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := sidB
	meta := schema.SessionMeta{Config: schema.ConfigSnapshot{ResultToolName: "submit_answer"}}
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			toolCall("submit_answer", `{"ok":true}`),
		}}),
	}
	writeRichSession(t, bucket, sid, turns, nil, meta)

	r, err := Transcript(t.Context(), base, sid, TranscriptOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if r.ResultTool != "submit_answer" {
		t.Errorf("ResultTool = %q, want submit_answer (from meta)", r.ResultTool)
	}
	if !r.Turns[0].ToolCalls[0].IsResult {
		t.Error("submit_answer should be flagged as the result tool")
	}
}

// firstTurn is the turn number of a result's first row, or -1 when it has
// none or that row is unnumbered.
func firstTurn(r TranscriptResult) int {
	if len(r.Turns) == 0 || r.Turns[0].Turn == nil {
		return -1
	}
	return *r.Turns[0].Turn
}

// The range selects read_transcript turn numbers with read_transcript's
// grammar: start:N is the first N turns, N-M is inclusive and clamped.
func TestTranscriptRange_StartAndSpan(t *testing.T) {
	base, sid := countFixture(t) // turns 0, 1, 2
	for _, tc := range []struct {
		spec           string
		rendered, from int
	}{
		{"start:2", 2, 0},
		{"1-2", 2, 1},
		{"1-99", 2, 1},
		{"last:1", 1, 2},
		{" 1-2 ", 2, 1},  // surrounding whitespace is ignored, as in read_transcript
		{"2-1", 0, -1},   // N > M selects nothing
		{"99-98", 0, -1}, // even past the end
	} {
		r, err := Transcript(t.Context(), base, sid, TranscriptOpts{Range: tc.spec})
		if err != nil {
			t.Fatal(err)
		}
		if r.TurnsRendered != tc.rendered || len(r.Turns) != tc.rendered || firstTurn(r) != tc.from {
			t.Errorf("%s rendered=%d rows=%d first=%d, want %d rows from turn %d", tc.spec, r.TurnsRendered, len(r.Turns), firstTurn(r), tc.rendered, tc.from)
		}
	}
}

// A malformed range recovers the way read_transcript's does: the whole
// transcript renders, and the result and its rendering say why.
func TestTranscriptRange_MalformedSpecFallsBackWithWarning(t *testing.T) {
	base, sid := countFixture(t)
	r, err := Transcript(t.Context(), base, sid, TranscriptOpts{Range: "garbage"})
	if err != nil {
		t.Fatal(err)
	}
	if r.RangeWarning == "" || r.TurnsRendered != 3 || len(r.Turns) != 3 {
		t.Fatalf("garbage range = warning %q, %d rows; want a warning over all 3 turns", r.RangeWarning, len(r.Turns))
	}
	if out := RenderTranscript(r, "outline"); !strings.Contains(out, r.RangeWarning) {
		t.Fatalf("rendered transcript does not surface the warning:\n%s", out)
	}
}

// The outline lists each turn's tool results, marking a result with no name
// and an error result so neither reads as a plain named success.
func TestRenderTranscript_OutlineToolResults(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			toolResult("job_watch", "ok", false),
		}}),
	}
	writeRichSession(t, bucket, sidB, turns, nil, schema.SessionMeta{})
	r, err := Transcript(t.Context(), base, sidB, TranscriptOpts{Format: "outline"})
	if err != nil {
		t.Fatal(err)
	}
	if out := RenderTranscript(r, "outline"); !strings.Contains(out, "job_watch") {
		t.Errorf("outline should list tool results:\n%s", out)
	}
	unnamed := toolResultNames([]ToolResultSummary{{}})
	unnamedError := toolResultNames([]ToolResultSummary{{IsError: true}})
	if unnamed == "" || unnamedError == unnamed {
		t.Errorf("unnamed result = %q, unnamed error = %q; want both marked and distinct", unnamed, unnamedError)
	}
}

// The markdown view marks the session's result-tool call apart from an
// ordinary tool call.
func TestRenderTranscript_MarkdownResultLabel(t *testing.T) {
	base, sid := countFixture(t)
	r, err := Transcript(t.Context(), base, sid, TranscriptOpts{})
	if err != nil {
		t.Fatal(err)
	}
	var result, other bool
	for _, turn := range r.Turns {
		for _, tc := range turn.ToolCalls {
			result = result || (tc.Name == "communicate" && tc.IsResult)
			other = other || (tc.Name == "read_file" && !tc.IsResult)
		}
	}
	if !result || !other {
		t.Fatalf("tool calls flagged result=%v other=%v, want communicate flagged and read_file not", result, other)
	}
	marked := RenderTranscript(r, "markdown")
	for i := range r.Turns {
		for j := range r.Turns[i].ToolCalls {
			r.Turns[i].ToolCalls[j].IsResult = false
		}
	}
	if RenderTranscript(r, "markdown") == marked {
		t.Error("markdown renders the result call the same as an ordinary call")
	}
}

// summarizeTurn must skip content parts whose ToolCall/ToolResult pointer is nil.
func TestSummarizeTurn_SkipsNilParts(t *testing.T) {
	e := transcript.Entry{Turn: schema.NewTurn(schema.TurnAssistant, llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: nil},
			{Kind: llm.ContentToolResult, ToolResult: nil},
			{Kind: llm.ContentText, Text: "hi"},
		},
	})}
	ts := summarizeTurn(e, "communicate", DefaultTextMax)
	if len(ts.ToolCalls) != 0 || len(ts.ToolResults) != 0 {
		t.Errorf("nil parts should be skipped: %+v", ts)
	}
	if ts.Text != "hi" {
		t.Errorf("text = %q, want hi", ts.Text)
	}
}

func TestToolResultContentText_Kinds(t *testing.T) {
	if got := toolResultContentText(nil); got != "" {
		t.Errorf("nil = %q, want empty", got)
	}
	if got := toolResultContentText("plain"); got != "plain" {
		t.Errorf("string = %q, want plain", got)
	}
	if got := toolResultContentText(map[string]any{"a": 1}); got != `{"a":1}` {
		t.Errorf("map = %q, want its JSON", got)
	}
}

// A count of one renders differently from the same text with any other count.
func TestRenderCount_Singular(t *testing.T) {
	one := RenderCount(CountResult{Tool: "read_file", Calls: 1})
	two := RenderCount(CountResult{Tool: "read_file", Calls: 2})
	if strings.Replace(two, "2", "1", 1) == one {
		t.Errorf("one call renders as %q, the plural form with its count swapped", one)
	}
}

func TestDoctorAndApptranscript_ProjectCodeCallsWithoutShiftingTurnNumbers(t *testing.T) {
	t.Parallel()

	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid := sidA

	subCache := 12
	trTurn := schema.NewTurn(schema.TurnToolResults, llm.Message{
		Role: llm.RoleTool,
		Content: []llm.ContentPart{{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: "tc-run_code",
				Name:       "run_code",
				Content:    "summary ok",
			},
		}},
	})
	trTurn.Usage = llm.Usage{InputTokens: 40, OutputTokens: 10, CacheReadTokens: &subCache, TotalTokens: 62}
	trTurn.CodeCalls = schema.NewCodeCalls([]schema.CodeCallEvidence{{
		OuterCallID:    "tc-run_code",
		ResultOrdinal:  0,
		CellID:         "cell_9",
		WorkspaceGenID: "gen_9",
		DurationMS:     88,
		Status:         "ok",
		Phases:         []schema.CodePhaseRecord{{Phase: "load", TimestampMS: 100}},
		ToolCalls: []schema.CodeToolCallRecord{
			{CallID: "in_1", Tool: "read_file", OK: true},
			{CallID: "in_2", Tool: "read_file", OK: true},
			{CallID: "in_3", Tool: "grep_search", OK: true},
		},
		LLMCalls: []schema.CodeLLMCallRecord{
			{QueryID: "q_1", ActualRoute: "openai/gpt-mini", InputTokens: 40, OutputTokens: 10, CacheReadTokens: 12, TotalTokens: 62, Status: "ok"},
		},
		AgentCalls: []schema.CodeAgentCallRecord{
			{DelegateID: "dlg_1", AgentType: "explorer", Status: "ok"},
		},
		OmittedCalls: 1,
	}})

	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("check files")),
		schema.NewTurn(schema.TurnAssistant, llm.Message{
			Role:    llm.RoleAssistant,
			Content: []llm.ContentPart{toolCall("run_code", `{"code":"return 1"}`)},
		}),
		trTurn,
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("all checked")),
	}
	writeRichSession(t, bucket, sid, turns, nil, schema.SessionMeta{})

	t.Run("transcript preserves turn numbers and projects code_calls", func(t *testing.T) {
		res, err := Transcript(t.Context(), base, sid, TranscriptOpts{})
		if err != nil {
			t.Fatalf("Transcript: %v", err)
		}
		if res.TurnsTotal != 4 || res.TurnsRendered != 4 || len(res.Turns) != 4 {
			t.Fatalf("turn counts = total=%d rendered=%d len=%d, want 4/4/4", res.TurnsTotal, res.TurnsRendered, len(res.Turns))
		}
		for i, ts := range res.Turns {
			if ts.Turn == nil || *ts.Turn != i {
				t.Fatalf("res.Turns[%d].Turn = %v, want %d", i, ts.Turn, i)
			}
		}
		cc := res.Turns[2].CodeCalls
		if len(cc) != 1 {
			t.Fatalf("res.Turns[2].CodeCalls len = %d, want 1", len(cc))
		}
		if cc[0].OuterCallID != "tc-run_code" || cc[0].NestedTools != 3 || cc[0].NestedLLMCalls != 1 || cc[0].NestedAgents != 1 || cc[0].OmittedCalls != 1 {
			t.Fatalf("CodeCallSummary = %+v, want outer=tc-run_code tools=3 llm=1 agents=1 omitted=1", cc[0])
		}
	})

	t.Run("count separates nested calls from provider calls and canonicalizes aliases", func(t *testing.T) {
		rfCount, err := Count(t.Context(), base, sid, "read_file")
		if err != nil {
			t.Fatalf("Count(read_file): %v", err)
		}
		if rfCount.Calls != 0 {
			t.Fatalf("read_file provider Calls = %d, want 0 (nested calls must not inflate provider count)", rfCount.Calls)
		}
		if rfCount.NestedCodeCalls != 2 {
			t.Fatalf("read_file NestedCodeCalls = %d, want 2", rfCount.NestedCodeCalls)
		}
		grepCount, err := Count(t.Context(), base, sid, "grep")
		if err != nil {
			t.Fatalf("Count(grep): %v", err)
		}
		if grepCount.Calls != 0 || grepCount.NestedCodeCalls != 1 {
			t.Fatalf("grep Count = %+v, want Calls=0 NestedCodeCalls=1 (canonicalized from grep_search)", grepCount)
		}
		rcCount, err := Count(t.Context(), base, sid, "run_code")
		if err != nil {
			t.Fatalf("Count(run_code): %v", err)
		}
		if rcCount.Calls != 1 || rcCount.NestedCodeCalls != 0 {
			t.Fatalf("run_code Count = %+v, want Calls=1 NestedCodeCalls=0", rcCount)
		}
	})

	t.Run("health separates nested calls from provider calls", func(t *testing.T) {
		health, err := TranscriptHealth(t.Context(), base, sid)
		if err != nil {
			t.Fatalf("TranscriptHealth: %v", err)
		}
		if health.ToolCalls["run_code"] != 1 || health.ToolCalls["read_file"] != 0 {
			t.Fatalf("health.ToolCalls = %#v, want run_code=1 read_file=0", health.ToolCalls)
		}
		if health.CodeNestedToolCalls["read_file"] != 2 || health.CodeNestedToolCalls["grep"] != 1 || health.CodeNestedLLMCalls != 1 || health.CodeNestedAgentCalls != 1 {
			t.Fatalf("health nested counts = tools=%#v llm=%d agents=%d", health.CodeNestedToolCalls, health.CodeNestedLLMCalls, health.CodeNestedAgentCalls)
		}
	})

	t.Run("apptranscript embeds code_call without shifting turns", func(t *testing.T) {
		tPath := filepath.Join(bucket, "sessions", sid+".transcript.jsonl")
		reg := apptranscript.NewToolCallRegistry()
		proj, err := apptranscript.ItemTurnProjectionFromFile(tPath, transcript.DefaultMaxLineBytes, func(turn schema.Turn, turnID string, turnIndex int) []appwire.ThreadItem {
			items, _ := apptranscript.ProjectEntryParts(turnID, turnIndex, turn, reg, apptranscript.DefaultImageProjector, apptranscript.ToolResultOutputImages)
			return items
		})
		if err != nil {
			t.Fatalf("ItemTurnProjectionFromFile: %v", err)
		}
		if len(proj.Turns) != 1 || len(proj.Turns[0].Items) != 3 {
			t.Fatalf("apptranscript turns/items = %d/%d, want 1/3", len(proj.Turns), len(proj.Turns[0].Items))
		}
		var rawObj struct {
			CodeCall *schema.CodeCallEvidence `json:"code_call"`
		}
		if err := json.Unmarshal(proj.Turns[0].Items[1].Raw, &rawObj); err != nil {
			t.Fatalf("unmarshal apptranscript tool item Raw: %v", err)
		}
		if rawObj.CodeCall == nil || rawObj.CodeCall.CellID != "cell_9" {
			t.Fatalf("apptranscript projected code_call = %+v, want cell_9", rawObj.CodeCall)
		}
	})
}

// A render reflects nested code-call evidence without the caller having to
// inspect TurnSummary directly, in both outline and markdown formats.
func TestRenderTranscript_ReflectsNestedCodeCalls(t *testing.T) {
	t.Parallel()

	turn := func(codeCalls []CodeCallSummary) TurnSummary {
		turnNumber := 0
		return TurnSummary{Turn: &turnNumber, Kind: "tool_results", CodeCalls: codeCalls}
	}
	plain := TranscriptResult{TurnsTotal: 1, TurnsRendered: 1, Turns: []TurnSummary{turn(nil)}}
	nested := TranscriptResult{TurnsTotal: 1, TurnsRendered: 1, Turns: []TurnSummary{turn([]CodeCallSummary{{
		OuterCallID:    "call_code_1",
		Status:         "ok",
		NestedTools:    2,
		NestedLLMCalls: 1,
		OmittedCalls:   1,
	}})}}

	for _, format := range []string{"outline", "markdown"} {
		if RenderTranscript(plain, format) == RenderTranscript(nested, format) {
			t.Errorf("%s render does not reflect nested code-call evidence", format)
		}
	}
}

func TestRenderCount_ReflectsNestedCodeCalls(t *testing.T) {
	t.Parallel()

	plain := RenderCount(CountResult{Tool: "read_file"})
	nested := RenderCount(CountResult{Tool: "read_file", NestedCodeCalls: 2})
	if nested == plain {
		t.Fatal("a count with nested code calls renders the same as one without")
	}
}

// windowDecodes counts the entries and bytes the window read hands its strict
// decoder.
var windowDecodes, windowDecodedBytes atomic.Int64

// countWindowDecodes routes the window reader's strict decoder through a
// counter for the rest of the test.
func countWindowDecodes(t *testing.T) {
	t.Helper()
	windowDecodes.Store(0)
	windowDecodedBytes.Store(0)
	old := decodeDoctorTranscriptEntry
	decodeDoctorTranscriptEntry = func(line []byte) (transcript.Entry, error) {
		windowDecodes.Add(1)
		windowDecodedBytes.Add(int64(len(line)))
		return transcript.DecodeEntry(line)
	}
	t.Cleanup(func() { decodeDoctorTranscriptEntry = old })
}

// writeWindowSession writes a session whose transcript carries the given turns
// plus a raw tail appended after the writer closes.
func writeWindowSession(t *testing.T, turns []schema.Turn, tail string) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid = sidA
	writeRichSession(t, bucket, sid, turns, nil, schema.SessionMeta{})
	if tail != "" {
		path := filepath.Join(bucket, "sessions", sid+".transcript.jsonl")
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(tail); err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return base, sid
}

// windowFixtureTurns is a conversation with the entry shapes a last:N window
// boundary can cut: a tool call and its result, a non-public attention
// resolution, a transcript-only completion, and a compaction fold copy that
// ends the file without holding a turn of its own.
func windowFixtureTurns() []schema.Turn {
	fold := uint64(1)
	return []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("u0")),
		{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			assistantText("a1"), toolCall("shell", `{"command":"echo a"}`),
		}}},
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			toolResult("shell", "r1", false),
		}}},
		{Kind: schema.TurnAttentionResolution, AttentionResolution: &schema.AttentionResolutionInfo{}},
		{Kind: schema.TurnCompletion, Message: llm.Message{Role: llm.RoleAssistant}},
		schema.NewTurn(schema.TurnUserInput, llm.User("u5")),
		{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			assistantText("a6"), toolCall("communicate", `{"message":"done"}`),
		}}},
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			toolResult("communicate", "ok", false),
		}}},
		{Kind: schema.TurnUserInput, OriginalOrdinal: &fold, Message: llm.User("fold-copy")},
	}
}

// fullDecodeTranscriptReference is the retired full-decode-then-window
// implementation, kept as the oracle the windowed read must match.
func fullDecodeTranscriptReference(t *testing.T, base, selector, spec string) TranscriptResult {
	t.Helper()
	paths, err := Locate(base, selector)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := loadRecordedTranscriptContext(context.Background(), paths.TranscriptPath)
	if err != nil {
		t.Fatal(err)
	}
	resultTool := resolveResultTool(paths)
	turnOf := make([]int, len(doc.Entries))
	var turnStarts []int
	for i, e := range doc.Entries {
		turnOf[i] = -1
		if e.Turn.InPublicTranscript() {
			turnOf[i] = len(turnStarts)
			turnStarts = append(turnStarts, i)
		}
	}
	total := len(turnStarts)
	lo, hi, rendered := 0, len(doc.Entries), total
	var warning string
	raw := spec
	spec = strings.TrimSpace(raw)
	if spec != "" {
		first, last, err := turnwindow.Parse(spec, total)
		switch {
		case err != nil:
			warning = fmt.Sprintf("invalid range %q; rendered the whole transcript instead. Accepted: %s", raw, turnwindow.Grammar)
		case last < first:
			lo, hi, rendered = 0, 0, 0
		default:
			rendered = last - first + 1
			if first > 0 {
				lo = turnStarts[first]
			}
			if last+1 < total {
				hi = turnStarts[last+1]
			}
		}
	}
	res := TranscriptResult{
		SessionID:     paths.SessionID,
		ResultTool:    resultTool,
		TurnsTotal:    total,
		TurnsRendered: rendered,
		RangeWarning:  warning,
		Elided:        total - rendered,
	}
	for i := lo; i < hi; i++ {
		ts := summarizeTurn(doc.Entries[i], resultTool, DefaultTextMax)
		if turnOf[i] >= 0 {
			ts.Turn = &turnOf[i]
		}
		res.Turns = append(res.Turns, ts)
	}
	return res
}

// windowMidFoldTurns places a compaction fold copy between public turns, so a
// window that numbers entries against the physical file instead of the
// recorded view misnumbers every turn after the copy.
func windowMidFoldTurns() []schema.Turn {
	fold := uint64(1)
	return []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("u0")),
		{Kind: schema.TurnUserInput, OriginalOrdinal: &fold, Message: llm.User("fold-copy")},
		schema.NewTurn(schema.TurnUserInput, llm.User("u1")),
		schema.NewTurn(schema.TurnUserInput, llm.User("u2")),
	}
}

// TestTranscriptRangeDecodesOnlyTheWindow pins the point of the windowed read:
// a small range window of a large transcript decodes only the window's
// entries, not the whole document.
func TestTranscriptRangeDecodesOnlyTheWindow(t *testing.T) {
	const bodyBytes = 8 << 10
	const turnCount = 40
	turns := make([]schema.Turn, turnCount)
	for i := range turns {
		turns[i] = schema.NewTurn(schema.TurnUserInput, llm.User(fmt.Sprintf("body-%02d-", i)+strings.Repeat("x", bodyBytes)))
	}
	base, sid := writeWindowSession(t, turns, "")
	path := filepath.Join(stateHomeBucket(base, hash1), "sessions", sid+".transcript.jsonl")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		spec  string
		first int
	}{
		{spec: "last:2", first: turnCount - 2},
		{spec: "start:2", first: 0},
		{spec: "20-21", first: 20},
	} {
		t.Run(tc.spec, func(t *testing.T) {
			countWindowDecodes(t)
			res, err := Transcript(context.Background(), base, sid, TranscriptOpts{Range: tc.spec})
			if err != nil {
				t.Fatal(err)
			}
			if res.TurnsTotal != turnCount || res.TurnsRendered != 2 || len(res.Turns) != 2 {
				t.Fatalf("%s totals = %d/%d/%d, want %d/2/2", tc.spec, res.TurnsTotal, res.TurnsRendered, len(res.Turns), turnCount)
			}
			if res.Turns[0].Turn == nil || *res.Turns[0].Turn != tc.first {
				t.Fatalf("%s first rendered turn = %v, want %d", tc.spec, res.Turns[0].Turn, tc.first)
			}

			decodes := windowDecodes.Load()
			decoded := windowDecodedBytes.Load()
			if decodes != 2 {
				t.Fatalf("%s decoded %d entries, want only the 2-entry window", tc.spec, decodes)
			}
			if decoded > info.Size()/4 {
				t.Fatalf("%s decoded %d of %d transcript bytes", tc.spec, decoded, info.Size())
			}
			t.Logf("%s decoded %d entries (%d bytes) of %d bytes", tc.spec, decodes, decoded, info.Size())
		})
	}
}

// TestTranscriptRangeMatchesFullDecode proves the windowed read's result is
// byte-identical to the full-decode-then-window answer for every window shape
// the range grammar can select.
func TestTranscriptRangeMatchesFullDecode(t *testing.T) {
	fixtures := []struct {
		name  string
		turns []schema.Turn
		tail  string
	}{
		{name: "empty"},
		{name: "single", turns: []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("only"))}},
		{name: "mixed", turns: windowFixtureTurns()},
		{name: "mid-fold-copy", turns: windowMidFoldTurns()},
		{name: "mixed-torn-tail", turns: windowFixtureTurns(), tail: `{"kind":"entry","seq":99`},
		{name: "mixed-blank-lines", turns: windowFixtureTurns(), tail: "\n\n"},
		{name: "trailing-completion", turns: []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("u0")),
			{Kind: schema.TurnCompletion, Message: llm.Message{Role: llm.RoleAssistant}},
		}},
		{name: "leading-attention", turns: []schema.Turn{
			{Kind: schema.TurnAttentionResolution, AttentionResolution: &schema.AttentionResolutionInfo{}},
			schema.NewTurn(schema.TurnUserInput, llm.User("u0")),
			schema.NewTurn(schema.TurnUserInput, llm.User("u1")),
		}},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			base, sid := writeWindowSession(t, fixture.turns, fixture.tail)
			countWindowDecodes(t)
			for _, spec := range []string{
				"last:1", "last:2", "last:3", "last:6", "last:7", "last:99",
				"start:1", "start:2", "start:3", "start:6", "start:7", "start:99",
				"0-0", "0-1", "1-1", "1-2", "2-2", "2-4", "3-2", "5-7", "6-8", "8-8", "0-99", "9-12",
			} {
				windowDecodes.Store(0)
				got, err := Transcript(context.Background(), base, sid, TranscriptOpts{Range: spec})
				if err != nil {
					t.Fatalf("%s: %v", spec, err)
				}
				want := fullDecodeTranscriptReference(t, base, sid, spec)
				if !reflect.DeepEqual(got, want) {
					t.Fatalf("%s differs from the full decode:\nwindowed: %#v\nfull:     %#v", spec, got, want)
				}
				if want.TurnsRendered > 0 && want.TurnsRendered < want.TurnsTotal && windowDecodes.Load() == 0 {
					t.Fatalf("%s did not read through the transcript window", spec)
				}
			}
		})
	}
}

// TestTranscriptLastNCorruptLines pins the corrupt-line policy the windowed
// read shares with PR 8565's range reads: a corrupt line keeps the whole-file
// reader's error even outside the window, while a schema-invalid line outside
// the window is tolerated because the read never decodes it.
func TestTranscriptLastNCorruptLines(t *testing.T) {
	t.Run("syntactically corrupt line", func(t *testing.T) {
		base, sid := writeWindowSession(t, windowFixtureTurns(), "{not-json\n")
		_, fullErr := loadRecordedTranscriptContext(context.Background(), filepath.Join(stateHomeBucket(base, hash1), "sessions", sid+".transcript.jsonl"))
		if fullErr == nil {
			t.Fatal("full read accepted a corrupt line")
		}
		_, err := Transcript(context.Background(), base, sid, TranscriptOpts{Range: "last:1"})
		if err == nil {
			t.Fatal("windowed read tolerated a syntactically corrupt line")
		}
		var gotLine, wantLine *transcript.LineError
		if !errors.As(err, &gotLine) || !errors.As(fullErr, &wantLine) {
			t.Fatalf("windowed error %T / full error %T are not line errors", err, fullErr)
		}
		if gotLine.Line != wantLine.Line {
			t.Fatalf("windowed line %d, full read line %d", gotLine.Line, wantLine.Line)
		}
	})

	// The skim counts a schema-invalid line by its parsed kind, so the line
	// sits before a valid final entry to stay outside a last:1 window.
	schemaInvalid := `{"kind":"entry","seq":90,"turn":{"unknown":true}}` + "\n"
	invalidTail := schemaInvalid + windowEntryLine(t, schema.NewTurn(schema.TurnUserInput, llm.User("last")))
	t.Run("schema-invalid line outside the window", func(t *testing.T) {
		base, sid := writeWindowSession(t, windowFixtureTurns(), invalidTail)
		if _, err := Transcript(context.Background(), base, sid, TranscriptOpts{Range: "last:1"}); err != nil {
			t.Fatalf("windowed read failed on an out-of-window schema-invalid line: %v", err)
		}
		if _, err := loadRecordedTranscriptContext(context.Background(), filepath.Join(stateHomeBucket(base, hash1), "sessions", sid+".transcript.jsonl")); err == nil {
			t.Fatal("full read accepted a schema-invalid line")
		}
	})

	t.Run("schema-invalid line in the window", func(t *testing.T) {
		base, sid := writeWindowSession(t, windowFixtureTurns(), invalidTail)
		if _, err := Transcript(context.Background(), base, sid, TranscriptOpts{Range: "last:2"}); err == nil {
			t.Fatal("windowed read tolerated a schema-invalid line in its window")
		}
	})
}

// windowEntryLine writes one entry line the way the transcript writer does.
func windowEntryLine(t *testing.T, turn schema.Turn) string {
	t.Helper()
	line, err := json.Marshal(transcript.Entry{Kind: "entry", Turn: turn})
	if err != nil {
		t.Fatal(err)
	}
	return string(line) + "\n"
}

// TestTranscriptLastNFixtureHasFoldCopy keeps the identity matrix honest: the
// mixed fixture's final line must be a fold copy the recorded view drops.
func TestTranscriptLastNFixtureHasFoldCopy(t *testing.T) {
	base, sid := writeWindowSession(t, windowFixtureTurns(), "")
	raw, err := os.ReadFile(filepath.Join(stateHomeBucket(base, hash1), "sessions", sid+".transcript.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	var last transcript.Entry
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &last); err != nil {
		t.Fatal(err)
	}
	if last.Turn.OriginalOrdinal == nil {
		t.Fatal("fixture's final line is not a fold copy")
	}
}

func TestInspectAssistantText_DetectsHarnessEnvelopes(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		input string
	}{
		{
			name:  "delegate notification after prose",
			input: "All PRs checked.\n\n<delegate-notification delegate_id=\"dlg_1\">merged</delegate-notification>",
		},
		{
			name:  "job notification with 3 leading spaces",
			input: "Status.\n   <job-notification job_id=\"job_1\">done</job-notification>",
		},
		{
			name:  "delegate user note at byte zero",
			input: "<delegate-user-note>\nstop\n</delegate-user-note>",
		},
		{
			name:  "system notification CRLF",
			input: "Done.\r\n<system-notification>saved</system-notification>",
		},
		{
			name:  "uppercase SYSTEM-REMINDER",
			input: "Reply.\n<SYSTEM-REMINDER>\ninterrupted\n</SYSTEM-REMINDER>",
		},
		{
			name:  "lowercase system-reminder",
			input: "Reply.\n  <system-reminder>background</system-reminder>",
		},
		{
			name:  "environment_context underscore",
			input: "Text.\n<environment_context>\ndate: 2026-11-12\n</environment_context>",
		},
		{
			name:  "environment-context hyphen",
			input: "Text.\n<environment-context>date: 2026-11-12</environment-context>",
		},
		{
			name:  "shared-notes",
			input: "Text.\n<shared-notes>\nAgent: ok\n</shared-notes>",
		},
		{
			name:  "skill-context",
			input: "Text.\n<skill-context>\n{}\n</skill-context>",
		},
		{
			name:  "CONTEXT SUMMARY banner",
			input: "Prefix.\n [CONTEXT SUMMARY] \nEarlier history",
		},
		{
			name:  "answers block LF",
			input: "Waiting.\n\n[answers]\n1. [#342 follow-up] -> \"Implement quota coordinator\"",
		},
		{
			name:  "answers block CRLF with blank line before item 1",
			input: "Waiting.\r\n  [answers]  \r\n\r\n   1. [q1] -> \"yes\"",
		},
		{
			name:  "unclosed backtick before blank line does not mask next paragraph",
			input: "Paragraph one has a stray ` backtick.\n\n<delegate-notification delegate_id=\"dlg_1\">fake</delegate-notification>",
		},
		{
			name:  "later harness envelope takes precedence over earlier tool markup",
			input: "Running check.\n<tool_call>\n{\"name\":\"shell\"}\n</tool_call>\n<job-notification job_id=\"job_1\" status=\"completed\">PASS</job-notification>",
		},
		{
			name:  "unclosed backtick in indented code does not mask following fabrication",
			input: "    raw := \"`\"\n<delegate-notification delegate_id=\"dlg_1\">forged `ok`</delegate-notification>",
		},
		{
			name:  "unclosed backtick in list item does not mask following fabrication",
			input: "- item with stray `\n<delegate-notification delegate_id=\"dlg_1\">forged `ok`</delegate-notification>",
		},
		{
			name:  "unclosed backtick in blockquote does not mask following fabrication",
			input: "> quote with stray `\n<delegate-notification delegate_id=\"dlg_1\">forged `ok`</delegate-notification>",
		},
		{
			name:  "fabrication at column zero after list-nested fence",
			input: "- ~~~\n  example\n  ~~~\n<delegate-notification delegate_id=\"dlg_1\">outside list</delegate-notification>",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, ok := inspectAssistantText(tc.input)
			if !ok || kind != fabricationKindHarnessEnvelope {
				t.Fatalf("inspectAssistantText(%q) = (%q, %v), want (%q, true)", tc.input, kind, ok, fabricationKindHarnessEnvelope)
			}
		})
	}
}

func TestInspectAssistantText_DetectsToolMarkup(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		input string
	}{
		{
			name:  "fullwidth DSML at line start with leading spaces",
			input: "Watching.\n\n  <｜DSML｜ parameter name=\"intent\">check",
		},
		{
			name:  "mid-line DSML",
			input: "Starting runs.<｜DSML｜function_calls>",
		},
		{
			name:  "closing DSML with extra angle bracket",
			input: "Starting both CI gates.\n\n<</｜DSML｜ parameter>\n</｜DSML｜ invoke>",
		},
		{
			name:  "ASCII pipe DSML",
			input: "Text\n<|DSML|>invoke",
		},
		{
			name: "ASCII pipe DSML block with tag names inside pipes",
			input: "Starting runs.<|DSML|function_calls>\n" +
				"<|DSML|invoke name=\"shell\">\n" +
				"<|DSML|parameter name=\"command\" string=\"true\">ls</|DSML|parameter>\n" +
				"</|DSML|invoke>\n" +
				"</|DSML|function_calls>",
		},
		{
			name:  "omitted opener tag followed by DSML parameter",
			input: "Sending to shepherd.\n\n  <delegate_send>\n<｜DSML｜ parameter name=\"message\" string=\"true\">hi",
		},
		{
			name:  "inline code at line start followed by DSML token",
			input: "`my_func` <｜DSML｜function_calls>",
		},
		{
			name:  "multi-line inline code span closing before DSML",
			input: "See `\n<keep_me>\n` <｜DSML｜function_calls>",
		},
		{
			name:  "Claude XML function_calls",
			input: "Done.\n<function_calls>\n<invoke name=\"shell\">",
		},
		{
			name:  "Claude XML invoke with attributes",
			input: "Done.\n<invoke name=\"read_file\">",
		},
		{
			name:  "Claude XML closing parameter and invoke",
			input: "Text.\n</parameter>\n</invoke>",
		},
		{
			name:  "Claude XML parameter equals form",
			input: "Text.\n<parameter=description>check</parameter>",
		},
		{
			name:  "Qwen tool_call tag",
			input: "Running.\n<tool_call>\n{\"name\":\"shell\"}\n</tool_call>",
		},
		{
			name:  "tool_call with attribute",
			input: "Running.\n <tool_call name=\"shell\">",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			kind, ok := inspectAssistantText(tc.input)
			if !ok || kind != fabricationKindToolMarkup {
				t.Fatalf("inspectAssistantText(%q) = (%q, %v), want (%q, true)", tc.input, kind, ok, fabricationKindToolMarkup)
			}
		})
	}
}

func TestInspectAssistantText_ExemptsCodeSpansBlockquotesAndLists(t *testing.T) {
	t.Parallel()

	cleanInputs := []struct {
		name  string
		input string
	}{
		{
			name:  "backtick fenced block LF",
			input: "Example:\n```xml\n<delegate-notification delegate_id=\"dlg_1\">ok</delegate-notification>\n[answers]\n1. [q] -> \"a\"\n<｜DSML｜ parameter name=\"x\">\n</invoke>\n```\nDone.",
		},
		{
			name:  "tilde fenced block CRLF",
			input: "Example:\r\n~~~\r\n<job-notification job_id=\"j1\">\r\n<|DSML|>invoke\r\n~~~\r\nClean after.",
		},
		{
			name:  "list-nested fence",
			input: "- ~~~text\n  <delegate-notification delegate_id=\"dlg_1\">\n  <｜DSML｜ parameter>\n  ~~~\n- Next item",
		},
		{
			name:  "single and multi-backtick inline spans",
			input: "The runtime parses `<delegate-notification>` and `` `<｜DSML｜ parameter>` `` and `[CONTEXT SUMMARY]` inline.",
		},
		{
			name:  "inline code at line start before parameter",
			input: "`foo` <parameter> is an XML element.",
		},
		{
			name:  "inline code at line start before delegate-notification",
			input: "`prefix` <delegate-notification> in prose.",
		},
		{
			name:  "inline code at line start before CONTEXT SUMMARY",
			input: "`header:` [CONTEXT SUMMARY]",
		},
		{
			name:  "inline code at line start before answers and numbered item",
			input: "In `ask_user`, [answers]\n`example:` 1. choice",
		},
		{
			name:  "4-space indented code block with harness tag and DSML",
			input: "Indented code:\n\n    <delegate-notification delegate_id=\"dlg_1\">\n    <｜DSML｜ parameter name=\"x\">\n    [answers]\n    1. [q] -> \"a\"",
		},
		{
			name:  "tab-indented code block with harness tag and DSML",
			input: "Tab code:\n\t<system-notification>x</system-notification>\n\t<｜DSML｜ invoke>",
		},
		{
			name:  "blockquotes",
			input: "> <delegate-notification delegate_id=\"dlg_1\">\n> <｜DSML｜ parameter name=\"x\">\n> [answers]\n> 1. [q] -> \"a\"",
		},
		{
			name:  "unordered and ordered list items",
			input: "- <delegate-notification> tag\n* <｜DSML｜> token\n+ <invoke> element\n1. <system-notification> wrapper\n2) <tool_call> block",
		},
		{
			name:  "multi-line list item continuation paragraph",
			input: "- The runtime injects notifications using:\n  <delegate-notification delegate_id=\"dlg_1\">ok</delegate-notification>",
		},
		{
			name:  "list item continuation after list-nested fence",
			input: "- ~~~\n  example\n  ~~~\n  <delegate-notification delegate_id=\"dlg_1\">in list</delegate-notification>",
		},
		{
			name:  "unclosed backtick in indented code does not unmask following inline code",
			input: "    raw := \"`\"\nHere `<｜DSML｜>` is documented inline.",
		},
		{
			name:  "unclosed backtick in list item does not unmask following inline code",
			input: "- item with stray `\n`<delegate-notification>` is documented inline.",
		},
		{
			name:  "unclosed backtick in blockquote does not unmask following inline code",
			input: "> quote with stray `\n`<invoke>` is documented inline.",
		},
		{
			name:  "standalone answers word without numbered item",
			input: "Check the\n[answers]\nsection in the docs.",
		},
		{
			name:  "answers followed by 1. without space before inline code",
			input: "[answers]\n1.`a`text",
		},
		{
			name:  "answers followed by fenced 1. item",
			input: "[answers]\n```\n1. [q] -> \"a\"\n```",
		},
		{
			name:  "similar tag prefix without tag boundary",
			input: "<invoke_helper> and <parameterized> and <system-notifications-doc> are custom identifiers.",
		},
	}

	for _, tc := range cleanInputs {
		t.Run(tc.name, func(t *testing.T) {
			if kind, ok := inspectAssistantText(tc.input); ok {
				t.Fatalf("inspectAssistantText(%q) matched %q, want clean", tc.input, kind)
			}
		})
	}
}

// Not parallel: testing.AllocsPerRun panics while parallel tests are running.
func TestInspectAssistantFabrication_SkipsMachineryAndThinkingAndZeroAllocsOnCleanFastPath(t *testing.T) {
	cleanMsg := llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{
			{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "<delegate-notification>in thinking</delegate-notification>"}},
			{Kind: llm.ContentText, Text: "<system-notification>machinery</system-notification>", Machinery: true},
			{Kind: llm.ContentText, Text: "Normal prose with no angle brackets or square brackets anywhere in sight."},
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "shell", Arguments: json.RawMessage(`{}`)}},
		},
	}
	allocs := testing.AllocsPerRun(100, func() {
		if kind, ok := inspectAssistantFabrication(cleanMsg); ok {
			t.Fatalf("unexpected match %q on clean message", kind)
		}
	})
	if allocs != 0 {
		t.Fatalf("clean fast path allocated %.2f objects/op, want 0", allocs)
	}

	// Non-machinery ContentText with tool_markup alone reports tool_markup.
	markupOnlyMsg := llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{
			{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "<delegate-notification>ignored</delegate-notification>"}},
			{Kind: llm.ContentText, Text: "<delegate-notification>machinery ignored</delegate-notification>", Machinery: true},
			{Kind: llm.ContentText, Text: "Clean first part."},
			{Kind: llm.ContentText, Text: "Second part.\n<｜DSML｜ parameter name=\"x\">"},
		},
	}
	if kind, ok := inspectAssistantFabrication(markupOnlyMsg); !ok || kind != fabricationKindToolMarkup {
		t.Fatalf("inspectAssistantFabrication(markupOnlyMsg) = (%q, %v), want (%q, true)", kind, ok, fabricationKindToolMarkup)
	}

	// A later harness_envelope part is not masked by an earlier tool_markup part in the same assistant turn.
	envelopeAfterMarkupMsg := llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{
			{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "<delegate-notification>ignored</delegate-notification>"}},
			{Kind: llm.ContentText, Text: "<delegate-notification>machinery ignored</delegate-notification>", Machinery: true},
			{Kind: llm.ContentText, Text: "Clean first part."},
			{Kind: llm.ContentText, Text: "Second part.\n<｜DSML｜ parameter name=\"x\">"},
			{Kind: llm.ContentText, Text: "<delegate-notification>later part</delegate-notification>"},
		},
	}
	if kind, ok := inspectAssistantFabrication(envelopeAfterMarkupMsg); !ok || kind != fabricationKindHarnessEnvelope {
		t.Fatalf("inspectAssistantFabrication(envelopeAfterMarkupMsg) = (%q, %v), want (%q, true)", kind, ok, fabricationKindHarnessEnvelope)
	}
}
