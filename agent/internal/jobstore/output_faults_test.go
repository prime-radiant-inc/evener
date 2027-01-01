package jobstore

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/internal/testwait"
)

func failAtPlan(k int) []byte {
	plan := make([]byte, k+1)
	for i := range plan {
		plan[i] = 1 // proceed
	}
	plan[k] = 0 // fail with fault.ErrInjected
	return plan
}

// faultSweep runs drive against a fault filesystem that fails exactly op k, for
// every k in [0, maxK). setup, when non-nil, seeds the clean base first so its
// operations never fault. It fails the test if any injected fault panics and
// returns the resulting error for each k.
func faultSweep(t *testing.T, maxK int, setup func(base afero.Fs), drive func(fs afero.Fs) error) []error {
	t.Helper()
	errs := make([]error, maxK)
	for k := range maxK {
		base := afero.NewMemMapFs()
		if setup != nil {
			setup(base)
		}
		fs := fault.FS(base, fault.FromBytes(failAtPlan(k)))
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("injected fault at op %d panicked: %v", k, r)
				}
			}()
			errs[k] = drive(fs)
		}()
	}
	return errs
}

// assertArmReached asserts that some run in the sweep returned an error naming
// the given arm, and that it wraps the injected fault (proving the arm both fired
// and propagated the error rather than swallowing it).
func assertArmReached(t *testing.T, errs []error, arm string) {
	t.Helper()
	for _, err := range errs {
		if err == nil || !strings.Contains(err.Error(), arm) {
			continue
		}
		if !errors.Is(err, fault.ErrInjected) {
			t.Fatalf("arm %q returned an error that does not wrap the injected fault: %v", arm, err)
		}
		return
	}
	t.Fatalf("no injected fault reached the %q arm across the sweep", arm)
}

const outputFaultPath = "/out.log"

// TestOutputStoreAppendPathFaultArms drives the Append -> persistMetaLocked ->
// writeOutputMetaFile chain and proves each durable-write arm surfaces the
// injected fault: the data write, the pre-metadata fsync, and the metadata
// file's open/write/fsync/rename.
func TestOutputStoreAppendPathFaultArms(t *testing.T) {
	errs := faultSweep(t, 48, nil, func(fs afero.Fs) error {
		o, err := openOutputFs(fs, outputFaultPath, 0)
		if err != nil {
			return err
		}
		defer o.Close() //nolint:errcheck
		_, err = o.Append([]byte("payload"))
		return err
	})

	assertArmReached(t, errs, "jobstore: append output")               // o.f.Write
	assertArmReached(t, errs, "jobstore: sync output before metadata") // o.f.Sync in persistMetaLocked
	assertArmReached(t, errs, "jobstore: open output metadata")        // writeOutputMetaFile tmp open
	assertArmReached(t, errs, "jobstore: write output metadata")       // writeOutputMetaFile write
	assertArmReached(t, errs, "jobstore: sync output metadata")        // writeOutputMetaFile fsync
	assertArmReached(t, errs, "jobstore: replace output metadata")     // writeOutputMetaFile rename
}

// TestOutputStorePrunePathFaultArms opens an oversized file so pruneLocked must
// reduce it to the retained tail, and proves the stage/sync/replace arms of
// that path surface the injected fault.
func TestOutputStorePrunePathFaultArms(t *testing.T) {
	setup := func(base afero.Fs) {
		if err := afero.WriteFile(base, outputFaultPath, bytes.Repeat([]byte("x"), 100), 0o644); err != nil {
			t.Fatalf("seed oversized output: %v", err)
		}
	}
	errs := faultSweep(t, 56, setup, func(fs afero.Fs) error {
		o, err := openOutputFs(fs, outputFaultPath, 10) // cap 10 < 100 forces a prune
		if err != nil {
			return err
		}
		return o.Close()
	})

	assertArmReached(t, errs, "jobstore: seek output prune tail")            // Seek before reading tail
	assertArmReached(t, errs, "jobstore: read output prune tail")            // ReadFull of the tail
	assertArmReached(t, errs, "jobstore: open output tail rewrite")          // open the staging file
	assertArmReached(t, errs, "jobstore: rewrite output tail")               // write the retained tail into it
	assertArmReached(t, errs, "jobstore: sync output tail rewrite")          // fsync the staged tail
	assertArmReached(t, errs, "jobstore: replace output with retained tail") // rename over the output
	// The close-replaced-output arm has no assertion: the fault seam does not
	// intercept Close, so no injected fault can reach it.
}

// TestOutputStorePruneWritesPendingMetadata proves the pending-metadata write
// pruneLocked performs before it rewrites the file (its crash-recovery journal)
// also propagates injected faults through the seam.
func TestOutputStorePruneWritesPendingMetadataFault(t *testing.T) {
	setup := func(base afero.Fs) {
		if err := afero.WriteFile(base, outputFaultPath, bytes.Repeat([]byte("y"), 100), 0o644); err != nil {
			t.Fatalf("seed oversized output: %v", err)
		}
	}
	errs := faultSweep(t, 56, setup, func(fs afero.Fs) error {
		o, err := openOutputFs(fs, outputFaultPath, 10)
		if err != nil {
			return err
		}
		return o.Close()
	})

	assertArmReached(t, errs, "jobstore: hash output metadata") // SHA256 over the file for metadata
}

// TestOutputStorePruneFaultNeverLosesRetainedTail pins the prune protocol's
// durability contract: no single failed filesystem operation during an
// appending prune may lose retained bytes the store already committed, and the
// store must reopen afterwards. For every fault point the disk must hold one of
// the two coherent histories — the pre-append commit or the post-append commit
// — never a bricked or bald state.
func TestOutputStorePruneFaultNeverLosesRetainedTail(t *testing.T) {
	const capBytes = 10
	committed := []byte("0123456789")
	appended := []byte("ABCDE")
	lifetime := append(append([]byte(nil), committed...), appended...)
	for k := range 64 {
		base := afero.NewMemMapFs()
		seed, err := openOutputFsNoSync(base, outputFaultPath, capBytes)
		if err != nil {
			t.Fatalf("seed output: %v", err)
		}
		if _, err := seed.Append(committed); err != nil {
			t.Fatalf("seed append: %v", err)
		}
		if err := seed.Close(); err != nil {
			t.Fatalf("seed close: %v", err)
		}

		fs := fault.FS(base, fault.FromBytes(failAtPlan(k)))
		appendErr := func() (err error) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("injected fault at op %d panicked: %v", k, r)
				}
			}()
			o, err := openOutputFsNoSync(fs, outputFaultPath, capBytes)
			if err != nil {
				return err
			}
			defer o.Close() //nolint:errcheck
			_, err = o.Append(appended)
			return err
		}()

		// The faulted run is over; reopen on the clean base, as after a crash.
		o, err := openOutputFsNoSync(base, outputFaultPath, capBytes)
		if err != nil {
			t.Fatalf("fault at op %d bricked reopen (append err %v): %v", k, appendErr, err)
		}
		tail, total, _, err := o.Tail(1024)
		if err != nil {
			t.Fatalf("fault at op %d: tail after reopen: %v", k, err)
		}
		if err := o.Close(); err != nil {
			t.Fatalf("fault at op %d: close after reopen: %v", k, err)
		}
		wantTail := lifetime[max(0, total-capBytes):total:total]
		if total != int64(len(committed)) && total != int64(len(lifetime)) {
			t.Fatalf("fault at op %d (append err %v): reopened total = %d, want %d or %d",
				k, appendErr, total, len(committed), len(lifetime))
		}
		if appendErr == nil && total != int64(len(lifetime)) {
			t.Fatalf("fault at op %d: append reported success but reopened total = %d, want %d",
				k, total, len(lifetime))
		}
		if !bytes.Equal(tail, wantTail) {
			t.Fatalf("fault at op %d (append err %v): reopened tail = %q, want %q",
				k, appendErr, tail, wantTail)
		}
	}
}

// TestOutputStoreFaultsNeverSwallowed sweeps both the append and prune paths and
// asserts the global invariant: every operation that faults surfaces an error
// wrapping the injected fault. A swallowed fault (error dropped, nil returned
// while state advanced) or a panic would fail here. faultSweep already fails on
// any panic; this pins the no-swallow half.
func TestOutputStoreFaultsNeverSwallowed(t *testing.T) {
	appendErrs := faultSweep(t, 48, nil, func(fs afero.Fs) error {
		o, err := openOutputFs(fs, outputFaultPath, 0)
		if err != nil {
			return err
		}
		defer o.Close() //nolint:errcheck
		_, err = o.Append([]byte("payload"))
		return err
	})
	assertEveryErrorIsInjected(t, "append", appendErrs)

	setup := func(base afero.Fs) {
		if err := afero.WriteFile(base, outputFaultPath, bytes.Repeat([]byte("z"), 100), 0o644); err != nil {
			t.Fatalf("seed oversized output: %v", err)
		}
	}
	pruneErrs := faultSweep(t, 56, setup, func(fs afero.Fs) error {
		o, err := openOutputFs(fs, outputFaultPath, 10)
		if err != nil {
			return err
		}
		return o.Close()
	})
	assertEveryErrorIsInjected(t, "prune", pruneErrs)
}

func assertEveryErrorIsInjected(t *testing.T, label string, errs []error) {
	t.Helper()
	sawFault := false
	for k, err := range errs {
		if err == nil {
			continue
		}
		sawFault = true
		if !errors.Is(err, fault.ErrInjected) {
			t.Fatalf("%s fault at op %d returned an error not wrapping the injected fault: %v", label, k, err)
		}
	}
	if !sawFault {
		t.Fatalf("%s sweep injected no faults; the seam is not being exercised", label)
	}
}

func TestOutputReadersSurviveALostUnsyncedTail(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	store, err := OpenOutput(path, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	store.metaSyncInterval = time.Hour // the append after the barrier must not get its own barrier
	saved := []byte("line one\nline two\n")
	if _, err := store.Append(saved); err != nil {
		t.Fatalf("append saved: %v", err)
	}
	if err := store.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	// Appended after the barrier, so its bytes are not durable when the machine
	// loses power.
	if _, err := store.Append([]byte("line three is lost\n")); err != nil {
		t.Fatalf("append lost: %v", err)
	}
	// The crash: the log keeps only the bytes the barrier covered.
	if err := os.Truncate(path, int64(len(saved))); err != nil {
		t.Fatalf("truncate to the durable tail: %v", err)
	}

	total, visibleStart, err := OutputFileStats(path)
	if err != nil {
		t.Fatalf("OutputFileStats after a lost tail: %v", err)
	}
	if total != int64(len(saved)) || visibleStart != 0 {
		t.Fatalf("OutputFileStats = %d/%d, want %d/0: the surviving bytes", total, visibleStart, len(saved))
	}

	reopened, err := OpenOutput(path, 0)
	if err != nil {
		t.Fatalf("reopen after a lost tail: %v", err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
	}()
	tail, gotTotal, truncated, err := reopened.Tail(1 << 20)
	if err != nil {
		t.Fatalf("tail after a lost tail: %v", err)
	}
	if !bytes.Equal(tail, saved) || gotTotal != int64(len(saved)) || truncated {
		t.Fatalf("tail = %q/%d/%v, want the surviving %q", tail, gotTotal, truncated, saved)
	}
	page, err := readOutputPageSnapshotAtPath(path, nil, 1<<20)
	if err != nil {
		t.Fatalf("page snapshot after a lost tail: %v", err)
	}
	if !bytes.Equal(page.Content, saved) || page.TotalBytes != int64(len(saved)) {
		t.Fatalf("page = %q/%d, want the surviving %q", page.Content, page.TotalBytes, saved)
	}
}

// The same tolerance covers a tail cut mid-record, which is what a lost page
// cache leaves behind.
func TestOutputReadersSurviveALostTailCutMidRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	store, err := OpenOutput(path, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	store.metaSyncInterval = time.Hour // the append after the barrier must not get its own barrier
	saved := []byte("line one\n")
	if _, err := store.Append(saved); err != nil {
		t.Fatalf("append saved: %v", err)
	}
	if err := store.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	if _, err := store.Append([]byte("line two is torn\n")); err != nil {
		t.Fatalf("append torn: %v", err)
	}
	// Keep a torn prefix of the unsynced append.
	if err := os.Truncate(path, int64(len(saved)+4)); err != nil {
		t.Fatalf("truncate mid-record: %v", err)
	}
	total, _, err := OutputFileStats(path)
	if err != nil {
		t.Fatalf("OutputFileStats after a torn tail: %v", err)
	}
	// The torn bytes past the barrier were never vouched for, so the job ends at
	// the last complete record rather than at the truncated end.
	if want := int64(len(saved)); total != want {
		t.Fatalf("OutputFileStats total = %d, want the last complete record %d", total, want)
	}
	reopened, err := OpenOutput(path, 0)
	if err != nil {
		t.Fatalf("reopen after a torn tail: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// Recovery records a terminal byte count durably, so the count must never name
// bytes the log cannot back. A process-only crash can leave a sidecar that
// enumerates bytes its durable anchor does not cover; committing before the
// count turns those bytes into vouched output instead of a durable claim a
// later power loss would invalidate.
func TestOutputCommitCoversTheCountItReports(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	body := []byte("unflushed\n")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("write log: %v", err)
	}
	// The sidecar a process-only crash leaves when the log bytes reached the
	// file but no anchor covers them yet.
	if err := writeOutputMetaFile(outputMetaPath(path), outputMeta{
		TotalBytes:     int64(len(body)),
		RetainedSHA256: outputBytesSHA256(body),
	}); err != nil {
		t.Fatalf("write metadata: %v", err)
	}
	before, _, err := readOutputMeta(afero.NewOsFs(), outputMetaPath(path))
	if err != nil {
		t.Fatalf("read metadata: %v", err)
	}
	if hasDurableAnchorMeta(before) {
		t.Fatal("fixture carries a durable anchor, want the process-crash shape")
	}

	total, err := CommitOutput(path)
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if total != int64(len(body)) {
		t.Fatalf("committed total = %d, want %d", total, len(body))
	}
	after, _, err := readOutputMeta(afero.NewOsFs(), outputMetaPath(path))
	if err != nil {
		t.Fatalf("read metadata after commit: %v", err)
	}
	if after.DurableFileSize == nil || *after.DurableFileSize != total {
		t.Fatalf("anchor after commit = %v, want %d: the recorded count must be durable", after.DurableFileSize, total)
	}
}

// A process-only crash also leaves appends the last barrier never published.
// Design (a) keeps those bytes out of the sidecar, so recovery drops them at
// the writable reopen instead of adopting an unvouched suffix: the recorded
// count names only bytes the last barrier enumerated ("lose the tail, never
// corrupt").
func TestOutputCommitDropsBytesTheLastBarrierDidNotPublish(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	store, err := OpenOutput(path, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	store.metaSyncInterval = time.Hour // hold the tick off, as a crash does
	if _, err := store.Append([]byte("unpublished\n")); err != nil {
		t.Fatalf("append: %v", err)
	}
	before, _, err := readOutputMeta(afero.NewOsFs(), outputMetaPath(path))
	if err != nil {
		t.Fatalf("read metadata: %v", err)
	}
	if before.TotalBytes != 0 {
		t.Fatalf("sidecar before commit describes %d bytes, want none: the barrier has not published", before.TotalBytes)
	}

	total, err := CommitOutput(path)
	if err != nil {
		t.Fatalf("commit: %v", err)
	}
	if total != 0 {
		t.Fatalf("committed total = %d, want 0: the count may only name published bytes", total)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if len(raw) != 0 {
		t.Fatalf("log holds %q after recovery, want the unvouched suffix dropped", raw)
	}
}

// A log that something replaced is not a lost tail, and must still be refused:
// the tolerance above is about bytes the crash could not save, not about a file
// whose content disagrees with every anchor.
func TestOutputStillRejectsALogThatContradictsItsAnchor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	store, err := OpenOutput(path, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if _, err := store.Append([]byte("line one\nline two\n")); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	// Replace the log with different content of the same length.
	if err := os.WriteFile(path, []byte("KORRUPT\nline two\n"), 0o644); err != nil {
		t.Fatalf("replace log: %v", err)
	}
	if _, _, err := OutputFileStats(path); err == nil {
		t.Fatal("OutputFileStats accepted a log that contradicts its anchor")
	}
}

// A store with barriers disabled does not publish on append either: the
// sidecar is written at the barrier, where a no-sync store pays nothing and
// carries no durable anchor.
func TestOutputNoSyncStorePublishesOnlyAtTheBarrier(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	store, err := CreateOutputNoSync(path, 0)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Fatalf("close: %v", err)
		}
	}()
	for _, chunk := range []string{"one\n", "two\n", "three\n"} {
		if _, err := store.Append([]byte(chunk)); err != nil {
			t.Fatalf("append: %v", err)
		}
		meta, ok, err := readOutputMeta(afero.NewOsFs(), outputMetaPath(path))
		if err != nil || !ok {
			t.Fatalf("read metadata: ok=%v err=%v", ok, err)
		}
		if meta.TotalBytes != 0 {
			t.Fatalf("append of %q published %d bytes, want the barrier to be the only publisher", chunk, meta.TotalBytes)
		}
	}
	if err := store.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	meta, ok, err := readOutputMeta(afero.NewOsFs(), outputMetaPath(path))
	if err != nil || !ok {
		t.Fatalf("read metadata after flush: ok=%v err=%v", ok, err)
	}
	if meta.TotalBytes != int64(len(raw)) || meta.RetainedSHA256 != outputBytesSHA256(raw) {
		t.Fatalf("metadata after flush describes %d bytes, want the log's %d", meta.TotalBytes, len(raw))
	}
	if hasDurableAnchorMeta(meta) {
		t.Fatal("a no-sync store published a durable anchor")
	}
}

// The finish seam and Close both advance the durable anchor to describe the
// whole retained log, so a crash after a clean finish loses nothing.
func TestOutputFlushAndCloseAdvanceTheDurableAnchor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	store, err := OpenOutput(path, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	store.metaSyncInterval = time.Hour // hold the tick off; only Flush and Close act
	body := []byte(strings.Repeat("durable output\n", 4))
	if _, err := store.Append(body); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := store.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	meta, ok, err := readOutputMeta(afero.NewOsFs(), outputMetaPath(path))
	if err != nil || !ok {
		t.Fatalf("read metadata: ok=%v err=%v", ok, err)
	}
	if meta.DurableFileSize == nil || *meta.DurableFileSize != int64(len(body)) {
		t.Fatalf("anchor after Flush = %v, want the whole %d-byte log", meta.DurableFileSize, len(body))
	}
	if meta.DurableSHA256 != outputBytesSHA256(body) {
		t.Fatal("anchor checksum after Flush does not describe the log")
	}
	// Close pays the barrier too, so an append after the Flush must be durable
	// once Close returns.
	more := []byte("after the flush\n")
	if _, err := store.Append(more); err != nil {
		t.Fatalf("append after flush: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	meta, ok, err = readOutputMeta(afero.NewOsFs(), outputMetaPath(path))
	if err != nil || !ok {
		t.Fatalf("read metadata after close: ok=%v err=%v", ok, err)
	}
	want := int64(len(body) + len(more))
	if meta.DurableFileSize == nil || *meta.DurableFileSize != want {
		t.Fatalf("anchor after Close = %v, want the whole %d-byte log", meta.DurableFileSize, want)
	}
	if meta.DurableSHA256 != outputBytesSHA256(append(append([]byte{}, body...), more...)) {
		t.Fatal("anchor checksum after Close does not describe the log")
	}
}

const validatedLog = "0123456789"

func logWithSidecar(t *testing.T, meta outputMeta) (afero.Fs, string, string) {
	t.Helper()
	fs := afero.NewMemMapFs()
	const outPath = "job.out"
	if err := afero.WriteFile(fs, outPath, []byte(validatedLog), 0o644); err != nil {
		t.Fatalf("seed output: %v", err)
	}
	if err := writeOutputMetaFileFs(fs, outputMetaPath(outPath), meta); err != nil {
		t.Fatalf("seed sidecar: %v", err)
	}
	return fs, outPath, outputMetaPath(outPath)
}

func TestReadValidOutputMetaRejectsPrefixWithWrongChecksum(t *testing.T) {
	fs, outPath, metaPath := logWithSidecar(t, outputMeta{TotalBytes: 4, RetainedSHA256: outputBytesSHA256([]byte("0123x"))})
	meta, ok, err := readValidOutputMetaFs(fs, metaPath, outPath, int64(len(validatedLog)))
	if err == nil || ok {
		t.Fatalf("readValidOutputMetaFs = %+v, %v, %v; want a rejection", meta, ok, err)
	}
}

func TestReadValidOutputMetaSurfacesMissingOutput(t *testing.T) {
	fs, outPath, metaPath := logWithSidecar(t, outputMeta{TotalBytes: 4, RetainedSHA256: outputBytesSHA256([]byte("0123"))})
	if err := fs.Remove(outPath); err != nil {
		t.Fatalf("remove output: %v", err)
	}
	if _, ok, err := readValidOutputMetaFs(fs, metaPath, outPath, int64(len(validatedLog))); ok || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("readValidOutputMetaFs without its output = %v, %v; want os.ErrNotExist", ok, err)
	}
}

// A sidecar for a prefix of the log is checked against that prefix and then
// adopted for the whole log, which reads the file twice. The operations of the
// call, in order: open the sidecar and read it (two reads), open and read the
// output for the prefix checksum, open and read the output again for the whole.
func TestReadValidOutputMetaSurfacesFaultAtEachStep(t *testing.T) {
	for _, tc := range []struct {
		name string
		op   int
	}{
		{"open the sidecar", 0},
		{"read the sidecar", 1},
		{"read the end of the sidecar", 2},
		{"open for the prefix checksum", 3},
		{"read for the prefix checksum", 4},
		{"open for the whole-log checksum", 5},
		{"read for the whole-log checksum", 6},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, outPath, metaPath := logWithSidecar(t, outputMeta{TotalBytes: 4, RetainedSHA256: outputBytesSHA256([]byte("0123"))})
			fs := fault.FS(base, planFaultAt(tc.op))
			if _, ok, err := readValidOutputMetaFs(fs, metaPath, outPath, int64(len(validatedLog))); ok || !errors.Is(err, fault.ErrInjected) {
				t.Fatalf("readValidOutputMetaFs with op %d faulted = %v, %v; want the injected error", tc.op, ok, err)
			}
		})
	}
	t.Run("no fault", func(t *testing.T) {
		base, outPath, metaPath := logWithSidecar(t, outputMeta{TotalBytes: 4, RetainedSHA256: outputBytesSHA256([]byte("0123"))})
		fs := fault.FS(base, planFaultAt(63))
		meta, ok, err := readValidOutputMetaFs(fs, metaPath, outPath, int64(len(validatedLog)))
		if err != nil || !ok || meta.TotalBytes != int64(len(validatedLog)) {
			t.Fatalf("readValidOutputMetaFs = %+v, %v, %v; want the sidecar adopted for the whole log", meta, ok, err)
		}
	})
}

func TestOutputRunningJobReadsBetweenPublishes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	store, err := OpenOutput(path, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	store.metaSyncInterval = time.Hour // hold the tick off
	published := []byte("published\n")
	if _, err := store.Append(published); err != nil {
		t.Fatalf("append published: %v", err)
	}
	if err := store.Flush(); err != nil {
		t.Fatalf("flush: %v", err)
	}
	window := []byte("in the window\n")
	if _, err := store.Append(window); err != nil {
		t.Fatalf("append in the window: %v", err)
	}

	// The append did not publish: the sidecar still describes the Flush while
	// the log already holds the window.
	meta, ok, err := readOutputMeta(afero.NewOsFs(), outputMetaPath(path))
	if err != nil || !ok {
		t.Fatalf("read metadata: ok=%v err=%v", ok, err)
	}
	if meta.TotalBytes != int64(len(published)) {
		t.Fatalf("sidecar describes %d bytes after an in-window append, want the published %d", meta.TotalBytes, len(published))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat log: %v", err)
	}
	if info.Size() != int64(len(published)+len(window)) {
		t.Fatalf("log holds %d bytes, want the appended %d", info.Size(), len(published)+len(window))
	}

	// Inside the process the live store serves the whole log.
	live, err := store.ReadPage(nil, 1<<20)
	if err != nil {
		t.Fatalf("live page: %v", err)
	}
	if want := append(append([]byte{}, published...), window...); !bytes.Equal(live.Content, want) || live.TotalBytes != int64(len(want)) {
		t.Fatalf("live page = %q/%d, want the whole log %q", live.Content, live.TotalBytes, want)
	}

	// Outside the process the sidecar is the only witness, so a running job's
	// readers see its published prefix without error and without adopting the
	// unpublished suffix.
	snapshot, err := readOutputPageSnapshotAtPath(path, nil, 1<<20)
	if err != nil {
		t.Fatalf("path page between publishes: %v", err)
	}
	if !bytes.Equal(snapshot.Content, published) || snapshot.TotalBytes != int64(len(published)) {
		t.Fatalf("path page = %q/%d, want the published prefix %q", snapshot.Content, snapshot.TotalBytes, published)
	}
	total, _, err := OutputFileStats(path)
	if err != nil || total != int64(len(published)) {
		t.Fatalf("OutputFileStats between publishes = %d, %v; want the published %d", total, err, len(published))
	}

	// The crash: the store never reaches its finish barrier. Writable recovery
	// keeps the published bytes and drops the unvouched suffix, so the logs do
	// not build on a tail nothing can vouch for.
	reopened, err := OpenOutput(path, 0)
	if err != nil {
		t.Fatalf("reopen after a mid-window crash: %v", err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("close reopened: %v", err)
		}
	})
	tail, gotTotal, truncated, err := reopened.Tail(1 << 20)
	if err != nil {
		t.Fatalf("tail after a mid-window crash: %v", err)
	}
	if !bytes.Equal(tail, published) || gotTotal != int64(len(published)) || truncated {
		t.Fatalf("tail after a mid-window crash = %q/%d/%v, want the published %q", tail, gotTotal, truncated, published)
	}
	info, err = os.Stat(path)
	if err != nil {
		t.Fatalf("stat reopened log: %v", err)
	}
	if info.Size() != int64(len(published)) {
		t.Fatalf("recovered log holds %d bytes, want the published %d", info.Size(), len(published))
	}
}

// The sidecar can name more bytes than the log holds: the pre-batching writer
// published metadata before the log's barrier, and a power loss then dropped
// the log's unsynced tail. Every reader must report the anchored prefix
// instead of refusing the job.
func TestOutputReadersSurviveASidecarAheadOfItsLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	survived := []byte("line one\n")
	imagined := append(append([]byte{}, survived...), []byte("line two did not reach the disk\n")...)
	if err := os.WriteFile(path, survived, 0o644); err != nil {
		t.Fatalf("write log: %v", err)
	}
	if err := writeOutputMetaFile(outputMetaPath(path), outputMeta{
		TotalBytes:      int64(len(imagined)),
		RetainedSHA256:  outputBytesSHA256(imagined),
		DurableFileSize: new(int64(len(survived))),
		DurableSHA256:   outputBytesSHA256(survived),
	}); err != nil {
		t.Fatalf("write metadata: %v", err)
	}

	total, visibleStart, err := OutputFileStats(path)
	if err != nil {
		t.Fatalf("OutputFileStats with a sidecar ahead of its log: %v", err)
	}
	if total != int64(len(survived)) || visibleStart != 0 {
		t.Fatalf("OutputFileStats = %d/%d, want the surviving %d/0", total, visibleStart, len(survived))
	}
	snapshot, err := readOutputPageSnapshotAtPath(path, nil, 1<<20)
	if err != nil {
		t.Fatalf("page snapshot with a sidecar ahead of its log: %v", err)
	}
	if !bytes.Equal(snapshot.Content, survived) || snapshot.TotalBytes != int64(len(survived)) {
		t.Fatalf("page = %q/%d, want the surviving %q", snapshot.Content, snapshot.TotalBytes, survived)
	}
	reopened, err := OpenOutput(path, 0)
	if err != nil {
		t.Fatalf("reopen with a sidecar ahead of its log: %v", err)
	}
	t.Cleanup(func() {
		if err := reopened.Close(); err != nil {
			t.Errorf("close reopened: %v", err)
		}
	})
	tail, gotTotal, truncated, err := reopened.Tail(1 << 20)
	if err != nil {
		t.Fatalf("tail with a sidecar ahead of its log: %v", err)
	}
	if !bytes.Equal(tail, survived) || gotTotal != int64(len(survived)) || truncated {
		t.Fatalf("tail = %q/%d/%v, want the surviving %q", tail, gotTotal, truncated, survived)
	}
}

// The tick bounds staleness: an append inside the interval does not publish,
// and the first append after it publishes the whole log without a Flush.
func TestOutputAppendPublishesOnceTheIntervalElapses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "job.log")
		store, err := OpenOutput(path, 0)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(func() {
			if err := store.Close(); err != nil {
				t.Errorf("close: %v", err)
			}
		})
		store.metaSyncInterval = time.Second
		body := []byte("quiet\n")
		if _, err := store.Append(body); err != nil {
			t.Fatalf("append: %v", err)
		}
		assertPublishedTotal(t, path, 0)

		// The job appends nothing more: the timer alone publishes its window
		// once the interval elapses, so readers outside the process are never
		// more than one interval behind a job that has fallen quiet.
		time.Sleep(2 * time.Second)
		assertPublishedTotal(t, path, int64(len(body)))

		// Nothing is pending after that publish, so the store schedules no
		// further tick and pays no second rewrite or fsync while it stays idle.
		time.Sleep(2 * time.Second)
		store.mu.Lock()
		armed := store.metaTimer != nil
		store.mu.Unlock()
		if armed {
			t.Fatal("a store with nothing pending left a publish timer armed")
		}
		assertPublishedTotal(t, path, int64(len(body)))
	})
}

// A Flush between an append and the timer's fire moves the barrier deadline.
// The timer must wait out the remainder of the new interval instead of paying
// a second barrier shortly after the Flush merely because it was armed first.
func TestOutputTimerKeepsTheBarrierDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "job.log")
		store, err := OpenOutput(path, 0)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(func() {
			if err := store.Close(); err != nil {
				t.Errorf("close: %v", err)
			}
		})
		store.metaSyncInterval = time.Second

		time.Sleep(250 * time.Millisecond)
		if _, err := store.Append([]byte("one")); err != nil {
			t.Fatalf("append one: %v", err)
		}
		time.Sleep(650 * time.Millisecond)
		if err := store.Flush(); err != nil {
			t.Fatalf("flush: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
		if _, err := store.Append([]byte("two")); err != nil {
			t.Fatalf("append two: %v", err)
		}

		// The append's timer was armed before the Flush; firing on that old
		// deadline would publish "two" only 350ms after the Flush.
		time.Sleep(350 * time.Millisecond)
		assertPublishedTotal(t, path, int64(len("one")))

		// The next barrier is a full interval after the Flush.
		time.Sleep(800 * time.Millisecond)
		assertPublishedTotal(t, path, int64(len("onetwo")))
	})
}

// A store discarded after a failed Close must not keep publishing in the
// background: an abandoned timer would recreate a sidecar for a log its caller
// already removed.
func TestOutputFailedCloseStopsBackgroundPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "job.log")
		fs := &closeFlushFailFS{Fs: afero.NewOsFs(), metaPath: outputMetaPath(path)}
		store, err := openOutputFs(fs, path, 0)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		store.metaSyncInterval = time.Second
		if _, err := store.Append([]byte("one")); err != nil {
			t.Fatalf("append: %v", err)
		}

		fs.fail = true
		if err := store.Close(); err == nil {
			t.Fatal("close reported success although its metadata barrier failed")
		}
		// The job manager discards an output it could not close, and the
		// filesystem fault clears once space is available again.
		fs.fail = false
		if err := removeOutputArtifactsFs(fs, path); err != nil {
			t.Fatalf("remove artifacts: %v", err)
		}

		time.Sleep(2 * time.Second)
		if _, err := fs.Stat(outputMetaPath(path)); !os.IsNotExist(err) {
			t.Fatalf("an abandoned store recreated its sidecar after removal: stat err = %v", err)
		}
	})
}

// A compaction replaces the log, so it publishes the retained window at once:
// no append's tick has to elapse before readers can resolve the new retained
// start.
func TestOutputCompactionPublishesTheRetainedWindow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	store, err := CreateOutputNoSync(path, 8)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
	})
	store.metaSyncInterval = time.Hour // only the compaction may publish
	body := []byte("line-01\nline-02\nline-03\n")
	if _, err := store.Append(body); err != nil {
		t.Fatalf("append: %v", err)
	}
	meta, ok, err := readOutputMeta(afero.NewOsFs(), outputMetaPath(path))
	if err != nil || !ok {
		t.Fatalf("read metadata: ok=%v err=%v", ok, err)
	}
	if meta.TotalBytes != int64(len(body)) || meta.RetainedStart != int64(len(body)-8) {
		t.Fatalf("sidecar after compaction = total %d, retained start %d; want %d/%d",
			meta.TotalBytes, meta.RetainedStart, len(body), len(body)-8)
	}
	snapshot, err := readOutputPageSnapshotAtPath(path, nil, 1<<20)
	if err != nil {
		t.Fatalf("path page after compaction: %v", err)
	}
	if snapshot.Start != int64(len(body)-8) || !bytes.Equal(snapshot.Content, body[len(body)-8:]) {
		t.Fatalf("path page after compaction = %q from %d, want %q from %d",
			snapshot.Content, snapshot.Start, body[len(body)-8:], len(body)-8)
	}
}

func assertPublishedTotal(t *testing.T, path string, want int64) {
	t.Helper()
	meta, ok, err := readOutputMeta(afero.NewOsFs(), outputMetaPath(path))
	if err != nil || !ok {
		t.Fatalf("read metadata: ok=%v err=%v", ok, err)
	}
	if meta.TotalBytes != want {
		t.Fatalf("sidecar describes %d bytes, want %d", meta.TotalBytes, want)
	}
}

const prunedLog = "0123456789"

// storeReadyToPrune returns a store over base whose log holds prunedLog and
// whose next prune keeps two bytes.
func storeReadyToPrune(t *testing.T, base afero.Fs) *OutputStore {
	t.Helper()
	o, err := openOutputFsNoSync(base, outputFaultPath, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	appendOutput(t, o, prunedLog)
	o.capBytes = 2
	return o
}

func TestOutputPruneSurfacesHandleFailureAndKeepsLog(t *testing.T) {
	// The handle's operations in a prune, after the one that opens it: seek to the
	// tail, read the tail, seek to the byte before it, read that byte.
	for _, tc := range []struct {
		name string
		op   int
	}{
		{"seek tail", 1},
		{"read tail", 2},
		{"seek boundary", 3},
		{"read boundary", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := afero.NewMemMapFs()
			o := storeReadyToPrune(t, base)
			_ = o.f.Close()
			f, err := fault.FS(base, planFaultAt(tc.op)).OpenFile(outputFaultPath, os.O_RDWR|os.O_APPEND, 0o644)
			if err != nil {
				t.Fatalf("reopen under fault: %v", err)
			}
			o.f = f
			if err := o.pruneLocked(); !errors.Is(err, fault.ErrInjected) {
				t.Fatalf("prune = %v, want the injected error", err)
			}
			if got, _ := afero.ReadFile(base, outputFaultPath); string(got) != prunedLog {
				t.Fatalf("log after a failed prune = %q, want it untouched", got)
			}
		})
	}

	t.Run("stat, during an append", func(t *testing.T) {
		o := storeReadyToPrune(t, afero.NewMemMapFs())
		errStat := errors.New("stat failed")
		o.f = &badWriteFile{File: o.f, statErr: errStat}
		if _, err := o.Append([]byte("x")); !errors.Is(err, errStat) {
			t.Fatalf("Append whose prune cannot stat the log = %v, want the stat error", err)
		}
	})

	t.Run("close replaced handle", func(t *testing.T) {
		base := afero.NewMemMapFs()
		o := storeReadyToPrune(t, base)
		errClose := errors.New("close failed")
		o.f = &badWriteFile{File: o.f, closeErr: errClose}
		if err := o.pruneLocked(); !errors.Is(err, errClose) {
			t.Fatalf("prune = %v, want the close error", err)
		}
		// The replacement was already in place when the old handle failed to close.
		if got, _ := afero.ReadFile(base, outputFaultPath); !bytes.Equal(got, []byte("89")) {
			t.Fatalf("log = %q, want the retained tail", got)
		}
	})
}

// Publishing metadata ends by removing the pending journal. A journal that
// cannot be removed is reported, not left to be mistaken for a newer prune.
func TestOutputMetadataPublishSurfacesFailureToRemovePendingJournal(t *testing.T) {
	base := afero.NewMemMapFs()
	o := readerWithLog(t, base)
	// The publish's operations, in order: open the staging file, write it, rename
	// it over the sidecar, remove the pending journal.
	o.fs = fault.FS(base, planFaultAt(3))
	if err := o.persistMetaLocked(); !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("persistMetaLocked = %v, want the injected error", err)
	}
}

var outputReaders = []struct {
	name string
	read func(*OutputStore) error
}{
	{"Tail", func(o *OutputStore) error { _, _, _, err := o.Tail(64); return err }},
	{"Head", func(o *OutputStore) error { _, _, _, err := o.Head(64); return err }},
	{"Grep", func(o *OutputStore) error { _, err := o.Grep(regexp.MustCompile(`ready`), 64); return err }},
}

// readerWithLog returns a store over base holding a small log, ready to read.
func readerWithLog(t *testing.T, base afero.Fs) *OutputStore {
	t.Helper()
	o, err := openOutputFsNoSync(base, outputFaultPath, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = o.Close() })
	appendOutput(t, o, "ready\nlast\n")
	return o
}

// TestOutputReadsSurfaceFaultAtEachStep fails exactly one filesystem operation
// of a read. The read's operations, in order, are stat (Tail, Head), open, seek
// and the first read of the file; each must come back wrapping the injected
// error, and a run whose fault lands after the last operation must succeed.
func TestOutputReadsSurfaceFaultAtEachStep(t *testing.T) {
	const afterLastOp = 63
	for _, reader := range outputReaders {
		steps := map[string]int{"open": 0, "seek": 1, "read": 2}
		if reader.name != "Grep" {
			steps = map[string]int{"stat": 0, "open": 1, "seek": 2, "read": 3}
		}
		for step, op := range steps {
			t.Run(reader.name+"/"+step, func(t *testing.T) {
				base := afero.NewMemMapFs()
				o := readerWithLog(t, base)
				o.fs = fault.FS(base, planFaultAt(op))
				if err := reader.read(o); !errors.Is(err, fault.ErrInjected) {
					t.Fatalf("%s with the %s faulted = %v, want the injected error", reader.name, step, err)
				}
			})
		}
		t.Run(reader.name+"/no fault", func(t *testing.T) {
			base := afero.NewMemMapFs()
			o := readerWithLog(t, base)
			o.fs = fault.FS(base, planFaultAt(afterLastOp))
			if err := reader.read(o); err != nil {
				t.Fatalf("%s with no fault in its path = %v", reader.name, err)
			}
		})
	}
}

// TestOutputReadsSurfaceCloseFailure: the bytes were read, but the handle did not
// close cleanly; the read reports that rather than success.
func TestOutputReadsSurfaceCloseFailure(t *testing.T) {
	errClose := errors.New("close failed")
	for _, reader := range outputReaders {
		t.Run(reader.name, func(t *testing.T) {
			base := afero.NewMemMapFs()
			o := readerWithLog(t, base)
			o.fs = badWriteFs{Fs: base, closeErr: errClose}
			if err := reader.read(o); !errors.Is(err, errClose) {
				t.Fatalf("%s with a failing close = %v, want the close error", reader.name, err)
			}
		})
	}
}

func tornSuffixFile(t *testing.T, logBytes []byte, meta outputMeta) (path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "job.log")
	if err := os.WriteFile(path, logBytes, 0o644); err != nil {
		t.Fatalf("write log: %v", err)
	}
	if err := writeOutputMetaFileFs(afero.NewOsFs(), outputMetaPath(path), meta); err != nil {
		t.Fatalf("write metadata: %v", err)
	}
	return path
}

// The sidecar names more bytes than the log holds, the anchor vouches for a
// 10-byte prefix, and the log still carries 8 torn bytes past it. Recovery
// reports the anchored prefix, and no reader may hand out the torn suffix.
func TestOutputTornSuffixPastAnchorIsNeverReported(t *testing.T) {
	logBytes := []byte("0123456789tornbyte")
	path := tornSuffixFile(t, logBytes, outputMeta{
		TotalBytes:      40,
		RetainedStart:   0,
		RetainedSHA256:  outputBytesSHA256(bytes.Repeat([]byte("x"), 40)),
		DurableFileSize: new(int64(10)),
		DurableSHA256:   outputBytesSHA256(logBytes[:10]),
	})

	total, visibleStart, err := OutputFileStats(path)
	if err != nil {
		t.Fatalf("OutputFileStats with a torn suffix: %v", err)
	}
	if total != 10 || visibleStart != 0 {
		t.Fatalf("OutputFileStats = %d/%d, want 10/0: only the anchored prefix", total, visibleStart)
	}

	page, err := readOutputPageSnapshotAtPath(path, nil, 1<<20)
	if err != nil {
		t.Fatalf("page snapshot with a torn suffix: %v", err)
	}
	if !bytes.Equal(page.Content, logBytes[:10]) {
		t.Fatalf("page content = %q, want the anchored prefix %q: the torn suffix is not output",
			page.Content, logBytes[:10])
	}
}

// A readable failure is not the only trap: the paging reader must agree with
// the head/tail readers instead of refusing the file.
func TestOutputTornSuffixLeavesReadersAgreeing(t *testing.T) {
	logBytes := []byte("0123456789tornbyte")
	path := tornSuffixFile(t, logBytes, outputMeta{
		TotalBytes:      40,
		RetainedStart:   0,
		RetainedSHA256:  outputBytesSHA256(bytes.Repeat([]byte("x"), 40)),
		DurableFileSize: new(int64(10)),
		DurableSHA256:   outputBytesSHA256(logBytes[:10]),
	})

	snapshot, err := readOutputSnapshotAtPath(path, 1<<20, false)
	if err != nil {
		t.Fatalf("tail snapshot with a torn suffix: %v", err)
	}
	if !bytes.Equal(snapshot.Content, logBytes[:10]) || snapshot.TotalBytes != 10 {
		t.Fatalf("tail = %q/%d, want the anchored prefix %q/10", snapshot.Content, snapshot.TotalBytes, logBytes[:10])
	}
}

// The same length can hide a torn suffix when the crash preserved the file's
// size but not its bytes. The anchor still matches the prefix, so recovery
// reports that prefix instead of refusing the job (which aborts restore).
func TestOutputEqualLengthTornSuffixFallsBackToTheAnchor(t *testing.T) {
	// Ten vouched bytes followed by ten torn ones, so the log is exactly the 20
	// bytes the sidecar names: the crash kept the file's size, not its contents.
	logBytes := []byte("0123456789tornbytesx")
	if len(logBytes) != 20 {
		t.Fatalf("log is %d bytes, want the sidecar's 20", len(logBytes))
	}
	path := tornSuffixFile(t, logBytes, outputMeta{
		TotalBytes:      20,
		RetainedStart:   0,
		RetainedSHA256:  outputBytesSHA256([]byte("0123456789otherbyte")),
		DurableFileSize: new(int64(10)),
		DurableSHA256:   outputBytesSHA256(logBytes[:10]),
	})

	total, visibleStart, err := OutputFileStats(path)
	if err != nil {
		t.Fatalf("OutputFileStats with an equal-length torn suffix: %v", err)
	}
	if total != 10 || visibleStart != 0 {
		t.Fatalf("OutputFileStats = %d/%d, want 10/0: the anchored prefix", total, visibleStart)
	}
	page, err := readOutputPageSnapshotAtPath(path, nil, 1<<20)
	if err != nil {
		t.Fatalf("page snapshot with an equal-length torn suffix: %v", err)
	}
	if !bytes.Equal(page.Content, logBytes[:10]) {
		t.Fatalf("page content = %q, want the anchored prefix %q", page.Content, logBytes[:10])
	}
}

// A writable reopen owns the file, so it must not append past a suffix nothing
// vouched for: it truncates to the anchored prefix and continues from there.
func TestOutputWritableReopenDropsTheTornSuffix(t *testing.T) {
	logBytes := []byte("0123456789tornbyte")
	path := tornSuffixFile(t, logBytes, outputMeta{
		TotalBytes:      40,
		RetainedStart:   0,
		RetainedSHA256:  outputBytesSHA256(bytes.Repeat([]byte("x"), 40)),
		DurableFileSize: new(int64(10)),
		DurableSHA256:   outputBytesSHA256(logBytes[:10]),
	})

	store, err := OpenOutput(path, 0)
	if err != nil {
		t.Fatalf("writable reopen with a torn suffix: %v", err)
	}
	if got := store.Len(); got != 10 {
		t.Fatalf("reopened Len = %d, want 10: the anchored prefix", got)
	}
	if _, err := store.Append([]byte("next\n")); err != nil {
		t.Fatalf("append after reopen: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat log: %v", err)
	}
	if info.Size() != 15 {
		t.Fatalf("log size = %d, want 15: the anchored prefix plus the append, with no torn bytes kept", info.Size())
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	if !bytes.Equal(got, []byte("0123456789next\n")) {
		t.Fatalf("log = %q, want the anchored prefix plus the append", got)
	}
}

// An intact anchored read verifies the window once. Hashing the whole file a
// second time doubles the cost of every ordinary read of a finished job.
func TestOutputIntactReadHashesTheFileOnce(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	store, err := OpenOutput(path, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	line := []byte("line one\n")
	if _, err := store.Append(line); err != nil {
		t.Fatalf("append: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}

	var opens int
	counter := &countingOutputOpenFS{Fs: afero.NewOsFs(), target: path, opens: &opens}
	meta, ok, err := readValidOutputMetaFs(counter, outputMetaPath(path), path, int64(len(line)))
	if err != nil || !ok {
		t.Fatalf("intact read: ok=%v err=%v", ok, err)
	}
	if meta.TotalBytes != int64(len(line)) {
		t.Fatalf("total = %d, want %d", meta.TotalBytes, len(line))
	}
	if opens != 1 {
		t.Fatalf("an intact read opened the output %d times, want 1: the verified window is the whole file", opens)
	}
}

// countingOutputOpenFS counts opens of one path, so a test can tell a single
// verification pass from a redundant second hash.
type countingOutputOpenFS struct {
	afero.Fs
	target string
	opens  *int
}

func (c *countingOutputOpenFS) Open(name string) (afero.File, error) {
	if name == c.target {
		*c.opens++
	}
	return c.Fs.Open(name)
}

// A sidecar older than the log is what an append outside the store leaves
// behind, and such an append writes whole records: the pin above recovers
// "more\n". A power crash leaves the opposite shape, a partial trailing record.
// That difference is a discriminator, so recovery can adopt a complete-record
// suffix and must refuse a torn one instead of hashing it and calling it
// validated output.
func TestOutputOlderSidecarDoesNotAdoptATornSuffix(t *testing.T) {
	vouched := []byte("keep\n")
	logBytes := append(append([]byte{}, vouched...), []byte("keepmore")...)
	path := tornSuffixFile(t, logBytes, outputMeta{
		TotalBytes:      int64(len(vouched)),
		RetainedStart:   0,
		RetainedSHA256:  outputBytesSHA256(vouched),
		DurableFileSize: new(int64(len(vouched))),
		DurableSHA256:   outputBytesSHA256(vouched),
	})

	total, retainedStart, err := OutputFileStats(path)
	if err != nil {
		t.Fatalf("OutputFileStats with an older sidecar and a torn suffix: %v", err)
	}
	if total != int64(len(vouched)) || retainedStart != 0 {
		t.Fatalf("OutputFileStats = %d/%d, want %d/0: the vouched prefix, not the torn suffix",
			total, retainedStart, len(vouched))
	}

	page, err := readOutputPageSnapshotAtPath(path, nil, 1<<20)
	if err != nil {
		t.Fatalf("page snapshot: %v", err)
	}
	if !bytes.Equal(page.Content, vouched) {
		t.Fatalf("page content = %q, want %q: the torn suffix is not output", page.Content, vouched)
	}
}

// A sidecar window can be damaged between the durable anchor and the end the
// sidecar names. The anchor still vouches for the prefix that survived, so
// recovery reports it instead of refusing: refusing fails OutputFileStats and
// aborts session restore over output that is recoverable.
func TestOutputAnchorRecoversWhenTheRecordedWindowIsDamaged(t *testing.T) {
	vouched := []byte("keep\n")
	// The log is longer than the window the sidecar names, so this takes the
	// longer-log arm. The sidecar's own checksum for that window does not match,
	// which is the case that used to refuse before trying the anchor.
	logBytes := []byte("keep\nXXXXXXXXXXXX")
	path := tornSuffixFile(t, logBytes, outputMeta{
		TotalBytes:      int64(len(vouched)),
		RetainedStart:   0,
		RetainedSHA256:  outputBytesSHA256([]byte("not these bytes")),
		DurableFileSize: new(int64(len(vouched))),
		DurableSHA256:   outputBytesSHA256(vouched),
	})

	total, retainedStart, err := OutputFileStats(path)
	if err != nil {
		t.Fatalf("OutputFileStats with a damaged recorded window: %v", err)
	}
	if total != int64(len(vouched)) || retainedStart != 0 {
		t.Fatalf("OutputFileStats = %d/%d, want %d/0: the anchored prefix", total, retainedStart, len(vouched))
	}
	page, err := readOutputPageSnapshotAtPath(path, nil, 1<<20)
	if err != nil {
		t.Fatalf("page snapshot: %v", err)
	}
	if !bytes.Equal(page.Content, vouched) {
		t.Fatalf("page content = %q, want %q", page.Content, vouched)
	}
}

func w3subSeedPendingScenario(t *testing.T, fs afero.Fs) (outPath, pendingPath, finalPath string) {
	t.Helper()
	outPath = "job.out"
	if err := afero.WriteFile(fs, outPath, []byte("0123456789"), 0o644); err != nil {
		t.Fatalf("seed output: %v", err)
	}
	pendingPath = outputPendingMetaPath(outputMetaPath(outPath))
	finalPath = outputMetaPath(outPath)
	if err := writeOutputMetaFileFs(fs, pendingPath, outputMeta{
		TotalBytes: 20, RetainedStart: 14, RetainedSHA256: outputBytesSHA256([]byte("456789")),
	}); err != nil {
		t.Fatalf("seed pending: %v", err)
	}
	if err := writeOutputMetaFileFs(fs, finalPath, outputMeta{
		TotalBytes: 14, RetainedStart: 10, RetainedSHA256: outputBytesSHA256([]byte("0123")),
	}); err != nil {
		t.Fatalf("seed final: %v", err)
	}
	return outPath, pendingPath, finalPath
}

// The consistency-rejection arms: each mutates one sidecar of the otherwise
// valid prefix-recovery triple and asserts the read is rejected with an error.
func TestReadValidPendingOutputMetaRejectsInconsistentMetadata(t *testing.T) {
	tests := []struct {
		name     string
		retained int64
		mutate   func(t *testing.T, fs afero.Fs, pendingPath, finalPath string)
	}{
		{
			name: "pending retained bytes invalid", retained: 10,
			mutate: func(t *testing.T, fs afero.Fs, pendingPath, _ string) {
				// TotalBytes < RetainedStart -> outputMetaRetainedBytes error.
				writeTestOutputMeta(t, fs, pendingPath, outputMeta{TotalBytes: 5, RetainedStart: 20})
			},
		},
		{
			name: "suffix sha mismatch", retained: 10,
			mutate: func(t *testing.T, fs afero.Fs, pendingPath, _ string) {
				// metaRetained<retained but the retained tail hash is wrong.
				writeTestOutputMeta(t, fs, pendingPath, outputMeta{TotalBytes: 20, RetainedStart: 14, RetainedSHA256: "deadbeef"})
			},
		},
		{
			name: "final meta corrupt", retained: 10,
			mutate: func(t *testing.T, fs afero.Fs, _, finalPath string) {
				// Final metadata is unparseable JSON.
				if err := afero.WriteFile(fs, finalPath, []byte("{not json"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "final meta missing", retained: 10,
			mutate: func(t *testing.T, fs afero.Fs, _, finalPath string) {
				// A valid pending prefix but no final journal to reconcile against.
				if err := fs.Remove(finalPath); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "final retained bytes invalid", retained: 10,
			mutate: func(t *testing.T, fs afero.Fs, _, finalPath string) {
				// Final TotalBytes < RetainedStart -> outputMetaRetainedBytes error.
				writeTestOutputMeta(t, fs, finalPath, outputMeta{TotalBytes: 2, RetainedStart: 10})
			},
		},
		{
			name: "final invariant mismatch", retained: 10,
			mutate: func(t *testing.T, fs afero.Fs, _, finalPath string) {
				// Final RetainedStart no longer lines up with pending's prefix.
				writeTestOutputMeta(t, fs, finalPath, outputMeta{TotalBytes: 14, RetainedStart: 5, RetainedSHA256: outputBytesSHA256([]byte("0123"))})
			},
		},
		{
			name: "metaRetained exceeds retained", retained: 5,
			mutate: func(t *testing.T, fs afero.Fs, pendingPath, finalPath string) {
				// metaRetained > retained falls to the equal-check mismatch arm.
				if err := afero.WriteFile(fs, "job.out", []byte("hello"), 0o644); err != nil {
					t.Fatal(err)
				}
				writeTestOutputMeta(t, fs, pendingPath, outputMeta{TotalBytes: 10, RetainedStart: 2})
				if err := fs.Remove(finalPath); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := afero.NewMemMapFs()
			outPath, pendingPath, finalPath := w3subSeedPendingScenario(t, fs)
			tt.mutate(t, fs, pendingPath, finalPath)
			if _, _, err := readValidPendingOutputMeta(fs, pendingPath, finalPath, outPath, tt.retained); err == nil {
				t.Fatalf("expected rejection")
			}
		})
	}
}

// The filesystem-read error arms: sweep the fault seam over the valid
// prefix-recovery scenario so that each output-file open/seek/read faults once,
// proving the suffix/prefix/full-file hash error arms surface the injected
// fault.
func TestW3Sub_ReadValidPendingMeta_HashReadFaultArms(t *testing.T) {
	errs := faultSweep(t, 48,
		func(base afero.Fs) {
			w3subSeedPendingScenario(t, base)
		},
		func(fs afero.Fs) error {
			outPath := "job.out"
			_, _, err := readValidPendingOutputMeta(fs,
				outputPendingMetaPath(outputMetaPath(outPath)), outputMetaPath(outPath), outPath, 10)
			return err
		},
	)
	assertArmReached(t, errs, "jobstore: open output for metadata hash")
	assertArmReached(t, errs, "jobstore: seek output for metadata hash")
	assertArmReached(t, errs, "jobstore: hash output metadata")
}

// The equal-branch full-file hash open faults through the seam.
func TestW3Sub_ReadValidPendingMeta_ExactHashFaultArm(t *testing.T) {
	errs := faultSweep(t, 24,
		func(base afero.Fs) {
			if err := afero.WriteFile(base, "j.out", []byte("hello"), 0o644); err != nil {
				t.Fatalf("seed output: %v", err)
			}
			if err := writeOutputMetaFileFs(base, outputPendingMetaPath(outputMetaPath("j.out")),
				outputMeta{TotalBytes: 5, RetainedStart: 0, RetainedSHA256: outputBytesSHA256([]byte("hello"))}); err != nil {
				t.Fatalf("seed pending: %v", err)
			}
		},
		func(fs afero.Fs) error {
			_, _, err := readValidPendingOutputMeta(fs,
				outputPendingMetaPath(outputMetaPath("j.out")), outputMetaPath("j.out"), "j.out", 5)
			return err
		},
	)
	assertArmReached(t, errs, "jobstore: open output for metadata hash")
}

// writeOutputMetaFileFs guards its tmp-file Write against a short write and its
// Close against an error; the fault seam (fuzz/fault) never short-writes and
// does not intercept Close, so those two durable-write arms need a purpose-built
// filesystem double that fails exactly those File operations. closeErr and
// statErr are the errors every file it hands out returns from Close and Stat.
type badWriteFs struct {
	afero.Fs
	shortWrite bool
	closeErr   error
	statErr    error
}

func (b badWriteFs) Open(name string) (afero.File, error) {
	f, err := b.Fs.Open(name)
	if err != nil {
		return nil, err
	}
	return &badWriteFile{File: f, shortWrite: b.shortWrite, closeErr: b.closeErr, statErr: b.statErr}, nil
}

func (b badWriteFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := b.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &badWriteFile{File: f, shortWrite: b.shortWrite, closeErr: b.closeErr, statErr: b.statErr}, nil
}

type badWriteFile struct {
	afero.File
	shortWrite bool
	closeErr   error
	statErr    error
}

func (b *badWriteFile) Stat() (os.FileInfo, error) {
	if b.statErr != nil {
		return nil, b.statErr
	}
	return b.File.Stat()
}

func (b *badWriteFile) Write(p []byte) (int, error) {
	if b.shortWrite && len(p) > 0 {
		// Write one fewer byte and report the short count without an error, so
		// writeOutputMetaFileFs takes its n != len(b) arm rather than its err arm.
		n, err := b.File.Write(p[:len(p)-1])
		if err != nil {
			return n, err
		}
		return n, nil
	}
	return b.File.Write(p)
}

func (b *badWriteFile) Close() error {
	_ = b.File.Close()
	return b.closeErr
}

func TestW3Sub_WriteOutputMetaFileFs_ShortWriteAndCloseArms(t *testing.T) {
	t.Run("short write", func(t *testing.T) {
		fs := badWriteFs{Fs: afero.NewMemMapFs(), shortWrite: true}
		if err := writeOutputMetaFileFs(fs, "meta.json", outputMeta{TotalBytes: 1}); err == nil {
			t.Fatalf("expected short-write error")
		}
	})
	t.Run("close error", func(t *testing.T) {
		fs := badWriteFs{Fs: afero.NewMemMapFs(), closeErr: errors.New("injected close error")}
		if err := writeOutputMetaFileFs(fs, "meta.json", outputMeta{TotalBytes: 1}); err == nil {
			t.Fatalf("expected close error")
		}
	})
}

func TestReadOutputSnapshotRetentionPruned(t *testing.T) {
	path, f := newOutputSnapshotFile(t, 5, "abcdefgh")

	got, err := ReadOutputSnapshotFromFile(path, f, 1024, false)
	if err != nil {
		t.Fatalf("ReadOutputSnapshotFromFile: %v", err)
	}
	if string(got.Content) != "defgh" || got.TotalBytes != 8 || got.RetainedStart != 3 || !got.Truncated {
		t.Fatalf("snapshot = %+v, want retained tail defgh at lifetime offset 3", got)
	}
}

// requireMetadataCorruption pins that stable metadata the writer never
// produces is reported as corruption, never as a retryable concurrent change.
func requireMetadataCorruption(t *testing.T, err error) {
	t.Helper()
	if err == nil || errors.Is(err, ErrOutputChangedDuringRead) || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("error = %v, want durable metadata corruption", err)
	}
}

func TestReadOutputSnapshotRejectsMalformedMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	if err := os.WriteFile(path, []byte("abc"), 0o644); err != nil {
		t.Fatalf("write output: %v", err)
	}
	if err := os.WriteFile(outputMetaPath(path), []byte("not-json\n"), 0o644); err != nil {
		t.Fatalf("write metadata: %v", err)
	}

	_, err := readOutputSnapshotAtPath(path, 3, false)
	requireMetadataCorruption(t, err)
}

// An output file shorter than the pending metadata's retained tail is a state
// the writer never produces, live or crashed, because the tail rewrite replaces
// the output atomically.
func TestReadOutputSnapshotTruncatedBelowPendingTailIsCorruption(t *testing.T) {
	for name, retained := range map[string][]byte{
		"empty-file":   nil,
		"partial-tail": []byte("fg"),
	} {
		t.Run(name, func(t *testing.T) {
			fs := afero.NewOsFs()
			path := filepath.Join(t.TempDir(), "job.log")
			if err := afero.WriteFile(fs, path, retained, 0o644); err != nil {
				t.Fatalf("write truncated output: %v", err)
			}
			metaPath := outputMetaPath(path)
			// The final metadata is the previous cycle's; the pending metadata
			// claims a 5-byte retained tail the file no longer holds.
			if err := writeSnapshotMetadataFile(fs, metaPath, []byte("abcde"), 10, 5); err != nil {
				t.Fatalf("write final metadata: %v", err)
			}
			if err := writeSnapshotMetadataFile(fs, outputPendingMetaPath(metaPath), []byte("fghij"), 15, 10); err != nil {
				t.Fatalf("write pending metadata: %v", err)
			}

			_, err := readOutputWindowSnapshotAtPath(path, 10, 5)
			requireMetadataCorruption(t, err)
			_, err = readOutputSnapshotAtPath(path, 5, false)
			requireMetadataCorruption(t, err)
		})
	}
}

func TestReadOutputWindowSnapshotPendingMetadataMismatchRemainsCorruption(t *testing.T) {
	fs := afero.NewOsFs()
	path := filepath.Join(t.TempDir(), "job.log")
	const content = "AAAA"
	mustWriteSnapshotFixture(t, fs, path, []byte(content), 4, 0)
	if err := writeSnapshotMetadataFile(fs, outputPendingMetaPath(outputMetaPath(path)), []byte("BBBB"), 4, 0); err != nil {
		t.Fatalf("write pending metadata: %v", err)
	}

	_, err := readOutputWindowSnapshotAtPath(path, 0, len(content))
	requireMetadataCorruption(t, err)
}

func TestReadOutputSnapshotRejectsRollbackStaleAndRepeatedHashPendingMetadata(t *testing.T) {
	for name, tc := range map[string]struct {
		output       string
		finalContent string
		finalTotal   int64
		finalStart   int64
		pending      string
		pendingTotal int64
		pendingStart int64
	}{
		"rollback": {
			output: "BBBB", finalContent: "BBBB", finalTotal: 8, finalStart: 4,
			pending: "AAAA", pendingTotal: 4, pendingStart: 0,
		},
		"stale pending generation": {
			output: "BBBB", finalContent: "BBBB", finalTotal: 12, finalStart: 8,
			pending: "AAAA", pendingTotal: 8, pendingStart: 4,
		},
		"repeated hash does not match output": {
			output: "CCCC", finalContent: "AAAA", finalTotal: 4, finalStart: 0,
			pending: "AAAA", pendingTotal: 8, pendingStart: 4,
		},
	} {
		t.Run(name, func(t *testing.T) {
			fs := afero.NewOsFs()
			path := filepath.Join(t.TempDir(), "job.log")
			if err := afero.WriteFile(fs, path, []byte(tc.output), 0o644); err != nil {
				t.Fatalf("write output: %v", err)
			}
			if err := writeSnapshotMetadataFile(fs, outputMetaPath(path), []byte(tc.finalContent), tc.finalTotal, tc.finalStart); err != nil {
				t.Fatalf("write final metadata: %v", err)
			}
			if err := writeSnapshotMetadataFile(fs, outputPendingMetaPath(outputMetaPath(path)), []byte(tc.pending), tc.pendingTotal, tc.pendingStart); err != nil {
				t.Fatalf("write pending metadata: %v", err)
			}

			_, err := readOutputWindowSnapshotAtPath(path, 0, len(tc.output))
			requireMetadataCorruption(t, err)
			_, err = readOutputSnapshotAtPath(path, len(tc.output), false)
			requireMetadataCorruption(t, err)
		})
	}
}

func mustWriteSnapshotFixture(t *testing.T, fs afero.Fs, path string, content []byte, total, retainedStart int64) {
	t.Helper()
	if err := writeSnapshotFixture(fs, path, content, total, retainedStart); err != nil {
		t.Fatalf("write snapshot fixture: %v", err)
	}
}

func writeSnapshotFixture(fs afero.Fs, path string, content []byte, total, retainedStart int64) error {
	if err := afero.WriteFile(fs, path, content, 0o644); err != nil {
		return err
	}
	return writeSnapshotMetadata(fs, path, content, total, retainedStart)
}

func writeSnapshotMetadata(fs afero.Fs, path string, content []byte, total, retainedStart int64) error {
	return writeSnapshotMetadataFile(fs, outputMetaPath(path), content, total, retainedStart)
}

func writeSnapshotMetadataFile(fs afero.Fs, metaPath string, content []byte, total, retainedStart int64) error {
	sum := sha256.Sum256(content)
	meta, err := json.Marshal(outputMeta{
		TotalBytes:     total,
		RetainedStart:  retainedStart,
		RetainedSHA256: hex.EncodeToString(sum[:]),
	})
	if err != nil {
		return err
	}
	return afero.WriteFile(fs, metaPath, append(meta, '\n'), 0o644)
}

func TestReadOutputSnapshotFromFilePinsOpenedOutput(t *testing.T) {
	for _, replacement := range []string{"regular", "symlink", "fifo"} {
		for _, api := range []string{"snapshot", "window", "page"} {
			t.Run(replacement+"/"+api, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "job.log")
				const original = "opened output\n"
				mustWriteSnapshotFixture(t, afero.NewOsFs(), path, []byte(original), int64(len(original)), 0)

				f, err := os.Open(path)
				if err != nil {
					t.Fatalf("open original output: %v", err)
				}
				t.Cleanup(func() { _ = f.Close() })
				if err := os.Remove(path); err != nil {
					t.Fatalf("remove output leaf: %v", err)
				}
				switch replacement {
				case "regular":
					if err := os.WriteFile(path, []byte("replacement output must not be read\n"), 0o600); err != nil {
						t.Fatalf("write replacement: %v", err)
					}
				case "symlink":
					target := filepath.Join(dir, "replacement.log")
					if err := os.WriteFile(target, []byte("symlink target must not be read\n"), 0o600); err != nil {
						t.Fatalf("write symlink target: %v", err)
					}
					if err := os.Symlink(target, path); err != nil {
						t.Skipf("symlinks unavailable: %v", err)
					}
				case "fifo":
					if _, err := exec.LookPath("mkfifo"); err != nil {
						t.Skip("mkfifo unavailable")
					}
					if out, err := exec.Command("mkfifo", path).CombinedOutput(); err != nil {
						t.Skipf("mkfifo unavailable: %v (%s)", err, out)
					}
				}

				type result struct {
					content []byte
					err     error
				}
				done := make(chan result, 1)
				go func() {
					if api == "snapshot" {
						got, err := ReadOutputSnapshotFromFile(path, f, 1024, false)
						done <- result{content: got.Content, err: err}
						return
					}
					if api == "page" {
						got, err := ReadOutputPageSnapshotFromFile(path, f, nil, 1024)
						done <- result{content: got.Content, err: err}
						return
					}
					got, err := ReadOutputWindowSnapshotFromFile(path, f, 0, 1024)
					done <- result{content: got.Content, err: err}
				}()

				select {
				case got := <-done:
					if !errors.Is(got.err, ErrOutputChangedDuringRead) {
						t.Fatalf("fd snapshot error = %v, want ErrOutputChangedDuringRead", got.err)
					}
					if len(got.content) != 0 {
						t.Fatalf("content = %q, want no bytes from replacement generation", got.content)
					}
				case <-time.After(3 * time.Second):
					if replacement == "fifo" {
						unblock, err := os.OpenFile(path, os.O_RDWR, 0)
						if err == nil {
							_ = unblock.Close()
						}
					}
					t.Fatal("fd snapshot blocked after the output path was replaced")
				}
			})
		}
	}
}

func TestReadOutputSnapshotFromFileRejectsNilFile(t *testing.T) {
	if _, err := ReadOutputSnapshotFromFile("unused", nil, 1, false); err == nil {
		t.Fatal("ReadOutputSnapshotFromFile(nil) succeeded")
	}
	if _, err := ReadOutputWindowSnapshotFromFile("unused", nil, 0, 1); err == nil {
		t.Fatal("ReadOutputWindowSnapshotFromFile(nil) succeeded")
	}
	if _, err := ReadOutputPageSnapshotFromFile("unused", nil, nil, 1); err == nil {
		t.Fatal("ReadOutputPageSnapshotFromFile(nil) succeeded")
	}
}

func TestReadOutputSnapshotFromFileParity(t *testing.T) {
	t.Run("full tail", func(t *testing.T) {
		path, f := newOutputSnapshotFile(t, 1024, "full output\n")
		got, err := ReadOutputSnapshotFromFile(path, f, 1024, false)
		if err != nil {
			t.Fatalf("ReadOutputSnapshotFromFile: %v", err)
		}
		if string(got.Content) != "full output\n" || got.TotalBytes != 12 || got.RetainedStart != 0 || got.Truncated {
			t.Fatalf("snapshot = %+v, want complete 12-byte output", got)
		}
	})

	t.Run("truncated head", func(t *testing.T) {
		path, f := newOutputSnapshotFile(t, 1024, "abcdefgh")
		got, err := ReadOutputSnapshotFromFile(path, f, 3, true)
		if err != nil {
			t.Fatalf("ReadOutputSnapshotFromFile: %v", err)
		}
		if string(got.Content) != "abc" || got.TotalBytes != 8 || got.RetainedStart != 0 || !got.Truncated {
			t.Fatalf("snapshot = %+v, want truncated head abc", got)
		}
	})

	t.Run("rune window edges", func(t *testing.T) {
		path, f := newOutputSnapshotFile(t, 1024, "😀😀")
		for _, fromHead := range []bool{true, false} {
			got, err := ReadOutputSnapshotFromFile(path, f, 6, fromHead)
			if err != nil {
				t.Fatalf("ReadOutputSnapshotFromFile(fromHead=%v): %v", fromHead, err)
			}
			if string(got.Content) != "😀" || got.TotalBytes != 8 || !got.Truncated {
				t.Fatalf("snapshot = %+v, want one whole rune", got)
			}
		}
	})

	t.Run("invalid limit", func(t *testing.T) {
		path, f := newOutputSnapshotFile(t, 1024, "data")
		if _, err := ReadOutputSnapshotFromFile(path, f, -1, false); !errors.Is(err, ErrInvalidLimit) {
			t.Fatalf("error = %v, want ErrInvalidLimit", err)
		}
	})
}

func TestReadOutputWindowSnapshotFromFileParity(t *testing.T) {
	path, f := newOutputSnapshotFile(t, 5, "abcdefgh") // retained "defgh" at lifetime offset 3

	got, err := ReadOutputWindowSnapshotFromFile(path, f, 4, 3)
	if err != nil {
		t.Fatalf("ReadOutputWindowSnapshotFromFile: %v", err)
	}
	if string(got.Content) != "efg" || got.Start != 4 || got.End != 7 || got.TotalBytes != 8 || got.RetainedStart != 3 || !got.Truncated {
		t.Fatalf("snapshot = %+v, want efg at lifetime [4,7) of retained [3,8)", got)
	}

	for _, tc := range []struct {
		name      string
		offset    int64
		maxBytes  int
		wantError error
	}{
		{name: "negative offset", offset: -1, maxBytes: 1, wantError: ErrInvalidOffset},
		{name: "pruned offset", offset: 2, maxBytes: 1, wantError: ErrOutputPruned},
		{name: "beyond EOF", offset: 9, maxBytes: 1, wantError: ErrInvalidOffset},
		{name: "negative limit", offset: 3, maxBytes: -1, wantError: ErrInvalidLimit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ReadOutputWindowSnapshotFromFile(path, f, tc.offset, tc.maxBytes); !errors.Is(err, tc.wantError) {
				t.Fatalf("error = %v, want %v", err, tc.wantError)
			}
		})
	}

	eof, err := ReadOutputWindowSnapshotFromFile(path, f, 8, 16)
	if err != nil {
		t.Fatalf("EOF window: %v", err)
	}
	if len(eof.Content) != 0 || eof.Start != 8 || eof.End != 8 || eof.TotalBytes != 8 || eof.RetainedStart != 3 {
		t.Fatalf("EOF snapshot = %+v", eof)
	}
}

func TestObserveOutputSnapshotFromFileDetectsAppend(t *testing.T) {
	path, f := newOutputSnapshotFile(t, 1024, "seed\n")
	before, err := observeOutputSnapshotFromFile(afero.NewOsFs(), path, f)
	if err != nil {
		t.Fatalf("observe before append: %v", err)
	}

	appendFile, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatalf("open append handle: %v", err)
	}
	if _, err := appendFile.WriteString("next\n"); err != nil {
		_ = appendFile.Close()
		t.Fatalf("append output: %v", err)
	}
	if err := appendFile.Close(); err != nil {
		t.Fatalf("close append handle: %v", err)
	}

	after, err := observeOutputSnapshotFromFile(afero.NewOsFs(), path, f)
	if err != nil {
		t.Fatalf("observe after append: %v", err)
	}
	if !after.changedFrom(before) {
		t.Fatalf("append was not detected: before=%+v after=%+v", before, after)
	}
}

func TestObserveOutputSnapshotFromFileDetectsMetadataChanges(t *testing.T) {
	path, f := newOutputSnapshotFile(t, 1024, "seed\n")
	fs := afero.NewOsFs()
	metaPath := outputMetaPath(path)
	pendingPath := outputPendingMetaPath(metaPath)

	before, err := observeOutputSnapshotFromFile(fs, path, f)
	if err != nil {
		t.Fatalf("observe baseline: %v", err)
	}
	same, err := observeOutputSnapshotFromFile(fs, path, f)
	if err != nil {
		t.Fatalf("observe unchanged: %v", err)
	}
	if same.changedFrom(before) {
		t.Fatalf("unchanged snapshot reported stale: before=%+v after=%+v", before, same)
	}

	if err := writeSnapshotMetadataFile(fs, pendingPath, []byte("seed\n"), 5, 0); err != nil {
		t.Fatalf("write pending metadata: %v", err)
	}
	afterPending, err := observeOutputSnapshotFromFile(fs, path, f)
	if err != nil {
		t.Fatalf("observe after pending metadata: %v", err)
	}
	if !afterPending.changedFrom(before) {
		t.Fatalf("pending metadata publication was not detected: before=%+v after=%+v", before, afterPending)
	}

	if err := writeSnapshotMetadataFile(fs, metaPath, []byte("other"), 5, 0); err != nil {
		t.Fatalf("replace final metadata: %v", err)
	}
	afterFinal, err := observeOutputSnapshotFromFile(fs, path, f)
	if err != nil {
		t.Fatalf("observe after final metadata change: %v", err)
	}
	if !afterFinal.changedFrom(afterPending) {
		t.Fatalf("final metadata replacement was not detected: before=%+v after=%+v", afterPending, afterFinal)
	}
}

func TestReadOutputWindowSnapshotFromFileConcurrentAppend(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	o, err := CreateOutputNoSync(path, 1<<20)
	if err != nil {
		t.Fatalf("create output: %v", err)
	}
	t.Cleanup(func() { _ = o.Close() })
	appendOutput(t, o, "seed\n")
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open output: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })

	var finished atomic.Bool
	done := make(chan error, 1)
	go func() {
		defer finished.Store(true)
		for range 150 {
			if _, err := o.Append([]byte("append-line\n")); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()

	successes := 0
	for !finished.Load() || successes == 0 {
		got, err := ReadOutputWindowSnapshotFromFile(path, f, 0, 31)
		if errors.Is(err, ErrOutputChangedDuringRead) {
			continue
		}
		if err != nil {
			t.Fatalf("ReadOutputWindowSnapshotFromFile: %v", err)
		}
		successes++
		if got.Start != 0 || got.End < got.Start || got.End > got.TotalBytes || int64(len(got.Content)) != got.End-got.Start {
			t.Fatalf("inconsistent fd snapshot = %+v", got)
		}
	}
	if err := <-done; err != nil {
		t.Fatalf("append: %v", err)
	}
}

func TestReadOutputSnapshotFromFilePreservesPostReadObservationError(t *testing.T) {
	for _, api := range []string{"snapshot", "window", "page"} {
		t.Run(api, func(t *testing.T) {
			read := func(fault bool) (int, error) {
				path, f := newOutputSnapshotFile(t, 1024, "stable\n")
				fs := &fdPostReadObservationFaultFS{Fs: afero.NewOsFs(), path: path, fault: fault}
				var err error
				switch api {
				case "snapshot":
					_, err = readOutputSnapshotFromFileOnce(fs, path, f, 1024, false)
				case "page":
					_, err = readOutputPageSnapshotFromFileOnce(fs, path, f, nil, 1024)
				default:
					_, err = readOutputWindowSnapshotFromFileOnce(fs, path, f, 0, 1024)
				}
				return fs.metaOpens, err
			}
			// The precondition: without the fault, the attempt's change is the
			// read's result, and the second metadata open is the observation
			// after the attempt.
			if opens, err := read(false); !errors.Is(err, errOutputChanged) || opens != 2 {
				t.Fatalf("unfaulted read = %v after %d metadata opens, want errOutputChanged after 2", err, opens)
			}
			if _, err := read(true); !errors.Is(err, errFDPostReadObservation) || errors.Is(err, errOutputChanged) {
				t.Fatalf("error = %v, want original post-read observation error", err)
			}
		})
	}
}

func TestReadOutputSnapshotFromFileDetectsPrunedGeneration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	o, err := CreateOutputNoSync(path, 4)
	if err != nil {
		t.Fatalf("create output: %v", err)
	}
	t.Cleanup(func() { _ = o.Close() })
	appendOutput(t, o, "AAAA")

	stale, err := os.Open(path)
	if err != nil {
		t.Fatalf("open pre-prune output: %v", err)
	}
	t.Cleanup(func() { _ = stale.Close() })
	// Five bytes take the file past twice the cap, so this append compacts
	// and replaces the file the stale descriptor still holds.
	appendOutput(t, o, "BBBBB")

	if _, err := ReadOutputSnapshotFromFile(path, stale, 4, false); !errors.Is(err, ErrOutputChangedDuringRead) {
		t.Fatalf("stale snapshot error = %v, want ErrOutputChangedDuringRead", err)
	}
	if _, err := ReadOutputWindowSnapshotFromFile(path, stale, o.RetainedStart(), 4); !errors.Is(err, ErrOutputChangedDuringRead) {
		t.Fatalf("stale window error = %v, want ErrOutputChangedDuringRead", err)
	}
	if _, err := ReadOutputPageSnapshotFromFile(path, stale, nil, 4); !errors.Is(err, ErrOutputChangedDuringRead) {
		t.Fatalf("stale page error = %v, want ErrOutputChangedDuringRead", err)
	}

	fresh, err := os.Open(path)
	if err != nil {
		t.Fatalf("open post-prune output: %v", err)
	}
	t.Cleanup(func() { _ = fresh.Close() })
	got, err := ReadOutputWindowSnapshotFromFile(path, fresh, o.RetainedStart(), 4)
	if err != nil {
		t.Fatalf("fresh window: %v", err)
	}
	if string(got.Content) != "BBBB" {
		t.Fatalf("fresh content = %q, want post-prune bytes", got.Content)
	}
}

func TestReadOutputWindowSnapshotFromFileConcurrentAppendAndPrune(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	o, err := CreateOutputNoSync(path, 128)
	if err != nil {
		t.Fatalf("create output: %v", err)
	}
	t.Cleanup(func() { _ = o.Close() })
	appendOutput(t, o, "seed\n")

	readWithFreshRetry := func(offset int64) (OutputWindowSnapshot, error) {
		for attempt := range 2 {
			f, err := os.Open(path)
			if err != nil {
				return OutputWindowSnapshot{}, err
			}
			snapshot, readErr := ReadOutputWindowSnapshotFromFile(path, f, offset, 31)
			closeErr := f.Close()
			if readErr == nil && closeErr != nil {
				return OutputWindowSnapshot{}, closeErr
			}
			if errors.Is(readErr, ErrOutputChangedDuringRead) && attempt == 0 {
				continue
			}
			return snapshot, readErr
		}
		panic("unreachable")
	}

	var finished atomic.Bool
	done := make(chan error, 1)
	go func() {
		defer finished.Store(true)
		for range 150 {
			if _, err := o.Append([]byte("append-line\n")); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()

	successes := 0
	for !finished.Load() || successes == 0 {
		got, err := readWithFreshRetry(o.RetainedStart())
		if errors.Is(err, ErrOutputChangedDuringRead) || errors.Is(err, ErrOutputPruned) {
			continue
		}
		if err != nil {
			t.Fatalf("ReadOutputWindowSnapshotFromFile: %v", err)
		}
		successes++
		if got.Start < got.RetainedStart || got.End < got.Start || got.End > got.TotalBytes || int64(len(got.Content)) != got.End-got.Start {
			t.Fatalf("inconsistent fd snapshot = %+v", got)
		}
	}
	if err := <-done; err != nil {
		t.Fatalf("append: %v", err)
	}
}

var errFDPostReadObservation = errors.New("fd snapshot test: post-read observation fault")

// fdPostReadObservationFaultFS makes a descriptor read's attempt see a real
// change. During the observation before the attempt it renames a new file
// over the path, so the attempt's generation check returns errOutputChanged
// without reading metadata. When fault is set, it then fails the next
// metadata open, which is the observation after the attempt.
type fdPostReadObservationFaultFS struct {
	afero.Fs
	path      string
	fault     bool
	metaOpens int
}

func (fs *fdPostReadObservationFaultFS) Open(name string) (afero.File, error) {
	if name == outputMetaPath(fs.path) {
		fs.metaOpens++
		switch fs.metaOpens {
		case 1:
			replacement := fs.path + ".replacement"
			if err := os.WriteFile(replacement, []byte("replaced\n"), 0o600); err != nil {
				return nil, err
			}
			if err := os.Rename(replacement, fs.path); err != nil {
				return nil, err
			}
		case 2:
			if fs.fault {
				return nil, errFDPostReadObservation
			}
		}
	}
	return fs.Fs.Open(name)
}

func newOutputSnapshotFile(t *testing.T, maxRetained int64, content string) (string, *os.File) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "job.log")
	o, err := CreateOutputNoSync(path, maxRetained)
	if err != nil {
		t.Fatalf("create output: %v", err)
	}
	appendOutput(t, o, content)
	if err := o.Close(); err != nil {
		t.Fatalf("close output: %v", err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open output: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return path, f
}

func TestReadOutputWindowSnapshotFromFilePreservesRawBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "job.log")
	want := []byte{0xf0, 0x9f, 0x98}
	mustWriteSnapshotFixture(t, afero.NewOsFs(), path, want, 3, 0)
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open output: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })

	got, err := ReadOutputWindowSnapshotFromFile(path, f, 0, len(want))
	if err != nil {
		t.Fatalf("ReadOutputWindowSnapshotFromFile: %v", err)
	}
	if !bytes.Equal(got.Content, want) || got.Start != 0 || got.End != 3 {
		t.Fatalf("snapshot = %+v content=%x, want exact bytes %x", got, got.Content, want)
	}
}

// metaOpenCountingFS counts opens of path's metadata sidecar.
type metaOpenCountingFS struct {
	afero.Fs
	path      string
	metaOpens int
}

func (fs *metaOpenCountingFS) Open(name string) (afero.File, error) {
	if name == outputMetaPath(fs.path) {
		fs.metaOpens++
	}
	return fs.Fs.Open(name)
}

// A descriptor read opens the sidecar once per observation (before and after)
// and once for its single metadata validation, which hashes the retained file.
func TestReadOutputSnapshotFromFileValidatesMetadataOnce(t *testing.T) {
	for _, api := range []string{"snapshot", "window", "page"} {
		t.Run(api, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "job.log")
			const content = "retained output\n"
			mustWriteSnapshotFixture(t, afero.NewOsFs(), path, []byte(content), int64(len(content)), 0)
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = f.Close() })
			fs := &metaOpenCountingFS{Fs: afero.NewOsFs(), path: path}
			var got []byte
			switch api {
			case "snapshot":
				snapshot, err := readOutputSnapshotFromFileOnce(fs, path, f, 1024, true)
				if err != nil {
					t.Fatal(err)
				}
				got = snapshot.Content
			case "window":
				snapshot, err := readOutputWindowSnapshotFromFileOnce(fs, path, f, 0, 1024)
				if err != nil {
					t.Fatal(err)
				}
				got = snapshot.Content
			default:
				snapshot, err := readOutputPageSnapshotFromFileOnce(fs, path, f, nil, 1024)
				if err != nil {
					t.Fatal(err)
				}
				got = snapshot.Content
			}
			if string(got) != content {
				t.Fatalf("content = %q, want %q", got, content)
			}
			const observations = 2
			if fs.metaOpens != observations+1 {
				t.Fatalf("metadata opened %d times, want %d observations and one validation", fs.metaOpens, observations)
			}
		})
	}
}

// openedOutputRead opens path and hands the descriptor to read, the way
// production callers pin an output before snapshotting it.
func openedOutputRead[T any](path string, read func(f *os.File) (T, error)) (T, error) {
	f, err := os.Open(path)
	if err != nil {
		var zero T
		return zero, err
	}
	defer func() { _ = f.Close() }()
	return read(f)
}

func readOutputSnapshotAtPath(path string, maxBytes int, fromHead bool) (OutputSnapshot, error) {
	return openedOutputRead(path, func(f *os.File) (OutputSnapshot, error) {
		return ReadOutputSnapshotFromFile(path, f, maxBytes, fromHead)
	})
}

func readOutputWindowSnapshotAtPath(path string, offset int64, maxBytes int) (OutputWindowSnapshot, error) {
	return openedOutputRead(path, func(f *os.File) (OutputWindowSnapshot, error) {
		return ReadOutputWindowSnapshotFromFile(path, f, offset, maxBytes)
	})
}

func readOutputPageSnapshotAtPath(path string, beforeBytes *int64, maxBytes int) (OutputWindowSnapshot, error) {
	return openedOutputRead(path, func(f *os.File) (OutputWindowSnapshot, error) {
		return ReadOutputPageSnapshotFromFile(path, f, beforeBytes, maxBytes)
	})
}

func TestOutputPageSelectsLatestAndBackwardRanges(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "job.log")
	output, err := CreateOutputNoSync(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = output.Close() })
	appendOutput(t, output, strings.Repeat("p", 100)+strings.Repeat("s", 100))
	// The descriptor resolves the sidecar, which publishes at the barrier.
	if err := output.Flush(); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	for _, reader := range []struct {
		name string
		read func(*int64, int) (OutputWindowSnapshot, error)
	}{
		{"store", output.ReadPage},
		{"descriptor", func(before *int64, maxBytes int) (OutputWindowSnapshot, error) {
			return ReadOutputPageSnapshotFromFile(path, f, before, maxBytes)
		}},
	} {
		t.Run(reader.name, func(t *testing.T) {
			for _, tc := range []struct {
				name   string
				before *int64
				max    int
				start  int64
				end    int64
				err    error
			}{
				{"latest", nil, 64, 136, 200, nil},
				{"backward", pageOffset(184), 64, 120, 184, nil},
				{"clip calculated start", pageOffset(120), 64, 100, 120, nil},
				{"at floor", pageOffset(100), 64, 100, 100, nil},
				{"at total", pageOffset(200), 64, 136, 200, nil},
				{"below floor", pageOffset(99), 64, 0, 0, ErrOutputPruned},
				{"explicit zero is pruned", pageOffset(0), 64, 0, 0, ErrOutputPruned},
				{"beyond total", pageOffset(201), 64, 0, 0, ErrInvalidOffset},
				{"negative before", pageOffset(-1), 64, 0, 0, ErrInvalidOffset},
				{"zero limit", nil, 0, 0, 0, ErrInvalidOffset},
				{"negative limit", nil, -1, 0, 0, ErrInvalidOffset},
			} {
				t.Run(tc.name, func(t *testing.T) {
					got, readErr := reader.read(tc.before, tc.max)
					if !errors.Is(readErr, tc.err) {
						t.Fatalf("error = %v, want %v", readErr, tc.err)
					}
					if got.TotalBytes != 200 || got.RetainedStart != 100 {
						t.Fatalf("bounds = total %d, floor %d, want 200, 100", got.TotalBytes, got.RetainedStart)
					}
					if tc.err != nil {
						if len(got.Content) != 0 {
							t.Fatalf("rejected selector returned bytes %x", got.Content)
						}
						return
					}
					if got.Start != tc.start || got.End != tc.end {
						t.Fatalf("range = [%d,%d), want [%d,%d)", got.Start, got.End, tc.start, tc.end)
					}
					want := bytes.Repeat([]byte("s"), int(tc.end-tc.start))
					if !bytes.Equal(got.Content, want) {
						t.Fatalf("bytes = %x, want %x", got.Content, want)
					}
				})
			}
		})
	}
}

func TestOutputPagePreservesRawUnicodeAndMalformedBytes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		input   []byte
		before  *int64
		max     int
		start   int64
		end     int64
		content []byte
	}{
		{"two byte suffix", []byte{0x61, 0x62, 0xc3, 0xa9, 0x63, 0x64}, nil, 3, 3, 6, []byte{0xa9, 0x63, 0x64}},
		{"two byte prefix", []byte{0x61, 0x62, 0xc3, 0xa9, 0x63, 0x64}, pageOffset(3), 3, 0, 3, []byte{0x61, 0x62, 0xc3}},
		{"four byte suffix", []byte{0x61, 0x62, 0x63, 0xf0, 0x9f, 0x98, 0x80, 0x78, 0x79, 0x7a}, nil, 5, 5, 10, []byte{0x98, 0x80, 0x78, 0x79, 0x7a}},
		{"four byte prefix", []byte{0x61, 0x62, 0x63, 0xf0, 0x9f, 0x98, 0x80, 0x78, 0x79, 0x7a}, pageOffset(5), 5, 0, 5, []byte{0x61, 0x62, 0x63, 0xf0, 0x9f}},
		{"malformed", []byte{0xff, 0xc3, 0x28}, nil, 3, 0, 3, []byte{0xff, 0xc3, 0x28}},
		{"explicit zero", []byte("abcd"), pageOffset(0), 4, 0, 0, nil},
		{"empty output", nil, nil, 4, 0, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "job.log")
			output, err := CreateOutputNoSync(path, 1024)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = output.Close() })
			if len(tc.input) > 0 {
				appendOutput(t, output, string(tc.input))
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = f.Close() })
			for _, read := range []func(*int64, int) (OutputWindowSnapshot, error){
				output.ReadPage,
				func(before *int64, maxBytes int) (OutputWindowSnapshot, error) {
					return ReadOutputPageSnapshotFromFile(path, f, before, maxBytes)
				},
			} {
				got, err := read(tc.before, tc.max)
				if err != nil {
					t.Fatal(err)
				}
				if got.Start != tc.start || got.End != tc.end || got.TotalBytes != int64(len(tc.input)) || got.RetainedStart != 0 || !bytes.Equal(got.Content, tc.content) {
					t.Fatalf("snapshot = %+v, want [%d,%d) bytes %x, total %d, floor 0", got, tc.start, tc.end, tc.content, len(tc.input))
				}
			}
		})
	}
}

func TestOutputPageEmptyRetainedInterval(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "job.log")
	mustWriteSnapshotFixture(t, afero.NewOsFs(), path, nil, 37, 37)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	for _, read := range []func(*int64, int) (OutputWindowSnapshot, error){
		func(before *int64, maxBytes int) (OutputWindowSnapshot, error) {
			return ReadOutputPageSnapshotFromFile(path, f, before, maxBytes)
		},
	} {
		got, err := read(nil, 64)
		if err != nil || got.Start != 37 || got.End != 37 || got.TotalBytes != 37 || got.RetainedStart != 37 || len(got.Content) != 0 {
			t.Fatalf("snapshot = %+v, error %v, want empty [37,37), total/floor 37", got, err)
		}
	}
}

func TestOutputPageStoreHoldsMutexAcrossSelectionAndRead(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "job.log")
	output, err := CreateOutputNoSync(path, 1024)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = output.Close() })
	appendOutput(t, output, "AAAA")
	gate := &pageOutputGateFS{Fs: output.fs, path: path, entered: make(chan struct{}), release: make(chan struct{})}
	var release sync.Once
	unblock := func() { release.Do(func() { close(gate.release) }) }
	t.Cleanup(unblock)
	output.fs = gate
	done := make(chan pageReadResult, 1)
	go func() {
		got, err := output.ReadPage(nil, 4)
		done <- pageReadResult{got, err}
	}()
	awaitPageReadGate(t, gate.entered)
	if output.mu.TryLock() {
		output.mu.Unlock()
		t.Fatal("store released the mutex between page selection and read")
	}
	unblock()
	got := awaitPageReadResult(t, done)
	if got.err != nil || got.snapshot.Start != 0 || got.snapshot.End != 4 || got.snapshot.TotalBytes != 4 || string(got.snapshot.Content) != "AAAA" {
		t.Fatalf("locked page = %+v, error %v, want AAAA [0,4), total 4", got.snapshot, got.err)
	}
	appendOutput(t, output, "BBBB")
	latest, err := output.ReadPage(nil, 4)
	if err != nil || latest.Start != 4 || latest.End != 8 || latest.TotalBytes != 8 || string(latest.Content) != "BBBB" {
		t.Fatalf("next page = %+v, error %v, want BBBB [4,8), total 8", latest, err)
	}
}

func TestOutputPageSnapshotConcurrentProductionAppendAndPrune(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		cap  int64
	}{
		{"append", 1024},
		{"prune", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "job.log")
			output, err := CreateOutputNoSync(path, tc.cap)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = output.Close() })
			appendOutput(t, output, "AAAA")
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = f.Close() })
			gate := newPageMetadataGate(t, path)
			done := make(chan pageReadResult, 1)
			go func() {
				snapshot, readErr := readOutputPageSnapshotFromFileOnce(gate, path, f, nil, 4)
				done <- pageReadResult{snapshot, readErr}
			}()
			awaitPageReadGate(t, gate.entered)
			appendOutput(t, output, "BBBB")
			gate.unblock()
			got := awaitPageReadResult(t, done)
			if !errors.Is(got.err, errOutputChanged) || len(got.snapshot.Content) != 0 {
				t.Fatalf("changed descriptor = %+v, error %v, want change without bytes", got.snapshot, got.err)
			}
		})
	}
}

func TestOutputPageDescriptorFencesRejectedSelectorGeneration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		before int64
		gateAt int
	}{
		{"pruned selector", 3, 2},
		{"invalid selector", 9, 2},
		{"successful selection, trailing observation", 8, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "job.log")
			mustWriteSnapshotFixture(t, afero.NewOsFs(), path, []byte("BBBB"), 8, 4)
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = f.Close() })
			gate := newPageMetadataGate(t, path)
			gate.blockOnMetaOpen = tc.gateAt
			done := make(chan pageReadResult, 1)
			go func() {
				snapshot, err := readOutputPageSnapshotFromFileOnce(gate, path, f, &tc.before, 4)
				done <- pageReadResult{snapshot, err}
			}()
			awaitPageReadGate(t, gate.entered)
			replacement := path + ".replacement"
			if err := os.WriteFile(replacement, []byte("BBBB"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(replacement, path); err != nil {
				t.Fatal(err)
			}
			gate.unblock()
			got := awaitPageReadResult(t, done)
			if !errors.Is(got.err, errOutputChanged) || len(got.snapshot.Content) != 0 || got.snapshot.TotalBytes != 0 || got.snapshot.RetainedStart != 0 {
				t.Fatalf("replaced descriptor = %+v, error %v, want change without published bounds", got.snapshot, got.err)
			}
		})
	}
}

// An append that lands after the first observation changes the file the
// snapshot described, even though the descriptor is still the path's current
// file. The trailing observation must refuse it.
func TestOutputPageDescriptorFencesAppendBetweenObservations(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "job.log")
	mustWriteSnapshotFixture(t, afero.NewOsFs(), path, []byte("BBBB"), 8, 4)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	gate := newPageMetadataGate(t, path)
	done := make(chan pageReadResult, 1)
	go func() {
		snapshot, err := readOutputPageSnapshotFromFileOnce(gate, path, f, nil, 4)
		done <- pageReadResult{snapshot, err}
	}()
	awaitPageReadGate(t, gate.entered)
	appendFile, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := appendFile.WriteString("CCCC"); err != nil {
		_ = appendFile.Close()
		t.Fatal(err)
	}
	if err := appendFile.Close(); err != nil {
		t.Fatal(err)
	}
	gate.unblock()
	got := awaitPageReadResult(t, done)
	if !errors.Is(got.err, errOutputChanged) || len(got.snapshot.Content) != 0 {
		t.Fatalf("appended descriptor = %+v, error %v, want change without bytes", got.snapshot, got.err)
	}
}

type pageReadResult struct {
	snapshot OutputWindowSnapshot
	err      error
}

type pageOutputGateFS struct {
	afero.Fs
	path    string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (fs *pageOutputGateFS) Open(name string) (afero.File, error) {
	if name == fs.path {
		fs.once.Do(func() {
			close(fs.entered)
			<-fs.release
		})
	}
	return fs.Fs.Open(name)
}

type pageMetadataGateFS struct {
	afero.Fs
	path            string
	metaOpens       int
	blockOnMetaOpen int
	entered         chan struct{}
	release         chan struct{}
	once            sync.Once
}

func newPageMetadataGate(t *testing.T, path string) *pageMetadataGateFS {
	t.Helper()
	gate := &pageMetadataGateFS{Fs: afero.NewOsFs(), path: path, blockOnMetaOpen: 2, entered: make(chan struct{}), release: make(chan struct{})}
	t.Cleanup(gate.unblock)
	return gate
}

func (fs *pageMetadataGateFS) unblock() { fs.once.Do(func() { close(fs.release) }) }

func (fs *pageMetadataGateFS) Open(name string) (afero.File, error) {
	if name == outputMetaPath(fs.path) {
		fs.metaOpens++
		if fs.metaOpens == fs.blockOnMetaOpen {
			close(fs.entered)
			<-fs.release
		}
	}
	return fs.Fs.Open(name)
}

func awaitPageReadGate(t *testing.T, entered <-chan struct{}) {
	t.Helper()
	testwait.Receive(t, "the page read to reach the metadata gate", entered)
}

func awaitPageReadResult(t *testing.T, done <-chan pageReadResult) pageReadResult {
	t.Helper()
	return testwait.Receive(t, "the page read result", done)
}

func pageOffset(offset int64) *int64 { return new(offset) }

type failingStatFs struct{ afero.Fs }

func (f *failingStatFs) Stat(string) (os.FileInfo, error) {
	return nil, errors.New("stat failed")
}

func TestObserveOutputSnapshot_StatError(t *testing.T) {
	fs := &failingStatFs{Fs: afero.NewMemMapFs()}
	if _, err := observeOutputSnapshot(fs, "/nonexistent"); err == nil {
		t.Fatal("expected error for stat failure")
	}
}

func writeTestOutputMeta(t *testing.T, fs afero.Fs, path string, meta outputMeta) {
	t.Helper()
	if err := writeOutputMetaFileFs(fs, path, meta); err != nil {
		t.Fatalf("write meta %s: %v", path, err)
	}
}

func TestReadValidPendingOutputMeta_ExactAndErrors(t *testing.T) {
	const content = "hello"
	fs := afero.NewMemMapFs()
	outPath := "j.out"
	if err := afero.WriteFile(fs, outPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	pendingPath := outputPendingMetaPath(outputMetaPath(outPath))
	finalPath := outputMetaPath(outPath)
	hash := outputBytesSHA256([]byte(content))

	writeTestOutputMeta(t, fs, pendingPath, outputMeta{TotalBytes: 5, RetainedStart: 0, RetainedSHA256: hash})
	if _, ok, err := readValidPendingOutputMeta(fs, pendingPath, finalPath, outPath, 5); !ok || err != nil {
		t.Fatalf("exact: ok=%v err=%v", ok, err)
	}

	writeTestOutputMeta(t, fs, pendingPath, outputMeta{TotalBytes: 5, RetainedStart: 0, RetainedSHA256: "nope"})
	if _, _, err := readValidPendingOutputMeta(fs, pendingPath, finalPath, outPath, 5); err == nil {
		t.Fatalf("expected sha mismatch error")
	}

	writeTestOutputMeta(t, fs, pendingPath, outputMeta{TotalBytes: 3, RetainedStart: 0, RetainedSHA256: outputBytesSHA256([]byte("llo"))})
	_ = fs.Remove(finalPath)
	if _, _, err := readValidPendingOutputMeta(fs, pendingPath, finalPath, outPath, 5); err == nil {
		t.Fatalf("expected missing-final-meta error")
	}

	// Suffix-hash open error when output file is missing.
	if _, err := outputFileHasSuffixSHA256(fs, "missing", 0, 4, "x"); err == nil {
		t.Fatalf("expected suffix open error for missing output")
	}
}

func TestReadValidPendingOutputMeta_DeepReconcile(t *testing.T) {
	fs := afero.NewMemMapFs()
	outPath, pendingPath, finalPath := w3subSeedPendingScenario(t, fs)
	meta, ok, err := readValidPendingOutputMeta(fs, pendingPath, finalPath, outPath, 10)
	if !ok || err != nil {
		t.Fatalf("deep reconcile: ok=%v err=%v", ok, err)
	}
	if meta.RetainedStart != 10 || meta.RetainedSHA256 != outputBytesSHA256([]byte("0123456789")) {
		t.Fatalf("reconciled pending meta = %+v", meta)
	}
}

func TestReadValidOutputMetaFs_RejectionCases(t *testing.T) {
	const content = "0123456789"
	fullHash := outputBytesSHA256([]byte(content))
	for _, tc := range []struct {
		name     string
		retained int64
		meta     *outputMeta
		raw      string
		wantErr  bool
	}{
		{name: "absent", retained: 10},
		{name: "sha mismatch", retained: 10, meta: &outputMeta{TotalBytes: 10, RetainedSHA256: "deadbeef"}, wantErr: true},
		{name: "retained mismatch", retained: 5, meta: &outputMeta{TotalBytes: 10, RetainedSHA256: fullHash}, wantErr: true},
		{name: "invalid retained bytes", retained: 10, meta: &outputMeta{TotalBytes: 1, RetainedStart: 5, RetainedSHA256: fullHash}, wantErr: true},
		{name: "corrupt json", retained: 10, raw: "{not json", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := afero.NewMemMapFs()
			const outPath = "job.out"
			metaPath := outputMetaPath(outPath)
			if err := afero.WriteFile(fs, outPath, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.meta != nil {
				writeTestOutputMeta(t, fs, metaPath, *tc.meta)
			} else if tc.raw != "" {
				if err := afero.WriteFile(fs, metaPath, []byte(tc.raw), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			_, ok, err := readValidOutputMetaFs(fs, metaPath, outPath, tc.retained)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if !tc.wantErr && (ok || err != nil) {
				t.Fatalf("got ok=%v err=%v, want (false, nil)", ok, err)
			}
		})
	}
}

func TestWriteOutputMetaFileFs_EmptyPathAndError(t *testing.T) {
	if err := writeOutputMetaFileFs(afero.NewMemMapFs(), "", outputMeta{}); err != nil {
		t.Errorf("empty path should be no-op, got %v", err)
	}
	ro := afero.NewReadOnlyFs(afero.NewMemMapFs())
	if err := writeOutputMetaFileFs(ro, "dir/meta.json", outputMeta{TotalBytes: 1}); err == nil {
		t.Errorf("read-only fs should surface a write error")
	} else if !strings.Contains(err.Error(), "jobstore") {
		t.Errorf("unexpected error: %v", err)
	}
}
