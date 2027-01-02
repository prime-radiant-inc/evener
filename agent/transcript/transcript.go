// Package transcript defines the on-disk JSONL transcript format and the
// append-only writer that records an agent session's semantic turns.
// This package owns the write side, the shared line schema (Header and Entry)
// and Scan, the one whole-file reader; readers that track offsets or read a
// range keep their own loop over ReadLine.
package transcript

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/llm"
)

// DefaultMaxLineBytes is the record payload bound the transcript's readers
// frame with, and it places no limit: the writer never refuses a turn, so a
// reader must accept every record the writer can produce. A reader that needs
// a memory budget for one record passes its own bound and handles
// ErrLineTooLong. The trailing newline is framing and does not count toward a
// bound.
const DefaultMaxLineBytes = math.MaxInt

// maxRetainedEntryBuf bounds the encode buffer a writer keeps between appends:
// a batch at or above it is dropped rather than held, so one tool result that
// fills most of a line does not pin that memory for the session's life.
const maxRetainedEntryBuf = 1 << 20

// FormatVersion is the only transcript format this package writes or accepts.
const FormatVersion = 2

// ErrUnsupportedFormat marks transcripts that are not semantic-only format v2.
var ErrUnsupportedFormat = errors.New("unsupported transcript format")

// ErrInvalidRecordBoundary marks a transcript line that is not one complete
// JSON object from which a record kind can be determined.
var ErrInvalidRecordBoundary = errors.New("invalid transcript record boundary")

// ErrLineTooLong marks a complete transcript record whose payload exceeds the
// configured framing limit.
var ErrLineTooLong = errors.New("transcript line too long")

// ErrRollbackFailed marks a durable append whose sync failed and whose rollback
// could not take the bytes back out. It is an internal detail of how the writer
// classifies such a failure, not a signal callers act on: the writer settles
// the outcome itself. A whole line left behind is a retained record — the
// append returns nil (recorded) and the debt is surfaced as a warning — while a
// partial line poisons the writer. Callers using DoorBuffered, DoorDeferred, or
// DoorDurable see recorded-or-error and never reconcile; a caller that needs
// confirmed durability uses DoorSynced.
var ErrRollbackFailed = errors.New("rollback failed")

// ErrWriterPoisoned marks a writer that refuses further appends. An append
// that failed partway and could not be rolled back leaves bytes at the tail
// that are not a record: appending after them would run the next entry onto
// the remains of the last and make the whole file unreadable. The writer stops
// rather than produce that, so the failure surfaces on every later append
// instead of being discovered by whoever next reads the transcript. Recovery is
// to reopen the transcript, which rebuilds the writer from the complete records
// the file still holds.
//
// The broken bytes poison every writer in this process on the same file, not
// only the one that left them. A reopen cuts them off, which clears the other
// writers; the writer that left them stays poisoned.
var ErrWriterPoisoned = errors.New("transcript writer refuses further appends after an unresolved partial append")

// ErrWriterClosed marks a synced write to a closed writer. The ordinary doors
// treat a closed (or nil) writer as a no-op that returns nil, because a session
// with no state directory writes into a closed writer for its whole life; a
// durability owner (Record with DoorSynced) instead fails closed, so it never
// reads a dropped write as durable.
var ErrWriterClosed = errors.New("transcript writer is closed")

// ErrUnencodable marks an entry that no transcript line can hold: no later
// attempt records it, whatever the disk takes.
var ErrUnencodable = errors.New("transcript entry cannot be encoded")

// ErrRetainedUnsynced marks a DoorSynced Record call whose whole record is in
// the file but could be made durable by neither its own fsync nor the recovery
// barrier.
// The record IS a record — a returning reader finds it — so the caller must
// adopt it (record it in history) rather than re-append, which would duplicate
// the line on restart; the next successful fsync settles its durability. Match
// it with errors.Is; RetainedUnsyncedError carries the record's sequence.
var ErrRetainedUnsynced = errors.New("transcript entry recorded but not synced")

// RetainedUnsyncedError is the concrete ErrRetainedUnsynced, carrying the
// sequence number the recorded-but-unsynced entry took.
type RetainedUnsyncedError struct {
	Seq   int
	Cause error
}

func (e *RetainedUnsyncedError) Error() string {
	return fmt.Sprintf("transcript entry seq %d recorded but not synced: %v", e.Seq, e.Cause)
}

func (e *RetainedUnsyncedError) Unwrap() error { return e.Cause }

// Is reports a match against the ErrRetainedUnsynced sentinel so callers can
// errors.Is without depending on the concrete type.
func (e *RetainedUnsyncedError) Is(target error) bool { return target == ErrRetainedUnsynced }

// SessionIDMismatchError reports a transcript opened for one session whose
// header names another.
type SessionIDMismatchError struct {
	HeaderSessionID    string
	RequestedSessionID string
}

func (e *SessionIDMismatchError) Error() string {
	return fmt.Sprintf("transcript header session ID %q does not match requested session ID %q", e.HeaderSessionID, e.RequestedSessionID)
}

// Header is the first line of a transcript JSONL file.
type Header struct {
	Kind          string `json:"kind"`           // Always "header"
	FormatVersion int    `json:"format_version"` // Currently 2
	SessionID     string `json:"session_id"`     // ID of the session this transcript records
	// ParentSessionID and ParentToolCallID are set only for spawned subagent
	// transcripts: the parent session and the tool call that spawned this run.
	ParentSessionID  string    `json:"parent_session_id,omitempty"`
	ParentToolCallID string    `json:"parent_tool_call_id,omitempty"`
	Task             string    `json:"task,omitempty"`          // task description for a spawned subagent
	CreatedAt        time.Time `json:"created_at"`              // when the session was created
	ProfileID        string    `json:"profile_id"`              // provider profile ID at creation
	Model            string    `json:"model"`                   // model name at creation
	WorkingDir       string    `json:"working_dir,omitempty"`   // the agent's working directory
	Depth            int       `json:"depth,omitempty"`         // subagent nesting depth (0 for root)
	BuildVersion     string    `json:"build_version,omitempty"` // evener build version that wrote the file
	SystemPrompt     string    `json:"system_prompt,omitempty"` // initial system prompt
	// AgentTasks is the full task list the agent started with (from the
	// agent's YAML frontmatter for root sessions, or from the parent's
	// task_list parameter for spawned subagents). Captured at session
	// creation so the transcript is self-describing even for runs that
	// never call task_list(action="view") or fail before all STEERING
	// messages are emitted.
	AgentTasks []task.Task `json:"agent_tasks,omitempty"`
}

// Entry is a single turn in the transcript JSONL file. Fields MUST stay
// declared in alphabetical JSON-key order: the public line projection
// (agent's publicTranscriptLine) re-marshals through string-keyed maps,
// which sort keys alphabetically, and relies on the struct's field order
// matching that sort so a projected line stays byte-identical to the
// persisted one. TestReadSessionTranscriptExpansionLosslesslyReturnsEverySemanticTurn
// pins the round trip.
//
// MachineryFlagged is set on EVERY entry this build writes — not only
// entries carrying machinery parts — by deliberate decision: decode's
// pre-flag inference must never run on a current-build entry, because an
// unflagged block-shaped part in a new entry is most commonly a user's
// verbatim paste, and the sharp case is a pre-flag session resumed by this
// build, whose new turns would otherwise have their pastes inferred and
// hidden. The cost is the wf7e one-way door (see decodeStrictJSON): an
// older build fails to decode any entry carrying this unknown field, so
// every post-upgrade transcript is unreadable to pre-change binaries, not
// only the machinery-bearing ones. That trade is accepted for schema
// evolution per kata wf7e; narrower keying — a build version in the
// header — breaks on dev builds with empty versions and on resumed
// old-header sessions.
type Entry struct {
	Kind string `json:"kind"` // Always "entry"
	// MachineryFlagged marks an entry written by a build that flags
	// machinery parts at construction: its parts' Machinery flags are
	// authoritative. Entries lacking the marker predate the flag, so
	// DecodeEntry infers machinery from exact-block text shape for them —
	// an unflagged block-shaped part in a marked entry is a user's
	// verbatim paste and must stay unflagged.
	MachineryFlagged bool        `json:"machinery_flagged,omitempty"`
	Seq              int         `json:"seq"`  // monotonically increasing line sequence number
	Turn             schema.Turn `json:"turn"` // the recorded conversation turn
}

// ValidateHeader enforces the hard transcript-v2 boundary shared by writers
// and semantic readers.
func ValidateHeader(header Header) error {
	if header.Kind != "header" || header.FormatVersion != FormatVersion {
		return fmt.Errorf("%w: require transcript header with format_version %d", ErrUnsupportedFormat, FormatVersion)
	}
	return nil
}

// ValidateRecordKind rejects every non-semantic record after the v2 header.
func ValidateRecordKind(kind string) error {
	if kind != "entry" {
		return fmt.Errorf("%w: record kind %q is not valid in transcript format %d", ErrUnsupportedFormat, kind, FormatVersion)
	}
	return nil
}

// DecodeHeader strictly decodes the v2 transcript header. Unknown fields and
// trailing JSON values are corruption, while a non-v2 boundary is classified
// as an unsupported transcript format.
func DecodeHeader(line []byte) (Header, error) {
	var boundary struct {
		Kind          string `json:"kind"`
		FormatVersion int    `json:"format_version"`
	}
	if err := json.Unmarshal(line, &boundary); err != nil {
		return Header{}, fmt.Errorf("decode transcript header boundary: %w", err)
	}
	if err := ValidateHeader(Header{Kind: boundary.Kind, FormatVersion: boundary.FormatVersion}); err != nil {
		return Header{}, err
	}
	var header Header
	if err := decodeStrictJSON(line, &header, strictDecoderOptions); err != nil {
		return Header{}, fmt.Errorf("decode transcript header: %w", err)
	}
	return header, nil
}

// ReadHeader reads a transcript's leading header line from reader and decodes
// it. Blank lines before the header are skipped. A reader that ends without a
// complete, non-blank line is reported as ErrUnsupportedFormat. The reader is
// left positioned just past the header line, so a caller scanning the rest of
// the file can keep reading records from it. ctx is checked before each line,
// so a cancellation during the blank-line skip returns promptly.
func ReadHeader(ctx context.Context, reader *bufio.Reader, maxLineBytes int) (Header, error) {
	for {
		if err := ctx.Err(); err != nil {
			return Header{}, err
		}
		line, complete, _, err := ReadLine(reader, maxLineBytes)
		if err != nil {
			return Header{}, err
		}
		if !complete {
			return Header{}, fmt.Errorf("%w: missing transcript header", ErrUnsupportedFormat)
		}
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		return DecodeHeader(line)
	}
}

// DecodeEntry strictly decodes one semantic v2 entry. Raw entry bytes are safe
// to pass to a projector only after this function succeeds.
func DecodeEntry(line []byte) (Entry, error) {
	return decodeEntry(line, strictDecoderOptions)
}

func decodeEntry(line []byte, opts jsonv2.Options) (Entry, error) {
	resumeDecodedEntryBytes.Add(int64(len(line)))
	var boundary struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(line, &boundary); err != nil {
		return Entry{}, fmt.Errorf("%w: %w", ErrInvalidRecordBoundary, err)
	}
	if err := ValidateRecordKind(boundary.Kind); err != nil {
		return Entry{}, err
	}
	var entry Entry
	if err := decodeStrictJSON(line, &entry, opts); err != nil {
		return Entry{}, fmt.Errorf("decode transcript entry: %w", err)
	}
	return finalizeEntry(entry)
}

// finalizeEntry is DecodeEntry's checks after the strict decode: the record
// kind, the notice payload, and the pre-flag machinery inference. DecodeEntry
// and the resume scan's single-parse decoder share it so both produce the same
// entry — and so neither can accept a record DecodeEntry would reject. The kind
// check repeats DecodeEntry's boundary check by design: that check is what
// rejects a non-entry record, and a decoder that skipped it would silently
// resume a transcript holding one.
func finalizeEntry(entry Entry) (Entry, error) {
	if err := ValidateRecordKind(entry.Kind); err != nil {
		return Entry{}, err
	}
	if entry.Turn.Kind == schema.TurnNotice {
		if entry.Turn.Notice == nil {
			return Entry{}, fmt.Errorf("decode transcript entry: a %s entry has no notice", schema.TurnNotice)
		}
		if err := entry.Turn.Notice.Validate(); err != nil {
			return Entry{}, fmt.Errorf("decode transcript entry: invalid notice: %w", err)
		}
	}
	if !entry.MachineryFlagged {
		inferPreFlagMachinery(&entry.Turn)
	}
	return entry, nil
}

// decodeEntryOnePass decodes one entry with a SINGLE strict parse, where
// DecodeEntry pays two: DecodeEntry reads the record boundary first to classify
// an unsupported kind or a malformed boundary, then decodes the whole entry.
// This reader is DecodeEntry's equal oracle-wise and cheaper on the success
// path, which for a resume is every line of a transcript that runs to hundreds
// of megabytes.
//
// It decodes through decodeStrictJSON, the same function DecodeEntry decodes
// with, so the strictness is that function's by construction rather than
// restated here. The one check it cannot get from that call is the record kind,
// which DecodeEntry reads from the boundary parse it is skipping; finalizeEntry
// repeats it, and a kind this build does not support falls back to DecodeEntry
// so the error value and its taxonomy stay single-sourced.
func decodeEntryOnePass(line []byte) (Entry, error) {
	var entry Entry
	if err := decodeStrictJSON(line, &entry, strictDecoderOptions); err != nil {
		return DecodeEntry(line)
	}
	return finalizeEntry(entry)
}

// resumeDecodedEntryBytes accumulates the entry-record payload bytes this
// process has handed a decoder on the resume path. It is the work measure the
// resume decode test asserts on: the bytes parsed, independent of how loaded
// the host is or what the runtime's allocator happened to do.
var resumeDecodedEntryBytes atomic.Int64

// inferPreFlagMachinery flags block-shaped machinery parts on turns recorded
// before part flags existed, so those transcripts keep filtering their
// machinery notes under flag-only user-facing projection. It never runs on
// marked entries: there an unflagged block-shaped part is a user pasting the
// block verbatim, and the user's own words must survive.
func inferPreFlagMachinery(turn *schema.Turn) {
	for i := range turn.Message.Content {
		p := &turn.Message.Content[i]
		if p.Kind == llm.ContentText && !p.Machinery && llm.IsMachineryNotificationText(p.Text) {
			p.Machinery = true
		}
	}
}

// strictDecoderOptions is decodeStrictJSON's decode configuration, joined once:
// v1 semantics (case-insensitive names, duplicate names allowed, the legacy
// error shapes) plus the unknown-member rejection below.
var strictDecoderOptions = jsonv2.JoinOptions(json.DefaultOptionsV1(), jsonv2.RejectUnknownMembers(true))

// decodeStrictJSON decodes one line as exactly one JSON value, rejecting
// unknown members and any trailing value.
func decodeStrictJSON(line []byte, target any, opts jsonv2.Options) error {
	resumeDecodedEntryBytes.Add(int64(len(line)))
	// RejectUnknownMembers is deliberate and applies to the nested turn, not
	// just this record's own envelope: a typo'd or renamed field in schema.Turn
	// (or anything it embeds, like llm.Message) fails loudly here instead of
	// vanishing silently, which is the failure mode kata kq8c spent real effort
	// tracking down after it went unnoticed for months. The cost of that choice
	// is a one-way door: a transcript written by a build with a field this
	// build's schema.Turn does not declare fails to decode here. What that then
	// costs depends on the reader. Thread reads and live history go through the
	// transcript index, which quarantines the one entry as an "Unreadable
	// transcript entry" item and keeps the rest of the session readable, so a
	// single such record no longer makes the whole transcript unreadable to
	// them. The agent's whole-file readers still abort on the first undecodable
	// entry, so resume and read_transcript (agent/internal/transcriptview/read.go) and fork
	// (agent/session_restore.go) fail the whole read. See kata wf7e for the investigation:
	// the failure is real and reachable (a long-running evener-hub is not
	// restarted when the evener CLI it talks to is upgraded, and every past
	// transcript on disk can have been written by a different historical
	// build), but it is also self-healing (the file on disk is untouched; a
	// version-matched reader recovers full fidelity) and, unlike kq8c, cannot
	// be silently wrong: a build only ever fails to decode a field IT does not
	// know about, never drops a field it does know how to decode. wf7e closed
	// wontfix on that basis. TestPastThreadReadQuarantinesOneUnknownTurnField
	// in cmd/evener-hub pins the indexed read's quarantine, and
	// TestTranscriptReadersAndRawOutputRejectUnknownFields in agent pins the
	// whole-file readers' refusal, so a future change to either is a decision,
	// not an accident.
	//
	// Decoding the line in place, rather than through a streaming Decoder over
	// bytes.NewReader, is what keeps a cold transcript-index rebuild's
	// allocation near the bytes it reads: such a Decoder starts from a 64-byte
	// buffer and doubles it as it consumes a line, so every entry paid several
	// times its own size in transient growth. Unmarshal rejects a trailing
	// value itself, which the second Decode here existed to catch.
	return jsonv2.Unmarshal(line, target, opts)
}

// ReadLine reads one newline-framed transcript record. maxLineBytes applies to
// the payload only, excluding the newline. Complete oversized records are
// drained before ErrLineTooLong is returned. An unterminated final tail is
// always drained and discarded without retaining it, regardless of its size.
func ReadLine(reader *bufio.Reader, maxLineBytes int) (line []byte, complete bool, bytesRead int64, err error) {
	return readLine(reader, maxLineBytes, nil)
}

// LineBuffer reads newline-framed records through one buffer it keeps across
// calls, so a scan over many records sizes it for the largest line instead of
// allocating for every line. The returned line is only valid until the next
// call: a caller that retains any of its bytes must copy them.
type LineBuffer struct {
	buf []byte
}

// ReadLine is ReadLine over the buffer this LineBuffer reuses.
func (b *LineBuffer) ReadLine(reader *bufio.Reader, maxLineBytes int) (line []byte, complete bool, bytesRead int64, err error) {
	line, complete, bytesRead, err = readLine(reader, maxLineBytes, b.buf[:0])
	// Keep the buffer when the line was dropped (over the limit, or an
	// unterminated tail), so the next call still has its capacity.
	if line != nil {
		b.buf = line
	}
	return line, complete, bytesRead, err
}

func readLine(reader *bufio.Reader, maxLineBytes int, scratch []byte) (line []byte, complete bool, bytesRead int64, err error) {
	if maxLineBytes <= 0 {
		maxLineBytes = DefaultMaxLineBytes
	}
	line = scratch
	overLimit := false
	for {
		fragment, readErr := reader.ReadSlice('\n')
		bytesRead += int64(len(fragment))
		payload := fragment
		if readErr == nil && len(payload) > 0 {
			payload = payload[:len(payload)-1]
		}
		if !overLimit {
			if len(payload) > maxLineBytes-len(line) {
				line = nil
				overLimit = true
			} else {
				line = append(line, payload...)
			}
		}

		switch {
		case readErr == nil:
			if overLimit {
				return nil, false, bytesRead, fmt.Errorf("%w: transcript line exceeds %d bytes", ErrLineTooLong, maxLineBytes)
			}
			return line, true, bytesRead, nil
		case errors.Is(readErr, bufio.ErrBufferFull):
			continue
		case errors.Is(readErr, io.EOF):
			return nil, false, bytesRead, nil
		default:
			return nil, false, bytesRead, fmt.Errorf("read transcript line: %w", readErr)
		}
	}
}

// Writer appends turns to an immutable JSONL transcript file.
type Writer struct {
	fs   afero.Fs
	file afero.File
	mu   sync.Mutex
	tail *appendTail
	// tailMove is the tail's move this writer's handle position reflects:
	// the file's end as of this writer's own last append or open.
	tailMove uint64
	// releaseTail gives the tail back if the writer is dropped without Close.
	releaseTail runtime.Cleanup
	closeOnce   sync.Once
	closed      atomic.Bool
	// header is the validated header of the resumed transcript, retained
	// from the resume scan so callers that already hold the decoded entries
	// can project them without re-reading the file for its header.
	// newWriterFS records the header it wrote, so Header() returns the real
	// header for both fresh and resumed writers; only a writer whose header
	// was never set — the zero-value Writer — reports a zero Header from it.
	header Header

	// SyncInterval controls how often DoorBuffered and DoorDeferred Record calls invoke fsync.
	// If 0, every Record fsyncs (default for tests).
	// If >0, DoorBuffered and DoorDeferred only fsync when this duration has elapsed since the last sync,
	// and a record they left unsynced is synced when it has, whether or not another one follows.
	SyncInterval time.Duration

	dirty    bool
	lastSync time.Time
	// syncTimer is the one pending background sync of a dirty writer, nil when
	// none is due. syncRuns counts timers that may still run, so Close can wait
	// for one that has already fired.
	syncTimer *time.Timer
	syncRuns  sync.WaitGroup
	// lastSyncAttempt and syncFailures pace the background sync: failures in a
	// row since the last success, each doubling the wait after the last attempt.
	lastSyncAttempt time.Time
	syncFailures    int

	// poisoned records a write that stopped midway and could not be rolled
	// back: the file's tail is the remains of a record rather than a record,
	// and nothing this writer could append after it would be readable. It is
	// never cleared — no fsync makes half a line whole. A whole line that
	// landed but did not sync is NOT this: it is a record, tracked as dirty
	// debt the next fsync settles, and the writer stays usable. See Record for
	// the full contract.
	poisoned bool

	// retainedWarnings holds the diagnostics — wrapped errors carrying the sync
	// cause and ErrRollbackFailed — of ordinary appends whose whole line landed
	// but did not sync: the entry IS a record (the append returned nil), but
	// the sync failure must not be lost. The session drains them and surfaces
	// each once, outside the locks a warning's notification hook needs.
	// pendingWarnings lets a caller skip the lock when the queue is empty, which
	// it almost always is.
	retainedWarnings []error
	pendingWarnings  atomic.Int32

	// positionUnknown records a rollback that removed the entry but could not
	// seek back to the file's new end, leaving this writer's position past it.
	// The file is consistent and the writer stays usable, but the next append
	// has to re-establish the end before writing or its record lands past it,
	// behind a gap the filesystem zero-fills.
	positionUnknown bool

	// entryBuf is the buffer the append in flight encodes its entries into,
	// kept across appends so a session's steady state pays for the growth once.
	// Its bytes are written before the append returns and nothing retained
	// refers to them, so the next append may overwrite them. An append that
	// grew it past maxRetainedEntryBuf drops it rather than keeping it.
	entryBuf bytes.Buffer

	// failures counts the session's failed tool calls as they are written, for
	// the live figure a running session reports. Nil until TrackFailures
	// installs it, and a nil counter reports ABSENT rather than zero: a writer
	// nobody asked to count has measured nothing, and "0 failed" from a
	// producer that never looked is the false all-clear the count exists to
	// prevent.
	failures *FailureCounter
}

// TrackFailures installs a running count of the session's failed tool calls,
// seeded from the entries already on disk and advanced by every entry this
// writer appends from here on.
//
// That split is what makes the live figure whole-session rather than
// since-restart: seed carries the run before this process, and the writer sees
// every entry after it, because a turn reaches the transcript before any client
// can ask about it. The alternative — re-deriving from the file on demand —
// reads a transcript still being appended to and returns a stale floor, and the
// alternative to THAT — counting the session's in-memory history — sheds
// everything compaction summarizes away. Both under-report, which for failures
// is worse than reporting nothing.
//
// fromEntryOrdinal bounds the seed to the session's own span; see
// NewFailureCounter.
func (w *Writer) TrackFailures(seed []Entry, fromEntryOrdinal int) {
	if w == nil {
		return
	}
	w.ContinueFailures(NewFailureCounter(fromEntryOrdinal), seed)
}

// ContinueFailures is TrackFailures for a caller whose counter has already
// observed the entries before rest.
func (w *Writer) ContinueFailures(counter *FailureCounter, rest []Entry) {
	if w == nil {
		return
	}
	for _, entry := range rest {
		counter.Observe(entry.Turn)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.failures = counter
}

// FailedToolCalls is how many of the session's tool calls have failed so far,
// and whether anyone counted. It stays readable after Close so a session that
// ends while someone is watching keeps reporting its settled figure.
func (w *Writer) FailedToolCalls() (int, bool) {
	if w == nil {
		return 0, false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failures == nil {
		return 0, false
	}
	return w.failures.Count(), true
}

// NewWriter exclusively creates a transcript at path, writes the header as the first line,
// and returns a writer that keeps the file handle open for subsequent Record calls.
func NewWriter(path string, header Header) (*Writer, error) {
	return newWriterFS(afero.NewOsFs(), path, header, true)
}

// NewWriterWithFS creates a transcript writer over fs. It has the same behavior
// as NewWriter, but allows callers that already own a filesystem boundary to
// keep transcript persistence on that filesystem. As with
// OpenWriterForSessionWithFS, writers share a file's append tail only through
// a filesystem that names files as they are on the real disk.
func NewWriterWithFS(fs afero.Fs, path string, header Header) (*Writer, error) {
	return newWriterFS(fs, path, header, true)
}

// NewWriterNoSync creates a transcript file exactly like NewWriter, on the
// real OS filesystem, but skips the header fsync. Every other durability
// property (file exists at path, header bytes present, subsequent Record
// behavior) is identical — only the guarantee that the header survives a
// crash before the first fsync is given up. For tests whose contract is not
// crash durability; production always calls NewWriter.
func NewWriterNoSync(path string, header Header) (*Writer, error) {
	return newWriterFS(afero.NewOsFs(), path, header, false)
}

// newWriterFS is the filesystem-injecting seam behind NewWriter. Production
// passes afero.NewOsFs() (byte-identical to direct os calls); tests and the
// persistence fuzzer inject an in-memory or sandboxed filesystem. sync
// controls whether the header, the file's name and the directories created for it
// are fsynced before return.
func newWriterFS(fs afero.Fs, path string, header Header, sync bool) (*Writer, error) {
	header.Kind = "header"
	header.FormatVersion = FormatVersion

	mkdirAll := fs.MkdirAll
	if sync {
		mkdirAll = func(dir string, perm os.FileMode) error { return fsatomic.MkdirAllFS(fs, dir, perm) }
	}
	if err := mkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create transcript dir: %w", err)
	}

	f, tail, err := createTranscript(fs, path)
	if err != nil {
		return nil, err
	}
	w, err := writeTranscriptHeader(fs, f, tail, header, sync)
	if err != nil {
		abortHeader(fs, f, tail, path)
		return nil, err
	}
	return w, nil
}

// writeTranscriptHeader writes a created transcript's header. Its tail is
// registered first, so a writer that opens the file once the header lands
// joins that tail and may append before this writer does. This writer starts
// at move 0, the new tail's count before any writer positioned on it, so its
// first append re-seeks to the end if one has since.
func writeTranscriptHeader(fs afero.Fs, f afero.File, tail *appendTail, header Header, sync bool) (*Writer, error) {
	data, err := json.Marshal(header)
	if err != nil {
		return nil, fmt.Errorf("marshal transcript header: %w", err)
	}

	if _, err := f.Write(append(data, '\n')); err != nil {
		return nil, fmt.Errorf("write transcript header: %w", err)
	}

	if sync {
		if err := f.Sync(); err != nil {
			return nil, fmt.Errorf("sync transcript header: %w", err)
		}
		if err := fsatomic.SyncDirFS(fs, filepath.Dir(f.Name())); err != nil {
			return nil, fmt.Errorf("sync transcript name: %w", err)
		}
	}

	tail.mu.Lock()
	defer tail.mu.Unlock()
	// Never below what a shared tail already holds: a writer that opened the
	// file once the header landed has already scanned it.
	tail.recordedLength = max(tail.recordedLength, int64(len(data)+1))
	return newWriterOnTail(fs, f, tail, header, 0), nil
}

// newWriterOnTail builds a writer on its shared tail whose handle position
// reflects the tail's move tailMove. The caller holds tail.mu.
func newWriterOnTail(fs afero.Fs, f afero.File, tail *appendTail, header Header, tailMove uint64) *Writer {
	w := &Writer{fs: fs, file: f, tail: tail, tailMove: tailMove, lastSync: time.Now(), header: header}
	w.releaseTail = runtime.AddCleanup(w, (*appendTail).release, tail)
	return w
}

// Header returns the transcript's validated header: the header this writer
// wrote (NewWriter), or the one the resume scan validated
// (OpenWriterForSession). Callers that already hold the decoded entries of
// the same scan use it to project them without re-reading the file.
func (w *Writer) Header() Header {
	if w == nil {
		return Header{}
	}
	return w.header
}

// Stat reports the identity of the writer's open file, even if its path now
// names a different transcript.
func (w *Writer) Stat() (os.FileInfo, error) {
	if w == nil || w.file == nil {
		return nil, ErrWriterClosed
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed.Load() {
		return nil, ErrWriterClosed
	}
	return w.file.Stat()
}

// appendBatch is the locked entry to the sole write primitive. A single append
// is a batch of one through it. The door decides three things:
//   - whether a failed write rolls back: every door but the buffered one;
//   - whether the append forces an fsync past the SyncInterval gate: the
//     durable and synced doors;
//   - where a retained record's sync-failure diagnostic goes: the ordinary
//     doors queue it for the session to surface, while the synced door takes
//     it through the returned error, so it neither queues nor drains the
//     shared channel;
//   - what a closed writer means: to the ordinary doors a closed (or nil)
//     writer is a silent nil no-op, because a session with no state directory
//     writes into one for its whole life; the synced door must never read a
//     dropped write as durable, so a closed writer is ErrWriterClosed. The
//     check is made UNDER THE LOCK, so Close cannot slip in between a caller's
//     own closed check and the append — the race that let a DoorSynced write
//     return nil (durable) for a write that recorded nothing.
func (w *Writer) appendBatch(turns []schema.Turn, place Placement, door Door) (records []Record, retained, err error) {
	placed := make([]Placed, len(turns))
	for i, turn := range turns {
		placed[i] = Placed{Turn: turn, Place: place}
	}
	return w.appendPlaced(placed, door)
}

// appendPlaced is appendBatch for turns that each have their own placement. The
// append stamps the turns it is given.
func (w *Writer) appendPlaced(turns []Placed, door Door) (records []Record, retained, err error) {
	if w == nil {
		// A writer that never existed (a session with no state directory) is a
		// nil no-op for every door, synced or not — there is nothing to record
		// and nothing to lose. Only a CLOSED writer fails closed.
		return nil, nil, nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	defer w.scheduleSyncLocked()
	if w.closed.Load() {
		if door == DoorSynced {
			return nil, nil, ErrWriterClosed
		}
		return nil, nil, nil
	}
	// The deferred door rolls back a failed write like the durable one — a line
	// it cannot record is not left behind — but leaves its fsync to the
	// interval gate, which is the whole point of the door.
	return w.appendBatchLocked(turns, door != DoorBuffered, door == DoorDurable || door == DoorSynced, door != DoorSynced)
}

// appendBatchLocked encodes every turn into one buffer, seeks to the end once,
// writes once, optionally fsyncs once, and rolls back to the start offset on
// any failure. Every failure is classified in one place, settleFailedWriteLocked.
// It returns retained — the sync-failure diagnostic of a whole line left
// unsynced in the file — separately from err, a hard failure that recorded
// nothing. records holds one Record per turn when the batch was recorded, and
// is nil when it was not.
func (w *Writer) appendBatchLocked(turns []Placed, rollback, forceSync, queueRetained bool) (records []Record, retained, err error) {
	// The tail is held to the end of the append, rollback included; see
	// appendTail.
	w.tail.mu.Lock()
	defer w.tail.mu.Unlock()
	if w.poisoned || w.tail.poisoned.Load() {
		return nil, nil, ErrWriterPoisoned
	}
	if len(turns) == 0 {
		return nil, nil, nil
	}
	// Place every turn against a copy of the tail's turn state; the copy
	// becomes the tail's state only if the batch is recorded.
	placed := w.tail.turns
	for i := range turns {
		skip, placeErr := placed.place(&turns[i].Turn, turns[i].Place)
		if placeErr != nil {
			return nil, nil, placeErr
		}
		if skip {
			w.tail.turns = placed // what there was to end is over
			return nil, nil, nil
		}
	}
	if w.tailMove != w.tail.move {
		// Another writer on this file moved its end since this one last wrote,
		// so this handle's position is behind it.
		w.positionUnknown = true
	}
	if w.positionUnknown {
		// Write nothing until the end is known again. A seek that fails here
		// leaves the flag set, so the next attempt re-establishes it rather
		// than writing into the gap.
		if _, seekErr := w.file.Seek(0, io.SeekEnd); seekErr != nil {
			return nil, nil, fmt.Errorf("seek transcript append position: %w", seekErr)
		}
		w.positionUnknown = false
	}
	w.tailMove = w.tail.moved()

	firstSeq := w.tail.nextSeq
	w.entryBuf.Reset()
	enc := json.NewEncoder(&w.entryBuf) // Encode writes the trailing newline per entry
	batch := make([]Record, len(turns))
	for i, turn := range turns {
		start := w.entryBuf.Len()
		if encErr := enc.Encode(Entry{Kind: "entry", Seq: firstSeq + i, Turn: turn.Turn, MachineryFlagged: true}); encErr != nil {
			return nil, nil, fmt.Errorf("marshal transcript entry: %w: %w", ErrUnencodable, encErr)
		}
		batch[i] = Record{Recorded: true, Seq: firstSeq + i, Length: int64(w.entryBuf.Len() - start), Turn: turn.Turn}
	}
	data := w.entryBuf.Bytes()
	if w.entryBuf.Cap() >= maxRetainedEntryBuf {
		// One entry this large would pin its buffer for the writer's life.
		// data keeps the bytes alive until the write below returns.
		w.entryBuf = bytes.Buffer{}
	}
	// The batch's sequence numbers are spent from here on, whatever becomes of
	// its lines. A rolled-back line was in the file for a moment, and a reader
	// in another process may have seen it; reusing its Seq would give that
	// reader two different entries under one number.
	w.tail.nextSeq += len(turns)

	// Only a rolling-back door needs the start offset. The buffered door leaves
	// a failed write's bytes where they are, so it skips the seek — and its
	// filesystem-op sequence stays what it was before this became the one
	// primitive.
	var startOffset int64
	if rollback {
		var seekErr error
		if startOffset, seekErr = w.file.Seek(0, io.SeekEnd); seekErr != nil {
			return nil, nil, fmt.Errorf("seek transcript append start: %w", seekErr)
		}
	}

	previousDirty := w.dirty
	operation, failure, written := "", error(nil), len(data)
	if n, writeErr := w.writeLineLocked(data); writeErr != nil {
		operation, failure, written = "write transcript entry", writeErr, n
	} else {
		w.dirty = true
		if forceSync || w.SyncInterval == 0 || time.Since(w.lastSync) >= w.SyncInterval {
			if syncErr := w.syncLocked(); syncErr != nil {
				operation, failure = "sync transcript entry", syncErr
			}
		}
	}
	if failure != nil {
		var hard error
		if retained, hard = w.settleFailedWriteLocked(operation, failure, startOffset, written, len(data), rollback, previousDirty, queueRetained); hard != nil {
			return nil, nil, hard
		}
	}
	w.commitBatchLocked(batch, placed)
	return batch, retained, nil
}

// settleFailedWriteLocked is the single classification of a batch whose write
// or sync failed. attemptRollback (the durable door) tries to take the bytes
// back out first. It returns (retained, hard): retained is the sync-failure
// diagnostic of a whole line left in the file — a record — with hard nil; hard
// is a failure that recorded nothing (a clean rollback, or a partial line). The
// outcomes:
//   - a clean rollback removed the batch: nothing recorded, hard = the error;
//   - the whole buffer is in the file (a run of records): count the turns, keep
//     the dirty debt, and return it as retained — queued for DrainWarnings when
//     queueRetained, else handed to the caller — the writer stays usable;
//   - only part of the buffer is in the file (a partial line): the writer is
//     poisoned permanently, hard = the error.
//
// This is the survive-and-reconcile rule, not poison-on-any-rollback-failure
// (the durability ruling on #1198). A whole line that landed is a record every
// reader finds, so the writer keeps it and lets the next fsync settle the
// debt; poisoning it would make the better outcome fatal while the worse one
// stays survivable. The residual window is a crash between the failed rollback
// and that next fsync: the file keeps the pre-rollback state, and OpenWriter's
// recovery truncates a torn tail, so the original stays readable.
func (w *Writer) settleFailedWriteLocked(operation string, cause error, startOffset int64, written, bufLen int, attemptRollback, previousDirty, queueRetained bool) (retained, hard error) {
	if attemptRollback {
		removed, rollbackErr := w.rollbackAppendLocked(startOffset)
		if rollbackErr == nil {
			w.dirty = previousDirty
			return nil, fmt.Errorf("%s: %w", operation, cause)
		}
		if removed {
			// The bytes are gone; a later rollback step failed, but nothing is
			// recorded and the file's end is what rollbackAppendLocked settled.
			return nil, fmt.Errorf("%s: %w; %w: %w", operation, cause, ErrRollbackFailed, rollbackErr)
		}
		cause = fmt.Errorf("%w; %w: %w", cause, ErrRollbackFailed, rollbackErr)
	}
	if written == 0 {
		// Nothing landed: the file and the position are as they were, so the
		// writer stays usable and a retry still lands.
		return nil, fmt.Errorf("%s: %w", operation, cause)
	}
	w.dirty = true // Close flushes only what it is told is dirty.
	if written != bufLen {
		// A partial line is the remains of a record, not a record. No fsync
		// makes it whole, and an append onto it — by this writer or any other
		// on the file — would be unreadable.
		w.poisoned = true
		w.tail.poisoned.Store(true)
		return nil, fmt.Errorf("%s: %w", operation, cause)
	}
	// The whole buffer is a record every reader will find: count it, keep it as
	// unsynced debt the next fsync settles, and report the failure as a warning.
	retained = fmt.Errorf("%s: %w", operation, cause)
	if queueRetained {
		w.queueWarningLocked(retained)
	}
	return retained, nil
}

// commitBatchLocked records a batch whose whole buffer is in the file: each
// line takes the next entry ordinal and its place in the recorded length, and
// counts the failures it settles — the bookkeeping a later reader of the file
// would do, and adopts placed, the turn state the batch was placed against.
// Only a recorded line takes an ordinal. Callers hold the tail.
func (w *Writer) commitBatchLocked(batch []Record, placed turnPlacement) {
	w.tail.turns = placed
	for i := range batch {
		rec := &batch[i]
		rec.Ordinal = w.tail.nextOrdinal
		rec.Offset = w.tail.recordedLength
		w.tail.nextOrdinal++
		w.tail.recordedLength += rec.Length
		w.failures.Observe(rec.Turn)
		if w.tail.onRecorded != nil {
			w.tail.onRecorded(*rec)
		}
	}
}

// EstablishDurability fsyncs the transcript's current complete contents
// without appending another entry. Recovery callers use it before treating a
// readable record from an earlier ambiguous write as authoritative.
func (w *Writer) EstablishDurability() error {
	if w == nil || w.file == nil {
		return errors.New("transcript writer is nil")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	defer w.scheduleSyncLocked()
	if w.closed.Load() {
		return errors.New("transcript writer is closed")
	}
	if err := w.syncLocked(); err != nil {
		return fmt.Errorf("sync transcript durability barrier: %w", err)
	}
	return nil
}

// SettleUnsyncedDebt fsyncs only when this writer has recorded data no
// successful sync has covered yet. A writer whose every record synced is
// already durable, so a barrier over it verifies nothing and adds only a
// fresh chance to fail; callers that discard journal state on the strength
// of a synced row use this door. Callers that must also verify rows
// inherited from an earlier writer keep EstablishDurability, whose sync is
// unconditional.
func (w *Writer) SettleUnsyncedDebt() error {
	if w == nil || w.file == nil {
		return errors.New("transcript writer is nil")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	defer w.scheduleSyncLocked()
	if w.closed.Load() {
		return errors.New("transcript writer is closed")
	}
	if !w.dirty {
		return nil
	}
	if err := w.syncLocked(); err != nil {
		return fmt.Errorf("sync transcript durability barrier: %w", err)
	}
	return nil
}

// syncLocked fsyncs the file and settles the writer's debt. A failure leaves
// the debt as it was. Callers hold w.mu.
func (w *Writer) syncLocked() error {
	err := w.file.Sync()
	w.lastSyncAttempt = time.Now()
	if err != nil {
		w.syncFailures++
		return err
	}
	w.lastSync = w.lastSyncAttempt
	w.syncFailures = 0
	w.dirty = false
	return nil
}

// maxSyncBackoffShift caps the background sync's wait at 32 intervals.
const maxSyncBackoffShift = 5

// scheduleSyncLocked makes the pending background sync match the writer's debt:
// one timer while records are unsynced, none for a writer that is clean,
// closed, or syncs every record itself. A poisoned writer keeps its timer: the
// whole records before the broken line are still owed their sync. Every
// operation that can change the debt ends with it. Callers hold w.mu.
func (w *Writer) scheduleSyncLocked() {
	if !w.dirty || w.closed.Load() || w.SyncInterval <= 0 {
		w.cancelSyncLocked()
		return
	}
	if w.syncTimer != nil {
		return
	}
	last := w.lastSync
	if w.syncFailures > 0 {
		last = w.lastSyncAttempt
	}
	wait := w.SyncInterval<<min(w.syncFailures, maxSyncBackoffShift) - time.Since(last)
	w.syncRuns.Add(1)
	var timer *time.Timer
	timer = time.AfterFunc(wait, func() {
		defer w.syncRuns.Done()
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.syncTimer != timer {
			return // cancelled after it fired
		}
		w.syncTimer = nil
		defer w.scheduleSyncLocked()
		// Only the first failure in a row is news: the caller that met an
		// earlier one was told, and one warning per attempt would bury it.
		if err := w.syncLocked(); err != nil && w.syncFailures == 1 {
			w.queueWarningLocked(fmt.Errorf("sync transcript entries: %w", err))
		}
	})
	w.syncTimer = timer
}

// cancelSyncLocked drops the pending background sync. Callers hold w.mu.
func (w *Writer) cancelSyncLocked() {
	if w.syncTimer == nil {
		return
	}
	if w.syncTimer.Stop() {
		w.syncRuns.Done()
	}
	w.syncTimer = nil
}

// Poisoned reports whether this writer has stopped accepting appends after an
// append it could not resolve. Nil-safe, like the append doors themselves: a
// session with no state directory has no writer and so has nothing to refuse.
// Callers use it to fail closed before doing work whose records would be lost —
// see ErrWriterPoisoned.
func (w *Writer) Poisoned() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.poisonedLocked()
}

// poisonedLocked reports whether this writer, or any writer on its file, left
// a partial line that no resume has yet cut off. Callers hold w.mu.
func (w *Writer) poisonedLocked() bool {
	return w.poisoned || w.tail.poisoned.Load()
}

// Closed reports whether this writer has been closed and its ordinary appends
// have become silent no-ops. Nil-safe, like the append doors: a session with no
// state directory has no writer and so nothing to refuse.
func (w *Writer) Closed() bool {
	if w == nil {
		return false
	}
	return w.closed.Load()
}

// WhileHealthy runs f under the writer's write door when the writer still
// accepts records, and returns nil when it ran. This is an admission decision,
// not a sample of one: an append holds this same door across its write, and a
// write it cannot resolve records the poison under the door, so an append that
// poisons is either already visible here -- f does not run -- or it has not
// started, which orders the poison after f. A poison another writer on the same
// file leaves is not taken under this door: one that lands while f runs refuses
// this writer's next append instead. A caller that checks Poisoned()
// outside the door can promise neither, and publishing work between such a check
// and its commit leaves a window for a poisoning to land in.
//
// A closed writer is refused too, with its own reason rather than the poisoned
// one: its ordinary appends are silent no-ops, so work published against it
// would record nothing, but nothing was poisoned.
//
// f runs while the door is held, so it must not append to this writer and must
// not take a lock whose holder appends: it is the announcement that the work is
// about to be done, not the work itself. Nil-safe, like the append doors: a
// session with no state directory has no writer and so nothing to refuse.
func (w *Writer) WhileHealthy(f func()) error {
	if w == nil {
		f()
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.poisonedLocked() {
		return ErrWriterPoisoned
	}
	if w.closed.Load() {
		return ErrWriterClosed
	}
	f()
	return nil
}

// DrainWarnings removes and returns every pending retained-entry diagnostic —
// wrapped errors carrying the sync cause and ErrRollbackFailed. A retained entry
// (whole line in the file, no fsync) is recorded, so the append returned nil;
// its sync failure reaches a client only here. The session drains after its
// write returns, where emitting is safe. The pending count lets a caller skip
// the lock entirely when the queue is empty, which is the overwhelming case.
func (w *Writer) DrainWarnings() []error {
	if w == nil || w.pendingWarnings.Load() == 0 {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	warnings := w.retainedWarnings
	w.retainedWarnings = nil
	w.pendingWarnings.Store(0)
	return warnings
}

// queueWarningLocked records the diagnostic of an append whose whole line
// landed but did not sync, or of the background sync it was left to. The append
// itself returned nil — the entry is a record — so DrainWarnings is the only
// channel the sync failure has.
func (w *Writer) queueWarningLocked(err error) {
	w.retainedWarnings = append(w.retainedWarnings, err)
	w.pendingWarnings.Store(int32(len(w.retainedWarnings)))
}

// writeLineLocked writes the whole line, reporting how much of it reached the
// file. The count is what decides whether a failed write left a record behind
// or only the remains of one.
func (w *Writer) writeLineLocked(line []byte) (int, error) {
	written := 0
	for len(line) > 0 {
		n, err := w.file.Write(line)
		written += n
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
		line = line[n:]
	}
	return written, nil
}

// rollbackAppendLocked takes the entry written at startOffset back out of the
// file. It reports whether the entry is gone, which only the truncate decides:
// a truncate that succeeded has removed the entry even when the seek or sync
// after it fail, and a truncate that failed leaves the entry where a later
// reader will find it. It also records on the writer whether the file's end is
// still known, since the seek that restores it is the step that can fail on its
// own.
func (w *Writer) rollbackAppendLocked(startOffset int64) (removed bool, err error) {
	truncateErr := w.file.Truncate(startOffset)
	_, seekErr := w.file.Seek(0, io.SeekEnd)
	removed = truncateErr == nil
	// Only a truncate that moved the end and a seek that could not follow it
	// leave the position wrong. A truncate that failed left the entry in the
	// file, so the position this append reached is still the file's end. Set
	// only: no rollback outcome establishes an end this writer had already lost.
	if removed && seekErr != nil {
		w.positionUnknown = true
	}
	if truncateErr != nil && seekErr != nil {
		return removed, fmt.Errorf("truncate to %d: %w; seek eof: %w", startOffset, truncateErr, seekErr)
	}
	if truncateErr != nil {
		return removed, fmt.Errorf("truncate to %d: %w", startOffset, truncateErr)
	}
	if seekErr != nil {
		return removed, fmt.Errorf("seek eof: %w", seekErr)
	}
	if syncErr := w.file.Sync(); syncErr != nil {
		return removed, fmt.Errorf("sync rollback truncate: %w", syncErr)
	}
	return removed, nil
}

// Close syncs and closes the underlying file. Idempotent: safe to call multiple times.
// No-op if the receiver is nil.
func (w *Writer) Close() error {
	if w == nil || w.file == nil {
		return nil
	}

	// Acquire mu so any in-flight Record finishes before we close.
	w.mu.Lock()
	w.closed.Store(true)
	w.cancelSyncLocked()
	w.mu.Unlock()
	w.syncRuns.Wait() // a timer that already fired finds itself cancelled

	var closeErr error
	w.closeOnce.Do(func() {
		// Flush any dirty writes before closing.
		if w.dirty {
			if err := w.file.Sync(); err != nil {
				closeErr = fmt.Errorf("sync transcript on close: %w", err)
			}
			w.dirty = false
		}
		if err := w.file.Close(); err != nil && closeErr == nil {
			closeErr = fmt.Errorf("close transcript file: %w", err)
		}
		w.releaseTail.Stop()
		runtime.KeepAlive(w) // Stop removes the cleanup only if w is reachable across it
		w.tail.release()
	})
	return closeErr
}

// OpenWriter opens an existing transcript file for appending.
// Reads the file once to count valid entries and determine the next seq number.
// Truncates any partial last line for crash recovery. Uses a single file handle
// for the entire read-truncate-append sequence to avoid TOCTOU races.
func OpenWriter(path string) (*Writer, error) {
	w, _, _, err := openWriter(path, "", false, nil)
	return w, err
}

// OpenWriterForSession opens a transcript for resume, requiring its header to
// belong to expectedSessionID and returning the validated semantic entries.
func OpenWriterForSession(path, expectedSessionID string) (*Writer, []Entry, error) {
	writer, entries, _, err := openWriter(path, expectedSessionID, false, nil)
	return writer, entries.Retained(), err
}

// OpenWriterForRestore is OpenWriterForSession for the caller that projects a
// retained resident history: it also returns the byte range each entry was read
// from, in entry order. The entries themselves stay free of provenance, so
// other readers keep the persisted shape.
//
// The scan calls supersede, when set, once for each entry that a later
// compaction replaced, in file order and as soon as it reads that compaction.
// A long session is mostly superseded entries, so a caller that drops what it
// will not read from them keeps the scan from ever holding the whole transcript.
// What supersede leaves on an entry is what the returned Entries yield for it.
func OpenWriterForRestore(path, expectedSessionID string, supersede func(*Entry)) (*Writer, *Entries, []schema.TurnStored, error) {
	return openWriter(path, expectedSessionID, true, supersede)
}

// OpenWriterForSessionWithFS is the filesystem-injecting form of
// OpenWriterForSession. It preserves the same identity validation and semantic
// entry return while allowing a caller that already owns a filesystem boundary
// to resume through it.
//
// Writers on one file share its append tail (see appendTail) only when fs
// names files as they are on the real disk, as afero.NewOsFs does: the tail
// pins the file by that name. In-memory writers have private tails. A disk
// wrapper must let the writer establish the identity of its native file.
func OpenWriterForSessionWithFS(fs afero.Fs, path, expectedSessionID string) (*Writer, []Entry, error) {
	writer, entries, _, err := resumeWriterScan(fs, func() (afero.File, error) { return fs.OpenFile(path, os.O_RDWR|noFollowTranscript, 0) }, expectedSessionID, false, nil)
	return writer, entries.Retained(), err
}

func openWriter(path, expectedSessionID string, wantRanges bool, supersede func(*Entry)) (*Writer, *Entries, []schema.TurnStored, error) {
	return resumeWriterScan(afero.NewOsFs(), func() (afero.File, error) { return openTranscriptAppendFile(path) }, expectedSessionID, wantRanges, supersede)
}

// openWriterFS is the filesystem-injecting seam used by tests and the
// persistence fuzzer. Production uses openWriter so it can refuse symlinks at
// the operating-system open boundary.
func openWriterFS(fs afero.Fs, path string) (*Writer, error) {
	w, _, err := OpenWriterForSessionWithFS(fs, path, "")
	return w, err
}

func resumeWriterScan(fs afero.Fs, open func() (afero.File, error), expectedSessionID string, wantRanges bool, supersede func(*Entry)) (*Writer, *Entries, []schema.TurnStored, error) {
	f, tail, err := attachForResume(open, expectedSessionID)
	if err != nil {
		return nil, nil, nil, err
	}
	// Scan under the tail so another writer's append is either wholly before
	// the scan or wholly after it: never a crash tail to truncate.
	tail.mu.Lock()
	defer tail.mu.Unlock()
	header, entries, stored, nextSeq, recordedLength, _, err := scanForResumeCounting(f, tail.recordedLength, expectedSessionID, wantRanges, supersede)
	if err != nil {
		_ = f.Close() // cleanup on error path; the scan error is what matters
		tail.release()
		return nil, nil, nil, err
	}
	// Another writer still open on the file may have used more of the sequence
	// than the file shows; never go back below it.
	tail.nextSeq = max(tail.nextSeq, nextSeq)
	tail.nextOrdinal = max(tail.nextOrdinal, uint64(entries.Len()))
	tail.recordedLength = max(tail.recordedLength, recordedLength)
	// The scan cut any partial line off the end, so the file ends in whole
	// records again; only the writer that left the line stays poisoned.
	tail.poisoned.Store(false)
	writer := newWriterOnTail(fs, f, tail, header, tail.moved())
	return writer, entries, stored, nil
}

// resumeDecodeStats records the decode work one resume scan did, so a caller
// that cares about the cost — a test pinning that resume pays one decode pass
// per entry, not two — can read what actually ran rather than infer it from
// elapsed time. The zero value means "nobody asked".
type resumeDecodeStats struct {
	// EntriesDecoded is how many entry records the scan decoded.
	EntriesDecoded int
	// EntryBytesDecoded is the payload bytes those records held.
	EntryBytesDecoded int64
}

// scanForResumeCounting validates the transcript, truncates any crash tail,
// positions f at the end, and returns the header, the entries, the next
// sequence number, the recorded length, and the decode work it did. See
// resumeDecodeStats. When wantRanges is set it also returns each entry's byte
// range in entry order; otherwise that slice is nil.
//
// recorded is the length a writer still open on the file has recorded, 0 when
// there is none. The lines within it are records whatever follows them; behind
// it, a compaction commit that a torn line cut short is truncated with that line.
func scanForResumeCounting(f afero.File, recorded int64, expectedSessionID string, wantRanges bool, supersede func(*Entry)) (Header, *Entries, []schema.TurnStored, int, int64, resumeDecodeStats, error) {
	// Validate complete v2 records while finding the next sequence and the byte
	// boundary before any crash tail. The shared framer drains an arbitrarily
	// large unterminated tail without retaining the file in memory.
	//
	// The decode runs on resume_decode.go's bounded pool: it is pure CPU over
	// independent lines, and on a huge transcript it is the whole of a resumed
	// daemon's pre-rendezvous wait. This scan still owns the guarantees a
	// reader of the file sees -- entries in file order, the first file-order
	// error, and the truncation below -- and the pool reports both, so moving
	// the decode off this goroutine changes only how long it takes.
	info, err := f.Stat()
	if err != nil {
		return Header{}, nil, nil, 0, 0, resumeDecodeStats{}, fmt.Errorf("read transcript for resume: %w", err)
	}
	size := info.Size()
	settled, torn, err := readSettledEnd(f, size)
	if err != nil {
		return Header{}, nil, nil, 0, 0, resumeDecodeStats{}, fmt.Errorf("read transcript for resume: %w", err)
	}
	settled = min(max(settled, recorded), torn)
	hasPartialTail := torn < size
	decode := newResumeDecoder(resumeDecodeWorkerCount(runtime.GOMAXPROCS(0)), supersede)
	reader := bufio.NewReaderSize(io.LimitReader(f, settled), 64*1024)
	var validLen int64
	headerRead := false
	var header Header
	var stats resumeDecodeStats
	var stored []schema.TurnStored
	for {
		lineOffset := validLen
		// ReadLine, not LineBuffer: a submitted line is retained by the decode
		// pool past the moment the scan reads the next one, so the framer must
		// hand over bytes it will not overwrite. The reuse saves an allocation
		// and a copy per record, and it is what a pool cannot have.
		line, complete, bytesRead, readErr := ReadLine(reader, DefaultMaxLineBytes)
		if readErr != nil {
			// Every submitted line precedes this read in file order, so a
			// failed decode among them is the first file-order error and
			// outranks the read failure that stopped the scan. finish still
			// runs on both arms: no worker outlives the scan.
			_, entryErr := decode.finish()
			if entryErr != nil {
				return Header{}, nil, nil, 0, 0, stats, fmt.Errorf("parse transcript entry: %w", entryErr)
			}
			return Header{}, nil, nil, 0, 0, stats, fmt.Errorf("read transcript for resume: %w", readErr)
		}
		if !complete {
			break
		}
		validLen += bytesRead
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if !headerRead {
			var err error
			header, err = DecodeHeader(line)
			if err != nil {
				_, _ = decode.finish()
				return Header{}, nil, nil, 0, 0, stats, fmt.Errorf("parse transcript header: %w", err)
			}
			if expectedSessionID != "" && header.SessionID != expectedSessionID {
				_, _ = decode.finish()
				return Header{}, nil, nil, 0, 0, stats, &SessionIDMismatchError{HeaderSessionID: header.SessionID, RequestedSessionID: expectedSessionID}
			}
			headerRead = true
			continue
		}
		// Counted here, not in the worker: this is what the scan hands a
		// decoder, and the pool is the thing that decodes it.
		stats.EntriesDecoded++
		stats.EntryBytesDecoded += int64(len(line))
		if wantRanges {
			stored = append(stored, schema.TurnStored{Offset: lineOffset, Length: bytesRead})
		}
		decode.submit(line)
	}
	entries, entryErr := decode.finish()
	if entryErr != nil {
		return Header{}, nil, nil, 0, 0, stats, fmt.Errorf("parse transcript entry: %w", entryErr)
	}
	if wantRanges && entries.Len() != len(stored) {
		return Header{}, nil, nil, 0, 0, stats, fmt.Errorf("resume scan decoded %d entries from %d records", entries.Len(), len(stored))
	}
	if !headerRead {
		if hasPartialTail && validLen == 0 {
			return Header{}, nil, nil, 0, 0, stats, errors.New("transcript has no complete lines")
		}
		return Header{}, nil, nil, 0, 0, stats, fmt.Errorf("%w: missing transcript header", ErrUnsupportedFormat)
	}

	if hasPartialTail {
		if err := f.Truncate(validLen); err != nil {
			return Header{}, nil, nil, 0, 0, stats, fmt.Errorf("truncate partial line: %w", err)
		}
	}

	maxSeq := -1
	for _, entry := range entries.All() {
		if entry.Seq > maxSeq {
			maxSeq = entry.Seq
		}
	}
	// Use max(seq)+1 so resumed writes never collide with existing entries,
	// even if earlier entries were lost to crash recovery.
	nextSeq := 0
	if maxSeq >= 0 {
		nextSeq = maxSeq + 1
	}

	// Seek to end for subsequent appends.
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		return Header{}, nil, nil, 0, 0, stats, fmt.Errorf("seek to end of transcript: %w", err)
	}

	entries.end = validLen
	return header, entries, stored, nextSeq, validLen, stats, nil
}
