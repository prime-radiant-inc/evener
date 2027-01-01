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
	"primeradiant.com/evener/llm"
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

func resultTestCall(id, name, args string) llm.ToolCallData {
	return llm.ToolCallData{ID: id, Name: name, Type: "function", Arguments: json.RawMessage(args)}
}

func TestBuildResultEntryConstructsHistoryRecords(t *testing.T) {
	t.Parallel()

	t.Run("api-log reads tombstone private evidence", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name         string
			call         llm.ToolCallData
			originalArgs string
			artifactRef  string
			wantExcluded bool
		}{
			{name: "trimmed source in original args", call: resultTestCall("c-1", "read_transcript", `{}`), originalArgs: `{"source":" api_log "}`, artifactRef: "artifact:private", wantExcluded: true},
			{name: "attempt id in call args", call: resultTestCall("c-2", "read_session_transcript", `{"attempt_id":" att-1 "}`), wantExcluded: true},
			{name: "malformed original args", call: resultTestCall("c-3", "read_transcript", `{}`), originalArgs: `{"source":`},
			{name: "other tool ignores api-log args", call: resultTestCall("c-4", "shell", `{"source":"api_log","attempt_id":"att-1"}`), originalArgs: `{"source":"api_log"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				res := tool.ExecResult{FullOutput: "tool result"}
				entry, retain, record := BuildResultEntry(tc.call, tc.call.Name, json.RawMessage(tc.originalArgs), res, tc.artifactRef)
				if !record || retain != "" || entry.CallID != tc.call.ID || entry.Tool != tc.call.Name || entry.IsError || entry.Excluded != tc.wantExcluded || entry.Bytes != len(res.FullOutput) {
					t.Fatalf("entry = %+v retainLen=%d record=%v, want excluded=%v", entry, len(retain), record, tc.wantExcluded)
				}
				if tc.wantExcluded {
					if entry.Output != "" || entry.Ref != "" {
						t.Fatalf("excluded entry retained output or handle: %+v", entry)
					}
				} else if entry.Output != res.FullOutput || entry.Ref != "" {
					t.Fatalf("visible entry = %+v, want inline output and no handle", entry)
				}
			})
		}
	})

	t.Run("raw output and handles keep retained sizes and references", func(t *testing.T) {
		t.Parallel()
		nonUTF8 := string([]byte{0xff, 0xfe, 'P', 'N', 'G'})
		for _, tc := range []struct {
			name        string
			call        llm.ToolCallData
			res         tool.ExecResult
			artifactRef string
			wantOutput  string
			wantBytes   int
			wantRef     string
		}{
			{
				name:       "structured non-UTF8 shell bytes",
				call:       resultTestCall("c-raw", "shell", `{}`),
				res:        tool.ExecResult{FullOutput: "footer output [exit 0]", StructuredValue: map[string]any{"output": nonUTF8}},
				wantOutput: nonUTF8,
				wantBytes:  len(nonUTF8),
			},
			{
				name:        "job ref beats artifact handle",
				call:        resultTestCall("c-job", "shell", `{}`),
				res:         tool.ExecResult{FullOutput: "dig", ToolState: json.RawMessage(`{"job_id":"job_1","total_bytes":100}`)},
				artifactRef: "artifact:preview",
				wantBytes:   100,
				wantRef:     "job:job_1",
			},
			{
				name:      "job lifetime bytes keep full output length",
				call:      resultTestCall("c-job-small", "shell", `{}`),
				res:       tool.ExecResult{FullOutput: "123456", ToolState: json.RawMessage(`{"job_id":"job_1","total_bytes":2}`)},
				wantBytes: 6,
				wantRef:   "job:job_1",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				entry, retain, record := BuildResultEntry(tc.call, tc.call.Name, nil, tc.res, tc.artifactRef)
				if !record || retain != "" || entry.Output != tc.wantOutput || entry.Bytes != tc.wantBytes || entry.Ref != tc.wantRef {
					t.Fatalf("entry ref=%q bytes=%d output=%q, want ref=%q bytes=%d output=%q (retainLen=%d record=%v)",
						entry.Ref, entry.Bytes, entry.Output, tc.wantRef, tc.wantBytes, tc.wantOutput, len(retain), record)
				}
			})
		}
	})

	t.Run("inline cap and oversized retention handoff", func(t *testing.T) {
		t.Parallel()
		atCap := strings.Repeat("x", ResultEntryInlineCap)
		oversized := atCap + "x"
		const attachedRef = "artifact:0123456789abcdef0123456789abcdef"
		for _, tc := range []struct {
			name        string
			call        llm.ToolCallData
			res         tool.ExecResult
			artifactRef string
			wantRecord  bool
			wantRetain  string
			wantOutput  string
			wantBytes   int
			wantRef     string
			wantIsError bool
		}{
			{name: "exactly at cap stays inline", call: resultTestCall("c-cap", "shell", `{}`), res: tool.ExecResult{FullOutput: atCap}, wantRecord: true, wantOutput: atCap, wantBytes: len(atCap)},
			{name: "small error stays inline", call: resultTestCall("c-err", "shell", `{}`), res: tool.ExecResult{FullOutput: "boom", IsError: true}, wantRecord: true, wantOutput: "boom", wantBytes: len("boom"), wantIsError: true},
			{name: "oversized successful output handed off", call: resultTestCall("c-big", "shell", `{}`), res: tool.ExecResult{FullOutput: oversized}, wantRecord: true, wantRetain: oversized, wantBytes: len(oversized)},
			{name: "oversized raw shell output handed off", call: resultTestCall("c-big-shell", "shell", `{}`), res: tool.ExecResult{FullOutput: oversized + "\n[exit 0]\n", StructuredValue: map[string]any{"output": oversized}}, wantRecord: true, wantRetain: oversized, wantBytes: len(oversized)},
			{name: "oversized error dropped", call: resultTestCall("c-big-err", "shell", `{}`), res: tool.ExecResult{FullOutput: oversized, IsError: true}, wantRecord: false},
			{name: "existing artifact handle skips retention", call: resultTestCall("c-big-handle", "shell", `{}`), res: tool.ExecResult{FullOutput: oversized}, artifactRef: "artifact:existing", wantRecord: true, wantBytes: len(oversized), wantRef: "artifact:existing"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				entry, retain, record := BuildResultEntry(tc.call, tc.call.Name, nil, tc.res, tc.artifactRef)
				if record != tc.wantRecord || retain != tc.wantRetain {
					t.Fatalf("record=%v retainLen=%d, want record=%v retainLen=%d", record, len(retain), tc.wantRecord, len(tc.wantRetain))
				}
				if !record {
					if entry != (ResultEntry{}) {
						t.Fatalf("dropped entry = %+v, want zero value", entry)
					}
					return
				}
				if tc.wantRetain != "" {
					entry.SetArtifactRef(attachedRef)
					tc.wantRef = attachedRef
				}
				if entry.Ref != tc.wantRef || entry.Output != tc.wantOutput || entry.Bytes != tc.wantBytes || entry.IsError != tc.wantIsError {
					t.Fatalf("ref=%q outputLen=%d bytes=%d isError=%v, want ref=%q outputLen=%d bytes=%d isError=%v",
						entry.Ref, len(entry.Output), entry.Bytes, entry.IsError, tc.wantRef, len(tc.wantOutput), tc.wantBytes, tc.wantIsError)
				}
			})
		}
	})
}

func TestResultEntryListAndLastValues(t *testing.T) {
	t.Parallel()
	binary := string([]byte{0xff, 0xfe})
	for _, tc := range []struct {
		name    string
		entry   ResultEntry
		project func(ResultEntry) map[string]any
		want    map[string]any
	}{
		{
			name:    "list inline error omits handle",
			entry:   ResultEntry{CallID: "c-1", Tool: "shell", Bytes: 5, IsError: true, Output: "boom"},
			project: ResultEntry.ListValue,
			want:    map[string]any{"ref": "call:c-1", "tool": "shell", "bytes": 5, "isError": true},
		},
		{
			name:    "list handle",
			entry:   ResultEntry{CallID: "c-2", Tool: "read_file", Bytes: 9, Ref: "artifact:abc"},
			project: ResultEntry.ListValue,
			want:    map[string]any{"ref": "call:c-2", "tool": "read_file", "bytes": 9, "isError": false, "handle": "artifact:abc"},
		},
		{
			name:    "last inline binary base64",
			entry:   ResultEntry{CallID: "c-4", Tool: "shell", Bytes: len(binary), Output: binary},
			project: ResultEntry.LastValue,
			want:    map[string]any{"ref": "call:c-4", "tool": "shell", "callId": "c-4", "bytes": len(binary), "truncated": false, "data": base64.StdEncoding.EncodeToString([]byte(binary)), "encoding": "base64"},
		},
		{
			name:    "last handle omits data",
			entry:   ResultEntry{CallID: "c-6", Tool: "shell", Bytes: 300000, Ref: "job:j"},
			project: ResultEntry.LastValue,
			want:    map[string]any{"ref": "call:c-6", "tool": "shell", "callId": "c-6", "bytes": 300000, "truncated": false, "handle": "job:j"},
		},
	} {
		if got := tc.project(tc.entry); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%s = %#v, want %#v", tc.name, got, tc.want)
		}
	}
}
