package transcriptindex

import (
	"os"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/transcript"
)

// TestIndexServesAnyRecordTheWriterCanWrite pins the writer/reader contract
// for the index: the transcript writer never refuses a turn, so the index must
// cover, serve, and reopen over a record wider than any budget a transcript
// reader has used. The wide record is the last assistant turn, so the reopened
// index adopts a persisted position as wide as the record.
func TestIndexServesAnyRecordTheWriterCanWrite(t *testing.T) {
	const width = 129 << 20
	header := transcript.Header{SessionID: "th_record_width", CreatedAt: fixtureClock, ProfileID: "openai", Model: "gpt-test"}
	path := writeFixture(t, fixture{header: header, lines: []fixtureLine{
		entryLine(user("question")),
		entryLine(assistant(text(strings.Repeat("a", width)))),
	}})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()

	x, err := Open(path, dir)
	if err != nil {
		t.Fatalf("Open over a %d-byte record: %v", width, err)
	}
	window, err := x.Latest(40)
	if err != nil {
		t.Fatalf("Latest: %v", err)
	}
	if window.Length != info.Size() {
		t.Fatalf("index covers %d of the transcript's %d bytes, want all of it", window.Length, info.Size())
	}
	wideServed := false
	for _, candidate := range window.Candidates {
		wideServed = wideServed || len(candidate.Item.Text) == width
	}
	if !wideServed {
		t.Fatalf("Latest returned %d candidates, want the wide assistant item intact", len(window.Candidates))
	}
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}

	reopened := openIndex(t, path, dir)
	if _, err := reopened.Latest(40); err != nil {
		t.Fatalf("Latest after reopen: %v", err)
	}
	if reopened.rebuilds != 0 {
		t.Fatalf("reopening rebuilt the index (%d builds), want the persisted build adopted", reopened.rebuilds)
	}
}
