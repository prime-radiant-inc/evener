package transcriptview

import (
	"encoding/json"
	"strings"
	"testing"
)

// A long earlier result can't push the reply's ref out of a condensed card:
// the card is truncated, and the ref is still on it, ahead of the elision.
func TestJobResultBodyKeepsRefAheadOfLongEarlierResults(t *testing.T) {
	t.Parallel()
	childRef := "local:child-ref"
	longOutput, err := json.Marshal(makeNumberedLines(resultBodyWholeMax + 100))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	raw := `{"delegate_id":"dlg_1","type":"delegate","status":"completed","action":"completed","transcript_ref":"` + childRef + `","output":"second","earlier_results":[{"delegate_id":"dlg_1","status":"failed","output":` + string(longOutput) + `}]}`
	out := renderToolCardForResult("delegate_send", "call_send", raw)
	// The condensed card's status line, not the fallback's delegate_send text.
	if !strings.Contains(out, "job_id=dlg_1 status=completed transcript_ref="+childRef) {
		t.Fatalf("want the condensed job-result card, got:\n%s", out)
	}
	refIdx, elideIdx := strings.Index(out, childRef), strings.Index(out, "lines elided")
	if elideIdx < 0 || refIdx < 0 || refIdx > elideIdx {
		t.Fatalf("ref at %d, elision at %d: want a truncated card with the ref ahead of the elision:\n%s", refIdx, elideIdx, out)
	}
}

// Several earlier results are numbered oldest first, each ahead of the next,
// and the reply's own output follows the latest-result label.
func TestJobResultBodyNumbersSeveralEarlierResults(t *testing.T) {
	t.Parallel()
	raw := `{"delegate_id":"dlg_1","status":"completed","output":"OUT-3","earlier_results":[{"delegate_id":"dlg_1","status":"failed","output":"OUT-1"},{"delegate_id":"dlg_1","status":"stopped","output":"OUT-2"}]}`
	body, ok := jobResultBody(raw)
	if !ok {
		t.Fatalf("jobResultBody(%s) fell back", raw)
	}
	assertOrdered(t, "jobResultBody", body, "status=completed",
		"earlier result 1 of 2", "status=failed", "OUT-1",
		"earlier result 2 of 2", "status=stopped", "OUT-2",
		"latest result:", "OUT-3")
}

// An update a delegate_send reply carries ahead of its result settled
// nothing, so its block in the transcript claims no status (an empty field
// reads "(none)", as job_id and transcript_ref do): the metadata line says it
// is an update and its message follows.
func TestJobResultBodyRendersAnEarlierUpdateWithoutAStatus(t *testing.T) {
	t.Parallel()
	raw := `{"delegate_id":"dlg_1","type":"delegate","action":"completed","status":"completed","running_in_background":false,"truncated":false,"output":"done","earlier_results":[{"delegate_id":"dlg_1","type":"delegate","action":"update","status":"","running_in_background":false,"truncated":false,"output":"which table?"}]}`
	body, ok := jobResultBody(raw)
	if !ok {
		t.Fatalf("jobResultBody(%s) fell back", raw)
	}
	want := "job_id=dlg_1 status=completed transcript_ref=(none)\n" +
		"metadata: delegate_id=dlg_1 type=delegate action=completed running_in_background=false truncated=false\n" +
		"earlier result 1 of 1, not delivered before:\n" +
		"job_id=dlg_1 status=(none) transcript_ref=(none)\n" +
		"metadata: delegate_id=dlg_1 type=delegate action=update running_in_background=false truncated=false\n" +
		"which table?\n" +
		"latest result:\n" +
		"done\n"
	if body != want {
		t.Fatalf("body =\n%s\nwant\n%s", body, want)
	}
}
