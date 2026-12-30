//go:build evenerfuzz

package transcript

import (
	"encoding/json"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// FuzzToolFailureRule drives the failure rule and the counter built on it. Both
// were entirely unreached by fuzzing, and both read values the model produces:
// a tool's opaque tool state, and the names a turn announces.
//
// The rule matters beyond a number. FailedToolResult is deliberately the single
// definition shared by the daemon counting failures as it writes them and the
// hub counting them by reading a finished transcript back, so a disagreement
// shows up as a session whose failure count contradicts the glyphs drawn beside
// it. The oracles are the rule's own documented clauses:
//
//   - communicate is never a failure, whatever else is true of it, because
//     ProjectTurn drops those results and they render no row to disagree with.
//   - An errored result is always a failure, except communicate.
//   - A result that did not error is never a failure, whatever tool produced it
//     and whatever its tool state says — a nonzero shell exit is a small inline
//     mark, not a failure (Jesse, 2026-10-16).
//   - ExitCodeFromToolState is total over arbitrary bytes and never reports a
//     code it did not read.
func FuzzToolFailureRule(f *testing.F) {
	f.Add("shell", false, []byte(`{"exit_code":1}`))
	f.Add("shell", false, []byte(`{"exit_code":0}`))
	f.Add("shell", false, []byte(`{}`))
	f.Add("shell", false, []byte(``))
	f.Add("shell", false, []byte(`not json`))
	f.Add("communicate", true, []byte(`{"exit_code":9}`))
	f.Add("read", true, []byte(``))
	f.Add("read", false, []byte(`{"exit_code":7}`))
	f.Add("exec_command", false, []byte(`{"exit_code":-1}`))

	f.Fuzz(func(t *testing.T, name string, isError bool, state []byte) {
		if len(state) > 4096 {
			t.Skip()
		}
		raw := json.RawMessage(state)

		code := ExitCodeFromToolState(raw)
		if len(state) == 0 && code != nil {
			t.Fatalf("ExitCodeFromToolState(empty) = %d, want nil", *code)
		}
		if code != nil && !json.Valid(state) {
			t.Fatalf("ExitCodeFromToolState read %d out of state that is not valid JSON: %q", *code, state)
		}

		failed := FailedToolResult(name, isError)

		switch {
		case name == "communicate":
			if failed {
				t.Fatalf("communicate counted as a failure (isError=%v, state=%q)", isError, state)
			}
		case isError:
			if !failed {
				t.Fatalf("errored %q result not counted as a failure", name)
			}
		default:
			if failed {
				t.Fatalf("clean %q result counted as a failure on state %q (exit code %v)", name, state, code)
			}
		}
	})
}

// FuzzFailureCounterAttribution drives the counter over synthesized turns.
//
// Its load-bearing property is attribution: a fork child's transcript opens
// with a verbatim copy of its parent's prefix, and charging those failures to
// the child is the bug fromEntryOrdinal exists to prevent. The count from any
// ordinal must equal that of a model that looks back over the whole transcript
// for each result's call, so a name announced before the cut still resolves a
// result that lands after it.
func FuzzFailureCounterAttribution(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3}, 0)
	f.Add([]byte{}, 5)
	// A call before the cut answered by a nameless error after it. The error
	// counts when shell made the call and does not when communicate did.
	f.Add([]byte{12, 14}, 2)
	f.Add([]byte{0, 14}, 2)
	// A result that carries its name settles the call, so the nameless error
	// after it has no call left to resolve from.
	f.Add([]byte{0, 1, 14}, 0)

	f.Fuzz(func(t *testing.T, script []byte, from int) {
		if len(script) > 512 {
			script = script[:512]
		}
		if from < 0 {
			from = -from
		}
		from %= 64

		// Each byte becomes one turn: a call announcing a name, a result that
		// carries its own name, or a result that omits it and must be resolved
		// from the call seen earlier. Four ids are shared by the whole script, so
		// results often answer an earlier call.
		callNames := append([]string{"communicate"}, ShellToolNames...)
		turns := make([]schema.Turn, 0, len(script))
		for _, b := range script {
			id, rest := string(rune('a'+b/3%4)), int(b/12)
			var part llm.ContentPart
			switch b % 3 {
			case 0:
				part = llm.ContentPart{
					Kind:     llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{ID: id, Name: callNames[rest%len(callNames)]},
				}
			case 1:
				part = llm.ContentPart{
					Kind:       llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{ToolCallID: id, Name: "read", IsError: rest%2 == 1},
				}
			default:
				part = llm.ContentPart{
					Kind: llm.ContentToolResult,
					ToolResult: &llm.ToolResultData{
						ToolCallID: id,
						IsError:    rest%2 == 1,
						ToolState:  json.RawMessage(`{"exit_code":1}`),
					},
				}
			}
			turns = append(turns, schema.Turn{Message: llm.Message{Content: []llm.ContentPart{part}}})
		}

		// failed reports whether turn i holds a failure, looking back for the
		// call that names a nameless result.
		failed := func(i int) bool {
			result := turns[i].Message.Content[0].ToolResult
			if result == nil || !result.IsError {
				return false
			}
			if result.Name != "" {
				return true
			}
			for _, earlier := range slices.Backward(turns[:i]) {
				part := earlier.Message.Content[0]
				if part.ToolCall != nil && part.ToolCall.ID == result.ToolCallID {
					return part.ToolCall.Name != "communicate"
				}
				if part.ToolResult != nil && part.ToolResult.ToolCallID == result.ToolCallID && part.ToolResult.Name != "" {
					break
				}
			}
			return true
		}

		count := func(fromOrdinal int) int {
			c := NewFailureCounter(fromOrdinal)
			last := 0
			for _, turn := range turns {
				c.Observe(turn)
				// Counting forward only: a live session's figure is never a
				// window, so it must never move backwards as turns arrive.
				if c.Count() < last {
					t.Fatalf("count went backwards: %d after %d", c.Count(), last)
				}
				last = c.Count()
			}
			return c.Count()
		}

		// Ordinals count from one, so zero and one both mean "inherited nothing".
		for _, fromOrdinal := range []int{0, 1, from} {
			want := 0
			for i := range turns {
				if i+1 >= fromOrdinal && failed(i) {
					want++
				}
			}
			if got := count(fromOrdinal); got != want {
				t.Fatalf("starting at ordinal %d counted %d failures, want %d", fromOrdinal, got, want)
			}
		}

		// A nil counter is a no-op rather than a panic: callers hold one only
		// when a session tracks failures at all.
		var nilCounter *FailureCounter
		nilCounter.Observe(schema.Turn{})
		if nilCounter.Count() != 0 {
			t.Fatal("nil counter reported a nonzero count")
		}
	})
}
