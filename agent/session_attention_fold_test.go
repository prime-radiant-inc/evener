package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

var testTime = time.Unix(1000, 0).UTC()

// attentionHistoryRow builds a steering transcript entry carrying an attention
// identity.
func attentionHistoryRow(id, text string) transcript.Entry {
	turn := schema.NewTurn(schema.TurnSteering, llm.User(text))
	turn.AttentionID = id
	return transcript.Entry{Turn: turn}
}

// attentionConsumedMarker builds a consumed resolution marker for one attention
// identity and resume generation.
func attentionConsumedMarker(id string, generation uint64) transcript.Entry {
	turn := schema.NewTurn(schema.TurnAttentionResolution, llm.System("x"))
	turn.AttentionResolution = &schema.AttentionResolutionInfo{AttentionID: id, Disposition: "consumed", ResumeGeneration: generation}
	return transcript.Entry{Turn: turn}
}

// History resumed from the transcript must match the resident view the
// reopen's drop keeps: a consumed attention row superseded by its own reopen
// never reached a request — every reopen fires only after a start that
// failed before presenting — and the reopened row carries the same content
// to the next presentation, so a history that replays the source alongside
// the copy shows the same report twice in every later request. The source's
// turn is skipped exactly while its reopen row exists in the fold; the
// transcript keeps both rows, because the fold, not the history, is the
// delivery ledger.
func TestResumeHistorySkipsSupersededDelegateAttentionTurns(t *testing.T) {
	t.Parallel()
	attentionIDs := func(turns []schema.Turn) map[string]int {
		counts := map[string]int{}
		for _, turn := range turns {
			if turn.AttentionID != "" {
				counts[turn.AttentionID]++
			}
		}
		return counts
	}

	// The transcript a busy-settled presentation leaves: the report consumed
	// for a start that never presented, and the reopen's fresh row carrying
	// the same content.
	reopened := "attn_report/reopened/2"
	history := ResumeHistory([]transcript.Entry{
		attentionHistoryRow("attn_report", "the report content"),
		attentionConsumedMarker("attn_report", 2),
		attentionHistoryRow(reopened, "the report content"),
	})
	counts := attentionIDs(history)
	if counts["attn_report"] != 0 || counts[reopened] != 1 {
		t.Fatalf("resumed history attention ids = %v, want the superseded source gone and its reopened copy alone", counts)
	}

	// A consumed row no reopen has superseded keeps its turn: the resident
	// view keeps it too, and its generation still owes the presentation.
	history = ResumeHistory([]transcript.Entry{
		attentionHistoryRow("attn_owed", "still owed"),
		attentionConsumedMarker("attn_owed", 2),
	})
	if counts = attentionIDs(history); counts["attn_owed"] != 1 {
		t.Fatalf("resumed history attention ids = %v, want the unsuperseded consumed row kept", counts)
	}

	// A chained reopen supersedes every ancestor: each consumed link's own
	// reopen row exists, so only the deepest re-delivery stays.
	grandchild := conversation.ReopenID(reopened, 2)
	history = ResumeHistory([]transcript.Entry{
		attentionHistoryRow("attn_report", "the report content"),
		attentionConsumedMarker("attn_report", 2),
		attentionHistoryRow(reopened, "the report content"),
		attentionConsumedMarker(reopened, 2),
		attentionHistoryRow(grandchild, "the report content"),
	})
	counts = attentionIDs(history)
	if counts["attn_report"] != 0 || counts[reopened] != 0 || counts[grandchild] != 1 {
		t.Fatalf("resumed history attention ids = %v, want only the chained reopen's deepest row", counts)
	}

	// A conflicting resolution invalidates the ledger. Keep both rows
	// rather than suppressing a report based on a partial fold.
	history = ResumeHistory([]transcript.Entry{
		attentionHistoryRow("attn_report", "report"),
		attentionConsumedMarker("attn_report", 2),
		attentionHistoryRow(reopened, "report"),
		attentionConsumedMarker("attn_report", 3),
	})
	if counts = attentionIDs(history); counts["attn_report"] != 1 || counts[reopened] != 1 {
		t.Fatalf("unverified history attention ids = %v, want both reports", counts)
	}

	history = ResumeHistory([]transcript.Entry{
		attentionHistoryRow("attn_report", "report"),
		attentionConsumedMarker("attn_report", 0),
		attentionHistoryRow("attn_report/reopened/0", "report"),
	})
	if counts = attentionIDs(history); counts["attn_report"] != 1 {
		t.Fatalf("a resolution without a resume claim dropped the source: %v", counts)
	}
}

// The coordinate mappers must count the same turns the history build keeps:
// a superseded attention row that the drop removes shifts every later
// position left, so a reopen marker or a fork boundary after it maps one
// turn too far right unless the index applies the drop's skip rule too.
func TestHistoryIndexCountsSupersededAttentionRowsAsSkipped(t *testing.T) {
	t.Parallel()
	reopenMarker := func(turnID string) transcript.Entry {
		turn := schema.NewTurn(schema.TurnReopen, llm.System("x"))
		turn.TurnID = turnID
		return transcript.Entry{Turn: turn}
	}
	// The superseded row sits before the reopen marker, so the marker's
	// attempt start and any later fork boundary both shift past it.
	reopened := conversation.ReopenID("attn_report", 2)
	entries := []transcript.Entry{
		{Turn: schema.NewTurn(schema.TurnUserInput, llm.User("first"))},
		attentionHistoryRow("attn_report", "the report content"),
		attentionConsumedMarker("attn_report", 2),
		attentionHistoryRow(reopened, "the report content"),
		reopenMarker("t_attempt"),
		{Turn: schema.NewTurn(schema.TurnUserInput, llm.User("after"))},
	}
	all := transcript.EntriesOf(entries)
	resumed := conversation.Resume(all, verifiedAttention(all))
	if got := resumed.Divergence(5); got != 3 {
		t.Fatalf("resumed divergence = %d, want 3 with the superseded source skipped", got)
	}
	if got := resumed.PublicOrdinals(); !slices.Equal(got, []int{0, -1, 2, 3}) {
		t.Fatalf("public ordinals = %v, want hidden resolution and the superseded source's slot preserved", got)
	}
}

func TestDelegateAttentionResolutionTurn(t *testing.T) {
	t.Parallel()
	turn := delegateAttentionResolutionTurn("attn_1", attentionfold.Consumed)
	if turn.Kind != schema.TurnAttentionResolution {
		t.Fatalf("kind = %q, want %q", turn.Kind, schema.TurnAttentionResolution)
	}
	if turn.AttentionResolution == nil || turn.AttentionResolution.AttentionID != "attn_1" || turn.AttentionResolution.Disposition != "consumed" {
		t.Fatalf("resolution = %+v", turn.AttentionResolution)
	}
	if turn.AttentionResolution.ResumeGeneration != 0 {
		t.Errorf("resume generation = %d, want 0", turn.AttentionResolution.ResumeGeneration)
	}
}

func TestDelegateAttentionResolutionTurnForGeneration(t *testing.T) {
	t.Parallel()
	turn := delegateAttentionResolutionTurnForGeneration("attn_1", attentionfold.Consumed, 42)
	if turn.AttentionResolution == nil || turn.AttentionResolution.ResumeGeneration != 42 {
		t.Fatalf("resume generation = %d, want 42", turn.AttentionResolution.ResumeGeneration)
	}
}

func TestAttentionTransparentRecentCutoff(t *testing.T) {
	t.Parallel()
	// preserveRecent <= 0 -> returns full length.
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
	}
	cutoff, ok := contextmgr.FoldablePrefix(history, 0)
	if !ok || cutoff != 1 {
		t.Fatalf("cutoff=%d ok=%v, want 1 true for preserveRecent<=0", cutoff, ok)
	}
	// Empty history with preserveRecent > 0.
	cutoff, ok = contextmgr.FoldablePrefix(nil, 5)
	if ok || cutoff != 0 {
		t.Fatalf("cutoff=%d ok=%v, want 0 false for empty history", cutoff, ok)
	}
	// History with resolution turns interspersed.
	resTurn := delegateAttentionResolutionTurn("attn_1", attentionfold.Consumed)
	history = []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("first")),
		resTurn,
		schema.NewTurn(schema.TurnAssistant, llm.User("second")),
	}
	// preserveRecent=1: find the cutoff before the last 1 visible turn.
	// History: [user(0), res(1), assistant(2)]. Walking backward, assistant
	// is the 1st visible turn. The function returns the index of the first
	// visible turn (2), so the cutoff is at 2 (everything before it is
	// transparent to resolution filtering).
	cutoff, ok = contextmgr.FoldablePrefix(history, 1)
	if !ok {
		t.Fatalf("expected ok=true, got cutoff=%d", cutoff)
	}
	if cutoff != 2 {
		t.Errorf("cutoff = %d, want 2", cutoff)
	}
	// preserveRecent=2: need both visible turns. The 2nd visible turn is
	// at index 0. Walking from i-1=-1 finds nothing, so returns (0, false).
	cutoff, ok = contextmgr.FoldablePrefix(history, 2)
	if ok || cutoff != 0 {
		t.Fatalf("cutoff=%d ok=%v, want 0 false for preserveRecent=2 (nothing before index 0)", cutoff, ok)
	}
}

// appendBulkHistory grows w by pairs of assistant and tool-result turns until
// the file holds at least minBytes of history, the shape a long root session's
// transcript takes.
func appendBulkHistory(tb testing.TB, w *transcript.Writer, minBytes int) {
	tb.Helper()
	assistant := strings.Repeat("a", 2*1024)
	output := strings.Repeat("o", 20*1024)
	written := 0
	for index := 0; written < minBytes; index++ {
		callID := fmt.Sprintf("call-%d", index)
		batch := []schema.Turn{
			schema.NewTurn(schema.TurnAssistant, llm.Assistant(assistant)),
			schema.NewTurn(schema.TurnToolResults, llm.ToolResultNamed(callID, "read_file", output, false)),
		}
		for _, turn := range batch {
			if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
				tb.Fatalf("append bulk history: %v", err)
			}
		}
		written += len(assistant) + len(output)
	}
}

// deliverAndConsumeRootAttention runs one delegate report's whole attention
// lifecycle on root: the durable append, the wake arm, and the consumed
// resolution.
func deliverAndConsumeRootAttention(tb testing.TB, root *Session, attentionID string) {
	tb.Helper()
	if _, err := root.appendDelegateNotificationDurably(attentionID, "<delegate-notification>done</delegate-notification>"); err != nil {
		tb.Fatalf("append %s: %v", attentionID, err)
	}
	if err := root.armDelegateAttention(attentionID); err != nil {
		tb.Fatalf("arm %s: %v", attentionID, err)
	}
	if err := root.resolveAttentionDurably([]string{attentionID}, attentionfold.Consumed); err != nil {
		tb.Fatalf("resolve %s: %v", attentionID, err)
	}
}

// BenchmarkRootDelegateAttentionDelivery measures one delegate report's whole
// attention lifecycle on a root whose transcript already holds ~95 MB of
// history: the durable append (check and verify), the wake arm, and the
// consumed resolution (check and verify). One delivery runs before the timer,
// so the loop measures a session that has already read its transcript once.
func BenchmarkRootDelegateAttentionDelivery(b *testing.B) {
	stateDir := b.TempDir()
	root, err := NewSession(benchClient(), provider.NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(b.TempDir()), SessionConfig{
		MaxSubagentDepth: 1,
		StateDir:         stateDir,
	})
	if err != nil {
		b.Fatalf("NewSession: %v", err)
	}
	b.Cleanup(root.Close)
	appendBulkHistory(b, root.attachedTranscript(), 95<<20)
	delivery := 0
	deliver := func() {
		delivery++
		deliverAndConsumeRootAttention(b, root, fmt.Sprintf("delegate:dlg_bench/delivery/%d", delivery))
	}
	deliver()
	for b.Loop() {
		deliver()
	}
}

// A delivery must not re-decode the receiver's whole transcript. The probe is
// an in-place rewrite of the first history entry, far from the tail, that
// keeps the file's identity and length: any read that decodes the transcript
// from byte zero fails on it, while a fold that resumes from where the last
// one stopped never looks at those bytes again.
func TestRootDelegateAttentionDeliveryDoesNotRedecodeTranscriptPrefix(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	root := newSession(t,
		withDir(stateDir),
		withConfig(SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}),
	)
	appendBulkHistory(t, root.attachedTranscript(), 256<<10)
	deliverAndConsumeRootAttention(t, root, "delegate:dlg_prefix/delivery/1")

	corruptAttentionPrefix(t, transcriptPath(stateDir, root.ID()), root.ID(), root.attachedTranscript())

	deliverAndConsumeRootAttention(t, root, "delegate:dlg_prefix/delivery/2")
}

func corruptAttentionPrefix(t *testing.T, path, sessionID string, w *transcript.Writer) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	firstEntry := int64(bytes.IndexByte(raw, '\n') + 1)
	file, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("X"), firstEntry); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	// Grow the file so the cursor sees a real append. An unchanged length
	// with a new change identity instead requires a full refold.
	if _, err := w.Record(schema.NewTurn(schema.TurnAssistant, llm.Assistant("next")), transcript.RecordOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := attentionfold.Read(path, sessionID); err == nil {
		t.Fatal("a full fold decoded the rewritten first entry; the probe proves nothing")
	}
}

func newResolutionWriter(t *testing.T) (string, string, *transcript.Writer) {
	t.Helper()
	const sessionID = "attention-resolution"
	path := transcriptPath(t.TempDir(), sessionID)
	writer, err := transcript.NewWriter(path, transcript.Header{SessionID: sessionID})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	return path, sessionID, writer
}

func recordAttention(t *testing.T, w *transcript.Writer, id, text string) {
	t.Helper()
	turn := delivery.AttentionTurn(id, llm.User(text), time.Unix(1700000000, 0))
	if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		t.Fatal(err)
	}
}

func newRecordedResolutionWriter(t *testing.T) (string, string, *transcript.Writer) {
	t.Helper()
	path, sessionID, writer := newResolutionWriter(t)
	recordAttention(t, writer, "delegate:a", "alpha")
	return path, sessionID, writer
}

// A resolution writer must leave the cursor's fold unchanged. The verify read
// must decide from the file alone, so a write to another transcript cannot
// resolve this transcript's attention.
func TestDelegateAttentionFoldCursorIgnoresChangesToAReturnedFold(t *testing.T) {
	path, sessionID, writer := newRecordedResolutionWriter(t)
	_, _, elsewhere := newResolutionWriter(t)
	var cursor attentionfold.Cursor
	verify := func() attentionfold.Fold {
		t.Helper()
		got, err := cursor.Read(path, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		want, err := attentionfold.Read(path, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("cursor fold\n%#v\nfull fold\n%#v", got, want)
		}
		return got
	}
	fold := verify()
	if err := appendDelegateAttentionResolutions(elsewhere, transcript.PlaceDelivery, "", fold, []string{"delegate:a"}, attentionfold.Consumed, 0); err != nil {
		t.Fatal(err)
	}
	verified := verify()
	if _, resolved := verified.Resolutions["delegate:a"]; resolved {
		t.Fatal("verify read reports a resolution this transcript never recorded")
	}
	recordAttention(t, writer, "delegate:b", "bravo")
	verify()
}

// An ID repeated within one resolution call is appended once.
func TestAppendDelegateAttentionResolutionsAppendsARepeatedIDOnce(t *testing.T) {
	path, sessionID, writer := newRecordedResolutionWriter(t)
	fold, err := attentionfold.Read(path, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	if err := appendDelegateAttentionResolutions(writer, transcript.PlaceAsync, "", fold, []string{"delegate:a", "delegate:a"}, attentionfold.Consumed, 0); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// One header, one steering entry, one resolution.
	if lines := bytes.Count(raw, []byte("\n")); lines != 3 {
		t.Fatalf("transcript has %d lines, want 3:\n%s", lines, raw)
	}
}

// newAttentionRestoreFixture seeds a root transcript with turns, saves its
// metadata, and restores the session with restoreCfg.
func newAttentionRestoreFixture(t *testing.T, restoreCfg RestoreSessionConfig, turns ...schema.Turn) (*Session, string, string) {
	t.Helper()
	stateDir := t.TempDir()
	rootID := identifier.MustNewSessionID()
	meta := schema.SessionMeta{ID: rootID, ProfileID: "openai", Model: "gpt-5.2"}
	transcripttest.SeedTranscript(t, stateDir, meta, turns...)
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("save root metadata: %v", err)
	}
	restoreCfg.StateDir = stateDir
	restored, err := RestoreSessionFromMetaWithConfig(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(stateDir), meta, restoreCfg)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	return restored, stateDir, rootID
}

// rearmFixtureSessionWithConfig restores, with restoreCfg, a root session
// whose transcript carries one unresolved and one consumed delegate
// attention, and returns the restored session plus the durable pending id the
// fold must re-arm. The fixture supplies StateDir.
func rearmFixtureSessionWithConfig(t *testing.T, restoreCfg RestoreSessionConfig, prefix ...schema.Turn) (*Session, string) {
	t.Helper()
	const pendingID = "delegate:dlg_rearm/delivery/1"
	const consumedID = "delegate:dlg_rearm/delivery/2"
	pending := schema.NewTurn(schema.TurnSteering, llm.User(`<delegate-notification delegate_id="dlg_rearm">stay pending</delegate-notification>`))
	pending.AttentionID = pendingID
	pending.StableTurnID = delivery.NewQueueEntryID()
	consumed := schema.NewTurn(schema.TurnSteering, llm.User(`<delegate-notification delegate_id="dlg_rearm">already resolved</delegate-notification>`))
	consumed.AttentionID = consumedID
	consumed.StableTurnID = delivery.NewQueueEntryID()
	resolution := schema.NewTurn(schema.TurnAttentionResolution, llm.User(""))
	resolution.AttentionResolution = &schema.AttentionResolutionInfo{
		AttentionID:      consumedID,
		Disposition:      string(attentionfold.Consumed),
		ResumeGeneration: 0,
	}
	restored, _, _ := newAttentionRestoreFixture(t, restoreCfg, append(prefix, pending, consumed, resolution)...)
	return restored, pendingID
}

// TestRootDelegateAttention_RestoreRearmFoldsTheRetainedEntries proves the
// restore-path rearm took the entries branch (not the file read): the seam
// captures the entry list restore passed to the fold, and that list must be
// the same final entry list stored on disk.
func TestRootDelegateAttention_RestoreRearmFoldsTheRetainedEntries(t *testing.T) {
	var foldedEntries []transcript.Entry
	restoreCfg := RestoreSessionConfig{}
	restoreCfg.testOnly.delegateAttentionFoldEntries = func(restored *transcript.Entries) (attentionfold.Fold, error) {
		entries := restored.Retained()
		foldedEntries = entries
		return attentionfold.FromEntries(entries)
	}
	restored, pendingID := rearmFixtureSessionWithConfig(t, restoreCfg)
	defer restored.Close()

	if foldedEntries == nil {
		t.Fatal("restore rearm never took the entries fold branch")
	}
	onDisk, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(restored.stateDir, restored.id), "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	retained := onDisk.Entries
	if len(foldedEntries) != len(retained) {
		t.Fatalf("entries passed to the fold = %d, on-disk entries = %d; the rearm must fold the same final list on disk", len(foldedEntries), len(retained))
	}
	for i := range foldedEntries {
		if foldedEntries[i].Turn.StableTurnID != retained[i].Turn.StableTurnID {
			t.Fatalf("folded entry %d stable turn = %q, want the retained %q", i, foldedEntries[i].Turn.StableTurnID, retained[i].Turn.StableTurnID)
		}
	}
	fold, err := attentionfold.FromEntries(foldedEntries)
	if err != nil {
		t.Fatalf("fold captured entries: %v", err)
	}
	if got := fold.PendingIDs(); !reflect.DeepEqual(got, []string{pendingID}) {
		t.Fatalf("pending from the captured entries = %#v, want exactly the unresolved attention", got)
	}
}

// TestRootDelegateAttention_RearmFromTranscriptDoesNotOpenTheFile proves the
// restore-path rearm folds the in-memory entries restore already decoded: the
// transcript file is REMOVED before the rearm runs, so a fold that re-opened
// it would find nothing (the file form treats a missing transcript as an
// empty fold) and the pending attention would vanish from the wake cache.
func TestRootDelegateAttention_RearmFromTranscriptDoesNotOpenTheFile(t *testing.T) {
	var foldedEntries []transcript.Entry
	restoreCfg := RestoreSessionConfig{}
	restoreCfg.testOnly.delegateAttentionFoldEntries = func(restored *transcript.Entries) (attentionfold.Fold, error) {
		entries := restored.Retained()
		foldedEntries = entries
		return attentionfold.FromEntries(entries)
	}
	restoreCfg.testOnly.delegateAttentionReadFold = func(string, string) (attentionfold.Fold, error) {
		t.Fatal("rearm opened the transcript file instead of folding in-memory entries")
		return attentionfold.Fold{}, nil
	}
	restored, pendingID := rearmFixtureSessionWithConfig(t, restoreCfg)
	defer restored.Close()

	if foldedEntries == nil {
		t.Fatal("restore rearm never took the entries fold branch")
	}
	if err := os.Remove(transcriptPath(restored.stateDir, restored.id)); err != nil {
		t.Fatalf("remove transcript to prove in-memory fold: %v", err)
	}
	restored.attentionMu.Lock()
	restored.rootAttentionWake = false
	restored.rootAttentionWakeIDs = nil
	restored.attentionMu.Unlock()
	if err := restored.rearmRootDelegateAttentionFromTranscript(transcript.EntriesOf(foldedEntries)); err != nil {
		t.Fatalf("rearmRootDelegateAttentionFromTranscript after file removal: %v", err)
	}
	restored.attentionMu.Lock()
	woke := restored.rootAttentionWake
	_, hasPending := restored.rootAttentionWakeIDs[pendingID]
	wakeCount := len(restored.rootAttentionWakeIDs)
	restored.attentionMu.Unlock()
	if !woke || !hasPending || wakeCount != 1 {
		t.Fatalf("wake after file removal: woke=%t hasPending=%t count=%d, want woke=true with only %q", woke, hasPending, wakeCount, pendingID)
	}
	fold, err := attentionfold.FromEntries(foldedEntries)
	if err != nil {
		t.Fatalf("fold entries: %v", err)
	}
	if got := fold.PendingIDs(); !reflect.DeepEqual(got, []string{pendingID}) {
		t.Fatalf("pending after file removal = %#v, want exactly the unresolved attention", got)
	}
}

// TestRootDelegateAttention_RearmYieldsSamePendingIDsAsFileFold is the
// differential proof: the entries restore folded must match what the file
// itself folds to, over a fixture with both an open and a resolved attention.
func TestRootDelegateAttention_RearmYieldsSamePendingIDsAsFileFold(t *testing.T) {
	var foldedEntries []transcript.Entry
	restoreCfg := RestoreSessionConfig{}
	restoreCfg.testOnly.delegateAttentionFoldEntries = func(restored *transcript.Entries) (attentionfold.Fold, error) {
		entries := restored.Retained()
		foldedEntries = entries
		return attentionfold.FromEntries(entries)
	}
	restored, pendingID := rearmFixtureSessionWithConfig(t, restoreCfg)
	defer restored.Close()

	if foldedEntries == nil {
		t.Fatal("restore rearm never took the entries fold branch")
	}
	fileFold, err := attentionfold.Read(transcriptPath(restored.stateDir, restored.id), restored.id)
	if err != nil {
		t.Fatalf("read file fold: %v", err)
	}
	entriesFold, err := attentionfold.FromEntries(foldedEntries)
	if err != nil {
		t.Fatalf("fold retained entries: %v", err)
	}
	if want := fileFold.PendingIDs(); !reflect.DeepEqual(entriesFold.PendingIDs(), want) || !reflect.DeepEqual(want, []string{pendingID}) {
		t.Fatalf("pending diverge: file=%#v entries=%#v, want exactly the unresolved attention", fileFold.PendingIDs(), entriesFold.PendingIDs())
	}
}

// TestRestoredSessionRetainsNoDecodedTranscript pins that restore does not keep
// the decoded transcript slice after folding it: once restore returns, the
// entries are collectable while the restored session lives on.
func TestRestoredSessionRetainsNoDecodedTranscript(t *testing.T) {
	var first weak.Pointer[transcript.Entry]
	restoreCfg := RestoreSessionConfig{}
	restoreCfg.testOnly.delegateAttentionFoldEntries = func(restored *transcript.Entries) (attentionfold.Fold, error) {
		entries := restored.Retained()
		if len(entries) > 0 {
			first = weak.Make(&entries[0])
		}
		return attentionfold.FromEntries(entries)
	}
	restored, _ := rearmFixtureSessionWithConfig(t, restoreCfg)
	defer restored.Close()
	if first == (weak.Pointer[transcript.Entry]{}) {
		t.Fatal("restore folded no entries")
	}
	runtime.GC()
	if first.Value() != nil {
		t.Fatal("the restored session still references its decoded transcript entries")
	}
	runtime.KeepAlive(restored)
}

// A resumed session's first attention read continues from the fold restore
// made. Reading the transcript again from its start would decode the whole
// session a second time on its first turn.
func TestRestoredSessionResumesItsAttentionFold(t *testing.T) {
	// Put the probe outside the tail the cursor checks before resuming.
	prefix := schema.NewTurn(schema.TurnUserInput, llm.User(strings.Repeat("p", 8192)))
	restored, pendingID := rearmFixtureSessionWithConfig(t, RestoreSessionConfig{}, prefix)
	defer restored.Close()
	path := transcriptPath(restored.stateDir, restored.id)

	restored.attentionMu.Lock()
	defer restored.attentionMu.Unlock()
	want, err := attentionfold.Read(path, restored.id)
	if err != nil {
		t.Fatal(err)
	}
	corruptAttentionPrefix(t, path, restored.id, restored.attachedTranscript())
	got, err := restored.attentionFoldCursor.Read(path, restored.id)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(want.PendingIDs(), []string{pendingID}) || !reflect.DeepEqual(got, want) {
		t.Fatalf("resumed fold = %+v, want the file's fold %+v", got, want)
	}
}

// Restore holds every entry of the transcript at once, so it must scan with the
// release of superseded payloads in place.
func TestRestoreHoldsNoSupersededPayloads(t *testing.T) {
	var replies []string
	restoreCfg := RestoreSessionConfig{}
	restoreCfg.testOnly.delegateAttentionFoldEntries = func(restored *transcript.Entries) (attentionfold.Fold, error) {
		for _, entry := range restored.All() {
			if entry.Turn.Kind == schema.TurnAssistant {
				replies = append(replies, entry.Turn.Message.Text())
			}
		}
		return attentionfold.Extend(attentionfold.New(), restored.All())
	}
	restored, _, _ := newAttentionRestoreFixture(t, restoreCfg,
		schema.NewTurn(schema.TurnUserInput, llm.User("question")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("superseded")),
		schema.NewTurn(schema.TurnSummary, llm.User("summary")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("current")),
	)
	defer restored.Close()
	if want := []string{"", "current"}; !slices.Equal(replies, want) {
		t.Fatalf("assistant text restore holds = %q, want %q", replies, want)
	}
}

// A crash leaves its execution open, and restore records the close. The steps
// after that must see it without the superseded entries coming back at full
// size, which on a long session is most of the file.
func TestRestoreAfterACrashReadsOnlyWhatItAppended(t *testing.T) {
	open := schema.NewTurn(schema.TurnUserInput, llm.User("go"))
	open.Format, open.TurnID, open.TurnKind = schema.TurnFormatIdentity, "turn_crashed", schema.TurnSpanExecution
	var folded *transcript.Entries
	cfg := RestoreSessionConfig{}
	cfg.testOnly.delegateAttentionFoldEntries = func(entries *transcript.Entries) (attentionfold.Fold, error) {
		folded = entries
		return attentionfold.Extend(attentionfold.New(), entries.All())
	}
	restored, stateDir, rootID := newAttentionRestoreFixture(t, cfg,
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("superseded text")),
		schema.NewTurn(schema.TurnCheckpoint, llm.User("checkpoint")),
		open,
	)
	defer restored.Close()

	onDisk, err := transcriptview.ReadTranscriptFull(context.Background(), transcriptPath(stateDir, rootID), stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if folded.Len() < 4 || folded.Len() != len(onDisk.Entries) {
		t.Fatalf("restore folded %d entries, the file holds %d", folded.Len(), len(onDisk.Entries))
	}
	for i, entry := range folded.All() {
		if want := onDisk.Entries[i]; entry.Seq != want.Seq || entry.Turn.Kind != want.Turn.Kind {
			t.Errorf("entry %d = %d %s, want %d %s", i, entry.Seq, entry.Turn.Kind, want.Seq, want.Turn.Kind)
		}
	}
	if transcript.ExecutionTurns(folded.All())["turn_crashed"] {
		t.Error("the crashed execution is still open in the entries later restore steps read")
	}
	if content := folded.At(0).Turn.Message.Content; len(content) != 0 {
		t.Errorf("a superseded entry came back with its message: %+v", content)
	}
}

// A resumed session holds its transcript writer open while the bootstrap's
// cold delegate-attention appends open and close their own writers on the same
// file. The session's later appends — durable and buffered — must continue the
// one sequence and land after the cold records, not reuse the sequence it
// counted at open or write over them.
func TestColdAttentionAppendWhileSessionWriterOpenKeepsOneSequence(t *testing.T) {
	stateDir := t.TempDir()
	const sessionID = "shared-writer"
	path := transcriptPath(stateDir, sessionID)
	transcripttest.SeedTranscript(t, stateDir, schema.SessionMeta{ID: sessionID},
		schema.NewTurn(schema.TurnSteering, llm.User("before resume")))

	sessionWriter, _, err := transcript.OpenWriterForSession(path, sessionID)
	if err != nil {
		t.Fatalf("open session writer: %v", err)
	}
	defer sessionWriter.Close() //nolint:errcheck // assertion fixture

	for _, attentionID := range []string{"shell:one", "shell:two"} {
		appended, err := delivery.AppendColdNotification(path, sessionID, attentionID, "cold "+attentionID, time.Unix(100, 0), transcript.OpenWriterForSession)
		if err != nil || !appended {
			t.Fatalf("cold append %s = (%v, %v), want (true, nil)", attentionID, appended, err)
		}
	}
	if _, err := sessionWriter.Record(schema.NewTurn(schema.TurnSteering, llm.User("session durable")), transcript.RecordOptions{Door: transcript.DoorDurable}); err != nil {
		t.Fatalf("session Record(DoorDurable): %v", err)
	}
	if _, err := sessionWriter.Record(schema.NewTurn(schema.TurnSteering, llm.User("session buffered")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("session Record(DoorBuffered): %v", err)
	}

	entries := readAttentionTranscriptEntries(t, path)
	if len(entries) != 5 {
		t.Fatalf("transcript holds %d entries, want 5", len(entries))
	}
	for i, entry := range entries {
		if entry.Seq != i {
			t.Fatalf("entry %d in file order has seq %d, want %d", i, entry.Seq, i)
		}
	}
	fold, err := attentionfold.Read(path, sessionID)
	if err != nil {
		t.Fatalf("fold attention: %v", err)
	}
	for _, attentionID := range []string{"shell:one", "shell:two"} {
		if _, ok := fold.Content[attentionID]; !ok {
			t.Fatalf("cold attention %s is missing from the transcript", attentionID)
		}
	}
}

// The livelock this file pins was reported against a live session: once its
// provider started returning 401, the session ran turn after turn of
// identical failures (turns 1414-1479 in the report, one per paced-retry
// firing), and the Stop button could not end it. Root cause: a failed
// root-delegate-attention notification turn keeps its transcript-owned IDs
// pending and re-arms scheduleRootAttentionRetryLocked
// (finishRootDelegateAttentionTurn in session_attention.go), which doubles
// up to a maximum delay and then fires forever — and the interrupt path
// parks the queue and the steering rail but nothing reaches the attention
// rail, so every firing starts a fresh notification turn the user already
// asked to stop. Each firing is a full turn on the wire, which is what kept
// stealing the input panel's focus.
//
// The fix contract these tests pin, in order:
//
//  1. A PERMANENT provider failure (401) must not re-arm the paced retry.
//     The IDs stay pending and cached — deferred, not dropped — and ride
//     the next genuine wake: a user message, a fresh delegate event,
//     re-engagement after a Stop. A cancelled or user-aborted turn keeps
//     the retry (roundWasCancelled; the retirement family pins the
//     cancelled case); a Stop's own park is what keeps a stopped session
//     stopped.
//  2. A TRANSIENT failure keeps the paced retry. That retry is the delivery
//     guarantee for attention, and the permanent rule must not eat it.
//  3. A Stop parks the attention rail exactly as it parks the queue and the
//     steering: the paced retry cancels, a fresh arm caches its ID without
//     waking the session, a straggler wake stands down without a model turn,
//     and re-engagement (turn/start) re-arms the deferred IDs.
//  4. The park survives the restart the holds it mirrors survive: restore
//     seeds it from the durable holds, so a restarted daemon cannot re-arm
//     pending attention over a queue its user parked.
//  5. Parked is a projection of the durable holds, read at evaluation time:
//     no in-memory copy of the park can disagree with what the user stopped,
//     and a Stop's deferred attention is not autonomous work — the wire
//     state reads idle while it waits for re-engagement.
//
// The tests drive the real durable arm path (appendDelegateNotificationDurably
// + armDelegateAttention), the real turn path (ProcessInputKind with
// EntryNotification), the real interrupt path (InterruptClientMutation), and
// the real restore path (RestoreSessionFromMetaWithConfig), with only the
// LLM boundary scripted.

// newAttentionLivelockSession builds a session whose "openai" provider fails
// every stream with streamErr, on a fake clock, with a counted notify func.
// It returns the adapter so a test can count model calls. No serve loop is
// started: turns are driven by hand, so nothing runs behind the test's back.
func newAttentionLivelockSession(t *testing.T, streamErr error) (*Session, *agenttest.FakeClock, *atomic.Int64, *streamingAdapter) {
	t.Helper()
	return newAttentionLivelockSessionIn(t, t.TempDir(), streamErr)
}

// newAttentionLivelockSessionIn is newAttentionLivelockSession on a
// caller-owned state directory, for a test that restarts from the same state.
func newAttentionLivelockSessionIn(t *testing.T, dir string, streamErr error) (*Session, *agenttest.FakeClock, *atomic.Int64, *streamingAdapter) {
	t.Helper()
	adapter := &streamingAdapter{name: "openai", streamErr: streamErr}
	sess, clk, notifies := newAttentionSessionWithAdapter(t, dir, adapter)
	return sess, clk, notifies, adapter
}

// newAttentionSessionWithAdapter is the livelock session environment around a
// caller-supplied scripted provider: fake clock, transport retries disabled,
// and a counted notify func. No serve loop is started.
func newAttentionSessionWithAdapter(t *testing.T, dir string, adapter llm.ProviderAdapter) (*Session, *agenttest.FakeClock, *atomic.Int64) {
	t.Helper()
	c := llm.NewClient()
	c.Register(adapter)
	// MaxRetries 0 keeps the transport's own retry out of the picture: what
	// these tests measure is the attention rail's paced retry, not the
	// provider retry chain beneath it.
	policy := llm.RetryPolicy{MaxRetries: 0}
	clk := agenttest.NewFakeClock()
	sess := newSession(t, withClient(c), withDir(dir), withConfig(SessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &policy,
		clock:          clk,
	}))
	var notifies atomic.Int64
	sess.SetNotifyFunc(func() { notifies.Add(1) })
	return sess, clk, &notifies
}

// armOneRootAttention appends a real durable delegate notification and arms
// it, the way a child delegate's terminal notification does.
func armOneRootAttention(t *testing.T, s *Session, delegateID, attentionID string) {
	t.Helper()
	content := "<delegate-notification delegate_id=\"" + delegateID + "\">terminal_error</delegate-notification>"
	if _, err := s.appendDelegateNotificationDurably(attentionID, content); err != nil {
		t.Fatalf("append attention %s: %v", attentionID, err)
	}
	if err := s.armDelegateAttention(attentionID); err != nil {
		t.Fatalf("arm attention %s: %v", attentionID, err)
	}
}

// stopAttentionSession submits a Stop client mutation to s.
func stopAttentionSession(t *testing.T, s *Session, clientMutationID, failure string) {
	t.Helper()
	if _, err := s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: clientMutationID,
	}, func() {}); err != nil {
		t.Fatalf("%s: %v", failure, err)
	}
}

// queueAttentionBehindStop prepares an unserved attention session for a Stop.
// Without a serve loop its turns run unnamed and nothing claims the parked
// queue behind the test's back; the events channel still needs a consumer, so
// drain by hand. The queued message is what makes an idle-but-pending session
// report processing, so the Stop is accepted (the shape pinned by
// TestStopIsHonestAboutAQueuedMessage).
func queueAttentionBehindStop(t *testing.T, s *Session) {
	t.Helper()
	drainSessionEvents(s)
	queueOneMutation(t, s, "queue-behind-stop", "please still run me")
}

// reEngageAttentionSession starts a turn that releases a parked attention rail.
func reEngageAttentionSession(t *testing.T, s *Session, clientMutationID, failure string) {
	t.Helper()
	if _, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: clientMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "the user re-engages"}},
	}); err != nil {
		t.Fatalf("%s: %v", failure, err)
	}
}

// attentionRailState snapshots the wake flag, the paced retry's armed flag,
// and the cached pending ID count under one lock acquisition.
func attentionRailState(s *Session) (wake, retryActive bool, pending int) {
	s.attentionMu.Lock()
	defer s.attentionMu.Unlock()
	return s.rootAttentionWake, s.rootAttentionRetry.Active(), len(s.rootAttentionWakeIDs)
}

// transientAttentionFailure is the provider failure the livelock retry cases
// recover from.
func transientAttentionFailure() error {
	return llm.ErrorFromHTTPStatus("openai", 503, "upstream unavailable", nil, nil)
}

// unauthorizedAttentionFailure is the permanent provider failure that must
// stop the paced retry.
func unauthorizedAttentionFailure() error {
	return llm.ErrorFromHTTPStatus("openai", 401, "unauthorized", nil, nil)
}

// stopParkedRootAttention queues a message, arms attention, and accepts a Stop.
func stopParkedRootAttention(t *testing.T, s *Session, delegateID, stopID, failure string) {
	t.Helper()
	queueAttentionBehindStop(t, s)
	armOneRootAttention(t, s, delegateID, "delegate:"+delegateID+"/delivery/1")
	stopAttentionSession(t, s, stopID, failure)
}

// A permanent provider failure must not re-arm the paced retry. A 401 cannot
// be retried into success; every firing runs another doomed turn that
// steals focus and burns quota, and nothing ever gives up. The pending IDs
// stay cached for the next genuine wake.
func TestRootAttentionPermanentFailureDoesNotReArmThePacedRetry(t *testing.T) {
	s, clk, notifies, _ := newAttentionLivelockSession(t, unauthorizedAttentionFailure())
	serveSession(t, s)

	armOneRootAttention(t, s, "dlg_401", "delegate:dlg_401/delivery/1")
	baseline := notifies.Load()

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the 401 notification turn unexpectedly succeeded")
	}

	// The turn consumed the wake; a permanent failure must leave the paced
	// retry disarmed too.
	wake, retryActive, pending := attentionRailState(s)
	if retryActive {
		t.Fatal("a permanent 401 left the paced retry armed; it can never succeed, and every firing runs another doomed turn")
	}
	if wake {
		t.Fatal("a permanent 401 re-armed the attention wake")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids = %d, want 1 (deferred, not dropped)", pending)
	}

	// Nothing fires later either: advancing far past the retry's ceiling
	// must not produce another wake.
	clk.Advance(3 * backoff.MaxDelay)
	clk.Drain()
	wake, retryActive, pending = attentionRailState(s)
	if retryActive {
		t.Fatal("the paced retry rearmed itself after a permanent failure")
	}
	if wake {
		t.Fatal("a timer fired after a permanent failure and re-armed the attention wake")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after advancing = %d, want 1", pending)
	}
	if got := notifies.Load(); got != baseline {
		t.Fatalf("notifies after a permanent failure = %d, want the baseline %d (no retry wake may fire)", got, baseline)
	}
}

// A transient provider failure keeps the paced retry: that retry is the
// delivery guarantee for attention — the item stays pending and the rail asks
// for another wake. This pins the blast radius of the permanent-failure rule.
func TestRootAttentionTransientFailureKeepsThePacedRetry(t *testing.T) {
	s, clk, notifies, _ := newAttentionLivelockSession(t, transientAttentionFailure())
	serveSession(t, s)

	armOneRootAttention(t, s, "dlg_503", "delegate:dlg_503/delivery/1")
	baseline := notifies.Load()

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the 503 notification turn unexpectedly succeeded")
	}

	_, retryActive, pending := attentionRailState(s)
	if !retryActive {
		t.Fatal("a transient 503 did not arm the paced retry; the delivery guarantee for transient failures regressed")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids = %d, want 1", pending)
	}

	// The retry fires and asks for another wake.
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	wake, retryActive, pending := attentionRailState(s)
	if retryActive {
		t.Fatal("the paced retry is still armed after firing; it double-fires")
	}
	if !wake {
		t.Fatal("the paced retry fired without setting the attention wake")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after the retry fired = %d, want 1", pending)
	}
	if got := notifies.Load(); got == baseline {
		t.Fatal("the paced retry fired without asking for another wake; the delivery is stranded")
	}
}

// A permanent failure pauses the rail. A fresh delegate event re-arms delivery;
// if that attempt then fails transiently, the paced retry owns the next wake.
// That retry moves the session without the user, so the session must read
// Working during the backoff, then deliver when the provider recovers.
func TestRootAttentionTransientRetryAfterAPauseReadsWorking(t *testing.T) {
	adapter := newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, unauthorizedAttentionFailure()
		},
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, transientAttentionFailure()
		},
		func(llm.Request) (llm.Response, error) { return agenttest.FinalResponse("delivered"), nil },
	})
	s, clk, notifies := newAttentionSessionWithAdapter(t, t.TempDir(), adapter)
	defer s.Close()

	armOneRootAttention(t, s, "dlg_pause", "delegate:dlg_pause/delivery/1")
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the 401 notification turn unexpectedly succeeded")
	}
	if got := s.WireState(); got != appwire.ThreadStatusSystemError {
		t.Fatalf("WireState after the permanent failure = %q, want %q", got, appwire.ThreadStatusSystemError)
	}

	armOneRootAttention(t, s, "dlg_fresh", "delegate:dlg_fresh/delivery/1")
	if got := s.WireState(); got != string(SessionProcessing) {
		t.Fatalf("WireState after a fresh delegate event = %q, want %q", got, SessionProcessing)
	}
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the 503 notification turn unexpectedly succeeded")
	}
	wake, retryActive, pending := attentionRailState(s)
	if wake || !retryActive || pending != 2 {
		t.Fatalf("after the transient failure: wake=%t retry=%t pending=%d, want the paced retry with both IDs (false, true, 2)", wake, retryActive, pending)
	}
	if got := s.WireState(); got != string(SessionProcessing) {
		t.Fatalf("WireState during transient retry backoff = %q, want %q: the retry will deliver without the user", got, SessionProcessing)
	}

	before := notifies.Load()
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	if notifies.Load() == before {
		t.Fatal("the paced retry fired without waking the session")
	}
	if _, _, pending := attentionRailState(s); pending != 2 {
		t.Fatalf("pending attention after the retry wake = %d, want 2", pending)
	}
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("delivery turn after the provider recovered: %v", err)
	}
	if s.hasPendingRootDelegateAttention() {
		t.Fatal("the recovered delivery left root attention pending")
	}
	if got := s.WireState(); got != string(SessionIdle) {
		t.Fatalf("WireState after delivery = %q, want idle", got)
	}
}

// A Stop must reach the attention rail the same way it reaches the queue and
// the steering: park it. The paced retry the Stop interrupts cancels, a
// straggler wake stands down without a model turn, a fresh child
// notification caches its ID without waking the session, and the deferred
// IDs re-arm only when the user re-engages.
func TestStopParksRootDelegateAttentionUntilReEngagement(t *testing.T) {
	s, clk, notifies, adapter := newAttentionLivelockSession(t, transientAttentionFailure())
	queueAttentionBehindStop(t, s)

	// The livelock's own state: pending attention plus a transient failure
	// that left the paced retry armed.
	armOneRootAttention(t, s, "dlg_park", "delegate:dlg_park/delivery/1")
	baseline := notifies.Load()
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the 503 notification turn unexpectedly succeeded")
	}
	if _, retryActive, _ := attentionRailState(s); !retryActive {
		t.Fatal("this test is not in the state it means to be: the transient failure did not arm the paced retry")
	}

	// Stop.
	stopAttentionSession(t, s, "stop-while-attention-pending", "stop")

	wake, retryActive, pending := attentionRailState(s)
	if retryActive {
		t.Fatal("the accepted Stop left the paced retry armed; it fires after the fence and starts another turn the user stopped")
	}
	if wake {
		t.Fatal("the accepted Stop left the attention wake set")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after the stop = %d, want 1 (a Stop defers deliveries, it does not drop them)", pending)
	}

	// The cancelled retry's stale firing wakes nothing.
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	wake, _, _ = attentionRailState(s)
	if wake {
		t.Fatal("the cancelled paced retry fired after the Stop and re-armed the attention wake")
	}
	if got := notifies.Load(); got != baseline {
		t.Fatalf("notifies after the Stop = %d, want the baseline %d (nothing may wake a stopped session)", got, baseline)
	}

	// A straggler wake — one already in the notify slot when the Stop
	// landed — stands down rather than running a model turn.
	_, streamCallsBefore := adapter.Counts()
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("straggler EntryNotification while parked: %v", err)
	}
	_, streamCallsAfter := adapter.Counts()
	if streamCallsAfter != streamCallsBefore {
		t.Fatalf("a straggler wake while parked ran %d model call(s) the user stopped", streamCallsAfter-streamCallsBefore)
	}
	wake, _, pending = attentionRailState(s)
	if wake {
		t.Fatal("the straggler wake re-armed the attention rail while parked")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after the straggler = %d, want 1", pending)
	}

	// A fresh child notification caches its ID but may not wake the session.
	armOneRootAttention(t, s, "dlg_park", "delegate:dlg_park/delivery/2")
	wake, _, pending = attentionRailState(s)
	if wake {
		t.Fatal("a fresh delegate notification woke a stopped session")
	}
	if pending != 2 {
		t.Fatalf("pending attention ids after the fresh notification = %d, want 2 (the ID must still be cached)", pending)
	}
	if got := notifies.Load(); got != baseline {
		t.Fatalf("notifies after the fresh notification = %d, want the baseline %d (a stopped session stays asleep)", got, baseline)
	}

	// Re-engagement unparks: turn/start releases the rail the same moment
	// it releases QueueHeld, and the deferred attention re-arms.
	beforeReEngage := notifies.Load()
	reEngageAttentionSession(t, s, "start-after-stop", "turn/start after the stop")
	wake, _, pending = attentionRailState(s)
	if !wake {
		t.Fatal("re-engagement did not re-arm the deferred attention wake; the pending deliveries are stranded")
	}
	if pending != 2 {
		t.Fatalf("pending attention ids after re-engagement = %d, want 2", pending)
	}
	if got := notifies.Load(); got == beforeReEngage {
		t.Fatal("re-engagement re-armed the wake without asking for a notification turn to deliver it")
	}
}

// A user-aborted turn keeps the paced retry for the same reason a cancelled
// one does: the abort is the user stopping the request, not the provider
// refusing it, and the delivery the turn owed is still owed. An AbortError
// with no Canceled cause must not fall into the permanent branch — the
// isAbortError half of roundWasCancelled is what keeps it out.
func TestRootAttentionAbortedTurnKeepsThePacedRetry(t *testing.T) {
	s, clk, _, _ := newAttentionLivelockSession(t, llm.NewAbortError("user aborted the request", nil))
	serveSession(t, s)

	armOneRootAttention(t, s, "dlg_abort", "delegate:dlg_abort/delivery/1")

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the aborted notification turn unexpectedly succeeded")
	}

	_, retryActive, pending := attentionRailState(s)
	if !retryActive {
		t.Fatal("an aborted attention turn did not arm the paced retry; the delivery-liveness chain regressed")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids = %d, want 1", pending)
	}
	clk.Advance(backoff.InitialDelay)
	clk.Drain()
	if _, retryActive, _ = attentionRailState(s); retryActive {
		t.Fatal("the paced retry is still armed after firing")
	}
}

// A Stop retried after the user re-engaged must not re-park the attention
// rail: replay re-runs no accept callback, so the durable QueueHeld a park
// mirrors is already released, and the deferred attention the re-engagement
// just re-armed stays armed.
func TestStopReplayAfterReEngagementDoesNotReparkAttention(t *testing.T) {
	s, _, notifies, _ := newAttentionLivelockSession(t, transientAttentionFailure())
	stopParkedRootAttention(t, s, "dlg_replay", "stop-replayed-late", "stop")

	// Re-engage: turn/start unparks and re-arms the deferred attention.
	reEngageAttentionSession(t, s, "start-after-stop", "turn/start after the stop")
	wake, retryActive, pending := attentionRailState(s)
	if !wake || retryActive || pending != 1 {
		t.Fatalf("re-engagement left wake=%t retry=%t pending=%d; this test is not in the state it means to be", wake, retryActive, pending)
	}
	afterReEngage := notifies.Load()

	// The Stop's client retries it after its response was lost: the store
	// replays the terminal mutation.
	stopAttentionSession(t, s, "stop-replayed-late", "replayed stop")

	wake, retryActive, pending = attentionRailState(s)
	if !wake {
		t.Fatal("the replayed Stop re-parked the attention rail past the user's live engagement; QueueHeld is released, so nothing would re-arm it until the next re-engagement")
	}
	if retryActive {
		t.Fatal("this test is not in the state it means to be: no paced retry should be armed here")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after the replay = %d, want 1", pending)
	}
	if got := notifies.Load(); got != afterReEngage {
		t.Fatalf("notifies after the replay = %d, want %d (the replayed Stop re-parked and re-armed nothing)", got, afterReEngage)
	}
}

// A steer is the user speaking again, so it releases the root attention rail
// a Stop parked and re-arms its deferred deliveries. The holds are the park's
// only storage, so the fresh accept's clear plus this wake is the whole
// release (lifecycle ruling 2026-11-09, issue #191).
func TestSteerReEngagesParkedRootAttention(t *testing.T) {
	t.Parallel()
	s, _, notifies, _ := newAttentionLivelockSession(t, transientAttentionFailure())
	drainSessionEvents(s)

	armOneRootAttention(t, s, "dlg_steer", "delegate:dlg_steer/delivery/1")
	stopAttentionSession(t, s, "stop-over-attention", "stop")
	if !s.rootAttentionRailParked() {
		t.Fatal("precondition: the Stop did not park the attention rail")
	}
	before := notifies.Load()

	if _, err := s.AcceptClientMutationSteer(appwire.TurnSteerParams{
		ClientMutationID: "steer-after-stop",
		Input:            []appwire.InputItem{{Type: "text", Text: "do this instead"}},
	}); err != nil {
		t.Fatalf("steer: %v", err)
	}
	wake, retryActive, pending := attentionRailState(s)
	if !wake || retryActive || pending != 1 {
		t.Fatalf("steer left wake=%t retry=%t pending=%d; the deferred attention must re-arm", wake, retryActive, pending)
	}
	if got := notifies.Load(); got == before {
		t.Fatal("the steer did not notify the deferred attention wake")
	}
}

// A replayed accept must not unpark the rail: replay re-runs no effect
// callback, so it releases no QueueHeld, and a Stop that landed after the
// original application must keep the session silent. A client retrying a
// turn/queue whose response was lost wakes nothing.
func TestReplayedAcceptAfterStopDoesNotWakeTheSession(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, transientAttentionFailure())
	stopParkedRootAttention(t, s, "dlg_replay_accept", "stop-before-replayed-accept", "first stop")

	// Fresh re-engagement: the queue accept unparks and re-arms.
	queueOneMutation(t, s, "q-retry-me", "the user re-engages")
	wake, _, pending := attentionRailState(s)
	if !wake || pending != 1 {
		t.Fatalf("re-engagement left wake=%t pending=%d; this test is not in the state it means to be", wake, pending)
	}

	// A second Stop parks again, now over the re-armed wake.
	stopAttentionSession(t, s, "stop-after-re-engagement", "second stop")
	wake, _, _ = attentionRailState(s)
	if wake {
		t.Fatal("the second stop did not park the re-armed rail; this test is not in the state it means to be")
	}
	// The queue accept's client retries it after its response was lost: the
	// store replays the terminal mutation, and the replayed accept must not
	// unpark.
	queueOneMutation(t, s, "q-retry-me", "the user re-engages")

	wake, _, pending = attentionRailState(s)
	if wake {
		t.Fatal("a replayed accept unparked the attention rail past the Stop that landed after its original application")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after the replayed accept = %d, want 1", pending)
	}
	// The replayed accept may still re-provoke the pending-input wake — a
	// replayed queue accept owes the queue its run (wms7), and the parked
	// claim path declines the nudge. That wake is the queue's business; the
	// attention rail's state is this test's contract, asserted above and
	// below.

	// And the rail still suppresses a fresh arm.
	armOneRootAttention(t, s, "dlg_replay_accept", "delegate:dlg_replay_accept/delivery/2")
	wake, _, pending = attentionRailState(s)
	if wake {
		t.Fatal("a fresh delegate notification woke a session the replay left unparked")
	}
	if pending != 2 {
		t.Fatalf("pending attention ids after the fresh arm = %d, want 2", pending)
	}
}

// A replayed Stop parks while either durable hold its fresh application
// mirrored still stands. Today's re-engagements release QueueHeld and
// SteeringHeld together, so a steering hold outliving its queue hold takes
// the same hand-seeded shape the steering-hold tests use — the guard reads
// both precisely so a future asymmetric release cannot leave a stopped rail
// live.
func TestReplayedStopParksWhileASteeringHoldStands(t *testing.T) {
	s, _, notifies, _ := newAttentionLivelockSession(t, transientAttentionFailure())
	stopParkedRootAttention(t, s, "dlg_steer_hold", "stop-with-a-steer-hold", "stop")

	// Fresh re-engagement releases both holds and unparks.
	reEngageAttentionSession(t, s, "start-after-stop", "turn/start after the stop")
	wake, _, _ := attentionRailState(s)
	if !wake {
		t.Fatal("re-engagement did not re-arm; this test is not in the state it means to be")
	}

	// The asymmetric hold: steering standing, queue released.
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.QueueHeld = false
		snapshot.SteeringHeld = true
		return nil
	}); err != nil {
		t.Fatalf("seed the steering-only hold: %v", err)
	}
	beforeReplay := notifies.Load()

	// The Stop's client retries it: the replay must park against the standing
	// steering hold.
	stopAttentionSession(t, s, "stop-with-a-steer-hold", "replayed stop")

	wake, _, pending := attentionRailState(s)
	if wake {
		t.Fatal("the replayed Stop left the attention rail live beside a standing steering hold it should have parked against")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after the replayed stop = %d, want 1", pending)
	}
	if got := notifies.Load(); got != beforeReplay {
		t.Fatalf("notifies after the replayed stop = %d, want %d (the park asks for no wake)", got, beforeReplay)
	}
}

// A stale watch tick — one whose token died or whose timer was cleared after
// it queued — counts toward the outer gate's raw peek but delivers nothing:
// filterDeliverableJobNotifications drops it. Alone on a parked rail it must
// not phantom-open the gate and run a model turn the user stopped; the
// in-turn stand-down catches what the raw-depth carve-out let through.
func TestStaleWatchTickDoesNotPhantomOpenTheParkedGate(t *testing.T) {
	s, _, _, adapter := newAttentionLivelockSession(t, transientAttentionFailure())
	stopParkedRootAttention(t, s, "dlg_stale_tick", "stop-before-stale-tick", "stop")

	// A watch tick whose timer does not exist: queued raw, dropped by the
	// deliverability filter.
	s.enqueueJobNotification(delivery.JobNotification{
		Kind:    delivery.JobNotificationKindWatch,
		Status:  delivery.JobNotificationEventWatch,
		WatchID: "ghost-timer",
	})

	_, streamCallsBefore := adapter.Counts()
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("stale-tick wake while parked: %v", err)
	}
	_, streamCallsAfter := adapter.Counts()
	if streamCallsAfter != streamCallsBefore {
		t.Fatalf("a stale watch tick phantom-opened the parked gate and ran %d model call(s) the user stopped", streamCallsAfter-streamCallsBefore)
	}
	wake, _, pending := attentionRailState(s)
	if wake {
		t.Fatal("the stale-tick wake re-armed the attention rail while parked")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after the stale tick = %d, want 1", pending)
	}
}

// A wake that carries a REAL job notification still runs while parked — job
// delivery is not the user's to stop — and the parked attention it carries in
// history rides that successful turn: a notification turn resolves its begin
// snapshot, so the attention is delivered, not stranded. The rail itself
// stays parked; only re-engagement unparks.
func TestParkedRailRunsAJobCarryingWakeAndDeliversItsAttention(t *testing.T) {
	dir := t.TempDir()
	s, _, notifies := newAttentionSessionWithAdapter(t, dir, newFakeAdapter("openai", repeatFinalResponse(4, "ok")...))
	queueAttentionBehindStop(t, s)
	armOneRootAttention(t, s, "dlg_job", "delegate:dlg_job/delivery/1")

	stopAttentionSession(t, s, "stop-before-job", "stop")

	// A watch frame with no timer identity is deliverable by construction:
	// the deliverability filter only demands timer liveness for named ticks.
	beforeEnqueue := notifies.Load()
	s.enqueueJobNotificationAndNotify(delivery.JobNotification{
		Kind:   delivery.JobNotificationKindWatch,
		Status: delivery.JobNotificationEventWatch,
		JobID:  "live-watch",
	})
	if got := notifies.Load(); got != beforeEnqueue+1 {
		t.Fatalf("the job notification's enqueue asked for %d wake(s), want exactly one", got-beforeEnqueue)
	}

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("job-carrying wake while parked: %v", err)
	}

	// The turn ran and succeeded, which the consumption proves: a successful
	// notification turn resolves its begin snapshot.
	fold, err := attentionfold.Read(transcriptPath(dir, s.ID()), s.ID())
	if err != nil {
		t.Fatalf("read fold: %v", err)
	}
	if pending := fold.PendingIDs(); len(pending) != 0 {
		t.Fatalf("the job turn left its begin-snapshot attention unresolved: %v", pending)
	}
	wake, retryActive, pending := attentionRailState(s)
	if wake || retryActive || pending != 0 {
		t.Fatalf("after the job turn: wake=%t retry=%t pending=%d, want the attention delivered", wake, retryActive, pending)
	}

	// The rail stays parked: a fresh arm is still cached silently.
	armOneRootAttention(t, s, "dlg_job", "delegate:dlg_job/delivery/2")
	wake, _, pending = attentionRailState(s)
	if wake || pending != 1 {
		t.Fatalf("after the fresh arm on the still-parked rail: wake=%t pending=%d, want cached and silent", wake, pending)
	}
}

// A Stop's parked attention is not live work for a drain: it is deferred to
// re-engagement and must not hold the drain open or keep its rung spinning.
func TestParkedRootAttentionIsNotDrainLive(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, transientAttentionFailure())
	queueAttentionBehindStop(t, s)
	armOneRootAttention(t, s, "dlg_drain_live", "delegate:dlg_drain_live/delivery/1")

	live, err := s.subtreeHasLiveComponent()
	if err != nil {
		t.Fatalf("subtreeHasLiveComponent: %v", err)
	}
	if !live {
		t.Fatal("this test is not in the state it means to be: pending attention should read live before the Stop")
	}

	stopAttentionSession(t, s, "stop-before-drain", "stop")

	live, err = s.subtreeHasLiveComponent()
	if err != nil {
		t.Fatalf("subtreeHasLiveComponent after the stop: %v", err)
	}
	if live {
		t.Fatal("parked attention keeps the drain's liveness read busy; it is deferred to re-engagement and must not hold a drain open")
	}
}

// A Stop's park must survive the restart the holds it mirrors survive.
// Restore rebuilds the wake cache from the transcript fold; when a durable
// hold stands there, the rebuilt rail must come up parked rather than waking
// over a queue the user parked. The old restore armed the wake unconditionally,
// so one transient failure re-armed the paced retry and reproduced the exact
// livelock this series ends — one restart later. The crash-during-Stop
// recovery finalizes the fence but leaves the holds standing, so seeding
// from them covers that path too.
func TestRestartSeedsTheAttentionParkFromTheDurableHolds(t *testing.T) {
	dir := t.TempDir()
	transient := transientAttentionFailure()

	// Session one: pending durable attention plus an accepted Stop.
	s, clk, _, _ := newAttentionLivelockSessionIn(t, dir, transient)
	policy := llm.RetryPolicy{MaxRetries: 0}
	queueAttentionBehindStop(t, s)
	id := s.Meta().ID

	armOneRootAttention(t, s, "dlg_restart", "delegate:dlg_restart/delivery/1")
	stopAttentionSession(t, s, "stop-before-restart", "stop")
	if !s.rootAttentionRailParked() {
		t.Fatal("this test is not in the state it means to be: the accepted Stop left the live rail unparked")
	}
	// The crash: no re-engagement, the process just ends. The holds and the
	// transcript survive it; the in-memory park and wake do not.
	s.Close()

	// Session two: the restart, through the same restore plumbing a daemon
	// restart uses, with the livelock's own transient provider behind it.
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	restoredClient := llm.NewClient()
	adapter := &streamingAdapter{name: "openai", streamErr: transient}
	restoredClient.Register(adapter)
	restored, err := RestoreSessionFromMetaWithConfig(restoredClient, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		StateDir:       dir,
		LLMRetryPolicy: &policy,
		clock:          clk,
	})
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	t.Cleanup(func() { restored.Close() })
	var restoredNotifies atomic.Int64
	restored.SetNotifyFunc(func() { restoredNotifies.Add(1) })
	drainSessionEvents(restored)

	if !restored.rootAttentionRailParked() {
		t.Fatal("the restart lost the Stop's park: restore rebuilt the rail unparked, and the pending attention can re-arm the paced retry over a queue the user parked")
	}
	wake, retryActive, pending := attentionRailState(restored)
	if wake {
		t.Fatal("restore woke the attention rail over a still-held queue")
	}
	if retryActive {
		t.Fatal("restore armed the paced retry")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after restore = %d, want 1 (deferred, not dropped)", pending)
	}

	// A wake that reaches the parked rail stands down without a model turn,
	// exactly as it does live.
	_, streamCallsBefore := adapter.Counts()
	if _, err := restored.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("straggler EntryNotification while parked after restore: %v", err)
	}
	_, streamCallsAfter := adapter.Counts()
	if streamCallsAfter != streamCallsBefore {
		t.Fatalf("a straggler wake while parked after restore ran %d model call(s) the user stopped", streamCallsAfter-streamCallsBefore)
	}
	if wake, _, _ := attentionRailState(restored); wake {
		t.Fatal("the straggler wake re-armed the attention rail while parked after restore")
	}

	// Re-engagement unparks and re-arms the deferred attention, so the
	// restart deferred the delivery rather than dropping it.
	beforeReEngage := restoredNotifies.Load()
	reEngageAttentionSession(t, restored, "start-after-restart", "turn/start after the restart")
	wake, _, pending = attentionRailState(restored)
	if !wake {
		t.Fatal("re-engagement did not re-arm the deferred attention wake after the restart; the pending deliveries are stranded")
	}
	if pending != 1 {
		t.Fatalf("pending attention ids after re-engagement = %d, want 1", pending)
	}
	if got := restoredNotifies.Load(); got == beforeReEngage {
		t.Fatal("re-engagement re-armed the wake without asking for a notification turn to deliver it")
	}
}

// The rail's parked state is not stored beside the wake cache: it is a
// projection of the durable holds, read at evaluation time. Pin the
// projection directly — a hold set through the store alone parks the rail,
// and clearing it through the store alone releases it, with no park or
// unpark call in between. An in-memory flag would stay stale at exactly the
// moments a Stop and a re-engagement race, and the stale copy is what could
// re-open the livelock over a queue the user parked.
func TestAttentionRailParkedIsAProjectionOfTheDurableHolds(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, transientAttentionFailure())
	drainSessionEvents(s)

	if s.rootAttentionRailParked() {
		t.Fatal("a session with no holds must read unparked")
	}
	// The hold arrives through the store only — the way a Stop's admission
	// writes it — with no park call.
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.QueueHeld = true
		return nil
	}); err != nil {
		t.Fatalf("seed the hold: %v", err)
	}
	if !s.rootAttentionRailParked() {
		t.Fatal("a standing durable hold must park the rail with no in-memory park write; a stored flag could disagree with the holds")
	}
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.QueueHeld = false
		return nil
	}); err != nil {
		t.Fatalf("clear the hold: %v", err)
	}
	if s.rootAttentionRailParked() {
		t.Fatal("a released hold must release the rail with no in-memory unpark write")
	}
}

// A Stop-parked rail's deferred attention is not autonomous work: nothing
// idle after the Stop — exactly as a parked queue reads zero for
// pendingQueueDepth — and the busy projection returns with re-engagement.
func TestParkedRootAttentionIsNotAutonomousWork(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, transientAttentionFailure())
	queueAttentionBehindStop(t, s)
	armOneRootAttention(t, s, "dlg_busy", "delegate:dlg_busy/delivery/1")

	if got := s.WireState(); got != string(SessionProcessing) {
		t.Fatalf("this test is not in the state it means to be: pending attention plus a queued message must read busy before the Stop, got %q", got)
	}
	stopAttentionSession(t, s, "stop-before-busy-read", "stop")
	if got := s.WireState(); got != string(SessionIdle) {
		t.Fatalf("a Stop-parked session projects %q; parked attention is deferred to re-engagement and must not read as autonomous work", got)
	}

	// Re-engagement restores the busy projection: the still-pending
	// attention counts as work again once the rail is released.
	reEngageAttentionSession(t, s, "start-after-stop", "turn/start after the stop")
	if got := s.WireState(); got != string(SessionProcessing) {
		t.Fatalf("re-engagement must restore the busy projection, got %q", got)
	}
}

// pausedWarnings serves s, collecting the attention-paused warnings it emits.
// The returned func closes s and waits for its event drain to finish, so the
// warnings it returns are every one the session emitted.
func pausedWarnings(t *testing.T, s *Session) func() []events.WarningData {
	t.Helper()
	var warnings []events.WarningData
	drained := make(chan struct{})
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if warning, ok := ev.Data.(events.WarningData); ok && warning.Code == events.WarningCodeAttentionPaused {
			warnings = append(warnings, warning)
		}
	}, func() { close(drained) })
	return func() []events.WarningData {
		s.Close()
		<-drained
		return warnings
	}
}

// When a permanent provider failure defers the root's pending delegate
// attention (#2329: the paced retry stands down so a dead credential isn't
// hit every 5s), nothing said so: the updates just stopped arriving. The
// session now warns once per deferral, visible at every level, naming the
// provider and how to resume. A second failure in the same episode says
// nothing new.
func TestPermanentFailureDeferringAttentionWarnsOnceWithHowToResume(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, unauthorizedAttentionFailure())
	warnings := pausedWarnings(t, s)

	armOneRootAttention(t, s, "dlg_401", "delegate:dlg_401/delivery/1")
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the 401 notification turn unexpectedly succeeded")
	}
	armOneRootAttention(t, s, "dlg_401b", "delegate:dlg_401b/delivery/1")
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the second 401 notification turn unexpectedly succeeded")
	}

	got := warnings()
	if len(got) != 1 {
		t.Fatalf("paused warnings = %+v, want exactly one for the episode", got)
	}
	if !strings.Contains(got[0].Message, "Sign in to openai, then send a message to continue") {
		t.Fatalf("paused warning = %q, want it to say how to resume", got[0].Message)
	}
}

// The episode ends when a root attention turn delivers: a later permanent
// failure is a new pause, worth saying again.
func TestAttentionPauseWarnsAgainAfterADelivery(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, unauthorizedAttentionFailure())
	warnings := pausedWarnings(t, s)

	armOneRootAttention(t, s, "dlg_a", "delegate:dlg_a/delivery/1")
	_, _ = s.ProcessInputKind(context.Background(), "", nil, EntryNotification)
	// The deferred attention rides a later turn that succeeds (a user's
	// message, say) and resolves.
	if err := s.finishRootDelegateAttentionTurn([]string{"delegate:dlg_a/delivery/1"}, nil); err != nil {
		t.Fatalf("resolve the deferred attention: %v", err)
	}
	armOneRootAttention(t, s, "dlg_b", "delegate:dlg_b/delivery/1")
	_, _ = s.ProcessInputKind(context.Background(), "", nil, EntryNotification)

	if got := warnings(); len(got) != 2 {
		t.Fatalf("paused warnings = %d, want one per deferral episode (2)", len(got))
	}
}

// A model switch is a change that can make the deferred attention
// deliverable, so it re-arms the wake the permanent failure stood down.
func TestModelSwitchResumesAttentionAPermanentFailureDeferred(t *testing.T) {
	s, _, notifies, _ := newAttentionLivelockSession(t, unauthorizedAttentionFailure())
	serveSession(t, s)

	armOneRootAttention(t, s, "dlg_sw", "delegate:dlg_sw/delivery/1")
	_, _ = s.ProcessInputKind(context.Background(), "", nil, EntryNotification)
	if wake, _, pending := attentionRailState(s); wake || pending != 1 {
		t.Fatalf("after the 401: wake=%t pending=%d, want deferred (false, 1)", wake, pending)
	}
	baseline := notifies.Load()

	if err := s.SetModel("", "gpt-5.4"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if wake, _, pending := attentionRailState(s); !wake || pending != 1 {
		t.Fatalf("after a model switch: wake=%t pending=%d, want the deferred attention re-armed (true, 1)", wake, pending)
	}
	if notifies.Load() == baseline {
		t.Fatal("a model switch re-armed the wake without notifying the serve loop")
	}
}

// The pause says what would resume delivery, by the failure's kind.
func TestAttentionPausedMessageSaysHowToResume(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err  error
		want string
	}{
		{llm.ErrorFromHTTPStatus("work", 401, "unauthorized", nil, nil), "work rejected the credential. Sign in to work, then send a message to continue."},
		{llm.ErrorFromHTTPStatus("work", 403, "forbidden", nil, nil), "work refused access. Check your access to work, then send a message to continue."},
		{llm.ErrorFromHTTPStatus("work", 404, "no such model", nil, nil), "work refused the request. Switch models or send a message to continue."},
	}
	for _, tc := range cases {
		if got := rootAttentionPausedMessage(tc.err); !strings.HasSuffix(got, tc.want) {
			t.Errorf("paused message for %v = %q, want it to end %q", tc.err, got, tc.want)
		}
	}
}

// The pause warning names the provider instance (Evener's own configuration)
// and nothing a provider said: its hint is the failure's kind and status. A
// provider's error body can carry anything, so none of it reaches the
// transcript or this line in the daemon log. Not parallel: it swaps the
// default slog handler.
func TestAttentionPausedWarningCarriesNoProviderText(t *testing.T) {
	var logged bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logged, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	const canary = "PROVIDER-BODY-CANARY sk-live-secret"
	s, _, _, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 401, canary, map[string]any{"error": map[string]any{"message": canary}}, nil))
	warnings := pausedWarnings(t, s)

	armOneRootAttention(t, s, "dlg_canary", "delegate:dlg_canary/delivery/1")
	_, _ = s.ProcessInputKind(context.Background(), "", nil, EntryNotification)

	got := warnings()
	if len(got) != 1 {
		t.Fatalf("paused warnings = %+v, want one", got)
	}
	encoded, err := json.Marshal(got[0])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "CANARY") || strings.Contains(string(encoded), "sk-live") {
		t.Fatalf("paused warning carries provider text: %s", encoded)
	}
	if got[0].Hint != "HTTP 401 (authentication)" {
		t.Fatalf("paused warning hint = %q, want the kind and status only", got[0].Hint)
	}
	if strings.Contains(logged.String(), "CANARY") || !strings.Contains(logged.String(), "background updates paused") {
		t.Fatalf("daemon log = %q, want the pause logged without provider text", logged.String())
	}
}

// A spent quota says when it resets, in UTC, since the daemon may run in
// another zone than the person reading.
func TestAttentionPausedMessageNamesTheQuotaResetInUTC(t *testing.T) {
	t.Parallel()
	body := map[string]any{"error": map[string]any{"type": "usage_limit_reached", "message": "The usage limit has been reached", "resets_at": json.Number("1785258150")}}
	err := llm.ErrorFromHTTPStatus("work", 429, "responses.create(stream) failed", body, nil)
	if llm.Kind(err) != llm.KindQuotaExceeded {
		t.Fatalf("fixture kind = %v, want quota exceeded", llm.Kind(err))
	}
	want := "work's usage limit is reached until " + time.Unix(1785258150, 0).UTC().Format("Jan 2 15:04 UTC") + "."
	if got := rootAttentionPausedMessage(err); !strings.Contains(got, want) {
		t.Fatalf("quota message = %q, want it to contain %q", got, want)
	}
}

// Paused root attention must read Failed, not Working, until a fresh wake.
func TestPausedRootAttentionIsNotAutonomousWork(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 429, "responses.create(stream) failed",
		map[string]any{"error": map[string]any{"code": "insufficient_quota", "message": "You exceeded your current quota"}}, nil))
	evs, mu, done := collectEvents(s)

	armOneRootAttention(t, s, "dlg_quota", "delegate:dlg_quota/delivery/1")
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err == nil {
		t.Fatal("the exhausted-quota notification turn unexpectedly succeeded")
	}
	if wake, retryActive, pending := attentionRailState(s); wake || retryActive || pending != 1 {
		t.Fatalf("after the permanent failure: wake=%t retry=%t pending=%d, want deferred attention (false, false, 1)", wake, retryActive, pending)
	}
	if got := s.restingWireState(); got != appwire.ThreadStatusSystemError {
		t.Fatalf("RestingWireState after the paused attention turn = %q, want %q", got, appwire.ThreadStatusSystemError)
	}
	if got := s.WireState(); got != appwire.ThreadStatusSystemError {
		t.Fatalf("WireState after the paused attention turn = %q, want %q: paused attention cannot move the session without the user", got, appwire.ThreadStatusSystemError)
	}

	// A fresh delegate event is a new genuine wake, not the paused retry: it
	// re-arms delivery and the session reads busy again until that attempt
	// settles.
	armOneRootAttention(t, s, "dlg_fresh", "delegate:dlg_fresh/delivery/1")
	if wake, _, pending := attentionRailState(s); !wake || pending != 2 {
		t.Fatalf("after a fresh delegate event: wake=%t pending=%d, want the wake re-armed with both IDs (true, 2)", wake, pending)
	}
	if got := s.WireState(); got != string(SessionProcessing) {
		t.Fatalf("WireState after a fresh delegate event = %q, want %q: the fresh wake can deliver without the user", got, SessionProcessing)
	}

	s.Close()
	waitForTestSignal(t, done, "event collector drain")
	mu.Lock()
	defer mu.Unlock()
	var failedEnd *events.SessionEndData
	for _, ev := range *evs {
		if d, ok := ev.Data.(events.SessionEndData); ok && ev.Kind == events.EventSessionEnd && d.Reason == "turn_failed" {
			failedEnd = &d
		}
	}
	if failedEnd == nil {
		t.Fatal("the paused attention turn emitted no turn_failed SESSION_END")
	}
	if failedEnd.State != appwire.ThreadStatusSystemError {
		t.Fatalf("turn_failed SESSION_END State = %q, want %q: the client must see the failure, not Working", failedEnd.State, appwire.ThreadStatusSystemError)
	}
}

// A model switch re-arms attention only when a permanent failure deferred
// it. Attention waiting out a transient failure keeps its backoff: a switch
// must not skip it.
func TestModelSwitchLeavesATransientBackoffAlone(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, llm.ErrorFromHTTPStatus("openai", 503, "unavailable", nil, nil))
	serveSession(t, s)

	armOneRootAttention(t, s, "dlg_503", "delegate:dlg_503/delivery/1")
	_, _ = s.ProcessInputKind(context.Background(), "", nil, EntryNotification)
	if wake, retryActive, _ := attentionRailState(s); wake || !retryActive {
		t.Fatalf("after a 503: wake=%t retry=%t, want the paced retry armed", wake, retryActive)
	}
	if err := s.SetModel("", "gpt-5.4"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if wake, retryActive, _ := attentionRailState(s); wake || !retryActive {
		t.Fatalf("after a model switch: wake=%t retry=%t, want the backoff left alone", wake, retryActive)
	}
}

// A Stop's park wins over a model switch: the deferred attention waits for
// the user's re-engagement, not for a switch.
func TestModelSwitchDoesNotReopenAStopParkedRail(t *testing.T) {
	s, _, _, _ := newAttentionLivelockSession(t, unauthorizedAttentionFailure())
	queueAttentionBehindStop(t, s)
	armOneRootAttention(t, s, "dlg_stop", "delegate:dlg_stop/delivery/1")
	_, _ = s.ProcessInputKind(context.Background(), "", nil, EntryNotification)
	stopAttentionSession(t, s, "stop-before-model-switch", "stop")
	if !s.rootAttentionRailParked() {
		t.Fatal("this test is not in the state it means to be: the Stop did not park the rail")
	}
	if err := s.SetModel("", "gpt-5.4"); err != nil {
		t.Fatalf("SetModel: %v", err)
	}
	if wake, _, pending := attentionRailState(s); wake || pending != 1 {
		t.Fatalf("after a model switch on a Stop-parked rail: wake=%t pending=%d, want it still parked (false, 1)", wake, pending)
	}
}

// TestHasPendingRootDelegateAttentionNilGuard covers the nil-session guard.
func TestHasPendingRootDelegateAttentionNilGuard(t *testing.T) {
	t.Parallel()
	var s *Session
	if s.hasPendingRootDelegateAttention() {
		t.Fatal("nil session should return false")
	}
}

// TestIsRootDelegateAttentionReceiverNilGuard covers the nil-session and
// nil-controller guards.
func TestIsRootDelegateAttentionReceiverNilGuard(t *testing.T) {
	t.Parallel()
	var s *Session
	if s.isRootDelegateAttentionReceiver() {
		t.Fatal("nil session should return false")
	}
	// Session without delegate controller returns false — create a bare
	// session that never initialized a delegate controller.
	s2 := &Session{}
	if s2.isRootDelegateAttentionReceiver() {
		t.Fatal("session without controller should return false")
	}
}

// TestHasPendingDelegateAttentionArmRetryNilGuard covers the nil-session guard.
func TestHasPendingDelegateAttentionArmRetryNilGuard(t *testing.T) {
	t.Parallel()
	var s *Session
	if s.hasPendingDelegateAttentionArmRetry() {
		t.Fatal("nil session should return false")
	}
}

// TestPendingDelegateAttentionIDsNilGuard covers the nil-session guard.
func TestPendingDelegateAttentionIDsNilGuard(t *testing.T) {
	t.Parallel()
	var s *Session
	ids, err := s.pendingDelegateAttentionIDs()
	if err != nil || ids != nil {
		t.Fatalf("nil session: ids=%v err=%v", ids, err)
	}
}

// TestFinishRootDelegateAttentionTurnEmptyIDs covers the empty-ids early-return.
func TestFinishRootDelegateAttentionTurnEmptyIDs(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	if err := s.finishRootDelegateAttentionTurn(nil, nil); err != nil {
		t.Fatalf("empty ids: %v", err)
	}
	if err := s.finishRootDelegateAttentionTurn([]string{}, nil); err != nil {
		t.Fatalf("empty slice: %v", err)
	}
}
