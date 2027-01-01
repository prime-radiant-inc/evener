package agent

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"weak"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/attentionfold"
	"primeradiant.com/evener/agent/internal/conversation"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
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
	cutoff, ok := attentionTransparentRecentCutoff(history, 0)
	if !ok || cutoff != 1 {
		t.Fatalf("cutoff=%d ok=%v, want 1 true for preserveRecent<=0", cutoff, ok)
	}
	// Empty history with preserveRecent > 0.
	cutoff, ok = attentionTransparentRecentCutoff(nil, 5)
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
	cutoff, ok = attentionTransparentRecentCutoff(history, 1)
	if !ok {
		t.Fatalf("expected ok=true, got cutoff=%d", cutoff)
	}
	if cutoff != 2 {
		t.Errorf("cutoff = %d, want 2", cutoff)
	}
	// preserveRecent=2: need both visible turns. The 2nd visible turn is
	// at index 0. Walking from i-1=-1 finds nothing, so returns (0, false).
	cutoff, ok = attentionTransparentRecentCutoff(history, 2)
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
