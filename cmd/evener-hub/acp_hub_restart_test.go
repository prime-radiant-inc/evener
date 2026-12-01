package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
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
	checkACPStartBeforeSignIn(ctx, t, client, state, params)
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
	const permission = "permission"
	if _, err := client.TurnStart(ctx, appwire.TurnStartParams{Ref: ref, ExpectedInstanceID: owner, ClientMutationID: "second-prompt", Input: []appwire.InputItem{{Type: "text", Text: permission}}}); err != nil {
		t.Fatalf("start permission turn: %v", err)
	}
	marker := filepath.Join(stack.workDir, "tool-marker")
	pending := func() appwire.ACPPermission {
		t.Helper()
		var card appwire.ACPPermission
		testwait.Until(t, "unanswered vendor permission on the surviving owner", func() bool {
			row, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref})
			cards := row.Thread.Evener.PendingACPPermissions
			if err != nil || row.Thread.Evener.InstanceID != owner || len(cards) != 1 {
				return false
			}
			card = cards[0]
			return card.RequestID != ""
		})
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("vendor marker before decision: %v", err)
		}
		return card
	}
	offer := pending()
	const approve = "only-once-72"
	if !slices.ContainsFunc(offer.Options, func(o appwire.ACPPermissionOption) bool { return o.OptionID == approve }) {
		t.Fatalf("vendor did not offer %q: %+v", approve, offer.Options)
	}
	if err := daemonRetirementKillPID(stack.pid); err != nil {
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
	if got := pending(); got.RequestID != offer.RequestID || !slices.Equal(got.Options, offer.Options) {
		t.Fatalf("restarted hub changed pending permission: before=%+v after=%+v", offer, got)
	}
	answer := func() error {
		return client.Request(ctx, appwire.MethodEvenerACPPermissionResolve, appwire.ACPPermissionResolveParams{Ref: ref, RequestID: offer.RequestID, OptionID: approve}, nil)
	}
	if err := answer(); err != nil {
		t.Fatalf("resolve surviving permission: %v", err)
	}
	var wire appwire.WireError
	if err := answer(); !errors.As(err, &wire) || wire.Code != appwire.CodeConflict {
		t.Fatalf("expected duplicate permission conflict, got %v", err)
	}
	testwait.Until(t, "approved vendor wrote its marker", func() bool {
		b, err := os.ReadFile(marker)
		return err == nil && string(b) == "from-vendor"
	})
	awaitEcho()
	replay := start()
	if replay.Disposition != appwire.MutationDispositionReplayed || replay.ClientMutationID != params.ClientMutationID || replay.Thread.Evener.Ref != ref || replay.Thread.Evener.InstanceID != owner || replay.Turn.ID != first.Turn.ID || workerPID() != pid {
		t.Fatalf("restart changed receipt or owner: ref=%q instance=%q turn=%q disposition=%q key=%q", replay.Thread.Evener.Ref, replay.Thread.Evener.InstanceID, replay.Turn.ID, replay.Disposition, replay.ClientMutationID)
	}
	count, err := os.ReadFile(filepath.Join(stack.workDir, "prompt-count"))
	if err != nil || string(count) != text+"\n"+permission+"\n" {
		t.Fatalf("vendor dispatches = %q: %v", count, err)
	}
	if _, err := clientRequest[appwire.EmptyResponse](ctx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
		t.Fatalf("shutting down the surviving worker via the replacement hub: %v", err)
	}
}

// The caller retries the identical start after the host signs in, then replays
// it after a hub restart. Only the typed refusal may release that key.
func checkACPStartBeforeSignIn(ctx context.Context, t *testing.T, client *appwire.Client, state string, params appwire.ThreadStartParams) {
	t.Helper()
	const genericKey = "ambiguous-start"
	refusal := filepath.Join(params.CWD, "session-new-error.json")
	for _, tc := range []struct {
		code        int
		wireCode    int
		key         string
		outcome     appwire.MutationOutcome
		disposition appwire.RetryDisposition
	}{
		{-32603, appwire.CodeInternalError, genericKey, appwire.MutationOutcomeUnknown, appwire.RetryDispositionBlocked},
		{-32000, appwire.CodeUnavailable, params.ClientMutationID, appwire.MutationOutcomeNotAccepted, appwire.RetryDispositionNone},
	} {
		if err := os.WriteFile(refusal, fmt.Appendf(nil, `{"code":%d,"message":"fixture"}`, tc.code), 0600); err != nil {
			t.Fatal(err)
		}
		request := params
		request.ClientMutationID = tc.key
		_, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, request)
		wire, data := wireErrorData(t, err)
		if wire.Code != tc.wireCode || data.ClientMutationID != tc.key || data.MutationOutcome != tc.outcome || data.RetryDisposition != tc.disposition {
			t.Fatalf("ACP error %d: wire code=%d data=%+v", tc.code, wire.Code, data)
		}
	}
	owners, err := rendezvous.ListStrict(filepath.Join(state, "run"))
	if err != nil || len(owners) != 0 {
		t.Fatalf("owners after refusal: count=%d err=%v", len(owners), err)
	}
	raw, err := os.ReadFile(filepath.Join(state, "creations", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var journal struct{ Records []hubcore.CreationRecord }
	if err := json.Unmarshal(raw, &journal); err != nil {
		t.Fatal(err)
	}
	if len(journal.Records) != 1 || journal.Records[0].ClientMutationID != genericKey || journal.Records[0].State != hubcore.CreationStateUncertain {
		t.Fatalf("creation records after refusals: %+v", journal.Records)
	}
	if err := os.Remove(refusal); err != nil {
		t.Fatal(err)
	}
}
