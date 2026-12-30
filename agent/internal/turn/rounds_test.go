package turn

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/goal"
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
