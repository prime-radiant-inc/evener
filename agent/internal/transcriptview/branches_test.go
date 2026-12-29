package transcriptview

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

func TestRenderJobTranscriptDispatch(t *testing.T) {
	t.Parallel()
	t.Run("nil rec renders shell", func(t *testing.T) {
		out := renderJobTranscript(nil, "hello", 100, 0)
		if !strings.Contains(out, "Shell Job") {
			t.Fatalf("expected shell job header, got: %s", out)
		}
	})
	t.Run("delegate type renders delegate", func(t *testing.T) {
		rec := &jobstore.JobRecord{JobID: "dlg_123", Type: "delegate", Status: "completed", Reason: "done"}
		out := renderJobTranscript(rec, "report", 200, 0)
		if !strings.Contains(out, "Delegate Job dlg_123") {
			t.Fatalf("expected delegate header, got: %s", out)
		}
	})
	t.Run("shell type renders shell", func(t *testing.T) {
		rec := &jobstore.JobRecord{JobID: "j_456", Type: "shell", Status: "running"}
		out := renderJobTranscript(rec, "output", 50, 0)
		if !strings.Contains(out, "Shell Job j_456") {
			t.Fatalf("expected shell header, got: %s", out)
		}
	})
}

func TestRenderDelegateJobTranscriptAllFields(t *testing.T) {
	t.Parallel()
	valid := true
	rec := &jobstore.JobRecord{
		JobID:                  "dlg_abc",
		Type:                   "delegate",
		Status:                 "completed",
		Reason:                 "finished ok",
		Task:                   "do the thing\nwith newlines",
		StructuredResult:       map[string]any{"key": "val"},
		StructuredResultValid:  &valid,
		StructuredResultReason: "parsed successfully",
	}
	out := renderDelegateJobTranscript(rec, "delegate output", 500, 10)
	for _, want := range []string{"Delegate Job dlg_abc", "status: completed", "reason: finished ok", "task: do the thing with newlines", "total_bytes: 500", "dropped_bytes: 10", "delegate output", "structured_result", "valid=true", `"key":"val"`, "structured_result_reason: parsed successfully"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in output:\n%s", want, out)
		}
	}
}

func TestRenderDelegateJobTranscriptMinimal(t *testing.T) {
	t.Parallel()
	rec := &jobstore.JobRecord{JobID: "dlg_min", Type: "delegate"}
	out := renderDelegateJobTranscript(rec, "", 0, 0)
	if !strings.Contains(out, "Delegate Job dlg_min") {
		t.Fatalf("expected header")
	}
	if strings.Contains(out, "status:") {
		t.Fatalf("should not have status for empty status")
	}
	if !strings.Contains(out, "total_bytes: 0") {
		t.Fatalf("expected total_bytes: 0")
	}
}

func TestRenderDelegateJobTranscriptStructuredResultInvalid(t *testing.T) {
	t.Parallel()
	invalid := false
	rec := &jobstore.JobRecord{
		JobID:                 "dlg_inv",
		Type:                  "delegate",
		StructuredResult:      map[string]any{"x": 1},
		StructuredResultValid: &invalid,
	}
	out := renderDelegateJobTranscript(rec, "out", 10, 0)
	if !strings.Contains(out, "valid=false") {
		t.Fatalf("expected valid=false in output:\n%s", out)
	}
}

func TestRenderDelegateJobTranscriptStructuredResultNilValid(t *testing.T) {
	t.Parallel()
	rec := &jobstore.JobRecord{
		JobID:            "dlg_nil",
		Type:             "delegate",
		StructuredResult: map[string]any{"x": 1},
	}
	out := renderDelegateJobTranscript(rec, "out", 10, 0)
	if !strings.Contains(out, "valid=false") {
		t.Fatalf("expected valid=false when StructuredResultValid is nil:\n%s", out)
	}
}

func TestRenderDelegateJobTranscriptOutputNoTrailingNewline(t *testing.T) {
	t.Parallel()
	rec := &jobstore.JobRecord{JobID: "dlg_nl", Type: "delegate"}
	out := renderDelegateJobTranscript(rec, "no newline", 10, 0)
	if !strings.HasSuffix(out, "```\n") {
		t.Fatalf("expected output to end with closing fence+newline")
	}
	if !strings.Contains(out, "no newline\n") {
		t.Fatalf("expected newline to be appended after output")
	}
}

func TestRenderDelegateJobTranscriptOutputWithTrailingNewline(t *testing.T) {
	t.Parallel()
	rec := &jobstore.JobRecord{JobID: "dlg_nl2", Type: "delegate"}
	out := renderDelegateJobTranscript(rec, "has newline\n", 10, 0)
	// Should not double the newline
	if strings.Contains(out, "has newline\n\n```\n") {
		t.Fatalf("should not double newline before fence")
	}
}

func TestRenderShellJobTranscriptAllFields(t *testing.T) {
	t.Parallel()
	rec := &jobstore.JobRecord{
		JobID:   "j_123",
		Status:  "completed",
		Reason:  "exit 0",
		Command: "echo `hello`",
	}
	out := renderShellJobTranscript(rec, "output line", 300, 5)
	for _, want := range []string{"Shell Job j_123", "status: completed", "reason: exit 0", "command: `echo \\`hello\\``", "total_bytes: 300", "dropped_bytes: 5", "output line"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in output:\n%s", want, out)
		}
	}
}

func TestRenderShellJobTranscriptNilRec(t *testing.T) {
	t.Parallel()
	out := renderShellJobTranscript(nil, "data", 10, 0)
	if !strings.Contains(out, "Shell Job \n") {
		t.Fatalf("expected empty job ID header")
	}
	if !strings.Contains(out, "total_bytes: 10") {
		t.Fatalf("expected total_bytes")
	}
}

func TestRenderShellJobTranscriptNoTrailingNewline(t *testing.T) {
	t.Parallel()
	out := renderShellJobTranscript(nil, "no newline", 5, 0)
	if !strings.Contains(out, "no newline\n```\n") {
		t.Fatalf("expected newline appended before fence:\n%s", out)
	}
}

// ---------------------------------------------------------------------------
// retainedPageResult
// ---------------------------------------------------------------------------

func TestDecodeTranscriptExpansion(t *testing.T) {
	t.Parallel()
	t.Run("utf8", func(t *testing.T) {
		exp := &TurnExpansion{Encoding: "utf8", Data: "hello world"}
		raw, err := decodeTranscriptExpansion(exp)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(raw) != "hello world" {
			t.Fatalf("decoded = %q", string(raw))
		}
	})
	t.Run("base64 valid", func(t *testing.T) {
		encoded := base64.StdEncoding.EncodeToString([]byte("base64 content"))
		exp := &TurnExpansion{Encoding: "base64", Data: encoded}
		raw, err := decodeTranscriptExpansion(exp)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if string(raw) != "base64 content" {
			t.Fatalf("decoded = %q", string(raw))
		}
	})
	t.Run("base64 invalid", func(t *testing.T) {
		exp := &TurnExpansion{Encoding: "base64", Data: "!!!not-base64!!!"}
		_, err := decodeTranscriptExpansion(exp)
		if err == nil || !strings.Contains(err.Error(), "decode transcript expansion") {
			t.Fatalf("expected decode error, got %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// transcriptEnvelopeWithExpansionBytes
// ---------------------------------------------------------------------------

func TestTranscriptEnvelopeWithExpansionBytes(t *testing.T) {
	t.Parallel()
	t.Run("utf8 data with continuation", func(t *testing.T) {
		env := MarkdownEnvelope{
			Expansion: &TurnExpansion{
				ExpandTurn:  3,
				OffsetBytes: 0,
				TotalBytes:  100,
			},
		}
		data := []byte("hello world")
		result := transcriptEnvelopeWithExpansionBytes(env, data)
		if result.Expansion.Encoding != "utf8" {
			t.Fatalf("encoding = %q", result.Expansion.Encoding)
		}
		if result.Expansion.Data != "hello world" {
			t.Fatalf("data = %q", result.Expansion.Data)
		}
		if result.Expansion.BytesReturned != len(data) {
			t.Fatalf("bytes_returned = %d", result.Expansion.BytesReturned)
		}
		if result.Continuation == nil {
			t.Fatalf("expected continuation when offset+data < total")
		}
		if result.Continuation.OffsetBytes != 11 {
			t.Fatalf("continuation offset = %d", result.Continuation.OffsetBytes)
		}
	})
	t.Run("base64 data no continuation", func(t *testing.T) {
		env := MarkdownEnvelope{
			Expansion: &TurnExpansion{
				ExpandTurn:  1,
				OffsetBytes: 0,
				TotalBytes:  5,
			},
		}
		// Invalid UTF-8 to trigger base64 encoding
		data := []byte{0xff, 0xfe, 0xff, 0xfe, 0x00}
		result := transcriptEnvelopeWithExpansionBytes(env, data)
		if result.Expansion.Encoding != "base64" {
			t.Fatalf("encoding = %q, want base64", result.Expansion.Encoding)
		}
		if result.Continuation != nil {
			t.Fatalf("expected nil continuation when offset+data >= total")
		}
	})
}

// ---------------------------------------------------------------------------
// transcriptExpansionPrefixClasses
// ---------------------------------------------------------------------------

func TestTranscriptExpansionPrefixClasses(t *testing.T) {
	t.Parallel()
	t.Run("pure ascii valid only", func(t *testing.T) {
		valid, invalid := transcriptExpansionPrefixClasses([]byte("hello"))
		if len(valid) != 5 || len(invalid) != 0 {
			t.Fatalf("valid=%v invalid=%v", valid, invalid)
		}
	})
	t.Run("invalid utf8 byte produces invalid candidates", func(t *testing.T) {
		valid, invalid := transcriptExpansionPrefixClasses([]byte{0xff})
		// 0xff is an invalid utf8 start byte (>= 0x80), so it falls into the
		// invalid branch which appends all remaining ends
		if len(valid) != 0 {
			t.Fatalf("expected no valid candidates for invalid byte, got %v", valid)
		}
		if len(invalid) != 1 {
			t.Fatalf("expected 1 invalid candidate, got %v", invalid)
		}
	})
	t.Run("multibyte rune", func(t *testing.T) {
		// 'é' is 2 bytes in utf8
		valid, invalid := transcriptExpansionPrefixClasses([]byte("é"))
		if len(valid) != 1 {
			t.Fatalf("expected 1 valid candidate, got %v", valid)
		}
		if len(invalid) != 1 {
			t.Fatalf("expected 1 invalid candidate (split mid-rune), got %v", invalid)
		}
	})
}

// ---------------------------------------------------------------------------
// largestTranscriptExpansionPrefix
// ---------------------------------------------------------------------------

func TestLargestTranscriptExpansionPrefix(t *testing.T) {
	t.Parallel()
	t.Run("empty raw returns 0", func(t *testing.T) {
		n, err := largestTranscriptExpansionPrefix(MarkdownEnvelope{}, nil, 1000)
		if err != nil || n != 0 {
			t.Fatalf("n=%d err=%v", n, err)
		}
	})
	t.Run("fits within limit", func(t *testing.T) {
		env := MarkdownEnvelope{
			Expansion: &TurnExpansion{ExpandTurn: 0, OffsetBytes: 0, TotalBytes: 5},
		}
		n, err := largestTranscriptExpansionPrefix(env, []byte("hello"), 100000)
		if err != nil || n != 5 {
			t.Fatalf("n=%d err=%v", n, err)
		}
	})
	t.Run("needs shrinking", func(t *testing.T) {
		env := MarkdownEnvelope{
			Expansion: &TurnExpansion{ExpandTurn: 0, OffsetBytes: 0, TotalBytes: 1000},
		}
		raw := []byte(strings.Repeat("x", 500))
		// The limit is exactly the encoded size of a 200-byte prefix.
		encoded, err := json.MarshalIndent(transcriptEnvelopeWithExpansionBytes(env, raw[:200]), "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if n, err := largestTranscriptExpansionPrefix(env, raw, len(encoded)); err != nil || n != 200 {
			t.Fatalf("n=%d err=%v, want the 200-byte prefix that exactly fits", n, err)
		}
		if n, err := largestTranscriptExpansionPrefix(env, raw, len(encoded)-1); err != nil || n != 199 {
			t.Fatalf("n=%d err=%v, want one byte less for a limit one byte lower", n, err)
		}
	})
}

// ---------------------------------------------------------------------------
// largestFittingTranscriptPrefix
// ---------------------------------------------------------------------------

func TestLargestFittingTranscriptPrefix(t *testing.T) {
	t.Parallel()
	env := MarkdownEnvelope{
		Expansion: &TurnExpansion{ExpandTurn: 0, OffsetBytes: 0, TotalBytes: 100},
	}
	candidates := []int{5, 10, 15, 20}
	n, err := largestFittingTranscriptPrefix(env, []byte("abcdefghijklmnopqrst"), candidates, 100000)
	if err != nil || n != 20 {
		t.Fatalf("n=%d err=%v (expected 20)", n, err)
	}
}

// ---------------------------------------------------------------------------
// boundReadMarkdownContentWithHint
// ---------------------------------------------------------------------------

func TestBoundReadMarkdownContentWithHint(t *testing.T) {
	t.Parallel()
	t.Run("within limit", func(t *testing.T) {
		env := MarkdownEnvelope{Content: "short"}
		out, err := boundReadMarkdownContentWithHint(env, 100000, "hint")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out.Content != "short" {
			t.Fatalf("content = %q", out.Content)
		}
	})
	t.Run("needs truncation", func(t *testing.T) {
		long := strings.Repeat("x", 50000)
		env := MarkdownEnvelope{Content: long}
		out, err := boundReadMarkdownContentWithHint(env, 10000, "hint")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !out.Meta.Truncated {
			t.Fatalf("expected truncated=true")
		}
		if len(out.Content) >= len(long) {
			t.Fatalf("expected content to be truncated")
		}
	})
}

func TestBoundReadMarkdownEnvelopeWithHintUnderLimit(t *testing.T) {
	t.Parallel()
	env := MarkdownEnvelope{Content: "short content"}
	out, err := boundReadMarkdownEnvelopeWithHint(env, "hint")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Content != "short content" {
		t.Fatalf("content = %q", out.Content)
	}
}

func TestBoundReadMarkdownEnvelopeWithHintNoExpansion(t *testing.T) {
	t.Parallel()
	// Over the hard cap, no expansion — falls to content truncation
	long := strings.Repeat("x", HardCapChars+10000)
	env := MarkdownEnvelope{Content: long}
	out, err := boundReadMarkdownEnvelopeWithHint(env, "hint")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !out.Meta.Truncated {
		t.Fatalf("expected truncated=true")
	}
}

func TestBoundReadMarkdownEnvelopeWithHintExpansionFits(t *testing.T) {
	t.Parallel()
	env := MarkdownEnvelope{
		Content:   "content",
		Expansion: &TurnExpansion{ExpandTurn: 0, OffsetBytes: 0, TotalBytes: 5, Encoding: "utf8", Data: "hello"},
	}
	out, err := boundReadMarkdownEnvelopeWithHint(env, "hint")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Expansion.Data != "hello" {
		t.Fatalf("expansion data = %q", out.Expansion.Data)
	}
}

func TestBoundReadMarkdownEnvelopeWithHintExpansionNeedsShrinking(t *testing.T) {
	t.Parallel()
	// Expansion is small enough to fit after content is trimmed
	env := MarkdownEnvelope{
		Content:   strings.Repeat("x", HardCapChars+5000),
		Expansion: &TurnExpansion{ExpandTurn: 0, OffsetBytes: 0, TotalBytes: 5, Encoding: "utf8", Data: "hello"},
	}
	out, err := boundReadMarkdownEnvelopeWithHint(env, "hint")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !out.Meta.Truncated {
		t.Fatalf("expected truncated=true")
	}
}

func TestBoundReadMarkdownEnvelopeWithHintExpansionDecodeError(t *testing.T) {
	t.Parallel()
	// Content is large enough to exceed HardCapChars, forcing the expansion
	// decode path which will fail on invalid base64.
	env := MarkdownEnvelope{
		Content:   strings.Repeat("x", HardCapChars+5000),
		Expansion: &TurnExpansion{Encoding: "base64", Data: "!!!invalid!!!", TotalBytes: 5},
	}
	_, err := boundReadMarkdownEnvelopeWithHint(env, "hint")
	if err == nil || !strings.Contains(err.Error(), "decode transcript expansion") {
		t.Fatalf("expected decode error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// transcriptExpansionJSONL
// ---------------------------------------------------------------------------

func TestTranscriptExpansionJSONL(t *testing.T) {
	t.Parallel()
	t.Run("pin out of range", func(t *testing.T) {
		data := Data{Entries: []transcript.Entry{{Seq: 0, Turn: schema.NewTurn(schema.TurnUserInput, llm.User("hi"))}}}
		_, err := transcriptExpansionJSONL(data, 5)
		if err == nil || !strings.Contains(err.Error(), "does not identify a transcript turn") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("pin negative", func(t *testing.T) {
		data := Data{Entries: []transcript.Entry{{}}}
		_, err := transcriptExpansionJSONL(data, -1)
		if err == nil || !strings.Contains(err.Error(), "does not identify a transcript turn") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("attention resolution turn", func(t *testing.T) {
		data := Data{Entries: []transcript.Entry{
			{Seq: 0, Turn: schema.Turn{Kind: schema.TurnAttentionResolution}},
		}}
		_, err := transcriptExpansionJSONL(data, 0)
		if err == nil || !strings.Contains(err.Error(), "does not identify a public transcript turn") {
			t.Fatalf("expected error, got %v", err)
		}
	})
	t.Run("no entry lines", func(t *testing.T) {
		data := Data{
			Entries: []transcript.Entry{{Seq: 0, Turn: schema.NewTurn(schema.TurnUserInput, llm.User("hi"))}},
		}
		_, err := transcriptExpansionJSONL(data, 0)
		if err == nil || !strings.Contains(err.Error(), "not retained") {
			t.Fatalf("expected error, got %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// publicTranscriptEntry / PublicTranscriptEntries
// ---------------------------------------------------------------------------

func TestPublicTranscriptEntry(t *testing.T) {
	t.Parallel()
	t.Run("normal entry included with attention fields stripped", func(t *testing.T) {
		entry := transcript.Entry{
			Seq: 3,
			Turn: schema.Turn{
				Kind:                    schema.TurnAssistant,
				AttentionID:             "att_123",
				AttentionResolution:     &schema.AttentionResolutionInfo{},
				DelegateDeliveryCommits: []schema.DelegateDeliveryCommit{},
			},
		}
		out, ok := publicTranscriptEntry(entry)
		if !ok {
			t.Fatalf("expected ok=true")
		}
		if out.Turn.AttentionID != "" {
			t.Fatalf("attention_id should be stripped")
		}
		if out.Turn.AttentionResolution != nil {
			t.Fatalf("attention_resolution should be stripped")
		}
		if out.Turn.DelegateDeliveryCommits != nil {
			t.Fatalf("delegate_delivery_commits should be stripped")
		}
	})
	t.Run("attention resolution excluded", func(t *testing.T) {
		entry := transcript.Entry{
			Turn: schema.Turn{Kind: schema.TurnAttentionResolution},
		}
		_, ok := publicTranscriptEntry(entry)
		if ok {
			t.Fatalf("expected ok=false for attention resolution")
		}
	})
}

func TestPublicTranscriptEntries(t *testing.T) {
	t.Parallel()
	entries := []transcript.Entry{
		{Seq: 0, Turn: schema.NewTurn(schema.TurnUserInput, llm.User("hello"))},
		{Seq: 1, Turn: schema.Turn{Kind: schema.TurnAttentionResolution}},
		{Seq: 2, Turn: schema.NewTurn(schema.TurnAssistant, llm.Assistant("world"))},
	}
	out := PublicTranscriptEntries(entries)
	if len(out) != 2 {
		t.Fatalf("expected 2 entries (resolution excluded), got %d", len(out))
	}
	if out[0].Seq != 0 || out[1].Seq != 1 {
		t.Fatalf("seqs should be renumbered: got %d, %d", out[0].Seq, out[1].Seq)
	}
}

func TestPublicTranscriptEntriesEmpty(t *testing.T) {
	t.Parallel()
	out := PublicTranscriptEntries(nil)
	if len(out) != 0 {
		t.Fatalf("expected empty result")
	}
}

// ---------------------------------------------------------------------------
// publicTranscriptData
// ---------------------------------------------------------------------------

func TestPublicTranscriptDataWithoutEntryLines(t *testing.T) {
	t.Parallel()
	data := Data{
		Entries: []transcript.Entry{
			{Seq: 0, Turn: schema.NewTurn(schema.TurnUserInput, llm.User("a"))},
			{Seq: 1, Turn: schema.Turn{Kind: schema.TurnAttentionResolution}},
			{Seq: 2, Turn: schema.NewTurn(schema.TurnAssistant, llm.Assistant("b"))},
		},
	}
	out := publicTranscriptData(data)
	if len(out.Entries) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(out.Entries))
	}
	if len(out.EntryLines) != 0 {
		t.Fatalf("expected no entry lines when input had none")
	}
}

// ---------------------------------------------------------------------------
// publicTranscriptLine
// ---------------------------------------------------------------------------

func TestPublicTranscriptLine(t *testing.T) {
	t.Parallel()
	t.Run("valid entry", func(t *testing.T) {
		entry := map[string]any{
			"kind": "entry",
			"seq":  float64(5),
			"turn": map[string]any{
				"kind":    "USER_INPUT",
				"message": map[string]any{"text": "hello"},
			},
		}
		line, _ := json.Marshal(entry)
		// The caller's strict decode supplies the turn; this subtest is about
		// the projection, so it supplies the public turn the decode yields.
		out, include, err := publicTranscriptLine(line, 3, schema.Turn{Kind: schema.TurnUserInput})
		if err != nil || !include {
			t.Fatalf("err=%v include=%v", err, include)
		}
		var decoded map[string]any
		if err := json.Unmarshal(out, &decoded); err != nil {
			t.Fatalf("unmarshal output: %v", err)
		}
		// seq should be updated
		if decoded["seq"].(float64) != 3 {
			t.Fatalf("seq = %v, want 3", decoded["seq"])
		}
		turn := decoded["turn"].(map[string]any)
		// attention fields should be absent
		if _, ok := turn["attention_id"]; ok {
			t.Fatalf("attention_id should be deleted")
		}
	})
	t.Run("attention resolution excluded", func(t *testing.T) {
		entry := map[string]any{
			"kind": "entry",
			"turn": map[string]any{"kind": "ATTENTION_RESOLUTION"},
		}
		line, _ := json.Marshal(entry)
		_, include, err := publicTranscriptLine(line, 0, schema.Turn{Kind: schema.TurnAttentionResolution})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if include {
			t.Fatalf("expected include=false for attention resolution")
		}
	})
	t.Run("invalid json line", func(t *testing.T) {
		_, _, err := publicTranscriptLine([]byte("not json"), 0, schema.Turn{})
		if err == nil || !strings.Contains(err.Error(), "decode public transcript entry") {
			t.Fatalf("expected decode error, got %v", err)
		}
	})
	t.Run("invalid turn json", func(t *testing.T) {
		entry := map[string]any{"turn": "not an object"}
		line, _ := json.Marshal(entry)
		_, _, err := publicTranscriptLine(line, 0, schema.Turn{})
		if err == nil || !strings.Contains(err.Error(), "decode public transcript turn") {
			t.Fatalf("expected decode turn error, got %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// spliceWindowLine
// ---------------------------------------------------------------------------

func TestSpliceWindowLine(t *testing.T) {
	t.Parallel()
	t.Run("empty render returns content", func(t *testing.T) {
		out := spliceWindowLine("content", readMeta{TurnsRendered: 0})
		if out != "content" {
			t.Fatalf("expected unchanged content")
		}
	})
	t.Run("inverted range returns content", func(t *testing.T) {
		out := spliceWindowLine("content", readMeta{
			TurnsRendered: 5,
			FirstRendered: 10,
			LastRendered:  3,
		})
		if out != "content" {
			t.Fatalf("expected unchanged content for inverted range")
		}
	})
	t.Run("valid window adds line", func(t *testing.T) {
		content := "# Session\n\nbody"
		out := spliceWindowLine(content, readMeta{
			TurnsTotal:    10,
			TurnsRendered: 3,
			FirstRendered: 2,
			LastRendered:  4,
		})
		if !strings.Contains(out, "Showing turns 2") {
			t.Fatalf("expected window line in output:\n%s", out)
		}
	})
}

// ---------------------------------------------------------------------------
// spliceRangeWarning
// ---------------------------------------------------------------------------

func TestSpliceRangeWarning(t *testing.T) {
	t.Parallel()
	content := "# Session\n\nbody"
	out := spliceRangeWarning(content, "bad range")
	if !strings.Contains(out, "range warning") || !strings.Contains(out, "bad range") {
		t.Fatalf("expected warning in output:\n%s", out)
	}
}

// ---------------------------------------------------------------------------
// bucketAndSessionFromPath
// ---------------------------------------------------------------------------

func TestBoundReadMarkdownEnvelope(t *testing.T) {
	t.Parallel()
	env := MarkdownEnvelope{Content: "short"}
	out, err := boundReadMarkdownEnvelope(env)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Content != "short" {
		t.Fatalf("content = %q", out.Content)
	}
}

// ---------------------------------------------------------------------------
// readTranscriptTool
// ---------------------------------------------------------------------------

func TestReadOutlineEnvelopeStructure(t *testing.T) {
	t.Parallel()
	// Verify the envelope struct has the expected fields
	env := OutlineEnvelope{
		TranscriptRef: "local:abc",
		Format:        FormatOutline,
		TurnsTotal:    5,
		Content:       "outline content",
		Truncated:     true,
		ElidedTurns:   2,
		Hint:          OutlineHint,
	}
	data, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(data), "local:abc") {
		t.Fatalf("expected transcript_ref in json")
	}
	if !strings.Contains(string(data), "turns_total") {
		t.Fatalf("expected turns_total in json")
	}
}

// ---------------------------------------------------------------------------
// RawEnvelope structure
// ---------------------------------------------------------------------------

func TestReadRawEnvelopeStructure(t *testing.T) {
	t.Parallel()
	env := RawEnvelope{
		TranscriptRef: "local:abc",
		Format:        FormatJSONL,
		ContentType:   "application/x-ndjson",
		Content:       "{}\n",
		Meta: RawMeta{
			LinesReturned:       1,
			Truncated:           false,
			SkippedCorruptLines: 0,
		},
	}
	data, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(data), "application/x-ndjson") {
		t.Fatalf("expected content_type in json")
	}
}

// ---------------------------------------------------------------------------
// openArtifactTranscript with real artifactstore
// ---------------------------------------------------------------------------

func TestReadMarkdownMetaJSON(t *testing.T) {
	t.Parallel()
	meta := MarkdownMeta{
		TurnsTotal:          10,
		Range:               "1-5",
		TurnsRendered:       5,
		Truncated:           true,
		ElidedTurns:         2,
		SkippedCorruptLines: 1,
		RangeWarning:        "bad range",
	}
	data, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(data)
	for _, want := range []string{"turns_total", "range", "turns_rendered", "truncated", "elided_turns", "skipped_corrupt_lines", "range_warning"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in json: %s", want, s)
		}
	}
}

// ---------------------------------------------------------------------------
// apiLogTranscriptPlaceholder / apiLogTranscriptReadHandle structure
// ---------------------------------------------------------------------------

func TestReadMarkdownEnvelopeJSON(t *testing.T) {
	t.Parallel()
	env := MarkdownEnvelope{
		TranscriptRef: "local:abc",
		Format:        FormatMarkdown,
		ContentType:   "text/markdown",
		Content:       "content",
		Meta:          MarkdownMeta{TurnsTotal: 5, TurnsRendered: 3},
		Expansion:     &TurnExpansion{ExpandTurn: 1, Encoding: "utf8", Data: "data"},
		Continuation:  &TurnContinuation{ExpandTurn: 1, OffsetBytes: 10},
	}
	data, err := json.Marshal(env)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(data)
	for _, want := range []string{"transcript_ref", "format", "content_type", "content", "meta", "expansion", "continuation"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q in json: %s", want, s)
		}
	}
}

// ---------------------------------------------------------------------------
// TurnExpansion / TurnContinuation structures
// ---------------------------------------------------------------------------

func TestTranscriptTurnExpansionJSON(t *testing.T) {
	t.Parallel()
	exp := TurnExpansion{
		ExpandTurn:     3,
		OffsetBytes:    100,
		BytesReturned:  50,
		TotalBytes:     200,
		Representation: transcriptV2JSONLRepresentation,
		Encoding:       "utf8",
		Data:           "hello",
	}
	data, err := json.Marshal(exp)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(data), "transcript_v2_jsonl") {
		t.Fatalf("expected representation in json")
	}
}

func TestTranscriptTurnContinuationJSON(t *testing.T) {
	t.Parallel()
	c := TurnContinuation{ExpandTurn: 3, OffsetBytes: 150}
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(data), "expand_turn") {
		t.Fatalf("expected expand_turn in json")
	}
}

// ---------------------------------------------------------------------------
// retainedReadArgs structure
// ---------------------------------------------------------------------------

func TestMaxExpansionBytes(t *testing.T) {
	t.Parallel()
	if MaxExpansionBytes != 64<<10 {
		t.Fatalf("MaxExpansionBytes = %d, want %d", MaxExpansionBytes, 64<<10)
	}
}

func TestTranscriptExpansionReadHint(t *testing.T) {
	t.Parallel()
	if transcriptExpansionReadHint == "" {
		t.Fatalf("transcriptExpansionReadHint should not be empty")
	}
}

// ---------------------------------------------------------------------------
// readTranscriptPublicRejectedParams covers source/attempt_id/body/max_bytes
// ---------------------------------------------------------------------------

func TestReadRawLinesForRangeVar(t *testing.T) {
	t.Parallel()
	if readRawLinesForRange == nil {
		t.Fatalf("readRawLinesForRange should not be nil")
	}
}

// ---------------------------------------------------------------------------
// apiLogBodyContinuation type (referenced in apiLogTranscriptResultIdentity)
// ---------------------------------------------------------------------------

func TestRenderDelegateJobTranscriptNoReason(t *testing.T) {
	t.Parallel()
	rec := &jobstore.JobRecord{JobID: "dlg_x", Type: "delegate", Status: "running"}
	out := renderDelegateJobTranscript(rec, "output", 100, 0)
	if strings.Contains(out, "reason:") {
		t.Fatalf("should not have reason when empty")
	}
	if !strings.Contains(out, "status: running") {
		t.Fatalf("expected status line")
	}
}

func TestRenderShellJobTranscriptNoStatus(t *testing.T) {
	t.Parallel()
	rec := &jobstore.JobRecord{JobID: "j_x", Command: "ls"}
	out := renderShellJobTranscript(rec, "output", 10, 0)
	if strings.Contains(out, "status:") {
		t.Fatalf("should not have status when empty")
	}
	if !strings.Contains(out, "command: `ls`") {
		t.Fatalf("expected command line")
	}
}

func TestRenderShellJobTranscriptNoCommand(t *testing.T) {
	t.Parallel()
	rec := &jobstore.JobRecord{JobID: "j_x", Status: "completed"}
	out := renderShellJobTranscript(rec, "output", 10, 0)
	if strings.Contains(out, "command:") {
		t.Fatalf("should not have command when empty")
	}
	if !strings.Contains(out, "status: completed") {
		t.Fatalf("expected status line")
	}
}

// ---------------------------------------------------------------------------
// pageJobTranscript with empty job ID
// ---------------------------------------------------------------------------

func TestDefaultExpansionBytes(t *testing.T) {
	t.Parallel()
	if defaultExpansionBytes != 16<<10 {
		t.Fatalf("defaultExpansionBytes = %d, want %d", defaultExpansionBytes, 16<<10)
	}
}

// ---------------------------------------------------------------------------
// parseRetainedReadArgs context_lines=0 valid
// ---------------------------------------------------------------------------

func TestLargestTranscriptExpansionPrefixEmptyExpansion(t *testing.T) {
	t.Parallel()
	env := MarkdownEnvelope{
		Expansion: &TurnExpansion{ExpandTurn: 0, OffsetBytes: 0, TotalBytes: 10},
	}
	n, err := largestTranscriptExpansionPrefix(env, []byte("hello"), 100000)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 5 {
		t.Fatalf("n = %d, want 5", n)
	}
}

// ---------------------------------------------------------------------------
// fmt verification: boundReadMarkdownEnvelopeWithHint with content-only shrink
// ---------------------------------------------------------------------------

func TestBoundReadMarkdownEnvelopeWithHintContentOnly(t *testing.T) {
	t.Parallel()
	// Content exceeds hard cap, no expansion — should truncate content only
	long := strings.Repeat("a", HardCapChars+5000)
	env := MarkdownEnvelope{
		Content: long,
	}
	out, err := boundReadMarkdownEnvelopeWithHint(env, "hint")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !out.Meta.Truncated {
		t.Fatalf("expected truncated=true")
	}
	// The truncated content should be shorter than the original
	if len([]rune(out.Content)) >= len([]rune(long)) {
		t.Fatalf("expected content to be truncated")
	}
}

// ---------------------------------------------------------------------------
// Error wrapper for malformed bound
// ---------------------------------------------------------------------------

func TestBoundReadMarkdownContentWithHintTooSmallLimit(t *testing.T) {
	t.Parallel()
	// Very small limit that can't fit even metadata
	env := MarkdownEnvelope{Content: "x"}
	_, err := boundReadMarkdownContentWithHint(env, 10, "hint")
	if err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("expected exceeds error, got %v", err)
	}
}

// ---------------------------------------------------------------------------
// helper: findSessionTranscriptsTool
// ---------------------------------------------------------------------------

func TestSpliceWindowLineEmptyContent(t *testing.T) {
	t.Parallel()
	out := spliceWindowLine("", readMeta{
		TurnsRendered: 3,
		FirstRendered: 0,
		LastRendered:  2,
		TurnsTotal:    10,
	})
	if !strings.Contains(out, "Showing turns") {
		t.Fatalf("expected window line even in empty content: %q", out)
	}
}

// ---------------------------------------------------------------------------
// pageArtifactTranscript invalid ref
// ---------------------------------------------------------------------------

func TestFmtSprintfInRenderDelegateJobTranscript(t *testing.T) {
	t.Parallel()
	rec := &jobstore.JobRecord{
		JobID: "dlg_task",
		Type:  "delegate",
		Task:  "  spaced task  ",
	}
	out := renderDelegateJobTranscript(rec, "output", 10, 0)
	if !strings.Contains(out, "task: spaced task") {
		t.Fatalf("expected trimmed task, got: %s", out)
	}
}

// ---------------------------------------------------------------------------
// parseReadSessionTranscriptArgs: whitespace trimming (transcript source with format)
// ---------------------------------------------------------------------------

func TestBoundReadMarkdownEnvelopeWithHintExpansionContentTrimOK(t *testing.T) {
	t.Parallel()
	// Expansion is present, content + expansion exceeds cap,
	// but content trim alone brings it under cap
	env := MarkdownEnvelope{
		Content: strings.Repeat("x", HardCapChars/2),
		Expansion: &TurnExpansion{
			ExpandTurn:  0,
			OffsetBytes: 0,
			TotalBytes:  5,
			Encoding:    "utf8",
			Data:        "hello",
		},
	}
	// Content is small enough that it fits with the expansion
	out, err := boundReadMarkdownEnvelopeWithHint(env, "hint")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Expansion == nil {
		t.Fatalf("expansion should be preserved")
	}
}

// ---------------------------------------------------------------------------
// largestTranscriptExpansionPrefix: binary search with multiple candidates
// ---------------------------------------------------------------------------

func TestLargestFittingTranscriptPrefixNoFit(t *testing.T) {
	t.Parallel()
	// Very small limit, nothing fits
	env := MarkdownEnvelope{
		Expansion: &TurnExpansion{ExpandTurn: 0, OffsetBytes: 0, TotalBytes: 100},
	}
	n, err := largestFittingTranscriptPrefix(env, []byte("hello world"), []int{5, 10}, 50)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if n != 0 {
		t.Fatalf("n = %d, want 0 when no candidate fits", n)
	}
}

// ---------------------------------------------------------------------------
// fmt: ensure readMarkdownPage hint spliceAfterHeader is exercised
// ---------------------------------------------------------------------------

func TestSpliceRangeWarningEmptyContent(t *testing.T) {
	t.Parallel()
	out := spliceRangeWarning("", "warning text")
	if !strings.Contains(out, "range warning") {
		t.Fatalf("expected warning even with empty content: %q", out)
	}
}

// ---------------------------------------------------------------------------
// full integration: boundReadMarkdownEnvelopeWithHint with base64 expansion
// ---------------------------------------------------------------------------

func TestBoundReadMarkdownEnvelopeWithHintBase64Expansion(t *testing.T) {
	t.Parallel()
	// Create expansion with base64 encoding containing non-utf8 data
	raw := []byte{0xff, 0xfe, 0x00, 0x01, 0x02}
	encoded := base64.StdEncoding.EncodeToString(raw)
	env := MarkdownEnvelope{
		Content: "short",
		Expansion: &TurnExpansion{
			ExpandTurn:     0,
			OffsetBytes:    0,
			TotalBytes:     len(raw),
			Encoding:       "base64",
			Data:           encoded,
			Representation: transcriptV2JSONLRepresentation,
		},
	}
	out, err := boundReadMarkdownEnvelopeWithHint(env, "hint")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if out.Expansion == nil {
		t.Fatalf("expansion should be preserved")
	}
}

// ---------------------------------------------------------------------------
// transcriptEnvelopeWithExpansionBytes: continuation at exact boundary
// ---------------------------------------------------------------------------

func TestTranscriptEnvelopeWithExpansionBytesExactBoundary(t *testing.T) {
	t.Parallel()
	data := []byte("hello")
	env := MarkdownEnvelope{
		Expansion: &TurnExpansion{
			ExpandTurn:  0,
			OffsetBytes: 0,
			TotalBytes:  5,
		},
	}
	result := transcriptEnvelopeWithExpansionBytes(env, data)
	if result.Continuation != nil {
		t.Fatalf("expected nil continuation when offset+data == total")
	}
}

var _ = fmt.Sprintf

// TestApiLogResultTranscriptPlaceholder_LegacyBucketCarriesCallTranscriptRef
// asserts that when the result's transcript_ref is empty (legacy-bucket bare-ID
// read, where refFor returns ""), the re_read handle falls back to the original
// call's transcript_ref. Without this, the handle has source=api_log and no
// transcript_ref, which resolves to the CURRENT session — a different session
// from the one the model just read.
