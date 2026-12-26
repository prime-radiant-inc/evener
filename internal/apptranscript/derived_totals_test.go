package apptranscript

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

func filepathJoinDerivedTotals(t testing.TB, name string) string {
	t.Helper()
	return filepath.Join(t.TempDir(), name)
}

// renderDerivedTotalsTranscript renders a header plus entries into the
// on-disk transcript bytes. writeDerivedTotalsTranscript writes them to a
// file; the differential fuzz seeds them directly.
func renderDerivedTotalsTranscript(t testing.TB, entries []schema.Turn) []byte {
	t.Helper()
	records := []any{transcript.Header{Kind: "header", FormatVersion: transcript.FormatVersion, SessionID: "derived"}}
	for i, turn := range entries {
		turn.Timestamp = time.Unix(1_700_000_000+int64(i), 0).UTC()
		records = append(records, transcript.Entry{Kind: "entry", Seq: i + 1, Turn: turn})
	}
	var data []byte
	for _, record := range records {
		line, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, line...)
		data = append(data, '\n')
	}
	return data
}

func marshalDerivedTotalsToolState(t testing.TB, state map[string]any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// writeDerivedTotalsTranscript writes a transcript whose entries carry both
// usage and tool calls/results, so a test can name the exact token sum and
// failure count it expects the combined scan to produce.
func writeDerivedTotalsTranscript(t testing.TB, entries []schema.Turn) string {
	t.Helper()
	path := filepathJoinDerivedTotals(t, "derived.transcript.jsonl")
	if err := os.WriteFile(path, renderDerivedTotalsTranscript(t, entries), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// requireDerivedTotalsFromFile is DerivedTotalsFromFile's test helper.
func requireDerivedTotalsFromFile(t testing.TB, cache *TurnCache, path string, maxLineBytes, fromEntryOrdinal int) (*appwire.EvenerUsage, int) {
	t.Helper()
	usage, failures, err := cache.DerivedTotalsFromFile(path, maxLineBytes, fromEntryOrdinal)
	if err != nil {
		t.Fatalf("DerivedTotalsFromFile: %v", err)
	}
	return usage, failures
}

// The combined scan answers exactly what the two individual scans answer:
// one transcript, both figures, one pass.
func TestDerivedTotalsFromFileMatchesIndividualScans(t *testing.T) {
	path := writeDerivedTotalsTranscript(t, []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Assistant("first"), Usage: llm.Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}},
		{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "shell"}},
		}}},
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1", Name: "shell", IsError: true}},
		}}},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("after failure"), Usage: llm.Usage{InputTokens: 200, OutputTokens: 20, TotalTokens: 220}},
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			// A nonzero exit alone is NOT a failure (Jesse, 2026-10-16).
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c2", Name: "shell", ToolState: marshalDerivedTotalsToolState(t, map[string]any{"exit_code": 1})}},
		}}},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("clean"), Usage: llm.Usage{InputTokens: 50, OutputTokens: 5, TotalTokens: 55}},
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c3", Name: "shell", ToolState: marshalDerivedTotalsToolState(t, map[string]any{"exit_code": 0})}},
		}}},
	})

	cache := NewTurnCache()
	usage, failures := requireDerivedTotalsFromFile(t, cache, path, testMaxLineBytes, 0)
	wantUsage := &appwire.EvenerUsage{InputTokens: 350, OutputTokens: 35, TotalTokens: 385}
	if usage == nil || *usage != *wantUsage {
		t.Fatalf("combined usage = %+v, want %+v", usage, wantUsage)
	}
	if failures != 1 {
		t.Fatalf("combined failures = %d, want 1 (the errored result, not the shell exit)", failures)
	}

	// The individual scans over the same file must agree with the combined one.
	individualUsage := requireUsageTotalFromFile(t, NewTurnCache(), path, testMaxLineBytes, 0)
	if individualUsage == nil || *individualUsage != *wantUsage {
		t.Fatalf("individual usage = %+v, want %+v", individualUsage, wantUsage)
	}
	individualFailures := requireFailedToolCalls(t, NewTurnCache(), path, 0)
	if individualFailures != 1 {
		t.Fatalf("individual failures = %d, want 1", individualFailures)
	}
}

// A fork child's inherited prefix contributes to neither figure, and the
// failure rule still resolves tool names from inherited calls.
func TestDerivedTotalsFromFileSkipsInheritedForkPrefix(t *testing.T) {
	path := writeDerivedTotalsTranscript(t, []schema.Turn{
		// Parent's prefix: entry 1 announces a call, entry 2 answers it
		// with a failure, entry 3 spends tokens.
		{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "p1", Name: "shell"}},
		}}},
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "p1", IsError: true}}, // nameless: resolved from p1's call
		}}},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("parent spend"), Usage: llm.Usage{InputTokens: 999, OutputTokens: 99, TotalTokens: 1098}},
		// Child's own history: entry 4 answers the inherited call with a
		// failure, entry 5 spends its own tokens.
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "p1", IsError: true}},
		}}},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("child spend"), Usage: llm.Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}},
	})

	usage, failures := requireDerivedTotalsFromFile(t, NewTurnCache(), path, testMaxLineBytes, 4)
	wantUsage := &appwire.EvenerUsage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}
	if usage == nil || *usage != *wantUsage {
		t.Fatalf("post-divergence usage = %+v, want %+v (never the parent's prefix)", usage, wantUsage)
	}
	if failures != 1 {
		t.Fatalf("post-divergence failures = %d, want 1 (the child's own; the parent's is excluded but its call still names the result)", failures)
	}
}

// An empty own span reports absent usage, not zero, and a zero failure count is
// still a real measurement.
func TestDerivedTotalsFromFileAbsentUsageForEmptySpan(t *testing.T) {
	path := writeDerivedTotalsTranscript(t, []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Assistant("parent only"), Usage: llm.Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}},
	})

	usage, failures := requireDerivedTotalsFromFile(t, NewTurnCache(), path, testMaxLineBytes, 3)
	if usage != nil {
		t.Fatalf("usage = %+v, want nil (an unopened fork has spent nothing)", usage)
	}
	if failures != 0 {
		t.Fatalf("failures = %d, want 0", failures)
	}
}

// The combined scan memoizes on the same file-identity gate the individual
// memos use, so a repeat read does not rescan; a grown file does.
func TestDerivedTotalsFromFileMemoizesByFileIdentity(t *testing.T) {
	path := writeDerivedTotalsTranscript(t, []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Assistant("one"), Usage: llm.Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}},
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1", Name: "shell", IsError: true}},
		}}},
	})
	cache := NewTurnCache()

	var scans int64
	restore := InstallReadObserverForTesting(func(stats ReadStats) { scans += stats.derivedScans })
	t.Cleanup(restore)

	first, firstFailures := requireDerivedTotalsFromFile(t, cache, path, testMaxLineBytes, 0)
	second, secondFailures := requireDerivedTotalsFromFile(t, cache, path, testMaxLineBytes, 0)
	if first == nil || second == nil || *first != *second {
		t.Fatalf("memoized usage differs: %+v vs %+v", first, second)
	}
	if firstFailures != secondFailures {
		t.Fatalf("memoized failures differ: %d vs %d", firstFailures, secondFailures)
	}
	if scans != 1 {
		t.Fatalf("transcript derived scans = %d, want 1 (second read served from the memo)", scans)
	}
}

// One file-identity gate backs all three derived scans. The first read of each
// scans once, a repeat read is served from its memo, and a grown file
// invalidates all three. This is the invariant the single memoizeScan helper
// exists to keep: three copies of the gate could drift apart, and the
// differential fuzz that pins the figures together does not see the gate.
func TestDerivedScansShareOneFileIdentityGate(t *testing.T) {
	entries := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Assistant("one"), Usage: llm.Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}},
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1", Name: "shell", IsError: true}},
		}}},
	}
	path := writeDerivedTotalsTranscript(t, entries)
	cache := NewTurnCache()

	var usageScans, failureScans, derivedScans int64
	restore := InstallReadObserverForTesting(func(stats ReadStats) {
		usageScans += stats.usageScans
		failureScans += stats.failureScans
		derivedScans += stats.derivedScans
	})
	t.Cleanup(restore)

	readAll := func() {
		requireUsageTotalFromFile(t, cache, path, testMaxLineBytes, 0)
		requireFailedToolCalls(t, cache, path, 0)
		requireDerivedTotalsFromFile(t, cache, path, testMaxLineBytes, 0)
	}
	readAll()
	if usageScans != 1 || failureScans != 1 || derivedScans != 1 {
		t.Fatalf("first read scans = usage:%d failures:%d derived:%d, want 1 each", usageScans, failureScans, derivedScans)
	}
	readAll()
	if usageScans != 1 || failureScans != 1 || derivedScans != 1 {
		t.Fatalf("repeat read scans = usage:%d failures:%d derived:%d, want all served from memo", usageScans, failureScans, derivedScans)
	}

	grown := writeDerivedTotalsTranscript(t, append(entries, schema.Turn{
		Kind: schema.TurnAssistant, Message: llm.Assistant("two"), Usage: llm.Usage{InputTokens: 200, OutputTokens: 20, TotalTokens: 220},
	}))
	data, err := os.ReadFile(grown)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	readAll()
	if usageScans != 2 || failureScans != 2 || derivedScans != 2 {
		t.Fatalf("post-growth scans = usage:%d failures:%d derived:%d, want 2 each", usageScans, failureScans, derivedScans)
	}
}

// A missing or legacy transcript is unknown, not a fabricated zero.
func TestDerivedTotalsFromFilePropagatesErrors(t *testing.T) {
	missing := filepathJoinDerivedTotals(t, "absent.transcript.jsonl")
	if _, _, err := NewTurnCache().DerivedTotalsFromFile(missing, testMaxLineBytes, 0); err == nil {
		t.Fatal("DerivedTotalsFromFile on a missing transcript returned no error")
	} else if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v, want it to wrap os.ErrNotExist", err)
	}

	legacy := filepathJoinDerivedTotals(t, "legacy.transcript.jsonl")
	if err := os.WriteFile(legacy, []byte(`{"kind":"header","format_version":1}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := NewTurnCache().DerivedTotalsFromFile(legacy, testMaxLineBytes, 0); err == nil {
		t.Fatal("DerivedTotalsFromFile on a v1 transcript returned no error; want unknown, not a fabricated figure")
	}
}

type derivedTotalsRow struct {
	name             string
	entries          []schema.Turn
	fromEntryOrdinal int
	wantUsage        *appwire.EvenerUsage
	wantFailures     int
	checkIndividual  bool
}

func TestDerivedTotalsFromFile(t *testing.T) {
	for _, tc := range []derivedTotalsRow{
		{
			name: "matches_individual_scans",
			entries: []schema.Turn{
				{Kind: schema.TurnAssistant, Message: llm.Assistant("first"), Usage: llm.Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}},
				{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "shell"}},
				}}},
				{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
					{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1", Name: "shell", IsError: true}},
				}}},
				{Kind: schema.TurnAssistant, Message: llm.Assistant("after failure"), Usage: llm.Usage{InputTokens: 200, OutputTokens: 20, TotalTokens: 220}},
				{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
					// A nonzero exit alone is NOT a failure (Jesse, 2026-10-16).
					{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c2", Name: "shell", ToolState: marshalDerivedTotalsToolState(t, map[string]any{"exit_code": 1})}},
				}}},
				{Kind: schema.TurnAssistant, Message: llm.Assistant("clean"), Usage: llm.Usage{InputTokens: 50, OutputTokens: 5, TotalTokens: 55}},
				{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
					{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c3", Name: "shell", ToolState: marshalDerivedTotalsToolState(t, map[string]any{"exit_code": 0})}},
				}}},
			},
			wantUsage:       &appwire.EvenerUsage{InputTokens: 350, OutputTokens: 35, TotalTokens: 385},
			wantFailures:    1,
			checkIndividual: true,
		},
		{
			name: "skips_inherited_fork_prefix",
			entries: []schema.Turn{
				// Parent's prefix: entry 1 announces a call, entry 2 answers it
				// with a failure, entry 3 spends tokens.
				{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
					{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "p1", Name: "shell"}},
				}}},
				{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
					{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "p1", IsError: true}},
				}}},
				{Kind: schema.TurnAssistant, Message: llm.Assistant("parent spend"), Usage: llm.Usage{InputTokens: 999, OutputTokens: 99, TotalTokens: 1098}},
				// Child's own history: entry 4 answers the inherited call with a
				// failure, entry 5 spends its own tokens.
				{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
					{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "p1", IsError: true}},
				}}},
				{Kind: schema.TurnAssistant, Message: llm.Assistant("child spend"), Usage: llm.Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}},
			},
			fromEntryOrdinal: 4,
			wantUsage:        &appwire.EvenerUsage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110},
			wantFailures:     1,
		},
		{
			name: "absent_usage_for_empty_span",
			entries: []schema.Turn{
				{Kind: schema.TurnAssistant, Message: llm.Assistant("parent only"), Usage: llm.Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}},
			},
			fromEntryOrdinal: 3,
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			path := writeDerivedTotalsTranscript(t, tc.entries)
			cache := NewTurnCache()
			usage, failures := requireDerivedTotalsFromFile(t, cache, path, testMaxLineBytes, tc.fromEntryOrdinal)
			if (usage == nil) != (tc.wantUsage == nil) || (usage != nil && *usage != *tc.wantUsage) {
				t.Fatalf("usage = %+v, want %+v", usage, tc.wantUsage)
			}
			if failures != tc.wantFailures {
				t.Fatalf("failures = %d, want %d", failures, tc.wantFailures)
			}
			if !tc.checkIndividual {
				return
			}
			individualUsage := requireUsageTotalFromFile(t, NewTurnCache(), path, testMaxLineBytes, 0)
			if individualUsage == nil || *individualUsage != *tc.wantUsage {
				t.Fatalf("individual usage = %+v, want %+v", individualUsage, tc.wantUsage)
			}
			individualFailures := requireFailedToolCalls(t, NewTurnCache(), path, 0)
			if individualFailures != tc.wantFailures {
				t.Fatalf("individual failures = %d, want %d", individualFailures, tc.wantFailures)
			}
		})
	}
}

type scanOutcome struct {
	usage    *appwire.EvenerUsage
	failures int
	err      error
}

type scanWant struct {
	usage    *appwire.EvenerUsage
	failures int
}

type derivedScanCase struct {
	name       string
	scans      func(ReadStats) int64
	read       func(*TurnCache, string, int) scanOutcome
	hasUsage   bool
	hasFailure bool
}

var (
	usageTotalScan = derivedScanCase{
		name: "usage_total", hasUsage: true,
		scans: func(stats ReadStats) int64 { return stats.usageScans },
		read: func(cache *TurnCache, path string, from int) scanOutcome {
			usage, err := cache.UsageTotalFromFile(path, testMaxLineBytes, from)
			return scanOutcome{usage: usage, err: err}
		},
	}
	failedToolCallsScan = derivedScanCase{
		name: "failed_tool_calls", hasFailure: true,
		scans: func(stats ReadStats) int64 { return stats.failureScans },
		read: func(cache *TurnCache, path string, from int) scanOutcome {
			failures, err := cache.FailedToolCallsFromFile(path, testMaxLineBytes, from)
			return scanOutcome{failures: failures, err: err}
		},
	}
	derivedTotalsScan = derivedScanCase{
		name: "derived_totals", hasUsage: true, hasFailure: true,
		scans: func(stats ReadStats) int64 { return stats.derivedScans },
		read: func(cache *TurnCache, path string, from int) scanOutcome {
			usage, failures, err := cache.DerivedTotalsFromFile(path, testMaxLineBytes, from)
			return scanOutcome{usage: usage, failures: failures, err: err}
		},
	}
)

func requireScanRead(t *testing.T, scan derivedScanCase, cache *TurnCache, path string, from int) scanOutcome {
	t.Helper()
	out := scan.read(cache, path, from)
	if out.err != nil {
		t.Fatalf("%s scan: %v", scan.name, out.err)
	}
	return out
}

func requireScanWant(t *testing.T, scan derivedScanCase, got scanOutcome, want scanWant) {
	t.Helper()
	if scan.hasUsage && ((got.usage == nil) != (want.usage == nil) || (got.usage != nil && *got.usage != *want.usage)) {
		t.Fatalf("%s usage = %+v, want %+v", scan.name, got.usage, want.usage)
	}
	if scan.hasFailure && got.failures != want.failures {
		t.Fatalf("%s failures = %d, want %d", scan.name, got.failures, want.failures)
	}
}

func derivedGrowthEntries(grown bool) []schema.Turn {
	entries := []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Assistant("one"), Usage: llm.Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}},
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1", Name: "shell", IsError: true}},
		}}},
	}
	if grown {
		entries = append(entries,
			schema.Turn{Kind: schema.TurnAssistant, Message: llm.Assistant("two"), Usage: llm.Usage{InputTokens: 200, OutputTokens: 20, TotalTokens: 220}},
			schema.Turn{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
				{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c2", Name: "shell", IsError: true}},
			}}},
		)
	}
	return entries
}

func derivedForkEntries() []schema.Turn {
	return []schema.Turn{
		{Kind: schema.TurnAssistant, Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "p1", Name: "shell"}},
		}}},
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "p1", IsError: true}},
		}}},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("parent spend"), Usage: llm.Usage{InputTokens: 999, OutputTokens: 99, TotalTokens: 1098}},
		{Kind: schema.TurnToolResults, Message: llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "p1", IsError: true}},
		}}},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("child spend"), Usage: llm.Usage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}},
	}
}

func TestDerivedScansMemoizeByFileIdentity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		scan    derivedScanCase
		fixture func(t testing.TB) string
		reads   int
		want    scanWant
	}{
		{
			name: "usage_total", scan: usageTotalScan,
			fixture: func(t testing.TB) string { return writeUsageTranscript(t, []*llm.Usage{usage(100, 10, 110, 0)}) },
			reads:   2,
			want:    scanWant{usage: &appwire.EvenerUsage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}},
		},
		{
			name: "failed_tool_calls", scan: failedToolCallsScan,
			fixture: func(t testing.TB) string { return writeToolCallTranscript(t, [][]toolCall{{{tool: "read_file", isError: true}}}) },
			reads:   3,
			want:    scanWant{failures: 1},
		},
		{
			name: "derived_totals", scan: derivedTotalsScan,
			fixture: func(t testing.TB) string { return writeDerivedTotalsTranscript(t, derivedGrowthEntries(false)) },
			reads:   2,
			want:    scanWant{usage: &appwire.EvenerUsage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}, failures: 1},
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			path := tc.fixture(t)
			cache := NewTurnCache()
			var scans int64
			restore := InstallReadObserverForTesting(func(stats ReadStats) { scans += tc.scan.scans(stats) })
			t.Cleanup(restore)
			for i := 0; i < tc.reads; i++ {
				requireScanWant(t, tc.scan, requireScanRead(t, tc.scan, cache, path, 0), tc.want)
			}
			if scans != 1 {
				t.Fatalf("%s transcript scans = %d, want 1 (repeat reads served from the memo)", tc.scan.name, scans)
			}
		})
	}
}

func TestDerivedScansRescanAfterGrowth(t *testing.T) {
	for _, tc := range []struct {
		name    string
		scan    derivedScanCase
		fixture func(t testing.TB) string
		grow    func(t testing.TB, path string)
		before  scanWant
		after   scanWant
	}{
		{
			name: "usage_total", scan: usageTotalScan,
			fixture: func(t testing.TB) string { return writeUsageTranscript(t, []*llm.Usage{usage(100, 10, 110, 0)}) },
			grow: func(t testing.TB, path string) {
				extra, err := json.Marshal(transcript.Entry{Kind: "entry", Seq: 2, Turn: schema.Turn{
					Kind: schema.TurnAssistant, Message: llm.Assistant("more"),
					Timestamp: time.Unix(1_700_000_100, 0).UTC(),
					Usage:     llm.Usage{InputTokens: 400, OutputTokens: 40, TotalTokens: 440},
				}})
				if err != nil {
					t.Fatal(err)
				}
				file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := file.Write(append(extra, '\n')); err != nil {
					t.Fatal(err)
				}
				if err := file.Close(); err != nil {
					t.Fatal(err)
				}
			},
			before: scanWant{usage: &appwire.EvenerUsage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}},
			after:  scanWant{usage: &appwire.EvenerUsage{InputTokens: 500, OutputTokens: 50, TotalTokens: 550}},
		},
		{
			name: "failed_tool_calls", scan: failedToolCallsScan,
			fixture: func(t testing.TB) string { return writeToolCallTranscript(t, [][]toolCall{{{tool: "read_file", isError: true}}}) },
			grow: func(t testing.TB, path string) {
				grown := writeToolCallTranscript(t, [][]toolCall{
					{{tool: "read_file", isError: true}},
					{{tool: "read_file", isError: true}},
				})
				data, err := os.ReadFile(grown)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, data, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			before: scanWant{failures: 1},
			after:  scanWant{failures: 2},
		},
		{
			name: "derived_totals", scan: derivedTotalsScan,
			fixture: func(t testing.TB) string { return writeDerivedTotalsTranscript(t, derivedGrowthEntries(false)) },
			grow: func(t testing.TB, path string) {
				grown := writeDerivedTotalsTranscript(t, derivedGrowthEntries(true))
				data, err := os.ReadFile(grown)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
			},
			before: scanWant{usage: &appwire.EvenerUsage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}, failures: 1},
			after:  scanWant{usage: &appwire.EvenerUsage{InputTokens: 300, OutputTokens: 30, TotalTokens: 330}, failures: 2},
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			path := tc.fixture(t)
			cache := NewTurnCache()
			requireScanWant(t, tc.scan, requireScanRead(t, tc.scan, cache, path, 0), tc.before)
			tc.grow(t, path)
			requireScanWant(t, tc.scan, requireScanRead(t, tc.scan, cache, path, 0), tc.after)
		})
	}
}

func TestDerivedScansSeparateDivergenceOrdinals(t *testing.T) {
	for _, tc := range []struct {
		name       string
		scan       derivedScanCase
		fixture    func(t testing.TB) string
		firstFrom  int
		firstWant  scanWant
		secondFrom int
		secondWant scanWant
	}{
		{
			name: "failed_tool_calls", scan: failedToolCallsScan,
			fixture: func(t testing.TB) string {
				return writeToolCallTranscript(t, [][]toolCall{
					{{tool: "read_file", isError: true}},
					{{tool: "read_file", isError: true}},
				})
			},
			firstFrom: 0, firstWant: scanWant{failures: 2},
			secondFrom: 3, secondWant: scanWant{failures: 1},
		},
		{
			name: "usage_total", scan: usageTotalScan,
			fixture: func(t testing.TB) string {
				return writeUsageTranscript(t, []*llm.Usage{
					usage(100, 10, 110, 40),
					usage(200, 20, 220, 80),
					nil,
					usage(300, 30, 330, 16),
				})
			},
			firstFrom:  0,
			firstWant:  scanWant{usage: &appwire.EvenerUsage{InputTokens: 600, OutputTokens: 60, TotalTokens: 660, CacheReadTokens: 136}},
			secondFrom: 3,
			secondWant: scanWant{usage: &appwire.EvenerUsage{InputTokens: 300, OutputTokens: 30, TotalTokens: 330, CacheReadTokens: 16}},
		},
		{
			name: "derived_totals", scan: derivedTotalsScan,
			fixture: func(t testing.TB) string { return writeDerivedTotalsTranscript(t, derivedForkEntries()) },
			firstFrom:  0,
			firstWant:  scanWant{usage: &appwire.EvenerUsage{InputTokens: 1099, OutputTokens: 109, TotalTokens: 1208}, failures: 2},
			secondFrom: 4,
			secondWant: scanWant{usage: &appwire.EvenerUsage{InputTokens: 100, OutputTokens: 10, TotalTokens: 110}, failures: 1},
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			path := tc.fixture(t)
			cache := NewTurnCache()
			requireScanWant(t, tc.scan, requireScanRead(t, tc.scan, cache, path, tc.firstFrom), tc.firstWant)
			requireScanWant(t, tc.scan, requireScanRead(t, tc.scan, cache, path, tc.secondFrom), tc.secondWant)
		})
	}
}

func TestDerivedScansReportUnreadableTranscripts(t *testing.T) {
	for _, tc := range []struct {
		name          string
		scan          derivedScanCase
		filename      string
		content       string
		wantNotExist  bool
		checkNilUsage bool
	}{
		{
			name: "usage_total/unsupported_format", scan: usageTotalScan,
			filename: "legacy.transcript.jsonl", content: `{"kind":"header","format_version":1}` + "\n",
			checkNilUsage: true,
		},
		{
			name: "usage_total/missing", scan: usageTotalScan,
			filename: "absent.transcript.jsonl", checkNilUsage: true,
		},
		{
			name: "failed_tool_calls/unsupported_format", scan: failedToolCallsScan,
			filename: "v1.transcript.jsonl", content: `{"kind":"header","format_version":1,"session_id":"old"}` + "\n",
		},
		{
			name: "failed_tool_calls/missing", scan: failedToolCallsScan,
			filename: "absent.transcript.jsonl", wantNotExist: true,
		},
		{
			name: "derived_totals/unsupported_format", scan: derivedTotalsScan,
			filename: "legacy.transcript.jsonl", content: `{"kind":"header","format_version":1}` + "\n",
		},
		{
			name: "derived_totals/missing", scan: derivedTotalsScan,
			filename: "absent.transcript.jsonl", wantNotExist: true,
		},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.filename)
			if tc.content != "" {
				if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			out := tc.scan.read(NewTurnCache(), path, 0)
			if out.err == nil {
				t.Fatalf("%s on an unreadable transcript returned no error; want unknown, not a fabricated figure", tc.scan.name)
			}
			if tc.wantNotExist && !errors.Is(out.err, os.ErrNotExist) {
				t.Fatalf("error = %v, want it to wrap os.ErrNotExist", out.err)
			}
			if tc.checkNilUsage && out.usage != nil {
				t.Fatalf("%s usage = %+v, want nil alongside the error", tc.scan.name, out.usage)
			}
		})
	}
}
