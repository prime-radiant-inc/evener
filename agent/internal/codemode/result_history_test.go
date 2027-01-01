package codemode

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
)

func TestResultHistoryInterleavesSuccessfulFailedAndPrivateLogCalls(t *testing.T) {
	t.Parallel()
	var h ResultHistory
	h.Record(ResultEntry{CallID: "c-shell", Tool: "shell", Output: "shell stdout", Bytes: 12})
	h.Record(ResultEntry{CallID: "c-bad", Tool: "shell", IsError: true, Output: "boom", Bytes: 4})
	h.Record(ResultEntry{
		CallID:   "c-private",
		Tool:     "read_transcript",
		Excluded: true,
		Ref:      "artifact:private",
		Output:   "api log envelope",
		Bytes:    16,
	})
	h.Record(ResultEntry{CallID: "c-read", Tool: "read_file", Output: "file line", Bytes: 9})
	h.Record(ResultEntry{CallID: "c-code", Tool: "run_code", Output: "cell output", Bytes: 11})
	h.Record(ResultEntry{CallID: "c-final", Tool: "communicate", Output: "final answer", Bytes: 12})

	private, ok := h.ByCall("c-private")
	if !ok || !private.Excluded {
		t.Fatalf("ByCall(c-private) = %+v, %v; want an excluded tombstone", private, ok)
	}
	if private.Output != "" || private.Ref != "" {
		t.Fatalf("excluded entry retained payload or handle: %+v", private)
	}
	for _, id := range []string{"c-shell", "c-bad", "c-read", "c-code", "c-final"} {
		if _, ok := h.ByCall(id); !ok {
			t.Fatalf("ByCall(%s) not found", id)
		}
	}
	if _, ok := h.ByCall("c-private-extra"); ok {
		t.Fatal("ByCall matched an ID that was never recorded")
	}

	last, ok := h.Last("", "communicate")
	if !ok || last.CallID != "c-read" {
		t.Fatalf("Last(\"\", communicate) = %+v, %v; want c-read", last, ok)
	}
	lastShell, ok := h.Last("shell", "communicate")
	if !ok || lastShell.CallID != "c-shell" {
		t.Fatalf("Last(shell) = %+v, %v; want the successful c-shell call", lastShell, ok)
	}
	if _, ok := h.Last("read_transcript", "communicate"); ok {
		t.Fatal("Last returned the excluded read_transcript tombstone")
	}
	if _, ok := h.Last("missing", "communicate"); ok {
		t.Fatal("Last matched a tool that was never recorded")
	}

	entries, visible := h.List(0)
	if visible != 5 {
		t.Fatalf("List visible = %d, want 5 entries excluding the private tombstone", visible)
	}
	got := make([]string, 0, len(entries))
	for _, entry := range entries {
		got = append(got, entry.CallID)
	}
	want := []string{"c-final", "c-code", "c-read", "c-bad", "c-shell"}
	if !slices.Equal(got, want) {
		t.Fatalf("List order = %v, want newest-first %v", got, want)
	}
}

func TestResultHistoryByCallMatchesExactIDs(t *testing.T) {
	t.Parallel()
	var h ResultHistory
	h.Record(ResultEntry{CallID: "c-1", Tool: "shell", Output: "first", Bytes: 5})
	h.Record(ResultEntry{CallID: "c-10", Tool: "shell", Output: "tenth", Bytes: 5})
	h.Record(ResultEntry{CallID: "c-1", Tool: "shell", Output: "newest", Bytes: 6})

	if entry, ok := h.ByCall("c-1"); !ok || entry.Output != "newest" {
		t.Fatalf("ByCall(c-1) = %+v, %v; want the newest entry with that exact ID", entry, ok)
	}
	if entry, ok := h.ByCall("c-10"); !ok || entry.Output != "tenth" {
		t.Fatalf("ByCall(c-10) = %+v, %v; want c-10", entry, ok)
	}
	for _, id := range []string{"c", "c-", "1", " c-1 ", ""} {
		if _, ok := h.ByCall(id); ok {
			t.Fatalf("ByCall(%q) matched a non-exact ID", id)
		}
	}
}

func TestResultHistoryListNewestFirstHonorsLimit(t *testing.T) {
	t.Parallel()
	var h ResultHistory
	for i := range 25 {
		id := fmt.Sprintf("c-%02d", i)
		h.Record(ResultEntry{CallID: id, Tool: "shell", Output: "out " + id, Bytes: len("out " + id)})
	}
	h.Record(ResultEntry{CallID: "c-private", Tool: "read_transcript", Excluded: true, Output: "secret"})

	defaulted, visible := h.List(0)
	if visible != 25 || len(defaulted) != 20 {
		t.Fatalf("List(0) returned %d entries with visible=%d, want 20 of 25", len(defaulted), visible)
	}
	if defaulted[0].CallID != "c-24" || defaulted[len(defaulted)-1].CallID != "c-05" {
		t.Fatalf("List(0) endpoints = %q..%q, want newest c-24 through c-05", defaulted[0].CallID, defaulted[len(defaulted)-1].CallID)
	}

	limited, visible := h.List(1)
	if visible != 25 || len(limited) != 1 || limited[0].CallID != "c-24" {
		t.Fatalf("List(1) = %d entries visible=%d first=%+v, want the newest entry only", len(limited), visible, limited)
	}

	all, visible := h.List(100)
	if visible != 25 || len(all) != 25 {
		t.Fatalf("List(100) returned %d entries with visible=%d, want all 25 visible", len(all), visible)
	}
	if all[0].CallID != "c-24" || all[len(all)-1].CallID != "c-00" {
		t.Fatalf("List(100) endpoints = %q..%q, want newest c-24 through c-00", all[0].CallID, all[len(all)-1].CallID)
	}
	for _, entry := range all {
		if entry.CallID == "c-private" {
			t.Fatal("List returned an excluded entry")
		}
	}
}

func TestResultHistoryEvictsOldestBeyondEntryCapAndInlineBudget(t *testing.T) {
	t.Parallel()

	t.Run("entry cap evicts the oldest calls", func(t *testing.T) {
		t.Parallel()
		var h ResultHistory
		for i := range 70 {
			h.Record(ResultEntry{CallID: fmt.Sprintf("c-%02d", i), Tool: "shell", Output: "out"})
		}
		entries, visible := h.List(100)
		if visible != ResultHistoryEntryCap || len(entries) != ResultHistoryEntryCap {
			t.Fatalf("List(100) returned %d entries with visible=%d, want %d", len(entries), visible, ResultHistoryEntryCap)
		}
		if entries[0].CallID != "c-69" {
			t.Fatalf("newest entry = %q, want c-69", entries[0].CallID)
		}
		if _, ok := h.ByCall("c-05"); ok {
			t.Fatal("oldest evicted call is still resolvable")
		}
		if _, ok := h.ByCall("c-06"); !ok {
			t.Fatal("oldest surviving call is not resolvable")
		}
	})

	t.Run("inline budget drops the oldest calls first", func(t *testing.T) {
		t.Parallel()
		var h ResultHistory
		chunk := strings.Repeat("z", 200_000)
		const noted = 50
		for i := range noted {
			id := fmt.Sprintf("c-%02d", i)
			h.Record(ResultEntry{CallID: id, Tool: "shell", Output: chunk, Bytes: len(chunk)})
		}
		entries, visible := h.List(ResultHistoryEntryCap)
		held := 0
		for _, entry := range entries {
			held += len(entry.Output)
		}
		if held > ResultHistoryInlineBytes || held+len(chunk) <= ResultHistoryInlineBytes {
			t.Fatalf("%d entries hold %d bytes, want as many as the %d-byte budget allows", len(entries), held, ResultHistoryInlineBytes)
		}
		if visible != len(entries) {
			t.Fatalf("List visible = %d, want %d retained entries", visible, len(entries))
		}
		if entries[0].CallID != "c-49" {
			t.Fatalf("newest entry = %q, want c-49", entries[0].CallID)
		}
		if _, ok := h.ByCall("c-08"); ok {
			t.Fatal("oldest call beyond the inline budget is still resolvable")
		}
		if _, ok := h.ByCall("c-09"); !ok {
			t.Fatal("oldest call within the inline budget is not resolvable")
		}
	})
}

func TestResultHistoryClearDropsEntriesAndResetsInlineBudget(t *testing.T) {
	t.Parallel()
	var h ResultHistory
	chunk := strings.Repeat("z", 200_000)
	for i := range 50 {
		h.Record(ResultEntry{CallID: fmt.Sprintf("c-%02d", i), Tool: "shell", Output: chunk, Bytes: len(chunk)})
	}
	h.Clear()
	if entries, visible := h.List(ResultHistoryEntryCap); len(entries) != 0 || visible != 0 {
		t.Fatalf("after Clear List returned %d entries visible=%d, want 0/0", len(entries), visible)
	}
	for i := range 50 {
		h.Record(ResultEntry{CallID: fmt.Sprintf("d-%02d", i), Tool: "shell", Output: chunk, Bytes: len(chunk)})
	}
	entries, _ := h.List(ResultHistoryEntryCap)
	held := 0
	for _, entry := range entries {
		held += len(entry.Output)
	}
	if held > ResultHistoryInlineBytes || held+len(chunk) <= ResultHistoryInlineBytes {
		t.Fatalf("after Clear %d entries hold %d bytes, want the full %d-byte budget again", len(entries), held, ResultHistoryInlineBytes)
	}
}

func TestBuildResultEntryConstructsHistoryRecords(t *testing.T) {
	t.Parallel()

	t.Run("api-log reads tombstone either raw argument copy", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name         string
			toolName     string
			originalArgs json.RawMessage
			callArgs     json.RawMessage
			artifactRef  string
			wantExcluded bool
		}{
			{name: "trimmed api_log source in original args", toolName: "read_transcript", originalArgs: json.RawMessage(`{"source":" api_log "}`), wantExcluded: true},
			{name: "attempt id in call args", toolName: "read_session_transcript", callArgs: json.RawMessage(`{"attempt_id":" att-1 "}`), wantExcluded: true},
			{name: "excluded call keeps no handle", toolName: "read_transcript", originalArgs: json.RawMessage(`{"source":"api_log"}`), artifactRef: "artifact:private", wantExcluded: true},
			{name: "non-api source", toolName: "read_transcript", originalArgs: json.RawMessage(`{"source":"session"}`)},
			{name: "other tool ignores api-log args", toolName: "shell", originalArgs: json.RawMessage(`{"source":"api_log"}`), callArgs: json.RawMessage(`{"attempt_id":"att-1"}`)},
			{name: "malformed args", toolName: "read_transcript", originalArgs: json.RawMessage(`{"source":`), callArgs: json.RawMessage(`{}`)},
			{name: "empty args", toolName: "read_transcript"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				res := tool.ExecResult{FullOutput: "private envelope"}
				entry, retain, record := BuildResultEntry("c-1", tc.toolName, tc.originalArgs, tc.callArgs, res, tc.artifactRef)
				if !record {
					t.Fatal("BuildResultEntry dropped the call")
				}
				if retain != "" {
					t.Fatalf("retain = %q, want no artifact retention", retain)
				}
				if entry.CallID != "c-1" || entry.Tool != tc.toolName || entry.IsError || entry.Excluded != tc.wantExcluded {
					t.Fatalf("entry identity = %+v, want tool=%q isError=false excluded=%v", entry, tc.toolName, tc.wantExcluded)
				}
				if entry.Bytes != len(res.FullOutput) {
					t.Fatalf("entry bytes = %d, want %d", entry.Bytes, len(res.FullOutput))
				}
				if tc.wantExcluded {
					if entry.Output != "" || entry.Ref != "" {
						t.Fatalf("excluded entry retained output or handle: %+v", entry)
					}
				} else if entry.Output != res.FullOutput || entry.Ref != "" {
					t.Fatalf("visible entry = %+v, want inline raw output and no handle", entry)
				}
			})
		}
	})

	t.Run("shell family raw output preserves structured and state bytes", func(t *testing.T) {
		t.Parallel()
		nonUTF8 := string([]byte{0xff, 0xfe, 'P', 'N', 'G'})
		for _, tc := range []struct {
			name          string
			toolName      string
			res           tool.ExecResult
			wantOutput    string
			wantOutputLen int
		}{
			{
				name:          "structured non-UTF8 bytes",
				toolName:      "shell",
				res:           tool.ExecResult{FullOutput: "footer output [exit 0]", StructuredValue: map[string]any{"output": nonUTF8}},
				wantOutput:    nonUTF8,
				wantOutputLen: len(nonUTF8),
			},
			{
				name:          "tool state output overrides footer",
				toolName:      "shell",
				res:           tool.ExecResult{FullOutput: "clean\n[exit 0]", ToolState: json.RawMessage(`{"output":"clean\n"}`)},
				wantOutput:    "clean\n",
				wantOutputLen: len("clean\n"),
			},
			{
				name:          "null structure output falls back to state",
				toolName:      "shell",
				res:           tool.ExecResult{FullOutput: "fallback", StructuredValue: map[string]any{"output": nil}, ToolState: json.RawMessage(`{"output":"state"}`)},
				wantOutput:    "state",
				wantOutputLen: len("state"),
			},
			{
				name:          "non-string structure output falls back to state",
				toolName:      "shell",
				res:           tool.ExecResult{FullOutput: "fallback", StructuredValue: map[string]any{"output": 42}, ToolState: json.RawMessage(`{"output":"state"}`)},
				wantOutput:    "state",
				wantOutputLen: len("state"),
			},
			{
				name:          "empty state output overrides footer",
				toolName:      "shell",
				res:           tool.ExecResult{FullOutput: "footer", ToolState: json.RawMessage(`{"output":""}`)},
				wantOutput:    "",
				wantOutputLen: 0,
			},
			{
				name:          "null state output falls back",
				toolName:      "shell",
				res:           tool.ExecResult{FullOutput: "fallback", ToolState: json.RawMessage(`{"output":null}`)},
				wantOutput:    "fallback",
				wantOutputLen: len("fallback"),
			},
			{
				name:          "malformed state falls back",
				toolName:      "shell",
				res:           tool.ExecResult{FullOutput: "fallback", ToolState: json.RawMessage(`{`)},
				wantOutput:    "fallback",
				wantOutputLen: len("fallback"),
			},
			{
				name:          "non-shell tool keeps full output",
				toolName:      "read_file",
				res:           tool.ExecResult{FullOutput: "full body", ToolState: json.RawMessage(`{"output":"state"}`)},
				wantOutput:    "full body",
				wantOutputLen: len("full body"),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				entry, retain, record := BuildResultEntry("c-raw", tc.toolName, nil, nil, tc.res, "")
				if !record || retain != "" {
					t.Fatalf("BuildResultEntry = record:%v retain:%q, want recorded inline", record, retain)
				}
				if entry.Output != tc.wantOutput || entry.Bytes != tc.wantOutputLen || entry.Ref != "" {
					t.Fatalf("entry = %+v, want output %d bytes and no handle", entry, tc.wantOutputLen)
				}
			})
		}
		for _, alias := range []string{"shell", "run_shell_command", "exec_command", "exec"} {
			t.Run(alias+" reads state output", func(t *testing.T) {
				t.Parallel()
				res := tool.ExecResult{FullOutput: "clean\n[exit 0]", ToolState: json.RawMessage(`{"output":"clean\n"}`)}
				entry, retain, record := BuildResultEntry("c-alias", alias, nil, nil, res, "")
				if !record || retain != "" || entry.Output != "clean\n" || entry.Bytes != len("clean\n") {
					t.Fatalf("BuildResultEntry(%q) = %+v retain=%q record=%v, want clean shell output", alias, entry, retain, record)
				}
			})
		}
	})

	t.Run("shell job and artifact handles retain references and sizes", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name        string
			toolName    string
			res         tool.ExecResult
			artifactRef string
			wantRef     string
			wantBytes   int
			wantOutput  string
		}{
			{
				name:        "job ref beats artifact handle",
				toolName:    "shell",
				res:         tool.ExecResult{FullOutput: "dig", ToolState: json.RawMessage(`{"job_id":"job_1","total_bytes":100}`)},
				artifactRef: "artifact:preview",
				wantRef:     "job:job_1",
				wantBytes:   100,
			},
			{
				name:      "job lifetime bytes keep full output length when larger",
				toolName:  "shell",
				res:       tool.ExecResult{FullOutput: "123456", ToolState: json.RawMessage(`{"job_id":"job_1","total_bytes":2}`)},
				wantRef:   "job:job_1",
				wantBytes: 6,
			},
			{
				name:        "empty job id falls through to artifact handle",
				toolName:    "shell",
				res:         tool.ExecResult{FullOutput: "dig", ToolState: json.RawMessage(`{"job_id":"","total_bytes":100}`)},
				artifactRef: "artifact:preview",
				wantRef:     "artifact:preview",
				wantBytes:   3,
			},
			{
				name:       "shell alias does not use job metadata",
				toolName:   "run_shell_command",
				res:        tool.ExecResult{FullOutput: "dig", ToolState: json.RawMessage(`{"job_id":"job_1","total_bytes":100,"output":"raw"}`)},
				wantBytes:  3,
				wantOutput: "raw",
			},
			{
				name:        "artifact handle keeps full output byte count over raw shell output",
				toolName:    "shell",
				res:         tool.ExecResult{FullOutput: "full-footer", ToolState: json.RawMessage(`{"output":"raw"}`)},
				artifactRef: "artifact:preview",
				wantRef:     "artifact:preview",
				wantBytes:   len("full-footer"),
			},
			{
				name:       "malformed state falls through to inline output",
				toolName:   "shell",
				res:        tool.ExecResult{FullOutput: "dig", ToolState: json.RawMessage(`{`)},
				wantBytes:  3,
				wantOutput: "dig",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				entry, retain, record := BuildResultEntry("c-ref", tc.toolName, nil, nil, tc.res, tc.artifactRef)
				if !record || retain != "" {
					t.Fatalf("BuildResultEntry = record:%v retain:%q, want recorded handle or inline", record, retain)
				}
				if entry.Ref != tc.wantRef || entry.Bytes != tc.wantBytes || entry.Output != tc.wantOutput {
					t.Fatalf("entry = %+v, want ref=%q bytes=%d output=%q", entry, tc.wantRef, tc.wantBytes, tc.wantOutput)
				}
			})
		}
	})

	t.Run("inline output retains raw bytes up to the cap", func(t *testing.T) {
		t.Parallel()
		atCap := strings.Repeat("x", ResultEntryInlineCap)
		for _, tc := range []struct {
			name        string
			res         tool.ExecResult
			wantOutput  string
			wantBytes   int
			wantIsError bool
		}{
			{name: "exactly at cap", res: tool.ExecResult{FullOutput: atCap}, wantOutput: atCap, wantBytes: len(atCap)},
			{name: "short output", res: tool.ExecResult{FullOutput: "short"}, wantOutput: "short", wantBytes: len("short")},
			{name: "empty output", res: tool.ExecResult{FullOutput: ""}, wantOutput: "", wantBytes: 0},
			{name: "small error keeps inline output", res: tool.ExecResult{FullOutput: "boom", IsError: true}, wantOutput: "boom", wantBytes: len("boom"), wantIsError: true},
			{
				name:       "raw shell output governs the inline cap",
				res:        tool.ExecResult{FullOutput: atCap + strings.Repeat("f", 64), StructuredValue: map[string]any{"output": atCap}},
				wantOutput: atCap,
				wantBytes:  len(atCap),
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				entry, retain, record := BuildResultEntry("c-inline", "shell", nil, nil, tc.res, "")
				if !record || retain != "" {
					t.Fatalf("BuildResultEntry = record:%v retain:%q, want inline record", record, retain)
				}
				if entry.Output != tc.wantOutput || entry.Bytes != tc.wantBytes || entry.IsError != tc.wantIsError || entry.Ref != "" {
					t.Fatalf("entry = %+v, want output bytes=%d isError=%v", entry, tc.wantBytes, tc.wantIsError)
				}
			})
		}
	})

	t.Run("oversized output returns raw bytes for artifact retention", func(t *testing.T) {
		t.Parallel()
		oversized := strings.Repeat("x", ResultEntryInlineCap+1)
		entry, retain, record := BuildResultEntry("c-big", "shell", nil, nil, tool.ExecResult{FullOutput: oversized}, "")
		if !record || retain != oversized {
			t.Fatalf("BuildResultEntry = record:%v retainLen:%d, want raw output for retention", record, len(retain))
		}
		if entry.CallID != "c-big" || entry.Tool != "shell" || entry.IsError || entry.Ref != "" || entry.Output != "" || entry.Bytes != len(oversized) {
			t.Fatalf("pending entry = %+v, want call identity and retained size %d without inline output", entry, len(oversized))
		}
		const ref = "artifact:0123456789abcdef0123456789abcdef"
		entry.SetArtifactRef(ref)
		if entry.Ref != ref || entry.Bytes != len(oversized) {
			t.Fatalf("entry after SetArtifactRef = %+v, want ref=%q bytes=%d", entry, ref, len(oversized))
		}

		t.Run("raw shell output is what gets retained", func(t *testing.T) {
			t.Parallel()
			res := tool.ExecResult{FullOutput: "footer", StructuredValue: map[string]any{"output": oversized}}
			entry, retain, record := BuildResultEntry("c-big-shell", "shell", nil, nil, res, "")
			if !record || retain != oversized || entry.Bytes != len(oversized) {
				t.Fatalf("BuildResultEntry(shell raw) = record:%v retainLen:%d entry:%+v, want raw output retained", record, len(retain), entry)
			}
		})

		t.Run("oversized error is dropped", func(t *testing.T) {
			t.Parallel()
			entry, retain, record := BuildResultEntry("c-big-err", "shell", nil, nil, tool.ExecResult{FullOutput: oversized, IsError: true}, "")
			if record || retain != "" || entry != (ResultEntry{}) {
				t.Fatalf("BuildResultEntry(oversized error) = entry:%+v retainLen:%d record:%v, want dropped", entry, len(retain), record)
			}
		})

		t.Run("existing artifact handle skips retention", func(t *testing.T) {
			t.Parallel()
			entry, retain, record := BuildResultEntry("c-big-handle", "shell", nil, nil, tool.ExecResult{FullOutput: oversized}, "artifact:existing")
			if !record || retain != "" || entry.Ref != "artifact:existing" || entry.Bytes != len(oversized) || entry.Output != "" {
				t.Fatalf("BuildResultEntry(artifact handle) = %+v retainLen:%d record:%v, want handle without retention", entry, len(retain), record)
			}
		})
	})

	t.Run("recorded oversized entry roundtrips its retained handle", func(t *testing.T) {
		t.Parallel()
		var h ResultHistory
		oversized := strings.Repeat("x", ResultEntryInlineCap+1)
		entry, retain, record := BuildResultEntry("c-round", "shell", nil, nil, tool.ExecResult{FullOutput: oversized}, "")
		if !record || retain != oversized {
			t.Fatalf("BuildResultEntry = record:%v retainLen:%d, want raw output for retention", record, len(retain))
		}
		const ref = "artifact:0123456789abcdef0123456789abcdef"
		entry.SetArtifactRef(ref)
		h.Record(entry)
		entries, visible := h.List(0)
		if visible != 1 || len(entries) != 1 {
			t.Fatalf("List = %d entries visible=%d, want the recorded entry", len(entries), visible)
		}
		wantList := map[string]any{"ref": "call:c-round", "tool": "shell", "bytes": len(oversized), "isError": false, "handle": ref}
		if got := entries[0].ListValue(); !reflect.DeepEqual(got, wantList) {
			t.Fatalf("ListValue = %#v, want %#v", got, wantList)
		}
		last, ok := h.Last("shell", "communicate")
		if !ok {
			t.Fatal("Last(shell) did not find the recorded entry")
		}
		wantLast := map[string]any{"ref": "call:c-round", "tool": "shell", "callId": "c-round", "bytes": len(oversized), "truncated": false, "handle": ref}
		if got := last.LastValue(); !reflect.DeepEqual(got, wantLast) {
			t.Fatalf("LastValue = %#v, want %#v", got, wantLast)
		}
	})
}

func TestResultEntryListAndLastValues(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name  string
		entry ResultEntry
		want  map[string]any
	}{
		{
			name:  "inline entry omits handle",
			entry: ResultEntry{CallID: "c-1", Tool: "shell", Bytes: 5},
			want:  map[string]any{"ref": "call:c-1", "tool": "shell", "bytes": 5, "isError": false},
		},
		{
			name:  "handle and error are exposed",
			entry: ResultEntry{CallID: "c-2", Tool: "read_file", Bytes: 9, IsError: true, Ref: "artifact:abc"},
			want:  map[string]any{"ref": "call:c-2", "tool": "read_file", "bytes": 9, "isError": true, "handle": "artifact:abc"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.entry.ListValue(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("ListValue = %#v, want %#v", got, tc.want)
			}
		})
	}

	binary := string([]byte{0xff, 0xfe})
	for _, tc := range []struct {
		name  string
		entry ResultEntry
		want  map[string]any
	}{
		{
			name:  "inline UTF-8 entry",
			entry: ResultEntry{CallID: "c-3", Tool: "read_file", Bytes: 9, Output: "file line"},
			want:  map[string]any{"ref": "call:c-3", "tool": "read_file", "callId": "c-3", "bytes": 9, "truncated": false, "data": "file line"},
		},
		{
			name:  "inline binary entry is base64 encoded",
			entry: ResultEntry{CallID: "c-4", Tool: "shell", Bytes: len(binary), Output: binary},
			want:  map[string]any{"ref": "call:c-4", "tool": "shell", "callId": "c-4", "bytes": len(binary), "truncated": false, "data": base64.StdEncoding.EncodeToString([]byte(binary)), "encoding": "base64"},
		},
		{
			name:  "empty inline entry",
			entry: ResultEntry{CallID: "c-5", Tool: "shell", Bytes: 0},
			want:  map[string]any{"ref": "call:c-5", "tool": "shell", "callId": "c-5", "bytes": 0, "truncated": false, "data": ""},
		},
		{
			name:  "handle entry omits inline data",
			entry: ResultEntry{CallID: "c-6", Tool: "shell", Bytes: 300000, Ref: "job:j", Output: "ignored"},
			want:  map[string]any{"ref": "call:c-6", "tool": "shell", "callId": "c-6", "bytes": 300000, "truncated": false, "handle": "job:j"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.entry.LastValue(); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("LastValue = %#v, want %#v", got, tc.want)
			}
		})
	}
}
