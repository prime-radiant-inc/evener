package agent

// Compaction folds away the turns that carried a deferred tool's full schema
// disclosure; until the model trips the reactive path again, prevalidation
// treats the tool as undisclosed. These tests pin the proactive repair: a
// fold that removes a deferred tool's call evidence must append that tool's
// full schema to resident history before the next call can fail.

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// newRedisclosureSession builds the standard deferred-tools harness session: a
// stepped cheap-model responder, real registry, temp state. The adapter is
// returned so a test can inspect the requests its steps served.
func newRedisclosureSession(t *testing.T, steps ...func(llm.Request) llm.Response) (*Session, *fakeAdapter) {
	t.Helper()
	dir := t.TempDir()
	initGitRepo(t, dir)
	c := llm.NewClient()
	adapter := newFakeAdapter("openai", steps...)
	c.Register(adapter)
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:      t.TempDir(),
		AgentsDocPath: filepath.Join(t.TempDir(), "no-personal-AGENTS.md"),
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess, adapter
}

// redisclosureTurns returns the session's resident history turns carrying a
// schema-disclosure notification naming the given tool.
func redisclosureTurns(sess *Session, name string) []schema.Turn {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	var out []schema.Turn
	for _, t := range sess.history {
		if t.Kind == schema.TurnSteering && t.SteeringKind == events.SteeringKindNotification && strings.Contains(t.Message.Text(), `"name":"`+name+`"`) {
			out = append(out, t)
		}
	}
	return out
}

// summarizeStep is the standard cheap-model fold responder.
func summarizeStep() func(llm.Request) llm.Response {
	return func(llm.Request) llm.Response {
		return agenttest.FinalResponse("summary of earlier turns")
	}
}

// runToolRecorded drives one call through result assembly so complete schema
// items are recorded on its tool-result turn exactly as in a live round: the
// assistant's call turn is recorded before dispatch, the way the lifecycle
// emits it, so the history a fold sees is shaped like production's.
func runToolRecorded(t *testing.T, sess *Session, call llm.ToolCallData) tool.ExecResult {
	t.Helper()
	ctx := tripwireCtx(t)
	assistant := schema.NewTurn(schema.TurnAssistant, agenttest.ToolCallResponse(call).Message)
	sess.recordTurn(assistant, assistant)
	sess.beginToolRound()
	results := []tool.ExecResult{sess.execTool(ctx, call, "")}
	if err := sess.persistToolResults(ctx, []llm.ToolCallData{call}, results); err != nil {
		t.Fatalf("persistToolResults(%s): %v", call.Name, err)
	}
	return results[0]
}

// TestCompactionProactivelyRedisclosesFoldedToolSchemas pins the proactive
// repair: after a fold removes the turns that carried a deferred tool's
// schema disclosure, the fold's own steering must re-queue that tool's full
// schema (with disclosure keys, so prevalidation sees it as disclosed) — the
// next call should not have to fail first.
func TestCompactionProactivelyRedisclosesFoldedToolSchemas(t *testing.T) {
	t.Parallel()
	sess, _ := newRedisclosureSession(t, summarizeStep())
	defer sess.Close()

	seedNumberedSessionHistory(t, sess, 12)

	// The model has used manage_worktree; its schema disclosure is recorded
	// on the tool-result turn, exactly as in a live round.
	used := llm.ToolCallData{ID: "mw-used-1", Name: "manage_worktree", Type: "function", Arguments: json.RawMessage(`{}`)}
	first := runToolRecorded(t, sess, used)
	if !first.IsError || !strings.Contains(first.Output, `"name":"manage_worktree"`) {
		t.Fatalf("test setup: first invalid manage_worktree missing schema disclosure: isErr=%v out=%q", first.IsError, first.Output)
	}

	// Push the disclosure-bearing turns out of the retained tail so the fold
	// drops them, then fold.
	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	// The fold must have appended the tool's full schema as a retained
	// machinery turn, with disclosure keys so prevalidation sees it as
	// disclosed.
	notices := redisclosureTurns(sess, "manage_worktree")
	if len(notices) == 0 {
		t.Fatalf("compaction folded away manage_worktree's recorded schema disclosure, so the next call would fail prevalidation; the fold must proactively re-append the full schema. History: %+v", sess.history)
	}
	if keys := notices[0].Message.Content[0].SchemaDisclosureKeys; keys == nil || len(*keys) == 0 {
		t.Fatalf("re-disclosure turn carries no SchemaDisclosureKeys, so it would not restore prevalidation visibility: %+v", notices[0])
	}
}

// TestCompactionRedisclosesDeferredToolDisclosedButNeverCalled pins the
// never-called case: a fold that removes the turn carrying a keyed schema
// disclosure must re-disclose that tool even though no call was recorded.
func TestCompactionRedisclosesDeferredToolDisclosedButNeverCalled(t *testing.T) {
	t.Parallel()
	sess, _ := newRedisclosureSession(t, summarizeStep())
	defer sess.Close()

	sess.appendDelegateStarterKitDisclosure("Inspect the worktree with manage_worktree.")
	if before := redisclosureTurns(sess, "manage_worktree"); len(before) == 0 {
		t.Fatalf("test setup: starter-kit disclosure omitted manage_worktree")
	}

	// Push the disclosure-bearing turn out of the retained tail so the fold
	// drops it.
	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	notices := redisclosureTurns(sess, "manage_worktree")
	if len(notices) == 0 {
		t.Fatalf("compaction folded away manage_worktree's keyed schema disclosure with no recorded call, so the next call would fail prevalidation")
	}
	if keys := notices[0].Message.Content[0].SchemaDisclosureKeys; keys == nil || len(*keys) == 0 {
		t.Fatalf("re-disclosure turn carries no SchemaDisclosureKeys, so it would not restore prevalidation visibility: %+v", notices[0])
	}
}

// TestCompactionRedisclosesDeferredToolSchemaAcrossSecondFold pins the
// second-fold case: the first re-disclosure is itself a keyed disclosure, so
// a later fold must renew it from that record rather than from the original
// call the first fold already removed.
func TestCompactionRedisclosesDeferredToolSchemaAcrossSecondFold(t *testing.T) {
	t.Parallel()
	sess, _ := newRedisclosureSession(t, summarizeStep(), func(llm.Request) llm.Response {
		return agenttest.FinalResponse("second summary of earlier turns")
	})
	defer sess.Close()

	seedNumberedSessionHistory(t, sess, 12)
	used := llm.ToolCallData{ID: "mw-second-fold", Name: "manage_worktree", Type: "function", Arguments: json.RawMessage(`{}`)}
	runToolRecorded(t, sess, used)
	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("first Compact: %v", err)
	}
	if notices := redisclosureTurns(sess, "manage_worktree"); len(notices) == 0 {
		t.Fatalf("first fold did not re-disclose manage_worktree")
	}

	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("second Compact: %v", err)
	}
	notices := redisclosureTurns(sess, "manage_worktree")
	if len(notices) == 0 {
		t.Fatalf("second fold folded away the keyed re-disclosure for manage_worktree, so the next call would fail prevalidation")
	}
	if keys := notices[0].Message.Content[0].SchemaDisclosureKeys; keys == nil || len(*keys) == 0 {
		t.Fatalf("re-disclosure turn carries no SchemaDisclosureKeys, so it would not restore prevalidation visibility: %+v", notices[0])
	}
}

// TestCompactionWithoutDeferredToolUseSteersNoSchemaNotices is the spam guard:
// a fold of a span with no deferred tool calls must not queue any schema
// disclosure.
func TestCompactionWithoutDeferredToolUseSteersNoSchemaNotices(t *testing.T) {
	t.Parallel()
	sess, _ := newRedisclosureSession(t, summarizeStep())
	defer sess.Close()

	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	sess.mu.Lock()
	var disclosureTurns []schema.Turn
	for _, t := range sess.history {
		if t.Kind == schema.TurnSteering && t.SteeringKind == events.SteeringKindNotification && strings.Contains(t.Message.Text(), deferredSchemaNoticeHeading) {
			disclosureTurns = append(disclosureTurns, t)
		}
	}
	sess.mu.Unlock()
	if len(disclosureTurns) > 0 {
		t.Fatalf("fold of a span with no deferred tool use still appended a schema disclosure: %+v", disclosureTurns)
	}
}

// TestFoldedSchemaRedisclosureRidesTheFirstPostFoldRequest pins the
// automatic-compaction window: a fold that runs inside request preparation
// must land the re-disclosure in the very request being prepared — the
// model's next call in this round is the one the schema must save. A queued
// notice would arrive one round late, after the failed call it exists to
// prevent.
func TestFoldedSchemaRedisclosureRidesTheFirstPostFoldRequest(t *testing.T) {
	t.Parallel()
	s := newScriptedSummaryCompactSession(t, "real-round-redisclosure-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}, withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: t.TempDir()}))

	used := llm.ToolCallData{ID: "mw-auto-1", Name: "manage_worktree", Type: "function", Arguments: json.RawMessage(`{}`)}
	runToolRecorded(t, s, used)
	forceRealRoundSummaryFold(t, s, 0.5, 0.85)

	var rt events.RoundTimings
	prepared, err := s.prepareModelRequestWithError(tripwireCtx(t), 1, &rt)
	req := prepared.request
	if err != nil {
		t.Fatalf("prepareModelRequestWithError (fold round): %v", err)
	}
	text := requestText(req)
	if !strings.Contains(text, "Compaction folded away") || !strings.Contains(text, `"name":"manage_worktree"`) {
		t.Fatalf("the first post-fold request omits the re-disclosed manage_worktree schema:\n%s", text)
	}
}

// TestFoldedSchemaRedisclosureDeliversInTheNextRequest pins the tail the
// history-level assertions trust: the fold's appended schema must actually
// reach the next model request, so the model sees the schema before its
// next call instead of re-learning it from a failed round trip.
func TestFoldedSchemaRedisclosureDeliversInTheNextRequest(t *testing.T) {
	t.Parallel()
	sess, adapter := newRedisclosureSession(t, summarizeStep(),
		func(llm.Request) llm.Response { return agenttest.FinalResponse("done") })
	defer sess.Close()

	seedNumberedSessionHistory(t, sess, 12)
	used := llm.ToolCallData{ID: "mw-used-2", Name: "manage_worktree", Type: "function", Arguments: json.RawMessage(`{}`)}
	runToolRecorded(t, sess, used)
	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.Compact(tripwireCtx(t)); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	before := len(adapter.Requests())
	if _, err := sess.ProcessInput(tripwireCtx(t), "continue", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	reqs := adapter.Requests()
	if len(reqs) <= before {
		t.Fatalf("the post-fold input drove %d new requests, want at least one", len(reqs)-before)
	}
	last := requestText(reqs[len(reqs)-1])
	if !strings.Contains(last, "Compaction folded away") || !strings.Contains(last, `"name":"manage_worktree"`) {
		t.Fatalf("post-fold request omits the re-disclosed manage_worktree schema:\n%s", last)
	}
}
