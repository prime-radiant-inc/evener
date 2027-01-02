package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/devtool/shardrun"
	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/internal/loopbackguard"
	"primeradiant.com/evener/test/e2e/fakellm"
)

// preTurnParkSeconds is how long the session is held inside its pre-turn work.
// Long enough to sample and act through several RPC round trips, well under the
// 10s cap agent/command.runInlineCommand puts on an inline span.
const preTurnParkSeconds = 3

// parkInPreTurnWork writes a plugin whose /park command shells out, and returns
// the directory to hand the daemon as --plugin-dir.
//
// This is the deterministic coordination the measurement needs. Pre-turn work
// is a few instructions wide for ordinary input and no test seam reaches into a
// spawned daemon, so an out-of-process sampler could only ever report what the
// scheduler happened to allow -- which is how the previous version of this test
// sampled a turn boundary 22 times and never once observed the second turn.
//
// A plugin slash command is production machinery (LaunchConfigLayer.PluginDirs
// is a real launch layer, with a settings UI) that lands exactly in the window:
// processOneInput expands it (agent/session_lifecycle.go:977, the
// `kind == EntryUserInput` branch) 23 lines BEFORE
// s.setStateIfOpenLocked(SessionProcessing) at :1000, and agent/command.Expand
// runs an inline !`cmd` span synchronously. The state it holds open is the
// ordinary transient state of every turn; the command only makes it long enough
// to measure.
func parkInPreTurnWork(t *testing.T, sentinel string) string {
	t.Helper()
	return parkInPreTurnWorkRunning(t, sentinel, fmt.Sprintf("sleep %d", preTurnParkSeconds))
}

// parkInPreTurnWorkUntil is parkInPreTurnWork with the window held open until
// release exists instead of for a fixed span. A fixed span races the machine:
// under CI load the RPC round trips between the wire going active and the Stop
// can outlast any park short enough to stay under the 10s inline-span cap, and
// the run then reports "the park closed before the Stop landed" -- a load
// artifact, not a result. Gating on the test's own release removes that timing
// assumption: the Stop lands inside the window however long the round trips
// take, and the inline span's 10s cap still bounds a run that never releases.
// It touches marker first, so the test can wait for the window to open rather
// than infer it from the wire's own timing.
func parkInPreTurnWorkUntil(t *testing.T, sentinel, marker, release string) string {
	t.Helper()
	span := fmt.Sprintf("touch %s; while [ ! -f %s ]; do sleep 0.1; done", shellQuotePath(marker), shellQuotePath(release))
	return parkInPreTurnWorkRunning(t, sentinel, span)
}

// shellQuotePath quotes a path for the parked command's POSIX shell, so a
// t.TempDir() containing spaces or metacharacters cannot break the park or its
// open-window signal.
func shellQuotePath(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// parkInPreTurnWorkRunning writes the plugin whose command body is span: the
// inline !`cmd` a parked run executes. It returns the --plugin-dir.
func parkInPreTurnWorkRunning(t *testing.T, sentinel, span string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
		t.Fatalf("create plugin metadata dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "plugin.json"),
		[]byte(`{"name": "preturn-park"}`), 0o600); err != nil {
		t.Fatalf("write plugin.json: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "commands"), 0o755); err != nil {
		t.Fatalf("create plugin commands dir: %v", err)
	}
	// Only a PLUGIN command executes its inline spans; a evener-wide command
	// expands inert (agent/session_skills.go). The sentinel rides in the
	// body so the model request proves this expansion is what ran.
	body := "---\ndescription: hold the session in pre-turn work\n---\n" + sentinel + " !`" + span + "`\n"
	if err := os.WriteFile(filepath.Join(dir, "commands", "park.md"), []byte(body), 0o600); err != nil {
		t.Fatalf("write park command: %v", err)
	}
	return dir
}

// awaitFile waits for path to exist, so a test can synchronize on a signal a
// parked pre-turn command makes rather than on a fixed span or the wire's own
// timing.
func awaitFile(ctx context.Context, t *testing.T, path, what string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", what, ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	t.Fatalf("timed out waiting for %s (%s)", what, path)
}

// requireStopLandsDuringPreTurnWork asserts the invariant that replaced the
// pinned defect, and proves the run measured it rather than stumbling past it.
//
// This assertion used to run the other way: it pinned a REFUSAL, because
// InterruptClientMutation's precondition sampled s.WireState() -- the SESSION's
// state -- while the wire publishes active from the DAEMON's reservation, and
// during pre-turn work those disagree. Kata vewa fixed that: the precondition
// now also accepts a turn the durable snapshot has claimed, so a session with
// work in progress can be stopped whether or not it has reached the model yet.
//
// A pass still has to be earned. If the park closed while the Stop was in
// flight, what landed was a Stop against a running turn -- true, but nothing to
// do with pre-turn work -- and reporting that as a pass would leave the window
// untested. The two are separable by observation rather than timing margin:
// pre-turn work ends before the model round begins, so a model request waiting
// here means the window had already closed. A Stop that lands inside the window
// cancels the turn before it ever reaches the model, so nothing arrives.
func requireStopLandsDuringPreTurnWork(ctx context.Context, t *testing.T, provider *fakellm.Server, receipt appwire.TurnInterruptResponse, interruptErr error, where string) {
	t.Helper()
	if interruptErr != nil {
		t.Fatalf("Stop %s was refused: %v -- the user was looking at a Stop button on a session the wire said was working", where, interruptErr)
	}
	if receipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("Stop %s returned disposition %q, want %q", where, receipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}
	probe, cancelProbe := context.WithTimeout(ctx, 750*time.Millisecond)
	defer cancelProbe()
	if call, err := provider.Next(probe.Done()); err == nil {
		call.RespondText("park had already closed")
		t.Fatalf("the park closed before the Stop landed %s: a model request was already waiting, so this run measured a Stop against a RUNNING turn and says nothing about pre-turn work. Rerun; do not read this as the window being covered", where)
	}
}

// TestE2E_ControlInvariantDuringPreTurnWorkOnTheFirstTurn is the smallest form
// of the defect: no queue, no turn boundary, nothing to drain. A thread whose
// OPENING prompt is a slash command spends the whole expansion with the wire
// publishing status=active -- which is the entirety of the composer's gate
// (submitRouting.ts's isTurnActive: statusType === "active"; the published id
// names the transcript row) -- while the session reports itself idle and
// refuses Stop.
//
// This case exists because the defect was first found at a turn boundary and
// mis-scoped there. It is not a boundary defect. Pre-turn work runs on EVERY
// turn, the first included, and a fix that only covers the drain-loop window
// would leave this one standing.
func TestE2E_ControlInvariantDuringPreTurnWorkOnTheFirstTurn(t *testing.T) {
	stack, provider := startE2EHubStack(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := stack.dialRPC(ctx, t)

	const openingSentinel = "EVENER-E2E-FIRST-TURN-PARKED"
	// Hold the pre-turn window open until the Stop below has landed, rather
	// than for a fixed span a loaded machine can outlast.
	marker := filepath.Join(t.TempDir(), "parked")
	release := filepath.Join(t.TempDir(), "release-park")
	// Best-effort release at test end, so a failure before the explicit release
	// below does not leave the parked command running until its 10s cap.
	t.Cleanup(func() { _ = os.WriteFile(release, []byte("go"), 0o600) })
	pluginDir := parkInPreTurnWorkUntil(t, openingSentinel, marker, release)

	started, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness: "evener",
		CWD:     stack.workDir,
		// The opening prompt IS the slash command, so the session parks in
		// pre-turn work before it has ever been processing.
		Input: []appwire.InputItem{{Type: "text", Text: "/park"}},
		Model: stack.model,
		LaunchOverrides: &appwire.LaunchConfigLayer{
			Sandbox:    "off",
			PluginDirs: []string{pluginDir},
		},
	})
	if err != nil {
		t.Fatalf("thread/start: %v", err)
	}
	ref := started.Thread.Evener.Ref
	t.Cleanup(func() {
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelShutdown()
		if _, err := clientRequest[appwire.EmptyResponse](shutdownCtx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
			t.Errorf("thread/shutdown left the daemon running: %v", err)
		}
	})

	// The window is open once the parked command has started. Synchronizing on
	// the park's own signal, rather than on the wire, is what makes this
	// deterministic: on the opening turn the wire's active turn id is only
	// published as the window closes, so waiting for it (awaitActiveTurn) put
	// the Stop at the boundary and raced the closing park under CI load.
	awaitFile(ctx, t, marker, "the parked pre-turn window to open")
	read, err := clientRequest[appwire.ThreadReadResponse](ctx, client, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		t.Fatalf("thread/read inside the pre-turn window: %v", err)
	}
	// The composer's control derivation reads the STATUS alone (never
	// activeTurnId; see Composer.tsx and appwire-client's submitRouting), so
	// status=active with interrupt=true is the whole of the gate that shows Stop
	// while the session is working across its pre-turn work.
	if read.Thread.Status.Type != string(appwire.ThreadStatusActive) {
		t.Fatalf("the wire published status=%q while the session was in pre-turn work, want %q: the composer would not be showing Stop", read.Thread.Status.Type, appwire.ThreadStatusActive)
	}
	if !read.Thread.Evener.Capabilities.Interrupt {
		t.Fatalf("interrupt=false while the session is working in pre-turn work: the composer hides Stop")
	}
	t.Logf("on the first turn, inside its pre-turn work, the wire published status=active (activeTurnId=%q) with steer=%v interrupt=%v",
		read.Thread.Evener.ActiveTurnID, read.Thread.Evener.Capabilities.Steer, read.Thread.Evener.Capabilities.Interrupt)
	receipt, interruptErr := clientRequest[appwire.TurnInterruptResponse](ctx, client, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
	})
	// The Stop has landed (or been refused): release the park so the inline
	// command ends whether or not the Stop's cancellation already reached it.
	if err := os.WriteFile(release, []byte("go"), 0o600); err != nil {
		t.Fatalf("release the park: %v", err)
	}
	requireStopLandsDuringPreTurnWork(ctx, t, provider, receipt, interruptErr, "on the first turn")
	t.Logf("a Stop pressed on the FIRST turn, with no queue and no turn boundary, while the wire showed status=active, was applied")

	// The Stop cancelled the turn inside its pre-turn work, so the model was
	// never called and the session settles without one. That is the whole
	// point: the opening prompt never reached the provider.
	awaitThread(ctx, t, client, ref, "the stopped session to settle", func(thread appwire.Thread) bool {
		return thread.Status.Type != string(appwire.ThreadStatusActive)
	})
}

// TestE2E_StopIsOfferedWheneverTheWireSaysActive is the OTHER half of the same
// window, and the half a user actually sees first (kata 5gdv).
//
// The test above measures whether a Stop is accepted. This one measures whether
// the composer offers a Stop to press: the capability set published beside
// status=active must say interrupt=true, because Composer.tsx renders Stop on
// exactly that bit. A set saying steer=true interrupt=false draws Steer and
// Send with a gap where Stop belongs, which is the shape Jesse reported.
//
// The invariant asserted here is the composer's own gate, not an
// implementation detail: whenever the wire publishes a status the composer
// reads as a running turn, the capability that decides whether Stop is drawn
// must be true. A user who can see that the agent is working must be able to
// see the button that stops it.
func TestE2E_StopIsOfferedWheneverTheWireSaysActive(t *testing.T) {
	stack, provider := startE2EHubStack(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := stack.dialRPC(ctx, t)

	const openingSentinel = "EVENER-E2E-STOP-OFFERED-PARKED"
	pluginDir := parkInPreTurnWork(t, openingSentinel)

	started, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness:         "evener",
		CWD:             stack.workDir,
		Input:           []appwire.InputItem{{Type: "text", Text: "/park"}},
		Model:           stack.model,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off", PluginDirs: []string{pluginDir}},
	})
	if err != nil {
		t.Fatalf("thread/start: %v", err)
	}
	ref := started.Thread.Evener.Ref
	t.Cleanup(func() {
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelShutdown()
		if _, err := clientRequest[appwire.EmptyResponse](shutdownCtx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
			t.Errorf("thread/shutdown left the daemon running: %v", err)
		}
	})

	// The state a user acts on: the composer's isTurnActive is satisfied, so it
	// is drawing a busy composer with Steer in it.
	turnID := awaitActiveTurn(ctx, t, client, ref, "")

	read, err := clientRequest[appwire.ThreadReadResponse](ctx, client, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		t.Fatalf("thread/read inside the pre-turn window: %v", err)
	}
	caps := read.Thread.Evener.Capabilities
	t.Logf("wire published status=%s activeTurnId=%s with steer=%v interrupt=%v",
		read.Thread.Status.Type, read.Thread.Evener.ActiveTurnID, caps.Steer, caps.Interrupt)

	// Guard the premise: if the park has closed, this read is of a running turn
	// and says nothing about the window.
	if read.Thread.Status.Type != string(appwire.ThreadStatusActive) || read.Thread.Evener.ActiveTurnID != turnID {
		t.Fatalf("the window closed before the read: status=%q activeTurnId=%q (turn was %s); rerun",
			read.Thread.Status.Type, read.Thread.Evener.ActiveTurnID, turnID)
	}
	if !caps.Steer {
		t.Fatalf("steer=false while the wire published status=active turn %s: the asymmetry this test is about is not present, so its measurement of interrupt means something else", turnID)
	}
	if !caps.Interrupt {
		t.Fatalf("the wire published status=active turn %s with steer=true and interrupt=FALSE: the composer draws Steer and Send and hides Stop, for a session the user can see is working", turnID)
	}

	// Let the parked turn finish so the thread shuts down cleanly.
	round, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the parked turn's model request: %v", err)
	}
	if !round.Contains(openingSentinel) {
		t.Fatalf("the parked command never reached the model; messages:\n%s", strings.Join(round.Texts(), "\n"))
	}
	round.RespondToolCall("communicate", communicateArgs("parked turn done"))
}

// TestE2E_PushedActiveStatusAlwaysCarriesStop measures the PUSH path across a
// queued drain, which is the shape of Jesse's live report (kata 5gdv): a queued
// message on a session that was already working, and afterwards a composer with
// Steer and Send in it and no Stop, for the whole of the next turn.
//
// Pull and push answer this question from different places, and only pull was
// ever measured. thread/read recomputes the set on demand, so a client that
// re-reads is always told the truth. A subscriber is not: it holds whatever the
// last thread/status/changed pushed, and the reducer replaces the set only on
// that frame (appwire-client/typescript/reducer.ts, `n.params.capabilities ??
// model.capabilities`). Status does not change again until the turn ends, so a
// set pushed at the start of a turn is the set the composer uses for all of it.
//
// The assertion is the invariant, not the ordering: no frame that tells a
// client a turn is running may tell it in the same breath that Stop is
// unavailable.
func TestE2E_PushedActiveStatusAlwaysCarriesStop(t *testing.T) {
	stack, provider := startE2EHubStack(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := stack.dialRPC(ctx, t)

	const (
		openingPrompt = "EVENER-E2E-PUSHED-STOP-OPENING"
		queuedText    = "EVENER-E2E-PUSHED-STOP-QUEUED"
	)

	ref := startLiveThread(ctx, t, client, stack, openingPrompt)

	// thread/read is what puts this client on the relay, so every frame below
	// is one a browser holding this session open would have applied.
	if _, err := clientRequest[appwire.ThreadReadResponse](ctx, client, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: ref}); err != nil {
		t.Fatalf("thread/read to join the relay: %v", err)
	}

	// Collect status frames for the whole run, in the order a subscriber
	// applies them.
	type statusFrame struct {
		status string
		caps   *appwire.ThreadCapabilities
	}
	frames := make(chan statusFrame, 4096)
	collectCtx, stopCollecting := context.WithCancel(ctx)
	collecting := make(chan struct{})
	go func() {
		defer close(collecting)
		for {
			select {
			case <-collectCtx.Done():
				return
			case notification := <-client.Notifications():
				if notification.Method != appwire.NotifyThreadStatusChanged {
					continue
				}
				var params appwire.ThreadStatusChangedParams
				if err := json.Unmarshal(notification.Params, &params); err != nil {
					continue
				}
				select {
				case frames <- statusFrame{status: params.Status.Type, caps: params.Capabilities}:
				default:
				}
			}
		}
	}()

	round1, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the first model request: %v", err)
	}
	firstTurn := awaitActiveTurn(ctx, t, client, ref, "")

	// Queue a message while the session is working, exactly as the composer's
	// Send does mid-turn. The drain loop runs it as a second turn the moment
	// turn 1 ends -- the window this test is about.
	if _, err := clientRequest[appwire.TurnQueueResponse](ctx, client, appwire.MethodTurnQueue, appwire.TurnQueueParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: queuedText}},
	}); err != nil {
		t.Fatalf("turn/queue: %v", err)
	}
	awaitThread(ctx, t, client, ref, "queue depth 1", func(thread appwire.Thread) bool {
		return thread.Evener.Queue.Depth == 1
	})

	round1.RespondToolCall("communicate", communicateArgs("first turn done"))

	round2, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the queued message's turn: %v", err)
	}
	if !round2.Contains(queuedText) {
		t.Fatalf("the queued message never reached the model; messages:\n%s", strings.Join(round2.Texts(), "\n"))
	}
	secondTurn := awaitActiveTurn(ctx, t, client, ref, firstTurn)
	round2.RespondToolCall("communicate", communicateArgs("queued turn done"))
	// Settled means "no longer working". A turn that ends by asking the user
	// something settles into awaiting rather than idle, and either one closes
	// the window this test collects over.
	awaitThread(ctx, t, client, ref, "the drain to settle", func(thread appwire.Thread) bool {
		return thread.Status.Type != string(appwire.ThreadStatusActive)
	})

	stopCollecting()
	<-collecting
	close(frames)

	var activeFrames, stopless int
	for frame := range frames {
		if frame.status != string(appwire.ThreadStatusActive) {
			continue
		}
		if frame.caps == nil {
			// Absent means "no update", so the client keeps a set that was
			// correct for some earlier status. Not this defect.
			continue
		}
		activeFrames++
		t.Logf("pushed status=active with send=%v steer=%v interrupt=%v",
			frame.caps.Send, frame.caps.Steer, frame.caps.Interrupt)
		if !frame.caps.Interrupt {
			stopless++
		}
	}
	if activeFrames == 0 {
		t.Fatalf("no thread/status/changed frame carrying an active status and a capability set was pushed across turns %s and %s; this test measured nothing", firstTurn, secondTurn)
	}
	if stopless > 0 {
		t.Fatalf("%d of %d pushed active-status frames carried interrupt=false: a subscriber applying one draws a busy composer with no Stop, and keeps it until the turn ends", stopless, activeFrames)
	}
}

// TestE2E_ControlInvariantDuringPreTurnWorkAtATurnBoundary is the same defect
// in the window it was first found in, plus the sampling that shows what a
// client can observe across a boundary between two turns of one drain.
//
// The invariant is the one the composer gates on (submitRouting.ts's
// isTurnActive: statusType === "active"), plus the id the wire publishes
// beside it: whenever the wire says a turn is running it must publish an id
// for the transcript row, and a Stop pressed while it says so must land. Stop carries no turn id any more -- control mutations are
// session-scoped since appwire v3 -- so "the published id is one the
// preconditions accept" is no longer the question. "Is Stop accepted at all"
// is.
//
// The boundary window is real and this test enters it deliberately:
// completeClientMutationTurnWithState clears the durable turn name when turn 1
// ends, popQueueHead claims turn 2's, and the wire learns nothing until turn
// 2's EventUserInput reaches the projector -- so throughout, thread/read
// answers status=active with TURN 1's id. Queue depth is the discriminator that
// makes "stale" measurable rather than indistinguishable from "turn 1 is still
// running": it comes from the session's live durable snapshot, while the turn
// id comes from the projector, so active + turn 1's id + depth 0 can only mean
// turn 2 has been claimed and not yet announced.
func TestE2E_ControlInvariantDuringPreTurnWorkAtATurnBoundary(t *testing.T) {
	stack, provider := startE2EHubStack(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client := stack.dialRPC(ctx, t)

	const (
		openingPrompt = "EVENER-E2E-BOUNDARY-OPENING"
		queuedText    = "EVENER-E2E-BOUNDARY-QUEUED"
	)
	pluginDir := parkInPreTurnWork(t, queuedText)

	started, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness: "evener",
		CWD:     stack.workDir,
		Input:   []appwire.InputItem{{Type: "text", Text: openingPrompt}},
		Model:   stack.model,
		LaunchOverrides: &appwire.LaunchConfigLayer{
			Sandbox:    "off",
			PluginDirs: []string{pluginDir},
		},
	})
	if err != nil {
		t.Fatalf("thread/start: %v", err)
	}
	ref := started.Thread.Evener.Ref
	t.Cleanup(func() {
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelShutdown()
		if _, err := clientRequest[appwire.EmptyResponse](shutdownCtx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
			t.Errorf("thread/shutdown left the daemon running: %v", err)
		}
	})

	round1, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the first model request: %v", err)
	}
	firstTurn := awaitActiveTurn(ctx, t, client, ref, "")

	// Queue the parking command so the drain loop runs a SECOND turn straight
	// after the first ends, and holds itself in that turn's pre-turn work.
	// Without a queued message the session simply settles idle.
	if _, err := clientRequest[appwire.TurnQueueResponse](ctx, client, appwire.MethodTurnQueue, appwire.TurnQueueParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: "/park"}},
	}); err != nil {
		t.Fatalf("turn/queue: %v", err)
	}
	awaitThread(ctx, t, client, ref, "queue depth 1", func(thread appwire.Thread) bool {
		return thread.Evener.Queue.Depth == 1
	})
	samplerClient := stack.dialRPC(ctx, t)

	// Sample thread/read continuously from before the boundary until after turn
	// 2 has announced itself, so the window is inside the sample stream rather
	// than either side of it. The sampler has its own websocket because canceling
	// a coder/websocket write closes its connection; stopping this cancellable
	// work must not close the control client's connection before Stop below.
	type sample struct {
		status    string
		turnID    string
		depth     int
		send      bool
		steer     bool
		interrupt bool
	}
	samples := make(chan sample, 8192)
	// Counted by the sampler itself, so the test can wait for the SAMPLER to
	// have measured the window rather than assume it did. The wait loop below
	// breaks the instant it observes the boundary, and the sampler is a separate
	// goroutine: stopping it right there left the whole measurement resting on
	// one lucky poll.
	var sampledInWindow atomic.Int64
	sampleCtx, stopSampling := context.WithCancel(ctx)
	sampling := make(chan struct{})
	go func() {
		defer close(sampling)
		for sampleCtx.Err() == nil {
			read, err := clientRequest[appwire.ThreadReadResponse](sampleCtx, samplerClient, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: ref})
			if err != nil {
				// Back off: a dead daemon would otherwise spin a core here for
				// as long as the test's deadline allows.
				time.Sleep(5 * time.Millisecond)
				continue
			}
			inBoundary := read.Thread.Status.Type == string(appwire.ThreadStatusActive) &&
				read.Thread.Evener.ActiveTurnID == firstTurn &&
				read.Thread.Evener.Queue.Depth == 0
			select {
			case samples <- sample{
				status:    read.Thread.Status.Type,
				turnID:    read.Thread.Evener.ActiveTurnID,
				depth:     read.Thread.Evener.Queue.Depth,
				send:      read.Thread.Evener.Capabilities.Send,
				steer:     read.Thread.Evener.Capabilities.Steer,
				interrupt: read.Thread.Evener.Capabilities.Interrupt,
			}:
				if inBoundary {
					sampledInWindow.Add(1)
				}
			default:
			}
		}
	}()

	// End turn 1. The drain loop then completes its mutation, pops the queued
	// message and parks in turn 2's pre-turn work -- the boundary.
	round1.RespondToolCall("communicate", communicateArgs("first turn done"))

	// Wait for the window itself, not for a clock. Turn 2 has been claimed
	// (depth 0) and has not been announced (the id is still turn 1's).
	inWindow := appwire.Thread{}
	windowDeadline := time.Now().Add(30 * time.Second)
	for {
		if time.Now().After(windowDeadline) {
			t.Fatalf("the boundary never opened: thread/read never reported status=active with turn %s and an emptied queue, so nothing below measures the window it names", firstTurn)
		}
		read, err := clientRequest[appwire.ThreadReadResponse](ctx, client, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: ref})
		if err != nil {
			time.Sleep(5 * time.Millisecond)
			continue
		}
		if read.Thread.Status.Type == string(appwire.ThreadStatusActive) && read.Thread.Evener.ActiveTurnID == "" {
			t.Fatalf("the wire published status=active with no turn id at the boundary (queueDepth=%d): the composer hides Stop and Steer for a session that is working", read.Thread.Evener.Queue.Depth)
		}
		if read.Thread.Status.Type == string(appwire.ThreadStatusActive) &&
			read.Thread.Evener.ActiveTurnID == firstTurn &&
			read.Thread.Evener.Queue.Depth == 0 {
			inWindow = read.Thread
			break
		}
		if read.Thread.Evener.ActiveTurnID != "" && read.Thread.Evener.ActiveTurnID != firstTurn {
			t.Fatalf("turn 2 announced itself (%s) before the window was sampled; the parking command did not hold the boundary open", read.Thread.Evener.ActiveTurnID)
		}
	}
	windowSeenAt := time.Now()
	t.Logf("inside the boundary the wire published status=%s activeTurnId=%s queueDepth=%d (turn 1 was %s)",
		inWindow.Status.Type, inWindow.Evener.ActiveTurnID, inWindow.Evener.Queue.Depth, firstTurn)

	// Let the sampler measure the window it is here to measure. The park holds
	// the boundary open for preTurnParkSeconds, so waiting for a batch of
	// in-window samples costs a fraction of that and replaces a lucky single
	// poll with a real sample set.
	const wantInWindowSamples = 20
	batchDeadline := time.Now().Add(time.Duration(preTurnParkSeconds) * time.Second / 2)
	for sampledInWindow.Load() < wantInWindowSamples && time.Now().Before(batchDeadline) {
		time.Sleep(5 * time.Millisecond)
	}

	// Sampling closes here, before the Stop below, so every sample counted is
	// one taken while the session was working across the boundary. Leaving the
	// sampler running through a Stop would fold the settled session that
	// follows it into the same counts and make notActive fire on the test's own
	// cancellation.
	stopSampling()
	<-sampling
	close(samples)

	var activeWithNoID, staleAcrossTheBoundary, notActive, total int
	seen := map[string]int{}
	for s := range samples {
		total++
		seen[fmt.Sprintf("%s/%s/depth=%d send=%v steer=%v interrupt=%v", s.status, s.turnID, s.depth, s.send, s.steer, s.interrupt)]++
		if s.status != string(appwire.ThreadStatusActive) {
			notActive++
			continue
		}
		if s.turnID == "" {
			activeWithNoID++
		}
		// Turn 1's id with an emptied queue: turn 2 is claimed and unannounced.
		// Turn 1's id with depth 1 is just turn 1 running, and is not stale.
		if s.turnID == firstTurn && s.depth == 0 {
			staleAcrossTheBoundary++
		}
	}
	for k, n := range seen {
		t.Logf("observed %5d x %s", n, k)
	}
	// These counts are polling throughput, not a property of the system: they
	// move with machine load from run to run. Only their being zero or non-zero
	// is a result, which is what the assertions below use.
	t.Logf("samples=%d activeWithNoID=%d staleAcrossTheBoundary=%d notActive=%d (turn 1 %s)",
		total, activeWithNoID, staleAcrossTheBoundary, notActive, firstTurn)

	if total == 0 {
		t.Fatal("no samples taken; the test proves nothing")
	}
	if activeWithNoID > 0 {
		t.Fatalf("the wire published status=active with no turn id in %d of %d samples: the composer hides Stop and Steer for a session that is working", activeWithNoID, total)
	}
	if notActive > 0 {
		t.Fatalf("the wire dropped out of status=active in %d of %d samples across a boundary the session never left: the composer swaps Stop for Send mid-work", notActive, total)
	}
	// The counter the old version of this test computed and only logged. It has
	// to be non-zero or nothing above measured the window -- the earlier harness
	// took its samples across this boundary and every one of them landed before
	// it.
	if staleAcrossTheBoundary == 0 {
		t.Fatalf("no sample fell inside the boundary (active + turn %s + an emptied queue) in %d samples; this test sampled either side of the window it names", firstTurn, total)
	}

	// Now the Stop, in the window the samples above prove was open: the wire
	// says active, which is the whole of isTurnActive, so the composer is
	// showing the button. The request is session-scoped -- it
	// names no turn, because appwire v3 removed expectedTurnId from every
	// control mutation -- so the only thing that can refuse it is the daemon's
	// own "is this session quiesced" precondition, and turn 2 being claimed is
	// what makes that answer no (kata vewa).
	receipt, interruptErr := clientRequest[appwire.TurnInterruptResponse](ctx, client, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
	})
	requireStopLandsDuringPreTurnWork(ctx, t, provider, receipt, interruptErr, "at the turn boundary")
	t.Logf("a Stop pressed %s after the window opened, while the wire showed status=%s activeTurnId=%s, was applied",
		time.Since(windowSeenAt), inWindow.Status.Type, inWindow.Evener.ActiveTurnID)

	// MEASURED, CLOSED, and now the ruling (kata wms7). Both restart rails end
	// at popQueueHead, and it refuses while a Stop holds the queue:
	//
	//   1. The DRAIN LOOP: a turn ended by a Stop leaves the queue head alone --
	//      91810a3be for a turn already producing, the claimed-and-unrun
	//      completion's fence report for one still in pre-turn work.
	//   2. The WAKE: ProcessPendingUserInput claims through popQueueHead, which
	//      refuses while QueueHeld is set.
	//
	// So nothing reaches the model, the message stays on the queue -- visible in
	// the queue strip, waiting for the user -- and the session settles idle.
	//
	// Probed over the whole remaining park plus margin, because the delivery
	// this replaces re-ran the parked command in full -- a shorter probe would
	// pass while it was still in flight.
	probe, cancelProbe := context.WithTimeout(ctx, time.Duration(preTurnParkSeconds+2)*time.Second)
	defer cancelProbe()
	if call, err := provider.Next(probe.Done()); err == nil {
		carries := call.Contains(queuedText)
		call.RespondText("this turn should never have run")
		t.Fatalf("a model round followed the Stop (carries the queued text: %v): a restart rail is still open", carries)
	}
	awaitThread(ctx, t, client, ref, "the stopped session to settle with its message parked", func(thread appwire.Thread) bool {
		return thread.Status.Type != string(appwire.ThreadStatusActive) && thread.Evener.Queue.Depth == 1
	})
	t.Logf("the Stop cancelled its turn and parked the queued message (wms7)")
}

// TestE2E_TurnControlReachesTheSession drives the three mid-turn controls the
// web composer exposes — Steer, Send (which routes to turn/queue while a turn
// is running), and Stop — over the hub's AppWire socket against a real
// evener-hub process and the real evener daemon it spawns, and asserts each one
// reaches the session rather than merely returning an applied receipt.
//
// "Reaches the session" is asserted at the model boundary, which is the only
// place that cannot lie: a steer must appear in the NEXT model request the
// session makes, a queued message must open a turn of its own once the
// active turn finishes, and a stop must end the in-flight turn. A receipt
// says the hub accepted the mutation; only the next request proves the
// running loop consumed it.
//
// The provider is fakellm, so the turn stays in flight for exactly as long as
// the test declines to answer the model call — no pacing prompt, no sleeps,
// no credential, no network (AGENTS.md: evener plumbing gets a scripted
// provider; only model behaviour stays live).
func TestE2E_TurnControlReachesTheSession(t *testing.T) {
	stack, provider := startE2EHubStack(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client := stack.dialRPC(ctx, t)

	const (
		openingPrompt = "EVENER-E2E-OPENING-PROMPT"
		steerText     = "EVENER-E2E-STEER-TEXT"
		queuedText    = "EVENER-E2E-QUEUED-TEXT"
	)

	// The daemon is a grandchild process that deliberately outlives the hub,
	// so killing the hub alone leaks it. Shut the thread down first —
	// t.Cleanup is LIFO, so this runs before startHubStack's hub kill.
	ref := startLiveThread(ctx, t, client, stack, openingPrompt)

	// Round 1: held open, so the turn is genuinely in flight while the three
	// controls fire. This is the state the composer calls "busy".
	round1, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the session's first model request: %v", err)
	}
	if !round1.Contains(openingPrompt) {
		t.Fatalf("first model request does not carry the opening prompt; messages:\n%s",
			strings.Join(round1.Texts(), "\n"))
	}

	firstTurn := awaitActiveTurn(ctx, t, client, ref, "")
	t.Logf("turn in flight: %s", firstTurn)

	// --- Steer ------------------------------------------------------------
	steerReceipt, err := clientRequest[appwire.TurnSteerResponse](ctx, client, appwire.MethodTurnSteer, appwire.TurnSteerParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: steerText}},
	})
	if err != nil {
		t.Fatalf("turn/steer against the in-flight turn: %v", err)
	}
	if steerReceipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("turn/steer disposition = %q, want %q", steerReceipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}

	// --- Send, which routes to turn/queue while a turn is running ---------
	queueReceipt, err := clientRequest[appwire.TurnQueueResponse](ctx, client, appwire.MethodTurnQueue, appwire.TurnQueueParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: queuedText}},
	})
	if err != nil {
		t.Fatalf("turn/queue against the in-flight turn: %v", err)
	}
	if queueReceipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("turn/queue disposition = %q, want %q", queueReceipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}
	awaitThread(ctx, t, client, ref, "queue depth 1", func(thread appwire.Thread) bool {
		return thread.Evener.Queue.Depth == 1
	})

	// Let the round finish with a tool call: steering is injected between the
	// tool round and the next model call (agent/session_tool_round.go), so
	// round 2 is where a steer that reached the session becomes visible.
	round1.RespondToolCall("read_file", map[string]any{"file_path": stack.readableFile})

	round2, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the model request after the tool round: %v", err)
	}
	if !round2.Contains(steerText) {
		t.Fatalf("the steer never reached the running loop: the model request after the tool round does not carry %q; messages:\n%s",
			steerText, strings.Join(round2.Texts(), "\n"))
	}

	// End the first turn. A evener turn ends on communicate(end_turn=true), not
	// on bare assistant text — bare text earns a repair round instead.
	round2.RespondToolCall("communicate", communicateArgs("first turn done"))

	round3, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the queued message's own turn: %v", err)
	}
	if !round3.Contains(queuedText) {
		t.Fatalf("the queued message never reached the session: no turn carried %q; messages:\n%s",
			queuedText, strings.Join(round3.Texts(), "\n"))
	}

	// --- Stop -------------------------------------------------------------
	secondTurn := awaitActiveTurn(ctx, t, client, ref, firstTurn)
	interruptReceipt, err := clientRequest[appwire.TurnInterruptResponse](ctx, client, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
	})
	if err != nil {
		t.Fatalf("turn/interrupt against the in-flight turn: %v", err)
	}
	if interruptReceipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("turn/interrupt disposition = %q, want %q", interruptReceipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}
	awaitThread(ctx, t, client, ref, "the interrupted turn to stop", func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID != secondTurn
	})
}

// TestE2E_TurnControlReachesAnAgentStartedTurn is the regression its sibling
// above could not see: a turn the agent starts for itself. A goal
// continuation is the cheapest one to provoke, and it took the same path as
// every job, watch and delegate-attention wake — the daemon published a
// projector-minted turn_<n> while its mutation preconditions still held a
// turn_m<n>, so steer and stop came back Conflict("turn is not active") and
// the composer showed nothing at all.
func TestE2E_TurnControlReachesAnAgentStartedTurn(t *testing.T) {
	stack, provider := startE2EHubStack(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client := stack.dialRPC(ctx, t)

	const (
		openingPrompt = "EVENER-E2E-GOAL-OPENING"
		steerText     = "EVENER-E2E-GOAL-STEER"
	)

	ref := startLiveThread(ctx, t, client, stack, openingPrompt)

	// Settle the opening turn, so what starts the next one is the goal's own
	// idle kick and not a client mutation.
	opening, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the opening model request: %v", err)
	}
	firstTurn := awaitActiveTurn(ctx, t, client, ref, "")
	opening.RespondToolCall("communicate", communicateArgs("opening turn done"))
	awaitThread(ctx, t, client, ref, "the opening turn to finish", func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID == ""
	})

	if _, err := clientRequest[appwire.GoalSetResponse](ctx, client, appwire.MethodGoalSet, appwire.GoalSetParams{
		Ref:       ref,
		Objective: "count to ten, one number per message",
	}); err != nil {
		t.Fatalf("goal/set: %v", err)
	}

	goalRound, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the goal continuation's model request: %v", err)
	}
	goalTurn := awaitActiveTurn(ctx, t, client, ref, firstTurn)
	t.Logf("goal continuation turn in flight: %s", goalTurn)

	steerReceipt, err := clientRequest[appwire.TurnSteerResponse](ctx, client, appwire.MethodTurnSteer, appwire.TurnSteerParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: steerText}},
	})
	if err != nil {
		t.Fatalf("turn/steer against goal continuation turn %q: %v", goalTurn, err)
	}
	if steerReceipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("turn/steer disposition = %q, want %q", steerReceipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}

	goalRound.RespondToolCall("read_file", map[string]any{"file_path": stack.readableFile})
	afterSteer, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the model request after the tool round: %v", err)
	}
	if !afterSteer.Contains(steerText) {
		t.Fatalf("the steer never reached the goal continuation's loop; messages:\n%s",
			strings.Join(afterSteer.Texts(), "\n"))
	}

	interruptReceipt, err := clientRequest[appwire.TurnInterruptResponse](ctx, client, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
	})
	if err != nil {
		t.Fatalf("turn/interrupt against goal continuation turn %q: %v", goalTurn, err)
	}
	if interruptReceipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("turn/interrupt disposition = %q, want %q", interruptReceipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}
	awaitThread(ctx, t, client, ref, "the interrupted goal turn to stop", func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID != goalTurn
	})
}

// TestE2E_TurnControlReachesANotificationTurn is the regression for a turn the
// agent starts for itself with no input of its own: a job the model launched in
// the background finishes while the session is idle, and the completion
// notification wakes it.
//
// The job blocks on a file this test creates only after the session has gone
// idle. Without that barrier a short job finishes inside the same
// ProcessInputKind and the drain loop takes the wake as an interleave, so the
// test would silently exercise a different path than the one it names.
//
// It waits for a turn_m<n> rather than any active id: the daemon publishes a
// projector-minted turn_<n> from the moment of the wake until the turn's own
// boundary lands (kata c2ty keeps that window open deliberately), and steering
// against that id is the bug, not the test.
func TestE2E_TurnControlReachesANotificationTurn(t *testing.T) {
	stack, provider := startE2EHubStack(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client := stack.dialRPC(ctx, t)

	const steerText = "EVENER-E2E-NOTIFICATION-STEER"
	// A bare name, not a path: the shell tool runs in the session's working
	// directory, so nothing is interpolated into the command and a temp dir
	// with a space in it cannot break the wait loop — which would exit
	// immediately and silently test the interleave path instead.
	const releaseName = "release-the-job"
	releasePath := filepath.Join(stack.workDir, releaseName)

	ref := startLiveThread(ctx, t, client, stack, "EVENER-E2E-NOTIFICATION-OPENING")

	// Round 1: launch a background job that waits on a file that does not exist
	// yet. Round 2: end the turn, so the session is idle when the job finishes.
	round1, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the opening model request: %v", err)
	}
	firstTurn := awaitActiveTurn(ctx, t, client, ref, "")
	round1.RespondToolCall("shell", map[string]any{
		"command": "while [ ! -f " + releaseName + " ]; do sleep 0.2; done",
		"mode":    "background",
	})
	round2, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the round after the background job launched: %v", err)
	}
	round2.RespondToolCall("communicate", communicateArgs("job launched"))

	awaitThread(ctx, t, client, ref, "the opening turn to finish", func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID == ""
	})

	// Idle. Releasing the job now makes its completion an idle wake.
	if err := os.WriteFile(releasePath, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release the background job: %v", err)
	}

	notificationRound, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the notification turn's model request: %v", err)
	}
	var notificationTurn string
	awaitThread(ctx, t, client, ref, "the notification turn to be named", func(thread appwire.Thread) bool {
		id := thread.Evener.ActiveTurnID
		if id == "" || id == firstTurn || !strings.HasPrefix(id, "turn_m") {
			return false
		}
		notificationTurn = id
		return true
	})
	t.Logf("notification turn in flight: %s", notificationTurn)

	steerReceipt, err := clientRequest[appwire.TurnSteerResponse](ctx, client, appwire.MethodTurnSteer, appwire.TurnSteerParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: steerText}},
	})
	if err != nil {
		t.Fatalf("turn/steer against notification turn %q: %v", notificationTurn, err)
	}
	if steerReceipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("turn/steer disposition = %q, want %q", steerReceipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}

	notificationRound.RespondToolCall("read_file", map[string]any{"file_path": stack.readableFile})
	afterSteer, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the model request after the tool round: %v", err)
	}
	if !afterSteer.Contains(steerText) {
		t.Fatalf("the steer never reached the notification turn's loop; messages:\n%s",
			strings.Join(afterSteer.Texts(), "\n"))
	}

	interruptReceipt, err := clientRequest[appwire.TurnInterruptResponse](ctx, client, appwire.MethodTurnInterrupt, appwire.TurnInterruptParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
	})
	if err != nil {
		t.Fatalf("turn/interrupt against notification turn %q: %v", notificationTurn, err)
	}
	if interruptReceipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("turn/interrupt disposition = %q, want %q", interruptReceipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}
	awaitThread(ctx, t, client, ref, "the interrupted notification turn to stop", func(thread appwire.Thread) bool {
		return thread.Evener.ActiveTurnID != notificationTurn
	})
}

// awaitActiveTurn waits for the thread to report an active turn whose id is
// not `excluding`, and returns it. The status flip and the turn/started
// notification that populates activeTurnId land separately; the composer's
// isTurnActive reads the status alone, and this helper waits for the id
// because the id is what it returns.
func awaitActiveTurn(ctx context.Context, t *testing.T, client *appwire.Client, ref, excluding string) string {
	t.Helper()
	var turnID string
	awaitThread(ctx, t, client, ref, "an active turn id", func(thread appwire.Thread) bool {
		if thread.Status.Type != "active" {
			return false
		}
		if thread.Evener.ActiveTurnID == "" || thread.Evener.ActiveTurnID == excluding {
			return false
		}
		turnID = thread.Evener.ActiveTurnID
		return true
	})
	return turnID
}

func awaitThread(ctx context.Context, t *testing.T, client *appwire.Client, ref, what string, ok func(appwire.Thread) bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last appwire.Thread
	for time.Now().Before(deadline) {
		read, err := clientRequest[appwire.ThreadReadResponse](ctx, client, appwire.MethodThreadRead, appwire.ThreadReadParams{Ref: ref})
		if err == nil {
			last = read.Thread
			if ok(last) {
				return
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("waiting for %s: %v", what, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
	t.Fatalf("timed out waiting for %s; last thread status=%q activeTurnId=%q queueDepth=%d",
		what, last.Status.Type, last.Evener.ActiveTurnID, last.Evener.Queue.Depth)
}

// communicateArgs is a schema-valid communicate(end_turn=true) call: evener's
// tool schema requires the full output envelope, and a call missing it is
// rejected and answered with a repair round instead of ending the turn.
func communicateArgs(message string) map[string]any {
	return map[string]any{
		"content": message,
		"next":    "send_and_end_turn",
		"output": map[string]any{
			"message":   "",
			"data":      map[string]any{},
			"artifacts": []any{},
		},
	}
}

func clientRequest[T any](ctx context.Context, client *appwire.Client, method string, params any) (T, error) {
	var out T
	err := client.Request(ctx, method, params, &out)
	return out, err
}

func newMutationID(t *testing.T) string {
	t.Helper()
	id, err := identifier.NewClientMutationID()
	if err != nil {
		t.Fatalf("new client mutation id: %v", err)
	}
	return id
}

// hubStack is a running evener-hub process on an isolated HOME, pointed at a
// fake provider, plus the workspace sessions are spawned into.
type hubStack struct {
	addr         string
	token        string
	workDir      string
	readableFile string
	model        string
	// home and binDir let a test start a daemon of its OWN alongside the hub,
	// on the same isolated HOME, so the hub discovers it through the
	// rendezvous directory rather than having spawned it.
	home   string
	binDir string
	// pid is the hub process's PID, for tests that need to prove the process
	// survived some operation (e.g. a self-update exec) rather than being
	// restarted under a new PID.
	pid int
}

func (s hubStack) dialRPC(ctx context.Context, t *testing.T) *appwire.Client {
	t.Helper()
	header := http.Header{}
	header.Set("Authorization", "Bearer "+s.token)
	transport, err := appwire.DialWebSocketWithHeaders(ctx, "ws://"+s.addr+"/rpc", nil, header)
	if err != nil {
		t.Fatalf("dial hub rpc: %v", err)
	}
	client := appwire.NewClient(withoutClientKeepalive{transport})
	// Registered before any thread exists, so the LIFO cleanup order leaves
	// the socket open for the thread/shutdown the test registers later.
	t.Cleanup(func() {
		_ = client.Close()
	})
	// The read loop's context must outlive the test body's bounded ctx, or
	// cancelling that ctx closes the socket before the cleanup can shut the
	// thread down. Close is what ends the loop here.
	client.Start(context.Background())
	if _, err := client.Initialize(ctx, appwire.InitializeParams{
		ClientInfo: appwire.ClientInfo{Name: "evener-e2e-turn-control", Version: "test"},
	}); err != nil {
		t.Fatalf("appwire initialize: %v", err)
	}
	return client
}

// withoutClientKeepalive hides an AppWire transport's Ping capability from
// appwire.NewClient, so the client runs no keepalive goroutine.
//
// The production client keepalive exists to bound a silently dropped peer, but
// it is also wall-clock scheduling: it closes the socket when a pong does not
// arrive within 10s of a 15s ping. A hub process starved for ~25s under
// concurrent full-gate load therefore tears the socket down while it is still
// alive, and every later request fails with "use of closed network connection"
// (issue #154). These e2e clients bound every request with a context, so they
// do not need a second wall-clock detector to fail a hung hub; leaving it on
// makes unrelated assertions fail on host load instead of on the behavior they
// name. The keepalive itself stays covered by the appwire unit tests. This is
// the opt-out internal/sshconn's lossWatchingTransport already takes, where
// SSH's own ServerAlive keeps the link honest.
type withoutClientKeepalive struct {
	appwire.Transport
}

// pingingTransport is an appwire.Transport that also advertises Pinger, the
// capability a WebSocket transport carries.
type pingingTransport struct{ appwire.Transport }

func (pingingTransport) Ping(context.Context) error { return nil }

// TestHubStackControlClientSkipsTheClientKeepalive pins that the e2e control
// transport does not advertise Ping, the capability appwire.Client keys its
// keepalive on (appwire/client.go's startWithKeepalive). See
// withoutClientKeepalive for why the harness opts out.
func TestHubStackControlClientSkipsTheClientKeepalive(t *testing.T) {
	if _, ok := any(pingingTransport{}).(appwire.Pinger); !ok {
		t.Fatal("the test transport does not implement appwire.Pinger, so the wrapper assertion would be vacuous")
	}
	if _, ok := any(withoutClientKeepalive{pingingTransport{}}).(appwire.Pinger); ok {
		t.Fatal("the e2e control transport advertises Ping, so appwire.NewClient runs the keepalive")
	}
}

// liveStackBinaries builds evener once per test binary and hands every stack
// the same directory. The `go build` is a heavy compile running
// inside an already-parallel `go test ./...`; doing it per test spiked the
// load enough to starve an unrelated package's FIFO handshake into its
// 10-minute package timeout. The binaries are read-only to their users, so
// sharing them is safe, and the directory outlives every test in the run.
var liveStackBuild struct {
	once sync.Once
	dir  string
	err  error
}

// repoRootForTestMain is the repo root from this package's working directory,
// which `go test` sets to cmd/evener-hub. It returns "" unless the result
// really is the checkout: filepath.Abs succeeds from any readable directory, so
// a helper launched from a temp workspace would otherwise "resolve" a root and
// build from it.
func repoRootForTestMain() string {
	root, err := filepath.Abs("../..")
	if err != nil {
		// The only caller is TestMain, which reports the error itself; an
		// unreadable working directory would fail far earlier than this.
		return ""
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		return ""
	}
	if _, err := os.Stat(filepath.Join(root, "cmd", "evener")); err != nil {
		return ""
	}
	return root
}

// warmLiveStackBinaries does the build liveStackBinaries would do lazily, so it
// lands before any test's clock starts. Called from TestMain.
//
// A process with no resolvable repo root warms nothing and reports no error:
// that is a helper running from somewhere other than the checkout (the browser
// guard launches one through the shell from a session workspace), and it starts
// no live stack. Failing there killed a helper that only needed to write bytes.
func warmLiveStackBinaries(repoRoot string) error {
	if repoRoot == "" {
		return nil
	}
	liveStackBinariesBuild(repoRoot)
	return liveStackBuild.err
}

func liveStackBinaries(t *testing.T, repoRoot string) string {
	t.Helper()
	liveStackBinariesBuild(repoRoot)
	if liveStackBuild.err != nil {
		t.Fatalf("build live-stack binaries: %v", liveStackBuild.err)
	}
	return liveStackBuild.dir
}

// liveStackBinariesBuild is the once-guarded build both entry points use. A
// shard runner that builds the binaries for the whole run exports them through
// liveStackBinEnv; this process then uses that directory instead of compiling
// a second copy.
func liveStackBinariesBuild(repoRoot string) {
	liveStackBuild.once.Do(func() {
		if dir := os.Getenv(liveStackBinEnv); dir != "" {
			if _, err := os.Stat(filepath.Join(dir, shardrun.PrebuiltBinName)); err != nil {
				liveStackBuild.err = fmt.Errorf("%s names %q: %w", liveStackBinEnv, dir, err)
				return
			}
			liveStackBuild.dir = dir
			return
		}
		// Under TestMain's root, so its Discard is the only cleanup path.
		dir := filepath.Join(testEnv.Root, "live-stack-bin")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			liveStackBuild.err = err
			return
		}
		liveStackBuild.dir = dir
		build := exec.Command("go", "build", "-o", filepath.Join(dir, shardrun.PrebuiltBinName), shardrun.PrebuiltBinTarget)
		build.Dir = repoRoot
		if out, buildErr := build.CombinedOutput(); buildErr != nil {
			liveStackBuild.err = fmt.Errorf("build %s: %w\n%s", shardrun.PrebuiltBinTarget, buildErr, out)
		}
	})
}

func startHubStack(t *testing.T, provider *fakellm.Server) hubStack {
	t.Helper()
	return startHubStackOnProvider(t, fmt.Sprintf(`
default = "fake"

[providers.fake]
base     = "openai-compatible"
base_url = %q
api_key  = "fakellm-not-a-secret"
`, provider.BaseURL()), "fake/"+fakellm.ModelID)
}

// newFakeLLMProvider starts a fake LLM provider server closed at test end.
func newFakeLLMProvider(t *testing.T) *fakellm.Server {
	t.Helper()
	provider, err := fakellm.New()
	if err != nil {
		t.Fatalf("start fake provider: %v", err)
	}
	t.Cleanup(provider.Close)
	return provider
}

// startE2EHubStack runs the standard live-stack e2e prologue: the loopback and
// process-inspection prerequisites, the -short skip, a fake LLM provider
// closed at test end, and the hub stack over that provider. Tests that need a
// differently-configured stack or provider build the preamble inline.
func startE2EHubStack(t *testing.T) (hubStack, *fakellm.Server) {
	t.Helper()
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs a hub + daemon")
	}
	provider := newFakeLLMProvider(t)
	return startHubStack(t, provider), provider
}

// outsideProxy stands where a hub's requests leave this machine: it refuses
// them and records the hosts they asked for. Loopback requests never go through
// a proxy, so what a stack test runs itself is unaffected.
type outsideProxy struct {
	server *httptest.Server
	mu     sync.Mutex
	hosts  []string
}

func startOutsideProxy(t *testing.T) *outsideProxy {
	t.Helper()
	p := &outsideProxy{}
	p.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.hosts = append(p.hosts, r.Host)
		p.mu.Unlock()
		w.WriteHeader(http.StatusForbidden)
	}))
	t.Cleanup(p.server.Close)
	return p
}

// env points a hub, and the daemons that inherit its environment, at the proxy.
func (p *outsideProxy) env() []string {
	return []string{"HTTP_PROXY=" + p.server.URL, "HTTPS_PROXY=" + p.server.URL, "NO_PROXY=127.0.0.1"}
}

func (p *outsideProxy) asked() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.hosts)
}

// startHubStackOnProvider is startHubStack with the provider left to the
// caller, so a live-model test can point the same stack at a real instance
// whose credential comes from the environment.
func startHubStackOnProvider(t *testing.T, providersTOML, model string) hubStack {
	t.Helper()

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("abs repo root: %v", err)
	}

	binDir := liveStackBinaries(t, repoRoot)
	return startHubStackOnProviderWithEvener(t, providersTOML, model, filepath.Join(binDir, "evener"))
}

// startHubStackOnProviderWithEvener is startHubStackOnProvider with the
// evener binary left to the caller, so a test can run the hub from a
// purpose-built binary (e.g. a snapshot-channel build of this branch)
// instead of the repo build liveStackBinaries produces. extraHubArgs are
// appended to the hub command line verbatim, so a test can boot the hub with
// the flags its behavior under test needs (the deploy live check passes
// -build-source / -deploy-binary this way).
func startHubStackOnProviderWithEvener(t *testing.T, providersTOML, model, evenerBin string, extraHubArgs ...string) hubStack {
	t.Helper()
	return startHubStackWithOptions(t, providersTOML, model, evenerBin, hubStackOptions{}, extraHubArgs...)
}

type hubStackOptions struct {
	ChildEnv []string
	// Outside receives the stack's outside requests, for a test that expects
	// some. Without it the stack fails the test that makes one.
	Outside *outsideProxy
}

func startHubStackWithOptions(t *testing.T, providersTOML, model, evenerBin string, opts hubStackOptions, extraHubArgs ...string) hubStack {
	t.Helper()

	home := t.TempDir()
	if opts.ChildEnv != nil {
		for _, entry := range opts.ChildEnv {
			if value, ok := strings.CutPrefix(entry, "HOME="); ok {
				home = value
			}
		}
	}
	binDir := filepath.Dir(evenerBin)

	// XDG_CONFIG_HOME/XDG_STATE_HOME point into the stack's own isolated
	// HOME, the same convention e2e_test.go's hand-started daemon uses, so
	// providers.toml (config root) and auth-token (state root) land where a
	// hub started with only HOME=home would put them.
	configDir := filepath.Join(home, "config")
	stateDir := filepath.Join(home, "state")
	evenerConfigDir := filepath.Join(configDir, "evener")
	if err := os.MkdirAll(evenerConfigDir, 0o700); err != nil {
		t.Fatalf("create hub config root: %v", err)
	}
	if err := os.WriteFile(filepath.Join(evenerConfigDir, "providers.toml"), []byte(providersTOML), 0o600); err != nil {
		t.Fatalf("write providers.toml: %v", err)
	}
	// The plugin auto-upgrade daemon (on by default) refreshes every seeded
	// marketplace on hub start, which is a real `git clone` of external GitHub
	// repos. Tests must not reach the network -- and the clone outlives the
	// SIGKILL in the cleanup below, racing t.TempDir removal. The cleanup's
	// marketplaces-dir check is the guard for this isolation.
	if err := os.WriteFile(filepath.Join(evenerConfigDir, "hub.toml"), []byte("plugin_auto_upgrade = false\n"), 0o600); err != nil {
		t.Fatalf("write hub.toml: %v", err)
	}

	workDir := t.TempDir()
	if opts.ChildEnv != nil {
		workDir = filepath.Join(home, "workspace")
		if err := os.Mkdir(workDir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	readable := filepath.Join(workDir, "NOTES.md")
	if err := os.WriteFile(readable, []byte("notes for the fake tool round\n"), 0o600); err != nil {
		t.Fatalf("write workspace file: %v", err)
	}

	// The hub binds an ephemeral port itself and announces it (see
	// awaitHubListening). Reserving a port here and releasing it for the hub
	// left a window in which another process could take it, and a dial that
	// reached that process passed for the hub being ready.
	hubArgs := []string{"hub", "--addr", "127.0.0.1:0", "--evener", evenerBin}
	hubArgs = append(hubArgs, extraHubArgs...)
	hub := exec.Command(evenerBin, hubArgs...)
	baseEnv := opts.ChildEnv
	if baseEnv == nil {
		baseEnv = os.Environ()
	}
	hub.Env = append(append([]string{}, baseEnv...),
		"HOME="+home,
		"XDG_CONFIG_HOME="+configDir,
		"XDG_STATE_HOME="+stateDir,
		"XDG_CACHE_HOME="+filepath.Join(home, "cache"),
	)
	// A stack test may reach only what it runs itself, unless the run opts in to
	// real services.
	outside := opts.Outside
	if outside == nil && !loopbackguard.OptedIn(os.Environ()) {
		outside = startOutsideProxy(t)
		t.Cleanup(func() {
			if hosts := outside.asked(); len(hosts) > 0 {
				t.Errorf("the hub or a daemon under test asked for outside hosts: %v", hosts)
			}
		})
	}
	if outside != nil {
		hub.Env = append(hub.Env, outside.env()...)
	}
	hubLog, err := os.Create(filepath.Join(home, "hub.log"))
	if err != nil {
		t.Fatalf("create hub log: %v", err)
	}
	hub.Stdout = hubLog
	hub.Stderr = hubLog
	if err := hub.Start(); err != nil {
		t.Fatalf("start hub: %v", err)
	}
	logPath := filepath.Join(home, "hub.log")
	t.Cleanup(func() {
		stopProcessGracefully(hub)
		_ = hubLog.Close()
		// A hub under test must never sync marketplaces: the seeded defaults
		// point at real GitHub repos, so a sync is a network clone of an
		// external repo -- and escalating to SIGKILL orphans an
		// in-flight `git clone` child that then races t.TempDir's RemoveAll
		// ("unlinkat ...: directory not empty"). hub.toml above turns the
		// auto-upgrade daemon off; this names the failure if that isolation
		// ever regresses, instead of leaving a teardown flake to diagnose.
		marketplacesDir := filepath.Join(evenerConfigDir, "plugins", "marketplaces")
		if _, statErr := os.Stat(marketplacesDir); !errors.Is(statErr, os.ErrNotExist) {
			t.Errorf("the hub under test synced marketplaces into %s: e2e hubs must not clone external marketplace repos (network in tests, and the orphaned git child races TempDir cleanup)", marketplacesDir)
		}
		body, readErr := os.ReadFile(logPath)
		if readErr == nil {
			// Daemons are grandchildren the hub deliberately outlives, and
			// thread/shutdown is asynchronous — a daemon parked in a held
			// model round can still be alive here. Reap by the pid the hub
			// announced, so a passing test leaves no stray evener processes.
			reapDaemons(t, string(body))
		}
		if t.Failed() && readErr == nil {
			t.Logf("hub log:\n%s", redactHubStackLog(body))
			logDaemonLogs(t, string(body))
		}
	})

	hubAddr := awaitHubListening(t, logPath)

	token, err := os.ReadFile(filepath.Join(stateDir, "evener", "auth-token"))
	if err != nil {
		t.Fatalf("read hub auth token: %v", err)
	}

	return hubStack{
		addr:         hubAddr,
		token:        strings.TrimSpace(string(token)),
		workDir:      workDir,
		readableFile: readable,
		model:        model,
		home:         home,
		binDir:       binDir,
		pid:          hub.Process.Pid,
	}
}

// daemonPIDPattern matches the hub's own spawn line, e.g.
// "[hub] daemon session=0348... pid=51030 log=...".
var daemonPIDPattern = regexp.MustCompile(`\bdaemon session=\S+ pid=(\d+)\b`)

// daemonLogPathPattern matches the hub's daemon spawn line's log path. A
// failure that stalls inside a daemon leaves its evidence only in that file,
// which the test's temp root removes at cleanup.
var daemonLogPathPattern = regexp.MustCompile(`\bdaemon session=\S+ pid=\d+ log=(\S+)`)

// maxDaemonLogBytes bounds each dumped daemon log. A stalled daemon's log is
// short; a busy one can hold a whole session, and the test log is not the place
// for it.
const maxDaemonLogBytes = 64 << 10

// logDaemonLogs dumps every daemon log the hub announced when the enclosing
// test failed. The hub log names the paths; reading them here races the temp
// root's removal, which is the only other place they exist.
func logDaemonLogs(t *testing.T, hubLog string) {
	t.Helper()
	seen := map[string]bool{}
	for _, match := range daemonLogPathPattern.FindAllStringSubmatch(hubLog, -1) {
		path := match[1]
		if seen[path] {
			continue
		}
		seen[path] = true
		body, err := os.ReadFile(path)
		if err != nil {
			t.Logf("daemon log %s: %v", path, err)
			continue
		}
		if len(body) > maxDaemonLogBytes {
			body = body[len(body)-maxDaemonLogBytes:]
		}
		t.Logf("daemon log %s:\n%s", path, redactHubStackLog(body))
	}
}

func reapDaemons(t *testing.T, hubLog string) {
	t.Helper()
	var procs []*os.Process
	for _, match := range daemonPIDPattern.FindAllStringSubmatch(hubLog, -1) {
		pid, err := strconv.Atoi(match[1])
		if err != nil {
			continue
		}
		proc, err := os.FindProcess(pid)
		if err != nil {
			continue
		}
		_ = proc.Signal(syscall.SIGTERM)
		procs = append(procs, proc)
	}
	// SIGTERM only *asks* each daemon to shut down; the flush-and-close of its
	// session state is asynchronous. Returning before the process exits leaves
	// it writing under state/evener/projects/<project>/sessions while
	// t.TempDir's RemoveAll runs, which is exactly the 'unlinkat ...:
	// directory not empty' teardown race of #249. Join every daemon here:
	// graceful exit first (serve's own shutdown drain budget is 30s), then
	// SIGKILL the laggards. A process that is gone can no longer write, so
	// RemoveAll after this point cannot lose the race.
	for _, proc := range procs {
		if waitForProcessExit(proc, 35*time.Second) {
			continue
		}
		t.Logf("daemon pid %d ignored SIGTERM; escalating to SIGKILL", proc.Pid)
		_ = proc.Signal(syscall.SIGKILL)
		if !waitForProcessExit(proc, 5*time.Second) {
			t.Logf("daemon pid %d still present after SIGKILL; it may be a zombie awaiting init's reap, which holds no writable fds", proc.Pid)
		}
	}
}

// waitForProcessExit polls until proc is gone or the timeout expires.
// os.Process.Wait is unavailable here: daemons are the hub's children, not
// the test binary's, so the test cannot reap them — after the hub's SIGKILL
// they are reparented to init, which reaps. Signal 0 probes existence
// without disturbing the process; a zombie still "exists", which is fine —
// a zombie has already closed its fds and cannot write.
func waitForProcessExit(proc *os.Process, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if err := proc.Signal(syscall.Signal(0)); err != nil {
			return true
		}
		time.Sleep(25 * time.Millisecond)
	}
	return false
}

// hubListeningLine is the hub's startup announcement of the address its
// listener actually bound (main.go prints it after resolving a :0 bind).
var hubListeningLine = regexp.MustCompile(`\[hub\] evener-hub \S+ listening on (\S+) \(run_dir=`)

var hubStackAuthURL = regexp.MustCompile(`/auth/[^\s/?#"']+`)

func redactHubStackLog(body []byte) string {
	return hubStackAuthURL.ReplaceAllString(string(body), "/auth/[REDACTED]")
}

func TestHubStackFailureLogRedactsAuthURLs(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, input, want string
	}{
		{"startup", "Open http://127.0.0.1:1234/auth/fixture-auth-canary\n", "Open http://127.0.0.1:1234/auth/[REDACTED]\n"},
		{"redirect", "https://host/auth/encoded%2Fcanary?next=/thread/root", "https://host/auth/[REDACTED]?next=/thread/root"},
		{"multiple", "http://host/auth/first-canary https://host/auth/second-canary\n", "http://host/auth/[REDACTED] https://host/auth/[REDACTED]\n"},
		{"diagnostics", "[hub] daemon session=fixture pid=1234 log=/tmp/fixture.log\n", "[hub] daemon session=fixture pid=1234 log=/tmp/fixture.log\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := redactHubStackLog([]byte(test.input)); got != test.want {
				t.Errorf("fixture auth URL redaction failed for %s", test.name)
			}
		})
	}
}

// awaitHubListening returns the address the hub under test announces in its
// log. The hub binds before it prints that line, so the address is the hub's
// own listener; a bare TCP dial could not tell it from another process's.
func awaitHubListening(t *testing.T, logPath string) string {
	t.Helper()
	// The announcement is the only completion the hub reports; the deadline is
	// a tripwire for a hub that never gets there.
	deadline := time.Now().Add(30 * time.Second)
	for {
		body, err := os.ReadFile(logPath)
		if err == nil {
			if m := hubListeningLine.FindSubmatch(body); m != nil {
				return string(m[1])
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("hub never announced its listener in %s (read err=%v):\n%s", logPath, err, redactHubStackLog(body))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestE2E_QueuePromptToARetiredSession drives the route the web composer
// chooses for a message sent while it already has a send in flight against a
// finished session: deriveSendQueueAvailability answers queue-mode for a
// terminal status whenever this client has its own send pending
// (appwire-client/typescript/sendQueueAvailability.ts), so the composer emits
// turn/queue.
//
// This asserts what that queued prompt actually does. The hub's turn/queue
// carried no auto-resume while turn/start did, so a queued prompt to an
// exited session used to be refused outright ("thread not found") — the
// session was never resumed for it and the message never ran.
func TestE2E_QueuePromptToARetiredSession(t *testing.T) {
	stack, provider := startE2EHubStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := stack.dialRPC(ctx, t)

	// Hold the background session namer past the opening turn, as a slow
	// provider does on a loaded runner. A user's retire now waits for a namer
	// that is the only work (#3921; the agent's retirement tests pin that),
	// but an autosave or other background work can still refuse one, so the
	// daemon is retired until it accepts once the namer is released. The
	// deferred release runs before every t.Cleanup, so a held namer never
	// stalls the session's shutdown cleanup however the test ends; releasing
	// twice is harmless.
	releaseNamer := provider.HoldNamer()
	defer releaseNamer()
	ref := startSessionWithOpeningTurn(ctx, t, client, provider, stack)
	releaseNamer()

	// Exit the daemon.
	retireDaemonUntilAccepted(ctx, t, client, ref)
	if err := awaitDaemonGone(ctx, client, ref); err != nil {
		t.Fatalf("the daemon never exited: %v", err)
	}

	const prompt = "EVENER-E2E-QUEUED-TO-EXITED"
	resp, queueErr := clientRequest[appwire.TurnQueueResponse](ctx, client, appwire.MethodTurnQueue, appwire.TurnQueueParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: prompt}},
	})
	t.Logf("turn/queue against the exited session: err=%v disposition=%q", queueErr, resp.Receipt.Disposition)
	if queueErr != nil {
		t.Fatalf("turn/queue against the exited session: %v", queueErr)
	}
	if disp := resp.Receipt.Disposition; disp != appwire.MutationDispositionApplied && disp != appwire.MutationDispositionReplayed {
		t.Fatalf("turn/queue disposition = %q, want %q or %q", disp, appwire.MutationDispositionApplied, appwire.MutationDispositionReplayed)
	}

	waitCtx, cancelWait := context.WithTimeout(ctx, 45*time.Second)
	defer cancelWait()
	next, nextErr := provider.Next(waitCtx.Done())
	if nextErr != nil {
		t.Fatalf("the queued prompt never reached the model (turn/queue err=%v): %v", queueErr, nextErr)
	}
	if !next.Contains(prompt) {
		t.Fatalf("the model request does not carry the queued prompt; messages:\n%s", strings.Join(next.Texts(), "\n"))
	}
}

// startSessionWithOpeningTurn opens a session through startLiveThread and
// drives one complete turn through the fake provider, returning the session's
// ref. The start and its shutdown cleanup belong to that helper, so the leak
// guard and the thread/start checks keep one definition.
func startSessionWithOpeningTurn(ctx context.Context, t *testing.T, client *appwire.Client, provider *fakellm.Server, stack hubStack) string {
	t.Helper()
	opening := fmt.Sprintf("EVENER-E2E-OPENING-%d", time.Now().UnixNano())
	ref := startLiveThread(ctx, t, client, stack, opening)

	round, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the opening model request: %v", err)
	}
	if !round.Contains(opening) {
		t.Fatalf("the opening prompt never reached the model; messages:\n%s", strings.Join(round.Texts(), "\n"))
	}
	round.RespondToolCall("communicate", communicateArgs("opening turn done"))
	awaitThread(ctx, t, client, ref, "the opening turn to finish", func(thread appwire.Thread) bool {
		return thread.Status.Type != "active"
	})
	return ref
}

// awaitDaemonGone waits until the roster no longer reports the daemon serving
// ref.
func awaitDaemonGone(ctx context.Context, client *appwire.Client, ref string) error {
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		list, err := clientRequest[appwire.DaemonListResponse](ctx, client, appwire.MethodEvenerDaemonList, appwire.DaemonListParams{})
		if err == nil {
			if _, found := residentIdentityForRef(list, ref); !found {
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return context.DeadlineExceeded
}

// residentDaemonIdentity is the identity of the resident daemon serving ref.
func residentDaemonIdentity(ctx context.Context, t *testing.T, client *appwire.Client, ref string) appwire.DaemonIdentity {
	t.Helper()
	list, err := clientRequest[appwire.DaemonListResponse](ctx, client, appwire.MethodEvenerDaemonList, appwire.DaemonListParams{})
	if err != nil {
		t.Fatalf("evener/daemon/list: %v", err)
	}
	identity, found := residentIdentityForRef(list, ref)
	if !found {
		t.Fatalf("no resident daemon for %s in %+v", ref, list.Daemons)
	}
	return identity
}

// requestDaemonRetire asks the resident daemon serving ref to retire, once.
// The daemon answers Accepted false, with the blocking obligations, while it
// has work in flight.
func requestDaemonRetire(ctx context.Context, t *testing.T, client *appwire.Client, ref string) appwire.DaemonRetireResponse {
	t.Helper()
	identity := residentDaemonIdentity(ctx, t, client, ref)
	resp, err := clientRequest[appwire.DaemonRetireResponse](ctx, client, appwire.MethodEvenerDaemonRetire, appwire.DaemonRetireParams{Identity: identity})
	if err != nil {
		t.Fatalf("evener/daemon/retire: %v", err)
	}
	return resp
}

// retireDaemonUntilAccepted retires the daemon serving ref, asking again while
// it refuses. A session that just finished a turn can still have background
// work in flight (the session namer, an autosave), and the daemon refuses to
// retire over it until it settles.
func retireDaemonUntilAccepted(ctx context.Context, t *testing.T, client *appwire.Client, ref string) appwire.DaemonRetireResponse {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var lastBlockers []appwire.DaemonBlocker
	for {
		resp := requestDaemonRetire(ctx, t, client, ref)
		if resp.Accepted {
			return resp
		}
		if !slices.Equal(resp.Lifecycle.Blockers, lastBlockers) {
			t.Logf("evener/daemon/retire refused; asking again: blockers=%+v", resp.Lifecycle.Blockers)
			lastBlockers = resp.Lifecycle.Blockers
		}
		if time.Now().After(deadline) {
			t.Fatalf("the daemon refused to retire for 30s; last blockers=%+v", resp.Lifecycle.Blockers)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("the daemon never accepted retirement: %v; last blockers=%+v", ctx.Err(), resp.Lifecycle.Blockers)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// TestE2E_QueuedInputRunsWhileAQuestionIsPending is the whole delivery path for
// a message queued against a session that is holding an unanswered question.
//
// The entry gate refuses every non-user kind while a question is pending, so
// that a delegate or a job finishing cannot silently resolve a question the
// user is still reading. Queued input has to get past it anyway: it is the user
// speaking, and someone who types instead of answering has moved past the
// question. Only the daemon can show that the wake, the gate and the drain loop
// agree -- the agent-level test proves the claim path, and the serve loop is
// what routes the wake to it.
//
// The assertion is at the model boundary. A receipt says the daemon accepted
// the message; the next model request is what proves it ran.
func TestE2E_QueuedInputRunsWhileAQuestionIsPending(t *testing.T) {
	stack, provider := startE2EHubStack(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client := stack.dialRPC(ctx, t)
	ref := startLiveThread(ctx, t, client, stack, "EVENER-E2E-ASK-OPENING")

	// Round 1 ends by asking the user something, which leaves the question
	// pending and the session awaiting a reply.
	call, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the session's first model request: %v", err)
	}
	call.RespondToolCall("ask_user", map[string]any{
		"questions": []any{
			map[string]any{
				"question": "Which option?",
				"options": []any{
					map[string]any{"label": "Option A", "description": "First choice"},
					map[string]any{"label": "Option B", "description": "Second choice"},
				},
			},
		},
	})

	awaitThread(ctx, t, client, ref, "the session to hold the question", func(thread appwire.Thread) bool {
		return thread.Status.Type == appwire.ThreadStatusAwaiting
	})

	const queuedText = "EVENER-E2E-QUEUED-UNDER-ASK"
	receipt, err := clientRequest[appwire.TurnQueueResponse](ctx, client, appwire.MethodTurnQueue, appwire.TurnQueueParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: queuedText}},
	})
	if err != nil {
		t.Fatalf("turn/queue against a session holding a question: %v", err)
	}
	if receipt.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("turn/queue disposition = %q, want %q", receipt.Receipt.Disposition, appwire.MutationDispositionApplied)
	}

	// The message has to reach the model. Accepting it and never running it is
	// the silent loss this exists to prevent: the user watched it leave the
	// composer, and it wears an Applied receipt either way.
	next, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("the queued message never reached the model: %v", err)
	}
	body, marshalErr := json.Marshal(next.Body)
	if marshalErr != nil {
		t.Fatalf("marshal the model request: %v", marshalErr)
	}
	if !strings.Contains(string(body), queuedText) {
		t.Fatalf("the model request that followed the queued message does not carry it: %s", body)
	}
	next.RespondText("acknowledged")
}

// concurrentCase is one case of a multi-case E2E test: the subtest name and the
// journey it runs.
type concurrentCase struct {
	name string
	run  func(t *testing.T)
}

// runCasesConcurrently runs every case as its own subtest, all at once, and
// waits for all of them before returning.
//
// The subtests are deliberately not t.Parallel: a test with parallel subtests
// returns from its own function before they run, so its reported duration --
// the number `evener dev hub-shards` surveys and the timing ratchet records --
// would be a few milliseconds while the cases cost seconds each. Starting each
// case's own t.Run from its own goroutine keeps every case on its own
// *testing.T (so a case's t.Fatal stops that case and not the batch, and the
// test-goroutine vet check stays clean) while the parent's duration is the wall
// of the whole batch. Every case runs at once, so one parent can hold two or
// three hub/daemon stacks in a single test slot.
func runCasesConcurrently(t *testing.T, cases []concurrentCase) {
	t.Helper()
	var wg sync.WaitGroup
	for _, c := range cases {
		wg.Go(func() { t.Run(c.name, c.run) })
	}
	wg.Wait()
}
