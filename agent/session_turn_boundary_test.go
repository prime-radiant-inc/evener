package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/backoff"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appprojector"
	"primeradiant.com/evener/llm"
)

// boundaryRecorder collects the events a served session emits. Registering a
// real drain through ConsumeEventsLossless is also what marks the session
// served (session.go:109-123 makes that the only writer), so this is both the
// collector and the thing that makes turns addressable.
type boundaryRecorder struct {
	session *Session
	drained chan struct{}

	mu     sync.Mutex
	kinds  []events.EventKind
	starts []events.TurnStartedData
}

func serveAndRecord(t *testing.T, s *Session) *boundaryRecorder {
	t.Helper()
	rec := &boundaryRecorder{session: s, drained: make(chan struct{})}
	s.ConsumeEventsLossless(func(ev events.SessionEvent) {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		rec.kinds = append(rec.kinds, ev.Kind)
		if ev.Kind == events.EventTurnStarted {
			if data, ok := ev.Data.(events.TurnStartedData); ok {
				rec.starts = append(rec.starts, data)
			}
		}
	}, func() { close(rec.drained) })
	return rec
}

// snapshot closes the session and waits for the consumer goroutine to finish
// before reading, so every assertion sees the whole stream.
//
// ProcessInputKind returning does NOT mean the events it emitted have been
// consumed: ConsumeEventsLossless drains on its own goroutine, so reading the
// recorder directly after the call is a race. A positive assertion would flake,
// and — worse — a negative one ("no boundary was announced") would pass simply
// by reading before the event it is meant to catch arrived. Closing the session
// closes the event channel, which ends the drain loop and fires onDrained; that
// is the awaitable completion, not a sleep.
func (r *boundaryRecorder) snapshot() ([]events.EventKind, []events.TurnStartedData) {
	r.session.Close()
	<-r.drained
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]events.EventKind(nil), r.kinds...), append([]events.TurnStartedData(nil), r.starts...)
}

// indexOf reports the position of the first event of kind k, or -1.
func indexOf(kinds []events.EventKind, k events.EventKind) int {
	for i, got := range kinds {
		if got == k {
			return i
		}
	}
	return -1
}

// notificationTurnSession builds a served session whose pending notification
// steering drives a wake that carries no job notifications.
func notificationTurnSession(t *testing.T) (*Session, *boundaryRecorder) {
	t.Helper()
	s := newTestSessionForEnvctx(t)
	rec := serveAndRecord(t, s)
	s.steerKind("look at this", events.SteeringKindNotification)
	return s, rec
}

// jobNotificationWakeSession builds a served session with one durable
// completed job notification queued for its wake.
func jobNotificationWakeSession(t *testing.T) (*Session, *boundaryRecorder) {
	t.Helper()
	dir := t.TempDir()
	s := newTestSessionForEnvctx(t, withDir(dir))
	rec := serveAndRecord(t, s)

	jm, err := newJobManager(dir, s.ID(), s.enqueueJobNotification)
	if err != nil {
		t.Fatalf("newJobManager: %v", err)
	}
	s.jobManager = jm
	appendPendingJobNotificationRecord(t, jm, s.ID())
	s.enqueueJobNotification(delivery.JobNotification{JobID: "job_X", JobType: "shell", Status: "completed", OutputBytes: 42})
	return s, rec
}

// seedActiveTurnID gives the session a durable ActiveTurnID, as a client
// turn/start leaves it. With pendingStart, it also records the accepted turn
// execution the serve loop runs to release that name.
func seedActiveTurnID(t *testing.T, s *Session, pendingStart bool) {
	t.Helper()
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.NextTurnSequence++
		turnID := appwire.ClientMutationTurnID(snapshot.NextTurnSequence)
		snapshot.ActiveTurnID = turnID
		if pendingStart {
			snapshot.PendingExecutions["cm-user"] = appwire.PendingMutation{
				ClientMutationID: "cm-user",
				Method:           mutationstore.MethodStart,
				ExecutionState:   "accepted",
				TurnID:           turnID,
				ProjectionState:  appwire.MutationProjectionPending,
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed a claimed user turn: %v", err)
	}
}

// armRootAttentionWake records a pending attention wake that a stood-down
// notification turn must leave untouched and re-arm.
func armRootAttentionWake(t *testing.T, s *Session) {
	t.Helper()
	s.attentionMu.Lock()
	s.rootAttentionWakeIDs = map[string]struct{}{"att_1": {}}
	s.rootAttentionWake = true
	s.attentionMu.Unlock()
}

// TestNotificationTurnAnnouncesOneNamedBoundary covers the wake shape that
// carries NO job notifications — it proceeds on pending steering alone, emits
// no reminder, and so had no event of its own at all. Without a boundary its
// turn opens under an id the daemon's mutation preconditions reject, and every
// Steer, Send and Stop aimed at it fails silently (kata 7vmd).
func TestNotificationTurnAnnouncesOneNamedBoundary(t *testing.T) {
	t.Parallel()
	s, rec := notificationTurnSession(t)

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}

	_, starts := rec.snapshot()
	if len(starts) != 1 {
		t.Fatalf("EventTurnStarted count = %d, want exactly 1", len(starts))
	}
	if !strings.HasPrefix(starts[0].TurnID, "turn_m") {
		t.Fatalf("boundary carried TurnID %q, want a turn_m<n> the preconditions accept", starts[0].TurnID)
	}
}

// TestNotificationBoundaryPrecedesTheTurnsContent pins the ordering the whole
// change exists for: content emitted before the boundary is attributed to the
// turn before it.
//
// The steering-only wake's content is injectDrainedSteering's
// EventSteeringInjected, emitted at the tail of acceptNotificationInput. Its
// sibling shape — a job-notification wake — emits a reminder from the same
// site, three lines below the boundary; the guard against the boundary being
// buried inside that shape's `if len(jobNotifs) > 0` block is
// TestNotificationTurnAnnouncesOneNamedBoundary above, which drives the shape
// that block skips entirely.
func TestNotificationBoundaryPrecedesTheTurnsContent(t *testing.T) {
	t.Parallel()
	s, rec := notificationTurnSession(t)

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}

	kinds, _ := rec.snapshot()
	started := indexOf(kinds, events.EventTurnStarted)
	injected := indexOf(kinds, events.EventSteeringInjected)
	if started < 0 {
		t.Fatalf("no EventTurnStarted in %v", kinds)
	}
	if injected < 0 {
		t.Fatalf("no EventSteeringInjected in %v", kinds)
	}
	if started > injected {
		t.Fatalf("EventTurnStarted at %d came after EventSteeringInjected at %d; the turn's content would land in the previous turn", started, injected)
	}
}

// TestNotificationBoundaryPrecedesItsJobReminder is the ordering test for the
// shape that actually emits a reminder. It matters more than it looks: the web
// reducer attaches a steering item to whatever activeTurnId it currently
// holds, so a reminder arriving before turn/started is either filed under the
// previous turn or dropped outright when there is no active turn at all.
//
// It needs the full job-notification setup (a job manager plus a durable
// record) because acceptNotificationInput drops a hand-made in-memory
// notification as undeliverable and refuses the wake.
func TestNotificationBoundaryPrecedesItsJobReminder(t *testing.T) {
	t.Parallel()
	s, rec := jobNotificationWakeSession(t)

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}

	kinds, _ := rec.snapshot()
	started := indexOf(kinds, events.EventTurnStarted)
	injected := indexOf(kinds, events.EventSteeringInjected)
	if started < 0 {
		t.Fatalf("no EventTurnStarted in %v", kinds)
	}
	if injected < 0 {
		t.Fatalf("no EventSteeringInjected in %v; this wake emitted no reminder, so it is not the shape under test", kinds)
	}
	if started > injected {
		t.Fatalf("EventTurnStarted at %d came after the reminder at %d; the reminder would be filed under the previous turn, or dropped", started, injected)
	}
}

// TestNotificationTurnReleasesItsTurnID is the leak guard. The minted id gates
// every later turn: AcceptClientMutationStart refuses while ActiveTurnID is
// set, and mintRunningTurnID refuses to name the next agent turn, so an id
// held past its turn wedges the session for the life of the process.
func TestNotificationTurnReleasesItsTurnID(t *testing.T) {
	t.Parallel()
	s, _ := notificationTurnSession(t)

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}

	if got := s.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID = %q after the notification turn ended, want it released", got)
	}
}

// TestRefusedNotificationWakeAnnouncesNoBoundary pins that a coalesced wake
// with nothing to deliver — the commonest outcome — neither announces a turn
// nor reserves an id for one that never runs.
func TestRefusedNotificationWakeAnnouncesNoBoundary(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	rec := serveAndRecord(t, s)

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}

	if _, starts := rec.snapshot(); len(starts) != 0 {
		t.Fatalf("refused wake announced %d boundaries, want 0", len(starts))
	}
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if got := s.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID = %q after a refused wake, want empty", got)
	}
}

// TestRefusedDurableAppendAnnouncesNoBoundary pins the ordering
// acceptNotificationInput's "persist before announcing" comment argues for.
// appendSteeringTurnDurablyForOwner is the turn's last refusal, and moving the mint and
// the boundary above it costs twice: the refusal path returns no id, so the
// deferred release in processOneInput never sees the one that was minted and it
// leaks, and the projection is left holding an open active turn whose close
// finishNotificationNoop's sessionEndEmitted then suppresses.
func TestRefusedDurableAppendAnnouncesNoBoundary(t *testing.T) {
	t.Parallel()
	s, rec := jobNotificationWakeSession(t)

	ctx := context.WithValue(context.Background(), sessionLifecycleFaultsKey{},
		map[string]error{"append_notification": errors.New("append failed")})
	if _, err := s.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}

	if _, starts := rec.snapshot(); len(starts) != 0 {
		t.Fatalf("a wake refused at its durable append announced %d boundaries, want 0", len(starts))
	}
	if err := s.ensureClientMutationStore(); err != nil {
		t.Fatalf("ensureClientMutationStore: %v", err)
	}
	if got := s.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID = %q after a refused wake; the id was minted above the refusal and leaked", got)
	}
}

// TestWakeStandsDownWhileAUserTurnIsClaimed is the ordinary-usage race, not an
// exotic one: inputCh holds one slot, and a job-completion wake that finds it
// full parks a goroutine blocked on the send. Finish a turn
// while a job wake is parked, then send a message, and the two race for the
// freed slot. When the parked wake wins, the serve loop runs it while
// ActiveTurnID is already claimed by the user's turn/start -- so the wake
// cannot name itself, and a notification turn that can run for minutes has no
// Stop and no Steer for its whole life.
//
// Standing down is the fix rather than naming it anyway: the user's turn is
// next and is already named, and the drain loop's tail gate
// (session_lifecycle.go:816, peekNotifications) runs the notification turn
// inline once that turn ends, by which point nothing is claimed and the wake
// names itself. Nothing is lost, and no turn ever runs unnameable.
func TestWakeStandsDownWhileAUserTurnIsClaimed(t *testing.T) {
	t.Parallel()
	s, rec := jobNotificationWakeSession(t)

	// A turn/start the client has been told exists, accepted but not yet run.
	seedActiveTurnID(t, s, true)

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}

	if _, starts := rec.snapshot(); len(starts) != 0 {
		t.Fatalf("the wake opened %d turns while a user turn was claimed; it cannot name one, so it must not run one", len(starts))
	}
	if got := s.peekNotifications(); got == 0 {
		t.Fatal("the wake consumed its notifications while standing down; the user's turn tail has nothing left to deliver")
	}
}

// TestStandDownConsumesNoWakeState is the constraint that decides WHERE the
// stand-down check goes. beginRootDelegateAttentionTurn (session_lifecycle.go,
// in processOneInput) runs ahead of acceptNotificationInput and consumes the
// process-local wake: it clears rootAttentionWake AND cancels any scheduled
// retry. Only finishRootDelegateAttentionTurn
// re-arms it, and that is skipped unless the wake was accepted.
//
// So a stand-down decided after that call strands the very attention it was
// woken for, with nothing left to raise it again until some unrelated wake
// happens by. The decision has to come first, while nothing has been consumed.
func TestStandDownConsumesNoWakeState(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSession(t, s)

	armRootAttentionWake(t, s)

	// A user's turn/start already owns the durable name.
	seedActiveTurnID(t, s, false)

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}

	s.attentionMu.Lock()
	armed := s.rootAttentionWake
	pending := len(s.rootAttentionWakeIDs)
	s.attentionMu.Unlock()
	if pending == 0 {
		t.Fatal("the stand-down dropped the pending attention ids outright")
	}
	if !armed {
		t.Fatal("the stand-down consumed the attention wake and cancelled its retry; nothing re-arms it, so this delegate waits on an unrelated wake")
	}
}

// TestStandDownSettlesTheProcessingTransition covers the state flip the
// stand-down inherits. processOneInput sets SessionProcessing at :1000, well
// before the stand-down decision, so returning early without settling leaves
// the session reporting itself busy with nothing running, which its wire
// state and restore then report. Every other refusal
// on this path settles through finishNotificationNoop; this one must too.
func TestStandDownSettlesTheProcessingTransition(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSession(t, s)

	seedActiveTurnID(t, s, false)

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}

	if got := s.State(); got == SessionProcessing {
		t.Fatalf("session state = %q after standing down; nothing is running, so it must not report busy", got)
	}
}

// TestStandDownReArmsTheWake is the delivery guarantee, and it is the assertion
// that matters: preserving rootAttentionWake is NOT the same as the wake still
// being deliverable, because the flag being set is exactly what suppresses a
// new one. armRootDelegateAttention only notifies when !rootAttentionWake, scheduleRootAttentionRetryLocked returns early
// while it is set (:559), and the drain loop's tail gate counts job
// notifications alone -- peekNotifications reads s.jobNotifs.queued and nothing
// else.
//
// So a stood-down wake whose EntryNotification the serve loop already consumed
// has nothing left to raise it. It must ask for another one on its way out.
//
// The ask is PACED rather than immediate (kata ajg5): notify() pushes into a
// one-slot channel the serve loop is about to read, so an immediate kick spins
// for as long as the name stays held -- which a mutation store failing writes
// makes forever. The guarantee is unchanged; only the timing is.
func TestStandDownReArmsTheWake(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	clk := agenttest.NewFakeClock()
	s.clock = clk
	serveSession(t, s)

	var mu sync.Mutex
	notifies := 0
	woken := make(chan struct{}, 4)
	s.SetNotifyFunc(func() {
		mu.Lock()
		notifies++
		mu.Unlock()
		woken <- struct{}{}
	})

	armRootAttentionWake(t, s)

	// The pending execution is what makes this name temporary: the serve
	// loop runs that turn next and releases it. Without it there would be
	// nothing to wait for -- see TestStandDownDoesNotSpinOnAStaleName.
	seedActiveTurnID(t, s, true)

	timersBefore := clk.BlockedCount()
	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}

	if got := clk.BlockedCount(); got != timersBefore+1 {
		t.Fatalf("standing down armed %d retry timers, want the baseline %d plus one; the consumed EntryNotification is gone, the attention flag suppresses a new one, and the tail gate does not count attention -- without this the delegate waits forever",
			got, timersBefore)
	}
	clk.Advance(backoff.InitialDelay)
	<-woken

	mu.Lock()
	defer mu.Unlock()
	if notifies == 0 {
		t.Fatal("standing down asked for no further wake")
	}
}

// TestStandDownDoesNotSpinOnAStaleName bounds the re-arm. notify() pushes into
// a one-slot channel the serve loop is about to read, so a wake that stands
// down and unconditionally asks for another is a livelock whenever the name
// will never be released: dequeue, stand down, notify, dequeue, forever,
// burning a core.
//
// A name a pending client mutation owns WILL be released -- the serve loop runs
// that turn next -- so re-arming against it terminates. A name nobody owns is a
// fault (a crash between reserving and releasing, or a failed release write),
// and re-arming against it never terminates. That is the same ownership rule
// forgetRunningTurnNoOneOwns applies at load; here it decides whether asking
// again can ever help.
func TestStandDownDoesNotSpinOnAStaleName(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t)
	serveSession(t, s)

	var mu sync.Mutex
	notifies := 0
	s.SetNotifyFunc(func() {
		mu.Lock()
		notifies++
		mu.Unlock()
	})

	// A name left behind by a turn that died, with no pending execution to run
	// and release it.
	seedActiveTurnID(t, s, false)

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if notifies != 0 {
		t.Fatalf("stood down against a name nobody owns and asked for %d more wakes; nothing will ever release it, so this is a hot loop", notifies)
	}
}

// TestWakeResumesOnceTheUserTurnReleasesTheName is the other half of standing
// down, and the half that makes it safe: the wake must be DEFERRED, not
// dropped. A finished job whose notification is silently discarded is never
// heard again, which is strictly worse than an unstoppable turn.
//
// Once the user's turn ends and gives the name back, the same wake names itself
// and runs -- which is what the serve loop's tail gate provokes for real.
func TestWakeResumesOnceTheUserTurnReleasesTheName(t *testing.T) {
	t.Parallel()
	s, rec := jobNotificationWakeSession(t)

	seedActiveTurnID(t, s, false)

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification) while claimed: %v", err)
	}

	// The user's turn ends and hands the name back.
	if err := s.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.ActiveTurnID = ""
		return nil
	}); err != nil {
		t.Fatalf("release the user turn's name: %v", err)
	}

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification) after release: %v", err)
	}

	_, starts := rec.snapshot()
	if len(starts) != 1 {
		t.Fatalf("boundary count = %d, want exactly 1 (none while claimed, one after)", len(starts))
	}
	if !strings.HasPrefix(starts[0].TurnID, "turn_m") {
		t.Fatalf("the resumed wake opened turn %q, want a turn_m<n> its controls can address", starts[0].TurnID)
	}
}

// TestUnservedSessionNamesNoTurn keeps in-process subagents from taking durable
// mutation turn names. They run EntryNotification per delegate wake and share
// the parent's StateDir (subagents.go), so naming their turns would cost a
// durable write per wake. Their descendant projection still gets a turn
// boundary with an empty name; AppEventProjector mints its read-side ID and
// publishes the thread active.
//
// NOTE: `docs/superpowers/plans/2026-08-16-controllable-subagents.md` proposes
// reversing this deliberately — delegates would take durable names so they can
// be stopped. When that lands, this test inverts rather than being deleted.
func TestUnservedSessionNamesNoTurn(t *testing.T) {
	t.Parallel()
	s := newTestSessionForEnvctx(t) // no drain registered

	if s.servedByDaemon() {
		t.Fatal("a session with no authoritative consumer reports itself served")
	}
	got, refusal := s.mintRunningTurnID()
	if got != "" {
		t.Fatalf("mintRunningTurnID = %q for an unserved session, want empty", got)
	}
	if refusal != turnNameUnserved {
		t.Fatalf("refusal = %v for an unserved session, want turnNameUnserved", refusal)
	}
}

// TestUnservedSessionAnnouncesBoundary pins the boundary that makes an
// in-process descendant's projected thread active while it works. It cannot be
// observed through the events channel because an unserved session has no
// authoritative consumer, so the test rides the descendant hook — the same
// path a real child's events take into its root daemon's AppWire projection.
func TestUnservedSessionAnnouncesBoundary(t *testing.T) {
	parent := newTestSessionForEnvctx(t)

	var mu sync.Mutex
	var forwarded []events.SessionEvent
	parent.SetDescendantEventFunc(func(ev events.SessionEvent) {
		mu.Lock()
		defer mu.Unlock()
		forwarded = append(forwarded, ev)
	})
	prepared := prepareStableChild(t, parent, delegateArgs{Task: "inspect"})
	s := prepared.sub.sess
	defer s.Close()

	s.steerKind("look at this", events.SteeringKindNotification)

	if _, err := s.ProcessInputKind(context.Background(), "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	kinds := make([]events.EventKind, 0, len(forwarded))
	for _, event := range forwarded {
		kinds = append(kinds, event.Kind)
	}
	boundary := indexOf(kinds, events.EventTurnStarted)
	if boundary < 0 {
		t.Fatalf("the descendant hook saw no turn boundary: %v", kinds)
	}
	steering := indexOf(kinds, events.EventSteeringInjected)
	if steering < 0 {
		t.Fatalf("the descendant hook saw no events at all (%v); the test would pass for the wrong reason", kinds)
	}
	if boundary > steering {
		t.Fatalf("turn boundary arrived after turn content: %v", kinds)
	}

	projector := appprojector.NewAppEventProjector(s.ID(), "local:"+s.ID())
	for _, event := range forwarded {
		for _, notification := range projector.Project(event) {
			if params, ok := notification.Params.(appwire.ThreadStatusChangedParams); ok && params.Status.Type == appwire.ThreadStatusActive {
				return
			}
		}
	}
	t.Fatalf("the descendant event stream never projected status %q: %v", appwire.ThreadStatusActive, kinds)
}

// A turn's end is stamped at the processing boundary with the session's own
// clock. The Board's Finished band measures from it (S4): unlike UpdatedAt it
// never moves on a rename or a mid-turn meta write.
func TestLastTurnEndedAt_StampedWhenATurnEnds(t *testing.T) {
	t.Parallel()
	clk := agenttest.NewFakeClock()
	sess := newSession(t, withConfig(SessionConfig{clock: clk}), withSteps(
		func(req llm.Request) llm.Response {
			clk.Advance(2 * time.Second)
			return agenttest.FinalResponse("ok")
		},
	))
	if got := sess.Meta().LastTurnEndedAt; !got.IsZero() {
		t.Fatalf("a session that has not run a turn reports %v", got)
	}
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hello", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got, want := sess.Meta().LastTurnEndedAt, clk.Now().UTC(); !got.Equal(want) {
		t.Fatalf("LastTurnEndedAt = %v, want the boundary's %v", got, want)
	}
}

// A restored session still knows when its last turn ended, so a daemon restart
// neither turns a seen session unseen nor the reverse (S4).
func TestRestoreSeedsLastTurnEndedAt(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	ended := time.Date(2026, 9, 26, 12, 0, 0, 123_000_000, time.UTC)
	meta := schema.SessionMeta{
		ID:              "01RESTOREENDEDTIME000001",
		ProfileID:       "openai",
		Model:           "gpt-5.2",
		CreatedAt:       ended.Add(-time.Hour),
		LastTurnEndedAt: ended,
	}
	sess, err := RestoreSessionFromMeta(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, "")
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	defer sess.Close()
	if got := sess.Meta().LastTurnEndedAt; !got.Equal(ended) {
		t.Fatalf("restored LastTurnEndedAt = %v, want %v", got, ended)
	}
}

// Close ends a turn that is still in flight without passing the processing
// boundary. That turn's end is stamped too, and Close's autosave persists it,
// so a daemon shut down mid-turn restores knowing when the turn ended (S4).
func TestLastTurnEndedAt_StampedWhenCloseEndsATurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	clk := agenttest.NewFakeClock()
	sess := newSession(t, withConfig(SessionConfig{clock: clk, StateDir: dir}))
	sess.mu.Lock()
	sess.state = SessionProcessing
	sess.turnStartedAt = clk.Now()
	sess.mu.Unlock()
	clk.Advance(3 * time.Second)

	sess.Close()

	want := clk.Now().UTC()
	if got := sess.Meta().LastTurnEndedAt; !got.Equal(want) {
		t.Fatalf("LastTurnEndedAt after Close = %v, want the close's %v", got, want)
	}
	reloaded, err := schema.LoadSessionMeta(dir, sess.ID())
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	if !reloaded.LastTurnEndedAt.Equal(want) {
		t.Fatalf("on-disk LastTurnEndedAt after Close = %v, want %v", reloaded.LastTurnEndedAt, want)
	}
}

func TestHistoryEndsInTurnFailure(t *testing.T) {
	t.Parallel()
	turns := func(kinds ...schema.TurnKind) []schema.Turn {
		out := make([]schema.Turn, len(kinds))
		for i, kind := range kinds {
			out[i] = schema.Turn{Kind: kind}
		}
		return out
	}
	cases := []struct {
		name    string
		history []schema.Turn
		want    bool
	}{
		{"empty history", nil, false},
		{"a clean turn", turns(schema.TurnUserInput, schema.TurnAssistant), false},
		{"a failed turn", turns(schema.TurnUserInput, schema.TurnFailure), true},
		{"a failed turn with a salvaged draft and its explanation", turns(schema.TurnUserInput, schema.TurnAssistant, schema.TurnSteering, schema.TurnFailure), true},
		{"bookkeeping after the failure", turns(schema.TurnUserInput, schema.TurnFailure, schema.TurnModelSwitch, schema.TurnHookCompleted, schema.TurnEnvironment, schema.TurnNotesContext, schema.TurnSystem, schema.TurnCheckpoint, schema.TurnSummary, schema.TurnAttentionResolution), true},
		{"the next message after a failure", turns(schema.TurnFailure, schema.TurnUserInput), false},
		{"a steer or interrupt marker after a failure", turns(schema.TurnFailure, schema.TurnSteering), false},
		{"a turn a notification started after a failure", turns(schema.TurnFailure, schema.TurnSystem, schema.TurnAssistant), false},
		{"an assistant response (tool calls included) after a failure", turns(schema.TurnFailure, schema.TurnAssistant), false},
		{"tool results after a failure", turns(schema.TurnFailure, schema.TurnToolResults), false},
		{"legacy tool output after a failure", turns(schema.TurnFailure, schema.TurnTool), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, got := historyTurnFailure(c.history); got != c.want {
				t.Fatalf("historyTurnFailure found a failure = %v, want %v", got, c.want)
			}
		})
	}
}

// failingThenRecoveringSession's first model call fails with a provider error
// that is not retried; every later call answers "recovered".
func failingThenRecoveringSession(t *testing.T, dir string) *Session {
	t.Helper()
	c := llm.NewClient()
	c.Register(newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 403, "sign-in rejected", nil, nil)
		},
		func(llm.Request) (llm.Response, error) { return agenttest.FinalResponse("recovered"), nil },
	}))
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("test-model")), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{StateDir: dir, LLMRetryPolicy: &policy})
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

// runFailingFirstTurn drives sess's first turn into the scripted provider
// failure failingThenRecoveringSession arranges.
func runFailingFirstTurn(ctx context.Context, t *testing.T, sess *Session) {
	t.Helper()
	if _, err := sess.ProcessInput(ctx, "first", nil); err == nil {
		t.Fatal("first turn succeeded, want the scripted provider failure")
	}
}

// failedCarrierWithPendingQuestion returns a session whose first turn asked
// ask1 and whose next turn, a human-note carrier that does not answer it,
// failed at the provider: a failed turn with a question still pending.
func failedCarrierWithPendingQuestion(t *testing.T, dir string, cfg SessionConfig) *Session {
	t.Helper()
	ask := agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid())
	c := llm.NewClient()
	c.Register(newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) { return agenttest.ToolCallResponse(ask), nil },
		func(llm.Request) (llm.Response, error) {
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 403, "carrier provider failure", nil, nil)
		},
	}))
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := sess.ProcessInput(ctx, "which db should we use?", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if _, err := sess.SetHumanNote("note-question-outranks-failure", "watch the ingest path"); err != nil {
		t.Fatalf("SetHumanNote: %v", err)
	}
	if _, ran, err := sess.ProcessPendingUserInput(ctx, nil); err == nil || !ran {
		t.Fatalf("ProcessPendingUserInput: ran=%v err=%v, want a provider failure after the carrier ran", ran, err)
	}
	return sess
}

// A turn that records a failure leaves the session idle inside (it takes the
// next message) and systemError on the wire, until the next turn starts.
func TestWireState_FailedTurnReadsFailedUntilTheNextTurn(t *testing.T) {
	t.Parallel()
	sess := failingThenRecoveringSession(t, t.TempDir())
	defer sess.Close()
	ctx := tripwireCtx(t)
	runFailingFirstTurn(ctx, t, sess)
	if got := sess.State(); got != SessionIdle {
		t.Fatalf("State after a failed turn = %q, want idle: the session still takes input", got)
	}
	if got := sess.WireState(); got != appwire.ThreadStatusSystemError {
		t.Fatalf("WireState after a failed turn = %q, want %q", got, appwire.ThreadStatusSystemError)
	}
	if _, err := sess.ProcessInput(ctx, "second", nil); err != nil {
		t.Fatalf("second turn: %v", err)
	}
	if got := sess.WireState(); got != string(SessionIdle) {
		t.Fatalf("WireState after the next clean turn = %q, want idle", got)
	}
}

// An interrupt ends a turn without recording a failure: Stop is not Failed.
func TestWireState_InterruptIsNotAFailedTurn(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	blocked := make(chan struct{})
	c.Register(&blockingAdapter{name: "openai", blocked: blocked})
	sess, err := NewSession(c, NewOpenAIProfile("test-model"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	outer, outerCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer outerCancel()
	turnCtx, stop := context.WithCancel(outer)
	done := make(chan error, 1)
	go func() {
		_, err := sess.ProcessInput(turnCtx, "hello", nil)
		done <- err
	}()
	waitForTestSignal(t, blocked, "the blocked model call")
	stop()
	awaitInput(t, done)
	if got := sess.WireState(); got != string(SessionIdle) {
		t.Fatalf("WireState after Stop = %q, want idle: an interrupt is not a failed turn", got)
	}
}

// A turn that fails while a question is still pending (a human-note carrier's
// turn, which does not answer ask1) stays awaiting on the wire: answering the
// question is what moves the session.
func TestWireState_PendingQuestionOutranksAFailedTurn(t *testing.T) {
	t.Parallel()
	sess := failedCarrierWithPendingQuestion(t, t.TempDir(), SessionConfig{})
	defer sess.Close()
	if got := sess.WireState(); got != string(SessionAwaiting) {
		t.Fatalf("WireState with a pending question after a failed turn = %q, want awaiting", got)
	}
}

// A daemon restarted after a failed turn derives the same Failed state from
// its transcript that the live session published, and stamps it on its
// SessionStart event, so a restart never turns a failure into idle.
func TestRestore_FailedTurnResumesFailed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := failingThenRecoveringSession(t, dir)
	ctx := tripwireCtx(t)
	runFailingFirstTurn(ctx, t, sess)
	restored, startState := restoreClosedSession(t, sess, dir, "test-model")
	if got := restored.State(); got != SessionIdle {
		t.Fatalf("restored State = %q, want idle", got)
	}
	if got := restored.WireState(); got != appwire.ThreadStatusSystemError {
		t.Fatalf("restored WireState = %q, want %q", got, appwire.ThreadStatusSystemError)
	}
	if startState != appwire.ThreadStatusSystemError {
		t.Fatalf("restored SessionStart State = %q, want %q", startState, appwire.ThreadStatusSystemError)
	}
}

// A restored session resting on a failed turn with claimable queued input
// reports active, on its restored SessionStart and on WireState alike: the
// queued message will start the next turn without the user, and serve and the
// bridge publish that same effective state (#251).
func TestRestore_FailedTurnWithQueuedInputResumesActive(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := failingThenRecoveringSession(t, dir)
	ctx := tripwireCtx(t)
	runFailingFirstTurn(ctx, t, sess)
	if err := sess.Enqueue(ctx, "queued after the failure"); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	restored, startState := restoreClosedSession(t, sess, dir, "test-model")
	if got := restored.queueDepth(); got != 1 {
		t.Fatalf("restored QueueDepth = %d, want 1", got)
	}
	if got := restored.restingWireState(); got != appwire.ThreadStatusSystemError {
		t.Fatalf("restored RestingWireState = %q, want %q", got, appwire.ThreadStatusSystemError)
	}
	if got := restored.WireState(); got != string(SessionProcessing) {
		t.Fatalf("restored WireState = %q, want %q: queued input will start the next turn", got, SessionProcessing)
	}
	if startState != string(SessionProcessing) {
		t.Fatalf("restored SessionStart State = %q, want %q", startState, SessionProcessing)
	}
}

// A message queued while a turn runs stays queued when that turn fails: the
// failure exit returns before the drain ladder. Its SessionEnd then carries the
// effective state active (the queued message starts the next turn), and the
// projector announces that as active, never as a close.
func TestSession_FailedTurnWithQueuedInputEndsActiveAndOpen(t *testing.T) {
	t.Parallel()
	var sess *Session
	c := llm.NewClient()
	c.Register(newFakeErrAdapter("openai", []func(llm.Request) (llm.Response, error){
		func(llm.Request) (llm.Response, error) {
			if err := sess.Enqueue(context.Background(), "queued during the failing turn"); err != nil {
				t.Errorf("Enqueue: %v", err)
			}
			return llm.Response{}, llm.ErrorFromHTTPStatus("openai", 403, "sign-in rejected", nil, nil)
		},
	}))
	policy := llm.RetryPolicy{MaxRetries: 0}
	var err error
	sess, err = NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("test-model")), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{LLMRetryPolicy: &policy})
	if err != nil {
		t.Fatal(err)
	}
	eventsPtr, mu, doneCh := collectEvents(sess)
	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "first", nil); err == nil {
		t.Fatal("first turn succeeded, want the scripted provider failure")
	}
	if got := sess.queueDepth(); got != 1 {
		t.Fatalf("QueueDepth after the failed turn = %d, want 1: the queued message survives the failure", got)
	}
	if got := sess.restingWireState(); got != appwire.ThreadStatusSystemError {
		t.Fatalf("RestingWireState = %q, want %q", got, appwire.ThreadStatusSystemError)
	}
	if got := sess.WireState(); got != string(SessionProcessing) {
		t.Fatalf("WireState = %q, want %q: the queued message starts the next turn", got, SessionProcessing)
	}
	sess.Close()
	waitForTestSignal(t, doneCh, "event collector drain")

	mu.Lock()
	evs := append([]events.SessionEvent{}, (*eventsPtr)...)
	mu.Unlock()
	var failedEnd *events.SessionEndData
	for _, ev := range evs {
		if d, ok := ev.Data.(events.SessionEndData); ok && ev.Kind == events.EventSessionEnd && d.Reason == "turn_failed" {
			failedEnd = &d
		}
	}
	if failedEnd == nil {
		t.Fatalf("no turn_failed SESSION_END in %+v", evs)
	}
	if failedEnd.State != string(SessionProcessing) {
		t.Fatalf("turn_failed SESSION_END State = %q, want %q", failedEnd.State, SessionProcessing)
	}
	projector := appprojector.NewAppEventProjector(sess.ID(), "local:"+sess.ID())
	for _, ev := range evs {
		for _, n := range projector.Project(ev) {
			if n.Method == appwire.NotifyThreadClosed {
				t.Fatalf("a failed turn with a queued message announced thread/closed: %+v", n)
			}
		}
	}
}

// A restored session whose carrier turn failed while a question was still
// pending publishes awaiting from the start: restore rebuilds the pending
// question before it stamps SessionStart, and a pending question outranks the
// failure (restingWireState).
func TestRestore_FailedTurnWithPendingQuestionResumesAwaiting(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := failedCarrierWithPendingQuestion(t, dir, SessionConfig{StateDir: dir})
	restored, startState := restoreClosedSession(t, sess, dir, "gpt-5.2")
	if got := restored.WireState(); got != string(SessionAwaiting) {
		t.Fatalf("restored WireState = %q, want %q", got, SessionAwaiting)
	}
	if startState != string(SessionAwaiting) {
		t.Fatalf("restored SessionStart State = %q, want %q: the pending question outranks the failure", startState, SessionAwaiting)
	}
}

// restoreClosedSession closes sess, restores it from its persisted meta in dir
// onto a fresh client, and returns the restored session with the State its
// restored SessionStart carried.
func restoreClosedSession(t *testing.T, sess *Session, dir, model string) (*Session, string) {
	t.Helper()
	id := sess.ID()
	sess.Close()
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	c := newAskRestoreClient()
	restored, err := RestoreSessionFromMeta(c, withTestSessionNamer(c, NewOpenAIProfile(model)), execenv.NewLocalExecutionEnvironment(dir), meta, dir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}
	t.Cleanup(restored.Close)
	start, ok := resumeTurnSeedFindSessionStart(t, restored)
	if !ok {
		t.Fatal("restored session emitted no SessionStart")
	}
	return restored, start.State
}

// transcriptFailureTurns returns every TurnFailure entry recorded in a
// session's transcript.
func transcriptFailureTurns(t *testing.T, path string) []schema.Turn {
	t.Helper()
	data, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
	if err != nil {
		t.Fatalf("transcriptview.ReadTranscriptFull: %v", err)
	}
	var out []schema.Turn
	for _, entry := range data.Entries {
		if entry.Turn.Kind == schema.TurnFailure {
			out = append(out, entry.Turn)
		}
	}
	return out
}

// newTranscriptSession starts a served session with adapter registered on a
// fresh state dir and in-memory session metadata, so a transcript test can
// drive one scripted turn and read the written transcript back.
func newTranscriptSession(t *testing.T, adapter llm.ProviderAdapter, policy *llm.RetryPolicy) *Session {
	t.Helper()
	dir := t.TempDir()
	c := llm.NewClient()
	c.Register(adapter)
	cfg := SessionConfig{
		StateDir: dir,
		testOnly: testConfig{metaFS: afero.NewMemMapFs()},
	}
	if policy != nil {
		cfg.LLMRetryPolicy = policy
	}
	sess, err := NewSession(c, withTestSessionNamer(c, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	drainSessionEvents(sess)
	return sess
}

// kata mcgh: a terminal provider failure must be written to the transcript,
// not merely broadcast live. Before this, the transcript stopped at the
// USER_INPUT entry and a reload showed a prompt with no answer and no error —
// indistinguishable from a hang.
func TestProviderErrorPersistsFailedTurn(t *testing.T) {
	t.Parallel()
	policy := llm.RetryPolicy{MaxRetries: 0}
	sess := newTranscriptSession(t, &streamingAdapter{
		name:      "openai",
		streamErr: llm.ErrorFromHTTPStatus("openai", 403, "access denied", nil, nil),
	}, &policy)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err == nil {
		t.Fatal("expected provider error from ProcessInput")
	}
	tpath := sess.TranscriptPath()
	sess.Close()

	failures := transcriptFailureTurns(t, tpath)
	if len(failures) != 1 {
		t.Fatalf("TurnFailure entries: got %d, want 1", len(failures))
	}
	got := failures[0]
	if got.Error == nil {
		t.Fatal("TurnFailure entry carries no Error diagnostic")
	}
	if got.Error.Message == "" {
		t.Error("TurnFailure diagnostic has an empty Message")
	}
	// The human-readable text also rides the message so every renderer that
	// only reads turn text still shows the failure.
	if got.Message.Text() != got.Error.Message {
		t.Errorf("turn text = %q, want it to match the diagnostic message %q", got.Message.Text(), got.Error.Message)
	}
	if got.Error.Cause == nil {
		t.Fatal("TurnFailure diagnostic has no structured Cause; the live error event carries one")
	}
	if want := "provider"; got.Error.Cause.Kind != want {
		t.Errorf("Cause.Kind = %q, want %q", got.Error.Cause.Kind, want)
	}
	if want := "openai"; got.Error.Cause.Provider != want {
		t.Errorf("Cause.Provider = %q, want %q", got.Error.Cause.Provider, want)
	}
	if want := "gpt-5.2"; got.Error.Cause.Model != want {
		t.Errorf("Cause.Model = %q, want %q", got.Error.Cause.Model, want)
	}
	if want := 403; got.Error.Cause.Status != want {
		t.Errorf("Cause.Status = %d, want %d", got.Error.Cause.Status, want)
	}
}

// A user cancellation is not a failure. The live projector deliberately routes
// it to a warning and lets the interrupted SessionEnd own the turn's terminal
// state, so the transcript must not claim the turn broke either.
func TestCancelledTurnPersistsNoFailedTurn(t *testing.T) {
	t.Parallel()
	sess := newTranscriptSession(t, newFakeAdapter("openai", func(req llm.Request) llm.Response { return agenttest.FinalResponse("hi back") }), nil)

	ctx := tripwireCtx(t)
	if _, err := sess.ProcessInput(ctx, "hi", nil); err != nil {
		t.Fatalf("happy turn: %v", err)
	}

	cancelledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := sess.ProcessInput(cancelledCtx, "again", nil); err == nil {
		t.Fatal("expected context.Canceled from ProcessInput")
	}
	tpath := sess.TranscriptPath()
	sess.Close()

	if failures := transcriptFailureTurns(t, tpath); len(failures) != 0 {
		t.Fatalf("cancellation recorded %d TurnFailure entries, want 0: %+v", len(failures), failures)
	}
}

// A persisted failure is presentational. It must never be replayed to the
// model as conversation, exactly like the TurnModelSwitch marker.
func TestExpandHistoryDropsFailedTurns(t *testing.T) {
	t.Parallel()
	history := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.User("hi")),
		{
			Kind:    schema.TurnFailure,
			Message: llm.System("provider error: access denied"),
			Error:   &schema.TurnFailureInfo{Message: "provider error: access denied"},
		},
		schema.NewTurn(schema.TurnUserInput, llm.User("still there?")),
	}

	msgs := replay.Expand(history, replay.Scope{})

	if len(msgs) != 2 {
		t.Fatalf("replay.Expand produced %d messages, want 2 (the failure marker must be dropped)", len(msgs))
	}
	for _, m := range msgs {
		if m.Text() == "provider error: access denied" {
			t.Fatal("replay.Expand sent the failure marker to the model")
		}
	}
}

// failureJSON is a failure summary as the wire carries it.
func failureJSON(t *testing.T, failure *appwire.ThreadFailure) string {
	t.Helper()
	raw, err := json.Marshal(failure)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// A session resting on a failed turn summarizes it for its row (S1c): the
// failure's headline and its structured cause, and never its message ("sign-in
// rejected" here), which can quote a provider's error body. The next turn to
// start clears it.
func TestRestingFailure_SummarizesTheFailedTurnUntilTheNextTurn(t *testing.T) {
	t.Parallel()
	sess := failingThenRecoveringSession(t, t.TempDir())
	defer sess.Close()
	if got := sess.RestingFailure(); got != nil {
		t.Fatalf("a session that has not failed rests on %s", failureJSON(t, got))
	}
	ctx := tripwireCtx(t)
	runFailingFirstTurn(ctx, t, sess)
	want := `{"title":"Provider error","cause":{"kind":"provider","provider":"openai","model":"test-model","status":403}}`
	if got := failureJSON(t, sess.RestingFailure()); got != want {
		t.Fatalf("RestingFailure = %s, want %s", got, want)
	}
	if _, err := sess.ProcessInput(ctx, "second", nil); err != nil {
		t.Fatalf("second turn: %v", err)
	}
	if got := sess.RestingFailure(); got != nil {
		t.Fatalf("after the next clean turn RestingFailure = %s, want none", failureJSON(t, got))
	}
}

// A question still pending outranks the failure: the session reads awaiting on
// the wire, and its row names the question, not the failure (S1c).
func TestRestingFailure_NoneWhileAQuestionWaits(t *testing.T) {
	t.Parallel()
	sess := failedCarrierWithPendingQuestion(t, t.TempDir(), SessionConfig{})
	defer sess.Close()
	if got := sess.RestingFailure(); got != nil {
		t.Fatalf("RestingFailure with a pending question = %s, want none", failureJSON(t, got))
	}
}

// A daemon restarted after a failed turn summarizes the failure the live
// session did: restore rebuilds the history the summary reads (S1c).
func TestRestingFailure_SurvivesRestore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := failingThenRecoveringSession(t, dir)
	ctx := tripwireCtx(t)
	runFailingFirstTurn(ctx, t, sess)
	live := sess.RestingFailure()
	if live == nil {
		t.Fatal("the live session summarizes no failure")
	}
	restored, _ := restoreClosedSession(t, sess, dir, "test-model")
	if got, want := failureJSON(t, restored.RestingFailure()), failureJSON(t, live); got != want {
		t.Fatalf("restored RestingFailure = %s, want the live %s", got, want)
	}
}

// A failure recorded with no diagnostic (a legacy entry) still reads Failed on
// the wire, and has nothing to summarize.
func TestRestingFailure_NoneForAFailureWithNoDiagnostic(t *testing.T) {
	t.Parallel()
	sess := newSession(t)
	sess.mu.Lock()
	sess.history = append(sess.history, schema.NewTurn(schema.TurnUserInput, llm.User("go")), schema.NewTurn(schema.TurnFailure, llm.System("it broke")))
	sess.mu.Unlock()
	if got := sess.restingWireState(); got != appwire.ThreadStatusSystemError {
		t.Fatalf("RestingWireState = %q, want %q", got, appwire.ThreadStatusSystemError)
	}
	if got := sess.RestingFailure(); got != nil {
		t.Fatalf("RestingFailure = %s, want none: the failure recorded no diagnostic", failureJSON(t, got))
	}
}

// TestRestingStateLiveMatchesRestore replays every generated input history
// through the live settle and through a restore of the saved session, and
// requires the two to rest in the same state. Live settle reads pending asks;
// restore re-derives them from the transcript, so a
// divergence here is a session that rests differently after a daemon restart.
func TestRestingStateLiveMatchesRestore(t *testing.T) {
	t.Parallel()
	type move struct {
		name string
		step func(llm.Request) llm.Response
	}
	finals := []move{
		{name: "plain reply", step: func(llm.Request) llm.Response { return agenttest.FinalResponse("answer") }},
		{name: "quiet wait", step: func(llm.Request) llm.Response {
			return quietYieldResponse("rest-wait", `{"content":"waiting on timer","next":"log_quietly_and_end_turn"}`)
		}},
		{name: "ask_user", step: func(llm.Request) llm.Response {
			return agenttest.ToolCallResponse(agenttest.AskUserCall("ask1", agenttest.AskUserArgsValid()))
		}},
	}
	// Each prelude is a first input that leaves the session resting somewhere,
	// so the generated final input runs on top of a non-empty history.
	preludes := []move{
		{name: "fresh session"},
		{name: "after a reply", step: finals[0].step},
		{name: "after a quiet wait", step: finals[1].step},
		{name: "after a pending question", step: finals[2].step},
	}
	for _, prelude := range preludes {
		for _, final := range finals {
			t.Run(prelude.name+"/"+final.name, func(t *testing.T) {
				t.Parallel()
				var steps []func(llm.Request) llm.Response
				if prelude.step != nil {
					steps = append(steps, prelude.step)
				}
				steps = append(steps, final.step)
				live, restored := restoreAfter(t, steps, func(ctx context.Context, sess *Session) {
					// A quiet wait on an initiating turn is legitimate only while
					// something can wake the session; arm a timer so every scripted
					// ending is admitted. The watch does not affect the settle state
					// this test compares.
					if _, err := sess.jobManager.configureWatch(watch.Request{Target: watch.Caller, Source: "self", AfterSeconds: 3600}); err != nil {
						t.Fatal(err)
					}
					inputs := []string{"final input"}
					if prelude.step != nil {
						inputs = []string{"prelude input", "final input"}
					}
					for _, in := range inputs {
						if _, err := sess.ProcessInput(ctx, in, nil); err != nil {
							t.Fatal(err)
						}
					}
				})
				if live != restored {
					t.Fatalf("live settle rests %q but restore rests %q", live, restored)
				}
			})
		}
	}
}

// failedShellResultTurn is one errored tool result — the only thing that counts
// as a failure (Jesse, 2026-10-16). A nonzero shell exit alone does NOT count,
// so a failure-count fixture must carry IsError.
func failedShellResultTurn(callID string) schema.Turn {
	return schema.NewTurn(schema.TurnToolResults, llm.Message{Content: []llm.ContentPart{{
		Kind: llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{
			ToolCallID: callID,
			Name:       "shell",
			IsError:    true,
		},
	}}})
}

func erroredResultTurn(callID string) schema.Turn {
	return schema.NewTurn(schema.TurnToolResults, llm.Message{Content: []llm.ContentPart{{
		Kind:       llm.ContentToolResult,
		ToolResult: &llm.ToolResultData{ToolCallID: callID, Name: "read_file", IsError: true},
	}}})
}

func TestFailedToolCallsSnapshotStartsMeasuredAtZero(t *testing.T) {
	t.Parallel()
	// Zero is a real measurement here, not an absence: the session has a
	// transcript and nothing in it has failed. The strip renders nothing either
	// way, but only one of the two claims is something the strip may make.
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: dir}))
	defer sess.Close()

	count, ok := sess.FailedToolCallsSnapshot()
	if !ok {
		t.Fatal("FailedToolCallsSnapshot() reported absent, want a measured 0 for a fresh session")
	}
	if count != 0 {
		t.Fatalf("FailedToolCallsSnapshot() = %d, want 0", count)
	}
}

func TestFailedToolCallsSnapshotRisesAsFailuresAreRecorded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: dir}))
	defer sess.Close()

	if _, err := sess.transcript.Record(failedShellResultTurn("call_1"), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("append failed shell result: %v", err)
	}
	if count, _ := sess.FailedToolCallsSnapshot(); count != 1 {
		t.Fatalf("FailedToolCallsSnapshot() = %d, want 1 while the session is still running", count)
	}
	if _, err := sess.transcript.Record(erroredResultTurn("call_2"), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("append errored result: %v", err)
	}
	if count, _ := sess.FailedToolCallsSnapshot(); count != 2 {
		t.Fatalf("FailedToolCallsSnapshot() = %d, want 2", count)
	}
}

func TestFailedToolCallsSnapshotIsAbsentWithoutAStateDir(t *testing.T) {
	t.Parallel()
	// No transcript means nobody counted. A session that reported a confident 0
	// here would be vouching for a run it never recorded.
	sess := newSession(t, withConfig(SessionConfig{MaxSubagentDepth: 1}))
	defer sess.Close()

	if count, ok := sess.FailedToolCallsSnapshot(); ok {
		t.Fatalf("FailedToolCallsSnapshot() = (%d, true), want absent with no transcript", count)
	}
}

func TestFailedToolCallsSnapshotCoversTheWholeSessionAfterResume(t *testing.T) {
	t.Parallel()
	// The figure has to be whole-session, not since-restart: a resumed session
	// that restarted its count at 0 would under-report exactly like a windowed
	// one, and under-reporting is the harm the count exists to prevent.
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: dir}))
	if _, err := sess.transcript.Record(failedShellResultTurn("call_1"), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("append: %v", err)
	}
	// The failure is counted from an entry a compaction replaced, another from
	// one it kept.
	if _, err := sess.transcript.Record(schema.NewTurn(schema.TurnCheckpoint, llm.User("checkpoint")), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("append: %v", err)
	}
	if _, err := sess.transcript.Record(failedShellResultTurn("call_kept"), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("append: %v", err)
	}
	meta := sess.Meta()
	sess.Close()

	resumed, err := RestoreSessionFromMetaWithConfig(
		llm.NewClient(), NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(dir), meta,
		RestoreSessionConfig{StateDir: dir},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer resumed.Close()

	count, ok := resumed.FailedToolCallsSnapshot()
	if !ok {
		t.Fatal("FailedToolCallsSnapshot() reported absent after resume, want the pre-restart failures")
	}
	if count != 2 {
		t.Fatalf("FailedToolCallsSnapshot() = %d, want 2 carried across the restart", count)
	}

	if _, err := resumed.transcript.Record(erroredResultTurn("call_2"), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("append after resume: %v", err)
	}
	if count, _ := resumed.FailedToolCallsSnapshot(); count != 3 {
		t.Fatalf("FailedToolCallsSnapshot() = %d, want 3 (before the restart plus after it)", count)
	}
}

func TestFailedToolCallsSnapshotDoesNotChargeAForkChildTheParentsFailures(t *testing.T) {
	t.Parallel()
	// A fork child's transcript opens with a verbatim copy of the parent's
	// prefix. DivergenceTurn is where the child's own history begins, and it
	// bounds the live count exactly as it bounds the token sum.
	dir := t.TempDir()
	parent := newSession(t, withDir(dir), withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: dir}))
	if _, err := parent.transcript.Record(failedShellResultTurn("call_1"), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("append parent failure: %v", err)
	}
	parentMeta := parent.Meta()
	parent.Close()

	// The child reuses the parent's transcript bytes, then declares where its
	// own history starts — the shape the branch child writer produces.
	childMeta := parentMeta
	childMeta.ParentSessionID = parentMeta.ID
	childMeta.DivergenceTurn = 2

	child, err := RestoreSessionFromMetaWithConfig(
		llm.NewClient(), NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(dir), childMeta,
		RestoreSessionConfig{StateDir: dir},
	)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	defer child.Close()

	count, ok := child.FailedToolCallsSnapshot()
	if !ok {
		t.Fatal("FailedToolCallsSnapshot() reported absent for a fork child, want a measured count")
	}
	if count != 0 {
		t.Fatalf("FailedToolCallsSnapshot() = %d, want 0: the parent's failure is not the child's", count)
	}
}

func TestFailedToolCallsSnapshotSurvivesTheSessionEnding(t *testing.T) {
	t.Parallel()
	// A session that ends while someone is watching keeps being served from the
	// daemon until the next read reroutes to disk. Its settled count has to
	// still be there, or the figure vanishes at the moment it stops changing.
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: dir}))
	if _, err := sess.transcript.Record(erroredResultTurn("call_1"), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatalf("append: %v", err)
	}
	sess.Close()

	count, ok := sess.FailedToolCallsSnapshot()
	if !ok {
		t.Fatal("FailedToolCallsSnapshot() reported absent after Close, want the settled count")
	}
	if count != 1 {
		t.Fatalf("FailedToolCallsSnapshot() after Close = %d, want 1", count)
	}
}

func TestFailedToolCallsSnapshotIgnoresATranscriptItCouldNotOpen(t *testing.T) {
	// Belt and braces on the load-bearing rule: a session whose writer was never
	// installed reports absent rather than a fabricated clean run.
	dir := t.TempDir()
	sess := newSession(t, withDir(dir), withConfig(SessionConfig{MaxSubagentDepth: 1, StateDir: dir}))
	defer sess.Close()

	sess.transcript = nil
	if count, ok := sess.FailedToolCallsSnapshot(); ok {
		t.Fatalf("FailedToolCallsSnapshot() = (%d, true), want absent when there is no writer", count)
	}
	_ = filepath.Join(dir, "unused")
}

// pinReadFile writes content to path and pins its mtime, so repeat tracking
// sees the same stamp across rewrites a test wants to keep invisible to it.
func pinReadFile(t *testing.T, path, content string, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// repeatReadFile runs one read_file call in s.
func repeatReadFile(t *testing.T, s *Session, id, path string, args map[string]any) tool.ExecResult {
	t.Helper()
	args["file_path"] = path
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	res := s.execTool(t.Context(), llm.ToolCallData{ID: id, Name: "read_file", Arguments: raw}, "")
	if res.IsError {
		t.Fatalf("read_file %s failed: %s", id, res.Output)
	}
	return res
}

// sessionRound is the session's round counter, the turn a repeat read reports.
func sessionRound(s *Session) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.totalRounds
}

// A repeat read is marked unchanged for any range the session already read,
// including a subset of an earlier read, while an uncovered range is not.
// Exact repeats of a rewritten file stay unchanged only while the bytes match.
func TestRepeatReadOfUnchangedFileIsMarkedUnchanged(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "notes.txt")
	mtime := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	pinReadFile(t, path, "one\ntwo\nthree\n", mtime)
	s := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))

	firstTurn := sessionRound(s)
	first := repeatReadFile(t, s, "r1", path, map[string]any{"offset": 1})
	if first.UnchangedSinceTurn != nil {
		t.Fatal("first read must not be marked unchanged")
	}
	s.mu.Lock()
	s.totalRounds += 3
	s.mu.Unlock()

	subset := repeatReadFile(t, s, "r2", path, map[string]any{"offset": 2})
	if subset.UnchangedSinceTurn == nil || *subset.UnchangedSinceTurn != firstTurn {
		t.Fatalf("subset read: UnchangedSinceTurn=%v, want the earlier read's turn", subset.UnchangedSinceTurn)
	}
	for _, line := range []string{"two", "three"} {
		if !strings.Contains(subset.Output, line) {
			t.Fatalf("subset read must still return line %q: %q", line, subset.Output)
		}
	}

	exact := repeatReadFile(t, s, "r3", path, map[string]any{"offset": 1})
	if exact.UnchangedSinceTurn == nil || *exact.UnchangedSinceTurn != firstTurn {
		t.Fatal("an exact repeat of the first range is a repeat")
	}

	// Rewriting with a new size invalidates even though the mtime is pinned.
	pinReadFile(t, path, "one\ntwo\nthree\nfour\n", mtime)
	if changed := repeatReadFile(t, s, "r4", path, map[string]any{"offset": 1}); changed.UnchangedSinceTurn != nil {
		t.Fatal("a changed file must not be marked unchanged")
	}
	// Same size, same mtime, different bytes: the content hash catches it.
	pinReadFile(t, path, "one\ntwo\nthree\nFOUR\n", mtime)
	if rewritten := repeatReadFile(t, s, "r6", path, map[string]any{"offset": 1}); rewritten.UnchangedSinceTurn != nil {
		t.Fatal("a same-size, same-mtime rewrite must not be marked unchanged")
	}
	if again := repeatReadFile(t, s, "r5", path, map[string]any{"offset": 1}); again.UnchangedSinceTurn == nil {
		t.Fatal("re-reading after the rewrite is a repeat of the new read")
	}

	// An uncovered range is not a repeat, even in the same file state.
	otherDir := t.TempDir()
	otherPath := filepath.Join(otherDir, "notes.txt")
	pinReadFile(t, otherPath, "one\ntwo\nthree\n", mtime)
	other := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(otherDir)))
	if head := repeatReadFile(t, other, "h1", otherPath, map[string]any{"limit": 2}); head.UnchangedSinceTurn != nil {
		t.Fatal("first bounded read must not be marked unchanged")
	}
	tail := repeatReadFile(t, other, "h2", otherPath, map[string]any{"offset": 3})
	if tail.UnchangedSinceTurn != nil {
		t.Fatal("a range no earlier read covered is not a repeat")
	}
	if !strings.Contains(oneLine(tail.Output, 3), "three") {
		t.Fatalf("uncovered read must return line 3: %q", tail.Output)
	}
}

// oneLine is the row of output whose number is line, so a test can assert the
// content of a specific returned line.
func oneLine(output string, line int) string {
	prefix := strconv.Itoa(line) + "\t"
	for row := range strings.SplitSeq(output, "\n") {
		if after, ok := strings.CutPrefix(row, prefix); ok {
			return after
		}
	}
	return ""
}

// Four repeats of one covered range keep returning the file's whole content,
// always attributed to the first read's turn, and the note escalates once the
// same range has been repeated three or more times.
func TestRepeatReadEscalatesHintAfterThreeRepeatsAndNeverStubs(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "notes.txt")
	pinReadFile(t, path, "alpha-one\nbeta-two\ngamma-three\n", time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC))
	s := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))

	firstTurn := sessionRound(s)
	first := repeatReadFile(t, s, "e1", path, map[string]any{"offset": 1, "limit": 3})
	if first.UnchangedSinceTurn != nil {
		t.Fatal("first read must not be marked unchanged")
	}
	base := first.Output
	var hints []string
	for i := 2; i <= 5; i++ {
		res := repeatReadFile(t, s, "e"+strconv.Itoa(i), path, map[string]any{"offset": 1, "limit": 3})
		if res.UnchangedSinceTurn == nil || *res.UnchangedSinceTurn != firstTurn {
			t.Fatalf("repeat %d: UnchangedSinceTurn=%v, want turn %d", i, res.UnchangedSinceTurn, firstTurn)
		}
		for _, line := range []string{"alpha-one", "beta-two", "gamma-three"} {
			if !strings.Contains(res.Output, line) {
				t.Fatalf("repeat %d dropped content %q: %q", i, line, res.Output)
			}
		}
		if !strings.HasPrefix(res.Output, base) {
			t.Fatalf("repeat %d does not keep the original content first: %q", i, res.Output)
		}
		note := res.Output[len(base):]
		if strings.LastIndex(note, "[Unchanged") < 0 {
			t.Fatalf("repeat %d has no repeat note", i)
		}
		hints = append(hints, note)
	}
	// Calls 4 and 5 are the third and fourth repeats: the note must name the
	// count instead of repeating the plain note from earlier repeats.
	for count := 3; count <= 4; count++ {
		note := hints[count-1]
		hint := note[strings.LastIndex(note, "[Unchanged"):]
		if !strings.Contains(hint, strconv.Itoa(count)) {
			t.Fatalf("repeat %d note %q does not name the repeat count %d", count, hint, count)
		}
	}
	if hints[2] == hints[1] {
		t.Fatal("the third repeat must emit a stronger note than the second")
	}
}

// A subset read is invalidated by either a size/mtime change or a same-size,
// same-mtime rewrite of the exact range.
func TestRepeatReadSubsetInvalidatedByDiskChangeAndExactSameStampRewrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "notes.txt")
	mtime := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	var b strings.Builder
	for i := 1; i <= 20; i++ {
		b.WriteString("line-")
		b.WriteString(strconv.Itoa(i))
		b.WriteString("\n")
	}
	pinReadFile(t, path, b.String(), mtime)
	s := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))

	if first := repeatReadFile(t, s, "s1", path, map[string]any{"offset": 1, "limit": 20}); first.UnchangedSinceTurn != nil {
		t.Fatal("first read must not be marked unchanged")
	}
	// A new size discards the tracked spans: a subset read is fresh.
	pinReadFile(t, path, b.String()+"line-21\n", mtime)
	if changed := repeatReadFile(t, s, "s2", path, map[string]any{"offset": 5, "limit": 6}); changed.UnchangedSinceTurn != nil {
		t.Fatal("a subset read after a disk change must not be marked unchanged")
	}

	// Same size and mtime, different bytes: the exact range is fresh.
	otherDir := t.TempDir()
	otherPath := filepath.Join(otherDir, "notes.txt")
	pinReadFile(t, otherPath, b.String(), mtime)
	other := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(otherDir)))
	if first := repeatReadFile(t, other, "s3", otherPath, map[string]any{"offset": 1, "limit": 20}); first.UnchangedSinceTurn != nil {
		t.Fatal("first read must not be marked unchanged")
	}
	rewritten := strings.Replace(b.String(), "line-7\n", "LINE-7\n", 1)
	if len(rewritten) != len(b.String()) {
		t.Fatalf("fixture rewrite changed size: %d != %d", len(rewritten), len(b.String()))
	}
	pinReadFile(t, otherPath, rewritten, mtime)
	if again := repeatReadFile(t, other, "s4", otherPath, map[string]any{"offset": 1, "limit": 20}); again.UnchangedSinceTurn != nil {
		t.Fatal("a same-size, same-mtime rewrite of the exact range must not be marked unchanged")
	}
}

// Compaction clears the repeat spans, because the earlier read left the
// context, but keeps the read-before-write record.
func TestRepeatReadClearedOnCompactionPreservesReadBeforeWrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "notes.txt")
	pinReadFile(t, path, "one\ntwo\nthree\n", time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC))
	s := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))

	if first := repeatReadFile(t, s, "c1", path, map[string]any{"offset": 1}); first.UnchangedSinceTurn != nil {
		t.Fatal("first read must not be marked unchanged")
	}
	if second := repeatReadFile(t, s, "c2", path, map[string]any{"offset": 1}); second.UnchangedSinceTurn == nil {
		t.Fatal("repeat before compaction must be marked unchanged")
	}

	s.mu.Lock()
	snapLen, snapRevision := len(s.history), s.historyRevision
	_, published := s.publishFoldedHistory(snapLen, snapRevision, slices.Clone(s.history))
	s.mu.Unlock()
	if !published {
		t.Fatal("publishFoldedHistory refused to publish")
	}

	if after := repeatReadFile(t, s, "c3", path, map[string]any{"offset": 1}); after.UnchangedSinceTurn != nil {
		t.Fatal("compaction must clear prior reads: the earlier content left the context")
	}
	if warning := s.readBeforeWriteWarning(path); warning != "" {
		t.Fatalf("compaction dropped the read-before-write record: %q", warning)
	}
	raw, err := json.Marshal(map[string]any{"file_path": path, "content": "one\ntwo\nthree\nfour\n"})
	if err != nil {
		t.Fatal(err)
	}
	if write := s.execTool(t.Context(), llm.ToolCallData{ID: "c4", Name: "write_file", Arguments: raw}, ""); write.IsError {
		t.Fatalf("write_file failed: %s", write.Output)
	}
}

// Past-EOF and unnumbered-tail reads carry no comparable range, so they are
// never repeat reads. Image repeats hash the image bytes, not the header text.
func TestRepeatReadSkipsPastEOFAndUnnumberedTailAndHashesImageBytes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	t.Run("past-eof", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(dir, "short.txt")
		pinReadFile(t, path, "one\ntwo\nthree\n", time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC))
		s := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))
		first := repeatReadFile(t, s, "p1", path, map[string]any{"offset": 100})
		if !first.ReadPastEOF {
			t.Fatalf("past-EOF scenario did not run: %+v", first)
		}
		if second := repeatReadFile(t, s, "p2", path, map[string]any{"offset": 100}); second.UnchangedSinceTurn != nil {
			t.Fatal("a past-EOF read must not be tracked as a repeat")
		}
	})

	t.Run("unnumbered-tail", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(dir, "large.log")
		body := strings.Repeat("tail line 0123456789\n", int(execenv.ReadTotalLinesScanCap/20)+1024)
		pinReadFile(t, path, body, time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC))
		s := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))
		first := repeatReadFile(t, s, "u1", path, map[string]any{"offset": -3})
		if !first.ReadUnnumberedTail {
			t.Fatalf("unnumbered-tail scenario did not run: %+v", first)
		}
		if second := repeatReadFile(t, s, "u2", path, map[string]any{"offset": -3}); second.UnchangedSinceTurn != nil {
			t.Fatal("an unnumbered tail read must not be tracked as a repeat")
		}
	})

	t.Run("image-bytes", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "pixel.png")
		mtime := time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC)
		red, blue := testPNG(t, color.RGBA{R: 255, A: 255}), testPNG(t, color.RGBA{B: 255, A: 255})
		size := max(len(red), len(blue))
		red, blue = padBytes(red, size), padBytes(blue, size)
		pinReadFile(t, path, string(red), mtime)
		s := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))

		if first := repeatReadFile(t, s, "i1", path, map[string]any{}); first.UnchangedSinceTurn != nil || len(first.ImageData) == 0 {
			t.Fatalf("first image read: unchanged=%v image bytes=%d", first.UnchangedSinceTurn, len(first.ImageData))
		}
		if again := repeatReadFile(t, s, "i2", path, map[string]any{}); again.UnchangedSinceTurn == nil {
			t.Fatal("re-reading unchanged image bytes must be marked unchanged")
		}
		pinReadFile(t, path, string(blue), mtime)
		if rewritten := repeatReadFile(t, s, "i3", path, map[string]any{}); rewritten.UnchangedSinceTurn != nil {
			t.Fatal("a same-size, same-mtime image rewrite must not be marked unchanged")
		}
	})
}

// testPNG encodes a 2x2 image filled with c.
func testPNG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for y := range 2 {
		for x := range 2 {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// padBytes appends zero bytes after a PNG's IEND to size, which decoders skip.
func padBytes(b []byte, size int) []byte {
	if len(b) >= size {
		return b
	}
	return append(slices.Clone(b), make([]byte, size-len(b))...)
}

// A large memory page keeps its long-page note now that memory_read returns a
// tool.TextResult, and the generated index keeps exactly one continuation
// footer.
func TestMemoryReadLargePagePreservesSizeNoteWithTextResult(t *testing.T) {
	t.Parallel()
	s, scope := memoryWritesSession(t)
	long := "# Long\n" + strings.Repeat("opaque-long-line-93\n", 300)
	seedMemoryPage(t, scope, "long.md", long)
	res := memoryExec(t, s, "memory_read", map[string]any{"scope": "personal", "file_path": "long.md"})
	if res.IsError {
		t.Fatal(res.Output)
	}
	if !strings.Contains(res.Output, "# Long") {
		t.Fatalf("page content missing: %q", res.Output)
	}
	if want := memoryPageSizeNote(len(long), s.memoryGardeningSkillAvailable()); !strings.HasSuffix(res.Output, want) {
		t.Fatalf("large page read lost its size note: %q", res.Output[max(0, len(res.Output)-160):])
	}

	for i := range 4 {
		seedMemoryPage(t, scope, "p"+strconv.Itoa(i)+".md", "---\ndescription: opaque page\ntags: [t]\nupdated: 2026-10-01\n---\n")
	}
	index := memoryExec(t, s, "memory_read", map[string]any{"scope": "personal", "file_path": "MEMORY.md", "offset": 1, "limit": 2})
	if index.IsError {
		t.Fatal(index.Output)
	}
	if body, footer, ok := strings.Cut(index.Output, "\n\n"); !ok || body == "" || footer == "" {
		t.Fatalf("sliced index missing its single footer: %q", index.Output)
	}
	if strings.Count(index.Output, "\n\n") != 1 {
		t.Fatalf("sliced index emitted more than one footer: %q", index.Output)
	}
}

// An engine-paged read_file result already stops cleanly at 48 KB with an
// offset= continuation footer; the session must not also treat it as a
// registry-truncated output and append a redundant artifact/read_transcript
// pointer holding only the identical page.
func TestPagedReadFileDoesNotAttachRedundantArtifact(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "large.txt")
	const totalLines = 2000
	body := strings.Repeat(strings.Repeat("a", 60)+"\n", totalLines)
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))
	res := repeatReadFile(t, s, "r-big", path, map[string]any{})
	if res.Truncated {
		t.Fatalf("engine-paged read set ExecResult.Truncated=true; want false (registry did not cut it)")
	}
	if !strings.Contains(res.Output, "offset=") {
		t.Fatalf("engine-paged read missing offset= continuation footer: tail=%q", res.Output[max(0, len(res.Output)-200):])
	}
	if strings.Contains(res.Output, "artifact:") || strings.Contains(res.Output, "read_transcript(") {
		t.Fatalf("engine-paged read attached a redundant artifact/read_transcript hint: tail=%q", res.Output[max(0, len(res.Output)-240):])
	}
}

// memory_read on MEMORY.md must derive its continuation footer from the lines
// NumberLines actually emitted, both when the 48 KB byte cap cuts a large
// generated index and when a negative offset selects a tail slice.
func TestMemoryReadIndexFooterMatchesByteCappedAndNegativeOffsetOutput(t *testing.T) {
	t.Parallel()
	s, scope := memoryWritesSession(t)
	for i := range 360 {
		name := fmt.Sprintf("p%03d.md", i)
		desc := fmt.Sprintf("when handling memory index entry %03d across a long descriptive trigger clause %s", i, strings.Repeat("x", 90))
		seedMemoryPage(t, scope, name, "---\ndescription: "+desc+"\ntags: [t]\nupdated: 2026-10-01\n---\n")
	}

	full := memoryExec(t, s, "memory_read", map[string]any{"scope": "personal", "file_path": "MEMORY.md"})
	if full.IsError {
		t.Fatal(full.Output)
	}
	rowsBody, footer, hasFooter := strings.Cut(full.Output, "\n\n")
	if !hasFooter || footer == "" {
		t.Fatalf("byte-capped MEMORY.md read emitted no continuation footer (len=%d)", len(full.Output))
	}
	lines := strings.Split(strings.TrimSuffix(rowsBody, "\n"), "\n")
	lastRowNum, _, ok := strings.Cut(lines[len(lines)-1], "\t")
	if !ok {
		lastRowNum, _, ok = strings.Cut(lines[len(lines)-1], ":")
	}
	lastShown, err := strconv.Atoi(strings.TrimSpace(lastRowNum))
	if !ok || err != nil || lastShown <= 0 || lastShown >= 360 {
		t.Fatalf("expected byte-capped index to stop before line 360; last line=%q", lines[len(lines)-1])
	}
	wantNext := fmt.Sprintf("offset=%d", lastShown+1)
	if !strings.Contains(footer, wantNext) {
		t.Fatalf("byte-capped MEMORY.md footer = %q, want %q", footer, wantNext)
	}

	tail := memoryExec(t, s, "memory_read", map[string]any{"scope": "personal", "file_path": "MEMORY.md", "offset": -50, "limit": 10})
	if tail.IsError {
		t.Fatal(tail.Output)
	}
	tailBody, tailFooter, hasTailFooter := strings.Cut(tail.Output, "\n\n")
	if !hasTailFooter || tailFooter == "" {
		t.Fatalf("negative-offset MEMORY.md slice missing footer: %q", tail.Output)
	}
	tailLines := strings.Split(strings.TrimSuffix(tailBody, "\n"), "\n")
	firstTok, _, _ := strings.Cut(tailLines[0], "\t")
	lastTok, _, _ := strings.Cut(tailLines[len(tailLines)-1], "\t")
	firstTail, _ := strconv.Atoi(strings.TrimSpace(firstTok))
	lastTail, _ := strconv.Atoi(strings.TrimSpace(lastTok))
	if firstTail <= 1 || lastTail != firstTail+9 {
		t.Fatalf("negative-offset slice rows = %d..%d, want 10 rows near tail", firstTail, lastTail)
	}
	wantRange := fmt.Sprintf("%d-%d", firstTail, lastTail)
	wantTailNext := fmt.Sprintf("offset=%d", lastTail+1)
	if !strings.Contains(tailFooter, wantRange) || !strings.Contains(tailFooter, wantTailNext) {
		t.Fatalf("negative-offset MEMORY.md footer = %q, want range %q and %q", tailFooter, wantRange, wantTailNext)
	}
}

// Following a clamped line's own offset=N limit=1 recovery hint must not be
// flagged as an unchanged repeat of the earlier clamped read.
func TestRepeatReadDoesNotFlagLimitOneUncutEscapeAfterClampedRead(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "minified.js")
	body := "header\n" + strings.Repeat("z", 5000) + "\nfooter\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))

	first := repeatReadFile(t, s, "r-clamped", path, map[string]any{})
	if first.UnchangedSinceTurn != nil {
		t.Fatal("first read must not be marked unchanged")
	}
	escape := repeatReadFile(t, s, "r-escape", path, map[string]any{"offset": 2, "limit": 1})
	if escape.UnchangedSinceTurn != nil {
		t.Fatalf("offset=2 limit=1 uncut recovery after clamped read must not be flagged unchanged (UnchangedSinceTurn=%d, output tail=%q)",
			*escape.UnchangedSinceTurn, escape.Output[max(0, len(escape.Output)-160):])
	}
	if !strings.Contains(escape.Output, strings.Repeat("z", 5000)) {
		t.Fatal("offset=2 limit=1 did not return the full uncut line")
	}
}

// Writing, editing, or patching a file invalidates any pre-write repeat spans
// for that path, even when the mutation preserves the file's size and mtime
// and the follow-up read only inspects a subset range.
func TestReadFileRepeatInvalidatedBySessionWrites(t *testing.T) {
	t.Parallel()
	mtime := time.Date(2026, 7, 8, 9, 10, 11, 0, time.UTC)
	var initialBuilder strings.Builder
	for i := 1; i <= 20; i++ {
		fmt.Fprintf(&initialBuilder, "line-%02d\n", i)
	}
	initial := initialBuilder.String()
	updated := strings.Replace(initial, "line-07\n", "LINE-07\n", 1)
	if len(updated) != len(initial) {
		t.Fatalf("fixture rewrite changed size: %d != %d", len(updated), len(initial))
	}

	cases := []struct {
		name   string
		mutate func(t *testing.T, s *Session, path string)
	}{
		{
			name: "write_file",
			mutate: func(t *testing.T, s *Session, path string) {
				raw, err := json.Marshal(map[string]any{"file_path": path, "content": updated})
				if err != nil {
					t.Fatal(err)
				}
				if res := s.execTool(t.Context(), llm.ToolCallData{ID: "w1", Name: "write_file", Arguments: raw}, ""); res.IsError {
					t.Fatalf("write_file failed: %s", res.Output)
				}
			},
		},
		{
			name: "edit_file",
			mutate: func(t *testing.T, s *Session, path string) {
				raw, err := json.Marshal(map[string]any{
					"file_path": path,
					"edits":     []any{map[string]any{"old_string": "line-07", "new_string": "LINE-07"}},
				})
				if err != nil {
					t.Fatal(err)
				}
				if res := s.execTool(t.Context(), llm.ToolCallData{ID: "e1", Name: "edit_file", Arguments: raw}, ""); res.IsError {
					t.Fatalf("edit_file failed: %s", res.Output)
				}
			},
		},
		{
			name: "apply_patch",
			mutate: func(t *testing.T, s *Session, path string) {
				patch := "*** Begin Patch\n*** Update File: notes.txt\n@@\n line-06\n-line-07\n+LINE-07\n line-08\n*** End Patch\n"
				raw, err := json.Marshal(map[string]any{"patch": patch})
				if err != nil {
					t.Fatal(err)
				}
				if res := s.execTool(t.Context(), llm.ToolCallData{ID: "p1", Name: "apply_patch", Arguments: raw}, ""); res.IsError {
					t.Fatalf("apply_patch failed: %s", res.Output)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			path := filepath.Join(dir, "notes.txt")
			pinReadFile(t, path, initial, mtime)
			s := newSession(t, withEnv(execenv.NewLocalExecutionEnvironment(dir)))

			if first := repeatReadFile(t, s, "r1", path, map[string]any{"offset": 1, "limit": 20}); first.UnchangedSinceTurn != nil {
				t.Fatal("first read must not be marked unchanged")
			}
			tc.mutate(t, s, path)
			// Pin mtime back to the pre-write timestamp to simulate a same-tick
			// rewrite of identical byte size, where only write-side invalidation
			// prevents a subset read from matching the stale pre-write span.
			if err := os.Chtimes(path, mtime, mtime); err != nil {
				t.Fatal(err)
			}
			after := repeatReadFile(t, s, "r2", path, map[string]any{"offset": 5, "limit": 6})
			if after.UnchangedSinceTurn != nil {
				t.Fatalf("%s did not invalidate priorReads: subset read falsely marked unchanged since turn %d", tc.name, *after.UnchangedSinceTurn)
			}
			if !strings.Contains(after.Output, "LINE-07") {
				t.Fatalf("subset read after %s missing updated line: %q", tc.name, after.Output)
			}
		})
	}
}

// TestRootAllowanceFromConfig verifies that a root session derives its
// delegationAllowance from MaxSubagentDepth (spec §1: "Root allowance = config").
// Zero MaxSubagentDepth defaults to 1.
//
// Red today: the delegationAllowance field does not exist.
func TestRootAllowanceFromConfig(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()

	tests := []struct {
		name             string
		maxSubagentDepth int
		wantAllowance    int
	}{
		{
			name:             "default (zero) gives 2",
			maxSubagentDepth: 0,
			wantAllowance:    2,
		},
		{
			name:             "explicit 1 gives 1",
			maxSubagentDepth: 1,
			wantAllowance:    1,
		},
		{
			name:             "explicit 2 gives 2",
			maxSubagentDepth: 2,
			wantAllowance:    2,
		},
		{
			name:             "explicit 3 gives 3",
			maxSubagentDepth: 3,
			wantAllowance:    3,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), SessionConfig{
				MaxSubagentDepth: tc.maxSubagentDepth,
			})
			if err != nil {
				t.Fatalf("NewSession: %v", err)
			}
			defer sess.Close()

			if got := sess.delegationAllowance; got != tc.wantAllowance {
				t.Fatalf("root delegationAllowance = %d, want %d (MaxSubagentDepth=%d)", got, tc.wantAllowance, tc.maxSubagentDepth)
			}
		})
	}
}

// TestRestoredRootAllowanceFromConfig verifies that a RESUMED root session
// derives its delegationAllowance from MaxSubagentDepth, exactly like a fresh
// root (spec §1: "Root allowance = config"). Zero MaxSubagentDepth defaults to 2.
//
// Red today: RestoreSessionFromMetaWithConfig sets delegationAllowance from the
// zero-valued spawn carrier, so a restored root gets allowance 0 and every
// delegate spawn is rejected by the allowance gate.
func TestRestoredRootAllowanceFromConfig(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})

	tests := []struct {
		name             string
		maxSubagentDepth int
		wantAllowance    int
	}{
		{
			name:             "default (zero) gives 2",
			maxSubagentDepth: 0,
			wantAllowance:    2,
		},
		{
			name:             "explicit 2 gives 2",
			maxSubagentDepth: 2,
			wantAllowance:    2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			meta := schema.SessionMeta{
				ID:        "01TESTRESTOREROOT",
				ProfileID: "openai",
				Model:     "gpt-5.2",
				Config:    (SessionConfig{MaxSubagentDepth: tc.maxSubagentDepth}).toSnapshot(),
			}
			sess, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{StateDir: t.TempDir()})
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			defer sess.Close()

			if got := sess.delegationAllowance; got != tc.wantAllowance {
				t.Fatalf("restored root delegationAllowance = %d, want %d (MaxSubagentDepth=%d)", got, tc.wantAllowance, tc.maxSubagentDepth)
			}
		})
	}
}

// syncCountingFS wraps a session's real transcript filesystem and counts the
// fsyncs made through it, recording which entry kinds the last write carried.
// A sync that settles the per-round assistant turn can then be told apart from
// one that settles a turn completion by what it covered, with no clock.
type syncCountingFS struct {
	afero.Fs
	mu     sync.Mutex
	last   schema.TurnKind
	syncs  int
	covers []schema.TurnKind
}

func (fs *syncCountingFS) OpenFile(name string, flags int, mode os.FileMode) (afero.File, error) {
	f, err := fs.Fs.OpenFile(name, flags, mode)
	if err != nil {
		return nil, err
	}
	return &syncCountingFile{File: f, fs: fs}, nil
}

type syncCountingFile struct {
	afero.File
	fs *syncCountingFS
}

func (f *syncCountingFile) Write(p []byte) (int, error) {
	var entry transcript.Entry
	if err := json.Unmarshal(bytesTrimNewline(p), &entry); err == nil && entry.Turn.Kind != "" {
		f.fs.mu.Lock()
		f.fs.last = entry.Turn.Kind
		f.fs.mu.Unlock()
	}
	return f.File.Write(p)
}

func (f *syncCountingFile) Sync() error {
	f.fs.mu.Lock()
	f.fs.syncs++
	f.fs.covers = append(f.fs.covers, f.fs.last)
	f.fs.mu.Unlock()
	return f.File.Sync()
}

// counts returns the number of fsyncs and, for each, the kind of the last
// entry written before it.
func (fs *syncCountingFS) counts() (int, []schema.TurnKind) {
	fs.mu.Lock()
	defer fs.mu.Unlock()
	return fs.syncs, append([]schema.TurnKind(nil), fs.covers...)
}

func bytesTrimNewline(p []byte) []byte {
	for len(p) > 0 && (p[len(p)-1] == '\n' || p[len(p)-1] == '\r') {
		p = p[:len(p)-1]
	}
	return p
}

// A round's assistant turn is recorded without forcing an fsync of its own.
// The append lands and is readable through the normal read path while the
// writer is still dirty; the sync is left to the interval gate.
func TestAnAssistantTurnIsRecordedWithoutForcingASync(t *testing.T) {
	s, _ := newExecutionSession(t)
	fs := attachSyncCountingTranscript(t, s, time.Hour)
	if err := s.appendAssistantTurn(llm.Response{Message: llm.Assistant("a round's answer")}, ModelAttemptMetadata{}); err != nil {
		t.Fatalf("appendAssistantTurn: %v", err)
	}
	if syncs, covers := fs.counts(); syncs != 0 {
		t.Fatalf("the assistant turn forced %d fsyncs, want none: covered kinds %v", syncs, covers)
	}
	// Readable now, through the same reader production uses, before any sync.
	entries := transcriptEntries(t, s)
	found := false
	for _, entry := range entries {
		if entry.Turn.Kind == schema.TurnAssistant {
			found = true
		}
	}
	if !found {
		t.Fatalf("the recorded assistant turn is not readable before its sync; entries = %d", len(entries))
	}
}

// A turn completion still syncs through its real call site. A deferred
// assistant turn ahead of it leaves the writer dirty, and the completion's
// synced door settles that debt: exactly one sync follows, and it covers the
// completion, so the terminal status never waits on an interval.
func TestATurnCompletionSyncsOnceAfterADeferredAssistantTurn(t *testing.T) {
	s, _ := newExecutionSession(t)
	fs := attachSyncCountingTranscript(t, s, time.Hour)
	if err := s.appendAssistantTurn(llm.Response{Message: llm.Assistant("a round's answer")}, ModelAttemptMetadata{}); err != nil {
		t.Fatalf("appendAssistantTurn: %v", err)
	}
	// completeTurn is the completion write a turn that no running process owns
	// takes; completeExecution's own write is the same door. Driving the door
	// helper here would pass even if that call site changed doors.
	if _, err := s.completeTurn("turn-1", schema.TurnCompleted); err != nil {
		t.Fatalf("completeTurn: %v", err)
	}
	syncs, covers := fs.counts()
	if syncs != 1 {
		t.Fatalf("made %d fsyncs, want exactly the completion's: covered kinds %v", syncs, covers)
	}
	if covers[0] != schema.TurnCompletion {
		t.Fatalf("the sync covered %q, want the completion", covers[0])
	}
}

// attachSyncCountingTranscript reopens the session's transcript on an FS that
// counts fsyncs and arms the writer's interval an hour out, so any sync a test
// observes came from a door rather than the interval gate.
func attachSyncCountingTranscript(t *testing.T, s *Session, interval time.Duration) *syncCountingFS {
	t.Helper()
	fs := &syncCountingFS{Fs: afero.NewOsFs()}
	w, _, err := transcript.OpenWriterForSessionWithFS(fs, s.TranscriptPath(), s.ID())
	if err != nil {
		t.Fatalf("OpenWriterForSessionWithFS: %v", err)
	}
	w.SyncInterval = interval
	s.mu.Lock()
	s.setTranscriptLocked(w)
	s.mu.Unlock()
	return fs
}
