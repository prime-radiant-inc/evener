package transcript

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// The resume corpus pins the outcome of OpenWriterForSession on the transcript
// shapes a resume actually meets: a clean file, a crash tail, a compaction
// anchor mid-file, and corruption on either side of that anchor. Every
// expected value below was produced by running this package's resume path, so
// a change that alters any of them is a resume that reads a transcript
// differently than the build before it — which for a durability-adjacent path
// means a silently different session.
//
// Two properties are the reason this table exists:
//
//   - A torn tail is truncated and the resume succeeds, while a corrupt
//     COMPLETE line fails the whole resume and leaves every byte in place.
//     The order matters: the scan validates before it truncates, so a file
//     with both a corrupt line and a torn tail is left untouched.
//   - Every entry before the last compaction anchor is returned, not only the
//     ones ResumeHistory retains. Resume's callers consume that prefix: see
//     TestResumeReturnsEntriesBeforeTheCompactionAnchor.

const corpusHeader = `{"kind":"header","format_version":2,"session_id":"CORPUS","created_at":"2026-10-25T00:16:04.227716886Z","profile_id":"p","model":"m"}` + "\n"

// corpusCase is one transcript body and the resume outcome pinned for it.
type corpusCase struct {
	name string
	body string

	// wantFailure says the resume must fail, and wantErr lists the sentinels
	// its error must match. A failing case with no sentinel wants a failure
	// this package does not name with one (a strict-decode error, say).
	wantFailure bool
	wantErr     []error
	// wantErrExact, when set, is the exact error text a failing case must
	// report.
	wantErrExact string

	// wantEntries is the "seq:KIND" sequence the scan must return.
	wantEntries []string
	// wantNextSeq is the sequence the resumed writer gave its next append.
	wantNextSeq int
	// wantTruncated reports whether the resume cut the file's tail.
	wantTruncated bool
}

func corpusTurn(kind schema.TurnKind, text string) schema.Turn {
	return schema.NewTurn(kind, llm.User(text))
}

// corpusLinePreFlag writes an entry the way a build before the machinery flag
// did, so the resume path's pre-flag inference is exercised too.
func corpusLinePreFlag(t *testing.T, seq int, turn schema.Turn) string {
	t.Helper()
	encoded, err := json.Marshal(Entry{Kind: "entry", Seq: seq, Turn: turn})
	if err != nil {
		t.Fatalf("marshal pre-flag corpus entry: %v", err)
	}
	return string(encoded) + "\n"
}

func corpusCases(t *testing.T) []corpusCase {
	t.Helper()
	clean := corpusHeader +
		corpusLine(t, 0, corpusTurn(schema.TurnUserInput, "u0")) +
		corpusLine(t, 1, corpusTurn(schema.TurnAssistant, "a1")) +
		corpusLine(t, 2, corpusTurn(schema.TurnUserInput, "u2"))
	// A checkpoint mid-file: the shape issue #6418 wants to start decoding
	// from. Exactly one entry (seq 0) precedes it, and it is the state the fix
	// must not skip; the multi-entry prefix lives in
	// TestResumeReturnsEntriesBeforeTheCompactionAnchor below.
	checkpoint := corpusHeader +
		corpusLine(t, 0, corpusTurn(schema.TurnUserInput, "u0")) +
		corpusLine(t, 1, corpusTurn(schema.TurnCheckpoint, "ck1")) +
		corpusLine(t, 2, corpusTurn(schema.TurnUserInput, "u2")) +
		corpusLine(t, 3, corpusTurn(schema.TurnAssistant, "a3"))

	return []corpusCase{
		{
			name:        "clean",
			body:        clean,
			wantEntries: []string{"0:USER_INPUT", "1:ASSISTANT", "2:USER_INPUT"},
			wantNextSeq: 3,
		},
		{
			name:          "partial_tail_after_crash",
			body:          clean + `{"kind":"entry","seq":3,`,
			wantEntries:   []string{"0:USER_INPUT", "1:ASSISTANT", "2:USER_INPUT"},
			wantNextSeq:   3,
			wantTruncated: true,
		},
		{
			name:        "checkpoint_midfile",
			body:        checkpoint,
			wantEntries: []string{"0:USER_INPUT", "1:CHECKPOINT", "2:USER_INPUT", "3:ASSISTANT"},
			wantNextSeq: 4,
		},
		{
			name:        "checkpoint_last",
			body:        corpusHeader + corpusLine(t, 0, corpusTurn(schema.TurnUserInput, "u0")) + corpusLine(t, 1, corpusTurn(schema.TurnCheckpoint, "ck1")),
			wantEntries: []string{"0:USER_INPUT", "1:CHECKPOINT"},
			wantNextSeq: 2,
		},
		{
			name:          "partial_tail_after_checkpoint",
			body:          corpusHeader + corpusLine(t, 0, corpusTurn(schema.TurnUserInput, "u0")) + corpusLine(t, 1, corpusTurn(schema.TurnCheckpoint, "ck1")) + corpusLine(t, 2, corpusTurn(schema.TurnUserInput, "u2")) + `{"kind":"entry","seq":3,`,
			wantEntries:   []string{"0:USER_INPUT", "1:CHECKPOINT", "2:USER_INPUT"},
			wantNextSeq:   3,
			wantTruncated: true,
		},
		{
			name:        "malformed_before_checkpoint",
			body:        corpusHeader + corpusLine(t, 0, corpusTurn(schema.TurnUserInput, "u0")) + "{not json}\n" + corpusLine(t, 1, corpusTurn(schema.TurnCheckpoint, "ck1")),
			wantFailure: true,
			wantErr:     []error{ErrInvalidRecordBoundary},
		},
		{
			name:        "malformed_after_checkpoint",
			body:        corpusHeader + corpusLine(t, 0, corpusTurn(schema.TurnCheckpoint, "ck1")) + "{not json}\n" + corpusLine(t, 1, corpusTurn(schema.TurnUserInput, "u2")),
			wantFailure: true,
			wantErr:     []error{ErrInvalidRecordBoundary},
		},
		{
			// The corrupt line comes before the torn tail, so the resume fails
			// with the file untouched: the scan truncates only after every
			// complete line has validated.
			name:        "malformed_then_partial_tail",
			body:        corpusHeader + corpusLine(t, 0, corpusTurn(schema.TurnCheckpoint, "ck1")) + "{not json}\n" + `{"kind":"entry","seq":2,`,
			wantFailure: true,
			wantErr:     []error{ErrInvalidRecordBoundary},
		},
		{
			name:        "unknown_field_before_checkpoint",
			body:        corpusHeader + corpusLine(t, 0, corpusTurn(schema.TurnUserInput, "u0")) + `{"kind":"entry","seq":1,"nonesuch":true,"turn":{"format":1,"kind":"CHECKPOINT","message":{"role":"user","content":[]}}}` + "\n" + corpusLine(t, 2, corpusTurn(schema.TurnUserInput, "u2")),
			wantFailure: true,
		},
		{
			name:        "unknown_field_after_checkpoint",
			body:        corpusHeader + corpusLine(t, 0, corpusTurn(schema.TurnCheckpoint, "ck1")) + `{"kind":"entry","seq":1,"nonesuch":true,"turn":{"format":1,"kind":"USER_INPUT","message":{"role":"user","content":[]}}}` + "\n",
			wantFailure: true,
		},
		{
			// Sequence numbers need not be contiguous: a resumed writer takes
			// max(seq)+1 so it can never reuse one lost to crash recovery.
			name:        "seq_gap",
			body:        corpusHeader + corpusLine(t, 5, corpusTurn(schema.TurnUserInput, "u0")) + corpusLine(t, 9, corpusTurn(schema.TurnCheckpoint, "ck1")) + corpusLine(t, 12, corpusTurn(schema.TurnUserInput, "u2")),
			wantEntries: []string{"5:USER_INPUT", "9:CHECKPOINT", "12:USER_INPUT"},
			wantNextSeq: 13,
		},
		{
			name:        "blank_lines",
			body:        corpusHeader + "\n" + corpusLine(t, 0, corpusTurn(schema.TurnUserInput, "u0")) + "\n\n" + corpusLine(t, 1, corpusTurn(schema.TurnCheckpoint, "ck1")) + "\n" + corpusLine(t, 2, corpusTurn(schema.TurnUserInput, "u2")),
			wantEntries: []string{"0:USER_INPUT", "1:CHECKPOINT", "2:USER_INPUT"},
			wantNextSeq: 3,
		},
		{
			name:          "blank_lines_and_partial_tail",
			body:          corpusHeader + "\n" + corpusLine(t, 0, corpusTurn(schema.TurnUserInput, "u0")) + "\n\n" + `{"kind":"entry","se`,
			wantEntries:   []string{"0:USER_INPUT"},
			wantNextSeq:   1,
			wantTruncated: true,
		},
		{
			name:        "pre_flag_entry",
			body:        corpusHeader + corpusLinePreFlag(t, 0, corpusTurn(schema.TurnUserInput, "u0")) + corpusLine(t, 1, corpusTurn(schema.TurnCheckpoint, "ck1")),
			wantEntries: []string{"0:USER_INPUT", "1:CHECKPOINT"},
			wantNextSeq: 2,
		},
		{
			name:        "no_header",
			body:        corpusLine(t, 0, corpusTurn(schema.TurnUserInput, "u0")) + corpusLine(t, 1, corpusTurn(schema.TurnAssistant, "a1")),
			wantFailure: true,
			wantErr:     []error{ErrUnsupportedFormat},
		},
		{
			name:        "torn_first_line",
			body:        `{"kind":"header","format_version":2,"sess`,
			wantFailure: true,
		},
		{
			name:         "no_complete_lines_rejected_with_exact_error",
			body:         "no-newline-anywhere",
			wantFailure:  true,
			wantErrExact: "transcript has no complete lines",
		},
		{
			name:        "empty",
			body:        "",
			wantFailure: true,
			// The resume path's missing-header error wraps ErrUnsupportedFormat
			// only; ErrMissingHeader is transcript.Scan's, not resume's.
			wantErr: []error{ErrUnsupportedFormat},
		},
		{
			// A header-only transcript resumes with a non-nil empty entry slice:
			// the delegate-attention fold keys on nilness to decide whether it
			// can fold in memory or must re-read the file.
			name:        "header_only",
			body:        corpusHeader,
			wantEntries: []string{},
			wantNextSeq: 0,
		},
		{
			name:        "v1_header",
			body:        `{"kind":"header","format_version":1,"session_id":"CORPUS","created_at":"2026-10-25T00:16:04Z","profile_id":"p","model":"m"}` + "\n" + corpusLine(t, 0, corpusTurn(schema.TurnUserInput, "u0")),
			wantFailure: true,
			wantErr:     []error{ErrUnsupportedFormat},
		},
		{
			name:        "v1_header_with_partial_tail_rejected_unchanged",
			body:        `{"kind":"header","format_version":1}` + "\npartial-tail",
			wantFailure: true,
			wantErr:     []error{ErrUnsupportedFormat},
		},
		{
			name:        "header_missing_version_rejected_unsupported",
			body:        `{"kind":"header"}` + "\n",
			wantFailure: true,
			wantErr:     []error{ErrUnsupportedFormat},
		},
		{
			// The header session ID matches the resume request so the scan
			// reaches the second header line instead of refusing the first.
			name:        "duplicate_header_rejected_unsupported",
			body:        `{"kind":"header","format_version":2,"session_id":"CORPUS"}` + "\n" + `{"kind":"header","format_version":2,"session_id":"CORPUS"}` + "\n",
			wantFailure: true,
			wantErr:     []error{ErrUnsupportedFormat},
		},
		{
			name:        "nonentry_kind",
			body:        corpusHeader + corpusLine(t, 0, corpusTurn(schema.TurnUserInput, "u0")) + `{"kind":"summary","seq":1}` + "\n",
			wantFailure: true,
			wantErr:     []error{ErrUnsupportedFormat},
		},
		{
			name:        "nonentry_kind_then_partial_tail",
			body:        corpusHeader + `{"kind":"summary","seq":1}` + "\n" + `{"kind":"entry","se`,
			wantFailure: true,
			wantErr:     []error{ErrUnsupportedFormat},
		},
	}
}

func TestResumeCorpus(t *testing.T) {
	t.Parallel()
	for _, tc := range corpusCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "transcript.jsonl")
			if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
				t.Fatalf("write corpus transcript: %v", err)
			}

			w, entries, resumeErr := OpenWriterForSession(path, "CORPUS")

			// Compare the bytes, not the length: a resume that rewrote bytes in
			// place, or cut at the wrong boundary while reporting a consistent
			// RecordedLength, would pass a size-only check.
			resumedBytes, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read corpus transcript after resume: %v", err)
			}
			truncated := len(resumedBytes) != len(tc.body)
			if truncated != tc.wantTruncated {
				t.Fatalf("tail truncated = %v, want %v (%d bytes before, %d after)", truncated, tc.wantTruncated, len(tc.body), len(resumedBytes))
			}

			if !tc.wantFailure {
				if resumeErr != nil {
					t.Fatalf("resume error = %v, want the case to resume", resumeErr)
				}
			} else {
				if resumeErr == nil {
					t.Fatalf("resume succeeded, want an error matching %v", tc.wantErr)
				}
				if w != nil {
					_ = w.Close()
					t.Fatal("a failed resume returned a writer; the caller would append to a transcript it could not validate")
				}
				for _, want := range tc.wantErr {
					if !errors.Is(resumeErr, want) {
						t.Fatalf("resume error = %v, want errors.Is(%v)", resumeErr, want)
					}
				}
				if tc.wantErrExact != "" && resumeErr.Error() != tc.wantErrExact {
					t.Fatalf("resume error = %q, want %q", resumeErr.Error(), tc.wantErrExact)
				}
				if entries != nil {
					t.Fatalf("failed resume returned %d entries, want none", len(entries))
				}
				// Fail closed includes leaving the file alone: a resume that
				// cannot validate the file must not truncate it.
				if !bytes.Equal(resumedBytes, []byte(tc.body)) {
					t.Fatalf("failed resume changed the file: got %d bytes %q, want the original %d bytes",
						len(resumedBytes), resumedBytes, len(tc.body))
				}
				return
			}

			defer func() { _ = w.Close() }()

			if want := corpusResumedBody(tc.body); !bytes.Equal(resumedBytes, []byte(want)) {
				t.Fatalf("resumed file = %d bytes %q, want the body through its last newline: %d bytes %q",
					len(resumedBytes), resumedBytes, len(want), want)
			}

			got := make([]string, 0, len(entries))
			for _, e := range entries {
				got = append(got, corpusEntryName(e))
			}
			if len(got) != len(tc.wantEntries) {
				t.Fatalf("resumed entries = %v, want %v", got, tc.wantEntries)
			}
			for i := range got {
				if got[i] != tc.wantEntries[i] {
					t.Fatalf("resumed entry %d = %q, want %q (all: %v)", i, got[i], tc.wantEntries[i], got)
				}
			}
			if entries == nil && tc.wantEntries != nil {
				t.Fatal("resumed entries are nil; a header-only transcript must resume with an empty, non-nil slice")
			}

			// The recorded length is the file's length once any crash tail is
			// cut: the next append lands there and nowhere else.
			if int64(len(resumedBytes)) != w.RecordedLength() {
				t.Fatalf("RecordedLength = %d, want the resumed file's %d bytes", w.RecordedLength(), len(resumedBytes))
			}
			if got := w.Header().SessionID; got != "CORPUS" {
				t.Fatalf("resumed header session = %q, want %q", got, "CORPUS")
			}

			// The resumed writer's first append must take the pinned sequence,
			// so a restart never reuses a number the file already holds.
			if _, err := w.Record(corpusTurn(schema.TurnAssistant, "after resume"), RecordOptions{Door: DoorBuffered}); err != nil {
				t.Fatalf("append after resume: %v", err)
			}
			if got := tailNextSeq(w) - 1; got != tc.wantNextSeq {
				t.Fatalf("first post-resume append took seq %d, want %d", got, tc.wantNextSeq)
			}
			grown, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat after post-resume append: %v", err)
			}
			if grown.Size() <= int64(len(resumedBytes)) {
				t.Fatalf("post-resume append did not grow the file: %d then %d", len(resumedBytes), grown.Size())
			}
		})
	}
}

// corpusResumedBody is the body a successful resume leaves: every
// newline-terminated record and nothing of a torn tail. A body that already
// ends in a newline has no tail to cut.
func corpusResumedBody(body string) string {
	if strings.HasSuffix(body, "\n") {
		return body
	}
	cut := strings.LastIndexByte(body, '\n')
	return body[:cut+1]
}

func corpusEntryName(e Entry) string {
	return strconv.Itoa(e.Seq) + ":" + string(e.Turn.Kind)
}

// TestResumeReturnsEntriesBeforeTheCompactionAnchor pins why resume cannot
// start decoding at the last checkpoint, the shape issue #6418 proposes. The
// scan returns EVERY entry, and resume's callers fold the ones before the
// anchor into durable state that a suffix-only read would silently drop:
//
//   - skillstate.Reconcile replays typed compaction and delivery receipts
//     onto a snapshot that may predate the transcript writes
//     (agent/internal/skillstate/replay.go);
//   - supersededDelegateAttentionIDs folds attention rows, whose openers are
//     usually in the prefix — a resolution whose opener was skipped fails the
//     fold outright as "resolved before it was appended" (agent/session_attention.go);
//   - highestClientMutationTurnSequence floors the session's next reservation
//     above every sequence the file already names (agent/session_execution.go);
//   - TrackFailures learns tool names from every turn, so a name announced
//     before the anchor still resolves a nameless result after it
//     (agent/transcript/failures.go);
//   - restoreConversation and the restoredClientMutation maps adopt identity
//     from the whole file (agent/session_conversation_provenance.go,
//     agent/session_restore.go);
//   - SessionStartData.TranscriptEntries is the file's full entry count
//     (agent/session_recovery_test.go).
//
// Skipping that decode therefore changes resumed state; it is not a
// pure-performance change. Issue #643's validated-offset sidecar is what
// makes a suffix-only read correct, because it snapshots those facts at
// anchor time.
func TestResumeReturnsEntriesBeforeTheCompactionAnchor(t *testing.T) {
	t.Parallel()
	attention := corpusTurn(schema.TurnSteering, "attention-report")
	attention.AttentionID = "att-1"
	resolution := corpusTurn(schema.TurnAttentionResolution, "")
	resolution.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: "att-1", Disposition: "consumed"}
	mutation := corpusTurn(schema.TurnUserInput, "retry-safe")
	mutation.ClientMutationID = "cm-1"
	receipt := corpusTurn(schema.TurnAssistant, "skill")
	receipt.SkillState = &schema.SkillTurnState{
		Compaction: &schema.SkillCompactionReceipt{Revision: 7, SessionID: "CORPUS", Phase: "published"},
	}

	body := corpusHeader +
		corpusLine(t, 0, attention) +
		corpusLine(t, 1, mutation) +
		corpusLine(t, 2, receipt) +
		corpusLine(t, 3, corpusTurn(schema.TurnCheckpoint, "ck3")) +
		corpusLine(t, 4, resolution)
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}

	w, entries, err := OpenWriterForSession(path, "CORPUS")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	defer func() { _ = w.Close() }()

	if len(entries) != 5 {
		t.Fatalf("resumed %d entries, want all 5: the three before the anchor carry state resume's callers fold", len(entries))
	}
	if got := entries[0].Turn.AttentionID; got != "att-1" {
		t.Fatalf("entry 0 attention id = %q, want the pre-anchor steering row", got)
	}
	if got := entries[1].Turn.ClientMutationID; got != "cm-1" {
		t.Fatalf("entry 1 client mutation id = %q, want the pre-anchor input's identity", got)
	}
	if state := entries[2].Turn.SkillState; state == nil || state.Compaction == nil || state.Compaction.Revision != 7 {
		t.Fatalf("entry 2 skill state = %+v, want the pre-anchor compaction receipt", state)
	}
	if entries[3].Turn.Kind != schema.TurnCheckpoint {
		t.Fatalf("entry 3 kind = %q, want the anchor", entries[3].Turn.Kind)
	}
	if res := entries[4].Turn.AttentionResolution; res == nil || res.AttentionID != "att-1" {
		t.Fatalf("entry 4 resolution = %+v, want the resolution that closes the pre-anchor attention", res)
	}
}

// resumeDecodeOverlapTimeout bounds how long the concurrency test's first
// decode waits for a second one to enter. It is generous enough that a loaded
// host cannot trip it and short enough that a sequential scan fails the test
// quickly instead of hanging it.
const resumeDecodeOverlapTimeout = 30 * time.Second

// seamEntries counts every decode the seam has seen enter, across tests.
var seamEntries atomic.Int64

// waitForResumeDecoderGoroutines waits up to d for every pool goroutine to
// exit and returns how many remained. Workers and the collector exit promptly
// once finish runs; a skipped finish leaves them blocked forever, so any
// remaining after d is a leak rather than slowness.
func waitForResumeDecoderGoroutines(d time.Duration) int64 {
	deadline := time.Now().Add(d)
	for {
		if n := resumeDecoderGoroutines.Load(); n == 0 || time.Now().After(deadline) {
			return n
		}
		time.Sleep(time.Millisecond)
	}
}

// failingReadFS fails the read of path once fewer than remaining bytes are
// left, so a scan over a longer transcript submits entries and then hits a read
// error. It exists to put the scan on its read-error path after submits, which
// a header or open failure cannot do.
var errInjectedReadFailure = errors.New("injected read failure")

type failingReadFS struct {
	afero.Fs
	path      string
	remaining int
}

// OpenFile is the seam the resume path uses, so the wrapper has to be here
// rather than only on Open.
func (f *failingReadFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := f.Fs.OpenFile(name, flag, perm)
	if err != nil || name != f.path {
		return file, err
	}
	return &failingReadFile{File: file, remaining: f.remaining}, nil
}

func (f *failingReadFS) Open(name string) (afero.File, error) {
	return f.OpenFile(name, os.O_RDONLY, 0o644)
}

type failingReadFile struct {
	afero.File
	remaining int
}

func (f *failingReadFile) Read(p []byte) (int, error) {
	if f.remaining <= 0 {
		return 0, errInjectedReadFailure
	}
	if len(p) > f.remaining {
		p = p[:f.remaining]
	}
	n, err := f.File.Read(p)
	f.remaining -= n
	return n, err
}

// A resume scan decodes every recorded entry before a resumed daemon can
// announce itself. That decode is pure CPU over lines with no ordering
// dependency between them, so the scan runs it on a bounded pool of workers
// instead of one goroutine (resume_decode.go).
//
// These tests pin the two halves of that, neither of which is about elapsed
// time -- this repository's suites run on hosts under heavy load, where a
// duration measures the host and not the code:
//
//   - Work performed: the scan's decodes really overlap. The seam counts how
//     many are inside DecodeEntry at once on a transcript of independent
//     lines; a sequential scan can only ever report one.
//   - Ordering and outcome: the entries, the next sequence, the recorded
//     length, the failure sentinel and the crash-tail truncation a resumed
//     scan reports are the ones the file says, whichever worker finished
//     first. The corpus table in resume_corpus_test.go pins those outcomes on
//     every transcript shape; the ordering test below pins that they do not
//     depend on completion order.

// resumeScanBody builds a transcript of independent USER_INPUT entries.
func resumeScanBody(t *testing.T, entries int, prefix string) string {
	t.Helper()
	var body strings.Builder
	body.WriteString(corpusHeader)
	for i := range entries {
		turn := schema.NewTurn(schema.TurnUserInput, llm.User(prefix+strconv.Itoa(i)))
		body.WriteString(corpusLine(t, i, turn))
	}
	return body.String()
}

func writeResumeScanTranscript(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	return path
}

// TestResumeScanDecodesEntriesConcurrently pins that a resume scan's decodes
// overlap. A sequential scan reports a peak of one no matter how large the
// transcript, so the assertion fails on the code this test was written
// against.
//
// The overlap is forced, not hoped for: the seam holds the first decode that
// enters until a second one enters, and waiting on a channel yields the
// processor, so this holds even on a single P and under GOMAXPROCS=1. A
// sequential scan never lets the second decode enter, and the bounded wait
// then fails the test instead of hanging it.
func TestResumeScanDecodesEntriesConcurrently(t *testing.T) {
	// Not parallel: it installs the package-level resumeDecodeSeam.
	// The scan sizes its pool from GOMAXPROCS, so pin two here: the claim is
	// that the scan runs decodes in parallel at all, and a one-P host would
	// otherwise measure the pool's width rather than the scan's behavior.
	previousProcs := runtime.GOMAXPROCS(2)
	t.Cleanup(func() { runtime.GOMAXPROCS(previousProcs) })

	// Workers take batches by byte size. Fill several multi-entry batches
	// with user text rather than thousands of tiny turns.
	const payloadBytes = 4 << 10
	const entries = 4 * resumeDecodeBatchBytes / payloadBytes
	body := resumeScanBody(t, entries, strings.Repeat("u", payloadBytes))
	if len(body) < 4*resumeDecodeBatchBytes {
		t.Fatalf("transcript is %d bytes, too short to fill several batches", len(body))
	}
	path := writeResumeScanTranscript(t, body)

	var inFlight, peak atomic.Int32
	var decodes atomic.Int64
	// overlap receives while the first decode waits for a second one; it is
	// buffered so the second decode never blocks on a test that has moved on.
	overlap := make(chan struct{}, 1)
	var first sync.Once
	var second atomic.Bool
	resumeDecodeSeam = func(entering bool) {
		if entering {
			decodes.Add(1)
			n := inFlight.Add(1)
			for {
				old := peak.Load()
				if n <= old || peak.CompareAndSwap(old, n) {
					break
				}
			}
			if n > 1 && second.CompareAndSwap(false, true) {
				select {
				case overlap <- struct{}{}:
				default:
				}
			}
			// The first decode holds until a second one has entered, so the
			// peak cannot depend on whether this host happens to schedule a
			// second worker inside a sub-millisecond window.
			first.Do(func() {
				select {
				case <-overlap:
				case <-time.After(resumeDecodeOverlapTimeout):
					// A sequential scan can never reach here; the assertion
					// below reports it rather than this wait.
				}
			})
			return
		}
		inFlight.Add(-1)
	}
	t.Cleanup(func() { resumeDecodeSeam = nil })

	w, got, err := OpenWriterForSession(path, "CORPUS")
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	defer func() { _ = w.Close() }()

	if len(got) != entries {
		t.Fatalf("resumed %d entries, want %d", len(got), entries)
	}
	if decodes.Load() != entries {
		t.Fatalf("seam saw %d decodes, want one per entry (%d)", decodes.Load(), entries)
	}
	// The pool's own width is not the claim: the claim is that the scan does
	// not serialize decodes on one goroutine. Any overlap proves that, and
	// requiring more would pin this host's core count.
	if peak.Load() < 2 {
		t.Fatalf("peak concurrent decodes = %d, want at least 2: a resume scan of %d independent entries decoded them one at a time", peak.Load(), entries)
	}
	if n := inFlight.Load(); n != 0 {
		t.Fatalf("%d decodes still in flight after the resume returned", n)
	}
}

// TestResumeDecodeReportsTheFirstFileOrderError pins that the collector names
// the FIRST corrupt line in file order, not whichever worker's error arrived
// first. It feeds the collector the LATER line's result first, so a collector
// that reports arrival order fails here regardless of how the workers raced.
func TestResumeDecodeReportsTheFirstFileOrderError(t *testing.T) {
	t.Parallel()

	firstInFile := errors.New("first line in file order")
	laterInFile := errors.New("later line in file order")
	firstBatch := []Entry{{Kind: "entry", Seq: 0}, {Kind: "entry", Seq: 1}}
	laterBatch := []Entry{{Kind: "entry", Seq: 2}}

	decode := newResumeDecoder(2, nil)
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		// Reverse order: the batch at index 1 lands before index 0.
		decode.results <- resumeDecodeResult{index: 1, entries: laterBatch, err: laterInFile}
		decode.results <- resumeDecodeResult{index: 0, entries: firstBatch, err: firstInFile}
	}()
	<-sent

	decoded, err := decode.finish()
	entries := decoded.Retained()
	if !errors.Is(err, firstInFile) {
		t.Fatalf("decode error = %v, want the first line in file order (%v)", err, firstInFile)
	}
	if len(entries) != 3 || entries[0].Seq != 0 || entries[1].Seq != 1 || entries[2].Seq != 2 {
		t.Fatalf("entries = %+v, want the three entries in file order", entries)
	}
}

// TestResumeScanReportsTheFirstFileOrderFailure pins the same selection end to
// end: a failed resume over a file whose first corrupt line is not the first to
// be decoded still reports that line's error, and leaves the file alone.
func TestResumeScanReportsTheFirstFileOrderFailure(t *testing.T) {
	t.Parallel()

	// seq 1 is not JSON at all, which the boundary peek rejects immediately.
	// seq 3 is valid JSON with an unknown member, which the strict decode
	// refuses only after parsing it. The fast error is the first in the file,
	// so this case guards the outcome rather than the arrival order; the
	// collector test above pins the arrival order.
	body := corpusHeader +
		corpusLine(t, 0, schema.NewTurn(schema.TurnUserInput, llm.User("u0"))) +
		"{not json}\n" +
		corpusLine(t, 2, schema.NewTurn(schema.TurnUserInput, llm.User("u2"))) +
		`{"kind":"entry","seq":3,"nonesuch":true,"turn":{"format":1,"kind":"USER_INPUT","message":{"role":"user","content":[]}}}` + "\n"
	path := writeResumeScanTranscript(t, body)

	w, got, err := OpenWriterForSession(path, "CORPUS")
	if w != nil {
		_ = w.Close()
		t.Fatal("a failed resume returned a writer")
	}
	if got != nil {
		t.Fatalf("failed resume returned %d entries, want none", len(got))
	}
	if !errors.Is(err, ErrInvalidRecordBoundary) {
		t.Fatalf("resume error = %v, want the first corrupt line's ErrInvalidRecordBoundary", err)
	}
	// Fail closed includes leaving the file alone, which is what the scan's
	// "truncate only after every complete line validated" order protects.
	onDisk, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("read transcript after failed resume: %v", readErr)
	}
	if string(onDisk) != body {
		t.Fatalf("failed resume changed the file: %d bytes, want the original %d", len(onDisk), len(body))
	}
}

// TestResumeScanReportsAnEntryErrorBeforeALaterReadFailure pins that a corrupt
// entry keeps its error when a read fails further along the file. The corrupt
// line is earlier in file order, so it is the first file-order error, and the
// read failure that stopped the scan is second. Reporting the read error would
// hide the line the user has to fix.
func TestResumeScanReportsAnEntryErrorBeforeALaterReadFailure(t *testing.T) {
	t.Parallel()

	body := corpusHeader +
		corpusLine(t, 0, schema.NewTurn(schema.TurnUserInput, llm.User("u0"))) +
		"{not json}\n" +
		corpusLine(t, 2, schema.NewTurn(schema.TurnUserInput, llm.User("u2"))) +
		corpusLine(t, 3, schema.NewTurn(schema.TurnUserInput, llm.User("u3")))
	base := afero.NewMemMapFs()
	if err := base.MkdirAll(filepath.Dir(faultTranscriptPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := afero.WriteFile(base, faultTranscriptPath, []byte(body), 0o644); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	// Let the first read through -- it carries the whole file, including the
	// corrupt line -- and fail the second, so the corrupt entry is submitted
	// before the read error lands.
	fs := &failingReadFS{Fs: base, path: faultTranscriptPath, remaining: len(body)}

	w, got, err := OpenWriterForSessionWithFS(fs, faultTranscriptPath, "CORPUS")
	if w != nil {
		_ = w.Close()
		t.Fatal("a failed resume returned a writer")
	}
	if got != nil {
		t.Fatalf("failed resume returned %d entries, want none", len(got))
	}
	if !errors.Is(err, ErrInvalidRecordBoundary) {
		t.Fatalf("resume error = %v, want the earlier corrupt line's ErrInvalidRecordBoundary", err)
	}
	if errors.Is(err, errInjectedReadFailure) {
		t.Fatalf("resume error = %v, want the corrupt line's error rather than the later read failure", err)
	}
}

// TestResumeScanJoinsItsDecodeWorkers pins that no decode is still running
// once the scan returns, on the success path and after a mid-file read failure.
// A pool that abandoned its workers would leak one per failed resume, and a
// resumed daemon's failure path is exactly where that repeats.
//
// The failure case fails the READ, after entry lines have been submitted, and
// opens the file through the fault filesystem so the failing operation is the
// scan's own read rather than the open or the stat before it. A case that was
// refused earlier -- at the header, say -- would leave nothing submitted and so
// could not tell a joined pool from an abandoned one.
func TestResumeScanJoinsItsDecodeWorkers(t *testing.T) {
	// Not parallel: it installs the package-level resumeDecodeSeam.
	var inFlight atomic.Int32
	resumeDecodeSeam = func(entering bool) {
		if entering {
			seamEntries.Add(1)
			inFlight.Add(1)
			return
		}
		inFlight.Add(-1)
	}
	t.Cleanup(func() { resumeDecodeSeam = nil })

	t.Run("clean transcript", func(t *testing.T) {
		path := writeResumeScanTranscript(t, resumeScanBody(t, 64, "u"))
		w, got, err := OpenWriterForSession(path, "CORPUS")
		if err != nil {
			t.Fatalf("resume: %v", err)
		}
		defer func() { _ = w.Close() }()
		if len(got) != 64 {
			t.Fatalf("resumed %d entries, want 64", len(got))
		}
		if n := inFlight.Load(); n != 0 {
			t.Fatalf("%d decodes still in flight after the resume returned", n)
		}
	})

	t.Run("read fails after entries were submitted", func(t *testing.T) {
		// 512 entries is far more than one 64 KiB read of the buffer, so
		// failing the read after 32 KiB lets a few hundred entries be
		// submitted first and still leaves the scan unfinished.
		body := resumeScanBody(t, 512, "u")
		base := afero.NewMemMapFs()
		if err := base.MkdirAll(filepath.Dir(faultTranscriptPath), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := afero.WriteFile(base, faultTranscriptPath, []byte(body), 0o644); err != nil {
			t.Fatalf("write transcript: %v", err)
		}

		fs := &failingReadFS{Fs: base, path: faultTranscriptPath, remaining: 32 * 1024}
		before := inFlight.Load()
		if before != 0 {
			t.Fatalf("%d decodes in flight before the failed resume", before)
		}
		enteredBefore := seamEntries.Load()
		w, got, err := OpenWriterForSessionWithFS(fs, faultTranscriptPath, "CORPUS")
		if w != nil {
			_ = w.Close()
			t.Fatal("a failed resume returned a writer")
		}
		if got != nil {
			t.Fatalf("failed resume returned %d entries, want none", len(got))
		}
		if err == nil {
			t.Fatal("resume succeeded through a read fault")
		}
		if !errors.Is(err, errInjectedReadFailure) {
			t.Fatalf("resume error = %v, want the scan's read error", err)
		}
		// The point of this case: entry lines really were submitted before the
		// read failed, so a pool left running would be caught below.
		if entered := seamEntries.Load() - enteredBefore; entered == 0 {
			t.Fatal("no decode was submitted before the read failed: this case cannot see an abandoned pool")
		}
		if n := inFlight.Load(); n != 0 {
			t.Fatalf("%d decodes still in flight after a failed resume returned", n)
		}
		// The scan's own read-error path is the one under test, so the pool must
		// be gone once it returns. A pool whose finish was skipped leaves its
		// workers blocked on the jobs channel and its collector on results,
		// forever; those goroutines are what this looks for.
		if leaked := waitForResumeDecoderGoroutines(time.Second); leaked > 0 {
			t.Fatalf("%d resume decode goroutines outlived a failed resume", leaked)
		}
	})

	t.Run("header names another session", func(t *testing.T) {
		path := writeResumeScanTranscript(t, resumeScanBody(t, 64, "u"))
		w, got, err := OpenWriterForSession(path, "ANOTHER-SESSION")
		if w != nil {
			_ = w.Close()
			t.Fatal("a failed resume returned a writer")
		}
		if got != nil {
			t.Fatalf("failed resume returned %d entries, want none", len(got))
		}
		if _, ok := errors.AsType[*SessionIDMismatchError](err); !ok {
			t.Fatalf("resume error = %v, want SessionIDMismatchError", err)
		}
		if n := inFlight.Load(); n != 0 {
			t.Fatalf("%d decodes still in flight after a refused resume returned", n)
		}
	})
}

// TestResumeDecodeWorkerCountIsBounded pins the pool's cap against a host
// whose core count would otherwise make the pool unbounded.
func TestResumeDecodeWorkerCountIsBounded(t *testing.T) {
	t.Parallel()
	cases := []struct{ gomaxprocs, want int }{
		{-1, 1},
		{0, 1},
		{1, 1},
		{4, 4},
		{resumeDecodeMaxWorkers - 1, resumeDecodeMaxWorkers - 1},
		{resumeDecodeMaxWorkers, resumeDecodeMaxWorkers},
		{resumeDecodeMaxWorkers * 4, resumeDecodeMaxWorkers},
	}
	for _, tc := range cases {
		if got := resumeDecodeWorkerCount(tc.gomaxprocs); got != tc.want {
			t.Errorf("resumeDecodeWorkerCount(%d) = %d, want %d", tc.gomaxprocs, got, tc.want)
		}
	}
}

// TestResumeDecodeBudgetAdmitsOneOversizedLine pins the escape hatch that
// keeps a single maximum-size record from deadlocking the scan: a line larger
// than the whole in-flight budget proceeds once the budget is otherwise empty.
// A budget that simply refused it would block here forever.
func TestResumeDecodeBudgetAdmitsOneOversizedLine(t *testing.T) {
	t.Parallel()
	budget := newResumeDecodeBudget()
	oversized := int64(resumeDecodeInFlightBytes) * 2
	budget.acquire(oversized)
	if used := budget.used; used != oversized {
		t.Fatalf("budget used = %d, want the oversized line's %d", used, oversized)
	}
	budget.release(oversized)
	if used := budget.used; used != 0 {
		t.Fatalf("budget used = %d after release, want 0", used)
	}
}

// smallResumeDecodeBudget returns a budget with a small limit, so the blocking
// path is reachable without queueing 64 MiB of entry lines. Production sets the
// limit from resumeDecodeInFlightBytes; this only overrides the value.
func smallResumeDecodeBudget(limit int64) *resumeDecodeBudget {
	b := newResumeDecodeBudget()
	b.limit = limit
	return b
}

// TestResumeDecodeBudgetBlocksWhileTheLimitIsHeld pins that an acquire which
// would exceed the limit waits while bytes are held. It is the half of the
// budget that keeps the pool's memory bounded: without it the limit silently
// stops applying and a resume holds one maximum-size record per worker.
//
// synctest makes "still blocked" exact rather than a guess: the bubble does not
// advance while any goroutine can still run, so reaching the assertion proves
// the acquire is parked on the condition variable.
func TestResumeDecodeBudgetBlocksWhileTheLimitIsHeld(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		budget := smallResumeDecodeBudget(100)
		budget.acquire(80)

		var wg sync.WaitGroup
		acquired := false
		wg.Go(func() {
			budget.acquire(30) // 80+30 > 100, so this cannot proceed yet
			acquired = true
		})

		// Blocks until every goroutine in the bubble is blocked, which is only
		// true if the acquire above is parked rather than done.
		synctest.Wait()
		if acquired {
			t.Fatal("acquire proceeded while the held bytes plus its own exceeded the limit")
		}

		// Releasing must wake it: this is the Broadcast's job, and without it
		// the goroutine stays parked and the Wait below reports the hang.
		budget.release(80)
		wg.Wait()
		if !acquired {
			t.Fatal("acquire never proceeded after the held bytes were released")
		}
		if used := budget.used; used != 30 {
			t.Fatalf("budget used = %d, want the released line's replacement to be 30", used)
		}
	})
}

// TestResumeDecodeBudgetProceedsUnderTheLimit pins the other half: an acquire
// that fits inside the limit proceeds immediately, so the budget bounds held
// bytes rather than serialising every acquire.
func TestResumeDecodeBudgetProceedsUnderTheLimit(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		budget := smallResumeDecodeBudget(100)
		budget.acquire(60)

		var wg sync.WaitGroup
		acquired := false
		wg.Go(func() {
			budget.acquire(40) // 60+40 == 100, exactly the limit
			acquired = true
		})

		synctest.Wait()
		if !acquired {
			t.Fatal("acquire blocked although the held bytes plus its own fit the limit exactly")
		}
		wg.Wait()
		if used := budget.used; used != 100 {
			t.Fatalf("budget used = %d, want 100", used)
		}
	})
}

// A line as large as a batch is charged to the budget before the scan reads
// another, so the gathered batch never adds a maximum-size record to what the
// budget bounds.
func TestResumeDecodeHandsAnOversizedLineStraightOver(t *testing.T) {
	d := newResumeDecoder(1, nil)
	d.submit(bytes.Repeat([]byte("x"), resumeDecodeBatchBytes+1))
	held := len(d.batch.lines)
	if _, err := d.finish(); err == nil {
		t.Error("a line that is no entry decoded")
	}
	if held != 0 {
		t.Errorf("%d oversized lines wait uncharged in the batch, want none", held)
	}
}

// resumeDecodeFixtureEntries is how many entries the fixture transcript holds.
// Large enough that a second parse per entry shows up in the counted bytes,
// small enough that building and resuming it stays well inside a test's budget.
const resumeDecodeFixtureEntries = 400

// TestResumeDecodesEachEntryOnce pins the resume scan's decode work: one strict
// parse per entry record, not two.
//
// The measure is the bytes the scan hands a decoder, counted by the decoder
// itself rather than inferred from elapsed time or from an allocation count.
// Resume is the whole-file read that gates a session's restart, and on a real
// transcript DecodeEntry's two parses — the boundary read, then the whole
// entry — were 4.02 s of a 4.25 s scan in the measurement on issue #6418, so a
// second parse is the cost this scan exists to avoid. A wall-clock assertion
// cannot hold that: this host runs at load 38 on 16 cores, where the same scan
// varies by a factor of several.
//
// The scan before this change parsed every entry twice (a boundary read, then
// DecodeEntry's whole-record decode), so it counted just under twice these
// bytes. The assertion is one parse's worth plus the records' framing.
//
// The counter belongs to the process, so this test must not run in parallel:
// the decodes of a test beside it would count as this scan's.
func TestResumeDecodesEachEntryOnce(t *testing.T) {
	path, entryBytes, headerBytes := writeResumeDecodeFixture(t)

	before := resumeDecodedEntryBytes.Load()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open fixture: %v", err)
	}
	header, entries, _, _, _, stats, err := scanForResumeCounting(f, 0, "RESUME_DECODE", false, nil)
	_ = f.Close()
	if err != nil {
		t.Fatalf("scan fixture: %v", err)
	}
	decoded := resumeDecodedEntryBytes.Load() - before

	if entries.Len() != resumeDecodeFixtureEntries {
		t.Fatalf("resumed %d entries, want %d", entries.Len(), resumeDecodeFixtureEntries)
	}
	if stats.EntriesDecoded != resumeDecodeFixtureEntries {
		t.Fatalf("decode stats report %d entries decoded, want %d", stats.EntriesDecoded, resumeDecodeFixtureEntries)
	}
	if stats.EntryBytesDecoded != entryBytes {
		t.Fatalf("decode stats report %d entry bytes, want the fixture's %d", stats.EntryBytesDecoded, entryBytes)
	}
	if header.SessionID != "RESUME_DECODE" {
		t.Fatalf("resumed header session = %q, want RESUME_DECODE", header.SessionID)
	}

	// One parse of every entry record, plus the header's own decode. Anything
	// near twice the entry bytes means the record was parsed twice.
	once := entryBytes + headerBytes
	ceiling := once + once/4
	if decoded > ceiling {
		t.Fatalf("resume handed decoders %d bytes for %d entries (%d payload bytes, one parse = %d), want at most %d: "+
			"the scan must parse each record once, and the second parse is what issue #6418 measured at 4 s per resume",
			decoded, entries.Len(), entryBytes, once, ceiling)
	}
	t.Logf("decoded %d bytes for %d entries: %d payload bytes + %d header, one parse = %d, ceiling %d, ratio %.2fx",
		decoded, entries.Len(), entryBytes, headerBytes, once, ceiling, float64(decoded)/float64(once))
}

// writeResumeDecodeFixture writes a transcript shaped like a real resume: a
// header, then entries carrying the fields a prefix fold reads. It returns the
// path, the exact payload bytes of the entry records, and the header line's
// bytes.
func writeResumeDecodeFixture(t *testing.T) (path string, entryBytes, headerBytes int64) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "resume-decode.transcript.jsonl")
	w, err := NewWriter(path, Header{SessionID: "RESUME_DECODE", ProfileID: "p", Model: "m"})
	if err != nil {
		t.Fatalf("create fixture: %v", err)
	}
	payloads := make([]int, 0, resumeDecodeFixtureEntries)
	for i := range resumeDecodeFixtureEntries {
		turn := schema.NewTurn(schema.TurnUserInput, llm.User("entry body for the resume decode fixture"))
		turn.TurnID = "t_" + strconv.Itoa(i)
		turn.ClientMutationID = "cm-" + strconv.Itoa(i)
		before, err := os.Stat(path)
		if err != nil {
			_ = w.Close()
			t.Fatalf("stat fixture: %v", err)
		}
		if _, err := w.Record(turn, RecordOptions{Door: DoorBuffered}); err != nil {
			_ = w.Close()
			t.Fatalf("append entry %d: %v", i, err)
		}
		after, err := os.Stat(path)
		if err != nil {
			_ = w.Close()
			t.Fatalf("stat fixture after append: %v", err)
		}
		// The line is the delta: one record plus its newline framing.
		payloads = append(payloads, int(after.Size()-before.Size()-1))
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close fixture: %v", err)
	}

	encoded, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	for i, b := range encoded {
		if b == '\n' {
			headerBytes = int64(i)
			break
		}
	}
	if headerBytes == 0 {
		t.Fatal("fixture has no header line")
	}
	for _, p := range payloads {
		if p <= 0 {
			t.Fatalf("fixture entry payload = %d, want positive", p)
		}
		entryBytes += int64(p)
	}
	return path, entryBytes, headerBytes
}

// TestResumeScan_ReportsEntryRanges: a resumed entry names the exact line its
// turn was written to, so a retained history can re-read that entry without
// decoding the surrounding transcript.
func TestResumeScan_ReportsEntryRanges(t *testing.T) {
	t.Parallel()
	path := t.TempDir() + "/ranges.jsonl"
	writer, err := NewWriter(path, Header{SessionID: "ranges", CreatedAt: time.Unix(0, 0).UTC()})
	if err != nil {
		t.Fatal(err)
	}
	first := schema.NewTurn(schema.TurnUserInput, llm.User("first-entry"))
	second := schema.NewTurn(schema.TurnAssistant, llm.Assistant("second-entry"))
	for _, turn := range []schema.Turn{first, second} {
		if _, err := writer.Record(turn, RecordOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}

	resumed, restored, stored, err := OpenWriterForRestore(path, "ranges", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resumed.Close()
	entries := restored.Retained()
	if len(entries) != 2 || len(stored) != 2 {
		t.Fatalf("resumed %d entries and %d ranges, want 2 each", len(entries), len(stored))
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	plain, plainEntries, err := OpenWriterForSession(path, "ranges")
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	for i := range entries {
		if entries[i].Turn.Stored != nil || plainEntries[i].Turn.Stored != nil {
			t.Fatalf("entry %d carries provenance in the shared resume API", i)
		}
		r := stored[i]
		if r.Offset < 0 || r.Length <= 0 || r.Offset+r.Length > int64(len(raw)) {
			t.Fatalf("entry %d range = [%d,%d), want a line inside %d bytes", i, r.Offset, r.Offset+r.Length, len(raw))
		}
		decoded, err := DecodeEntry(bytes.TrimSpace(raw[r.Offset : r.Offset+r.Length]))
		if err != nil {
			t.Fatalf("decode entry %d from its range: %v", i, err)
		}
		if !reflect.DeepEqual(decoded.Turn.Message, entries[i].Turn.Message) {
			t.Fatalf("entry %d range decodes message %+v, want %+v", i, decoded.Turn.Message, entries[i].Turn.Message)
		}
	}
	if stored[0].Offset == stored[1].Offset {
		t.Fatal("both entries name the same line")
	}
}

func TestRestoreScanSupersedesOnlyEntriesBeforeTheLastCompaction(t *testing.T) {
	t.Parallel()
	user, checkpoint, summary := schema.TurnUserInput, schema.TurnCheckpoint, schema.TurnSummary
	for name, tc := range map[string]struct {
		kinds []schema.TurnKind
		want  []int
	}{
		"never compacted":        {[]schema.TurnKind{user, user}, nil},
		"compacted twice":        {[]schema.TurnKind{user, checkpoint, user, user, summary, user}, []int{0, 1, 2, 3}},
		"ends at a compaction":   {[]schema.TurnKind{user, checkpoint}, []int{0}},
		"starts at a compaction": {[]schema.TurnKind{checkpoint, user}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "restore.jsonl")
			writer, err := NewWriter(path, Header{SessionID: "restore", CreatedAt: time.Unix(0, 0).UTC()})
			if err != nil {
				t.Fatal(err)
			}
			for _, kind := range tc.kinds {
				if _, err := writer.Record(schema.NewTurn(kind, llm.User("text")), RecordOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			if err := writer.Close(); err != nil {
				t.Fatal(err)
			}

			var superseded []int
			resumed, entries, _, err := OpenWriterForRestore(path, "restore", func(entry *Entry) {
				superseded = append(superseded, entry.Seq)
				entry.Turn.Message.Content = nil
			})
			if err != nil {
				t.Fatal(err)
			}
			defer resumed.Close()
			if !slices.Equal(superseded, tc.want) {
				t.Errorf("superseded entries %v, want %v", superseded, tc.want)
			}
			for i, entry := range entries.All() {
				if dropped := entry.Turn.Message.Content == nil; dropped != slices.Contains(tc.want, i) {
					t.Errorf("entry %d payload dropped = %v", i, dropped)
				}
			}
		})
	}
}
