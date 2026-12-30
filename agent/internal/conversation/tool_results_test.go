package conversation

import (
	"encoding/json"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

func TestProjectToolResultsForTranscriptNoProjection(t *testing.T) {
	t.Parallel()
	calls := []llm.ToolCallData{{Name: "read_file", Arguments: json.RawMessage(`{}`)}}
	results := []tool.ExecResult{{ToolName: "read_file", Output: `{"content":"hello"}`}}
	parts := []llm.ContentPart{{ToolResult: &llm.ToolResultData{Content: "original"}}}
	out := ProjectToolResultsForTranscript(calls, results, parts)
	// No API log results, so parts should be returned unchanged (same backing)
	if &out[0] != &parts[0] {
		t.Fatal("parts were copied although no result needed projecting")
	}
	if content, ok := out[0].ToolResult.Content.(string); !ok || content != "original" {
		t.Fatalf("content should be unchanged, got %v", out[0].ToolResult.Content)
	}
}

func TestProjectToolResultsForTranscriptWithProjection(t *testing.T) {
	t.Parallel()
	const output = `{"source":"api_log","transcript_ref":"local:abc","attempt":{"attempt_id":"att_1"},"private":"PRIVATE_BODY"}`
	calls := []llm.ToolCallData{
		{Name: "read_file"},
		{Name: "read_session_transcript", Arguments: json.RawMessage(`{"source":"api_log","transcript_ref":"local:other"}`)},
	}
	results := []tool.ExecResult{{ToolName: "read_file"}, {ToolName: calls[1].Name, Output: output}}
	keys := []string{"key"}
	parts := []llm.ContentPart{
		{ToolResult: &llm.ToolResultData{Content: "public"}, SchemaDisclosureKeys: &keys},
		{ToolResult: &llm.ToolResultData{Content: output, DurationMS: 37}, SchemaDisclosureKeys: &keys},
	}
	out := ProjectToolResultsForTranscript(calls, results, parts)
	if out[0].ToolResult != parts[0].ToolResult || out[0].SchemaDisclosureKeys != &keys {
		t.Fatal("projection changed an unrelated result")
	}
	if parts[1].ToolResult.Content != output || parts[1].SchemaDisclosureKeys != &keys || results[1].Output != output {
		t.Fatal("projection changed live evidence or disclosure metadata")
	}
	const want = `{"source":"api_log","private_evidence_omitted":true,"re_read":{"tool":"read_session_transcript","transcript_ref":"local:abc","source":"api_log","attempt_id":"att_1"}}`
	if out[1].ToolResult.Content != want || out[1].ToolResult.DurationMS != 37 || out[1].SchemaDisclosureKeys != nil {
		t.Fatalf("projected part = %+v, result = %+v", out[1], out[1].ToolResult)
	}
}

func TestProjectToolResultsForTranscriptInvalidUnknownCallPreservesDiagnostic(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args func() []byte
	}{
		{
			name: "invalid UTF-8",
			args: func() []byte {
				args := append([]byte(`{"source":"api_log","hint":"`), 0xff)
				return append(args, []byte(`"}`)...)
			},
		},
		{
			name: "over limit",
			args: func() []byte {
				base := `{"source":"api_log"}`
				return []byte(base + strings.Repeat(" ", tool.MaxToolArgumentBytes+1-len(base)))
			},
		},
		{
			name: "numeric overflow",
			args: func() []byte {
				return []byte(`{"source":"api_log","overflow":1e1000}`)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const diagnostic = "DIAGNOSTIC_SENTINEL\n"
			calls := []llm.ToolCallData{{Name: "read_session_transcript", Arguments: tc.args()}}
			results := []tool.ExecResult{{ToolName: "read_session_transcript", Output: diagnostic, FullOutput: diagnostic, IsError: true, PrevalOnly: true}}
			parts := []llm.ContentPart{{ToolResult: &llm.ToolResultData{Content: diagnostic}}}

			out := ProjectToolResultsForTranscript(calls, results, parts)
			content, ok := out[0].ToolResult.Content.(string)
			if !ok || content != diagnostic || &out[0] != &parts[0] {
				t.Fatalf("projected raw-rejected diagnostic = %#v, want exact %q", out[0].ToolResult.Content, diagnostic)
			}
		})
	}
}

func TestProjectToolResultsForTranscriptResultIdentitySurvivesCallDecodeError(t *testing.T) {
	t.Parallel()
	const resultJSON = `{"source":"api_log","transcript_ref":"local:abc","attempt":{"attempt_id":"att_1"}}`
	calls := []llm.ToolCallData{{Name: "read_session_transcript", Arguments: json.RawMessage(`{"source":"api_log","overflow":1e1000}`)}}
	results := []tool.ExecResult{{ToolName: "read_session_transcript", Output: resultJSON, PrevalOnly: true}}
	parts := []llm.ContentPart{{ToolResult: &llm.ToolResultData{Content: "original"}}}

	out := ProjectToolResultsForTranscript(calls, results, parts)
	content, ok := out[0].ToolResult.Content.(string)
	if !ok || content == "original" || !strings.Contains(content, `"att_1"`) {
		t.Fatalf("independently identified API-log result = %#v, want projected result placeholder", out[0].ToolResult.Content)
	}
}

func TestProjectToolResultsForTranscriptNilToolResult(t *testing.T) {
	t.Parallel()
	calls := []llm.ToolCallData{{Name: "read_session_transcript", Arguments: json.RawMessage(`{"source":"api_log"}`)}}
	results := []tool.ExecResult{{ToolName: "read_session_transcript", Output: `{"source":"api_log"}`}}
	parts := []llm.ContentPart{{ToolResult: nil}}
	out := ProjectToolResultsForTranscript(calls, results, parts)
	if out[0].ToolResult != nil {
		t.Fatalf("nil ToolResult should be preserved")
	}
}

func TestProjectToolResultsForTranscriptIndexOutOfRange(t *testing.T) {
	t.Parallel()
	// More parts than calls/results — extra parts should be preserved
	parts := []llm.ContentPart{
		{ToolResult: &llm.ToolResultData{Content: "first"}},
		{ToolResult: &llm.ToolResultData{Content: "second"}},
	}
	out := ProjectToolResultsForTranscript(nil, nil, parts)
	if out[1].ToolResult.Content != "second" {
		t.Fatalf("second part should be unchanged")
	}
}

func TestApiLogResultTranscriptPlaceholderNotAPILog(t *testing.T) {
	t.Parallel()
	call := llm.ToolCallData{Name: "read_file", Arguments: json.RawMessage(`{}`)}
	result := tool.ExecResult{ToolName: "read_file", Output: `{"content":"hello"}`}
	_, ok := apiLogResultTranscriptPlaceholder(call, result)
	if ok {
		t.Fatalf("expected ok=false for non-api_log result")
	}
}

func TestApiLogResultTranscriptPlaceholderCallIsAPILog(t *testing.T) {
	t.Parallel()
	call := llm.ToolCallData{
		Name:      "read_session_transcript",
		Arguments: json.RawMessage(`{"source":"api_log"}`),
	}
	result := tool.ExecResult{ToolName: "read_session_transcript", Output: `{"source":"transcript"}`}
	placeholder, ok := apiLogResultTranscriptPlaceholder(call, result)
	const want = `{"source":"api_log","private_evidence_omitted":true,"re_read":{"tool":"read_session_transcript","source":"api_log"}}`
	if !ok || placeholder != want {
		t.Fatalf("call-only placeholder = %q, %t", placeholder, ok)
	}
}

func TestApiLogResultTranscriptPlaceholderCallWithAttemptID(t *testing.T) {
	t.Parallel()
	call := llm.ToolCallData{
		Name:      "other_tool",
		Arguments: json.RawMessage(`{"attempt_id":"att_123"}`),
	}
	result := tool.ExecResult{ToolName: "read_session_transcript", Output: `{"source":"transcript"}`}
	_, ok := apiLogResultTranscriptPlaceholder(call, result)
	if !ok {
		t.Fatalf("expected ok=true for call with attempt_id")
	}
}

func TestApiLogResultTranscriptPlaceholderResultIsAPILog(t *testing.T) {
	t.Parallel()
	resultJSON := `{"source":"api_log","transcript_ref":"local:abc","attempt":{"attempt_id":"att_1"}}`
	call := llm.ToolCallData{Name: "other", Arguments: json.RawMessage(`{}`)}
	result := tool.ExecResult{ToolName: "read_session_transcript", Output: resultJSON}
	placeholder, ok := apiLogResultTranscriptPlaceholder(call, result)
	if !ok {
		t.Fatalf("expected ok=true")
	}
	if !strings.Contains(placeholder, "att_1") {
		t.Fatalf("expected attempt_id in placeholder: %q", placeholder)
	}
}

func TestApiLogResultTranscriptPlaceholderResultWithBody(t *testing.T) {
	t.Parallel()
	resultJSON := `{"source":"api_log","transcript_ref":"local:abc","attempt":{"attempt_id":"att_1"},"body":{"body":"data","offset_bytes":10}}`
	call := llm.ToolCallData{Name: "x", Arguments: json.RawMessage(`{}`)}
	result := tool.ExecResult{ToolName: "read_session_transcript", Output: resultJSON}
	placeholder, ok := apiLogResultTranscriptPlaceholder(call, result)
	if !ok {
		t.Fatalf("expected ok=true")
	}
	if !strings.Contains(placeholder, "data") {
		t.Fatalf("expected body data in placeholder: %q", placeholder)
	}
}

func TestApiLogResultTranscriptPlaceholderResultWithContinuation(t *testing.T) {
	t.Parallel()
	resultJSON := `{"source":"api_log","transcript_ref":"local:abc","attempt":{"attempt_id":"att_1"},"continuation":{"attempt_id":"att_2","body":"cont","offset_bytes":81}}`
	call := llm.ToolCallData{Name: "x", Arguments: json.RawMessage(`{}`)}
	result := tool.ExecResult{ToolName: "read_session_transcript", Output: resultJSON}
	placeholder, ok := apiLogResultTranscriptPlaceholder(call, result)
	const want = `{"source":"api_log","private_evidence_omitted":true,"re_read":{"tool":"read_session_transcript","transcript_ref":"local:abc","source":"api_log","attempt_id":"att_1"},"continuation":{"tool":"read_session_transcript","transcript_ref":"local:abc","source":"api_log","attempt_id":"att_2","body":"cont","offset_bytes":81}}`
	if !ok || placeholder != want {
		t.Fatalf("continuation placeholder = %q, %t", placeholder, ok)
	}
}

func TestAPILogTranscriptPlaceholderJSON(t *testing.T) {
	t.Parallel()
	p := apiLogTranscriptPlaceholder{
		Source:                 APILogSource,
		PrivateEvidenceOmitted: true,
		ReRead: apiLogTranscriptReadHandle{
			Tool:          "read_session_transcript",
			TranscriptRef: "local:abc",
			Source:        APILogSource,
			AttemptID:     "att_1",
		},
	}
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(data)
	if !strings.Contains(s, "api_log") {
		t.Fatalf("expected source in json: %s", s)
	}
	if !strings.Contains(s, "private_evidence_omitted") {
		t.Fatalf("expected private_evidence_omitted in json")
	}
}

func TestAPILogTranscriptReadHandleJSON(t *testing.T) {
	t.Parallel()
	h := apiLogTranscriptReadHandle{
		Tool:        "read_session_transcript",
		Source:      APILogSource,
		AttemptID:   "att_1",
		Body:        "request",
		OffsetBytes: 100,
	}
	data, err := json.Marshal(h)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if string(data) != `{"tool":"read_session_transcript","source":"api_log","attempt_id":"att_1","body":"request","offset_bytes":100}` {
		t.Fatalf("read handle = %s", data)
	}
}

func TestAPILogTranscriptResultIdentity(t *testing.T) {
	t.Parallel()
	raw := `{"transcript_ref":"local:abc","source":"api_log","attempt":{"attempt_id":"att_1"},"body":{"body":"data","offset_bytes":5},"continuation":{"attempt_id":"att_2"}}`
	var id apiLogTranscriptResultIdentity
	if err := json.Unmarshal([]byte(raw), &id); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if id.TranscriptRef != "local:abc" {
		t.Fatalf("ref = %q", id.TranscriptRef)
	}
	if id.Attempt.AttemptID != "att_1" {
		t.Fatalf("attempt_id = %q", id.Attempt.AttemptID)
	}
	if id.Body == nil || id.Body.Body != "data" || id.Body.OffsetBytes != 5 {
		t.Fatalf("body = %v", id.Body)
	}
	if id.Continuation == nil || id.Continuation.AttemptID != "att_2" {
		t.Fatalf("continuation = %v", id.Continuation)
	}
}

func TestAPILogTranscriptPlaceholderMaxBytes(t *testing.T) {
	t.Parallel()
	const prefix = `{"source":"api_log","private_evidence_omitted":true,"re_read":{"tool":"read_session_transcript","transcript_ref":"local:abc","source":"api_log"`
	const key = `,"attempt_id":"`
	const suffix = `"}}`
	id := strings.Repeat("x", 1024-len(prefix+key+suffix))
	call := llm.ToolCallData{Name: "read_session_transcript"}
	for _, tc := range []struct{ id, want string }{
		{id, prefix + key + id + suffix},
		{id + "x", prefix + `}}`},
	} {
		result := tool.ExecResult{Output: `{"source":"api_log","transcript_ref":"local:abc","attempt":{"attempt_id":"` + tc.id + `"}}`}
		if got, ok := apiLogResultTranscriptPlaceholder(call, result); !ok || got != tc.want {
			t.Fatalf("attempt length %d: placeholder = %q, %t", len(tc.id), got, ok)
		}
	}
}

func TestAPILogBodyContinuationType(t *testing.T) {
	t.Parallel()
	var identity apiLogTranscriptResultIdentity
	if err := json.Unmarshal([]byte(`{"continuation":null}`), &identity); err != nil || identity.Continuation != nil {
		t.Fatalf("null continuation = %+v, %v", identity.Continuation, err)
	}
}

func TestAPILogTranscriptReadHandleWithBody(t *testing.T) {
	t.Parallel()
	result := tool.ExecResult{ToolName: "read_session_transcript", Output: `{"source":"api_log","attempt":{"attempt_id":"att_1"},"body":{"body":"response","offset_bytes":50,"content":"PRIVATE"}}`}
	placeholder, ok := apiLogResultTranscriptPlaceholder(llm.ToolCallData{}, result)
	const want = `{"source":"api_log","private_evidence_omitted":true,"re_read":{"tool":"read_session_transcript","source":"api_log","attempt_id":"att_1","body":"response","offset_bytes":50}}`
	if !ok || placeholder != want {
		t.Fatalf("body placeholder = %q, %t", placeholder, ok)
	}
}

func TestApiLogResultTranscriptPlaceholder_LegacyBucketCarriesCallTranscriptRef(t *testing.T) {
	t.Parallel()
	call := llm.ToolCallData{
		Name:      "read_session_transcript",
		Arguments: json.RawMessage(`{"transcript_ref":"02wMz5Txv5aIxgf9yVdd0N","source":"api_log"}`),
	}
	// Result from a legacy-bucket read: ref is empty because refFor returns ""
	// for grammar-incompatible bucket names.
	resultJSON := `{"source":"api_log","transcript_ref":"","attempt":{"attempt_id":"att_1"}}`
	result := tool.ExecResult{ToolName: "read_session_transcript", Output: resultJSON}

	placeholder, ok := apiLogResultTranscriptPlaceholder(call, result)
	if !ok {
		t.Fatalf("expected ok=true for api_log result with empty transcript_ref")
	}
	// The placeholder must carry the original call's transcript_ref so the
	// re_read handle resolves to the SAME session the model just read.
	if !strings.Contains(placeholder, "02wMz5Txv5aIxgf9yVdd0N") {
		t.Fatalf("re_read handle lost the transcript_ref for legacy-bucket api_log read; placeholder does not carry the bare session ID, so it resolves to the CURRENT session:\n%s", placeholder)
	}
}

func TestApiLogResultTranscriptPlaceholder_SizeOverflowPreservesFallbackRef(t *testing.T) {
	t.Parallel()
	sid := "02wMz5Txv5aIxgf9yVdd0N"
	call := llm.ToolCallData{
		Name:      "read_session_transcript",
		Arguments: json.RawMessage(`{"transcript_ref":"` + sid + `","source":"api_log"}`),
	}
	// Result with a large body that exceeds 1 KiB when encoded.
	largeBody := strings.Repeat("x", 1200)
	resultJSON := `{"source":"api_log","transcript_ref":"","attempt":{"attempt_id":"att_1"},"body":{"body":"` + largeBody + `","offset_bytes":0}}`
	result := tool.ExecResult{ToolName: "read_session_transcript", Output: resultJSON}

	placeholder, ok := apiLogResultTranscriptPlaceholder(call, result)
	want := `{"source":"api_log","private_evidence_omitted":true,"re_read":{"tool":"read_session_transcript","transcript_ref":"` + sid + `","source":"api_log","attempt_id":"att_1"}}`
	if !ok || placeholder != want {
		t.Fatalf("size-overflow placeholder = %q, %t", placeholder, ok)
	}
}

// Tool timing is history: each TOOL_RESULTS part keeps its DurationMS in the
// persisted form the transcript records.
func TestPersistedToolResultsKeepTheirDuration(t *testing.T) {
	t.Parallel()
	calls := []llm.ToolCallData{{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{}`)}}
	parts := []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1", Name: "read_file", Content: "ok", DurationMS: 37}}}
	persisted := ProjectToolResultsForTranscript(calls, nil, parts)
	if persisted[0].ToolResult.DurationMS != 37 {
		t.Fatalf("persisted duration = %d, want 37", persisted[0].ToolResult.DurationMS)
	}
}
