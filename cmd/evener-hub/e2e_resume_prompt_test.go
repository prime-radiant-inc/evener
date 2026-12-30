package hub

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/test/e2e/fakellm"
)

// TestE2E_SendPromptToARetiredSession reproduces the reported defect: with the
// session's daemon exited, sending a prompt resumes the session but the prompt
// is never delivered to it.
//
// The assertion is made at the model boundary, the only place that cannot lie:
// if turn/start reached the session, the fake provider receives a request
// carrying the prompt text. A receipt alone proves nothing.
//
// The daemon is retired through the daemon's own retirement authority
// (evener/daemon/retire), which is the same exit an idle retirement produces
// and leaves no recovery fence behind. The prompt is then sent at the two ends
// of that exit: the moment retirement is accepted (the daemon is still alive
// and retiring), and once the roster reports the daemon gone. Fixed sleeps only
// sampled arbitrary offsets into the window -- and sampled them by wall-clock
// timing, so on a slow machine they could miss the state they named -- while
// these two are the deterministic ends of it.
func TestE2E_SendPromptToARetiredSession(t *testing.T) {
	stack, provider := startE2EHubStack(t)

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	client := stack.dialRPC(ctx, t)
	ref := startSessionWithOpeningTurn(ctx, t, client, provider, stack)

	// Each round retires the daemon and then sends a prompt at one of the two
	// deterministic points in the resulting exit: waitGone false is "retirement
	// was just accepted", and true is "the roster reports the daemon gone".
	for round, waitGone := range []bool{false, true} {
		prompt := fmt.Sprintf("EVENER-E2E-RETIRED-PROMPT-%d", round)

		retired := retireDaemonUntilAccepted(ctx, t, client, ref)
		t.Logf("round %d (waitGone=%v): retire accepted=%v phase=%q", round, waitGone, retired.Accepted, retired.Lifecycle.Phase)

		if waitGone {
			// Poll the roster rather than sleep: the send below must land after
			// the exit is complete, and the roster is what says so.
			if err := awaitDaemonGone(ctx, client, ref); err != nil {
				t.Fatalf("round %d: the retired daemon never left the roster", round)
			}
		}

		resp, startErr := clientRequest[appwire.TurnStartResponse](ctx, client, appwire.MethodTurnStart, appwire.TurnStartParams{
			Ref:                ref,
			ClientMutationID:   newMutationID(t),
			ExpectedInstanceID: localInstanceIDForTestRef(ref),
			Input:              []appwire.InputItem{{Type: "text", Text: prompt}},
		})
		t.Logf("round %d (waitGone=%v): turn/start err=%v disposition=%q threadID=%q", round, waitGone, startErr, resp.Receipt.Disposition, resp.Receipt.ThreadID)

		// Decisive: the prompt must reach the model, whether or not the call
		// above reported an error.
		waitCtx, cancelWait := context.WithTimeout(ctx, 60*time.Second)
		next, nextErr := provider.Next(waitCtx.Done())
		cancelWait()
		if nextErr != nil {
			t.Fatalf("round %d (waitGone=%v): the prompt never reached the model (turn/start err=%v): %v", round, waitGone, startErr, nextErr)
		}
		if !next.Contains(prompt) {
			t.Fatalf("round %d (waitGone=%v): the model request does not carry the prompt; messages:\n%s",
				round, waitGone, strings.Join(next.Texts(), "\n"))
		}
		next.RespondToolCall("communicate", communicateArgs("done"))
		awaitThread(ctx, t, client, ref, "the turn to finish", func(thread appwire.Thread) bool {
			return thread.Status.Type != "active"
		})
	}
}

// residentIdentityForRef finds the resident daemon serving ref.
func residentIdentityForRef(list appwire.DaemonListResponse, ref string) (appwire.DaemonIdentity, bool) {
	want := localInstanceIDForTestRef(ref)
	for _, resident := range list.Daemons {
		if resident.Identity.Ref == ref || resident.Identity.Ref == "local:"+want {
			return resident.Identity, true
		}
	}
	return appwire.DaemonIdentity{}, false
}

// TestE2E_SendPromptAfterDaemonDiedMidTurn is the reported flow, in the state a
// daemon that dies while a turn is in flight leaves behind: a durable pending
// turn/start whose turn never finished.
//
// The claim under test is that the caller's NEW prompt runs once the session is
// resumed. The resumed session keeps the dead turn's claim (the durable
// snapshot names an ActiveTurnID, and that turn's own pending start owns it, so
// load deliberately preserves it), and that must not cost the caller the
// prompt.
//
// The assertion is made in two steps at the model boundary, the only place that
// cannot lie, and it pins ORDER as well as delivery: the recovered prompt must
// reach the model first and the user's new prompt after it. The recovered
// turn's id was reserved before the crash, so it is the older of the two, and
// the new prompt was admitted behind it.
func TestE2E_SendPromptAfterDaemonDiedMidTurn(t *testing.T) {
	stack, provider := startE2EHubStack(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	client := stack.dialRPC(ctx, t)

	const (
		deadPrompt = "EVENER-E2E-MIDTURN-DEAD"
		newPrompt  = "EVENER-E2E-MIDTURN-NEW"
	)

	ref := startLiveThread(ctx, t, client, stack, deadPrompt)

	// Round 1 arrives and is deliberately left unanswered: the turn is in
	// flight when the daemon dies.
	round1, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the first model request: %v", err)
	}
	if !round1.Contains(deadPrompt) {
		t.Fatalf("the first model request does not carry the opening prompt; messages:\n%s", strings.Join(round1.Texts(), "\n"))
	}

	identity := residentDaemonIdentity(ctx, t, client, ref)
	// SIGKILL, not a force stop: this is the ungraceful exit whose durable
	// state (an active-turn claim, a pending start) the restore has to
	// reconcile, and it leaves no recovery obligation behind.
	t.Logf("killing daemon pid=%d mid-turn", identity.PID)
	if err := daemonRetirementKillPID(identity.PID); err != nil {
		t.Fatalf("kill daemon pid %d: %v", identity.PID, err)
	}
	// Wait for the roster to drop the killed daemon: the send below is only the
	// reported flow once the hub reads this session as exited.
	if err := awaitDaemonGone(ctx, client, ref); err != nil {
		t.Fatal("the killed daemon never left the roster")
	}

	// The user's next prompt. This is the send the report is about.
	resp, startErr := clientRequest[appwire.TurnStartResponse](ctx, client, appwire.MethodTurnStart, appwire.TurnStartParams{
		Ref:                ref,
		ClientMutationID:   newMutationID(t),
		ExpectedInstanceID: localInstanceIDForTestRef(ref),
		Input:              []appwire.InputItem{{Type: "text", Text: newPrompt}},
	})
	t.Logf("turn/start after the mid-turn kill: err=%v disposition=%q", startErr, resp.Receipt.Disposition)

	// Ordering is the claim under test, not merely delivery. The resumed
	// session's first model request must be the recovered (dead) prompt: that
	// turn was reserved first -- its id has the lower sequence, minted before
	// the crash -- and the user's new prompt was admitted behind it. A resume
	// that runs them in the other order executes the user's latest words against
	// the dead turn's state and leaves the stale prompt trailing after them,
	// which is not what was promised.
	//
	// The assertion is on the NEWEST user message of each request, not
	// Call.Contains. Contains searches the whole conversation, so the dead
	// prompt replayed from round one satisfies it even when this round ran the
	// new prompt. The newest user message is the one that names what the round
	// actually ran, so the recovered prompt must be it and the new prompt, which
	// has not run yet, must not be.
	recoveredWaitCtx, cancelRecoveredWait := context.WithTimeout(ctx, 60*time.Second)
	defer cancelRecoveredWait()
	recovered, recoveredErr := provider.Next(recoveredWaitCtx.Done())
	if recoveredErr != nil {
		t.Fatalf("the recovered turn never reached the model (turn/start err=%v): %v", startErr, recoveredErr)
	}
	recoveredNewestUser := newestUserText(recovered)
	t.Logf("model request 1 newest user message carries dead=%v new=%v",
		strings.Contains(recoveredNewestUser, deadPrompt), strings.Contains(recoveredNewestUser, newPrompt))
	if !strings.Contains(recoveredNewestUser, deadPrompt) || strings.Contains(recoveredNewestUser, newPrompt) {
		t.Fatalf("the resumed session ran the new prompt BEFORE the recovered one; newest user message=%q turn/start err=%v messages:\n%s",
			recoveredNewestUser, startErr, strings.Join(recovered.Texts(), "\n"))
	}
	recovered.RespondToolCall("communicate", communicateArgs("recovered turn done"))

	// Only then does the prompt the user sent run. There is deliberately no wait
	// for the thread to fall idle here: the follow-up it was admitted behind is
	// already the next active turn and is sitting at its own model request, so
	// waiting for an idle thread would wait for a request this test is the one
	// that must answer. Its newest user message must be the new prompt, with no
	// dead prompt trailing it. This wait gets a FRESH budget: sharing one
	// deadline with the recovered turn's wait would let time spent there eat
	// this one's and flake the test on a slow host.
	nextWaitCtx, cancelNextWait := context.WithTimeout(ctx, 60*time.Second)
	defer cancelNextWait()
	next, nextErr := provider.Next(nextWaitCtx.Done())
	if nextErr != nil {
		t.Fatalf("the new prompt never reached the model after the recovered turn (turn/start err=%v): %v", startErr, nextErr)
	}
	nextNewestUser := newestUserText(next)
	t.Logf("model request 2 newest user message carries dead=%v new=%v",
		strings.Contains(nextNewestUser, deadPrompt), strings.Contains(nextNewestUser, newPrompt))
	if !strings.Contains(nextNewestUser, newPrompt) || strings.Contains(nextNewestUser, deadPrompt) {
		t.Fatalf("the model request after the recovered turn is not the new prompt; newest user message=%q turn/start err=%v messages:\n%s",
			nextNewestUser, startErr, strings.Join(next.Texts(), "\n"))
	}
}

// newestUserText returns the text of the last user-role message in a model
// request -- the prompt the round is answering. Call.Contains searches the whole
// conversation, so a prompt replayed from an earlier round satisfies it even
// when the round under test ran a different prompt; the newest user message is
// the one that names what this round actually ran.
func newestUserText(call *fakellm.Call) string {
	lines := call.Texts()
	for _, line := range slices.Backward(lines) {
		if text, ok := strings.CutPrefix(line, "user: "); ok {
			return text
		}
	}
	return ""
}
