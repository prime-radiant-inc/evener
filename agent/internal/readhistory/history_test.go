package readhistory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/filetool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/llm"
)

func testStamp(size int64) Stamp {
	return Stamp{Size: size, ModTime: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)}
}

func hashOf(s string) [sha256.Size]byte { return sha256.Sum256([]byte(s)) }

func textRead(start, end int, content string) Read {
	return Read{StartLine: start, EndLine: end, Content: hashOf(content)}
}

// firstRead records read at turn 7 against a stamp and fails when the history
// reports it as a repeat.
func firstRead(t *testing.T, h *History, path string, read Read) {
	t.Helper()
	if unchanged, note := h.NoteRead(path, testStamp(10), 7, read); unchanged != nil || note != "" {
		t.Fatalf("first read reported a repeat: turn=%v note=%q", unchanged, note)
	}
}

// A read is a repeat only when an earlier span covers its range from a file
// whose stamp still matches. A subset of a span is covered regardless of its
// bytes; an exact range is covered only when its bytes match, because those
// are the bytes the model already holds.
func TestNoteReadMarksOnlyCoveredRangesFromTheSameFileState(t *testing.T) {
	t.Parallel()
	var h History
	const path = "/w/notes.txt"
	firstRead(t, &h, path, textRead(1, 10, "whole"))

	unchanged, note := h.NoteRead(path, testStamp(10), 9, textRead(2, 4, "subset"))
	if unchanged == nil || *unchanged != 7 {
		t.Fatalf("subset read: unchanged turn %v, want the first read's turn 7", unchanged)
	}
	if note == "" {
		t.Fatal("a covered read carries a repeat note")
	}

	// An exact repeat of the range with the same bytes is covered.
	if unchanged, _ := h.NoteRead(path, testStamp(10), 9, textRead(1, 10, "whole")); unchanged == nil || *unchanged != 7 {
		t.Fatalf("exact repeat of the same bytes: unchanged turn %v, want 7", unchanged)
	}
	// The same range with different bytes under the same stamp is fresh: an
	// atomic same-size, same-mtime rewrite changed what the model would see.
	if unchanged, _ := h.NoteRead(path, testStamp(10), 9, textRead(1, 10, "rewritten")); unchanged != nil {
		t.Fatal("an exact range whose bytes changed must not be a repeat")
	}
	// A different size or mtime means the file changed on disk, so every span
	// recorded against the old state is stale, even for a subset range.
	changed := testStamp(11)
	if unchanged, _ := h.NoteRead(path, changed, 9, textRead(2, 4, "subset")); unchanged != nil {
		t.Fatal("a subset read after the file changed on disk must not be a repeat")
	}
	if unchanged, _ := h.NoteRead(path, changed, 11, textRead(2, 4, "subset")); unchanged == nil || *unchanged != 9 {
		t.Fatalf("re-read in the new file state: unchanged turn %v, want the first read in that state's turn 9", unchanged)
	}
}

// Adjacent and overlapping text spans coalesce into one union, so a read
// crossing their boundary is covered and is attributed to the earliest read.
func TestNoteReadCoalescesAdjacentSpansToTheEarliestTurn(t *testing.T) {
	t.Parallel()
	var h History
	const path = "/w/log.txt"
	firstRead(t, &h, path, textRead(1, 5, "head"))
	if _, note := h.NoteRead(path, testStamp(10), 8, textRead(6, 10, "tail")); note != "" {
		t.Fatalf("second read adjacent to the first recorded a repeat: %q", note)
	}
	unchanged, _ := h.NoteRead(path, testStamp(10), 12, textRead(4, 7, "middle"))
	if unchanged == nil || *unchanged != 7 {
		t.Fatalf("read crossing the coalesced boundary: unchanged turn %v, want 7", unchanged)
	}
}

// Media reads carry no line range. A PDF page selector is covered by the same
// selector from the same file state; a whole-document media read is covered
// only when its bytes match.
func TestNoteReadCoversMediaReadsByPagesOrBytes(t *testing.T) {
	t.Parallel()
	t.Run("pdf-pages", func(t *testing.T) {
		t.Parallel()
		var h History
		const path = "/w/doc.pdf"
		firstRead(t, &h, path, Read{Pages: "1-2", Content: hashOf("sliced-a")})
		unchanged, _ := h.NoteRead(path, testStamp(10), 9, Read{Pages: "1-2", Content: hashOf("sliced-b")})
		if unchanged == nil || *unchanged != 7 {
			t.Fatalf("same pages from the same file state: unchanged turn %v, want 7", unchanged)
		}
		if unchanged, _ := h.NoteRead(path, testStamp(10), 9, Read{Pages: "3"}); unchanged != nil {
			t.Fatal("a page range never read must not be a repeat")
		}
	})
	t.Run("whole-bytes", func(t *testing.T) {
		t.Parallel()
		var h History
		const path = "/w/pixel.png"
		firstRead(t, &h, path, Read{Content: hashOf("red")})
		unchanged, _ := h.NoteRead(path, testStamp(10), 9, Read{Content: hashOf("red")})
		if unchanged == nil || *unchanged != 7 {
			t.Fatalf("same media bytes: unchanged turn %v, want 7", unchanged)
		}
		if unchanged, _ := h.NoteRead(path, testStamp(10), 9, Read{Content: hashOf("blue")}); unchanged != nil {
			t.Fatal("different media bytes under the same stamp must not be a repeat")
		}
	})
}

// The repeat note strengthens once a span has been repeated three times.
func TestNoteReadNoteStrengthensAfterThreeRepeats(t *testing.T) {
	t.Parallel()
	var h History
	const path = "/w/notes.txt"
	firstRead(t, &h, path, textRead(1, 3, "whole"))
	var notes []string
	for i := range 4 {
		_, note := h.NoteRead(path, testStamp(10), 8, textRead(1, 3, "whole"))
		if note == "" {
			t.Fatalf("repeat %d carries no note", i+1)
		}
		notes = append(notes, note)
	}
	if notes[0] != notes[1] {
		t.Fatal("the first two repeats of one span carry the same note")
	}
	if notes[2] == notes[1] || notes[3] == notes[2] {
		t.Fatal("from the third repeat on the note must strengthen with the count")
	}
}

// A path keeps at most a bounded number of spans, dropping the oldest.
func TestNoteReadCapsSpansPerPathDroppingTheOldest(t *testing.T) {
	t.Parallel()
	var h History
	const path = "/w/pixel.png"
	for i := range maxSpansPerPath + 1 {
		firstRead(t, &h, path, Read{Content: hashOf(fmt.Sprintf("image-%d", i))})
	}
	oldest := Read{Content: hashOf("image-0")}
	if unchanged, _ := h.NoteRead(path, testStamp(10), 9, oldest); unchanged != nil {
		t.Fatal("the oldest span beyond the cap must have been dropped")
	}
	newest := Read{Content: hashOf(fmt.Sprintf("image-%d", maxSpansPerPath))}
	if unchanged, _ := h.NoteRead(path, testStamp(10), 9, newest); unchanged == nil {
		t.Fatal("the newest span within the cap must still be recorded")
	}
}

// Compaction drops the repeat ranges, because the earlier reads left the
// context, and keeps the read marker and stamp that prove the session has
// seen the file.
func TestClearSpansDropsRepeatRangesAndKeepsReadEvidence(t *testing.T) {
	t.Parallel()
	var h History
	const path = "/w/notes.txt"
	h.RecordRead(path, testStamp(10), true)
	firstRead(t, &h, path, textRead(1, 10, "whole"))

	h.ClearSpans()

	if !h.WasRead(path) {
		t.Fatal("compaction dropped the read marker")
	}
	if stamp, ok := h.Stamp(path); !ok || !SameStamp(stamp, testStamp(10)) {
		t.Fatalf("compaction dropped the file stamp: stamp=%+v ok=%t", stamp, ok)
	}
	unchanged, _ := h.NoteRead(path, testStamp(10), 20, textRead(1, 10, "whole"))
	if unchanged != nil {
		t.Fatalf("compaction left a repeat range: unchanged since turn %d", *unchanged)
	}
	if unchanged, _ := h.NoteRead(path, testStamp(10), 21, textRead(1, 10, "whole")); unchanged == nil || *unchanged != 20 {
		t.Fatalf("read after compaction: unchanged turn %v, want the first post-compaction read's turn 20", unchanged)
	}
}

// A write invalidates prior ranges even when size and mtime are unchanged.
func TestForgetSpansKeepsReadMarkerAndStamp(t *testing.T) {
	t.Parallel()
	var h History
	const path = "/w/notes.txt"
	firstRead(t, &h, path, textRead(1, 10, "whole"))

	h.RecordWrite(path, testStamp(10), true)

	if !h.WasRead(path) {
		t.Fatal("invalidating repeat ranges dropped the read marker")
	}
	if stamp, ok := h.Stamp(path); !ok || !SameStamp(stamp, testStamp(10)) {
		t.Fatal("invalidating repeat ranges dropped the file stamp")
	}
	if unchanged, _ := h.NoteRead(path, testStamp(10), 9, textRead(1, 5, "subset")); unchanged != nil {
		t.Fatal("an invalidated range must not read as a repeat")
	}
}

func TestPatchDeletePreservesReadEvidenceButDropsStampAndRanges(t *testing.T) {
	t.Parallel()
	var h History
	const path = "/w/file.txt"
	h.RecordRead(path, testStamp(10), true)
	firstRead(t, &h, path, textRead(1, 10, "whole"))
	h.RecordRead(path, Stamp{}, false)
	if _, ok := h.Stamp(path); ok || !h.WasRead(path) {
		t.Fatal("a successful read without a stat must keep only the read evidence and ranges")
	}
	if turn, _ := h.NoteRead(path, testStamp(10), 8, textRead(1, 5, "subset")); turn == nil {
		t.Fatal("a read invalidated earlier ranges")
	}
	h.RecordDelete(path)
	if _, ok := h.Stamp(path); ok || !h.WasRead(path) {
		t.Fatal("patch deletion must keep the read marker alone")
	}
	if turn, _ := h.NoteRead(path, testStamp(10), 9, textRead(1, 5, "subset")); turn != nil {
		t.Fatal("patch deletion left a repeat range")
	}
}

// Removing a file through the filesystem forgets every record for that path.
func TestDropForgetsEveryRecordForOnePath(t *testing.T) {
	t.Parallel()
	var h History
	const path, other = "/w/notes.txt", "/w/other.txt"
	for _, p := range []string{path, other} {
		h.RecordRead(p, testStamp(10), true)
		firstRead(t, &h, p, textRead(1, 10, "whole"))
	}

	h.DropSubtree(path)

	if h.WasRead(path) {
		t.Fatal("the path is still marked read after a drop")
	}
	if _, ok := h.Stamp(path); ok {
		t.Fatal("the path kept a stamp after a drop")
	}
	if unchanged, _ := h.NoteRead(path, testStamp(10), 9, textRead(1, 5, "subset")); unchanged != nil {
		t.Fatal("the path kept a repeat range after a drop")
	}
	assertTrackedAfterDrop(t, &h, other)
}

// Deleting a directory forgets the directory itself and every path under it,
// and nothing else: a sibling whose name merely shares the directory's name as
// a string prefix keeps all of its records.
func TestDropSubtreeForgetsOnlyRecordsWithinIt(t *testing.T) {
	t.Parallel()
	var h History
	const dir = "/w/dir"
	const (
		within  = "/w/dir/a.txt"
		nested  = "/w/dir/sub/b.txt"
		sibling = "/w/dir2/c.txt"
		outside = "/w/other.txt"
	)
	for _, p := range []string{dir, within, nested, sibling, outside} {
		h.RecordRead(p, testStamp(10), true)
		firstRead(t, &h, p, textRead(1, 10, "whole"))
	}

	h.DropSubtree(dir)

	for _, p := range []string{dir, within, nested} {
		if h.WasRead(p) {
			t.Errorf("%s is still marked read after its subtree was dropped", p)
		}
		if _, ok := h.Stamp(p); ok {
			t.Errorf("%s kept a stamp after its subtree was dropped", p)
		}
		if unchanged, _ := h.NoteRead(p, testStamp(10), 9, textRead(1, 5, "subset")); unchanged != nil {
			t.Errorf("%s kept a repeat range after its subtree was dropped: unchanged since turn %d", p, *unchanged)
		}
	}
	for _, p := range []string{sibling, outside} {
		assertTrackedAfterDrop(t, &h, p)
	}
}

func assertTrackedAfterDrop(t *testing.T, h *History, path string) {
	t.Helper()
	if !h.WasRead(path) {
		t.Errorf("%s lost its read marker to a drop outside it", path)
	}
	if _, ok := h.Stamp(path); !ok {
		t.Errorf("%s lost its stamp to a drop outside it", path)
	}
	if unchanged, _ := h.NoteRead(path, testStamp(10), 9, textRead(1, 5, "subset")); unchanged == nil || *unchanged != 7 {
		t.Errorf("%s lost its repeat range to a drop outside it: unchanged turn %v, want 7", path, unchanged)
	}
}

// A past-EOF notice and an unnumbered tail read report no absolute line range,
// and a clamped read withheld parts of long lines that a follow-up limit=1 read
// must be free to fetch without a false repeat hint. Those results cannot be
// compared against earlier reads; every other successful result can.
func TestComparableReadResultExcludesUncomparableResults(t *testing.T) {
	t.Parallel()
	pdf := readHistoryPDFResult(t, "1-2")
	cases := []struct {
		name string
		res  tool.ExecResult
		want bool
	}{
		{"past-eof", tool.ExecResult{ReadPastEOF: true}, false},
		{"unnumbered-tail", tool.ExecResult{ReadUnnumberedTail: true}, false},
		{"clamped", tool.ExecResult{ReadClamped: true}, false},
		{"text-read", tool.ExecResult{ReadStartLine: 1, ReadEndLine: 3, RecoverableOutput: "body"}, true},
		{"image-read", tool.ExecResult{ImageData: []byte("pixel")}, true},
		{"pdf-pages", pdf, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ComparableReadResult(&tc.res); got != tc.want {
				t.Fatalf("ComparableReadResult = %t, want %t", got, tc.want)
			}
		})
	}
}

// ReadFromResult builds the Read recorded for a comparable result. Text
// identity is the recoverable output the model saw, image identity is the
// image bytes rather than their short header, and a PDF read carries its page
// selector and the hash of its sliced document bytes.
func TestReadFromResultBuildsReadFromToolResult(t *testing.T) {
	t.Parallel()
	image := []byte("pixel-bytes")
	cases := []struct {
		name string
		res  tool.ExecResult
		want Read
	}{
		{
			name: "text-range",
			res: tool.ExecResult{
				RecoverableOutput: "alpha",
				Output:            "alpha with nudge",
				ReadStartLine:     2,
				ReadEndLine:       4,
			},
			want: Read{StartLine: 2, EndLine: 4, Content: hashOf("alpha")},
		},
		{
			name: "image-bytes",
			res: tool.ExecResult{
				RecoverableOutput: "[image: red]",
				ImageData:         image,
			},
			want: Read{Content: sha256.Sum256(image)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ReadFromResult(&tc.res); got != tc.want {
				t.Fatalf("ReadFromResult = %+v, want %+v", got, tc.want)
			}
		})
	}
	// A real PDF read carries the sliced document bytes and the page selector
	// read_file returns. Different page selectors are distinct reads the
	// history does not treat as repeats.
	pageOneResult := readHistoryPDFResult(t, "1-1")
	pageTwoResult := readHistoryPDFResult(t, "2-2")
	pageOne := ReadFromResult(&pageOneResult)
	pageTwo := ReadFromResult(&pageTwoResult)
	if pageOne != (Read{Pages: "1-1", Content: sha256.Sum256(pageOneResult.ImageData)}) ||
		pageTwo != (Read{Pages: "2-2", Content: sha256.Sum256(pageTwoResult.ImageData)}) {
		t.Fatalf("PDF reads = %+v and %+v, want each selector with its sliced-bytes hash", pageOne, pageTwo)
	}
	if pageOne.Pages == pageTwo.Pages {
		t.Fatalf("different PDF page selectors share identity: %+v", pageOne)
	}
	var h History
	firstRead(t, &h, "/w/manual.pdf", pageOne)
	if unchanged, _ := h.NoteRead("/w/manual.pdf", testStamp(10), 9, pageTwo); unchanged != nil {
		t.Fatalf("page %q was reported as a repeat of %q at turn %d", pageTwo.Pages, pageOne.Pages, *unchanged)
	}
	if unchanged, _ := h.NoteRead("/w/manual.pdf", testStamp(10), 9, pageOne); unchanged == nil || *unchanged != 7 {
		t.Fatalf("repeat of page %q unchanged turn = %v, want 7", pageOne.Pages, unchanged)
	}
}

// historyTwoPagePDF builds a valid two-page PDF in memory so a page-selector
// read has distinct pages and real sliced bytes to hash.
func historyTwoPagePDF() []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")
	offsets := make([]int, 5)
	writeObject := func(number int, body string) {
		offsets[number] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", number, body)
	}
	writeObject(1, "<< /Type /Catalog /Pages 2 0 R >>")
	writeObject(2, "<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>")
	writeObject(3, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << >> >>")
	writeObject(4, "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << >> >>")
	xrefOffset := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 5\n")
	buf.WriteString("0000000000 65535 f \n")
	for number := 1; number <= 4; number++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[number])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size 5 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", xrefOffset)
	return buf.Bytes()
}

// readHistoryPDFResult drives read_file's document handler over
// historyTwoPagePDF and returns the registry-shaped result repeat tracking
// sees: the sliced document bytes, PDF media type and page selector.
func readHistoryPDFResult(t *testing.T, pages string) tool.ExecResult {
	t.Helper()
	raw := historyTwoPagePDF()
	payload := fmt.Sprintf("[document: pdf, %d bytes, base64 data follows]\n%s",
		len(raw), base64.StdEncoding.EncodeToString(raw))
	tracker := filetool.Tracker{
		TrackRead:              func(string) {},
		ReadBeforeWriteWarning: func(string) string { return "" },
	}
	v, err := filetool.ReadWith(context.Background(), map[string]any{
		"file_path": "manual.pdf",
		"pages":     pages,
	}, tracker, func(string, *int, *int) (string, execenv.ReadFileMeta, error) {
		return payload, execenv.ReadFileMeta{}, nil
	})
	if err != nil {
		t.Fatalf("read_file(pages %q): %v", pages, err)
	}
	reg := tool.NewRegistry()
	if err := reg.Register(tool.RegisteredTool{
		Definition: llm.ToolDefinition{
			Name:        "read_pdf_fixture",
			Description: "PDF read fixture",
			Parameters:  map[string]any{"type": "object"},
		},
		ReadOnly: true,
		Exec: func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) {
			return v, nil
		},
	}); err != nil {
		t.Fatalf("register PDF fixture: %v", err)
	}
	res := reg.ExecuteCall(context.Background(), nil, llm.ToolCallData{
		ID:        "read-pdf-" + pages,
		Name:      "read_pdf_fixture",
		Arguments: []byte(`{}`),
	})
	if res.IsError {
		t.Fatalf("read_file(pages %q) result is an error: %s", pages, res.Output)
	}
	if len(res.ImageData) == 0 || res.ImageMediaType != "application/pdf" || res.ReadPages == "" {
		t.Fatalf("read_file(pages %q) result = %+v, want sliced document bytes, PDF media type and selector", pages, res)
	}
	return res
}
