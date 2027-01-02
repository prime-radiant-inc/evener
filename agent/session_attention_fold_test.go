package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"primeradiant.com/evener/agent/internal/admission"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/contextmgr"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/plugin"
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

// acceptAttentionForTest latches the trigger a reservation carries exactly the
// way a committed attention start does now: the row stays durably queued, and
// only the in-memory latch records that this generation carries it.
func acceptAttentionForTest(t *testing.T, sess *Session, reservation *delegateStartReservation) {
	t.Helper()
	if sess == nil || sess.delegateController == nil {
		t.Fatal("accept attention: session has no controller")
	}
	sess.delegateController.mu.Lock()
	record, err := sess.delegateController.reservationRecordLocked(reservation)
	attentionID := ""
	if err == nil && record != nil {
		attentionID = record.attentionID
	}
	sess.delegateController.mu.Unlock()
	if attentionID == "" {
		t.Fatalf("accept attention: reservation carries no attention row (%v)", err)
	}
	sess.holdAcceptedTrigger(attentionID)
}

const compactedAttentionText = `<delegate-notification delegate_id="dlg_worker" kind="update">COMPACTED_UPDATE: which table holds the drain cursor?</delegate-notification>`

// newCompactableSession builds a session whose summarizer is scripted and whose
// main model records its requests and answers each with a final report.
func newCompactableSession(t *testing.T, configure ...func(*SessionConfig)) (*Session, *fakeAdapter) {
	t.Helper()
	main := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.FinalResponse("answered the update") })
	client := llm.NewClient()
	client.Register(main)
	client.Register(&agenttest.ScriptedAdapter{Provider: "compact-cheap", Responder: func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}})
	stateDir := t.TempDir()
	profile := WithCheapModel(NewOpenAIProfile("gpt-5.2"), "compact-cheap/model")
	cfg := SessionConfig{StateDir: stateDir, MaxSubagentDepth: 1}
	for _, configure := range configure {
		configure(&cfg)
	}
	sess := newSession(t, withClient(client), withProfile(profile), withDir(stateDir), withConfig(cfg))
	return sess, main
}

func compactAfterAttention(t *testing.T, sess *Session) {
	t.Helper()
	seedNumberedSessionHistory(t, sess, 12)
	if err := sess.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}
}

// A draining delegate's pending update survives a live compaction: the update's
// attention turn stays in the history, so the drain's one turn presents it,
// credits it, and marks it consumed with no second turn.
func TestDelegateUpdatePendingAcrossCompactionIsPresentedAndConsumedOnce(t *testing.T) {
	t.Parallel()
	sess, main := newCompactableSession(t)
	controller, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, controller, "dlg_coordinator", "")
	controller.mu.Lock()
	controller.live["dlg_coordinator"].binding.Attach(sess)
	controller.mu.Unlock()
	sess.delegateController = controller
	sess.owningDelegateID = "dlg_coordinator"
	updateID := delegateAttentionID(delegatestore.UpdateDeliveryID("dlg_worker", 1))
	if _, err := sess.appendDelegateNotificationDurably(updateID, compactedAttentionText); err != nil {
		t.Fatalf("append update attention: %v", err)
	}
	// The delivery's acknowledgment publishes the queue row in production; this
	// setup writes the transcript directly, so seed the row the acknowledgment
	// would have queued.
	if !controller.noteDelegateAttentionForTest("dlg_coordinator", updateID) {
		t.Fatal("seed the update in the delegate queue")
	}
	compactAfterAttention(t, sess)

	turns := 0
	process := func(ctx context.Context, text string, images []ImageAttachment, kind EntryKind) (string, error) {
		turns++
		if turns > 2 {
			t.Error("the drain keeps running turns for an update that stays pending")
			return "", context.Canceled
		}
		return sess.ProcessInputKind(ctx, text, images, kind)
	}
	ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, delegateLease{delegateID: "dlg_coordinator", generation: 1})
	if _, err := sess.drainJobTreeWith(ctx, make(chan time.Time), func(context.Context) error { return nil }, process); err != nil {
		t.Fatalf("drainJobTreeWith: %v", err)
	}
	if len(main.requests) != 1 || !requestMessagesContainText(main.requests[0].Messages, "COMPACTED_UPDATE") {
		t.Fatalf("the drain made %d model requests; want 1 presenting the compacted update", len(main.requests))
	}
	if pending, err := sess.pendingDelegateAttentionIDs(); err != nil || len(pending) != 0 {
		t.Fatalf("pending after the drain turn = %v (err %v), want it consumed", pending, err)
	}
}

// The root's pending delegate attention survives a live compaction the same
// way: its notification turn presents the report and consumes it.
func TestRootDelegateAttentionPendingAcrossCompactionIsPresentedAndConsumed(t *testing.T) {
	t.Parallel()
	sess, main := newCompactableSession(t)
	const attentionID = "delegate:dlg_worker/delivery/1"
	if _, err := sess.appendDelegateNotificationDurably(attentionID, compactedAttentionText); err != nil {
		t.Fatalf("append attention: %v", err)
	}
	if err := sess.armDelegateAttention(attentionID); err != nil {
		t.Fatalf("arm attention: %v", err)
	}
	compactAfterAttention(t, sess)

	if _, err := sess.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("notification turn: %v", err)
	}
	if len(main.requests) != 1 || !requestMessagesContainText(main.requests[0].Messages, "COMPACTED_UPDATE") {
		t.Fatalf("the notification turn made %d model requests; want 1 that presents the attention item pending across compaction", len(main.requests))
	}
	if pending, err := sess.pendingDelegateAttentionIDs(); err != nil || len(pending) != 0 {
		t.Fatalf("pending after the notification turn = %v (err %v), want it consumed", pending, err)
	}
}

// A transcript read that fails during the fold cannot say which attention items
// are pending, so the fold keeps every attention turn the history held: the
// item is still presented to, and consumed by, the turn that follows.
func TestRootDelegateAttentionSurvivesCompactionWhenTheTranscriptReadFails(t *testing.T) {
	t.Parallel()
	var failReads atomic.Bool
	sess, main := newCompactableSession(t, func(cfg *SessionConfig) {
		cfg.testOnly.delegateAttentionReadFold = func(path, sessionID string) (attentionfold.Fold, error) {
			if failReads.Load() {
				return attentionfold.Fold{}, errors.New("transient transcript read failure")
			}
			return attentionfold.Read(path, sessionID)
		}
	})
	const attentionID = "delegate:dlg_worker/delivery/1"
	if _, err := sess.appendDelegateNotificationDurably(attentionID, compactedAttentionText); err != nil {
		t.Fatalf("append attention: %v", err)
	}
	if err := sess.armDelegateAttention(attentionID); err != nil {
		t.Fatalf("arm attention: %v", err)
	}
	failReads.Store(true)
	compactAfterAttention(t, sess)
	failReads.Store(false)

	if _, err := sess.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("notification turn: %v", err)
	}
	if len(main.requests) != 1 || !requestMessagesContainText(main.requests[0].Messages, "COMPACTED_UPDATE") {
		t.Fatalf("the notification turn made %d model requests; want 1 that presents the attention item pending across compaction", len(main.requests))
	}
	if pending, err := sess.pendingDelegateAttentionIDs(); err != nil || len(pending) != 0 {
		t.Fatalf("pending after the notification turn = %v (err %v), want it consumed", pending, err)
	}
}

// Items delivered before and after the compaction boundary keep their delivery
// order: the older item is restored ahead of the newer one that survived in the
// recent tail, and one turn presents and consumes both.
func TestRootDelegateAttentionKeepsDeliveryOrderAcrossCompaction(t *testing.T) {
	t.Parallel()
	sess, main := newCompactableSession(t)
	deliver := func(attentionID, text string) {
		t.Helper()
		if _, err := sess.appendDelegateNotificationDurably(attentionID, text); err != nil {
			t.Fatalf("append attention: %v", err)
		}
		if err := sess.armDelegateAttention(attentionID); err != nil {
			t.Fatalf("arm attention: %v", err)
		}
	}
	deliver("delegate:dlg_worker/delivery/1", `<delegate-notification delegate_id="dlg_worker" kind="update">FIRST_ITEM</delegate-notification>`)
	seedNumberedSessionHistory(t, sess, 12)
	deliver("delegate:dlg_worker/delivery/2", `<delegate-notification delegate_id="dlg_worker" kind="update">SECOND_ITEM</delegate-notification>`)
	if err := sess.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	if _, err := sess.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("notification turn: %v", err)
	}
	if len(main.requests) != 1 {
		t.Fatalf("the notification turn made %d model requests, want 1", len(main.requests))
	}
	text := messagesText(main.requests[0].Messages)
	first, second := strings.Index(text, "FIRST_ITEM"), strings.Index(text, "SECOND_ITEM")
	if first < 0 || second < 0 || first > second {
		t.Fatalf("request presents the items at %d and %d, want both with the first ahead:\n%s", first, second, text)
	}
	if pending, err := sess.pendingDelegateAttentionIDs(); err != nil || len(pending) != 0 {
		t.Fatalf("pending after the notification turn = %v (err %v), want both consumed", pending, err)
	}
}

// A restored attention turn lands ahead of the in-flight turn, so the fold's
// baseline correction counts it: the in-flight turn stays exactly where the
// boundary says it starts, and replay filtering still treats it as in flight.
func TestRootDelegateAttentionRestoredAheadOfTheInFlightTurnMovesTheBaseline(t *testing.T) {
	t.Parallel()
	sess, _ := newCompactableSession(t)
	deliver := func(attentionID, text string) {
		t.Helper()
		if _, err := sess.appendDelegateNotificationDurably(attentionID, text); err != nil {
			t.Fatalf("append attention: %v", err)
		}
	}
	deliver("delegate:dlg_worker/delivery/1", `<delegate-notification delegate_id="dlg_worker" kind="update">FIRST_ITEM</delegate-notification>`)
	seedNumberedSessionHistory(t, sess, 12)
	deliver("delegate:dlg_worker/delivery/2", `<delegate-notification delegate_id="dlg_worker" kind="update">SECOND_ITEM</delegate-notification>`)
	seedNumberedSessionHistory(t, sess, 2)
	history := currentHistory(t, sess)
	inFlightText := history[len(history)-2].Message.Text()
	sess.mu.Lock()
	sess.turnBoundaries.InFlight = len(history) - 2
	sess.mu.Unlock()

	if err := sess.requestForceCompact(""); err != nil {
		t.Fatal(err)
	}
	sess.applyPendingForceCompact(context.Background())

	post := currentHistory(t, sess)
	want := indexOfTurnText(post, inFlightText)
	if want < 0 {
		t.Fatalf("in-flight turn %q did not survive the fold", inFlightText)
	}
	if indexOfTurnText(post, `<delegate-notification delegate_id="dlg_worker" kind="update">FIRST_ITEM</delegate-notification>`) < 0 {
		t.Fatal("test setup: the fold did not summarize away and restore the first item")
	}
	sess.mu.Lock()
	got := sess.turnBoundaries.InFlight
	sess.mu.Unlock()
	if got != want {
		t.Fatalf("replay.Boundaries.InFlight = %d, want %d (the in-flight turn's post-fold index)", got, want)
	}
}

// After a restart the resumed history starts at the last compaction marker, so
// an item delivered before the marker is restored behind one delivered after
// it unless the rearm keeps delivery order.
func TestRootDelegateAttentionKeepsDeliveryOrderAcrossCompactionRestart(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	rootID := identifier.MustNewSessionID()
	const firstText = `<delegate-notification delegate_id="dlg_worker" kind="update">FIRST_ITEM</delegate-notification>`
	const secondText = `<delegate-notification delegate_id="dlg_worker" kind="update">SECOND_ITEM</delegate-notification>`
	attention := func(attentionID, text string) schema.Turn {
		turn := schema.NewTurn(schema.TurnSteering, llm.User(text))
		turn.AttentionID = attentionID
		turn.StableTurnID = delivery.NewQueueEntryID()
		return turn
	}
	meta := schema.SessionMeta{ID: rootID, ProfileID: "openai", Model: "gpt-5.2"}
	transcripttest.SeedTranscript(t, stateDir, meta,
		attention("delegate:dlg_worker/delivery/1", firstText),
		schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\nfold after the first item\n[END SUMMARY]")),
		attention("delegate:dlg_worker/delivery/2", secondText),
	)
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("save root metadata: %v", err)
	}
	restored, err := RestoreSessionFromMeta(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(stateDir), meta, stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	t.Cleanup(restored.Close)

	history := currentHistory(t, restored)
	first, second := indexOfTurnText(history, firstText), indexOfTurnText(history, secondText)
	if first < 0 || second < 0 || first > second {
		t.Fatalf("resumed history holds the items at %d and %d, want both with the first ahead", first, second)
	}
}

// Once a settled round of the active turn has presented a delegate attention
// turn, a mid-turn compaction must fold it away rather than re-injecting it
// after the summary, while still preserving any later attention item that
// arrived before compaction without being presented yet, and consuming both
// durably when the turn finishes.
func TestRootDelegateAttentionCoveredMidTurnFoldsAwayWhileUncoveredSurvives(t *testing.T) {
	t.Parallel()
	const (
		coveredID     = "delegate:dlg_worker/delivery/1"
		coveredText   = `<delegate-notification delegate_id="dlg_worker" kind="report">EARLY_COVERED_ITEM</delegate-notification>`
		uncoveredID   = "delegate:dlg_worker/delivery/2"
		uncoveredText = `<delegate-notification delegate_id="dlg_worker" kind="report">LATE_UNCOVERED_ITEM</delegate-notification>`
	)
	sess, main := newCompactableSession(t)
	muteNoteElicitation(sess)
	if _, err := sess.appendDelegateNotificationDurably(coveredID, coveredText); err != nil {
		t.Fatalf("append covered attention: %v", err)
	}
	if err := sess.armDelegateAttention(coveredID); err != nil {
		t.Fatalf("arm covered attention: %v", err)
	}

	var round1SawCovered, round2SawSummary, round2SawCovered, round2SawUncovered bool
	main.setSteps([]func(llm.Request) llm.Response{
		func(req llm.Request) llm.Response {
			round1SawCovered = requestMessagesContainText(req.Messages, "EARLY_COVERED_ITEM")
			if _, err := sess.appendDelegateNotificationDurably(uncoveredID, uncoveredText); err != nil {
				t.Errorf("append uncovered attention: %v", err)
			}
			if err := sess.armDelegateAttention(uncoveredID); err != nil {
				t.Errorf("arm uncovered attention: %v", err)
			}
			seedNumberedSessionHistory(t, sess, 12)
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "compact-mid-turn",
				Name:      "compact_context",
				Arguments: []byte(`{"note_to_self":"keep going"}`),
				Type:      "function",
			})
		},
		func(req llm.Request) llm.Response {
			round2SawSummary = requestMessagesContainText(req.Messages, "[CONTEXT SUMMARY]")
			round2SawCovered = requestMessagesContainText(req.Messages, "EARLY_COVERED_ITEM")
			round2SawUncovered = requestMessagesContainText(req.Messages, "LATE_UNCOVERED_ITEM")
			return agenttest.ToolCallResponse(communicateCall("finish-turn", "all caught up"))
		},
	})

	if _, err := sess.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("notification turn: %v", err)
	}
	if !round1SawCovered {
		t.Fatal("round 1 did not present EARLY_COVERED_ITEM")
	}
	if !round2SawSummary {
		t.Fatal("round 2 did not carry the mid-turn compaction summary")
	}
	if round2SawCovered {
		t.Fatal("mid-turn compaction re-injected EARLY_COVERED_ITEM after round 1 already presented it")
	}
	if !round2SawUncovered {
		t.Fatal("mid-turn compaction dropped LATE_UNCOVERED_ITEM before any settled round presented it")
	}
	if pending, err := sess.pendingDelegateAttentionIDs(); err != nil || len(pending) != 0 {
		t.Fatalf("pending after turn completion = %v (err %v), want both items consumed", pending, err)
	}
}

// If a mid-turn compaction folds away a covered attention turn and a later
// round of that same turn fails before durable consumption, finishAttentionTurn
// must restore the still-pending turn back into resident history so the
// follow-up retry turn still presents and consumes it.
func TestRootDelegateAttentionCoveredAndFoldedMidTurnRestoresWhenTurnFails(t *testing.T) {
	t.Parallel()
	const (
		coveredID   = "delegate:dlg_worker/delivery/1"
		coveredText = `<delegate-notification delegate_id="dlg_worker" kind="report">EARLY_COVERED_ON_FAIL</delegate-notification>`
	)
	var sess *Session
	turnCtx, cancelTurn := context.WithCancel(context.Background())
	defer cancelTurn()
	step := 0
	var round2SawCovered, retryTurnSawCovered bool
	main := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			step++
			switch step {
			case 1:
				seedNumberedSessionHistory(t, sess, 12)
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "compact-before-fail",
					Name:      "compact_context",
					Arguments: []byte(`{"note_to_self":"about to fail"}`),
					Type:      "function",
				}), nil
			case 2:
				round2SawCovered = requestMessagesContainText(req.Messages, "EARLY_COVERED_ON_FAIL")
				cancelTurn()
				return llm.Response{}, context.Canceled
			default:
				retryTurnSawCovered = requestMessagesContainText(req.Messages, "EARLY_COVERED_ON_FAIL")
				return agenttest.ToolCallResponse(communicateCall("retry-done", "recovered")), nil
			}
		},
	}
	sess, _ = newCompactableSession(t)
	sess.client.Register(main)
	muteNoteElicitation(sess)

	if _, err := sess.appendDelegateNotificationDurably(coveredID, coveredText); err != nil {
		t.Fatalf("append attention: %v", err)
	}
	if err := sess.armDelegateAttention(coveredID); err != nil {
		t.Fatalf("arm attention: %v", err)
	}

	if _, err := sess.ProcessInputKind(turnCtx, "", nil, EntryNotification); !errors.Is(err, context.Canceled) {
		t.Fatalf("ProcessInputKind on cancelled round 2 = %v, want context.Canceled", err)
	}
	if round2SawCovered {
		t.Fatal("round 2 saw EARLY_COVERED_ON_FAIL re-injected after mid-turn compaction")
	}
	if pending, err := sess.pendingDelegateAttentionIDs(); err != nil || !slices.Equal(pending, []string{coveredID}) {
		t.Fatalf("pending after failed turn = %v (err %v), want [%s]", pending, err, coveredID)
	}
	if indexOfTurnText(currentHistory(t, sess), coveredText) < 0 {
		t.Fatal("failed turn did not restore the folded covered attention turn back into resident history")
	}

	if _, err := sess.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("recovery notification turn: %v", err)
	}
	if !retryTurnSawCovered {
		t.Fatal("recovery notification turn did not see restored EARLY_COVERED_ON_FAIL")
	}
	if pending, err := sess.pendingDelegateAttentionIDs(); err != nil || len(pending) != 0 {
		t.Fatalf("pending after recovery turn = %v (err %v), want consumed", pending, err)
	}
}

// Stale coverage from a failed turn must not suppress a still-pending
// attention item during an idle Compact() before the recovery turn runs.
func TestRootDelegateAttentionFailedTurnDoesNotSuppressIdleCompact(t *testing.T) {
	t.Parallel()
	const (
		coveredID   = "delegate:dlg_worker/delivery/1"
		coveredText = `<delegate-notification delegate_id="dlg_worker" kind="report">IDLE_COMPACT_AFTER_FAIL</delegate-notification>`
	)
	var sess *Session
	turnCtx, cancelTurn := context.WithCancel(context.Background())
	defer cancelTurn()
	step := 0
	var recoverySawCovered bool
	main := &agenttest.ModelTrackingAdapter{
		Provider: "openai",
		Respond: func(req llm.Request) (llm.Response, error) {
			step++
			switch step {
			case 1:
				return agenttest.ToolCallResponse(llm.ToolCallData{
					ID:        "round-one-tool",
					Name:      "task_list",
					Arguments: []byte(`{}`),
					Type:      "function",
				}), nil
			case 2:
				cancelTurn()
				return llm.Response{}, context.Canceled
			default:
				recoverySawCovered = requestMessagesContainText(req.Messages, "IDLE_COMPACT_AFTER_FAIL")
				return agenttest.ToolCallResponse(communicateCall("recovered", "done")), nil
			}
		},
	}
	sess, _ = newCompactableSession(t)
	sess.client.Register(main)
	muteNoteElicitation(sess)

	if _, err := sess.appendDelegateNotificationDurably(coveredID, coveredText); err != nil {
		t.Fatalf("append attention: %v", err)
	}
	if err := sess.armDelegateAttention(coveredID); err != nil {
		t.Fatalf("arm attention: %v", err)
	}
	if _, err := sess.ProcessInputKind(turnCtx, "", nil, EntryNotification); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled turn err = %v, want context.Canceled", err)
	}

	compactAfterAttention(t, sess)

	if _, err := sess.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("recovery turn after idle Compact: %v", err)
	}
	if !recoverySawCovered {
		t.Fatal("idle Compact after a failed turn dropped IDLE_COMPACT_AFTER_FAIL before the recovery turn saw it")
	}
	if pending, err := sess.pendingDelegateAttentionIDs(); err != nil || len(pending) != 0 {
		t.Fatalf("pending after recovery = %v (err %v), want consumed", pending, err)
	}
}

// When unionCoveredAttention degrades on a transient fold-read failure at turn
// exit, any covered attention turn folded out of resident history mid-turn was
// not durably resolved and must be restored for the wake retry.
func TestRootDelegateAttentionMidTurnFoldRestoresWhenUnionFoldReadFails(t *testing.T) {
	t.Parallel()
	const (
		coveredID   = "delegate:dlg_worker/delivery/1"
		coveredText = `<delegate-notification delegate_id="dlg_worker" kind="report">MID_TURN_UNION_READ_FAIL</delegate-notification>`
	)
	var failUnionRead atomic.Bool
	var sess *Session
	var wakeSawCovered bool
	sess, main := newCompactableSession(t, func(cfg *SessionConfig) {
		cfg.testOnly.delegateAttentionReadFold = func(path, sessionID string) (attentionfold.Fold, error) {
			if failUnionRead.CompareAndSwap(true, false) {
				return attentionfold.Fold{}, errors.New("transient union fold read failure")
			}
			return attentionfold.Read(path, sessionID)
		}
	})
	muteNoteElicitation(sess)
	if _, err := sess.appendDelegateNotificationDurably(coveredID, coveredText); err != nil {
		t.Fatalf("append attention: %v", err)
	}
	if err := sess.armDelegateAttention(coveredID); err != nil {
		t.Fatalf("arm attention: %v", err)
	}

	main.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			seedNumberedSessionHistory(t, sess, 12)
			return agenttest.ToolCallResponse(llm.ToolCallData{
				ID:        "compact-user-turn",
				Name:      "compact_context",
				Arguments: []byte(`{"note_to_self":"fold mid-turn"}`),
				Type:      "function",
			})
		},
		func(llm.Request) llm.Response {
			failUnionRead.Store(true)
			return agenttest.ToolCallResponse(communicateCall("user-turn-done", "finished user turn"))
		},
		func(req llm.Request) llm.Response {
			wakeSawCovered = requestMessagesContainText(req.Messages, "MID_TURN_UNION_READ_FAIL")
			return agenttest.ToolCallResponse(communicateCall("wake-done", "consumed on wake"))
		},
	})

	if _, err := sess.ProcessInput(context.Background(), "run user turn", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if !wakeSawCovered {
		t.Fatal("wake turn after degraded unionCoveredAttention did not present MID_TURN_UNION_READ_FAIL")
	}
	if pending, err := sess.pendingDelegateAttentionIDs(); err != nil || len(pending) != 0 {
		t.Fatalf("pending after wake = %v (err %v), want consumed", pending, err)
	}
}

// Restoring an older uncovered attention turn during mid-turn compaction (and
// restoring an older covered turn on fallback when a newer uncovered turn sits
// in history) must preserve arrival order ahead of newer resident attention
// turns.
func TestRootDelegateAttentionMidTurnFoldPreservesArrivalOrderAcrossAnchors(t *testing.T) {
	t.Parallel()
	const (
		firstID    = "delegate:dlg_worker/delivery/1"
		firstText  = `<delegate-notification delegate_id="dlg_worker" kind="update">ORDER_FIRST_HELD</delegate-notification>`
		secondID   = "delegate:dlg_worker/delivery/2"
		secondText = `<delegate-notification delegate_id="dlg_worker" kind="update">ORDER_SECOND_RECENT</delegate-notification>`
	)
	var failRestoreRead atomic.Bool
	var sess *Session
	sess, _ = newCompactableSession(t, func(cfg *SessionConfig) {
		cfg.testOnly.delegateAttentionReadFold = func(path, sessionID string) (attentionfold.Fold, error) {
			if failRestoreRead.Load() {
				return attentionfold.Fold{}, errors.New("transient restore fold read failure")
			}
			return attentionfold.Read(path, sessionID)
		}
	})
	muteNoteElicitation(sess)

	// Path A: firstID is uncovered (e.g., held from presentation) and folded
	// away, while secondID is covered in the recent tail and survives in folded.
	if _, err := sess.appendDelegateNotificationDurably(firstID, firstText); err != nil {
		t.Fatalf("append first: %v", err)
	}
	seedNumberedSessionHistory(t, sess, 12)
	if _, err := sess.appendDelegateNotificationDurably(secondID, secondText); err != nil {
		t.Fatalf("append second: %v", err)
	}
	sess.beginAttentionCoverageRounds()
	presentAttentionIDsForTest(sess, secondID)

	if err := sess.requestForceCompact(""); err != nil {
		t.Fatal(err)
	}
	sess.applyPendingForceCompact(context.Background())
	sess.endAttentionCoverageRounds()

	post := currentHistory(t, sess)
	firstIdx, secondIdx := indexOfTurnText(post, firstText), indexOfTurnText(post, secondText)
	if firstIdx < 0 || secondIdx < 0 || firstIdx > secondIdx {
		t.Fatalf("Path A history indices = (first=%d, second=%d), want both present with first < second", firstIdx, secondIdx)
	}

	// Path B: firstID is covered and folded away while secondID is uncovered in
	// resident history, and pendingAttentionTurnsLocked fails during failure
	// unwind.
	sess2, _ := newCompactableSession(t, func(cfg *SessionConfig) {
		cfg.testOnly.delegateAttentionReadFold = func(path, sessionID string) (attentionfold.Fold, error) {
			if failRestoreRead.Load() {
				return attentionfold.Fold{}, errors.New("transient restore fold read failure")
			}
			return attentionfold.Read(path, sessionID)
		}
	})
	muteNoteElicitation(sess2)
	if _, err := sess2.appendDelegateNotificationDurably(firstID, firstText); err != nil {
		t.Fatalf("append first on sess2: %v", err)
	}
	seedNumberedSessionHistory(t, sess2, 12)
	if _, err := sess2.appendDelegateNotificationDurably(secondID, secondText); err != nil {
		t.Fatalf("append second on sess2: %v", err)
	}
	sess2.beginAttentionCoverageRounds()
	presentAttentionIDsForTest(sess2, firstID)
	if err := sess2.requestForceCompact(""); err != nil {
		t.Fatal(err)
	}
	sess2.applyPendingForceCompact(context.Background())
	failRestoreRead.Store(true)
	_ = sess2.finishRootDelegateAttentionTurn([]string{firstID}, errors.New("turn failed"))
	sess2.endAttentionCoverageRounds()
	failRestoreRead.Store(false)

	post2 := currentHistory(t, sess2)
	firstIdx2, secondIdx2 := indexOfTurnText(post2, firstText), indexOfTurnText(post2, secondText)
	if firstIdx2 < 0 || secondIdx2 < 0 || firstIdx2 > secondIdx2 {
		t.Fatalf("Path B fallback history indices = (first=%d, second=%d), want both present with first < second", firstIdx2, secondIdx2)
	}

	// Path C: firstID is uncovered (kept in history) while secondID is covered
	// and folded away, and pendingAttentionTurnsLocked fails during unwind.
	sess3, _ := newCompactableSession(t, func(cfg *SessionConfig) {
		cfg.testOnly.delegateAttentionReadFold = func(path, sessionID string) (attentionfold.Fold, error) {
			if failRestoreRead.Load() {
				return attentionfold.Fold{}, errors.New("transient restore fold read failure")
			}
			return attentionfold.Read(path, sessionID)
		}
	})
	muteNoteElicitation(sess3)
	if _, err := sess3.appendDelegateNotificationDurably(firstID, firstText); err != nil {
		t.Fatalf("append first on sess3: %v", err)
	}
	if _, err := sess3.appendDelegateNotificationDurably(secondID, secondText); err != nil {
		t.Fatalf("append second on sess3: %v", err)
	}
	seedNumberedSessionHistory(t, sess3, 12)
	sess3.beginAttentionCoverageRounds()
	presentAttentionIDsForTest(sess3, secondID)
	if err := sess3.requestForceCompact(""); err != nil {
		t.Fatal(err)
	}
	sess3.applyPendingForceCompact(context.Background())
	failRestoreRead.Store(true)
	_ = sess3.finishRootDelegateAttentionTurn([]string{secondID}, errors.New("turn failed"))
	sess3.endAttentionCoverageRounds()
	failRestoreRead.Store(false)

	post3 := currentHistory(t, sess3)
	firstIdx3, secondIdx3 := indexOfTurnText(post3, firstText), indexOfTurnText(post3, secondText)
	if firstIdx3 < 0 || secondIdx3 < 0 || firstIdx3 > secondIdx3 {
		t.Fatalf("Path C fallback history indices = (first=%d, second=%d), want both present with first < second", firstIdx3, secondIdx3)
	}
}

// A child delegate that resumes on a nested report presents its trigger in the
// first settled request of the turn. A later tool round of that same turn may
// compact; the trigger's row is still queued in delegatestore, but the fold must
// treat it as already presented and summarize it, not restore it as fresh
// steering. Turn exit then resolves the row in the store exactly once.
func TestPresentedTriggerStaysCoveredAcrossMidTurnCompaction(t *testing.T) {
	t.Parallel()
	const (
		delegateID  = "dlg_coordinator"
		attentionID = "delegate:dlg_worker/report/1"
		text        = `<delegate-notification delegate_id="dlg_worker" kind="report">PRESENTED_THEN_COMPACTED</delegate-notification>`
	)
	sess, _ := newCompactableSession(t)
	controller, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, controller, delegateID, "")
	controller.mu.Lock()
	controller.live[delegateID].binding.Attach(sess)
	controller.mu.Unlock()
	sess.delegateController = controller
	sess.owningDelegateID = delegateID
	if _, err := sess.appendDelegateNotificationDurably(attentionID, text); err != nil {
		t.Fatalf("append attention: %v", err)
	}

	sess.resetAttentionCoverage()
	sess.beginAttentionCoverageRounds()
	defer sess.endAttentionCoverageRounds()
	presentAttentionForTest(t, sess, attentionID)
	if indexOfTurnText(currentHistory(t, sess), text) < 0 {
		t.Fatal("the presented trigger is absent before compaction")
	}

	compactAfterAttention(t, sess)
	if indexOfTurnText(currentHistory(t, sess), text) >= 0 {
		t.Fatal("mid-turn compaction restored the turn of an already-presented trigger")
	}
	if err := sess.finishAttentionTurn(nil, nil); err != nil {
		t.Fatalf("finishAttentionTurn: %v", err)
	}
	if rows := pendingAttentionRowsForTest(t, controller, delegateID); len(rows) != 0 {
		t.Fatalf("pending rows after turn exit = %#v, want the presented trigger resolved", rows)
	}
	controller.mu.Lock()
	_, resolved := controller.durable[delegateID].ResolvedAttention[attentionID]
	needs := controller.durable[delegateID].NeedsAttention
	controller.mu.Unlock()
	if !resolved || needs {
		t.Fatalf("trigger resolved=%t needsAttention=%t, want resolved with no outstanding attention", resolved, needs)
	}
	if indexOfTurnText(currentHistory(t, sess), text) >= 0 {
		t.Fatal("the settled trigger turn was restored back into resident history")
	}
}

// A coordinator that presented report A in a settled request while report B is
// still queued uncovered can compact mid-turn. The automatic drive's restore
// must not bring A back: A is already covered and is resolved at turn exit,
// while B must be restored for the next request.
func TestRetainPendingAttentionTurnsSkipsCoveredTrigger(t *testing.T) {
	t.Parallel()
	const (
		delegateID = "dlg_coordinator"
		aID        = "delegate:dlg_worker/report/1"
		bID        = "delegate:dlg_worker/report/2"
		aText      = `<delegate-notification delegate_id="dlg_worker" kind="report">COVERED_REPORT_A</delegate-notification>`
		bText      = `<delegate-notification delegate_id="dlg_worker" kind="report">UNCOVERED_REPORT_B</delegate-notification>`
	)
	sess, _ := newCompactableSession(t)
	controller, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, controller, delegateID, "")
	controller.mu.Lock()
	controller.live[delegateID].binding.Attach(sess)
	controller.mu.Unlock()
	sess.delegateController = controller
	sess.owningDelegateID = delegateID
	if _, err := sess.appendDelegateNotificationDurably(aID, aText); err != nil {
		t.Fatalf("append report A: %v", err)
	}
	seedNumberedSessionHistory(t, sess, 12)
	if _, err := sess.appendDelegateNotificationDurably(bID, bText); err != nil {
		t.Fatalf("append report B: %v", err)
	}
	sess.beginAttentionCoverageRounds()
	defer sess.endAttentionCoverageRounds()
	presentAttentionIDsForTest(sess, aID)

	// Mid-turn compaction folds A in (already presented) and restores B, which
	// no settled request has presented.
	if err := sess.requestForceCompact(""); err != nil {
		t.Fatal(err)
	}
	sess.applyPendingForceCompact(context.Background())
	if indexOfTurnText(currentHistory(t, sess), aText) >= 0 {
		t.Fatal("test setup: compaction kept the covered report A in resident history")
	}
	if indexOfTurnText(currentHistory(t, sess), bText) < 0 {
		t.Fatal("test setup: compaction did not restore uncovered report B")
	}

	ids, err := sess.automaticDelegateAttentionIDs()
	if err != nil {
		t.Fatalf("automaticDelegateAttentionIDs: %v", err)
	}
	if !slices.Equal(ids, []string{aID, bID}) {
		t.Fatalf("selectable attention ids = %v, want both queued reports", ids)
	}
	if indexOfTurnText(currentHistory(t, sess), aText) >= 0 {
		t.Fatal("the automatic drive restored the already-presented report A as fresh steering")
	}
	if indexOfTurnText(currentHistory(t, sess), bText) < 0 {
		t.Fatal("the automatic drive dropped uncovered report B")
	}

	// Turn exit consumes the presented row A; B stays durably queued.
	if err := sess.finishAttentionTurn(nil, nil); err != nil {
		t.Fatalf("finishAttentionTurn: %v", err)
	}
	rows := pendingAttentionRowsForTest(t, controller, delegateID)
	if len(rows) != 1 || rows[0].AttentionID != bID {
		t.Fatalf("pending rows after turn exit = %#v, want only report B", rows)
	}
	controller.mu.Lock()
	_, resolvedA := controller.durable[delegateID].ResolvedAttention[aID]
	controller.mu.Unlock()
	if !resolvedA {
		t.Fatal("turn exit did not resolve the presented report A in delegatestore")
	}
}

// The release floor: a quiet stands only while the durable release floor is
// below the row's own settled generation.

// Two stops can quiet two reports before either presents. The delegate then
// rests at the second generation and an armed successor runs for the second
// row. A cold restore that asks only the newest generation rebuilds the second
// quiet and presents the FIRST report on a stale wake that never released it.
// Each reopened row is ordered against its own settled stop.

// A restored session's held rows come from durable state, and the predicate
// draws exactly the user stop's boundary: a pending reopen of the generation
// the delegate rests at is held when that generation settled cancelled and
// no new event has armed the row's wake; a controller-noted wake is a new
// event's arm and presents, and reopens keyed to a generation the journal
// never reached — the busy and failed-launch shapes — stay presentable on
// the restore.

// A daemon can restart after a fresh wake journaled its release but before
// either row presented. Bootstrap puts both the released report and the fresh
// frame in the wake set, so a restore that consults the noted set when choosing
// which rows to move leaves the report ahead of the frame in the first request —
// the resident release always puts it at the tail. The noted set decides a
// hold's rebuild, never a move.

// Once a settled round of the active turn has presented a delegate attention
// turn, a mid-turn compaction must fold it away rather than re-injecting it
// after the summary, while still preserving any later attention item that
// arrived before compaction without being presented yet, and consuming both
// durably when the turn finishes.

func TestVoicePendingAsk_ExecutedCanonicalState(t *testing.T) {
	t.Parallel()
	original := agenttest.AskUserArgsValid()
	executed := agenttest.AskUserArgsValid()
	questions := executed["questions"].([]any)
	first := questions[0].(map[string]any)
	first["question"] = strings.Repeat("executed-719 ", 40)
	first["header"] = "header-719"
	first["why"] = "why-719"
	first["if_unanswered"] = "fallback-719"
	first["multi_select"] = true
	first["options"] = []any{map[string]any{"label": "choice-2", "description": "detail-2", "recommended": true}, map[string]any{"label": "choice-1", "description": "detail-1"}}
	executed["questions"] = append(questions, map[string]any{"question": "question-2", "options": first["options"]})
	hookJSON, err := json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PreToolUse", "updatedInput": executed}})
	if err != nil {
		t.Fatal(err)
	}
	s := newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(t.TempDir()), withSteps(func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(agenttest.AskUserCall("canonical-call", original), agenttest.AskUserCall("canonical-call-2", original))
	}))
	runner := hooks.NewRunner(nil, "")
	runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "AskUserQuestion", Type: "command", Command: "printf '%s' '" + string(hookJSON) + "'", Timeout: 5})
	s.hookRunner = runner
	if _, err := s.ProcessInput(tripwireCtx(t), "input-719", nil); err != nil {
		t.Fatal(err)
	}
	if len(s.PendingAskArguments()) != 2 {
		t.Fatal("validated ask did not execute")
	}
	executedQuestions, err := ParseAskUserCallArguments(s.PendingAskArguments()[0])
	if err != nil {
		t.Fatal(err)
	}
	if executedQuestions[0].Question != first["question"] {
		t.Fatal("hook replacement did not reach Exec")
	}
	want := []schema.AskUserQuestion{
		{Header: "header-719", Question: first["question"].(string), MultiSelect: true, Why: "why-719", IfUnanswered: "fallback-719", Options: []schema.AskUserOption{{Label: "choice-2", Description: "detail-2", Recommended: true}, {Label: "choice-1", Description: "detail-1"}}},
		{Question: "question-2", Options: []schema.AskUserOption{{Label: "choice-2", Description: "detail-2", Recommended: true}, {Label: "choice-1", Description: "detail-1"}}},
	}
	_, refs := s.PendingAskSnapshot()
	if refs.Version != 1 || refs.InstanceID != s.ID() || refs.Revision == 0 || len(refs.Calls) != 2 || refs.Calls[0].CallID != "canonical-call" || refs.Calls[1].CallID != "canonical-call-2" {
		t.Fatalf("live refs=%+v", refs)
	}
	found := 0
	var origin *schema.ConversationOutputProvenance
	for _, entry := range transcripttest.ReadPersistedEntries(t, s.stateDir, s.ID()) {
		if entry.Turn.Kind == schema.TurnAssistant {
			origin = entry.Turn.ConversationProvenance
			if origin == nil || origin.RequestID == "" || origin.FrontierID == "" || origin.RunGeneration == 0 || entry.Turn.TurnID != refs.Calls[0].TurnID {
				t.Fatalf("ask lacks actual request origin: %+v", entry.Turn)
			}
			for _, call := range conversation.AssistantToolCalls(entry.Turn.Message) {
				originalQuestions, err := ParseAskUserCallArguments(call.Arguments)
				if err != nil {
					t.Fatal(err)
				}
				if reflect.DeepEqual(originalQuestions, want) {
					t.Fatal("test failed to distinguish original from executed content")
				}
			}
		}
		if entry.Turn.Kind != schema.TurnToolResults {
			continue
		}
		for _, part := range entry.Turn.Message.Content {
			if part.ToolResult == nil || part.ToolResult.Name != "ask_user" {
				continue
			}
			found++
			if part.ToolResult.IsError {
				t.Fatal("ask execution failed")
			}
			var state struct {
				Version   int                      `json:"version"`
				Questions []schema.AskUserQuestion `json:"questions"`
			}
			if err := json.Unmarshal(part.ToolResult.ToolState, &state); err != nil {
				t.Fatalf("successful validated ask has no canonical persisted state: %v", err)
			}
			if state.Version != 1 || !reflect.DeepEqual(state.Questions, want) {
				t.Fatalf("canonical state lost executed public fields: %+v", state)
			}
		}
	}
	if found != 2 {
		t.Fatal("successful result not persisted")
	}
	meta := s.Meta()
	dir := s.stateDir
	s.Close()
	restored := restoreAskSession(t, meta, dir)
	if got, _ := restored.PendingAskSnapshot(); got == nil || got.Count != 2*len(want) {
		t.Fatalf("restore lost executed batch: %+v", got)
	}
	restored.mu.Lock()
	pending := append([]admission.AskQuestion(nil), restored.questions.Questions()...)
	restored.mu.Unlock()
	_, restoredState := restored.PendingAskSnapshot()
	if !reflect.DeepEqual(restoredState.Calls, refs.Calls) {
		t.Fatalf("restored refs=%+v want %+v", restoredState, refs)
	}
	for _, entry := range transcripttest.ReadPersistedEntries(t, dir, restored.ID()) {
		if entry.Turn.Kind == schema.TurnAssistant && !reflect.DeepEqual(entry.Turn.ConversationProvenance, origin) {
			t.Fatal("restore changed origin")
		}
	}
	for i, q := range pending {
		if q.Question != want[i%len(want)].Question {
			t.Fatal("restore used original instead of executed question")
		}
	}
}

func TestVoicePendingAsk_FreeTextRetryClearsOnce(t *testing.T) {
	t.Parallel()
	s, adapter := newDurableAdmissionAskSessionWithAdapter(t, SessionConfig{})
	seedDurableAdmissionAsk(t, s)
	_, before := s.PendingAskSnapshot()
	if len(before.Calls) != 1 {
		t.Fatalf("ask not owned: %+v", before)
	}
	adapter.appendSteps(func(req llm.Request) llm.Response {
		if !agenttest.RequestContainsUserMarker(req, "free-text-729 neither option, keep order 2 then 1") {
			t.Fatal("free text did not reach provider unchanged")
		}
		return agenttest.CommunicateResponse(true, "output-729")
	})
	params := appwire.TurnStartParams{ClientMutationID: "answer-729", Input: []appwire.InputItem{{Type: "text", Text: "free-text-729 neither option, keep order 2 then 1"}}}
	if _, err := s.AcceptClientMutationStart(params); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := s.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim=%v err=%v", ok, err)
	}
	if _, err := s.ProcessInput(withQueuedClientMutation(tripwireCtx(t), claimed), params.Input[0].Text, nil); err != nil {
		t.Fatal(err)
	}
	_, after := s.PendingAskSnapshot()
	if after == nil || len(after.Calls) != 0 || after.Revision <= before.Revision {
		t.Fatalf("answer did not clear owned calls: %+v", after)
	}
	if _, err := s.AcceptClientMutationStart(params); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.claimClientMutationStart(); err != nil || ok {
		t.Fatalf("completed retry became runnable again: claimed=%v err=%v", ok, err)
	}
	if _, got := s.PendingAskSnapshot(); got.Revision != after.Revision {
		t.Fatalf("retry cleared twice: before=%+v after=%+v", after, got)
	}
	answers := 0
	for _, entry := range transcripttest.ReadPersistedEntries(t, s.stateDir, s.ID()) {
		if entry.Turn.ClientMutationID == params.ClientMutationID && entry.Turn.Kind == schema.TurnUserInput {
			answers++
			if entry.Turn.Message.Text() != params.Input[0].Text || !reflect.DeepEqual(entry.Turn.AnswerToTurnIDs, []string{before.Calls[0].TurnID}) {
				t.Fatalf("answer changed payload or attribution: %+v", entry.Turn)
			}
		}
	}
	if answers != 1 || len(adapter.Requests()) != 2 {
		t.Fatalf("answers=%d provider requests=%d", answers, len(adapter.Requests()))
	}
	meta, dir := s.Meta(), s.stateDir
	s.Close()
	restored := restoreAskSession(t, meta, dir)
	if _, got := restored.PendingAskSnapshot(); got == nil || len(got.Calls) != 0 || restored.HasPendingAsk() {
		t.Fatalf("resolved ask resurrected: %+v", got)
	}
}

func TestVoicePendingAsk_RejectedCallsHaveNoCanonicalState(t *testing.T) {
	t.Parallel()
	for _, denied := range []bool{false, true} {
		t.Run(map[bool]string{false: "invalid", true: "denied"}[denied], func(t *testing.T) {
			args := agenttest.AskUserArgsValid()
			if !denied {
				args["questions"].([]any)[0].(map[string]any)["options"] = []any{map[string]any{"label": "same", "description": "a"}, map[string]any{"label": "same", "description": "b"}}
			}
			s := newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(t.TempDir()), withSteps(func(llm.Request) llm.Response {
				return agenttest.ToolCallResponse(agenttest.AskUserCall("rejected", args))
			}, func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "done") }))
			if denied {
				runner := hooks.NewRunner(nil, "")
				runner.Add(plugin.HookPreToolUse, plugin.RegisteredHook{Matcher: "AskUserQuestion", Type: "command", Command: `printf '%s' '{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny"}}'`, Timeout: 5})
				s.hookRunner = runner
			}
			if _, err := s.ProcessInput(tripwireCtx(t), "input-93", nil); err != nil {
				t.Fatal(err)
			}
			result, ok := findToolResultInHistory(s.history, "rejected")
			if !ok || !result.IsError || len(result.ToolState) != 0 {
				t.Fatalf("rejected call exposed canonical state: %+v", result)
			}
			if _, pending := s.PendingAskSnapshot(); s.HasPendingAsk() || len(pending.Calls) != 0 {
				t.Fatal("rejected ask acquired pending ownership")
			}
		})
	}
}

func TestVoicePendingAsk_InternalFoldDuringHumanNote(t *testing.T) {
	t.Parallel()
	summarize := func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nPending work retained.\n[END SUMMARY]")}
	}
	s := newScriptedSummaryCompactSession(t, "pending-fold-cheap", summarize, withConfig(minimalTestSessionConfig(t)), withStateDir(t.TempDir()))
	response := func(llm.Request) llm.Response { return agenttest.CommunicateResponse(true, "output-73") }
	askStep := func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(agenttest.AskUserCall("before-fold", agenttest.AskUserArgsValid()))
	}
	s.client.Register(newFakeAdapter("openai", append(append(agenttest.RepeatSteps(response, 4), askStep), response)...))
	for range 5 {
		if _, err := s.ProcessInput(tripwireCtx(t), "input-73", nil); err != nil {
			t.Fatal(err)
		}
	}
	_, refs := s.PendingAskSnapshot()
	if len(refs.Calls) != 1 {
		t.Fatal("pending ask setup failed")
	}
	original, ok := findToolResultInHistory(s.history, "before-fold")
	if !ok || len(original.ToolState) == 0 {
		t.Fatal("pending source has no canonical state")
	}
	originFor := func(history []schema.Turn) *schema.ConversationOutputProvenance {
		for _, turn := range history {
			for _, call := range conversation.AssistantToolCalls(turn.Message) {
				if call.ID == "before-fold" {
					return turn.ConversationProvenance
				}
			}
		}
		return nil
	}
	origin := originFor(s.history)
	if origin == nil {
		t.Fatal("pending source has no recorded request provenance")
	}
	if err := s.Compact(tripwireCtx(t)); err == nil {
		t.Fatal("explicit compact accepted pending ask")
	}
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return "", nil }
	s.contextMgr.CheckpointThreshold = 2
	s.contextMgr.SummarizeThreshold = 0.5
	s.contextMgr.PreserveRecentTurns = 0
	forcePressureAbove(t, s, 0.92)
	if _, err := s.SetHumanNote("note-73", "note-content-73"); err != nil {
		t.Fatal(err)
	}
	if _, ran, err := s.ProcessPendingUserInput(tripwireCtx(t), nil); err != nil || !ran {
		t.Fatalf("note round ran=%v err=%v", ran, err)
	}
	folded := false
	for _, entry := range transcripttest.ReadPersistedEntries(t, s.stateDir, s.ID()) {
		folded = folded || entry.Turn.Kind == schema.TurnSummary
	}
	if !folded {
		t.Fatal("scenario never triggered real internal fold")
	}
	if _, pending := s.PendingAskSnapshot(); !reflect.DeepEqual(pending.Calls, refs.Calls) {
		t.Fatalf("live fold lost pending refs: %+v", pending)
	}
	if !reflect.DeepEqual(originFor(s.history), origin) {
		t.Fatal("live fold changed pending source provenance")
	}
	meta, dir := s.Meta(), s.stateDir
	s.Close()
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", response))
	client.Register(&agenttest.ScriptedAdapter{Provider: "pending-fold-cheap", Responder: summarize})
	restored, err := RestoreSessionFromMeta(client, withTestSessionNamer(client, WithCheapModel(NewOpenAIProfile("gpt-5.2"), "pending-fold-cheap/model")), execenv.NewLocalExecutionEnvironment(dir), meta, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restored.Close)
	if _, pending := restored.PendingAskSnapshot(); !reflect.DeepEqual(pending.Calls, refs.Calls) {
		t.Fatalf("internal fold lost pending source across restore: got=%+v want=%+v", pending, refs)
	}
	result, ok := findToolResultInHistory(restored.history, "before-fold")
	if !ok || string(result.ToolState) != string(original.ToolState) {
		t.Fatal("fold restore lost canonical public content")
	}
	if !reflect.DeepEqual(originFor(restored.history), origin) {
		t.Fatal("fold restore changed pending source provenance")
	}
	if _, err := restored.ProcessInput(tripwireCtx(t), "answer-73 outside the listed options", nil); err != nil {
		t.Fatal(err)
	}
	if _, pending := restored.PendingAskSnapshot(); restored.HasPendingAsk() || len(pending.Calls) != 0 {
		t.Fatal("ordinary answer did not release pending tail")
	}
	countSummaries := func() int {
		count := 0
		for _, entry := range transcripttest.ReadPersistedEntries(t, dir, restored.ID()) {
			if entry.Turn.Kind == schema.TurnSummary {
				count++
			}
		}
		return count
	}
	before := countSummaries()
	restored.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) { return "", nil }
	restored.contextMgr.PreserveRecentTurns = 0
	if err := restored.Compact(tripwireCtx(t)); err != nil {
		t.Fatal(err)
	}
	if countSummaries() <= before {
		t.Fatal("post-answer compaction did not persist a new summary")
	}
	meta = restored.Meta()
	restored.Close()
	final := restoreAskSession(t, meta, dir)
	if _, pending := final.PendingAskSnapshot(); final.HasPendingAsk() || len(pending.Calls) != 0 {
		t.Fatal("post-answer fold resurrected resolved source")
	}
}

// Legacy fixture records deliberately omit both canonical state and request
// provenance. Ordinary text restoration stays available without voice identity.
func TestVoicePendingAsk_LegacyRestoreStaysTextOnly(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(minimalTestSessionConfig(t)), withStateDir(t.TempDir()))
	call := agenttest.AskUserCall("legacy-call", agenttest.AskUserArgsValid())
	s.appendTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{{Kind: llm.ContentToolCall, ToolCall: &call}}})
	s.appendTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{Name: "ask_user", ToolCallID: call.ID, Content: "legacy-ack"}}}})
	meta, dir := s.Meta(), s.stateDir
	s.Close()
	restored := restoreAskSession(t, meta, dir)
	if question, _ := restored.PendingAskSnapshot(); !restored.HasPendingAsk() || question == nil {
		t.Fatal("legacy ordinary question was lost")
	}
	if _, got := restored.PendingAskSnapshot(); got == nil || len(got.Calls) != 0 {
		t.Fatalf("legacy restore synthesized canonical identity: %+v", got)
	}
	for _, entry := range transcripttest.ReadPersistedEntries(t, dir, restored.ID()) {
		if entry.Turn.ConversationProvenance != nil {
			t.Fatal("legacy origin synthesized")
		}
	}
	result, ok := findToolResultInHistory(restored.history, call.ID)
	if !ok || len(result.ToolState) != 0 {
		t.Fatalf("legacy content synthesized: %+v", result)
	}
}
