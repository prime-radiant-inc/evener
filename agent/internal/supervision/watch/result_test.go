package watch

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	tooldefs "primeradiant.com/evener/agent/internal/tool"
)

func handlerJSON(t *testing.T, value any) []byte {
	t.Helper()
	result, ok := value.(tooldefs.StateResult)
	if !ok {
		t.Fatalf("unexpected result type %T", value)
	}
	encoded, err := json.Marshal(result.State)
	if err != nil {
		t.Fatalf("marshal watch state: %v", err)
	}
	return encoded
}

func TestMarshalWatchResultSurfacesEventFilter(t *testing.T) {
	t.Parallel()
	res, err := MarshalResult(Result{
		Target:   Caller,
		Watching: true,
		Events:   []string{"assistant.tool"},
		EventFilter: &EventFilter{
			ToolName: "read_file",
			Status:   "ok",
		},
	}, 4096)
	if err != nil {
		t.Fatalf("marshal watch result: %v", err)
	}
	var out ToolResult
	if err := json.Unmarshal(handlerJSON(t, res), &out); err != nil {
		t.Fatalf("unmarshal watch result: %v (%s)", err, res)
	}
	if out.EventFilter == nil || out.EventFilter.ToolName != "read_file" || out.EventFilter.Status != "ok" {
		t.Fatalf("event_filter = %+v, want read_file/ok", out.EventFilter)
	}
	state, ok := res.(tooldefs.StateResult)
	if !ok {
		t.Fatalf("result type = %T, want StateResult", res)
	}
	if !strings.Contains(state.Output, "where tool_name=read_file,status=ok") {
		t.Fatalf("model output = %q, want event filter summary", state.Output)
	}
}

func TestMarshalWatchResultSurfacesWatchIDInModelOutput(t *testing.T) {
	t.Parallel()
	created, err := MarshalResult(Result{
		WatchID:  "watch_visible",
		Target:   Caller,
		Watching: true,
		Events:   []string{"assistant.tool"},
	}, 4096)
	if err != nil {
		t.Fatalf("marshal created watch result: %v", err)
	}
	createdState, ok := created.(tooldefs.StateResult)
	if !ok {
		t.Fatalf("created result type = %T, want StateResult", created)
	}
	if !strings.Contains(createdState.Output, "watch_id watch_visible") {
		t.Fatalf("created model output = %q, want watch_id", createdState.Output)
	}

	cleared, err := MarshalResult(Result{
		WatchID:  "watch_visible",
		Target:   Caller,
		Watching: false,
	}, 4096)
	if err != nil {
		t.Fatalf("marshal cleared watch result: %v", err)
	}
	clearedState, ok := cleared.(tooldefs.StateResult)
	if !ok {
		t.Fatalf("cleared result type = %T, want StateResult", cleared)
	}
	if !strings.Contains(clearedState.Output, "watch_id watch_visible") {
		t.Fatalf("cleared model output = %q, want watch_id", clearedState.Output)
	}
}

func TestMarshalWatchResultSurfacesFired(t *testing.T) {
	t.Parallel()
	firedOut, err := MarshalResult(Result{
		Target:      "job_1",
		Watching:    true,
		OutputMatch: "ready",
		Fired:       true,
	}, 4096)
	if err != nil {
		t.Fatalf("marshal fired result: %v", err)
	}
	var fired ToolResult
	if err := json.Unmarshal(handlerJSON(t, firedOut), &fired); err != nil {
		t.Fatalf("unmarshal fired result: %v (%s)", err, firedOut)
	}
	if !fired.Fired {
		t.Fatalf("fired result must project fired=true, got %s", firedOut)
	}
	if !strings.Contains(string(handlerJSON(t, firedOut)), `"fired":true`) {
		t.Fatalf("fired result JSON = %s, want it to contain \"fired\":true", firedOut)
	}

	notFiredOut, err := MarshalResult(Result{
		Target:      "job_1",
		Watching:    true,
		OutputMatch: "ready",
		Fired:       false,
	}, 4096)
	if err != nil {
		t.Fatalf("marshal not-fired result: %v", err)
	}
	// Contract §7.1: fired serializes explicitly even when false.
	if !strings.Contains(string(handlerJSON(t, notFiredOut)), `"fired":false`) {
		t.Fatalf("not-fired result JSON = %s, want explicit \"fired\":false", notFiredOut)
	}
	var notFired ToolResult
	if err := json.Unmarshal(handlerJSON(t, notFiredOut), &notFired); err != nil {
		t.Fatalf("unmarshal not-fired result: %v (%s)", err, notFiredOut)
	}
	if notFired.Fired {
		t.Fatal("not-fired result must project fired=false")
	}
}

func TestMarshalWatchResultTerminalCatchupProjection(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		fired  bool
		status string
		reason string
		parts  int
	}{
		{"fired", true, "completed", "", 5},
		{"no-match", false, "completed", "", 5},
		{"failed", false, "failed", "exit_nonzero", 6},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := Result{
				Target:          "job_A",
				Fired:           tt.fired,
				TerminalCatchup: true,
				Status:          tt.status,
				Reason:          tt.reason,
			}
			result, err := MarshalResult(input, 4096)
			if err != nil {
				t.Fatal(err)
			}
			var out struct {
				Watching        bool   `json:"watching"`
				Fired           *bool  `json:"fired"` // A miss must explicitly report false.
				TerminalCatchup bool   `json:"terminal_catchup"`
				Status          string `json:"status"`
				Reason          string `json:"reason"`
				TranscriptRef   string `json:"transcript_ref"`
			}
			wire := handlerJSON(t, result)
			if err := json.Unmarshal(wire, &out); err != nil {
				t.Fatal(err)
			}
			if out.Watching || !out.TerminalCatchup || out.Fired == nil || *out.Fired != tt.fired {
				t.Fatalf("want terminal catch-up with fired=%t, got %s", tt.fired, wire)
			}
			if out.Status != tt.status || out.Reason != tt.reason || out.TranscriptRef != "job:job_A" {
				t.Fatalf("terminal outcome = %s", wire)
			}
			parts := strings.Split(result.(tooldefs.StateResult).Output, " · ")
			if len(parts) != tt.parts || parts[1] == "" || parts[2] == "" || parts[3] != tt.status || !strings.Contains(parts[len(parts)-1], out.TranscriptRef) {
				t.Fatalf("catch-up footer = %q", parts)
			}
			if tt.reason != "" && parts[4] != tt.reason {
				t.Fatalf("catch-up reason = %q, want %q", parts[4], tt.reason)
			}
			if tt.fired {
				input.Fired = false
				miss, err := MarshalResult(input, 4096)
				if err != nil {
					t.Fatal(err)
				}
				other := strings.Split(miss.(tooldefs.StateResult).Output, " · ")
				if len(other) != len(parts) || !slices.Equal(other[:2], parts[:2]) || !slices.Equal(other[3:], parts[3:]) {
					t.Fatalf("catch-up changed outside the disposition slot: %q vs %q", parts, other)
				}
				if other[2] == parts[2] {
					t.Fatalf("match and miss share a disposition: %q", parts)
				}
			}
		})
	}
}

func TestCovFormatJobWatchList(t *testing.T) {
	t.Parallel()
	// Empty watches.
	if got := formatJobWatchList(ListResult{}); got == "" || strings.ContainsAny(got, "\n\t") || strings.Contains(got, "  ") {
		t.Fatalf("empty = %q", got)
	}

	// Active watches.
	out := ListResult{
		Watches: []InspectResult{
			{WatchID: "w1", Watching: true, Source: "self"},
			{WatchID: "w2", Watching: false, Source: "self", Condition: "output_match"},
		},
		RecentWatches: []InspectResult{
			{WatchID: "w3", EndReason: "cleared", Source: "self", Condition: "progress"},
		},
	}
	rows := strings.Split(formatJobWatchList(out), "\n")
	if len(rows) != 3 {
		t.Fatalf("list rows: %q", rows)
	}
	active := strings.Split(rows[0], "  ")
	pending := strings.Split(rows[1], "  ")
	if len(active) != 3 || active[0] != "w1" || active[1] == "" || active[2] != "self" {
		t.Fatalf("active row: %q", active)
	}
	if len(pending) != 4 || pending[0] != "w2" || pending[1] == "" || pending[1] == active[1] || pending[2] != "self" || pending[3] != "output_match" {
		t.Fatalf("pending row: %q", pending)
	}
	if rows[2] != "w3  cleared  self  progress" {
		t.Fatalf("recent row: %q", rows[2])
	}
}

func TestCovFormatJobWatchEventFilter(t *testing.T) {
	t.Parallel()
	// Nil filter.
	if got := formatJobWatchEventFilter(nil); got != "" {
		t.Fatalf("nil = %q", got)
	}

	// Empty filter.
	if got := formatJobWatchEventFilter(&ToolEventFilter{}); got != "" {
		t.Fatalf("empty = %q", got)
	}

	// ToolName only.
	got := formatJobWatchEventFilter(&ToolEventFilter{ToolName: "exec"})
	if !strings.HasSuffix(got, " tool_name=exec") {
		t.Fatalf("tool_name = %q", got)
	}

	// Status only.
	got = formatJobWatchEventFilter(&ToolEventFilter{Status: "ok"})
	if !strings.Contains(got, "status=ok") {
		t.Fatalf("status = %q", got)
	}

	// Both.
	got = formatJobWatchEventFilter(&ToolEventFilter{ToolName: "exec", Status: "ok"})
	if !strings.Contains(got, "tool_name=exec") || !strings.Contains(got, "status=ok") {
		t.Fatalf("both = %q", got)
	}
}

// TestFormatJobWatchInspect covers all branches of formatJobWatchInspect.
func TestFormatJobWatchInspect(t *testing.T) {
	t.Parallel()
	active := InspectResult{WatchID: "w1", Watching: true, Source: "self"}
	watching := formatJobWatchInspect(active)
	fields := strings.Split(watching, "  ")
	if len(fields) != 2 || fields[0] != active.WatchID || !strings.HasSuffix(fields[1], " "+active.Source) {
		t.Fatalf("watching: %q", watching)
	}
	active.Condition = "output_match: ready"
	if got := formatJobWatchInspect(active); got != watching+"  "+active.Condition {
		t.Fatalf("watching+condition: %q", got)
	}
	ended := InspectResult{WatchID: "w1", EndReason: "cleared", Source: "self"}
	if got := formatJobWatchInspect(ended); got != "w1  cleared  self" {
		t.Fatalf("end reason: %q", got)
	}
	waiting := InspectResult{WatchID: "w1", Source: "parent"}
	pending := formatJobWatchInspect(waiting)
	parts := strings.Split(pending, "  ")
	if len(parts) != 3 || parts[0] != waiting.WatchID || parts[1] == "" || parts[2] != waiting.Source || parts[1] == strings.TrimSuffix(fields[1], " "+active.Source) {
		t.Fatalf("pending: %q", pending)
	}
	waiting.Condition = "events: communicate"
	if got := formatJobWatchInspect(waiting); got != pending+"  "+waiting.Condition {
		t.Fatalf("pending+condition: %q", got)
	}
	missing := strings.Split(formatJobWatchInspect(InspectResult{WatchID: "w1"}), "  ")
	if len(missing) != 2 || missing[0] != "w1" || missing[1] == "" || missing[1] == parts[1] || missing[1] == fields[1] {
		t.Fatalf("not found: %q", missing)
	}
}

func TestCovWatchEventFilterSummary(t *testing.T) {
	t.Parallel()
	// Nil → "".
	if got := EventFilterSummary(nil); got != "" {
		t.Fatalf("nil = %q", got)
	}

	// Empty → "".
	if got := EventFilterSummary(&EventFilter{}); got != "" {
		t.Fatalf("empty = %q", got)
	}

	// ToolName only.
	got := EventFilterSummary(&EventFilter{ToolName: "exec"})
	if got != "tool_name=exec" {
		t.Fatalf("tool_name = %q", got)
	}

	// Status only.
	got = EventFilterSummary(&EventFilter{Status: "ok"})
	if got != "status=ok" {
		t.Fatalf("status = %q", got)
	}

	// Both.
	got = EventFilterSummary(&EventFilter{ToolName: "exec", Status: "ok"})
	if !strings.Contains(got, "tool_name=exec") || !strings.Contains(got, "status=ok") {
		t.Fatalf("both = %q", got)
	}
}

func TestCovWatchConditionSummary(t *testing.T) {
	t.Parallel()
	// Empty → "".
	if got := ConditionSummary(&Condition{}); got != "" {
		t.Fatalf("empty = %q", got)
	}

	// OutputMatch only.
	cfg := &Condition{OutputMatch: "READY"}
	if got := ConditionSummary(cfg); !strings.Contains(got, "output_match: READY") {
		t.Fatalf("output_match = %q", got)
	}

	// Progress only.
	cfg = &Condition{ProgressIntervalMS: 5000}
	if got := ConditionSummary(cfg); !strings.Contains(got, "progress_interval_ms: 5000") {
		t.Fatalf("progress = %q", got)
	}

	// Wildcard events.
	cfg = &Condition{WildcardEvents: true}
	if got := ConditionSummary(cfg); !strings.Contains(got, "events: [*]") {
		t.Fatalf("wildcard = %q", got)
	}

	// Named events.
	cfg = &Condition{Events: []string{"assistant.tool"}}
	if got := ConditionSummary(cfg); !strings.Contains(got, "events: [assistant.tool]") {
		t.Fatalf("named events = %q", got)
	}

	// Named events with every.
	cfg = &Condition{Events: []string{"assistant.tool"}, TriggerEvery: 3}
	got := ConditionSummary(cfg)
	if !strings.Contains(got, "every 3") {
		t.Fatalf("every = %q", got)
	}

	// Named events with filter.
	cfg = &Condition{Events: []string{"assistant.tool"}, EventFilter: &EventFilter{ToolName: "exec"}}
	got = ConditionSummary(cfg)
	if !strings.Contains(got, "tool_name=exec") {
		t.Fatalf("filter = %q", got)
	}

	// Multiple conditions.
	cfg = &Condition{OutputMatch: "READY", ProgressIntervalMS: 5000}
	got = ConditionSummary(cfg)
	if !strings.Contains(got, "output_match: READY") || !strings.Contains(got, "progress_interval_ms: 5000") {
		t.Fatalf("multi = %q", got)
	}
}

func TestFormatJobWatch_TimerCreateTextShowsIntervalAndNote(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		result     Result
		wantAfter  int
		wantRepeat int
		interval   string
	}{
		{"repeat-note", Result{Source: "self", TimerSeconds: 300, Note: "PR #123"}, 0, 300, "300s"},
		{"repeat", Result{Source: "self", TimerSeconds: 600}, 0, 600, "600s"},
		{"one-shot", Result{Source: "self", TimerSeconds: 600, OneShot: true}, 600, 0, "600s"},
		{"progress", Result{Source: "job_1", ProgressIntervalMS: 300000}, 0, 0, "300000ms"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt.result.WatchID = "w1"
			tt.result.Watching = true
			result, err := MarshalResult(tt.result, 4096)
			if err != nil {
				t.Fatal(err)
			}
			var out struct {
				AfterSeconds       int    `json:"after_seconds"`
				RepeatSeconds      int    `json:"repeat_seconds"`
				ProgressIntervalMS int    `json:"progress_interval_ms"`
				Note               string `json:"note"`
			}
			if err := json.Unmarshal(handlerJSON(t, result), &out); err != nil {
				t.Fatal(err)
			}
			if out.AfterSeconds != tt.wantAfter || out.RepeatSeconds != tt.wantRepeat || out.ProgressIntervalMS != tt.result.ProgressIntervalMS {
				t.Fatalf("timer projection = %+v, want after=%d repeat=%d progress=%d", out, tt.wantAfter, tt.wantRepeat, tt.result.ProgressIntervalMS)
			}
			output := result.(tooldefs.StateResult).Output
			if !strings.Contains(output, tt.interval) || (tt.result.TimerSeconds > 0 && strings.Contains(output, "ms")) {
				t.Fatalf("timer footer = %q", output)
			}
			if out.Note != tt.result.Note || (out.Note != "" && !strings.Contains(output, out.Note)) {
				t.Fatalf("note = %q, footer = %q", out.Note, output)
			}
			if tt.result.OneShot {
				tt.result.OneShot = false
				repeat, err := MarshalResult(tt.result, 4096)
				if err != nil {
					t.Fatal(err)
				}
				if repeat.(tooldefs.StateResult).Output == output {
					t.Fatalf("one-shot and repeating timers share a footer: %q", output)
				}
			}
		})
	}
}

func TestWatchConditionSummary_Timers(t *testing.T) {
	t.Parallel()
	repeat := ConditionSummary(&Condition{Timer: true, TimerSeconds: 300, ProgressIntervalMS: 300000, Note: "PR #123 <x>"})
	if repeat != "repeat_seconds: 300; note: PR #123 <x>" {
		t.Fatalf("repeat summary = %q", repeat)
	}
	one := ConditionSummary(&Condition{Timer: true, OneShot: true, TimerSeconds: 600, ProgressIntervalMS: 600000})
	if one != "after_seconds: 600" {
		t.Fatalf("one-shot summary = %q", one)
	}
	if got := ConditionSummary(&Condition{ProgressIntervalMS: 1000}); got != "progress_interval_ms: 1000" {
		t.Fatalf("job progress summary changed: %q", got)
	}
	// The note is bounded where it is stored (messageMaxChars), not at the
	// tighter output_match bound, so job_list agrees with FormatResult and with
	// the tool description's verbatim claim.
	long := strings.Repeat("n", messageMaxChars-8)
	if got := ConditionSummary(&Condition{Timer: true, TimerSeconds: 300, Note: long}); got != "repeat_seconds: 300; note: "+long {
		t.Fatalf("a %d-char note was truncated in the summary: len=%d", len(long), len(got))
	}
}

// TestCovWatchInspectFound covers InspectFound.
func TestCovWatchInspectFound(t *testing.T) {
	t.Parallel()
	// Empty result — not found.
	if InspectFound(InspectResult{}) {
		t.Fatal("empty result should not be found")
	}

	// Watching=true — found.
	if !InspectFound(InspectResult{Watching: true}) {
		t.Fatal("watching=true should be found")
	}

	// Source non-empty — found.
	if !InspectFound(InspectResult{Source: "job_1"}) {
		t.Fatal("source non-empty should be found")
	}

	// EndReason non-empty — found.
	if !InspectFound(InspectResult{EndReason: "cleared"}) {
		t.Fatal("end_reason non-empty should be found")
	}
}
