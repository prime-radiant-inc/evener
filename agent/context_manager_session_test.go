package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

// These tests drive a real *Session and exercise the context manager through the
// session wiring (the manager itself is unit-tested in agent/internal/contextmgr).

func TestSession_ContextManager_Created(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return wrapCommunicateResponse(llm.Response{Message: llm.Assistant("ok")})
	}))

	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
	defer sess.Close()

	if sess.contextMgr == nil {
		t.Fatal("expected contextMgr to be created")
	}
}

func TestSession_ContextManager_CompactsWhenNeeded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// The window is sized from this session fixture's standing request and the
	// first round reports that request as its usage, below the 90% checkpoint
	// trigger. The big read alone must lift pressure over the trigger; a
	// one-line read must not, so the tool result is what this test proves
	// drives the compaction.
	profile, standing, bigContent := contextWindowForRead(t, dir, "read the file")
	for _, tc := range []struct {
		name           string
		content        string
		wantCompaction bool
	}{
		{name: "read crosses the trigger", content: bigContent, wantCompaction: true},
		{name: "short read stays below", content: "one line\n", wantCompaction: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := llm.NewClient()
			readArgs, err := json.Marshal(map[string]any{"file_path": "big.txt", "limit": strings.Count(tc.content, "\n")})
			if err != nil {
				t.Fatalf("encode read_file arguments: %v", err)
			}

			// Create an adapter that returns a tool call first, then "ok".
			callCount := 0
			c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
				callCount++
				return llm.Response{
					Usage: llm.Usage{InputTokens: standing},
					Message: llm.Message{
						Role: llm.RoleAssistant,
						Content: []llm.ContentPart{
							{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
								ID:        "c1",
								Name:      "read_file",
								Arguments: readArgs,
							}},
						},
					},
				}
			}, func(req llm.Request) llm.Response {
				callCount++
				return agenttest.FinalResponse("done")
			}))

			env := execenv.NewLocalExecutionEnvironment(dir)
			if _, err := env.WriteFile("big.txt", tc.content); err != nil {
				t.Fatalf("WriteFile: %v", err)
			}

			sess := newSession(t, withClient(c), withProfile(profile), withEnv(env), withConfig(SessionConfig{}))

			// Collect events to verify compaction actually ran (not just that the adapter
			// was called twice). Without this, commenting out MaybeCompact still passes.
			eventsDone := captureSessionEvents(sess)

			// Verify the session is configured with the computed window.
			if sess.Profile().ContextWindowSize() != profile.ContextWindowSize() {
				t.Fatalf("expected context window %d, got %d", profile.ContextWindowSize(), sess.Profile().ContextWindowSize())
			}

			ctx := context.Background()
			_, err = sess.ProcessInput(ctx, "read the file", nil)
			if err != nil {
				t.Fatalf("ProcessInput: %v", err)
			}

			if callCount != 2 {
				t.Fatalf("expected 2 LLM calls, got %d", callCount)
			}

			sess.Close()
			evs := <-eventsDone

			foundCompaction := false
			for _, e := range evs {
				if e.Kind == events.EventContextCompaction {
					foundCompaction = true
				}
			}
			if foundCompaction != tc.wantCompaction {
				t.Fatalf("CONTEXT_COMPACTION emitted = %t, want %t: the read is what crosses the 90%% trigger", foundCompaction, tc.wantCompaction)
			}
		})
	}
}

func TestSession_ContextManager_EmitsEvents(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	profile, standing, bigContent := contextWindowForRead(t, dir, "read the file")
	c := llm.NewClient()
	readArgs, err := json.Marshal(map[string]any{"file_path": "big.txt", "limit": strings.Count(bigContent, "\n")})
	if err != nil {
		t.Fatalf("encode read_file arguments: %v", err)
	}

	// Return a tool call that produces big output, then "done".
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return llm.Response{
			Usage: llm.Usage{InputTokens: standing},
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
						ID:        "c1",
						Name:      "read_file",
						Arguments: readArgs,
					}},
				},
			},
		}
	}, func(req llm.Request) llm.Response {
		return agenttest.FinalResponse("done")
	}))

	env := execenv.NewLocalExecutionEnvironment(dir)
	if _, err := env.WriteFile("big.txt", bigContent); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	sess := newSession(t, withClient(c), withProfile(profile), withEnv(env), withConfig(SessionConfig{}))

	eventsDone := captureSessionEvents(sess)

	ctx := context.Background()
	_, err = sess.ProcessInput(ctx, "read the file", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	sess.Close()
	evs := <-eventsDone

	var compaction *events.ContextCompactionData
	for _, e := range evs {
		if e.Kind == events.EventContextCompaction {
			data, ok := e.Data.(events.ContextCompactionData)
			if !ok {
				t.Fatalf("compaction event data = %T, want events.ContextCompactionData", e.Data)
			}
			compaction = &data
		}
	}
	if compaction == nil {
		t.Fatal("expected CONTEXT_COMPACTION event when using small context window")
	}
	if compaction.Layer != "checkpoint" {
		t.Fatalf("compaction layer = %q, want checkpoint", compaction.Layer)
	}
	if compaction.EstTokensAfter > compaction.EstTokensBefore {
		t.Fatalf("compaction raised estimated tokens: before %d, after %d", compaction.EstTokensBefore, compaction.EstTokensAfter)
	}
}

// contextWindowForRead returns the fixture's profile, its measured standing
// request, and a big.txt body whose read_file result lifts pressure from that
// standing request to about 92% of the profile's window. The first round
// reports the standing request as usage, so the read is the only thing that can
// cross the 90% checkpoint trigger (without tripping the 95% summarize layer),
// while keeping headroom above llm.SafetyReserveTokens(window) so
// ApplyTokenBudget admits the post-read request regardless of prompt size.
// The body is capped under read_file's 48,000-byte limit so truncation does
// not shrink the tool result. Sizing from the measured request keeps it from
// moving with host-dependent prompt size (#6090).
func contextWindowForRead(t *testing.T, dir, input string) (profile *provider.Profile, standing int, bigContent string) {
	t.Helper()
	profile = NewOpenAIProfile("gpt-5.2")
	standing = standingRequestTokens(t, dir, profile, SessionConfig{testOnly: testConfig{skipGitSnapshot: true}}, input)
	if standing <= 0 {
		t.Fatalf("standingRequestTokens = %d, want a positive measurement", standing)
	}
	// Leave at least SafetyReserveTokens + 500 tokens in the remaining ~8%
	// headroom so ApplyTokenBudget admits round 2 even when leaner prompts
	// shrink standing below 10 * SafetyReserveTokens, and keep standing well
	// below 90% so a short read never triggers compaction.
	minHeadroom := llm.SafetyReserveTokens(standing) + 500
	minWindow := max(minHeadroom*100/8, standing*100/78)
	desiredToolTokens := max(1, minWindow*92/100-standing)
	lines := max(1, desiredToolTokens*4/20)
	if maxLines := 2_200; lines > maxLines {
		lines = maxLines
	}
	bigContent = strings.Repeat("line of content\n", lines)
	toolTokens := len(execenv.NumberLines(bigContent, nil, &lines)) / 4
	profile = withContextWindow(profile, (standing+toolTokens)*100/92)
	return profile, standing, bigContent
}

// TestBuildCompactionMeta_ExcludesTaskState is the agent-side half of the
// formerly-combined "checkpoint does not freeze stale task state" test: it pins
// buildCompactionMeta's contract that live task descriptions are NOT pulled into
// the CompactionMeta. The companion contextmgr test
// (TestCheckpoint_RendersOnlyFromMetaAndHistory) covers the rendering side.
func TestBuildCompactionMeta_ExcludesTaskState(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}), withStateDir(dir))
	defer sess.Close()

	store := sess.getOrCreateTaskStore()
	if _, err := store.Append([]task.TaskInput{{Description: "Frobnicate the gizmo"}}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if _, err := store.Update([]task.TaskUpdate{{ID: 1, Status: task.TaskInProgress}}); err != nil {
		t.Fatalf("Update in_progress: %v", err)
	}

	meta := sess.buildCompactionMeta()
	// SessionID should be exactly sess.id — task descriptions must not appear in it.
	if meta.SessionID != sess.id {
		t.Fatalf("expected SessionID %q, got %q", sess.id, meta.SessionID)
	}
}

// TestBuildCompactionMeta_SessionID verifies that buildCompactionMeta sets
// SessionID when the session has a stateDir, and leaves it empty otherwise.
func TestBuildCompactionMeta_SessionID(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	t.Run("with stateDir", func(t *testing.T) {
		dir := t.TempDir()
		sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}), withStateDir(dir))
		defer sess.Close()

		meta := sess.buildCompactionMeta()
		if meta.SessionID == "" {
			t.Fatal("expected SessionID to be set when stateDir is configured")
		}
		if meta.SessionID != sess.id {
			t.Fatalf("expected SessionID %q, got %q", sess.id, meta.SessionID)
		}
	})

	t.Run("without stateDir", func(t *testing.T) {
		dir := t.TempDir()
		sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))
		defer sess.Close()

		meta := sess.buildCompactionMeta()
		if meta.SessionID != "" {
			t.Fatalf("expected SessionID to be empty without stateDir, got %q", meta.SessionID)
		}
	})
}

// Compaction may point at the transcript, and trim a long partner message
// because the transcript keeps it in full, only when the transcript really is
// being written: a persistent session whose transcript could not be created
// keeps none.
func TestBuildCompactionMeta_KeptTranscriptFollowsTheWriter(t *testing.T) {
	t.Parallel()
	failed, _ := newFailClosedSession(t, func(point string) error {
		if point == "new_transcript" {
			return errors.New("disk full")
		}
		return nil
	})
	if meta := failed.buildCompactionMeta(); meta.TranscriptKept {
		t.Fatal("a session whose transcript could not be created reports a kept transcript")
	}
	kept, _ := newFailClosedSession(t, func(string) error { return nil })
	if meta := kept.buildCompactionMeta(); !meta.TranscriptKept {
		t.Fatal("a persistent session writing its transcript reports none kept")
	}
}

// The recorded input count is the provider's whole input, cached parts
// included, and never less than the full history the request stood for. A
// server-side web search inflates the provider's count, so it records nothing.
func TestS2Cov_RecordResponseUsage(t *testing.T) {
	t.Parallel()
	cacheRead, cacheWrite := 10, 5
	usage := llm.Usage{InputTokens: 100, CacheReadTokens: &cacheRead, CacheWriteTokens: &cacheWrite}
	for _, tc := range []struct {
		name    string
		content llm.ContentPart
		req     llm.Request
		want    int
	}{
		{name: "server web search", content: llm.ContentPart{Kind: llm.ContentWebSearch}},
		{name: "cached input", content: llm.ContentPart{Kind: llm.ContentText, Text: "done"}, want: 115},
		{name: "full history estimate is larger", content: llm.ContentPart{Kind: llm.ContentText, Text: "done"}, req: llm.Request{FullHistoryInputTokensEstimate: 9000}, want: 9000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			sess := newSession(t)
			sess.mu.Lock()
			sess.history = pricedTurns(3, 40)
			sess.mu.Unlock()
			prepareRoundRequest(t, sess)
			sess.recordResponseUsage(llm.Response{
				Usage:   usage,
				Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{tc.content}},
			}, tc.req, sess.currentProfile())
			if got := sess.contextMgr.LastInputTokens(); got != tc.want {
				t.Fatalf("recorded input tokens = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestS2Cov_PrepareModelRequest_RepairsOrphan seeds history with an assistant
// tool call that has no following tool result, then drives prepareModelRequestWithError
// and asserts the orphan is repaired (a synthetic tool-result turn is spliced in)
// and the recovery warning is emitted.
func TestS2Cov_PrepareModelRequest_RepairsOrphan(t *testing.T) {
	t.Parallel()
	sess := newSession(t)

	var mu sync.Mutex
	var warnings []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range sess.Events() {
			if ev.Kind == events.EventWarning {
				if w, ok := ev.Data.(events.WarningData); ok {
					mu.Lock()
					warnings = append(warnings, w.Message)
					mu.Unlock()
				}
			}
		}
	}()

	orphanAsst := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "running a tool"},
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "shell", Arguments: []byte(`{}`)}},
	}}
	sess.mu.Lock()
	sess.history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("do it")),
		schema.NewTurn(schema.TurnAssistant, orphanAsst),
		schema.NewTurn(schema.TurnUserInput, llm.User("actually never mind")),
	}
	sess.mu.Unlock()

	var rt events.RoundTimings
	if _, err := sess.prepareModelRequestWithError(context.Background(), 0, &rt); err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}

	sess.mu.Lock()
	var foundSynthetic bool
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnToolResults {
			for _, part := range turn.Message.Content {
				if part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID == "c1" {
					foundSynthetic = true
				}
			}
		}
	}
	sess.mu.Unlock()
	if !foundSynthetic {
		t.Fatal("no synthetic tool-result turn spliced in for orphaned call c1")
	}

	sess.Close()
	<-done
	mu.Lock()
	defer mu.Unlock()
	var sawRecovery bool
	for _, w := range warnings {
		if strings.Contains(w, "Recovered") && strings.Contains(w, "interrupted tool call") {
			sawRecovery = true
		}
	}
	if !sawRecovery {
		t.Fatalf("no recovery warning emitted; warnings = %v", warnings)
	}
}
