package transcript

import (
	"bytes"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/llm"
)

// faultTestHeader returns a minimal valid header. newWriterFS overwrites Kind and
// FormatVersion, so those are left unset here.
func faultTestHeader() Header {
	return Header{
		SessionID: "fault-cov",
		CreatedAt: time.Unix(0, 0).UTC(),
		ProfileID: "openai",
		Model:     "gpt-5.5",
	}
}

// faultPlan builds a 128-byte fault plan that trips a fault on exactly the k-th
// filesystem operation (index k) and lets every other op succeed. Plan byte 0x01
// (1 % 4 != 0) means "no fault"; 0x00 (0 % 4 == 0) means "fault", drawing
// injectable[0] == fault.ErrInjected.
func faultPlan(k int) []byte {
	plan := bytes.Repeat([]byte{0x01}, 128)
	plan[k] = 0x00
	return plan
}

const faultTranscriptPath = "/session/transcript.jsonl"

// created is how many operations newWriterFS spends on a transcript whose
// directory is new, below one that is there. An append's operations count on
// from it.
const created = 10

// --- 1. newWriterFS error arms -------------------------------------------------

// The op-index ordering for newWriterFS was established empirically:
//
//	0-1 = Stat   2 = MkdirAll   3-4 = Open and Sync of the parent directory
//	5 = Create   6 = header Write   7 = header Sync
//	8-9 = Open and Sync of the transcript's directory
func TestNewWriterFS_ErrorArms(t *testing.T) {
	cases := []struct {
		name       string
		faultOp    int
		wantPrefix string
	}{
		{"DirLookup", 0, "create transcript dir"},
		{"MkdirAll", 2, "create transcript dir"},
		{"DirNameSync", 4, "create transcript dir"},
		{"Create", 5, "create transcript file"},
		{"HeaderWrite", 6, "write transcript header"},
		{"HeaderSync", 7, "sync transcript header"},
		{"FileNameSync", 9, "sync transcript name"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			disk := afero.NewMemMapFs()
			fs := fault.FS(disk, fault.FromBytes(faultPlan(tc.faultOp)))
			w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
			if err == nil {
				t.Fatalf("expected error faulting op %d", tc.faultOp)
			}
			if w != nil {
				t.Fatalf("writer leaked on error path: %+v", w)
			}
			if !strings.HasPrefix(err.Error(), tc.wantPrefix) {
				t.Fatalf("error = %q, want prefix %q", err.Error(), tc.wantPrefix)
			}
			if !errors.Is(err, fault.ErrInjected) {
				t.Fatalf("error = %v, want wrapped fault.ErrInjected", err)
			}
			if left, err := afero.Exists(disk, faultTranscriptPath); err != nil || left {
				t.Fatalf("a file without its header is left behind (%v, %v)", left, err)
			}
		})
	}
}

// --- 2. Append / append() paths ------------------------------------------------

func TestAppend_HappyReadBack(t *testing.T) {
	base := afero.NewMemMapFs()
	w, err := newWriterFS(base, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}

	turns := []string{"one", "two", "three"}
	for _, msg := range turns {
		if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant(msg)), RecordOptions{Door: DoorBuffered}); err != nil {
			t.Fatalf("Record %q: %v", msg, err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, err := afero.ReadFile(base, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte{'\n'})
	// header + 3 entries
	if len(lines) != 4 {
		t.Fatalf("lines = %d, want 4 (header + 3 entries)", len(lines))
	}
	for i, raw := range lines[1:] {
		var entry Entry
		if err := json.Unmarshal(raw, &entry); err != nil {
			t.Fatalf("unmarshal entry %d: %v", i, err)
		}
		if entry.Kind != "entry" {
			t.Fatalf("entry %d kind = %q, want entry", i, entry.Kind)
		}
		if entry.Seq != i {
			t.Fatalf("entry %d seq = %d, want %d (monotonic)", i, entry.Seq, i)
		}
	}
}

func TestAppendDurable_Success(t *testing.T) {
	base := afero.NewMemMapFs()
	w, err := newWriterFS(base, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	// A long interval proves DoorDurable syncs unconditionally: dirty must be
	// false afterward even though the interval has not elapsed.
	w.SyncInterval = time.Hour

	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("durable")), RecordOptions{Door: DoorDurable}); err != nil {
		t.Fatalf("Record(DoorDurable): %v", err)
	}
	w.mu.Lock()
	dirty := w.dirty
	w.mu.Unlock()
	seq := tailNextSeq(w)
	if dirty {
		t.Fatal("dirty = true after durable append, want false")
	}
	if seq != 1 {
		t.Fatalf("seq = %d after one durable append, want 1", seq)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, err := afero.ReadFile(base, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if lines := bytes.Count(data, []byte{'\n'}); lines != 2 {
		t.Fatalf("newline count = %d, want 2 (header + durable entry)", lines)
	}
}

// AppendDurable op indices, from created on:
//
//	0 = Seek(end)   1 = entry Write   2 = entry Sync
//
// A faulted Write drives appendFailureLocked -> rollbackAppendLocked, whose
// truncate/seek/sync all land on non-faulting ops so the returned error is just
// the wrapped write failure with no "rollback failed" suffix.
func TestAppendDurable_WriteFailsRollback(t *testing.T) {
	fs := fault.FS(afero.NewMemMapFs(), fault.FromBytes(faultPlan(created+1)))
	w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	_, err = w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("x")), RecordOptions{Door: DoorDurable})
	if err == nil {
		t.Fatal("expected error from faulted entry write")
	}
	if !strings.HasPrefix(err.Error(), "write transcript entry") {
		t.Fatalf("error = %q, want prefix %q", err.Error(), "write transcript entry")
	}
	if strings.Contains(err.Error(), "rollback failed") {
		t.Fatalf("rollback should have succeeded, got %q", err.Error())
	}
	if !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("error = %v, want wrapped fault.ErrInjected", err)
	}
	// A rolled-back append consumes its seq but records no ordinal.
	if seq := tailNextSeq(w); seq != 1 {
		t.Fatalf("seq = %d after failed durable append, want 1", seq)
	}
	if w.tail.nextOrdinal != 0 {
		t.Fatalf("ordinal = %d after failed durable append, want 0", w.tail.nextOrdinal)
	}
}

// A faulted entry Sync (index 2) after a good write also runs rollback, which
// succeeds, so the returned error is the wrapped sync failure.
func TestAppendDurable_SyncFailsRollback(t *testing.T) {
	fs := fault.FS(afero.NewMemMapFs(), fault.FromBytes(faultPlan(created+2)))
	w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	_, err = w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("x")), RecordOptions{Door: DoorDurable})
	if err == nil {
		t.Fatal("expected error from faulted entry sync")
	}
	if !strings.HasPrefix(err.Error(), "sync transcript entry") {
		t.Fatalf("error = %q, want prefix %q", err.Error(), "sync transcript entry")
	}
	if strings.Contains(err.Error(), "rollback failed") {
		t.Fatalf("rollback should have succeeded, got %q", err.Error())
	}
	if !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("error = %v, want wrapped fault.ErrInjected", err)
	}
}

// A faulted Seek(end) at the start of a durable append (index 0) fails before
// any write, surfacing "seek transcript append start".
func TestAppendDurable_SeekStartFails(t *testing.T) {
	fs := fault.FS(afero.NewMemMapFs(), fault.FromBytes(faultPlan(created)))
	w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	_, err = w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("x")), RecordOptions{Door: DoorDurable})
	if err == nil {
		t.Fatal("expected error from faulted seek-to-end")
	}
	if !strings.HasPrefix(err.Error(), "seek transcript append start") {
		t.Fatalf("error = %q, want prefix %q", err.Error(), "seek transcript append start")
	}
	if !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("error = %v, want wrapped fault.ErrInjected", err)
	}
}

// A plain (non-durable) Append with a zero SyncInterval fsyncs every write; a
// faulted Sync (index 1) leaves the whole line in the file — a record — so the
// append returns nil and the sync failure surfaces as a warning, with no
// rollback (rollback only runs on the durable path) and no poison (the position
// is still the file's end, so the writer stays usable).
func TestAppend_SyncFailsNoRollback(t *testing.T) {
	fs := fault.FS(afero.NewMemMapFs(), fault.FromBytes(faultPlan(created+1)))
	w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	// SyncInterval defaults to 0 => sync every write. Write is index 0, Sync index 1.
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("x")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record error = %v, want nil: the whole line is a record", err)
	}
	warnings := w.DrainWarnings()
	if len(warnings) != 1 {
		t.Fatalf("warnings = %d, want the one faulted buffered sync", len(warnings))
	}
	if msg := warnings[0].Error(); !strings.HasPrefix(msg, "sync transcript entry") {
		t.Fatalf("warning = %q, want prefix %q", msg, "sync transcript entry")
	} else if strings.Contains(msg, "rollback") {
		t.Fatalf("plain append must not roll back, got %q", msg)
	}
	if w.Poisoned() {
		t.Fatal("a buffered sync failure poisoned the writer; its whole line is a record and it stays usable")
	}
}

// When the durable-write fault is compounded by a rollback-truncate fault,
// appendFailureLocked reports both: the original write failure plus a
// "rollback failed" suffix. Indices: Write 1 (fault), rollback Truncate 2 (fault).
func TestAppendDurable_WriteFailsRollbackAlsoFails(t *testing.T) {
	plan := bytes.Repeat([]byte{0x01}, 128)
	plan[created+1] = 0x00 // entry Write
	plan[created+2] = 0x00 // rollback Truncate
	fs := fault.FS(afero.NewMemMapFs(), fault.FromBytes(plan))
	w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	_, err = w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("x")), RecordOptions{Door: DoorDurable})
	if err == nil {
		t.Fatal("expected error from faulted write + faulted rollback")
	}
	if !strings.HasPrefix(err.Error(), "write transcript entry") {
		t.Fatalf("error = %q, want prefix %q", err.Error(), "write transcript entry")
	}
	if !strings.Contains(err.Error(), "rollback failed") {
		t.Fatalf("error = %q, want a rollback-failed suffix", err.Error())
	}
	if !errors.Is(err, ErrRollbackFailed) {
		t.Fatalf("error = %v, want an indeterminate-append outcome callers can reconcile on", err)
	}
}

// The same double failure with a write that transferred NOTHING is a different
// shape: no bytes past startOffset, the position unmoved, the file's end still
// known. There is nothing for a later append to run onto, so the writer stays
// usable — the same rule the buffered door follows, and the shape every
// pre-existing write-failure fixture produces.
func TestAppendDurable_WriteTransferredNothingLeavesWriterUsable(t *testing.T) {
	plan := bytes.Repeat([]byte{0x01}, 128)
	plan[created+1] = 0x00 // entry Write, which fault.FS fails having transferred nothing
	plan[created+2] = 0x00 // rollback Truncate
	base := afero.NewMemMapFs()
	w, err := newWriterFS(fault.FS(base, fault.FromBytes(plan)), faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("never left the caller")), RecordOptions{Door: DoorDurable}); !errors.Is(err, ErrRollbackFailed) {
		t.Fatalf("append error = %v, want the rollback failure over a write that transferred nothing", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("lands")), RecordOptions{Door: DoorDurable}); err != nil {
		t.Fatalf("append after a write that transferred nothing: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	entries := faultTestEntries(t, base)
	if len(entries) != 1 {
		t.Fatalf("entries a reader sees = %d, want only the append that landed", len(entries))
	}
	if got := entries[0].Turn.Message.Text(); got != "lands" {
		t.Fatalf("entry text = %q, want the append that landed", got)
	}
	if entries[0].Seq != 1 {
		t.Fatalf("entry seq = %d, want 1: the failed append consumed 0", entries[0].Seq)
	}
}

// When the durable Sync faults (index 2), rollback runs; a compounding fault on a
// rollback op surfaces the "sync transcript entry: ...; rollback failed: ..."
// shape and exercises each failure branch of rollbackAppendLocked.
// Rollback ops after the faulted Sync: Truncate 3, Seek 4, Sync 5.
func TestAppendDurable_SyncFailsRollbackAlsoFails(t *testing.T) {
	cases := []struct {
		name         string
		faultOps     []int
		wantRollback string
		// retained is true when the truncate itself failed, so the whole line
		// stays in the file: a record. The append returns nil and surfaces the
		// failure as a warning; the whole line is unsynced dirty debt the next
		// fsync settles, NOT a poison — the writer stays usable. When the
		// truncate succeeded and only a later rollback step failed, the entry is
		// gone and the append reports the error.
		retained bool
	}{
		{"truncateFails", []int{3}, "truncate to", true},
		{"seekFails", []int{4}, "seek eof", false},
		{"truncateAndSeekFail", []int{3, 4}, "seek eof", true},
		{"rollbackSyncFails", []int{5}, "sync rollback truncate", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := bytes.Repeat([]byte{0x01}, 128)
			plan[created+2] = 0x00 // entry Sync
			for _, op := range tc.faultOps {
				plan[created+op] = 0x00
			}
			fs := fault.FS(afero.NewMemMapFs(), fault.FromBytes(plan))
			w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
			if err != nil {
				t.Fatalf("newWriterFS: %v", err)
			}
			_, err = w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("x")), RecordOptions{Door: DoorDurable})
			if tc.retained {
				if err != nil {
					t.Fatalf("Record(DoorDurable) error = %v, want nil: the truncate failed, so the whole line is a record", err)
				}
				warnings := w.DrainWarnings()
				if len(warnings) != 1 {
					t.Fatalf("warnings = %d, want the one retained entry", len(warnings))
				}
				if msg := warnings[0].Error(); !strings.Contains(msg, "rollback failed") || !strings.Contains(msg, tc.wantRollback) {
					t.Fatalf("warning = %q, want a rollback-failed %q detail", msg, tc.wantRollback)
				}
				if !errors.Is(warnings[0], ErrRollbackFailed) {
					t.Fatalf("warning = %v, want it to wrap ErrRollbackFailed", warnings[0])
				}
				if w.Poisoned() {
					t.Fatal("a retained whole line poisoned the writer; retained is debt the next fsync settles, not poison")
				}
				return
			}
			if err == nil {
				t.Fatal("expected error from faulted sync + faulted rollback")
			}
			if !strings.HasPrefix(err.Error(), "sync transcript entry") {
				t.Fatalf("error = %q, want prefix %q", err.Error(), "sync transcript entry")
			}
			if !strings.Contains(err.Error(), "rollback failed") {
				t.Fatalf("error = %q, want a rollback-failed suffix", err.Error())
			}
			if !strings.Contains(err.Error(), tc.wantRollback) {
				t.Fatalf("error = %q, want rollback detail %q", err.Error(), tc.wantRollback)
			}
			if !errors.Is(err, ErrRollbackFailed) {
				t.Fatalf("error = %v, want an indeterminate-append outcome callers can reconcile on", err)
			}
		})
	}
}

// A durable append whose sync fails and whose rollback cannot truncate the
// entry back out leaves that entry in the file. The writer's own bookkeeping
// has to agree with what a later reader of the file sees: the seq the entry
// took is spent, so the next append must not reuse it, and the failure the
// entry settles is one that reader counts. Indices: entry Sync 2 (fault),
// rollback Truncate 3 (fault).
func TestAppendDurable_RetainedEntryAdvancesSequenceAndFailureCount(t *testing.T) {
	plan := bytes.Repeat([]byte{0x01}, 128)
	plan[created+2] = 0x00 // entry Sync
	plan[created+3] = 0x00 // rollback Truncate
	base := afero.NewMemMapFs()
	w, err := newWriterFS(fault.FS(base, fault.FromBytes(plan)), faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	w.TrackFailures(nil, 0)

	retained := toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", Name: "read_file", IsError: true})
	// The entry is a record, so the durable append returns nil; it is not yet
	// durable (retained debt), which the writer tracks as dirty and the sync
	// failure surfaces as a warning. The writer stays usable.
	if _, err := w.Record(retained, RecordOptions{Door: DoorDurable}); err != nil {
		t.Fatalf("append error = %v, want nil: the whole line is a record", err)
	}
	if w.Poisoned() {
		t.Fatal("a retained whole line poisoned the writer; retained is debt, not poison")
	}
	if len(w.DrainWarnings()) != 1 {
		t.Fatal("the retained entry surfaced no warning")
	}
	// The next durable append settles the debt with its own fsync; no barrier
	// is needed to keep writing.
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("after")), RecordOptions{Door: DoorDurable}); err != nil {
		t.Fatalf("append after retained entry: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	entries := faultTestEntries(t, base)
	if len(entries) != 2 {
		t.Fatalf("entries a reader sees = %d, want the retained entry and the one after it", len(entries))
	}
	if entries[1].Seq <= entries[0].Seq {
		t.Fatalf("seq %d follows retained seq %d, want a strictly greater sequence", entries[1].Seq, entries[0].Seq)
	}

	reader := NewFailureCounter(0)
	for _, entry := range entries {
		reader.Observe(entry.Turn)
	}
	count, ok := w.FailedToolCalls()
	if !ok || count != reader.Count() {
		t.Fatalf("writer failure count = %d (counted=%v), want the %d a reader of the transcript counts", count, ok, reader.Count())
	}
}

// faultTestEntries decodes every entry line the transcript holds.
func faultTestEntries(t *testing.T, fs afero.Fs) []Entry {
	t.Helper()
	data, err := afero.ReadFile(fs, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	lines := bytes.Split(bytes.TrimRight(data, "\n"), []byte{'\n'})
	entries := make([]Entry, 0, len(lines))
	for _, raw := range lines[1:] {
		entry, err := DecodeEntry(raw)
		if err != nil {
			t.Fatalf("decode entry %s: %v", raw, err)
		}
		entries = append(entries, entry)
	}
	return entries
}

// The buffered door rolls nothing back, so a sync that fails leaves the whole
// line in the file — a record every reader of this transcript will see for the
// rest of the process. The append returns nil (the entry is a record) and
// surfaces the sync failure as a warning; its sequence number is spent, or the
// next append takes that number again and a reader finds two entries claiming
// one sequence. The writer stays usable — the position is still the file's
// end. This is the ordinary recordTurn door: the default SyncInterval of 0
// sends every buffered append through it. Indices: entry Write 0, entry Sync 1 (fault).
func TestAppend_SyncFailureSpendsTheSequenceOfTheLineItLeft(t *testing.T) {
	plan := bytes.Repeat([]byte{0x01}, 128)
	plan[created+1] = 0x00 // entry Sync
	base := afero.NewMemMapFs()
	w, err := newWriterFS(fault.FS(base, fault.FromBytes(plan)), faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	w.TrackFailures(nil, 0)

	retained := toolResultTurn(llm.ToolResultData{ToolCallID: "call_1", Name: "read_file", IsError: true})
	if _, err := w.Record(retained, RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("buffered append error = %v, want nil: the whole line is a record", err)
	}
	warnings := w.DrainWarnings()
	if len(warnings) != 1 {
		t.Fatal("the buffered sync failure surfaced no warning")
	}
	if msg := warnings[0].Error(); !strings.HasPrefix(msg, "sync transcript entry") {
		t.Fatalf("warning %q does not name the entry sync", msg)
	} else if strings.Contains(msg, "rollback") {
		t.Fatalf("buffered append warning %q names rollback; a buffered whole line must not roll back", msg)
	}
	if w.Poisoned() {
		t.Fatal("a buffered sync failure poisoned the writer; its whole line is a record and it stays usable")
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("after")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("append after the faulted sync: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	entries := faultTestEntries(t, base)
	if len(entries) != 2 {
		t.Fatalf("entries a reader sees = %d, want the unsynced line and the one after it", len(entries))
	}
	if entries[1].Seq <= entries[0].Seq {
		t.Fatalf("seq %d follows seq %d, want a strictly greater sequence", entries[1].Seq, entries[0].Seq)
	}

	reader := NewFailureCounter(0)
	for _, entry := range entries {
		reader.Observe(entry.Turn)
	}
	count, ok := w.FailedToolCalls()
	if !ok || count != reader.Count() {
		t.Fatalf("writer failure count = %d (counted=%v), want the %d a reader of the transcript counts", count, ok, reader.Count())
	}
}

// --- 4. Durable append fault outcomes -----------------------------------------

// TestAppendDurable_Faults drives every durable append failure path through one
// fault-index table: a clean rollback surfaces the wrapped failure, a rollback
// that cannot truncate leaves a retained whole line, and the seek and sync
// rollback failures report their own detail.
func TestAppendDurable_Faults(t *testing.T) {
	cases := []struct {
		name             string
		faultOps         []int
		wantRetained     bool
		wantErrPrefix    string
		wantErrContains  []string
		wantErrAbsent    []string
		wantInjected     bool
		wantRollbackFail bool
		wantWarningHas   []string
		checkAccounting  bool
	}{
		{
			name:            "write fails, rollback succeeds",
			faultOps:        []int{1},
			wantErrPrefix:   "write transcript entry",
			wantErrAbsent:   []string{"rollback failed"},
			wantInjected:    true,
			checkAccounting: true,
		},
		{
			name:          "sync fails, rollback succeeds",
			faultOps:      []int{2},
			wantErrPrefix: "sync transcript entry",
			wantErrAbsent: []string{"rollback failed"},
			wantInjected:  true,
		},
		{
			name:          "seek start fails",
			faultOps:      []int{0},
			wantErrPrefix: "seek transcript append start",
			wantInjected:  true,
		},
		{
			name:             "write fails, rollback truncate fails",
			faultOps:         []int{1, 2},
			wantErrPrefix:    "write transcript entry",
			wantErrContains:  []string{"rollback failed"},
			wantRollbackFail: true,
		},
		{
			name:             "sync fails, rollback truncate fails",
			faultOps:         []int{2, 3},
			wantRetained:     true,
			wantRollbackFail: true,
			wantWarningHas:   []string{"rollback failed", "truncate to"},
		},
		{
			name:             "sync fails, rollback seek fails",
			faultOps:         []int{2, 4},
			wantErrPrefix:    "sync transcript entry",
			wantErrContains:  []string{"rollback failed", "seek eof"},
			wantRollbackFail: true,
		},
		{
			name:             "sync fails, rollback truncate and seek fail",
			faultOps:         []int{2, 3, 4},
			wantRetained:     true,
			wantRollbackFail: true,
			wantWarningHas:   []string{"rollback failed", "seek eof"},
		},
		{
			name:             "sync fails, rollback sync fails",
			faultOps:         []int{2, 5},
			wantErrPrefix:    "sync transcript entry",
			wantErrContains:  []string{"rollback failed", "sync rollback truncate"},
			wantRollbackFail: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan := bytes.Repeat([]byte{0x01}, 128)
			for _, op := range tc.faultOps {
				plan[created+op] = 0x00
			}
			fs := fault.FS(afero.NewMemMapFs(), fault.FromBytes(plan))
			w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
			if err != nil {
				t.Fatalf("newWriterFS: %v", err)
			}
			_, recordErr := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("x")), RecordOptions{Door: DoorDurable})
			if tc.wantRetained {
				if recordErr != nil {
					t.Fatalf("Record(DoorDurable) error = %v, want nil: the truncate failed, so the whole line is a record", recordErr)
				}
				warnings := w.DrainWarnings()
				if len(warnings) != 1 {
					t.Fatalf("warnings = %d, want the one retained entry", len(warnings))
				}
				msg := warnings[0].Error()
				for _, want := range tc.wantWarningHas {
					if !strings.Contains(msg, want) {
						t.Fatalf("warning = %q, want a rollback-failed %q detail", msg, want)
					}
				}
				if tc.wantRollbackFail && !errors.Is(warnings[0], ErrRollbackFailed) {
					t.Fatalf("warning = %v, want it to wrap ErrRollbackFailed", warnings[0])
				}
				if w.Poisoned() {
					t.Fatal("a retained whole line poisoned the writer; retained is debt the next fsync settles, not poison")
				}
				return
			}
			if recordErr == nil {
				t.Fatal("expected an error from the faulted durable append")
			}
			msg := recordErr.Error()
			if !strings.HasPrefix(msg, tc.wantErrPrefix) {
				t.Fatalf("error = %q, want prefix %q", msg, tc.wantErrPrefix)
			}
			for _, want := range tc.wantErrContains {
				if !strings.Contains(msg, want) {
					t.Fatalf("error = %q, want substring %q", msg, want)
				}
			}
			for _, absent := range tc.wantErrAbsent {
				if strings.Contains(msg, absent) {
					t.Fatalf("error = %q, want no %q suffix", msg, absent)
				}
			}
			if tc.wantInjected && !errors.Is(recordErr, fault.ErrInjected) {
				t.Fatalf("error = %v, want wrapped fault.ErrInjected", recordErr)
			}
			if tc.wantRollbackFail && !errors.Is(recordErr, ErrRollbackFailed) {
				t.Fatalf("error = %v, want an indeterminate-append outcome callers can reconcile on", recordErr)
			}
			if tc.checkAccounting {
				if seq := tailNextSeq(w); seq != 1 {
					t.Fatalf("seq = %d after failed durable append, want 1", seq)
				}
				if w.tail.nextOrdinal != 0 {
					t.Fatalf("ordinal = %d after failed durable append, want 0", w.tail.nextOrdinal)
				}
			}
		})
	}
}

// --- 4. Close ------------------------------------------------------------------

// The flush Sync inside Close faults. With a long interval the Append (Write at
// index 0) leaves the writer dirty; Close's Sync at index 1 fails.
func TestClose_SyncFails(t *testing.T) {
	fs := fault.FS(afero.NewMemMapFs(), fault.FromBytes(faultPlan(created+1)))
	w, err := newWriterFS(fs, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	w.SyncInterval = time.Hour
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("pending")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	err = w.Close()
	if err == nil {
		t.Fatal("expected error from faulted flush sync on Close")
	}
	if !strings.HasPrefix(err.Error(), "sync transcript on close") {
		t.Fatalf("error = %q, want prefix %q", err.Error(), "sync transcript on close")
	}
	if !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("error = %v, want wrapped fault.ErrInjected", err)
	}
}

// faultFile does not intercept Close, and MemMapFs double-close returns nil, so a
// real OS file is used to exercise the file.Close() failure branch: pre-closing
// the handle makes the Close inside Writer.Close return "file already closed".
func TestClose_FileCloseFails(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "transcript.jsonl")
	w, err := NewWriter(path, faultTestHeader())
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	// Durable append leaves dirty == false so Close goes straight to file.Close().
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("a")), RecordOptions{Door: DoorDurable}); err != nil {
		t.Fatalf("Record(DoorDurable): %v", err)
	}
	w.mu.Lock()
	if err := w.file.Close(); err != nil {
		w.mu.Unlock()
		t.Fatalf("pre-close: %v", err)
	}
	w.mu.Unlock()

	err = w.Close()
	if err == nil {
		t.Fatal("expected error from faulted file.Close on Close")
	}
	if !strings.HasPrefix(err.Error(), "close transcript file") {
		t.Fatalf("error = %q, want prefix %q", err.Error(), "close transcript file")
	}
}

// --- 5. openWriterFS -----------------------------------------------------------

// makeValidTranscript writes a two-entry transcript (seqs 0 and 1) to a fresh
// MemMapFs and returns the fs plus the persisted bytes.
func makeValidTranscript(t *testing.T) (afero.Fs, []byte) {
	t.Helper()
	base := afero.NewMemMapFs()
	w, err := newWriterFS(base, faultTranscriptPath, faultTestHeader(), true)
	if err != nil {
		t.Fatalf("newWriterFS: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("a")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record a: %v", err)
	}
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("b")), RecordOptions{Door: DoorBuffered}); err != nil {
		t.Fatalf("Record b: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	data, err := afero.ReadFile(base, faultTranscriptPath)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	return base, data
}

// memWithFile returns a fresh MemMapFs holding data at the transcript path.
func memWithFile(t *testing.T, data []byte) afero.Fs {
	t.Helper()
	mem := afero.NewMemMapFs()
	if err := afero.WriteFile(mem, faultTranscriptPath, data, 0o644); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	return mem
}

// openWriterFS op indices for the in-memory two-entry fixture:
//
//	0 = OpenFile   1..2 = framed Reads   3 = Seek(end)
//
// A partial file adds Truncate at index 3 and pushes Seek to index 4.
func TestOpenWriterFS_OpenFileFails(t *testing.T) {
	_, data := makeValidTranscript(t)
	fs := fault.FS(memWithFile(t, data), fault.FromBytes(faultPlan(0)))
	w, err := openWriterFS(fs, faultTranscriptPath)
	if err == nil {
		t.Fatal("expected error from faulted OpenFile")
	}
	if w != nil {
		t.Fatalf("writer leaked on error path: %+v", w)
	}
	if !strings.HasPrefix(err.Error(), "open transcript for resume") {
		t.Fatalf("error = %q, want prefix %q", err.Error(), "open transcript for resume")
	}
	if !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("error = %v, want wrapped fault.ErrInjected", err)
	}
}

func TestOpenWriterFS_ReadFails(t *testing.T) {
	_, data := makeValidTranscript(t)
	// Fault the first framed read.
	fs := fault.FS(memWithFile(t, data), fault.FromBytes(faultPlan(1)))
	w, err := openWriterFS(fs, faultTranscriptPath)
	if err == nil {
		t.Fatal("expected error from faulted read")
	}
	if w != nil {
		t.Fatalf("writer leaked on error path: %+v", w)
	}
	if !strings.HasPrefix(err.Error(), "read transcript for resume") {
		t.Fatalf("error = %q, want prefix %q", err.Error(), "read transcript for resume")
	}
	if !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("error = %v, want wrapped fault.ErrInjected", err)
	}
}

func TestOpenWriterFS_ValidatesHeaderBeforeTruncatingPartialTail(t *testing.T) {
	original := []byte(`{"kind":"header","format_version":1}` + "\npartial-tail")
	mem := memWithFile(t, original)

	w, err := openWriterFS(mem, faultTranscriptPath)
	if !errors.Is(err, ErrUnsupportedFormat) {
		t.Fatalf("openWriterFS error = %v, want ErrUnsupportedFormat", err)
	}
	if w != nil {
		t.Fatalf("writer leaked on error path: %+v", w)
	}
	got, readErr := afero.ReadFile(mem, faultTranscriptPath)
	if readErr != nil {
		t.Fatalf("read unchanged transcript: %v", readErr)
	}
	if !bytes.Equal(got, original) {
		t.Fatalf("invalid transcript was mutated before validation: got %q want %q", got, original)
	}
}

func TestOpenWriterFS_NoCompleteLines(t *testing.T) {
	// A file whose entire content has no newline: recovery cannot find a valid
	// prefix.
	mem := memWithFile(t, []byte("no-newline-anywhere"))
	w, err := openWriterFS(mem, faultTranscriptPath)
	if err == nil {
		t.Fatal("expected error for file with no complete lines")
	}
	if w != nil {
		t.Fatalf("writer leaked on error path: %+v", w)
	}
	if err.Error() != "transcript has no complete lines" {
		t.Fatalf("error = %q, want %q", err.Error(), "transcript has no complete lines")
	}
}

func TestOpenWriterFS_TruncateFails(t *testing.T) {
	_, data := makeValidTranscript(t)
	partial := append(append([]byte{}, data...), []byte("partial-junk-no-nl")...)
	// OpenFile (0), 3 reads from the end (1..3) and a read (4) succeed;
	// Truncate lands at index 5.
	fs := fault.FS(memWithFile(t, partial), fault.FromBytes(faultPlan(5)))
	w, err := openWriterFS(fs, faultTranscriptPath)
	if err == nil {
		t.Fatal("expected error from faulted partial-line Truncate")
	}
	if w != nil {
		t.Fatalf("writer leaked on error path: %+v", w)
	}
	if !strings.HasPrefix(err.Error(), "truncate partial line") {
		t.Fatalf("error = %q, want prefix %q", err.Error(), "truncate partial line")
	}
	if !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("error = %v, want wrapped fault.ErrInjected", err)
	}
}

func TestOpenWriterFS_SeekToEndFails(t *testing.T) {
	_, data := makeValidTranscript(t)
	// Valid file: one read from the end, one read and no truncate, so Seek(end)
	// lands at index 3.
	fs := fault.FS(memWithFile(t, data), fault.FromBytes(faultPlan(3)))
	w, err := openWriterFS(fs, faultTranscriptPath)
	if err == nil {
		t.Fatal("expected error from faulted Seek-to-end")
	}
	if w != nil {
		t.Fatalf("writer leaked on error path: %+v", w)
	}
	if !strings.HasPrefix(err.Error(), "seek to end of transcript") {
		t.Fatalf("error = %q, want prefix %q", err.Error(), "seek to end of transcript")
	}
	if !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("error = %v, want wrapped fault.ErrInjected", err)
	}
}

// TestOpenWriterFS_ErrorArms drives every reopen failure path through one fault
// table: open, read, partial-tail truncate and seek-to-end each surface their
// own wrapped error and leak no writer.
func TestOpenWriterFS_ErrorArms(t *testing.T) {
	cases := []struct {
		name        string
		partialTail bool
		faultOp     int
		wantPrefix  string
	}{
		{"open file fails", false, 0, "open transcript for resume"},
		{"read fails", false, 1, "read transcript for resume"},
		{"partial tail truncate fails", true, 5, "truncate partial line"},
		{"seek to end fails", false, 3, "seek to end of transcript"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, data := makeValidTranscript(t)
			if tc.partialTail {
				data = append(append([]byte{}, data...), []byte("partial-junk-no-nl")...)
			}
			fs := fault.FS(memWithFile(t, data), fault.FromBytes(faultPlan(tc.faultOp)))
			w, err := openWriterFS(fs, faultTranscriptPath)
			if err == nil {
				t.Fatal("expected error from faulted open")
			}
			if w != nil {
				t.Fatalf("writer leaked on error path: %+v", w)
			}
			if !strings.HasPrefix(err.Error(), tc.wantPrefix) {
				t.Fatalf("error = %q, want prefix %q", err.Error(), tc.wantPrefix)
			}
			if !errors.Is(err, fault.ErrInjected) {
				t.Fatalf("error = %v, want wrapped fault.ErrInjected", err)
			}
		})
	}
}
