package delegatestore

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"unicode"

	"primeradiant.com/evener/agent/internal/filecheck"
	"primeradiant.com/evener/agent/internal/linecap"
)

// DefaultMaxLineBytes is the per-line bound ScanEvents/ScanEventsFrom apply
// when a call leaves ScanLimits.MaxLineBytes at 0, and it places no limit: the
// store never refuses a batch, and a delegate_created event embeds the full
// frozen role prompt and skill bodies (agent/internal/delegatestore/record.go),
// so a reader of the journal must accept every line the store can write. A
// caller that wants a memory budget for one line sets MaxLineBytes itself and
// handles ErrLineTooLong.
const DefaultMaxLineBytes = math.MaxInt

// openScanEventsFile opens a journal for scanning; a test swaps it to
// observe the reads a scan issues. Production never assigns it.
var openScanEventsFile = func(path string) (io.ReadSeekCloser, error) {
	return os.Open(path)
}

type ReadDiagnostics struct {
	TornTail bool
}

// ScanLimits bounds a context-aware journal scan. A zero value performs an
// unbounded scan, matching ReadEventsWithDiagnostics' behavior.
type ScanLimits struct {
	// MaxBytes and MaxEvents are optional, whole-file safety valves — 0
	// means unlimited. The job-activity loader (the incremental-fold path)
	// does not set them: an append-only journal folding to O(new events)
	// per request has no reason to cut a legitimate root's delegate
	// history short at a fixed size. They remain available for a caller
	// that wants a hard whole-file ceiling regardless. MaxEvents is checked
	// once per BATCH LINE, not per event (see ScanEventsFrom) — a batch
	// that pushes the count over the limit is still retained in full, so
	// the final count can exceed MaxEvents by up to one batch's worth:
	// truncating mid-batch is not safe for fold semantics.
	MaxBytes  int64
	MaxEvents int
	// MaxLineBytes, when positive, bounds a single line's memory cost
	// independently of MaxBytes/MaxEvents — see DefaultMaxLineBytes. Unlike
	// those two, this is not a truncation knob: exceeding it always reports
	// ErrLineTooLong and returns no partial result.
	MaxLineBytes int64
}

// ErrScanLimitExceeded reports that ScanEvents stopped because a journal
// exceeded a configured raw byte or event ceiling before reaching the end of
// the file.
var ErrScanLimitExceeded = errors.New("delegatestore: journal exceeds scan limit")

// ErrLineTooLong reports that a single line exceeded MaxLineBytes.
// Re-exported from linecap so callers can check it without importing that
// package themselves.
var ErrLineTooLong = linecap.ErrTooLong

// ReadEvents reads and decodes path's raw events WITHOUT folding or
// validating them as a coherent delegate history — see
// ReadEventsWithDiagnostics' doc comment.
func ReadEvents(path string) ([]Event, error) {
	events, _, err := ReadEventsWithDiagnostics(context.Background(), path)
	return events, err
}

// ReadEventsWithDiagnostics performs an unbounded scan and validates the
// result folds into a coherent delegate history (Fold) before returning it
// — the full-read wrapper's own contract, distinct from ScanEvents/
// ScanEventsFrom below.
//
// ScanEvents/ScanEventsFrom (the context-aware, budget-enforcing streaming
// path this wrapper is built on, shared with the incremental-fold path)
// never fold internally: a caller extending a prior fold incrementally
// already folds each event itself as it extends (agent/internal/foldcache's
// Extend callbacks), so an internal fold there would be pure duplicated
// work that could also swallow a genuine ErrScanLimitExceeded behind a Fold
// error on a partial prefix (see ScanEventsFrom's own doc comment and
// TestScanEvents_DoesNotSwallowScanLimitExceededBehindAFoldError). That
// reasoning does not extend to this wrapper, though: it is the ONE place
// meant to hand a caller a fully validated read without folding itself, so
// a syntactically valid but semantically invalid delegate history (e.g. an
// orphan event with no preceding Created, or an out-of-order Seq) must be
// reported here, not silently accepted. Fold-validation belongs here,
// specifically, rather than in ScanEvents/ScanEventsFrom: this wrapper
// always reads the WHOLE journal from byte zero (never a delta), so there
// is no partial-prefix/ErrScanLimitExceeded case for a Fold error to mask.
func ReadEventsWithDiagnostics(ctx context.Context, path string) ([]Event, ReadDiagnostics, error) {
	events, diagnostics, err := ScanEvents(ctx, path, ScanLimits{})
	if err != nil {
		return nil, diagnostics, err
	}
	if _, err := Fold(events); err != nil {
		return nil, ReadDiagnostics{}, fmt.Errorf("delegatestore: %s does not fold into a coherent delegate history: %w", path, err)
	}
	return events, diagnostics, nil
}

// ScanEvents is ReadEventsWithDiagnostics' context-aware, budget-enforcing
// counterpart: it is ScanEventsFrom starting at byte 0, discarding the
// returned offset. See ScanEventsFrom for the full contract.
func ScanEvents(ctx context.Context, path string, limits ScanLimits) ([]Event, ReadDiagnostics, error) {
	events, _, diagnostics, err := ScanEventsFrom(ctx, path, 0, limits)
	return events, diagnostics, err
}

const familyScanChunkBytes = 4 << 20

var errFamilyJournalChanged = errors.New("delegatestore: journal changed during family scan")

// FoldFamilyFile folds a freshly opened journal without reopening its path.
// The result is for relationship discovery only, not attention or UI revisions.
// A stable torn tail returns the committed prefix; errors discard the entire
// result. Only paced discovery can accept growth. The caller closes f.
func FoldFamilyFile(ctx context.Context, f *os.File, pause func()) (State, ReadDiagnostics, error) {
	if err := filecheck.Check(ctx, f.Name(), f); err != nil {
		return nil, ReadDiagnostics{}, err
	}
	info, err := f.Stat()
	if err != nil {
		return nil, ReadDiagnostics{}, err
	}
	fold := journalFold{
		state:    make(State),
		children: make(map[string][]string), stops: make(map[uint64][]string),
		pending: make(map[string][]string),
	}
	if pause != nil {
		fold.digest = sha256.New()
	}
	torn, err := fold.readBatches(ctx, f, 0, info.Size(), pause)
	if err != nil {
		return nil, ReadDiagnostics{}, err
	}
	after, err := f.Stat()
	if err != nil {
		return nil, ReadDiagnostics{}, err
	}
	if filecheck.SameJournalContent(info, after) {
		return fold.state, ReadDiagnostics{TornTail: torn}, nil
	}
	if pause == nil || torn || !os.SameFile(info, after) || after.Size() <= info.Size() {
		return nil, ReadDiagnostics{}, errFamilyJournalChanged
	}

	// Include creations that arrived during the scan. Fix this boundary once:
	// a busy writer can keep appending throughout verification.
	torn, err = fold.readBatches(ctx, f, info.Size(), after.Size(), pause)
	if err != nil {
		return nil, ReadDiagnostics{}, err
	}
	if torn {
		return nil, ReadDiagnostics{}, errFamilyJournalChanged
	}
	if err := fold.verifySnapshot(ctx, f, after.Size(), pause); err != nil {
		return nil, ReadDiagnostics{}, err
	}
	return fold.state, ReadDiagnostics{}, nil
}

func (fold *journalFold) readBatches(ctx context.Context, f *os.File, start, limit int64, pause func()) (torn bool, err error) {
	reader := bufio.NewReaderSize(io.LimitReader(f, limit-start), 64*1024)
	end, lastPause := start, start
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		fragment, err := reader.ReadSlice('\n')
		end += int64(len(fragment))
		if pause != nil && end-lastPause >= familyScanChunkBytes && end < limit {
			pause()
			lastPause = end
			if err := ctx.Err(); err != nil {
				return false, err
			}
		}
		switch {
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			if start == 0 {
				return false, errors.New("delegatestore: missing committed version header")
			}
			if end != limit {
				return false, errFamilyJournalChanged
			}
			return end != start, nil
		case err != nil:
			return false, err
		}
		if err := fold.committedLine(ctx, f, start, end, fragment); err != nil {
			return false, err
		}
		start = end
	}
}

// A failed sync can retract a whole newline-terminated batch. Growth alone
// cannot prove that the bytes we folded still describe the same children.
func (fold *journalFold) verifySnapshot(ctx context.Context, f *os.File, size int64, pause func()) error {
	h := sha256.New()
	reader := io.NewSectionReader(f, 0, size)
	for remaining := size; remaining > 0; {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := io.CopyN(h, reader, min(remaining, familyScanChunkBytes))
		if err != nil {
			return err
		}
		remaining -= n
		if remaining > 0 {
			pause()
		}
	}
	if !bytes.Equal(h.Sum(nil), fold.digest.Sum(nil)) {
		return errFamilyJournalChanged
	}
	return ctx.Err()
}

// Reread a wide line from the same descriptor at its exact size. jsontext
// borrows the bytes.Buffer contents only during this call. The fold retains
// decoded values, never raw tokens or slices into the line.
func (fold *journalFold) committedLine(ctx context.Context, f *os.File, start, end int64, line []byte) (err error) {
	if end-start > int64(len(line)) {
		line, err = newFamilyLine(int(end - start))
		if err != nil {
			return err
		}
		defer func() { err = errors.Join(err, releaseFamilyLine(line)) }()
		for off := 0; off < len(line); {
			if err := ctx.Err(); err != nil {
				return err
			}
			n, err := f.ReadAt(line[off:min(off+familyScanChunkBytes, len(line))], start+int64(off))
			if err != nil {
				return err
			}
			off += n
		}
		if bytes.IndexByte(line, '\n') != len(line)-1 {
			return errFamilyJournalChanged
		}
	}
	if fold.digest != nil {
		_, _ = fold.digest.Write(line)
	}
	decoder := jsontext.NewDecoder(bytes.NewBuffer(line), familyDecodeOptions)
	if start == 0 {
		var header versionRecord
		if err := jsonv2.UnmarshalDecode(decoder, &header); err != nil {
			return err
		}
		if header.Version != CurrentVersion {
			return fmt.Errorf("delegatestore: unsupported version %d", header.Version)
		}
	} else if err := fold.batch(ctx, decoder); err != nil {
		return fmt.Errorf("delegatestore: fold batch at %d: %w", start, err)
	}
	if _, err := decoder.ReadToken(); !errors.Is(err, io.EOF) {
		return fmt.Errorf("delegatestore: trailing data at %d", start)
	}
	return nil
}

var familyDecodeOptions = jsonv2.JoinOptions(json.DefaultOptionsV1(), jsonv2.RejectUnknownMembers(true),
	jsonv2.WithUnmarshalers(jsonv2.JoinUnmarshalers(
		jsonv2.UnmarshalFromFunc(decodeFamilyString),
		jsonv2.UnmarshalFromFunc(decodeFamilyStrings),
		jsonv2.UnmarshalFromFunc(decodeFamilyRaw),
	)))

// The batch parser has already checked the array name. Discard its spelling
// and the event index so the projection works for any accepted casing.
func familyEventField(d *jsontext.Decoder) string {
	if d.StackDepth() < 4 || d.StackDepth() > 5 {
		return ""
	}
	_, rest, _ := strings.Cut(string(d.StackPointer())[1:], "/")
	_, field, _ := strings.Cut(rest, "/")
	return field
}

// The fold checks task and digest for emptiness and updates for non-space
// text. Leave nulls and wrong types to the ordinary decoder.
func decodeFamilyString(d *jsontext.Decoder, dst *string) error {
	if d.PeekKind() != '"' {
		return errors.ErrUnsupported
	}
	field := familyEventField(d)
	if strings.EqualFold(field, "created/descriptor/frozen_role_prompt") {
		return d.SkipValue()
	}
	update := strings.EqualFold(field, "update_posted/message")
	if !update && !strings.EqualFold(field, "created/descriptor/task") && !strings.EqualFold(field, "admission_recorded/digest") {
		return errors.ErrUnsupported
	}
	raw, err := d.ReadValue()
	if err != nil {
		return err
	}
	*dst = ""
	if len(raw) > 2 && (!update || hasUpdateText(raw[1:len(raw)-1])) {
		*dst = "nonempty"
	}
	return nil
}

// ReadValue has validated the string. Every JSON escape for whitespace fits
// in six bytes. Escaped slashes and lone surrogates are also non-space.
func hasUpdateText(text []byte) bool {
	for {
		text = bytes.TrimLeftFunc(text, unicode.IsSpace)
		if len(text) == 0 || text[0] != '\\' {
			return len(text) != 0
		}
		prefix := string(text[:min(len(text), 6)])
		r, _, tail, err := strconv.UnquoteChar(prefix, '"')
		if err != nil || !unicode.IsSpace(r) {
			return true
		}
		text = text[len(prefix)-len(tail):]
	}
}

// Skill bodies and warnings do not affect ownership. The ordinary decoder
// accepts null in a string slot, but rejects other non-string elements.
func decodeFamilyStrings(d *jsontext.Decoder, _ *[]string) error {
	field := familyEventField(d)
	if d.PeekKind() != '[' || (!strings.EqualFold(field, "created/descriptor/frozen_skill_bodies") &&
		!strings.EqualFold(field, "terminal_prepared/packet/warnings") &&
		!strings.EqualFold(field, "run_finished/packet/warnings")) {
		return errors.ErrUnsupported
	}
	if _, err := d.ReadToken(); err != nil {
		return err
	}
	for d.PeekKind() != ']' {
		if kind := d.PeekKind(); kind != '"' && kind != 'n' {
			return errors.New("delegatestore: invalid string array element")
		}
		if err := d.SkipValue(); err != nil {
			return err
		}
	}
	_, err := d.ReadToken()
	return err
}

// SkipValue checks syntax. Preserve a present packet message (even null)
// so validation still rejects a missing message.
func decodeFamilyRaw(d *jsontext.Decoder, dst *json.RawMessage) error {
	field := familyEventField(d)
	switch {
	case strings.EqualFold(field, "created/descriptor/result_schema"),
		strings.EqualFold(field, "terminal_prepared/packet/metadata"),
		strings.EqualFold(field, "run_finished/packet/metadata"):
		return d.SkipValue()
	case strings.EqualFold(field, "terminal_prepared/packet/message"),
		strings.EqualFold(field, "run_finished/packet/message"):
		*dst = json.RawMessage(`null`)
		return d.SkipValue()
	case strings.EqualFold(field, "terminal_prepared/packet/structured_result"),
		strings.EqualFold(field, "run_finished/packet/structured_result"):
		raw, err := d.ReadValue()
		if err != nil {
			return err
		}
		// Only the final value of a used packet is validated. Mark an
		// oversized result invalid without retaining the decoder's buffer.
		*dst = nil
		if len(raw) > MaxTerminalStructuredResultBytes {
			*dst = json.RawMessage{'!'}
		}
		return nil
	}
	return errors.ErrUnsupported
}

type journalFold struct {
	state    State
	digest   hash.Hash
	count    int
	children map[string][]string
	stops    map[uint64][]string
	pending  map[string][]string
}

// No transition depends on the public projection. Keep only the FIFO IDs
// needed to validate acknowledgements and discard deliveries on a stop.
func (fold *journalFold) apply(state State, event Event) error {
	id := event.DelegateID
	switch event.Kind {
	case EventDelegateAttentionQueued, EventDelegateAttentionResolved:
		// Row membership affects presentation, never transition validity.
		_, err := requireAttentionTarget(state, event)
		return err
	case EventDelegateResumabilityClosed:
		return closeResumability(state, event)
	case EventDelegateSubtreeStopRequested:
		// Creation requires an existing parent, and parentage never changes.
		members := []string{id}
		for i := 0; i < len(members); i++ {
			members = append(members, fold.children[members[i]]...)
		}
		if err := requestSubtreeStop(state, event, members); err != nil {
			return err
		}
		fold.stops[event.Seq] = members
		return nil
	case EventDelegateSubtreeStopCompleted:
		seq := event.SubtreeStopCompleted.RequestSeq
		covered := make(State, len(fold.stops[seq]))
		for _, member := range fold.stops[seq] {
			covered[member] = state[member]
		}
		if err := applySubtreeStopCompleted(covered, event); err != nil {
			return err
		}
		// Each delivery belongs to its sender's parent. Children added after
		// the request lose those deliveries too, but their runs keep going.
		for member := range covered {
			for _, child := range fold.children[member] {
				delete(fold.pending, child)
			}
		}
		delete(fold.stops, seq)
		return nil
	case EventDelegateDeliveryAcknowledged:
		if queue := fold.pending[id]; len(queue) != 0 {
			state[id].PendingDeliveries = []PendingDelivery{{DeliveryID: queue[0]}}
			queue[0] = ""
			if len(queue) == 1 {
				delete(fold.pending, id)
			} else {
				fold.pending[id] = queue[1:]
			}
		}
		return applyDeliveryAcknowledged(state, event)
	case EventDelegateUpdatePosted, EventDelegateRunFinished:
		// foldEvent checks consecutive sequences, and each generation can
		// finish only once. The two ID namespaces cannot collide, so there
		// is no need to scan previous deliveries when queuing a new one.
		if err := applyEvent(state, event); err != nil {
			return err
		}
		a := state[id]
		for _, delivery := range a.PendingDeliveries {
			fold.pending[id] = append(fold.pending[id], delivery.DeliveryID)
		}
		a.PendingDeliveries = nil
		return nil
	}
	return applyEvent(state, event)
}

// A single committed batch can contain most of the file. Decode one event at
// a time from its array so even that batch does not allocate a []Event.
func (fold *journalFold) batch(ctx context.Context, decoder *jsontext.Decoder) error {
	if _, err := batchArrayOffset(decoder); err != nil {
		return err
	}
	before := fold.count
	for decoder.PeekKind() != ']' {
		if err := ctx.Err(); err != nil {
			return err
		}
		var event Event
		if err := jsonv2.UnmarshalDecode(decoder, &event); err != nil {
			return err
		}
		fold.count++
		if err := foldEvent(fold.state, event, fold.count, fold.apply); err != nil {
			return err
		}
		if event.Kind == EventDelegateCreated {
			// Creation validates the full descriptor and captures resumability.
			// Later transitions use parentage, not frozen prompts or task bodies.
			d := &fold.state[event.DelegateID].Descriptor
			if d.ParentDelegateID != "" {
				fold.children[d.ParentDelegateID] = append(fold.children[d.ParentDelegateID], event.DelegateID)
			}
			*d = Descriptor{
				ChildSessionID:   d.ChildSessionID,
				TranscriptRef:    d.TranscriptRef,
				OwnerSessionID:   d.OwnerSessionID,
				ParentDelegateID: d.ParentDelegateID,
				VisibleSessionID: d.VisibleSessionID,
				ACPHarness:       d.ACPHarness,
			}
		}
	}
	if fold.count == before {
		return errors.New("empty batch")
	}
	return readBatchTokens(decoder, jsontext.EndArray, jsontext.EndObject)
}

func readBatchTokens(decoder *jsontext.Decoder, expected ...jsontext.Token) error {
	for _, want := range expected {
		token, err := decoder.ReadToken()
		if err != nil {
			return err
		}
		if token.Kind() != want.Kind() || !strings.EqualFold(token.String(), want.String()) {
			return errors.New("delegatestore: invalid batch envelope")
		}
	}
	return nil
}

// ScanEventsFrom is ScanEvents' incremental counterpart: it seeks to
// fromOffset before reading, so a caller that already decoded everything up
// to fromOffset (foldcache.Cache, the incremental job-activity loader) reads
// and decodes only the batch lines appended since. fromOffset == 0 reads and
// validates the version header first, exactly as ScanEvents always has;
// fromOffset > 0 skips straight to it, since the header never recurs past
// byte zero — a caller passing a nonzero fromOffset is asserting that byte
// range was already read and validated by an earlier call starting at 0.
//
// It streams the journal line by line via bufio.Reader instead of reading it
// whole, checking ctx between records so a canceled request stops before
// finishing a large delta. A caller that sets MaxLineBytes bounds a single
// line's memory cost independently of the file's total size (see ScanLimits).
//
// toOffset is where this call actually got to: just past the last complete,
// newline-terminated batch line it consumed. It is never mid-line, and it
// never counts a genuinely unterminated trailing line (an in-flight append
// racing the read, tolerated exactly as before) — that line contributes no
// events to the returned slice, so the NEXT ScanEventsFrom call picks the
// same bytes back up once they are complete, rather than silently skipping
// or double-counting them.
//
// ScanEventsFrom never folds internally, regardless of fromOffset. Folding,
// when needed, is entirely the caller's responsibility:
// ReadEventsWithDiagnostics folds the whole result itself for a
// fromOffset-0 full read (see its own doc comment), while a caller
// extending a prior fold incrementally (agent/internal/foldcache's Extend
// callbacks) is expected to validate sequence continuity itself against
// whatever it last saw, the same way Store.Append assigns and Fold
// verifies sequence numbers but this function does not re-derive "what
// came before" on its own.
//
// When MaxBytes or MaxEvents is hit, ScanEventsFrom degrades to partial
// rather than discarding everything read: it returns the events
// successfully decoded before the limit fired ALONGSIDE
// ErrScanLimitExceeded (a non-nil slice with a non-nil error, toOffset 0).
// MaxLineBytes is different: exceeding it returns ErrLineTooLong with NO
// partial result (nil events, toOffset 0) — a single line that long is
// corruption serious enough that there is nothing safe to salvage from this
// scan.
func ScanEventsFrom(ctx context.Context, path string, fromOffset int64, limits ScanLimits) ([]Event, int64, ReadDiagnostics, error) {
	f, err := openScanEventsFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, ReadDiagnostics{}, nil
		}
		return nil, 0, ReadDiagnostics{}, fmt.Errorf("delegatestore: read %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	return scanEventsFrom(ctx, path, f, fromOffset, limits)
}

func scanEventsFrom(ctx context.Context, path string, f io.ReadSeeker, fromOffset int64, limits ScanLimits) ([]Event, int64, ReadDiagnostics, error) {
	if osFile, ok := f.(*os.File); ok {
		if err := filecheck.Check(ctx, path, osFile); err != nil {
			return nil, 0, ReadDiagnostics{}, err
		}
	}
	if fromOffset > 0 {
		if _, err := f.Seek(fromOffset, io.SeekStart); err != nil {
			return nil, 0, ReadDiagnostics{}, fmt.Errorf("delegatestore: seek %s: %w", path, err)
		}
	}

	maxLineBytes := int(limits.MaxLineBytes)
	if maxLineBytes <= 0 {
		maxLineBytes = DefaultMaxLineBytes
	}
	// 64 KiB matches the doctor's bounded readers.
	reader := bufio.NewReaderSize(f, 64*1024)
	totalBytes := fromOffset

	// checkByteLimit folds the ctx-first-on-coincidence rule into one place
	// shared by the header line and every batch line: a cancellation
	// landing on the very read that also pushes totalBytes over the limit
	// must still be reported as Canceled, not silently swallowed by
	// ErrScanLimitExceeded.
	checkByteLimit := func() error {
		if limits.MaxBytes == 0 || totalBytes <= limits.MaxBytes {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("%w: %s exceeds %d raw bytes", ErrScanLimitExceeded, path, limits.MaxBytes)
	}

	offset := fromOffset
	if fromOffset == 0 {
		if err := ctx.Err(); err != nil {
			return nil, 0, ReadDiagnostics{}, err
		}
		headerLine, headerTerminated, headerConsumed, headerErr := linecap.ReadLine(ctx, reader, maxLineBytes)
		if headerErr != nil && !errors.Is(headerErr, io.EOF) {
			if errors.Is(headerErr, linecap.ErrTooLong) {
				return nil, 0, ReadDiagnostics{}, fmt.Errorf("%w: %s version header", ErrLineTooLong, path)
			}
			return nil, 0, ReadDiagnostics{}, fmt.Errorf("delegatestore: read %s: %w", path, headerErr)
		}
		totalBytes += headerConsumed
		if headerConsumed == 0 {
			return nil, 0, ReadDiagnostics{}, errors.New("delegatestore: missing version header")
		}
		if err := checkByteLimit(); err != nil {
			// Whether this is a genuine ErrScanLimitExceeded or a
			// coincident context.Canceled, nothing has been decoded yet
			// (not even the header), so both cases return identically —
			// there is no partial result to preserve either way.
			return nil, 0, ReadDiagnostics{}, err
		}
		if !headerTerminated {
			// The whole file is a single line with no newline anywhere —
			// not even the header is complete. Nothing survives a trim-
			// back-to-last-complete-line here, so this is always a hard
			// error: the tolerant-trailing-tail behavior below only ever
			// applies to the LAST batch line, never to the header itself.
			return nil, 0, ReadDiagnostics{}, errors.New("delegatestore: unterminated version header")
		}
		var header versionRecord
		if err := decodeJSONLine(headerLine, &header); err != nil {
			return nil, 0, ReadDiagnostics{}, fmt.Errorf("delegatestore: decode version header: %w", err)
		}
		if header.Version != CurrentVersion {
			return nil, 0, ReadDiagnostics{}, fmt.Errorf("delegatestore: unsupported version %d", header.Version)
		}
		offset += headerConsumed
	}

	var events []Event
	var diagnostics ReadDiagnostics
	var limitErr error
	lineNum := 1
	for {
		if err := ctx.Err(); err != nil {
			return nil, 0, ReadDiagnostics{}, err
		}
		// Checked before reading the next line, not just before decoding
		// it: a MaxEvents-only scan could otherwise still pay the cost of
		// buffering an oversized next line only to discover afterward the
		// budget was already spent. See
		// TestScanEvents_StopsBeforeReadingOnceEventBudgetExhausted.
		if limits.MaxEvents > 0 && len(events) >= limits.MaxEvents {
			if err := ctx.Err(); err != nil {
				return nil, 0, ReadDiagnostics{}, err
			}
			limitErr = fmt.Errorf("%w: %s exceeds %d events", ErrScanLimitExceeded, path, limits.MaxEvents)
			break
		}
		line, terminated, consumed, readErr := linecap.ReadLine(ctx, reader, maxLineBytes)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			if errors.Is(readErr, linecap.ErrTooLong) {
				return nil, 0, ReadDiagnostics{}, fmt.Errorf("%w: %s batch line %d", ErrLineTooLong, path, lineNum+1)
			}
			return nil, 0, ReadDiagnostics{}, fmt.Errorf("delegatestore: read %s: %w", path, readErr)
		}
		if errors.Is(readErr, io.EOF) {
			break // clean EOF right after the last complete line: no torn tail
		}
		lineNum++
		totalBytes += consumed
		if err := checkByteLimit(); err != nil {
			if !errors.Is(err, ErrScanLimitExceeded) {
				// Coincident cancellation: report it directly, discarding
				// the prefix decoded so far, same as the top-of-loop check.
				return nil, 0, ReadDiagnostics{}, err
			}
			limitErr = err
			break
		}
		if !terminated {
			// Final, unterminated batch line: an in-flight append racing
			// the read. Discard it — matching decodeLog's blanket tolerance
			// (no content-based heuristic) — and report a genuine torn
			// tail: this branch is only reached once neither ceiling above
			// has fired, so it reflects the real file, not an artificial
			// cutoff.
			diagnostics.TornTail = true
			break
		}
		var batch batchRecord
		if err := decodeJSONLine(line, &batch); err != nil {
			return nil, 0, ReadDiagnostics{}, fmt.Errorf("delegatestore: decode batch line %d: %w", lineNum, err)
		}
		if len(batch.Events) == 0 {
			return nil, 0, ReadDiagnostics{}, fmt.Errorf("delegatestore: batch line %d has no events", lineNum)
		}
		events = append(events, batch.Events...)
		offset += consumed
		if limits.MaxEvents > 0 && len(events) > limits.MaxEvents {
			// A batch line can hold many events at once, so the top-of-loop
			// check above (checked once per LINE, not per event —
			// deliberately: see ScanLimits.MaxEvents' doc comment on why a
			// batch is never truncated mid-line) can still let a single
			// batch push len(events) past the limit. Without this,
			// reaching that same line as the file's LAST one would let the
			// loop simply end via a clean EOF next iteration, silently
			// returning more than MaxEvents events with no error at all —
			// the top-of-loop check only ever fires on a LATER call that
			// this file may never have.
			if err := ctx.Err(); err != nil {
				return nil, 0, ReadDiagnostics{}, err
			}
			limitErr = fmt.Errorf("%w: %s exceeds %d events", ErrScanLimitExceeded, path, limits.MaxEvents)
			break
		}
	}

	// No internal Fold call here — independently true for a delta too:
	// callers each own folding at whatever point makes
	// sense for them instead. FoldCache.Load
	// (a fromOffset > 0 delta, or the first fromOffset-0 call for a path)
	// already validates sequence continuity and folds each event itself via
	// delegatestore.Apply as it extends the cached state; ReadEventsWithDiagnostics
	// (always fromOffset 0, via ScanEvents) folds the WHOLE result itself,
	// one level up, immediately after this call returns — see its own doc
	// comment. Folding here too would be pure duplicated work for both, and
	// worse, could silently replace a genuine ErrScanLimitExceeded with a
	// Fold error whenever the partial prefix a limit degrades to didn't
	// happen to fold cleanly on its own (e.g. ending mid-relationship,
	// referencing a delegate whose Created event is in a later, never-read
	// batch), defeating the documented degrade-to-partial contract in
	// exactly the cases it exists for. Folding — and deciding what an
	// unfoldable partial prefix means — is the caller's job. (A delta,
	// fromOffset > 0, could not have passed Fold's own sequence check
	// anyway: its Seq values do not start at 1.)
	cloned := cloneEvents(events)
	if limitErr != nil {
		return cloned, 0, diagnostics, limitErr
	}
	return cloned, offset, diagnostics, nil
}
