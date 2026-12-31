package attentionfold

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

// TestReadExistingDelegateAttentionFoldMemoizesAndInvalidatesOnAppend pins the
// read-path fold memo: a stable transcript is folded once and then served
// from the memo, the memo is keyed to the expected session id, and an append
// (the only change an append-only transcript can have) recomputes so the fold
// reflects the new bytes. The status sweeps the hub runs per thread/read fold
// every eligible delegate child, so this memo is what keeps a delegate-heavy
// past session's click cost off the child transcripts' total size.
func TestReadExistingDelegateAttentionFoldMemoizesAndInvalidatesOnAppend(t *testing.T) {
	const (
		sessionID   = "child-memo-fold"
		attentionID = "delegate:delivery-memo-fold"
	)
	stateDir := t.TempDir()
	path := schema.SessionTranscriptPath(stateDir, sessionID)
	now := time.Unix(1700000000, 0).UTC()
	steering := schema.NewTurn(schema.TurnSteering, llm.User("memoized attention"))
	steering.AttentionID = attentionID
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{
		ID: sessionID, CreatedAt: now, ProfileID: "openai", Model: "gpt-5",
	}, steering)

	compute := ReadCheckpointed
	calls := 0
	var reader Reader = func(history transcript.History, path, sessionID string) (Fold, int64, error) {
		calls++
		return compute(history, path, sessionID)
	}

	fold, err := reader.Existing(path, sessionID)
	if err != nil {
		t.Fatalf("first read: %v", err)
	}
	if got := fold.PendingIDs(); !reflect.DeepEqual(got, []string{attentionID}) {
		t.Fatalf("first read pending = %v, want [%s]", got, attentionID)
	}
	if calls != 1 {
		t.Fatalf("first read computed %d times, want 1", calls)
	}

	again, err := reader.Existing(path, sessionID)
	if err != nil {
		t.Fatalf("memoized read: %v", err)
	}
	if got := again.PendingIDs(); !reflect.DeepEqual(got, []string{attentionID}) {
		t.Fatalf("memoized read pending = %v, want [%s]", got, attentionID)
	}
	if calls != 1 {
		t.Fatalf("memoized read recomputed (calls=%d, want 1): the fold was not served from the memo", calls)
	}

	// The memo is keyed to the expected session id as well as the path: another
	// session id must recompute (and then fail the transcript's header check).
	if _, err := reader.Existing(path, "child-other"); err == nil {
		t.Fatal("read with a foreign session id unexpectedly succeeded")
	}
	if calls != 2 {
		t.Fatalf("foreign-session read computed %d times, want 2", calls)
	}

	// An append changes the file identity: the memo invalidates and the fold
	// reflects the appended resolution.
	appender, _, err := transcript.OpenWriterForSession(path, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	resolution := schema.NewTurn(schema.TurnAttentionResolution, llm.User(""))
	resolution.AttentionResolution = &schema.AttentionResolutionInfo{
		AttentionID: attentionID, Disposition: string(Consumed),
	}
	if _, err := appender.Record(resolution, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		t.Fatal(err)
	}
	if err := appender.Close(); err != nil {
		t.Fatal(err)
	}
	resolved, err := reader.Existing(path, sessionID)
	if err != nil {
		t.Fatalf("post-append read: %v", err)
	}
	if got := resolved.PendingIDs(); len(got) != 0 {
		t.Fatalf("post-append pending = %v, want none", got)
	}
	if calls != 3 {
		t.Fatalf("post-append read computed %d times, want 3", calls)
	}
}

// TestReadExistingDelegateAttentionFoldRacingAppendStaysVisible pins the
// ordering invariant behind the memo's consumed-through offset: the offset
// must never claim bytes the fold did not read. The compute seam folds the
// file as it stands and then lands an entry after the fold's EOF, before the
// reader's size check — if that check stats the file after the fold, the
// memo swallows the entry and serves the turn-less fold as an
// unchanged-transcript hit indefinitely; statting before the fold makes the
// next read see growth and refold.
func TestReadExistingDelegateAttentionFoldRacingAppendStaysVisible(t *testing.T) {
	const (
		sessionID   = "child-memo-fold-race"
		attentionID = "delegate:delivery-fold-race"
		racingID    = "delegate:delivery-fold-race-late"
	)
	stateDir := t.TempDir()
	path := schema.SessionTranscriptPath(stateDir, sessionID)
	now := time.Unix(1700000000, 0).UTC()
	steering := schema.NewTurn(schema.TurnSteering, llm.User("raced attention"))
	steering.AttentionID = attentionID
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{
		ID: sessionID, CreatedAt: now, ProfileID: "openai", Model: "gpt-5",
	}, steering)

	// The compute seam folds the file as it stands, then an entry lands after
	// the fold's EOF but before the reader's size check.
	compute := ReadCheckpointed
	var reader Reader = func(history transcript.History, path, sessionID string) (Fold, int64, error) {
		fold, consumed, err := compute(history, path, sessionID)
		if err != nil {
			return Fold{}, 0, err
		}
		appender, _, err := transcript.OpenWriterForSession(path, sessionID)
		if err != nil {
			return Fold{}, 0, err
		}
		racing := schema.NewTurn(schema.TurnSteering, llm.User("attention that landed during the read"))
		racing.AttentionID = racingID
		if _, err := appender.Record(racing, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
			return Fold{}, 0, err
		}
		if err := appender.Close(); err != nil {
			return Fold{}, 0, err
		}
		return fold, consumed, nil
	}

	fold, err := reader.Existing(path, sessionID)
	if err != nil {
		t.Fatalf("racing read: %v", err)
	}
	if got := fold.PendingIDs(); !reflect.DeepEqual(got, []string{attentionID}) {
		t.Fatalf("racing read pending = %v, want [%s]: the seam folds the pre-append bytes", got, attentionID)
	}
	// The race window is closed: whatever the next read does, it must not
	// re-run the seam.
	reader = compute

	// The next read must see the entry that landed during the first fold: a
	// memo that claimed the appended bytes without reading them would serve
	// the turn-less fold as an unchanged-transcript hit indefinitely.
	after, err := reader.Existing(path, sessionID)
	if err != nil {
		t.Fatalf("post-race read: %v", err)
	}
	if got := after.PendingIDs(); !reflect.DeepEqual(got, []string{attentionID, racingID}) {
		t.Fatalf("post-race pending = %v, want [%s %s]: the entry that raced the fold was swallowed by the memo", got, attentionID, racingID)
	}
}

// The strict projection must reject removal even if the descriptor stays readable.
func TestReadExistingDelegateAttentionFoldRemovalRacingTheFoldErrors(t *testing.T) {
	const sessionID = "child-memo-fold-removal"
	stateDir := t.TempDir()
	path := schema.SessionTranscriptPath(stateDir, sessionID)
	now := time.Unix(1700000000, 0).UTC()
	steering := schema.NewTurn(schema.TurnSteering, llm.User("attention on a transcript that will vanish"))
	steering.AttentionID = "delegate:delivery-fold-removal"
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{
		ID: sessionID, CreatedAt: now, ProfileID: "openai", Model: "gpt-5",
	}, steering)

	// The open descriptor remains readable after removal. The projection
	// must still reject a removed history.
	compute := ReadCheckpointed
	var reader Reader = func(history transcript.History, path, sessionID string) (Fold, int64, error) {
		if err := os.Remove(path); err != nil {
			return Fold{}, 0, err
		}
		return compute(history, path, sessionID)
	}

	if _, err := reader.Existing(path, sessionID); err == nil {
		t.Fatal("a removal racing the fold read as an empty fold instead of erroring")
	}
}

// TestReadExistingDelegateAttentionFoldRepairRacingTheFoldSucceeds pins the
// reader's side of a repair racing the fold: a crashed writer leaves a torn
// trailing line, and recovery truncates it — possibly while a status sweep is
// folding the same transcript. The fold reads the repaired content, so the
// read must serve that fold; reporting an offset the repair invalidated
// (a size stat'd before the read) instead makes the next foldcache tail probe
// reach past the truncated file and fails the read.
func TestReadExistingDelegateAttentionFoldRepairRacingTheFoldSucceeds(t *testing.T) {
	const (
		sessionID   = "child-memo-fold-repair"
		attentionID = "delegate:delivery-fold-repair"
	)
	stateDir := t.TempDir()
	path := schema.SessionTranscriptPath(stateDir, sessionID)
	now := time.Unix(1700000000, 0).UTC()
	steering := schema.NewTurn(schema.TurnSteering, llm.User("attention under a racing repair"))
	steering.AttentionID = attentionID
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{
		ID: sessionID, CreatedAt: now, ProfileID: "openai", Model: "gpt-5",
	}, steering)
	repaired, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	// A crashed writer's torn trailing line — bytes with no terminating
	// newline — extends the file past what recovery will keep.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"turn":{"kind":"steering","truncated`); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// The compute seam runs the repair inside the read's window: the torn tail
	// is truncated away after open but before the fold.
	compute := ReadCheckpointed
	var reader Reader = func(history transcript.History, path, sessionID string) (Fold, int64, error) {
		if err := os.Truncate(path, repaired.Size()); err != nil {
			return Fold{}, 0, err
		}
		return compute(history, path, sessionID)
	}

	fold, err := reader.Existing(path, sessionID)
	if err != nil {
		t.Fatalf("read racing a repair: %v", err)
	}
	if got := fold.PendingIDs(); !reflect.DeepEqual(got, []string{attentionID}) {
		t.Fatalf("read racing a repair pending = %v, want [%s]", got, attentionID)
	}
	// The next read, over the repaired file and the real compute, must also
	// succeed: the repair is done, the transcript is whole again.
	reader = compute
	after, err := reader.Existing(path, sessionID)
	if err != nil {
		t.Fatalf("read after the repair: %v", err)
	}
	if got := after.PendingIDs(); !reflect.DeepEqual(got, []string{attentionID}) {
		t.Fatalf("read after the repair pending = %v, want [%s]", got, attentionID)
	}
}

func TestDelegateAttention_RestartFoldIsProviderFreeAndReadOnly(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	const sessionID = "cold-attention"
	path := schema.SessionTranscriptPath(stateDir, sessionID)
	attention := schema.NewTurn(schema.TurnSteering, llm.User("cold attention"))
	attention.AttentionID = "attention-cold"
	toolResults := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call-cold", "delegate_send", "done", false))
	toolResults.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{ToolCallID: "call-cold", DeliveryID: "dlg/delivery/1"}}
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{ID: sessionID},
		attention,
		resolutionTurn(attention.AttentionID, Consumed, 0),
		toolResults,
	)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile before: %v", err)
	}
	beforeInfo, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat before: %v", err)
	}

	fold, err := Read(path, sessionID)
	if err != nil {
		t.Fatalf("read cold fold: %v", err)
	}
	if pending := fold.PendingIDs(); len(pending) != 0 {
		t.Fatalf("pending attention = %#v, want none", pending)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile after: %v", err)
	}
	afterInfo, err := os.Stat(path)
	if err != nil {
		t.Fatalf("Stat after: %v", err)
	}
	if !bytes.Equal(after, before) || afterInfo.Size() != beforeInfo.Size() || !afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
		t.Fatalf("cold fold mutated transcript: before=%d/%s after=%d/%s", beforeInfo.Size(), beforeInfo.ModTime(), afterInfo.Size(), afterInfo.ModTime())
	}
	missing := filepath.Join(stateDir, schema.SessionsSubdir, "missing.transcript.jsonl")
	if fold, err := Read(missing, "missing"); err != nil || len(fold.PendingIDs()) != 0 {
		t.Fatalf("missing transcript fold = %#v, %v", fold, err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing transcript was created: %v", err)
	}

	invalid := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call-real", "delegate_send", "done", false))
	invalid.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{ToolCallID: "call-wrong", DeliveryID: "dlg/delivery/1"}}
	if _, err := FromEntries([]transcript.Entry{{Turn: invalid}}); err == nil {
		t.Fatal("cold fold accepted delivery metadata whose ToolCallID is absent from its TurnToolResults")
	}
	duplicateCall := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call-real", "delegate_send", "done", false))
	duplicateCall.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{
		{ToolCallID: "call-real", DeliveryID: "dlg/delivery/1"},
		{ToolCallID: "call-real", DeliveryID: "dlg/delivery/2"},
	}
	// One delegate_send wait may carry earlier results ahead of its own, so
	// its turn commits several deliveries to one call (#3906)...
	if _, err := FromEntries([]transcript.Entry{{Turn: duplicateCall}}); err != nil {
		t.Fatalf("cold fold refused one ToolCallID committing several deliveries in its turn: %v", err)
	}
	// ...but a later turn can't commit another delivery to that call.
	reusedCall := schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed("call-real", "delegate_send", "done", false))
	reusedCall.DelegateDeliveryCommits = []schema.DelegateDeliveryCommit{{ToolCallID: "call-real", DeliveryID: "dlg/delivery/3"}}
	if _, err := FromEntries([]transcript.Entry{{Turn: duplicateCall}, {Turn: reusedCall}}); err == nil {
		t.Fatal("cold fold accepted a later turn's delivery on an earlier turn's ToolCallID")
	}
}
func TestIdleAttentionFold(t *testing.T) {
	path, plain := transcripttest.SeedIdle(t, t.TempDir(), checkpointSession, attentionTurn("one"))
	total := int64(len(plain))
	fold, consumed, err := readConsuming(path, checkpointSession)
	if err != nil || consumed != total || !slices.Equal(fold.PendingIDs(), []string{"one"}) {
		t.Errorf("attention: consumed %d/%d bytes, %v", consumed, total, err)
	}
	cursor := NewCursor(path, checkpointSession, total, fold)
	if cursor.offset != total {
		t.Errorf("initial cursor at %d", cursor.offset)
	}
	history, err := transcript.OpenHistory(path)
	if err != nil {
		t.Fatal(err)
	}
	defer history.Close()
	if info, err := history.Stat(); err != nil || !cursor.resumes(history, info, checkpointSession) {
		t.Errorf("cursor cannot resume on unchanged archive: %v", err)
	}
	if got, err := cursor.Read(path, checkpointSession); err != nil || cursor.offset != total || !slices.Equal(got.PendingIDs(), []string{"one"}) {
		t.Errorf("cursor at %d, %v", cursor.offset, err)
	}
	reader := Reader(ReadCheckpointed)
	hits := cache.Stats().Hits
	for range 2 {
		if got, err := reader.Existing(path, checkpointSession); err != nil || !slices.Equal(got.PendingIDs(), []string{"one"}) {
			t.Errorf("cached attention: %v", err)
		}
	}
	if cache.Stats().Hits == hits {
		t.Error("unchanged history was rescanned")
	}
	cold, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cold[len(cold)-1] ^= 1
	if err := os.WriteFile(path, cold, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := transcript.StatHistory(path); err != nil {
		t.Fatalf("damage should be in the payload, not the index: %v", err)
	}
	if _, err := reader.Existing(path, checkpointSession); !errors.Is(err, transcript.ErrArchiveRead) {
		t.Errorf("cached frame damage: %v", err)
	}
	if err := os.Truncate(path, 16); err != nil {
		t.Fatal(err)
	}
	if _, err := reader.Existing(path, checkpointSession); !errors.Is(err, transcript.ErrArchiveRead) {
		t.Errorf("cached damage: %v", err)
	}
	if _, err := reader.Pending(path, checkpointSession); !errors.Is(err, transcript.ErrArchiveRead) {
		t.Errorf("pending damage: %v", err)
	}
}

func TestAttentionFoldPinnedGeneration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "transcript")
	appendCheckpointTurns(t, path, attentionTurn("first"), schema.NewTurn(schema.TurnAssistant, llm.Assistant(strings.Repeat("x", 4096))))
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	replacement := path + ".new"
	if err := os.WriteFile(replacement, bytes.ReplaceAll(data, []byte("first"), []byte("other")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	reader := Reader(ReadCheckpointed)
	var replacing Reader = func(history transcript.History, path, sessionID string) (Fold, int64, error) {
		if err := os.Rename(replacement, path); err != nil {
			return Fold{}, 0, err
		}
		return ReadCheckpointed(history, path, sessionID)
	}
	got, err := replacing.Existing(path, checkpointSession)
	if err != nil || !slices.Equal(got.PendingIDs(), []string{"first"}) {
		t.Errorf("pinned generation: %v, %v", got.PendingIDs(), err)
	}
	got, err = reader.Existing(path, checkpointSession)
	if err != nil || !slices.Equal(got.PendingIDs(), []string{"other"}) {
		t.Errorf("replacement generation: %v, %v", got.PendingIDs(), err)
	}
	if err := os.WriteFile(replacement, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(replacement, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(replacement, path); err != nil {
		t.Fatal(err)
	}
	got, err = reader.Existing(path, checkpointSession)
	if err != nil || !slices.Equal(got.PendingIDs(), []string{"first"}) {
		t.Errorf("warm cache after replacement: %v, %v", got.PendingIDs(), err)
	}
}
