package schema

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/llm"
)

func TestNewTurnFieldsRoundTripAndStayInKeyOrder(t *testing.T) {
	ordinal := uint64(7)
	tests := []struct {
		name     string
		turn     Turn
		wantJSON string
	}{
		{
			name: "new_turn_fields",
			turn: Turn{
				Communicate:     &CommunicateInfo{CallID: "c1", EndTurn: true, Message: "hi"},
				Completion:      &TurnCompletionInfo{Status: TurnInterrupted, CompletedAt: time.Unix(5, 0).UTC(), DurationMS: 12},
				Format:          TurnFormatIdentity,
				Kind:            TurnCompletion,
				Message:         llm.Message{Role: llm.RoleUser},
				Model:           "gpt-5.4",
				Notice:          &NoticeInfo{Kind: NoticeGoalEnded, GoalEnded: &GoalEndedNotice{Status: "complete", Iterations: 2}},
				OriginalOrdinal: &ordinal,
				RoundID:         "r_1",
				Timestamp:       time.Unix(4, 0).UTC(),
				TurnID:          "t_1",
				TurnKind:        TurnSpanExecution,
			},
			wantJSON: `"turn_id":"t_1"`,
		},
		{
			name:     "attempt_group_id",
			turn:     Turn{Kind: TurnAssistant, AttemptGroupID: "ag_test"},
			wantJSON: `"attempt_group_id":"ag_test"`,
		},
		{
			name:     "quiet_companion",
			turn:     Turn{Kind: TurnAssistant, QuietCompanion: true},
			wantJSON: `"quiet_companion":true`,
		},
		{
			name:     "quiet_yield",
			turn:     Turn{Kind: TurnAssistant, QuietYield: true},
			wantJSON: `"quiet_yield":true`,
		},
		{
			name:     "response_endpoint",
			turn:     Turn{Kind: TurnAssistant, ResponseEndpoint: "https://provider.test/v1/responses"},
			wantJSON: `"response_endpoint":"https://provider.test/v1/responses"`,
		},
		{
			name:     "response_endpoint_family",
			turn:     Turn{Kind: TurnAssistant, ResponseEndpointFamily: "responses"},
			wantJSON: `"response_endpoint_family":"responses"`,
		},
		{
			name:     "response_finish_reason",
			turn:     Turn{Kind: TurnAssistant, ResponseFinishReason: llm.FinishReasonLength},
			wantJSON: `"response_finish_reason":"length"`,
		},
		{
			name:     "response_protocol",
			turn:     Turn{Kind: TurnAssistant, ResponseProtocol: "openai-responses"},
			wantJSON: `"response_protocol":"openai-responses"`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(tc.turn)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(data), tc.wantJSON) {
				t.Fatalf("turn JSON = %s, want %s", data, tc.wantJSON)
			}
			var back Turn
			if err := json.Unmarshal(data, &back); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(back, tc.turn) {
				t.Fatalf("round trip = %+v, want %+v", back, tc.turn)
			}
			// The public line projection re-marshals through sorted maps and relies on
			// the struct's field order matching the sort.
			var keys map[string]json.RawMessage
			if err := json.Unmarshal(data, &keys); err != nil {
				t.Fatal(err)
			}
			sorted, err := json.Marshal(keys)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(sorted, data) {
				t.Fatalf("field order differs from key order:\n got %s\nwant %s", data, sorted)
			}
		})
	}
}

func TestNoticePayloadsRoundTrip(t *testing.T) {
	for _, notice := range []NoticeInfo{
		{Kind: NoticeToolRepair, ToolRepair: &ToolRepairNotice{ToolName: "read_file", CallID: "c1", Changes: []string{"renamed path"}}},
		{Kind: NoticeGoalEnded, GoalEnded: &GoalEndedNotice{Status: "blocked", Reason: "stuck", Iterations: 3}},
		{Kind: NoticeTurnLimit, TurnLimit: &TurnLimitNotice{MaxTurns: 4, MaxToolRoundsPerInput: 9}},
		{Kind: NoticeSkillActivated, SkillActivated: &SkillActivatedNotice{Name: "tdd"}},
		{Kind: NoticeApprovalDecision, ApprovalDecision: &ApprovalDecisionNotice{EscalationID: "esc_1", Approved: true, Tool: "write_file", Kind: "file_tool", DeniedPath: "/etc/hosts"}},
	} {
		data, err := json.Marshal(notice)
		if err != nil {
			t.Fatal(err)
		}
		var back NoticeInfo
		if err := json.Unmarshal(data, &back); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(back, notice) {
			t.Fatalf("round trip = %+v, want %+v", back, notice)
		}
	}
}

// Validate enforces NoticeInfo's own doc contract: exactly one payload,
// matching Kind. The read side (internal/apptranscript/notice.go) drops any
// mismatch silently, so the write side must refuse to record one.
func TestNoticeInfoValidate(t *testing.T) {
	valid := []NoticeInfo{
		{Kind: NoticeToolRepair, ToolRepair: &ToolRepairNotice{ToolName: "read_file"}},
		{Kind: NoticeGoalEnded, GoalEnded: &GoalEndedNotice{Status: "complete"}},
		{Kind: NoticeTurnLimit, TurnLimit: &TurnLimitNotice{MaxTurns: 4}},
		{Kind: NoticeSkillActivated, SkillActivated: &SkillActivatedNotice{Name: "tdd"}},
		{Kind: NoticeApprovalDecision, ApprovalDecision: &ApprovalDecisionNotice{EscalationID: "esc_1", Approved: true}},
	}
	for _, notice := range valid {
		if err := notice.Validate(); err != nil {
			t.Errorf("Validate(%+v) = %v, want nil", notice, err)
		}
	}
	invalid := []struct {
		name   string
		notice NoticeInfo
	}{
		{"zero payloads", NoticeInfo{Kind: NoticeGoalEnded}},
		{"two payloads", NoticeInfo{Kind: NoticeGoalEnded, GoalEnded: &GoalEndedNotice{Status: "complete"}, TurnLimit: &TurnLimitNotice{MaxTurns: 4}}},
		{"mismatched kind", NoticeInfo{Kind: NoticeGoalEnded, TurnLimit: &TurnLimitNotice{MaxTurns: 4}}},
		{"approval without its payload", NoticeInfo{Kind: NoticeApprovalDecision}},
		{"approval payload under another kind", NoticeInfo{Kind: NoticeGoalEnded, ApprovalDecision: &ApprovalDecisionNotice{EscalationID: "esc_1"}}},
	}
	for _, tc := range invalid {
		if err := tc.notice.Validate(); err == nil {
			t.Errorf("%s: Validate(%+v) = nil, want an error", tc.name, tc.notice)
		}
	}
}

func TestLegacyTurnCarriesNoIdentity(t *testing.T) {
	data, err := json.Marshal(NewTurn(TurnUserInput, llm.User("hi")))
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"format", "turn_id", "turn_kind", "round_id", "original_ordinal", "model", "completion", "communicate", "notice"} {
		if strings.Contains(string(data), `"`+key+`"`) {
			t.Fatalf("a turn without identity marshals %q: %s", key, data)
		}
	}
}

func TestTranscriptOnlyKinds(t *testing.T) {
	for _, kind := range []TurnKind{TurnCompletion, TurnReopen, TurnCommunicate, TurnNotice} {
		if !kind.TranscriptOnly() {
			t.Errorf("%s is not transcript-only", kind)
		}
	}
	for _, kind := range []TurnKind{TurnUserInput, TurnSteering, TurnAssistant, TurnTool, TurnToolResults, TurnSystem, TurnCheckpoint, TurnSummary, TurnModelSwitch, TurnFailure, TurnHookCompleted, TurnEnvironment, TurnNotesContext, TurnMemoryContext, TurnAttentionResolution} {
		if kind.TranscriptOnly() {
			t.Errorf("%s is transcript-only", kind)
		}
	}
}

// TestHarnessContextKindsAreClassified pins the predicate's true set and
// requires every TurnKind declared in the schema package to be on one side of
// it. A kind added to the schema without a decision fails here, so a new
// harness context kind cannot land while consumers still list the old set by
// hand.
func TestHarnessContextKindsAreClassified(t *testing.T) {
	want := map[TurnKind]bool{
		TurnEnvironment: true, TurnNotesContext: true, TurnMemoryContext: true,
		TurnUserInput: false, TurnSteering: false, TurnAssistant: false, TurnTool: false,
		TurnToolResults: false, TurnSystem: false, TurnCheckpoint: false, TurnSummary: false,
		TurnModelSwitch: false, TurnFailure: false, TurnHookCompleted: false,
		TurnAttentionResolution: false, TurnCompletion: false, TurnReopen: false,
		TurnCommunicate: false, TurnNotice: false,
	}
	for kind, classified := range want {
		if kind.HarnessContext() != classified {
			t.Errorf("HarnessContext(%s) = %t, want %t", kind, kind.HarnessContext(), classified)
		}
	}
	for _, kind := range declaredTurnKinds(t) {
		if _, ok := want[kind]; !ok {
			t.Errorf("TurnKind %s is declared in the schema package but not classified as harness context or not; add it here and to HarnessContext if the harness projects it as context", kind)
		}
	}
}

// declaredTurnKinds returns the value of every TurnKind constant declared in
// the schema package's non-test files, across every const block. Turn kinds
// declare their type and string value explicitly; a Turn-prefixed string
// constant without the type fails rather than escaping the classification.
func declaredTurnKinds(t *testing.T) []TurnKind {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read schema package: %v", err)
	}
	fset := token.NewFileSet()
	var kinds []TurnKind
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.CONST {
				continue
			}
			for _, spec := range gd.Specs {
				vs, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				if vs.Type == nil && len(vs.Names) == 1 && len(vs.Values) == 1 && strings.HasPrefix(vs.Names[0].Name, "Turn") {
					if lit, ok := vs.Values[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
						t.Fatalf("%s: Turn-prefixed constant %s declares no TurnKind type; declare it as Name TurnKind = \"VALUE\"", fset.Position(vs.Pos()), vs.Names[0].Name)
					}
				}
				isTurnKind := false
				var valueExpr ast.Expr
				if ident, ok := vs.Type.(*ast.Ident); ok && ident.Name == "TurnKind" {
					isTurnKind = true
				} else if vs.Type == nil && len(vs.Values) == 1 {
					// A bare TurnKind conversion is still a TurnKind constant.
					if call, ok := vs.Values[0].(*ast.CallExpr); ok && len(call.Args) == 1 {
						if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == "TurnKind" {
							isTurnKind = true
							valueExpr = call.Args[0]
						}
					}
				}
				if !isTurnKind {
					continue
				}
				if len(vs.Names) != 1 || len(vs.Values) != 1 {
					t.Fatalf("%s: TurnKind spec must declare exactly one name and one value", fset.Position(vs.Pos()))
				}
				if valueExpr == nil {
					valueExpr = vs.Values[0]
				}
				lit, ok := valueExpr.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					t.Fatalf("%s: TurnKind %s must declare its value as a string literal", fset.Position(vs.Pos()), vs.Names[0].Name)
				}
				kindValue, err := strconv.Unquote(lit.Value)
				if err != nil {
					t.Fatalf("%s: unquote %s: %v", fset.Position(vs.Pos()), vs.Names[0].Name, err)
				}
				kinds = append(kinds, TurnKind(kindValue))
			}
		}
	}
	if len(kinds) == 0 {
		t.Fatal("no TurnKind constants found in the schema package")
	}
	return kinds
}

func TestNewTurnStampsTheKindMessageAndCurrentUTCTime(t *testing.T) {
	before := time.Now().UTC()
	turn := NewTurn(TurnUserInput, llm.User("payload"))
	after := time.Now().UTC()
	if turn.Kind != TurnUserInput || turn.Message.Text() != "payload" {
		t.Fatalf("NewTurn = %+v", turn)
	}
	if turn.Timestamp.Location() != time.UTC {
		t.Fatalf("timestamp location = %v, want UTC", turn.Timestamp.Location())
	}
	if turn.Timestamp.Before(before) || turn.Timestamp.After(after) {
		t.Fatalf("timestamp = %v, want within [%v, %v]", turn.Timestamp, before, after)
	}
}

func TestOnlySummariesAndCheckpointsAreCompactions(t *testing.T) {
	t.Parallel()
	for kind, want := range map[TurnKind]bool{
		TurnSummary:     true,
		TurnCheckpoint:  true,
		TurnUserInput:   false,
		TurnAssistant:   false,
		TurnToolResults: false,
		TurnSteering:    false,
	} {
		if got := kind.IsCompaction(); got != want {
			t.Errorf("%s.IsCompaction() = %v, want %v", kind, got, want)
		}
	}
}

// TestTurnFieldsStayDeclaredInProjectionOrder enforces the declaration
// invariant documented on Turn: publicTranscriptLine re-marshals the turn
// through string-keyed maps, which sort keys alphabetically, so the
// struct's fields must stay declared in sorted JSON-key order for a
// projected line to remain byte-identical to the persisted one. The
// byte-identity fixture pins every key the projection keeps, but the
// projection-deleted keys (attention_id, attention_resolution,
// delegate_delivery_commits) are invisible to it, so their order is
// enforced here, against the declaration itself.
func TestTurnFieldsStayDeclaredInProjectionOrder(t *testing.T) {
	src, err := os.ReadFile("turn.go")
	if err != nil {
		t.Fatalf("read turn.go: %v", err)
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "turn.go", src, 0)
	if err != nil {
		t.Fatalf("parse turn.go: %v", err)
	}
	var keys []string
	for _, decl := range file.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.TYPE {
			continue
		}
		for _, spec := range gd.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Name.Name != "Turn" {
				continue
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				t.Fatal("Turn declaration is not a struct")
			}
			for _, field := range st.Fields.List {
				if field.Tag == nil || len(field.Names) == 0 {
					t.Fatalf("Turn field %v lacks a name or json tag", field.Names)
				}
				tag, err := strconv.Unquote(field.Tag.Value)
				if err != nil {
					t.Fatalf("unquote tag %s: %v", field.Tag.Value, err)
				}
				name, _, _ := strings.Cut(reflect.StructTag(tag).Get("json"), ",")
				if name == "" || name == "-" {
					continue
				}
				keys = append(keys, name)
			}
		}
	}
	if len(keys) == 0 {
		t.Fatal("Turn struct not found in turn.go")
	}
	if !slices.IsSorted(keys) {
		sorted := append([]string(nil), keys...)
		slices.Sort(sorted)
		t.Fatalf("Turn fields must stay declared in sorted JSON-key order (publicTranscriptLine re-marshals through sorted maps); got %v, want %v", keys, sorted)
	}
}

func TestTurnAskResolutionLegacyAndCapturedEvidence(t *testing.T) {
	t.Parallel()
	var legacy Turn
	if err := json.Unmarshal([]byte(`{"kind":"USER_INPUT","answer_to_turn_ids":["ask-turn"]}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.AskResolution != nil {
		t.Fatal("legacy turn acquired scoped evidence")
	}
	var captured Turn
	if err := json.Unmarshal([]byte(`{"kind":"STEERING","ask_resolution":{"calls":[{"turnId":"ask-turn","callId":"ask-call"}],"legacy_count":2},"answer_to_turn_ids":[]}`), &captured); err != nil {
		t.Fatal(err)
	}
	if captured.AskResolution == nil || len(captured.AskResolution.Calls) != 1 || captured.AskResolution.Calls[0].TurnID != "ask-turn" || captured.AskResolution.Calls[0].CallID != "ask-call" || captured.AskResolution.LegacyCount != 2 || len(captured.AnswerToTurnIDs) != 0 {
		t.Fatalf("captured turn=%+v", captured)
	}
	data, err := json.Marshal(captured)
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	var evidence struct {
		Calls       []map[string]string `json:"calls"`
		LegacyCount int                 `json:"legacy_count"`
	}
	if err := json.Unmarshal(raw["ask_resolution"], &evidence); err != nil {
		t.Fatal(err)
	}
	if len(evidence.Calls) != 1 || evidence.Calls[0]["turnId"] != "ask-turn" || evidence.Calls[0]["callId"] != "ask-call" || evidence.LegacyCount != 2 {
		t.Fatalf("serialized evidence=%s", raw["ask_resolution"])
	}
}

// Ask state recorded before the 2026-12-04 rename serializes options with
// the old `detail` key; decoding falls back to it so restored state keeps
// its option text, and the canonical `description` wins whenever it is a
// string — the same rule the argument-reading fallback sites apply.
func TestAskUserOptionUnmarshalLegacyDetailKey(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		raw  string
		want AskUserOption
	}{
		{name: "canonical", raw: `{"label":"Yes","description":"Ready now","recommended":true}`, want: AskUserOption{Label: "Yes", Description: "Ready now", Recommended: true}},
		{name: "legacy_detail", raw: `{"label":"Yes","detail":"Ready now"}`, want: AskUserOption{Label: "Yes", Description: "Ready now"}},
		{name: "canonical_wins", raw: `{"label":"Yes","description":"new","detail":"old"}`, want: AskUserOption{Label: "Yes", Description: "new"}},
		{name: "blank_canonical_wins", raw: `{"label":"Yes","description":"","detail":"old"}`, want: AskUserOption{Label: "Yes"}},
		{name: "null_canonical_falls_back", raw: `{"label":"Yes","description":null,"detail":"old"}`, want: AskUserOption{Label: "Yes", Description: "old"}},
		{name: "both_absent", raw: `{"label":"Yes"}`, want: AskUserOption{Label: "Yes"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got AskUserOption
			if err := json.Unmarshal([]byte(tc.raw), &got); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A non-string key is a decode error, the strictness the plain struct tag
// had before the rename.
func TestAskUserOptionUnmarshalNonStringKeyErrors(t *testing.T) {
	t.Parallel()
	if err := json.Unmarshal([]byte(`{"label":"Yes","description":5}`), new(AskUserOption)); err == nil {
		t.Fatal("want an error for a non-string description")
	}
	if err := json.Unmarshal([]byte(`{"label":"Yes","detail":5}`), new(AskUserOption)); err == nil {
		t.Fatal("want an error for a non-string legacy detail")
	}
}

func TestTurnCodeCalls_JSONRoundTrip(t *testing.T) {
	t.Parallel()

	orig := Turn{
		Kind: TurnToolResults,
		Message: llm.Message{
			Role: llm.RoleTool,
			Content: []llm.ContentPart{{
				Kind: llm.ContentToolResult,
				ToolResult: &llm.ToolResultData{
					ToolCallID: "call-code-1",
					Name:       "run_code",
					Content:    "done",
				},
			}},
		},
		CodeCalls: NewCodeCalls([]CodeCallEvidence{{
			OuterCallID:       "call-code-1",
			ResultOrdinal:     0,
			CellID:            "cell_01",
			WorkspaceGenID:    "gen_01",
			DurationMS:        140,
			Status:            "completed",
			WorkspaceManifest: "[workspace] rows=array(10)",
			Phases:            []CodePhaseRecord{{Phase: "load", TimestampMS: 1700000000000}},
			ToolCalls: []CodeToolCallRecord{{
				CallID:         "inner-1",
				Tool:           "read_file",
				Intent:         "Reading config",
				Phase:          "load",
				ArgsPreview:    `{"file_path":"go.mod"}`,
				OK:             true,
				DurationMS:     12,
				LaunchedHandle: "job_123",
			}},
			LLMCalls: []CodeLLMCallRecord{{
				QueryID:         "q_1",
				AttemptGroupID:  "ag_1",
				Intent:          "Summarizing chunk",
				Phase:           "load",
				RequestedRoute:  "openai/gpt-mini",
				ActualRoute:     "openai/gpt-mini",
				InputTokens:     120,
				OutputTokens:    45,
				CacheReadTokens: 30,
				TotalTokens:     195,
				DurationMS:      25,
				Status:          "ok",
			}},
		}}),
	}

	raw, err := json.Marshal(orig)
	if err != nil {
		t.Fatalf("marshal Turn with CodeCalls: %v", err)
	}
	var decoded Turn
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal Turn with CodeCalls: %v", err)
	}
	decodedCalls := decoded.CodeCalls.Slice()
	if len(decodedCalls) != 1 {
		t.Fatalf("decoded CodeCalls len = %d, want 1", len(decodedCalls))
	}
	got := decodedCalls[0]
	if got.OuterCallID != "call-code-1" || got.CellID != "cell_01" || got.WorkspaceGenID != "gen_01" || got.Status != "completed" {
		t.Fatalf("header mismatch: %+v", got)
	}
	if len(got.Phases) != 1 || got.Phases[0].Phase != "load" {
		t.Fatalf("phases mismatch: %+v", got.Phases)
	}
	if len(got.ToolCalls) != 1 || got.ToolCalls[0].Tool != "read_file" || got.ToolCalls[0].LaunchedHandle != "job_123" {
		t.Fatalf("tool_calls mismatch: %+v", got.ToolCalls)
	}
	if len(got.LLMCalls) != 1 || got.LLMCalls[0].QueryID != "q_1" || got.LLMCalls[0].TotalTokens != 195 {
		t.Fatalf("llm_calls mismatch: %+v", got.LLMCalls)
	}

	// Mutating Clone must never mutate the original.
	cloned := orig.CodeCalls.Clone()
	cloned.Slice()[0].Phases[0].Phase = "mutated"
	cloned.Slice()[0].ToolCalls[0].Tool = "mutated"
	cloned.Slice()[0].LLMCalls[0].Status = "mutated"
	if orig.CodeCalls.Slice()[0].Phases[0].Phase != "load" ||
		orig.CodeCalls.Slice()[0].ToolCalls[0].Tool != "read_file" ||
		orig.CodeCalls.Slice()[0].LLMCalls[0].Status != "ok" {
		t.Fatal("CodeCalls.Clone aliased nested slices")
	}
}

func TestBoundCodeCallsEvidence_CapsManifestPhasesAndTurnBytes(t *testing.T) {
	t.Parallel()

	t.Run("strips WorkspaceManifest before dropping phases", func(t *testing.T) {
		t.Parallel()
		in := []CodeCallEvidence{{
			OuterCallID:       "call-manifest",
			CellID:            "cell-manifest",
			WorkspaceGenID:    "gen-manifest",
			Status:            "completed",
			WorkspaceManifest: strings.Repeat("k=v,", MaxCodeCallsTurnBytes/2),
			Phases:            []CodePhaseRecord{{Phase: "keep-me", TimestampMS: 42}},
		}}
		out := BoundCodeCallsEvidence(in)
		if len(out) != 1 {
			t.Fatalf("len = %d, want 1", len(out))
		}
		if b, _ := json.Marshal(out); len(b) > MaxCodeCallsTurnBytes {
			t.Fatalf("marshaled len = %d > %d", len(b), MaxCodeCallsTurnBytes)
		}
		if out[0].WorkspaceManifest != "" {
			t.Fatalf("expected oversized WorkspaceManifest cleared")
		}
		if len(out[0].Phases) != 1 || out[0].Phases[0].Phase != "keep-me" || out[0].OmittedCalls != 0 {
			t.Fatalf("expected phase preserved after manifest strip: phases=%+v omitted=%d", out[0].Phases, out[0].OmittedCalls)
		}
	})

	t.Run("drops oldest phases and increments OmittedCalls while preserving headers", func(t *testing.T) {
		t.Parallel()
		phases := make([]CodePhaseRecord, 0, 2000)
		for i := range 2000 {
			phases = append(phases, CodePhaseRecord{
				Phase:       fmt.Sprintf("phase-%04d-%s", i, strings.Repeat("x", 40)),
				TimestampMS: int64(1000 + i),
			})
		}
		in := []CodeCallEvidence{{
			OuterCallID:    "call-big",
			CellID:         "cell-big",
			WorkspaceGenID: "gen-big",
			Status:         "completed",
			Phases:         phases,
		}}

		out := BoundCodeCallsEvidence(in)
		if len(out) != 1 {
			t.Fatalf("len = %d, want 1", len(out))
		}
		b, err := json.Marshal(out)
		if err != nil {
			t.Fatalf("marshal bounded: %v", err)
		}
		if len(b) > MaxCodeCallsTurnBytes {
			t.Fatalf("bounded len = %d > MaxCodeCallsTurnBytes (%d)", len(b), MaxCodeCallsTurnBytes)
		}
		if out[0].OmittedCalls <= 0 || out[0].OmittedCalls+len(out[0].Phases) != len(phases) {
			t.Fatalf("omitted=%d kept=%d total=%d", out[0].OmittedCalls, len(out[0].Phases), len(phases))
		}
		if out[0].WorkspaceGenID != "gen-big" || out[0].OuterCallID != "call-big" {
			t.Fatalf("headers lost: %+v", out[0])
		}
		// Must keep newest phase and never mutate input.
		if gotLast := out[0].Phases[len(out[0].Phases)-1].Phase; gotLast != phases[len(phases)-1].Phase {
			t.Fatalf("newest phase = %q, want %q", gotLast, phases[len(phases)-1].Phase)
		}
		if len(in[0].Phases) != 2000 {
			t.Fatal("BoundCodeCallsEvidence mutated input slice")
		}
	})

	t.Run("caps ArgsPreview to 256 bytes and strips oldest previews before dropping ToolCalls", func(t *testing.T) {
		t.Parallel()
		calls := make([]CodeToolCallRecord, 0, 500)
		for i := range 500 {
			calls = append(calls, CodeToolCallRecord{
				CallID:      fmt.Sprintf("inner-%04d", i),
				Tool:        "read_file",
				ArgsPreview: fmt.Sprintf(`{"n":%d,"pad":%q}`, i, strings.Repeat("é", 200)),
				OK:          true,
				DurationMS:  1,
			})
		}
		in := []CodeCallEvidence{{
			OuterCallID: "call-tc",
			CellID:      "cell-tc",
			Status:      "completed",
			ToolCalls:   calls,
		}}
		out := BoundCodeCallsEvidence(in)
		if b, _ := json.Marshal(out); len(b) > MaxCodeCallsTurnBytes {
			t.Fatalf("bounded ToolCalls len = %d > %d", len(b), MaxCodeCallsTurnBytes)
		}
		for i, tc := range out[0].ToolCalls {
			if len(tc.ArgsPreview) > MaxCodeCallArgsPreviewBytes {
				t.Fatalf("ToolCalls[%d].ArgsPreview len = %d > %d", i, len(tc.ArgsPreview), MaxCodeCallArgsPreviewBytes)
			}
		}
		if out[0].ToolCalls[0].ArgsPreview != "" {
			t.Fatal("expected oldest ArgsPreview stripped first")
		}
		if len(out[0].ToolCalls) != len(calls) || out[0].OmittedCalls != 0 {
			t.Fatalf("expected all ToolCalls kept when stripping previews fits budget: kept=%d omitted=%d", len(out[0].ToolCalls), out[0].OmittedCalls)
		}
	})

	t.Run("header-only overflow trims oldest entries and caps extreme strings", func(t *testing.T) {
		t.Parallel()
		in := []CodeCallEvidence{{
			OuterCallID:    strings.Repeat("a", MaxCodeCallsTurnBytes),
			CellID:         strings.Repeat("b", MaxCodeCallsTurnBytes),
			WorkspaceGenID: strings.Repeat("c", MaxCodeCallsTurnBytes),
			Status:         strings.Repeat("d", MaxCodeCallsTurnBytes),
		}}
		out := BoundCodeCallsEvidence(in)
		if b, _ := json.Marshal(out); len(b) > MaxCodeCallsTurnBytes {
			t.Fatalf("header-clamped len = %d > %d", len(b), MaxCodeCallsTurnBytes)
		}
	})

	t.Run("trims LLMCalls error tails before dropping oldest LLMCalls", func(t *testing.T) {
		t.Parallel()
		calls := make([]CodeLLMCallRecord, 0, 50)
		for i := range 50 {
			calls = append(calls, CodeLLMCallRecord{
				QueryID:        fmt.Sprintf("q-%03d", i),
				RequestedRoute: "fast",
				ActualRoute:    "openai/gpt-mini",
				InputTokens:    100,
				OutputTokens:   20,
				TotalTokens:    120,
				Status:         "error",
				Error:          strings.Repeat("e", 2048),
			})
		}
		in := []CodeCallEvidence{{
			OuterCallID: "call-llm-cap",
			CellID:      "cell-llm-cap",
			Status:      "completed",
			LLMCalls:    calls,
		}}
		out := BoundCodeCallsEvidence(in)
		if b, _ := json.Marshal(out); len(b) > MaxCodeCallsTurnBytes {
			t.Fatalf("bounded LLMCalls len = %d > %d", len(b), MaxCodeCallsTurnBytes)
		}
		if len(out[0].LLMCalls) != len(calls) || out[0].OmittedCalls != 0 {
			t.Fatalf("expected all LLMCalls kept once error tails capped: kept=%d omitted=%d", len(out[0].LLMCalls), out[0].OmittedCalls)
		}
		if len(out[0].LLMCalls[0].Error) > codeCallErrorTailCapBytes {
			t.Fatalf("LLMCalls[0].Error len = %d, want <= %d", len(out[0].LLMCalls[0].Error), codeCallErrorTailCapBytes)
		}
	})
}

func TestCommunicateToolStateQuietNote(t *testing.T) {
	t.Parallel()
	tr := true
	fa := false

	rawQuiet, err := json.Marshal(CommunicateToolState{
		Accepted:  &tr,
		EndTurn:   &tr,
		Quiet:     &tr,
		QuietNote: "  waiting on go test  ",
	})
	if err != nil {
		t.Fatalf("Marshal quiet state: %v", err)
	}
	if got := QuietCommunicateNote(rawQuiet); got != "waiting on go test" {
		t.Fatalf("QuietCommunicateNote(quiet) = %q, want %q", got, "waiting on go test")
	}

	rawLoud, err := json.Marshal(CommunicateToolState{
		Accepted:  &tr,
		EndTurn:   &tr,
		Quiet:     &fa,
		QuietNote: "ignored when not quiet",
	})
	if err != nil {
		t.Fatalf("Marshal non-quiet state: %v", err)
	}
	if got := QuietCommunicateNote(rawLoud); got != "" {
		t.Fatalf("QuietCommunicateNote(non-quiet) = %q, want empty", got)
	}

	if got := QuietCommunicateNote(nil); got != "" {
		t.Fatalf("QuietCommunicateNote(nil) = %q, want empty", got)
	}
	if got := QuietCommunicateNote(json.RawMessage(`{invalid`)); got != "" {
		t.Fatalf("QuietCommunicateNote(invalid) = %q, want empty", got)
	}
}

func TestQuietCommunicateCommentary(t *testing.T) {
	t.Parallel()
	tr := true
	fa := false

	rawQuiet, err := json.Marshal(CommunicateToolState{
		Accepted:        &tr,
		EndTurn:         &tr,
		Quiet:           &tr,
		QuietNote:       "waiting on CI",
		QuietCommentary: "  Running the suite now.  ",
	})
	if err != nil {
		t.Fatalf("Marshal quiet state: %v", err)
	}
	if got := QuietCommunicateCommentary(rawQuiet); got != "Running the suite now." {
		t.Fatalf("QuietCommunicateCommentary(quiet) = %q, want trimmed commentary", got)
	}
	if got := QuietCommunicateNote(rawQuiet); got != "waiting on CI" {
		t.Fatalf("QuietCommunicateNote(quiet) = %q, want %q", got, "waiting on CI")
	}

	rawNoCommentary, err := json.Marshal(CommunicateToolState{
		Accepted: &tr,
		EndTurn:  &tr,
		Quiet:    &tr,
	})
	if err != nil {
		t.Fatalf("Marshal quiet state without commentary: %v", err)
	}
	if got := QuietCommunicateCommentary(rawNoCommentary); got != "" {
		t.Fatalf("QuietCommunicateCommentary(no commentary) = %q, want empty", got)
	}

	rawLoud, err := json.Marshal(CommunicateToolState{
		Accepted:        &tr,
		EndTurn:         &tr,
		Quiet:           &fa,
		QuietCommentary: "ignored when not quiet",
	})
	if err != nil {
		t.Fatalf("Marshal non-quiet state: %v", err)
	}
	if got := QuietCommunicateCommentary(rawLoud); got != "" {
		t.Fatalf("QuietCommunicateCommentary(non-quiet) = %q, want empty", got)
	}

	if got := QuietCommunicateCommentary(nil); got != "" {
		t.Fatalf("QuietCommunicateCommentary(nil) = %q, want empty", got)
	}
	if got := QuietCommunicateCommentary(json.RawMessage(`{invalid`)); got != "" {
		t.Fatalf("QuietCommunicateCommentary(invalid) = %q, want empty", got)
	}
}

func TestCommunicateArgsOutcome(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                   string
		raw                    string
		wantEndTurn, wantQuiet bool
		wantOK                 bool
	}{
		{name: "empty", raw: ``, wantOK: false},
		{name: "malformed", raw: `{not json`, wantOK: false},
		{name: "omitted_defaults_send_and_end_turn", raw: `{"content":"hi"}`, wantEndTurn: true, wantOK: true},
		{name: "explicit_send_and_end_turn", raw: `{"content":"hi","next":"send_and_end_turn"}`, wantEndTurn: true, wantOK: true},
		{name: "send_and_continue", raw: `{"content":"hi","next":"send_and_continue"}`, wantOK: true},
		{name: "send_and_await_answer", raw: `{"content":"hi","next":"send_and_await_answer"}`, wantEndTurn: true, wantOK: true},
		{name: "log_quietly_and_end_turn", raw: `{"content":"waiting","next":"log_quietly_and_end_turn"}`, wantQuiet: true, wantOK: true},
		{name: "legacy_end_turn_true", raw: `{"end_turn":true}`, wantEndTurn: true, wantOK: true},
		{name: "legacy_end_turn_false", raw: `{"end_turn":false}`, wantOK: true},
	} {
		endTurn, quiet, ok := CommunicateArgsOutcome(json.RawMessage(tc.raw))
		if endTurn != tc.wantEndTurn || quiet != tc.wantQuiet || ok != tc.wantOK {
			t.Errorf("%s: got (endTurn=%v quiet=%v ok=%v), want (%v, %v, %v)",
				tc.name, endTurn, quiet, ok, tc.wantEndTurn, tc.wantQuiet, tc.wantOK)
		}
	}
}

func TestCommunicateToolStateIsAwaitAnswer(t *testing.T) {
	t.Parallel()
	tr := true
	fa := false
	if got := (CommunicateToolState{}).IsAwaitAnswer(); got {
		t.Errorf("zero state IsAwaitAnswer = true, want false")
	}
	if got := (CommunicateToolState{Quiet: &tr}).IsAwaitAnswer(); got {
		t.Errorf("quiet-only state IsAwaitAnswer = true, want false")
	}
	if got := (CommunicateToolState{AwaitAnswer: &fa}).IsAwaitAnswer(); got {
		t.Errorf("explicit false IsAwaitAnswer = true, want false")
	}
	if got := (CommunicateToolState{AwaitAnswer: &tr}).IsAwaitAnswer(); !got {
		t.Errorf("explicit true IsAwaitAnswer = false, want true")
	}
}

func TestNormalizeQuietNote(t *testing.T) {
	t.Parallel()
	if got := NormalizeQuietNote("  waiting\non\t\tbuild\n  step 2  "); got != "waiting on build step 2" {
		t.Fatalf("NormalizeQuietNote whitespace = %q", got)
	}
	long := "Palm is in: " + strings.Repeat("y", 400) + "  \n\ttrailing detail"
	want := "Palm is in: " + strings.Repeat("y", 400) + " trailing detail"
	if got := NormalizeQuietNote(long); got != want {
		t.Fatalf("NormalizeQuietNote truncated or altered long note: got len=%d tail=%q, want len=%d", len(got), got[max(0, len(got)-30):], len(want))
	}
}

func TestToolIntent(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"intent", `{"intent":"do it"}`, "do it"},
		{"intent wins over purpose", `{"intent":"a","purpose":"b"}`, "a"},
		{"purpose fallback for pre-rename transcripts", `{"purpose":"inspect"}`, "inspect"},
		{"blank intent falls back to purpose", `{"intent":"  ","purpose":"inspect"}`, "inspect"},
		{"surrounding space trimmed", `{"intent":"  do it \n"}`, "do it"},
		{"non-string intent ignored", `{"intent":123}`, ""},
		{"boolean intent ignored", `{"intent":false}`, ""},
		{"non-string purpose ignored", `{"purpose":123}`, ""},
		{"empty object", `{}`, ""},
		{"invalid json", `not json`, ""},
		{"empty", "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := ToolIntent(json.RawMessage(tc.raw)); got != tc.want {
				t.Errorf("ToolIntent(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestTranscriptAuthorshipClone(t *testing.T) {
	t.Parallel()
	var absent *TranscriptAuthorship
	if absent.Clone() != nil {
		t.Fatal("nil clone became known")
	}
	source := &TranscriptAuthorship{Author: TranscriptAuthor{Kind: TranscriptAuthorAgent, SessionID: "session", OwnerSessionID: "owner", DelegateID: "delegate", DelegateName: "Name"}, Inherited: true}
	clone := source.Clone()
	if clone == source || !reflect.DeepEqual(clone, source) {
		t.Fatal("clone not independent and equal")
	}
	clone.Author.DelegateName = "Changed"
	if source.Author.DelegateName != "Name" {
		t.Fatal("clone aliases source")
	}
	b, err := json.Marshal(source)
	if err != nil {
		t.Fatal(err)
	}
	var decoded TranscriptAuthorship
	if err := json.Unmarshal(b, &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(&decoded, source) {
		t.Fatal("roundtrip lost metadata")
	}
}

// TestEnvironmentInfo_WorkspaceAlwaysShipsOnWire locks in that Workspace has
// no "omitempty" tag: encoding/json can never omit a struct value regardless
// of the tag, so the "workspace" key ships even for a zero-valued
// WorkspaceInfo (e.g. the synthetic EnvironmentInfo built for non-native
// sessions, which never sets Workspace at all). Consumers (session_prompts.go)
// read Workspace.Tree/Workspace.BuildInfo directly and don't distinguish an
// absent Workspace from a present-but-empty one, so the tag was already a
// no-op lie.
func TestEnvironmentInfo_WorkspaceAlwaysShipsOnWire(t *testing.T) {
	data, err := json.Marshal(EnvironmentInfo{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"workspace":{`) {
		t.Fatalf("expected workspace key present even when unset, got %s", data)
	}
}

// TestTurn_UsageAlwaysShipsOnWire locks in that Usage has no "omitempty" tag:
// encoding/json can never omit a struct value regardless of the tag, so a
// non-assistant turn (which never sets Usage) still ships a zero-valued
// "usage" key. Nothing decodes this field by checking key presence — every
// reader (agent/internal/atif, appwire.EvenerUsageFromLLM) checks the token
// count fields themselves — so the tag was already a no-op lie.
func TestTurn_UsageAlwaysShipsOnWire(t *testing.T) {
	data, err := json.Marshal(Turn{Kind: TurnUserInput})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"usage":{`) {
		t.Fatalf("expected usage key present even on a non-assistant turn, got %s", data)
	}
}

func TestHookInfoAnnouncement(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		info HookInfo
		want string
	}{
		{
			name: "all labels",
			info: HookInfo{
				Event:      "pre",
				PluginName: "myplugin",
				Matcher:    "exec_command",
				HookType:   "pre",
				ExitCode:   0,
			},
			want: "pre hook myplugin exec_command pre exit 0",
		},
		{
			name: "default event label",
			info: HookInfo{ExitCode: 1},
			want: "hook hook exit 1",
		},
		{
			name: "trim and omit empty labels",
			info: HookInfo{Event: "  post  ", PluginName: "  ", ExitCode: 2},
			want: "post hook exit 2",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.info.Announcement(); got != tc.want {
				t.Fatalf("Announcement() = %q, want %q", got, tc.want)
			}
		})
	}
}
