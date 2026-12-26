package apptranscript

import (
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// writeUsageTranscript writes a transcript whose Nth entry carries the Nth
// usage triple, so a test can name the exact tokens it expects a range to sum.
// A nil triple writes an entry with no usage at all (the shape a USER_INPUT or
// TOOL_RESULTS entry really has on disk).
func writeUsageTranscript(t testing.TB, usages []*llm.Usage) string {
	t.Helper()
	var turns []schema.Turn
	for i, u := range usages {
		turn := schema.Turn{
			Kind:      schema.TurnAssistant,
			Message:   llm.Assistant("turn"),
			Timestamp: time.Unix(1_700_000_000+int64(i), 0).UTC(),
		}
		if u != nil {
			turn.Usage = *u
		} else {
			turn.Kind = schema.TurnUserInput
			turn.Message = llm.User("turn")
		}
		turns = append(turns, turn)
	}
	return writeProjectionFixture(t, transcript.Header{SessionID: "usage"}, turns...)
}

func usage(in, out, total, cacheRead int) *llm.Usage {
	u := llm.Usage{InputTokens: in, OutputTokens: out, TotalTokens: total}
	if cacheRead != 0 {
		u.CacheReadTokens = &cacheRead
	}
	return &u
}

func requireUsageTotalFromFile(t testing.TB, cache *TurnCache, path string, maxLineBytes, fromEntryOrdinal int) *appwire.EvenerUsage {
	t.Helper()
	got, err := cache.UsageTotalFromFile(path, maxLineBytes, fromEntryOrdinal)
	if err != nil {
		t.Fatalf("UsageTotalFromFile: %v", err)
	}
	return got
}

type usageTotalRow struct {
	name             string
	usages           []*llm.Usage
	fromEntryOrdinal int
	want             *appwire.EvenerUsage
}

func TestUsageTotalFromFile(t *testing.T) {
	for _, tc := range []usageTotalRow{
		{
			name: "sums_every_entry_in_the_transcript",
			usages: []*llm.Usage{
				usage(100, 10, 110, 40),
				nil,
				usage(200, 20, 220, 80),
				nil,
				usage(300, 30, 330, 0),
			},
			want: &appwire.EvenerUsage{InputTokens: 600, OutputTokens: 60, TotalTokens: 660, CacheReadTokens: 120},
		},
		{
			name: "skips_the_inherited_fork_prefix",
			usages: []*llm.Usage{
				usage(100, 10, 110, 40), // parent's, entry 1
				usage(200, 20, 220, 80), // parent's, entry 2
				nil,                     // the child's own diverging input, entry 3
				usage(300, 30, 330, 16), // the child's own, entry 4
			},
			fromEntryOrdinal: 3,
			want:             &appwire.EvenerUsage{InputTokens: 300, OutputTokens: 30, TotalTokens: 330, CacheReadTokens: 16},
		},
		{
			name: "reports_absent_for_an_empty_own_span",
			usages: []*llm.Usage{
				usage(100, 10, 110, 40),
				usage(200, 20, 220, 80),
			},
			fromEntryOrdinal: 3,
		},
		{
			// A transcript whose entries carry no usage at all (every provider
			// field unset) reports absent rather than an all-zero EvenerUsage,
			// matching appwire.EvenerUsageFromLLM's own absent-vs-zero rule.
			name:   "reports_absent_when_no_entry_carries_usage",
			usages: []*llm.Usage{nil, nil, nil},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeUsageTranscript(t, tc.usages)
			got := requireUsageTotalFromFile(t, NewTurnCache(), path, testMaxLineBytes, tc.fromEntryOrdinal)
			if tc.want == nil {
				if got != nil {
					t.Fatalf("usage total = %+v, want nil", got)
				}
				return
			}
			if got == nil || *got != *tc.want {
				t.Fatalf("usage total = %+v, want %+v", got, tc.want)
			}
		})
	}
}
