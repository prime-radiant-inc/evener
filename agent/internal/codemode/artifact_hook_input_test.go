package codemode

import (
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
)

func TestBridgeArtifactRequestApplyHookUpdatedInput(t *testing.T) {
	t.Parallel()

	t.Run("updatedInput transcript_ref rejects list and alias targets while preserving concrete handle rewrites", func(t *testing.T) {
		t.Parallel()
		listReq := BridgeArtifactRequest{Op: "list"}
		if err := listReq.ApplyHookUpdatedInput(nil, "", json.RawMessage(`{"transcript_ref":"artifact:0123456789abcdef0123456789abcdef"}`)); err == nil {
			t.Fatal("ApplyHookUpdatedInput(list, transcript_ref) = nil, want error")
		}
		for _, badRef := range []string{"last", "last:other", "call:c1", "bogus"} {
			req := BridgeArtifactRequest{Op: "read", Ref: "artifact:0123456789abcdef0123456789abcdef"}
			err := req.ApplyHookUpdatedInput(nil, req.Ref, json.RawMessage(fmt.Sprintf(`{"transcript_ref":%q}`, badRef)))
			if err == nil {
				t.Fatalf("ApplyHookUpdatedInput(read, %q) = nil, want error", badRef)
			}
		}
		// Inline selector with offset_bytes-only hook keeps call:<id> untouched.
		inlineReq := BridgeArtifactRequest{Op: "read", Ref: "last:shell"}
		inlineBacking := ""
		if err := inlineReq.ApplyHookUpdatedInput(&inlineBacking, "call:c-inline", json.RawMessage(`{"transcript_ref":"call:c-inline","offset_bytes":4}`)); err != nil {
			t.Fatalf("ApplyHookUpdatedInput(inline offset_bytes): %v", err)
		}
		if inlineBacking != "" || !inlineReq.OffsetSet || inlineReq.OffsetBytes != 4 {
			t.Fatalf("inline rewrite state = backing=%q offsetSet=%v offsetBytes=%d, want empty/true/4", inlineBacking, inlineReq.OffsetSet, inlineReq.OffsetBytes)
		}
		// Backed last allows concrete transcript_ref rewrite.
		lastReq := BridgeArtifactRequest{Op: "last", Ref: "shell"}
		lastBacking := "job:job_old"
		if err := lastReq.ApplyHookUpdatedInput(&lastBacking, "job:job_old", json.RawMessage(`{"transcript_ref":"artifact:0123456789abcdef0123456789abcdef"}`)); err != nil {
			t.Fatalf("ApplyHookUpdatedInput(last concrete rewrite): %v", err)
		}
		if lastBacking != "artifact:0123456789abcdef0123456789abcdef" {
			t.Fatalf("lastBacking = %q, want rewritten concrete artifact ref", lastBacking)
		}
	})

	t.Run("concrete transcript_ref rewrites request or selector backing and normalizes bare job ids", func(t *testing.T) {
		t.Parallel()
		readReq := BridgeArtifactRequest{Op: "read", Ref: "artifact:0123456789abcdef0123456789abcdef"}
		if err := readReq.ApplyHookUpdatedInput(nil, readReq.Ref, json.RawMessage(`{"transcript_ref":"job_abc"}`)); err != nil {
			t.Fatalf("ApplyHookUpdatedInput(concrete job rewrite): %v", err)
		}
		if readReq.Ref != "job:job_abc" {
			t.Fatalf("readReq.Ref = %q, want normalized job:job_abc", readReq.Ref)
		}

		selectorReq := BridgeArtifactRequest{Op: "read", Ref: "last:shell"}
		backing := ""
		if err := selectorReq.ApplyHookUpdatedInput(&backing, "job:job_old", json.RawMessage(`{"transcript_ref":" artifact:0123456789abcdef0123456789abcdef "}`)); err != nil {
			t.Fatalf("ApplyHookUpdatedInput(selector concrete rewrite): %v", err)
		}
		if backing != "artifact:0123456789abcdef0123456789abcdef" || selectorReq.Ref != "last:shell" {
			t.Fatalf("selector rewrite state = backing=%q ref=%q, want trimmed concrete backing and unchanged selector ref", backing, selectorReq.Ref)
		}

		failedReq := BridgeArtifactRequest{Op: "read", Ref: "artifact:0123456789abcdef0123456789abcdef"}
		unchangedBacking := "job:keep"
		if err := failedReq.ApplyHookUpdatedInput(&unchangedBacking, "job:keep", json.RawMessage(`{"transcript_ref":"call:c1"}`)); err == nil {
			t.Fatal("ApplyHookUpdatedInput(selector non-concrete rewrite) = nil, want error")
		}
		if unchangedBacking != "job:keep" || failedReq.Ref != "artifact:0123456789abcdef0123456789abcdef" {
			t.Fatalf("failed selector rewrite mutated state = backing=%q ref=%q", unchangedBacking, failedReq.Ref)
		}
	})

	t.Run("missing null and intent fields leave the request unchanged and unknown or malformed input fails", func(t *testing.T) {
		t.Parallel()
		base := BridgeArtifactRequest{
			CallID:       "call-1",
			Op:           "search",
			Ref:          "artifact:0123456789abcdef0123456789abcdef",
			OffsetBytes:  7,
			OffsetSet:    true,
			MaxBytes:     4096,
			StartLine:    2,
			Count:        3,
			Pattern:      "hit",
			Limit:        5,
			IgnoreCase:   true,
			ContextLines: 2,
			Phase:        "pre",
		}
		for _, raw := range []string{
			`{}`,
			`{"intent":"inspect artifact"}`,
			`{"intent":null,"transcript_ref":null,"offset_bytes":null,"output_match":null,"context_lines":null}`,
		} {
			req := base
			if err := req.ApplyHookUpdatedInput(nil, "", json.RawMessage(raw)); err != nil {
				t.Fatalf("ApplyHookUpdatedInput(%s) = %v, want nil", raw, err)
			}
			if !reflect.DeepEqual(req, base) {
				t.Fatalf("ApplyHookUpdatedInput(%s) mutated request: got %+v, want %+v", raw, req, base)
			}
		}

		for _, raw := range []string{
			`{"transcript_ref":`,
			`[]`,
			`{"phase":"post"}`,
			`{"intent":1}`,
			`{"transcript_ref":1}`,
			`{"offset_bytes":"1"}`,
			`{"output_match":1}`,
			`{"context_lines":"1"}`,
		} {
			req := base
			if err := req.ApplyHookUpdatedInput(nil, "", json.RawMessage(raw)); err == nil {
				t.Fatalf("ApplyHookUpdatedInput(%s) = nil, want error", raw)
			}
			if !reflect.DeepEqual(req, base) {
				t.Fatalf("ApplyHookUpdatedInput(%s) mutated request on error: got %+v, want %+v", raw, req, base)
			}
		}
	})

	t.Run("integer fields require non-negative in-range integers", func(t *testing.T) {
		t.Parallel()
		base := BridgeArtifactRequest{Op: "search", OffsetBytes: 3, OffsetSet: true, ContextLines: 1}
		for _, raw := range []string{
			`{"offset_bytes":-1}`,
			`{"offset_bytes":1.5}`,
			`{"offset_bytes":1e19}`,
			`{"offset_bytes":1e400}`,
			`{"context_lines":-1}`,
			`{"context_lines":0.5}`,
			`{"context_lines":1e19}`,
		} {
			req := base
			if err := req.ApplyHookUpdatedInput(nil, "", json.RawMessage(raw)); err == nil {
				t.Fatalf("ApplyHookUpdatedInput(%s) = nil, want error", raw)
			}
			if !reflect.DeepEqual(req, base) {
				t.Fatalf("ApplyHookUpdatedInput(%s) mutated request on error: got %+v, want %+v", raw, req, base)
			}
		}
		for _, tc := range []struct {
			raw          string
			offsetBytes  int64
			offsetSet    bool
			contextLines int
		}{
			{raw: `{"offset_bytes":0,"context_lines":0}`, offsetBytes: 0, offsetSet: true, contextLines: 0},
			{raw: `{"offset_bytes":12,"context_lines":3}`, offsetBytes: 12, offsetSet: true, contextLines: 3},
		} {
			req := base
			if err := req.ApplyHookUpdatedInput(nil, "", json.RawMessage(tc.raw)); err != nil {
				t.Fatalf("ApplyHookUpdatedInput(%s) = %v, want nil", tc.raw, err)
			}
			if req.OffsetBytes != tc.offsetBytes || req.OffsetSet != tc.offsetSet || req.ContextLines != tc.contextLines {
				t.Fatalf("ApplyHookUpdatedInput(%s) = offsetBytes=%d offsetSet=%v contextLines=%d, want %d/%v/%d", tc.raw, req.OffsetBytes, req.OffsetSet, req.ContextLines, tc.offsetBytes, tc.offsetSet, tc.contextLines)
			}
		}
	})

	t.Run("operator-exclusive fields reject non-empty rewrites and allow empty values", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			op  string
			raw string
		}{
			{op: "lines", raw: `{"offset_bytes":4}`},
			{op: "stat", raw: `{"offset_bytes":4}`},
			{op: "read", raw: `{"context_lines":2}`},
			{op: "lines", raw: `{"context_lines":2}`},
			{op: "read", raw: `{"output_match":"hit"}`},
			{op: "last", raw: `{"output_match":"hit"}`},
		} {
			req := BridgeArtifactRequest{Op: tc.op, Ref: "artifact:0123456789abcdef0123456789abcdef"}
			if err := req.ApplyHookUpdatedInput(nil, "", json.RawMessage(tc.raw)); err == nil {
				t.Fatalf("ApplyHookUpdatedInput(%s, %s) = nil, want error", tc.op, tc.raw)
			}
		}
		for _, tc := range []struct {
			op  string
			raw string
		}{
			{op: "lines", raw: `{"offset_bytes":0}`},
			{op: "stat", raw: `{"offset_bytes":0}`},
			{op: "read", raw: `{"context_lines":0}`},
			{op: "read", raw: `{"output_match":""}`},
			{op: "last", raw: `{"output_match":""}`},
		} {
			req := BridgeArtifactRequest{Op: tc.op, Ref: "artifact:0123456789abcdef0123456789abcdef", Pattern: "keep"}
			if err := req.ApplyHookUpdatedInput(nil, "", json.RawMessage(tc.raw)); err != nil {
				t.Fatalf("ApplyHookUpdatedInput(%s, %s) = %v, want nil", tc.op, tc.raw, err)
			}
			if req.OffsetSet || req.Pattern != "keep" {
				t.Fatalf("ApplyHookUpdatedInput(%s, %s) = offsetSet=%v pattern=%q, want false/keep", tc.op, tc.raw, req.OffsetSet, req.Pattern)
			}
		}
	})

	t.Run("partial updates change only the named search fields", func(t *testing.T) {
		t.Parallel()
		base := BridgeArtifactRequest{
			CallID:       "call-1",
			Op:           "search",
			Ref:          "artifact:0123456789abcdef0123456789abcdef",
			OffsetBytes:  5,
			OffsetSet:    true,
			MaxBytes:     2048,
			StartLine:    1,
			Count:        4,
			Pattern:      "old",
			Limit:        7,
			IgnoreCase:   true,
			ContextLines: 1,
			Phase:        "pre",
		}
		patternReq := base
		if err := patternReq.ApplyHookUpdatedInput(nil, "", json.RawMessage(`{"output_match":"new","context_lines":4}`)); err != nil {
			t.Fatalf("ApplyHookUpdatedInput(pattern update): %v", err)
		}
		wantPattern := base
		wantPattern.Pattern = "new"
		wantPattern.ContextLines = 4
		if !reflect.DeepEqual(patternReq, wantPattern) {
			t.Fatalf("pattern update = %+v, want %+v", patternReq, wantPattern)
		}
		offsetReq := base
		if err := offsetReq.ApplyHookUpdatedInput(nil, "", json.RawMessage(`{"offset_bytes":9}`)); err != nil {
			t.Fatalf("ApplyHookUpdatedInput(offset update): %v", err)
		}
		wantOffset := base
		wantOffset.OffsetBytes = 9
		if !reflect.DeepEqual(offsetReq, wantOffset) {
			t.Fatalf("offset update = %+v, want %+v", offsetReq, wantOffset)
		}
	})
}

func TestBridgeArtifactRequestReadTranscriptHookInput(t *testing.T) {
	t.Parallel()
	const artifactRef = "artifact:0123456789abcdef0123456789abcdef"
	for _, tc := range []struct {
		name        string
		req         BridgeArtifactRequest
		entry       *ResultEntry
		backingRef  string
		wantArgs    map[string]any
		wantInitial string
	}{
		{
			name:       "list omits transcript_ref and ignores offsets and pattern",
			req:        BridgeArtifactRequest{Op: "list", Ref: "ignored", OffsetBytes: 4, OffsetSet: true, Pattern: "pat", ContextLines: 2},
			entry:      &ResultEntry{CallID: "c-list"},
			backingRef: "job:job_1",
			wantArgs:   map[string]any{},
		},
		{
			name:        "resolved selector prefers concrete backing ref",
			req:         BridgeArtifactRequest{Op: "read", Ref: "last:shell"},
			entry:       &ResultEntry{CallID: "call-1", Ref: "job:job_1"},
			backingRef:  "job:job_1",
			wantArgs:    map[string]any{"transcript_ref": "job:job_1"},
			wantInitial: "job:job_1",
		},
		{
			name:        "resolved selector without backing uses call result ref",
			req:         BridgeArtifactRequest{Op: "read", Ref: "last:shell"},
			entry:       &ResultEntry{CallID: "call-1"},
			wantArgs:    map[string]any{"transcript_ref": "call:call-1"},
			wantInitial: "call:call-1",
		},
		{
			name:        "resolved last op uses resolved result ref",
			req:         BridgeArtifactRequest{Op: "last", Ref: "shell"},
			entry:       &ResultEntry{CallID: "call-2"},
			wantArgs:    map[string]any{"transcript_ref": "call:call-2"},
			wantInitial: "call:call-2",
		},
		{
			name:     "unresolved last op passes tool filter",
			req:      BridgeArtifactRequest{Op: "last", Ref: "shell", OffsetBytes: 4, OffsetSet: true},
			wantArgs: map[string]any{"tool": "shell"},
		},
		{
			name:     "unresolved last op omits empty tool filter",
			req:      BridgeArtifactRequest{Op: "last"},
			wantArgs: map[string]any{},
		},
		{
			name:        "read includes explicit zero offset",
			req:         BridgeArtifactRequest{Op: "read", Ref: artifactRef, OffsetBytes: 0, OffsetSet: true},
			wantArgs:    map[string]any{"transcript_ref": artifactRef, "offset_bytes": int64(0)},
			wantInitial: artifactRef,
		},
		{
			name:        "search includes offset pattern and positive context",
			req:         BridgeArtifactRequest{Op: "search", Ref: artifactRef, OffsetBytes: 5, Pattern: "hit", ContextLines: 2},
			wantArgs:    map[string]any{"transcript_ref": artifactRef, "offset_bytes": int64(5), "output_match": "hit", "context_lines": 2},
			wantInitial: artifactRef,
		},
		{
			name:        "search includes empty pattern and omits zero context",
			req:         BridgeArtifactRequest{Op: "search", Ref: artifactRef},
			wantArgs:    map[string]any{"transcript_ref": artifactRef, "output_match": ""},
			wantInitial: artifactRef,
		},
		{
			name:        "read omits unset offset and context",
			req:         BridgeArtifactRequest{Op: "read", Ref: artifactRef, ContextLines: 3},
			wantArgs:    map[string]any{"transcript_ref": artifactRef},
			wantInitial: artifactRef,
		},
		{
			name:        "lines omits offset",
			req:         BridgeArtifactRequest{Op: "lines", Ref: artifactRef, OffsetBytes: 2, OffsetSet: true},
			wantArgs:    map[string]any{"transcript_ref": artifactRef},
			wantInitial: artifactRef,
		},
		{
			name:        "stat uses transcript_ref",
			req:         BridgeArtifactRequest{Op: "stat", Ref: artifactRef},
			wantArgs:    map[string]any{"transcript_ref": artifactRef},
			wantInitial: artifactRef,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotArgs, gotInitial := tc.req.ReadTranscriptHookInput(tc.entry, tc.backingRef)
			if !reflect.DeepEqual(gotArgs, tc.wantArgs) {
				t.Fatalf("ReadTranscriptHookInput(%s) args = %#v, want %#v", tc.req.Op, gotArgs, tc.wantArgs)
			}
			if gotInitial != tc.wantInitial {
				t.Fatalf("ReadTranscriptHookInput(%s) initial ref = %q, want %q", tc.req.Op, gotInitial, tc.wantInitial)
			}
		})
	}
}
