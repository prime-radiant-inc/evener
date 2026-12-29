package transcriptview

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/turnwindow"
	"primeradiant.com/evener/agent/schema"
)

// MarkdownOptions are the range and expansion options for a markdown read.
type MarkdownOptions struct {
	Range       string
	ExpandTurn  *int
	OffsetBytes int
	MaxBytes    int
}

// OutlineOptions are the range options for an outline read.
type OutlineOptions struct {
	Range string
}

// RawOptions are the range options for a raw JSONL read.
type RawOptions struct {
	Range string
}

// ReadMarkdownPage builds the markdown envelope for the resolved transcript.
// When rangeArg is non-empty and malformed, it falls back to the smart default
// range, sets meta.range_warning, and surfaces the warning in the content. Valid
// ranges (including empty) produce no warning.
//
// When turns_rendered < turns_total, a self-announcing window line is spliced
// after the document header so a default read never silently masquerades as the
// whole session.
func ReadMarkdownPage(ctx context.Context, path, root, ref string, meta schema.SessionMeta, opts MarkdownOptions) (MarkdownEnvelope, error) {
	rangeArg, expandTurn, offsetBytes, maxBytes := opts.Range, opts.ExpandTurn, opts.OffsetBytes, opts.MaxBytes
	var data Data
	var err error
	if expandTurn == nil {
		// The range read decodes only the entries this render's window shows.
		// An expansion retains every line, so it keeps the whole-file read.
		data, err = readTranscriptPublicRange(ctx, path, root, func(total int) (int, int) {
			return parseRange(rangeArg, total)
		})
	} else {
		data, err = readTranscriptFullWithEntryLines(ctx, path, root)
	}
	if err != nil {
		return MarkdownEnvelope{}, err
	}
	if expandTurn != nil {
		data = publicTranscriptData(data)
	}

	// Try the strict parser; on a malformed spec, fall back to the default and
	// record a warning. parseRangeErr never errors on "".
	effectiveRange := rangeArg
	var rangeWarning string
	if _, _, err := parseRangeErr(rangeArg, len(data.Entries)); err != nil {
		rangeWarning = fmt.Sprintf("invalid range %q; rendered the default instead. Accepted: %s", rangeArg, turnwindow.Grammar)
		effectiveRange = ""
	}

	var exact []byte
	var expansionFirst int
	if expandTurn != nil {
		first, last, ok := resolvePinnedSpan(data.Entries, *expandTurn)
		if !ok {
			return MarkdownEnvelope{}, fmt.Errorf("invalid_request: expand_turn %d does not identify a transcript turn", *expandTurn)
		}
		expansionFirst = first
		// Without a range, an expansion shows just the expanded turn's span,
		// not the default window around it. A malformed range keeps the
		// default its warning names.
		if rangeArg == "" {
			effectiveRange = fmt.Sprintf("%d-%d", first, last)
		}
	}

	renderOpt := renderOpts{meta: meta, fullResultFor: expandTurn}
	var boundedExpansion bool
	if expandTurn != nil {
		renderOpt.fullResultFor = &expansionFirst
		exact, err = transcriptExpansionJSONL(data, *expandTurn)
		if err != nil {
			return MarkdownEnvelope{}, err
		}
		if maxBytes == 0 {
			maxBytes = defaultExpansionBytes
		}
		if offsetBytes > len(exact) {
			return MarkdownEnvelope{}, fmt.Errorf("invalid_request: offset_bytes %d exceeds expanded turn length %d", offsetBytes, len(exact))
		}
		// A page-wise expansion serves the expanded turn as head/tail evidence
		// rather than its full body. Deciding here, before the render, keeps the
		// page-wise shape to one render of the transcript.
		boundedExpansion = offsetBytes > 0 || len(exact) > maxBytes
		if boundedExpansion {
			renderOpt.headTailEvidenceFor = &expansionFirst
		}
	}
	content, rmeta := renderTranscriptForRead(data.Header, data.Entries, effectiveRange, renderOpt)
	if boundedExpansion {
		rmeta.Truncated = true
	}
	var expansion *TurnExpansion
	var continuation *TurnContinuation
	if expandTurn != nil {
		end := min(offsetBytes+maxBytes, len(exact))
		chunk := exact[offsetBytes:end]
		expansion = &TurnExpansion{
			ExpandTurn:     *expandTurn,
			OffsetBytes:    offsetBytes,
			BytesReturned:  len(chunk),
			TotalBytes:     len(exact),
			Representation: transcriptV2JSONLRepresentation,
		}
		if utf8.Valid(chunk) {
			expansion.Encoding = "utf8"
			expansion.Data = string(chunk)
		} else {
			expansion.Encoding = "base64"
			expansion.Data = base64.StdEncoding.EncodeToString(chunk)
		}
		if end < len(exact) {
			continuation = &TurnContinuation{ExpandTurn: *expandTurn, OffsetBytes: end}
		}
	}
	if rmeta.RangeError != "" {
		return MarkdownEnvelope{}, errors.New(rmeta.RangeError)
	}

	// Surface a range warning prominently when a malformed range was given.
	if rangeWarning != "" {
		content = spliceRangeWarning(content, rangeWarning, &rmeta.Evidence)
	}

	// Self-announcing window: when the render is a window (not the whole session),
	// splice a line after the header naming the window so the model knows it is
	// seeing a subset. We compute start/end from the effective (clamped) range to
	// report honest first/last turn numbers.
	if rmeta.TurnsRendered < rmeta.TurnsTotal && rmeta.SelectedTurns == nil {
		content = spliceWindowLine(content, rmeta)
	}

	envelope := MarkdownEnvelope{
		TranscriptRef: ref,
		Format:        FormatMarkdown,
		ContentType:   "text/markdown",
		Content:       content,
		Meta: MarkdownMeta{
			TurnsTotal:          rmeta.TurnsTotal,
			Range:               rmeta.Range,
			TurnsRendered:       rmeta.TurnsRendered,
			Truncated:           rmeta.Truncated,
			ElidedTurns:         rmeta.ElidedTurns,
			SkippedCorruptLines: data.Skipped,
			RangeWarning:        rangeWarning,
		},
		Expansion:    expansion,
		Continuation: continuation,
	}
	bounded, err := boundReadMarkdownEnvelope(envelope, &rmeta.Evidence)
	if err != nil {
		return MarkdownEnvelope{}, err
	}
	return bounded, nil
}

func boundReadMarkdownEnvelope(envelope MarkdownEnvelope, evidence ...*transcriptEvidence) (MarkdownEnvelope, error) {
	return boundReadMarkdownEnvelopeWithHint(envelope, transcriptExpansionReadHint, evidence...)
}

func boundReadMarkdownEnvelopeWithHint(envelope MarkdownEnvelope, exactReadHint string, evidence ...*transcriptEvidence) (MarkdownEnvelope, error) {
	encoded, err := json.MarshalIndent(envelope, "", "  ")
	if err != nil {
		return MarkdownEnvelope{}, fmt.Errorf("encode transcript expansion: %w", err)
	}
	if len(encoded) <= HardCapChars {
		return envelope, nil
	}
	if envelope.Expansion == nil {
		// Reuse the measurement above: the envelope is unchanged, and struct
		// marshaling is deterministic, so re-serializing here would reproduce
		// the exact same bytes. Skips one redundant full MarshalIndent probe.
		return boundReadMarkdownContentWithHintSized(envelope, HardCapChars, exactReadHint, encoded, evidence...)
	}

	raw, err := envelope.Expansion.DecodedBytes()
	if err != nil {
		return MarkdownEnvelope{}, err
	}

	// The caller's max_bytes budget applies to raw expansion bytes. Shrink the
	// human markdown first so JSON escaping never changes that paging contract.
	bounded, boundErr := boundReadMarkdownContentWithHintSized(envelope, HardCapChars, exactReadHint, encoded, evidence...)
	if boundErr == nil {
		return bounded, nil
	}

	// An unusually escape-heavy expansion can exceed the serialized hard cap by
	// itself. Keep the hard backstop by fitting the largest honest raw prefix.
	empty := transcriptEnvelopeWithExpansionBytes(envelope, nil)
	contentTarget := HardCapChars - min(64<<10, HardCapChars/3)
	empty, err = boundReadMarkdownContentWithHint(empty, contentTarget, exactReadHint, evidence...)
	if err != nil {
		return MarkdownEnvelope{}, err
	}
	envelope.Content = empty.Content
	envelope.Meta.Truncated = envelope.Meta.Truncated || empty.Meta.Truncated

	best, err := largestTranscriptExpansionPrefix(envelope, raw, HardCapChars)
	if err != nil {
		return MarkdownEnvelope{}, err
	}
	if best == 0 {
		candidate := transcriptEnvelopeWithExpansionBytes(envelope, nil)
		encoded, encodeErr := json.MarshalIndent(candidate, "", "  ")
		if encodeErr != nil {
			return MarkdownEnvelope{}, fmt.Errorf("encode transcript expansion: %w", encodeErr)
		}
		if len(encoded) > HardCapChars || len(raw) > 0 {
			return MarkdownEnvelope{}, fmt.Errorf("transcript expansion metadata exceeds %d-byte output limit", HardCapChars)
		}
		return candidate, nil
	}
	return transcriptEnvelopeWithExpansionBytes(envelope, raw[:best]), nil
}

func boundReadMarkdownContentWithHint(envelope MarkdownEnvelope, maxEncodedBytes int, exactReadHint string, evidence ...*transcriptEvidence) (MarkdownEnvelope, error) {
	encoded, err := json.MarshalIndent(envelope, "", "  ")
	if err != nil {
		return MarkdownEnvelope{}, fmt.Errorf("encode transcript envelope: %w", err)
	}
	return boundReadMarkdownContentWithHintSized(envelope, maxEncodedBytes, exactReadHint, encoded, evidence...)
}

// boundReadMarkdownContentWithHintSized is boundReadMarkdownContentWithHint
// with the initial serialized size already measured. Callers pass the exact
// bytes from a MarshalIndent of the identical envelope value, so every size
// comparison below observes the same length a fresh probe would produce and
// truncation boundaries cannot shift; only the redundant re-serialize is gone.
func boundReadMarkdownContentWithHintSized(envelope MarkdownEnvelope, maxEncodedBytes int, exactReadHint string, encoded []byte, evidence ...*transcriptEvidence) (MarkdownEnvelope, error) {
	if len(encoded) <= maxEncodedBytes {
		return envelope, nil
	}

	original := envelope.Content
	// RuneCountInString reports the same count as len([]rune(original)) without
	// allocating a full rune slice over up-to-200k content.
	keep := utf8.RuneCountInString(original)
	headEnd, tailStart := len(original), len(original)
	for len(encoded) > maxEncodedBytes && keep > 0 {
		next := keep * maxEncodedBytes / len(encoded)
		if next >= keep {
			next = keep - 1
		}
		keep = next
		envelope.Content, headEnd, tailStart = boundTurnEvidenceIntervals(original, keep, exactReadHint)
		envelope.Meta.Truncated = true
		var err error
		encoded, err = json.MarshalIndent(envelope, "", "  ")
		if err != nil {
			return MarkdownEnvelope{}, fmt.Errorf("encode transcript envelope: %w", err)
		}
	}
	if len(encoded) > maxEncodedBytes {
		return MarkdownEnvelope{}, fmt.Errorf("transcript metadata exceeds %d-byte output limit", maxEncodedBytes)
	}
	for _, e := range evidence {
		if e != nil && !e.retain(headEnd, tailStart, len(original), len(envelope.Content)) {
			return MarkdownEnvelope{}, errors.New(userRangeTooLarge)
		}
	}
	return envelope, nil
}

// largestTranscriptExpansionPrefix searches UTF-8 and base64 candidates
// separately. Within each encoding the serialized size is monotone; switching
// encodings at an incomplete rune boundary is not.
func largestTranscriptExpansionPrefix(envelope MarkdownEnvelope, raw []byte, maxEncodedBytes int) (int, error) {
	if len(raw) == 0 {
		return 0, nil
	}
	full := transcriptEnvelopeWithExpansionBytes(envelope, raw)
	encoded, err := json.MarshalIndent(full, "", "  ")
	if err != nil {
		return 0, fmt.Errorf("encode transcript expansion: %w", err)
	}
	if len(encoded) <= maxEncodedBytes {
		return len(raw), nil
	}

	valid, invalid := transcriptExpansionPrefixClasses(raw)
	bestValid, err := largestFittingTranscriptPrefix(envelope, raw, valid, maxEncodedBytes)
	if err != nil {
		return 0, err
	}
	bestInvalid, err := largestFittingTranscriptPrefix(envelope, raw, invalid, maxEncodedBytes)
	if err != nil {
		return 0, err
	}
	return max(bestValid, bestInvalid), nil
}

func transcriptExpansionPrefixClasses(raw []byte) (valid, invalid []int) {
	for offset := 0; offset < len(raw); {
		_, size := utf8.DecodeRune(raw[offset:])
		if size == 1 && raw[offset] >= utf8.RuneSelf {
			for end := offset + 1; end <= len(raw); end++ {
				invalid = append(invalid, end)
			}
			break
		}
		for end := offset + 1; end < offset+size && end <= len(raw); end++ {
			invalid = append(invalid, end)
		}
		offset += size
		if offset <= len(raw) {
			valid = append(valid, offset)
		}
	}
	return valid, invalid
}

func largestFittingTranscriptPrefix(envelope MarkdownEnvelope, raw []byte, candidates []int, maxEncodedBytes int) (int, error) {
	best := 0
	for low, high := 0, len(candidates)-1; low <= high; {
		mid := low + (high-low)/2
		n := candidates[mid]
		candidate := transcriptEnvelopeWithExpansionBytes(envelope, raw[:n])
		encoded, err := json.MarshalIndent(candidate, "", "  ")
		if err != nil {
			return 0, fmt.Errorf("encode transcript expansion: %w", err)
		}
		if len(encoded) <= maxEncodedBytes {
			best = n
			low = mid + 1
		} else {
			high = mid - 1
		}
	}
	return best, nil
}

// DecodedBytes returns the original page bytes, even when a page splits a UTF-8 sequence.
func (expansion *TurnExpansion) DecodedBytes() ([]byte, error) {
	if expansion.Encoding == "base64" {
		decoded, err := base64.StdEncoding.DecodeString(expansion.Data)
		if err != nil {
			return nil, fmt.Errorf("decode transcript expansion: %w", err)
		}
		return decoded, nil
	}
	return []byte(expansion.Data), nil
}

func transcriptEnvelopeWithExpansionBytes(envelope MarkdownEnvelope, data []byte) MarkdownEnvelope {
	expansion := *envelope.Expansion
	expansion.BytesReturned = len(data)
	if utf8.Valid(data) {
		expansion.Encoding = "utf8"
		expansion.Data = string(data)
	} else {
		expansion.Encoding = "base64"
		expansion.Data = base64.StdEncoding.EncodeToString(data)
	}
	envelope.Expansion = &expansion
	end := expansion.OffsetBytes + len(data)
	if end < expansion.TotalBytes {
		envelope.Continuation = &TurnContinuation{ExpandTurn: expansion.ExpandTurn, OffsetBytes: end}
	} else {
		envelope.Continuation = nil
	}
	return envelope
}

// FormatOutline is the outline read format.
const FormatOutline = "outline"

// ReadOutline builds the outline envelope for the resolved transcript. When
// rangeArg is non-empty and malformed, it falls back to the full session (no
// range applied) so the model is never silently wrong. Valid ranges produce the
// filtered outline with absolute turn numbers.
func ReadOutline(ctx context.Context, path, root, ref string, opts OutlineOptions) (OutlineEnvelope, error) {
	rangeArg := opts.Range
	data, err := readTranscriptPublicOutlineRange(ctx, path, root, func(total int) (int, int) {
		if rangeArg == "" {
			return 0, total - 1
		}
		if start, end, err := parseRangeErr(rangeArg, total); err == nil {
			return start, end
		}
		return 0, total - 1
	})
	if err != nil {
		return OutlineEnvelope{}, err
	}

	n := len(data.Entries)
	start, end := 0, n-1

	if rangeArg != "" {
		if s, e, err := parseRangeErr(rangeArg, n); err == nil {
			start, end = s, e
		}
		// Malformed range: silently fall back to the full session (start=0, end=n-1).
		// The outline is always bounded by boundOutline so no runaway output.
	}

	content, truncated, elidedTurns := renderOutline(data.Entries, start, end)

	return OutlineEnvelope{
		TranscriptRef: ref,
		Format:        FormatOutline,
		TurnsTotal:    n,
		Content:       content,
		Truncated:     truncated,
		ElidedTurns:   elidedTurns,
		Hint:          outlineHint,
	}, nil
}

// FormatJSONL is the raw semantic JSONL read format.
const FormatJSONL = "jsonl"

var readRawLinesForRange = rawLinesForRange

// countPublicTranscriptEntries reports how many public entries a transcript
// holds. It is a seam so a test can prove the scan's count agrees with a full
// decode of every line.
var countPublicTranscriptEntries = countPublicTranscriptEntriesSkim

// renderTranscriptForRead is the read path's renderer, held as a variable so a
// test can count how many times one transcript read renders the entries.
// Production always uses renderTranscript.
var renderTranscriptForRead = renderTranscript

// RawEnvelope is the wire shape for bounded semantic transcript-v2 NDJSON.
type RawEnvelope struct {
	TranscriptRef string  `json:"transcript_ref,omitempty"`
	Format        string  `json:"format"`
	ContentType   string  `json:"content_type"`
	Content       string  `json:"content"`
	Meta          RawMeta `json:"meta"`
}

// RawMeta is the meta block for a raw JSONL read.
type RawMeta struct {
	LinesReturned       int    `json:"lines_returned"`
	Truncated           bool   `json:"truncated"`
	SkippedCorruptLines int    `json:"skipped_corrupt_lines"`
	Hint                string `json:"hint,omitempty"`
	RangeWarning        string `json:"range_warning,omitempty"`
}

// ReadRaw returns the semantic JSONL header and entry lines for the range,
// bounded by the 200k hard cap (head-only, valid NDJSON). A
// malformed range falls back to the default and records range_warning; expand_turn
// does not apply to raw output.
func ReadRaw(ctx context.Context, path, root, ref string, opts RawOptions) (RawEnvelope, error) {
	rangeArg := opts.Range
	total, err := countPublicTranscriptEntries(ctx, path, root)
	if err != nil {
		return RawEnvelope{}, err
	}

	effectiveRange := rangeArg
	var rangeWarning string
	if _, _, err := parseRangeErr(rangeArg, total); err != nil {
		rangeWarning = fmt.Sprintf("invalid range %q; rendered the default instead. Accepted: %s", rangeArg, turnwindow.Grammar)
		effectiveRange = ""
	}

	start, end := parseRange(effectiveRange, total)
	content, lines, skipped, truncated, err := readRawLinesForRange(ctx, path, root, start, end)
	if err != nil {
		return RawEnvelope{}, err
	}
	return RawEnvelope{
		TranscriptRef: ref,
		Format:        FormatJSONL,
		ContentType:   "application/x-ndjson",
		Content:       content,
		Meta: RawMeta{
			LinesReturned:       lines,
			Truncated:           truncated,
			SkippedCorruptLines: skipped,
			Hint:                "semantic transcript-v2 NDJSON; system-prompt and provider API data are excluded. For comprehension use format=markdown.",
			RangeWarning:        rangeWarning,
		},
	}, nil
}

// spliceWindowLine splices a self-announcing window line after the document header.
// It names the ACTUAL rendered turn span — readMeta.FirstRendered/LastRendered, which
// the engine computes after range selection AND budget trimming — so the line can
// never announce turns that are not on screen, regardless of range anchor or how much
// the conversation budget trimmed. Emitted only for a non-empty render; the caller
// invokes it only when the render is a partial window (turns_rendered < turns_total).
func spliceWindowLine(content string, rm readMeta) string {
	if rm.TurnsRendered <= 0 || rm.LastRendered < rm.FirstRendered {
		return content
	}
	line := fmt.Sprintf(
		"\n_Showing turns %d–%d of %d. For the whole shape use format=outline; for other turns set range._\n",
		rm.FirstRendered, rm.LastRendered, rm.TurnsTotal,
	)
	return spliceAfterHeader(content, line, &rm.Evidence)
}

// spliceRangeWarning inserts a one-line range warning after the document header block.
func spliceRangeWarning(content, warning string, evidence ...*transcriptEvidence) string {
	warningLine := fmt.Sprintf("\n> [range warning] %s\n", warning)
	return spliceAfterHeader(content, warningLine, evidence...)
}
