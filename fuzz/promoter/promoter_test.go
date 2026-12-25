package promoter

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// replayFn decides, per replay call index, whether the failure reproduced and
// whether it reproduced as the same bug.
type replayFn func(call int) (failed bool, same bool)

// testAdapter is a configurable Adapter wired to the real bucket store and Go
// emitter, so the promote/dedup paths are exercised end-to-end. Its Signature
// folds Detail into the key for non-panic oracles (and stack frames for panics),
// which is what lets distinct semantic failures dedup independently.
type testAdapter struct {
	pkg    string
	dir    string
	replay replayFn

	emits int
	calls int
}

func (a *testAdapter) Minimize(f Failure) Failure { return f }

func (a *testAdapter) Signature(f Failure) Signature {
	key := f.Detail
	if f.Oracle == Panic && len(f.Stack) > 0 {
		key = strings.Join(topN(f.Stack, 4), "|")
	}
	if key == "" {
		key = ShortHash(f)
	}
	return Signature{Oracle: f.Oracle, Key: key}
}

func (a *testAdapter) Replay(_ context.Context, _ Failure) (bool, bool) {
	c := a.calls
	a.calls++
	return a.replay(c)
}

func (a *testAdapter) Emit(f Failure) (string, error) {
	a.emits++
	return WriteGoTest(a.dir, GoTest{
		Package:    a.pkg,
		Surface:    f.Surface,
		Oracle:     f.Oracle,
		Signature:  a.Signature(f).String(),
		Hash:       ShortHash(f),
		ReplayBody: "\t_ = t // replay of artifact: " + string(f.Artifact),
	})
}

func topN(frames []string, n int) []string {
	if len(frames) < n {
		return frames
	}
	return frames[:n]
}

type fakeQuarantiner struct {
	count        int
	survivedRuns int
	last         Failure
}

func (q *fakeQuarantiner) Quarantine(f Failure, survivedRuns int) error {
	q.count++
	q.survivedRuns = survivedRuns
	q.last = f
	return nil
}

func newHarness(t *testing.T, replay replayFn, k int) (*Promoter, *testAdapter, *fakeQuarantiner, *BucketStore) {
	t.Helper()
	dir := t.TempDir()
	store, err := OpenBucketStore(filepath.Join(dir, "buckets.json"))
	if err != nil {
		t.Fatalf("OpenBucketStore: %v", err)
	}
	adapter := &testAdapter{pkg: "regressions", dir: filepath.Join(dir, "tests"), replay: replay}
	q := &fakeQuarantiner{}
	return New(adapter, store, q, k), adapter, q, store
}

func deterministicFailure() Failure {
	return Failure{
		Surface:  "appwire-seq",
		Oracle:   Invariant,
		Detail:   "status-monotonicity",
		Artifact: json.RawMessage(`{"ops":["init","turn/start"],"seed":42}`),
	}
}

// TestPromote_DeterministicFailure_PromotesOnce is the core acceptance: a
// failure that reproduces all K times with the same signature is promoted, the
// regression test is written, and the bucket is recorded (and survives reopen).
func TestPromote_DeterministicFailure_PromotesOnce(t *testing.T) {
	p, adapter, q, store := newHarness(t, func(int) (bool, bool) { return true, true }, 5)
	f := deterministicFailure()

	out, err := p.Promote(context.Background(), f)
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if out != Promoted {
		t.Fatalf("outcome = %v, want Promoted", out)
	}
	if adapter.emits != 1 {
		t.Fatalf("emits = %d, want 1", adapter.emits)
	}
	if adapter.calls != 5 {
		t.Fatalf("replay calls = %d, want 5 (K)", adapter.calls)
	}
	if q.count != 0 {
		t.Fatalf("quarantine count = %d, want 0", q.count)
	}

	sig := adapter.Signature(f)
	path, ok := store.Get(sig)
	if !ok {
		t.Fatalf("bucket for %s not recorded", sig)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("regression test not written: %v", err)
	}

	// The bucket must survive a reopen (atomic persistence).
	reopened, err := OpenBucketStore(filepath.Join(filepath.Dir(filepath.Dir(path)), "buckets.json"))
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	if !reopened.Has(sig) {
		t.Fatalf("bucket not persisted across reopen")
	}
}

// TestPromote_SameFailureAgain_Dedups proves the second sighting of an
// already-promoted failure emits NO second test.
func TestPromote_SameFailureAgain_Dedups(t *testing.T) {
	p, adapter, _, _ := newHarness(t, func(int) (bool, bool) { return true, true }, 5)
	f := deterministicFailure()

	if out, err := p.Promote(context.Background(), f); err != nil || out != Promoted {
		t.Fatalf("first Promote = %v, %v; want Promoted, nil", out, err)
	}
	callsAfterFirst := adapter.calls

	out, err := p.Promote(context.Background(), f)
	if err != nil {
		t.Fatalf("second Promote: %v", err)
	}
	if out != AlreadyKnown {
		t.Fatalf("second outcome = %v, want AlreadyKnown", out)
	}
	if adapter.emits != 1 {
		t.Fatalf("emits = %d after dedup, want 1 (no second test)", adapter.emits)
	}
	if adapter.calls != callsAfterFirst {
		t.Fatalf("dedup must short-circuit before replay: calls went %d -> %d", callsAfterFirst, adapter.calls)
	}
}

// TestPromote_FlakyFailure_Quarantined proves a failure that does NOT reproduce
// deterministically is quarantined and never emitted — the rule that keeps the
// gate trustworthy.
func TestPromote_FlakyFailure_Quarantined(t *testing.T) {
	// Reproduces on the first replay, then stops: a classic flake.
	flaky := func(call int) (bool, bool) { return call == 0, true }
	p, adapter, q, store := newHarness(t, flaky, 5)

	out, err := p.Promote(context.Background(), deterministicFailure())
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if out != Quarantined {
		t.Fatalf("outcome = %v, want Quarantined", out)
	}
	if adapter.emits != 0 {
		t.Fatalf("emits = %d, want 0 (flake must never be emitted)", adapter.emits)
	}
	if q.count != 1 {
		t.Fatalf("quarantine count = %d, want 1", q.count)
	}
	if q.survivedRuns != 1 {
		t.Fatalf("survivedRuns = %d, want 1 (failed on the 2nd replay)", q.survivedRuns)
	}
	if store.Len() != 0 {
		t.Fatalf("store recorded a flake: len = %d, want 0", store.Len())
	}
}

// TestPromote_SignatureShift_Quarantined proves a failure that reproduces but as
// a DIFFERENT bug each time is also quarantined.
func TestPromote_SignatureShift_Quarantined(t *testing.T) {
	shifting := func(call int) (bool, bool) { return true, call < 2 }
	p, adapter, q, _ := newHarness(t, shifting, 5)

	out, err := p.Promote(context.Background(), deterministicFailure())
	if err != nil {
		t.Fatalf("Promote: %v", err)
	}
	if out != Quarantined {
		t.Fatalf("outcome = %v, want Quarantined", out)
	}
	if adapter.emits != 0 {
		t.Fatalf("emits = %d, want 0", adapter.emits)
	}
	if q.count != 1 {
		t.Fatalf("quarantine count = %d, want 1", q.count)
	}
}

// TestPromote_DistinctSemanticFailures_DedupIndependently guards against the
// dedup over-collapse the design review flagged: two different invariant
// violations (no distinguishing stack) must get different signatures and both
// promote, not be dropped as already-known.
func TestPromote_DistinctSemanticFailures_DedupIndependently(t *testing.T) {
	p, adapter, _, store := newHarness(t, func(int) (bool, bool) { return true, true }, 3)

	f1 := Failure{Surface: "appwire-seq", Oracle: Invariant, Detail: "status-monotonicity",
		Artifact: json.RawMessage(`{"a":1}`)}
	f2 := Failure{Surface: "appwire-seq", Oracle: Invariant, Detail: "no-wedge",
		Artifact: json.RawMessage(`{"b":2}`)}

	if out, _ := p.Promote(context.Background(), f1); out != Promoted {
		t.Fatalf("f1 outcome = %v, want Promoted", out)
	}
	if out, _ := p.Promote(context.Background(), f2); out != Promoted {
		t.Fatalf("f2 outcome = %v, want Promoted (distinct invariant must not dedup against f1)", out)
	}
	if adapter.emits != 2 {
		t.Fatalf("emits = %d, want 2", adapter.emits)
	}
	if store.Len() != 2 {
		t.Fatalf("store len = %d, want 2 distinct buckets", store.Len())
	}
}

// TestRenderGoTest_ProducesCompilableSource confirms the emitter output is valid,
// gofmt-clean Go with the deterministic regression name and provenance trailer.
func TestRenderGoTest_ProducesCompilableSource(t *testing.T) {
	src, err := RenderGoTest(GoTest{
		Package:    "regressions",
		Surface:    "appwire-seq",
		Oracle:     Invariant,
		Signature:  "invariant:status-monotonicity",
		Seam:       "Router.Dispatch",
		Hash:       "abc123def456",
		ReplayBody: "\t_ = t",
	})
	if err != nil {
		t.Fatalf("RenderGoTest: %v", err)
	}
	got := string(src)
	for _, want := range []string{
		"package regressions",
		"func TestRegression_appwire_seq_invariant_abc123def456(t *testing.T)",
		"DO NOT EDIT by hand",
		"Seam: Router.Dispatch",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("generated source missing %q:\n%s", want, got)
		}
	}
}

// TestRenderGoTest_RejectsMalformedBody ensures a bad ReplayBody fails loudly at
// gofmt time rather than emitting an uncompilable regression test.
func TestRenderGoTest_RejectsMalformedBody(t *testing.T) {
	_, err := RenderGoTest(GoTest{
		Package:    "regressions",
		Surface:    "x",
		Oracle:     Panic,
		Hash:       "deadbeef0000",
		ReplayBody: "this is ( not valid go",
	})
	if err == nil {
		t.Fatal("expected error for malformed replay body, got nil")
	}
}

// dirEntries lists the names in dir, treating a directory that was never
// created as empty.
func dirEntries(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func TestOpenBucketStore_StartsEmpty(t *testing.T) {
	cases := []struct {
		name    string
		content *string // nil means no file on disk
	}{
		{"missing file", nil},
		{"empty file", new("")},
		{"null document", new("null")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state", "buckets.json")
			if tc.content != nil {
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(*tc.content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			store, err := OpenBucketStore(path)
			if err != nil {
				t.Fatalf("OpenBucketStore: %v", err)
			}
			if store.Len() != 0 {
				t.Fatalf("store len = %d, want 0", store.Len())
			}
			// A null document must leave a store that accepts new buckets.
			if err := store.Add(Signature{Oracle: Invariant, Key: "k"}, "k_test.go"); err != nil {
				t.Fatalf("Add on a fresh store: %v", err)
			}
		})
	}
}

func TestOpenBucketStore_ReadFailureIsReported(t *testing.T) {
	errRead := errors.New("injected read failure")
	ops := osBucketStoreOps
	ops.readFile = func(string) ([]byte, error) { return nil, errRead }

	store, err := openBucketStoreWithOps(filepath.Join(t.TempDir(), "buckets.json"), ops)
	if !errors.Is(err, errRead) {
		t.Fatalf("err = %v, want the read failure", err)
	}
	if store != nil {
		t.Fatal("a store was returned alongside the read failure")
	}
}

func TestOpenBucketStore_UnparsableFileIsReportedAndKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "buckets.json")
	if err := os.WriteFile(path, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}

	store, err := OpenBucketStore(path)
	if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
		t.Fatalf("err = %v, want a JSON syntax error", err)
	}
	if store != nil {
		t.Fatal("a store was returned alongside the parse failure")
	}
	if got, readErr := os.ReadFile(path); readErr != nil || string(got) != "{" {
		t.Fatalf("unparsable file was altered: %q, %v", got, readErr)
	}
}

// failingTempFile wraps a real temp file so a failed Add has something on disk
// that it must clean up.
type failingTempFile struct {
	atomicFile
	writeErr error
	closeErr error
}

func (f *failingTempFile) Write(p []byte) (int, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	return f.atomicFile.Write(p)
}

func (f *failingTempFile) Close() error {
	err := f.atomicFile.Close()
	if f.closeErr != nil {
		return f.closeErr
	}
	return err
}

// TestBucketStoreAdd_FailureLeavesNothingOnDisk proves each step of the atomic
// write reports its error and leaves neither a committed store nor a stray
// temp file.
func TestBucketStoreAdd_FailureLeavesNothingOnDisk(t *testing.T) {
	errInjected := errors.New("injected failure")
	cases := []struct {
		name  string
		fault func(ops *bucketStoreOps)
	}{
		{"create directory", func(ops *bucketStoreOps) {
			ops.mkdirAll = func(string, os.FileMode) error { return errInjected }
		}},
		{"create temp file", func(ops *bucketStoreOps) {
			ops.createTemp = func(string, string) (atomicFile, error) { return nil, errInjected }
		}},
		{"write temp file", func(ops *bucketStoreOps) {
			ops.createTemp = func(dir, pattern string) (atomicFile, error) {
				f, err := os.CreateTemp(dir, pattern)
				return &failingTempFile{atomicFile: f, writeErr: errInjected}, err
			}
		}},
		{"close temp file", func(ops *bucketStoreOps) {
			ops.createTemp = func(dir, pattern string) (atomicFile, error) {
				f, err := os.CreateTemp(dir, pattern)
				return &failingTempFile{atomicFile: f, closeErr: errInjected}, err
			}
		}},
		{"rename into place", func(ops *bucketStoreOps) {
			ops.rename = func(string, string) error { return errInjected }
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "state")
			ops := osBucketStoreOps
			tc.fault(&ops)
			store, err := openBucketStoreWithOps(filepath.Join(dir, "buckets.json"), ops)
			if err != nil {
				t.Fatal(err)
			}

			err = store.Add(Signature{Oracle: Invariant, Key: "k"}, "k_test.go")
			if !errors.Is(err, errInjected) {
				t.Fatalf("Add err = %v, want the injected failure", err)
			}
			if left := dirEntries(t, dir); len(left) != 0 {
				t.Fatalf("failed Add left files behind: %v", left)
			}
		})
	}
}

func TestRenderGoTest_RejectsMissingPackageOrHash(t *testing.T) {
	base := GoTest{Package: "regressions", Surface: "9/a", Oracle: Panic, Hash: "abc", ReplayBody: "\t_ = t"}
	if _, err := RenderGoTest(base); err != nil {
		t.Fatalf("valid input rejected: %v", err)
	}
	noPackage := base
	noPackage.Package = ""
	noHash := base
	noHash.Hash = ""
	for name, g := range map[string]GoTest{"empty package": noPackage, "empty hash": noHash} {
		t.Run(name, func(t *testing.T) {
			if src, err := RenderGoTest(g); err == nil {
				t.Fatalf("accepted, rendered:\n%s", src)
			}
		})
	}
}

func TestSanitizeIdent(t *testing.T) {
	for in, want := range map[string]string{
		"":         "x",
		"9/a":      "x9_a",
		"a-b.c":    "a_b_c",
		"Plain9":   "Plain9",
		"http-5xx": "http_5xx",
	} {
		if got := sanitizeIdent(in); got != want {
			t.Errorf("sanitizeIdent(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestWriteGoTest_FailureWritesNothing proves a render, directory or write
// failure is reported and leaves no regression test behind.
func TestWriteGoTest_FailureWritesNothing(t *testing.T) {
	errInjected := errors.New("injected failure")
	good := GoTest{Package: "regressions", Surface: "9/a", Oracle: Panic, Hash: "abc", ReplayBody: "\t_ = t"}
	cases := []struct {
		name string
		g    GoTest
		ops  goTestOps
		// injected is true when the failure comes from ops rather than rendering.
		injected bool
	}{
		{"render", GoTest{Hash: "abc"}, goTestOps{mkdirAll: os.MkdirAll, writeFile: os.WriteFile}, false},
		{"create directory", good, goTestOps{
			mkdirAll:  func(string, os.FileMode) error { return errInjected },
			writeFile: os.WriteFile,
		}, true},
		{"write file", good, goTestOps{
			mkdirAll:  os.MkdirAll,
			writeFile: func(string, []byte, os.FileMode) error { return errInjected },
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "out")
			path, err := writeGoTestWithOps(dir, tc.g, tc.ops)
			if err == nil {
				t.Fatalf("succeeded, wrote %q", path)
			}
			if tc.injected && !errors.Is(err, errInjected) {
				t.Fatalf("err = %v, want the injected failure", err)
			}
			if path != "" {
				t.Fatalf("path = %q on failure, want empty", path)
			}
			if left := dirEntries(t, dir); len(left) != 0 {
				t.Fatalf("failed write left files behind: %v", left)
			}
		})
	}
}

// TestWriteGoTest_RenderFailureCreatesNoDirectory proves the public entry
// point surfaces a render failure before it touches the filesystem.
func TestWriteGoTest_RenderFailureCreatesNoDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "out")
	if _, err := WriteGoTest(dir, GoTest{Hash: "abc"}); err == nil {
		t.Fatal("render failure not propagated")
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("output dir exists after a render failure: %v", err)
	}
}

func TestOutcomeString(t *testing.T) {
	for o, want := range map[Outcome]string{
		Promoted:     "promoted",
		AlreadyKnown: "already-known",
		Quarantined:  "quarantined",
		Outcome(0):   "outcome(0)",
	} {
		if got := o.String(); got != want {
			t.Errorf("Outcome(%d).String() = %q, want %q", int(o), got, want)
		}
	}
}

func TestNew_DefaultsKToFive(t *testing.T) {
	for _, k := range []int{0, -3} {
		if got := New(nil, nil, nil, k).K; got != 5 {
			t.Errorf("New(k=%d).K = %d, want 5", k, got)
		}
	}
	if got := New(nil, nil, nil, 3).K; got != 3 {
		t.Errorf("New(k=3).K = %d, want 3", got)
	}
}

// emitFailAdapter is a testAdapter whose Emit fails.
type emitFailAdapter struct {
	*testAdapter
	err error
}

func (a emitFailAdapter) Emit(Failure) (string, error) { return "", a.err }

// quarantineFail is a Quarantiner whose log write fails.
type quarantineFail struct{ err error }

func (q quarantineFail) Quarantine(Failure, int) error { return q.err }

// TestPromote_StageFailuresAreReportedAndRecordNothing proves an emit, record
// or quarantine failure reaches the caller and no bucket reaches disk.
func TestPromote_StageFailuresAreReportedAndRecordNothing(t *testing.T) {
	errInjected := errors.New("injected failure")
	reproduces := func(int) (bool, bool) { return true, true }
	cases := []struct {
		name    string
		replay  replayFn
		arrange func(p *Promoter, a *testAdapter, store *BucketStore)
		want    Outcome
	}{
		{"emit", reproduces, func(p *Promoter, a *testAdapter, _ *BucketStore) {
			p.adapter = emitFailAdapter{testAdapter: a, err: errInjected}
		}, 0},
		{"record", reproduces, func(_ *Promoter, _ *testAdapter, store *BucketStore) {
			store.ops.mkdirAll = func(string, os.FileMode) error { return errInjected }
		}, 0},
		{"quarantine", func(int) (bool, bool) { return false, false }, func(p *Promoter, _ *testAdapter, _ *BucketStore) {
			p.log = quarantineFail{err: errInjected}
		}, Quarantined},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, adapter, _, store := newHarness(t, tc.replay, 2)
			tc.arrange(p, adapter, store)

			out, err := p.Promote(context.Background(), deterministicFailure())
			if !errors.Is(err, errInjected) {
				t.Fatalf("err = %v, want the injected failure", err)
			}
			if out != tc.want {
				t.Fatalf("outcome = %v, want %v", out, tc.want)
			}
			reopened, err := OpenBucketStore(store.path)
			if err != nil {
				t.Fatal(err)
			}
			if reopened.Len() != 0 {
				t.Fatalf("a bucket reached disk despite the failure: len = %d", reopened.Len())
			}
		})
	}
}
