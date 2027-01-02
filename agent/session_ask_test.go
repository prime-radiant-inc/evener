package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// newAskTestSession builds a plain interactive root session for ask_user
// handler tests (no scripted LLM calls needed — these tests drive the
// registry directly).
func newAskTestSession(t *testing.T, cfg SessionConfig) *Session {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	cfg.testOnly = sharingHostProbe(cfg.testOnly)
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess
}

// restoreAskSession restores meta over its own workspace dir with the standard
// ask-test restore client, failing the test on a restore error and closing the
// restored session at cleanup.
func restoreAskSession(t *testing.T, meta schema.SessionMeta, dir string) *Session {
	t.Helper()
	restored, err := RestoreSessionFromMeta(newAskRestoreClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, dir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	t.Cleanup(restored.Close)
	return restored
}

// newAskStateSession builds the canonical ask-test session: a scripted openai
// adapter running steps, the fresh workspace dir doubled as StateDir, and the
// standard namer profile. The dir is returned for restore-based follow-ups.
func newAskStateSession(t *testing.T, steps ...func(req llm.Request) llm.Response) (*Session, string) {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", steps...))
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{StateDir: dir}))
	return sess, dir
}

// runAskRound drives the canonical ask-opening input on the tripwire context,
// failing the test if the round errors.
func runAskRound(t *testing.T, sess *Session) {
	t.Helper()
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
}

// driveAsk runs the canonical ask round and requires it to land as exactly
// one pending question, the shared opening move of the boundary tests.
func driveAsk(t *testing.T, sess *Session) {
	t.Helper()
	runAskRound(t, sess)
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("askPendingCount = %d, want 1 (test setup broken)", got)
	}
}

// hasToolDef reports whether name is present among defs.
func hasToolDef(defs []llm.ToolDefinition, name string) bool {
	for _, td := range defs {
		if td.Name == name {
			return true
		}
	}
	return false
}

// TestAskUser_VisibleInteractiveRoot is the control case: a default
// interactive root session advertises and registers ask_user (spec §7 opens
// with "available in every interactive root session").
func TestAskUser_VisibleInteractiveRoot(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})

	if !hasToolDef(sess.ToolDefinitions(), "ask_user") {
		t.Fatal("ask_user missing from an interactive root session's advertised tools")
	}
	if sess.reg.Get("ask_user") == nil {
		t.Fatal("ask_user not registered in an interactive root session")
	}
}

// TestAskUser_InvisibleNonInteractive covers spec §7 point 1 (registration
// gate) and point 3 (unregistered == unexecutable): a NonInteractive session
// never advertises ask_user, and a forced registry call hits the generic
// unknown-tool path (there is no handler to reach).
func TestAskUser_InvisibleNonInteractive(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{NonInteractive: true})

	if hasToolDef(sess.ToolDefinitions(), "ask_user") {
		t.Fatal("ask_user advertised in a NonInteractive session")
	}
	if sess.reg.Get("ask_user") != nil {
		t.Fatal("ask_user registered in a NonInteractive session")
	}

	res := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c1", agenttest.AskUserArgsValid()))
	if !res.IsError || !strings.Contains(res.Output, "unknown tool: ask_user") {
		t.Fatalf("ExecuteCall on unregistered ask_user = %+v, want an unknown-tool error", res)
	}
}

// TestAskUser_InvisibleForSubagent covers spec §7 point 1's spawn-carrier
// branch: a live spawn (cfg.spawn.parentSessionID set — the shape
// TestChildRegistryKeepsDelegateWithAllowance uses) never sees ask_user.
func TestAskUser_InvisibleForSubagent(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{}
	cfg.spawn.depth = 1
	cfg.spawn.parentSessionID = "parent-session"
	cfg.spawn.delegationAllowance = 1
	sess := newAskTestSession(t, cfg)

	if hasToolDef(sess.ToolDefinitions(), "ask_user") {
		t.Fatal("ask_user advertised in a subagent session")
	}
	if sess.reg.Get("ask_user") != nil {
		t.Fatal("ask_user registered in a subagent session")
	}
}

// TestAskUser_RestoredSubagentStaysInvisible covers spec §7 point 1's harder
// case: a bare `serve --resume <delegate-id>` restores with an EMPTY spawn
// carrier (spawn is json:"-", never persisted), so the gate must fall back to
// the persisted meta.IsSubagent flag or a resumed delegate would regain
// ask_user.
func TestAskUser_RestoredSubagentStaysInvisible(t *testing.T) {
	t.Parallel()
	// restoreBareResumeSubagent leaves the spawn carrier zero (the empty-carrier
	// case) and asserts that shape, so this test exercises the persisted-flag
	// fallback rather than a live spawn carrier.
	restored := restoreBareResumeSubagent(t, schema.SessionMeta{
		ID:         "restored-subagent",
		ProfileID:  "openai",
		Model:      "gpt-5.2",
		IsSubagent: true,
		Config:     (SessionConfig{}).toSnapshot(),
	}, RestoreSessionConfig{})

	if hasToolDef(restored.ToolDefinitions(), "ask_user") {
		t.Fatal("ask_user advertised in a restored bare-resume subagent session")
	}
	if restored.reg.Get("ask_user") != nil {
		t.Fatal("ask_user registered in a restored bare-resume subagent session")
	}
}

// TestAskUser_ExecGuardUnderConfigDrift exercises the exec-time guard itself
// (spec §7 point 4, defense in depth): register ask_user on an interactive
// root session, then deliberately drift its config to non-interactive AFTER
// registration (config is otherwise immutable post-init — this mutation
// exists only to simulate the drift the guard defends against) and confirm
// Exec still refuses rather than trusting the registration-time gate alone.
func TestAskUser_ExecGuardUnderConfigDrift(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})
	if sess.reg.Get("ask_user") == nil {
		t.Fatal("ask_user not registered on an interactive root session")
	}

	sess.cfg.NonInteractive = true // deliberate drift injection, see comment above

	res := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c1", agenttest.AskUserArgsValid()))
	if !res.IsError || res.Output != askUserUnavailableErr {
		t.Fatalf("Exec under config drift = %+v, want IsError=true Output=%q", res, askUserUnavailableErr)
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount = %d, want 0 (guarded call must post nothing)", got)
	}
}

// TestAskUser_ValidationDuplicateLabels covers spec §4.2's label-uniqueness
// rule, which the JSON schema cannot express: a violation returns the
// instructive error and posts nothing.
func TestAskUser_ValidationDuplicateLabels(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})

	res := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c1", agenttest.AskUserArgsDuplicateLabels()))
	if !res.IsError || !strings.Contains(res.Output, "ask_user: option labels must be unique within a question") {
		t.Fatalf("duplicate-label call = %+v, want the instructive uniqueness error", res)
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount = %d, want 0 (rejected call must post nothing)", got)
	}
}

// TestAskUser_ValidationTwoRecommended covers spec §4.2's at-most-one-
// recommended rule.
func TestAskUser_ValidationTwoRecommended(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})

	res := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c1", agenttest.AskUserArgsTwoRecommended()))
	if !res.IsError || !strings.Contains(res.Output, "ask_user: at most one option may be recommended") {
		t.Fatalf("two-recommended call = %+v, want the instructive recommended error", res)
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount = %d, want 0 (rejected call must post nothing)", got)
	}
}

// TestAskUser_ValidCallPostsAckAndPending covers the success path (spec
// §5.1): a valid call returns the ack verbatim and grows the pending set by
// one entry per question (not per call) — multiple questions in one call
// each count individually, matching §4.3's global cross-call numbering.
func TestAskUser_ValidCallPostsAckAndPending(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})

	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount before any call = %d, want 0", got)
	}

	res := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c1", agenttest.AskUserArgsValid()))
	if res.IsError {
		t.Fatalf("valid ask_user call errored: %s", res.Output)
	}
	if res.Output != askUserAckText {
		t.Fatalf("ack = %q, want %q", res.Output, askUserAckText)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("askPendingCount after 1 question = %d, want 1", got)
	}

	res2 := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c2", agenttest.AskUserArgsTwoQuestions()))
	if res2.IsError {
		t.Fatalf("second valid ask_user call errored: %s", res2.Output)
	}
	if got := sess.askPendingCount(); got != 3 {
		t.Fatalf("askPendingCount after a 2-question call = %d, want 3 (1 + 2)", got)
	}
}

func TestAskUser_LongHeaderIsAcceptedAndPreserved(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})
	args := agenttest.AskUserArgsValid()
	const wantHeader = "Progress flavor"
	args["questions"].([]any)[0].(map[string]any)["header"] = wantHeader

	res := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c1", args))
	if res.IsError {
		t.Fatalf("ask_user with long header errored: %s", res.Output)
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if got := sess.questions.Questions()[0].Header; got != wantHeader {
		t.Fatalf("pending header = %q, want %q", got, wantHeader)
	}
}

func TestAskUser_OmittedHeaderUsesEmptyInternalHeader(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})
	args := agenttest.AskUserArgsValid()
	delete(args["questions"].([]any)[0].(map[string]any), "header")

	res := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c1", args))
	if res.IsError {
		t.Fatalf("ask_user without header errored: %s", res.Output)
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if got := sess.questions.Questions()[0].Header; got != "" {
		t.Fatalf("pending header = %q, want empty internal header", got)
	}
}

// TestAskUser_ClearAskPendingResetsCount exercises the second unexported
// helper the brief names: clearAskPending empties the pending set built up
// by prior calls.
func TestAskUser_ClearAskPendingResetsCount(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})

	res := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c1", agenttest.AskUserArgsValid()))
	if res.IsError {
		t.Fatalf("valid ask_user call errored: %s", res.Output)
	}
	if got := sess.askPendingCount(); got == 0 {
		t.Fatal("askPendingCount = 0 after a valid call, want > 0 (test setup broken)")
	}

	sess.clearAskPending()
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount after clearAskPending = %d, want 0", got)
	}
}

// --- Task 4: the boundary rule (spec §5.1) ---
//
// These tests drive full ProcessInput round trips through a scripted adapter,
// modeled on TestCommunicate_ResultExitsLoop (session_communicate_test.go): a
// round that posts questions ends the turn in SessionAwaiting, communicate
// composes with an ask rather than colliding, and Stop hooks are bypassed at
// an ask-ending boundary.

// TestAskUser_BoundaryEndsTurnAwaiting covers the core boundary rule: a round
// whose only action is ask_user ends the turn — no further model round — with
// the session resting in SessionAwaiting, and the ack recorded in history.
func TestAskUser_BoundaryEndsTurnAwaiting(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(ask)
	}, func(req llm.Request) llm.Response {
		t.Fatalf("should not reach a second LLM call after an ask-ending boundary")
		return llm.Response{}
	})
	sess := newSession(t, withAdapter(f))

	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "which db should we use?", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state = %q, want %q", got, SessionAwaiting)
	}
	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests = %d, want 1 (turn must end at the ask boundary)", got)
	}
	res, ok := findToolResultInHistory(sess.history, "ask1")
	if !ok {
		t.Fatal("ack for the ask_user call not found in history")
	}
	if res.Content != askUserAckText {
		t.Fatalf("ack content = %q, want %q", res.Content, askUserAckText)
	}
}

// TestAskUser_MultipleAsksOneRound covers two separate ask_user calls sharing
// one round: one boundary, both acks recorded, pending grown by both.
func TestAskUser_MultipleAsksOneRound(t *testing.T) {
	t.Parallel()
	ask1 := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	ask2 := agenttest.AskUserCall("ask2", agenttest.AskUserArgsValid())
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(ask1, ask2)
	}, func(req llm.Request) llm.Response {
		t.Fatalf("should not reach a second LLM call after an ask-ending boundary")
		return llm.Response{}
	})
	sess := newSession(t, withAdapter(f))

	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "pick a db and a name", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state = %q, want %q", got, SessionAwaiting)
	}
	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests = %d, want 1 (one boundary for the whole round)", got)
	}
	if got := sess.askPendingCount(); got != 2 {
		t.Fatalf("askPendingCount = %d, want 2 (one question from each call)", got)
	}
	if _, ok := findToolResultInHistory(sess.history, "ask1"); !ok {
		t.Fatal("ack for ask1 not found in history")
	}
	if _, ok := findToolResultInHistory(sess.history, "ask2"); !ok {
		t.Fatal("ack for ask2 not found in history")
	}
}

// TestAskUser_StopHookCannotBlockAskBoundary covers spec §5.1/§5.5: a
// Blocked-returning Stop hook must not force another round at an ask
// boundary. The hook also touches a marker file so the test can confirm the
// hook was never even consulted (spec: "not consulted"), not merely ignored.
func TestAskUser_StopHookCannotBlockAskBoundary(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "stop-hook-ran")
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(ask)
	}, func(req llm.Request) llm.Response {
		t.Fatalf("should not reach a second LLM call: a Blocked Stop hook must not force another round at an ask boundary")
		return llm.Response{}
	})
	sess := newSession(t, withAdapter(f))
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookStop, plugin.RegisteredHook{
		Matcher: "*",
		Type:    "command",
		Command: "touch " + marker + "; printf '%s' '{\"decision\":\"block\",\"reason\":\"answer your own question first\"}'",
		Timeout: 5,
	})
	sess.hookRunner = runner

	ctx := tripwireCtx(t)
	_, err := sess.ProcessInput(ctx, "which db should we use?", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state = %q, want %q — a Blocked Stop hook must not prevent the ask boundary", got, SessionAwaiting)
	}
	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests = %d, want 1", got)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("Stop hook ran at an ask-ending boundary; spec §5.1 says it must not be consulted")
	}
}

// TestAskUser_InterruptedTurnEndsIdle covers spec §5.1's interrupt carve-out:
// canceling the ProcessInput context mid-round, after ask_user has already
// posted, ends the turn idle (existing interrupt semantics; the user is
// demonstrably present) and clears the pending set. A second tool call
// ("trigger_cancel"), scheduled right after ask_user in the same round,
// cancels the context from inside the round loop's own goroutine so the
// cancellation is deterministic rather than racing a background timer.
func TestAskUser_InterruptedTurnEndsIdle(t *testing.T) {
	t.Parallel()
	parentCtx, parentCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer parentCancel()
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()

	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	triggerCancel := llm.ToolCallData{ID: "cancel1", Name: "trigger_cancel", Arguments: json.RawMessage(`{}`), Type: "function"}
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(ask, triggerCancel)
	}, func(req llm.Request) llm.Response {
		t.Fatalf("should not reach a second LLM call: an interrupted turn must not continue")
		return llm.Response{}
	})
	sess := newSession(t, withAdapter(f))
	sess.registerTool("trigger_cancel", "cancels the test's ProcessInput context mid-round, after ask_user has already posted",
		map[string]any{"type": "object", "properties": map[string]any{}},
		func(context.Context, any) (any, error) {
			cancel()
			return "canceling", nil
		})

	_, err := sess.ProcessInput(ctx, "which db should we use?", nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ProcessInput err = %v, want context.Canceled (interrupt semantics)", err)
	}

	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after interrupt = %q, want %q", got, SessionIdle)
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount after interrupt = %d, want 0 (cleared on interrupt)", got)
	}
}

// TestAskUser_DeniedOrInvalidOnlyAskDoesNotEndTurn covers the invalid-input
// case: a round whose only ask_user call is rejected (duplicate labels) posts
// nothing, so it must not end the turn — the loop continues to round 2.
func TestAskUser_DeniedOrInvalidOnlyAskDoesNotEndTurn(t *testing.T) {
	t.Parallel()
	badAsk := agenttest.AskUserCall("ask1", agenttest.AskUserArgsDuplicateLabels())
	comm := communicateCall("c1", "Proceeding without the clarifying question.")
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(badAsk)
	}, func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(comm)
	})
	sess := newSession(t, withAdapter(f))

	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "hi", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if got := len(f.Requests()); got != 2 {
		t.Fatalf("requests = %d, want 2 (an invalid ask must not end the turn)", got)
	}
	if strings.TrimSpace(out) != "Proceeding without the clarifying question." {
		t.Fatalf("ProcessInput returned %q, want the round-2 communicate message", out)
	}
	// Round 2's communicate is a plain reply, so the session rests idle:
	// the invalid ask posted nothing (askPendingCount below is the
	// discriminator that proves that).
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state = %q, want %q", got, SessionIdle)
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount = %d, want 0 (the invalid call posts nothing)", got)
	}
}

// TestAskUser_PreToolUseDenyPostsNothing covers spec §5.5: a PreToolUse hook
// that denies ask_user records the deny result but posts no question, so the
// round does not end awaiting — the loop continues to round 2 as normal.
func TestAskUser_PreToolUseDenyPostsNothing(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	comm := communicateCall("c1", "Proceeding without the question.")
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(ask)
	}, func(req llm.Request) llm.Response {
		return agenttest.ToolCallResponse(comm)
	})
	sess := newSession(t, withAdapter(f))
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{
		// Matcher scoped to ask_user's Claude-visible name (toolname.EvenerToClaude)
		// so the deny does not also swallow round 2's communicate call.
		Matcher: "AskUserQuestion",
		Type:    "command",
		Command: `printf '%s' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"no interactive user right now"}}'`,
		Timeout: 5,
	})
	sess.hookRunner = runner

	ctx := tripwireCtx(t)
	out, err := sess.ProcessInput(ctx, "which db should we use?", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	res, ok := findToolResultInHistory(sess.history, "ask1")
	if !ok {
		t.Fatal("denied ask_user call result not found in history")
	}
	if !res.IsError || res.Content != "no interactive user right now" {
		t.Fatalf("denied result = %+v, want IsError=true Content=%q", res, "no interactive user right now")
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount = %d, want 0 (denied call must post nothing)", got)
	}
	if got := len(f.Requests()); got != 2 {
		t.Fatalf("requests = %d, want 2 (a denied ask must not end the turn early)", got)
	}
	if strings.TrimSpace(out) != "Proceeding without the question." {
		t.Fatalf("ProcessInput returned %q, want the round-2 communicate message", out)
	}
	// Round 2's communicate is a plain reply, so the session rests idle.
	// What this test actually guards — that a deny alone does not end the
	// turn early, at the ask boundary — is proven above by askPendingCount==0
	// and requests==2 (round 2 ran at all).
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state = %q, want %q (a deny alone must not end the turn AT THE ASK BOUNDARY; round 2's plain reply rests idle)", got, SessionIdle)
	}
}

// --- Task 5: awaiting holds — the entry gate + the drain-ladder gate (spec §5.3) ---
//
// These tests drive full ProcessInput/ProcessInputKind round trips through a
// scripted adapter, modeled on TestCommunicate_ResultExitsLoop and the Task 4
// boundary tests above. Round 4's bug (per the brief) was processOneInput
// flipping to SessionProcessing unconditionally before dispatch: a delegate or
// notification finishing while the user reads the question would silently turn
// the needs-you signal off. The entry gate and drain-ladder gate below sit
// strictly before that transition.

// TestAskUser_EntryGateRefusesNotificationWake covers spec §5.3's entry gate: an
// autonomous EntryNotification wake, while the session sits in SessionAwaiting,
// is refused at the ProcessInputKind boundary before any state transition —
// state is asserted SessionAwaiting both before and after (round 4's blocker
// was exactly this state getting clobbered), no model request is made, and the
// notification stays durably queued (not drained) until a real user reply
// resolves the ask, at which point it drains as its own follow-on turn.
func TestAskUser_EntryGateRefusesNotificationWake(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("thanks, going with Postgres") }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("notification ack") })
	sess := newSession(t, withAdapter(f))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state before entry-gate probe = %q, want %q", got, SessionAwaiting)
	}

	sess.enqueueJobNotification(delivery.WatchNotification("job_wake", "output_match: done"))

	out, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification)
	if err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification) while awaiting returned an error: %v", err)
	}
	if strings.TrimSpace(out) != "" {
		t.Fatalf("ProcessInputKind(EntryNotification) while awaiting returned %q, want empty (no-op)", out)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state after refused notification wake = %q, want %q (must not flip)", got, SessionAwaiting)
	}
	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests after refused notification wake = %d, want 1 (no model call)", got)
	}
	if got := sess.peekNotifications(); got != 1 {
		t.Fatalf("peekNotifications after refused wake = %d, want 1 (notification stays queued, not drained)", got)
	}

	if _, err := sess.ProcessInput(ctx, "let's go with Postgres", nil); err != nil {
		t.Fatalf("reply ProcessInput: %v", err)
	}
	// The drained notification turn runs last within this ProcessInput call
	// and is itself a plain completion ("notification ack"), so it rests
	// idle. What this test guards — the notification actually drained
	// instead of staying stuck — is proven by requests==3 and
	// peekNotifications==0 below, not by the raw rest state.
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after reply = %q, want %q (the drained notification turn's own plain completion rests idle)", got, SessionIdle)
	}
	if got := len(f.Requests()); got != 3 {
		t.Fatalf("requests after reply = %d, want 3 (reply turn + the drained notification turn)", got)
	}
	if got := sess.peekNotifications(); got != 0 {
		t.Fatalf("peekNotifications after drain = %d, want 0", got)
	}
}

func TestAskUser_ReplyDrainsRootDelegateAttentionRefusedAtEntryGate(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("thanks, going with Postgres") }, func(req llm.Request) llm.Response {
		t.Error("the reply turn already showed the model the attention; no notification turn should run (#4247)")
		return agenttest.FinalResponse("delegate completion ack")
	})
	sess := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
		withAdapter(f),
	)
	wakes := make(chan struct{}, 2)
	sess.SetNotifyFunc(func() { wakes <- struct{}{} })

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	const (
		firstAttentionID = "delegate:dlg_during_ask/delivery/1"
		firstContent     = `<delegate-notification delegate_id="dlg_during_ask">review complete</delegate-notification>`
	)
	if appended, err := sess.appendDelegateNotificationDurably(firstAttentionID, firstContent); err != nil || !appended {
		t.Fatalf("append root attention = appended:%t err:%v", appended, err)
	}
	if err := sess.armDelegateAttention(firstAttentionID); err != nil {
		t.Fatalf("arm root attention: %v", err)
	}
	select {
	case <-wakes:
	default:
		t.Fatal("root attention emitted no initial wake")
	}

	if _, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification) while awaiting: %v", err)
	}
	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests after refused wake = %d, want 1", got)
	}
	if !sess.hasPendingRootDelegateAttention() {
		t.Fatal("refused wake discarded pending root delegate attention")
	}

	if _, err := sess.ProcessInput(ctx, "let's go with Postgres", nil); err != nil {
		t.Fatalf("reply ProcessInput: %v", err)
	}
	requests := f.Requests()
	// #4247: the attention was armed before the reply turn and the reply
	// turn's request presented it, so that turn consumes it and no separate
	// notification turn runs.
	if got := len(requests); got != 2 {
		t.Fatalf("requests after reply = %d, want 2 (the reply turn presents the attention)", got)
	}
	if !requestContainsText(requests[1], firstContent) {
		t.Error("reply turn did not deliver the delegate notification to the model")
	}
	fold, err := attentionfold.Read(transcriptPath(stateDir, sess.ID()), sess.ID())
	if err != nil {
		t.Fatalf("read root attention fold: %v", err)
	}
	if got := fold.Resolutions[firstAttentionID]; got != attentionfold.Consumed {
		t.Errorf("root attention disposition = %q, want %q", got, attentionfold.Consumed)
	}
	if sess.hasPendingRootDelegateAttention() {
		t.Error("root delegate attention remains pending after the reply drain")
	}

	const (
		secondAttentionID = "delegate:dlg_after_reply/delivery/1"
		secondContent     = `<delegate-notification delegate_id="dlg_after_reply">second review complete</delegate-notification>`
	)
	if appended, err := sess.appendDelegateNotificationDurably(secondAttentionID, secondContent); err != nil || !appended {
		t.Fatalf("append later root attention = appended:%t err:%v", appended, err)
	}
	if err := sess.armDelegateAttention(secondAttentionID); err != nil {
		t.Fatalf("arm later root attention: %v", err)
	}
	select {
	case <-wakes:
	default:
		t.Error("later root attention emitted no fresh wake")
	}
}

// TestAskUser_BoundaryDrainHoldsNotifications covers spec §5.3's drain-ladder
// gate: a job notification arriving DURING the asking turn (not via a separate
// entry-gate probe, but genuinely enqueued mid-round by a tool call sharing the
// round with ask_user, deterministically — the same idiom
// TestAskUser_InterruptedTurnEndsIdle uses for its trigger_cancel tool) must not
// drive a notification turn at the ask boundary. It drains only after a real
// reply, at that reply turn's own drain tail.
func TestAskUser_BoundaryDrainHoldsNotifications(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	enqueueNotif := llm.ToolCallData{ID: "notif1", Name: "enqueue_test_notification", Arguments: json.RawMessage(`{}`), Type: "function"}
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask, enqueueNotif) }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("thanks, going with Postgres") }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("notification ack") })
	sess := newSession(t, withAdapter(f))
	sess.registerTool("enqueue_test_notification",
		"test-only: enqueues a job notification mid-round, simulating a job finishing while the model is asking a question",
		map[string]any{"type": "object", "properties": map[string]any{}},
		func(context.Context, any) (any, error) {
			sess.enqueueJobNotification(delivery.WatchNotification("job_during_ask", "output_match: done"))
			return "queued", nil
		})

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state = %q, want %q", got, SessionAwaiting)
	}
	if got := len(f.Requests()); got != 1 {
		t.Fatalf("requests = %d, want 1 (a notification arriving mid-ask must not drive a turn at the boundary)", got)
	}
	if got := sess.peekNotifications(); got != 1 {
		t.Fatalf("peekNotifications = %d, want 1 (held, not dropped)", got)
	}

	if _, err := sess.ProcessInput(ctx, "let's go with Postgres", nil); err != nil {
		t.Fatalf("reply ProcessInput: %v", err)
	}
	// The drained notification turn runs last within this ProcessInput call
	// and is itself a plain completion ("notification ack"), so it rests
	// idle. What this test guards — the notification held during the ask
	// actually drained afterward instead of being dropped — is proven by
	// requests==3 and peekNotifications==0 below, not by the raw rest state.
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after reply = %q, want %q (the drained notification turn's own plain completion rests idle)", got, SessionIdle)
	}
	if got := len(f.Requests()); got != 3 {
		t.Fatalf("requests after reply = %d, want 3 (reply turn + the drained notification turn)", got)
	}
	if got := sess.peekNotifications(); got != 0 {
		t.Fatalf("peekNotifications after drain = %d, want 0", got)
	}
}

// TestAskUser_QueuedInputDrainsAsReply covers spec §5.3's queued-input rung,
// which stays live by design: a message the user queues mid-round (via the
// same deterministic same-round-tool idiom as the notification test above)
// drains as the very next turn once the ask ends the round — it IS the reply,
// so the pending set clears (askPendingCount below). The drained reply's own
// plain completion then rests idle; the discriminator that the ASK resolved
// (rather than the reply never landing) is askPendingCount==0 and the ack
// present in history.
func TestAskUser_QueuedInputDrainsAsReply(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	enqueueFollowUpText := llm.ToolCallData{ID: "enqueue1", Name: "enqueue_test_queued_input", Arguments: json.RawMessage(`{}`), Type: "function"}
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask, enqueueFollowUpText) }, func(req llm.Request) llm.Response { return agenttest.FinalResponse("sure, running the linter too") })
	sess := newSession(t, withAdapter(f))
	ctx := tripwireCtx(t)
	sess.registerTool("enqueue_test_queued_input",
		"test-only: enqueues a user message mid-round, simulating the user typing ahead while the model is asking a question",
		map[string]any{"type": "object", "properties": map[string]any{}},
		func(context.Context, any) (any, error) {
			if err := sess.Enqueue(ctx, "also run the linter"); err != nil {
				t.Fatalf("Enqueue: %v", err)
			}
			return "queued", nil
		})

	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state = %q, want %q (the drained queued text's own plain reply rests idle; see askPendingCount below for the ask-resolved discriminator)", got, SessionIdle)
	}
	if got := len(f.Requests()); got != 2 {
		t.Fatalf("requests = %d, want 2 (the asking round + the queued text drained as the reply)", got)
	}
	if !requestsContain(f.Requests(), "also run the linter") {
		t.Fatal("the queued text never reached the model as the next user turn")
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount = %d, want 0 (the queued reply resolves the pending set)", got)
	}
	if res, ok := findToolResultInHistory(sess.history, "ask1"); !ok || res.Content != askUserAckText {
		t.Fatalf("ack for ask1 missing or wrong: %+v ok=%v", res, ok)
	}
}

// --- Task 7: Compact refused / Clear dismisses, while awaiting (spec §5.3) ---
//
// "Compact and Clear are live at rest and touch the transcript the pending
// question lives in: v1 refuses Compact while awaiting with an instructive
// error ... and allows Clear, which dismisses the question along with the
// history and rests idle." Compact's guard lives in the rest-time entry,
// agent/session_compaction.go's Compact — the one cmd/evener/serve.go's
// SetCompactFunc calls. Clear has no in-place Session method at all: /clear
// (serve.go SetClearFunc) constructs a brand-new agent.NewSession with
// SessionStartKind=Clear and swaps it in for the live session, Closing the
// old one afterward — so "Clear while awaiting" is a fresh, always-idle,
// always-empty-pending session by construction, not a state transition on the
// awaiting session itself. The tests below cover Compact's new guard directly
// and reproduce Clear's actual replace-not-reset mechanism at the session
// level; real end-to-end proof that the daemon's thread/clear surface reaches this
// path belongs to a later, serve-level task.

// compactErrPending is the exact instructive error text spec §5.3 requires
// ("a question is pending; reply or clear first"), named once so the
// production string and the test assertion can't silently drift apart.
const compactErrPending = "a question is pending; reply or clear first"

// TestAskUser_CompactRefusedWhileAwaiting covers the guard itself: Compact on
// an awaiting session returns the instructive error, before touching history —
// asserted by comparing a full pre-call snapshot against the post-call
// history, not just a length check — and the session stays SessionAwaiting.
func TestAskUser_CompactRefusedWhileAwaiting(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) })
	sess := newSession(t, withAdapter(f))

	runAskRound(t, sess)
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state before Compact = %q, want %q (test setup broken)", got, SessionAwaiting)
	}

	before := currentHistory(t, sess)
	err := sess.Compact(context.Background())
	if err == nil || !strings.Contains(err.Error(), compactErrPending) {
		t.Fatalf("Compact while awaiting err = %v, want an error containing %q", err, compactErrPending)
	}
	after := currentHistory(t, sess)

	if len(after) != len(before) {
		t.Fatalf("history length after refused Compact = %d, want %d (unchanged)", len(after), len(before))
	}
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("history mutated by a refused Compact:\nbefore=%+v\nafter=%+v", before, after)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("state after refused Compact = %q, want %q (must not flip)", got, SessionAwaiting)
	}
}

// TestAskUser_CompactSucceedsWhenIdle is the positive control the brief asks
// for: a session that never asked anything compacts exactly as before — the
// new awaiting guard must not fire, or otherwise interfere, on a session
// that is not awaiting.
func TestAskUser_CompactSucceedsWhenIdle(t *testing.T) {
	t.Parallel()
	sess := newSession(t)

	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state = %q, want %q (test setup broken)", got, SessionIdle)
	}
	if err := sess.Compact(context.Background()); err != nil {
		t.Fatalf("Compact on an idle session: %v, want nil (awaiting guard must not fire)", err)
	}
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("state after Compact = %q, want %q", got, SessionIdle)
	}
}

// A historical ask whose arguments cannot be restored projects awaiting without
// a pending question. Compact must not hold on that projection alone.
func TestAskUser_CompactProceedsOnAwaitingProjectionWithoutPendingAsk(t *testing.T) {
	t.Parallel()
	sess := newSession(t, withSteps(func(llm.Request) llm.Response { return agenttest.FinalResponse("here is my answer") }))
	if _, err := sess.ProcessInput(tripwireCtx(t), "hello", nil); err != nil {
		t.Fatal(err)
	}
	sess.mu.Lock()
	sess.state = SessionAwaiting
	sess.mu.Unlock()
	if err := sess.Compact(context.Background()); err != nil && strings.Contains(err.Error(), compactErrPending) {
		t.Fatalf("Compact with no pending question returned the pending-ask error: %v", err)
	}
}

// TestAskUser_ClearReplacesAwaitingSessionWithFreshIdleOne reproduces spec
// §5.3's Clear requirement at the session level, matching the ACTUAL
// production mechanism (cmd/evener/serve.go SetClearFunc) rather than inventing
// an in-place reset that does not exist: an old session is driven into
// SessionAwaiting with a real pending question, then a replacement is built
// exactly as SetClearFunc builds one — same client/profile/env, cfg with only
// SessionStartKind flipped to Clear, constructed WHILE the old session is
// still open (serve.go closes the old session only after the swap, so this
// test preserves that ordering). The replacement is what the user talks to
// after thread/clear; it is idle with an empty pending set regardless of what the
// old session was doing, and the old session itself is untouched (a swap, not
// a mutation) until its own Close.
func TestAskUser_ClearReplacesAwaitingSessionWithFreshIdleOne(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	f := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) })
	client := llm.NewClient()
	client.Register(f)
	profile := NewOpenAIProfile("gpt-5.2")
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	cfg := SessionConfig{}

	oldSess, err := NewSession(client, profile, env, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { oldSess.Close() })

	ctx := tripwireCtx(t)
	if _, err := oldSess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := oldSess.State(); got != SessionAwaiting {
		t.Fatalf("old session state = %q, want %q (test setup broken)", got, SessionAwaiting)
	}
	if got := oldSess.askPendingCount(); got == 0 {
		t.Fatal("old session askPendingCount = 0, want > 0 (test setup broken)")
	}

	// Mirrors serve.go's SetClearFunc: clearCfg := sessionCfg; clearCfg.SessionStartKind = plugin.SessionStartKindClear.
	clearCfg := cfg
	clearCfg.SessionStartKind = plugin.SessionStartKindClear
	newSess, err := NewSession(client, profile, env, clearCfg)
	if err != nil {
		t.Fatalf("NewSession (clear replacement): %v", err)
	}
	t.Cleanup(func() { newSess.Close() })

	if got := newSess.State(); got != SessionIdle {
		t.Fatalf("cleared-replacement state = %q, want %q", got, SessionIdle)
	}
	if got := newSess.askPendingCount(); got != 0 {
		t.Fatalf("cleared-replacement askPendingCount = %d, want 0", got)
	}

	// The old session is a swap victim, not a mutation target: it still
	// carries its awaiting state and pending question until serve.go's
	// subsequent oldSess.Close() (t.Cleanup here) — clear does not reach in
	// and reset it.
	if got := oldSess.State(); got != SessionAwaiting {
		t.Fatalf("old session state after replacement built = %q, want %q (clear must not mutate the old session)", got, SessionAwaiting)
	}
	if got := oldSess.askPendingCount(); got == 0 {
		t.Fatal("old session askPendingCount after replacement built = 0, want > 0 (clear must not mutate the old session)")
	}
}

// TestAskUser_RestoreRederivesIdleAfterAnsweredAsk covers spec §6's other
// half: a user turn following the ack (the reply) resolves the question, and
// the reply's own plain completion rests idle. What must also hold is that
// the ASK genuinely resolved: askPendingCount drops to 0 the moment the
// reply is accepted (spec §5.2, checked live, where the pending set is a
// real in-memory signal — it is not persisted, so checking it again after
// restore would be vacuous), and the reply demonstrably reached the model as
// a new turn (the second fakeAdapter step only fires for a genuine new
// round). Restored state is idle, as live state was, and ask1 does not
// resurrect as pending: the transcript-shape pending
// definition (§6) that distinguishes "resolved" from "still pending" keys on
// ask1's ack having a LATER TurnUserInput, which it does here regardless of
// what the tail's own state settles to.
func TestAskUser_RestoreRederivesIdleAfterAnsweredAsk(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, dir := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
		func(req llm.Request) llm.Response { return agenttest.FinalResponse("thanks, using Postgres") },
	)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("first ProcessInput: %v", err)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("pre-reply state = %q, want %q (test setup broken)", got, SessionAwaiting)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-reply pending count = %d, want 1 (test setup broken)", got)
	}
	out, err := sess.ProcessInput(ctx, "Postgres, thanks", nil)
	if err != nil {
		t.Fatalf("reply ProcessInput: %v", err)
	}
	if out != "thanks, using Postgres" {
		t.Fatalf("reply output = %q, want the model's second-step response (the reply must reach the model as a new turn)", out)
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("post-reply pending count = %d, want 0 (the reply must resolve the ask)", got)
	}
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("post-reply state = %q, want %q (the reply's own plain completion rests idle)", got, SessionIdle)
	}

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)

	// The restored state is idle, as live: the decisive turn is the reply's
	// own plain final response, and ask1 does not re-derive as pending.
	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored state = %q, want %q (the reply's own plain response)", got, SessionIdle)
	}
}

// TestAskUser_RestoreRederivesIdleAfterInterruptedAsk covers spec §6's
// never-pending carve-out: a crash between the model's ask_user tool call and
// the tool actually executing leaves an orphaned call with no ack anywhere in
// the transcript. ResumeHistory's own orphan repair (session_compaction.go) turns
// that into a synthetic TOOL_RESULTS turn named "ask_user" so a provider
// never sees a dangling call — but that synthetic result is marked IsError,
// so it must NOT be mistaken for the ack (spec: "an interrupted ack-less ask
// is never pending"). Built by writing the transcript tail directly (a real
// crash can't be scripted): a USER_INPUT turn followed by an ASSISTANT turn
// whose tool call is never answered, with nothing else appended — the
// "call_lost" shape TestResumeHistoryRepairsOrphanedAssistantToolCallsBeforeLaterUserInput
// exercises one file over, but driven through the actual restore entry point
// so the repair really runs before the state derivation sees it.
func TestAskUser_RestoreRederivesIdleAfterInterruptedAsk(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	id := "01ASKRESTOREINTERRUPTED"

	askArgs, err := json.Marshal(agenttest.AskUserArgsValid())
	if err != nil {
		t.Fatalf("marshal ask args: %v", err)
	}

	meta := schema.SessionMeta{
		ID:        id,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{}).toSnapshot(),
	}
	transcripttest.SeedTranscript(t, dir, meta,
		schema.NewTurn(schema.TurnUserInput, llm.User("which db should we use?")),
		schema.Turn{Kind: schema.TurnAssistant, Message: llm.Message{
			Role: llm.RoleAssistant,
			Content: []llm.ContentPart{
				{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "ask1", Name: "ask_user", Arguments: askArgs, Type: "function"}},
			},
		}},
	)
	// Deliberately nothing else: the process died before ask_user's tool
	// result was ever recorded.
	restored := restoreAskSession(t, meta, dir)

	// Test-setup sanity: confirm the orphan-repair path actually ran, so a
	// failure below proves the state derivation, not a broken fixture.
	repaired, ok := findToolResultInHistory(restored.history, "ask1")
	if !ok {
		t.Fatal("test setup: orphan repair did not synthesize a result for the interrupted ask1 call")
	}
	if !repaired.IsError {
		t.Fatal("test setup: synthetic orphan-repair result is not marked IsError — the case this test targets did not occur")
	}

	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored state = %q, want %q (an interrupted ack-less ask must never be pending)", got, SessionIdle)
	}
}

// --- Post-merge fixup: restore must rebuild the pending-ask SET, not just the state ---
// (ask-attention-tiering design spec, 2026-07-04, §2)
//
// The restore tests above prove deriveRestoredState re-derives SessionAwaiting
// after a restart with an unanswered ask_user question. That alone is not
// enough: every hold keyed on the pending SET rather than raw state — the
// entry gate, the goal engine's arm-don't-kick
// paths (session_goal.go:61,:246), and Compact's guard — checks the set, which stayed empty
// across every restore before this fix (askPending was written only by the
// live ask_user Exec path and cleared at turn entry, session_lifecycle.go:783).
// A restored session with a genuinely pending question therefore had every
// one of those holds silently inert. The tests below drive the real restore
// entry point (RestoreSessionFromMeta) and observe each hold at its own
// production seam, mirroring the live TestAskUser_EntryGateRefusesNotificationWake
// / TestGoalHoldsAwaiting_SetGoalArmsWithoutKick / TestAskUser_CompactRefusedWhileAwaiting
// tests above but through a restored session instead of a live one.

// TestAskUser_RestoreRebuildsPendingHoldsEntryGate covers the entry gate
// (spec §5.3): a restored session with an unanswered ask_user question must
// refuse an autonomous EntryNotification wake exactly as the live entry gate
// does (TestAskUser_EntryGateRefusesNotificationWake) — proving askPending
// itself, not just the derived SessionAwaiting state, survives restore. It
// wires its own fakeAdapter for the restore (rather than newAskRestoreClient's
// throwaway one) so it can assert on the request count: before the fix, the
// entry gate's s.questions.HasQuestions() reads false after restore, so
// the wake is wrongly accepted and reaches Complete.
func TestAskUser_RestoreRebuildsPendingHoldsEntryGate(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, dir := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	meta := sess.Meta()
	sess.Close()

	restoreAdapter := &fakeAdapter{name: "openai"}
	restoreClient := llm.NewClient()
	restoreClient.Register(restoreAdapter)
	restored, err := RestoreSessionFromMeta(restoreClient, withTestSessionNamer(restoreClient, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta, dir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer restored.Close()

	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("restored state = %q, want %q (test setup broken)", got, SessionAwaiting)
	}

	restored.enqueueJobNotification(delivery.WatchNotification("job_wake", "output_match: done"))

	out, err := restored.ProcessInputKind(ctx, "", nil, EntryNotification)
	if err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification) on a restored pending ask returned an error: %v", err)
	}
	if strings.TrimSpace(out) != "" {
		t.Fatalf("ProcessInputKind(EntryNotification) on a restored pending ask returned %q, want empty (the wake must be held)", out)
	}
	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("state after the wake = %q, want %q (must not flip)", got, SessionAwaiting)
	}
	if got := len(restoreAdapter.Requests()); got != 0 {
		t.Fatalf("model requests after the notification wake = %d, want 0 (the entry gate must hold it before any model call)", got)
	}
	if got := restored.peekNotifications(); got != 1 {
		t.Fatalf("peekNotifications after the held wake = %d, want 1 (queued, not drained)", got)
	}
}

// TestAskUser_RestoreRebuildsPendingArmsSetGoalWithoutKick covers the goal
// engine's SetGoal-idle-kick hold (spec §5.3, mirroring the live
// TestGoalHoldsAwaiting_SetGoalArmsWithoutKick): /goal issued against a
// restored session with an unanswered ask_user question must arm (store the
// goal, active) rather than kick. Before the fix, SetGoal's
// s.questions.HasQuestions() read is always false post-restore, so it would kick
// immediately instead of arming.
func TestAskUser_RestoreRebuildsPendingArmsSetGoalWithoutKick(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, dir := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	runAskRound(t, sess)

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)

	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("restored state = %q, want %q (test setup broken)", got, SessionAwaiting)
	}

	var kicked []string
	restored.SetKickFunc(func(prompt string) { kicked = append(kicked, prompt) })

	started, err := restored.SetGoal(context.Background(), "ship the feature")
	if err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if started {
		t.Fatal("SetGoal against a restored pending ask reported started=true, want false (arm, don't kick)")
	}
	if len(kicked) != 0 {
		t.Fatalf("SetGoal against a restored pending ask must not kick, got %d kicks", len(kicked))
	}
	snap, ok := restored.getOrCreateGoalStore().Snapshot()
	if !ok || snap.Status != goal.StatusActive || snap.Objective != "ship the feature" {
		t.Fatalf("SetGoal must still store the goal while a restored question is pending, got %+v ok=%v", snap, ok)
	}
}

// TestAskUser_RestoreRebuildsPendingRefusesCompact covers Compact's guard
// (spec §5.3, mirroring the live TestAskUser_CompactRefusedWhileAwaiting): a
// restored session with an unanswered ask_user question must refuse Compact
// with the same instructive error the live guard returns. Before the fix,
// Compact's askPendingCount()>0 check always reads 0 post-restore, so
// compaction would proceed and could summarize away the pending question's
// own transcript tail.
func TestAskUser_RestoreRebuildsPendingRefusesCompact(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, dir := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	runAskRound(t, sess)

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)

	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("restored state = %q, want %q (test setup broken)", got, SessionAwaiting)
	}

	if err := restored.Compact(context.Background()); err == nil || !strings.Contains(err.Error(), compactErrPending) {
		t.Fatalf("Compact against a restored pending ask err = %v, want an error containing %q", err, compactErrPending)
	}
}

// TestAskUser_RestoreRebuildsPendingCountAndOrder pins the SET's contents,
// not just its non-emptiness: two separate ask_user calls sharing one round
// (mirroring the live TestAskUser_MultipleAsksOneRound) must rebuild as a
// 2-entry pending set in call order (spec §2's "multiple ask_user calls in
// the round: union, in call order" edge case) — exercising
// questionsFromAskCalls across two tool calls in the round's assistant turn,
// not just one call's multi-question array.
func TestAskUser_RestoreRebuildsPendingCountAndOrder(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask1 := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()) // header "DB choice"
	ask2Args := map[string]any{
		"questions": []any{
			map[string]any{
				"header":   "Naming",
				"question": "What should we call the new package?",
				"options": []any{
					map[string]any{"label": "short names", "description": "terse"},
					map[string]any{"label": "descriptive names", "description": "verbose"},
				},
			},
		},
	}
	ask2 := agenttest.AskUserCall("ask2", ask2Args)
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask1, ask2) }))
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}), withStateDir(dir))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "pick a db and a name", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 2 {
		t.Fatalf("pre-restore askPendingCount = %d, want 2 (test setup broken)", got)
	}

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)

	if !restored.HasPendingAsk() {
		t.Fatal("HasPendingAsk() = false after restoring an unanswered 2-call ask round, want true")
	}
	if got := restored.askPendingCount(); got != 2 {
		t.Fatalf("restored askPendingCount = %d, want 2 (one question from each ask_user call in the round)", got)
	}
	restored.mu.Lock()
	pending := append([]admission.AskQuestion{}, restored.questions.Questions()...)
	restored.mu.Unlock()
	if len(pending) != 2 || pending[0].Header != "DB choice" || pending[1].Header != "Naming" {
		t.Fatalf("restored askPending = %+v, want [{Header:DB choice ...} {Header:Naming ...}] in call order", pending)
	}
}

// A historical needs_response reply is not an unresolved ask. Restore stays
// idle and lets an idle goal kick instead of waiting for a nonexistent answer.
func TestAskUser_RestoreLegacyNeedsResponseRestsIdle(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withStateDir(dir))
	call := llm.ToolCallData{ID: "legacy", Name: "communicate", Type: "function", Arguments: json.RawMessage(`{"content":"which?","end_turn":true,"end_reason":"needs_response"}`)}
	sess.appendTurn(schema.TurnUserInput, llm.User("hello"))
	sess.appendTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}}})
	sess.appendTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
		ToolCallID: call.ID, Name: call.Name, Content: "ok", ToolState: json.RawMessage(`{"communicate_end_reason":"needs_response"}`),
	}}}})

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)

	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored state = %q, want idle for a historical needs_response reply", got)
	}
	if restored.HasPendingAsk() {
		t.Fatal("a historical needs_response reply restored a pending ask")
	}
	if got := restored.askPendingCount(); got != 0 {
		t.Fatalf("restored askPendingCount = %d, want 0 (a needs_response rest must never rebuild a pending set)", got)
	}

	var kicked []string
	restored.SetKickFunc(func(prompt string) { kicked = append(kicked, prompt) })
	started, err := restored.SetGoal(context.Background(), "ship it")
	if err != nil {
		t.Fatalf("SetGoal: %v", err)
	}
	if !started {
		t.Fatal("SetGoal against a restored needs_response rest must report started=true and kick immediately (nothing is genuinely pending)")
	}
	if len(kicked) != 1 {
		t.Fatalf("kick count = %d, want exactly 1", len(kicked))
	}
}

// TestAskUser_RestoreRebuildsPendingThenReplyClears covers the turn-entry
// clear: once a restored session with a rebuilt
// pending set receives the user's reply, the pending set must clear exactly
// as it does live (spec §5.2) — proving the rebuilt set is a real, live
// askPending and not some restore-only shadow the ordinary clear path
// forgets about.
func TestAskUser_RestoreRebuildsPendingThenReplyClears(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, dir := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	meta := sess.Meta()
	sess.Close()

	restoreClient := llm.NewClient()
	restoreClient.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("thanks, using Postgres") }))
	restored, err := RestoreSessionFromMeta(restoreClient, withTestSessionNamer(restoreClient, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta, dir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer restored.Close()

	if got := restored.askPendingCount(); got != 1 {
		t.Fatalf("restored askPendingCount = %d, want 1 (test setup broken)", got)
	}

	if _, err := restored.ProcessInput(ctx, "Postgres, thanks", nil); err != nil {
		t.Fatalf("reply ProcessInput: %v", err)
	}
	if got := restored.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount after the reply = %d, want 0 (the turn-entry clear, session_lifecycle.go:783, must still fire on a restored session)", got)
	}
}

// --- Shorthand form (question + options) tests ---

// askUserArgsShorthand builds a single ask_user call using the shorthand form
// (question + options directly, not in questions array).
func askUserArgsShorthand() map[string]any {
	return map[string]any{
		"question": "Which datastore for the ingest path?",
		"options": []any{
			map[string]any{"label": "Postgres", "description": "matches prod; heavier local setup", "recommended": true},
			map[string]any{"label": "SQLite", "description": "zero setup; diverges from prod"},
		},
	}
}

// askUserArgsShorthandWithOptionals builds a shorthand form with all optional fields.
func askUserArgsShorthandWithOptionals() map[string]any {
	return map[string]any{
		"header":   "DB choice",
		"question": "Which datastore for the ingest path?",
		"options": []any{
			map[string]any{"label": "Postgres", "description": "matches prod"},
			map[string]any{"label": "SQLite", "description": "zero setup"},
		},
		"why":           "Determines the ingest pipeline dependencies.",
		"if_unanswered": "Use Postgres to match production.",
		"multi_select":  false,
	}
}

// TestAskUser_ShorthandDecodesToBatchEquivalent verifies that shorthand and
// batch forms, given identical inputs, normalize to the same internal
// representation.
func TestAskUser_ShorthandDecodesToBatchEquivalent(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})

	// Execute the shorthand form
	res1 := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c1", askUserArgsShorthand()))
	if res1.IsError {
		t.Fatalf("shorthand ask_user call errored: %s", res1.Output)
	}
	if res1.Output != askUserAckText {
		t.Fatalf("shorthand ack = %q, want %q", res1.Output, askUserAckText)
	}
	shorthandCount := sess.askPendingCount()

	sess.clearAskPending()

	// Execute the equivalent batch form
	batchArgs := map[string]any{
		"questions": []any{
			map[string]any{
				"question": "Which datastore for the ingest path?",
				"options": []any{
					map[string]any{"label": "Postgres", "description": "matches prod; heavier local setup", "recommended": true},
					map[string]any{"label": "SQLite", "description": "zero setup; diverges from prod"},
				},
			},
		},
	}
	res2 := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c2", batchArgs))
	if res2.IsError {
		t.Fatalf("batch ask_user call errored: %s", res2.Output)
	}
	if res2.Output != askUserAckText {
		t.Fatalf("batch ack = %q, want %q", res2.Output, askUserAckText)
	}
	batchCount := sess.askPendingCount()

	if shorthandCount != batchCount {
		t.Fatalf("pending counts differ: shorthand=%d, batch=%d", shorthandCount, batchCount)
	}

	// Verify the pending questions are equivalent
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if len(sess.questions.Questions()) < 1 {
		t.Fatal("no pending questions after batch call")
	}
	lastPending := sess.questions.Questions()[len(sess.questions.Questions())-1]
	if lastPending.Question != "Which datastore for the ingest path?" {
		t.Fatalf("pending question = %q", lastPending.Question)
	}
}

func TestAskUser_ShorthandSurvivesSessionPrevalidation(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})

	res := sess.execTool(context.Background(), agenttest.AskUserCall("c1", askUserArgsShorthand()), "")
	if res.IsError {
		t.Fatalf("session ask_user shorthand errored: %s", res.FullOutput)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("askPendingCount = %d, want 1", got)
	}
}

func TestAskUser_ShorthandWithIntentSucceeds(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})
	var capturedIntent string
	registered := *sess.reg.Get("ask_user")
	origExec := registered.Exec
	registered.Execute = nil
	registered.Exec = func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
		capturedIntent = tool.IntentFromContext(ctx)
		return origExec(ctx, env, args)
	}
	if err := sess.reg.Register(registered); err != nil {
		t.Fatalf("re-register ask_user: %v", err)
	}
	args := askUserArgsShorthand()
	args["intent"] = "clarify datastore choice"

	res := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c1", args))
	if res.IsError {
		t.Fatalf("shorthand ask_user with intent errored: %s", res.Output)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("askPendingCount = %d, want 1", got)
	}
	if capturedIntent != "clarify datastore choice" {
		t.Fatalf("captured intent = %q, want %q", capturedIntent, "clarify datastore choice")
	}

	// Non-shorthand keys must not be dropped by normalization; an unknown key
	// must survive into schema validation and be rejected by additionalProperties: false.
	bogusArgs := askUserArgsShorthand()
	bogusArgs["bogus"] = 1
	resBogus := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c2", bogusArgs))
	if !resBogus.IsError {
		t.Fatal("shorthand ask_user with unknown top-level key succeeded, want schema validation failure")
	}
}

// TestAskUser_ShorthandWithAllOptionals verifies shorthand form with all
// optional fields (header, why, if_unanswered, multi_select) normalizes correctly.
func TestAskUser_ShorthandWithAllOptionals(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})

	res := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c1", askUserArgsShorthandWithOptionals()))
	if res.IsError {
		t.Fatalf("shorthand with optionals errored: %s", res.Output)
	}
	if res.Output != askUserAckText {
		t.Fatalf("ack = %q, want %q", res.Output, askUserAckText)
	}

	sess.mu.Lock()
	defer sess.mu.Unlock()
	if len(sess.questions.Questions()) < 1 {
		t.Fatal("no pending questions after shorthand call")
	}
	if sess.questions.Questions()[0].Header != "DB choice" {
		t.Fatalf("pending header = %q, want 'DB choice'", sess.questions.Questions()[0].Header)
	}
}

// TestAskUser_ShorthandMissingOptionsErrors verifies that question without
// options produces a specific error naming the missing field.
func TestAskUser_ShorthandMissingOptionsErrors(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})

	// Shorthand without options
	args := map[string]any{
		"question": "Which one?",
	}

	res := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c1", args))
	if !res.IsError {
		t.Fatalf("expected error for missing options, got ack: %s", res.Output)
	}

	if !strings.Contains(res.Output, "'options' is required when using the 'question' shorthand") {
		t.Fatalf("error message = %q, want to contain field-specific text about 'options' being required", res.Output)
	}
	if !strings.Contains(res.Output, "Minimal example") {
		t.Fatalf("error message = %q, want to contain 'Minimal example'", res.Output)
	}

	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount = %d, want 0 (rejected call must post nothing)", got)
	}
}

// TestAskUser_BothQuestionAndQuestionsErrors verifies that supplying both
// questions and question/options produces a specific error naming the conflict.
func TestAskUser_BothQuestionAndQuestionsErrors(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})

	args := map[string]any{
		"questions": []any{
			map[string]any{
				"question": "First question?",
				"options": []any{
					map[string]any{"label": "A", "description": "Option A"},
					map[string]any{"label": "B", "description": "Option B"},
				},
			},
		},
		"question": "Second question?",
		"options": []any{
			map[string]any{"label": "X", "description": "Option X"},
			map[string]any{"label": "Y", "description": "Option Y"},
		},
	}

	res := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c1", args))
	if !res.IsError {
		t.Fatalf("expected error for both forms present, got ack: %s", res.Output)
	}

	if !strings.Contains(res.Output, "both 'questions' and 'question'/'options' given") {
		t.Fatalf("error message = %q, want to contain field-specific text about both forms being given", res.Output)
	}
	if !strings.Contains(res.Output, "Minimal example") {
		t.Fatalf("error message = %q, want to contain 'Minimal example'", res.Output)
	}

	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount = %d, want 0 (rejected call must post nothing)", got)
	}
}

// TestAskUser_DuplicateLabelsInShorthand verifies that duplicate labels in
// shorthand form are caught with the minimal example in the error.
func TestAskUser_DuplicateLabelsInShorthand(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})

	args := map[string]any{
		"question": "Which one?",
		"options": []any{
			map[string]any{"label": "Same", "description": "First"},
			map[string]any{"label": "Same", "description": "Second"},
		},
	}

	res := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c1", args))
	if !res.IsError {
		t.Fatalf("expected error for duplicate labels, got ack: %s", res.Output)
	}

	if !strings.Contains(res.Output, "option labels must be unique") {
		t.Fatalf("error message = %q, want to contain 'option labels must be unique'", res.Output)
	}
	if !strings.Contains(res.Output, "Minimal example") {
		t.Fatalf("error message = %q, want to contain 'Minimal example'", res.Output)
	}

	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount = %d, want 0 (rejected call must post nothing)", got)
	}
}

// TestAskUser_NeitherFormPresentErrors verifies that omitting both questions
// and question/options produces a specific error naming the required field.
func TestAskUser_NeitherFormPresentErrors(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})

	// Empty args or args with only unrelated fields
	args := map[string]any{}

	res := sess.reg.ExecuteCall(context.Background(), sess.env, agenttest.AskUserCall("c1", args))
	if !res.IsError {
		t.Fatalf("expected error for neither form present, got ack: %s", res.Output)
	}

	if !strings.Contains(res.Output, "'questions' is required") {
		t.Fatalf("error message = %q, want to contain field-specific text about 'questions' being required", res.Output)
	}
	if !strings.Contains(res.Output, "Minimal example") {
		t.Fatalf("error message = %q, want to contain 'Minimal example'", res.Output)
	}

	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount = %d, want 0 (rejected call must post nothing)", got)
	}
}

// TestAskUser_MidRoundResolvingSteerClearingAFreshAskDoesNotForceAwaitingEarly
// covers a RoboRev #1906 round-2 Medium that measurement refuted rather than
// confirmed: the claim was that askedThisRound's per-round delta
// (askPendingCount() > askBefore) can wrongly read false when a resolving
// steer drains mid-round (clearAskPendingForResolvingSteer) after this
// round's own ask_user call appended a question, because the count "returns
// to its starting value" -- so a generation counter set at the ask_user
// append site (untouched by the clear) was proposed instead. Measured
// directly: clearAskPendingForResolvingSteer's clear is unconditional
// (s.questions.Clear(), never selective) and always runs AFTER this round's
// own ToolExec (which is where ask_user appends), so whenever a mid-round
// clear fires the round's ending count is exactly 0 -- never able to land
// back on a positive askBefore -- and askedThisRound=false at that point is
// correct: nothing is left pending, so the round should continue (spec
// §5.1's "no ask, no communicate -- next round"), not stop early into a
// SessionAwaiting with an empty pending set. A generation counter divorced
// from the clear gets this exact case wrong: it flags askedThisRound=true
// off the ask_user append alone, stops the turn at this round, and forces
// SessionAwaiting though askPendingCount() is 0 -- bypassing Stop hooks
// (deliverIfCommunicated's own doc: askedThisRound "bypasses Stop hooks
// entirely") for a boundary with nothing to await. This drives a note-carrier
// round whose own model call posts a brand-new ask_user question, with a
// resolving steer queued as a side effect of that same model response so
// injectPostToolSteering drains it later in the SAME round (after the fresh
// question already appended), and asserts the turn runs a THIRD model
// request (i.e. round 1 did not stop early) with a clean, empty pending set.
func TestAskUser_MidRoundResolvingSteerClearingAFreshAskDoesNotForceAwaitingEarly(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask1 := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	ask2 := agenttest.AskUserCall("ask2", agenttest.AskUserArgsValid())
	var sess *Session
	queueSteer := func() {
		if err := sess.ensureClientMutationStore(); err != nil {
			t.Fatalf("ensureClientMutationStore: %v", err)
		}
		if _, err := sess.AcceptClientMutationSteer(appwire.TurnSteerParams{
			ClientMutationID: "mid-flight-answer",
			Input:            clientMutationInput("use Postgres", nil, nil),
		}); err != nil {
			t.Fatalf("AcceptClientMutationSteer: %v", err)
		}
	}
	c := llm.NewClient()
	fa := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask1) }, func(req llm.Request) llm.Response {
		queueSteer()
		return agenttest.ToolCallResponse(ask2)
	}, func(req llm.Request) llm.Response { return agenttest.FinalResponse("using Postgres, thanks") })
	c.Register(fa)
	sess = newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}), withStateDir(dir))
	defer sess.Close()

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-note pending count = %d, want 1 (test setup broken)", got)
	}
	if _, err := sess.SetHumanNote("note-1", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if _, ran, err := sess.ProcessPendingUserInput(ctx, nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v", ran, err)
	}
	if got := sess.askPendingCount(); got != 0 {
		t.Fatalf("askPendingCount after the mid-round resolving steer = %d, want 0 (the steer clears both the old ask and the one this round just posted)", got)
	}
	if got := len(fa.Requests()); got != 3 {
		t.Fatalf("model requests = %d, want 3 (the note round must not stop early; the third request reads the drained steer)", got)
	}
}

// TestAskUser_LiveStateAfterFailedHumanNoteCarrierAppendMatchesRestore covers
// a RoboRev #1907 round-2 Medium, measured real: a failed human-note
// carrier's own transcript append leaves askPending set (its entry clear
// never ran, steeringCarrierClaimAnswersAsk), but the generic non-provider
// failure tail in processOneInput's caller
// (session_lifecycle.go's "handleModelError owns terminal provider
// recovery... Keep this generic tail" branch) settled the live session
// SessionIdle unconditionally, with no regard for askPendingCount(). Restore
// of the identical transcript (TestAskUser_RestoreDoesNotResolveAcrossAFailed
// HumanNoteCarrierAppend) correctly derives SessionAwaiting. WireState (the
// externally-reported status) reads State() directly, so a live client would
// have read this session as idle with a genuinely unanswered question still
// live -- exactly the deadlock WireState's own doc warns against ("masking
// the question as working would deadlock"). Drives the real
// ProcessPendingUserInput path (not a direct acceptSteeringCarrierInput
// call, which never reaches this tail) with the note's own transcript append
// forced to fail, and asserts the LIVE session's state, not just a restored
// one.
func TestAskUser_LiveStateAfterFailedHumanNoteCarrierAppendMatchesRestore(t *testing.T) {
	t.Parallel()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	sess, _ := newAskStateSession(t,
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-carrier pending count = %d, want 1 (test setup broken)", got)
	}

	if _, err := sess.SetHumanNote("note-1", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	refusal := refuseSteerAppends(sess, "note-1")
	refusal.refuse.Store(true)

	if _, ran, err := sess.ProcessPendingUserInput(ctx, nil); err == nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v, want ran=true and the injected append failure", ran, err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("live askPendingCount after the failed carrier append = %d, want 1 (still unanswered)", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("live state after the failed carrier append = %q, want %q (matching restore; a pending ask must not settle idle)", got, SessionAwaiting)
	}
}

// TestAskUser_LiveStateAfterPoisonedTranscriptRefusalMatchesRestore covers a
// pending human-note carrier whose non-terminal tool result poisons the
// transcript. The next round is refused by the poisoned-transcript guard after
// a turn has already entered Processing; live state must use the same awaiting
// boundary that restore derives from the durable ask and note records.
func TestAskUser_LiveStateAfterPoisonedTranscriptRefusalMatchesRestore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	loop := llm.ToolCallData{ID: "loop1", Name: "loop_tool", Arguments: json.RawMessage(`{}`), Type: "function"}
	var fs *environmentSyncFailureFS
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) }, func(req llm.Request) llm.Response {
		armEnvironmentPartialWriteAfter(fs, 1)
		return agenttest.ToolCallResponse(loop)
	}))
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sess.registerTool("loop_tool", "runs one non-terminal tool round", map[string]any{"type": "object"}, func(ctx context.Context, args any) (any, error) {
		return "ok", nil
	})

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-carrier pending count = %d, want 1 (test setup broken)", got)
	}
	if _, err := sess.SetHumanNote("note-poisoned-transcript", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	fs = attachEnvironmentFailureFS(t, sess)
	_, ran, err := sess.ProcessPendingUserInput(ctx, nil)
	if !ran || !errors.Is(err, transcript.ErrWriterPoisoned) {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v, want a poisoned-transcript refusal after the carrier round", ran, err)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("live state after poisoned-transcript refusal = %q, want %q", got, SessionAwaiting)
	}
	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)
	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("restored state after poisoned-transcript refusal = %q, want %q", got, SessionAwaiting)
	}
}

// TestAskUser_LiveStateAfterFailedHumanNoteCarrierProviderErrorMatchesRestore
// covers the provider-owned terminal path: a human-note carrier preserves the
// pending ask, and handleModelError must leave the live session awaiting just
// as restore does for the same transcript shape.
func TestAskUser_LiveStateAfterFailedHumanNoteCarrierProviderErrorMatchesRestore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	adapter := newFakeErrAdapter("openai", []func(req llm.Request) (llm.Response, error){
		func(req llm.Request) (llm.Response, error) { return agenttest.ToolCallResponse(ask), nil },
		func(req llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 403, "carrier provider failure", nil, nil)
		},
	})
	c := llm.NewClient()
	c.Register(adapter)
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-carrier pending count = %d, want 1 (test setup broken)", got)
	}
	if _, err := sess.SetHumanNote("note-provider-failure", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if _, ran, err := sess.ProcessPendingUserInput(ctx, nil); err == nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v, want a provider failure after the carrier ran", ran, err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("live pending count after provider failure = %d, want 1 (the note does not answer ask1)", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("live state after provider failure = %q, want %q (matching restore)", got, SessionAwaiting)
	}
}

// TestAskUser_LiveStateAfterExhaustedNoToolCarrierMatchesRestore covers the
// no-tool retry terminal path: a human-note carrier preserves the pending ask,
// and exhausting bare-text retries must leave the live session awaiting.
func TestAskUser_LiveStateAfterExhaustedNoToolCarrierMatchesRestore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	steps := []func(req llm.Request) llm.Response{
		func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) },
	}
	for range turn.MaxBareTextRetries + 1 {
		steps = append(steps, func(req llm.Request) llm.Response { return llm.Response{Message: llm.Assistant("bare text")} })
	}
	c := llm.NewClient()
	adapter := newFakeAdapter("openai", steps...)
	c.Register(adapter)
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-carrier pending count = %d, want 1 (test setup broken)", got)
	}
	if _, err := sess.SetHumanNote("note-no-tool-exhaustion", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if _, ran, err := sess.ProcessPendingUserInput(ctx, nil); err == nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v, want no-tool retry exhaustion after the carrier ran", ran, err)
	}
	if got := len(adapter.Requests()); got != turn.MaxBareTextRetries+2 {
		t.Fatalf("provider requests = %d, want %d (initial ask plus carrier and its exhausted retries)", got, turn.MaxBareTextRetries+2)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("live pending count after no-tool exhaustion = %d, want 1 (the note does not answer ask1)", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("live state after no-tool exhaustion = %q, want %q (matching restore)", got, SessionAwaiting)
	}
}

// TestAskUser_LiveStateAfterToolRoundBudgetCarrierMatchesRestore covers the
// explicit MaxToolRoundsPerInput terminal boundary: a human-note carrier
// preserves the pending ask, but the tool-round exhaustion branch must leave
// the live session awaiting just as restore does for the same transcript.
func TestAskUser_LiveStateAfterToolRoundBudgetCarrierMatchesRestore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	loop := llm.ToolCallData{ID: "loop1", Name: "loop_tool", Arguments: json.RawMessage(`{}`), Type: "function"}
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) }, func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(loop) }))
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
		StateDir:              dir,
		MaxToolRoundsPerInput: 1,
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	sess.registerTool("loop_tool", "runs one non-terminal tool round", map[string]any{"type": "object"}, func(ctx context.Context, args any) (any, error) {
		return "ok", nil
	})

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-carrier pending count = %d, want 1 (test setup broken)", got)
	}
	if _, err := sess.SetHumanNote("note-tool-round-budget", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	_, ran, err := sess.ProcessPendingUserInput(ctx, nil)
	if !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v, want tool-round budget exhaustion after the carrier ran", ran, err)
	}
	requireBudgetExhaustion(t, err, exhaustedBudgetToolRounds, 1, true)
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("live pending count after tool-round exhaustion = %d, want 1 (the note does not answer ask1)", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("live state after tool-round exhaustion = %q, want %q (matching restore)", got, SessionAwaiting)
	}
	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)
	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("restored state after tool-round exhaustion = %q, want %q (live and restore must agree)", got, SessionAwaiting)
	}
}

// TestAskUser_LiveStateAfterNotificationYieldMatchesRestore covers the
// notification yield boundary: a human-note carrier leaves ask1 pending while
// a real queued job notification asks the turn loop to yield before another
// model round. The live boundary must retain the unanswered ask; restore of
// the same transcript must derive the same awaiting state.
func TestAskUser_LiveStateAfterNotificationYieldMatchesRestore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	taskList := llm.ToolCallData{ID: "task-list", Name: "task_list", Arguments: json.RawMessage(`{}`), Type: "function"}
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) }, func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(taskList) }))
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}), withStateDir(dir))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-carrier pending count = %d, want 1 (test setup broken)", got)
	}
	if _, err := sess.SetHumanNote("note-notification-yield", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	sess.enqueueJobNotification(delivery.JobNotification{JobID: "pending-notification", JobType: "shell", Status: "completed"})
	if _, ran, err := sess.ProcessPendingUserInput(ctx, nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v, want the carrier round to yield for notification", ran, err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("live askPendingCount after notification yield = %d, want 1", got)
	}
	if got := sess.peekNotifications(); got != 1 {
		t.Fatalf("live pending notifications after yield = %d, want 1", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("live state after notification yield = %q, want %q", got, SessionAwaiting)
	}
	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)
	if got := restored.askPendingCount(); got != 1 {
		t.Fatalf("restored askPendingCount = %d, want 1", got)
	}
	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("restored state after notification yield = %q, want %q", got, SessionAwaiting)
	}
}

// TestAskUser_LiveStateAfterCommunicateWithPendingNotificationMatchesRestore
// covers the clean communication boundary after a human-note carrier. The
// carrier does not answer ask1, and the notification arrives while its model
// turn is completing. deliverIfCommunicated returns before the later
// notification boundary, so the final clean settle must keep the live state
// aligned with restore instead of letting autonomy mask the pending ask.
func TestAskUser_LiveStateAfterCommunicateWithPendingNotificationMatchesRestore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	var sess *Session
	c := llm.NewClient()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) }, func(req llm.Request) llm.Response {
		sess.enqueueJobNotification(delivery.JobNotification{JobID: "pending-notification", JobType: "shell", Status: "completed"})
		return agenttest.CommunicateResponse(true, "note recorded")
	})
	c.Register(adapter)
	sess = newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{}), withStateDir(dir))

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-carrier pending count = %d, want 1 (test setup broken)", got)
	}
	if _, err := sess.SetHumanNote("note-communicate-notification", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if _, ran, err := sess.ProcessPendingUserInput(ctx, nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v, want the carrier communication turn", ran, err)
	}
	if got := len(adapter.Requests()); got != 2 {
		t.Fatalf("provider requests = %d, want 2 (the pending notification must not start an autonomous turn)", got)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("live askPendingCount = %d, want 1 (the human note does not answer ask1)", got)
	}
	if got := sess.peekNotifications(); got != 1 {
		t.Fatalf("live pending notifications = %d, want 1 (the notification must remain queued)", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("live state after carrier communication = %q, want %q", got, SessionAwaiting)
	}
	if got := sess.WireState(); got != string(SessionAwaiting) {
		t.Fatalf("live wire state after carrier communication = %q, want %q", got, SessionAwaiting)
	}

	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)
	if got := restored.askPendingCount(); got != 1 {
		t.Fatalf("restored askPendingCount = %d, want 1", got)
	}
	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("restored state = %q, want %q", got, SessionAwaiting)
	}
	if got := restored.WireState(); got != string(SessionAwaiting) {
		t.Fatalf("restored wire state = %q, want %q", got, SessionAwaiting)
	}
}

// TestAskUser_LiveStateAfterObserverYieldMatchesRestore drives a stable watch
// through the real job-manager event rail. The observer handoff arrives after
// a non-terminal tool round while ask1 remains pending; the live boundary must
// preserve the same awaiting state that restore derives from the transcript.
func TestAskUser_LiveStateAfterObserverYieldMatchesRestore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	loop := llm.ToolCallData{ID: "loop1", Name: "loop_tool", Arguments: json.RawMessage(`{}`), Type: "function"}
	c := llm.NewClient()
	c.Register(newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(ask) }, func(req llm.Request) llm.Response { return agenttest.ToolCallResponse(loop) }))
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	controller, path := newDelegateControllerTestHarness(t, 2, 1)
	created := delegateControllerCreatedEvent("dlg_source", "")
	created.Created.Descriptor.ChildSessionID = sess.ID()
	created.Created.Descriptor.TranscriptRef = "local:" + sess.ID()
	seedRunningDelegateFromCreation(t, controller, created)
	fixture := bindStableWatchRuntime(t, nil, controller, path)
	// Stand sess in as dlg_source's runtime the way a real delegate child is:
	// it uses the root's controller but does not own it. Releasing the
	// controller NewSession built for it, and clearing ownership, is what keeps
	// sess.Close from shutting the root's delegate tree down around itself and
	// waiting out the close budget for its own stop.
	if err := sess.closeOwnedDelegateStore(); err != nil {
		t.Fatalf("close the session's own delegate store: %v", err)
	}
	sess.ownsDelegateController = false
	sess.delegateController = fixture.controller
	sess.delegateRootSessionID = fixture.root.ID()
	sess.owningDelegateID = "dlg_source"
	sess.jobManager.watchTree = fixture.controller
	fixture.controller.mu.Lock()
	fixture.controller.live["dlg_source"].bindFixtureRuntime(sess)
	fixture.controller.mu.Unlock()
	// Only the replacement controller knows the source's ancestor.
	sess.jobManager.noteWatchActivity(fixture.source.ID())
	sess.jobManager.publishWatchActivity()
	requireSessionActivityInvalidation(t, sess.Events(), fixture.root.ID(), fixture.source.ID(), appwire.SessionActivityResourceWatches)
	if _, err := jobWatchToolWithContext(context.Background(), fixture.root, map[string]any{
		"operation": "create",
		"source":    "dlg_source",
		"events":    []any{"assistant.tool"},
	}, 4096); err != nil {
		t.Fatalf("create stable observer watch: %v", err)
	}
	requireSessionActivityInvalidation(t, sess.Events(), fixture.root.ID(), fixture.root.ID(), appwire.SessionActivityResourceWatches)
	sess.registerTool("loop_tool", "runs one non-terminal tool round", map[string]any{"type": "object"}, func(ctx context.Context, args any) (any, error) {
		return "ok", nil
	})

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("pre-carrier pending count = %d, want 1 (test setup broken)", got)
	}
	if _, err := sess.SetHumanNote("note-observer-yield", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if _, ran, err := sess.ProcessPendingUserInput(ctx, nil); err != nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v, want the carrier round to yield for observer delivery", ran, err)
	}
	if got := sess.askPendingCount(); got != 1 {
		t.Fatalf("live askPendingCount after observer yield = %d, want 1", got)
	}
	if got := sess.State(); got != SessionAwaiting {
		t.Fatalf("live state after observer yield = %q, want %q", got, SessionAwaiting)
	}
	if pending := sess.jobManager.pendingWatchSendDeliveries(); len(pending) != 0 {
		t.Fatalf("observer watch remained pending after lifecycle yield: %#v", pending)
	}
	attentionIDs, err := fixture.root.pendingDelegateAttentionIDs()
	if err != nil {
		t.Fatalf("read observer attention: %v", err)
	}
	if len(attentionIDs) == 0 {
		t.Fatal("observer attention count = 0, want at least 1")
	}
	meta := sess.Meta()
	sess.Close()

	restored := restoreAskSession(t, meta, dir)
	if got := restored.askPendingCount(); got != 1 {
		t.Fatalf("restored askPendingCount = %d, want 1", got)
	}
	if got := restored.State(); got != SessionAwaiting {
		t.Fatalf("restored state after observer yield = %q, want %q", got, SessionAwaiting)
	}
}

// Typed verdicts separate restorable end reasons from calls the input never
// settled on: since typed state rides every result path, a rejected or
// nonterminal call records a reason the restore scan must not hand back.
// Legacy states — an end reason with no explicit verdict, the only shape
// written before the verdict fields — still count, because those were only
// ever recorded on the accepted terminal path.

// The first question of the pending ask names the Needs you row (S1b): its
// text, its option labels in the order the call listed them, and how many
// questions wait in all. A session with nothing pending reports none, and the
// answer clears it.
func TestPendingQuestion_NamesTheFirstQuestionOfThePendingAsk(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})
	if got, _ := sess.PendingAskSnapshot(); got != nil {
		t.Fatalf("a session with no ask reports %+v", got)
	}
	for _, call := range []llm.ToolCallData{agenttest.AskUserCall("c1", agenttest.AskUserArgsValid()), agenttest.AskUserCall("c2", agenttest.AskUserArgsTwoQuestions())} {
		if res := sess.reg.ExecuteCall(context.Background(), sess.env, call); res.IsError {
			t.Fatalf("ask_user %s errored: %s", call.ID, res.Output)
		}
	}
	want := &appwire.PendingQuestion{Question: "Which datastore for the ingest path?", Options: []string{"Postgres", "SQLite"}, Count: 3, Complete: new(false), Truncated: new(false)}
	if got, _ := sess.PendingAskSnapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("PendingQuestion = %+v, want %+v", got, want)
	}
	sess.clearAskPending()
	if got, _ := sess.PendingAskSnapshot(); got != nil {
		t.Fatalf("after the answer PendingQuestion = %+v, want none", got)
	}
}

// A question leaves the session cut to the wire's bounds
// (appwire.BoundedPendingQuestion): a long, many-line question is one line.
func TestPendingQuestion_LeavesTheSessionBounded(t *testing.T) {
	t.Parallel()
	sess := newAskTestSession(t, SessionConfig{})
	sess.mu.Lock()
	sess.questions.Replace([]admission.AskQuestion{{Question: "Keep or drop\nthe implied options?\n\n" + strings.Repeat("Fourteen descriptions mention flags. ", 20)}})
	sess.syncIdleBlockedLocked()
	sess.mu.Unlock()
	got, _ := sess.PendingAskSnapshot()
	if got == nil || !strings.HasPrefix(got.Question, "Keep or drop the implied options? Fourteen") ||
		utf8.RuneCountInString(got.Question) > appwire.MaxQuestionTextRunes {
		t.Fatalf("PendingQuestion = %+v, want one line cut to %d runes", got, appwire.MaxQuestionTextRunes)
	}
}

// A restored session names the same question the live one did: restore
// rebuilds the pending set through the parse the live call used (S1b).
func TestPendingQuestion_SurvivesRestore(t *testing.T) {
	t.Parallel()
	// The durable-admission suite's harness: one live ask_user round
	// (agenttest.AskUserArgsValid) in a session with a state dir.
	sess := newDurableAdmissionAskSession(t, SessionConfig{})
	seedDurableAdmissionAsk(t, sess)
	want := &appwire.PendingQuestion{Question: "Which datastore for the ingest path?", Options: []string{"Postgres", "SQLite"}, Count: 1, Complete: new(false), Truncated: new(false)}
	for _, entry := range transcripttest.ReadPersistedEntries(t, sess.stateDir, sess.ID()) {
		if entry.Turn.Kind != schema.TurnAssistant {
			continue
		}
		for _, call := range conversation.AssistantToolCalls(entry.Turn.Message) {
			if call.Name == "ask_user" && call.ID == "ask1" {
				if want.TurnID != "" {
					t.Fatal("ask has multiple recorded executions")
				}
				want.TurnID, want.CallID = entry.Turn.TurnID, call.ID
			}
		}
	}
	if want.TurnID == "" || want.CallID == "" {
		t.Fatal("ask has no recorded execution identity")
	}
	if got, _ := sess.PendingAskSnapshot(); !reflect.DeepEqual(got, want) {
		t.Fatalf("live PendingQuestion = %+v, want %+v", got, want)
	}
	meta, dir := sess.Meta(), sess.stateDir
	sess.Close()

	restored := restoreAskSession(t, meta, dir)
	got, _ := restored.PendingAskSnapshot()
	if got != nil && (got.Complete != nil || got.Truncated != nil) {
		t.Errorf("restored truth fields must be absent: complete=%v truncated=%v", got.Complete, got.Truncated)
	}
	restoredWant := *want
	restoredWant.Complete, restoredWant.Truncated = nil, nil
	if !reflect.DeepEqual(got, &restoredWant) {
		t.Fatalf("restored PendingQuestion = %+v, want %+v", got, &restoredWant)
	}
}
