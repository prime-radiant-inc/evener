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
	"reflect"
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
	"primeradiant.com/evener/agent/internal/hooks"
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/sysmsg"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/turn"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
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

func TestTurnRunRoundLimitOutcome(t *testing.T) {
	t.Parallel()
	run := newTurnRun("hello", nil, EntryUserInput, nil)
	run.rounds = turn.NewRounds(false, 4, 4)
	finished, err := run.finishRounds(false)
	if finished.GoalBoundary {
		t.Fatal("user round exhaustion resumed a goal")
	}
	exhausted, ok := budgetExhaustionFromError(err)
	if !ok || exhausted.Budget != exhaustedBudgetToolRounds || exhausted.Limit != 4 || !exhausted.Resumable {
		t.Fatalf("outcome error = %#v, want a resumable tool-round exhaustion at 4", err)
	}
}

func TestTurnRunDelegateAttentionWithPendingWork(t *testing.T) {
	t.Parallel()
	var s *Session
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
		s.enqueueJobNotification(delivery.JobNotification{JobID: "finished-during-attention"})
		return bareTextResponse("Attention prose", llm.FinishReasonStop)
	})
	s, _, lease := newAttentionDelegateTestSession(t, t.TempDir(), adapter)
	ctx := context.WithValue(tripwireCtx(t), delegateRunLeaseContextKey{}, lease)
	text, _, err := s.processOneInput(ctx, "inspect attention", nil, EntryDelegateAttention, nil)
	if err != nil {
		t.Fatal(err)
	}
	if text != "" || !s.quietlyYielded() || s.peekNotifications() != 1 || len(adapter.Requests()) != 1 {
		t.Fatalf("text=%q quiet=%v pending=%d requests=%d", text, s.quietlyYielded(), s.peekNotifications(), len(adapter.Requests()))
	}
}

func TestTurnRunAttemptResultKeepsAttemptModel(t *testing.T) {
	t.Parallel()
	run := newTurnRun("hello", nil, EntryUserInput, nil)
	primary := &provider.Profile{}
	used := &provider.Profile{}
	run.accepted = attemptResult{profile: primary, usedProfile: used}
	if run.dispatchProfile() != used {
		t.Fatal("tool dispatch did not use the model that answered")
	}
	run.accepted = attemptResult{profile: primary}
	if run.dispatchProfile() != primary {
		t.Fatal("tool dispatch did not fall back to the round profile without a used profile")
	}
}
