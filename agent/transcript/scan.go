package transcript

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"strings"
)

// ErrMissingHeader marks a transcript with no complete, non-blank line to hold
// its header: an empty file, or one holding only a torn first line.
var ErrMissingHeader = errors.New("missing transcript header")

// LineError locates a failure in a transcript read at the physical line
// (counting blanks, 1-based) that caused it. Err keeps its own identity, so
// errors.Is still reaches ErrLineTooLong, ErrUnsupportedFormat and the rest.
type LineError struct {
	Line int
	Err  error
}

func (e *LineError) Error() string { return fmt.Sprintf("transcript line %d: %v", e.Line, e.Err) }

func (e *LineError) Unwrap() error { return e.Err }

// ScanResult is what a whole-transcript read learned beyond the entries it
// handed to the visitor.
type ScanResult struct {
	Header Header
	// TornTail reports an unterminated final line that was skipped: a write
	// the crash cut short, not a record.
	TornTail bool
}

// Scan reads a whole transcript: the header, then every complete entry in
// order, strictly decoded. It is the one reader loop for callers that want the
// whole file; limits and error policy are theirs to choose.
//
//   - maxLineBytes bounds one record's payload (non-positive means
//     DefaultMaxLineBytes); an over-limit record fails the scan with
//     ErrLineTooLong.
//   - An unterminated final line is skipped and reported as TornTail. Any
//     corrupt complete line fails the scan. The lines of a compaction commit
//     that the torn line cut short are skipped with it (see SettledReader).
//   - Read, header and entry failures are returned as *LineError. A transcript
//     with no header is ErrUnsupportedFormat and ErrMissingHeader.
//   - visit receives each entry with its trimmed raw line, which the caller
//     owns and may retain. An error from visit stops the scan and is returned
//     as is. visit may be nil.
//   - ctx is checked before each line.
//
// Callers that must track byte offsets, resume past an over-limit record, or
// read a range of the file keep their own loop over ReadLine.
func Scan(ctx context.Context, r io.Reader, maxLineBytes int, visit func(line []byte, entry Entry) error) (ScanResult, error) {
	return scanTranscript(ctx, r, maxLineBytes, visit, LineBuffer{})
}

func scanTranscript(ctx context.Context, r io.Reader, maxLineBytes int, visit func(line []byte, entry Entry) error, scratch LineBuffer) (ScanResult, error) {
	reader := bufio.NewReaderSize(SettledReader(r), 64*1024)
	read := ReadLine
	opts := strictDecoderOptions
	if visit == nil {
		// Only a visitor can retain the raw line across reads.
		read = scratch.ReadLine
		opts = validationOptions()
	}
	var result ScanResult
	headerRead := false
	lineNumber := 0
	for {
		if err := ctx.Err(); err != nil {
			return ScanResult{}, err
		}
		line, complete, bytesRead, err := read(reader, maxLineBytes)
		lineNumber++
		if err != nil {
			return ScanResult{}, &LineError{Line: lineNumber, Err: err}
		}
		if !complete {
			result.TornTail = bytesRead > 0
			break
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if !headerRead {
			result.Header, err = DecodeHeader(line)
			if err != nil {
				return ScanResult{}, &LineError{Line: lineNumber, Err: err}
			}
			headerRead = true
			continue
		}
		entry, err := decodeEntry(line, opts)
		if err != nil {
			return ScanResult{}, &LineError{Line: lineNumber, Err: err}
		}
		if visit != nil {
			if err := visit(line, entry); err != nil {
				return ScanResult{}, err
			}
		}
	}
	if !headerRead {
		return ScanResult{}, fmt.Errorf("%w: %w", ErrUnsupportedFormat, ErrMissingHeader)
	}
	return result, nil
}

// No entry escapes a validation-only scan. Avoid retaining message payloads
// that do not participate in finalizeEntry's validity checks. The strict
// decoder still checks field types, unknown members and notice payloads.
func validationOptions() jsonv2.Options {
	var media []byte
	return jsonv2.JoinOptions(strictDecoderOptions, jsonv2.WithUnmarshalers(jsonv2.JoinUnmarshalers(
		jsonv2.UnmarshalFromFunc(func(d *jsontext.Decoder, _ *string) error {
			if d.PeekKind() == '"' && messagePartField(d) == "text" {
				return d.SkipValue()
			}
			return errors.ErrUnsupported
		}),
		jsonv2.UnmarshalFromFunc(func(d *jsontext.Decoder, _ *[]byte) error {
			switch messagePartField(d) {
			case "tool_result/image_data", "image/data", "audio/data", "document/data":
				// Keep the standard base64 and byte-array rules, reusing one destination.
				return jsonv2.UnmarshalDecode(d, &media, jsonv2.WithUnmarshalers(nil))
			}
			return errors.ErrUnsupported
		}),
		jsonv2.UnmarshalFromFunc(validateToolContent),
	)))
}

func messagePartField(d *jsontext.Decoder) string {
	if depth := d.StackDepth(); depth != 5 && depth != 6 {
		return ""
	}
	rest, ok := strings.CutPrefix(string(d.StackPointer()), "/turn/message/content/")
	if !ok {
		return ""
	}
	_, field, _ := strings.Cut(rest, "/") // array index, then the field within that part
	return field
}

// Decoding into any accepts every JSON shape but rejects numbers outside
// float64 range. Check each number without building the array or object tree.
func validateToolContent(d *jsontext.Decoder, _ *any) error {
	if messagePartField(d) != "tool_result/content" {
		return errors.ErrUnsupported
	}
	depth := d.StackDepth()
	for {
		token, err := d.ReadToken()
		if err != nil {
			return err
		}
		if token.Kind() == '0' {
			if _, err := token.Float(); err != nil {
				return err
			}
		}
		if d.StackDepth() == depth {
			return nil
		}
	}
}
