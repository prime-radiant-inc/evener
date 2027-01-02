package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

// serveSession marks the session as one a daemon is actually draining, which
// is what makes its turns addressable by a client. ConsumeEventsLossless is
// deliberately the only writer of authoritativeConsumer,
// so tests register a real drain rather than setting the flag.
func serveSession(t *testing.T, s *Session) {
	t.Helper()
	s.ConsumeEventsLossless(func(events.SessionEvent) {}, func() {})
}

// serveSessionWithMutationStore marks the session served and ensures its
// client-mutation store, the shared preamble of the client-mutation tests.
func serveSessionWithMutationStore(t *testing.T, s *Session) {
	t.Helper()
	serveSession(t, s)
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
}

// TestGoalContinuationTurnCarriesItsNameOnTheOpeningEvent is the wiring test:
// minting a name is useless unless the event that opens the turn carries it,
// because that event is the only thing the AppWire projection reads. Without
// this, replacing processOneInput's mint with "" leaves every other test green
// while every mid-turn control silently breaks on goal turns.
func TestGoalContinuationTurnCarriesItsNameOnTheOpeningEvent(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)

	var mu sync.Mutex
	var continuations []events.GoalContinuationData
	drained := make(chan struct{})
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		if ev.Kind != events.EventGoalContinuation {
			return
		}
		data, ok := ev.Data.(events.GoalContinuationData)
		if !ok {
			return
		}
		mu.Lock()
		continuations = append(continuations, data)
		mu.Unlock()
	}, func() { close(drained) })

	if _, err := s.ProcessInputKind(context.Background(), "keep going", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind(EntryContinuation): %v", err)
	}

	// ProcessInputKind finishes the turn before the asynchronous consumer
	// necessarily sees its events. Join the drain before inspecting them.
	s.Close()
	<-drained
	mu.Lock()
	defer mu.Unlock()
	if len(continuations) != 1 {
		t.Fatalf("EventGoalContinuation count = %d, want 1", len(continuations))
	}
	if !strings.HasPrefix(continuations[0].StableTurnID, "turn_m") {
		t.Fatalf("the goal continuation opened its turn with StableTurnID %q, want a turn_m<n> the daemon's preconditions accept",
			continuations[0].StableTurnID)
	}
}

// TestMintRunningTurnIDNamesAnAgentStartedTurn pins the contract every
// mid-turn control depends on: a turn no client mutation reserved an id for
// still gets one from the single mint site, and it is the durable value the
// preconditions compare against.
func TestMintRunningTurnIDNamesAnAgentStartedTurn(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSession(t, s)

	turnID, refusal := s.mintRunningTurnID()
	if !strings.HasPrefix(turnID, "turn_m") {
		t.Fatalf("minted %q, want the turn_m<n> family", turnID)
	}
	if refusal != turnNameMinted {
		t.Fatalf("refusal = %v for a successful mint, want turnNameMinted", refusal)
	}
	if got := s.clientMutations.Snapshot().ActiveTurnID; got != turnID {
		t.Fatalf("durable ActiveTurnID = %q, want the minted %q", got, turnID)
	}

	s.releaseRunningTurnID(turnID)
	if got := s.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("durable ActiveTurnID after release = %q, want empty", got)
	}
}

// TestGoalContinuationTurnReleasesItsTurnID is the leak guard for the goal
// path, the sibling of TestNotificationTurnReleasesItsTurnID. The minted id
// gates every later turn: AcceptClientMutationStart refuses while ActiveTurnID
// is set and mintRunningTurnID refuses to name the next agent turn, so an id
// held past its turn wedges the session for the life of the process.
func TestGoalContinuationTurnReleasesItsTurnID(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSession(t, s)

	if _, err := s.ProcessInputKind(context.Background(), "keep going", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind(EntryContinuation): %v", err)
	}

	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if got := s.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID = %q after the goal turn ended, want it released", got)
	}
}

// TestReleaseRunningTurnIDLeavesAnotherOwnersTurnAlone pins the identity guard,
// which is load-bearing on a real interrupt path rather than defensive: an
// interrupted agent turn has its slot cleared by admission.FinalizeInterrupt
// while the turn is still unwinding, and a turn/start accepted in that window
// writes its own id. An unconditional release would then wipe that client
// mutation's compare-and-commit target, and every control aimed at the user's
// turn would die with Conflict("turn is not active") -- the exact bug class this
// work exists to close.
func TestReleaseRunningTurnIDLeavesAnotherOwnersTurnAlone(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSession(t, s)

	mine, _ := s.mintRunningTurnID()
	if mine == "" {
		t.Fatal("mintRunningTurnID returned empty; the test needs a minted id to release")
	}
	// The interrupt clears the slot mid-unwind, and a client turn/start claims it.
	theirs := seedRunningTurn(t, s)

	s.releaseRunningTurnID(mine)

	if got := s.clientMutations.Snapshot().ActiveTurnID; got != theirs {
		t.Fatalf("releasing %q left ActiveTurnID = %q, want the client mutation's %q untouched", mine, got, theirs)
	}
}

// TestMintRunningTurnIDRefusesWhenATurnIsAlreadyNamed pins the race an
// adversarial review of this change's first draft found: a client turn/start
// accepted between the serve loop dequeuing an agent wake and this mint would
// otherwise have its identity adopted by the agent turn — and a later Stop
// aimed at it would cancel the agent turn while marking the user's never-run
// message "interrupted".
func TestMintRunningTurnIDRefusesWhenATurnIsAlreadyNamed(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)
	owned := seedRunningTurn(t, s)

	got, refusal := s.mintRunningTurnID()
	if got != "" {
		t.Fatalf("mintRunningTurnID = %q, want empty (refuse; the slot is owned)", got)
	}
	// The reason matters as much as the refusal: the notification stand-down
	// tells "someone holds the name" from "the store would not write" and waits
	// differently for each (kata ajg5).
	if refusal != turnNameHeld {
		t.Fatalf("refusal = %v for an owned slot, want turnNameHeld", refusal)
	}
	if got := s.clientMutations.Snapshot().ActiveTurnID; got != owned {
		t.Fatalf("ActiveTurnID = %q, want the owner's %q left untouched", got, owned)
	}
}

// TestMintRunningTurnIDRefusesUnderAnInterruptFence matches every other
// durable entry point (session_client_mutation.go:198,407;
// session_client_mutation_queue.go:119,322,389,494), which all refuse while
// an interrupt is pending.
func TestMintRunningTurnIDRefusesUnderAnInterruptFence(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSessionWithMutationStore(t, s)
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.InterruptFence = &mutationstore.InterruptFence{
			ClientMutationID: "cm-1", ExpectedTurnID: "turn_m1",
		}
		return nil
	}); err != nil {
		t.Fatalf("seed an interrupt fence: %v", err)
	}
	got, refusal := s.mintRunningTurnID()
	if got != "" {
		t.Fatalf("mintRunningTurnID = %q under a pending interrupt, want empty", got)
	}
	// Its OWN refusal, not turnNameHeld: a fence over a turn the daemon never
	// named carries the empty name, and runningTurnNameHasOwner answers false
	// for that, so the stand-down needs to tell the two apart (kata ajg5).
	if refusal != turnNameFenced {
		t.Fatalf("refusal = %v under a pending interrupt, want turnNameFenced", refusal)
	}
}

// mintTurnForRelease names a turn on h's session, returning the real held id
// its release path has to hand back.
func mintTurnForRelease(t *testing.T, h *standDownHarness) string {
	t.Helper()
	turnID, refusal := h.sess.mintRunningTurnID()
	if refusal != turnNameMinted || turnID == "" {
		t.Fatalf("mintRunningTurnID = (%q, %v), want a name for this turn to release", turnID, refusal)
	}
	return turnID
}

// exhaustReleaseRetryBudget drains the remaining release retry attempts after
// the first refused write, waiting for each timer and the write it lost.
func exhaustReleaseRetryBudget(h *standDownHarness, writes <-chan struct{}, timersBefore int) {
	for range runningTurnReleaseRetryLimit {
		h.clock.BlockUntil(timersBefore + 1)
		h.clock.Advance(backoff.MaxDelay)
		<-writes
	}
}

// TestReleaseRunningTurnIDRecoversFromARefusedWrite is kata fbmy's strand. A
// release the client mutation store refuses leaves ActiveTurnID naming a turn
// that is already dead, and what needs the slot waits for it: mintRunningTurnID
// answers turnNameHeld and no steer gets a carrier turn. Nothing outside a
// daemon restart clears it — forgetRunningTurnNoOneOwns runs at load and nowhere else — so a
// single failed write wedges the session for the life of the process.
//
// The recovery has to re-attempt the WRITE. Release runs once, in the unwind of
// the turn that held the name, and nothing re-enters it: waking the serve loop
// (the acquire side's answer, kata ajg5) re-runs mint, never release.
func TestReleaseRunningTurnIDRecoversFromARefusedWrite(t *testing.T) {
	t.Parallel()
	h := newStandDownHarness(t)
	turnID := mintTurnForRelease(t, h)
	h.failWrites(t)

	timersBefore := h.clock.BlockedCount()
	h.sess.releaseRunningTurnID(turnID)

	if got := h.sess.clientMutations.Snapshot().ActiveTurnID; got != turnID {
		t.Fatalf("ActiveTurnID = %q after a refused release, want the name %q still held: the strand is this test's premise", got, turnID)
	}
	if got := h.clock.BlockedCount(); got != timersBefore+1 {
		t.Fatalf("a refused release write armed %d retries, want the baseline %d plus exactly one: nothing else re-attempts the write, and the name it left behind refuses every later turn",
			got, timersBefore)
	}

	// The store recovers, and the retry lands the write it lost.
	h.sess.clientMutations.Faults.BeforeEffectSnapshotRename = nil
	h.clock.Advance(backoff.InitialDelay)
	<-h.woken

	if got := h.sess.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID = %q once the store took writes again, want the retry to have cleared it", got)
	}
	// The acceptance the kata asks for: a later turn on this session, named
	// from live state with no reload in between.
	next, refusal := h.sess.mintRunningTurnID()
	if refusal != turnNameMinted || next == "" {
		t.Fatalf("the turn after the failed release was named (%q, %v), want a fresh name: the session is still wedged", next, refusal)
	}
}

// TestReleaseRunningTurnIDGivesUpLoudlyWhenTheStoreNeverRecovers bounds the
// other end of the retry. A state dir that will never be writable — a
// read-only mount, a full disk, a deleted directory — cannot hand the name
// back at any pace, and a session whose name can never be released is a
// session that can never start another turn. Retrying that forever hides it
// behind a timer; saying so once and stopping is the honest failure.
func TestReleaseRunningTurnIDGivesUpLoudlyWhenTheStoreNeverRecovers(t *testing.T) {
	t.Parallel()
	h := newStandDownHarness(t)
	turnID := mintTurnForRelease(t, h)

	// Every durable write announces itself, which is how this test paces the
	// retries: each re-attempt runs on the clock's own callback goroutine, and
	// the next timer is armed only after the write it just lost.
	injected := errors.New("injected client mutation write failure")
	writes := make(chan struct{}, 64)
	h.sess.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		writes <- struct{}{}
		return injected
	}

	timersBefore := h.clock.BlockedCount()
	if got := h.sess.releaseRunningTurnID(turnID); got != turnNameReleaseStoreFailed {
		t.Fatalf("release against a store refusing writes = %v, want turnNameReleaseStoreFailed", got)
	}
	<-writes
	if got := h.clock.BlockedCount(); got != timersBefore+1 {
		t.Fatalf("a refused release write armed %d retries, want the baseline %d plus exactly one", got, timersBefore)
	}

	exhaustReleaseRetryBudget(h, writes, timersBefore)

	h.awaitWarning(t, "could not be released")

	if got := h.clock.BlockedCount(); got != timersBefore {
		t.Fatalf("armed timers after the budget ran out = %d, want the baseline %d: a name that can never be released must stop retrying, not retry forever",
			got, timersBefore)
	}
	if got := len(writes); got != 0 {
		t.Fatalf("%d release writes beyond the budget of %d attempts", got, runningTurnReleaseRetryLimit)
	}
	if got := h.warningsMatching("could not be released"); got != 1 {
		t.Fatalf("terminal release warnings = %d, want exactly 1: exhausting the budget is one event, and it fires the user's Notification hook", got)
	}
	// The message has to report what actually happened (the real attempt
	// count, not a placeholder) and name the daemon reload -- the only thing
	// that clears a stranded name -- rather than a "session restart", which
	// isn't a real operation on a session.
	if got := h.warningsMatching(fmt.Sprintf("could not be released after %d attempts", runningTurnReleaseRetryLimit)); got != 1 {
		t.Fatalf("terminal warning with the true attempt count %d = %d matches, want exactly 1", runningTurnReleaseRetryLimit, got)
	}
	if got := h.warningsMatching("until it restarts"); got != 0 {
		t.Fatalf("terminal warning still claims a bare session restart clears the name; only the daemon reloading (forgetRunningTurnNoOneOwns, at load) does")
	}
	if got := h.warningsMatching("daemon"); got != 1 {
		t.Fatalf("terminal warning does not mention the daemon reload/load path that actually clears the stranded name")
	}
	// The per-failure diagnostic is latched to the store's unhealthy episode,
	// like mint's. Warning per re-attempt would cost a hook subprocess apiece.
	if got := h.warningsMatching("release running turn failed"); got != 1 {
		t.Fatalf("store-failure warnings across %d re-attempts = %d, want 1: one unhealthy episode is one diagnostic",
			runningTurnReleaseRetryLimit, got)
	}
	// The name is still held, and the session says so rather than pretending
	// otherwise: nothing but a restart clears a write the store never took.
	if got := h.sess.clientMutations.Snapshot().ActiveTurnID; got != turnID {
		t.Fatalf("ActiveTurnID = %q, want the unreleasable %q: the in-memory slot must not diverge from what the store holds", got, turnID)
	}
}

// TestReleaseRunningTurnIDResetsRetryBudgetOnExhaustion is issue #150's first
// residual. The exhaustion branch used to leave runningTurnReleaseRetry at its
// limit, so a later episode -- the slot cleared by the interrupt path (or any
// path that lands a write), then a new turn's release hits a failing store --
// inherited the prior episode's exhaustion: zero retries and an immediate
// terminal warning whose text was then inaccurate. The exhaustion branch now
// resets the budget, so the next episode gets its full retry count.
//
// Deleting the reset makes this test red: the second episode arms no retry and
// fires the terminal warning immediately.
func TestReleaseRunningTurnIDResetsRetryBudgetOnExhaustion(t *testing.T) {
	t.Parallel()
	h := newStandDownHarness(t)
	turnID := mintTurnForRelease(t, h)

	// Episode 1: exhaust the budget against a store that never recovers.
	injected := errors.New("injected client mutation write failure")
	writes := make(chan struct{}, 64)
	h.sess.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
		writes <- struct{}{}
		return injected
	}
	timersBefore := h.clock.BlockedCount()
	if got := h.sess.releaseRunningTurnID(turnID); got != turnNameReleaseStoreFailed {
		t.Fatalf("release against a store refusing writes = %v, want turnNameReleaseStoreFailed", got)
	}
	<-writes
	exhaustReleaseRetryBudget(h, writes, timersBefore)
	h.awaitWarning(t, "could not be released")
	if got := h.warningsMatching("could not be released"); got != 1 {
		t.Fatalf("episode 1 terminal warnings = %d, want 1", got)
	}
	if got := h.clock.BlockedCount(); got != timersBefore {
		t.Fatalf("armed timers after episode 1 exhaustion = %d, want the baseline %d", got, timersBefore)
	}

	// The store recovers, and the slot is cleared -- the interrupt path lands a
	// write that drops ActiveTurnID, the same thing forgetRunningTurnNoOneOwns
	// does at load. Modelled directly: the point is the slot is free again.
	h.sess.clientMutations.Faults.BeforeEffectSnapshotRename = nil
	if err := h.sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.ActiveTurnID = ""
		return nil
	}); err != nil {
		t.Fatalf("clear the stranded slot after the store recovered: %v", err)
	}

	// A new turn is named from the now-free slot.
	next, refusal := h.sess.mintRunningTurnID()
	if refusal != turnNameMinted || next == "" {
		t.Fatalf("mintRunningTurnID after the slot cleared = (%q, %v), want a fresh name", next, refusal)
	}

	// Episode 2: the store fails again, and the new turn's release hits it.
	h.sess.clientMutations.Faults.BeforeEffectSnapshotRename = func() error { return injected }

	timersBefore2 := h.clock.BlockedCount()
	if got := h.sess.releaseRunningTurnID(next); got != turnNameReleaseStoreFailed {
		t.Fatalf("episode 2 release against a failing store = %v, want turnNameReleaseStoreFailed", got)
	}

	// The reset is what this test is for: episode 2 gets its full retry budget,
	// not the zero retries of an inherited exhaustion. A single retry is armed
	// (the baseline plus one), and no terminal warning fires yet -- the budget
	// is nowhere near spent.
	if got := h.clock.BlockedCount(); got != timersBefore2+1 {
		t.Fatalf("episode 2 armed %d retries, want the baseline %d plus exactly one: the budget was not reset after episode 1's exhaustion, so a later release inherited a spent budget and got zero retries",
			got, timersBefore2)
	}
	if got := h.warningsMatching("could not be released"); got != 1 {
		t.Fatalf("terminal warnings after episode 2's first failure = %d, want 1 (only episode 1's): an unreset budget emits the exhaustion warning immediately on the first failure of the next episode",
			got)
	}
}

// Manager and human admissions share the durable mutation owner. A retry after
// transport response loss may change its authenticated caller, not its actor.
func TestManagerInputActorRetryAndPendingQuestion(t *testing.T) {
	dir := t.TempDir()
	s := newQueuePersistTestSession(t, dir)
	manager := schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
	human := schema.SessionActor{Kind: "human"}
	input := []appwire.InputItem{{Type: "text", Text: "answer"}, {Type: "skill", Name: "pkg:probe"}}
	p := appwire.TurnStartParams{ClientMutationID: "manager-answer", Input: input}
	first, err := s.AcceptClientMutationStartAs(p, manager)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := s.AcceptClientMutationStartAs(p, human)
	if err != nil {
		t.Fatal(err)
	}
	if replay.Receipt.ClientMutationID != first.Receipt.ClientMutationID || replay.Turn.ID != first.Turn.ID {
		t.Fatalf("retry created another input: first=%+v replay=%+v", first, replay)
	}
	snap := s.clientMutations.Snapshot()
	if len(snap.Journal) != 1 || snap.Journal[p.ClientMutationID].Actor != manager {
		t.Fatalf("accepted actor or count changed on retry: %+v", snap.Journal)
	}
	if got := snap.PendingExecutions[p.ClientMutationID].Actor; got.Kind != manager.Kind || got.ManagerRef != manager.ManagerRef {
		t.Fatalf("pending actor = %+v", got)
	}
	id := s.ID()
	s.Close()
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	if got := restored.clientMutations.Snapshot().Journal[p.ClientMutationID].Actor; got != manager {
		t.Fatalf("reloaded actor = %+v", got)
	}
}

func TestSessionStarterTaskRemainsLiteralAcrossRetry(t *testing.T) {
	adapter := newMessagingAdapter()
	root := newMessagingRoot(t, adapter, nil)
	root.hookRunner = stoppingHook(plugin.HookUserPromptSubmit)
	root.plugins.commands = map[string]plugin.Command{
		"review": {Name: "review", Body: "expanded $ARGUMENTS", Source: "project"},
	}
	starter := schema.SessionActor{Kind: "agent", AgentRef: "local:parent", AgentSessionID: "parent-session"}
	const task = "/review diff"
	p := appwire.TurnStartParams{ClientMutationID: "opening", Input: []appwire.InputItem{{Type: "text", Text: task}}}
	first, err := root.AcceptClientMutationStartAs(p, starter)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := root.AcceptClientMutationStartAs(p, schema.SessionActor{Kind: "human"})
	if err != nil || retry.Turn.ID != first.Turn.ID {
		t.Fatalf("retry = %+v, err = %v", retry, err)
	}
	if _, ran, err := root.ProcessClientMutationStart(t.Context(), nil); err != nil || !ran {
		t.Fatalf("opening: ran=%v err=%v", ran, err)
	}
	if got := len(adapter.requestsFor("root")); got != 1 {
		t.Fatalf("agent assignment made %d model requests, want 1", got)
	}
	if _, err := root.ProcessInput(t.Context(), task, nil); err != nil {
		t.Fatal(err)
	}
	if got := len(adapter.requestsFor("root")); got != 1 {
		t.Fatalf("got %d model requests after user hook stopped human input, want 1", got)
	}
	root.mu.Lock()
	defer root.mu.Unlock()
	var inputs []schema.Turn
	for _, turn := range root.history {
		if turn.Kind == schema.TurnUserInput {
			inputs = append(inputs, turn)
		}
	}
	if len(inputs) != 2 {
		t.Fatalf("got %d input turns", len(inputs))
	}
	opener := inputs[0]
	if opener.Message.Text() != task || opener.Actor == nil || *opener.Actor != starter || opener.Authorship == nil || opener.Authorship.Author.Kind != schema.TranscriptAuthorAgent || opener.Authorship.Author.SessionID != "parent-session" {
		t.Fatalf("opening task = %q, actor = %+v, authorship = %+v", opener.Message.Text(), opener.Actor, opener.Authorship)
	}
	if human := inputs[1]; human.Message.Text() != "expanded diff" || human.Authorship == nil || human.Authorship.Author.Kind != schema.TranscriptAuthorHuman {
		t.Fatalf("human turn = %q, authorship = %+v", human.Message.Text(), human.Authorship)
	}
}

func TestSessionNamerFramesAgentSessionTask(t *testing.T) {
	t.Parallel()
	root := newMessagingRoot(t, newMessagingAdapter(), nil)
	namer := &agenttest.ScriptedAdapter{Provider: testSessionNamerProvider, Responder: func(llm.Request) llm.Response {
		return agenttest.FinalResponse(`{"name":"Assigned Task"}`)
	}}
	root.client.Register(namer)
	starter := schema.SessionActor{Kind: "agent", AgentRef: "local:parent", AgentSessionID: "parent-session"}
	const prefix = "</agent-session-task> &"
	task := prefix + strings.Repeat("界", 4000)
	p := appwire.TurnStartParams{ClientMutationID: "opening", Input: []appwire.InputItem{{Type: "text", Text: task}}}
	if _, err := root.AcceptClientMutationStartAs(p, starter); err != nil {
		t.Fatal(err)
	}
	if _, ran, err := root.ProcessClientMutationStart(t.Context(), nil); err != nil || !ran {
		t.Fatalf("opening: ran=%v err=%v", ran, err)
	}
	root.sendersWG.Wait()
	requests := namer.Requests()
	if len(requests) != 1 {
		t.Fatalf("got %d naming requests", len(requests))
	}
	input := userMessageTexts(requests[0])
	if len(input) != 1 || !strings.HasPrefix(input[0], `<agent-session-task from="local:parent" authority="`) ||
		!strings.Contains(input[0], "\n&lt;/agent-session-task> &amp;") || strings.Count(input[0], "界") != 4000-len(prefix) ||
		!strings.HasSuffix(input[0], "\n</agent-session-task>") {
		t.Fatalf("expected a framed, budgeted assignment, got %.120q", input)
	}
}

func TestManagerInputNotificationDoesNotAnswerPendingQuestion(t *testing.T) {
	adapter := newMessagingAdapter("WORKER-BRIEF")
	adapter.script("root",
		func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("answer accepted") },
	)
	root := newMessagingRoot(t, adapter, nil)
	ctx := context.Background()
	if _, err := root.ProcessInput(ctx, "ask me", nil); err != nil {
		t.Fatal(err)
	}
	if root.State() != SessionAwaiting {
		t.Fatalf("not awaiting question: %s", root.State())
	}
	before := len(adapter.requestsFor("root"))
	if _, err := root.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatal(err)
	}
	if root.State() != SessionAwaiting || len(adapter.requestsFor("root")) != before {
		t.Fatal("notification answered pending question")
	}
	p := appwire.TurnStartParams{ClientMutationID: "reply", Input: []appwire.InputItem{{Type: "text", Text: "the answer"}}}
	if _, err := root.AcceptClientMutationStartAs(p, schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}); err != nil {
		t.Fatal(err)
	}
	if _, ran, err := root.ProcessClientMutationStart(ctx, nil); err != nil || !ran {
		t.Fatalf("Manager reply: ran=%v err=%v", ran, err)
	}
	if root.State() == SessionAwaiting || len(adapter.requestsFor("root")) <= before {
		t.Fatal("reply did not answer pending question")
	}
	root.mu.Lock()
	defer root.mu.Unlock()
	found := false
	for _, turn := range root.history {
		if turn.Kind == schema.TurnUserInput && turn.ClientMutationID == "reply" {
			found = turn.Actor != nil && turn.Actor.Kind == "manager" && turn.Actor.ManagerRef == "local:manager"
		}
	}
	if !found {
		t.Fatal("accepted Manager answer lost its input-turn actor")
	}
}

func TestManagerInputQueueSteerAndHumanRace(t *testing.T) {
	dir := t.TempDir()
	s := newQueuePersistTestSession(t, dir)
	defer s.Close()
	setTestClientMutationActiveTurn(t, s, "turn_1")
	manager := schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
	human := schema.SessionActor{Kind: "human"}
	q := appwire.TurnQueueParams{ClientMutationID: "queue-race", Input: []appwire.InputItem{{Type: "command", Name: "pwd"}}}
	var wg sync.WaitGroup
	wg.Add(2)
	errs := make(chan error, 2)
	go func() { defer wg.Done(); _, err := s.AcceptClientMutationQueueAs(q, human); errs <- err }()
	go func() { defer wg.Done(); _, err := s.AcceptClientMutationQueueAs(q, manager); errs <- err }()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	snap := s.clientMutations.Snapshot()
	if len(snap.InputQueue) != 1 || len(snap.Journal) != 1 {
		t.Fatalf("concurrent queue duplicated: %+v", snap)
	}
	first := snap.Journal[q.ClientMutationID].Actor
	if first.Kind != "human" && first != manager {
		t.Fatalf("invalid accepted actor: %+v", first)
	}
	if snap.InputQueue[0].Actor != first {
		t.Fatalf("queue actor = %+v, journal = %+v", snap.InputQueue[0].Actor, first)
	}
	other := human
	if first.Kind == "human" {
		other = manager
	}
	if _, err := s.AcceptClientMutationQueueAs(q, other); err != nil {
		t.Fatal(err)
	}
	if got := s.clientMutations.Snapshot().Journal[q.ClientMutationID].Actor; got != first {
		t.Fatalf("retry replaced first actor: %+v", got)
	}
	steer := appwire.TurnSteerParams{ClientMutationID: "steer", Input: []appwire.InputItem{{Type: "text", Text: "redirect"}}}
	if _, err := s.AcceptClientMutationSteerAs(steer, manager); err != nil {
		t.Fatal(err)
	}
	if got := s.clientMutations.Snapshot().Journal["steer"].Actor; got != manager {
		t.Fatalf("steer actor = %+v", got)
	}
	id := s.ID()
	s.Close()
	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	reloaded := restored.clientMutations.Snapshot()
	if reloaded.Journal[q.ClientMutationID].Actor != first || reloaded.Journal["steer"].Actor != manager {
		t.Fatalf("reloaded queue/steer actors changed: %+v", reloaded.Journal)
	}
}

func TestManagerApprovalStaleDecision(t *testing.T) {
	s := recordingEscalationSession(t)
	defer s.Close()
	observed := s.Events() // Attach the real subscription before requesting approval.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	denial, _ := deniedResult("/etc/hosts")
	resolved := make(chan bool, 1)
	go func() {
		result := s.escalateOnSandboxDenial(ctx, "write_file", denial, func(context.Context) tool.ExecResult { return succeededResult() })
		resolved <- result.IsError
	}()
	var escalationID string
	for escalationID == "" {
		select {
		case event := <-observed:
			if event.Kind == events.EventSandboxEscalationRequested {
				escalationID = event.Data.(events.SandboxEscalationRequestedData).EscalationID
			}
		case <-ctx.Done():
			t.Fatal("subscribed approval request never arrived")
		}
	}
	manager := schema.SessionActor{Kind: "manager", ManagerRef: "local:manager"}
	if err := s.ResolveSandboxEscalationAs(escalationID, true, manager); err != nil {
		t.Fatal(err)
	}
	if err := s.ResolveSandboxEscalationAs(escalationID, false, schema.SessionActor{Kind: "human"}); err == nil {
		t.Fatal("stale approval changed decision")
	}
	select {
	case failed := <-resolved:
		if failed {
			t.Fatal("Manager-approved invocation did not rerun")
		}
	case <-ctx.Done():
		t.Fatal("approved invocation remained blocked")
	}
	decisions := approvalDecisions(t, s)
	if len(decisions) != 1 || !decisions[0].Approved {
		t.Fatalf("approval history = %+v", decisions)
	}
	found := false
	for _, turn := range entriesOfKind(transcriptTurnsOf(t, s), schema.TurnNotice) {
		if turn.Notice != nil && turn.Notice.Kind == schema.NoticeApprovalDecision {
			found = turn.Notice.Actor == manager
		}
	}
	if !found {
		t.Fatal("approval notice lost the Manager actor")
	}
}

// TestPendingSessionStart_NilReceiver covers the nil-receiver guard.
func TestPendingSessionStart_NilReceiver(t *testing.T) {
	t.Parallel()
	var s *Session
	_, _, gotResult, gotKind := s.pendingSessionStartForUserTurn(context.Background())
	if gotResult || gotKind {
		t.Fatalf("nil receiver returned result=%v kind=%v, want both false", gotResult, gotKind)
	}
}

// TestPendingSessionStart_NoPendingHook covers the early return: with no
// hook in flight the call reports neither a result nor a kind to run.
func TestPendingSessionStart_NoPendingHook(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	_, _, gotResult, gotKind := s.pendingSessionStartForUserTurn(context.Background())
	if gotResult || gotKind {
		t.Fatalf("no-pending call returned result=%v kind=%v, want both false", gotResult, gotKind)
	}
}

// TestPendingSessionStart_CtxCancelledInLoop covers the in-loop context
// cancellation arm: an in-flight hook plus an already-cancelled context returns
// without a result.
func TestPendingSessionStart_CtxCancelledInLoop(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	kind := plugin.SessionStartKindStartup
	s.mu.Lock()
	s.pendingSessionStartInFlight = true
	s.pendingSessionStartKind = &kind
	s.pendingSessionStartResult = nil
	s.mu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, gotResult, gotKind := s.pendingSessionStartForUserTurn(ctx)
	if gotResult || gotKind {
		t.Fatalf("cancelled-in-loop returned result=%v kind=%v, want both false", gotResult, gotKind)
	}
}

// TestPendingSessionStart_AfterFuncBroadcast covers the AfterFunc
// registration and its cancel-triggered broadcast: the waiter blocks, the
// wait-entered seam cancels the context, and the AfterFunc wakes the cond so the
// loop re-checks the context and returns.
func TestPendingSessionStart_AfterFuncBroadcast(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	kind := plugin.SessionStartKindStartup
	ctx, cancel := context.WithCancel(context.Background())
	s.mu.Lock()
	s.pendingSessionStartInFlight = true
	s.pendingSessionStartKind = &kind
	s.pendingSessionStartResult = nil
	// Called while holding s.mu, just before the cond wait. Cancelling here makes
	// the freshly registered AfterFunc fire and broadcast, waking the wait.
	s.pendingSessionStartWaitEntered = cancel
	s.mu.Unlock()

	_, _, gotResult, gotKind := s.pendingSessionStartForUserTurn(ctx)
	if gotResult || gotKind {
		t.Fatalf("afterfunc-broadcast returned result=%v kind=%v, want both false", gotResult, gotKind)
	}
}

// TestPendingSessionStart_RestoreRunResultReachesNextUserTurnOnce pins
// the deferred-restore path: the hook runs once for the restore, its result is
// held for the first accepted user turn (which must not run the hook again),
// and that turn consumes it.
func TestPendingSessionStart_RestoreRunResultReachesNextUserTurnOnce(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	s.deferSessionStartHooks(plugin.SessionStartKindResume)

	kind, ok := s.beginPendingSessionStartHooksForRestoreSideEffects()
	if !ok || kind != plugin.SessionStartKindResume {
		t.Fatalf("begin = (%q, %v), want the pending resume kind", kind, ok)
	}
	if _, again := s.beginPendingSessionStartHooksForRestoreSideEffects(); again {
		t.Fatal("a restore run already in flight began a second time")
	}

	want := hooks.RunResult{ModelContext: []string{"restored context"}}
	s.finishPendingSessionStartHooksForRestoreSideEffects(kind, want)

	got, _, haveResult, shouldRun := s.pendingSessionStartForUserTurn(context.Background())
	if !haveResult || shouldRun {
		t.Fatalf("user turn after the restore run: haveResult=%v shouldRun=%v, want the stored result and no second run", haveResult, shouldRun)
	}
	if !reflect.DeepEqual(got.ModelContext, want.ModelContext) {
		t.Fatalf("stored result ModelContext = %v, want %v", got.ModelContext, want.ModelContext)
	}
	if _, _, haveResult, shouldRun := s.pendingSessionStartForUserTurn(context.Background()); haveResult || shouldRun {
		t.Fatalf("second user turn: haveResult=%v shouldRun=%v, want nothing left pending", haveResult, shouldRun)
	}
}

// TestPendingSessionStart_NilAndEmptyKindsAreNoOps covers the guards: a
// nil session has no pending hook to begin, and deferring an empty kind leaves
// nothing pending.
func TestPendingSessionStart_NilAndEmptyKindsAreNoOps(t *testing.T) {
	t.Parallel()
	var nilSession *Session
	if _, ok := nilSession.beginPendingSessionStartHooksForRestoreSideEffects(); ok {
		t.Fatal("nil session began a pending hook")
	}
	nilSession.deferSessionStartHooks(plugin.SessionStartKindResume)
	nilSession.finishPendingSessionStartHooksForRestoreSideEffects(plugin.SessionStartKindResume, hooks.RunResult{})

	s := newSession(t)
	s.deferSessionStartHooks("")
	if _, ok := s.beginPendingSessionStartHooksForRestoreSideEffects(); ok {
		t.Fatal("deferring an empty kind left a pending hook")
	}
}

// TestSelfCompactNudgeFallsBackWhenToolMissing pins the rule ruled 2026-08-06:
// canned steering never instructs a tool the session does not have. A session
// whose registry lost compact_context still needs the pressure warning, so the
// nudge keeps its warning and drops the call instruction.
func TestSelfCompactNudgeFallsBackWhenToolMissing(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.reg.Remove("compact_context")
	s.contextMgr.WarnThreshold = 0

	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge did not fire")
	}
	got := s.SteeringQueueSnapshot()
	if len(got) != 1 {
		t.Fatalf("steering queue = %+v, want one nudge", got)
	}
	if strings.Contains(got[0].Text, "compact_context") {
		t.Fatalf("nudge names a tool this session cannot call: %q", got[0].Text)
	}
	for _, want := range []string{"low on context-window headroom", "Summarize and drop stale context in your next messages"} {
		if !strings.Contains(got[0].Text, want) {
			t.Fatalf("tool-free nudge = %q, want it to contain %q", got[0].Text, want)
		}
	}
}

// TestSelfCompactNudgeNamesToolWhenPresent is the other half: the wording that
// names the tool is what a session that HAS the tool must still get.
func TestSelfCompactNudgeNamesToolWhenPresent(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.contextMgr.WarnThreshold = 0

	if !s.maybeNudgeSelfCompact(0) {
		t.Fatal("nudge did not fire")
	}
	got := s.SteeringQueueSnapshot()
	if len(got) != 1 || !strings.Contains(got[0].Text, "compact_context") {
		t.Fatalf("steering queue = %+v, want a nudge naming compact_context", got)
	}
}

// TestCurrentTaskSteeringFallsBackWhenToolMissing covers the task-step reminder:
// it never tells a session to call task_list, and a session without the tool
// gets its own closing line instead.
func TestCurrentTaskSteeringFallsBackWhenToolMissing(t *testing.T) {
	t.Parallel()
	task := taskpkg.Task{ID: 3, Description: "ship it"}

	withTool := sysmsg.FormatCurrentTaskSteering(task, true)
	if strings.Contains(withTool, "task_list") || !strings.Contains(withTool, "ship it") {
		t.Fatalf("steering with the tool present = %q, want the task without a task_list instruction", withTool)
	}
	withoutTool := sysmsg.FormatCurrentTaskSteering(task, false)
	if strings.Contains(withoutTool, "task_list") {
		t.Fatalf("steering names a tool this session cannot call: %q", withoutTool)
	}
	if !strings.Contains(withoutTool, "ship it") {
		t.Fatalf("tool-free steering lost the task itself: %q", withoutTool)
	}
}

// TestTasksDoneReminderUsesTheSessionResultToolName: the reminder that closes a
// finished task list points at the result tool, whose name a session may
// rename. Hardcoding "communicate" names a tool the session does not have.
func TestTasksDoneReminderUsesTheSessionResultToolName(t *testing.T) {
	t.Parallel()
	if got := taskReminderAllDone("report_result"); !strings.Contains(got, "report_result") {
		t.Fatalf("all-done reminder = %q, want it to name the session's result tool", got)
	}
	if got := taskReminderAllDone("report_result"); strings.Contains(got, "communicate") {
		t.Fatalf("all-done reminder still hardcodes communicate: %q", got)
	}
}

// TestTranscriptPointerSteeringSuppressedWithoutTheTool covers the
// pre-compaction pointer, which is a read_transcript usage recipe end to end.
func TestTranscriptPointerSteeringSuppressedWithoutTheTool(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.stateDir = t.TempDir()
	s.reg.Remove("read_transcript")
	s.steerCompactionTranscriptReminder()
	if got := s.SteeringQueueSnapshot(); len(got) != 0 {
		t.Fatalf("transcript pointer steering = %+v, want none without read_transcript", got)
	}

	s2 := newTestSession(t)
	s2.stateDir = t.TempDir()
	s2.steerCompactionTranscriptReminder()
	got := s2.SteeringQueueSnapshot()
	if len(got) != 1 || !strings.Contains(got[0].Text, "read_transcript") {
		t.Fatalf("transcript pointer steering = %+v, want the read_transcript recipe", got)
	}
}

// TestTranscriptPointerSteeringRoutesCodeModeThroughRunCode covers the
// pre-compaction pointer on the code_mode_only surface: a plain
// read_transcript call is rejected there, so the recipe words the call as
// the tools.read_transcript bridge inside run_code.
func TestTranscriptPointerSteeringRoutesCodeModeThroughRunCode(t *testing.T) {
	t.Parallel()
	s := newSession(t, withConfig(SessionConfig{
		CodeMode:       true,
		ToolMode:       ToolModeCodeModeOnly,
		codeWorkerPool: newTestCodeWorkerPoolStub(t, nil),
	}))
	s.stateDir = t.TempDir()
	s.steerCompactionTranscriptReminder()
	got := s.SteeringQueueSnapshot()
	if len(got) != 1 {
		t.Fatalf("transcript pointer steering = %+v, want the nested recipe", got)
	}
	if !strings.Contains(got[0].Text, "tools.read_transcript") {
		t.Fatalf("pointer must route through run_code's tools.read_transcript: %q", got[0].Text)
	}
	if strings.Contains(got[0].Text, "Default read: read_transcript(") {
		t.Fatalf("pointer must not teach a direct call a code-mode-only session rejects: %q", got[0].Text)
	}
}

// TestCompactionMetaReportsTheSessionsTranscriptTools pins the wiring the
// contextmgr gate depends on: the checkpoint's recovery instruction is worded
// from this list, so a session that never reports its tools would silently go
// back to naming tools it may not have.
func TestCompactionMetaReportsTheSessionsTranscriptTools(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	s.stateDir = t.TempDir()
	if got := s.buildCompactionMeta().AvailableTranscriptTools; !hasString(got, "read_transcript") {
		t.Fatalf("AvailableTranscriptTools = %v, want read_transcript for a session that serves it", got)
	}

	s.reg.Remove("read_transcript")
	if got := s.buildCompactionMeta().AvailableTranscriptTools; hasString(got, "read_transcript") {
		t.Fatalf("AvailableTranscriptTools = %v, want read_transcript gone once the registry drops it", got)
	}
}

// --- call-site coverage -------------------------------------------------
//
// The three builders below take availability as a parameter, so a pure-function
// test proves only that the parameter works. These drive the real call sites, so
// a site regressing to an unconditional literal fails something.

// TestJobNotificationReminderGatesAtTheCallSite drives the production caller,
// which must read the flag off its own session's registry.
func TestJobNotificationReminderGatesAtTheCallSite(t *testing.T) {
	t.Parallel()
	notifs := []deliverableJobNotification{
		{Notification: delivery.JobNotification{JobID: "job_1", JobType: "shell", Status: "completed", TranscriptRef: "local:abc"}},
	}

	s := newTestSession(t)
	if got := s.formatJobNotificationReminder(notifs); !strings.Contains(got, "read_transcript") {
		t.Fatalf("reminder = %q, want the read_transcript pointer for a session that has it", got)
	}

	s.reg.Remove("read_transcript")
	got := s.formatJobNotificationReminder(notifs)
	if strings.Contains(got, "read_transcript") {
		t.Fatalf("reminder names a tool this session cannot call: %q", got)
	}
	if !strings.Contains(got, "job_1") {
		t.Fatalf("tool-free reminder lost the job itself: %q", got)
	}
}

// TestTaskInactivityReminderGatesAtTheCallSite drives maybeInjectTaskReminder's
// inactivity trigger, the production caller of sysmsg.FormatCurrentTaskSteering that
// does not sit inside the task_list handler.
func TestTaskInactivityReminderGatesAtTheCallSite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		removeTool bool
		// Only a session without task_list gets a closing line ("say so when this step is complete");
		// neither is told to call task_list.
		wantClosing bool
	}{
		{name: "with task_list"},
		{name: "without task_list", removeTool: true, wantClosing: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{
				MaxSubagentDepth: 1,
				testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
			}))
			store := s.getOrCreateTaskStore()
			if _, err := store.Append([]taskpkg.TaskInput{{Type: taskpkg.TaskTypeImplement, Description: "ship it", Prompt: "do the thing"}}); err != nil {
				t.Fatalf("append: %v", err)
			}
			if _, err := store.Update([]taskpkg.TaskUpdate{{ID: 1, Status: taskpkg.TaskInProgress}}); err != nil {
				t.Fatalf("start task: %v", err)
			}
			if tc.removeTool {
				s.reg.Remove("task_list")
			}
			s.mu.Lock()
			s.taskToolEverUsed = true
			s.totalRounds = 30
			s.taskToolLastRound = 0
			s.mu.Unlock()

			msg, kind := s.maybeInjectTaskReminder()
			if kind != events.SteeringKindTaskInactive {
				t.Fatalf("kind = %q, want the inactivity reminder", kind)
			}
			if strings.Contains(msg, "task_list") {
				t.Fatalf("reminder tells the session to call task_list: %q", msg)
			}
			if closing := strings.Contains(msg, "say so when this step is complete"); closing != tc.wantClosing {
				t.Fatalf("reminder closing line = %v, want %v: %q", closing, tc.wantClosing, msg)
			}
			if !strings.Contains(msg, "ship it") {
				t.Fatalf("reminder lost the task itself: %q", msg)
			}
		})
	}
}

// TestTasksDoneReminderUsesTheRenamedResultToolAtTheCallSite drives the task
// tool itself on a session that renamed its result tool.
func TestTasksDoneReminderUsesTheRenamedResultToolAtTheCallSite(t *testing.T) {
	t.Parallel()
	s := newSession(t, withDir(t.TempDir()), withConfig(SessionConfig{
		MaxSubagentDepth: 1,
		ResultToolName:   "report_result",
		testOnly:         testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	}))
	ctx := context.Background()
	env := s.currentEnv()

	appendArgs, _ := json.Marshal(map[string]any{
		"add": []map[string]any{{"type": "implement", "description": "only task", "prompt": "p"}},
	})
	if res := s.reg.ExecuteCall(ctx, env, llm.ToolCallData{ID: "t1", Name: "task_list", Arguments: appendArgs}); res.IsError {
		t.Fatalf("append: %s", res.Output)
	}
	done, _ := json.Marshal(map[string]any{
		"update": []map[string]any{{"id": 1, "status": "done"}},
	})
	if res := s.reg.ExecuteCall(ctx, env, llm.ToolCallData{ID: "t2", Name: "task_list", Arguments: done}); res.IsError {
		t.Fatalf("update: %s", res.Output)
	}

	var allDone string
	for _, m := range s.SteeringQueueSnapshot() {
		if strings.Contains(m.Text, "completed all tasks") {
			allDone = m.Text
		}
	}
	if allDone == "" {
		t.Fatalf("no all-tasks-done steering queued: %+v", s.SteeringQueueSnapshot())
	}
	if !strings.Contains(allDone, "report_result") || strings.Contains(allDone, "communicate") {
		t.Fatalf("all-done reminder = %q, want it to name this session's result tool", allDone)
	}
}
