package jobstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/provenance"
)

// The incremental reload path (the tail cursor in store.go) must be
// indistinguishable from the full reread it replaces. Every test in this file
// compares a store that has been reloaded many times against a FRESH store
// opened on the same bytes, which has no cursor history to be wrong about.

// freshFullRead reads path with a store that has never seen it before, i.e. the
// full-reread result the cursor must reproduce.
func freshFullRead(t *testing.T, path string) []Event {
	t.Helper()
	fresh, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("open fresh store: %v", err)
	}
	defer func() {
		if err := fresh.Close(); err != nil {
			t.Fatalf("close fresh store: %v", err)
		}
	}()
	events, err := fresh.LoadEvents()
	if err != nil {
		t.Fatalf("fresh LoadEvents: %v", err)
	}
	return events
}

// requireIncrementalMatchesFullReread asserts the cursor-backed store agrees
// with a fresh full reread on the raw events and on every fold the store
// exposes.
func requireIncrementalMatchesFullReread(t *testing.T, s *Store, path, when string) {
	t.Helper()
	got, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("%s: LoadEvents: %v", when, err)
	}
	want := freshFullRead(t, path)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: incremental events differ from full reread:\n got %d events\nwant %d events\n got %+v\nwant %+v",
			when, len(got), len(want), got, want)
	}
	loaded, err := s.Load()
	if err != nil {
		t.Fatalf("%s: Load: %v", when, err)
	}
	if wantFold := Fold(want); !reflect.DeepEqual(loaded, wantFold) {
		t.Fatalf("%s: Load differs from a fold of the full reread", when)
	}
	if !reflect.DeepEqual(Fold(got), Fold(want)) {
		t.Fatalf("%s: Fold differs between incremental and full reread", when)
	}
	if !reflect.DeepEqual(FoldOrdered(got), FoldOrdered(want)) {
		t.Fatalf("%s: FoldOrdered differs between incremental and full reread", when)
	}
	if !reflect.DeepEqual(FoldWatches(got), FoldWatches(want)) {
		t.Fatalf("%s: FoldWatches differs between incremental and full reread", when)
	}
	if !reflect.DeepEqual(FoldWatchSends(got), FoldWatchSends(want)) {
		t.Fatalf("%s: FoldWatchSends differs between incremental and full reread", when)
	}
}

// TestStoreIncrementalReloadMatchesFullReread interleaves appends, batches and
// loads pseudo-randomly (fixed seeds, so a failure reproduces exactly) and
// checks after every step that the cursor-backed store still reports exactly
// what a fresh full reread does.
func TestStoreIncrementalReloadMatchesFullReread(t *testing.T) {
	t.Parallel()
	for _, seed := range []int64{1, 2, 3} {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			rng := rand.New(rand.NewSource(seed))
			path := filepath.Join(t.TempDir(), "jobs.jsonl")
			s, err := OpenNoSync(path)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer func() {
				if err := s.Close(); err != nil {
					t.Fatalf("close: %v", err)
				}
			}()
			requireIncrementalMatchesFullReread(t, s, path, "empty log")
			next := 0
			for step := range 30 {
				switch rng.Intn(4) {
				case 0:
					if err := s.Append(incrementalTestEvent(next)); err != nil {
						t.Fatalf("step %d: append: %v", step, err)
					}
					next++
				case 1:
					n := rng.Intn(4) + 1
					batch := make([]Event, 0, n)
					for range n {
						batch = append(batch, incrementalTestEvent(next))
						next++
					}
					if err := s.AppendBatch(batch); err != nil {
						t.Fatalf("step %d: append batch: %v", step, err)
					}
				default:
					// A bare load with no intervening append must also agree.
				}
				requireIncrementalMatchesFullReread(t, s, path, fmt.Sprintf("step %d", step))
			}
		})
	}
}

// TestStoreIncrementalReloadSeesOutOfBandRewrite pins the coherence rule that
// makes the cursor safe: the file on disk is the truth. A writer outside this
// Store — the agent tests rewrite jobs.jsonl in place to simulate corrupt
// durable state — must be visible on the next load, whether the rewrite grew,
// shrank, or kept the file's length — and whether or not the store appends to
// the rewritten log before anyone reloads it. That second ordering is the one
// with teeth: an append moves the file's length and mtime forward, so a store
// that only compared the file against its own last write would take the foreign
// rewrite for its own history and serve the pre-rewrite prefix forever.
func TestStoreIncrementalReloadSeesOutOfBandRewrite(t *testing.T) {
	t.Parallel()
	rewrites := map[string]func(events []Event) []Event{
		"grow": func(events []Event) []Event {
			events[0].Task = strings.Repeat("longer-task", 20)
			return events
		},
		"shrink": func(events []Event) []Event {
			return events[:1]
		},
		// Same total length, different bytes: only the file's modification time
		// distinguishes this rewrite from no rewrite at all.
		"same-length-body": func(events []Event) []Event {
			events[0].JobID = "job_X"
			events[0].OwnerSessionID = "ses_other"
			return events
		},
		"drop-tail": func(events []Event) []Event {
			return events[:len(events)-1]
		},
	}
	for name, rewrite := range rewrites {
		for _, loadBeforeAppend := range []bool{true, false} {
			order := "reload-then-append"
			if !loadBeforeAppend {
				order = "append-then-reload"
			}
			t.Run(name+"/"+order, func(t *testing.T) {
				t.Parallel()
				path := filepath.Join(t.TempDir(), "jobs.jsonl")
				s, err := OpenNoSync(path)
				if err != nil {
					t.Fatalf("open: %v", err)
				}
				defer func() { _ = s.Close() }()
				seed := make([]Event, 0, 6)
				for i := range 6 {
					seed = append(seed, incrementalTestEvent(i))
				}
				if err := s.AppendBatch(seed); err != nil {
					t.Fatalf("append batch: %v", err)
				}
				// Prime the cursor, then rewrite the log behind the store's back.
				requireIncrementalMatchesFullReread(t, s, path, "primed")
				events := freshFullRead(t, path)
				rewriteLog(t, path, rewrite(events))
				if loadBeforeAppend {
					requireIncrementalMatchesFullReread(t, s, path, "after rewrite")
				}
				if err := s.Append(incrementalTestEvent(99)); err != nil {
					t.Fatalf("append after rewrite: %v", err)
				}
				requireIncrementalMatchesFullReread(t, s, path, "after append following rewrite")
			})
		}
	}
}

// rewriteLog replaces jobs.jsonl wholesale, the way the agent-package test
// helpers do, keeping each event's own seq so the log stays well-formed.
func rewriteLog(t *testing.T, path string, events []Event) {
	t.Helper()
	var b strings.Builder
	for _, e := range events {
		line, err := json.Marshal(e)
		if err != nil {
			t.Fatalf("marshal event: %v", err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	// A distinct mtime is what tells the store the bytes are not its own. The
	// write usually supplies it, but filesystem timestamps are coarser than this
	// test is fast: a rewrite landing in the same clock tick as the store's last
	// append is the documented same-size-same-mtime boundary
	// (TestStoreCursorSameSizeSameMTimeRewriteIsTheDocumentedBoundary), not the
	// out-of-band write these tests mean to stage. Bump the mtime until it
	// resolves.
	before, statErr := os.Stat(path)
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatalf("rewrite log: %v", err)
	}
	if statErr != nil {
		return
	}
	for delta := time.Millisecond; ; delta *= 2 {
		after, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat rewritten log: %v", err)
		}
		if !after.ModTime().Equal(before.ModTime()) {
			return
		}
		if err := os.Chtimes(path, time.Time{}, before.ModTime().Add(delta)); err != nil {
			t.Fatalf("bump rewritten log mtime: %v", err)
		}
	}
}

// TestStoreIncrementalReloadSeesDeletedLog covers the file vanishing under a
// primed cursor: the store reports the empty log the disk now holds, and
// recovers when the file comes back.
func TestStoreIncrementalReloadSeesDeletedLog(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.Append(incrementalTestEvent(0)); err != nil {
		t.Fatalf("append: %v", err)
	}
	if got, err := s.LoadEvents(); err != nil || len(got) != 1 {
		t.Fatalf("primed load: got %d events, err %v", len(got), err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove log: %v", err)
	}
	got, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("load after delete: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("load after delete: got %d events, want 0", len(got))
	}
	rewriteLog(t, path, []Event{incrementalTestEvent(1)})
	requireIncrementalMatchesFullReread(t, s, path, "after recreate")
}

// TestStoreIncrementalReloadTornTrailingLine drives the torn-write path with a
// primed cursor: a partial trailing line appended out of band is recovered
// exactly as it is on a cold open, and the cursor never commits an
// unterminated line.
func TestStoreIncrementalReloadTornTrailingLine(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close() }()
	if err := s.AppendBatch([]Event{incrementalTestEvent(0), incrementalTestEvent(1)}); err != nil {
		t.Fatalf("append batch: %v", err)
	}
	requireIncrementalMatchesFullReread(t, s, path, "primed")

	// Tear a third line: a syntactically incomplete, unterminated JSON object.
	line, err := json.Marshal(incrementalTestEvent(2))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open for tear: %v", err)
	}
	if _, err := f.Write(line[:len(line)/2]); err != nil {
		t.Fatalf("write torn line: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close torn: %v", err)
	}

	got, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("load after tear: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("load after tear: got %d events, want the 2 durable ones", len(got))
	}
	// Recovery truncated the torn tail, so a later append lands cleanly and the
	// cursor agrees with a cold read.
	if err := s.Append(incrementalTestEvent(3)); err != nil {
		t.Fatalf("append after tear: %v", err)
	}
	requireIncrementalMatchesFullReread(t, s, path, "after append following tear")
}

// TestStoreIncrementalReloadIndependentSnapshots pins the other half of the
// cursor's contract: each load hands back its own objects. A caller that
// mutates a loaded event or record must not change what the next load reports.
func TestStoreIncrementalReloadIndependentSnapshots(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close() }()
	for i := range 6 {
		if err := s.Append(incrementalTestEvent(i)); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	load := func() (jobs map[string]*JobRecord, watches map[string]*WatchRecord, sends WatchSendRecord) {
		t.Helper()
		var errs [3]error
		jobs, errs[0] = s.Load()
		watches, errs[1] = s.LoadWatches()
		sends, errs[2] = s.LoadWatchSends()
		if err := errors.Join(errs[:]...); err != nil {
			t.Fatal(err)
		}
		return jobs, watches, sends
	}

	jobs, watches, sends := load()
	if len(jobs) == 0 || len(watches) == 0 || len(sends.Pending) == 0 {
		t.Fatalf("fixture folds to %d jobs, %d watches and %d sends, want some of each", len(jobs), len(watches), len(sends.Pending))
	}
	for _, job := range jobs {
		job.Task = "mutated"
		if result, ok := job.StructuredResult.(map[string]any); ok {
			result["mutated"] = true
		}
		mutateCausal(job.Provenance)
		mutateCausal(job.NotificationProvenance)
	}
	for _, watch := range watches {
		watch.Condition = "mutated"
	}
	for _, send := range sends.Pending {
		send.Frame = "mutated"
		mutateCausal(send.Provenance)
	}

	events := freshFullRead(t, path)
	jobs, watches, sends = load()
	if want := Fold(events); !reflect.DeepEqual(jobs, want) {
		t.Errorf("mutating loaded jobs changed a later load:\n got %+v\nwant %+v", jobs, want)
	}
	if want := FoldWatches(events); !reflect.DeepEqual(watches, want) {
		t.Errorf("mutating loaded watches changed a later load:\n got %+v\nwant %+v", watches, want)
	}
	if want := FoldWatchSends(events); !reflect.DeepEqual(sends, want) {
		t.Errorf("mutating loaded watch sends changed a later load:\n got %+v\nwant %+v", sends, want)
	}
}

// mutateEventDeeply writes through every reference-typed field an event can
// carry, so a shared pointer anywhere in the load path shows up as corruption.
func mutateEventDeeply(e *Event) {
	e.Task = "mutated"
	if e.StartedAt != nil {
		*e.StartedAt = time.Unix(0, 0)
	}
	if e.EndedAt != nil {
		*e.EndedAt = time.Unix(0, 0)
	}
	if e.ExitCode != nil {
		*e.ExitCode = 99
	}
	if e.ProcessStartTime != nil {
		*e.ProcessStartTime = time.Unix(0, 0)
	}
	if e.StructuredResultValid != nil {
		*e.StructuredResultValid = !*e.StructuredResultValid
	}
	if m, ok := e.StructuredResult.(map[string]any); ok {
		m["mutated"] = true
		if items, ok := m["items"].([]any); ok && len(items) > 0 {
			items[0] = "mutated"
		}
	}
	mutateCausal(e.Provenance)
	if ws := e.WatchSend; ws != nil {
		ws.Frame = "mutated"
		mutateCausal(ws.Provenance)
	}
	if w := e.Watch; w != nil {
		w.Condition = "mutated"
		if c := w.Config; c != nil {
			c.Target = "mutated"
			if len(c.Events) > 0 {
				c.Events[0] = "mutated"
			}
			if f := c.EventFilter; f != nil {
				f.ToolName = "mutated"
			}
		}
	}
}

func mutateCausal(p *provenance.Causal) {
	if p == nil {
		return
	}
	p.ChainTruncated = !p.ChainTruncated
	if len(p.Chain) > 0 {
		p.Chain[0].Kind = "mutated"
	}
	if len(p.WatchKeys) > 0 {
		p.WatchKeys[0].WatchID = "mutated"
	}
	if len(p.FireKeys) > 0 {
		p.FireKeys[0].WatchID = "mutated"
	}
}

// TestStoreCursorSameSizeSameMTimeRewriteIsTheDocumentedBoundary states, as a
// test rather than as a comment, exactly how far the cursor's coherence goes: a
// foreign rewrite that preserves the log's length AND restores its modification
// time is indistinguishable from no rewrite, and the store keeps serving the
// prefix it read. Nothing in evener does this — the log is append-only by contract
// and the owning store is its only sanctioned writer, and every rewrite the test
// suites actually perform changes the length or the mtime (see
// TestStoreIncrementalReloadSeesOutOfBandRewrite). Detecting this case would
// mean re-reading the prefix on every load, which is the cost the cursor exists
// to remove. If a future change strengthens the file identity, this test fails
// and should be replaced by one asserting detection.
func TestStoreCursorSameSizeSameMTimeRewriteIsTheDocumentedBoundary(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close() }()
	seed := make([]Event, 0, 6)
	for i := range 6 {
		seed = append(seed, incrementalTestEvent(i))
	}
	if err := s.AppendBatch(seed); err != nil {
		t.Fatalf("append batch: %v", err)
	}
	primed, err := s.Load()
	if err != nil {
		t.Fatalf("primed load: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}

	events := freshFullRead(t, path)
	events[0].JobID = "job_X"
	events[0].OwnerSessionID = "ses_other"
	rewriteLog(t, path, events)
	after, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat after rewrite: %v", err)
	}
	if after.Size() != info.Size() {
		t.Fatalf("fixture rewrote %d bytes over %d; it must preserve the length to test the boundary", after.Size(), info.Size())
	}
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatalf("restore mtime: %v", err)
	}

	got, err := s.Load()
	if err != nil {
		t.Fatalf("load after undetectable rewrite: %v", err)
	}
	if !reflect.DeepEqual(got, primed) {
		t.Fatalf("the boundary moved: the store detected a same-length, same-mtime rewrite.\nUpdate the fileCursor doc comment and this test to assert detection.")
	}
	// The rewrite IS on disk; only this store's cursor is behind.
	if disk := freshFullRead(t, path); disk[0].JobID != "job_X" {
		t.Fatalf("fixture did not land the rewrite on disk: %+v", disk[0])
	}
}

// frozenTimeFs reports the same modification time forever, standing in for a
// filesystem whose timestamps cannot resolve a write: a coarse-granularity mount,
// or one caching attributes (NFS).
type frozenTimeFs struct {
	afero.Fs
}

func (f frozenTimeFs) Stat(name string) (os.FileInfo, error) {
	info, err := f.Fs.Stat(name)
	if err != nil {
		return nil, err
	}
	return frozenTimeInfo{FileInfo: info}, nil
}

type frozenTimeInfo struct {
	os.FileInfo
}

func (frozenTimeInfo) ModTime() time.Time { return time.Unix(1700000000, 0).UTC() }

// adjustableTimeFs stands in for a mount whose timestamps move in whole
// seconds: two appends can share a tick, and the next tick is reachable
// without waiting for wall time.
type adjustableTimeFs struct {
	afero.Fs
	mu  sync.Mutex
	now time.Time
	// advanceOnWrite, when non-zero, moves the clock after each write lands, so
	// a test can make an append itself the write that moves the modification
	// time: the stat before the append still sees the old time, the stat after
	// it sees the next tick.
	advanceOnWrite time.Duration
}

// armAdvanceOnWrite makes every later write move the fake clock by d.
func (f *adjustableTimeFs) armAdvanceOnWrite(d time.Duration) {
	f.mu.Lock()
	f.advanceOnWrite = d
	f.mu.Unlock()
}

func (f *adjustableTimeFs) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	file, err := f.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &adjustableTimeFile{File: file, fs: f}, nil
}

type adjustableTimeFile struct {
	afero.File
	fs *adjustableTimeFs
}

func (f *adjustableTimeFile) Write(p []byte) (int, error) {
	n, err := f.File.Write(p)
	if n > 0 {
		f.fs.advanceAfterWrite()
	}
	return n, err
}

func (f *adjustableTimeFs) advanceAfterWrite() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.now = f.now.Add(f.advanceOnWrite)
}

func (f *adjustableTimeFs) Stat(name string) (os.FileInfo, error) {
	info, err := f.Fs.Stat(name)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return adjustableTimeInfo{FileInfo: info, mod: f.now}, nil
}

type adjustableTimeInfo struct {
	os.FileInfo
	mod time.Time
}

func (i adjustableTimeInfo) ModTime() time.Time { return i.mod }

// TestStoreCursorVerifiesPrefixWhenMTimeCannotResolveWrites covers the
// calibration that keeps the cursor honest on a filesystem whose timestamps
// cannot tell a write from no write. The store notices that one of its OWN
// appends changed the length without moving the mtime, keeps its decoded
// prefix, and verifies that prefix against the file's bytes on every later
// load. A same-length foreign rewrite, which mtime could never have caught
// here, is still seen — without re-decoding the whole journal to see it.
func TestStoreCursorVerifiesPrefixWhenMTimeCannotResolveWrites(t *testing.T) {
	// Not parallel: the decode counter replaces the package-level
	// DecodeJournalEvent seam, and a concurrently running test's decodes would
	// land in it.
	fs := frozenTimeFs{Fs: afero.NewMemMapFs()}
	const path = "/jobs.jsonl"
	s, err := openFs(fs, path)
	if err != nil {
		t.Fatalf("openFs: %v", err)
	}
	s.disableSync = true
	defer func() { _ = s.Close() }()
	if err := s.Append(incrementalTestEvent(0)); err != nil {
		t.Fatalf("first append: %v", err)
	}
	if _, err := s.Load(); err != nil {
		t.Fatalf("prime load: %v", err)
	}
	var decoded atomic.Int64
	oldDecode := DecodeJournalEvent
	DecodeJournalEvent = func(data []byte, v any) error {
		decoded.Add(1)
		return oldDecode(data, v)
	}
	t.Cleanup(func() { DecodeJournalEvent = oldDecode })
	if err := s.Append(incrementalTestEvent(1)); err != nil {
		t.Fatalf("second append: %v", err)
	}
	jobs, err := s.Load()
	if err != nil {
		t.Fatalf("load after same-tick append: %v", err)
	}
	if len(jobs) != 2 {
		t.Fatalf("load after same-tick append returned %d jobs, want 2", len(jobs))
	}
	if got := decoded.Load(); got > 1 {
		t.Fatalf("load after a same-tick append decoded %d journal lines; want only the one appended line — a whole-journal re-decode is the cost the cursor exists to remove", got)
	}
	fresh, err := openFs(fs, path)
	if err != nil {
		t.Fatalf("open fresh store: %v", err)
	}
	want, err := fresh.Load()
	if err != nil {
		t.Fatalf("fresh Load: %v", err)
	}
	if err := fresh.Close(); err != nil {
		t.Fatalf("close fresh store: %v", err)
	}
	if !reflect.DeepEqual(jobs, want) {
		t.Fatalf("incremental folds differ from a fresh full reread:\n got %+v\nwant %+v", jobs, want)
	}

	// The calibrated cursor still has to see a rewrite its mtime cannot reveal.
	raw, err := afero.ReadFile(fs, path)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	rewritten := bytes.Replace(raw, []byte(`"job_0"`), []byte(`"job_X"`), 1)
	if len(rewritten) != len(raw) {
		t.Fatalf("fixture rewrite changed the length (%d -> %d)", len(raw), len(rewritten))
	}
	if err := afero.WriteFile(fs, path, rewritten, 0o644); err != nil {
		t.Fatalf("rewrite log: %v", err)
	}
	after, err := s.Load()
	if err != nil {
		t.Fatalf("load after rewrite: %v", err)
	}
	if after["job_X"] == nil || after["job_0"] != nil {
		t.Fatalf("load after rewrite returned %v, want job_0 replaced by the rewritten job_X", after)
	}
}

// TestStoreCursorReleasesPrefixVerificationWhenMTimeMoves covers the other half
// of the calibration: a later append that moves the modification time proves
// the filesystem can resolve a write again, so the content comparison is
// dropped and the cursor returns to trusting size and mtime — while keeping
// its decoded prefix, so that load decodes only the lines appended since the
// prime load. The mtime moves as a consequence of the store's own write, which
// is how a local filesystem behaves: the stat before the append still sees the
// calibrated time.
func TestStoreCursorReleasesPrefixVerificationWhenMTimeMoves(t *testing.T) {
	t.Parallel()
	var bytesRead int64
	clock := &adjustableTimeFs{Fs: afero.NewMemMapFs(), now: time.Unix(1700000000, 0).UTC()}
	fs := countingFs{Fs: clock, bytesRead: &bytesRead}
	const path = "/jobs.jsonl"
	s, err := openFs(fs, path)
	if err != nil {
		t.Fatalf("openFs: %v", err)
	}
	s.disableSync = true
	defer func() { _ = s.Close() }()
	if err := s.Append(incrementalTestEvent(0)); err != nil {
		t.Fatalf("first append: %v", err)
	}
	if _, err := s.Load(); err != nil {
		t.Fatalf("prime load: %v", err)
	}
	if err := s.Append(incrementalTestEvent(1)); err != nil {
		t.Fatalf("second append: %v", err)
	}
	if !s.cursor.mtimeUseless {
		t.Fatal("a same-tick append must arm prefix verification")
	}
	clock.armAdvanceOnWrite(time.Second)
	if err := s.Append(incrementalTestEvent(2)); err != nil {
		t.Fatalf("third append: %v", err)
	}
	if s.cursor.mtimeUseless {
		t.Fatal("an append that moved the mtime must release prefix verification")
	}
	if !s.cursor.valid {
		t.Fatal("an append that moved the mtime must keep the cursor and its decoded prefix")
	}
	state, err := s.CommittedJournal(context.Background())
	if err != nil {
		t.Fatalf("CommittedJournal: %v", err)
	}
	if !state.MetadataResolvesWrites {
		t.Fatal("the calibration must report that size and mtime resolve writes again")
	}
	info, err := fs.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	logSize, offset := info.Size(), s.cursor.offset
	before := bytesRead
	jobs, err := s.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(jobs) != 3 {
		t.Fatalf("load after the release returned %d jobs, want 3", len(jobs))
	}
	// The trailing-byte probe every read makes explains the one-byte allowance.
	if got := bytesRead - before; got > logSize-offset+1 {
		t.Fatalf("load after the release read %d bytes of a %d byte log from offset %d; want only the lines appended since the prime load", got, logSize, offset)
	}
}

// TestStoreCursorSeesRewriteThatPrecedesCalibration pins the calibration's
// digest to the bytes the cursor actually decoded. A same-length rewrite that
// lands while the cursor still trusts size and mtime must be seen once the next
// same-tick append calibrates the cursor: the digest must describe the old
// bytes, so the trust check rejects the file and re-reads it. Taking the digest
// from the file at calibration time instead would adopt the rewritten prefix
// while the cursor still held the old decode, and the rewrite would never be
// seen.
func TestStoreCursorSeesRewriteThatPrecedesCalibration(t *testing.T) {
	t.Parallel()
	fs := &adjustableTimeFs{Fs: afero.NewMemMapFs(), now: time.Unix(1700000000, 0).UTC()}
	const path = "/jobs.jsonl"
	s, err := openFs(fs, path)
	if err != nil {
		t.Fatalf("openFs: %v", err)
	}
	s.disableSync = true
	defer func() { _ = s.Close() }()
	for i := range 4 {
		if err := s.Append(incrementalTestEvent(i)); err != nil {
			t.Fatalf("append %d: %v", i, err)
		}
	}
	if _, err := s.Load(); err != nil {
		t.Fatalf("prime load: %v", err)
	}
	raw, err := afero.ReadFile(fs, path)
	if err != nil {
		t.Fatalf("read log: %v", err)
	}
	rewritten := bytes.Replace(raw, []byte(`"job_0"`), []byte(`"job_X"`), 1)
	if len(rewritten) != len(raw) {
		t.Fatalf("fixture rewrite changed the length (%d -> %d)", len(raw), len(rewritten))
	}
	if err := afero.WriteFile(fs, path, rewritten, 0o644); err != nil {
		t.Fatalf("rewrite log: %v", err)
	}
	// The rewrite holds the length and the frozen mtime, so the pre-append
	// trust check cannot see it. This append is in the same tick and is what
	// calibrates the cursor.
	if err := s.Append(incrementalTestEvent(4)); err != nil {
		t.Fatalf("append after rewrite: %v", err)
	}
	jobs, err := s.Load()
	if err != nil {
		t.Fatalf("load after calibration: %v", err)
	}
	watches, err := s.LoadWatches()
	if err != nil {
		t.Fatalf("load watches after calibration: %v", err)
	}
	if len(jobs) != 4 || len(watches) != 1 {
		t.Fatalf("load after calibration returned %d jobs and %d watches, want 4 and the appended 1", len(jobs), len(watches))
	}
	if jobs["job_X"] == nil || jobs["job_0"] != nil {
		t.Fatalf("load served %v for a prefix the file rewrote before calibration; want job_0 replaced by job_X", jobs)
	}
}

// TestStoreLoadSeesAppendedEventDespiteStaleStat is the load-side half of not
// trusting reported metadata. A filesystem that answers the post-append stat with
// the PRE-append size and mtime must not be able to convince the store that
// nothing was appended: the durable event is on disk, so the load must return it.
// Reported lengths decide nothing about what has been read — only bytes do.
func TestStoreLoadSeesAppendedEventDespiteStaleStat(t *testing.T) {
	t.Parallel()
	const path = "/jobs.jsonl"
	base := afero.NewMemMapFs()
	fs := &staleStatFs{Fs: base}
	s, err := openFs(fs, path)
	if err != nil {
		t.Fatalf("openFs: %v", err)
	}
	s.disableSync = true
	defer func() { _ = s.Close() }()

	// Prime the cursor on an empty log, which is the worst case: the cursor holds
	// no events and a stale size of 0 would say there is nothing to read.
	if _, err := s.Load(); err != nil {
		t.Fatalf("prime load: %v", err)
	}
	frozen, err := base.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	fs.stale = snapshotInfo(frozen)

	if err := s.Append(incrementalTestEvent(0)); err != nil {
		t.Fatalf("append: %v", err)
	}
	events, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("load after append under stale stat: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("load returned %d events, want the 1 durably appended; a stale stat hid it", len(events))
	}
	// And it keeps working as the log grows, still under lying metadata.
	if err := s.AppendBatch([]Event{incrementalTestEvent(1), incrementalTestEvent(2)}); err != nil {
		t.Fatalf("append batch: %v", err)
	}
	events, err = s.LoadEvents()
	if err != nil {
		t.Fatalf("second load under stale stat: %v", err)
	}
	if len(events) != 3 {
		t.Fatalf("load returned %d events, want 3", len(events))
	}
}

// TestStoreCursorHoldsOnlyDecodedValues pins the assumption cloneJSONValue
// rests on: the events the cursor keeps come from json.Unmarshal and nothing
// else, so an `any` payload is always a JSON container or scalar. A Go value
// that json cannot round-trip to itself comes back decoded, never as the
// caller's own object.
func TestStoreCursorHoldsOnlyDecodedValues(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	s, err := OpenNoSync(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = s.Close() }()
	type payload struct {
		Count int `json:"count"`
	}
	caller := &payload{Count: 1}
	if err := s.Append(Event{
		Kind: EventJobFinished, JobID: "job_A", Status: StatusCompleted,
		TerminalGen: "gen_1", StructuredResult: caller,
	}); err != nil {
		t.Fatalf("append: %v", err)
	}
	// Mutating the appended object cannot reach the log or the cursor.
	caller.Count = 99

	events, err := s.LoadEvents()
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	got, ok := events[0].StructuredResult.(map[string]any)
	if !ok {
		t.Fatalf("StructuredResult = %T, want a decoded map; the cursor is holding a caller's value", events[0].StructuredResult)
	}
	if got["count"] != float64(1) {
		t.Fatalf("decoded count = %v, want the appended 1", got["count"])
	}
}

// countingFs counts the bytes a store reads back out of the log, so a test can
// assert on the work a reload does rather than on how long it takes.
type countingFs struct {
	afero.Fs
	bytesRead *int64
}

func (c countingFs) Open(name string) (afero.File, error) {
	f, err := c.Fs.Open(name)
	if err != nil {
		return nil, err
	}
	return countingFile{File: f, bytesRead: c.bytesRead}, nil
}

type countingFile struct {
	afero.File
	bytesRead *int64
}

func (c countingFile) Read(p []byte) (int, error) {
	n, err := c.File.Read(p)
	*c.bytesRead += int64(n)
	return n, err
}

func (c countingFile) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.File.ReadAt(p, off)
	*c.bytesRead += int64(n)
	return n, err
}

// TestStoreReloadReadsOnlyNewBytes is the property the tail cursor exists for,
// stated as work rather than as wall time: reloading a log after one append
// reads that append, not the whole file. Before the cursor every reload read the
// file from byte zero, which made a session's delegate creations quadratic in
// its own event count.
func TestStoreReloadReadsOnlyNewBytes(t *testing.T) {
	t.Parallel()
	var bytesRead int64
	fs := countingFs{Fs: afero.NewMemMapFs(), bytesRead: &bytesRead}
	const path = "/jobs.jsonl"
	s, err := openFs(fs, path)
	if err != nil {
		t.Fatalf("openFs: %v", err)
	}
	s.disableSync = true
	defer func() { _ = s.Close() }()
	seed := make([]Event, 0, 200)
	for i := range 200 {
		seed = append(seed, incrementalTestEvent(i))
	}
	if err := s.AppendBatch(seed); err != nil {
		t.Fatalf("append batch: %v", err)
	}
	if _, err := s.Load(); err != nil {
		t.Fatalf("prime load: %v", err)
	}
	info, err := fs.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	logSize := info.Size()
	if logSize < 20*1024 {
		t.Fatalf("fixture log is only %d bytes; too small to tell a tail read from a full one", logSize)
	}

	// One more append, one more reload: the reload must read the new line, not
	// the log. The allowance covers the appended line plus the fixed trailing-byte
	// probe every read makes.
	before := bytesRead
	if err := s.Append(incrementalTestEvent(200)); err != nil {
		t.Fatalf("append: %v", err)
	}
	if _, err := s.Load(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	incremental := bytesRead - before
	if incremental > logSize/8 {
		t.Fatalf("reload after one append read %d bytes of a %d byte log; the cursor is not tailing", incremental, logSize)
	}

	// A store that has never seen the file has no cursor and must read all of it,
	// which is what the number above is being compared against.
	before = bytesRead
	cold, err := openFs(fs, path)
	if err != nil {
		t.Fatalf("cold openFs: %v", err)
	}
	defer func() { _ = cold.Close() }()
	if full := bytesRead - before; full < logSize {
		t.Fatalf("cold open read %d bytes of a %d byte log; the fixture is not measuring reads", full, logSize)
	}
}

// BenchmarkStoreLoadAfterAppend is the shape of the production hot loop the
// cursor exists for: a session that appends an event and reloads its records,
// over and over, as each delegate is created. Before the cursor, ns/op grew
// with the total size of the log (every reload reread and re-decoded the whole
// file); with it, the per-reload decode is proportional to the ONE new event,
// so the numbers across log sizes flatten out.
func BenchmarkStoreLoadAfterAppend(b *testing.B) {
	for _, existing := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprintf("existing=%d", existing), func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "jobs.jsonl")
			s, err := OpenNoSync(path)
			if err != nil {
				b.Fatalf("open: %v", err)
			}
			defer func() { _ = s.Close() }()
			seed := make([]Event, 0, existing)
			for i := range existing {
				seed = append(seed, incrementalTestEvent(i))
			}
			if err := s.AppendBatch(seed); err != nil {
				b.Fatalf("append batch: %v", err)
			}
			if _, err := s.Load(); err != nil {
				b.Fatalf("prime load: %v", err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := s.Append(incrementalTestEvent(existing + i)); err != nil {
					b.Fatalf("append: %v", err)
				}
				if _, err := s.Load(); err != nil {
					b.Fatalf("load: %v", err)
				}
			}
		})
	}
}

// BenchmarkStoreAppendWithLiveCursor prices what the cursor costs the WRITE
// path: while a cursor is live, each append stats the log twice — once to check
// the file is still the one the cursor holds before extending it, once to record
// where it now ends. Run with -benchtime to compare against a store whose cursor
// was never primed (no load, so no stats), which is the shape of the append-only
// producer that never reloads.
func BenchmarkStoreAppendWithLiveCursor(b *testing.B) {
	for _, primed := range []bool{true, false} {
		name := "cursor=live"
		if !primed {
			name = "cursor=absent"
		}
		b.Run(name, func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "jobs.jsonl")
			s, err := OpenNoSync(path)
			if err != nil {
				b.Fatalf("open: %v", err)
			}
			defer func() { _ = s.Close() }()
			if primed {
				if _, err := s.Load(); err != nil {
					b.Fatalf("prime load: %v", err)
				}
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := s.Append(incrementalTestEvent(i)); err != nil {
					b.Fatalf("append: %v", err)
				}
			}
		})
	}
}

// BenchmarkStoreRepeatLoad isolates the reload itself: no appends at all, so
// every iteration after the first is pure cursor bookkeeping.
func BenchmarkStoreRepeatLoad(b *testing.B) {
	for _, existing := range []int{100, 1000, 10000} {
		b.Run(fmt.Sprintf("existing=%d", existing), func(b *testing.B) {
			path := filepath.Join(b.TempDir(), "jobs.jsonl")
			s, err := OpenNoSync(path)
			if err != nil {
				b.Fatalf("open: %v", err)
			}
			defer func() { _ = s.Close() }()
			seed := make([]Event, 0, existing)
			for i := range existing {
				seed = append(seed, incrementalTestEvent(i))
			}
			if err := s.AppendBatch(seed); err != nil {
				b.Fatalf("append batch: %v", err)
			}
			if _, err := s.Load(); err != nil {
				b.Fatalf("prime load: %v", err)
			}
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := s.Load(); err != nil {
					b.Fatalf("load: %v", err)
				}
			}
		})
	}
}

// TestStoreFoldCacheSeesForeignAppendAfterStaleStat pins the hole closed in
// foldCurrentLocked: a cache hit requires the cursor to have consumed through
// the reported file size, not just to trust its recorded size and mtime. A
// filesystem whose stat lags can otherwise leave cursor.offset ahead of
// cursor.size while still reporting the old size; without the consumed-offset
// check the stale stat keeps matching and repeated folded loads would serve
// the old cached fold, hiding an out-of-band append that LoadEvents would
// rescan for (info.Size() != cursor.offset).
func TestStoreFoldCacheSeesForeignAppendAfterStaleStat(t *testing.T) {
	t.Parallel()
	const path = "/jobs.jsonl"
	base := afero.NewMemMapFs()
	fs := &staleStatFs{Fs: base}
	s, err := openFs(fs, path)
	if err != nil {
		t.Fatalf("openFs: %v", err)
	}
	s.disableSync = true
	defer func() { _ = s.Close() }()

	if err := s.Append(incrementalTestEvent(0)); err != nil {
		t.Fatalf("append: %v", err)
	}
	first, err := s.Load()
	if err != nil {
		t.Fatalf("prime load: %v", err)
	}
	nFirst := len(first)
	// Repeat the folded load so the fold cache is populated and served.
	second, err := s.Load()
	if err != nil {
		t.Fatalf("repeat load: %v", err)
	}
	if len(second) != nFirst {
		t.Fatalf("repeat load returned %d jobs, want %d", len(second), nFirst)
	}
	// Freeze the stat, then append through the store: noteAppendedLocked sees
	// the stale size, drops the cursor, and the next load rescans to the real
	// EOF while the recorded size and mtime stay frozen — leaving
	// cursor.offset ahead of cursor.size with a stat that still matches both
	// recorded values, exactly what LoadEvents's rescan guard
	// (info.Size() != cursor.offset) is written to catch.
	frozen, err := base.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	fs.stale = snapshotInfo(frozen)
	if err := s.Append(incrementalTestEvent(1)); err != nil {
		t.Fatalf("append under stale stat: %v", err)
	}
	afterStale, err := s.Load()
	if err != nil {
		t.Fatalf("load under stale stat: %v", err)
	}
	if _, ok := afterStale["job_0"]; !ok {
		t.Fatalf("load under stale stat lost job_0: got %d jobs", len(afterStale))
	}
	// The load above rescanned to the real EOF while the stat still reports
	// the frozen size, so the cursor has consumed past its recorded size.
	if s.cursor.offset <= s.cursor.size {
		t.Fatalf("fixture did not diverge: offset=%d size=%d, want offset ahead of size",
			s.cursor.offset, s.cursor.size)
	}
	// Repeat the folded load so the (stale-based) fold is cached and served.
	if _, err := s.Load(); err != nil {
		t.Fatalf("repeat load under stale stat: %v", err)
	}
	// An out-of-band writer appends past both the stale size and the consumed
	// offset. The bytes are current on read; only the stat lies.
	// A job_started event folds into Load()'s job records (a watch event would
	// not), so the hidden-append assertion below is meaningful.
	foreign := Event{Kind: EventJobStarted, Seq: 3, JobID: "job_foreign_stale_stat", Type: JobShell}
	line, err := json.Marshal(foreign)
	if err != nil {
		t.Fatalf("marshal foreign event: %v", err)
	}
	raw, err := afero.ReadFile(base, path)
	if err != nil {
		t.Fatalf("read log for foreign append: %v", err)
	}
	raw = append(raw, append(line, '\n')...)
	if err := afero.WriteFile(base, path, raw, 0o644); err != nil {
		t.Fatalf("write foreign event: %v", err)
	}

	got, err := s.Load()
	if err != nil {
		t.Fatalf("load after foreign append: %v", err)
	}
	if _, ok := got["job_foreign_stale_stat"]; !ok {
		t.Fatalf("load hid the foreign append: got %d jobs without job_foreign_stale_stat", len(got))
	}
}
