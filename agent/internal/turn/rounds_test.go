package turn

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/registry"
)

func TestTurnRunRoundProgression(t *testing.T) {
	t.Parallel()
	t.Run("user rounds subtract spent execution rounds", func(t *testing.T) {
		rounds := NewRounds(false, 3, 1)
		var indices []int
		text, atLimit, err := rounds.Run(func() RoundResult {
			indices = append(indices, rounds.Index())
			switch len(indices) {
			case 1:
				return RetrySameRound()
			case 2, 3:
				return NextRound()
			default:
				t.Fatalf("unexpected round after %v", indices)
				return End("", nil)
			}
		})
		if !slices.Equal(indices, []int{0, 0, 1}) || !atLimit || text != "" || err != nil {
			t.Fatalf("rounds %v returned %q, atLimit=%t, err=%v", indices, text, atLimit, err)
		}
	})

	t.Run("spent rounds clamp the cap at zero", func(t *testing.T) {
		rounds := NewRounds(false, 2, 5)
		_, atLimit, err := rounds.Run(func() RoundResult {
			t.Fatal("a cap exhausted by earlier rounds still ran a round")
			return End("", nil)
		})
		if !atLimit || err != nil {
			t.Fatalf("spent cap: atLimit=%t, err=%v", atLimit, err)
		}
	})

	t.Run("an unbounded user cap keeps running", func(t *testing.T) {
		checkUnboundedRounds(t, NewRounds(false, -1, 0))
	})

	t.Run("stop on the last round preserves partial output", func(t *testing.T) {
		rounds := NewRounds(false, 1, 0)
		text, atLimit, err := rounds.Run(func() RoundResult { return End("partial", context.Canceled) })
		if atLimit || text != "partial" || !errors.Is(err, context.Canceled) {
			t.Fatalf("stop returned %q, atLimit=%t, err=%v", text, atLimit, err)
		}
	})
}

func checkUnboundedRounds(t *testing.T, rounds Rounds) {
	t.Helper()
	calls := 0
	text, atLimit, err := rounds.Run(func() RoundResult {
		calls++
		if calls <= 100 {
			return NextRound()
		}
		if calls > 101 {
			t.Fatal("ran another round after the answer")
		}
		return End("answer", nil)
	})
	if atLimit || rounds.Index() != 100 || text != "answer" || err != nil {
		t.Fatalf("unbounded round %d returned %q, atLimit=%t, err=%v", rounds.Index(), text, atLimit, err)
	}
}

func TestTurnRunRoundTimings(t *testing.T) {
	t.Parallel()
	rounds := NewRounds(false, 3, 0)
	var got events.RoundTimings
	calls := 0
	_, atLimit, err := rounds.Run(func() RoundResult {
		start := time.Unix(int64(calls), 0)
		rounds.Start(start, calls)
		if calls >= 3 || rounds.Timings != (events.RoundTimings{Round: calls}) {
			t.Fatalf("initial timings on call %d = %+v", calls, rounds.Timings)
		}
		if rounds.Asked(calls) || !rounds.Asked(calls+1) {
			t.Fatalf("round %d lost its pending question baseline", calls)
		}
		rounds.Timings.LLMCall = 3 * time.Millisecond
		rounds.RecordToolExecution(2*time.Millisecond, calls == 0)
		rounds.Timings.Persistence = time.Millisecond
		rounds.Timings.AfterAction = 4 * time.Millisecond
		rounds.Timings.SystemPrompt = time.Millisecond
		got = rounds.FinishTimings(start.Add(20*time.Millisecond), true)
		calls++
		return NextRound()
	})
	if !atLimit || err != nil || !rounds.Progressed {
		t.Fatalf("atLimit=%t, err=%v, progressed=%t", atLimit, err, rounds.Progressed)
	}
	if got.Round != 2 || got.TotalRound != 20*time.Millisecond || got.LoopOverhead != 9*time.Millisecond {
		t.Fatalf("round timings = %+v, want round 2 with 20ms total and 9ms overhead", got)
	}
	if got.LLMCall != 3*time.Millisecond || got.ToolExec != 2*time.Millisecond ||
		got.Persistence != time.Millisecond || got.AfterAction != 4*time.Millisecond {
		t.Fatalf("round phase timings = %+v, want the recorded attempt and tool phases", got)
	}
}

func TestTurnRunNoToolCallsRetryBudget(t *testing.T) {
	t.Parallel()
	rounds := NewRounds(false, -1, 0)
	for i := 1; i <= MaxEmptyRetries; i++ {
		dec := rounds.DecideNoToolCalls(true, "communicate")
		if !dec.Retry {
			t.Fatalf("empty response %d was not retried", i)
		}
	}
	dec := rounds.DecideNoToolCalls(true, "communicate")
	if dec.Retry || dec.Terminal != NoToolCallsEmptyExhausted {
		t.Fatalf("empty response past budget = %+v, want the empty terminal", dec)
	}

	bare := NewRounds(false, -1, 0)
	for i := 1; i <= MaxBareTextRetries; i++ {
		dec := bare.DecideNoToolCalls(false, "communicate")
		if !dec.Retry {
			t.Fatalf("bare text %d was not retried", i)
		}
	}
	bare.NoteToolCalls()
	for i := 1; i <= MaxBareTextRetries; i++ {
		if dec := bare.DecideNoToolCalls(false, "communicate"); !dec.Retry {
			t.Fatalf("bare text %d after a tool call was not retried: %+v", i, dec)
		}
	}
	dec = bare.DecideNoToolCalls(false, "communicate")
	if dec.Retry || dec.Terminal != NoToolCallsBareTextExhausted {
		t.Fatalf("bare text past budget = %+v, want the bare-text terminal", dec)
	}
}

func TestRoundsFinish(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		continuation  bool
		configured    int
		goalLive      bool
		wantLimit     int
		wantGoalBound bool
		wantExhausted bool
	}{
		{"a user input reports exhaustion at its configured cap", false, 200, true, 200, false, true},
		{"a goal turn without a live goal cuts without exhaustion", true, 200, false, 200, false, false},
		{"a live goal turn resumes silently", true, 200, true, 200, true, false},
		{"a goal turn configured at the goal limit cuts without exhaustion", true, goal.GoalTurnMaxRounds, false, goal.GoalTurnMaxRounds, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := NewRounds(tc.continuation, tc.configured, 0).Finish(tc.goalLive)
			if got.Limit != tc.wantLimit || got.GoalBoundary != tc.wantGoalBound || got.Exhausted != tc.wantExhausted {
				t.Fatalf("finish = %+v, want limit %d goal boundary %v exhausted %v", got, tc.wantLimit, tc.wantGoalBound, tc.wantExhausted)
			}
		})
	}
}

func TestRoundCapSelection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		cfg          int
		continuation bool
		// wantCap is the number of rounds the input may run, or a negative
		// value when the cap is unbounded.
		wantCap int
	}{
		{"unbounded continuation clamps", -1, true, goal.GoalTurnMaxRounds},
		{"over-cap continuation clamps", 200, true, goal.GoalTurnMaxRounds},
		{"under-cap continuation untouched", 10, true, 10},
		{"user input never clamped", goal.GoalTurnMaxRounds, false, goal.GoalTurnMaxRounds},
		{"unbounded user input stays unbounded", -1, false, -1},
		{"over-cap user input stays", 200, false, 200},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rounds := NewRounds(tc.continuation, tc.cfg, 0)
			if got := rounds.Finish(false).Limit; got != tc.cfg {
				t.Fatalf("reported limit = %d, want the configured %d", got, tc.cfg)
			}
			if tc.wantCap < 0 {
				checkUnboundedRounds(t, rounds)
				return
			}
			for left := 0; left <= min(2, tc.wantCap); left++ {
				rounds := NewRounds(tc.continuation, tc.cfg, tc.wantCap-left)
				calls := 0
				_, atLimit, err := rounds.Run(func() RoundResult {
					calls++
					if calls > left {
						t.Fatalf("ran past the %d remaining rounds", left)
					}
					return NextRound()
				})
				if calls != left || !atLimit || err != nil {
					t.Fatalf("%d rounds left: calls=%d atLimit=%t err=%v", left, calls, atLimit, err)
				}
			}
		})
	}
}

func TestRouteNoToolCalls(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		notification  bool
		afterTerminal bool
		want          NoToolCallsRoute
	}{
		{true, false, RunNoToolCalls},
		{true, true, FinishIdle},
		{false, true, RunNoToolCalls},
		{false, false, RunNoToolCalls},
	} {
		if got := RouteNoToolCalls(tt.notification, tt.afterTerminal); got != tt.want {
			t.Fatalf("RouteNoToolCalls(%v, %v) = %v, want %v", tt.notification, tt.afterTerminal, got, tt.want)
		}
	}
}

func TestClassifyGoogleFinish(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name     string
		protocol string
		finish   llm.FinishReason
		strip    bool
		terminal bool
	}{
		{"google incomplete", registry.ProtocolGoogle, llm.FinishReason{Reason: llm.FinishReasonLength, Raw: "incomplete"}, true, true},
		{"google budget exceeded", registry.ProtocolGoogle, llm.FinishReason{Reason: llm.FinishReasonLength, Raw: "budget_exceeded"}, true, true},
		{"google requires continuation", registry.ProtocolGoogle, llm.FinishReason{Reason: llm.FinishReasonLength, Raw: "requires_continuation"}, true, true},
		{"google cancelled", registry.ProtocolGoogle, llm.FinishReason{Reason: llm.FinishReasonOther, Raw: "cancelled"}, true, true},
		{"google content filter", registry.ProtocolGoogle, llm.FinishReason{Reason: llm.FinishReasonContentFilter, Raw: "safety"}, true, false},
		{"google ordinary length", registry.ProtocolGoogle, llm.FinishReason{Reason: llm.FinishReasonLength, Raw: "length"}, false, false},
		{"google stop", registry.ProtocolGoogle, llm.FinishReason{Reason: llm.FinishReasonStop}, false, false},
		{"google other raw", registry.ProtocolGoogle, llm.FinishReason{Reason: llm.FinishReasonOther, Raw: "other"}, false, false},
		{"another protocol terminal raw", registry.ProtocolAnthropic, llm.FinishReason{Reason: llm.FinishReasonLength, Raw: "incomplete"}, false, false},
		{"another protocol content filter", registry.ProtocolAnthropic, llm.FinishReason{Reason: llm.FinishReasonContentFilter}, false, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			nonAuthorizing, terminal := classifyGoogleFinish(tt.protocol, tt.finish)
			if nonAuthorizing != tt.strip || terminal != tt.terminal {
				t.Fatalf("classifyGoogleFinish(%q, %+v) = (%v, %v), want (%v, %v)", tt.protocol, tt.finish, nonAuthorizing, terminal, tt.strip, tt.terminal)
			}
		})
	}
}

func TestStripToolCallsFromMessage(t *testing.T) {
	t.Parallel()
	text := llm.ContentPart{Kind: llm.ContentText, Text: "answer"}
	thinking := llm.ContentPart{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "plan"}}
	tool := llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "read_file"}}

	plain := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{text}}
	if got := stripToolCallsFromMessage(plain); len(got.Content) != 1 || got.Content[0].Text != "answer" {
		t.Fatalf("plain message changed: %+v", got.Content)
	}

	mixed := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{thinking, tool, text}}
	originalTool := mixed.Content[1].ToolCall
	got := stripToolCallsFromMessage(mixed)
	if len(got.Content) != 2 || got.Content[0].Kind != llm.ContentThinking || got.Content[1].Text != "answer" {
		t.Fatalf("mixed message = %+v, want thinking and text without tool calls", got.Content)
	}
	if len(mixed.Content) != 3 {
		t.Fatalf("original message content changed: %+v", mixed.Content)
	}
	if mixed.Content[1].Kind != llm.ContentToolCall || mixed.Content[1].ToolCall != originalTool || mixed.Content[1].ToolCall.ID != "c1" {
		t.Fatalf("original tool slot changed: %+v", mixed.Content[1])
	}
}

func TestReadReplyClassifiesReply(t *testing.T) {
	t.Parallel()
	empty := llm.Message{Role: llm.RoleAssistant}
	prose := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentText, Text: "ready"}}}
	thinking := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentThinking, Thinking: &llm.ThinkingData{Text: "plan"}}}}
	proseAndTool := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentText, Text: "checking"},
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "read_file"}},
	}}
	toolOnly := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
		{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "read_file"}},
	}}
	for _, tt := range []struct {
		name                 string
		reply                llm.Response
		protocol             string
		content              ContentClass
		calls                int
		pause                bool
		toolFreeStop         bool
		nonAuthorizingStatus bool
		terminalSettlement   bool
	}{
		{"tool-free stop prose", llm.Response{Message: prose, Finish: llm.FinishReason{Reason: llm.FinishReasonStop}}, registry.ProtocolAnthropic, ContentClass{}, 0, false, true, false, false},
		{"empty stop", llm.Response{Message: empty, Finish: llm.FinishReason{Reason: llm.FinishReasonStop}}, registry.ProtocolAnthropic, ContentClass{NoContent: true, SkipHistory: true}, 0, false, false, false, false},
		{"non-stop prose", llm.Response{Message: prose, Finish: llm.FinishReason{Reason: llm.FinishReasonLength}}, registry.ProtocolAnthropic, ContentClass{}, 0, false, false, false, false},
		{"prose beside tool call", llm.Response{Message: proseAndTool, Finish: llm.FinishReason{Reason: llm.FinishReasonStop}}, registry.ProtocolAnthropic, ContentClass{}, 1, false, false, false, false},
		{"thinking without pause", llm.Response{Message: thinking, Finish: llm.FinishReason{Reason: llm.FinishReasonStop}}, registry.ProtocolAnthropic, ContentClass{NoContent: true, SkipHistory: true}, 0, false, false, false, false},
		{"pause keeps content parts", llm.Response{Message: thinking, Finish: llm.FinishReason{Reason: llm.FinishReasonPauseTurn}}, registry.ProtocolAnthropic, ContentClass{NoContent: true, SkipHistory: false}, 0, true, false, false, false},
		{"pause without content parts", llm.Response{Message: empty, Finish: llm.FinishReason{Reason: llm.FinishReasonPauseTurn}}, registry.ProtocolAnthropic, ContentClass{NoContent: true, SkipHistory: true}, 0, true, false, false, false},
		{"terminal settlement keeps content parts", llm.Response{Message: thinking, Finish: llm.FinishReason{Reason: llm.FinishReasonLength, Raw: "incomplete"}}, registry.ProtocolGoogle, ContentClass{NoContent: true, SkipHistory: false}, 0, false, false, true, true},
		{"settlement without content parts", llm.Response{Message: empty, Finish: llm.FinishReason{Reason: llm.FinishReasonLength, Raw: "incomplete"}}, registry.ProtocolGoogle, ContentClass{NoContent: true, SkipHistory: true}, 0, false, false, true, true},
		{"content filter strips calls without settling", llm.Response{Message: proseAndTool, Finish: llm.FinishReason{Reason: llm.FinishReasonContentFilter, Raw: "safety"}}, registry.ProtocolGoogle, ContentClass{}, 0, false, false, true, false},
		{"content filter tool-only reply", llm.Response{Message: toolOnly, Finish: llm.FinishReason{Reason: llm.FinishReasonContentFilter, Raw: "safety"}}, registry.ProtocolGoogle, ContentClass{NoContent: true, SkipHistory: true}, 0, false, false, true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rounds := NewRounds(false, -1, 0)
			got := rounds.ReadReply(&tt.reply, tt.protocol)
			if got.Content != tt.content || len(got.Calls) != tt.calls || got.PauseTurn != tt.pause || got.ToolFreeStop != tt.toolFreeStop || got.NonAuthorizingStatus != tt.nonAuthorizingStatus || got.TerminalSettlement != tt.terminalSettlement {
				t.Fatalf("ReadReply = %+v, want content %+v calls %d pause %v toolFreeStop %v nonAuthorizing %v terminal %v", got, tt.content, tt.calls, tt.pause, tt.toolFreeStop, tt.nonAuthorizingStatus, tt.terminalSettlement)
			}
			if rounds.LastText != tt.reply.Text() {
				t.Fatalf("LastText = %q, want %q", rounds.LastText, tt.reply.Text())
			}
		})
	}
}
