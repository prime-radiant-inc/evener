package hub

import (
	"context"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/test/e2e/fakellm"
)

var peerMessageSender = regexp.MustCompile(`<agent-peer-message [^>]*\bfrom="([^"]+)"`)

// Two real hubs joined by a real SSH bridge, each running a real session. The
// session on the controller finds and messages the one on the host, which
// finds its sender and replies. Only the model is scripted.
func TestE2E_PeerMessagesCrossHosts(t *testing.T) {
	if os.Getenv("EVENER_SSH_E2E") != "1" || os.Getenv("EVENER_SSH_E2E_DEPLOY") != "1" {
		t.Skip("requires EVENER_SSH_E2E=1 EVENER_SSH_E2E_DEPLOY=1, writes only to a test-owned localhost SSH directory")
	}
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: SSH host, two hubs and daemons")
	}
	provider := newFakeLLMProvider(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	local, human, _, hostDir, _, remoteHost := startManagerAcceptanceSSHFixture(ctx, t, provider)

	start := func(source, cwd string) appwire.Thread {
		t.Helper()
		started, err := clientRequest[appwire.ThreadStartResponse](ctx, human, appwire.MethodThreadStart, appwire.ThreadStartParams{
			Harness: "evener", Source: source, CWD: cwd, Model: local.model,
			LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			stop, done := context.WithTimeout(context.Background(), 20*time.Second)
			defer done()
			if _, err := clientRequest[appwire.EmptyResponse](stop, human, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: started.Thread.Evener.Ref}); err != nil {
				t.Errorf("shutdown %s: %v", started.Thread.Evener.Ref, err)
			}
		})
		return started.Thread
	}
	onController, onHost := start("", local.workDir), start(remoteHost, hostDir+"/workspace")
	if !strings.HasPrefix(onHost.Evener.Ref, remoteHost+":") {
		t.Fatalf("the second session is not on the host: %s", onHost.Evener.Ref)
	}

	const opening, question, reply = "PEER-HOSTS-OPENING", "PEER-HOSTS-QUESTION", "PEER-HOSTS-REPLY"
	if _, err := clientRequest[appwire.TurnStartResponse](ctx, human, appwire.MethodTurnStart, appwire.TurnStartParams{
		Ref: onController.Evener.Ref, ClientMutationID: newMutationID(t), ExpectedInstanceID: onController.Evener.InstanceID,
		Input: []appwire.InputItem{{Type: "text", Text: opening}},
	}); err != nil {
		t.Fatal(err)
	}
	// Either session's model may be asked first. Only the one on the controller
	// ever holds the opening.
	next := func(controller bool) *fakellm.Call {
		t.Helper()
		call, err := provider.Next(ctx.Done())
		if err != nil {
			t.Fatal(err)
		}
		if call.Contains(opening) != controller {
			t.Fatalf("a request from the wrong session: %v", call.Texts())
		}
		return call
	}
	lists := func(call *fakellm.Call, ref string) {
		t.Helper()
		var page appwire.SessionPeersResponse
		if !managerToolResult(call, &page) || !slices.ContainsFunc(page.Peers, func(p appwire.SessionPeer) bool { return p.Ref == ref }) {
			t.Fatalf("peers do not include %s: %+v, %s", ref, page, managerToolRefusal(call))
		}
	}
	sender := func(call *fakellm.Call) string {
		t.Helper()
		match := peerMessageSender.FindStringSubmatch(strings.Join(call.Texts(), "\n"))
		if match == nil {
			t.Fatalf("no message from another session: %v", call.Texts())
		}
		return match[1]
	}

	call := next(true)
	call.RespondToolCall("job_list", map[string]any{"peers": map[string]any{}})
	call = next(true)
	lists(call, onHost.Evener.Ref)
	call.RespondToolCall("delegate_send", map[string]any{"to": onHost.Evener.Ref, "content": question})

	// The receipt and the message race; hold the host's turn until the sender is idle.
	var received *fakellm.Call
	for sent := false; received == nil || !sent; {
		call, err := provider.Next(ctx.Done())
		if err != nil {
			t.Fatal(err)
		}
		if !call.Contains(opening) {
			received = call
			continue
		}
		var receipt appwire.SessionMessageResponse
		if !managerToolResult(call, &receipt) || receipt.Delivery == "" {
			t.Fatalf("the message was not accepted: %+v, %s", receipt, managerToolRefusal(call))
		}
		sent = true
		call.RespondToolCall("communicate", communicateArgs("asked"))
	}
	if !received.Contains(question) {
		t.Fatalf("the host's session did not get the message: %v", received.Texts())
	}
	returnRef := sender(received)
	received.RespondToolCall("job_list", map[string]any{"peers": map[string]any{}})
	call = next(false)
	lists(call, returnRef)
	call.RespondToolCall("delegate_send", map[string]any{"to": returnRef, "content": reply})

	var answered *fakellm.Call
	for sent := false; answered == nil || !sent; {
		call, err := provider.Next(ctx.Done())
		if err != nil {
			t.Fatal(err)
		}
		if call.Contains(opening) {
			answered = call
			continue
		}
		sent = true
		call.RespondToolCall("communicate", communicateArgs("answered"))
	}
	if !answered.Contains(reply) || sender(answered) != onHost.Evener.Ref {
		t.Fatalf("the reply did not come back from %s: %v", onHost.Evener.Ref, answered.Texts())
	}
	answered.RespondToolCall("communicate", communicateArgs("done"))
}
