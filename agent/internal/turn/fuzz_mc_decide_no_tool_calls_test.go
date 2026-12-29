//go:build evenerfuzz

package turn

import (
	"testing"
)

// clampNonNeg maps a fuzzed int to a bounded non-negative value so counter
// increments cannot overflow inside the decision core.
func clampNonNeg(v int) int {
	if v < 0 {
		v = -v
	}
	if v < 0 { // math.MinInt after negation
		v = 0
	}
	return v % (1 << 20)
}

// FuzzMcDecideNoToolCalls drives decideNoToolCalls — the pure decision core lifted
// out of handleNoToolCalls — over adversarial counter snapshots, asserting the
// invariants the effectful wrapper relies on. Oracles (beyond never-panic):
//   - determinism: the same inputs yield the same decision;
//   - Retry XOR TerminalKind!=none;
//   - SteeringText!="" iff Retry;
//   - counters never decrease except the documented consecutiveEmpty=0 reset on the
//     bare-text branch;
//   - on the noContent path consecutiveEmpty & totalEmpty both increment;
//   - empty-budget exhaustion ⇒ emptyExhausted;
//   - the empty steering escalates across successive retries, and a decision
//     carries the steering of the retry count that produced it.
func FuzzMcDecideNoToolCalls(f *testing.F) {
	f.Add(true, 0, 0, 0, 0, "communicate")  // first empty -> variant 1
	f.Add(true, 1, 1, 0, 0, "communicate")  // second empty -> variant 2
	f.Add(true, 2, 2, 0, 0, "result")       // third empty -> variant >=3
	f.Add(true, 3, 3, 0, 0, "communicate")  // empty budget exhausted
	f.Add(true, 0, 8, 0, 8, "communicate")  // total-empty budget exhausted
	f.Add(false, 5, 5, 0, 0, "communicate") // bare text, retry
	f.Add(false, 0, 0, 3, 3, "result_tool") // bare text budget exhausted
	f.Add(false, 0, 0, 0, 8, "communicate") // total-bare-text budget exhausted

	f.Fuzz(func(t *testing.T, noContent bool, consecutiveEmpty, totalEmpty, consecutiveBareText, totalBareText int, resultToolName string) {
		in := retryTracker{
			consecutiveEmpty:    clampNonNeg(consecutiveEmpty),
			totalEmpty:          clampNonNeg(totalEmpty),
			consecutiveBareText: clampNonNeg(consecutiveBareText),
			totalBareText:       clampNonNeg(totalBareText),
		}

		dec := decideNoToolCalls(noContent, in, resultToolName)
		if dec2 := decideNoToolCalls(noContent, in, resultToolName); dec != dec2 {
			t.Fatalf("non-deterministic: %+v vs %+v", dec, dec2)
		}

		// Retry XOR terminal.
		terminal := dec.Terminal != NoToolCallsNone
		if dec.Retry == terminal {
			t.Fatalf("Retry and terminal not mutually exclusive: %+v", dec)
		}
		if (dec.SteeringText != "") != dec.Retry {
			t.Fatalf("SteeringText!=\"\" must match Retry: %+v", dec)
		}

		// Counter accounting.
		if noContent {
			if dec.tracker.consecutiveEmpty != in.consecutiveEmpty+1 {
				t.Fatalf("consecutiveEmpty not incremented: %d -> %d", in.consecutiveEmpty, dec.tracker.consecutiveEmpty)
			}
			if dec.tracker.totalEmpty != in.totalEmpty+1 {
				t.Fatalf("totalEmpty not incremented: %d -> %d", in.totalEmpty, dec.tracker.totalEmpty)
			}
			if dec.tracker.consecutiveBareText != in.consecutiveBareText {
				t.Fatalf("consecutiveBareText changed on empty path: %d -> %d", in.consecutiveBareText, dec.tracker.consecutiveBareText)
			}
			if dec.tracker.totalBareText != in.totalBareText {
				t.Fatalf("totalBareText changed on empty path: %d -> %d", in.totalBareText, dec.tracker.totalBareText)
			}
			// Empty-budget exhaustion.
			exhausted := dec.tracker.consecutiveEmpty > MaxEmptyRetries || dec.tracker.totalEmpty > maxTotalEmptyResponses
			if exhausted {
				if dec.Terminal != NoToolCallsEmptyExhausted {
					t.Fatalf("expected emptyExhausted, got %v", dec.Terminal)
				}
			} else {
				if !dec.Retry {
					t.Fatalf("expected retry within budget: %+v", dec)
				}
				// The steering of the first two empty retries differs, and
				// the third onward holds. A decision carries the steering of
				// the retry count that produced it, observed by running
				// those retries rather than by reading their wording.
				var observed [3]string
				var fresh Rounds
				for i := range observed {
					observed[i] = fresh.DecideNoToolCalls(true, resultToolName).SteeringText
				}
				if observed[0] == observed[1] || observed[1] == observed[2] {
					t.Fatalf("empty steering does not escalate across retries: %q", observed)
				}
				want := observed[2]
				if dec.tracker.consecutiveEmpty < 3 {
					want = observed[dec.tracker.consecutiveEmpty-1]
				}
				if dec.SteeringText != want {
					t.Fatalf("steering for consecutive empty %d is not the one retry %d produced", dec.tracker.consecutiveEmpty, min(dec.tracker.consecutiveEmpty, 3))
				}
			}
		} else {
			if dec.tracker.consecutiveEmpty != 0 {
				t.Fatalf("consecutiveEmpty not reset on bare-text branch: %d", dec.tracker.consecutiveEmpty)
			}
			if dec.tracker.consecutiveBareText != in.consecutiveBareText+1 {
				t.Fatalf("consecutiveBareText not incremented: %d -> %d", in.consecutiveBareText, dec.tracker.consecutiveBareText)
			}
			if dec.tracker.totalBareText != in.totalBareText+1 {
				t.Fatalf("totalBareText not incremented: %d -> %d", in.totalBareText, dec.tracker.totalBareText)
			}
			if dec.tracker.totalEmpty != in.totalEmpty {
				t.Fatalf("totalEmpty changed on bare-text path: %d -> %d", in.totalEmpty, dec.tracker.totalEmpty)
			}
			if dec.tracker.consecutiveBareText > MaxBareTextRetries || dec.tracker.totalBareText > maxTotalBareTextResponses {
				if dec.Terminal != NoToolCallsBareTextExhausted {
					t.Fatalf("expected bareTextExhausted, got %v", dec.Terminal)
				}
			} else {
				if !dec.Retry {
					t.Fatalf("expected bare-text retry within budget: %+v", dec)
				}
			}
		}
	})
}
