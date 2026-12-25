package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// transcriptRangeWindow resolves a range spec against the transcript's public
// entry count. The tool layer supplies the resolution its format uses, so the
// entries the range read decodes are exactly the entries the renderer reads.
type transcriptRangeWindow func(total int) (start, end int)

// readTranscriptPublicRange reads a transcript's public projection for a
// markdown render, decoding only the entries the renderer's window covers.
var readTranscriptPublicRange = readPublicTranscriptRange

// readTranscriptPublicOutlineRange reads a transcript's public projection for
// an outline render: the window's entries plus the out-of-window tool results
// the outline's whole-transcript result index reads.
var readTranscriptPublicOutlineRange = readPublicTranscriptOutlineRange

// decodeTranscriptRangeEntry decodes one entry line the range read must
// materialize. It is a seam so a test can measure how much of a transcript a
// range read decodes.
var decodeTranscriptRangeEntry = transcript.DecodeEntry

func readPublicTranscriptRange(ctx context.Context, path, root string, window transcriptRangeWindow) (transcriptData, error) {
	return readPublicTranscriptWindow(ctx, path, root, window, false)
}

func readPublicTranscriptOutlineRange(ctx context.Context, path, root string, window transcriptRangeWindow) (transcriptData, error) {
	return readPublicTranscriptWindow(ctx, path, root, window, true)
}

// readPublicTranscriptWindow is the range-aware read: one scan for the header,
// the public positions, and each entry line's byte offset, then a strict
// decode of only the entries the window (and, for an outline, its result
// index) reads. A reader that cannot seek falls back to the whole-file read,
// whose rows this reproduces.
func readPublicTranscriptWindow(ctx context.Context, path, root string, window transcriptRangeWindow, keepResultOwners bool) (transcriptData, error) {
	f, err := openTranscriptFile(path, root)
	if err != nil {
		return transcriptData{}, fmt.Errorf("open transcript: %w", err)
	}
	defer func() { _ = f.Close() }()
	seeker, ok := f.(io.Seeker)
	if !ok {
		data, err := readTranscriptFull(ctx, path, root)
		if err != nil {
			return transcriptData{}, err
		}
		return publicTranscriptData(data), nil
	}

	header, skims, skipped, err := skimTranscriptEntries(ctx, f)
	if err != nil {
		return transcriptData{}, err
	}
	start, end := window(len(skims))
	targets := transcriptRangeTargets(start, end)
	entries, err := materializeTranscriptEntries(ctx, f, seeker, skims, targets)
	if err != nil {
		return transcriptData{}, err
	}
	if keepResultOwners {
		if err := materializeTranscriptEntriesAt(ctx, f, seeker, skims, entries, missingResultOwners(entries, skims, start, end)); err != nil {
			return transcriptData{}, err
		}
	}
	return transcriptData{Header: header, Entries: entries, Skipped: skipped}, nil
}

func transcriptRangeTargets(start, end int) []int {
	if end < start {
		return nil
	}
	targets := make([]int, 0, end-start+1)
	for i := start; i <= end; i++ {
		targets = append(targets, i)
	}
	return targets
}

// missingResultOwners names the out-of-window entries holding the first result
// for a tool call the window's assistant turns make. An outline indexes
// results over every entry, so those results supply the status and size of a
// rendered call even though their own turn is not rendered.
func missingResultOwners(materialized []transcript.Entry, skims []transcriptLineSkim, start, end int) []int {
	firstOwner := make(map[string]int, len(skims))
	for i, skim := range skims {
		for _, id := range skim.results {
			if _, seen := firstOwner[id]; !seen {
				firstOwner[id] = i
			}
		}
	}
	seen := make(map[int]bool)
	var extra []int
	for i := start; i <= end; i++ {
		for j := range materialized[i].Turn.Message.Content {
			part := &materialized[i].Turn.Message.Content[j]
			if part.Kind != llm.ContentToolCall || part.ToolCall == nil {
				continue
			}
			owner, ok := firstOwner[part.ToolCall.ID]
			if !ok || (owner >= start && owner <= end) || seen[owner] {
				continue
			}
			seen[owner] = true
			extra = append(extra, owner)
		}
	}
	return extra
}

// materializeTranscriptEntries builds the public entry slice: full decodes for
// the target public positions, link-only stubs everywhere else. The stubs carry
// the tool-call and tool-result identifiers the renderers' whole-transcript
// scans read, so a stub is indistinguishable from a decoded entry to every
// consumer of an out-of-window entry.
func materializeTranscriptEntries(ctx context.Context, r io.Reader, seeker io.Seeker, skims []transcriptLineSkim, targets []int) ([]transcript.Entry, error) {
	entries := make([]transcript.Entry, len(skims))
	for i, skim := range skims {
		entries[i] = skim.stubEntry(i)
	}
	if err := materializeTranscriptEntriesAt(ctx, r, seeker, skims, entries, targets); err != nil {
		return nil, err
	}
	return entries, nil
}

// materializeTranscriptEntriesAt replaces entries[target] with a strict decode
// of the entry's own line.
func materializeTranscriptEntriesAt(ctx context.Context, r io.Reader, seeker io.Seeker, skims []transcriptLineSkim, entries []transcript.Entry, targets []int) error {
	reader := bufio.NewReaderSize(r, 64*1024)
	for _, target := range targets {
		if err := ctx.Err(); err != nil {
			return err
		}
		skim := skims[target]
		if _, err := seeker.Seek(skim.offset, io.SeekStart); err != nil {
			return fmt.Errorf("seek transcript entry at %d: %w", skim.offset, err)
		}
		reader.Reset(r)
		line, complete, _, err := transcript.ReadLine(reader, transcript.DefaultMaxLineBytes)
		if err != nil {
			return &transcript.LineError{Line: skim.line, Err: err}
		}
		if !complete {
			return &transcript.LineError{Line: skim.line, Err: fmt.Errorf("entry line at offset %d is truncated", skim.offset)}
		}
		decoded, err := decodeTranscriptRangeEntry(bytes.TrimSpace(line))
		if err != nil {
			return &transcript.LineError{Line: skim.line, Err: err}
		}
		projected, include := publicTranscriptEntry(decoded)
		if !include {
			return &transcript.LineError{Line: skim.line, Err: errors.New("entry scan and strict decode disagree on this entry's public position")}
		}
		projected.Seq = target
		entries[target] = projected
	}
	return nil
}

// transcriptLineSkim is what a range read learns about one line without
// decoding its entry: where it starts, whether it holds a public position, and
// the tool-call links a renderer's whole-transcript scans read.
type transcriptLineSkim struct {
	offset  int64
	line    int
	kind    schema.TurnKind
	public  bool
	calls   []transcriptToolLink
	results []string
}

type transcriptToolLink struct {
	ID   string
	Name string
}

// stubEntry is the out-of-window stand-in for a public entry: its kind plus the
// identifiers tool pairing reads. The renderers never read an out-of-window
// entry's body.
func (s transcriptLineSkim) stubEntry(seq int) transcript.Entry {
	entry := transcript.Entry{Kind: "entry", Seq: seq, Turn: schema.Turn{Kind: s.kind}}
	for _, link := range s.calls {
		entry.Turn.Message.Content = append(entry.Turn.Message.Content, llm.ContentPart{
			Kind:     llm.ContentToolCall,
			ToolCall: &llm.ToolCallData{ID: link.ID, Name: link.Name},
		})
	}
	for _, id := range s.results {
		entry.Turn.Message.Content = append(entry.Turn.Message.Content, llm.ContentPart{
			Kind:       llm.ContentToolResult,
			ToolResult: &llm.ToolResultData{ToolCallID: id},
		})
	}
	return entry
}

// skimTranscriptEntries is the range read's one scan. Its framing, header, and
// corrupt-line policy follow transcript.Scan: the first non-blank complete line
// is the header, an unterminated final line is the skipped tail, and a line
// that does not decode stops the read with the whole-file reader's error.
func skimTranscriptEntries(ctx context.Context, r io.Reader) (transcript.Header, []transcriptLineSkim, int, error) {
	reader := bufio.NewReaderSize(transcript.SettledReader(r), 64*1024)
	var lineBuf transcript.LineBuffer
	var header transcript.Header
	headerRead := false
	skipped := 0
	lineNumber := 0
	var offset int64
	var skims []transcriptLineSkim
	for {
		if err := ctx.Err(); err != nil {
			return transcript.Header{}, nil, 0, err
		}
		lineStart := offset
		line, complete, bytesRead, err := lineBuf.ReadLine(reader, transcript.DefaultMaxLineBytes)
		lineNumber++
		offset += bytesRead
		if err != nil {
			return transcript.Header{}, nil, 0, &transcript.LineError{Line: lineNumber, Err: err}
		}
		if !complete {
			if bytesRead > 0 {
				skipped = 1
			}
			break
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if !headerRead {
			header, err = transcript.DecodeHeader(line)
			if err != nil {
				return transcript.Header{}, nil, 0, &transcript.LineError{Line: lineNumber, Err: err}
			}
			headerRead = true
			continue
		}
		skim, err := skimTranscriptLine(line)
		if err != nil {
			return transcript.Header{}, nil, 0, &transcript.LineError{Line: lineNumber, Err: err}
		}
		if !skim.public {
			continue
		}
		skim.offset = lineStart
		skim.line = lineNumber
		skims = append(skims, skim)
	}
	if !headerRead {
		return transcript.Header{}, nil, 0, fmt.Errorf("%w: %w", transcript.ErrUnsupportedFormat, transcript.ErrMissingHeader)
	}
	return header, skims, skipped, nil
}

// skimTranscriptLine reads the one thing a range read needs from a line: its
// record kind, the turn's public position, and the tool links pairing reads.
// It validates the record boundary and requires syntactically valid JSON, so a
// line the whole-file reader rejects as corrupt still stops the read here.
func skimTranscriptLine(line []byte) (transcriptLineSkim, error) {
	var record struct {
		Kind string `json:"kind"`
		Turn struct {
			Kind            schema.TurnKind `json:"kind"`
			OriginalOrdinal *uint64         `json:"original_ordinal"`
			Message         struct {
				Content []struct {
					Kind     llm.ContentKind `json:"kind"`
					ToolCall *struct {
						ID   string `json:"id"`
						Name string `json:"name"`
					} `json:"tool_call"`
					ToolResult *struct {
						ToolCallID string `json:"tool_call_id"`
					} `json:"tool_result"`
				} `json:"content"`
			} `json:"message"`
		} `json:"turn"`
	}
	if err := json.Unmarshal(line, &record); err != nil {
		// Keep the whole-file reader's error for this line: it names the
		// boundary or decode failure the caller would have seen.
		if _, decodeErr := transcript.DecodeEntry(line); decodeErr != nil {
			return transcriptLineSkim{}, decodeErr
		}
		return transcriptLineSkim{}, err
	}
	if err := transcript.ValidateRecordKind(record.Kind); err != nil {
		return transcriptLineSkim{}, err
	}
	turn := schema.Turn{Kind: record.Turn.Kind, OriginalOrdinal: record.Turn.OriginalOrdinal}
	skim := transcriptLineSkim{kind: turn.Kind}
	skim.public = turn.InPublicTranscript()
	for i := range record.Turn.Message.Content {
		part := &record.Turn.Message.Content[i]
		switch {
		case part.Kind == llm.ContentToolCall && part.ToolCall != nil && part.ToolCall.ID != "":
			skim.calls = append(skim.calls, transcriptToolLink{ID: part.ToolCall.ID, Name: part.ToolCall.Name})
		case part.Kind == llm.ContentToolResult && part.ToolResult != nil && part.ToolResult.ToolCallID != "":
			skim.results = append(skim.results, part.ToolResult.ToolCallID)
		}
	}
	return skim, nil
}

// transcriptLinePublic is skimTranscriptLine's publicness verdict for callers
// that need only that.
func transcriptLinePublic(line []byte) (bool, error) {
	skim, err := skimTranscriptLine(line)
	if err != nil {
		return false, err
	}
	return skim.public, nil
}

// countPublicTranscriptEntriesSkim counts a transcript's public entries without
// decoding them.
func countPublicTranscriptEntriesSkim(ctx context.Context, path, root string) (int, error) {
	f, err := openTranscriptFile(path, root)
	if err != nil {
		return 0, fmt.Errorf("open transcript: %w", err)
	}
	defer func() { _ = f.Close() }()
	_, skims, _, err := skimTranscriptEntries(ctx, f)
	if err != nil {
		return 0, err
	}
	return len(skims), nil
}
