package doctor

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"primeradiant.com/evener/agent/internal/turnwindow"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
)

// transcriptWindow is a range render read without decoding the whole document:
// one skim for the header, each entry line's byte offset, and its public
// position, then a strict decode of only the entries the window renders.
type transcriptWindow struct {
	entries  []transcript.Entry
	turns    []int // parallel to entries; -1 for an unnumbered entry
	total    int   // public entries in the whole transcript
	rendered int   // turns the window selects
}

// transcriptWindowLine is what the window read learns about one non-copy line
// without decoding its entry.
type transcriptWindowLine struct {
	offset int64
	line   int
	turn   int // read_transcript turn number, or -1 for an unnumbered entry
	public bool
}

// loadTranscriptWindow serves a last:N, start:N, or N-M render from one skim
// of the transcript plus a strict decode of the window's entries. ok is false
// when the spec does not select a proper window (a malformed spec, no turns,
// or a range covering the whole document), leaving the caller's full scan to
// answer with its warning and whole-document behavior.
func loadTranscriptWindow(ctx context.Context, path, spec string) (transcriptWindow, bool, error) {
	file, err := openDoctorTranscriptFile(ctx, path)
	if err != nil {
		return transcriptWindow{}, false, fmt.Errorf("read transcript %s: %w", path, err)
	}
	defer file.Close() //nolint:errcheck // read-only file

	lines, err := skimTranscriptWindowEntries(ctx, file)
	if err != nil {
		return transcriptWindow{}, false, err
	}
	total := 0
	for _, line := range lines {
		if line.public {
			total++
		}
	}
	first, last, err := turnwindow.Parse(spec, total)
	if err != nil || (first == 0 && last == total-1) {
		return transcriptWindow{}, false, nil
	}
	if last < first {
		return transcriptWindow{total: total}, true, nil
	}
	start := 0
	if first > 0 {
		start = windowLineIndex(lines, first)
	}
	end := len(lines)
	if last+1 < total {
		end = windowLineIndex(lines, last+1)
	}
	entries, turns, err := materializeTranscriptWindowEntries(ctx, file, lines, start, end)
	if err != nil {
		return transcriptWindow{}, false, err
	}
	return transcriptWindow{
		entries:  entries,
		turns:    turns,
		total:    total,
		rendered: last - first + 1,
	}, true, nil
}

// windowLineIndex finds the skim line carrying the given read_transcript turn.
func windowLineIndex(lines []transcriptWindowLine, turn int) int {
	for i, line := range lines {
		if line.turn == turn {
			return i
		}
	}
	return 0
}

// skimTranscriptWindowEntries is the window read's one pass. Its framing,
// header, and corrupt-line policy follow transcript.Scan: a blank line is
// skipped, an unterminated final line is the skipped tail, and a line that
// does not decode stops the read with the whole-file reader's error. A
// compaction fold copy is dropped before it reaches the line list, exactly as
// the recorded view drops it.
func skimTranscriptWindowEntries(ctx context.Context, r io.Reader) ([]transcriptWindowLine, error) {
	reader := bufio.NewReaderSize(transcript.SettledReader(r), 64*1024)
	var lineBuf transcript.LineBuffer
	headerRead := false
	turn := 0
	lineNumber := 0
	var offset int64
	var lines []transcriptWindowLine
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lineStart := offset
		raw, complete, bytesRead, err := lineBuf.ReadLine(reader, transcript.DefaultMaxLineBytes)
		lineNumber++
		offset += bytesRead
		if err != nil {
			return nil, &transcript.LineError{Line: lineNumber, Err: err}
		}
		if !complete {
			break
		}
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 {
			continue
		}
		if !headerRead {
			if _, err := transcript.DecodeHeader(raw); err != nil {
				return nil, &transcript.LineError{Line: lineNumber, Err: err}
			}
			headerRead = true
			continue
		}
		line, isCopy, err := skimTranscriptWindowLine(raw)
		if err != nil {
			return nil, &transcript.LineError{Line: lineNumber, Err: err}
		}
		if isCopy {
			continue
		}
		line.offset = lineStart
		line.line = lineNumber
		if line.public {
			line.turn = turn
			turn++
		} else {
			line.turn = -1
		}
		lines = append(lines, line)
	}
	if !headerRead {
		return nil, fmt.Errorf("%w: %w", transcript.ErrUnsupportedFormat, transcript.ErrMissingHeader)
	}
	return lines, nil
}

// skimTranscriptWindowLine reads the one thing the window read needs from a
// line: whether it is a fold copy, its public position, and nothing else. It
// requires syntactically valid JSON and a valid record kind, so a line the
// whole-file reader rejects as corrupt still stops the read here.
func skimTranscriptWindowLine(raw []byte) (transcriptWindowLine, bool, error) {
	var record struct {
		Kind string `json:"kind"`
		Turn struct {
			Kind            schema.TurnKind `json:"kind"`
			OriginalOrdinal *uint64         `json:"original_ordinal"`
		} `json:"turn"`
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		// Keep the whole-file reader's error for this line.
		if _, decodeErr := transcript.DecodeEntry(raw); decodeErr != nil {
			return transcriptWindowLine{}, false, decodeErr
		}
		return transcriptWindowLine{}, false, err
	}
	if err := transcript.ValidateRecordKind(record.Kind); err != nil {
		return transcriptWindowLine{}, false, err
	}
	turn := schema.Turn{Kind: record.Turn.Kind, OriginalOrdinal: record.Turn.OriginalOrdinal}
	if turn.OriginalOrdinal != nil {
		return transcriptWindowLine{}, true, nil
	}
	return transcriptWindowLine{public: turn.Kind.PublicTranscript()}, false, nil
}

// materializeTranscriptWindowEntries strictly decodes every line from start to
// end, keeping each entry's read_transcript turn number.
func materializeTranscriptWindowEntries(ctx context.Context, file io.ReadSeeker, lines []transcriptWindowLine, start, end int) ([]transcript.Entry, []int, error) {
	reader := bufio.NewReaderSize(file, 64*1024)
	entries := make([]transcript.Entry, 0, end-start)
	turns := make([]int, 0, end-start)
	for i := start; i < end; i++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		line := lines[i]
		if _, err := file.Seek(line.offset, io.SeekStart); err != nil {
			return nil, nil, fmt.Errorf("seek transcript entry at %d: %w", line.offset, err)
		}
		reader.Reset(file)
		raw, complete, _, err := transcript.ReadLine(reader, transcript.DefaultMaxLineBytes)
		if err != nil {
			return nil, nil, &transcript.LineError{Line: line.line, Err: err}
		}
		if !complete {
			return nil, nil, &transcript.LineError{Line: line.line, Err: fmt.Errorf("entry line at offset %d is truncated", line.offset)}
		}
		entry, err := decodeDoctorTranscriptEntry(bytes.TrimSpace(raw))
		if err != nil {
			return nil, nil, &transcript.LineError{Line: line.line, Err: err}
		}
		if entry.Turn.InPublicTranscript() != line.public {
			return nil, nil, &transcript.LineError{Line: line.line, Err: errors.New("entry scan and strict decode disagree on this entry's public position")}
		}
		entries = append(entries, entry)
		turns = append(turns, line.turn)
	}
	return entries, turns, nil
}
