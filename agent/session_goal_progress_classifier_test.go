package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func goalEvalVerdictJSON(status goal.ProgressStatus, evidence, nextStep, key string) string {
	b, _ := json.Marshal(map[string]string{
		"status":         string(status),
		"evidence":       evidence,
		"next_step":      nextStep,
		"impediment_key": key,
	})
	return string(b)
}

func goalEvalResponse(status goal.ProgressStatus, evidence, nextStep, key string) llm.Response {
	return llm.Response{
		Model:   "eval-model",
		Message: llm.Assistant(goalEvalVerdictJSON(status, evidence, nextStep, key)),
		Finish:  llm.FinishReason{Reason: llm.FinishReasonStop},
	}
}

type goalEvalDispatchAdapter struct {
	name      string
	mu        sync.Mutex
	steps     []func(llm.Request) llm.Response
	evalReqs  []llm.Request
	evalIndex int
}

func (a *goalEvalDispatchAdapter) Name() string { return a.name }

func (a *goalEvalDispatchAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	if isSessionNamerRequest(req) {
		return llm.Response{
			Model:   "eval-model",
			Message: llm.Assistant(`{"name":"Test Goal Session"}`),
			Finish:  llm.FinishReason{Reason: llm.FinishReasonStop},
		}, nil
	}
	a.mu.Lock()
	a.evalReqs = append(a.evalReqs, req)
	idx := a.evalIndex
	a.evalIndex++
	var step func(llm.Request) llm.Response
	if idx < len(a.steps) {
		step = a.steps[idx]
	}
	a.mu.Unlock()
	if step == nil {
		return llm.Response{}, fmt.Errorf("goal-eval adapter exhausted at call %d", idx)
	}
	return step(req), nil
}

func (a *goalEvalDispatchAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, errors.New("streaming not implemented for goal-eval test adapter")
}

func (a *goalEvalDispatchAdapter) Requests() []llm.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]llm.Request(nil), a.evalReqs...)
}

func isSessionNamerRequest(req llm.Request) bool {
	if req.ResponseFormat == nil || req.ResponseFormat.JSONSchema == nil {
		return false
	}
	props, _ := req.ResponseFormat.JSONSchema["properties"].(map[string]any)
	_, hasName := props["name"]
	_, hasStatus := props["status"]
	return hasName && !hasStatus
}

func newGoalClassifierSession(t *testing.T, mainSteps []func(llm.Request) llm.Response, evalSteps []func(llm.Request) llm.Response, extraOpts ...sessionOpt) (*Session, *goalEvalDispatchAdapter) {
	t.Helper()
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", mainSteps...))
	evalAdapter := &goalEvalDispatchAdapter{name: "goal-eval", steps: evalSteps}
	client.Register(evalAdapter)
	profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "goal-eval/model")
	opts := append([]sessionOpt{
		withClient(client),
		withProfile(profile),
		withDir(t.TempDir()),
	}, extraOpts...)
	return newSession(t, opts...), evalAdapter
}

// armRetargetDuringAssessment seeds an active goal whose in-flight classifier
// call retargets the goal, then returns a stale stalled verdict for the old
// objective, with an intervention pre-armed so the stale verdict would block if
// not dropped.
func armRetargetDuringAssessment(t *testing.T, objective, replacement string) *Session {
	t.Helper()
	var sess *Session
	var once sync.Once
	evalSteps := []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			once.Do(func() {
				_, _ = sess.SetGoal(context.Background(), replacement)
			})
			return goalEvalResponse(goal.ProgressStalled, "stale stall for old goal", "", "old_stall")
		},
	}
	sess, _ = newGoalClassifierSession(t, nil, evalSteps)
	sess.getOrCreateGoalStore().Set(objective, time.Now())
	store := sess.getOrCreateGoalStore()
	store.RecordContinuation(false, time.Now())
	store.ApplyProgressAssessment(goal.ProgressVerdict{Status: goal.ProgressStalled, Evidence: "prior"}, time.Now())
	store.RecordContinuation(false, time.Now())
	return sess
}

// typedGoalDeliveries returns the texts of recorded goal-continuation steering
// turns, in order.
func typedGoalDeliveries(sess *Session) []string {
	var typed []string
	for _, turn := range budgetHistory(sess) {
		if turn.Kind == schema.TurnSteering && turn.GoalContinuation != nil {
			typed = append(typed, turn.Message.Text())
		}
	}
	return typed
}

func goalReadFileCall(id, path string) llm.ToolCallData {
	args, _ := json.Marshal(map[string]any{"file_path": path})
	return llm.ToolCallData{ID: id, Name: "read_file", Arguments: args, Type: "function"}
}

// wireGoalClassifier attaches a scripted cheap-model progress evaluator adapter
// to sess so tests exercising stall blocking drive the real singlecall path.
func wireGoalClassifier(sess *Session, verdicts ...goal.ProgressVerdict) *goalEvalDispatchAdapter {
	steps := make([]func(llm.Request) llm.Response, len(verdicts))
	for i, v := range verdicts {
		verdict := v
		steps[i] = func(llm.Request) llm.Response {
			return goalEvalResponse(verdict.Status, verdict.Evidence, verdict.NextStep, verdict.ImpedimentKey)
		}
	}
	adapter := &goalEvalDispatchAdapter{name: "goal-eval", steps: steps}
	sess.client.Register(adapter)
	sess.mu.Lock()
	sess.profile = WithCheapModel(sess.profile, "goal-eval/model")
	sess.mu.Unlock()
	return adapter
}

func TestParseGoalProgressVerdict(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		raw        string
		wantStatus goal.ProgressStatus
		wantErr    bool
	}{
		{
			name:       "valid progressing JSON",
			raw:        goalEvalVerdictJSON(goal.ProgressProgressing, "read distinct files", "", ""),
			wantStatus: goal.ProgressProgressing,
		},
		{
			name:       "markdown fenced stalled verdict",
			raw:        "```json\n" + goalEvalVerdictJSON(goal.ProgressStalled, "same command failed 3x", "inspect error", "cmd_loop") + "\n```",
			wantStatus: goal.ProgressStalled,
		},
		{
			name:       "stalled without evidence downgrades to uncertain",
			raw:        goalEvalVerdictJSON(goal.ProgressStalled, "   ", "try something", "empty_ev"),
			wantStatus: goal.ProgressUncertain,
		},
		{
			name:       "waiting verdict",
			raw:        goalEvalVerdictJSON(goal.ProgressWaiting, "background test running", "", ""),
			wantStatus: goal.ProgressWaiting,
		},
		{
			name:    "unknown status fails",
			raw:     `{"status":"complete","evidence":"done","next_step":"","impediment_key":""}`,
			wantErr: true,
		},
		{
			name:    "malformed JSON fails",
			raw:     `not json`,
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v, err := parseGoalProgressVerdict(tc.raw)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseGoalProgressVerdict(%q) = %+v, want error", tc.raw, v)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseGoalProgressVerdict(%q): %v", tc.raw, err)
			}
			if v.Status != tc.wantStatus {
				t.Fatalf("status = %q, want %q", v.Status, tc.wantStatus)
			}
		})
	}

	// Oversized fields are clamped cleanly.
	longText := strings.Repeat("a", 2000)
	v, err := parseGoalProgressVerdict(goalEvalVerdictJSON(goal.ProgressStalled, longText, longText, longText))
	if err != nil {
		t.Fatalf("parse long verdict: %v", err)
	}
	if len([]rune(v.Evidence)) > goalProgressMaxVerdictFieldRunes || len([]rune(v.NextStep)) > goalProgressMaxVerdictFieldRunes || len([]rune(v.ImpedimentKey)) > goalProgressMaxImpedimentKeyRunes {
		t.Fatalf("clamping failed: evidence=%d next=%d key=%d", len([]rune(v.Evidence)), len([]rune(v.NextStep)), len([]rune(v.ImpedimentKey)))
	}
}

func TestBuildGoalProgressPromptStructureAndBounds(t *testing.T) {
	t.Parallel()
	eval := goal.EvalState{
		Objective:        "audit sentinel_obj_77",
		Iterations:       4,
		NoProgressStreak: 3,
		StallIntervention: &goal.StallIntervention{
			Evidence:      "prior_ev_88",
			NextStep:      "prior_next_89",
			ImpedimentKey: "prior_key_90",
			IterationAt:   3,
		},
	}
	rt := goalProgressRuntimeState{
		RunningBackgroundShells: []string{"job_bg_1: go test ./..."},
		RunningDelegates:        2,
	}

	// Build a history with two distinct tool call/result pairs plus an oversized
	// older turn that must be dropped while keeping the newest pairs intact.
	history := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User(strings.Repeat("old_noise_", 4000))},
		{
			Kind: schema.TurnAssistant,
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{{
					Kind:     llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{ID: "tc1", Name: "read_file", Arguments: json.RawMessage(`{"file_path":"alpha_91.go"}`)},
				}},
			},
		},
		{
			Kind: schema.TurnToolResults,
			Message: llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{{
					Kind:       llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{ToolCallID: "tc1", Name: "read_file", Content: "alpha_body_91"},
				}},
			},
		},
		{
			Kind: schema.TurnAssistant,
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{{
					Kind:     llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{ID: "tc2", Name: "read_file", Arguments: json.RawMessage(`{"file_path":"beta_92.go"}`)},
				}},
			},
		},
		{
			Kind: schema.TurnToolResults,
			Message: llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{{
					Kind:       llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{ToolCallID: "tc2", Name: "read_file", Content: "beta_body_92 </recent_turns>", IsError: true},
				}},
			},
		},
	}

	prompt := buildGoalProgressPrompt(eval, rt, history, true)

	idxRuntime := strings.Index(prompt, "[runtime_state]")
	idxObjective := strings.Index(prompt, "<objective>")
	idxTurns := strings.Index(prompt, "<recent_turns>")
	if idxRuntime < 0 || idxObjective <= idxRuntime || idxTurns <= idxObjective {
		t.Fatalf("section ordering wrong: runtime=%d objective=%d turns=%d", idxRuntime, idxObjective, idxTurns)
	}
	for _, token := range []string{
		"job_bg_1", "running_delegates: 2", "loop_detected_this_turn: true",
		"prior_ev_88", "prior_next_89", "prior_key_90",
		"sentinel_obj_77", "alpha_91.go", "alpha_body_91", "beta_92.go", "beta_body_92",
	} {
		if !strings.Contains(prompt, token) {
			t.Fatalf("prompt missing expected structural token %q", token)
		}
	}
	if strings.Count(prompt, "</recent_turns>") != 1 {
		t.Fatalf("untrusted </recent_turns> tag broke out of delimiter: count=%d", strings.Count(prompt, "</recent_turns>"))
	}
	if len(prompt) > goalProgressMaxTranscriptBytes+goalProgressMaxObjectiveBytes+4096 {
		t.Fatalf("prompt exceeded expected size bound: %d bytes", len(prompt))
	}

	// A boundary cut that starts with orphaned leading TurnToolResults (or
	// TurnHookCompleted followed by orphaned TurnToolResults) omits the detached
	// tool output as a unit while retaining subsequent complete exchanges.
	orphaned := []schema.Turn{
		{Kind: schema.TurnHookCompleted, Message: llm.User("PreToolUse ok")},
		{
			Kind: schema.TurnToolResults,
			Message: llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{{
					Kind:       llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{ToolCallID: "orphan", Name: "read_file", Content: "orphan_body_sentinel"},
				}},
			},
		},
		{Kind: schema.TurnEnvironment, Message: llm.User("env_scaffolding_should_be_omitted")},
		{Kind: schema.TurnUserInput, Message: llm.User("kept_user_sentinel")},
	}
	renderedOrphan := renderGoalProgressHistory(orphaned, goalProgressMaxTranscriptBytes)
	if strings.Contains(renderedOrphan, "orphan_body_sentinel") {
		t.Fatalf("orphaned leading TurnToolResults must be omitted, got: %s", renderedOrphan)
	}
	if strings.Contains(renderedOrphan, "env_scaffolding_should_be_omitted") {
		t.Fatalf("harness context turns must be omitted from classifier transcript, got: %s", renderedOrphan)
	}
	if !strings.Contains(renderedOrphan, "kept_user_sentinel") {
		t.Fatalf("subsequent turn missing after dropping orphan: %s", renderedOrphan)
	}

	// Hook completion records (PreToolUse/PostToolUse) between TurnAssistant and
	// TurnToolResults must not split assistant/tool-result exchanges.
	hookedHistory := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("inspect with hooks")},
		{
			Kind: schema.TurnAssistant,
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{{
					Kind:     llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{ID: "hook_tc1", Name: "read_file", Arguments: json.RawMessage(`{"file_path":"hooked_file_1.go"}`)},
				}},
			},
		},
		{Kind: schema.TurnHookCompleted, Message: llm.User("PreToolUse ok")},
		{
			Kind: schema.TurnToolResults,
			Message: llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{{
					Kind:       llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{ToolCallID: "hook_tc1", Name: "read_file", Content: "hooked_body_sentinel_1"},
				}},
			},
		},
	}
	renderedHooked := renderGoalProgressHistory(hookedHistory, goalProgressMaxTranscriptBytes)
	if !strings.Contains(renderedHooked, "hooked_file_1.go") || !strings.Contains(renderedHooked, "hooked_body_sentinel_1") {
		t.Fatalf("hooked assistant/tool-result pair lost call or result, got: %s", renderedHooked)
	}

	// Verbose shell commands (>600 bytes) that exit nonzero have IsError=false
	// (the shell tool itself ran) with structured status/exit_code in ToolState.
	// The renderer must surface status and exit_code separately from the bounded
	// output excerpt and distinguish command failure from a tool failure.
	verboseShell := []schema.Turn{
		{
			Kind: schema.TurnAssistant,
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{{
					Kind:     llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{ID: "sh1", Name: "shell", Arguments: json.RawMessage(`{"command":"go test ./..."}`)},
				}},
			},
		},
		{
			Kind: schema.TurnToolResults,
			Message: llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{{
					Kind: llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{
						ToolCallID: "sh1",
						Name:       "shell",
						Content:    strings.Repeat("verbose_log_line\n", 80) + "\n[exit 1]",
						IsError:    false,
						ToolState:  json.RawMessage(`{"type":"shell","status":"command_exited_nonzero","exit_code":1}`),
					},
				}},
			},
		},
		{
			Kind: schema.TurnAssistant,
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{{
					Kind:     llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{ID: "sh2", Name: "shell", Arguments: json.RawMessage(`{"command":"bad"}`)},
				}},
			},
		},
		{
			Kind: schema.TurnToolResults,
			Message: llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{{
					Kind: llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{
						ToolCallID: "sh2",
						Name:       "shell",
						Content:    "launch failed",
						IsError:    true,
						ToolState:  json.RawMessage(`{"type":"shell","status":"failed"}`),
					},
				}},
			},
		},
	}
	renderedShell := renderGoalProgressHistory(verboseShell, goalProgressMaxTranscriptBytes)
	if !strings.Contains(renderedShell, "[ok status=command_exited_nonzero exit_code=1]") {
		t.Fatalf("verbose nonzero shell result lost structured status/exit_code, got:\n%s", renderedShell)
	}
	if !strings.Contains(renderedShell, "[error status=failed]") {
		t.Fatalf("shell tool failure lost error distinction, got:\n%s", renderedShell)
	}

	// An async delegate report recorded as TurnSteering between a foreground
	// shell TurnAssistant call and its TurnToolResults must preserve BOTH the
	// delegate report and the complete shell exchange (including exit_code) via
	// expandHistory's deferred-steering order.
	interleavedDelegate := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("verify while delegate runs")},
		{
			Kind: schema.TurnAssistant,
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{{
					Kind:     llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{ID: "fg_sh", Name: "shell", Arguments: json.RawMessage(`{"command":"go test ./pkg"}`)},
				}},
			},
		},
		{Kind: schema.TurnSteering, Message: llm.User("delegate_report_sentinel_55")},
		{
			Kind: schema.TurnToolResults,
			Message: llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{{
					Kind: llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{
						ToolCallID: "fg_sh",
						Name:       "shell",
						Content:    "pkg_test_failed_sentinel_55",
						IsError:    false,
						ToolState:  json.RawMessage(`{"type":"shell","status":"command_exited_nonzero","exit_code":2}`),
					},
				}},
			},
		},
	}
	renderedInterleaved := renderGoalProgressHistory(interleavedDelegate, goalProgressMaxTranscriptBytes)
	for _, want := range []string{"go test ./pkg", "exit_code=2", "pkg_test_failed_sentinel_55", "delegate_report_sentinel_55"} {
		if !strings.Contains(renderedInterleaved, want) {
			t.Fatalf("interleaved delegate report prompt missing %q, got:\n%s", want, renderedInterleaved)
		}
	}

	// Legacy single-result-per-turn transcripts (schema.TurnTool) record one
	// result per turn following a single TurnAssistant with multiple tool calls.
	// Every result must remain paired with the assistant call, not only the first.
	legacyMultiTool := []schema.Turn{
		{
			Kind: schema.TurnAssistant,
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "leg1", Name: "read_file", Arguments: json.RawMessage(`{"file_path":"legacy_a.go"}`)}},
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "leg2", Name: "read_file", Arguments: json.RawMessage(`{"file_path":"legacy_b.go"}`)}},
				},
			},
		},
		{
			Kind: schema.TurnTool,
			Message: llm.Message{
				Role:       llm.RoleTool,
				ToolCallID: "leg1",
				Content: []llm.ContentPart{{
					Kind:       llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{ToolCallID: "leg1", Name: "read_file", Content: "legacy_body_a"},
				}},
			},
		},
		{
			Kind: schema.TurnTool,
			Message: llm.Message{
				Role:       llm.RoleTool,
				ToolCallID: "leg2",
				Content: []llm.ContentPart{{
					Kind:       llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{ToolCallID: "leg2", Name: "read_file", Content: "legacy_body_b"},
				}},
			},
		},
	}
	renderedLegacy := renderGoalProgressHistory(legacyMultiTool, goalProgressMaxTranscriptBytes)
	for _, want := range []string{"legacy_a.go", "legacy_body_a", "legacy_b.go", "legacy_body_b"} {
		if !strings.Contains(renderedLegacy, want) {
			t.Fatalf("legacy TurnTool rendering missing %q, got:\n%s", want, renderedLegacy)
		}
	}

	// A single newest batch whose combined calls and results exceed maxBytes
	// must budget whole (call+result) pairs rather than keeping all calls and
	// slicing off the results at the end.
	var hugeCalls, hugeResults []llm.ContentPart
	for i := range 12 {
		id := fmt.Sprintf("huge_%d", i)
		hugeCalls = append(hugeCalls, llm.ContentPart{
			Kind: llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{
				ID:        id,
				Name:      "read_file",
				Arguments: json.RawMessage(fmt.Sprintf(`{"file_path":"dir_%02d/%s.go"}`, i, strings.Repeat("x", 90))),
			},
		})
		hugeResults = append(hugeResults, llm.ContentPart{
			Kind: llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{
				ToolCallID: id,
				Name:       "read_file",
				Content:    fmt.Sprintf("result_sentinel_%02d_%s", i, strings.Repeat("y", 90)),
			},
		})
	}
	hugeBatch := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: hugeCalls}},
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: hugeResults}},
	}
	renderedHuge := renderGoalProgressHistory(hugeBatch, 900)
	if len(renderedHuge) > 900 {
		t.Fatalf("oversized single batch exceeded budget: %d > 900", len(renderedHuge))
	}
	if !strings.Contains(renderedHuge, "dir_11/") || !strings.Contains(renderedHuge, "result_sentinel_11_") {
		t.Fatalf("oversized single batch must retain newest paired call and result, got:\n%s", renderedHuge)
	}
	// An oversized tool batch followed by a short communicate exchange must keep
	// both the communicate reply AND the newest complete (call+result) pairs from
	// the batch rather than dropping the whole batch.
	hugeBatchThenReply := append(append([]schema.Turn(nil), hugeBatch...),
		schema.Turn{
			Kind: schema.TurnAssistant,
			Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{{
					Kind:     llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{ID: "comm_tail", Name: "communicate", Arguments: json.RawMessage(`{"content":"final_reply_sentinel_77"}`)},
				}},
			},
		},
		schema.Turn{
			Kind: schema.TurnToolResults,
			Message: llm.Message{
				Role: llm.RoleTool,
				Content: []llm.ContentPart{{
					Kind:       llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{ToolCallID: "comm_tail", Name: "communicate", Content: "accepted"},
				}},
			},
		},
	)
	renderedHugeWithReply := renderGoalProgressHistory(hugeBatchThenReply, 900)
	if len(renderedHugeWithReply) > 900 {
		t.Fatalf("oversized batch + communicate exceeded budget: %d > 900", len(renderedHugeWithReply))
	}
	for _, want := range []string{"final_reply_sentinel_77", "dir_11/", "result_sentinel_11_"} {
		if !strings.Contains(renderedHugeWithReply, want) {
			t.Fatalf("oversized batch + short communicate missing %q, got:\n%s", want, renderedHugeWithReply)
		}
	}
	renderedTiny := renderGoalProgressHistory(hugeBatch, 140)
	if len(renderedTiny) > 140 {
		t.Fatalf("tiny budget exceeded 140 bytes: %d bytes", len(renderedTiny))
	}

	// Long pasted work plans (>4 KiB) must keep the full objective unclipped so
	// verification requirements near the end stay visible within the combined budget.
	longPlan := strings.Repeat("step details line\n", 300) + "FINAL_VERIFICATION_STEP_SENTINEL_88"
	longPlanEval := goal.EvalState{Objective: longPlan, Iterations: 3, NoProgressStreak: 3}
	longPlanPrompt := buildGoalProgressPrompt(longPlanEval, rt, history, false)
	if !strings.Contains(longPlanPrompt, "FINAL_VERIFICATION_STEP_SENTINEL_88") {
		t.Fatalf("long pasted objective (>4 KiB) was clipped before tail verification requirement")
	}
}

func TestEvaluateGoalProgressWireContractAndLockFreedom(t *testing.T) {
	t.Parallel()
	var sess *Session
	var gotReq llm.Request
	evalStep := func(req llm.Request) llm.Response {
		gotReq = req
		// Must not deadlock: evaluateGoalProgress runs outside s.mu and goalUpdateMu.
		_ = sess.Meta()
		_, _, _ = sess.GoalStatus()
		return goalEvalResponse(goal.ProgressProgressing, "new evidence", "", "")
	}
	var evalAdapter *goalEvalDispatchAdapter
	sess, evalAdapter = newGoalClassifierSession(t, nil, []func(llm.Request) llm.Response{evalStep})
	sess.getOrCreateGoalStore().Set("audit codebase", time.Now())

	eval, ok := sess.getOrCreateGoalStore().EvaluationSnapshot()
	if !ok {
		t.Fatal("precondition: active goal")
	}
	verdict, err := sess.evaluateGoalProgress(context.Background(), eval, false)
	if err != nil {
		t.Fatalf("evaluateGoalProgress: %v", err)
	}
	if verdict.Status != goal.ProgressProgressing {
		t.Fatalf("verdict = %+v, want progressing", verdict)
	}
	if len(evalAdapter.Requests()) != 1 {
		t.Fatalf("eval requests = %d, want 1", len(evalAdapter.Requests()))
	}
	if len(gotReq.Tools) != 0 || !gotReq.RequireNoTools {
		t.Fatalf("classifier must be tool-free: tools=%d requireNoTools=%v", len(gotReq.Tools), gotReq.RequireNoTools)
	}
	if gotReq.ResponseFormat == nil || gotReq.ResponseFormat.Type != "json_schema" || !gotReq.ResponseFormat.Strict {
		t.Fatalf("ResponseFormat = %+v, want strict json_schema", gotReq.ResponseFormat)
	}
	if gotReq.ReasoningEffort == nil || *gotReq.ReasoningEffort != llm.ReasoningEffortNone {
		t.Fatalf("ReasoningEffort = %v, want none", gotReq.ReasoningEffort)
	}
	if len(gotReq.Messages) != 2 || gotReq.Messages[0].Role != llm.RoleSystem || gotReq.Messages[1].Role != llm.RoleUser {
		t.Fatalf("messages = %d roles=[...], want System + single flattened User", len(gotReq.Messages))
	}

	// An objective exceeding goalProgressMaxObjectiveBytes must fail open as
	// uncertain without calling the classifier on a clipped objective.
	oversizedEval := eval
	oversizedEval.Objective = strings.Repeat("oversized plan ", 2000) + "TAIL_REQ"
	oversizedVerdict, err := sess.evaluateGoalProgress(context.Background(), oversizedEval, false)
	if err != nil {
		t.Fatalf("evaluateGoalProgress(oversized): %v", err)
	}
	if oversizedVerdict.Status != goal.ProgressUncertain {
		t.Fatalf("oversized objective verdict = %q, want %q", oversizedVerdict.Status, goal.ProgressUncertain)
	}
	if len(evalAdapter.Requests()) != 1 {
		t.Fatalf("oversized objective must not invoke classifier; requests = %d, want 1", len(evalAdapter.Requests()))
	}
}

func TestGoalProgressClassifier_ReadOnlyResearchCompletesWithoutBlocking(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	for i := range 7 {
		name := fmt.Sprintf("module_%d.txt", i)
		if err := os.WriteFile(filepath.Join(workDir, name), []byte(fmt.Sprintf("facts_%d", i)), 0o644); err != nil {
			t.Fatalf("write fixture %s: %v", name, err)
		}
	}

	// 7 read-only continuation turns reading distinct files, then complete.
	var mainSteps []func(llm.Request) llm.Response
	for i := range 7 {
		file := filepath.Join(workDir, fmt.Sprintf("module_%d.txt", i))
		callID := fmt.Sprintf("r%d", i)
		commID := fmt.Sprintf("c%d", i)
		mainSteps = append(mainSteps,
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall(callID, file)) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall(commID, "noted")) },
		)
	}
	mainSteps = append(mainSteps,
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(updateGoalCall("ug1", "complete")) },
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c_done", "research complete"))
		},
	)

	// Classifier fires at turn 3 and turn 6 (every ProgressCheckNonMutatingTurns=3),
	// sees distinct file paths in tool arguments, and judges progressing.
	evalSteps := []func(llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			body := req.Messages[1].Text()
			if !strings.Contains(body, "module_0.txt") || !strings.Contains(body, "module_2.txt") {
				t.Errorf("turn 3 eval missing distinct file arguments")
			}
			return goalEvalResponse(goal.ProgressProgressing, "read distinct files 0..2", "", "")
		},
		func(req llm.Request) llm.Response {
			return goalEvalResponse(goal.ProgressProgressing, "read distinct files 3..5", "", "")
		},
	}

	sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps, withDir(workDir))
	sess.getOrCreateGoalStore().Set("research all modules", time.Now())

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapters.
	defer cancel()
	if _, err := sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}

	snap := goalSnapshot(t, sess)
	if snap.Status != goal.StatusComplete {
		t.Fatalf("read-only research goal status = %q (reason=%q), want complete", snap.Status, snap.StopReason)
	}
	if got := len(evalAdapter.Requests()); got != 2 {
		t.Fatalf("classifier calls = %d, want 2 (turns 3 and 6)", got)
	}
}

func TestGoalProgressClassifier_TwoStepInterventionRecoveryAndBlock(t *testing.T) {
	t.Parallel()

	t.Run("first stall steers and persists; recovery clears intervention and completes", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c1", "attempt 1")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c2", "attempt 2")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c3", "attempt 3")) },
			// Turn 4 (after intervention): agent changes approach and edits a file.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(writeFileCall("w1", "fixed.txt", "ok"))
			},
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c4", "pivoted")) },
			// Turn 5: completes goal.
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(updateGoalCall("ug1", "complete")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c5", "done")) },
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressStalled, "sentinel_ev_first", "sentinel_next_pivot", "stall_key_1")
			},
			func(req llm.Request) llm.Response {
				body := req.Messages[1].Text()
				if !strings.Contains(body, "sentinel_ev_first") || !strings.Contains(body, "sentinel_next_pivot") || !strings.Contains(body, "fixed.txt") {
					t.Errorf("post-intervention eval missing hydrated history or prior intervention context")
				}
				return goalEvalResponse(goal.ProgressProgressing, "pivoted and wrote fixed.txt", "", "")
			},
		}

		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps, withStateDir(stateDir))
		sess.getOrCreateGoalStore().Set("fix the defect", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapters.
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}

		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
			t.Fatalf("goal status = %q, want complete after recovery", snap.Status)
		}
		if got := len(evalAdapter.Requests()); got != 2 {
			t.Fatalf("classifier calls = %d, want 2 (turn 3 stall + turn 4 post-intervention)", got)
		}

		// Verify the intervention steering entered durable history with evidence
		// and next step (hydrate stubbed turns the same way readers do).
		sawIntervention := false
		var steering []string
		for _, turn := range sess.hydrateResidentTurns(func(t schema.Turn) bool { return t.Kind == schema.TurnSteering }) {
			txt := turn.Message.Text()
			steering = append(steering, txt)
			if strings.Contains(txt, "sentinel_ev_first") && strings.Contains(txt, "sentinel_next_pivot") {
				sawIntervention = true
				break
			}
		}
		if !sawIntervention {
			t.Fatalf("stall intervention steering turn missing evidence/next_step sentinels; steering turns=%q", steering)
		}
	})

	t.Run("persistent stall after intervention blocks with concrete impediment and persists", func(t *testing.T) {
		t.Parallel()
		stateDir := t.TempDir()
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c1", "try 1")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c2", "try 2")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c3", "try 3")) },
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c4", "still stuck"))
			},
			func(llm.Request) llm.Response {
				t.Errorf("loop continued after persistent stall block")
				return llm.Response{}
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressStalled, "sentinel_initial_stall", "try alternate path", "blocked_key")
			},
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressStalled, "sentinel_persistent_impediment", "", "blocked_key")
			},
		}

		sess, _ := newGoalClassifierSession(t, mainSteps, evalSteps, withStateDir(stateDir))
		collect := drainEvents(sess)
		sess.getOrCreateGoalStore().Set("deploy staging", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapters.
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}

		snap := goalSnapshot(t, sess)
		if snap.Status != goal.StatusBlocked || snap.StopReason != "sentinel_persistent_impediment" {
			t.Fatalf("snapshot = %+v, want blocked with sentinel_persistent_impediment", snap)
		}
		meta, err := schema.LoadSessionMeta(stateDir, sess.ID())
		if err != nil {
			t.Fatalf("LoadSessionMeta: %v", err)
		}
		if meta.Goal == nil || meta.Goal.Status != string(goal.StatusBlocked) || meta.Goal.StopReason != "sentinel_persistent_impediment" {
			t.Fatalf("persisted goal = %+v, want blocked with concrete impediment", meta.Goal)
		}
		sess.Close()
		evs := collect()
		if got := countGoalEnded(evs); got != 1 {
			t.Fatalf("EventGoalEnded count = %d, want 1", got)
		}
		if d := lastGoalEnded(t, evs); d.Status != string(goal.StatusBlocked) || d.Reason != "sentinel_persistent_impediment" {
			t.Fatalf("EventGoalEnded = %+v, want blocked/sentinel_persistent_impediment", d)
		}
	})
}

func TestGoalProgressClassifier_PeriodicMutatingCheckAndFailOpen(t *testing.T) {
	t.Parallel()

	t.Run("periodic check fires at turn 8 during sustained mutating churn", func(t *testing.T) {
		t.Parallel()
		var mainSteps []func(llm.Request) llm.Response
		for i := range goal.ProgressCheckPeriodicTurns + 1 {
			wID := fmt.Sprintf("w%d", i)
			cID := fmt.Sprintf("c%d", i)
			body := fmt.Sprintf("churn-%d", i)
			mainSteps = append(mainSteps,
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(writeFileCall(wID, "churn.txt", body))
				},
				func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall(cID, "edited")) },
			)
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressStalled, "churning same file without progress", "run tests and check failure", "edit_churn")
			},
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressStalled, "continued churning same file after intervention", "", "edit_churn")
			},
		}

		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps)
		sess.getOrCreateGoalStore().Set("make tests pass", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapters.
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}

		snap := goalSnapshot(t, sess)
		if snap.Status != goal.StatusBlocked {
			t.Fatalf("mutating churn goal status = %q, want blocked after periodic check + intervention", snap.Status)
		}
		if snap.Iterations != goal.ProgressCheckPeriodicTurns+1 {
			t.Fatalf("Iterations = %d, want %d (turn 8 intervene + turn 9 block)", snap.Iterations, goal.ProgressCheckPeriodicTurns+1)
		}
		if got := len(evalAdapter.Requests()); got != 2 {
			t.Fatalf("classifier calls = %d, want 2", got)
		}
	})

	t.Run("provider error or uncertain verdict fails open", func(t *testing.T) {
		t.Parallel()
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c1", "step 1")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c2", "step 2")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c3", "step 3")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(updateGoalCall("ug1", "complete")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c4", "finished")) },
		}

		client := llm.NewClient()
		client.Register(newFakeAdapter("openai", mainSteps...))
		client.Register(&failingAdapter{name: "goal-eval", err: errors.New("provider unavailable")})
		profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "goal-eval/model")
		sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()))
		sess.getOrCreateGoalStore().Set("continue despite eval outage", time.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // TRIPWIRE: scripted in-process adapters.
		defer cancel()
		if _, err := sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}

		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
			t.Fatalf("goal status after evaluator error = %q, want complete (fail open)", snap.Status)
		}
	})
}

func TestGoalProgressClassifier_WaitingAndConcurrentRetarget(t *testing.T) {
	t.Parallel()

	t.Run("waiting verdict without wake-pending dependents still runs classifier and completes", func(t *testing.T) {
		t.Parallel()
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(writeFileCall("w1", "a.txt", "1")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c1", "step")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(updateGoalCall("ug1", "complete")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c2", "done")) },
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressWaiting, "model says waiting but no dependent runs", "", "")
			},
		}

		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps)
		wireKickAndNotify(sess)
		sess.getOrCreateGoalStore().Set("do not strand on empty wait", time.Now())
		// Pre-load TurnsSinceEval so turn 1 triggers evaluation.
		ps, _ := sess.getOrCreateGoalStore().PersistState()
		ps.TurnsSinceEval = goal.ProgressCheckPeriodicTurns - 1
		sess.getOrCreateGoalStore().RestoreState(ps)

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		if got := len(evalAdapter.Requests()); got != 1 {
			t.Fatalf("classifier calls = %d, want 1", got)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
			t.Fatalf("goal status = %q, want complete (waiting without wake-pending dependents must not strand)", snap.Status)
		}
	})

	t.Run("waiting verdict on mutating continuation parks on owned job and resumes on notification", func(t *testing.T) {
		t.Parallel()
		mainSteps := []func(llm.Request) llm.Response{
			// Turn 1: mutating continuation ending loudly (so neither !progressed
			// nor quietYield triggers a pre-existing hold; only the classifier's
			// waiting verdict parks the goal).
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(writeFileCall("w1", "a.txt", "1")) },
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c1", "started job"))
			},
			// Turn 2 (notification turn after job wakes session): loud reply resumes goal.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c2", "handled job completion"))
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(req llm.Request) llm.Response {
				if !strings.Contains(req.Messages[1].Text(), "job_wait_classifier") {
					t.Errorf("classifier runtime_state missing live owned background shell")
				}
				return goalEvalResponse(goal.ProgressWaiting, "owned background job still running", "", "")
			},
		}

		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps)
		kicks := wireKickAndNotify(sess)
		seedRunningBackgroundJob(t, sess, "job_wait_classifier")
		sess.getOrCreateGoalStore().Set("wait for job via classifier", time.Now())
		// Pre-load TurnsSinceEval so turn 1 triggers the periodic classifier check.
		ps, _ := sess.getOrCreateGoalStore().PersistState()
		ps.TurnsSinceEval = goal.ProgressCheckPeriodicTurns - 1
		sess.getOrCreateGoalStore().RestoreState(ps)

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind continuation: %v", err)
		}
		if got := len(evalAdapter.Requests()); got != 1 {
			t.Fatalf("classifier calls = %d, want 1", got)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive || snap.Iterations != 1 {
			t.Fatalf("goal after waiting verdict = %+v, want active Iterations=1", snap)
		}
		if *kicks != 0 {
			t.Fatalf("kicks while parked on classifier waiting verdict = %d, want 0", *kicks)
		}

		// Deliver job notification: goal resumes via kick.
		sess.enqueueJobNotification(watchNotification("job_wait_classifier", "output_match: done"))
		if _, err := sess.ProcessInputKind(tripwireCtx(t), "", nil, EntryNotification); err != nil {
			t.Fatalf("ProcessInputKind notification: %v", err)
		}
		if *kicks != 1 {
			t.Fatalf("kicks after notification woke parked goal = %d, want 1", *kicks)
		}
	})

	t.Run("retarget during in-flight classifier call drops stale stalled verdict", func(t *testing.T) {
		t.Parallel()
		sess := armRetargetDuringAssessment(t, "old objective", "brand new objective")
		prompt, proceed, err := sess.evaluateDueGoalProgressAtContinuationStart(context.Background(), goal.Render("old objective"), false)
		if err != nil {
			t.Fatalf("evaluateDueGoalProgressAtContinuationStart: %v", err)
		}
		if !proceed {
			t.Fatalf("evaluateDueGoalProgressAtContinuationStart after concurrent retarget = (%q, %v), want to proceed", prompt, proceed)
		}
		if !sess.acceptContinuationInput(context.Background(), prompt, "retarget-drive") {
			t.Fatal("acceptContinuationInput after concurrent retarget = false, want the goal drive admitted")
		}
		if typed := typedGoalDeliveries(sess); len(typed) != 1 || typed[0] != goal.Render("brand new objective") {
			t.Fatalf("typed goal delivery after concurrent retarget = %q, want exactly the replacement objective's render", typed)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive || snap.Objective != "brand new objective" {
			t.Fatalf("goal after concurrent retarget = %+v, want active brand new objective", snap)
		}
	})

	t.Run("retarget during in-flight classifier call keeps a supplied nudge", func(t *testing.T) {
		t.Parallel()
		const nudge = "checkpoint-43-notes-attached-9c31f2"
		sess := armRetargetDuringAssessment(t, "old objective", "brand new objective")
		prompt, proceed, err := sess.evaluateDueGoalProgressAtContinuationStart(context.Background(), nudge, false)
		if err != nil {
			t.Fatalf("evaluateDueGoalProgressAtContinuationStart: %v", err)
		}
		if !proceed || prompt != nudge {
			t.Fatalf("supplied nudge after concurrent retarget = (%q, %v), want the nudge verbatim", prompt, proceed)
		}
		if !sess.acceptContinuationInput(context.Background(), prompt, "retarget-nudge") {
			t.Fatal("acceptContinuationInput after concurrent retarget = false, want the nudge admitted")
		}
		if typed := typedGoalDeliveries(sess); len(typed) != 1 || typed[0] != nudge {
			t.Fatalf("typed goal delivery after concurrent retarget = %q, want exactly the supplied nudge", typed)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive || snap.Objective != "brand new objective" {
			t.Fatalf("goal after concurrent retarget = %+v, want active brand new objective", snap)
		}
	})

	t.Run("drain gate does not call classifier when no prefetched verdict exists", func(t *testing.T) {
		t.Parallel()
		evalCalls := 0
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				evalCalls++
				return goalEvalResponse(goal.ProgressStalled, "should not be called from drain gate", "", "oob")
			},
		}
		sess, _ := newGoalClassifierSession(t, nil, evalSteps)
		store := sess.getOrCreateGoalStore()
		store.Set("stay non-blocking at gate", time.Now())
		for range goal.ProgressCheckNonMutatingTurns {
			store.RecordContinuation(false, time.Now())
		}
		if _, ok := sess.armGoalContinuation(false, true); !ok {
			t.Fatal("drain gate without prefetched verdict must keep goal active and leave check due")
		}
		if evalCalls != 0 {
			t.Fatalf("drain gate invoked classifier %d times out of band, want 0", evalCalls)
		}
		if _, due := store.DueEvaluation(); !due {
			t.Fatal("drain gate must mark EvalDue for the next admitted continuation")
		}
	})

	t.Run("mid-continuation goal retarget skips evaluation and folding for old continuation", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		target := filepath.Join(workDir, "retarget_loop.txt")
		if err := os.WriteFile(target, []byte("same"), 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		var sess *Session
		var retargetOnce sync.Once
		// Turn 1 (admitted for Goal A): triggers intra-turn loop detection (4x
		// identical read_file), then replaces the goal with Goal B mid-turn
		// before calling communicate. Turn 2 runs Goal B cleanly to completion.
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall("r1", target)) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall("r2", target)) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall("r3", target)) },
			func(llm.Request) llm.Response {
				retargetOnce.Do(func() {
					_, _ = sess.SetGoal(context.Background(), "replacement objective B")
				})
				return agenttest.ToolCallResponse(goalReadFileCall("r4", target))
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c1", "finished old turn"))
			},
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(updateGoalCall("ug1", "complete")) },
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c2", "finished new goal"))
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				t.Errorf("classifier must not evaluate Goal A's loop against replacement Goal B")
				return goalEvalResponse(goal.ProgressStalled, "wrongly stalled Goal B", "fix", "wrong_stall")
			},
		}
		enableLoop := true
		var evalAdapter *goalEvalDispatchAdapter
		sess, evalAdapter = newGoalClassifierSession(t, mainSteps, evalSteps, withDir(workDir), withConfig(SessionConfig{
			EnableLoopDetection: &enableLoop,
			LoopDetectionWindow: 4,
		}))
		sess.getOrCreateGoalStore().Set("original objective A", time.Now())

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		if got := len(evalAdapter.Requests()); got != 0 {
			t.Fatalf("classifier calls after mid-continuation retarget = %d, want 0", got)
		}
		snap := goalSnapshot(t, sess)
		if snap.Status != goal.StatusComplete || snap.Objective != "replacement objective B" || snap.Iterations != 0 {
			t.Fatalf("replacement goal = %+v, want complete replacement objective B with fresh Iterations=0", snap)
		}
	})
}

func TestGoalProgressClassifier_IntraTurnLoopDetectionTriggersImmediately(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	target := filepath.Join(workDir, "loop_target.txt")
	if err := os.WriteFile(target, []byte("same contents"), 0o644); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	// Repeat the exact same read_file call 4 times inside ONE continuation turn
	// with LoopDetectionWindow=4 so real runtime loop detection bumps
	// loopDetectionCount and triggers evaluation on Turn 1 (before the 3-turn
	// non-mutating or 8-turn periodic thresholds).
	mainSteps := []func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall("r1", target)) },
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall("r2", target)) },
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall("r3", target)) },
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall("r4", target)) },
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(communicateCall("c1", "finished turn 1"))
		},
		// Turn 2: complete the goal so the loop ends cleanly after verifying Turn 1.
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(updateGoalCall("ug1", "complete")) },
		func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c2", "done")) },
	}
	evalSteps := []func(llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			if !strings.Contains(req.Messages[1].Text(), "loop_detected_this_turn: true") {
				t.Errorf("expected loop_detected_this_turn: true in runtime_state")
			}
			return goalEvalResponse(goal.ProgressStalled, "loop detected in tool batch", "change tool arguments", "tool_loop")
		},
		func(llm.Request) llm.Response {
			return goalEvalResponse(goal.ProgressProgressing, "pivoted", "", "")
		},
	}
	enableLoop := true
	sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps, withDir(workDir), withConfig(SessionConfig{
		EnableLoopDetection: &enableLoop,
		LoopDetectionWindow: 4,
	}))
	sess.getOrCreateGoalStore().Set("stop looping", time.Now())

	if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind: %v", err)
	}
	if got := len(evalAdapter.Requests()); got < 1 {
		t.Fatalf("classifier calls after real intra-turn loop = %d, want >= 1 on turn 1", got)
	}
	if !strings.Contains(evalAdapter.Requests()[0].Messages[1].Text(), "goal_iterations: 1") {
		t.Fatalf("expected classifier to fire on iteration 1, got:\n%s", evalAdapter.Requests()[0].Messages[1].Text())
	}
	if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
		t.Fatalf("goal status = %q, want complete", snap.Status)
	}
}

func TestGoalProgressClassifier_InterruptibleAndRespectsQueuedFollowUp(t *testing.T) {
	t.Parallel()

	t.Run("InterruptClientMutation accepted during in-flight classifier call", func(t *testing.T) {
		t.Parallel()
		evalStarted := make(chan struct{})
		evalAdapter := &blockingEvalAdapter{
			name: "goal-eval",
			onComplete: func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				close(evalStarted)
				<-ctx.Done()
				return llm.Response{}, ctx.Err()
			},
		}
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c1", "step 1")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c2", "step 2")) },
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(communicateCall("c3", "step 3")) },
		}
		client := llm.NewClient()
		client.Register(newFakeAdapter("openai", mainSteps...))
		client.Register(evalAdapter)
		profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "goal-eval/model")
		sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()), withStateDir(t.TempDir()))
		if err := sess.ensureClientMutationStore(); err != nil {
			t.Fatalf("ensureClientMutationStore: %v", err)
		}
		sess.getOrCreateGoalStore().Set("interruptible goal", time.Now())

		rootCtx := context.Background()
		turnCtx, cancelTurn := context.WithCancel(rootCtx)
		defer cancelTurn()
		markedCtx := WithQueuedInputDrainOnInterrupt(turnCtx, rootCtx)

		type runResult struct {
			out string
			err error
		}
		done := make(chan runResult, 1)
		go func() {
			out, err := sess.ProcessInputKind(markedCtx, "continue", nil, EntryContinuation)
			done <- runResult{out: out, err: err}
		}()

		trip := tripwireCtx(t).Done()
		select {
		case <-evalStarted:
		case <-trip:
			t.Fatal("classifier call never started")
		}

		if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
			ClientMutationID: "stop-during-classifier",
		}, func() {
			cancelTurn()
		}); err != nil {
			t.Fatalf("InterruptClientMutation during classifier call failed: %v", err)
		}

		select {
		case res := <-done:
			if !errors.Is(res.err, context.Canceled) {
				t.Fatalf("ProcessInputKind err = %v, want context.Canceled", res.err)
			}
			if !strings.Contains(res.out, "step 3") {
				t.Fatalf("ProcessInputKind dropped prior turn's accepted reply on classifier cancel: out=%q", res.out)
			}
		case <-trip:
			t.Fatal("ProcessInputKind did not stop promptly when canceled during classifier call")
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive {
			t.Fatalf("goal status after user Stop during classifier = %q, want active", snap.Status)
		}
		if eval, ok := sess.getOrCreateGoalStore().EvaluationSnapshot(); ok && eval.StallIntervention != nil {
			t.Fatalf("canceled classifier call must not apply StallIntervention, got %+v", eval.StallIntervention)
		}
	})

	t.Run("queued follow-up during in-flight classifier runs before next continuation and prevents stale block", func(t *testing.T) {
		t.Parallel()
		evalStarted := make(chan struct{})
		releaseEval := make(chan struct{})
		var evalCall int
		var secondEvalSawFollowUp bool
		evalAdapter := &blockingEvalAdapter{
			name: "goal-eval",
			onComplete: func(_ context.Context, req llm.Request) (llm.Response, error) {
				evalCall++
				if evalCall == 1 {
					close(evalStarted)
					<-releaseEval
					// Pre-arrival history looked stalled after an earlier intervention;
					// if applied despite the queued follow-up, this would terminate the goal.
					return goalEvalResponse(goal.ProgressStalled, "missing build prereq", "", "missing_prereq"), nil
				}
				if strings.Contains(req.Messages[1].Text(), "urgent_user_followup_99") {
					secondEvalSawFollowUp = true
				}
				return goalEvalResponse(goal.ProgressProgressing, "user supplied build prereq", "", ""), nil
			},
		}
		var followUpRanBeforeContinuation bool
		mainSteps := []func(llm.Request) llm.Response{
			// Turn 1: queued user follow-up arrives while classifier call 1 is in flight
			// and must run before any continuation, with the goal still active.
			func(req llm.Request) llm.Response {
				for _, m := range req.Messages {
					if strings.Contains(m.Text(), "urgent_user_followup_99") {
						followUpRanBeforeContinuation = true
					}
				}
				return agenttest.ToolCallResponse(communicateCall("c_fu", "received prereq"))
			},
			// Turn 2: resumed continuation runs after classifier call 2 sees the follow-up.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(updateGoalCall("ug1", "complete"))
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_done", "completed with prereq"))
			},
		}
		client := llm.NewClient()
		client.Register(newFakeAdapter("openai", mainSteps...))
		client.Register(evalAdapter)
		profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "goal-eval/model")
		sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()))
		store := sess.getOrCreateGoalStore()
		store.Set("respect queued input", time.Now())
		// Pre-load an existing intervention + EvalDue so applying a stalled verdict
		// would immediately block the goal.
		store.RecordContinuation(false, time.Now())
		store.ApplyProgressAssessment(goal.ProgressVerdict{
			Status:        goal.ProgressStalled,
			Evidence:      "missing build prereq",
			NextStep:      "ask user for prereq",
			ImpedimentKey: "missing_prereq",
		}, time.Now())
		store.RecordContinuation(false, time.Now())

		tripCtx := tripwireCtx(t)
		done := make(chan error, 1)
		go func() {
			_, err := sess.ProcessInputKind(tripCtx, "continue", nil, EntryContinuation)
			done <- err
		}()

		select {
		case <-evalStarted:
		case <-tripCtx.Done():
			t.Fatal("classifier call never started")
		}

		if err := sess.Enqueue(context.Background(), "urgent_user_followup_99"); err != nil {
			t.Fatalf("Enqueue during classifier: %v", err)
		}
		close(releaseEval)

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("ProcessInputKind: %v", err)
			}
		case <-tripCtx.Done():
			t.Fatal("ProcessInputKind timed out")
		}
		if !followUpRanBeforeContinuation {
			t.Fatal("queued user follow-up arriving during classifier call did not run first")
		}
		if !secondEvalSawFollowUp {
			t.Fatal("follow-up evaluation after queued user input did not see urgent_user_followup_99")
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
			t.Fatalf("goal status = %q, want complete (stale stalled verdict during queued follow-up must not block)", snap.Status)
		}
	})

	t.Run("observer handoff yield evaluates while interruptible and drain gate never calls classifier", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		target := filepath.Join(workDir, "obs.txt")
		if err := os.WriteFile(target, []byte("obs"), 0o644); err != nil {
			t.Fatalf("write fixture: %v", err)
		}
		evalStarted := make(chan struct{})
		evalAdapter := &blockingEvalAdapter{
			name: "goal-eval",
			onComplete: func(ctx context.Context, _ llm.Request) (llm.Response, error) {
				close(evalStarted)
				<-ctx.Done()
				return llm.Response{}, ctx.Err()
			},
		}
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response { return agenttest.ToolCallResponse(goalReadFileCall("r1", target)) },
		}
		client := llm.NewClient()
		client.Register(newFakeAdapter("openai", mainSteps...))
		client.Register(evalAdapter)
		profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "goal-eval/model")
		sess := newSession(t, withClient(client), withProfile(profile), withDir(workDir), withStateDir(t.TempDir()))
		if err := sess.ensureClientMutationStore(); err != nil {
			t.Fatalf("ensureClientMutationStore: %v", err)
		}
		store := sess.getOrCreateGoalStore()
		store.Set("observer handoff goal", time.Now())
		// Pre-load 2 non-mutating turns so the next continuation (turn 3, exiting
		// via observer handoff) triggers progress evaluation.
		store.RecordContinuation(false, time.Now())
		store.RecordContinuation(false, time.Now())

		rootCtx := context.Background()
		turnCtx, cancelTurn := context.WithCancel(rootCtx)
		defer cancelTurn()
		faultCtx := context.WithValue(
			WithQueuedInputDrainOnInterrupt(turnCtx, rootCtx),
			sessionLifecycleFaultsKey{},
			map[string]error{"yield_observer": errors.New("observer yield")},
		)

		done := make(chan error, 1)
		go func() {
			_, err := sess.ProcessInputKind(faultCtx, "continue", nil, EntryContinuation)
			done <- err
		}()

		trip := tripwireCtx(t).Done()
		select {
		case <-evalStarted:
		case <-trip:
			t.Fatal("classifier call never started on observer handoff exit")
		}

		if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
			ClientMutationID: "stop-during-observer-eval",
		}, func() {
			cancelTurn()
		}); err != nil {
			t.Fatalf("InterruptClientMutation during observer-handoff classifier call failed: %v", err)
		}

		select {
		case runErr := <-done:
			if !errors.Is(runErr, context.Canceled) {
				t.Fatalf("ProcessInputKind err = %v, want context.Canceled", runErr)
			}
		case <-trip:
			t.Fatal("ProcessInputKind did not stop promptly when canceled during observer-handoff classifier call")
		}
	})

	t.Run("PostToolBatch exit 2 skips classifier and stops automatic goal re-arming", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		probe := filepath.Join(workDir, "probe.txt")
		if err := os.WriteFile(probe, []byte("probe data\n"), 0o600); err != nil {
			t.Fatalf("write probe: %v", err)
		}
		blockFlag := filepath.Join(workDir, "keep_blocking.flag")
		if err := os.WriteFile(blockFlag, []byte("1"), 0o600); err != nil {
			t.Fatalf("write block flag: %v", err)
		}
		hookCmd := fmt.Sprintf(`if [ -f %q ]; then echo "batch blocked for review" >&2; exit 2; fi`, blockFlag)
		hooksJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PostToolBatch": []any{
					map[string]any{"hooks": []any{map[string]any{"type": "command", "command": hookCmd}}},
				},
			},
		})
		if err != nil {
			t.Fatalf("encode hooks.json: %v", err)
		}
		pluginDir := writePluginHooks(t, "post-tool-batch-goal-plugin", string(hooksJSON))

		var mainCalls int
		mainSteps := []func(llm.Request) llm.Response{
			// Continuation 3: calls read_file; PostToolBatch exits 2 and stops the
			// input without calling the classifier or re-arming an infinite loop.
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(goalReadFileCall("pb1", probe))
			},
			// User later clears the review gate and resumes: the still-due check runs.
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(goalReadFileCall("pb2", probe))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(communicateCall("c_pb2", "checked after resume"))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(updateGoalCall("pb_done", "complete"))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(communicateCall("c_pb3", "all done"))
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressProgressing, "continuing after hook stop", "", "")
			},
		}
		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps, withDir(workDir), withConfig(SessionConfig{
			StateDir:   t.TempDir(),
			PluginDirs: []string{pluginDir},
			testOnly:   testConfig{skipGitSnapshot: true},
		}))
		if sess.hookRunner == nil {
			t.Fatal("test setup: PostToolBatch hook did not reach hook runner")
		}
		store := sess.getOrCreateGoalStore()
		store.Set("post-tool-batch goal", time.Now())
		// Pre-load 2 non-mutating continuations so continuation 3 is due for evaluation.
		store.RecordContinuation(false, time.Now())
		store.RecordContinuation(false, time.Now())

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind(blocked): %v", err)
		}
		if mainCalls != 1 {
			t.Fatalf("main model calls after persistent PostToolBatch exit 2 = %d, want 1 (must stop re-arming)", mainCalls)
		}
		if got := len(evalAdapter.Requests()); got != 0 {
			t.Fatalf("classifier ran %d time(s) on PostToolBatch exit-2 stopped turn, want 0", got)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive {
			t.Fatalf("goal status after hook stop = %q, want active so user can resume", snap.Status)
		}

		// Clear the hook gate and resume the active goal: the due check runs now.
		if err := os.Remove(blockFlag); err != nil {
			t.Fatalf("remove block flag: %v", err)
		}
		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind(resumed): %v", err)
		}
		if got := len(evalAdapter.Requests()); got != 1 {
			t.Fatalf("total classifier calls after resume = %d, want 1", got)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
			t.Fatalf("goal status after resume = %q, want complete", snap.Status)
		}
	})

	t.Run("PostToolBatch exit 2 with communicate skips classifier, preserves reply, and stops re-arming", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		probe := filepath.Join(workDir, "probe.txt")
		if err := os.WriteFile(probe, []byte("probe data\n"), 0o600); err != nil {
			t.Fatalf("write probe: %v", err)
		}
		blockFlag := filepath.Join(workDir, "keep_blocking_comm.flag")
		if err := os.WriteFile(blockFlag, []byte("1"), 0o600); err != nil {
			t.Fatalf("write block flag: %v", err)
		}
		hookCmd := fmt.Sprintf(`if [ -f %q ]; then echo "batch blocked with communicate" >&2; exit 2; fi`, blockFlag)
		hooksJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"PostToolBatch": []any{
					map[string]any{"hooks": []any{map[string]any{"type": "command", "command": hookCmd}}},
				},
			},
		})
		if err != nil {
			t.Fatalf("encode hooks.json: %v", err)
		}
		pluginDir := writePluginHooks(t, "post-tool-batch-comm-goal-plugin", string(hooksJSON))

		var mainCalls int
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(goalReadFileCall("pbc1", probe), communicateCall("c_pbc1", "preserved_batch_reply_99"))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(communicateCall("c_pbc2", "after resume"))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(updateGoalCall("pbc_done", "complete"))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(communicateCall("c_pbc3", "done"))
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressProgressing, "continuing after batch+comm hook stop", "", "")
			},
		}
		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps, withDir(workDir), withConfig(SessionConfig{
			StateDir:   t.TempDir(),
			PluginDirs: []string{pluginDir},
			testOnly:   testConfig{skipGitSnapshot: true},
		}))
		store := sess.getOrCreateGoalStore()
		store.Set("post-tool-batch communicate goal", time.Now())
		store.RecordContinuation(false, time.Now())
		store.RecordContinuation(false, time.Now())

		out, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation)
		if err != nil {
			t.Fatalf("ProcessInputKind(blocked): %v", err)
		}
		if !strings.Contains(out, "preserved_batch_reply_99") {
			t.Fatalf("accepted reply lost when PostToolBatch exited 2, output=%q", out)
		}
		if mainCalls != 1 {
			t.Fatalf("main model calls after PostToolBatch+communicate exit 2 = %d, want 1 (must stop re-arming)", mainCalls)
		}
		if got := len(evalAdapter.Requests()); got != 0 {
			t.Fatalf("classifier ran %d time(s) on PostToolBatch+communicate stopped turn, want 0", got)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive {
			t.Fatalf("goal status = %q, want active so user can resume", snap.Status)
		}

		if err := os.Remove(blockFlag); err != nil {
			t.Fatalf("remove block flag: %v", err)
		}
		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind(resumed): %v", err)
		}
		if got := len(evalAdapter.Requests()); got != 1 {
			t.Fatalf("total classifier calls after resume = %d, want 1", got)
		}
	})

	t.Run("Stop hook continue false skips classifier, preserves replacement reply, and stops re-arming", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		blockFlag := filepath.Join(workDir, "keep_stopping.flag")
		if err := os.WriteFile(blockFlag, []byte("1"), 0o600); err != nil {
			t.Fatalf("write block flag: %v", err)
		}
		hookCmd := fmt.Sprintf(`if [ -f %q ]; then printf '%%s' '{"continue":false,"stopReason":"stop_hook_replacement_77"}'; fi`, blockFlag)
		hooksJSON, err := json.Marshal(map[string]any{
			"hooks": map[string]any{
				"Stop": []any{
					map[string]any{"hooks": []any{map[string]any{"type": "command", "command": hookCmd}}},
				},
			},
		})
		if err != nil {
			t.Fatalf("encode hooks.json: %v", err)
		}
		pluginDir := writePluginHooks(t, "stop-continue-false-goal-plugin", string(hooksJSON))

		var mainCalls int
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(communicateCall("c_st1", "vetoed_reply"))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(communicateCall("c_st2", "after resume"))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(updateGoalCall("st_done", "complete"))
			},
			func(llm.Request) llm.Response {
				mainCalls++
				return agenttest.ToolCallResponse(communicateCall("c_st3", "done"))
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressProgressing, "continuing after stop hook", "", "")
			},
		}
		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps, withDir(workDir), withConfig(SessionConfig{
			StateDir:   t.TempDir(),
			PluginDirs: []string{pluginDir},
			testOnly:   testConfig{skipGitSnapshot: true},
		}))
		store := sess.getOrCreateGoalStore()
		store.Set("stop hook goal", time.Now())
		store.RecordContinuation(false, time.Now())
		store.RecordContinuation(false, time.Now())

		out, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation)
		if err != nil {
			t.Fatalf("ProcessInputKind(stopped): %v", err)
		}
		if !strings.Contains(out, "stop_hook_replacement_77") {
			t.Fatalf("Stop hook replacement reply lost, output=%q", out)
		}
		if mainCalls != 1 {
			t.Fatalf("main model calls after persistent Stop continue:false = %d, want 1 (must stop re-arming)", mainCalls)
		}
		if got := len(evalAdapter.Requests()); got != 0 {
			t.Fatalf("classifier ran %d time(s) on Stop continue:false turn, want 0", got)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusActive {
			t.Fatalf("goal status = %q, want active so user can resume", snap.Status)
		}

		if err := os.Remove(blockFlag); err != nil {
			t.Fatalf("remove block flag: %v", err)
		}
		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind(resumed): %v", err)
		}
		if got := len(evalAdapter.Requests()); got != 1 {
			t.Fatalf("total classifier calls after resume = %d, want 1", got)
		}
	})

	t.Run("mid-batch completed job notification yields without running classifier first", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		probe := filepath.Join(workDir, "probe.txt")
		if err := os.WriteFile(probe, []byte("probe data\n"), 0o600); err != nil {
			t.Fatalf("write probe: %v", err)
		}
		var sess *Session
		var evalAdapter *goalEvalDispatchAdapter
		var evalCountAtNotification int
		mainSteps := []func(llm.Request) llm.Response{
			// Continuation 3 (due for eval): queues a job completion while the tool batch
			// runs so the tool boundary yields early to deliver the notification.
			func(llm.Request) llm.Response {
				enqueueCompletedJobNotification(t, sess, "bg-build-77")
				return agenttest.ToolCallResponse(goalReadFileCall("nb1", probe))
			},
			// EntryNotification turn: must run immediately with 0 classifier calls so far.
			func(llm.Request) llm.Response {
				evalCountAtNotification = len(evalAdapter.Requests())
				return agenttest.ToolCallResponse(communicateCall("c_nb1", "saw bg-build-77"))
			},
			// Deferred continuation: finishes cleanly so the still-due check runs with the
			// delivered build notification visible in history.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_nb2", "continuing with build result"))
			},
			// Complete goal.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(updateGoalCall("nb_done", "complete"))
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_nb3", "done"))
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(req llm.Request) llm.Response {
				if !strings.Contains(req.Messages[1].Text(), "bg-build-77") {
					t.Errorf("classifier prompt after notification delivery missing bg-build-77")
				}
				return goalEvalResponse(goal.ProgressProgressing, "acted on bg-build-77 result", "", "")
			},
		}
		sess, evalAdapter = newGoalClassifierSession(t, mainSteps, evalSteps, withDir(workDir))
		store := sess.getOrCreateGoalStore()
		store.Set("background build goal", time.Now())
		store.RecordContinuation(false, time.Now())
		store.RecordContinuation(false, time.Now())

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		if evalCountAtNotification != 0 {
			t.Fatalf("classifier ran %d time(s) before yielding to pending job notification, want 0", evalCountAtNotification)
		}
		if got := len(evalAdapter.Requests()); got != 1 {
			t.Fatalf("total classifier calls = %d, want 1 (evaluated after notification delivery)", got)
		}
	})

	t.Run("recurring mid-batch timer notifications still evaluate and block stalled goal", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		probe := filepath.Join(workDir, "probe.txt")
		if err := os.WriteFile(probe, []byte("probe data\n"), 0o600); err != nil {
			t.Fatalf("write probe: %v", err)
		}
		var sess *Session
		var contAttempt int
		var mainSteps []func(llm.Request) llm.Response
		// Each continuation attempt runs a read_file while a recurring timer
		// notification lands during the batch (yielding early via peekNotifications).
		// Notifications must deliver first on every handoff, yet EvalDue must fire
		// before the next admitted continuation starts more work and block after
		// persistent stall.
		for i := range 6 {
			idx := i
			mainSteps = append(mainSteps,
				func(llm.Request) llm.Response {
					contAttempt++
					enqueueCompletedJobNotification(t, sess, fmt.Sprintf("watch-timer-%d", idx))
					return agenttest.ToolCallResponse(goalReadFileCall(fmt.Sprintf("rt_%d", idx), probe))
				},
				func(llm.Request) llm.Response {
					return agenttest.ToolCallResponse(communicateCall(fmt.Sprintf("rt_n_%d", idx), "timer noted"))
				},
			)
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressStalled, "repeating stalled build across timer ticks", "change build flags", "timer_build_loop")
			},
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressStalled, "build still stalled after intervention", "", "timer_build_loop")
			},
		}
		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps, withDir(workDir))
		sess.getOrCreateGoalStore().Set("troubleshoot build under recurring timer", time.Now())

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusBlocked {
			t.Fatalf("goal status = %q (attempts=%d), want blocked under recurring mid-batch notifications", snap.Status, contAttempt)
		}
		if got := len(evalAdapter.Requests()); got != 2 {
			t.Fatalf("classifier calls = %d, want 2 (intervene then block)", got)
		}
		if contAttempt != goal.ProgressCheckNonMutatingTurns+1 {
			t.Fatalf("continuation attempts = %d, want %d (must block before starting attempt 5)", contAttempt, goal.ProgressCheckNonMutatingTurns+1)
		}
	})

	t.Run("one-shot post-reply notification does not livelock due progress check", func(t *testing.T) {
		t.Parallel()
		mainSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(updateGoalCall("os_done", "complete"))
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_os", "completed"))
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressProgressing, "progressing in one-shot run", "", "")
			},
		}
		sess, evalAdapter := newGoalClassifierSession(t, mainSteps, evalSteps, withConfig(SessionConfig{
			TurnEndsProcess: true,
			testOnly:        testConfig{skipGitSnapshot: true},
		}))
		store := sess.getOrCreateGoalStore()
		store.Set("one-shot resumed goal", time.Now())
		for range goal.ProgressCheckNonMutatingTurns {
			store.RecordContinuation(false, time.Now())
		}
		// Simulate one-shot post-reply state: terminal communicate accepted and a
		// background job completion queued for the outer DrainJobTree (not inline drain).
		sess.acceptTerminalCommunicate()
		enqueueCompletedJobNotification(t, sess, "oneshot-bg-1")

		if _, proceed, err := sess.evaluateDueGoalProgressAtContinuationStart(tripwireCtx(t), "continue", false); err != nil || !proceed {
			t.Fatalf("evaluateDueGoalProgressAtContinuationStart = (proceed=%v, err=%v), want proceed=true (inline drain does not consume post-reply one-shot notifications)", proceed, err)
		}
		// Re-arm EvalDue and drive full ProcessInputKind to prove no inline livelock
		// and that the post-reply notification remains owned by the outer job drain.
		for range goal.ProgressCheckNonMutatingTurns {
			store.RecordContinuation(false, time.Now())
		}
		evalAdapter.mu.Lock()
		evalAdapter.steps = append(evalAdapter.steps, func(llm.Request) llm.Response {
			return goalEvalResponse(goal.ProgressProgressing, "progressing in ProcessInputKind", "", "")
		})
		evalAdapter.mu.Unlock()
		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
			t.Fatalf("goal status = %q, want complete", snap.Status)
		}
		if sess.peekNotifications() == 0 {
			t.Fatal("post-reply one-shot notification was unexpectedly consumed by inline drain")
		}
	})

	t.Run("routine job_watch progress ticks do not starve due goal progress check", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				// Another routine watch progress tick arrives while the classifier is in flight.
				sess.enqueueJobNotification(watchNotification("bg-verbose-build", "progress: compiling 43/100"))
				return goalEvalResponse(goal.ProgressProgressing, "making edits while build runs", "", "")
			},
		}
		var evalAdapter *goalEvalDispatchAdapter
		sess, evalAdapter = newGoalClassifierSession(t, nil, evalSteps)
		store := sess.getOrCreateGoalStore()
		store.Set("edit while watching verbose build", time.Now())
		for range goal.ProgressCheckNonMutatingTurns {
			store.RecordContinuation(false, time.Now())
		}
		// A routine watch progress tick is already queued when the continuation starts.
		sess.enqueueJobNotification(watchNotification("bg-verbose-build", "progress: compiling 42/100"))

		_, proceed, err := sess.evaluateDueGoalProgressAtContinuationStart(tripwireCtx(t), "continue", false)
		if err != nil {
			t.Fatalf("evaluateDueGoalProgressAtContinuationStart: %v", err)
		}
		if !proceed {
			t.Fatal("routine job_watch progress ticks starved continuation progress check (proceed=false, want true)")
		}
		if got := len(evalAdapter.Requests()); got != 1 {
			t.Fatalf("classifier calls = %d, want 1", got)
		}
		if _, due := store.DueEvaluation(); due {
			t.Fatal("EvalDue remained true after settling assessment under routine watch ticks")
		}
	})

	t.Run("terminal job completion during in-flight classifier defers stale stalled verdict", func(t *testing.T) {
		t.Parallel()
		evalStarted := make(chan struct{})
		releaseEval := make(chan struct{})
		var evalCall int
		var secondEvalSawCompletion bool
		evalAdapter := &blockingEvalAdapter{
			name: "goal-eval",
			onComplete: func(_ context.Context, req llm.Request) (llm.Response, error) {
				evalCall++
				if evalCall == 1 {
					close(evalStarted)
					<-releaseEval
					return goalEvalResponse(goal.ProgressStalled, "build still missing output", "", "waiting_build"), nil
				}
				if strings.Contains(req.Messages[1].Text(), "bg-build-finished-88") {
					secondEvalSawCompletion = true
				}
				return goalEvalResponse(goal.ProgressProgressing, "build completed and delivered", "", ""), nil
			},
		}
		mainSteps := []func(llm.Request) llm.Response{
			// EntryNotification turn delivers the completed job before the resumed continuation.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_tc1", "saw bg-build-finished-88"))
			},
			// Resumed continuation completes the goal after classifier #2 sees the completion.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(updateGoalCall("tc_done", "complete"))
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_tc2", "done"))
			},
		}
		client := llm.NewClient()
		client.Register(newFakeAdapter("openai", mainSteps...))
		client.Register(evalAdapter)
		profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "goal-eval/model")
		sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()))
		store := sess.getOrCreateGoalStore()
		store.Set("wait for build completion", time.Now())
		store.RecordContinuation(false, time.Now())
		store.ApplyProgressAssessment(goal.ProgressVerdict{
			Status:        goal.ProgressStalled,
			Evidence:      "build still missing output",
			NextStep:      "check build",
			ImpedimentKey: "waiting_build",
		}, time.Now())
		store.RecordContinuation(false, time.Now())

		tripCtx := tripwireCtx(t)
		done := make(chan error, 1)
		go func() {
			_, err := sess.ProcessInputKind(tripCtx, "continue", nil, EntryContinuation)
			done <- err
		}()

		select {
		case <-evalStarted:
		case <-tripCtx.Done():
			t.Fatal("classifier call never started")
		}
		enqueueCompletedJobNotification(t, sess, "bg-build-finished-88")
		close(releaseEval)

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("ProcessInputKind: %v", err)
			}
		case <-tripCtx.Done():
			t.Fatal("ProcessInputKind timed out")
		}
		if !secondEvalSawCompletion {
			t.Fatal("second evaluation after terminal job delivery did not see bg-build-finished-88")
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
			t.Fatalf("goal status = %q, want complete (terminal completion during classifier must defer stale block)", snap.Status)
		}
	})

	t.Run("direct delegate attention report during in-flight classifier defers stale stalled verdict", func(t *testing.T) {
		t.Parallel()
		evalStarted := make(chan struct{})
		releaseEval := make(chan struct{})
		var evalCall int
		var secondEvalSawDelegate bool
		evalAdapter := &blockingEvalAdapter{
			name: "goal-eval",
			onComplete: func(_ context.Context, req llm.Request) (llm.Response, error) {
				evalCall++
				if evalCall == 1 {
					close(evalStarted)
					<-releaseEval
					return goalEvalResponse(goal.ProgressStalled, "missing root cause diagnosis", "", "missing_diagnosis"), nil
				}
				if strings.Contains(req.Messages[1].Text(), "DELEGATE_DIAGNOSIS_SENTINEL_42") {
					secondEvalSawDelegate = true
				}
				return goalEvalResponse(goal.ProgressProgressing, "delegate supplied diagnosis", "", ""), nil
			},
		}
		mainSteps := []func(llm.Request) llm.Response{
			// EntryNotification turn presents the direct-delegate report before resumption.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_da1", "reviewed delegate diagnosis"))
			},
			// Resumed continuation completes the goal after classifier #2 sees the report.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(updateGoalCall("da_done", "complete"))
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_da2", "done"))
			},
		}
		client := llm.NewClient()
		client.Register(newFakeAdapter("openai", mainSteps...))
		client.Register(evalAdapter)
		profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "goal-eval/model")
		sess := newSession(t, withClient(client), withProfile(profile), withDir(t.TempDir()), withStateDir(t.TempDir()))
		store := sess.getOrCreateGoalStore()
		store.Set("fix bug with delegate investigation", time.Now())
		store.RecordContinuation(false, time.Now())
		store.ApplyProgressAssessment(goal.ProgressVerdict{
			Status:        goal.ProgressStalled,
			Evidence:      "missing root cause diagnosis",
			NextStep:      "wait for delegate diagnosis",
			ImpedimentKey: "missing_diagnosis",
		}, time.Now())
		store.RecordContinuation(false, time.Now())

		tripCtx := tripwireCtx(t)
		done := make(chan error, 1)
		go func() {
			_, err := sess.ProcessInputKind(tripCtx, "continue", nil, EntryContinuation)
			done <- err
		}()

		select {
		case <-evalStarted:
		case <-tripCtx.Done():
			t.Fatal("classifier call never started")
		}
		const attentionID = "delegate:dlg_investigator/delivery/1"
		if _, err := sess.appendDelegateNotificationDurably(attentionID, `<delegate-notification delegate_id="dlg_investigator" kind="report">DELEGATE_DIAGNOSIS_SENTINEL_42</delegate-notification>`); err != nil {
			t.Fatalf("appendDelegateNotificationDurably: %v", err)
		}
		if err := sess.armDelegateAttention(attentionID); err != nil {
			t.Fatalf("armDelegateAttention: %v", err)
		}
		close(releaseEval)

		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("ProcessInputKind: %v", err)
			}
		case <-tripCtx.Done():
			t.Fatal("ProcessInputKind timed out")
		}
		if !secondEvalSawDelegate {
			t.Fatal("second evaluation after delegate attention delivery did not see DELEGATE_DIAGNOSIS_SENTINEL_42")
		}
		if snap := goalSnapshot(t, sess); snap.Status != goal.StatusComplete {
			t.Fatalf("goal status = %q, want complete (delegate report arriving during classifier must defer stale block)", snap.Status)
		}
	})

	t.Run("queued follow-up already pending at continuation boundary skips classifier", func(t *testing.T) {
		t.Parallel()
		var sess *Session
		var evalAdapter *goalEvalDispatchAdapter
		var evalCountAtFollowUp int
		mainSteps := []func(llm.Request) llm.Response{
			// Continuation 3 (due for eval): user queues a follow-up before the turn ends.
			func(llm.Request) llm.Response {
				if err := sess.Enqueue(context.Background(), "user_followup_before_boundary"); err != nil {
					t.Errorf("Enqueue: %v", err)
				}
				return agenttest.ToolCallResponse(communicateCall("c_q1", "finishing cont 3"))
			},
			// Queued user follow-up runs immediately without waiting on a discarded classifier call.
			func(llm.Request) llm.Response {
				evalCountAtFollowUp = len(evalAdapter.Requests())
				return agenttest.ToolCallResponse(communicateCall("c_q2", "answered follow-up"))
			},
			// Continuation 4: runs after follow-up and triggers the still-due progress check.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_q3", "cont 4"))
			},
			// Continuation 5: completes the goal.
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(updateGoalCall("q_done", "complete"))
			},
			func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(communicateCall("c_q4", "done"))
			},
		}
		evalSteps := []func(llm.Request) llm.Response{
			func(llm.Request) llm.Response {
				return goalEvalResponse(goal.ProgressProgressing, "progressing after follow-up", "", "")
			},
		}
		sess, evalAdapter = newGoalClassifierSession(t, mainSteps, evalSteps)
		store := sess.getOrCreateGoalStore()
		store.Set("queued followup skip goal", time.Now())
		store.RecordContinuation(false, time.Now())
		store.RecordContinuation(false, time.Now())

		if _, err := sess.ProcessInputKind(tripwireCtx(t), "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("ProcessInputKind: %v", err)
		}
		if evalCountAtFollowUp != 0 {
			t.Fatalf("classifier ran %d time(s) despite queued user follow-up at boundary, want 0", evalCountAtFollowUp)
		}
		if got := len(evalAdapter.Requests()); got != 1 {
			t.Fatalf("total classifier calls = %d, want 1 (deferred to continuation after follow-up)", got)
		}
	})
}

type blockingEvalAdapter struct {
	name       string
	onComplete func(context.Context, llm.Request) (llm.Response, error)
}

func (a *blockingEvalAdapter) Name() string { return a.name }
func (a *blockingEvalAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	if isSessionNamerRequest(req) {
		return llm.Response{
			Model:   "eval-model",
			Message: llm.Assistant(`{"name":"Test Goal Session"}`),
			Finish:  llm.FinishReason{Reason: llm.FinishReasonStop},
		}, nil
	}
	return a.onComplete(ctx, req)
}
func (a *blockingEvalAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, errors.New("streaming not implemented")
}

type failingAdapter struct {
	name string
	err  error
}

func (a *failingAdapter) Name() string { return a.name }
func (a *failingAdapter) Complete(context.Context, llm.Request) (llm.Response, error) {
	return llm.Response{}, a.err
}
func (a *failingAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, a.err
}
