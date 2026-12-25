package hub

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/rendezvous"
	"primeradiant.com/evener/test/e2e/fakellm"
)

// TestE2E_HubUpgradeKeepsSessionsOnTCPDaemons replaces a hub whose daemons
// serve on loopback TCP with one that spawns Unix socket daemons. The session
// stays with its running daemon, takes a new turn there, and keeps its whole
// history when it next restarts, on a Unix socket.
func TestE2E_HubUpgradeKeepsSessionsOnTCPDaemons(t *testing.T) {
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	if testing.Short() {
		t.Skip("live-stack e2e: builds binaries and runs two hubs and a daemon")
	}
	provider := newFakeLLMProvider(t)
	current := filepath.Join(liveStackBinaries(t, repoRootForTestMain()), "evener")
	stack := startHubStackOnProviderWithEvener(t, fmt.Sprintf(`
default = "fake"

[providers.fake]
base     = "openai-compatible"
base_url = %q
api_key  = "fakellm-not-a-secret"
`, provider.BaseURL()), "fake/"+fakellm.ModelID, tcpDaemonEvener(t, current))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	client := stack.dialRPC(ctx, t)
	started, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, appwire.ThreadStartParams{
		Harness:         "evener",
		CWD:             stack.workDir,
		Input:           []appwire.InputItem{{Type: "text", Text: "before-upgrade"}},
		Model:           stack.model,
		LaunchOverrides: &appwire.LaunchConfigLayer{Sandbox: "off"},
	})
	if err != nil {
		t.Fatalf("thread/start: %v", err)
	}
	ref := started.Thread.Evener.Ref
	answerUpgradeTurn(ctx, t, client, provider, ref, "before-upgrade")
	before := onlyDaemonEntry(t, stack)
	if _, ok := rendezvous.UnixEndpointPath(before.Endpoint); ok {
		t.Fatalf("the daemon before the upgrade serves %q, want TCP", before.Endpoint)
	}

	if err := daemonRetirementKillPID(stack.pid); err != nil {
		t.Fatal(err)
	}
	stack.addr = startUpgradedHub(t, stack, current)
	client = stack.dialRPC(ctx, t)
	t.Cleanup(func() {
		shutdownCtx, done := context.WithTimeout(context.Background(), 20*time.Second)
		defer done()
		if _, err := clientRequest[appwire.EmptyResponse](shutdownCtx, stack.dialRPC(shutdownCtx, t), appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
			t.Errorf("thread/shutdown left the daemon running: %v", err)
		}
	})

	sendUpgradeTurn(ctx, t, client, ref, "after-upgrade")
	answerUpgradeTurn(ctx, t, client, provider, ref, "after-upgrade")
	if kept := onlyDaemonEntry(t, stack); kept.PID != before.PID || kept.Endpoint != before.Endpoint {
		t.Fatalf("the upgrade moved the session from pid %d at %s to pid %d at %s", before.PID, before.Endpoint, kept.PID, kept.Endpoint)
	}

	retireDaemonUntilAccepted(ctx, t, client, ref)
	if err := awaitDaemonGone(ctx, client, ref); err != nil {
		t.Fatalf("retired daemon stayed on the roster: %v", err)
	}
	if _, err := clientRequest[appwire.ThreadResumeResponse](ctx, client, appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: ref}); err != nil {
		t.Fatalf("thread/resume: %v", err)
	}
	if after := onlyDaemonEntry(t, stack); after.SessionID != before.SessionID {
		t.Fatalf("resumed session %s, want %s", after.SessionID, before.SessionID)
	} else if _, ok := rendezvous.UnixEndpointPath(after.Endpoint); !ok {
		t.Fatalf("the upgraded hub's daemon serves %q, want a Unix socket", after.Endpoint)
	}
	sendUpgradeTurn(ctx, t, client, ref, "after-restart")
	answerUpgradeTurn(ctx, t, client, provider, ref, "after-restart")

	read, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull)})
	if err != nil {
		t.Fatal(err)
	}
	for _, prompt := range []string{"before-upgrade", "after-upgrade", "after-restart"} {
		if !threadShowsText(read.Thread, prompt) {
			t.Errorf("the session's history lost the %q prompt", prompt)
		}
	}
}

// tcpDaemonEvener is an evener whose hub spawns daemons on an ephemeral
// loopback TCP port: it runs current with a Unix listen address replaced.
func tcpDaemonEvener(t *testing.T, current string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "evener")
	script := fmt.Sprintf(`#!/bin/sh
n=$#
while [ "$n" -gt 0 ]; do
	arg=$1
	shift
	[ "$arg" = %s ] && arg=127.0.0.1:0
	set -- "$@" "$arg"
	n=$((n - 1))
done
exec %s "$@"
`, rendezvous.UnixListenAddr, shellquote.RemoteWord(current))
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// startUpgradedHub runs the hub from bin on the stack's own state and returns
// its address.
func startUpgradedHub(t *testing.T, stack hubStack, bin string) string {
	t.Helper()
	log, err := os.Create(filepath.Join(stack.home, "upgraded-hub.log"))
	if err != nil {
		t.Fatal(err)
	}
	hub := exec.Command(bin, "hub", "--addr", "127.0.0.1:0", "--evener", bin)
	hub.Env = append(os.Environ(),
		"HOME="+stack.home,
		"XDG_CONFIG_HOME="+filepath.Join(stack.home, "config"),
		"XDG_STATE_HOME="+filepath.Join(stack.home, "state"),
		"XDG_CACHE_HOME="+filepath.Join(stack.home, "cache"),
	)
	hub.Stdout, hub.Stderr = log, log
	if err := hub.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = hub.Process.Kill()
		_ = hub.Wait()
		_ = log.Close()
		body, err := os.ReadFile(log.Name())
		if err != nil {
			t.Errorf("read upgraded hub log: %v", err)
			return
		}
		reapDaemons(t, string(body))
		if t.Failed() {
			t.Logf("upgraded hub log:\n%s", redactHubStackLog(body))
		}
	})
	return awaitHubListening(t, log.Name())
}

func onlyDaemonEntry(t *testing.T, stack hubStack) rendezvous.Entry {
	t.Helper()
	entries, err := rendezvous.ListStrict(filepath.Join(stack.home, "state", "evener", "run"))
	if err != nil || len(entries) != 1 {
		t.Fatalf("daemon entries = %d, want the session's one owner: %v", len(entries), err)
	}
	return entries[0]
}

func sendUpgradeTurn(ctx context.Context, t *testing.T, client *appwire.Client, ref, prompt string) {
	t.Helper()
	read, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref})
	if err != nil {
		t.Fatalf("thread/read before %q: %v", prompt, err)
	}
	if _, err := client.TurnStart(ctx, appwire.TurnStartParams{
		Ref:                ref,
		ExpectedInstanceID: read.Thread.Evener.InstanceID,
		ClientMutationID:   prompt,
		Input:              []appwire.InputItem{{Type: "text", Text: prompt}},
	}); err != nil {
		t.Fatalf("turn/start %q: %v", prompt, err)
	}
}

// answerUpgradeTurn completes the turn prompt opened.
func answerUpgradeTurn(ctx context.Context, t *testing.T, client *appwire.Client, provider *fakellm.Server, ref, prompt string) {
	t.Helper()
	round, err := provider.Next(ctx.Done())
	if err != nil {
		t.Fatalf("waiting for the %q model request: %v", prompt, err)
	}
	if !round.Contains(prompt) {
		t.Fatalf("%q never reached the model; messages:\n%s", prompt, strings.Join(round.Texts(), "\n"))
	}
	round.RespondToolCall("communicate", communicateArgs("answered "+prompt))
	awaitThread(ctx, t, client, ref, "the "+prompt+" turn to finish", func(thread appwire.Thread) bool {
		return thread.Status.Type != "active"
	})
}

func threadShowsText(thread appwire.Thread, text string) bool {
	for _, turn := range thread.Turns {
		for _, item := range turn.Items {
			if strings.Contains(item.Text, text) {
				return true
			}
		}
	}
	return false
}
