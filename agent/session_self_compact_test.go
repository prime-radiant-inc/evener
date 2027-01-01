package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/diagnostic"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/attentionfold"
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

// assertInFlightBaselineAfterFold seeds the numbered history, marks the third
// turn from the end as the in-flight boundary, runs fold, and verifies the
// post-fold boundary names that same turn's actual position by content.
func assertInFlightBaselineAfterFold(t *testing.T, withGoalSteering bool, fold func(*Session) error) {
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

	if err := fold(s); err != nil {
		t.Fatalf("fold: %v", err)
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
	assertInFlightBaselineAfterFold(t, withGoalSteering, func(s *Session) error {
		if err := s.requestForceCompact("drop the file dumps"); err != nil {
			return err
		}
		s.applyPendingForceCompact(context.Background())
		return nil
	})
}

func TestApplyPendingForceCompact_AdjustsTurnHistoryBaselineOnFold(t *testing.T) {
	t.Parallel()
	testApplyPendingForceCompactAdjustsBaseline(t, false)
}

func TestApplyPendingForceCompact_AdjustsTurnHistoryBaselineOnFold_WithInjectedSteering(t *testing.T) {
	t.Parallel()
	testApplyPendingForceCompactAdjustsBaseline(t, true)
}

// newBlockingFoldSession builds a session whose first cheap-model summary call
// blocks until proceed is called, so a test can observe or mutate history
// while a fold is in flight. Later summary calls complete immediately, and
// blockedSummary names the summary the blocked attempt returns.
func newBlockingFoldSession(t *testing.T, provider, blockedSummary string, opts ...sessionOpt) (*Session, <-chan struct{}, func()) {
	t.Helper()
	entered := make(chan struct{})
	proceed := make(chan struct{})
	var calls atomic.Int32
	s := newScriptedSummaryCompactSession(t, provider, func(llm.Request) llm.Response {
		if calls.Add(1) == 1 {
			close(entered)
			<-proceed
		}
		summary := blockedSummary
		if summary == "" {
			summary = "summary"
		}
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\n" + summary + "\n[END SUMMARY]")}
	}, opts...)
	seedNumberedSessionHistory(t, s, 12) // > PreserveRecentTurns(6): forces an actual checkpoint fold, and ForceCompact always attempts Layer 2 given a real client
	return s, entered, func() { close(proceed) }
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
	s, entered, proceed := newBlockingFoldSession(t, blockingProvider, "")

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

	proceed() // let the fold finish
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
	assertInFlightBaselineAfterFold(t, false, func(s *Session) error {
		return s.Compact(context.Background())
	})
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
	s, entered, proceed := newBlockingFoldSession(t, blockingProvider, "")

	compactErr := make(chan error, 1)
	go func() {
		compactErr <- s.Compact(context.Background())
	}()

	<-entered // the fold is now blocked inside Layer 2's LLM call, past its unlocked snapshot

	const concurrentText = "concurrent append during fold"
	s.mu.Lock()
	s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User(concurrentText)))
	s.mu.Unlock()

	proceed() // let the fold finish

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
	s, entered, proceed := newBlockingFoldSession(t, blockingProvider, "A's stale first-attempt summary")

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

	proceed() // let A's blocked call return its (now-stale) result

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
	s, entered, proceed := newBlockingFoldSession(t, blockingProvider, "") // the removed turn below (appended last) survives the fold as a distinct, preserved turn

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

	proceed() // let the blocked fold's first attempt finish (its retry, if any, answers immediately)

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
	dir := t.TempDir()
	s, entered, proceed := newBlockingFoldSession(t, blockingProvider, "", withStateDir(dir))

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

	proceed() // let the blocked (losing) attempt's LLM call return; Compact()'s built-in retry then re-folds against the competing publish's result and wins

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
func seedSelfCompactHistory(sess *Session, n int) []schema.Turn {
	hist := makeSteeringSeed(n)
	sess.mu.Lock()
	sess.history = hist
	sess.mu.Unlock()
	return hist
}

// An elicited note pins once and suppresses repeat elicitation for the cycle.
func TestMaybeElicitNoteBeforeCompaction_PinsElicitedNote(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	drainSessionEvents(sess)
	// Force "compaction imminent" and a non-empty foldable prefix.
	sess.contextMgr.CheckpointThreshold = 0
	sess.contextMgr.PreserveRecentTurns = 0
	hist := seedSelfCompactHistory(sess, 3)

	var gotFoldable int
	sess.elicitNoteFn = func(_ context.Context, foldable []schema.Turn) (string, error) {
		gotFoldable = len(foldable)
		return "KEEP_THIS_VERBATIM", nil
	}
	sess.maybeElicitNoteBeforeCompaction(context.Background(), hist, 0)
	if gotFoldable != 3 {
		t.Fatalf("foldable len = %d, want 3", gotFoldable)
	}
	if got := sess.pinnedNote(); got != "KEEP_THIS_VERBATIM" {
		t.Fatalf("PinnedNote = %q, want elicited note", got)
	}

	// A second call is a no-op: the note is already pinned (per-cycle latch).
	sess.elicitNoteFn = func(_ context.Context, _ []schema.Turn) (string, error) {
		t.Fatal("elicit must not run when a note is already pinned")
		return "", nil
	}
	sess.maybeElicitNoteBeforeCompaction(context.Background(), hist, 0)
}

func TestMaybeElicitNoteBeforeCompaction_ErrorWarns(t *testing.T) {
	t.Parallel()
	warningFor := func(err error, source diagnostic.Source) string {
		t.Helper()
		sess := newSession(t)
		warnings := newChanCollector()
		go warnings.drain(sess)
		sess.contextMgr.CheckpointThreshold = 0
		sess.contextMgr.PreserveRecentTurns = 0
		hist := seedSelfCompactHistory(sess, 2)
		calls := 0
		sess.elicitNoteFn = func(_ context.Context, foldable []schema.Turn) (string, error) {
			calls++
			if len(foldable) != len(hist) {
				t.Errorf("elicited over %d turns, want %d", len(foldable), len(hist))
			}
			return "", err
		}
		sess.maybeElicitNoteBeforeCompaction(context.Background(), hist, 0)
		if note := sess.pinnedNote(); calls != 1 || note != "" {
			t.Errorf("elicitation calls = %d, pinned note = %q; want one failed attempt and no note", calls, note)
		}
		sess.Close()
		<-warnings.done
		got := warnings.warnings()
		if len(got) != 1 {
			t.Fatalf("want one %s warning, got %+v", source, got)
		}
		w := got[0]
		if w.Source != string(source) || strings.TrimSpace(w.Message) == "" ||
			strings.TrimSpace(w.Title) == "" || strings.TrimSpace(w.Hint) == "" {
			t.Fatalf("want a structured %s warning, got %+v", source, w)
		}
		return w.Message
	}
	generic := warningFor(errors.New("boom"), diagnostic.SourceEvener)
	timeout := warningFor(llm.NewRequestTimeoutError("fixture-note-provider", "fixture-note-timeout", nil), diagnostic.SourceProvider)
	if generic != timeout {
		t.Error("the bare elicitation warning changed with the error cause")
	}
}

func TestMaybeElicitNoteBeforeCompaction_FiresWhenEnabledAndHighPressure(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	// on by default (no flag needed)
	s.elicitNoteFn = func(ctx context.Context, h []schema.Turn) (string, error) { return "STUB elicited note", nil }
	seedSessionHistory(t, s, 10)
	forcePressureAbove(t, s, s.contextMgr.CheckpointThreshold)

	s.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s), 0)
	if got := s.pinnedNote(); got != "STUB elicited note" {
		t.Fatalf("expected elicited note pinned, got %q", got)
	}
}

func TestMaybeElicitNoteBeforeCompaction_NoopWhenLowPressure(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.elicitNoteFn = func(ctx context.Context, h []schema.Turn) (string, error) { return "SHOULD NOT FIRE", nil }
	seedSessionHistory(t, s, 10)

	// low pressure (below CheckpointThreshold) — no compaction imminent
	s.contextMgr.RecordInputTokens(1, len(currentHistory(t, s)), "") // ~0 pressure
	s.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s), 0)
	if s.pinnedNote() != "" {
		t.Fatal("low pressure: no compaction imminent, should not elicit")
	}
}

func TestMaybeElicitNoteBeforeCompaction_AttentionResolutionDoesNotCreateFoldableHistory(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	called := false
	s.elicitNoteFn = func(context.Context, []schema.Turn) (string, error) {
		called = true
		return "should not be elicited", nil
	}
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("must stay")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("recent answer")),
	}
	for i := range 6 {
		marker := delegateAttentionResolutionTurn(fmt.Sprintf("private-%d", i), attentionfold.Consumed)
		history = append(history, marker)
	}
	history = append(history, schema.NewTurn(schema.TurnUserInput, llm.User("latest")))
	s.contextMgr.RecordInputTokens(s.contextMgr.EstimateUsage(nil, 0).Window, len(history), "")
	s.maybeElicitNoteBeforeCompaction(context.Background(), history, 0)
	if called {
		t.Fatal("private resolution markers created a lossy foldable prefix")
	}
}

// TestMaybeElicitNoteBeforeCompaction_SkipsWhenNoteAlreadySet proves the
// don't-overwrite rule: with a note already set (e.g. the agent's compact-tool
// note), high pressure must NOT trigger elicitation — the agent's note wins, and
// the side LLM call is skipped (the per-compaction latch).
func TestMaybeElicitNoteBeforeCompaction_SkipsWhenNoteAlreadySet(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	called := false
	s.elicitNoteFn = func(ctx context.Context, h []schema.Turn) (string, error) {
		called = true
		return "ELICITED — SHOULD NOT REPLACE", nil
	}
	s.setPinnedNote("AGENT'S OWN NOTE")
	seedSessionHistory(t, s, 10)
	forcePressureAbove(t, s, s.contextMgr.CheckpointThreshold)

	s.maybeElicitNoteBeforeCompaction(context.Background(), currentHistory(t, s), 0)
	if called {
		t.Fatal("elicitor must not be called when a note is already set")
	}
	if got := s.pinnedNote(); got != "AGENT'S OWN NOTE" {
		t.Fatalf("agent note must be preserved, got %q", got)
	}
}

// TestMaybeNudgeSelfCompact_NudgesOnceThenLatches covers the WarnThreshold
// nudge and its per-compaction latch.
func TestMaybeNudgeSelfCompact_NudgesOnceThenLatches(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	drainSessionEvents(sess)
	sess.contextMgr.WarnThreshold = 0
	seedSelfCompactHistory(sess, 2)

	if !sess.maybeNudgeSelfCompact(0) {
		t.Fatal("first nudge did not fire")
	}
	if sess.maybeNudgeSelfCompact(0) {
		t.Fatal("second nudge fired despite latch")
	}
	steered := sess.drainSteering()
	if len(steered) != 1 || !strings.Contains(steered[0].Text, "compact_context") {
		t.Fatalf("steered = %+v, want a single self-compact nudge naming compact_context", steered)
	}
}

func TestNudge_FiresOnceUntilCompaction(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	forcePressureAbove(t, s, s.contextMgr.WarnThreshold)

	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge should fire when pressure crosses WarnThreshold and latch is clear")
	}
	// The nudge must reach the model: it is queued as steering, which the round
	// loop drains into history before the next model call.
	if got := s.SteeringQueueSnapshot(); len(got) != 1 || !strings.Contains(got[0].Text, "compact_context") {
		t.Fatalf("nudge did not queue a steering message naming the compact_context tool: %+v", got)
	}
	if s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge must not re-fire until after a compaction")
	}

	// A compaction resets the latch.
	if err := s.requestForceCompact(""); err != nil {
		t.Fatal(err)
	}
	s.applyPendingForceCompact(context.Background())
	forcePressureAbove(t, s, s.contextMgr.WarnThreshold)
	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge should fire again after a compaction reset the latch")
	}
}

// TestNudge_ResetsOnSessionCompact verifies Session.Compact (the idle/explicit
// path, distinct from applyPendingForceCompact) also clears the latch so the
// nudge can fire again afterward.
func TestNudge_ResetsOnSessionCompact(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	forcePressureAbove(t, s, s.contextMgr.WarnThreshold)
	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge should fire on first crossing")
	}
	if err := s.Compact(context.Background()); err != nil {
		t.Fatal(err)
	}
	forcePressureAbove(t, s, s.contextMgr.WarnThreshold)
	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge should fire again after Session.Compact reset the latch")
	}
}

// TestNudge_ResetsOnAutomaticCompaction verifies that the nudge latch resets via
// the shared compactionEmitFunc path — the same emit site used by ALL compaction
// paths (auto ManageContext, content-filter recovery, and both force paths).
// Driving the shared emit site directly is the correct test: it proves the reset
// is wired to the mechanism that every path flows through, not just the force paths.
func TestNudge_ResetsOnAutomaticCompaction(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)

	// Arm the latch as if a nudge already fired.
	s.mu.Lock()
	s.nudgedSinceCompact = true
	s.mu.Unlock()

	// Invoke compactionEmitFunc and fire EventContextCompaction through it.
	// This is the shared emit site that all compaction paths (auto, content-filter,
	// and force) route through; the latch reset must live here.
	hist := makeSteeringSeed(2)
	_, emitFn, flush, _ := s.compactionEmitFunc(context.Background(), &hist)
	emitFn(events.EventContextCompaction, events.ContextCompactionData{Layer: "test"})
	flush()

	s.mu.Lock()
	stuck := s.nudgedSinceCompact
	s.mu.Unlock()
	if stuck {
		t.Fatal("nudge latch must reset when EventContextCompaction flows through compactionEmitFunc (auto-compaction path)")
	}
}

// TestNudge_SilentBelowThreshold verifies no nudge fires when pressure is below
// WarnThreshold and the latch stays clear.
func TestNudge_SilentBelowThreshold(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	if s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge must not fire below WarnThreshold")
	}
	s.mu.Lock()
	latched := s.nudgedSinceCompact
	s.mu.Unlock()
	if latched {
		t.Fatal("latch must stay clear when pressure is below threshold")
	}
}

// TestSelfCompactWithoutContextManagerDoesNothing covers the guard for a
// session that has no context manager: nothing is elicited or nudged.
func TestSelfCompactWithoutContextManagerDoesNothing(t *testing.T) {
	t.Parallel()
	sess := &Session{}
	sess.maybeElicitNoteBeforeCompaction(context.Background(), nil, 0)
	if got := sess.pinnedNote(); got != "" {
		t.Fatalf("PinnedNote = %q, want empty", got)
	}
	if sess.maybeNudgeSelfCompact(0) {
		t.Fatal("nudged a session with no context manager")
	}
}
