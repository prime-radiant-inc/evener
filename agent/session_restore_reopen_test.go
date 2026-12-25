package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/transcriptindex"
	"primeradiant.com/evener/llm"
)

// A recovery rerun runs a crashed input again under its TurnID without
// recording its user input again, so only the transcript's reopen marker
// separates its rounds from the crashed attempt. A failed rerun without a
// pending ask rests idle both live and after restore.
func TestRestoreRerunAfterStopBlockRestsIdle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// The first attempt offers a visible reply; a Stop hook
	// sends the input on, and the process dies with the next round in flight.
	inSecondRound := make(chan struct{})
	var calls atomic.Int32
	first := newSessionScriptAdapter("openai")
	first.otherwise = func(ctx context.Context, req llm.Request) (llm.Response, error) {
		if len(req.Tools) == 0 {
			// The session namer, not the turn.
			return llm.Response{Message: llm.Assistant("a name")}, nil
		}
		if calls.Add(1) == 1 {
			return quietYieldResponse("blocked", `{"content":"which?"}`), nil
		}
		close(inSecondRound)
		<-ctx.Done()
		return llm.Response{}, ctx.Err()
	}
	c := llm.NewClient()
	c.Register(first)
	crashed, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	stop := hooks.NewRunner(nil, "")
	stop.Add(plugin.HookStop, plugin.RegisteredHook{Matcher: "*", Type: "command", Command: `printf '%s' '{"decision":"block","reason":"keep going"}'`, Timeout: 5})
	crashed.hookRunner = stop
	started, err := crashed.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-crashed",
		Input:            []appwire.InputItem{{Type: "text", Text: "merge it?"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	// TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { _, _, _ = crashed.ProcessClientMutationStart(ctx, nil) }()
	select {
	case <-inSecondRound:
	case <-ctx.Done():
		t.Fatal("the first attempt never reached its second round")
	}
	// The crash image: the state directory as the dying process left it.
	crashDir := filepath.Join(t.TempDir(), "crashed")
	if err := os.CopyFS(crashDir, os.DirFS(dir)); err != nil {
		t.Fatalf("copy the crash image: %v", err)
	}
	cancel()
	crashed.Close()

	// The restarted process reruns the input; the rerun fails before
	// accepting any communicate.
	failing := newSessionScriptAdapter("openai")
	failing.otherwise = func(context.Context, llm.Request) (llm.Response, error) {
		return llm.Response{}, errors.New("provider unavailable")
	}
	rerun := restoreReopenSession(t, crashDir, crashed.ID(), failing)
	// TRIPWIRE: the rerun fails at its first model call; only a genuine hang waits this long.
	runCtx, runCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer runCancel()
	if _, ran, _ := rerun.ProcessClientMutationStart(runCtx, nil); !ran {
		t.Fatal("the restored process did not rerun the crashed input")
	}
	if got := rerun.State(); got != SessionIdle {
		t.Fatalf("live state after the failed rerun = %q, want idle", got)
	}
	reopened := slices.ContainsFunc(transcriptTurnsOf(t, rerun), func(turn schema.Turn) bool {
		return turn.Kind == schema.TurnReopen && turn.TurnID == started.Turn.ID
	})
	if !reopened {
		t.Fatal("the rerun recorded no reopen marker for the crashed turn")
	}
	rerun.Close()

	again := restoreReopenSession(t, crashDir, crashed.ID(), newSessionScriptAdapter("openai"))
	if got := again.State(); got != SessionIdle {
		t.Fatalf("restored state = %q, want idle: the latest attempt accepted no communicate", got)
	}
}

// A call cut off with its process has no result in the transcript, and the
// rerun of its turn goes on to other rounds. The person and the model must
// keep the same account of it, then and after every later restart: the history
// clients read says interrupted, and every model request answers the call with
// a failure.
func TestACallCutOffByACrashStaysInterruptedAfterItsTurnRunsAgain(t *testing.T) {
	t.Parallel()
	const callID = "cut-off-call"
	dir := t.TempDir()
	toolRunning := make(chan struct{})
	releaseTool := make(chan struct{})
	first := newSessionScriptAdapter("openai")
	first.otherwise = func(_ context.Context, req llm.Request) (llm.Response, error) {
		if len(req.Tools) == 0 {
			// The session namer, not the turn.
			return llm.Response{Message: llm.Assistant("a name")}, nil
		}
		return agenttest.ToolCallResponse(llm.ToolCallData{ID: callID, Name: "hold", Arguments: []byte(`{}`), Type: "function"}), nil
	}
	c := llm.NewClient()
	c.Register(first)
	crashed, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	if err := crashed.reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{Name: "hold", Description: "holds its call open", Parameters: map[string]any{"type": "object", "properties": map[string]any{}}},
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			close(toolRunning)
			<-releaseTool
			return "too late", nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := crashed.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-cut-off",
		Input:            []appwire.InputItem{{Type: "text", Text: "run the tool"}},
	}); err != nil {
		t.Fatal(err)
	}
	// TRIPWIRE: scripted in-process adapter, no real I/O; only fires on a genuine hang.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { _, _, _ = crashed.ProcessClientMutationStart(ctx, nil) }()
	select {
	case <-toolRunning:
	case <-ctx.Done():
		t.Fatal("the tool never ran")
	}
	// The crash image: the state directory as the dying process left it.
	crashDir := filepath.Join(t.TempDir(), "crashed")
	if err := os.CopyFS(crashDir, os.DirFS(dir)); err != nil {
		t.Fatalf("copy the crash image: %v", err)
	}
	cancel()
	close(releaseTool)
	crashed.Close()

	for i, accept := range []string{"", "cm-after-a-later-restart"} {
		var requests [][]llm.Message
		answering := newSessionScriptAdapter("openai")
		answering.otherwise = func(_ context.Context, req llm.Request) (llm.Response, error) {
			if len(req.Tools) == 0 {
				return llm.Response{Message: llm.Assistant("a name")}, nil
			}
			requests = append(requests, slices.Clone(req.Messages))
			return agenttest.CommunicateResponse(true, "done"), nil
		}
		restored := restoreReopenSession(t, crashDir, crashed.ID(), answering)
		if accept != "" {
			if _, err := restored.AcceptClientMutationStart(appwire.TurnStartParams{
				ClientMutationID: accept,
				Input:            []appwire.InputItem{{Type: "text", Text: "go on"}},
			}); err != nil {
				t.Fatal(err)
			}
		}
		if _, ran, err := restored.ProcessClientMutationStart(context.Background(), nil); !ran || err != nil {
			t.Fatalf("restart %d ran = %v, %v, want its turn run", i+1, ran, err)
		}
		restored.Close()

		if len(requests) == 0 {
			t.Fatalf("restart %d made no model request", i+1)
		}
		for _, messages := range requests {
			answers := 0
			for _, message := range messages {
				for _, part := range message.Content {
					if part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
						answers++
						if !part.ToolResult.IsError {
							t.Errorf("restart %d told the model the cut-off call succeeded: %+v", i+1, part.ToolResult)
						}
					}
				}
			}
			if answers != 1 {
				t.Errorf("restart %d answered the cut-off call %d times in a model request, want once", i+1, answers)
			}
		}
		var statuses []string
		for _, item := range indexedItems(t, crashDir, crashed.ID()) {
			if item.CallID == callID {
				statuses = append(statuses, item.Status)
			}
		}
		if !slices.Equal(statuses, []string{appwire.TurnStatusInterrupted}) {
			t.Errorf("after restart %d clients read the cut-off call as %v, want one interrupted", i+1, statuses)
		}
	}
}

// A turn that runs again records the results its cut-off round misses, for
// every tool. Wherever the daemon dies while the turn runs again, the next one
// ends up in the same place: one result for each call, in the transcript and in
// every model request, and a call cut off once reads interrupted from then on.
func TestAReopenedTurnRecordsTheResultsItsCrashCutOff(t *testing.T) {
	const more, end = schema.CommunicateNextSendAndContinue, schema.CommunicateNextSendAndEndTurn
	shell := func(id string) llm.ToolCallData {
		return llm.ToolCallData{ID: id, Name: "shell", Arguments: []byte(`{"command":"true"}`), Type: "function"}
	}
	for name, tc := range map[string]struct {
		round     []llm.ToolCallData
		cut       func(schema.Turn) bool
		delivered map[string]bool
		unknown   []string
	}{
		"a command": {
			round: []llm.ToolCallData{shell("c1")}, cut: recordedKind(schema.TurnAssistant),
			unknown: []string{"c1"},
		},
		"an answer not yet delivered": {
			round: []llm.ToolCallData{sayCall("c1", "the answer", end)}, cut: recordedKind(schema.TurnAssistant),
			unknown: []string{"c1"},
		},
		"a command beside a delivered message": {
			round: []llm.ToolCallData{sayCall("c1", "working on it", more), shell("c2")}, cut: recordedMessage("c1"),
			delivered: map[string]bool{"c1": true}, unknown: []string{"c2"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, adapter := newExecutionSession(t)
			image := crashImageAt(t, s, tc.cut)
			adapter.script(toolRound(tc.round...))
			acceptStart(t, s, "cm-cut-off")
			if err := runAcceptedInput(s); err != nil {
				t.Fatal(err)
			}
			id := s.ID()
			s.Close()

			// finish restores a crash image and runs its turn to the end, over
			// one more round than the answer. It returns an image of the state
			// after each entry it recorded.
			finish := func(t *testing.T, image string, crashAgain bool) (images []string) {
				t.Helper()
				finishing := newSessionScriptAdapter("openai")
				finishing.otherwise = func(_ context.Context, req llm.Request) (llm.Response, error) {
					if len(req.Tools) == 0 {
						return llm.Response{Message: llm.Assistant("a name")}, nil
					}
					calls := requireOneAnswerPerCall(t, req.Messages)
					next := end
					if calls == len(tc.round) {
						next = more
					}
					return agenttest.ToolCallResponse(sayCall(fmt.Sprintf("c%d", calls+1), "a message", next)), nil
				}
				restored := restoreReopenSession(t, image, id, finishing)
				if crashAgain {
					dir := t.TempDir()
					restored.SetTranscriptRecordedFunc(func(transcript.Record) {
						images = append(images, filepath.Join(dir, fmt.Sprintf("after-%d", len(images)+1)))
						copyCrashImage(t, restored, images[len(images)-1])
					})
				}
				if err := runAcceptedInput(restored); err != nil {
					t.Fatal(err)
				}
				turns := transcriptTurnsOf(t, restored)
				restored.Close()

				requireToolOutcomes(t, turns, tc.delivered, tc.unknown)
				messages := make([]llm.Message, 0, len(turns))
				for _, turn := range turns {
					messages = append(messages, turn.Message)
				}
				requireOneAnswerPerCall(t, messages)
				if got := completionsOf(turns, firstInputTurn(t, turns)); !slices.Equal(got, []schema.TurnCompletionStatus{schema.TurnCompleted}) {
					t.Errorf("completions of the cut-off turn = %v, want one completed", got)
				}
				for _, item := range indexedItems(t, image, id) {
					if item.ToolName == "shell" && item.Status != appwire.TurnStatusInterrupted {
						t.Errorf("clients read the cut-off command as %q, want interrupted", item.Status)
					}
				}
				return images
			}
			images := finish(t, image, true)
			if len(images) == 0 {
				t.Fatal("the turn recorded nothing when it ran again")
			}
			for i, image := range images {
				t.Run(fmt.Sprintf("dies again after entry %d", i+1), func(t *testing.T) { finish(t, image, false) })
			}
		})
	}
}

// requireOneAnswerPerCall checks that messages hold exactly one result for each
// tool call in them, and returns the number of calls.
func requireOneAnswerPerCall(t *testing.T, messages []llm.Message) int {
	t.Helper()
	calls, answers := []string{}, map[string]int{}
	for _, message := range messages {
		for _, call := range assistantToolCalls(message) {
			calls = append(calls, call.ID)
		}
		for _, part := range message.Content {
			if part.ToolResult != nil {
				answers[part.ToolResult.ToolCallID]++
			}
		}
	}
	for _, id := range calls {
		if answers[id] != 1 {
			t.Errorf("call %s has %d results, want one", id, answers[id])
		}
	}
	return len(calls)
}

// indexedItems reads the newest items of a saved session through the
// transcript index, the way a history read does.
func indexedItems(t *testing.T, stateDir, id string) []appwire.ThreadItem {
	t.Helper()
	index, err := transcriptindex.Open(schema.SessionTranscriptPath(stateDir, id), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = index.Close() }()
	window, err := index.Latest(appwire.TranscriptItemPageLimit)
	if err != nil {
		t.Fatal(err)
	}
	items := make([]appwire.ThreadItem, 0, len(window.Candidates))
	for _, candidate := range window.Candidates {
		items = append(items, candidate.Item)
	}
	return items
}

func restoreReopenSession(t *testing.T, dir, id string, adapter *sessionScriptAdapter) *Session {
	t.Helper()
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	c := llm.NewClient()
	c.Register(adapter)
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, RestoreSessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &llm.RetryPolicy{MaxRetries: 0},
		LLMSleep:       func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	t.Cleanup(restored.Close)
	return restored
}
