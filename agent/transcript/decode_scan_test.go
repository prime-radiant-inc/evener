package transcript

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/schema/schematest"
	"primeradiant.com/evener/llm"
)

const (
	scanHeaderLine = `{"kind":"header","format_version":2,"session_id":"S"}`
	scanEntryLine  = `{"kind":"entry","seq":1,"turn":{}}`
)

func scanAll(t *testing.T, data string, maxLineBytes int) (ScanResult, []string, error) {
	t.Helper()
	var lines []string
	result, err := Scan(context.Background(), strings.NewReader(data), maxLineBytes, func(line []byte, _ Entry) error {
		lines = append(lines, string(line))
		return nil
	})
	return result, lines, err
}

func TestScanVisitsHeaderThenEveryCompleteEntry(t *testing.T) {
	result, lines, err := scanAll(t, scanHeaderLine+"\n\n"+scanEntryLine+"\n  "+scanEntryLine+"  \n", 0)
	if err != nil {
		t.Fatal(err)
	}
	if result.Header.SessionID != "S" || result.TornTail {
		t.Fatalf("result = %+v", result)
	}
	if len(lines) != 2 || lines[0] != scanEntryLine || lines[1] != scanEntryLine {
		t.Fatalf("visited %q, want two trimmed entry lines", lines)
	}
}

func TestScanSkipsATornTail(t *testing.T) {
	result, lines, err := scanAll(t, scanHeaderLine+"\n"+scanEntryLine+"\n"+`{"kind":"entry","se`, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !result.TornTail || len(lines) != 1 {
		t.Fatalf("result = %+v, visited %d", result, len(lines))
	}
}

func TestScanSkipsAnUnterminatedFinalRecordEvenWhenItParses(t *testing.T) {
	result, lines, err := scanAll(t, scanHeaderLine+"\n"+scanEntryLine+"\n"+scanEntryLine, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !result.TornTail || len(lines) != 1 {
		t.Fatalf("result = %+v, visited %d", result, len(lines))
	}
}

func TestScanRefusesAnOverLimitLine(t *testing.T) {
	_, _, err := scanAll(t, scanHeaderLine+"\n"+strings.Repeat("x", 200)+"\n", 100)
	var lineErr *LineError
	if !errors.Is(err, ErrLineTooLong) || !errors.As(err, &lineErr) || lineErr.Line != 2 {
		t.Fatalf("err = %v, want ErrLineTooLong located at line 2", err)
	}
}

func TestScanLocatesACorruptEntryPastBlankLines(t *testing.T) {
	_, _, err := scanAll(t, "\n"+scanHeaderLine+"\n\n{not json}\n", 0)
	var lineErr *LineError
	if !errors.Is(err, ErrInvalidRecordBoundary) || !errors.As(err, &lineErr) || lineErr.Line != 4 {
		t.Fatalf("err = %v, want ErrInvalidRecordBoundary at line 4", err)
	}
}

func TestScanKeepsUnsupportedFormatDistinctFromMissingHeader(t *testing.T) {
	_, _, err := scanAll(t, `{"kind":"header","format_version":1}`+"\n", 0)
	if !errors.Is(err, ErrUnsupportedFormat) || errors.Is(err, ErrMissingHeader) {
		t.Fatalf("v1 header err = %v, want ErrUnsupportedFormat only", err)
	}
	for _, data := range []string{"", "\n\n", scanHeaderLine} {
		_, _, err := scanAll(t, data, 0)
		if !errors.Is(err, ErrUnsupportedFormat) || !errors.Is(err, ErrMissingHeader) {
			t.Fatalf("%q: err = %v, want ErrUnsupportedFormat and ErrMissingHeader", data, err)
		}
	}
}

func TestScanReturnsTheVisitorsErrorUnchanged(t *testing.T) {
	stop := errors.New("stop")
	_, err := Scan(context.Background(), strings.NewReader(scanHeaderLine+"\n"+scanEntryLine+"\n"), 0, func([]byte, Entry) error { return stop })
	if !errors.Is(err, stop) {
		t.Fatalf("err = %v, want the visitor's error", err)
	}
}

func TestScanStopsOnACancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Scan(ctx, strings.NewReader(scanHeaderLine+"\n"), 0, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestScanLetsTheVisitorRetainLines(t *testing.T) {
	const second = `{"kind":"entry","seq":2,"turn":{}}`
	var kept [][]byte
	_, err := Scan(context.Background(), strings.NewReader(scanHeaderLine+"\n"+scanEntryLine+"\n"+second+"\n"), 0, func(line []byte, _ Entry) error {
		kept = append(kept, line)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(kept) != 2 || string(kept[0]) != scanEntryLine || string(kept[1]) != second {
		t.Fatalf("retained lines were overwritten: %q", kept)
	}
}

// TestReadHeaderSkipsBlankLinesAndStopsAfterHeader pins the contract every
// reader of a leading transcript header relies on: blank lines before the
// header are skipped, the first non-blank line is decoded as the header, and
// the reader is left positioned just past that line so the caller can keep
// scanning records.
func TestReadHeaderSkipsBlankLinesAndStopsAfterHeader(t *testing.T) {
	body := "\n  \n" +
		`{"kind":"header","format_version":2,"session_id":"s1"}` + "\n" +
		`{"kind":"entry","seq":1,"turn":{}}` + "\n"
	reader := bufio.NewReader(strings.NewReader(body))
	header, err := ReadHeader(context.Background(), reader, DefaultMaxLineBytes)
	if err != nil {
		t.Fatalf("ReadHeader: %v", err)
	}
	if header.SessionID != "s1" || header.FormatVersion != FormatVersion {
		t.Fatalf("header = %+v, want session s1 at format %d", header, FormatVersion)
	}
	line, complete, _, err := ReadLine(reader, DefaultMaxLineBytes)
	if err != nil || !complete {
		t.Fatalf("ReadLine after header = (%q, %v, %v), want the entry line", line, complete, err)
	}
	if !strings.Contains(string(line), `"entry"`) {
		t.Fatalf("next line = %q, want the entry record", line)
	}
}

// TestReadHeaderMissing pins that a reader with no complete leading header
// line is reported as ErrUnsupportedFormat.
func TestReadHeaderMissing(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "empty", body: ""},
		{name: "blank lines only", body: "\n  \n"},
		{name: "unterminated tail", body: `{"kind":"header","format_version":2`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ReadHeader(context.Background(), bufio.NewReader(strings.NewReader(tt.body)), DefaultMaxLineBytes)
			if !errors.Is(err, ErrUnsupportedFormat) {
				t.Fatalf("err = %v, want ErrUnsupportedFormat", err)
			}
		})
	}
}

// TestReadHeaderStopsWhenContextCancelledMidScan pins that the leading-blank
// skip honours context cancellation. A cancelled context must be observed at
// the next line, so a reader cancelled while delivering its first blank line
// returns the cancellation instead of scanning every blank line to the header.
func TestReadHeaderStopsWhenContextCancelledMidScan(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Many leading blank lines then a valid header: without the per-line check
	// the scan would run to the header and return it with no error.
	body := strings.Repeat("\n", 10000) + `{"kind":"header","format_version":2,"session_id":"s1"}` + "\n"
	reader := bufio.NewReader(&cancelOnFirstRead{cancel: cancel, data: strings.NewReader(body)})
	_, err := ReadHeader(ctx, reader, DefaultMaxLineBytes)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadHeader err = %v, want context.Canceled", err)
	}
}

// cancelOnFirstRead cancels its context on the first Read, modelling a client
// disconnect that arrives while the scan is already reading.
type cancelOnFirstRead struct {
	cancel context.CancelFunc
	once   sync.Once
	data   *strings.Reader
}

func (r *cancelOnFirstRead) Read(p []byte) (int, error) {
	r.once.Do(r.cancel)
	return r.data.Read(p)
}

func TestDecodeHeaderRejectsUnknownFieldsAndTrailingValues(t *testing.T) {
	tests := []struct {
		name string
		line string
	}{
		{name: "unknown field", line: `{"kind":"header","format_version":2,"session_id":"s","unknown":true}`},
		{name: "trailing value", line: `{"kind":"header","format_version":2,"session_id":"s"} {}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeHeader([]byte(tc.line)); err == nil {
				t.Fatalf("DecodeHeader(%q) succeeded", tc.line)
			}
		})
	}
}

func TestDecodeEntryRejectsUnknownFieldsAndTrailingValues(t *testing.T) {
	tests := []struct {
		name string
		line string
	}{
		{name: "unknown entry field", line: `{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT"},"unknown":true}`},
		{name: "unknown turn field", line: `{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT","unknown":true}}`},
		{name: "trailing value", line: `{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT"}} {}`},
		{name: "multiple JSON values rejected", line: `{"kind":"entry","turn":{}}{"kind":"entry","turn":{}}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := DecodeEntry([]byte(tc.line)); err == nil {
				t.Fatalf("DecodeEntry(%q) succeeded", tc.line)
			}
		})
	}
}

func TestDecodeEntryClassifiesNonEntryKindsAsUnsupported(t *testing.T) {
	_, err := DecodeEntry([]byte(`{"kind":"api_call","unknown":true}`))
	if !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("DecodeEntry error = %v, want ErrUnsupportedFormat", err)
	}
}

// A NOTICE entry's payload must match schema.NoticeInfo.Validate()'s own doc
// contract (exactly one payload, matching Kind), or the read side
// (internal/apptranscript/notice.go) drops it silently instead of the whole
// transcript failing loudly the way an unknown field does.
func TestDecodeEntryRejectsAMismatchedNoticePayload(t *testing.T) {
	tests := []struct {
		name string
		turn string
	}{
		{name: "no notice at all", turn: `{"kind":"NOTICE"}`},
		{name: "zero payloads", turn: `{"kind":"NOTICE","notice":{"kind":"goal_ended"}}`},
		{name: "two payloads", turn: `{"kind":"NOTICE","notice":{"kind":"goal_ended","goal_ended":{"status":"complete"},"turn_limit":{"max_turns":4}}}`},
		{name: "mismatched kind", turn: `{"kind":"NOTICE","notice":{"kind":"goal_ended","turn_limit":{"max_turns":4}}}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			line := `{"kind":"entry","seq":0,"turn":` + tc.turn + `}`
			if _, err := DecodeEntry([]byte(line)); err == nil {
				t.Fatalf("DecodeEntry(%q) succeeded, want the invalid notice rejected", line)
			}
		})
	}
	// A valid notice still decodes fine.
	valid := `{"kind":"entry","seq":0,"turn":{"kind":"NOTICE","notice":{"kind":"goal_ended","goal_ended":{"status":"complete"}}}}`
	if _, err := DecodeEntry([]byte(valid)); err != nil {
		t.Fatalf("DecodeEntry(%q) = %v, want nil", valid, err)
	}
}

// lineReadResult is one record read, flattened so a whole sequence of reads
// compares as one value.
type lineReadResult struct {
	line      string
	complete  bool
	bytesRead int64
	tooLong   bool
}

// readLineFunc reads one record through either ReadLine or one LineBuffer's
// method, so a sequence runs against both implementations unchanged.
type readLineFunc func(reader *bufio.Reader, maxLineBytes int) ([]byte, bool, int64, error)

// lineReadSequence is one input driven from start to end, with the tuples
// every reader must return for it.
type lineReadSequence struct {
	name         string
	data         string
	bufioSize    int
	maxLineBytes int
	want         []lineReadResult
}

// lineReadSequences covers the boundary cases ReadLine exists to handle. Each
// sequence ends when a read reports an error or an incomplete record, which is
// also why the last tuple of every sequence is one of those two.
var lineReadSequences = []lineReadSequence{
	{
		name:         "consecutive records with an oversized one drained",
		data:         "1234\n12345\nok\n",
		maxLineBytes: 4,
		want: []lineReadResult{
			{line: "1234", complete: true, bytesRead: 5},
			{tooLong: true, bytesRead: 6},
			{line: "ok", complete: true, bytesRead: 3},
			// The input ends: one more read reports EOF at no cost.
			{},
		},
	},
	{
		// A reader smaller than any line forces ReadSlice's ErrBufferFull path,
		// so each record reassembles from fragments split across buffer
		// boundaries. The limit still applies to the whole line.
		name:         "fragmented records across buffer boundaries",
		data:         strings.Repeat("a", 64) + "\n" + strings.Repeat("b", 65) + "\n" + "tail\n",
		bufioSize:    16,
		maxLineBytes: 64,
		want: []lineReadResult{
			{line: strings.Repeat("a", 64), complete: true, bytesRead: 65},
			{tooLong: true, bytesRead: 66},
			{line: "tail", complete: true, bytesRead: 5},
			{},
		},
	},
	{
		// The sequence a reused buffer is most likely to get wrong: a dropped
		// line between two good ones, then an unterminated tail. A buffer that
		// kept the dropped line's bytes, or lost its capacity, corrupts the
		// record that follows — which no consecutive-complete-lines test sees.
		name:         "complete, dropped, complete, unterminated tail",
		data:         "first\n" + strings.Repeat("z", 17) + "\nafter\n" + "unterminated-tail",
		maxLineBytes: 16,
		want: []lineReadResult{
			{line: "first", complete: true, bytesRead: 6},
			{tooLong: true, bytesRead: 18},
			{line: "after", complete: true, bytesRead: 6},
			{bytesRead: int64(len("unterminated-tail"))},
		},
	},
}

// runLineReadSequence drives one reader through one sequence and collects
// every tuple it returns.
func runLineReadSequence(read readLineFunc, seq lineReadSequence) []lineReadResult {
	var reader *bufio.Reader
	if seq.bufioSize > 0 {
		reader = bufio.NewReaderSize(strings.NewReader(seq.data), seq.bufioSize)
	} else {
		reader = bufio.NewReader(strings.NewReader(seq.data))
	}
	var got []lineReadResult
	for {
		line, complete, bytesRead, err := read(reader, seq.maxLineBytes)
		got = append(got, lineReadResult{
			line:      string(line),
			complete:  complete,
			bytesRead: bytesRead,
			tooLong:   errors.Is(err, ErrLineTooLong),
		})
		// ErrLineTooLong is recoverable: the oversized record has been drained
		// and the next read continues at the following one. Note it also
		// reports complete=false, so it has to be handled before the short
		// record case. Any other error, or an unterminated tail, ends the
		// input. Comparing both readers against the same want table also pins
		// that they agree, record for record.
		switch {
		case errors.Is(err, ErrLineTooLong):
			continue
		case err != nil, !complete:
			return got
		}
	}
}

func TestReadLineBoundExcludesNewlineAndDrainsOversizedRecords(t *testing.T) {
	readers := []struct {
		name string
		open func() readLineFunc
	}{
		// ReadLine's signature is readLineFunc's, so the function value is the
		// direct one.
		{name: "ReadLine", open: func() readLineFunc { return ReadLine }},
		// One LineBuffer across the whole sequence: the buffer is what persists
		// between calls, so a fresh one per record would test nothing.
		{name: "LineBuffer", open: func() readLineFunc {
			var b LineBuffer
			return b.ReadLine
		}},
	}
	for _, seq := range lineReadSequences {
		for _, rd := range readers {
			t.Run(seq.name+"/"+rd.name, func(t *testing.T) {
				got := runLineReadSequence(rd.open(), seq)
				if !reflect.DeepEqual(got, seq.want) {
					t.Fatalf("%s over %q (max %d) = %+v, want %+v",
						rd.name, seq.data, seq.maxLineBytes, got, seq.want)
				}
			})
		}
	}
}

func TestReadLineDiscardsArbitraryUnterminatedTailWithoutRetention(t *testing.T) {
	tail := bytes.Repeat([]byte("x"), 1<<20)
	line, complete, bytesRead, err := ReadLine(bufio.NewReader(bytes.NewReader(tail)), 4)
	if err != nil || complete || line != nil || bytesRead != int64(len(tail)) {
		t.Fatalf("unterminated tail = (len=%d, %t, %d, %v), want (0, false, %d, nil)", len(line), complete, bytesRead, err, len(tail))
	}

	// The same unterminated tail through a reused buffer must be dropped rather
	// than kept: a LineBuffer that retained it would hold a megabyte of
	// capacity for a record it is never going to return. Reading a good line
	// afterwards also shows the drop left the buffer usable.
	var b LineBuffer
	line, complete, bytesRead, err = b.ReadLine(bufio.NewReader(bytes.NewReader(tail)), 4)
	if err != nil || complete || line != nil || bytesRead != int64(len(tail)) {
		t.Fatalf("unterminated tail through LineBuffer = (len=%d, %t, %d, %v), want (0, false, %d, nil)", len(line), complete, bytesRead, err, len(tail))
	}
	reader := bufio.NewReader(strings.NewReader("next\n"))
	line, complete, bytesRead, err = b.ReadLine(reader, 4)
	if err != nil || !complete || string(line) != "next" || bytesRead != 5 {
		t.Fatalf("line after unterminated tail through LineBuffer = (%q, %t, %d, %v), want (next, true, 5, nil)", line, complete, bytesRead, err)
	}
}

// TestDecodeValidatedEntryMatchesDecodeEntry: for bytes DecodeEntry accepts,
// the validated decode yields the same entry, pre-flag machinery inference
// included.
func TestDecodeValidatedEntryMatchesDecodeEntry(t *testing.T) {
	for _, entry := range []Entry{
		{Kind: "entry", Seq: 1, MachineryFlagged: true, Turn: entryTurn(llm.ContentPart{Kind: llm.ContentText, Text: machineryBlock})},
		{Kind: "entry", Seq: 2, Turn: entryTurn(llm.ContentPart{Kind: llm.ContentText, Text: machineryBlock})},
		{Kind: "entry", Seq: 3, MachineryFlagged: true, Turn: entryTurn(llm.ContentPart{Kind: llm.ContentText, Text: "plain", Machinery: true})},
	} {
		line := marshalEntryLine(t, entry)
		strict, err := DecodeEntry(line)
		if err != nil {
			t.Fatalf("DecodeEntry: %v", err)
		}
		validated, err := DecodeValidatedEntry(line)
		if err != nil {
			t.Fatalf("DecodeValidatedEntry: %v", err)
		}
		if !reflect.DeepEqual(validated, strict) {
			t.Fatalf("seq %d: validated decode %+v, strict decode %+v", entry.Seq, validated, strict)
		}
	}
	if _, err := DecodeValidatedEntry([]byte("{not json")); err == nil {
		t.Fatal("DecodeValidatedEntry accepted malformed JSON")
	}
}

// repeatedByteReader streams a block of identical bytes on every read.
type repeatedByteReader []byte

func (b repeatedByteReader) Read(p []byte) (int, error) {
	return copy(p, b), nil
}

// TestReadLineAcceptsAnyRecordTheWriterCanWrite pins the writer/reader
// contract: the writer never refuses a turn, so the readers' default framing
// must return every record it can write, however wide. The record is wider
// than the largest budget a transcript reader has used.
func TestReadLineAcceptsAnyRecordTheWriterCanWrite(t *testing.T) {
	const width = 129 << 20
	block := repeatedByteReader(bytes.Repeat([]byte{'x'}, 32<<10))
	source := io.MultiReader(io.LimitReader(block, width), strings.NewReader("\n{}\n"))
	// Keep the record fragmented without repeatedly reallocating a giant line.
	reader := bufio.NewReaderSize(source, width/2+1)
	line, complete, bytesRead, err := ReadLine(reader, DefaultMaxLineBytes)
	if err != nil {
		t.Fatalf("ReadLine over a %d-byte record: %v", width, err)
	}
	if !complete || len(line) != width || bytesRead != width+1 {
		t.Fatalf("ReadLine = %d bytes (complete %v, read %d), want the whole %d-byte record", len(line), complete, bytesRead, width)
	}
	if bytes.IndexByte(line, '\n') >= 0 || line[0] != 'x' || line[width-1] != 'x' {
		t.Fatal("ReadLine returned bytes other than the record's own")
	}
	next, complete, _, err := ReadLine(reader, DefaultMaxLineBytes)
	if err != nil || !complete || string(next) != "{}" {
		t.Fatalf("record after the wide one = %q (complete %v, err %v), want it framed cleanly", next, complete, err)
	}
}

// TestDecodeEntryOnePassMatchesDecodeEntry: for every line the resume scan can
// meet, decodeEntryOnePass must return exactly what DecodeEntry returns — the
// same entry, or the same error value. The fast parse is an optimization of the
// success path, never a second opinion on validity, so this is the property the
// scan's correctness rests on.
func TestDecodeEntryOnePassMatchesDecodeEntry(t *testing.T) {
	t.Parallel()
	cases := map[string]string{
		"valid entry":            `{"kind":"entry","seq":1,"turn":{"format":1,"kind":"USER_INPUT","message":{"role":"user","content":[]}}}`,
		"header-shaped":          `{"kind":"header","format_version":2,"session_id":"s"}`,
		"non-entry kind":         `{"kind":"summary","seq":1}`,
		"malformed":              `{not json}`,
		"empty":                  ``,
		"unknown top field":      `{"kind":"entry","seq":1,"nonesuch":true,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[]}}}`,
		"unknown nested field":   `{"kind":"entry","seq":1,"turn":{"kind":"USER_INPUT","nonesuch":1,"message":{"role":"user","content":[]}}}`,
		"unknown in part":        `{"kind":"entry","seq":1,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[{"kind":"text","text":"x","nonesuch":1}]}}}`,
		"unknown in usage":       `{"kind":"entry","seq":1,"turn":{"kind":"ASSISTANT","message":{"role":"assistant","content":[]},"usage":{"input_tokens":1,"nonesuch":1}}}`,
		"multiple values":        `{"kind":"entry","turn":{}}{"kind":"entry","turn":{}}`,
		"trailing garbage":       `{"kind":"entry","seq":1,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[]}}},`,
		"duplicate members":      `{"kind":"entry","seq":7,"seq":1,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[]}}}`,
		"lone surrogate":         "{\"kind\":\"entry\",\"seq\":1,\"turn\":{\"kind\":\"USER_INPUT\",\"message\":{\"role\":\"user\",\"content\":[{\"kind\":\"text\",\"text\":\"\\ud800\"}]}}}",
		"invalid utf8":           "{\"kind\":\"entry\",\"seq\":1,\"turn\":{\"kind\":\"USER_INPUT\",\"message\":{\"role\":\"user\",\"content\":[{\"kind\":\"text\",\"text\":\"\xff\"}]}}}",
		"dash-folded name":       `{"k-ind":"entry","seq":1,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[]}}}`,
		"underscore-folded name": `{"k_ind":"entry","seq":1,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[]}}}`,
		"upper-case name":        `{"Kind":"entry","SEQ":1,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[]}}}`,
		"null line":              `null`,
		"empty object":           `{}`,
		"seq as string":          `{"kind":"entry","seq":"1","turn":{"kind":"USER_INPUT","message":{"role":"user","content":[]}}}`,
		"seq float":              `{"kind":"entry","seq":1.0,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[]}}}`,
		"seq out of range":       `{"kind":"entry","seq":9223372036854775808,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[]}}}`,
		"bad timestamp":          `{"kind":"entry","seq":1,"turn":{"kind":"USER_INPUT","timestamp":"not-a-time","message":{"role":"user","content":[]}}}`,
		"bad base64":             `{"kind":"entry","seq":1,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[{"kind":"image","image":{"data":"!!!!"}}]}}}`,
		"bad raw arguments":      `{"kind":"entry","seq":1,"turn":{"kind":"ASSISTANT","message":{"role":"assistant","content":[{"kind":"tool_call","tool_call":{"id":"c","name":"n","arguments":{not json}}}]}}}`,
		"escaped text":           `{"kind":"entry","turn":{"message":{"content":[{"t\u0065xt":"x\u0000y","text":null}]}}}`,
		"wrong text type":        `{"kind":"entry","turn":{"message":{"content":[{"text":"x","text":1}]}}}`,
		"tool string":            `{"kind":"entry","turn":{"message":{"content":[{"tool_result":{"content":"a\\b"}}]}}}`,
		"structured tool result": `{"kind":"entry","turn":{"message":{"content":[{"tool_result":{"content":[{"text":false},null]}}]}}}`,
		"tool number overflow":   `{"kind":"entry","turn":{"message":{"content":[{"tool_result":{"content":[1e9999]}}]}}}`,
		"tool nested numbers":    `{"kind":"entry","turn":{"message":{"content":[{"tool_result":{"content":{"a":[1.2,{},[true,-1e308]],"a":0},"content":null}}]}}}`,
		"tool nested overflow":   `{"kind":"entry","turn":{"message":{"content":[{"tool_result":{"content":{"a":[-1e309],"a":0},"content":"ok"}}]}}}`,
		"inline media":           `{"kind":"entry","turn":{"message":{"content":[{"image":{"data":"YQ=="}},{"audio":{"data":"YW\nJj"}},{"document":{"data":[0,255]}},{"tool_result":{"image_data":"\u0059Q=="}}]}}}`,
		"invalid tool image":     `{"kind":"entry","turn":{"message":{"content":[{"tool_result":{"image_data":"YWJj","image_data":"YQ="}}]}}}`,
		"invalid document":       `{"kind":"entry","turn":{"message":{"content":[{"document":{"data":[256]}}]}}}`,
		"unknown tool field":     `{"kind":"entry","turn":{"message":{"content":[{"tool_result":{"content":"x","extra":true}}]}}}`,
		"notice without payload": `{"kind":"entry","seq":1,"turn":{"kind":"NOTICE","message":{"role":"user","content":[]}}}`,
		"notice invalid payload": `{"kind":"entry","seq":1,"turn":{"kind":"NOTICE","message":{"role":"user","content":[]},"notice":{"kind":"TOOL_REPAIR"}}}`,
		"pre-flag block notice":  "{\"kind\":\"entry\",\"seq\":1,\"turn\":{\"kind\":\"STEERING\",\"message\":{\"role\":\"user\",\"content\":[{\"kind\":\"text\",\"text\":\"<evener-notification>tool repaired</evener-notification>\"}]}}}",
		"machinery flagged":      `{"kind":"entry","machinery_flagged":true,"seq":1,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[{"kind":"text","text":"<evener-notification>x</evener-notification>"}]}}}`,
		"no kind":                `{"seq":1,"turn":{}}`,
	}
	for name, line := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want, wantErr := DecodeEntry([]byte(line))
			if line != "" { // Scan ignores blank lines.
				_, scanErr := Scan(t.Context(), strings.NewReader(scanHeaderLine+"\n"+line+"\n"), 0, nil)
				var at *LineError
				if (scanErr == nil) != (wantErr == nil) || scanErr != nil && (!errors.As(scanErr, &at) || at.Line != 2 || reflect.TypeOf(at.Err) != reflect.TypeOf(wantErr)) {
					t.Fatalf("validation differs: DecodeEntry=%v, scan=%v", wantErr, scanErr)
				}
			}
			got, gotErr := decodeEntryOnePass([]byte(line))
			if (wantErr == nil) != (gotErr == nil) {
				t.Fatalf("verdict differs: DecodeEntry=%v, one-pass=%v", wantErr, gotErr)
			}
			if wantErr != nil {
				// The error must be DecodeEntry's own value, sentinels included.
				if !errors.Is(gotErr, wantErr) && gotErr.Error() != wantErr.Error() {
					t.Fatalf("error differs: DecodeEntry=%v, one-pass=%v", wantErr, gotErr)
				}
				var wantLine *LineError
				var gotLine *LineError
				if errors.As(wantErr, &wantLine) != errors.As(gotErr, &gotLine) {
					t.Fatalf("error type differs: DecodeEntry=%T, one-pass=%T", wantErr, gotErr)
				}
				for _, sentinel := range []error{ErrUnsupportedFormat, ErrInvalidRecordBoundary, ErrLineTooLong} {
					if errors.Is(wantErr, sentinel) != errors.Is(gotErr, sentinel) {
						t.Fatalf("sentinel %v: DecodeEntry=%v one-pass=%v", sentinel, errors.Is(wantErr, sentinel), errors.Is(gotErr, sentinel))
					}
				}
				return
			}
			if !reflect.DeepEqual(want, got) {
				ja, _ := json.Marshal(want)
				jb, _ := json.Marshal(got)
				t.Fatalf("entry differs:\n DecodeEntry=%s\n one-pass   =%s", ja, jb)
			}
		})
	}
}

// TestDecodeEntryOnePassMatchesDecodeEntryOnRealTranscript replays a real
// transcript's lines through both decoders. It is the same property over data
// nothing in this repo authored, and it is skipped when the file is absent so
// the suite stays deterministic.
func TestDecodeEntryOnePassMatchesDecodeEntryOnRealTranscript(t *testing.T) {
	t.Parallel()
	path := os.Getenv("EVENER_RESUME_DECODE_CORPUS")
	if path == "" {
		t.Skip("set EVENER_RESUME_DECODE_CORPUS to a transcript to replay it")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read corpus: %v", err)
	}
	start := 0
	seen := 0
	for i := 0; i <= len(data); i++ {
		if i != len(data) && data[i] != '\n' {
			continue
		}
		line := data[start:i]
		start = i + 1
		if len(line) == 0 {
			continue
		}
		want, wantErr := DecodeEntry(line)
		got, gotErr := decodeEntryOnePass(line)
		if (wantErr == nil) != (gotErr == nil) {
			t.Fatalf("line %d verdict differs: DecodeEntry=%v, one-pass=%v", seen+1, wantErr, gotErr)
		}
		if wantErr == nil && !reflect.DeepEqual(want, got) {
			t.Fatalf("line %d entry differs", seen+1)
		}
		seen++
	}
	if seen == 0 {
		t.Fatal("corpus held no lines")
	}
	t.Logf("replayed %d lines identically", seen)
}

func toolCallTurn(id, name string) schema.Turn {
	return schema.Turn{Message: llm.Message{Content: []llm.ContentPart{{
		Kind:     llm.ContentToolCall,
		ToolCall: &llm.ToolCallData{ID: id, Name: name},
	}}}}
}

func exitState(code int64) json.RawMessage {
	raw, err := json.Marshal(struct {
		ExitCode int64 `json:"exit_code"`
	}{code})
	if err != nil {
		panic(err)
	}
	return raw
}

func TestFailedToolResult(t *testing.T) {
	for _, tc := range []struct {
		name    string
		tool    string
		isError bool
		want    bool
	}{
		{"errored result", "read_file", true, true},
		{"clean shell result", "shell", false, false},
		{"communicate error ignored", "communicate", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := FailedToolResult(tc.tool, tc.isError); got != tc.want {
				t.Fatalf("FailedToolResult(%q, isError=%v) = %v, want %v", tc.tool, tc.isError, got, tc.want)
			}
		})
	}
}

func TestFailureCounter(t *testing.T) {
	for _, tc := range []struct {
		name  string
		from  int
		turns []schema.Turn
		want  int
	}{
		{
			name: "counts errored result not nonzero exit",
			turns: []schema.Turn{
				toolCallTurn("call_1", "shell"),
				toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", Name: "shell", ToolState: exitState(1)}),
				toolResultTurn(llm.ToolResultData{ToolCallID: "call_2", Name: "read_file", IsError: true}),
			},
			want: 1,
		},
		{
			name: "clean run reports zero",
			turns: []schema.Turn{
				toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", Name: "read_file"}),
			},
			want: 0,
		},
		{
			name: "resolves nameless result from call",
			turns: []schema.Turn{
				toolCallTurn("call_1", "read_file"),
				toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", IsError: true}),
			},
			want: 1,
		},
		{
			name: "skips inherited fork prefix",
			from: 3,
			turns: []schema.Turn{
				toolCallTurn("call_1", "read_file"),
				toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", IsError: true}),
				toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", Name: "read_file", IsError: true}),
			},
			want: 1,
		},
		{
			name: "resolves names from before divergence cut",
			from: 2,
			turns: []schema.Turn{
				toolCallTurn("call_1", "read_file"),
				toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", IsError: true}),
			},
			want: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := NewFailureCounter(tc.from)
			for _, turn := range tc.turns {
				c.Observe(turn)
			}
			if got := c.Count(); got != tc.want {
				t.Fatalf("Count() = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestExitCodeFromToolStateSkipsNonObjectState: state that is not a JSON object
// cannot carry an exit code, so it reports nil without decoding it. Large
// array states (task_list) otherwise cost a full failed decode on every
// projection of their result.
func TestExitCodeFromToolStateSkipsNonObjectState(t *testing.T) {
	array := json.RawMessage(`  [{"id":1,"exit_code":3},{"id":2}]`)
	if got := ExitCodeFromToolState(array); got != nil {
		t.Fatalf("array state exit code = %d, want nil", *got)
	}
	if allocs := testing.AllocsPerRun(10, func() { ExitCodeFromToolState(array) }); allocs != 0 {
		t.Fatalf("array state decoded (%v allocations), want it skipped", allocs)
	}
	if got := ExitCodeFromToolState(json.RawMessage(` {"exit_code":3}`)); got == nil || *got != 3 {
		t.Fatalf("object state exit code = %v, want 3", got)
	}
}

// A reader that decodes only the tool parts must count exactly what the full
// turn decode counts: nameless results resolved from their call, communicate
// excluded, a fold copy taking its ordinal but counting nothing, and a fork
// cut hiding the inherited prefix while its calls still teach names.
func TestObserveToolPartsAgreesWithObserve(t *testing.T) {
	fold := toolResultTurn(llm.ToolResultData{ToolCallID: "c1", IsError: true})
	ordinal := uint64(2)
	fold.OriginalOrdinal = &ordinal
	turns := []schema.Turn{
		toolCallTurn("c1", "read_file"),
		toolResultTurn(llm.ToolResultData{ToolCallID: "c1", IsError: true}),
		fold,
		toolCallTurn("c2", "communicate"),
		toolResultTurn(llm.ToolResultData{ToolCallID: "c2", IsError: true}),
		toolResultTurn(llm.ToolResultData{ToolCallID: "c3", Name: "shell", IsError: true}, llm.ToolResultData{ToolCallID: "c4", Name: "shell"}),
	}
	for _, from := range []int{0, 1, 3, 6} {
		full := NewFailureCounter(from)
		narrow := NewFailureCounter(from)
		for _, turn := range turns {
			full.Observe(turn)
			raw, err := json.Marshal(turn.Message.Content)
			if err != nil {
				t.Fatal(err)
			}
			var parts []ToolPart
			if err := json.Unmarshal(raw, &parts); err != nil {
				t.Fatal(err)
			}
			narrow.ObserveToolParts(turn.OriginalOrdinal != nil, parts)
		}
		if full.Count() != narrow.Count() {
			t.Fatalf("from %d: narrow count %d, full count %d", from, narrow.Count(), full.Count())
		}
	}
}

// A session keeps its counter for life, so the counter may hold only the calls
// still waiting for a result.
func TestFailureCounterForgetsACallItsNamedResultAnswered(t *testing.T) {
	for name, from := range map[string]int{"own entries": 0, "inherited entries": 100} {
		c := NewFailureCounter(from)
		c.Observe(toolCallTurn("answered", "shell"))
		c.Observe(toolCallTurn("waiting", "read_file"))
		c.Observe(toolResultTurn(llm.ToolResultData{ToolCallID: "answered", Name: "shell"}))
		if got := c.Len(); got != 1 {
			t.Errorf("%s: %d calls retained, want only the one waiting", name, got)
		}
	}
}

func TestFailureCounterIgnoresTranscriptOnlyEntries(t *testing.T) {
	plain := []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{ID: "c1", Name: "read_file", Arguments: json.RawMessage(`{}`)}},
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{ToolCallID: "c1", Name: "read_file", Content: "boom", IsError: true}},
		}}),
	}
	count := func(turns []schema.Turn) int {
		counter := NewFailureCounter(0)
		for _, turn := range turns {
			counter.Observe(turn)
		}
		return counter.Count()
	}
	want := count(plain)
	if want == 0 {
		t.Fatal("the fixture counts no failure")
	}
	if got := count(schematest.InterleaveTranscriptOnly(plain)); got != want {
		t.Fatalf("failures = %d, want %d", got, want)
	}
}
