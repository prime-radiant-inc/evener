package jobstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/identifier"
)

func TestReadEvents_RoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []Event{
		{Kind: EventWatchRegistered, WatchID: "w1", Watch: &WatchEvent{Generation: "g1", OwnerSessionID: "o", VisibleSessionID: "v", Target: "job:x", ConfigHash: "h"}},
		{Kind: EventWatchSendPending, WatchID: "w1", WatchSend: &WatchSendState{Key: WatchSendKey{WatchID: "w1"}, DeliveryID: "d1", UpdateSeq: 1}},
		{Kind: EventWatchSendDelivered, WatchID: "w1", WatchSend: &WatchSendState{Key: WatchSendKey{WatchID: "w1"}, DeliveryID: "d1", UpdateSeq: 1}},
	}
	for _, e := range want {
		if err := st.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	got, err := ReadEvents(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(want) {
		t.Fatalf("ReadEvents got %d events, want %d", len(got), len(want))
	}
	for i := range got {
		if got[i].Kind != want[i].Kind {
			t.Errorf("event %d kind = %q, want %q", i, got[i].Kind, want[i].Kind)
		}
	}
	// The real folds run over the read-back events.
	if w := FoldWatches(got); w["w1"] == nil || w["w1"].Generation != "g1" {
		t.Errorf("FoldWatches over ReadEvents lost the watch registration")
	}
}

func TestReadEvents_Missing(t *testing.T) {
	got, err := ReadEvents(filepath.Join(t.TempDir(), "nope.jsonl"))
	if err != nil {
		t.Fatalf("missing file should not error: %v", err)
	}
	if got != nil {
		t.Errorf("missing file should yield nil events, got %d", len(got))
	}
}

func TestReadEvents_TolerateTrailingPartial(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	content := `{"kind":"watch_registered","seq":1,"job_id":"","watch_id":"w1","watch":{"generation":"g1"}}` + "\n" +
		`{"kind":"watch_send_pending","seq":2,` // truncated trailing line, no newline
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := ReadEvents(path)
	if err != nil {
		t.Fatalf("trailing partial should be tolerated: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d events, want 1 (partial trailing skipped)", len(got))
	}
}

func TestReadEvents_ErrorsOnDefinitiveTrailingCorruption(t *testing.T) {
	for _, trailing := range []string{
		"not-json",
		`{"kind":}`,
		`{"seq":1e2x`,
		`{"resumable":trx`,
		`{"resumable":tru `,
		`{"seq":1e `,
	} {
		t.Run(trailing, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "jobs.jsonl")
			content := `{"kind":"job_started","seq":1,"job_id":"job_A"}` + "\n" + trailing
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := ReadEvents(path); err == nil {
				t.Fatalf("definitively malformed trailing record %q was tolerated", trailing)
			}
		})
	}
}

func TestReadEvents_ErrorsOnNewlineTerminatedTrailingCorruption(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	content := `{"kind":"job_started","seq":1,"job_id":"job_A"}` + "\n" + `{"kind":"job_finished"` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadEvents(path); err == nil {
		t.Fatal("newline-terminated trailing corruption was tolerated")
	}
}

func TestReadEvents_ErrorsOnMidFileCorruption(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	content := `{"kind":"watch_registered","seq":1}` + "\n" + `NOT JSON` + "\n" + `{"kind":"watch_cleared","seq":3}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadEvents(path); err == nil {
		t.Fatal("a malformed non-trailing line should error")
	}
}

// writeScanEvents writes n newline-delimited events built by line to path,
// for tests that need a journal larger than the few hand-written lines above.
func writeScanEvents(t *testing.T, path string, n int, line func(i int) Event) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for i := range n {
		if err := enc.Encode(line(i)); err != nil {
			t.Fatal(err)
		}
	}
}

// appendScanEvents appends count more lines to an existing file written by
// writeScanEvents, indexed startIndex..startIndex+count-1 via the same line
// callback shape, so incrementality tests can grow a journal after an
// earlier scan already ran against it.
func appendScanEvents(t *testing.T, path string, startIndex, count int, line func(i int) Event) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	enc := json.NewEncoder(f)
	for i := startIndex; i < startIndex+count; i++ {
		if err := enc.Encode(line(i)); err != nil {
			t.Fatal(err)
		}
	}
}

func TestScanEvents_WithinLimitsDecodesNormally(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	writeScanEvents(t, path, 5, func(i int) Event {
		return Event{Kind: EventWatchRegistered, Seq: int64(i + 1), WatchID: fmt.Sprintf("w%d", i)}
	})

	events, err := ScanEvents(context.Background(), path, ScanLimits{MaxBytes: 1 << 20, MaxEvents: 100})
	if err != nil {
		t.Fatalf("ScanEvents: %v", err)
	}
	if len(events) != 5 {
		t.Fatalf("got %d events, want 5", len(events))
	}
}

// TestScanEventsFromLargeBufferReadsFewTimes pins the scan's read
// granularity: one underlying read per 64 KiB, not one per bufio's 4 KiB
// default.
// Not parallel: overrides the scan open seam.
func TestScanEventsFromLargeBufferReadsFewTimes(t *testing.T) {
	origOpen := openScanEventsFile
	var counting *agenttest.CountingReadSeekCloser
	openScanEventsFile = func(path string) (io.ReadSeekCloser, error) {
		file, err := origOpen(path)
		if err != nil {
			return nil, err
		}
		counting = &agenttest.CountingReadSeekCloser{ReadSeekCloser: file}
		return counting, nil
	}
	t.Cleanup(func() { openScanEventsFile = origOpen })

	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	const eventCount = 400
	writeScanEvents(t, path, eventCount, func(i int) Event {
		return Event{Kind: EventJobStarted, Seq: int64(i + 1), JobID: fmt.Sprintf("job_%04d", i), Type: JobShell, Command: strings.Repeat("c", 250), OwnerSessionID: "owner", VisibleToSession: "owner"}
	})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	events, _, err := ScanEventsFrom(context.Background(), path, 0, ScanLimits{})
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != eventCount {
		t.Fatalf("decoded %d events, want %d — the scan must read the whole journal", len(events), eventCount)
	}
	wantReads := int((info.Size() + 64*1024 - 1) / (64 * 1024))
	// The slack covers the EOF probe that ends every scan plus at most one
	// fill stranded by a line boundary; a 4 KiB regression still pays
	// dozens of reads over this bound.
	if counting == nil {
		t.Fatal("scan open seam was never called, so no read could be counted")
	}
	if counting.Reads > wantReads+2 {
		t.Fatalf("scan read the %d byte journal with %d underlying reads; a 64 KiB buffer pays about %d", info.Size(), counting.Reads, wantReads)
	}
}

// TestScanEvents_ChecksCancellationBetweenRecords verifies a large-journal
// scan checks ctx between records, not just once per file, so a canceled
// request stops before decoding the rest of a large journal.
func TestScanEvents_ChecksCancellationBetweenRecords(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	const total = 500
	writeScanEvents(t, path, total, func(i int) Event {
		return Event{Kind: EventWatchRegistered, Seq: int64(i + 1), WatchID: fmt.Sprintf("w%d", i)}
	})

	ctx := &agenttest.CountdownContext{Context: context.Background(), Allow: 10}
	events, err := ScanEvents(ctx, path, ScanLimits{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ScanEvents error = %v, want context.Canceled", err)
	}
	if len(events) >= total {
		t.Fatalf("ScanEvents decoded all %d events despite cancellation, got %d", total, len(events))
	}
}

// TestScanEvents_ManyNonJobEventsExceedEventLimit verifies the raw event
// ceiling counts non-job lifecycle events (notify/watch) too, not only
// job_started/job_finished records: journals include lines that consume
// scan work but produce no job row.
func TestScanEvents_ManyNonJobEventsExceedEventLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	writeScanEvents(t, path, 50, func(i int) Event {
		return Event{Kind: EventWatchSendPending, Seq: int64(i + 1), WatchID: fmt.Sprintf("w%d", i)}
	})

	_, err := ScanEvents(context.Background(), path, ScanLimits{MaxEvents: 10})
	if !errors.Is(err, ErrScanLimitExceeded) {
		t.Fatalf("ScanEvents error = %v, want ErrScanLimitExceeded", err)
	}
}

// TestScanEvents_CancellationTakesPriorityOverCoincidentEventLimit is the
// MaxEvents counterpart of the byte-limit priority test above: the same
// coincidence risk applies to the event-count check. With MaxEvents=1, the
// limit fires on line 2's iteration (line 1 fits, incrementing len(events)
// to 1; line 2's check then sees len(events)>=MaxEvents) — two top-of-loop
// ctx checks (line 1's and line 2's) must see nil before the third call, the
// one guarding the limit-triggered return itself, is the one that reports
// canceled.
func TestScanEvents_CancellationTakesPriorityOverCoincidentEventLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	writeScanEvents(t, path, 5, func(i int) Event {
		return Event{Kind: EventWatchSendPending, Seq: int64(i + 1), WatchID: fmt.Sprintf("w%d", i)}
	})
	ctx := &agenttest.CountdownContext{Context: context.Background(), Allow: 2}

	_, err := ScanEvents(ctx, path, ScanLimits{MaxEvents: 1})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ScanEvents error = %v, want context.Canceled (not ErrScanLimitExceeded) when cancellation coincides with the event limit", err)
	}
}

// TestScanEvents_MaxEventsReturnsPartialEventsAlongsideError covers the
// degrade-to-partial contract a caller needs to truncate gracefully instead
// of hard-failing: when MaxEvents is hit, ScanEvents returns both the
// successfully decoded prefix AND ErrScanLimitExceeded, so a caller that
// understands this specific error can keep what was read rather than
// discarding it. (Callers that don't recognize the error still fail safe:
// checking err first, as every existing caller does, ignores the events.)
func TestScanEvents_MaxEventsReturnsPartialEventsAlongsideError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	writeScanEvents(t, path, 50, func(i int) Event {
		return Event{Kind: EventWatchRegistered, Seq: int64(i + 1), WatchID: fmt.Sprintf("w%d", i)}
	})

	events, err := ScanEvents(context.Background(), path, ScanLimits{MaxEvents: 10})
	if !errors.Is(err, ErrScanLimitExceeded) {
		t.Fatalf("ScanEvents error = %v, want ErrScanLimitExceeded", err)
	}
	if len(events) != 10 {
		t.Fatalf("got %d partial events, want exactly the 10 decoded before the limit fired", len(events))
	}
	for i, e := range events {
		if e.WatchID != fmt.Sprintf("w%d", i) {
			t.Fatalf("partial events out of order: event %d = %+v", i, e)
		}
	}
}

// TestScanEvents_StopsBeforeReadingOnceEventBudgetExhausted verifies
// MaxEvents is checked before linecap.ReadLine buffers the next line, not
// just before decoding it: otherwise a MaxEvents-only scan could pay the
// cost of buffering an oversized next line only to discover, afterward,
// that the event budget was already spent.
//
// A line that exceeds MaxLineBytes gives an unambiguous, black-box-
// observable signal either way: if ScanEvents ever attempts to read it,
// linecap.ReadLine reports ErrTooLong; if the budget check correctly runs
// first, that read is never attempted and ScanEvents reports
// ErrScanLimitExceeded instead.
func TestScanEvents_StopsBeforeReadingOnceEventBudgetExhausted(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	firstEvent := Event{Kind: EventWatchRegistered, Seq: 1, WatchID: "w0"}
	// maxLineBytes is sized relative to the first event's own encoding
	// (not a fixed guess): Event's base fields already exceed a small
	// fixed constant on their own, which would reject the FIRST
	// (legitimate) line instead of exercising line 2 at all.
	firstEncoded, err := json.Marshal(firstEvent)
	if err != nil {
		t.Fatal(err)
	}
	maxLineBytes := len(firstEncoded) + 20
	writeScanEvents(t, path, 2, func(i int) Event {
		if i == 0 {
			return firstEvent
		}
		// Well-formed JSON but far longer than the MaxLineBytes set below --
		// must never even be attempted, let alone actually exceed it.
		return Event{Kind: EventWatchRegistered, Seq: 2, WatchID: "w1", Description: strings.Repeat("x", maxLineBytes*4)}
	})

	_, err = ScanEvents(context.Background(), path, ScanLimits{MaxEvents: 1, MaxLineBytes: int64(maxLineBytes)})
	if errors.Is(err, ErrLineTooLong) {
		t.Fatalf("ScanEvents error = %v (ErrLineTooLong) -- line 2 was read at all despite the event budget already being spent before it", err)
	}
	if !errors.Is(err, ErrScanLimitExceeded) {
		t.Fatalf("ScanEvents error = %v, want ErrScanLimitExceeded", err)
	}
}

// TestScanEvents_MaxBytesReturnsPartialEventsAlongsideError is the byte-
// ceiling counterpart: events decoded before the byte limit fired are still
// returned alongside the error.
func TestScanEvents_MaxBytesReturnsPartialEventsAlongsideError(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	writeScanEvents(t, path, 200, func(i int) Event {
		return Event{Kind: EventWatchRegistered, Seq: int64(i + 1), WatchID: fmt.Sprintf("w%d", i)}
	})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	events, err := ScanEvents(context.Background(), path, ScanLimits{MaxBytes: info.Size() / 2})
	if !errors.Is(err, ErrScanLimitExceeded) {
		t.Fatalf("ScanEvents error = %v, want ErrScanLimitExceeded", err)
	}
	if len(events) == 0 || len(events) >= 200 {
		t.Fatalf("got %d partial events, want a nonzero prefix short of the full 200", len(events))
	}
}

// TestScanEvents_CancellationTakesPriorityOverCoincidentByteLimit verifies
// that when ctx is canceled during a read whose chunk ALSO happens to push
// totalBytes past MaxBytes, cancellation still wins: the next iteration's
// top-of-loop ctx.Err() check never gets a chance to run, so a second ctx
// check right at the byte-limit return itself is what catches it — without
// that, ScanEvents would return ErrScanLimitExceeded, silently swallowing
// the fact that the caller had already asked to stop.
func TestScanEvents_CancellationTakesPriorityOverCoincidentByteLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	event := func(i int) Event {
		return Event{Kind: EventWatchRegistered, Seq: int64(i + 1), WatchID: fmt.Sprintf("w%d", i)}
	}
	// MaxBytes set to exactly line 1's size: line 1 fits (totalBytes ==
	// MaxBytes, not over), so the limit fires on line 2's byte check —
	// deterministically, not by guessing a fraction of the whole file's size.
	writeScanEvents(t, path, 1, event)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	oneLineSize := info.Size()
	writeScanEvents(t, path, 5, event)
	// allow:2 lets exactly two ctx.Err() calls through as nil — the
	// top-of-iteration checks for lines 1 and 2 — then reports canceled on
	// every call after, including a check placed right before the
	// byte-limit return on line 2's iteration.
	ctx := &agenttest.CountdownContext{Context: context.Background(), Allow: 2}

	_, err = ScanEvents(ctx, path, ScanLimits{MaxBytes: oneLineSize})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("ScanEvents error = %v, want context.Canceled (not ErrScanLimitExceeded) when cancellation coincides with the byte limit", err)
	}
}

// TestScanEvents_RefusesRawByteLimit covers the raw-limit-refusal acceptance
// test: a journal over the byte ceiling is refused before being retained.
func TestScanEvents_RefusesRawByteLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	writeScanEvents(t, path, 200, func(i int) Event {
		return Event{Kind: EventWatchRegistered, Seq: int64(i + 1), WatchID: fmt.Sprintf("w%d", i)}
	})
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	_, err = ScanEvents(context.Background(), path, ScanLimits{MaxBytes: info.Size() / 2})
	if !errors.Is(err, ErrScanLimitExceeded) {
		t.Fatalf("ScanEvents error = %v, want ErrScanLimitExceeded", err)
	}
}

// TestScanEvents_RefusesSingleOversizedUnterminatedLine covers the
// unterminated-final-chunk path specifically: a single line with no trailing
// newline at all, longer than MaxLineBytes, must be refused rather than
// tolerated as an in-flight partial write. This is MaxLineBytes'
// responsibility, not MaxBytes': MaxBytes is not a truncating per-file
// ceiling (a legitimate large journal must fold in full, not get cut off),
// but a single pathological line is still corruption, not Tuesday, so it
// keeps its own independent, always-on cap.
func TestScanEvents_RefusesSingleOversizedUnterminatedLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	// One line, no trailing newline, far longer than the line cap below.
	content := []byte(`{"kind":"watch_registered","seq":1,"watch_id":"` + strings.Repeat("w", 5_000_000) + `"}`)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := ScanEvents(context.Background(), path, ScanLimits{MaxLineBytes: 100})
	if !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("ScanEvents error = %v, want ErrLineTooLong", err)
	}
}

// TestScanEvents_RefusesOversizedTerminatedLineViaMaxLineBytes covers the
// terminated-line path for the same cap: MaxLineBytes refuses a single
// pathological line even when it IS newline-terminated (not just an
// in-flight partial write), and independently of any MaxBytes setting.
func TestScanEvents_RefusesOversizedTerminatedLineViaMaxLineBytes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	content := []byte(`{"kind":"watch_registered","seq":1,"watch_id":"` + strings.Repeat("w", 5_000_000) + `"}` + "\n")
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := ScanEvents(context.Background(), path, ScanLimits{MaxLineBytes: 100})
	if !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("ScanEvents error = %v, want ErrLineTooLong", err)
	}
}

// TestScanEvents_DefaultAdmitsMultiMegabyteEvents pins the default scan to
// this journal's own record shape: a job event's strings come from tool
// arguments (raw payload capped at 2 MiB before JSON decoding) and its
// structured result at 1 MiB, so a legitimate line is megabytes wide.
func TestScanEvents_DefaultAdmitsMultiMegabyteEvents(t *testing.T) {
	dir := t.TempDir()
	legitimate := filepath.Join(dir, "legitimate.jsonl")
	writeScanEvents(t, legitimate, 1, func(int) Event {
		return Event{Kind: EventJobStarted, JobID: "job_legitimate", Command: strings.Repeat("c", 3<<20)}
	})
	events, err := ScanEvents(context.Background(), legitimate, ScanLimits{})
	if err != nil {
		t.Fatalf("ScanEvents over a legitimate multi-megabyte event: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want the one legitimate event", len(events))
	}
}

// TestScanEventsFrom_ReadsOnlyTheDeltaSinceOffset is the incrementality
// contract ScanEventsFrom exists for: given the offset ScanEventsFrom
// reported after an earlier call, a later call starting there must decode
// ONLY the events appended since — not re-decode anything already seen —
// and the offset it returns must land exactly at the new end of file.
func TestScanEventsFrom_ReadsOnlyTheDeltaSinceOffset(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	writeScanEvents(t, path, 3, func(i int) Event {
		return Event{Kind: EventWatchRegistered, Seq: int64(i + 1), WatchID: fmt.Sprintf("w%d", i)}
	})

	first, firstOffset, err := ScanEventsFrom(context.Background(), path, 0, ScanLimits{})
	if err != nil {
		t.Fatalf("first ScanEventsFrom: %v", err)
	}
	if len(first) != 3 {
		t.Fatalf("first scan got %d events, want 3", len(first))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if firstOffset != info.Size() {
		t.Fatalf("firstOffset = %d, want the file's full size %d (a clean file with no torn tail)", firstOffset, info.Size())
	}

	appendScanEvents(t, path, 3, 2, func(i int) Event {
		return Event{Kind: EventWatchRegistered, Seq: int64(i + 1), WatchID: fmt.Sprintf("w%d", i)}
	})

	second, secondOffset, err := ScanEventsFrom(context.Background(), path, firstOffset, ScanLimits{})
	if err != nil {
		t.Fatalf("second ScanEventsFrom: %v", err)
	}
	if len(second) != 2 {
		t.Fatalf("second scan got %d events, want exactly the 2 appended since firstOffset, not all 5", len(second))
	}
	if second[0].WatchID != "w3" || second[1].WatchID != "w4" {
		t.Fatalf("second scan events = %+v, want w3 then w4", second)
	}
	info2, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if secondOffset != info2.Size() {
		t.Fatalf("secondOffset = %d, want the file's new full size %d", secondOffset, info2.Size())
	}
}

// TestScanEventsFrom_ToleratesUnterminatedTrailingLineAcrossOffsets proves
// the offset-tracking discipline that makes repeated ScanEventsFrom calls
// safe against an in-flight write: the returned offset never advances past
// an unterminated final line, so a LATER call from that same offset picks
// the same content back up once it is completed, rather than silently
// skipping or duplicating it.
func TestScanEventsFrom_ToleratesUnterminatedTrailingLineAcrossOffsets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	complete := []byte(`{"kind":"watch_registered","seq":1,"watch_id":"w0"}` + "\n")
	if err := os.WriteFile(path, complete, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"kind":"watch_registered","seq":2,"watch_id":"w1"`); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	events, offset, err := ScanEventsFrom(context.Background(), path, 0, ScanLimits{})
	if err != nil {
		t.Fatalf("ScanEventsFrom: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1 (the torn trailing line contributes none)", len(events))
	}
	if offset != int64(len(complete)) {
		t.Fatalf("offset = %d, want %d (just past the one complete line, not into the torn tail)", offset, len(complete))
	}

	// Finish the second event and append a third.
	f2, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f2.WriteString(`}` + "\n" + `{"kind":"watch_registered","seq":3,"watch_id":"w2"}` + "\n"); err != nil {
		_ = f2.Close()
		t.Fatal(err)
	}
	if err := f2.Close(); err != nil {
		t.Fatal(err)
	}

	more, _, err := ScanEventsFrom(context.Background(), path, offset, ScanLimits{})
	if err != nil {
		t.Fatalf("second ScanEventsFrom: %v", err)
	}
	if len(more) != 2 || more[0].WatchID != "w1" || more[1].WatchID != "w2" {
		t.Fatalf("second scan events = %+v, want w1 (now complete) then w2 -- resuming from offset must not have skipped the completed line", more)
	}
}

// TestScanEventsFrom_UnterminatedButCompleteJSONLineIsNotDuplicatedAcrossOffsets
// verifies that an unterminated final line whose JSON payload is
// nonetheless COMPLETE and valid (an in-flight write caught after flushing
// the payload but before its trailing newline) is both included in events
// AND has offset advanced past it, keeping the two consistent. Excluding
// such a line instead of including it is not a viable alternative: ReadEvents
// and Store's own reopen recovery both treat a complete-but-unterminated
// trailing record as recoverable (see FuzzTask8OutputRecovery's mode-0 seed,
// jobstore/fuzz_test.go), so offset must stay
// consistent with events -- covering exactly what got included, nothing
// more -- so a later incremental call resuming from that offset sees only
// what comes after this line, never re-decoding it for a caller that
// folds the new delta onto what it already holds (extendHistoricalJobFold's
// exact shape). This is the sibling of
// TestScanEventsFrom_ToleratesUnterminatedTrailingLineAcrossOffsets, which
// only exercises a SYNTACTICALLY INCOMPLETE trailing line -- a
// complete-but-unterminated line takes a different path through
// ScanEventsFrom (json.Unmarshal succeeds) that test never reaches.
func TestScanEventsFrom_UnterminatedButCompleteJSONLineIsNotDuplicatedAcrossOffsets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	complete := []byte(`{"kind":"watch_registered","seq":1,"watch_id":"w0"}` + "\n")
	if err := os.WriteFile(path, complete, 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Complete, valid JSON -- unlike the sibling test's deliberately
	// unclosed object -- just missing the trailing newline.
	secondNoNewline := `{"kind":"watch_registered","seq":2,"watch_id":"w1"}`
	if _, err := f.WriteString(secondNoNewline); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	events, offset, err := ScanEventsFrom(context.Background(), path, 0, ScanLimits{})
	if err != nil {
		t.Fatalf("ScanEventsFrom: %v", err)
	}
	if len(events) != 2 || events[0].WatchID != "w0" || events[1].WatchID != "w1" {
		t.Fatalf("events = %+v, want w0 then w1 -- a complete decode is included even before its newline lands", events)
	}
	wantOffset := int64(len(complete) + len(secondNoNewline))
	if offset != wantOffset {
		t.Fatalf("offset = %d, want %d (past the complete-but-unterminated line too, exactly its consumed bytes)", offset, wantOffset)
	}

	// The newline lands, completing the second line for real, and a third
	// event follows it.
	f2, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f2.WriteString("\n" + `{"kind":"watch_registered","seq":3,"watch_id":"w2"}` + "\n"); err != nil {
		_ = f2.Close()
		t.Fatal(err)
	}
	if err := f2.Close(); err != nil {
		t.Fatal(err)
	}

	delta, _, err := ScanEventsFrom(context.Background(), path, offset, ScanLimits{})
	if err != nil {
		t.Fatalf("ScanEventsFrom (resumed): %v", err)
	}
	if len(delta) != 1 {
		t.Fatalf("got %d delta events, want exactly 1 (seq 3 only -- seq 2 already returned by the first call, must not repeat): %+v", len(delta), delta)
	}
	if delta[0].WatchID != "w2" {
		t.Fatalf("delta = %+v, want w2", delta)
	}
	seen := map[string]int{}
	for _, e := range append(append([]Event{}, events...), delta...) {
		seen[e.WatchID]++
	}
	for id, count := range seen {
		if count != 1 {
			t.Fatalf("event %q appeared %d times across the two calls combined, want exactly 1", id, count)
		}
	}
}

// TestScanEvents_IsScanEventsFromAtOffsetZero pins ScanEvents as a thin
// wrapper: identical behavior to calling ScanEventsFrom with fromOffset 0
// and discarding the returned offset.
func TestScanEvents_IsScanEventsFromAtOffsetZero(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	writeScanEvents(t, path, 4, func(i int) Event {
		return Event{Kind: EventWatchRegistered, Seq: int64(i + 1), WatchID: fmt.Sprintf("w%d", i)}
	})

	viaWrapper, err := ScanEvents(context.Background(), path, ScanLimits{})
	if err != nil {
		t.Fatalf("ScanEvents: %v", err)
	}
	viaFrom, _, err := ScanEventsFrom(context.Background(), path, 0, ScanLimits{})
	if err != nil {
		t.Fatalf("ScanEventsFrom: %v", err)
	}
	if len(viaWrapper) != len(viaFrom) {
		t.Fatalf("ScanEvents returned %d events, ScanEventsFrom(0) returned %d, want equal", len(viaWrapper), len(viaFrom))
	}
	for i := range viaWrapper {
		if viaWrapper[i] != viaFrom[i] {
			t.Fatalf("event %d differs: ScanEvents=%+v ScanEventsFrom=%+v", i, viaWrapper[i], viaFrom[i])
		}
	}
}

// TestScanEvents_DefaultLineCapAdmitsEscapedToolArguments: a legitimate tool
// argument's raw bytes are capped before decoding, but the journal re-encodes
// them, and JSON escaping expands <, >, and & up to 6x. The default cap must
// admit that encoded form or a legal event is refused and the session's jobs
// degrade.
func TestScanEvents_DefaultLineCapAdmitsEscapedToolArguments(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	event := Event{
		Kind:    EventJobStarted,
		Seq:     1,
		JobID:   "job-dense-argument",
		Command: strings.Repeat("&", tool.MaxToolArgumentBytes),
	}
	writeScanEvents(t, path, 1, func(int) Event { return event })
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() <= 8<<20 {
		t.Fatalf("encoded event = %d bytes, want more than the old 8 MiB cap: the fixture lost its escaping", info.Size())
	}
	events, err := ScanEvents(context.Background(), path, ScanLimits{})
	if err != nil {
		t.Fatalf("ScanEvents refused a legitimate %d-byte event: %v", info.Size(), err)
	}
	if len(events) != 1 || events[0].Command != event.Command {
		t.Fatalf("scanned events = %d, want the one dense-argument event intact", len(events))
	}
}

// TestScanEvents_DefaultAdmitsAWideUnterminatedTail covers the default scan on
// the torn-tail path: a complete record whose newline has not landed yet is
// read however wide it is.
func TestScanEvents_DefaultAdmitsAWideUnterminatedTail(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	appendUnterminatedLine(t, path, `{"kind":"job_started","seq":1,"job_id":"`, largeJournalCommand, `"}`)
	events, err := ScanEvents(context.Background(), path, ScanLimits{})
	if err != nil {
		t.Fatalf("ScanEvents over a wide unterminated tail: %v", err)
	}
	if len(events) != 1 || len(events[0].JobID) != largeJournalCommand {
		t.Fatalf("ScanEvents returned %d events, want the one wide record intact", len(events))
	}
}

func diagTime() time.Time {
	return time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
}

// TestScanEventsWithDiagnostics_OpenFailureIsNotCorruption pins the difference
// between "these bytes are damaged" and "these bytes could not be reached".
// Corrupt is what a caller reports as journal_scan_incomplete, which tells a
// client the history stopped at a bad line and the prefix is all that survives.
// An open or read failure establishes nothing about the bytes, and saying the
// journal is corrupt would describe damage nobody observed — while also hiding
// the real fact, which is that the journal could not be consulted.
//
// Not parallel: overrides the scan open seam.
func TestScanEventsWithDiagnostics_OpenFailureIsNotCorruption(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	if err := os.WriteFile(path, []byte(`{"kind":"job_started","seq":1,"job_id":"job_A"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	origOpen := openScanEventsFile
	openScanEventsFile = func(string) (io.ReadSeekCloser, error) {
		return nil, errors.New("permission denied")
	}
	t.Cleanup(func() { openScanEventsFile = origOpen })

	events, diagnostics, err := ScanEventsWithDiagnostics(context.Background(), path, ScanLimits{})
	if err == nil {
		t.Fatal("err = nil, want the open failure reported")
	}
	if len(events) != 0 {
		t.Fatalf("got %d events, want none: no scan happened", len(events))
	}
	if diagnostics.Corrupt {
		t.Fatal("ReadDiagnostics.Corrupt = true for a journal that could not be OPENED: " +
			"nothing was read, so nothing about the bytes is known")
	}
	if diagnostics.TornTail {
		t.Fatal("ReadDiagnostics.TornTail = true for a journal that could not be opened")
	}
}

// TestScanEventsWithDiagnostics_CorruptJournalIsClassified pins the other side:
// a line that will not decode IS damage to the bytes, and the caller has to be
// able to tell it from the open failure above, because the two produce different
// wire diagnostics and the client acts on them differently.
func TestScanEventsWithDiagnostics_CorruptJournalIsClassified(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	content := `{"kind":"job_started","seq":1,"job_id":"job_A","type":"shell"}` + "\n" + "{this is not json}\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	events, diagnostics, err := ScanEventsWithDiagnostics(context.Background(), path, ScanLimits{})
	if err == nil {
		t.Fatal("err = nil, want the malformed line reported")
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want the decoded prefix returned alongside the error", len(events))
	}
	if !diagnostics.Corrupt {
		t.Fatal("ReadDiagnostics.Corrupt = false for a journal whose line will not decode: " +
			"the caller cannot report the damage it just found")
	}
}

// TestScanEventsWithDiagnostics_LineTooLongIsNotCorruption: a line over a
// CALLER's MaxLineBytes is not observed journal damage. The cap is the bound
// the caller asked for, and the same bytes decode under the default scan, so
// reporting Corrupt would describe damage nobody saw and would mark every
// journal with one long legitimate record as corrupt for that caller alone.
// ErrLineTooLong carries the over-cap condition, and the result stays empty.
func TestScanEventsWithDiagnostics_LineTooLongIsNotCorruption(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 4096)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// The same bytes reach the decoder when no caller cap binds: this is the
	// contrast that makes Corrupt wrong. The line is not JSON, so the default
	// scan fails at the decode — but it never calls the line over-cap.
	if _, _, defaultErr := ScanEventsWithDiagnostics(context.Background(), path, ScanLimits{}); errors.Is(defaultErr, ErrLineTooLong) {
		t.Fatalf("default scan error = %v, want the line to reach the decoder rather than be called over-cap", defaultErr)
	}

	events, diagnostics, err := ScanEventsWithDiagnostics(context.Background(), path, ScanLimits{MaxLineBytes: 128})
	if !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("err = %v, want ErrLineTooLong", err)
	}
	if diagnostics.Corrupt {
		t.Fatal("ReadDiagnostics.Corrupt = true for a line over the caller's MaxLineBytes: " +
			"the cap is the caller's bound, not evidence that the bytes are damaged")
	}
	if len(events) != 0 {
		t.Fatalf("got %d events, want none: an over-cap line has no safe partial result", len(events))
	}
}

// TestScanEventsWithDiagnostics_ReportsTornTail is the integrity-contract test
// for a job journal: the torn trailing append ReadEvents has always tolerated
// must be REPORTED, not silently dropped. It mirrors
// delegatestore.ReadDiagnostics{TornTail}, which is what makes retained job and
// delegate history answer the same question the same way.
func TestScanEventsWithDiagnostics_ReportsTornTail(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	content := `{"kind":"job_started","seq":1,"job_id":"job_A","type":"shell"}` + "\n" +
		`{"kind":"job_finished","seq":2,` // truncated trailing line, no newline
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	events, diagnostics, err := ScanEventsWithDiagnostics(context.Background(), path, ScanLimits{})
	if err != nil {
		t.Fatalf("a torn trailing append must stay tolerated: %v", err)
	}
	if _, err := FoldCheckedOrdered(events); err != nil {
		t.Fatalf("the events before a torn tail must still fold: %v", err)
	}
	if !diagnostics.TornTail {
		t.Fatal("ReadDiagnostics.TornTail = false, want true for an unterminated incomplete trailing event")
	}
	if len(events) != 1 {
		t.Fatalf("got %d events, want 1 (the torn trailing event is excluded)", len(events))
	}
}

// TestScanEventsWithDiagnostics_CleanJournalHasNoTornTail: a journal that ends
// on a completed record reports nothing, so a caller cannot learn to ignore the
// diagnostic as always-on.
func TestScanEventsWithDiagnostics_CleanJournalHasNoTornTail(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	content := `{"kind":"job_started","seq":1,"job_id":"job_A","type":"shell"}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	_, diagnostics, err := ScanEventsWithDiagnostics(context.Background(), path, ScanLimits{})
	if err != nil {
		t.Fatalf("ScanEventsWithDiagnostics: %v", err)
	}
	if diagnostics.TornTail {
		t.Fatal("ReadDiagnostics.TornTail = true for a journal ending on a complete record")
	}
}

// TestScanEventsWithDiagnostics_BlankTailIsNotTorn: bytes the writer cannot
// have started an event with are not a half-written event. The job journal
// writer begins every record with a JSON object, so a trailing newline-less run
// of spaces or tabs is not the beginning of the next record — it is the gap
// before one. Calling it torn would report a durable-looking interruption to a
// journal that is whole and still appendable, and callers act on the
// distinction: a torn tail means "the finish may be missing", a clean boundary
// means "an append would land on the next read".
func TestScanEventsWithDiagnostics_BlankTailIsNotTorn(t *testing.T) {
	t.Parallel()
	for name, tail := range map[string]string{
		"spaces": "   ",
		"tabs":   "\t\t",
		"mixed":  " \t ",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "jobs.jsonl")
			content := `{"kind":"job_started","seq":1,"job_id":"job_A","type":"shell"}` + "\n" + tail
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}

			events, diagnostics, err := ScanEventsWithDiagnostics(context.Background(), path, ScanLimits{})
			if err != nil {
				t.Fatalf("ScanEventsWithDiagnostics: %v", err)
			}
			if diagnostics.TornTail {
				t.Fatalf("ReadDiagnostics.TornTail = true for a whitespace-only tail %q: %q cannot be the start of "+
					"an event, so the journal reached a clean boundary", tail, tail)
			}
			if len(events) != 1 {
				t.Fatalf("got %d events, want the one complete start event", len(events))
			}
		})
	}
}

// TestScanEventsAndFoldChecked_ReportOrphanFinish is the lifecycle half of
// the integrity contract: a finish with no preceding start is structurally
// incomplete, and jobstore.Fold's best-effort record must not be presented as
// a coherent history. The error is matched by sentinel, never by text.
func TestScanEventsAndFoldChecked_ReportOrphanFinish(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "jobs.jsonl")
	content := `{"kind":"job_finished","seq":1,"job_id":"job_A","status":"completed"}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	events, _, err := ScanEventsWithDiagnostics(context.Background(), path, ScanLimits{})
	if err != nil {
		t.Fatalf("a complete but incoherent journal is a fold problem, not a read problem: %v", err)
	}
	if _, err := FoldCheckedOrdered(events); !errors.Is(err, ErrIncompleteLifecycle) {
		t.Fatalf("FoldCheckedOrdered error = %v, want ErrIncompleteLifecycle for a finish with no start", err)
	}
}

// TestFoldChecked_AcceptsWholeLifecycle keeps the check honest in the other
// direction: the ordinary start-then-finish history must fold without a
// complaint, so the sentinel means damage and not merely age.
func TestFoldChecked_AcceptsWholeLifecycle(t *testing.T) {
	t.Parallel()
	started := diagTime()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	events := []Event{
		{Kind: EventJobStarted, Seq: 1, TS: started, JobID: jobID, Type: JobShell, OwnerSessionID: owner, StartedAt: &started},
		{Kind: EventJobFinished, Seq: 2, TS: started, JobID: jobID, Status: StatusCompleted, EndedAt: &started, TerminalGen: "gen_A"},
	}

	recs, err := FoldCheckedOrdered(events)
	if err != nil {
		t.Fatalf("FoldCheckedOrdered on a whole lifecycle: %v", err)
	}
	if len(recs) != 1 || recs[0].Status != StatusCompleted {
		t.Fatalf("FoldCheckedOrdered folded %+v, want a completed %s", recs, jobID)
	}
}

// TestFoldChecked_RejectsStartWithoutType covers the other required-field arm:
// a start that cannot say what it started is a fragment. A start whose declared
// owner contradicts its job ID is the owner-identity check the issue asks for.
func TestFoldChecked_RejectsStartWithoutType(t *testing.T) {
	t.Parallel()
	owner := identifier.MustNewSessionID()
	started := diagTime()
	jobID := identifier.MustNewJobID(owner)
	cases := map[string]Event{
		"no type": {Kind: EventJobStarted, Seq: 1, TS: started, JobID: jobID, OwnerSessionID: owner, StartedAt: &started},
		"wrong owner": {
			Kind: EventJobStarted, Seq: 1, TS: started, JobID: jobID,
			Type: JobShell, OwnerSessionID: identifier.MustNewSessionID(), StartedAt: &started,
		},
	}
	for name, event := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if _, err := FoldCheckedOrdered([]Event{event}); !errors.Is(err, ErrIncompleteLifecycle) {
				t.Fatalf("FoldCheckedOrdered(%s) error = %v, want ErrIncompleteLifecycle", name, err)
			}
		})
	}
}

// TestFoldChecked_AcceptsLegacyEmptyOwner: rows written before OwnerSessionID
// existed fold with it unset, and tightening validation must not make every
// pre-owner journal unreadable.
func TestFoldChecked_AcceptsLegacyEmptyOwner(t *testing.T) {
	t.Parallel()
	started := diagTime()
	events := []Event{
		{Kind: EventJobStarted, Seq: 1, TS: started, JobID: "job_legacy", Type: JobShell, StartedAt: &started},
		{Kind: EventJobFinished, Seq: 2, TS: started, JobID: "job_legacy", Status: StatusCompleted, EndedAt: &started, TerminalGen: "gen"},
	}
	if _, err := FoldCheckedOrdered(events); err != nil {
		t.Fatalf("FoldCheckedOrdered on a legacy owner-empty lifecycle: %v", err)
	}
}

// TestFoldChecked_RejectsJobEventWithNoJobID: a job_finished with an empty
// job_id folds into an empty-ID row — a row a forensic surface renders — and
// that row has no start by construction. The lifecycle check must not skip the
// events that produced it, or the doctor shows the row without reporting the
// missing start.
func TestFoldChecked_RejectsJobEventWithNoJobID(t *testing.T) {
	t.Parallel()
	started := diagTime()
	finished := Event{
		Kind: EventJobFinished, Seq: 1, TS: started,
		Status: StatusCompleted, EndedAt: &started, TerminalGen: "gen",
	}
	if _, err := FoldCheckedOrdered([]Event{finished}); !errors.Is(err, ErrIncompleteLifecycle) {
		t.Fatalf("FoldCheckedOrdered error = %v, want ErrIncompleteLifecycle for a finish with no job ID", err)
	}
}

// TestFoldChecked_RejectsFinishWithNonterminalStatus: the fold copies a finish's
// status onto the record, so a finish that declares "running" produces a row that
// reads as a live job for a job whose end the journal has already recorded. The
// lifecycle check is where that is detectable, and a reader ranking that row
// against another branch's observed finish needs to know.
func TestFoldChecked_RejectsFinishWithNonterminalStatus(t *testing.T) {
	t.Parallel()
	started := diagTime()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	events := []Event{
		{Kind: EventJobStarted, Seq: 1, TS: started, JobID: jobID, Type: JobShell, OwnerSessionID: owner, StartedAt: &started},
		{Kind: EventJobFinished, Seq: 2, TS: started, JobID: jobID, Status: StatusRunning, TerminalGen: "gen_no_end"},
	}
	if _, err := FoldCheckedOrdered(events); !errors.Is(err, ErrIncompleteLifecycle) {
		t.Fatalf("FoldCheckedOrdered error = %v, want ErrIncompleteLifecycle for a finish declaring a nonterminal status", err)
	}
}

// TestFoldChecked_IgnoresNonJobKinds keeps the empty-ID rule to job events: a
// watch or send event carries no job ID legitimately, and reporting one would
// make every journal that ever registered a watch look damaged.
func TestFoldChecked_IgnoresNonJobKinds(t *testing.T) {
	t.Parallel()
	started := diagTime()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	events := []Event{
		{Kind: EventJobStarted, Seq: 1, TS: started, JobID: jobID, Type: JobShell, OwnerSessionID: owner, StartedAt: &started},
		{Kind: EventWatchCleared, Seq: 2, TS: started, WatchID: "w_1"},
		{Kind: EventJobFinished, Seq: 3, TS: started, JobID: jobID, Status: StatusCompleted, EndedAt: &started, TerminalGen: "gen"},
	}
	if _, err := FoldCheckedOrdered(events); err != nil {
		t.Fatalf("FoldCheckedOrdered on a journal with a non-job event: %v", err)
	}
}

// TestFoldChecked_RejectsNotificationWithNoPrecedingFinish: a terminal
// notification is evidence the job ended, so a retained journal that kept the
// notification but lost the finish is a lifecycle gap. The fold still returns
// the best-effort row — a start-only history is a job that may still be running —
// and the verdict reports the missing end.
func TestFoldChecked_RejectsNotificationWithNoPrecedingFinish(t *testing.T) {
	t.Parallel()
	started := diagTime()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	events := []Event{
		{Kind: EventJobStarted, Seq: 1, TS: started, JobID: jobID, Type: JobShell, OwnerSessionID: owner, StartedAt: &started},
		{Kind: EventJobNotificationPending, Seq: 2, TS: started, JobID: jobID, TerminalGen: "gen"},
	}
	recs, err := FoldCheckedOrdered(events)
	if !errors.Is(err, ErrIncompleteLifecycle) {
		t.Fatalf("FoldCheckedOrdered error = %v, want ErrIncompleteLifecycle for a notification with no preceding finish", err)
	}
	var found *JobRecord
	for _, rec := range recs {
		if rec.JobID == jobID {
			found = rec
		}
	}
	if found == nil || found.Status != StatusRunning {
		t.Fatalf("records = %+v, want the best-effort running record for %s alongside the damage", recs, jobID)
	}
}

// TestFoldChecked_AcceptsNotificationAfterFinish guards the ordinary history:
// the terminal notification follows the finish that gave it its generation, and
// it must not be reported as a gap.
func TestFoldChecked_AcceptsNotificationAfterFinish(t *testing.T) {
	t.Parallel()
	started := diagTime()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	events := []Event{
		{Kind: EventJobStarted, Seq: 1, TS: started, JobID: jobID, Type: JobShell, OwnerSessionID: owner, StartedAt: &started},
		{Kind: EventJobFinished, Seq: 2, TS: started, JobID: jobID, Status: StatusCompleted, EndedAt: &started, TerminalGen: "gen"},
		{Kind: EventJobNotificationPending, Seq: 3, TS: started, JobID: jobID, TerminalGen: "gen"},
	}
	if _, err := FoldCheckedOrdered(events); err != nil {
		t.Fatalf("FoldCheckedOrdered on a notification after a terminal finish: %v", err)
	}
}

// TestFoldChecked_AcceptsStartOnlyJob: the new gap is about evidence of an end
// that lost its finish. A start with nothing after it is a job that may still be
// running, and the check must keep accepting it.
func TestFoldChecked_AcceptsStartOnlyJob(t *testing.T) {
	t.Parallel()
	started := diagTime()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	events := []Event{
		{Kind: EventJobStarted, Seq: 1, TS: started, JobID: jobID, Type: JobShell, OwnerSessionID: owner, StartedAt: &started},
	}
	if _, err := FoldCheckedOrdered(events); err != nil {
		t.Fatalf("FoldCheckedOrdered on a start-only job: %v", err)
	}
}

// TestFoldChecked_ReturnsRecordsWithDamage: validation finding damage must not
// withhold the best-effort fold. A retained-history caller shows the row AND
// reports the damage from one call, rather than folding the same events twice.
func TestFoldChecked_ReturnsRecordsWithDamage(t *testing.T) {
	t.Parallel()
	started := diagTime()
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	// A whole start for one job and an orphan finish for another: the log is
	// damaged, and the healthy job is still foldable.
	events := []Event{
		{Kind: EventJobStarted, Seq: 1, TS: started, JobID: jobID, Type: JobShell, OwnerSessionID: owner, StartedAt: &started},
		{Kind: EventJobFinished, Seq: 2, TS: started, JobID: identifier.MustNewJobID(owner), Status: StatusCompleted, EndedAt: &started, TerminalGen: "gen"},
	}
	recs, err := FoldCheckedOrdered(events)
	if !errors.Is(err, ErrIncompleteLifecycle) {
		t.Fatalf("FoldCheckedOrdered error = %v, want ErrIncompleteLifecycle", err)
	}
	var found *JobRecord
	for _, rec := range recs {
		if rec.JobID == jobID {
			found = rec
		}
	}
	if found == nil || found.Status != StatusRunning {
		t.Fatalf("records = %+v, want the best-effort running record for %s alongside the damage", recs, jobID)
	}
}
