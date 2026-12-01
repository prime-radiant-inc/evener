package hub

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

func TestACPHubRestartReattachesOwner(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the hub and detached worker")
	}
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	bin := filepath.Join(liveStackBinaries(t, repoRootForTestMain()), "evener")
	peer := daemonRetirementHelperBinary(t)
	home := t.TempDir()
	state := filepath.Join(home, "state", "evener")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	profile := fmt.Sprintf("[[harness]]\nid='fixture'\ncommand=%q\nargs=['-test.run=^TestServeACPWirePeer$','--','acp-wire-peer']\n", peer)
	if err := os.WriteFile(filepath.Join(state, "acp-harnesses.toml"), []byte(profile), 0600); err != nil {
		t.Fatal(err)
	}
	env := append(tutorialChildEnvironment(t, home), "PATH=/usr/bin:/bin", "XDG_RUNTIME_DIR="+t.TempDir())
	stack := startHubStackWithOptions(t, "", "", bin, hubStackOptions{ChildEnv: env})
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	defer cancel()
	client := stack.dialRPC(ctx, t)
	const text = "acp-hub-restart"
	params := appwire.ThreadStartParams{Harness: "fixture", CWD: stack.workDir, ClientMutationID: "first-prompt", Input: []appwire.InputItem{{Type: "text", Text: text}}}
	start := func() appwire.ThreadStartResponse {
		t.Helper()
		resp, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, params)
		if err != nil {
			t.Fatalf("thread/start: %v", err)
		}
		return resp
	}
	first := start()
	ref, owner := first.Thread.Evener.Ref, first.Thread.Evener.InstanceID
	if ref == "" || owner == "" || first.Turn.ID == "" || first.Disposition != appwire.MutationDispositionApplied || first.ClientMutationID != params.ClientMutationID {
		t.Fatalf("first receipt: ref=%q owner=%q turn=%q disposition=%q key=%q", ref, owner, first.Turn.ID, first.Disposition, first.ClientMutationID)
	}
	workerPID := func() int {
		t.Helper()
		rvs, err := rendezvous.ListStrict(filepath.Join(state, "run"))
		if err != nil || len(rvs) != 1 {
			t.Fatalf("expected one isolated rendezvous, got %d: %v", len(rvs), err)
		}
		if rv := rvs[0]; rv.PID <= 0 || rv.InstanceID != owner || rv.WorkspaceRef != ref {
			t.Fatalf("unexpected rendezvous pid=%d instance=%q ref=%q", rv.PID, rv.InstanceID, rv.WorkspaceRef)
		}
		return rvs[0].PID
	}
	pid := workerPID()
	awaitEcho := func() {
		t.Helper()
		testwait.Until(t, "live owner serving completed ACP echo", func() bool {
			r, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull)})
			if err != nil || r.Thread.Evener.InstanceID != owner || !r.Thread.Evener.Capabilities.Send {
				return false
			}
			for _, turn := range r.Thread.Turns {
				if turn.ID == first.Turn.ID && turn.Status == "completed" {
					for _, item := range turn.Items {
						if item.Text == "echo:"+text {
							return true
						}
					}
				}
			}
			return false
		})
	}
	awaitEcho()
	if err := syscall.Kill(stack.pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "old hub listener closed", func() bool {
		conn, err := net.DialTimeout("tcp", stack.addr, time.Second)
		if err != nil {
			return true
		}
		_ = conn.Close()
		return false
	})
	log, err := os.Create(filepath.Join(home, "restart.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	hub := exec.Command(bin, "hub", "--addr", "127.0.0.1:0", "--evener", bin)
	hub.Env, hub.Stdout, hub.Stderr = env, log, log
	if err := hub.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hub.Process.Kill(); _ = hub.Wait() })
	stack.addr = awaitHubListening(t, log.Name())
	client = stack.dialRPC(ctx, t)
	awaitEcho()
	replay := start()
	if replay.Disposition != appwire.MutationDispositionReplayed || replay.ClientMutationID != params.ClientMutationID || replay.Thread.Evener.Ref != ref || replay.Thread.Evener.InstanceID != owner || replay.Turn.ID != first.Turn.ID || workerPID() != pid {
		t.Fatalf("restart changed receipt or owner: ref=%q instance=%q turn=%q disposition=%q key=%q", replay.Thread.Evener.Ref, replay.Thread.Evener.InstanceID, replay.Turn.ID, replay.Disposition, replay.ClientMutationID)
	}
	count, err := os.ReadFile(filepath.Join(stack.workDir, "prompt-count"))
	if err != nil || string(count) != text+"\n" {
		t.Fatalf("vendor dispatches = %q: %v", count, err)
	}
	if _, err := clientRequest[appwire.EmptyResponse](ctx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
		t.Fatalf("shutting down the surviving worker via the replacement hub: %v", err)
	}
}
