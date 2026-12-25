package hub

import (
	"context"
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
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/internal/e2ecap"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/devtool/shardrun"
	"primeradiant.com/evener/internal/loopbackguard"
	"primeradiant.com/evener/test/e2e/fakellm"
)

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

	started, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness:         "evener",
		CWD:             stack.workDir,
		Input:           []appwire.InputItem{{Type: "text", Text: openingPrompt}},
		Model:           stack.model,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"},
	})
	if err != nil {
		t.Fatalf("thread/start: %v", err)
	}
	ref := started.Thread.Evener.Ref
	if ref == "" {
		t.Fatalf("thread/start returned no evener ref: %+v", started.Thread)
	}
	// The daemon is a grandchild process that deliberately outlives the hub,
	// so killing the hub alone leaks it. Shut the thread down first —
	// t.Cleanup is LIFO, so this runs before startHubStack's hub kill.
	t.Cleanup(func() {
		shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancelShutdown()
		if _, err := clientRequest[appwire.EmptyResponse](shutdownCtx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
			t.Errorf("thread/shutdown left the daemon running: %v", err)
		}
	})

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

	started, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness:         "evener",
		CWD:             stack.workDir,
		Input:           []appwire.InputItem{{Type: "text", Text: openingPrompt}},
		Model:           stack.model,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"},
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

	started, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness:         "evener",
		CWD:             stack.workDir,
		Input:           []appwire.InputItem{{Type: "text", Text: "EVENER-E2E-NOTIFICATION-OPENING"}},
		Model:           stack.model,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"},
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
		_ = hub.Process.Kill()
		_ = hub.Wait()
		_ = hubLog.Close()
		// A hub under test must never sync marketplaces: the seeded defaults
		// point at real GitHub repos, so a sync is a network clone of an
		// external repo -- and Kill above is SIGKILL, which orphans an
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
