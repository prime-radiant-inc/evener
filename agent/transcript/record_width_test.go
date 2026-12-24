package transcript

import (
	"bufio"
	"bytes"
	"io"
	"strings"
	"testing"
)

// repeatedByteReader yields one byte forever, so a test can stream a wide line
// without holding a copy of it.
type repeatedByteReader byte

func (b repeatedByteReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}

// TestReadLineAcceptsAnyRecordTheWriterCanWrite pins the writer/reader
// contract: the writer never refuses a turn, so the readers' default framing
// must return every record it can write, however wide. The record is wider
// than the largest budget a transcript reader has used.
func TestReadLineAcceptsAnyRecordTheWriterCanWrite(t *testing.T) {
	const width = 129 << 20
	source := io.MultiReader(io.LimitReader(repeatedByteReader('x'), width), strings.NewReader("\n{}\n"))
	reader := bufio.NewReader(source)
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
