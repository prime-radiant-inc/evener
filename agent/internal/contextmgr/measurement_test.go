package contextmgr

import (
	"strings"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// TestRequestMeasurementOwnerPinsTheDispatchedPrefix pins the owner's
// decision without a Session: an append during dispatch keeps the captured
// prefix so the reader prices the appended turns as a delta, while a history
// rewrite or a request-shape change invalidates the count.
func TestRequestMeasurementOwnerPinsTheDispatchedPrefix(t *testing.T) {
	t.Parallel()
	history := textHistory(3, 40)
	const (
		revision     = 4
		systemPrompt = "system"
		toolDefsGen  = 9
	)
	anchor := PrefixAnchor(history, len(history))
	appended := append(append([]schema.Turn{}, history...), textHistory(2, 40)...)
	rewritten := append([]schema.Turn{}, history...)
	rewritten[0] = schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("y", 40)))
	rewrittenBoundary := append([]schema.Turn{}, history...)
	rewrittenBoundary[len(history)-1] = schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("y", 40)))

	t.Run("no capture measures resident history", func(t *testing.T) {
		var m RequestMeasurement
		length, gotAnchor, ok := m.Settle(appended, revision, systemPrompt, toolDefsGen)
		if !ok {
			t.Fatal("settle refused a session with no capture")
		}
		if want := PrefixAnchor(appended, len(appended)); length != len(appended) || gotAnchor != want {
			t.Fatalf("no-capture settle returned prefix %d anchor %q, want resident %d %q", length, gotAnchor, len(appended), want)
		}
	})

	t.Run("append keeps the captured prefix", func(t *testing.T) {
		var m RequestMeasurement
		m.Capture(history, revision, systemPrompt, toolDefsGen)
		length, gotAnchor, ok := m.Settle(appended, revision, systemPrompt, toolDefsGen)
		if !ok {
			t.Fatal("settle dropped the count after an ordinary append")
		}
		if length != len(history) || gotAnchor != anchor {
			t.Fatalf("settle returned prefix %d anchor %q, want %d %q: the count moved off the dispatched prefix", length, gotAnchor, len(history), anchor)
		}
		if m.ok {
			t.Fatal("settle left the capture pending")
		}
	})

	t.Run("advance follows an append and refuses a rewrite", func(t *testing.T) {
		var m RequestMeasurement
		m.Capture(history, revision, systemPrompt, toolDefsGen)
		m.Advance(appended, revision, len(appended))
		if m.length != len(appended) || m.anchor != PrefixAnchor(appended, len(appended)) {
			t.Fatalf("advance left prefix %d anchor %q, want %d %q", m.length, m.anchor, len(appended), PrefixAnchor(appended, len(appended)))
		}
		var stale RequestMeasurement
		stale.Capture(history, revision, systemPrompt, toolDefsGen)
		stale.Advance(appended, revision+1, len(appended))
		if stale.length != len(history) || stale.anchor != anchor {
			t.Fatalf("advance moved a capture across a rewrite: prefix %d anchor %q, want %d %q", stale.length, stale.anchor, len(history), anchor)
		}
	})

	for _, tc := range []struct {
		name         string
		history      []schema.Turn
		revision     int
		systemPrompt string
		toolDefsGen  int
	}{
		{
			name:         "rewrite invalidates",
			history:      rewritten,
			revision:     revision + 1,
			systemPrompt: systemPrompt,
			toolDefsGen:  toolDefsGen,
		},
		{
			name:         "prefix rewrite with unchanged revision invalidates",
			history:      rewrittenBoundary,
			revision:     revision,
			systemPrompt: systemPrompt,
			toolDefsGen:  toolDefsGen,
		},
		{
			name:         "system prompt change invalidates",
			history:      appended,
			revision:     revision,
			systemPrompt: systemPrompt + " changed",
			toolDefsGen:  toolDefsGen,
		},
		{
			name:         "tool definitions change invalidates",
			history:      appended,
			revision:     revision,
			systemPrompt: systemPrompt,
			toolDefsGen:  toolDefsGen + 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var m RequestMeasurement
			m.Capture(history, revision, systemPrompt, toolDefsGen)
			length, gotAnchor, ok := m.Settle(tc.history, tc.revision, tc.systemPrompt, tc.toolDefsGen)
			if ok {
				t.Fatalf("settle accepted a count against changed dispatch facts: prefix %d anchor %q", length, gotAnchor)
			}
			if m.ok {
				t.Fatal("settle left the capture pending after invalidation")
			}
		})
	}
}

// The recorded input count adds cache reads and writes to the plain input,
// never falls below the full-history estimate, and is withheld when the
// response ran a server-side web search or the count is not positive.
func TestEffectiveRecordedInputTokens(t *testing.T) {
	t.Parallel()
	read, write, zero := 7, 5, 0
	for _, tc := range []struct {
		name       string
		usage      llm.Usage
		estimate   int
		webSearch  bool
		wantTokens int
		wantRecord bool
	}{
		{name: "plain input", usage: llm.Usage{InputTokens: 10}, wantTokens: 10, wantRecord: true},
		{name: "cache reads and writes add to input", usage: llm.Usage{InputTokens: 10, CacheReadTokens: &read, CacheWriteTokens: &write}, wantTokens: 22, wantRecord: true},
		{name: "estimate raises a smaller count", usage: llm.Usage{InputTokens: 1}, estimate: 100, wantTokens: 100, wantRecord: true},
		{name: "estimate never lowers a larger count", usage: llm.Usage{InputTokens: 500}, estimate: 100, wantTokens: 500, wantRecord: true},
		{name: "empty usage records nothing", usage: llm.Usage{}},
		{name: "zero cache counts record nothing", usage: llm.Usage{CacheReadTokens: &zero, CacheWriteTokens: &zero}},
		{name: "web search records nothing", usage: llm.Usage{InputTokens: 10}, estimate: 100, webSearch: true},
	} {
		tokens, record := EffectiveRecordedInputTokens(tc.usage, tc.estimate, tc.webSearch)
		if tokens != tc.wantTokens || record != tc.wantRecord {
			t.Errorf("%s: EffectiveRecordedInputTokens = (%d, %v), want (%d, %v)", tc.name, tokens, record, tc.wantTokens, tc.wantRecord)
		}
	}
}
