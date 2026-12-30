package turn

import (
	"testing"

	"primeradiant.com/evener/agent/internal/goal"
)

func TestTurnRunRoundProgression(t *testing.T) {
	t.Run("user rounds subtract spent execution rounds", func(t *testing.T) {
		rounds := NewRounds(false, 3, 1)
		if got := rounds.Index(); got != 0 {
			t.Fatalf("starting round = %d, want 0", got)
		}
		for want := range 2 {
			if !rounds.More() {
				t.Fatalf("round %d: rounds ended early", want)
			}
			if got := rounds.Index(); got != want {
				t.Fatalf("round index = %d, want %d", got, want)
			}
			rounds.Advance()
		}
		if rounds.More() {
			t.Fatal("rounds continued past the configured cap minus spent rounds")
		}
	})

	t.Run("spent rounds clamp the cap at zero", func(t *testing.T) {
		rounds := NewRounds(false, 2, 5)
		if rounds.More() {
			t.Fatal("a cap exhausted by earlier rounds still ran a round")
		}
	})

	t.Run("an unbounded user cap keeps running", func(t *testing.T) {
		rounds := NewRounds(false, -1, 0)
		for range 100 {
			if !rounds.More() {
				t.Fatal("unbounded user rounds ended")
			}
			rounds.Advance()
		}
		if got := rounds.Index(); got != 100 {
			t.Fatalf("round index = %d, want 100", got)
		}
	})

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
				for range 100 {
					rounds.Advance()
				}
				if !rounds.More() {
					t.Fatalf("configured %d ended after 100 rounds, want unbounded", tc.cfg)
				}
				return
			}
			if NewRounds(tc.continuation, tc.cfg, tc.wantCap).More() {
				t.Fatalf("configured %d ran a round after %d rounds, want the cap there", tc.cfg, tc.wantCap)
			}
			if tc.wantCap == 0 {
				return
			}
			below := NewRounds(tc.continuation, tc.cfg, tc.wantCap-1)
			if !below.More() {
				t.Fatalf("configured %d ended one round below its %d cap", tc.cfg, tc.wantCap)
			}
			below.Advance()
			if below.More() {
				t.Fatalf("configured %d ran past its %d cap", tc.cfg, tc.wantCap)
			}
			if tc.wantCap > 1 && !NewRounds(tc.continuation, tc.cfg, tc.wantCap-2).More() {
				t.Fatalf("configured %d ended two rounds below its %d cap", tc.cfg, tc.wantCap)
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
