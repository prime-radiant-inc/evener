package transcriptview

import (
	"testing"

	"primeradiant.com/evener/llm"
)

func TestS3Cov_ToolResultStateOrContent(t *testing.T) {
	t.Parallel()
	if got := toolResultStateOrContent(nil); got != "" {
		t.Fatalf("nil => %q", got)
	}
	// ToolState wins over Content when present.
	r := &llm.ToolResultData{ToolState: []byte(`{"state":1}`), Content: "content"}
	if got := toolResultStateOrContent(r); got != `{"state":1}` {
		t.Fatalf("state => %q", got)
	}
	// Falls back to Content when no state.
	if got := toolResultStateOrContent(&llm.ToolResultData{Content: "body"}); got != "body" {
		t.Fatalf("content => %q", got)
	}
}

func TestS3Cov_ExtractJobResult(t *testing.T) {
	t.Parallel()
	info, ok := extractJobResult(`{"job_id":"J1","status":"completed","transcript_ref":"local:x"}`)
	if !ok || info.jobID != "J1" || info.status != "completed" || info.transcriptRef != "local:x" {
		t.Fatalf("extract => %+v ok=%v", info, ok)
	}
	if _, ok := extractJobResult(`not json`); ok {
		t.Fatal("non-json should be false")
	}
	if _, ok := extractJobResult(`{"status":"x"}`); ok {
		t.Fatal("no job id nor ref should be false")
	}
}
