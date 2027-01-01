package contextmgr

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

func writeStreamFixtureTranscript(t *testing.T, dir, sessionID string, turns []schema.Turn) (string, []transcript.Record) {
	t.Helper()
	path := schema.SessionTranscriptPath(dir, sessionID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir transcript dir: %v", err)
	}
	w, err := transcript.NewWriterNoSync(path, transcript.Header{
		SessionID: sessionID,
		CreatedAt: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		ProfileID: "test",
		Model:     "test-model",
	})
	if err != nil {
		t.Fatalf("NewWriterNoSync: %v", err)
	}
	records := make([]transcript.Record, 0, len(turns))
	for _, turn := range turns {
		rec, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered})
		if err != nil {
			_ = w.Close()
			t.Fatalf("Record: %v", err)
		}
		records = append(records, rec)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return path, records
}

func referenceRetainedFoldReplayTail(entries []transcript.Entry, folded []schema.Turn) []schema.Turn {
	type key struct {
		kind, mutation string
		timestamp      time.Time
	}
	keyOf := func(turn schema.Turn) key {
		return key{string(turn.Kind), turn.ClientMutationID, turn.Timestamp.Round(0).UTC()}
	}
	candidates := make(map[key][]int)
	for i, entry := range entries {
		if entry.Turn.OriginalOrdinal == nil {
			k := keyOf(entry.Turn)
			candidates[k] = append(candidates[k], i)
		}
	}
	used := make(map[uint64]bool)
	for _, turn := range folded {
		if turn.OriginalOrdinal != nil {
			used[*turn.OriginalOrdinal] = true
		}
	}
	var tail []schema.Turn
	for _, live := range slices.Backward(folded) {
		if live.Kind.TranscriptOnly() || live.Kind.IsCompaction() {
			continue
		}
		ordinal := -1
		if live.OriginalOrdinal != nil {
			if *live.OriginalOrdinal < uint64(len(entries)) {
				ordinal = int(*live.OriginalOrdinal)
			}
		} else {
			k := keyOf(live)
			matches := candidates[k]
			for len(matches) > 0 {
				last := matches[len(matches)-1]
				matches = matches[:len(matches)-1]
				if !used[uint64(last)] {
					ordinal = last
					break
				}
			}
			candidates[k] = matches
		}
		if ordinal >= 0 {
			original := uint64(ordinal)
			used[original] = true
			persisted := entries[ordinal].Turn
			persisted.OriginalOrdinal = &original
			tail = append(tail, persisted)
		}
	}
	slices.Reverse(tail)
	return tail
}

type turnIdentity struct {
	ordinal uint64
	text    string
}

func turnIdentities(turns []schema.Turn) []turnIdentity {
	out := make([]turnIdentity, 0, len(turns))
	for _, t := range turns {
		var ord uint64
		if t.OriginalOrdinal != nil {
			ord = *t.OriginalOrdinal
		}
		out = append(out, turnIdentity{ordinal: ord, text: t.Message.Text()})
	}
	return out
}

func TestSelectFoldReplayEntries_RetainedTailParity(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC)
	nonUTC := base.In(time.FixedZone("UTC+2", 2*3600))
	ord2 := uint64(2)
	ord3 := uint64(3)
	ord5 := uint64(5)
	ord999 := uint64(999)

	turns := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("dup-0"), Timestamp: base, ClientMutationID: "m-dup"},
		{Kind: schema.TurnUserInput, Message: llm.User("dup-1"), Timestamp: base, ClientMutationID: "m-dup"},
		{Kind: schema.TurnUserInput, Message: llm.User("dup-2-explicit"), Timestamp: base, ClientMutationID: "m-dup"},
		{Kind: schema.TurnUserInput, Message: llm.User("dup-3-reserved-by-summary"), Timestamp: base, ClientMutationID: "m-dup"},
		{Kind: schema.TurnUserInput, Message: llm.User("dup-4-newest"), Timestamp: base, ClientMutationID: "m-dup"},
		{Kind: schema.TurnUserInput, Message: llm.User("explicit-5"), Timestamp: base.Add(time.Second), ClientMutationID: "m-exp"},
		{Kind: schema.TurnUserInput, Message: llm.User("copy-ignored-for-fallback"), Timestamp: base, ClientMutationID: "m-dup", OriginalOrdinal: &ord2},
		{Kind: schema.TurnUserInput, Message: llm.User("dup-7-oldest-evicted"), Timestamp: base.Add(2 * time.Second), ClientMutationID: "m-ring"},
		{Kind: schema.TurnUserInput, Message: llm.User("dup-8-kept"), Timestamp: base.Add(2 * time.Second), ClientMutationID: "m-ring"},
		{Kind: schema.TurnUserInput, Message: llm.User("dup-9-kept"), Timestamp: base.Add(2 * time.Second), ClientMutationID: "m-ring"},
	}

	dir := t.TempDir()
	path, _ := writeStreamFixtureTranscript(t, dir, "parity-retained", turns)
	_, entries, _, err := transcriptview.ReadTranscript(context.Background(), path, dir)
	if err != nil {
		t.Fatalf("ReadTranscript: %v", err)
	}

	folded := []schema.Turn{
		// Compaction turn with explicit OriginalOrdinal reserves ordinal 3 against fallback matching.
		{Kind: schema.TurnSummary, Message: llm.Assistant("summary"), OriginalOrdinal: &ord3},
		// Transcript-only turn is skipped in output.
		{Kind: schema.TurnReopen, Message: llm.User("reopen")},
		// Out-of-range explicit ordinal is ignored.
		{Kind: schema.TurnUserInput, Message: llm.User("missing"), OriginalOrdinal: &ord999},
		// Two fallback matches for m-dup must pick ordinals 4 and 1 (skipping reserved 2 and 3, evicting 0).
		{Kind: schema.TurnUserInput, Message: llm.User("live-dup-a"), Timestamp: nonUTC, ClientMutationID: "m-dup"},
		{Kind: schema.TurnUserInput, Message: llm.User("live-dup-b"), Timestamp: base, ClientMutationID: "m-dup"},
		// Explicit ordinal 2 also matches m-dup and is returned separately.
		{Kind: schema.TurnUserInput, Message: llm.User("live-explicit-2"), Timestamp: base, ClientMutationID: "m-dup", OriginalOrdinal: &ord2},
		// Duplicate explicit references to ordinal 5 both survive in order.
		{Kind: schema.TurnUserInput, Message: llm.User("live-explicit-5a"), OriginalOrdinal: &ord5},
		{Kind: schema.TurnUserInput, Message: llm.User("live-explicit-5b"), OriginalOrdinal: &ord5},
		// Ring eviction: 3 candidates for m-ring, 2 needed -> keep 9 and 8, drop 7.
		{Kind: schema.TurnUserInput, Message: llm.User("live-ring-a"), Timestamp: base.Add(2 * time.Second), ClientMutationID: "m-ring"},
		{Kind: schema.TurnUserInput, Message: llm.User("live-ring-b"), Timestamp: base.Add(2 * time.Second), ClientMutationID: "m-ring"},
	}

	want := referenceRetainedFoldReplayTail(entries, folded)
	sel, err := SelectFoldReplayEntries(context.Background(), path, dir, nil, folded, nil)
	if err != nil {
		t.Fatalf("SelectFoldReplayEntries: %v", err)
	}
	if !slices.Equal(turnIdentities(sel.RetainedTail), turnIdentities(want)) {
		t.Fatalf("retained tail mismatch:\n got:  %+v\n want: %+v", turnIdentities(sel.RetainedTail), turnIdentities(want))
	}
	if sel.PendingAsk != nil {
		t.Fatalf("expected nil pendingAsk when no IDs requested, got %d turns", len(sel.PendingAsk))
	}
}

func TestSelectFoldReplayEntries_PendingAskAndPairTail(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 2, 1, 13, 0, 0, 0, time.UTC)
	ord1 := uint64(1)
	turns := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("before"), Timestamp: base},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("ask-a"), TurnID: "pending-a", Timestamp: base.Add(time.Second)},
		{Kind: schema.TurnToolResults, Message: llm.User("res-a"), TurnID: "pending-a", Timestamp: base.Add(2 * time.Second)},
		{Kind: schema.TurnSummary, Message: llm.Assistant("mid-summary"), Timestamp: base.Add(3 * time.Second)},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("ask-a-copy"), TurnID: "pending-a", OriginalOrdinal: &ord1, Timestamp: base.Add(4 * time.Second)},
		{Kind: schema.TurnReopen, Message: llm.User("reopen-only"), TurnID: "pending-b", Timestamp: base.Add(5 * time.Second)},
		{Kind: schema.TurnAssistant, Message: llm.Assistant("ask-b"), TurnID: "pending-b", Timestamp: base.Add(6 * time.Second)},
		{Kind: schema.TurnToolResults, Message: llm.User("res-only"), TurnID: "tool-only", Timestamp: base.Add(7 * time.Second)},
		{Kind: schema.TurnUserInput, Message: llm.User("pair-recorded"), Timestamp: base.Add(8 * time.Second)},
	}

	dir := t.TempDir()
	path, recs := writeStreamFixtureTranscript(t, dir, "parity-ask-pair", turns)

	var rec conversation.Recorder
	rec.LogPair(turns[8])
	rec.BeginWrite()
	rec.NoteRecord(recs[8])
	rec.SettlePair()
	rec.LogPair(schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("unrecorded-held")})
	rec.LogPair(schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("discarded")})
	rec.BeginWrite()
	rec.DiscardPair()
	pairTail := rec.Tail(0)

	sel, err := SelectFoldReplayEntries(context.Background(), path, dir, pairTail, nil, []string{"pending-b", "pending-a", "pending-a"})
	if err != nil {
		t.Fatalf("SelectFoldReplayEntries: %v", err)
	}
	var gotAsk []uint64
	for _, turn := range sel.PendingAsk {
		if turn.OriginalOrdinal == nil {
			t.Fatal("pending ask turn missing OriginalOrdinal")
		}
		gotAsk = append(gotAsk, *turn.OriginalOrdinal)
	}
	if !slices.Equal(gotAsk, []uint64{1, 2, 6, 7, 8}) {
		t.Fatalf("pendingAsk ordinals = %v, want [1 2 6 7 8]", gotAsk)
	}
	if got, ok := sel.PairEntries[recs[8].Ordinal]; !ok || got.Message.Text() != "pair-recorded" {
		t.Fatalf("pairEntries[%d] = (%v, %q), want pair-recorded", recs[8].Ordinal, ok, got.Message.Text())
	}
	if len(sel.PairEntries) != 1 {
		t.Fatalf("len(pairEntries) = %d, want 1", len(sel.PairEntries))
	}

	// Missing pending ask source (including TurnID with only TurnToolResults and no TurnAssistant) is refused.
	if _, err := SelectFoldReplayEntries(context.Background(), path, dir, nil, nil, []string{"missing-id"}); !errors.Is(err, ErrPendingAskSourceMissing) {
		t.Fatalf("missing pending ask err = %v, want %v", err, ErrPendingAskSourceMissing)
	}
	if _, err := SelectFoldReplayEntries(context.Background(), path, dir, nil, nil, []string{"tool-only"}); !errors.Is(err, ErrPendingAskSourceMissing) {
		t.Fatalf("tool-only pending ask err = %v, want %v", err, ErrPendingAskSourceMissing)
	}

	// Missing recorded pair ordinal is refused.
	var missingRec conversation.Recorder
	missingRec.LogPair(schema.Turn{Kind: schema.TurnUserInput, Message: llm.User("ghost")})
	missingRec.BeginWrite()
	missingRec.NoteRecord(transcript.Record{Recorded: true, Ordinal: uint64(len(turns))})
	missingRec.SettlePair()
	if _, err := SelectFoldReplayEntries(context.Background(), path, dir, missingRec.Tail(0), nil, nil); !errors.Is(err, ErrFoldPairEntryMissing) {
		t.Fatalf("missing pair entry err = %v, want %v", err, ErrFoldPairEntryMissing)
	}
}

func TestHasNewPendingAskID(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		before, after []string
		want          bool
	}{
		{name: "unchanged", before: []string{"a", "b"}, after: []string{"a", "b"}},
		{name: "added", before: []string{"a"}, after: []string{"a", "b"}, want: true},
		{name: "replaced", before: []string{"a"}, after: []string{"b"}, want: true},
		{name: "removed only", before: []string{"a", "b"}, after: []string{"a"}},
		{name: "empty before", after: []string{"a"}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := HasNewPendingAskID(tc.before, tc.after); got != tc.want {
				t.Fatalf("HasNewPendingAskID(%q, %q) = %v, want %v", tc.before, tc.after, got, tc.want)
			}
		})
	}
}

func TestMergeFoldReplayTail(t *testing.T) {
	t.Parallel()
	turns := func(ordinals ...uint64) []schema.Turn {
		out := make([]schema.Turn, 0, len(ordinals))
		for _, ordinal := range ordinals {
			ord := ordinal
			out = append(out, schema.Turn{OriginalOrdinal: &ord})
		}
		return out
	}
	for _, tc := range []struct {
		name       string
		retained   []uint64
		pending    []uint64
		concurrent []uint64
		want       []uint64
	}{
		{
			name:     "pending goes before its next shared retained record or at the end",
			retained: []uint64{4, 2, 6},
			pending:  []uint64{1, 2, 5, 4, 7},
			want:     []uint64{5, 4, 1, 2, 6, 7},
		},
		{
			name:       "concurrent pairs stay out of the pre-steering tail",
			retained:   []uint64{4, 2, 6},
			pending:    []uint64{1, 2, 5, 4, 7},
			concurrent: []uint64{2, 5},
			want:       []uint64{1, 4, 6, 7},
		},
		{
			name:     "duplicate retained and pending records collapse to one",
			retained: []uint64{3, 3, 1},
			pending:  []uint64{2, 2},
			want:     []uint64{3, 1, 2},
		},
		{
			name:     "duplicate pending shared record appears once",
			retained: []uint64{1},
			pending:  []uint64{1, 1},
			want:     []uint64{1},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			concurrent := make(map[uint64]bool, len(tc.concurrent))
			for _, ordinal := range tc.concurrent {
				concurrent[ordinal] = true
			}
			got := MergeFoldReplayTail(turns(tc.retained...), turns(tc.pending...), concurrent)
			gotOrdinals := make([]uint64, 0, len(got))
			for _, turn := range got {
				if turn.OriginalOrdinal == nil {
					t.Fatalf("merged turn has no original ordinal: %+v", turn)
				}
				gotOrdinals = append(gotOrdinals, *turn.OriginalOrdinal)
			}
			if !slices.Equal(gotOrdinals, tc.want) {
				t.Fatalf("merged ordinals = %v, want %v", gotOrdinals, tc.want)
			}
		})
	}
}

func TestSelectFoldReplayEntries_StreamErrorAndTornTail(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 2, 1, 14, 0, 0, 0, time.UTC)
	dir := t.TempDir()

	// Torn final line is skipped cleanly and valid entries remain selectable.
	tornTurns := []schema.Turn{
		{Kind: schema.TurnUserInput, Message: llm.User("ok"), Timestamp: base},
	}
	tornPath, tornRecs := writeStreamFixtureTranscript(t, dir, "torn-tail", tornTurns)
	f, err := os.OpenFile(tornPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatalf("open torn transcript: %v", err)
	}
	if _, err := f.WriteString(`{"kind":"entry","turn":{"kind":"user_input"`); err != nil {
		_ = f.Close()
		t.Fatalf("append torn tail: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close torn transcript: %v", err)
	}
	var rec conversation.Recorder
	rec.LogPair(tornTurns[0])
	rec.BeginWrite()
	rec.NoteRecord(tornRecs[0])
	rec.SettlePair()
	sel, err := SelectFoldReplayEntries(context.Background(), tornPath, dir, rec.Tail(0), nil, nil)
	if err != nil {
		t.Fatalf("torn tail should be skipped, got err: %v", err)
	}
	if got := sel.PairEntries[0].Message.Text(); got != "ok" {
		t.Fatalf("pairEntries[0] = %q, want ok", got)
	}

	// Corrupt complete line rejects the whole scan.
	corruptPath := schema.SessionTranscriptPath(dir, "corrupt-line")
	if err := os.MkdirAll(filepath.Dir(corruptPath), 0o700); err != nil {
		t.Fatalf("mkdir corrupt dir: %v", err)
	}
	headerAndCorrupt := `{"kind":"header","format_version":2,"session_id":"corrupt-line","created_at":"2026-01-01T00:00:00Z","profile_id":"test","model":"m"}` + "\n" + `{not valid json}` + "\n"
	if err := os.WriteFile(corruptPath, []byte(headerAndCorrupt), 0o600); err != nil {
		t.Fatalf("write corrupt transcript: %v", err)
	}
	if _, err := SelectFoldReplayEntries(context.Background(), corruptPath, dir, nil, nil, nil); err == nil {
		t.Fatal("expected corrupt complete line to fail scan")
	}

	// Missing header fails with unsupported format / missing header sentinel.
	emptyPath := schema.SessionTranscriptPath(dir, "empty-header")
	if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
		t.Fatalf("write empty transcript: %v", err)
	}
	if _, err := SelectFoldReplayEntries(context.Background(), emptyPath, dir, nil, nil, nil); !errors.Is(err, transcript.ErrUnsupportedFormat) {
		t.Fatalf("empty transcript err = %v, want ErrUnsupportedFormat", err)
	}

	// A canceled context stops either scan with its cancellation error.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := SelectFoldReplayEntries(canceled, tornPath, dir, rec.Tail(0), nil, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled fold replay err = %v, want context.Canceled", err)
	}
	if _, err := SelectPendingAskEntries(canceled, tornPath, dir, []string{"pending"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled pending ask err = %v, want context.Canceled", err)
	}
}

type eofSampleReader struct {
	io.ReadCloser
	sampled  bool
	onSample func()
}

func (r *eofSampleReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	if !r.sampled && errors.Is(err, io.EOF) {
		r.sampled = true
		r.onSample()
	}
	return n, err
}

func TestSelectFoldReplayEntries_RetainedHeapBoundedByHistorySize(t *testing.T) {
	base := time.Date(2026, 2, 1, 15, 0, 0, 0, time.UTC)
	largePayload := strings.Repeat("x", 32*1024)

	build := func(preCount int, sessionID string) (string, string, []conversation.PairRef, []schema.Turn) {
		t.Helper()
		dir := t.TempDir()
		turns := make([]schema.Turn, 0, preCount+2)
		for i := range preCount {
			turns = append(turns, schema.Turn{
				Kind:      schema.TurnUserInput,
				Message:   llm.User(largePayload),
				Timestamp: base.Add(time.Duration(i) * time.Millisecond),
			})
		}
		retained := []schema.Turn{
			{Kind: schema.TurnUserInput, Message: llm.User("keep-1"), Timestamp: base.Add(time.Hour), ClientMutationID: "m-keep-1"},
			{Kind: schema.TurnUserInput, Message: llm.User("keep-2"), Timestamp: base.Add(time.Hour + time.Second), ClientMutationID: "m-keep-2"},
		}
		turns = append(turns, retained...)
		path, recs := writeStreamFixtureTranscript(t, dir, sessionID, turns)
		last := len(recs) - 1
		var rec conversation.Recorder
		rec.LogPair(turns[last])
		rec.BeginWrite()
		rec.NoteRecord(recs[last])
		rec.SettlePair()
		return dir, path, rec.Tail(0), retained
	}

	measureMidScan := func(fn func()) uint64 {
		origOpen := transcriptview.OpenTranscriptFile
		var before, mid runtime.MemStats
		var sampled bool
		transcriptview.OpenTranscriptFile = func(path, root string) (io.ReadCloser, error) {
			rc, err := origOpen(path, root)
			if err != nil {
				return nil, err
			}
			return &eofSampleReader{
				ReadCloser: rc,
				onSample: func() {
					sampled = true
					runtime.GC()
					runtime.ReadMemStats(&mid)
				},
			}, nil
		}
		defer func() { transcriptview.OpenTranscriptFile = origOpen }()

		runtime.GC()
		runtime.ReadMemStats(&before)
		fn()
		if !sampled {
			t.Fatal("mid-scan EOF heap sample did not run")
		}
		if mid.HeapAlloc <= before.HeapAlloc {
			return 0
		}
		return mid.HeapAlloc - before.HeapAlloc
	}

	dirSmall, pathSmall, pairsSmall, foldedSmall := build(20, "heap-small")
	dirLarge, pathLarge, pairsLarge, foldedLarge := build(500, "heap-large")

	var gotSmall, gotLarge FoldReplaySelection
	midSmall := measureMidScan(func() {
		var err error
		gotSmall, err = SelectFoldReplayEntries(context.Background(), pathSmall, dirSmall, pairsSmall, foldedSmall, nil)
		if err != nil {
			t.Fatalf("small SelectFoldReplayEntries: %v", err)
		}
	})
	midLarge := measureMidScan(func() {
		var err error
		gotLarge, err = SelectFoldReplayEntries(context.Background(), pathLarge, dirLarge, pairsLarge, foldedLarge, nil)
		if err != nil {
			t.Fatalf("large SelectFoldReplayEntries: %v", err)
		}
	})
	midFullLarge := measureMidScan(func() {
		_, entries, _, err := transcriptview.ReadTranscript(context.Background(), pathLarge, dirLarge)
		if err != nil {
			t.Fatalf("large ReadTranscript: %v", err)
		}
		runtime.KeepAlive(entries)
	})

	t.Logf("mid-scan live bytes: stream(20)=%d stream(500)=%d full(500)=%d", midSmall, midLarge, midFullLarge)
	if len(gotSmall.RetainedTail) != 2 || len(gotLarge.RetainedTail) != 2 {
		t.Fatalf("retained tail sizes = (%d, %d), want (2, 2)", len(gotSmall.RetainedTail), len(gotLarge.RetainedTail))
	}
	if len(gotLarge.PairEntries) != 1 {
		t.Fatalf("pairEntries len = %d, want 1", len(gotLarge.PairEntries))
	}
	const maxMidScanBytes = 512 * 1024
	if midLarge > maxMidScanBytes {
		t.Fatalf("streaming selector held %d live bytes mid-scan for 500 large pre-compaction turns (want <= %d; full read held %d)", midLarge, maxMidScanBytes, midFullLarge)
	}
	if midFullLarge > 0 && midLarge*4 >= midFullLarge {
		t.Fatalf("streaming selector held %d bytes mid-scan vs full read %d bytes", midLarge, midFullLarge)
	}
}

func TestVoicePendingAsk_ReplayTailUsesOriginalRecords(t *testing.T) {
	t.Parallel()
	ordinal := uint64(1)
	entries := []transcript.Entry{
		{Turn: schema.Turn{Kind: schema.TurnAssistant, TurnID: "older"}},
		{Turn: schema.Turn{Kind: schema.TurnAssistant, TurnID: "pending-a"}},
		{Turn: schema.Turn{Kind: schema.TurnToolResults, TurnID: "pending-a"}},
		{Turn: schema.Turn{Kind: schema.TurnSummary}},
		{Turn: schema.Turn{Kind: schema.TurnAssistant, TurnID: "pending-a", OriginalOrdinal: &ordinal}},
		{Turn: schema.Turn{Kind: schema.TurnAssistant, TurnID: "pending-b"}},
	}
	selectPending := func(ids []string) ([]schema.Turn, error) {
		sel := newPendingAskReplaySelector(ids)
		if sel == nil {
			return nil, nil
		}
		for i, entry := range entries {
			sel.observe(uint64(i), entry.Turn)
		}
		return sel.finish()
	}
	tail, err := selectPending([]string{"pending-b", "pending-a", "pending-a"})
	if err != nil {
		t.Fatal(err)
	}
	var got []uint64
	for _, turn := range tail {
		if turn.OriginalOrdinal == nil {
			t.Fatal("copy has no original identity")
		}
		got = append(got, *turn.OriginalOrdinal)
	}
	if !slices.Equal(got, []uint64{1, 2, 5}) {
		t.Fatalf("replayed duplicate, marker or wrong tail: %v", got)
	}
	if tail, err := selectPending([]string{"missing"}); !errors.Is(err, ErrPendingAskSourceMissing) || tail != nil {
		t.Fatalf("missing source fabricated tail: %+v err=%v", tail, err)
	}
}
