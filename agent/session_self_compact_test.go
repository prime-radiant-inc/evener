package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/llm"
)

func TestSetPinnedNote_AndClear(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.setPinnedNote("remember the API signature")
	if got := s.pinnedNote(); got != "remember the API signature" {
		t.Fatalf("note not stored: %q", got)
	}
	s.setPinnedNote("")
	if got := s.pinnedNote(); got != "" {
		t.Fatalf("empty note should clear: %q", got)
	}
}

func TestRequestForceCompact_OnePerRound(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	if err := s.requestForceCompact("drop logs"); err != nil {
		t.Fatalf("first request should succeed: %v", err)
	}
	if err := s.requestForceCompact("drop more"); err == nil {
		t.Fatal("second request in the same round must error")
	}
	instr, ok := s.takeForceRequest()
	if !ok || instr != "drop logs" {
		t.Fatalf("takeForceRequest = %q,%v", instr, ok)
	}
	if err := s.requestForceCompact("next round"); err != nil {
		t.Fatalf("after consume, a new request should succeed: %v", err)
	}
}

func TestApplyPendingForceCompact_CompactsWithNote(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	seedSessionHistory(t, s, 14) // >PreserveRecentTurns ordinary turns
	const note = "REMEMBER: API is Foo(ctx, id)"
	s.setPinnedNote(note)
	if err := s.requestForceCompact("drop the file dumps"); err != nil {
		t.Fatal(err)
	}

	s.applyPendingForceCompact(context.Background())

	if _, ok := s.takeForceRequest(); ok {
		t.Fatal("force request should be consumed by applyPendingForceCompact")
	}
	h := currentHistory(t, s)
	if len(h) >= 14 {
		t.Fatalf("history not compacted: %d turns remain", len(h))
	}
	requireNoteHandoffs(t, h, note, 1)
	if s.pinnedNote() != "" {
		t.Fatalf("note must be cleared after the compaction consumed it, still have %q", s.pinnedNote())
	}
}

func TestApplyPendingForceCompact_NoRequest_NoOp(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	seedSessionHistory(t, s, 14)
	before := len(currentHistory(t, s))
	s.applyPendingForceCompact(context.Background()) // no pending request
	if len(currentHistory(t, s)) != before {
		t.Fatal("with no pending request, applyPendingForceCompact must be a no-op")
	}
}

// TestApplyPendingForceCompact_AdjustsTurnHistoryBaselineOnFold pins issue
// #798 (folded into #634): applyPendingForceCompact — the agent's own
// compact_context tool, run at every round tail (session_lifecycle.go) — runs
// the identical ForceCompact fold as the content-filter retry path
// (handleModelError's modelErrorContentFilterRetry, already fixed) but was
// never wired to the paired boundary shrink, so replay.Boundaries.InFlight silently
// drifted right every time an agent self-compacted mid-turn via
// compact_context — the exact symptom issue #634 was filed to eliminate,
// reachable through a third path. Ground-truthed the same way as the
// content-filter and ManageContext pins: find the in-flight turn's actual
// post-fold position by content, not a hand-derived formula.
// testApplyPendingForceCompactAdjustsBaseline parameterizes
// TestApplyPendingForceCompact_AdjustsTurnHistoryBaselineOnFold with an
// injected-steering variant, mirroring testContentFilterRecoveryAdjustsBaseline
// and testManageContextShrinksBaselineOnFold: withGoalSteering activates a
// goal before the fold so goalCompactionSteering injects one turn through
// runPreCompactHook, verifying the injected count is correctly threaded
// through this entry point too, not just the two already covered.
func testApplyPendingForceCompactAdjustsBaseline(t *testing.T, withGoalSteering bool) {
	t.Helper()
	s := newTestSession(t)
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual checkpoint fold
	if withGoalSteering {
		s.getOrCreateGoalStore().Set("Ship the feature", time.Now()) // goalCompactionSteering injects 1 turn, unconsumed, every fold
	}

	preHistory := currentHistory(t, s)
	baselineIdx := len(preHistory) - 3 // last 3 turns simulate the in-flight turn
	baselineText := preHistory[baselineIdx].Message.Text()
	s.mu.Lock()
	s.turnBoundaries.InFlight = baselineIdx
	s.mu.Unlock()

	if err := s.requestForceCompact("drop the file dumps"); err != nil {
		t.Fatal(err)
	}
	s.applyPendingForceCompact(context.Background())

	postHistory := currentHistory(t, s)
	if len(postHistory) >= len(preHistory) {
		t.Fatalf("test setup didn't force an actual fold: history len %d -> %d", len(preHistory), len(postHistory))
	}
	wantBaseline := indexOfTurnText(postHistory, baselineText)
	if wantBaseline < 0 {
		t.Fatalf("in-flight turn %q did not survive the fold — test setup invalid", baselineText)
	}

	s.mu.Lock()
	gotBaseline := s.turnBoundaries.InFlight
	s.mu.Unlock()

	if gotBaseline != wantBaseline {
		t.Errorf("replay.Boundaries.InFlight = %d after a %d-turn fold (history %d -> %d), want %d (the in-flight turn's actual post-fold index)",
			gotBaseline, len(preHistory)-len(postHistory), len(preHistory), len(postHistory), wantBaseline)
	}
}

func TestApplyPendingForceCompact_AdjustsTurnHistoryBaselineOnFold(t *testing.T) {
	t.Parallel()
	testApplyPendingForceCompactAdjustsBaseline(t, false)
}

func TestApplyPendingForceCompact_AdjustsTurnHistoryBaselineOnFold_WithInjectedSteering(t *testing.T) {
	t.Parallel()
	testApplyPendingForceCompactAdjustsBaseline(t, true)
}

// TestApplyPendingForceCompact_PreservesConcurrentAppendDuringSlowFold pins
// merge-back for applyPendingForceCompact (the agent's own compact_context
// tool, run at every round tail): it snapshots s.history and folds UNLOCKED
// (ForceCompact's Layer 2 summarization can be slow), so republishing the
// snapshot unconditionally would silently drop a turn appended to s.history
// by another goroutine while the fold ran (e.g. a queued tool result), which
// sits past the snapshot's length — the same data-loss class Compact()
// guards against.
//
// No sleep-based synchronization: a scripted cheap-model adapter blocks on a
// channel inside Layer 2's LLM call, mirroring
// TestSessionCompact_PreservesConcurrentAppendDuringSlowFold's approach for
// this different entry point.
func TestApplyPendingForceCompact_PreservesConcurrentAppendDuringSlowFold(t *testing.T) {
	t.Parallel()
	const blockingProvider = "apfc-blocking-cheap"
	entered := make(chan struct{})
	proceed := make(chan struct{})
	s := newScriptedSummaryCompactSession(t, blockingProvider, func(llm.Request) llm.Response {
		close(entered)
		<-proceed
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	})
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual checkpoint fold, and ForceCompact always attempts Layer 2 given a real client

	if err := s.requestForceCompact("drop the file dumps"); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	go func() {
		s.applyPendingForceCompact(context.Background())
		close(done)
	}()

	<-entered // the fold is now blocked inside Layer 2's LLM call, past its unlocked snapshot

	const concurrentText = "concurrent append during self-compact fold"
	s.mu.Lock()
	s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User(concurrentText)))
	s.mu.Unlock()

	close(proceed) // let the fold finish
	<-done

	if indexOfTurnText(currentHistory(t, s), concurrentText) < 0 {
		t.Fatal("turn appended to s.history while applyPendingForceCompact's fold ran unlocked did not survive publication")
	}
}

// TestSessionCompact_AdjustsTurnHistoryBaselineOnFold pins Session.Compact()
// (the /compact command) as a mid-turn publisher: the server exposes
// /compact while a thread is active, and askPendingCount()>0 — Compact's
// only guard — does not check whether a round loop is active, so a mid-turn
// Compact() is reachable the same way applyPendingForceCompact and the
// content-filter retry are. It runs the identical ForceCompact fold as those
// two and must apply the paired boundary shrink the same way; ground-truthed
// the same way as the other three entry points.
func TestSessionCompact_AdjustsTurnHistoryBaselineOnFold(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual checkpoint fold

	preHistory := currentHistory(t, s)
	baselineIdx := len(preHistory) - 3 // last 3 turns simulate the in-flight turn (mid-turn Compact())
	baselineText := preHistory[baselineIdx].Message.Text()
	s.mu.Lock()
	s.turnBoundaries.InFlight = baselineIdx
	s.mu.Unlock()

	if err := s.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	postHistory := currentHistory(t, s)
	if len(postHistory) >= len(preHistory) {
		t.Fatalf("test setup didn't force an actual fold: history len %d -> %d", len(preHistory), len(postHistory))
	}
	wantBaseline := indexOfTurnText(postHistory, baselineText)
	if wantBaseline < 0 {
		t.Fatalf("in-flight turn %q did not survive the fold — test setup invalid", baselineText)
	}

	s.mu.Lock()
	gotBaseline := s.turnBoundaries.InFlight
	s.mu.Unlock()

	if gotBaseline != wantBaseline {
		t.Errorf("replay.Boundaries.InFlight = %d after a %d-turn fold (history %d -> %d), want %d (the in-flight turn's actual post-fold index)",
			gotBaseline, len(preHistory)-len(postHistory), len(preHistory), len(postHistory), wantBaseline)
	}
}

// TestSessionCompact_PreservesConcurrentAppendDuringSlowFold pins merge-back
// for Compact(): it snapshots s.history and folds UNLOCKED (ForceCompact's
// Layer 2 summarization can be slow -- a real LLM call), so republishing the
// snapshot unconditionally would drop a turn appended to s.history by
// another goroutine while the fold is in flight (e.g. a concurrent tool
// result), which sits past the snapshot's length. The baseline wiring makes
// every ForceCompact/ManageContext caller load-bearing, so this is a real
// defect class, not a theoretical one.
//
// No sleep-based synchronization: a scripted cheap-model adapter blocks on a
// channel inside Layer 2's LLM call (a real seam ForceCompact always reaches
// given a real client and >PreserveRecentTurns history -- see
// seedNumberedSessionHistory's callers elsewhere in this file), so the test
// deterministically controls exactly when the concurrent append happens
// relative to the fold's unlocked window.
func TestSessionCompact_PreservesConcurrentAppendDuringSlowFold(t *testing.T) {
	t.Parallel()
	const blockingProvider = "compact-blocking-cheap"
	entered := make(chan struct{})
	proceed := make(chan struct{})
	s := newScriptedSummaryCompactSession(t, blockingProvider, func(llm.Request) llm.Response {
		close(entered)
		<-proceed
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	})
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual checkpoint fold, and ForceCompact always attempts Layer 2 given a real client

	compactErr := make(chan error, 1)
	go func() {
		compactErr <- s.Compact(context.Background())
	}()

	<-entered // the fold is now blocked inside Layer 2's LLM call, past its unlocked snapshot

	const concurrentText = "concurrent append during fold"
	s.mu.Lock()
	s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User(concurrentText)))
	s.mu.Unlock()

	close(proceed) // let the fold finish

	if err := <-compactErr; err != nil {
		t.Fatalf("Compact: %v", err)
	}

	if indexOfTurnText(currentHistory(t, s), concurrentText) < 0 {
		t.Fatal("turn appended to s.history while Compact's fold ran unlocked did not survive publication")
	}
}

// TestSessionCompact_DoesNotClobberConcurrentCompaction pins conflict
// detection against a COMPETING fold, not just an ordinary append: a
// length-based merge that only checks whether s.history GREW past the
// snapshot length is insufficient, since a competing fold can leave s.history
// the same length (or shorter) while replacing its content entirely -- a
// stale snapshot would then unconditionally win, silently discarding the
// competing fold's work.
//
// Fold A snapshots and then blocks inside its Layer 2 LLM call. While
// blocked, a competing fold's publish is simulated directly via
// publishFoldedHistory -- the same primitive any real competing publisher
// (applyPendingForceCompact, the content-filter retry, or another Compact()
// call landing first) goes through, so this exercises exactly the conflict
// this fix protects against without needing a second concurrent LLM call.
// (A second real ForceCompact racing the same cheap-model route would itself
// serialize behind A's in-flight call via singlecall.Caller's single-flight
// probe -- a real, separate mechanism this test must not fight to stay
// focused on the history-publication race.) A is then unblocked, finds its
// publish conflicts with the competing one (s.historyRevision moved), and --
// via foldWithForceCompact's built-in retry -- re-folds against the
// now-current (competitor-published) history and publishes that instead. No
// sleep-based synchronization: the adapter blocks only until the test
// signals it.
func TestSessionCompact_DoesNotClobberConcurrentCompaction(t *testing.T) {
	t.Parallel()
	const blockingProvider = "compact-race-blocking-cheap"
	entered := make(chan struct{})
	proceed := make(chan struct{})
	s := newScriptedSummaryCompactSession(t, blockingProvider, func(llm.Request) llm.Response {
		close(entered)
		<-proceed
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nA's stale first-attempt summary\n[END SUMMARY]")}
	})
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual checkpoint fold

	errA := make(chan error, 1)
	go func() {
		errA <- s.Compact(context.Background()) // fold A: blocks inside its Layer 2 call
	}()

	<-entered // A is now blocked inside its Layer 2 call, past its unlocked snapshot

	// Simulate a competing fold's publish landing first, directly through
	// publishFoldedHistory -- the same seam every real ForceCompact/
	// ManageContext caller now shares.
	const competingMarker = "competing fold's published summary"
	competingResult := []schema.Turn{
		schema.NewTurn(schema.TurnSummary, llm.User("[CONTEXT SUMMARY]\n"+competingMarker+"\n[END SUMMARY]")),
	}
	s.mu.Lock()
	snapLen := len(s.history)
	snapRevision := s.historyRevision
	_, publishedCompeting := s.publishFoldedHistory(snapLen, snapRevision, competingResult)
	revisionAfterCompeting := s.historyRevision
	s.mu.Unlock()
	if !publishedCompeting {
		t.Fatal("test setup: the simulated competing publish itself unexpectedly conflicted")
	}

	close(proceed) // let A's blocked call return its (now-stale) result

	if err := <-errA; err != nil {
		t.Fatalf("Compact (A): %v", err)
	}

	final := currentHistory(t, s)
	foundCompeting := false
	for _, turn := range final {
		text := turn.Message.Text()
		if strings.Contains(text, "A's stale first-attempt summary") {
			t.Fatal("A's stale first-attempt summary reached s.history — it should have conflicted and retried instead of clobbering the competing publish")
		}
		if strings.Contains(text, competingMarker) {
			foundCompeting = true
		}
	}
	if !foundCompeting {
		t.Fatal("the competing fold's published content is gone — A's retry should have carried it forward (it's a single turn, well within PreserveRecentTurns, so A's retry fold cannot legitimately absorb it into a new checkpoint/summary either)")
	}

	s.mu.Lock()
	finalRevision := s.historyRevision
	s.mu.Unlock()
	if finalRevision < revisionAfterCompeting+1 {
		t.Fatalf("historyRevision = %d after the competing publish (%d) and A's retry; want at least %d — A's conflict should have produced a retried publish, not a silent no-op",
			finalRevision, revisionAfterCompeting, revisionAfterCompeting+1)
	}
}

// TestSessionCompact_DoesNotResurrectConcurrentlyRemovedAttentionTurn pins
// historyRevision's coverage of non-append mutations:
// removeUnverifiedDelegateAttentionTurn deleting a turn must bump it, because
// a fold snapshotted BEFORE such a removal still has the removed turn in its
// (stale) working copy -- with an unmoved revision, publishFoldedHistory's
// equality check would pass and the publish would resurrect the turn the
// removal deliberately discarded.
//
// Drives Compact() blocked mid-fold (past its unlocked snapshot, which still
// contains the turn), removes the turn via
// removeUnverifiedDelegateAttentionTurn while blocked (bumping
// historyRevision, per this round's fix), then unblocks: the fold must
// detect the conflict, retry against the now-current (turn already removed)
// history, and publish a result that does NOT resurrect it.
func TestSessionCompact_DoesNotResurrectConcurrentlyRemovedAttentionTurn(t *testing.T) {
	t.Parallel()
	const blockingProvider = "compact-attention-blocking-cheap"
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var callCount atomic.Int32
	s := newScriptedSummaryCompactSession(t, blockingProvider, func(llm.Request) llm.Response {
		if callCount.Add(1) == 1 {
			close(entered)
			<-proceed
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	})
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual checkpoint fold; the removed turn below (appended last) survives the fold as a distinct, preserved turn

	unverified := schema.NewTurn(schema.TurnSteering, llm.User("unverified delegate attention turn"))
	unverified.AttentionID = "att-1"
	s.mu.Lock()
	s.history = append(s.history, unverified)
	s.mu.Unlock()

	errA := make(chan error, 1)
	go func() {
		errA <- s.Compact(context.Background()) // blocks inside its first Layer 2 call, past its unlocked snapshot
	}()

	<-entered

	s.removeUnverifiedDelegateAttentionTurn(unverified)

	// Ground truth: the removal itself is synchronous and unconditional --
	// verify it actually took effect before trusting the rest of the test.
	for _, turn := range currentHistory(t, s) {
		if turn.AttentionID == "att-1" {
			t.Fatal("test setup: removeUnverifiedDelegateAttentionTurn did not remove the turn")
		}
	}

	close(proceed) // let the blocked fold's first attempt finish (its retry, if any, answers immediately per callCount above)

	if err := <-errA; err != nil {
		t.Fatalf("Compact: %v", err)
	}

	for _, turn := range currentHistory(t, s) {
		if turn.AttentionID == "att-1" {
			t.Fatal("the concurrently-removed attention turn was resurrected by a fold that snapshotted before the removal")
		}
	}
}

// TestFoldConflict_LosingAttemptDoesNotConsumeSideEffects pins side-effect
// staging: a fold attempt must not commit its side effects (pinned note
// consumption, transcript writes for its own steering turn) before the
// publish decision, or a losing attempt would clear the pinned note and write
// a transcript entry for a compaction that never took effect, and the retry
// that eventually wins would find the note already gone.
//
// Drives Compact() blocked mid-fold on its first attempt (which has already
// run runPreCompactHook, handing the note off into its own soon-to-be-
// discarded fold content) -- verifies the note and the transcript are
// untouched while that attempt is still in flight and hasn't published.
// Forces it to lose via a simulated competing publish, then unblocks:
// Compact()'s built-in retry re-folds against the now-current history and
// wins, and ONLY THEN must the note be consumed and the transcript entry
// written -- exactly once.
func TestFoldConflict_LosingAttemptDoesNotConsumeSideEffects(t *testing.T) {
	t.Parallel()
	const blockingProvider = "fold-side-effects-blocking-cheap"
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var callCount atomic.Int32
	dir := t.TempDir()
	s := newScriptedSummaryCompactSession(t, blockingProvider, func(llm.Request) llm.Response {
		if callCount.Add(1) == 1 {
			close(entered)
			<-proceed
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nsummary\n[END SUMMARY]")}
	}, withStateDir(dir))
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual checkpoint fold for the first (losing) attempt

	const note = "REMEMBER: the API signature"
	s.setPinnedNote(note)

	recordedTurns := func() []schema.Turn {
		var turns []schema.Turn
		for _, entry := range transcripttest.ReadPersistedEntries(t, dir, s.ID()) {
			turns = append(turns, entry.Turn)
		}
		return turns
	}

	errA := make(chan error, 1)
	go func() {
		errA <- s.Compact(context.Background()) // blocks inside its first attempt's Layer 2 call, AFTER runPreCompactHook already handed the note off into that attempt's own (soon-to-be-discarded) fold content
	}()

	<-entered

	// Nothing has published yet -- this attempt's side effects must still be
	// staged, not committed.
	if s.pinnedNote() == "" {
		t.Fatal("the pinned note was cleared before any fold won publication -- a losing attempt's side effects must not commit eagerly")
	}
	requireNoteHandoffs(t, recordedTurns(), note, 0)

	// Force the in-flight attempt to lose: a competing fold publishes first,
	// directly through publishFoldedHistory -- the same seam any real
	// competing publisher goes through.
	s.mu.Lock()
	snapLen := len(s.history)
	snapRevision := s.historyRevision
	_, competingOK := s.publishFoldedHistory(snapLen, snapRevision, []schema.Turn{schema.NewTurn(schema.TurnUserInput, llm.User("competing"))})
	s.mu.Unlock()
	if !competingOK {
		t.Fatal("test setup: competing publish itself conflicted")
	}

	close(proceed) // let the blocked (losing) attempt's LLM call return; Compact()'s built-in retry then re-folds against the competing publish's result and wins

	if err := <-errA; err != nil {
		t.Fatalf("Compact: %v", err)
	}

	// The winning retry -- not the losing first attempt -- must be what
	// consumed the note, exactly once: gone from s.pinnedNote(), handed off
	// exactly once into the published history, and written to the
	// transcript exactly once.
	if s.pinnedNote() != "" {
		t.Fatalf("note must be consumed by the winning retry, still have %q", s.pinnedNote())
	}
	requireNoteHandoffs(t, currentHistory(t, s), note, 1)
	requireNoteHandoffs(t, recordedTurns(), note, 1)
}

// TestPinnedNote_MetaRoundTrip verifies that setPinnedNote is captured by Meta()
// and survives a JSON marshal/unmarshal round-trip (the wire format used by
// SaveSessionMeta/LoadSessionMeta).
func TestPinnedNote_MetaRoundTrip(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.setPinnedNote("REMEMBER: resume me")
	meta := s.Meta()
	if meta.PinnedNote != "REMEMBER: resume me" {
		t.Fatalf("meta.PinnedNote = %q", meta.PinnedNote)
	}
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	var back schema.SessionMeta
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.PinnedNote != "REMEMBER: resume me" {
		t.Fatalf("json round-trip lost the note: %q", back.PinnedNote)
	}
}

// TestPinnedNote_SurvivesResume verifies that PinnedNote is restored when a
// session is reconstructed via RestoreSessionFromMeta. It uses the same
// RestoreSessionFromMeta helper that the real resume path uses, with a
// SessionMeta carrying PinnedNote set directly (mirroring how
// LoadSessionMeta would return it after SaveSessionMeta wrote it).
func TestPinnedNote_SurvivesResume(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	stateDir := t.TempDir()

	meta := schema.SessionMeta{
		ID:         "resume-pinned-note",
		ProfileID:  "openai",
		Model:      "gpt-5.2",
		PinnedNote: "REMEMBER: resume me",
	}

	restored, err := RestoreSessionFromMeta(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, stateDir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer restored.Close()

	if got := restored.pinnedNote(); got != "REMEMBER: resume me" {
		t.Fatalf("PinnedNote after resume = %q, want %q", got, "REMEMBER: resume me")
	}
}
