package conversation

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/schema/schematest"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

func assistantCall(id, name, args string) schema.Turn {
	return schema.NewTurn(schema.TurnAssistant, llm.Message{
		Role: llm.RoleAssistant,
		Content: []llm.ContentPart{{
			Kind:     llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{ID: id, Name: name, Type: "function", Arguments: json.RawMessage(args)},
		}},
	})
}

// The second call is interrupted by another user input.
func interruptedHistory() []schema.Turn {
	return []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		assistantCall("c1", "read_file", `{}`),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("c1", "read_file", "ok", false)),
		assistantCall("c2", "read_file", `{}`),
		schema.NewTurn(schema.TurnUserInput, llm.User("second")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("done")),
	}
}

func TestOrphanRepairPassesOverTranscriptOnlyEntries(t *testing.T) {
	plain := interruptedHistory()
	plainRepaired, plainRepairs, plainAt := RepairOrphanedToolResults(plain)
	repaired, repairs, _ := RepairOrphanedToolResults(schematest.InterleaveTranscriptOnly(plain))
	if repairs != plainRepairs || len(plainAt) != 1 {
		t.Fatalf("repairs = %d, plain %d (plain insertions %v)", repairs, plainRepairs, plainAt)
	}
	var kept []schema.Turn
	for _, turn := range repaired {
		if !turn.Kind.TranscriptOnly() {
			kept = append(kept, turn)
		}
	}
	if len(kept) != len(plainRepaired) {
		t.Fatalf("repaired history has %d model turns, plain %d", len(kept), len(plainRepaired))
	}
	for i := range kept {
		if kept[i].Kind != plainRepaired[i].Kind || !reflect.DeepEqual(kept[i].Message, plainRepaired[i].Message) {
			t.Fatalf("turn %d = %s %+v, plain %s %+v", i, kept[i].Kind, kept[i].Message, plainRepaired[i].Kind, plainRepaired[i].Message)
		}
	}
}

// Resume must restore exactly the history it would restore without the
// transcript-only entries, and map a fork boundary to the same place.
func TestResumeSkipsTranscriptOnlyEntries(t *testing.T) {
	resume := func(turns []schema.Turn) Recovery {
		entries := make([]transcript.Entry, len(turns))
		for i, turn := range turns {
			entries[i] = transcript.Entry{Kind: "entry", Seq: i, Turn: turn}
		}
		r := Resume(transcript.EntriesOf(entries), VerifiedAttention{})
		// A repair synthetic is stamped with the time repair ran.
		for _, at := range r.insertions {
			r.Turns[at].Timestamp = time.Time{}
		}
		return r
	}
	compacted := slices.Insert(interruptedHistory(), 2, schema.NewTurn(schema.TurnSummary, llm.User("summary so far")))
	folded := slices.Clone(compacted)
	original := uint64(0)
	folded[3] = folded[0]
	folded[3].OriginalOrdinal = &original
	for _, tc := range []struct {
		name     string
		turns    []schema.Turn
		ordinals []int
	}{
		{"whole transcript", interruptedHistory(), []int{0, 1, 2, 3, -1, 4, 5}},
		{"after compaction", compacted, []int{2, 3, 4, -1, 5, 6}},
		{"folded original", folded, []int{2, 0, 3, -1, 4, 5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			interleaved := schematest.InterleaveTranscriptOnly(tc.turns)
			for i, turn := range interleaved {
				if turn.OriginalOrdinal != nil {
					ordinal := *turn.OriginalOrdinal*2 + 1
					interleaved[i].OriginalOrdinal = &ordinal
				}
			}
			plain, got := resume(tc.turns), resume(interleaved)
			if ordinals := got.PublicOrdinals(); !slices.Equal(ordinals, tc.ordinals) {
				t.Fatalf("interleaved public ordinals = %v, want %v", ordinals, tc.ordinals)
			}
			for i := range got.Turns {
				if ordinal := got.Turns[i].OriginalOrdinal; ordinal != nil {
					original := (*ordinal - 1) / 2
					got.Turns[i].OriginalOrdinal = &original
				}
			}
			if !reflect.DeepEqual(got.Turns, plain.Turns) || !slices.Equal(got.insertions, plain.insertions) {
				t.Fatalf("resumed history differs:\n got %d turns, insertions %v\nwant %d turns, insertions %v", len(got.Turns), got.insertions, len(plain.Turns), plain.insertions)
			}
			if len(plain.insertions) == 0 {
				t.Fatal("the fixture no longer exercises orphan repair")
			}
			if ordinals := plain.PublicOrdinals(); !slices.Equal(ordinals, tc.ordinals) {
				t.Fatalf("public ordinals = %v, want %v", ordinals, tc.ordinals)
			}
			// Plain entry d sits at interleaved index 2d+1, after a sample at
			// 2d; a boundary before plain entry d is either index there.
			for d := 0; d <= len(tc.turns); d++ {
				want := plain.Divergence(d)
				for _, boundary := range []int{2 * d, 2*d + 1} {
					if mapped := got.Divergence(boundary); mapped != want {
						t.Fatalf("boundary %d (plain %d) maps to %d, want %d", boundary, d, mapped, want)
					}
				}
			}
			// AsideSession and ForkSessionAtUserTurn persist the tip as len+1.
			wantTip := plain.Divergence(len(tc.turns) + 1)
			gotTip := got.Divergence(len(interleaved) + 1)
			if gotTip != wantTip {
				t.Fatalf("tip boundary maps to %d in interleaved vs %d in plain", gotTip, wantTip)
			}
			if n := InheritedTurns(gotTip, len(got.Turns)); n != len(got.Turns) {
				t.Fatalf("inherited %d turns at tip %d, want %d", n, gotTip, len(got.Turns))
			}
			// Publishing a correction to the live history must leave durable rows intact.
			first := plain.entries.At(plain.start)
			plain.Turns[0] = schema.Turn{}
			if !reflect.DeepEqual(plain.entries.At(plain.start), first) {
				t.Fatal("correcting recovered history changed the transcript")
			}
		})
	}
}

func TestRepairOrphanedToolResultsPreservesHookBeforeRealResult(t *testing.T) {
	t.Parallel()
	const callID = "call_with_hook"
	checkRealResult(t, callID, []schema.Turn{
		assistantCall(callID, "probe", `{}`),
		schema.NewTurn(schema.TurnHookCompleted, llm.System("PreToolUse hook exit 0")),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(callID, "probe", "ok", false)),
	})
}

func TestRepairOrphanedToolResultsPreservesSteeringBeforeRealResult(t *testing.T) {
	t.Parallel()
	const callID = "call_with_steering"
	checkRealResult(t, callID, []schema.Turn{
		assistantCall(callID, "communicate", `{"content":"done","end_turn":true}`),
		schema.NewTurn(schema.TurnSteering, llm.User("commit them")),
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(callID, "communicate", `{"accepted":true,"end_turn":true}`, false)),
	})
}

func TestDelegateAttention_HistoryRepairCannotCreateOrphanedToolResult(t *testing.T) {
	t.Parallel()
	const callID = "call-with-resolution"
	attention := schema.NewTurn(schema.TurnSteering, llm.User("delegate completed"))
	attention.AttentionID = "delegate:delivery-1"
	resolution := schema.NewTurn(schema.TurnAttentionResolution, llm.System("resolved"))
	resolution.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: attention.AttentionID, Disposition: "consumed"}
	checkRealResult(t, callID, []schema.Turn{
		attention,
		assistantCall(callID, "probe", `{}`),
		resolution,
		schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(callID, "probe", "real result", false)),
	})
}

func checkRealResult(t *testing.T, callID string, history []schema.Turn) {
	t.Helper()
	want := slices.Clone(history)
	result := *history[len(history)-1].Message.Content[0].ToolResult
	repaired, repairs, at := RepairOrphanedToolResults(history)
	if repairs != 0 || len(at) != 0 || !reflect.DeepEqual(repaired, want) {
		t.Fatalf("repair changed valid history: %d repairs at %v\n got %#v\nwant %#v", repairs, at, repaired, want)
	}
	results := 0
	for _, turn := range repaired {
		for _, part := range turn.Message.Content {
			if part.ToolResult != nil && part.ToolResult.ToolCallID == callID {
				results++
				if part.ToolResult.IsError || !reflect.DeepEqual(*part.ToolResult, result) {
					t.Fatalf("tool result = %#v, want real non-error result", part.ToolResult)
				}
			}
		}
	}
	if results != 1 {
		t.Fatalf("matching tool results = %d, want 1", results)
	}
}
