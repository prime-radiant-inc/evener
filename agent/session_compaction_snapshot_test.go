package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// The competing fold must be the only writer holding the transcript door.
// Suppress the request's own context-management fold before admitting inputs.
func seedFoldSnapshotInputs(t *testing.T, s *Session, prefix string) []string {
	t.Helper()
	s.mu.Lock()
	s.strategy = nil
	s.mu.Unlock()
	const rounds = 4
	final := func(llm.Request) llm.Response { return agenttest.FinalResponse(prefix + "-result") }
	s.client.Register(newFakeAdapter("openai", agenttest.RepeatSteps(final, rounds)...))
	for i := range rounds {
		if _, err := s.ProcessInput(context.Background(), fmt.Sprintf("%s-input-%d", prefix, i), nil); err != nil {
			t.Fatal(err)
		}
	}
	original := s.ConversationProvenance().AdmittedInputs
	if len(original) != rounds {
		t.Fatalf("admitted inputs before the fold = %v, want %d", original, rounds)
	}
	return original
}

// TestRequestSnapshotDuringFoldCommitKeepsCoverageKnown pins the pairing of a
// request's history snapshot with the transcript door. A fold publishes the
// compacted history — whose marker references the frontier the fold minted —
// and records that frontier in the chain only when its transcript commit
// writes the marker, all inside one hold of the door. A request snapshotting
// inside that span would resolve the marker's frontier against a chain that
// does not hold it yet: coverage resolution marks the conversation unknown for
// good and caches empty coverage for the folded inputs, and a later successful
// commit cannot repair that request. Here a Compact parks between its
// publication and its transcript commit while a request builds; the request's
// coverage must stay known and complete.
func TestRequestSnapshotDuringFoldCommitKeepsCoverageKnown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newScriptedSummaryCompactSession(t, "fold-commit-window-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque-fold-commit-window-summary\n[END SUMMARY]")}
	}, withConfig(minimalTestSessionConfig(t)), withStateDir(dir))
	original := seedFoldSnapshotInputs(t, s, "opaque-fold-commit-window")

	// Park the fold between its publication and its transcript commit: the
	// live history already references the minted frontier, and the chain does
	// not hold it yet.
	inWindow := make(chan struct{})
	releaseFold := make(chan struct{})
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeFoldTranscriptCommit = func() {
			close(inWindow)
			select {
			case <-releaseFold:
			// The park is released by the request goroutine, and a
			// snapshot that waits on the transcript door is exactly what this
			// bound exists to break: no completion signal can arrive while the
			// fold holds the door, so a hang here is the finding, not a slow
			// machine.
			case <-time.After(2 * time.Second):
				// A snapshot that holds the door cannot pass this park while
				// the fold holds it, so the timeout ends the park for both.
			}
		}
	})
	compactDone := make(chan error, 1)
	go func() { compactDone <- s.Compact(context.Background()) }()
	<-inWindow

	// The request builds against the parked fold. Its history snapshot runs
	// either mid-commit or behind the door, and either way must not adopt the
	// half-committed fold.
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.afterModelHistorySnapshot = func() { close(releaseFold) }
	})
	requestDone := make(chan error, 1)
	go func() {
		var timings events.RoundTimings
		_, err := s.prepareModelRequestWithError(context.Background(), 0, &timings)
		requestDone <- err
	}()
	if err := <-compactDone; err != nil {
		t.Fatalf("Compact: %v", err)
	}
	if err := <-requestDone; err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}

	// The scenario really ran: the fold compacted the seeded prefix and left
	// its marker in the live history, so a frontier was published for the
	// snapshot to observe.
	live := currentHistory(t, s)
	if at := indexOfTurnText(live, "opaque-fold-commit-window-input-0"); at >= 0 {
		t.Fatalf("the parked fold did not compact the seeded prefix: the first input still stands at %d, so the window under test never opened", at)
	}
	foundMarker := false
	for _, turn := range live {
		foundMarker = foundMarker || turn.Kind == schema.TurnCheckpoint || turn.Kind == schema.TurnSummary
	}
	if !foundMarker {
		t.Fatal("the parked fold left no compaction marker in the live history, so no frontier was published for the snapshot to observe")
	}

	s.mu.Lock()
	prepared := slices.Clone(s.conversation.preparedInputs)
	s.mu.Unlock()
	for _, id := range original {
		if !slices.Contains(prepared, id) {
			t.Fatalf("a request built while the fold committed lost the folded input %s: prepared=%v", id, prepared)
		}
	}
	if state := s.ConversationProvenance(); !state.Authoritative {
		t.Fatalf("a request built while the fold committed made the conversation unknown: state=%+v", state)
	}
}

// TestLeasedRequestSnapshotDuringFoldCommitKeepsCoverageKnown pins the same
// pairing on the leased-delegate path. A leased round presents the
// controller's own snapshot, taken after the round's first capture; a fold
// committing between the two reads leaves that snapshot holding the fold's
// marker while the staged coverage still describes the pre-fold chain, and
// resolving the marker's frontier against that map observes the fold
// half-committed. Here a Compact parks between its publication and its
// transcript commit while a leased request builds; the leased read must pair
// its history with the coverage of the same read, and the request's coverage
// must stay known and complete.
func TestLeasedRequestSnapshotDuringFoldCommitKeepsCoverageKnown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	s := newScriptedSummaryCompactSession(t, "leased-fold-commit-window-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque-leased-fold-commit-window-summary\n[END SUMMARY]")}
	}, withConfig(minimalTestSessionConfig(t)), withStateDir(dir))
	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	s.delegateController = c
	c.mu.Lock()
	c.live[lease.delegateID].bindFixtureRuntime(s)
	c.mu.Unlock()

	original := seedFoldSnapshotInputs(t, s, "opaque-leased-fold-commit-window")

	// The boundary only decides anything when a turn sits at or after it, so
	// the round being built needs a turn in flight. This one carries thinking
	// from an instance the target does not speak for, which means the N4
	// provenance rule would strip it: only the in-flight exemption keeps it.
	// It is the newest turn, so the pre-fold boundary points at it and the
	// fold moves that boundary left with the turn.
	const leasedInFlightText = "opaque-leased-fold-commit-window-in-flight"
	s.mu.Lock()
	inFlight := assistantThinkingTurn("other-work", "gpt-5.2", "gpt-5.2")
	inFlight.Message.Content[1].Text = leasedInFlightText
	s.history = append(s.history, inFlight)
	s.turnBoundaries.InFlight = len(s.history) - 1
	s.mu.Unlock()

	// The snapshot hook spawns the fold only after the round's first capture,
	// then holds the request between its two history reads until the fold
	// parks: the leased read must land inside the park, never before the fold
	// publishes.
	inWindow := make(chan struct{})
	releaseFold := make(chan struct{})
	compactDone := make(chan error, 1)
	beforeFoldTurns := 0
	beforeFoldBaseline := 0
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.beforeFoldTranscriptCommit = func() {
			close(inWindow)
			select {
			case <-releaseFold:
			// The request's completion releases this park in milliseconds once
			// its leased read passes the window; when that read instead waits on
			// the door this park holds, a lock waiter exposes no signal to await,
			// so this far-above ceiling is what ends the park for it.
			case <-time.After(2 * time.Second):
			}
		}
		cfg.afterModelHistorySnapshot = func() {
			s.mu.Lock()
			beforeFoldTurns = len(s.history)
			beforeFoldBaseline = s.turnBoundaries.InFlight
			s.mu.Unlock()
			go func() { compactDone <- s.Compact(context.Background()) }()
			<-inWindow
		}
	})
	requestDone := make(chan error, 1)
	builtReq := make(chan llm.Request, 1)
	go func() {
		var timings events.RoundTimings
		ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
		// Round 1, not 0: round zero initializes the boundary to the current
		// history length, which would erase the in-flight boundary seeded above
		// and make the exemption vacuous.
		prepared, err := s.prepareModelRequestWithError(ctx, 1, &timings)
		req := prepared.request
		builtReq <- req
		requestDone <- err
	}()
	if err := <-requestDone; err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}
	req := <-builtReq
	close(releaseFold)
	if err := <-compactDone; err != nil {
		t.Fatalf("Compact: %v", err)
	}

	// The scenario really ran: the fold compacted the seeded prefix and left
	// its marker in the live history, so a frontier was published for the
	// leased read to observe.
	live := currentHistory(t, s)
	if at := indexOfTurnText(live, "opaque-leased-fold-commit-window-input-0"); at >= 0 {
		t.Fatalf("the parked fold did not compact the seeded prefix: the first input still stands at %d, so the window under test never opened", at)
	}
	foundMarker := false
	for _, turn := range live {
		foundMarker = foundMarker || turn.Kind == schema.TurnCheckpoint || turn.Kind == schema.TurnSummary
	}
	if !foundMarker {
		t.Fatal("the parked fold left no compaction marker in the live history, so no frontier was published for the leased read to observe")
	}
	// The fold and the leased read are serialized by the transcript door, so
	// exactly one of them goes first. Whichever wins, the request must be
	// self-consistent: it either presents the pre-fold history (the fold had
	// not published when it read) or the compacted one (the fold went first).
	// A request built from a half-committed fold — the marker present with the
	// folded-away input still standing — is the failure this pins.
	presentedInput := false
	presentedSummary := false
	for _, m := range req.Messages {
		presentedInput = presentedInput || strings.Contains(m.Text(), "opaque-leased-fold-commit-window-input-0")
		presentedSummary = presentedSummary || strings.Contains(m.Text(), "[CONTEXT SUMMARY]")
	}
	if !presentedInput && !presentedSummary {
		t.Fatal("the leased request dropped the folded-away input but presented no summary: it read a fold mid-commit")
	}

	s.mu.Lock()
	prepared := slices.Clone(s.conversation.preparedInputs)
	s.mu.Unlock()
	for _, id := range original {
		if !slices.Contains(prepared, id) {
			t.Fatalf("a leased request built while the fold committed lost the folded input %s: prepared=%v", id, prepared)
		}
	}
	if state := s.ConversationProvenance(); !state.Authoritative {
		t.Fatalf("a leased request built while the fold committed made the conversation unknown: state=%+v", state)
	}

	// The boundary indexes the projection it ships with. A fold landing between
	// the round's first capture and the leased read shrinks the history, so the
	// earlier boundary can point past what the leased snapshot holds — or at a
	// turn that is not the first of the in-flight round. Either way an in-flight
	// round loses the replay exemption that keeps its thinking on a
	// same-protocol fallback. Assert on the request this path actually built,
	// not on a later re-projection: only the built request shows which boundary
	// the round used.
	if beforeFoldBaseline >= beforeFoldTurns {
		t.Fatalf("the round's pre-fold capture held %d turns and a boundary at %d: no turn was in flight, so this window proves nothing about re-pairing the boundary", beforeFoldTurns, beforeFoldBaseline)
	}
	// The in-flight turn is the only history turn carrying thinking, so the
	// presence check below speaks for that turn alone.
	if !hasContentKind(req.Messages, llm.ContentThinking) {
		t.Fatalf("the leased request stripped the in-flight turn's thinking: its boundary did not exempt a turn the fold had moved below the pre-fold index (pre-fold boundary %d, request built from %d turns)", beforeFoldBaseline, len(req.Messages))
	}
	carriedInFlight := false
	for _, m := range req.Messages {
		carriedInFlight = carriedInFlight || strings.Contains(m.Text(), leasedInFlightText)
	}
	if !carriedInFlight {
		t.Fatalf("the leased request dropped the in-flight turn's answer text, so the thinking above came from somewhere else: %d turns", len(req.Messages))
	}
	// The divergence the exemption rests on: the fold moved the in-flight turn
	// left, so the pre-fold boundary no longer indexes it. Reading a fresh
	// projection here would confirm the session's own bookkeeping, which the
	// fold corrects either way; this check proves the two captures disagree.
	projection := s.delegateModelHistorySnapshotWithCoverage()
	if projection.boundaries.InFlight < 0 || projection.boundaries.InFlight > len(projection.turns) {
		t.Fatalf("leased projection boundary %d does not index its own snapshot of %d turns", projection.boundaries.InFlight, len(projection.turns))
	}
	if len(projection.turns) >= beforeFoldTurns {
		t.Fatalf("the fold did not shrink the snapshot (%d turns, before %d): the two captures agree, so this window proves nothing about re-pairing the boundary", len(projection.turns), beforeFoldTurns)
	}
	if projection.boundaries.InFlight >= beforeFoldBaseline {
		t.Fatalf("the fold left the boundary where the round's first capture put it (%d, was %d) while shrinking the snapshot to %d turns: a boundary borrowed from the earlier capture indexes a turn this snapshot no longer holds, so the window never opens", projection.boundaries.InFlight, beforeFoldBaseline, len(projection.turns))
	}
	if at := indexOfTurnText(projection.turns, leasedInFlightText); at != projection.boundaries.InFlight {
		t.Fatalf("projection boundary %d does not open at the in-flight turn's position %d", projection.boundaries.InFlight, at)
	}
}

// TestLeasedRequestKeepsASteerAcceptedAfterTheFirstCapture pins the leased
// snapshot's reach past history expansion. A leased round expands its request
// from the controller's own later snapshot, but continuation planning used to
// be handed the round's FIRST capture. Planning may rebuild the messages from
// the turns it is given — a delta is expressed relative to an anchor — so a
// turn present in the expanded request but absent from that earlier capture was
// dropped from the request the provider received, and the session then marked
// it consumed.
//
// The turn planted here is a message accepted while the round runs, so it can
// only reach the request through the later snapshot. It is user input rather
// than a steering turn because a continuation delta is only expressible over
// the kinds planning accepts, and a steering turn would force full history and
// leave this window unexercised.
func TestLeasedRequestKeepsASteerAcceptedAfterTheFirstCapture(t *testing.T) {
	t.Parallel()
	const steerText = "opaque-leased-continuation-steer"
	root, dir := t.TempDir(), t.TempDir()
	adapter := &agenttest.FakeAdapter{
		Provider: "openai",
		PlanResponsesContinuationFunc: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
			return phase4DIContinuationPlan(req), nil
		},
	}
	adapter.SetSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response { return agenttest.FinalResponse("opaque-leased-continuation-result") },
	})
	client := llm.NewClient()
	client.Register(adapter)
	s := newScriptedSummaryCompactSession(t, "leased-continuation-cheap", func(llm.Request) llm.Response {
		return llm.Response{Message: llm.Assistant("[CONTEXT SUMMARY]\n## Progress\nopaque\n[END SUMMARY]")}
	}, withClient(client), withConfig(SessionConfig{
		StateDir:        dir,
		MemoryStateRoot: root,
		// Continuation must be live, or planning returns before it can rebuild
		// anything and the window this test opens goes unexercised.
		OpenAIResponsesContinuation: "auto",
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			sandboxProber:       bwrapCapableProber(t.TempDir()),
			responsesContinuationSupportRegistry: map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport{
				llm.ResponsesEndpointFamilyOpenAIPublic: phase4DIEnabledSupport(),
			},
		},
	}), withStateDir(dir))
	defer s.Close()
	drainSessionEvents(s)

	// An eligible anchor, so planning takes the delta path rather than falling
	// back to full history.
	anchor := phase9MatchingAnchor("resp_leased_continuation")
	anchor.Timestamp = time.Now()
	s.mu.Lock()
	s.history = append(s.history,
		schema.NewTurn(schema.TurnUserInput, llm.User("opaque-leased-continuation-pre-anchor")),
		anchor,
		// A turn already after the anchor: without it the delta over the
		// round's first capture is empty and planning falls back to full
		// history, which carries every message and would hide the defect this
		// test exists to catch.
		schema.NewTurn(schema.TurnUserInput, llm.User("opaque-leased-continuation-first-delta-turn")),
	)
	s.strategy = nil
	s.mu.Unlock()

	c, _ := newDelegateControllerTestHarness(t, 1, 1)
	seedDelegateControllerRunning(t, c, "dlg_target", "")
	lease := delegateLease{delegateID: "dlg_target", generation: 1}
	// Its own controller goes back before the session closes. Nothing finishes
	// the harness's run, so closing on the harness would wait for it until the
	// stop's whole share of the close budget is spent.
	own := s.delegateController
	s.delegateController = c
	defer func() { s.delegateController = own }()
	c.mu.Lock()
	c.live[lease.delegateID].bindFixtureRuntime(s)
	c.mu.Unlock()

	// The steer lands after the round's first capture and before its leased
	// read: exactly the window a stale continuation slice cannot see.
	updateSessionTestConfig(s, func(cfg *testConfig) {
		cfg.afterModelHistorySnapshot = func() {
			s.mu.Lock()
			s.history = append(s.history, schema.NewTurn(schema.TurnUserInput, llm.User(steerText)))
			s.mu.Unlock()
		}
	})

	var timings events.RoundTimings
	ctx := context.WithValue(context.Background(), delegateRunLeaseContextKey{}, lease)
	prepared, err := s.prepareModelRequestWithError(ctx, 0, &timings)
	req := prepared.request
	if err != nil {
		t.Fatalf("prepareModelRequestWithError: %v", err)
	}

	// The scenario ran only if planning really chose the delta path: on full
	// history the whole request is present and a dropped steer is impossible.
	if req.HistoryMode != llm.HistoryModeResponsesDelta {
		t.Fatalf("history mode = %q, want %q: the request did not take the continuation path this window is about", req.HistoryMode, llm.HistoryModeResponsesDelta)
	}
	if !requestMessagesContainText(req.Messages, steerText) {
		t.Fatal("the leased request dropped a message accepted after the round's first capture: continuation planning rebuilt the messages from the earlier snapshot")
	}
}
