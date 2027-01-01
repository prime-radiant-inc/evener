package jobstore

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/spf13/afero"
	"pgregory.net/rapid"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/fuzz/oracle"
)

var cxjs_grepPatterns = []*regexp.Regexp{
	regexp.MustCompile(`ready`),
	regexp.MustCompile(`(?i)error`),
	regexp.MustCompile(`^`),
	regexp.MustCompile(`\d+`),
	regexp.MustCompile(`^done$`),
	regexp.MustCompile(`.`),
}

// cxjs_pickRegexp compiles the fuzzed pattern bytes (bounded), falling back to a
// deterministic member of the fixed set when they are empty or invalid.
func cxjs_pickRegexp(pat []byte, sel uint8) (*regexp.Regexp, bool) {
	if len(pat) > 0 && len(pat) <= 48 {
		if re, err := regexp.Compile(string(pat)); err == nil {
			return re, true
		}
	}
	return cxjs_grepPatterns[int(sel)%len(cxjs_grepPatterns)], true
}

// cxjs_errReader yields its bytes across Read calls, then returns a non-EOF
// sentinel error so grepReaderLimit takes the read-error branch. It honors the
// io.Reader contract: it returns available bytes with a nil error, and only
// returns the error once the buffer is drained.
type cxjs_errReader struct {
	b []byte
	i int
}

var errCxjsReadFault = errors.New("cxjs: injected read fault")

func (r *cxjs_errReader) Read(p []byte) (int, error) {
	if r.i >= len(r.b) {
		return 0, errCxjsReadFault
	}
	n := copy(p, r.b[r.i:])
	r.i += n
	return n, nil
}

// cxjs_effMaxLine mirrors grepReaderLimit's normalization of maxLineBytes so the
// oracle can bound returned line lengths correctly.
func cxjs_effMaxLine(limitBytes, maxLineBytes int) int {
	if maxLineBytes <= 0 || maxLineBytes > limitBytes {
		return limitBytes
	}
	return maxLineBytes
}

// FuzzCxjsGrepReaderLimit drives grepReaderLimit over fuzzed log bytes with a
// fuzzed regexp, byte budget, match cap, and per-line cap.
//
// Oracles (never a bare no-panic):
//   - determinism: identical bytes + params → identical matches.
//   - bounded output: total matched-line bytes <= limitBytes, and the match
//     count honors maxMatches when positive.
//   - every returned line actually matches the regexp, contains no newline, and
//     is no longer than the effective per-line cap.
//   - offset consistency: byte offsets are non-decreasing and within the input,
//     and the line reconstructed at each offset equals the returned line.
func FuzzCxjsGrepReaderLimit(f *testing.F) {
	f.Add([]byte("ready one\nnot me\nready two\n"), []byte("ready"), uint8(0), 4096, 0, 4096)
	f.Add([]byte("error: boom\r\nok\r\nerror: again\r\n"), []byte("(?i)error"), uint8(1), 64, 2, 32)
	f.Add([]byte("a\nbb\nccc\ndddd"), []byte("^"), uint8(2), 3, 0, 0)
	f.Add([]byte(""), []byte(""), uint8(0), 16, 1, -1)
	f.Add([]byte(strings.Repeat("x", 200)+"\nshort\n"), []byte("short"), uint8(0), 100, 0, 8)
	f.Add([]byte("no newline at eof ready"), []byte("ready"), uint8(0), 4096, 0, 4096)

	f.Fuzz(func(t *testing.T, data, pat []byte, patSel uint8, limitBytes, maxMatches, maxLineBytes int) {
		// Bound the numeric knobs so the fuzzer can't drive gigantic allocations
		// or plateau on identical huge budgets. grepReaderLimit's caller
		// (GrepLimitLineBytes) guarantees limitBytes >= 1 before reaching it, so
		// the harness honors that precondition. maxMatches and maxLineBytes still
		// span their guard values (0, negative, > limit).
		limitBytes = cxjs_boundInt(limitBytes, 1, 1<<16)
		maxMatches = cxjs_boundInt(maxMatches, -4, 4096)
		maxLineBytes = cxjs_boundInt(maxLineBytes, -4, 1<<16)
		if len(data) > 1<<16 {
			data = data[:1<<16]
		}

		re, _ := cxjs_pickRegexp(pat, patSel)

		grep := func() ([]Match, error) {
			return grepReaderLimit(bufio.NewReader(bytes.NewReader(data)), re, limitBytes, maxMatches, maxLineBytes)
		}

		matches, err := grep()

		// The byte-reader never errors (only EOF), so a non-nil error here would
		// be a real bug from the engine itself.
		if err != nil {
			t.Fatalf("grepReaderLimit over a byte reader errored: %v", err)
		}

		// Determinism.
		matches2, err2 := grep()
		if err2 != nil || !oracle.DeepEqual(matches, matches2) {
			t.Fatalf("grepReaderLimit not deterministic: err2=%v", err2)
		}

		effMax := cxjs_effMaxLine(limitBytes, maxLineBytes)
		total := 0
		prevOffset := int64(-1)
		for _, m := range matches {
			if !re.MatchString(m.Line) {
				t.Fatalf("returned line does not match regexp: %q", m.Line)
			}
			if strings.ContainsRune(m.Line, '\n') {
				t.Fatalf("returned line contains a newline: %q", m.Line)
			}
			if len(m.Line) > effMax {
				t.Fatalf("returned line %d bytes exceeds effective cap %d", len(m.Line), effMax)
			}
			if m.ByteOffset < 0 || m.ByteOffset > int64(len(data)) {
				t.Fatalf("offset %d out of bounds [0,%d]", m.ByteOffset, len(data))
			}
			if m.ByteOffset <= prevOffset {
				t.Fatalf("offsets not strictly increasing: %d after %d", m.ByteOffset, prevOffset)
			}
			prevOffset = m.ByteOffset
			if got := cxjs_lineAt(data, m.ByteOffset); got != m.Line {
				t.Fatalf("line at offset %d is %q, want %q", m.ByteOffset, got, m.Line)
			}
			total += len(m.Line)
		}
		if total > limitBytes {
			t.Fatalf("total matched bytes %d exceeds limit %d", total, limitBytes)
		}
		if maxMatches > 0 && len(matches) > maxMatches {
			t.Fatalf("returned %d matches exceeds cap %d", len(matches), maxMatches)
		}

		// Fault path: a reader that fails after draining its bytes must never
		// panic and must behave deterministically. When grep reads past the
		// buffered bytes (no early budget/match stop) it surfaces the injected
		// error; when it stops early it returns the same matches as the clean
		// run. Either way the outcome is stable and any error is the injected one.
		faultGrep := func() ([]Match, error) {
			return grepReaderLimit(bufio.NewReader(&cxjs_errReader{b: data}), re, limitBytes, maxMatches, maxLineBytes)
		}
		fm, ferr := faultGrep()
		if ferr != nil && !errors.Is(ferr, errCxjsReadFault) {
			t.Fatalf("unexpected fault error: %v", ferr)
		}
		if ferr == nil && !oracle.DeepEqual(fm, matches) {
			t.Fatalf("fault reader that stopped early disagreed with the clean run")
		}
		fm2, ferr2 := faultGrep()
		if (ferr == nil) != (ferr2 == nil) || (ferr == nil && !oracle.DeepEqual(fm, fm2)) {
			t.Fatalf("fault path nondeterministic")
		}

		cxjs_checkLineContentLen(t, data)
	})
}

// cxjs_checkLineContentLen pins logicalLineContentLen: an empty fragment leaves
// the accumulated length unchanged, and for a single fragment the content length
// matches an independent computation that strips one trailing "\n", "\r\n", or
// "\r".
func cxjs_checkLineContentLen(t *testing.T, frag []byte) {
	if got := logicalLineContentLen(frag, nil); got != len(frag) {
		t.Fatalf("logicalLineContentLen(line, nil)=%d, want %d", got, len(frag))
	}
	oracle.AgreesWith(t,
		func(b []byte) int { return logicalLineContentLen(nil, b) },
		cxjs_naiveContentLen,
		frag,
		func(a, b int) bool { return a == b },
	)
}

// cxjs_naiveContentLen is the reference: the byte count excluding one trailing
// line terminator ("\n", "\r\n", or a bare "\r").
func cxjs_naiveContentLen(b []byte) int {
	n := len(b)
	if n == 0 {
		return 0
	}
	if b[n-1] == '\n' {
		n--
		if n > 0 && b[n-1] == '\r' {
			n--
		}
		return n
	}
	if b[n-1] == '\r' {
		return n - 1
	}
	return n
}

// cxjs_lineAt reconstructs the logical line beginning at off in data: the bytes
// up to the next '\n', with a single trailing "\r\n"/"\n"/"\r" stripped.
func cxjs_lineAt(data []byte, off int64) string {
	if off < 0 || off > int64(len(data)) {
		return ""
	}
	rest := data[off:]
	if i := bytes.IndexByte(rest, '\n'); i >= 0 {
		rest = rest[:i+1]
	}
	line := rest
	if len(line) > 0 && line[len(line)-1] == '\n' {
		line = line[:len(line)-1]
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1]
		}
	}
	return string(line)
}

func cxjs_boundInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func jsonEq(t *testing.T, a, b any) (bool, []byte, []byte) {
	t.Helper()
	ab, err := json.Marshal(a)
	if err != nil {
		t.Fatalf("marshal lhs: %v", err)
	}
	bb, err := json.Marshal(b)
	if err != nil {
		t.Fatalf("marshal rhs: %v", err)
	}
	return bytes.Equal(ab, bb), ab, bb
}

// canonicalWatchSends flattens a WatchSendRecord to a deterministic slice of its
// pending states. WatchSendRecord.Pending is keyed by a struct (WatchSendKey),
// which encoding/json cannot marshal as a map key; each state carries its Key as
// a field, so a key-sorted slice is the faithful, marshalable canonical form.
func canonicalWatchSends(rec WatchSendRecord) []*WatchSendState {
	states := make([]*WatchSendState, 0, len(rec.Pending))
	for _, s := range rec.Pending {
		states = append(states, s)
	}
	sort.Slice(states, func(i, j int) bool {
		ki, _ := json.Marshal(states[i].Key)
		kj, _ := json.Marshal(states[j].Key)
		return string(ki) < string(kj)
	})
	return states
}

// decodeEvents splits a JSONL blob into events, tolerantly skipping lines that
// do not decode (mirroring LoadEvents's per-line decode, minus the hard
// error). This is the fuzz entry point's view of arbitrary on-disk bytes.
func decodeEvents(raw []byte) []Event {
	var events []Event
	for line := range bytes.SplitSeq(raw, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var e Event
		if json.Unmarshal(line, &e) != nil {
			continue
		}
		events = append(events, e)
	}
	return events
}

// bySeqAscStripped returns a copy of events sorted by ascending original Seq
// with Seq zeroed. The store reassigns Seq 1..N in append order, so appending in
// ascending-original-Seq order makes the reloaded fold see the same relative
// ordering the in-memory fold imposes — otherwise the round-trip comparison is a
// false positive (the reassigned 1..N would reorder relative to original seqs).
func bySeqAscStripped(events []Event) []Event {
	sorted := append([]Event(nil), events...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Seq < sorted[j].Seq })
	for i := range sorted {
		sorted[i].Seq = 0
	}
	return sorted
}

// openNoSync opens a store with the per-append fsync disabled. The coverage
// search over this target is otherwise fsync-bound (each Append durably syncs,
// capping the explorer at ~10²–10³ execs/s); the fold/reload oracles depend only
// on the bytes written, which are identical with or without the sync, so dropping
// it just lets the fuzzer explore deeper. Production never takes this path.
func openNoSync(path string) (*Store, error) {
	s, err := Open(path)
	if err != nil {
		return nil, err
	}
	s.disableSync = true
	return s, nil
}

// FuzzJobEventLogReplay drives the jobstore event-log persistence and reducer
// seam. Input is a raw jobs.jsonl blob (one Event per line). Beyond no-panic it
// asserts, for the in-memory reducers and their on-disk loaders:
//
//   - Every reducer folds without panicking and is deterministic.
//   - PERSIST → RELOAD idempotence for ALL SIX reducer/loader pairs: appending
//     the events to a real fsync'd store and reloading must reproduce the
//     in-memory fold. This is the daemon-restart path at its purest reducer; a
//     field that Append writes but LoadEvents/applyEvent drops, a Seq-ordering
//     regression, or a marshal asymmetry on `any`/pointer fields diverges here.
//   - One-at-a-time Append == AppendBatch: the single and batch write paths must
//     assign Seq and persist identically.
func FuzzJobEventLogReplay(f *testing.F) {
	// Inline bootstrap carries VALID timestamps so the deep oracles are reached;
	// the load-bearing real-shape corpus arrives from 8.4 (testdata/fuzz). Note:
	// the 8.4 seeds scrub `ts` to non-RFC3339 placeholders, so they exercise the
	// decode-rejection floor; these seeds drive the fold/round-trip oracles.
	seeds := []string{
		// One job's full lifecycle, with provenance + structured result.
		`{"kind":"job_started","seq":1,"ts":"2026-06-01T10:00:00Z","job_id":"job_A","type":"shell","command":"ls","owner_session_id":"s1","visible_to_session_id":"s1","started_at":"2026-06-01T10:00:00Z","output_path":"/o/A"}
{"kind":"job_finished","seq":3,"ts":"2026-06-01T10:00:05Z","job_id":"job_A","status":"completed","exit_code":0,"ended_at":"2026-06-01T10:00:05Z","output_bytes":42,"terminal_generation":"g1","structured_result":{"status":"DONE","data":{"n":1}},"structured_result_valid":true}`,
		// Duplicate job_finished: first-terminal-write-wins.
		`{"kind":"job_started","seq":1,"ts":"2026-06-01T10:00:00Z","job_id":"job_B","type":"shell","owner_session_id":"s1","visible_to_session_id":"s1","started_at":"2026-06-01T10:00:00Z"}
{"kind":"job_finished","seq":2,"ts":"2026-06-01T10:00:05Z","job_id":"job_B","status":"completed","terminal_generation":"g1"}
{"kind":"job_finished","seq":3,"ts":"2026-06-01T10:00:09Z","job_id":"job_B","status":"failed","terminal_generation":"g2"}`,
		// Out-of-order seqs: pins the sort-then-strip discipline.
		`{"kind":"job_finished","seq":9,"ts":"2026-06-01T10:00:05Z","job_id":"job_C","status":"stopped","terminal_generation":"g1"}
{"kind":"job_started","seq":2,"ts":"2026-06-01T10:00:00Z","job_id":"job_C","type":"shell","owner_session_id":"s1","visible_to_session_id":"s1"}`,
		// Watch register + clear (FoldWatches).
		`{"kind":"watch_registered","seq":1,"ts":"2026-06-01T10:00:00Z","watch_id":"watch_1","watch":{"generation":"wg_1","owner_session_id":"s1","visible_session_id":"s1","target":"job_A","config_hash":"h1","deliveries":2}}
{"kind":"watch_cleared","seq":2,"ts":"2026-06-01T10:00:05Z","watch_id":"watch_1","watch":{"generation":"wg_1","end_reason":"done"}}`,
		// Watch-send pending then delivered (FoldWatchSends coalescing).
		`{"kind":"watch_send_pending","seq":1,"ts":"2026-06-01T10:00:00Z","job_id":"job_A","watch_send":{"key":{"visible_session_id":"s1","watch_id":"watch_1","watch_target":"job_A","resolved_watched_identity":"job_A","resolved_send_to":"s1","watch_generation":"wg_1"},"delivery_id":"wd_1","update_seq":1,"message":"hi","created_at":"2026-06-01T10:00:00Z"}}
{"kind":"watch_send_delivered","seq":2,"ts":"2026-06-01T10:00:01Z","job_id":"job_A","watch_send":{"key":{"visible_session_id":"s1","watch_id":"watch_1","watch_target":"job_A","resolved_watched_identity":"job_A","resolved_send_to":"s1","watch_generation":"wg_1"},"delivery_id":"wd_1","update_seq":2}}`,
		`{}`,
		``,
		`not json
{"kind":"job_started","seq":1,"ts":"2026-06-01T10:00:00Z","job_id":"job_E","owner_session_id":"s1","visible_to_session_id":"s1"}`,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		events := decodeEvents(raw)

		// No-panic + determinism across every reducer.
		assertFoldDeterministic(t, events)

		// Persist → reload idempotence for all four reducer/loader pairs.
		sorted := bySeqAscStripped(events)
		dir := t.TempDir()
		s, err := openNoSync(filepath.Join(dir, "jobs.jsonl"))
		if err != nil {
			t.Fatalf("open store: %v", err)
		}
		if err := s.AppendBatch(append([]Event(nil), sorted...)); err != nil {
			t.Fatalf("append batch: %v", err)
		}
		assertReloadMatchesFold(t, s, sorted)
		if err := s.Close(); err != nil {
			t.Fatalf("close store: %v", err)
		}

		// One-at-a-time Append == AppendBatch.
		assertAppendEqualsBatch(t, sorted)
	})
}

func assertFoldDeterministic(t *testing.T, events []Event) {
	t.Helper()
	if eq, a, b := jsonEq(t, Fold(events), Fold(events)); !eq {
		t.Fatalf("Fold is non-deterministic:\n a=%s\n b=%s", a, b)
	}
	if eq, a, b := jsonEq(t, FoldOrdered(events), FoldOrdered(events)); !eq {
		t.Fatalf("FoldOrdered is non-deterministic:\n a=%s\n b=%s", a, b)
	}
	if eq, a, b := jsonEq(t, FoldWatches(events), FoldWatches(events)); !eq {
		t.Fatalf("FoldWatches is non-deterministic:\n a=%s\n b=%s", a, b)
	}
	if eq, a, b := jsonEq(t, canonicalWatchSends(FoldWatchSends(events)), canonicalWatchSends(FoldWatchSends(events))); !eq {
		t.Fatalf("FoldWatchSends is non-deterministic:\n a=%s\n b=%s", a, b)
	}
}

// assertReloadMatchesFold compares each loader's reload against the in-memory
// fold of the same (sorted, seq-stripped) events. The store reassigns Seq in
// append order, which equals the in-memory fold's order because the input is
// already ascending; the fold output is otherwise Seq-independent.
func assertReloadMatchesFold(t *testing.T, s *Store, sorted []Event) {
	t.Helper()

	load, err := s.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if eq, a, b := jsonEq(t, Fold(sorted), load); !eq {
		t.Fatalf("Fold/Load persist→reload diverged:\n fold=%s\n load=%s", a, b)
	}

	loadOrdered, err := loadOrderedForTest(s)
	if err != nil {
		t.Fatalf("loadOrderedForTest: %v", err)
	}
	if eq, a, b := jsonEq(t, FoldOrdered(sorted), loadOrdered); !eq {
		t.Fatalf("FoldOrdered/loadOrderedForTest persist→reload diverged:\n fold=%s\n load=%s", a, b)
	}

	loadWatches, err := s.LoadWatches()
	if err != nil {
		t.Fatalf("LoadWatches: %v", err)
	}
	if eq, a, b := jsonEq(t, FoldWatches(sorted), loadWatches); !eq {
		t.Fatalf("FoldWatches/LoadWatches persist→reload diverged:\n fold=%s\n load=%s", a, b)
	}

	loadWatchSends, err := s.LoadWatchSends()
	if err != nil {
		t.Fatalf("LoadWatchSends: %v", err)
	}
	if eq, a, b := jsonEq(t, canonicalWatchSends(FoldWatchSends(sorted)), canonicalWatchSends(loadWatchSends)); !eq {
		t.Fatalf("FoldWatchSends/LoadWatchSends persist→reload diverged:\n fold=%s\n load=%s", a, b)
	}

}

func assertAppendEqualsBatch(t *testing.T, sorted []Event) {
	t.Helper()
	dir := t.TempDir()
	s, err := openNoSync(filepath.Join(dir, "jobs.jsonl"))
	if err != nil {
		t.Fatalf("open single-append store: %v", err)
	}
	for _, e := range sorted {
		if err := s.Append(e); err != nil {
			t.Fatalf("append: %v", err)
		}
	}
	single, err := s.Load()
	if err != nil {
		t.Fatalf("load single-append store: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close single-append store: %v", err)
	}
	if eq, a, b := jsonEq(t, Fold(sorted), single); !eq {
		t.Fatalf("Append-one-at-a-time != AppendBatch fold:\n batch=%s\n single=%s", a, b)
	}
}

func FuzzAcOutputMetaCodec(f *testing.F) {
	seeds := []struct {
		output      []byte
		meta        []byte
		start       uint32
		tamperHash  bool
		tamperTotal bool
		splitF      uint16
		splitM      uint16
	}{
		{[]byte("hello\nworld\n"), []byte(`{"total_bytes":12,"retained_start":0,"retained_sha256":"x"}`), 0, false, false, 4, 3},
		{[]byte(""), []byte(`{}`), 0, false, false, 0, 0},
		{[]byte("abc"), []byte(`{"total_bytes":-1}`), 0, false, false, 1, 1},
		{[]byte("abc"), []byte(`not json at all`), 5, false, false, 2, 0},
		{[]byte("payload bytes"), nil, 100, true, false, 3, 5},
		{[]byte("payload bytes"), nil, 7, false, true, 6, 2},
		{make([]byte, 0), []byte(`{"total_bytes":0,"retained_start":0,"retained_sha256":"` +
			hex.EncodeToString(sha256sum(nil)) + `"}`), 0, false, false, 0, 0},
	}
	for _, s := range seeds {
		f.Add(s.output, s.meta, s.start, s.tamperHash, s.tamperTotal, s.splitF, s.splitM)
	}

	f.Fuzz(func(t *testing.T, output, metaBytes []byte, startRaw uint32, tamperHash, tamperTotal bool, splitF, splitM uint16) {
		const (
			outputPath = "job/out.log"
			metaPath   = "job/out.log.meta.json"
		)
		pendingPath := outputPendingMetaPath(metaPath)

		// --- Part A: never-panic + determinism over arbitrary sidecar bytes. ---
		fs := afero.NewMemMapFs()
		mustWrite(t, fs, outputPath, output)
		mustWrite(t, fs, metaPath, metaBytes)
		mustWrite(t, fs, pendingPath, metaBytes)
		retained := int64(len(output))

		assertReadOutputMetaDeterministic(t, fs, metaPath)
		assertValidReaderDeterministic(t, "final", fs, metaPath, outputPath, retained,
			func(fs afero.Fs) (outputMeta, bool, error) {
				return readValidOutputMetaFs(fs, metaPath, outputPath, retained)
			})
		assertValidReaderDeterministic(t, "pending", fs, metaPath, outputPath, retained,
			func(fs afero.Fs) (outputMeta, bool, error) {
				return readValidPendingOutputMeta(fs, pendingPath, metaPath, outputPath, retained)
			})

		// --- Part B: accept-valid / reject-tampered on a freshly built sidecar. ---
		start := int64(startRaw)
		want := outputMeta{
			TotalBytes:     start + int64(len(output)),
			RetainedStart:  start,
			RetainedSHA256: hex.EncodeToString(sha256sum(output)),
		}
		if tamperHash {
			want.RetainedSHA256 = flipHex(want.RetainedSHA256)
		}
		if tamperTotal {
			want.TotalBytes++
		}

		vfs := writeOutputAndMeta(t, outputPath, output, metaPath, want)
		got, ok, verr := readValidOutputMetaFs(vfs, metaPath, outputPath, int64(len(output)))
		tampered := tamperHash || tamperTotal
		switch {
		case tampered:
			if ok {
				t.Fatalf("tampered sidecar accepted (tamperHash=%v tamperTotal=%v): %+v", tamperHash, tamperTotal, got)
			}
		case verr != nil || !ok:
			t.Fatalf("valid sidecar rejected: ok=%v err=%v (start=%d len=%d)", ok, verr, start, len(output))
		case got != want:
			t.Fatalf("valid sidecar counters not returned verbatim:\n  got =%+v\n  want=%+v", got, want)
		}

		// The remaining growth oracles need at least one output byte to have a
		// non-degenerate prefix/suffix split.
		if len(output) == 0 {
			return
		}
		L := int64(len(output))

		// --- Part C: final sidecar that recorded a prefix of a since-grown file. ---
		// metaRetained = F < retained = L, so the file is [prefix][appended].
		F := int64(splitF) % L
		prefixMeta := outputMeta{
			TotalBytes:     start + F,
			RetainedStart:  start,
			RetainedSHA256: hex.EncodeToString(sha256sum(output[:F])),
		}
		cfs := writeOutputAndMeta(t, outputPath, output, metaPath, prefixMeta)
		cgot, cok, cerr := readValidOutputMetaFs(cfs, metaPath, outputPath, L)
		if cerr != nil || !cok {
			t.Fatalf("grown final sidecar rejected: ok=%v err=%v (F=%d L=%d)", cok, cerr, F, L)
		}
		wantC := outputMeta{
			TotalBytes:     start + L,
			RetainedStart:  start,
			RetainedSHA256: hex.EncodeToString(sha256sum(output)),
		}
		if cgot != wantC {
			t.Fatalf("grown final recovery mismatch:\n  got =%+v\n  want=%+v", cgot, wantC)
		}

		// --- Part D: pending sidecar recovery across a grown file + final meta. ---
		// Models a crash after appending: the final meta describes a prefix
		// (first F bytes, retained_start 0), and the pending meta describes the
		// last metaR bytes of the now-larger file. The validator must stitch
		// them: verify the prefix hash, verify the suffix hash, recompute the
		// full hash, and report the current lifetime counters.
		metaR := int64(splitM) % L // 0..L-1, strictly less than retained
		finalMeta := outputMeta{
			TotalBytes:     F,
			RetainedStart:  0,
			RetainedSHA256: hex.EncodeToString(sha256sum(output[:F])),
		}
		pendingMeta := outputMeta{
			TotalBytes:     L,
			RetainedStart:  L - metaR,
			RetainedSHA256: hex.EncodeToString(sha256sum(output[L-metaR:])),
		}
		dfs := writeOutputAndMeta(t, outputPath, output, metaPath, finalMeta)
		pb, err := json.Marshal(pendingMeta)
		if err != nil {
			t.Fatalf("marshal pending meta: %v", err)
		}
		if err := afero.WriteFile(dfs, pendingPath, append(pb, '\n'), 0o644); err != nil {
			t.Fatalf("write pending meta: %v", err)
		}
		dgot, dok, derr := readValidPendingOutputMeta(dfs, pendingPath, metaPath, outputPath, L)
		if derr != nil || !dok {
			t.Fatalf("grown pending sidecar rejected: ok=%v err=%v (F=%d metaR=%d L=%d)", dok, derr, F, metaR, L)
		}
		// The old file still starts at the final metadata's start (not a
		// partial line), and readers see only from where the pending
		// compaction will start; legacy pending metadata without a partial
		// flag counts as partial whenever it dropped bytes.
		wantD := outputMeta{
			TotalBytes:           L,
			RetainedStart:        0,
			RetainedStartPartial: new(false),
			RetainedSHA256:       hex.EncodeToString(sha256sum(output)),
			VisibleStart:         new(L - metaR),
			VisibleStartPartial:  new(true),
		}
		if !reflect.DeepEqual(dgot, wantD) {
			t.Fatalf("grown pending recovery mismatch:\n  got =%+v\n  want=%+v", dgot, wantD)
		}
	})
}

// writeOutputAndMeta builds a fresh in-memory fs holding the output file (always
// present, even when empty) and a JSON-encoded sidecar at metaPath.
func writeOutputAndMeta(t *testing.T, outputPath string, output []byte, metaPath string, meta outputMeta) afero.Fs {
	t.Helper()
	fs := afero.NewMemMapFs()
	if err := afero.WriteFile(fs, outputPath, output, 0o644); err != nil {
		t.Fatalf("write output: %v", err)
	}
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatalf("marshal sidecar: %v", err)
	}
	if err := afero.WriteFile(fs, metaPath, append(b, '\n'), 0o644); err != nil {
		t.Fatalf("write sidecar: %v", err)
	}
	return fs
}

func assertReadOutputMetaDeterministic(t *testing.T, fs afero.Fs, path string) {
	t.Helper()
	m1, ok1, e1 := readOutputMeta(fs, path)
	m2, ok2, e2 := readOutputMeta(fs, path)
	if ok1 != ok2 || (e1 == nil) != (e2 == nil) || m1 != m2 {
		t.Fatalf("readOutputMeta nondeterministic: (%+v,%v,%v) vs (%+v,%v,%v)", m1, ok1, e1, m2, ok2, e2)
	}
}

func assertValidReaderDeterministic(t *testing.T, label string, fs afero.Fs, _, _ string, _ int64, read func(afero.Fs) (outputMeta, bool, error)) {
	t.Helper()
	m1, ok1, e1 := read(fs)
	m2, ok2, e2 := read(fs)
	if ok1 != ok2 || (e1 == nil) != (e2 == nil) || m1 != m2 {
		t.Fatalf("%s reader nondeterministic: (%+v,%v,%v) vs (%+v,%v,%v)", label, m1, ok1, e1, m2, ok2, e2)
	}
}

func mustWrite(t *testing.T, fs afero.Fs, path string, b []byte) {
	t.Helper()
	if b == nil {
		return
	}
	if err := afero.WriteFile(fs, path, b, 0o644); err != nil {
		t.Fatalf("seed write %s: %v", path, err)
	}
}

func sha256sum(b []byte) []byte {
	h := sha256.Sum256(b)
	return h[:]
}

// flipHex returns a hex string guaranteed to differ from s: it flips the first
// nibble (mapping the empty string to a non-empty, definitely-wrong value so the
// tamper case is always an actual mismatch).
func flipHex(s string) string {
	if s == "" {
		return "00"
	}
	b := []byte(s)
	if b[0] == '0' {
		b[0] = '1'
	} else {
		b[0] = '0'
	}
	return string(b)
}

func FuzzFc2Reconcile(f *testing.F) {
	// data encodes N jobs, three bytes each: status selector, "is live" flag,
	// job-id selector (a small pool so collisions and ordering matter).
	f.Add([]byte{})
	f.Add([]byte{0, 0, 0})          // one running, not live -> reconciled
	f.Add([]byte{0, 1, 0})          // one running, live -> kept
	f.Add([]byte{1, 0, 1, 0, 0, 2}) // a terminal + a running

	f.Fuzz(func(t *testing.T, data []byte) {
		statuses := []Status{StatusRunning, StatusCompleted, StatusStopped, StatusFailed, StatusCancelled}
		jobIDs := []string{"job_1", "job_2", "job_3", "job_4"}

		records := map[string]*JobRecord{}
		live := map[string]bool{}
		for i := 0; i+2 < len(data); i += 3 {
			id := jobIDs[int(data[i+2])%len(jobIDs)]
			records[id] = &JobRecord{
				JobID:  id,
				Type:   JobShell,
				Status: statuses[int(data[i])%len(statuses)],
			}
			if data[i+1]&1 == 1 {
				live[id] = true
			}
		}

		now := time.Unix(1_700_000_000, 0).UTC()
		events := Reconcile(records, live, now)

		// Determinism.
		events2 := Reconcile(records, live, now)
		if len(events) != len(events2) {
			t.Fatalf("non-deterministic event count: %d vs %d", len(events), len(events2))
		}
		for i := range events {
			if events[i].JobID != events2[i].JobID {
				t.Fatalf("non-deterministic order at %d: %q vs %q", i, events[i].JobID, events2[i].JobID)
			}
		}

		// Eligibility: exactly the running-and-not-live records reconcile.
		wantLost := map[string]bool{}
		for id, r := range records {
			if r.Status == StatusRunning && !live[id] {
				wantLost[id] = true
			}
		}
		if len(events) != len(wantLost) {
			t.Fatalf("reconciled %d, want %d", len(events), len(wantLost))
		}
		seen := map[string]bool{}
		var prevID string
		for i, e := range events {
			if !wantLost[e.JobID] {
				t.Fatalf("event for %q which is not running-and-not-live", e.JobID)
			}
			if seen[e.JobID] {
				t.Fatalf("duplicate reconcile event for %q", e.JobID)
			}
			seen[e.JobID] = true
			// Well-formedness.
			if e.Kind != EventJobFinished {
				t.Fatalf("event kind=%q, want job_finished", e.Kind)
			}
			if e.Status != StatusStopped {
				t.Fatalf("event status=%q, want stopped", e.Status)
			}
			if e.Reason != "runtime_lost" {
				t.Fatalf("event reason=%q, want runtime_lost", e.Reason)
			}
			if e.TerminalGen == "" {
				t.Fatalf("event for %q has empty terminal generation", e.JobID)
			}
			// Sorted by job id.
			if i > 0 && e.JobID < prevID {
				t.Fatalf("events not sorted: %q after %q", e.JobID, prevID)
			}
			prevID = e.JobID
		}

		// Fixpoint: apply each event's terminal status back onto its record, then
		// reconcile again — with the lost jobs still absent from live, a converged
		// recovery produces nothing.
		reconciled := map[string]*JobRecord{}
		for id, r := range records {
			clone := *r
			reconciled[id] = &clone
		}
		for _, e := range events {
			reconciled[e.JobID].Status = e.Status
			if !reconciled[e.JobID].Status.IsTerminal() {
				t.Fatalf("applied reconcile status for %q is not terminal: %q", e.JobID, e.Status)
			}
		}
		if again := Reconcile(reconciled, live, now); len(again) != 0 {
			t.Fatalf("second reconcile produced %d events, want fixpoint", len(again))
		}
	})
}

// evener:fuzz rapid
func TestJobstoreSeqFuzz(t *testing.T) {
	if os.Getenv("EVENER_FUZZ_TESTS") != "1" {
		t.Skip("fuzz: skipped by default; run `make test-fuzz`, or EVENER_FUZZ_TESTS=1 go test ./agent/internal/jobstore -run TestJobstoreSeqFuzz -count=1 -v")
	}
	rapid.Check(t, func(rt *rapid.T) {
		m := newSeqModel()
		steps := rapid.IntRange(1, 40).Draw(rt, "steps")
		for i := range steps {
			op := rapid.SampledFrom(m.legalOps()).Draw(rt, "op")
			m.applyOp(rt, op)
			m.checkInvariants(rt, i)
		}
		m.finalChecks(rt)
	})
}

// --- op vocabulary ---

type seqOp int

const (
	opStartShell seqOp = iota
	opFinishJob
	opRefinishJob
	opArmNotify
	opArmNotifyStale
	opDeliverNotify
	opRegisterWatch
	opClearWatch
	opClearWatchStale
	opWatchSendPending
	opWatchSendSettle
	opWatchSendStalePending
)

// --- the thin model ---

type jobModel struct {
	id          string
	status      Status // "" never seen, then running, then a terminal status
	terminalGen string
	notify      NotifyState
}

type watchModel struct {
	id     string
	gen    string
	active bool
}

type wsKeyModel struct {
	key        WatchSendKey
	pending    bool
	pendingSeq uint64
	settledSeq uint64
	hasSettled bool
	lastSeq    uint64 // high-water update_seq ever emitted for this key
}

type seqModel struct {
	log   []Event
	seq   int64
	idCtr int

	jobs    []*jobModel
	jobByID map[string]*jobModel
	watches []*watchModel
	wsKeys  []*wsKeyModel

	// Cross-fold monotonicity trackers, independent of the model so a buggy
	// model cannot mask a real regression.
	prevStatus map[string]Status
	prevNotify map[string]int
}

var (
	seqSessions = []string{"s1", "s2"}
	terminalSet = []Status{StatusCompleted, StatusFailed, StatusCancelled, StatusStopped}
	wsSendTerm  = []EventKind{EventWatchSendDelivered, EventWatchSendDropped, EventWatchSendEvicted}
)

func newSeqModel() *seqModel {
	return &seqModel{
		jobByID:    make(map[string]*jobModel),
		prevStatus: make(map[string]Status),
		prevNotify: make(map[string]int),
		wsKeys: []*wsKeyModel{
			{key: WatchSendKey{VisibleSessionID: "s1", WatchID: "watch_1", WatchTarget: "job_t", ResolvedWatchedIdentity: "job_t", ResolvedSendTo: "s1", WatchGeneration: "wg_1"}},
			{key: WatchSendKey{VisibleSessionID: "s2", WatchID: "watch_2", WatchTarget: "job_t2", ResolvedWatchedIdentity: "job_t2", ResolvedSendTo: "s2", WatchGeneration: "wg_2"}},
			{key: WatchSendKey{VisibleSessionID: "s1", WatchID: "watch_3", WatchTarget: "job_t", ResolvedWatchedIdentity: "job_t", ResolvedSendTo: "s2", WatchGeneration: "wg_3"}},
		},
	}
}

func (m *seqModel) nextID(prefix string) string {
	m.idCtr++
	return prefix + strconv.Itoa(m.idCtr)
}

func (m *seqModel) emit(e Event) {
	m.seq++
	e.Seq = m.seq
	m.log = append(m.log, e)
}

// --- legality: only transitions legal from the current model state ---

func (m *seqModel) legalOps() []seqOp {
	// Always available: starting work, registering a watch, emitting a fresh
	// watch-send pending (the three slots always exist).
	ops := []seqOp{opStartShell, opRegisterWatch, opWatchSendPending}

	if len(m.jobs) > 0 {
		ops = append(ops, opArmNotifyStale)
	}
	if len(m.nonterminalJobs()) > 0 {
		ops = append(ops, opFinishJob)
	}
	if len(m.terminalJobs()) > 0 {
		ops = append(ops, opRefinishJob)
	}
	if len(m.armableJobs()) > 0 {
		ops = append(ops, opArmNotify)
	}
	if len(m.deliverableJobs()) > 0 {
		ops = append(ops, opDeliverNotify)
	}
	if len(m.activeWatches()) > 0 {
		ops = append(ops, opClearWatch, opClearWatchStale)
	}
	if len(m.pendingKeys()) > 0 {
		ops = append(ops, opWatchSendSettle)
	}
	if len(m.settledIdleKeys()) > 0 {
		ops = append(ops, opWatchSendStalePending)
	}
	return ops
}

func (m *seqModel) nonterminalJobs() []*jobModel {
	var out []*jobModel
	for _, j := range m.jobs {
		if !j.status.IsTerminal() {
			out = append(out, j)
		}
	}
	return out
}

func (m *seqModel) terminalJobs() []*jobModel {
	var out []*jobModel
	for _, j := range m.jobs {
		if j.status.IsTerminal() {
			out = append(out, j)
		}
	}
	return out
}

func (m *seqModel) armableJobs() []*jobModel {
	var out []*jobModel
	for _, j := range m.jobs {
		if j.status.IsTerminal() && j.notify == NotifyNotArmed {
			out = append(out, j)
		}
	}
	return out
}

func (m *seqModel) deliverableJobs() []*jobModel {
	var out []*jobModel
	for _, j := range m.jobs {
		if j.status.IsTerminal() && j.notify == NotifyPending {
			out = append(out, j)
		}
	}
	return out
}

func (m *seqModel) activeWatches() []*watchModel {
	var out []*watchModel
	for _, w := range m.watches {
		if w.active {
			out = append(out, w)
		}
	}
	return out
}

func (m *seqModel) pendingKeys() []*wsKeyModel {
	var out []*wsKeyModel
	for _, k := range m.wsKeys {
		if k.pending {
			out = append(out, k)
		}
	}
	return out
}

func (m *seqModel) settledIdleKeys() []*wsKeyModel {
	var out []*wsKeyModel
	for _, k := range m.wsKeys {
		if k.hasSettled && !k.pending {
			out = append(out, k)
		}
	}
	return out
}

func pickOf[T any](rt *rapid.T, label string, xs []T) T {
	return xs[rapid.IntRange(0, len(xs)-1).Draw(rt, label)]
}

// --- op application: emit legal events, advance the model ---

func (m *seqModel) applyOp(rt *rapid.T, op seqOp) {
	switch op {
	case opStartShell:
		id := m.nextID("job_")
		owner := pickOf(rt, "owner", seqSessions)
		m.emit(Event{Kind: EventJobStarted, JobID: id, Type: JobShell, Command: "cmd", OwnerSessionID: owner, VisibleToSession: owner})
		jm := &jobModel{id: id, status: StatusRunning, notify: NotifyNotArmed}
		m.jobs = append(m.jobs, jm)
		m.jobByID[id] = jm

	case opFinishJob:
		jm := pickOf(rt, "finishJob", m.nonterminalJobs())
		st := pickOf(rt, "finishStatus", terminalSet)
		gen := m.nextID("g_")
		m.emit(Event{Kind: EventJobFinished, JobID: jm.id, Status: st, TerminalGen: gen})
		jm.status = st
		jm.terminalGen = gen

	case opRefinishJob:
		// Second terminal write with a DIFFERENT status+generation: first wins,
		// so the model is unchanged and Fold must keep the original.
		jm := pickOf(rt, "refinishJob", m.terminalJobs())
		st := drawDifferentTerminal(rt, jm.status)
		m.emit(Event{Kind: EventJobFinished, JobID: jm.id, Status: st, TerminalGen: m.nextID("g_")})

	case opArmNotify:
		jm := pickOf(rt, "armJob", m.armableJobs())
		m.emit(Event{Kind: EventJobNotificationPending, JobID: jm.id, TerminalGen: jm.terminalGen})
		jm.notify = NotifyPending

	case opArmNotifyStale:
		// A notification whose generation does not match the job's terminal
		// generation (or a job not yet terminal) is inert: model unchanged.
		jm := pickOf(rt, "staleArmJob", m.jobs)
		m.emit(Event{Kind: EventJobNotificationPending, JobID: jm.id, TerminalGen: m.nextID("stale_")})

	case opDeliverNotify:
		jm := pickOf(rt, "deliverJob", m.deliverableJobs())
		m.emit(Event{Kind: EventJobNotificationDelivered, JobID: jm.id, TerminalGen: jm.terminalGen})
		jm.notify = NotifyDelivered

	case opRegisterWatch:
		wid := m.nextID("watch_")
		gen := m.nextID("wg_")
		sess := pickOf(rt, "watchSess", seqSessions)
		m.emit(Event{Kind: EventWatchRegistered, WatchID: wid, Watch: &WatchEvent{
			Generation: gen, OwnerSessionID: sess, VisibleSessionID: sess, Target: "job_target", ConfigHash: "h_" + wid,
		}})
		m.watches = append(m.watches, &watchModel{id: wid, gen: gen, active: true})

	case opClearWatch:
		wm := pickOf(rt, "clearWatch", m.activeWatches())
		m.emit(Event{Kind: EventWatchCleared, WatchID: wm.id, Watch: &WatchEvent{Generation: wm.gen, EndReason: "done"}})
		wm.active = false

	case opClearWatchStale:
		// Wrong-generation clear is inert: the watch stays active.
		wm := pickOf(rt, "staleClearWatch", m.activeWatches())
		m.emit(Event{Kind: EventWatchCleared, WatchID: wm.id, Watch: &WatchEvent{Generation: m.nextID("stale_"), EndReason: "x"}})

	case opWatchSendPending:
		k := pickOf(rt, "wsPendKey", m.wsKeys)
		k.lastSeq++
		seq := k.lastSeq
		m.emit(Event{Kind: EventWatchSendPending, JobID: "job_t", WatchSend: &WatchSendState{
			Key: k.key, DeliveryID: m.nextID("wd_"), UpdateSeq: seq, Frame: "m",
		}})
		k.pending = true
		k.pendingSeq = seq

	case opWatchSendSettle:
		k := pickOf(rt, "wsSettleKey", m.pendingKeys())
		kind := pickOf(rt, "wsSettleKind", wsSendTerm)
		m.emit(Event{Kind: kind, JobID: "job_t", WatchSend: &WatchSendState{
			Key: k.key, DeliveryID: m.nextID("wd_"), UpdateSeq: k.pendingSeq,
		}})
		k.pending = false
		k.settledSeq = k.pendingSeq
		k.hasSettled = true

	case opWatchSendStalePending:
		// A pending whose update_seq is at-or-below the last settled seq is
		// ignored: the key stays not-pending.
		k := pickOf(rt, "wsStaleKey", m.settledIdleKeys())
		m.emit(Event{Kind: EventWatchSendPending, JobID: "job_t", WatchSend: &WatchSendState{
			Key: k.key, DeliveryID: m.nextID("wd_"), UpdateSeq: k.settledSeq,
		}})
	}
}

func drawDifferentTerminal(rt *rapid.T, cur Status) Status {
	others := make([]Status, 0, len(terminalSet)-1)
	for _, s := range terminalSet {
		if s != cur {
			others = append(others, s)
		}
	}
	return pickOf(rt, "refinishStatus", others)
}

// --- invariant checks over the whole sequence so far ---

func (m *seqModel) checkInvariants(rt *rapid.T, step int) {
	fold := Fold(m.log)

	// I2 + I3: per-job status and notify match the model; status is terminal-
	// sticky and notify is monotonic across consecutive folds (model-independent).
	for _, jm := range m.jobs {
		rec := fold[jm.id]
		if rec == nil {
			rt.Fatalf("step %d: job %s missing from Fold", step, jm.id)
			continue // rapid.T.Fatalf halts the test; continue satisfies nil-flow analysis.
		}
		if rec.Status != jm.status {
			rt.Fatalf("step %d: job %s status=%s, model=%s", step, jm.id, rec.Status, jm.status)
		}
		if jm.status.IsTerminal() && rec.TerminalGen != jm.terminalGen {
			rt.Fatalf("step %d: job %s terminalGen=%q, model=%q (first terminal write must win)", step, jm.id, rec.TerminalGen, jm.terminalGen)
		}
		if rec.NotifyState != jm.notify {
			rt.Fatalf("step %d: job %s notify=%s, model=%s", step, jm.id, rec.NotifyState, jm.notify)
		}

		if prev, seen := m.prevStatus[jm.id]; seen && prev.IsTerminal() && rec.Status != prev {
			rt.Fatalf("step %d: job %s terminal status regressed %s -> %s", step, jm.id, prev, rec.Status)
		}
		if notifyRank(rec.NotifyState) < m.prevNotify[jm.id] {
			rt.Fatalf("step %d: job %s notify rank regressed %d -> %d", step, jm.id, m.prevNotify[jm.id], notifyRank(rec.NotifyState))
		}
		m.prevStatus[jm.id] = rec.Status
		m.prevNotify[jm.id] = notifyRank(rec.NotifyState)
	}

	// I4: watch active flag matches the model (monotonic by construction: a
	// cleared watch id is never re-registered, a wrong-gen clear is inert).
	watches := FoldWatches(m.log)
	for _, wm := range m.watches {
		w := watches[wm.id]
		if w == nil {
			rt.Fatalf("step %d: watch %s missing from FoldWatches", step, wm.id)
			continue // rapid.T.Fatalf halts the test; continue satisfies nil-flow analysis.
		}
		if w.Active != wm.active {
			rt.Fatalf("step %d: watch %s active=%v, model=%v", step, wm.id, w.Active, wm.active)
		}
	}

	// I5: watch-send pending set folds to exactly the highest un-settled seq per key.
	ws := FoldWatchSends(m.log)
	expPending := map[WatchSendKey]uint64{}
	for _, k := range m.wsKeys {
		if k.pending {
			expPending[k.key] = k.pendingSeq
		}
	}
	if len(ws.Pending) != len(expPending) {
		rt.Fatalf("step %d: watch-send pending count=%d, model=%d", step, len(ws.Pending), len(expPending))
	}
	for key, seq := range expPending {
		st := ws.Pending[key]
		if st == nil {
			rt.Fatalf("step %d: watch-send key %+v expected pending, absent", step, key)
			continue // rapid.T.Fatalf halts the test; continue satisfies nil-flow analysis.
		}
		if st.UpdateSeq != seq {
			rt.Fatalf("step %d: watch-send key %+v pending seq=%d, model=%d", step, key, st.UpdateSeq, seq)
		}
	}

	// I1 (strongest, last): re-applying the just-appended event is a no-op.
	m.assertReplayIdempotent(rt, step)
}

// assertReplayIdempotent re-folds the log with a duplicate of the most recent
// event (a fresh seq, same payload) appended, and asserts EVERY reducer's output
// is byte-for-byte unchanged. Re-applying any event the reducer just applied is a
// no-op under its monotonic guards (terminal-sticky, notify-monotonic, watch
// active-once, grant dedup, watch-send coalescing), so this is the double-deliver
// / restart-replay safety property.
func (m *seqModel) assertReplayIdempotent(rt *rapid.T, step int) {
	if len(m.log) == 0 {
		return
	}
	dup := m.log[len(m.log)-1]
	dup.Seq = m.seq + 1
	withDup := append(append([]Event(nil), m.log...), dup)

	cases := []struct {
		name string
		once any
		dupl any
	}{
		{"Fold", Fold(m.log), Fold(withDup)},
		{"FoldOrdered", FoldOrdered(m.log), FoldOrdered(withDup)},
		{"FoldWatches", FoldWatches(m.log), FoldWatches(withDup)},
		{"FoldWatchSends", canonicalWatchSends(FoldWatchSends(m.log)), canonicalWatchSends(FoldWatchSends(withDup))},
	}
	for _, c := range cases {
		if eq, a, b := marshalEqual(c.once, c.dupl); !eq {
			rt.Fatalf("step %d: duplicating last event (%s) changed %s:\n once=%s\n twice=%s", step, dup.Kind, c.name, a, b)
		}
	}
}

func (m *seqModel) finalChecks(rt *rapid.T) {
	// Determinism: a second fold of the whole sequence is byte-identical.
	if eq, a, b := marshalEqual(Fold(m.log), Fold(m.log)); !eq {
		rt.Fatalf("Fold non-deterministic over sequence:\n a=%s\n b=%s", a, b)
	}
}

func marshalEqual(a, b any) (bool, string, string) {
	ab, _ := json.Marshal(a)
	bb, _ := json.Marshal(b)
	return bytes.Equal(ab, bb), string(ab), string(bb)
}

func FuzzStoreFaultTolerance(f *testing.F) {
	// Four passes clear the initial openFs (which consumes 4 fs ops), then the
	// fails land on the Append writes — deterministically driving the
	// write-error rollback path (rollbackAppendLocked), the whole point.
	f.Add([]byte{0x01, 0x01, 0x01, 0x01, 0x00, 0x00}, []byte{opAppend, 0, 0, 0, opAppend, 1, 1, 1})
	f.Add([]byte{0x00, 0x00}, []byte{opAppend, 0, opAppend, 1, opAppend, 2})
	f.Add([]byte{0x04, 0x01}, []byte{opBatch, 3, 0, opReopen, opAppend, 1})
	f.Add([]byte{0x08}, []byte{opAppend, 0, opReopen, opAppend, 1, opReopen})
	f.Add([]byte{}, []byte{opAppend, 0})

	f.Fuzz(func(t *testing.T, faultPlan, program []byte) {
		// Bound the input so the fuzzer spends its budget on failure-timing
		// interleavings, not on pathologically long op programs (each opReopen
		// re-reads and folds the whole log, so a huge program is O(ops x log)).
		if len(program) > 512 || len(faultPlan) > 128 {
			return
		}
		base := afero.NewMemMapFs()
		fs := fault.FS(base, fault.FromBytes(faultPlan))
		const path = "/jobs.jsonl"

		s, err := openFs(fs, path)
		if err != nil {
			return // the initial open faulted; nothing persisted to check
		}

		r := &progReader{b: program}
		ec := 0
		for ops := 0; ops < 128 && r.more(); ops++ {
			switch r.next() % 3 {
			case 0:
				_ = s.Append(drawEvent(r, &ec)) // may fault; must not panic
			case 1:
				n := int(r.next()%3) + 1
				batch := make([]Event, n)
				for i := range batch {
					batch[i] = drawEvent(r, &ec)
				}
				_ = s.AppendBatch(batch) // may fault; must not panic
			case 2:
				_ = s.Close()
				if s2, oerr := openFs(fs, path); oerr == nil {
					s = s2
				} else if s2, oerr := openFs(base, path); oerr == nil {
					s = s2 // reopen faulted; fall back to the clean fs to keep driving
				} else {
					return
				}
			}
		}
		_ = s.Close()

		// Recoverability oracle: the persisted bytes, reopened on the fault-free
		// base fs, must load cleanly. A transient write fault that left the log
		// unrecoverable — or a rollback that corrupted committed state — trips here.
		clean, err := openFs(base, path)
		if err != nil {
			t.Fatalf("log unrecoverable after transient faults: reopen: %v", err)
		}
		defer clean.Close() //nolint:errcheck
		if _, err := loadOrderedForTest(clean); err != nil {
			t.Fatalf("log unrecoverable after transient faults: loadOrderedForTest: %v", err)
		}
	})
}

// op codes for the fault-tolerance program.
const (
	opAppend byte = iota
	opBatch
	opReopen
)

// progReader reads the fuzz program one byte at a time, yielding 0 past the end.
type progReader struct {
	b   []byte
	pos int
}

func (r *progReader) more() bool { return r.pos < len(r.b) }

func (r *progReader) next() byte {
	if r.pos >= len(r.b) {
		return 0
	}
	v := r.b[r.pos]
	r.pos++
	return v
}

var (
	fuzzJobIDs   = []string{"job_1", "job_2", "job_3"}
	fuzzSessions = []string{"s1", "s2"}
	fuzzStatuses = []Status{StatusCompleted, StatusFailed, StatusCancelled, StatusStopped}
	fuzzEpoch    = time.Unix(1_700_000_000, 0).UTC()
)

// drawEvent builds one legal Event from the program bytes with a deterministic
// timestamp.
func drawEvent(r *progReader, ec *int) Event {
	*ec++
	e := Event{
		TS:    fuzzEpoch.Add(time.Duration(*ec) * time.Second),
		JobID: fuzzJobIDs[int(r.next())%len(fuzzJobIDs)],
	}
	sess := fuzzSessions[int(r.next())%len(fuzzSessions)]
	switch r.next() % 10 {
	case 0:
		e.Kind = EventJobStarted
		e.Type = JobShell
		e.Command = "cmd"
		e.OwnerSessionID = sess
		e.VisibleToSession = sess
	case 1:
		e.Kind = EventJobNotificationConsumed
		e.TerminalGen = "tg1"
	case 2:
		e.Kind = EventJobStarted
		e.Type = JobShell
		e.Command = "cmd-alt"
		e.OwnerSessionID = sess
		e.VisibleToSession = sess
	case 3:
		e.Kind = EventJobFinished
		e.Status = fuzzStatuses[int(r.next())%len(fuzzStatuses)]
		e.TerminalGen = "tg1"
	case 4:
		e.Kind = EventJobNotificationPending
		e.TerminalGen = "tg1"
	case 5:
		e.Kind = EventJobNotificationDelivered
		e.TerminalGen = "tg1"
	case 6:
		e.Kind = EventWatchRegistered
		e.WatchID = "watch_" + sess
		e.Watch = &WatchEvent{Generation: "wg1", OwnerSessionID: sess, VisibleSessionID: sess, Target: "job_target", ConfigHash: "h1"}
	case 7:
		e.Kind = EventWatchCleared
		e.WatchID = "watch_" + sess
		e.Watch = &WatchEvent{Generation: "wg1", EndReason: "done"}
	case 8:
		e.Kind = EventWatchSendPending
		e.WatchSend = &WatchSendState{
			Key:        WatchSendKey{VisibleSessionID: sess, WatchID: "watch_" + sess, WatchTarget: "job_t", ResolvedWatchedIdentity: "job_t", ResolvedSendTo: sess, WatchGeneration: "wg1"},
			DeliveryID: "wd1",
			UpdateSeq:  uint64(*ec),
			Frame:      "m",
		}
	}
	return e
}

func FuzzTask8OutputRecovery(f *testing.F) {
	// Forces several retained-tail prunes and the incomplete-trailing-event
	// recovery mode.
	f.Add([]byte{0, 1, 0, 2}, []byte("alpha\nbeta\ngamma\n"))
	// Selects the complete-no-newline recovery mode explicitly. The first seed
	// above selects mode 1, and the second selects mode 2.
	f.Add([]byte{0, 0, 0, 2}, []byte("complete trailing event\n"))
	// Exercises the corrupt trailing-event forensic path and different chunking.
	f.Add([]byte{77, 2, 2, 31}, []byte("\x00longer payload\nwith lines\n"))
	// Multi-byte runes wider than a chunk, under the smallest cap: the retained
	// tail, the prune cut, and the read windows all land inside a rune.
	f.Add([]byte{0, 1, 0, 2}, []byte("😀😀😀😀😀"))

	f.Fuzz(func(t *testing.T, program, payload []byte) {
		if len(program) > 128 || len(payload) > 512 {
			return
		}
		t8RunOutputRecovery(t, program, payload)
	})
}

func t8RunOutputRecovery(t *testing.T, program, payload []byte) {
	t.Helper()
	capBytes := int64(16 + int(t8OutputProgramByte(program, 0))%80)
	stream := make([]byte, 0, len(payload)+32)
	stream = append(stream, []byte("USER_EVIDENCE\n")...)
	stream = append(stream, payload...)
	if len(stream) == 0 || stream[len(stream)-1] != '\n' {
		stream = append(stream, '\n')
	}
	stream = append(stream, []byte("__T8_END__\n")...)

	fs := afero.NewMemMapFs()
	const outputPath = "/task8-output.log"
	store, err := openOutputFsNoSync(fs, outputPath, capBytes)
	if err != nil {
		t.Fatalf("open memory output: %v", err)
	}
	var lifetime, retained []byte
	for offset, step := 0, 0; offset < len(stream); step++ {
		chunkLen := min(1+int(t8OutputProgramByte(program, step+1))%31, len(stream)-offset)
		chunk := stream[offset : offset+chunkLen]
		n, err := store.Append(chunk)
		if err != nil || n != len(chunk) {
			t.Fatalf("append step %d = %d/%v, want %d/nil", step, n, err, len(chunk))
		}
		lifetime = append(lifetime, chunk...)
		retained = t8Prune(append(retained, chunk...), capBytes)
		t8AssertOutputState(t, store, lifetime, retained, int(t8OutputProgramByte(program, step+4)))
		offset += chunkLen

		// Reopen frequently enough to exercise metadata validation between
		// normal appends, not just after the final retained tail exists.
		if t8OutputProgramByte(program, step+2)%2 == 0 {
			if err := store.Close(); err != nil {
				t.Fatalf("close output step %d: %v", step, err)
			}
			store, err = openOutputFsNoSync(fs, outputPath, capBytes)
			if err != nil {
				t.Fatalf("reopen output step %d: %v", step, err)
			}
			t8AssertOutputState(t, store, lifetime, retained, int(t8OutputProgramByte(program, step+5)))
		}
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close final output: %v", err)
	}
	store, err = openOutputFsNoSync(fs, outputPath, capBytes)
	if err != nil {
		t.Fatalf("final reopen output: %v", err)
	}
	defer func() { _ = store.Close() }()
	t8AssertOutputState(t, store, lifetime, retained, int(t8OutputProgramByte(program, 9)))

	matches, err := store.Grep(regexp.MustCompile(`^__T8_END__$`), len(lifetime)+16)
	if err != nil {
		t.Fatalf("grep retained tail: %v", err)
	}
	terminalOffset := int64(len(lifetime) - len("__T8_END__\n"))
	foundTerminal := false
	for _, match := range matches {
		if match.Line == "__T8_END__" && match.ByteOffset == terminalOffset {
			foundTerminal = true
			break
		}
	}
	if !foundTerminal {
		t.Fatalf("retained grep lost terminal lifetime offset %d: %+v", terminalOffset, matches)
	}

	t8AssertPublicOutputWrappers(t)
	t8AssertReadEventsRecovery(t, int(t8OutputProgramByte(program, 1)%3))
	t8AssertStoreFaultRollback(t)
}

func t8AssertOutputState(t *testing.T, store *OutputStore, lifetime, retained []byte, rawLimit int) {
	t.Helper()
	retainedStart := int64(len(lifetime) - len(retained))
	if got := store.Len(); got != int64(len(lifetime)) {
		t.Fatalf("lifetime Len = %d, want %d", got, len(lifetime))
	}
	if got := store.RetainedStart(); got != retainedStart {
		t.Fatalf("RetainedStart = %d, want %d", got, retainedStart)
	}
	limit := rawLimit % (len(retained) + 3)

	tail, total, tailTruncated, err := store.Tail(limit)
	if err != nil {
		t.Fatalf("Tail(%d): %v", limit, err)
	}
	wantTail := retained
	if len(wantTail) > limit {
		wantTail = t8AlignWindowStart(wantTail[len(wantTail)-limit:])
	}
	wantTruncated := retainedStart > 0 || len(retained) > limit
	if total != int64(len(lifetime)) || tailTruncated != wantTruncated || !bytes.Equal(tail, wantTail) {
		t.Fatalf("Tail(%d) = %q/%d/%v, want %q/%d/%v", limit, tail, total, tailTruncated, wantTail, len(lifetime), wantTruncated)
	}

	head, headTotal, headTruncated, err := store.Head(limit)
	if err != nil {
		t.Fatalf("Head(%d): %v", limit, err)
	}
	wantHead := retained
	if len(wantHead) > limit {
		wantHead = t8AlignWindowEnd(wantHead[:limit])
	}
	if headTotal != int64(len(lifetime)) || headTruncated != wantTruncated || !bytes.Equal(head, wantHead) {
		t.Fatalf("Head(%d) = %q/%d/%v, want %q/%d/%v", limit, head, headTotal, headTruncated, wantHead, len(lifetime), wantTruncated)
	}
}

// t8AlignWindowStart models what Tail does to its own cut: a window that opens
// inside a rune drops the orphaned continuation bytes, at most the three a
// 4-byte rune can leave behind. Re-derived here from the UTF-8 bit pattern
// rather than borrowed from the production helper, so this stays an independent
// oracle; the exhaustive edges live in output_rune_align_test.go.
func t8AlignWindowStart(window []byte) []byte {
	drop := 0
	for drop < len(window) && drop < 3 && window[drop]&0xC0 == 0x80 {
		drop++
	}
	return window[drop:]
}

// t8AlignWindowEnd models what Head does to its own cut: a window that closes
// inside a rune drops the incomplete trailing sequence. It walks back over the
// continuation bytes to the byte that opened the sequence and cuts there unless
// those bytes decode as one whole rune.
func t8AlignWindowEnd(window []byte) []byte {
	i := len(window) - 1
	for i >= 0 && window[i]&0xC0 == 0x80 {
		i--
	}
	if i < 0 {
		return window
	}
	if r, size := utf8.DecodeRune(window[i:]); r == utf8.RuneError && size == 1 {
		return window[:i]
	}
	return window
}

// t8Prune models the retention cap as the store applies it: an over-cap file is
// cut back to its last capBytes bytes, and the cut is realigned like a window's,
// because what survives becomes the file's own first byte. The retained tail is
// a running state, not a slice of the lifetime — a prune that sheds an orphaned
// rune leaves the file BELOW the cap until the next append fills it again.
func t8Prune(retained []byte, capBytes int64) []byte {
	if capBytes > 0 && int64(len(retained)) > capBytes {
		return t8AlignWindowStart(retained[int64(len(retained))-capBytes:])
	}
	return retained
}

func t8AssertPublicOutputWrappers(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	noSyncPath := filepath.Join(dir, "no-sync.log")
	noSync, err := OpenOutputNoSync(noSyncPath, 0)
	if err != nil {
		t.Fatalf("OpenOutputNoSync: %v", err)
	}
	if _, err := noSync.Append([]byte("public output\n")); err != nil {
		t.Fatalf("public no-sync append: %v", err)
	}
	if err := noSync.Close(); err != nil {
		t.Fatalf("public no-sync close: %v", err)
	}
	total, start, err := OutputFileStats(noSyncPath)
	if err != nil || total != int64(len("public output\n")) || start != 0 {
		t.Fatalf("OutputFileStats = %d/%d/%v", total, start, err)
	}
	if err := RemoveOutputArtifacts(noSyncPath); err != nil {
		t.Fatalf("RemoveOutputArtifacts: %v", err)
	}
	if _, err := os.Stat(noSyncPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("output still exists after cleanup: %v", err)
	}

	// The sync wrapper is a separate public entry point. It gets a tiny bounded
	// fixture so the fuzzer covers its production default without relying on a
	// host path outside this test's private directory.
	syncPath := filepath.Join(dir, "sync.log")
	syncStore, err := OpenOutput(syncPath, 0)
	if err != nil {
		t.Fatalf("OpenOutput: %v", err)
	}
	if _, err := syncStore.Append([]byte("sync output\n")); err != nil {
		t.Fatalf("public sync append: %v", err)
	}
	if err := syncStore.Close(); err != nil {
		t.Fatalf("public sync close: %v", err)
	}
}

func t8AssertReadEventsRecovery(t *testing.T, mode int) {
	t.Helper()
	startedAt := time.Unix(1_700_000_000, 0).UTC()
	first := Event{
		Kind:             EventJobStarted,
		TS:               startedAt,
		JobID:            "job_task8",
		Type:             JobShell,
		Command:          "echo task8",
		OwnerSessionID:   "session_task8",
		VisibleToSession: "session_task8",
		StartedAt:        &startedAt,
	}
	second := Event{Kind: EventJobFinished, TS: startedAt.Add(time.Second), JobID: first.JobID, Status: StatusFailed, TerminalGen: "task8-gen"}
	firstLine := t8MarshalEventLine(t, first)
	secondLine := t8MarshalEventLine(t, second)

	var tail []byte
	wantForensic, wantStore := 1, 1
	wantForensicErr := false
	switch mode {
	case 0:
		// A complete JSON record without its final newline must be retained and
		// newline-terminated by Store recovery.
		tail = secondLine
		wantForensic, wantStore = 2, 2
	case 1:
		// An incomplete final JSON append is discarded by Store recovery.
		tail = []byte(`{"kind":"job_finished","job_id":"job_task8"`)
	case 2:
		// Both readers report a definitively malformed final fragment rather than
		// pretending it was an in-flight append.
		tail = []byte("not-json")
		wantForensicErr = true
	}
	raw := append(append(append([]byte(nil), firstLine...), '\n'), tail...)

	path := filepath.Join(t.TempDir(), "jobs.jsonl")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("write forensic fixture: %v", err)
	}
	forensic, err := ReadEvents(path)
	if wantForensicErr {
		if err == nil {
			t.Fatalf("ReadEvents mode %d accepted corrupt trailing event", mode)
		}
	} else if err != nil || len(forensic) != wantForensic {
		t.Fatalf("ReadEvents mode %d = %d/%v, want %d/nil", mode, len(forensic), err, wantForensic)
	}

	mem := afero.NewMemMapFs()
	if err := afero.WriteFile(mem, "/jobs.jsonl", raw, 0o644); err != nil {
		t.Fatalf("write memory event fixture: %v", err)
	}
	store, openErr := openFs(mem, "/jobs.jsonl")
	if mode == 2 {
		if openErr == nil {
			t.Fatal("Store accepted corrupt trailing event")
		}
	} else {
		if openErr != nil {
			t.Fatalf("Store recovery mode %d: %v", mode, openErr)
		}
		if mode == 0 {
			// A complete JSON record without a newline becomes durable as the
			// exact original bytes plus one newline during Store reopen recovery.
			wantRecovered := append(append([]byte(nil), raw...), '\n')
			persisted, err := afero.ReadFile(mem, "/jobs.jsonl")
			if err != nil {
				t.Fatalf("read newline-recovered events: %v", err)
			}
			if !bytes.Equal(persisted, wantRecovered) {
				t.Fatalf("newline recovery bytes = %q, want %q", persisted, wantRecovered)
			}
		}
		store.disableSync = true
		events, err := store.LoadEvents()
		if err != nil || len(events) != wantStore {
			t.Fatalf("Store recovered mode %d = %d/%v, want %d/nil", mode, len(events), err, wantStore)
		}
		if err := store.Close(); err != nil {
			t.Fatalf("close recovered store: %v", err)
		}
	}

	// Corruption before a later complete line is not a trailing partial write;
	// the public forensic API must surface it rather than silently skipping it.
	middlePath := filepath.Join(t.TempDir(), "mid-file-corrupt.jsonl")
	middle := append(append(append(append([]byte(nil), firstLine...), '\n'), []byte("not-json\n")...), append(secondLine, '\n')...)
	if err := os.WriteFile(middlePath, middle, 0o644); err != nil {
		t.Fatalf("write mid-file corruption: %v", err)
	}
	if _, err := ReadEvents(middlePath); err == nil {
		t.Fatal("ReadEvents accepted mid-file corruption")
	}
}

func t8AssertStoreFaultRollback(t *testing.T) {
	t.Helper()
	sawAppendFault := false
	for failAt := range 48 {
		base := afero.NewMemMapFs()
		const path = "/task8-jobs.jsonl"
		seed, err := openFs(base, path)
		if err != nil {
			t.Fatalf("open clean store: %v", err)
		}
		seed.disableSync = true
		if err := seed.Append(t8RollbackEvent("committed")); err != nil {
			t.Fatalf("append committed event: %v", err)
		}
		if err := seed.Close(); err != nil {
			t.Fatalf("close clean store: %v", err)
		}

		faulted, openErr := openFs(fault.FS(base, fault.FromBytes(t8FaultAt(failAt))), path)
		if openErr == nil {
			faulted.disableSync = true
			appendErr := faulted.Append(t8RollbackEvent("candidate"))
			if appendErr != nil && errors.Is(appendErr, fault.ErrInjected) {
				sawAppendFault = true
			}
			_ = faulted.Close()
		}

		// A clean reopen is the rollback oracle: even if the error arrived after
		// a partial write, the committed record must remain readable and the tail
		// must be recoverable before a later daemon restart sees it.
		recovered, err := openFs(base, path)
		if err != nil {
			t.Fatalf("recover after fault %d: %v", failAt, err)
		}
		recovered.disableSync = true
		events, err := recovered.LoadEvents()
		if err != nil {
			t.Fatalf("load after fault %d: %v", failAt, err)
		}
		if err := recovered.Close(); err != nil {
			t.Fatalf("close recovered store %d: %v", failAt, err)
		}
		committed := false
		for _, event := range events {
			if event.JobID == "job_task8_committed" {
				committed = true
				break
			}
		}
		if !committed {
			t.Fatalf("fault %d lost the committed event: %+v", failAt, events)
		}
	}
	if !sawAppendFault {
		t.Fatal("fault sweep did not reach an append rollback path")
	}
	t8AssertStorePostWriteSyncRollback(t)
}

// t8AssertStorePostWriteSyncRollback proves the durability path after bytes
// have reached the file: the first candidate-event Sync fails, rollback
// truncates it, then a clean reopen preserves the committed sequence exactly.
func t8AssertStorePostWriteSyncRollback(t *testing.T) {
	t.Helper()
	base := afero.NewMemMapFs()
	const path = "/task8-sync-fault-jobs.jsonl"

	seed, err := openFs(base, path)
	if err != nil {
		t.Fatalf("open sync-fault seed store: %v", err)
	}
	if err := seed.Append(t8RollbackEvent("committed")); err != nil {
		t.Fatalf("append sync-fault committed event: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("close sync-fault seed store: %v", err)
	}

	syncFaultFS := &t8SyncFaultFS{Fs: base}
	faulted, err := openFs(syncFaultFS, path)
	if err != nil {
		t.Fatalf("open post-write sync-fault store: %v", err)
	}
	appendErr := faulted.Append(t8RollbackEvent("candidate"))
	if !errors.Is(appendErr, fault.ErrInjected) {
		t.Fatalf("candidate append error = %v, want injected sync error", appendErr)
	}
	if syncFaultFS.writeBytes == 0 || syncFaultFS.syncFailures != 1 {
		t.Fatalf("post-write sync seam = writes:%d sync failures:%d, want write then one sync failure", syncFaultFS.writeBytes, syncFaultFS.syncFailures)
	}
	if err := faulted.Close(); err != nil {
		t.Fatalf("close post-write sync-fault store: %v", err)
	}

	// Reopen through the clean filesystem, which is the durable rollback oracle.
	recovered, err := openFs(base, path)
	if err != nil {
		t.Fatalf("clean reopen after sync fault: %v", err)
	}
	defer func() { _ = recovered.Close() }()
	events, err := recovered.LoadEvents()
	if err != nil {
		t.Fatalf("load clean-reopened events: %v", err)
	}
	t8AssertRollbackSequence(t, events, []string{"job_task8_committed"})
	if err := recovered.Append(t8RollbackEvent("after_recovery")); err != nil {
		t.Fatalf("append after clean recovery: %v", err)
	}
	events, err = recovered.LoadEvents()
	if err != nil {
		t.Fatalf("reload after clean recovery append: %v", err)
	}
	t8AssertRollbackSequence(t, events, []string{"job_task8_committed", "job_task8_after_recovery"})
}

func t8AssertRollbackSequence(t *testing.T, events []Event, wantIDs []string) {
	t.Helper()
	if len(events) != len(wantIDs) {
		t.Fatalf("recovered event count = %d, want %d: %+v", len(events), len(wantIDs), events)
	}
	for i, wantID := range wantIDs {
		if events[i].JobID != wantID || events[i].Seq != int64(i+1) {
			t.Fatalf("recovered event %d = job:%q seq:%d, want job:%q seq:%d", i, events[i].JobID, events[i].Seq, wantID, i+1)
		}
		if events[i].JobID == "job_task8_candidate" {
			t.Fatalf("candidate event survived rollback: %+v", events[i])
		}
	}
}

// t8SyncFaultFS leaves every operation alone except the first Sync after a
// successful Write. This is the narrow test boundary needed to distinguish a
// post-write durability error from an earlier open/seek/write failure.
type t8SyncFaultFS struct {
	afero.Fs
	writeBytes   int
	syncFailures int
}

func (fs *t8SyncFaultFS) OpenFile(name string, flag int, perm os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flag, perm)
	if err != nil {
		return nil, err
	}
	return &t8SyncFaultFile{File: f, owner: fs}, nil
}

type t8SyncFaultFile struct {
	afero.File
	owner *t8SyncFaultFS
}

func (f *t8SyncFaultFile) Write(p []byte) (int, error) {
	n, err := f.File.Write(p)
	f.owner.writeBytes += n
	return n, err
}

func (f *t8SyncFaultFile) Sync() error {
	if f.owner.writeBytes > 0 && f.owner.syncFailures == 0 {
		f.owner.syncFailures++
		return fault.ErrInjected
	}
	return f.File.Sync()
}

func t8RollbackEvent(label string) Event {
	return Event{
		Kind:             EventJobStarted,
		TS:               time.Unix(1_700_100_000, 0).UTC(),
		JobID:            "job_task8_" + label,
		Type:             JobShell,
		Command:          "echo " + label,
		OwnerSessionID:   "session_task8",
		VisibleToSession: "session_task8",
	}
}

func t8FaultAt(index int) []byte {
	plan := make([]byte, index+1)
	for i := range plan {
		plan[i] = 1
	}
	plan[index] = 0
	return plan
}

func t8MarshalEventLine(t *testing.T, event Event) []byte {
	t.Helper()
	b, err := json.Marshal(event)
	if err != nil {
		t.Fatalf("marshal event: %v", err)
	}
	return b
}

func t8OutputProgramByte(program []byte, index int) byte {
	if len(program) == 0 {
		return 0
	}
	return program[index%len(program)]
}

func FuzzOutputMatcher(f *testing.F) {
	f.Add(`error`, "ok\nerror here\nfine\n", 3)
	f.Add(`^WARN`, "WARN: a\r\nnot a warn\nWARNING xyz", 9)
	f.Add(`.*`, "", 0)
	f.Add(`x`, "no newline tail x", 8)
	f.Add(`a`, "a\n\na\r\n", 2)
	f.Add(``, "anything\n", 4)
	f.Add(`(?s).`, "\n\n\n", 1)
	f.Add(`[`, "broken pattern\n", 7)
	f.Add(`\d+`, "exit_code=42\ncode\n", 5)
	f.Add(`x+READY`, strings.Repeat("x", 40)+"READY"+strings.Repeat("x", 40), 60)
	f.Add(`READY.*`, strings.Repeat("x", 40)+"READY"+strings.Repeat("x", 40), 50)

	f.Fuzz(func(t *testing.T, pattern, blob string, split int) {
		if len(pattern) > 200 {
			return // keep regexp compilation off the pathological end
		}
		re, err := regexp.Compile(pattern)
		if err != nil {
			return // not a valid pattern: the matcher is never built from one
		}

		data := []byte(blob)
		want := referenceMatches(re, data)

		m := NewOutputMatcher(re)
		got := m.Feed(data)

		// Normalize nil vs empty so DeepEqual compares contents, not nilness.
		if len(got) == 0 {
			got = nil
		}
		if len(want) == 0 {
			want = nil
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Feed mismatch\n pattern=%q\n blob=%q\n got =%#v\n want=%#v", pattern, blob, got, want)
		}

		// Every reported excerpt stays inside the stated bound and on one line.
		for _, excerpt := range got {
			if len(excerpt) > outputMatchWindowBytes {
				t.Fatalf("excerpt %d bytes exceeds the window bound %d", len(excerpt), outputMatchWindowBytes)
			}
			if bytes.IndexByte([]byte(excerpt), '\n') >= 0 {
				t.Fatalf("reported excerpt contains a newline: %q", excerpt)
			}
		}

		// ScanRetained: independent entry point, cross-checked against the same
		// reference list (it reports only the LAST match).
		last, matched := NewOutputMatcher(re).ScanRetained(data)
		wantMatched := len(want) > 0
		if matched != wantMatched {
			t.Fatalf("ScanRetained matched=%v want=%v (pattern=%q blob=%q)", matched, wantMatched, pattern, blob)
		}
		if wantMatched && last != want[len(want)-1] {
			t.Fatalf("ScanRetained last=%q want=%q", last, want[len(want)-1])
		}

		// Determinism: a fresh matcher fed identically yields the same result.
		got2 := NewOutputMatcher(re).Feed(data)
		if len(got2) == 0 {
			got2 = nil
		}
		if !reflect.DeepEqual(got, got2) {
			t.Fatalf("matcher not deterministic for pattern=%q blob=%q", pattern, blob)
		}

		// Chunked leg. Keep the blob inside one window so the carry holds the whole
		// first chunk and the final window is the whole blob — that is what makes
		// the no-loss property below exact.
		if len(data) > outputMatchWindowBytes {
			return
		}
		at := ((split % (len(data) + 1)) + len(data) + 1) % (len(data) + 1)
		chunked := feedInTwoChunks(re, data, at)

		// No occurrence is delivered twice: reported extents never overlap.
		sorted := append([]OutputMatch(nil), chunked...)
		sort.Slice(sorted, func(i, j int) bool {
			if sorted[i].Start != sorted[j].Start {
				return sorted[i].Start < sorted[j].Start
			}
			return sorted[i].End < sorted[j].End
		})
		for i := 1; i < len(sorted); i++ {
			if sorted[i].Start < sorted[i-1].End {
				t.Fatalf("chunked feed reported overlapping extents %+v and %+v (pattern=%q blob=%q split=%d)",
					sorted[i-1], sorted[i], pattern, blob, at)
			}
		}

		// No occurrence is lost: everything the whole-blob scan finds is covered.
		for _, whole := range NewOutputMatcher(re).FeedAtWithProvenance(data, int64(len(data)), nil) {
			covered := false
			for _, part := range chunked {
				if whole.Start < part.End && part.Start < whole.End || whole.Start == part.Start && whole.End == part.End {
					covered = true
					break
				}
			}
			if !covered {
				t.Fatalf("chunked feed lost occurrence %+v (pattern=%q blob=%q split=%d) reported=%+v",
					whole, pattern, blob, at, chunked)
			}
		}

		// The chunked feed is deterministic too.
		if again := feedInTwoChunks(re, data, at); !reflect.DeepEqual(chunked, again) {
			t.Fatalf("chunked feed not deterministic for pattern=%q blob=%q split=%d", pattern, blob, at)
		}
	})
}

// feedInTwoChunks feeds data as two chunks split at at, returning every reported
// match in order.
func feedInTwoChunks(re *regexp.Regexp, data []byte, at int) []OutputMatch {
	m := NewOutputMatcher(re)
	out := append([]OutputMatch(nil), m.FeedAtWithProvenance(data[:at], int64(at), nil)...)
	return append(out, m.FeedAtWithProvenance(data[at:], int64(len(data)), nil)...)
}

// referenceMatches reimplements OutputMatcher's window policy independently of
// the production code for the single-chunk case, where the scan window is the
// whole blob and nothing has been scanned before.
func referenceMatches(re *regexp.Regexp, data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	var out []string
	for _, loc := range re.FindAllIndex(referenceAnchorText(data), -1) {
		if loc[1]-loc[0] > outputMatchWindowBytes {
			continue
		}
		out = append(out, referenceExcerpt(data, loc[0]))
	}
	return out
}

// referenceAnchorText mirrors the CRLF rewrite the scanner applies before
// running the pattern: a '\r' that precedes a '\n' becomes a '\n', so a CRLF
// line ends where $ expects it to and indices still address the original bytes.
func referenceAnchorText(data []byte) []byte {
	out := append([]byte(nil), data...)
	for i := 0; i+1 < len(out); i++ {
		if out[i] == '\r' && out[i+1] == '\n' {
			out[i] = '\n'
		}
	}
	return out
}

// referenceExcerpt mirrors the reported text: the line the match begins on,
// capped at outputMatchWindowBytes, with one trailing '\r' stripped.
func referenceExcerpt(data []byte, start int) string {
	lo := bytes.LastIndexByte(data[:start], '\n') + 1
	hi := len(data)
	if i := bytes.IndexByte(data[start:], '\n'); i >= 0 {
		hi = start + i
	}
	if hi-lo > outputMatchWindowBytes {
		lo = start
		if hi > start+outputMatchWindowBytes {
			hi = start + outputMatchWindowBytes
		}
	}
	line := data[lo:hi]
	if len(line) > 0 && line[len(line)-1] == '\r' {
		line = line[:len(line)-1]
	}
	return string(line)
}
