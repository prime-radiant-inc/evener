package transcriptindex

import (
	"bytes"
	"encoding/json"
	"os"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appitempaging"
	"primeradiant.com/evener/llm"
)

// missingOuterBraceWrite is an ordinary write_file call missing one outer brace.
const missingOuterBraceWrite = `{"file_path":"notes.txt","content":"hello"`

func writeFileFixture(raw string, settlement *llm.ContentPart) fixture {
	input := opens("turn_w", schema.TurnSpanExecution, user("write notes"))
	invocation := inTurn("turn_w", assistant(callRaw("write_1", "write_file", raw)))
	lines := []fixtureLine{entryLine(input), entryLine(invocation)}
	if settlement != nil {
		lines = append(lines, entryLine(inTurn("turn_w", results(*settlement))))
	}
	return fixture{header: transcript.Header{SessionID: "write"}, lines: lines}
}

func writeItem(t testing.TB, candidates []appitempaging.TranscriptItemCandidate) appwire.ThreadItem {
	t.Helper()
	for _, candidate := range candidates {
		if candidate.Item.CallID == "write_1" {
			return candidate.Item
		}
	}
	t.Fatal("no item for write_1")
	return appwire.ThreadItem{}
}

// writtenSourceOf is the parse writtenSource (bodies.tsx) performs on
// argumentsJson: a content string is a source, anything else a receipt.
func writtenSourceOf(t testing.TB, item appwire.ThreadItem) (path, content string, ok bool) {
	t.Helper()
	var args struct {
		FilePath string  `json:"file_path"`
		Content  *string `json:"content"`
	}
	if err := json.Unmarshal([]byte(item.ArgumentsJSON), &args); err != nil || args.Content == nil {
		return "", "", false
	}
	return args.FilePath, *args.Content, true
}

func TestWriteFileSourceAppearsWhenTheResultIsAppended(t *testing.T) {
	fx := writeFileFixture(missingOuterBraceWrite, new(result("write_1", "write_file", "wrote 5 bytes to notes.txt")))
	path, lines := writeHeaderOnly(t, fx)
	appendBytes(t, path, lines[0])
	appendBytes(t, path, lines[1])
	x := openIndex(t, path, t.TempDir())
	catchUp(t, x)
	window, err := x.Latest(10)
	if err != nil {
		t.Fatal(err)
	}
	if running := writeItem(t, window.Candidates); running.Status != appwire.TurnStatusInProgress || running.ArgumentsJSON != missingOuterBraceWrite {
		t.Fatalf("in-progress write = %s", dump(running))
	}
	appendBytes(t, path, lines[2])
	catchUp(t, x)
	window, err = x.Latest(10)
	if err != nil {
		t.Fatal(err)
	}
	assertAllCandidates(t, x, path)
	settled := writeItem(t, window.Candidates)
	if path, content, ok := writtenSourceOf(t, settled); settled.Status != appwire.TurnStatusCompleted || !ok || path != "notes.txt" || content != "hello" {
		t.Fatalf("appended settled write = %s", dump(settled))
	}
	onDisk, err := os.ReadFile(path)
	if err != nil || !bytes.Contains(onDisk, lines[1]) {
		t.Fatalf("recorded invocation line changed on disk: %v", err)
	}
}

func TestWriteFileArgumentsStayFaithfulOutsideRecoverableSuccess(t *testing.T) {
	failed := result("write_1", "write_file", "permission denied")
	failed.ToolResult.IsError = true
	success := result("write_1", "write_file", "wrote 0 bytes to notes.txt")
	for _, tc := range []struct {
		name       string
		raw        string
		settlement *llm.ContentPart
		interrupt  bool
		wantStatus string
		wantSource bool
	}{
		{"failed", missingOuterBraceWrite, &failed, false, appwire.TurnStatusFailed, false},
		{"in progress", missingOuterBraceWrite, nil, false, appwire.TurnStatusInProgress, false},
		{"interrupted", missingOuterBraceWrite, nil, true, appwire.TurnStatusInterrupted, false},
		{"missing content", `{"file_path":"notes.txt"`, &success, false, appwire.TurnStatusCompleted, false},
		{"valid empty", `{"file_path":"notes.txt","content":""}`, &success, false, appwire.TurnStatusCompleted, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := writeFileFixture(tc.raw, tc.settlement)
			if tc.interrupt {
				fx.lines = append(fx.lines, entryLine(completion("turn_w", schema.TurnInterrupted, 4, 10)))
			}
			item := writeItem(t, indexedCandidates(t, fx, -1))
			_, content, ok := writtenSourceOf(t, item)
			if item.Status != tc.wantStatus || item.ArgumentsJSON != tc.raw || ok != tc.wantSource || content == "hello" {
				t.Fatalf("status %s, argumentsJson %q show source %q ok %v; want %s, %q, source %v",
					item.Status, item.ArgumentsJSON, content, ok, tc.wantStatus, tc.raw, tc.wantSource)
			}
		})
	}
}
