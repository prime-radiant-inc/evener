package jobstore

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/spf13/afero"
	"primeradiant.com/evener/fuzz/fault"
)

func openMemStore(t *testing.T) *Store {
	t.Helper()
	s, err := openFs(afero.NewMemMapFs(), "/jobs.jsonl")
	if err != nil {
		t.Fatalf("openFs: %v", err)
	}
	return s
}

// TestClosedStoreLoadOperationsReturnErrStoreClosed pins the ErrStoreClosed arm
// of every Load* / AppendBatch reader that store_test.go's close test does not
// already cover, so a closed store never silently reads stale state.
func TestClosedStoreLoadOperationsReturnErrStoreClosed(t *testing.T) {
	s := openMemStore(t)
	if err := s.Append(Event{Kind: EventJobStarted, JobID: "job_A"}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := s.Append(Event{Kind: EventJobFinished, JobID: "job_A", Status: StatusCompleted}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	if err := s.AppendBatch(nil); err != nil {
		t.Errorf("AppendBatch(nil) after close = %v, want nil no-op", err)
	}
	if err := s.AppendBatch([]Event{{Kind: EventJobStarted, JobID: "job_B"}}); !errors.Is(err, ErrStoreClosed) {
		t.Errorf("AppendBatch after close = %v, want ErrStoreClosed", err)
	}
	if _, err := s.LoadWatches(); !errors.Is(err, ErrStoreClosed) {
		t.Errorf("LoadWatches after close = %v, want ErrStoreClosed", err)
	}
	if _, err := s.LoadWatchSends(); !errors.Is(err, ErrStoreClosed) {
		t.Errorf("LoadWatchSends after close = %v, want ErrStoreClosed", err)
	}
	if _, err := s.LoadEvents(); !errors.Is(err, ErrStoreClosed) {
		t.Errorf("LoadEvents after close = %v, want ErrStoreClosed", err)
	}
}

// TestAppendBatchEmptyIsNoop pins the empty-batch fast path: it must return nil
// without advancing seq or touching the file, even before any real append.
func TestAppendBatchEmptyIsNoop(t *testing.T) {
	s := openMemStore(t)
	if err := s.AppendBatch(nil); err != nil {
		t.Fatalf("AppendBatch(nil) = %v, want nil", err)
	}
	if s.seq != 0 {
		t.Fatalf("seq after empty batch = %d, want 0", s.seq)
	}
	events, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("LoadEvents: %v", err)
	}
	if len(events) != 0 {
		t.Fatalf("empty batch wrote events: %+v", events)
	}
}

// TestReadAllSkipsBlankLines pins the blank-line-continue arm of LoadEvents:
// a blank interior line is skipped, not parsed, and the surrounding events load.
func TestReadAllSkipsBlankLines(t *testing.T) {
	fs := afero.NewMemMapFs()
	const path = "/jobs.jsonl"
	content := `{"kind":"job_started","seq":1,"job_id":"job_A"}` + "\n\n" +
		`{"kind":"job_finished","seq":2,"job_id":"job_A","status":"completed"}` + "\n"
	if err := afero.WriteFile(fs, path, []byte(content), 0o644); err != nil {
		t.Fatalf("write store: %v", err)
	}
	s, err := openFs(fs, path)
	if err != nil {
		t.Fatalf("openFs: %v", err)
	}
	events, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("LoadEvents: %v", err)
	}
	if len(events) != 2 || events[0].JobID != "job_A" || events[1].Status != StatusCompleted {
		t.Fatalf("events = %+v, want two events around a skipped blank line", events)
	}
}

// TestOpenReportsParseErrorForNonTrailingLine pins the parse-error arm: a
// malformed line that is NOT the trailing line (the trailing line is complete
// and newline-terminated, so trailing recovery leaves it alone) is reported as
// corruption with its line number.
func TestOpenReportsParseErrorForNonTrailingLine(t *testing.T) {
	fs := afero.NewMemMapFs()
	const path = "/jobs.jsonl"
	content := `{oops not json}` + "\n" +
		`{"kind":"job_started","seq":2,"job_id":"job_A"}` + "\n"
	if err := afero.WriteFile(fs, path, []byte(content), 0o644); err != nil {
		t.Fatalf("write store: %v", err)
	}
	_, err := openFs(fs, path)
	if err == nil {
		t.Fatal("openFs on mid-file corruption succeeded, want parse error")
	}
	if !strings.Contains(err.Error(), "parse event line 1") {
		t.Fatalf("error = %q, want parse-event-line with line number", err)
	}
}

// TestIsIncompleteTrailingJSON pins the classifier that decides whether a
// trailing partial line is a torn in-flight append (truncate it) or genuine
// corruption (preserve it and error). Each error is the REAL json.Unmarshal
// error for the crafted bytes, so the branches match production exactly.
func TestIsIncompleteTrailingJSON(t *testing.T) {
	for _, tc := range []struct {
		name string
		line string
		want bool
	}{
		{name: "empty", line: "", want: false},
		{name: "whitespace", line: "   \t ", want: false},
		{name: "unexpected_end", line: `{"seq":5,"kind":`, want: true},
		{name: "incomplete_literal", line: `{"resumable":tru`, want: true},
		{name: "invalid_literal", line: `{"resumable":trx`, want: false},
		{name: "literal_with_trailing_space", line: `{"resumable":tru `, want: false},
		{name: "number_with_trailing_space", line: `{"seq":1e `, want: false},
		{name: "literal_with_leading_space", line: ` {"resumable":tru`, want: true},
		{name: "number_with_leading_space", line: ` {"seq":1e`, want: true},
		{name: "invalid_literal_after_leading_space", line: ` {"resumable":tru x`, want: false},
		{name: "invalid_number_after_leading_space", line: ` {"seq":1e x`, want: false},
		{name: "syntax_offset_before_end", line: `}garbage`, want: false},
		{name: "complete_but_invalid_object", line: `{"kind":}`, want: false},
		{name: "type_error_not_syntax", line: `{"seq":"not-a-number"}`, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var e Event
			err := json.Unmarshal([]byte(tc.line), &e)
			if err == nil {
				t.Fatalf("crafted line %q unmarshalled cleanly; test needs a real error", tc.line)
			}
			if got := isIncompleteTrailingJSON([]byte(tc.line), err); got != tc.want {
				t.Fatalf("isIncompleteTrailingJSON(%q, %v) = %v, want %v", tc.line, err, got, tc.want)
			}
		})
	}
}

// planFaultAt builds a fault plan long enough that every filesystem op succeeds
// (byte 0x01 => b%4 != 0 => no fault) except the named op indices, which fault
// (byte 0x00 => b%4 == 0). The op index is the sequential fs-operation counter
// the Schedule advances, so a single index trips exactly one operation while the
// rest of the durable path runs normally.
func planFaultAt(idx ...int) *fault.Schedule {
	plan := bytes.Repeat([]byte{0x01}, 64)
	for _, i := range idx {
		plan[i] = 0x00
	}
	return fault.FromBytes(plan)
}

// faultStore opens a Store on a fresh MemMapFs wrapped in the given fault
// schedule. A fresh (nonexistent) log consumes scheduled fs op 0 during open
// (OpenFile; Stat is not scheduled), so faults scheduled at op index >= 1 land
// on the first append instead of the open.
func faultStore(t *testing.T, s *fault.Schedule) *Store {
	t.Helper()
	fs := fault.FS(afero.NewMemMapFs(), s)
	st, err := openFs(fs, "/jobs.jsonl")
	if err != nil {
		t.Fatalf("openFs under fault: %v", err)
	}
	return st
}

// TestStoreAppendSurfacesFilesystemFaults pins the seek/write/sync error arms of
// Append: an injected failure at each durable step surfaces as a wrapped error
// and leaves the store's seq unadvanced (the rollback restores the tail).
func TestStoreAppendSurfacesFilesystemFaults(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   int
		want string
	}{
		{name: "seek", op: 1, want: "seek append start"},
		{name: "write", op: 2, want: "write event"},
		{name: "sync", op: 3, want: "sync event"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := faultStore(t, planFaultAt(tc.op))
			err := s.Append(Event{Kind: EventJobStarted, JobID: "job_A"})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("append fault error = %v, want %q", err, tc.want)
			}
			if s.seq != 0 {
				t.Fatalf("seq after failed append = %d, want 0", s.seq)
			}
		})
	}
}

// TestStoreAppendRollbackFailure pins the append-failure path where the rollback
// itself faults: the returned error names both the original write failure and
// the specific rollback step (truncate/seek/sync) that could not complete.
func TestStoreAppendRollbackFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rollbackOp int
		want       string
	}{
		{name: "truncate", rollbackOp: 3, want: "rollback failed: truncate to 0"},
		{name: "seek", rollbackOp: 4, want: "rollback failed: seek eof"},
		{name: "sync", rollbackOp: 5, want: "rollback failed: sync rollback truncate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// op 2 is the append write (fails), the rollback op then also faults.
			s := faultStore(t, planFaultAt(2, tc.rollbackOp))
			err := s.Append(Event{Kind: EventJobStarted, JobID: "job_A"})
			if err == nil || !strings.Contains(err.Error(), "write event") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("rollback-failure error = %v, want write event + %q", err, tc.want)
			}
		})
	}

	// A failed sync means the event write may or may not be durable. If the
	// compensating truncate also fails, the bytes stay until the next append
	// takes them back. A crash before that leaves them to the store that opens
	// the journal next, which handles them by the journal's recovery policy.
	for _, tc := range []struct {
		name    string
		event   Event
		partial bool
	}{
		{name: "complete-write-sync-truncate", event: Event{Kind: EventJobStarted, JobID: "job_complete"}},
		{name: "partial-write-truncate", event: Event{Kind: EventJobStarted, JobID: "job_partial"}, partial: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			originalErr := errors.New(tc.name + " original failure")
			rollbackErr := errors.New(tc.name + " truncate failure")
			base := afero.NewMemMapFs()
			fullLine := mustEventLine(t, tc.event, 1)
			wantBytes := fullLine
			var s *Store
			if tc.partial {
				partialLen := len(fullLine) / 2
				wantBytes = fullLine[:partialLen]
				s = rollbackFaultStore(t, base, rollbackFaultFile{
					writeErr:      originalErr,
					writePrefix:   partialLen,
					writeFailures: 1,
					truncateErr:   rollbackErr,
					truncateFails: 1,
				})
			} else {
				originalErr = fault.ErrInjected
				var err error
				s, err = openFs(fault.FS(base, planFaultAt(3, 4)), "/jobs.jsonl")
				if err != nil {
					t.Fatalf("open fault store: %v", err)
				}
			}

			err := s.Append(tc.event)
			if err == nil || !errors.Is(err, originalErr) || !strings.Contains(err.Error(), "rollback failed") {
				t.Fatalf("uncertain append error = %v, want original failure and rollback failure", err)
			}
			assertRollbackUncertainty(t, s, base, wantBytes, tc.event, !tc.partial)
		})
	}
}

func assertRollbackUncertainty(t *testing.T, s *Store, base afero.Fs, wantBytes []byte, event Event, wantComplete bool) {
	t.Helper()
	if s.seq != 0 {
		t.Fatalf("seq after uncertain append = %d, want 0", s.seq)
	}
	gotBytes, err := afero.ReadFile(base, "/jobs.jsonl")
	if err != nil {
		t.Fatalf("read uncertain journal: %v", err)
	}
	if !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("uncertain journal bytes = %q, want %q", gotBytes, wantBytes)
	}

	crashed := afero.NewMemMapFs()
	if err := afero.WriteFile(crashed, "/jobs.jsonl", gotBytes, 0o644); err != nil {
		t.Fatalf("copy uncertain journal: %v", err)
	}
	reopened, err := openFs(crashed, "/jobs.jsonl")
	if err != nil {
		t.Fatalf("reopen after a crash: %v", err)
	}
	defer reopened.Close()
	events, err := reopened.LoadEvents()
	if err != nil {
		t.Fatalf("replay after a crash: %v", err)
	}
	if wantComplete {
		if len(events) != 1 || events[0].Seq != 1 || events[0].JobID != event.JobID {
			t.Fatalf("complete uncertain replay = %+v, want one seq-1 event", events)
		}
	} else if len(events) != 0 {
		t.Fatalf("partial uncertain replay = %+v, want torn tail discarded", events)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

func mustEventLine(t *testing.T, event Event, seq int64) []byte {
	t.Helper()
	event.Seq = seq
	b, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("marshal expected event: %v", err)
	}
	return append(b, '\n')
}

type rollbackFaultFS struct {
	afero.Fs
	file rollbackFaultFile
}

func (fs *rollbackFaultFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	file := fs.file
	file.File = f
	return &file, nil
}

type rollbackFaultFile struct {
	afero.File
	writeErr      error
	writePrefix   int
	writeFailures int
	truncateErr   error
	truncateFails int
}

func (f *rollbackFaultFile) Write(p []byte) (int, error) {
	if f.writeErr != nil && f.writeFailures > 0 {
		f.writeFailures--
		if f.writePrefix > 0 {
			n := min(f.writePrefix, len(p))
			written, writeErr := f.File.Write(p[:n])
			if writeErr != nil {
				return written, writeErr
			}
			f.writePrefix = 0
			return written, f.writeErr
		}
		return 0, f.writeErr
	}
	return f.File.Write(p)
}

func (f *rollbackFaultFile) Truncate(size int64) error {
	if f.truncateFails > 0 {
		f.truncateFails--
		return f.truncateErr
	}
	return f.File.Truncate(size)
}

func rollbackFaultStore(t *testing.T, base afero.Fs, file rollbackFaultFile) *Store {
	t.Helper()
	fs := &rollbackFaultFS{Fs: base, file: file}
	s, err := openFs(fs, "/jobs.jsonl")
	if err != nil {
		t.Fatalf("open fault store: %v", err)
	}
	return s
}

// TestStoreAppendBatchSurfacesFilesystemFaults pins the seek/write/sync error
// arms of AppendBatch and confirms the whole batch rolls back (seq unchanged).
func TestStoreAppendBatchSurfacesFilesystemFaults(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   int
		want string
	}{
		{name: "seek", op: 1, want: "seek append start"},
		{name: "write", op: 2, want: "write event"},
		{name: "sync", op: 4, want: "sync event"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := faultStore(t, planFaultAt(tc.op))
			err := s.AppendBatch([]Event{
				{Kind: EventJobStarted, JobID: "job_A"},
				{Kind: EventJobStarted, JobID: "job_B"},
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("batch fault error = %v, want %q", err, tc.want)
			}
			if s.seq != 0 {
				t.Fatalf("seq after failed batch = %d, want 0", s.seq)
			}
		})
	}
}

// openFsUnderFault writes content to a base MemMapFs, wraps it in the schedule,
// and returns the openFs error (the store is discarded on success).
func openFsUnderFault(t *testing.T, content string, s *fault.Schedule) error {
	t.Helper()
	base := afero.NewMemMapFs()
	if err := afero.WriteFile(base, "/jobs.jsonl", []byte(content), 0o644); err != nil {
		t.Fatalf("seed store: %v", err)
	}
	st, err := openFs(fault.FS(base, s), "/jobs.jsonl")
	if err == nil {
		_ = st.Close()
	}
	return err
}

// TestStoreOpenTrailingRecoveryFaults pins the error arms of the trailing-line
// recovery a store runs at open when the last line is a COMPLETE event missing
// its newline: the inspect (stat/measure/seek/read) probes on the store's own
// handle, the backward search for the line, the finish (seek/terminate/sync)
// writes, and the subsequent full read (stat/open/scan) each fault at a known
// step and fail the open rather than opening over an unexamined tail.
func TestStoreOpenTrailingRecoveryFaults(t *testing.T) {
	// event1 terminated; event2 complete but WITHOUT a trailing newline.
	content := `{"kind":"job_started","seq":1,"job_id":"job_A"}` + "\n" +
		`{"kind":"job_started","seq":2,"job_id":"job_B"}`
	for _, tc := range []struct {
		name string
		op   int
	}{
		{name: "inspect_stat", op: 1},
		{name: "inspect_measure", op: 2},
		{name: "inspect_seek", op: 3},
		{name: "inspect_read", op: 4},
		{name: "search_seek", op: 5},
		{name: "search_read", op: 6},
		{name: "finish_seek", op: 7},
		{name: "finish_terminate", op: 8},
		{name: "finish_sync", op: 9},
		{name: "restore_seek", op: 10},
		{name: "readall_stat", op: 11},
		{name: "readall_open", op: 12},
		{name: "readall_scan", op: 13},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := openFsUnderFault(t, content, planFaultAt(tc.op)); !errors.Is(err, fault.ErrInjected) {
				t.Fatalf("open with fs op %d faulted = %v, want the fault surfaced", tc.op, err)
			}
		})
	}
}

// TestStoreLoadReadFaultsPropagate pins the LoadEvents-error propagation arm
// of every Load* reader: an fs fault while a reader re-reads the log surfaces as
// a wrapped error rather than a partial or empty fold. Each reader gets a fresh
// store seeded with one event; a clean open consumes fs ops 0..9, so faulting op
// 10 trips the reader's first read.
func TestStoreLoadReadFaultsPropagate(t *testing.T) {
	const seeded = `{"kind":"job_started","seq":1,"job_id":"job_A"}` + "\n"
	newReaderStore := func(t *testing.T) *Store {
		t.Helper()
		base := afero.NewMemMapFs()
		if err := afero.WriteFile(base, "/jobs.jsonl", []byte(seeded), 0o644); err != nil {
			t.Fatalf("seed store: %v", err)
		}
		st, err := openFs(fault.FS(base, planFaultAt(10)), "/jobs.jsonl")
		if err != nil {
			t.Fatalf("openFs: %v", err)
		}
		return st
	}
	for _, tc := range []struct {
		name string
		read func(*Store) error
	}{
		{name: "Load", read: func(s *Store) error { _, err := s.Load(); return err }},
		{name: "LoadWatches", read: func(s *Store) error { _, err := s.LoadWatches(); return err }},
		{name: "LoadWatchSends", read: func(s *Store) error { _, err := s.LoadWatchSends(); return err }},
		{name: "LoadEvents", read: func(s *Store) error { _, err := s.LoadEvents(); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newReaderStore(t)
			if err := tc.read(s); !errors.Is(err, fault.ErrInjected) {
				t.Fatalf("%s with its first fs op faulted = %v, want the fault surfaced", tc.name, err)
			}
		})
	}
}

// TestStoreOpenTruncateRecoveryFaults pins the error arms of the destructive
// trailing-recovery a store runs when the last line is an INCOMPLETE (torn)
// event: truncating the partial away, fsyncing, and seeking back to the end.
func TestStoreOpenTruncateRecoveryFaults(t *testing.T) {
	// event1 terminated; event2 truncated mid-object (torn in-flight append).
	content := `{"kind":"job_started","seq":1,"job_id":"job_A"}` + "\n" +
		`{"kind":"job_finished","seq":2,`
	for _, tc := range []struct {
		name string
		op   int
	}{
		{name: "truncate", op: 7},
		{name: "sync", op: 8},
		{name: "seek", op: 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// An unrepaired tail also fails the open, so check that the fault
			// itself is what surfaces.
			if err := openFsUnderFault(t, content, planFaultAt(tc.op)); !errors.Is(err, fault.ErrInjected) {
				t.Fatalf("open with fs op %d faulted = %v, want the fault surfaced", tc.op, err)
			}
		})
	}
}

func TestOpenOutputSurfacesStatFailure(t *testing.T) {
	errStat := errors.New("stat failed")
	if _, err := openOutputFsNoSync(badWriteFs{Fs: afero.NewMemMapFs(), statErr: errStat}, outputFaultPath, 0); !errors.Is(err, errStat) {
		t.Fatalf("openOutputFsNoSync = %v, want the stat error", err)
	}
}

func TestOpenStoreSurfacesStatFailure(t *testing.T) {
	errStat := errors.New("stat failed")
	if _, err := openFs(badWriteFs{Fs: afero.NewMemMapFs(), statErr: errStat}, "/jobs.jsonl"); !errors.Is(err, errStat) {
		t.Fatalf("openFs = %v, want the stat error", err)
	}
}

func TestOpenNoSyncSurfacesUnopenablePath(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "blocker")
	if err := os.WriteFile(blocker, []byte("a file, not a directory"), 0o644); err != nil {
		t.Fatalf("seed blocker: %v", err)
	}
	if _, err := OpenNoSync(filepath.Join(blocker, "jobs.jsonl")); !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("OpenNoSync under a file = %v, want ENOTDIR", err)
	}
}

func TestStoreCloseSurfacesCloseFailure(t *testing.T) {
	s := openMemStore(t)
	errClose := errors.New("close failed")
	s.f = &badWriteFile{File: s.f, closeErr: errClose}
	if err := s.Close(); !errors.Is(err, errClose) {
		t.Fatalf("Close = %v, want the close error", err)
	}
}

func TestStoreReadSurfacesCloseFailure(t *testing.T) {
	s := openMemStore(t)
	if err := s.Append(Event{Kind: EventJobStarted, JobID: "job_A"}); err != nil {
		t.Fatalf("append: %v", err)
	}
	errClose := errors.New("close failed")
	s.fs = badWriteFs{Fs: s.fs, closeErr: errClose}
	// Force a read of the journal rather than an answer from the cursor.
	s.resetCursorLocked()
	if _, err := s.LoadEvents(); !errors.Is(err, errClose) {
		t.Fatalf("LoadEvents = %v, want the close error", err)
	}
}

func TestRemoveOutputArtifactsSurfacesFailure(t *testing.T) {
	nonEmpty := filepath.Join(t.TempDir(), "job.log")
	if err := os.MkdirAll(nonEmpty, 0o755); err != nil {
		t.Fatalf("make directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nonEmpty, "child"), []byte("x"), 0o644); err != nil {
		t.Fatalf("seed child: %v", err)
	}
	if err := RemoveOutputArtifacts(nonEmpty); !errors.Is(err, syscall.ENOTEMPTY) {
		t.Fatalf("RemoveOutputArtifacts over a non-empty directory = %v, want ENOTEMPTY", err)
	}
}

func TestReadEventsSurfacesReadFailure(t *testing.T) {
	if _, err := ReadEvents(t.TempDir()); !errors.Is(err, syscall.EISDIR) {
		t.Fatalf("ReadEvents of a directory = %v, want EISDIR", err)
	}
}

func TestStoreAppendBatchDurablePrefixIsAValidLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s := openStore(t, path)
	appendEvent(t, s, Event{Kind: EventJobStarted, JobID: "job_A"})
	batch := []Event{
		{Kind: EventWatchRegistered, WatchID: "watch_A", Watch: &WatchEvent{Generation: "wg_1"}},
		{Kind: EventWatchCleared, WatchID: "watch_A", Watch: &WatchEvent{Generation: "wg_1", EndReason: "cleared"}},
		{Kind: EventJobFinished, JobID: "job_A", Status: StatusCompleted, TerminalGen: "gen_A"},
	}
	if err := s.AppendBatch(batch); err != nil {
		t.Fatalf("AppendBatch: %v", err)
	}
	closeStore(t, s)

	// A crash after the first record of the batch leaves exactly one complete
	// line of the batch on disk.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	newlines := 0
	cut := 0
	for i, b := range data {
		if b == '\n' {
			newlines++
			if newlines == 2 {
				cut = i + 1
				break
			}
		}
	}
	if cut == 0 {
		t.Fatalf("log has fewer than two complete records: %s", data)
	}
	if err := os.WriteFile(path, data[:cut], 0o644); err != nil {
		t.Fatalf("truncate batch prefix: %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("reopen after batch prefix: %v", err)
	}
	events, err := reopened.LoadEvents()
	if err != nil {
		t.Fatalf("LoadEvents after batch prefix: %v", err)
	}
	if len(events) != 2 {
		t.Fatalf("events after batch prefix = %#v, want the seed and the first batch record", events)
	}
	if events[1].Seq != 2 || events[1].Kind != EventWatchRegistered || events[1].WatchID != "watch_A" {
		t.Fatalf("first batch record = %#v", events[1])
	}

	if err := reopened.Append(Event{Kind: EventJobStarted, JobID: "job_B"}); err != nil {
		t.Fatalf("append after batch prefix: %v", err)
	}
	events, err = reopened.LoadEvents()
	if err != nil {
		t.Fatalf("LoadEvents after append: %v", err)
	}
	if len(events) != 3 || events[2].Seq != 3 || events[2].JobID != "job_B" {
		t.Fatalf("events after append = %#v, want job_B at seq 3", events)
	}
	closeStore(t, reopened)
}

func requireJournalUnchanged(t *testing.T, s *Store, want string) {
	t.Helper()
	got, err := afero.ReadFile(s.fs, s.path)
	if err != nil {
		t.Fatalf("read journal: %v", err)
	}
	if string(got) != want {
		t.Fatalf("journal = %q, want %q", got, want)
	}
	if s.seq != 0 {
		t.Fatalf("seq after a failed append = %d, want 0", s.seq)
	}
}

// AppendBatch's whole-batch rollback on a marshal failure is pinned by
// TestStoreAppendBatchRollsBackWholeBatchOnMarshalFailure.
func TestStoreAppendRejectsEventThatCannotBeMarshaled(t *testing.T) {
	s := openMemStore(t)
	err := s.Append(Event{Kind: EventJobStarted, JobID: "job_A", StructuredResult: math.Inf(1)})
	if _, ok := errors.AsType[*json.UnsupportedValueError](err); !ok {
		t.Fatalf("Append = %v, want the marshal error", err)
	}
	requireJournalUnchanged(t, s, "")
	if err := s.Append(Event{Kind: EventJobStarted, JobID: "job_B"}); err != nil {
		t.Fatalf("append after the failure: %v", err)
	}
	events, err := s.LoadEvents()
	if err != nil || len(events) != 1 || events[0].Seq != 1 {
		t.Fatalf("events = %+v, %v; want only the second event at seq 1", events, err)
	}
}

// A device that accepts part of a line and then nothing more must fail the
// append, never report the event as written.
func TestStoreRejectsWritesThatComeUpShort(t *testing.T) {
	for _, tc := range []struct {
		name   string
		append func(*Store) error
	}{
		{"Append", func(s *Store) error { return s.Append(Event{Kind: EventJobStarted, JobID: "job_A"}) }},
		{"AppendBatch", func(s *Store) error {
			return s.AppendBatch([]Event{{Kind: EventJobStarted, JobID: "job_A"}, {Kind: EventJobStarted, JobID: "job_B"}})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, err := openFs(badWriteFs{Fs: afero.NewMemMapFs(), shortWrite: true}, "/jobs.jsonl")
			if err != nil {
				t.Fatalf("openFs: %v", err)
			}
			t.Cleanup(func() { _ = s.Close() })
			if err := tc.append(s); !errors.Is(err, io.ErrShortWrite) {
				t.Fatalf("append = %v, want io.ErrShortWrite", err)
			}
			requireJournalUnchanged(t, s, "")
		})
	}
}

// When the rollback fails at both of its steps, the error carries the original
// failure, and the next append takes the rollback up again before it adds to the
// journal.
func TestStoreRollbackThatFailsTwiceIsTakenUpAgain(t *testing.T) {
	s := faultStore(t, planFaultAt(2, 3, 4)) // the write, then the rollback's truncate and seek
	err := s.Append(Event{Kind: EventJobStarted, JobID: "job_A"})
	if !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("append = %v, want the injected error", err)
	}
	if err := s.Append(Event{Kind: EventJobStarted, JobID: "job_B"}); err != nil {
		t.Fatalf("append once the faults have passed: %v", err)
	}
	events, err := s.LoadEvents()
	if err != nil || len(events) != 1 || events[0].JobID != "job_B" || events[0].Seq != 1 {
		t.Fatalf("events = %+v, %v; want only the second event at seq 1", events, err)
	}
}

// However the storage fails while a later event is appended, the events
// committed before it are still the journal's first records on the next open,
// and an append that reported success is in the journal.
func TestStoreAppendFaultNeverLosesCommittedEvent(t *testing.T) {
	const path = "/fault-jobs.jsonl"
	sawInjectedAppendError := false
	for k := range 48 {
		base := afero.NewMemMapFs()
		seed, err := openFs(base, path)
		if err != nil {
			t.Fatalf("open seed store: %v", err)
		}
		seed.disableSync = true
		if err := seed.Append(Event{Kind: EventJobStarted, JobID: "job_committed"}); err != nil {
			t.Fatalf("append committed event: %v", err)
		}
		if err := seed.Close(); err != nil {
			t.Fatalf("close seed store: %v", err)
		}

		appendSucceeded := false
		faulted, err := openFs(fault.FS(base, fault.FromBytes(failAtPlan(k))), path)
		if err == nil {
			appendErr := faulted.Append(Event{Kind: EventJobStarted, JobID: "job_candidate"})
			appendSucceeded = appendErr == nil
			sawInjectedAppendError = sawInjectedAppendError || errors.Is(appendErr, fault.ErrInjected)
			_ = faulted.Close()
		}

		clean, err := openFs(base, path)
		if err != nil {
			t.Fatalf("fault at op %d: reopen on a healthy filesystem: %v", k, err)
		}
		events, err := clean.LoadEvents()
		_ = clean.Close()
		if err != nil {
			t.Fatalf("fault at op %d: load after reopen: %v", k, err)
		}
		if len(events) == 0 || events[0].JobID != "job_committed" {
			t.Fatalf("fault at op %d lost the committed event: %+v", k, events)
		}
		if appendSucceeded && (len(events) != 2 || events[1].JobID != "job_candidate") {
			t.Fatalf("fault at op %d: append reported success but the journal holds %+v", k, events)
		}
	}
	if !sawInjectedAppendError {
		t.Fatal("no fault landed on the append, so the sweep exercised nothing")
	}
}

var errDiskRefuses = errors.New("the test disk refuses")

// refusingDisk is a disk that may refuse a journal's syncs, truncates, or the
// second half of a write.
type refusingDisk struct {
	sync, truncate, tear bool
	// asked counts the syncs and truncates the disk was asked for.
	asked int
}

func (d *refusingDisk) heal() { d.sync, d.truncate, d.tear = false, false, false }

type refusingFile struct {
	afero.File
	disk *refusingDisk
}

func (f refusingFile) Write(p []byte) (int, error) {
	if !f.disk.tear {
		return f.File.Write(p)
	}
	n, err := f.File.Write(p[:len(p)/2])
	return n, errors.Join(err, errDiskRefuses)
}

func (f refusingFile) Truncate(size int64) error {
	f.disk.asked++
	if f.disk.truncate {
		return errDiskRefuses
	}
	return f.File.Truncate(size)
}

func (f refusingFile) Sync() error {
	f.disk.asked++
	if f.disk.sync {
		return errDiskRefuses
	}
	return f.File.Sync()
}

func openOnDisk(t *testing.T, open func(string) (*Store, error), path string) (*Store, *refusingDisk) {
	t.Helper()
	store, err := open(path)
	if err != nil {
		t.Fatalf("open the journal: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	disk := &refusingDisk{}
	store.f = refusingFile{File: store.f, disk: disk}
	return store, disk
}

func requireRefused(t *testing.T, what string, err error) {
	t.Helper()
	if !errors.Is(err, errDiskRefuses) {
		t.Fatalf("%s = %v, want the disk's refusal", what, err)
	}
}

func journalLength(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat the journal: %v", err)
	}
	return info.Size()
}

// A store goes on by itself once a disk that refused an append and its rollback
// is well again. Until then it adds nothing, vouches for nothing, and still
// answers from the records it acknowledged.
func TestStoreGoesOnAfterADiskThatRefusedARollback(t *testing.T) {
	appendOne := func(s *Store) error { return s.Append(noteEvent("refused")) }
	appendTwo := func(s *Store) error {
		return s.AppendBatch([]Event{noteEvent("refused"), noteEvent("refused too")})
	}
	for _, tc := range []struct {
		name  string
		open  func(string) (*Store, error)
		fault refusingDisk
		add   func(*Store) error
	}{
		{"unsynced record", Open, refusingDisk{sync: true}, appendOne},
		{"unsynced batch", Open, refusingDisk{sync: true}, appendTwo},
		{"unsynced record that stays", Open, refusingDisk{sync: true, truncate: true}, appendOne},
		{"unsynced batch that stays", Open, refusingDisk{sync: true, truncate: true}, appendTwo},
		{"torn record that stays", Open, refusingDisk{tear: true, truncate: true}, appendOne},
		{"torn record that stays without syncs", OpenNoSync, refusingDisk{tear: true, truncate: true}, appendOne},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jobs.jsonl")
			store, disk := openOnDisk(t, tc.open, path)
			appendNote(t, store, "first")
			durable := journalLength(t, path)

			*disk = tc.fault
			requireRefused(t, "append on a failing disk", tc.add(store))

			asked := disk.asked
			if records, err := store.Load(); err != nil || len(records) != 1 || records["first"] == nil {
				t.Fatalf("records on a failing disk = %+v, %v, want the first alone", records, err)
			}
			if record, err := store.LoadJob("refused"); err != nil || record != nil {
				t.Fatalf("refused record on a failing disk = %+v, %v, want none", record, err)
			}
			if held, err := store.HasJobEvent(EventJobStarted, "refused", ""); err != nil || held {
				t.Fatalf("journal claims the refused event = %t, %v", held, err)
			}
			if events, err := store.LoadEvents(); err != nil || len(events) != 1 || events[0].JobID != "first" {
				t.Fatalf("events on a failing disk = %+v, %v, want the first alone", events, err)
			}
			boundary, err := store.CommittedJournal(context.Background())
			if err != nil || boundary.Size != durable {
				t.Fatalf("committed journal on a failing disk = %+v, %v, want %d bytes", boundary, err, durable)
			}
			if again, err := store.CommittedJournal(context.Background()); err != nil || again != boundary {
				t.Fatalf("committed journal moved between two reads: %+v, then %+v, %v", boundary, again, err)
			}
			if disk.asked != asked {
				t.Fatalf("reads asked a failing disk for %d changes", disk.asked-asked)
			}

			requireRefused(t, "second append on a failing disk", store.Append(noteEvent("refused")))
			requireRefused(t, "empty batch on a failing disk", store.AppendBatch(nil))
			requireRefused(t, "retirement on a failing disk", store.CheckRetirementReady())

			disk.heal()
			appendNote(t, store, "second")
			if err := store.CheckRetirementReady(); err != nil {
				t.Fatalf("retirement on the healed disk: %v", err)
			}
			requireRisingNumbers(t, path, "first", "second")
			healed, err := store.CommittedJournal(context.Background())
			if err != nil || healed.Size != journalLength(t, path) {
				t.Fatalf("committed journal on the healed disk = %+v, %v, want the whole file", healed, err)
			}
			if records, err := store.Load(); err != nil || len(records) != 2 || records["second"] == nil {
				t.Fatalf("records on the healed disk = %+v, %v, want the first and the second", records, err)
			}
		})
	}
}

// Whoever opens the journal after a store closed takes what it finds for
// records, so Close takes a refused append back. It closes either way.
func TestStoreCloseTakesBackARefusedAppend(t *testing.T) {
	for _, tc := range []struct {
		name string
		heal bool
		want []string
	}{
		{"healed disk", true, []string{"first"}},
		{"failing disk", false, []string{"first", "refused"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jobs.jsonl")
			store, disk := openOnDisk(t, Open, path)
			appendNote(t, store, "first")
			disk.sync, disk.truncate = true, true
			requireRefused(t, "append on a failing disk", store.Append(noteEvent("refused")))
			if tc.heal {
				disk.heal()
			}
			if err := store.Close(); err != nil {
				t.Fatalf("close: %v", err)
			}
			if err := store.Append(noteEvent("late")); !errors.Is(err, ErrStoreClosed) {
				t.Fatalf("append after close = %v, want ErrStoreClosed", err)
			}
			requireRisingNumbers(t, path, tc.want...)
		})
	}
}

// Everyone who writes a journal in this process goes through the store that
// knows which of its bytes were refused.
func TestWithStoreWaitsForTheDiskOfTheOpenStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	store, disk := openOnDisk(t, Open, path)
	appendNote(t, store, "first")
	disk.sync, disk.truncate = true, true
	requireRefused(t, "append on a failing disk", store.Append(noteEvent("refused")))

	add := func(store *Store) error { return store.Append(noteEvent("second")) }
	requireRefused(t, "append beside a store on a failing disk", WithStore(path, add))
	disk.heal()
	if err := WithStore(path, add); err != nil {
		t.Fatalf("append beside a store on a healed disk: %v", err)
	}
	appendNote(t, store, "third")
	requireRisingNumbers(t, path, "first", "second", "third")
}

// A second store opened on the journal reads no refused append the first can
// still take back, and from then on the first cuts nothing the second may hold.
func TestAStoreCutsNothingAnotherStoreHolds(t *testing.T) {
	t.Run("opened on a healed disk", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "jobs.jsonl")
		store, disk := openOnDisk(t, Open, path)
		appendNote(t, store, "first")
		disk.sync, disk.truncate = true, true
		requireRefused(t, "append on a failing disk", store.Append(noteEvent("refused")))
		disk.heal()
		next := openStore(t, path)
		t.Cleanup(func() { _ = next.Close() })
		appendNote(t, next, "second")
		requireRisingNumbers(t, path, "first", "second")
	})
	for _, tc := range []struct {
		name string
		add  []string
	}{
		{"opened on a failing disk", nil},
		{"opened on a failing disk and written", []string{"second"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "jobs.jsonl")
			store, disk := openOnDisk(t, Open, path)
			appendNote(t, store, "first")
			disk.sync, disk.truncate = true, true
			requireRefused(t, "append on a failing disk", store.Append(noteEvent("refused")))
			next := openStore(t, path)
			t.Cleanup(func() { _ = next.Close() })
			for _, jobID := range tc.add {
				appendNote(t, next, jobID)
			}
			disk.heal()
			if err := store.Append(noteEvent("late")); err == nil {
				t.Fatal("a store that lost its journal to another one appended to it")
			}
			if err := store.Close(); err != nil {
				t.Fatalf("close the first store: %v", err)
			}
			requireRisingNumbers(t, path, append([]string{"first", "refused"}, tc.add...)...)
		})
	}
}

// Bytes in place of the refused ones belong to a writer this process does not
// know, and a journal cut below its durable end is not padded back to it.
func TestStoreTakesBackOnlyItsOwnBytes(t *testing.T) {
	refuse := func(t *testing.T) (string, *Store, *refusingDisk, []byte) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "jobs.jsonl")
		store, disk := openOnDisk(t, Open, path)
		appendNote(t, store, "first")
		durable, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		disk.sync, disk.truncate = true, true
		requireRefused(t, "append on a failing disk", store.Append(noteEvent("refused")))
		return path, store, disk, durable
	}
	t.Run("replaced", func(t *testing.T) {
		path, store, disk, durable := refuse(t)
		foreign := append(bytes.Clone(durable), mustEventLine(t, noteEvent("x"), 2)...)
		if err := os.WriteFile(path, foreign, 0o644); err != nil {
			t.Fatal(err)
		}
		disk.heal()
		if err := store.Append(noteEvent("late")); err == nil {
			t.Fatal("appended after another writer's record")
		}
		requireRisingNumbers(t, path, "first", "x")
	})
	t.Run("cut", func(t *testing.T) {
		path, store, disk, _ := refuse(t)
		if err := os.Truncate(path, 0); err != nil {
			t.Fatal(err)
		}
		disk.heal()
		appendNote(t, store, "second")
		if events, err := ReadEvents(path); err != nil || len(events) != 1 || events[0].JobID != "second" {
			t.Fatalf("journal after the cut = %+v, %v, want the second record alone", events, err)
		}
	})
}

func TestTrimLineTerminator_CarriageReturn(t *testing.T) {
	if got := string(trimLineTerminator([]byte("hello\r\n"))); got != "hello" {
		t.Errorf("trimLineTerminator(hello\\r\\n) = %q, want %q", got, "hello")
	}
	if got := string(trimLineTerminator([]byte("world\n"))); got != "world" {
		t.Errorf("trimLineTerminator(world\\n) = %q, want %q", got, "world")
	}
}

func TestAdvanceCursorLocked_UnterminatedLine(t *testing.T) {
	fs := afero.NewMemMapFs()
	path := "/jobs/jobs.jsonl"
	complete := `{"kind":"job_started","seq":1,"job_id":"j1","type":"shell"}` + "\n"
	partial := `{"kind":"job_finished","seq":2,"job_id":"j1","status":"completed"}`
	if err := afero.WriteFile(fs, path, []byte(complete+partial), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Store{fs: fs, path: path}
	tail, err := s.advanceCursorLocked()
	if err != nil {
		t.Fatalf("advanceCursorLocked: %v", err)
	}
	if len(tail) != 1 || tail[0].JobID != "j1" || tail[0].Kind != EventJobFinished {
		t.Fatalf("tail = %+v, want single job_finished j1", tail)
	}
	if got := s.cursor.folds.jobs["j1"]; got == nil || got.Status != StatusRunning {
		t.Errorf("folded job = %+v, want the complete line's running start", got)
	}
}

func TestAdvanceCursorLocked_NonexistentFile(t *testing.T) {
	s := &Store{fs: afero.NewMemMapFs(), path: "/nonexistent/jobs.jsonl"}
	if tail, err := s.advanceCursorLocked(); err != nil || tail != nil {
		t.Fatalf("advanceCursorLocked on nonexistent file = (%v, %v), want (nil, nil)", tail, err)
	}
}

func TestAppendJournalLine_KeepsTerminatorsAndGrowsPastTheReadBuffer(t *testing.T) {
	wide := strings.Repeat("w", 100)
	reader := bufio.NewReaderSize(strings.NewReader("a\n"+wide+"\npartial"), 16)
	var got []string
	var buf []byte
	for {
		var err error
		buf, err = appendJournalLine(reader, buf[:0])
		if len(buf) > 0 {
			got = append(got, string(buf))
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("appendJournalLine: %v", err)
		}
	}
	want := []string{"a\n", wide + "\n", "partial"}
	if !slices.Equal(got, want) {
		t.Fatalf("lines = %q, want %q", got, want)
	}
}
