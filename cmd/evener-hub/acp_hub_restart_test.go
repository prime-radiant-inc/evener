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
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/appsource"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/execsupport/procgroup"
	"primeradiant.com/evener/hubapi"
	"primeradiant.com/evener/internal/e2ecap"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

func TestACPSpawnTimeoutEndsStalledHarness(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs the detached worker")
	}
	e2ecap.RequireLoopbackBind(t)
	e2ecap.RequireProcessInspect(t)
	bin := filepath.Join(liveStackBinaries(t, repoRootForTestMain()), "evener")
	home := t.TempDir()
	state := filepath.Join(home, "state", "evener")
	if err := os.MkdirAll(state, 0700); err != nil {
		t.Fatal(err)
	}
	hubExe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// The spawner builds the worker's environment from this process, so the
	// fixture state root and the harness's hang mode must live here too.
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(home, "data"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("TMPDIR", home)
	t.Setenv("EVENER_OFFLINE", "1")
	t.Setenv("EVENER_HUB_TOKEN", "token")
	trace := filepath.Join(home, "stalled-trace")
	t.Setenv("PROBE_TRACE", trace)
	t.Setenv("PROBE_MODE", "hang")
	profile := fmt.Sprintf("[[harness]]\nid='probe'\ncommand=%q\nargs=['-test.run=^TestHarnessProbePeer$','--','harness-probe-peer']\nenv=['PROBE_TRACE','PROBE_MODE']\n", hubExe)
	if err := os.WriteFile(filepath.Join(state, "acp-harnesses.toml"), []byte(profile), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.SpawnTimeout = 3 * time.Second
	spawner := HubSpawner{Cfg: cfg, EvenerBinary: bin, RunDir: filepath.Join(state, "run"), HubToken: "token"}
	if _, err := spawner.Spawn(t.Context(), hubcore.SpawnRequest{ACPHarness: "probe", StateDir: state, WorkingDir: home}); err == nil {
		t.Fatal("stalled harness start succeeded")
	}
	var harness int
	testwait.Until(t, "stalled harness to record its pid", func() bool {
		data, err := os.ReadFile(trace)
		if err != nil {
			return false
		}
		fields := strings.Fields(string(data))
		if len(fields) < 1 {
			return false
		}
		harness, err = strconv.Atoi(fields[0])
		return err == nil && harness > 0
	})
	t.Cleanup(func() {
		if harness > 0 {
			procgroup.Kill(harness)
		}
	})
	// The failed spawn must not leave the stalled harness running in the
	// workspace: the worker's own teardown ends its process group.
	testwait.Until(t, "stalled harness to end with the failed spawn", func() bool {
		proc, err := os.FindProcess(harness)
		if err != nil {
			return true
		}
		return proc.Signal(syscall.Signal(0)) != nil
	})
}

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
	installed := filepath.Join(home, "acp-fixture")
	if err := os.Symlink(peer, installed); err != nil {
		t.Fatal(err)
	}
	profile := fmt.Sprintf("[[harness]]\nid='fixture'\ncommand=%q\nargs=['-test.run=^TestServeACPWirePeer$','--','acp-wire-resumable-peer']\n", installed)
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
	workerPID := func(t *testing.T) int {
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
	pid := workerPID(t)
	awaitEcho := func(t *testing.T, turnID, prompt string) {
		t.Helper()
		testwait.Until(t, "live owner serving completed ACP echo", func() bool {
			r, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true, ItemsView: string(appwire.TurnItemsViewFull)})
			if err != nil || r.Thread.Evener.InstanceID != owner || !r.Thread.Evener.Capabilities.Send {
				return false
			}
			for _, turn := range r.Thread.Turns {
				if turn.ID == turnID && turn.Status == "completed" {
					for _, item := range turn.Items {
						if item.Text == "echo:"+prompt {
							return true
						}
					}
				}
			}
			return false
		})
	}
	awaitEcho(t, first.Turn.ID, text)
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
	checkACPPermissionNavigation(ctx, t, client, ref, owner, appwire.ThreadStatusActive, true)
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
	checkACPPermissionNavigation(ctx, t, client, ref, owner, appwire.ThreadStatusIdle, false)
	awaitEcho(t, first.Turn.ID, text)
	replay := start()
	if replay.Disposition != appwire.MutationDispositionReplayed || replay.ClientMutationID != params.ClientMutationID || replay.Thread.Evener.Ref != ref || replay.Thread.Evener.InstanceID != owner || replay.Turn.ID != first.Turn.ID || workerPID(t) != pid {
		t.Fatalf("restart changed receipt or owner: ref=%q instance=%q turn=%q disposition=%q key=%q", replay.Thread.Evener.Ref, replay.Thread.Evener.InstanceID, replay.Turn.ID, replay.Disposition, replay.ClientMutationID)
	}
	count, err := os.ReadFile(filepath.Join(stack.workDir, "prompt-count"))
	if err != nil || string(count) != text+"\n"+permission+"\n" {
		t.Fatalf("vendor dispatches = %q: %v", count, err)
	}
	if _, err := clientRequest[appwire.EmptyResponse](ctx, client, appwire.MethodThreadShutdown, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
		t.Fatalf("shutting down the surviving worker via the replacement hub: %v", err)
	}
	t.Run("restore the missing harness and retry the saved thread", func(t *testing.T) {
		testwait.Until(t, "old owner retired", func() bool {
			entries, err := rendezvous.ListStrict(filepath.Join(state, "run"))
			return err == nil && len(entries) == 0
		})
		if err := os.Remove(installed); err != nil {
			t.Fatal(err)
		}
		resume := func() (appwire.ThreadResumeResponse, error) {
			return clientRequest[appwire.ThreadResumeResponse](ctx, client, appwire.MethodThreadResume, appwire.ThreadResumeParams{Ref: ref})
		}
		result, err := resume()
		if err == nil {
			_ = client.ThreadShutdown(ctx, appwire.ThreadShutdownParams{Ref: ref})
			t.Fatalf("missing executable acquired owner %q, send=%t", result.Thread.Evener.InstanceID, result.Thread.Evener.Capabilities.Send)
		}
		assertWireCode(t, err, appwire.CodeUnavailable)
		entries, err := rendezvous.ListStrict(filepath.Join(state, "run"))
		if err != nil || len(entries) != 0 {
			t.Fatalf("owners after refused resume: %d, err=%v", len(entries), err)
		}
		saved, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: true})
		if err != nil || !saved.Thread.Evener.ResumeRequired || saved.Thread.Evener.Harness != "fixture" || len(saved.Thread.Turns) != 2 {
			t.Fatalf("saved history: resume=%t harness=%q turns=%d err=%v", saved.Thread.Evener.ResumeRequired, saved.Thread.Evener.Harness, len(saved.Thread.Turns), err)
		}
		if err := os.Symlink(peer, installed); err != nil {
			t.Fatal(err)
		}
		// This installation will resume the saved vendor session but refuse a new one.
		if err := os.WriteFile(filepath.Join(stack.workDir, "session-new-error.json"), []byte(`{"code":-32603,"message":"fixture"}`), 0600); err != nil {
			t.Fatal(err)
		}
		result, err = resume()
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := client.ThreadShutdown(ctx, appwire.ThreadShutdownParams{Ref: ref}); err != nil {
				t.Error(err)
			}
		}()
		got := result.Thread.Evener
		if got.Ref != ref || got.InstanceID != owner || !got.Capabilities.Send || got.ResumeRequired || workerPID(t) == pid {
			t.Fatalf("reinstalled harness: ref=%q instance=%q send=%t resume=%t", got.Ref, got.InstanceID, got.Capabilities.Send, got.ResumeRequired)
		}
		const next = "after-reinstall"
		third, err := client.TurnStart(ctx, appwire.TurnStartParams{Ref: ref, ExpectedInstanceID: got.InstanceID, ClientMutationID: "third-prompt", Input: []appwire.InputItem{{Type: "text", Text: next}}})
		if err != nil {
			t.Fatal(err)
		}
		awaitEcho(t, third.Turn.ID, next)
		if b, err := os.ReadFile(filepath.Join(stack.workDir, "prompt-count")); err != nil || string(b) != string(count)+next+"\n" {
			t.Fatalf("vendor dispatches after reinstall: %q, err=%v", b, err)
		}
	})
}

func checkACPPermissionNavigation(ctx context.Context, t *testing.T, client *appwire.Client, ref, owner, state string, pending bool) {
	t.Helper()
	type resource struct {
		Metadata hubapi.NavigationManifest `json:"metadata"`
		Entities []struct {
			Value hubapi.NavigationSessionSummary `json:"value"`
		} `json:"entities"`
	}
	read := func(kind, section string) resource {
		t.Helper()
		resp, err := appwiretest.NavigationRead(ctx, client, appwire.NavigationReadParams{RepresentationVersion: 3, Resource: kind, Section: section})
		if err != nil {
			t.Fatal(err)
		}
		var data resource
		if err := json.Unmarshal(resp.Data, &data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	var live hubapi.NavigationSessionSummary
	testwait.UntilSeen(t, "live ACP navigation row in "+state, func() (bool, string) {
		for _, entity := range read("section", "live").Entities {
			if row := entity.Value; row.Ref == ref {
				live = row
				return row.Live && row.State == state, row.State
			}
		}
		return false, "session absent"
	})
	needsYou := read("section", "needs_you").Entities
	count := read("manifest", "").Metadata.AttentionSummary.NeedsYou
	if pending {
		if count != 1 || len(needsYou) != 1 || needsYou[0].Value.Ref != ref || !needsYou[0].Value.ApprovalPending {
			t.Fatalf("waiting ACP owner: needs-you count=%d rows=%+v", count, needsYou)
		}
	} else if count != 0 || len(needsYou) != 0 {
		t.Fatalf("answered ACP owner: needs-you count=%d rows=%+v", count, needsYou)
	}
	peer := appsource.NewRemoteHubSource("peer", nil, func(context.Context, string) (*appwire.Client, error) { return client, nil })
	listed, err := peer.ListThreads(ctx, appwire.ThreadListParams{IncludeSubagents: true})
	if err != nil || len(listed.Data) != 1 {
		t.Fatalf("connected list: rows=%d err=%v", len(listed.Data), err)
	}
	row := listed.Data[0]
	if row.Source != "peer" || row.Evener.InstanceID != owner || row.Status.Type != state || len(row.Evener.PendingACPPermissions) != 0 || len(row.Evener.PendingEscalations) != 0 {
		t.Fatalf("connected owner: source=%s instance=%s status=%s acp=%d native=%d", row.Source, row.Evener.InstanceID, row.Status.Type, len(row.Evener.PendingACPPermissions), len(row.Evener.PendingEscalations))
	}
	projection := remoteNavigationProjection(t, listed.Data)
	for _, s := range []hubapi.NavigationSessionSummary{live, navigationProjectedSummary(t, projection, row.Evener.Ref)} {
		if !s.Live || s.State != state || s.ApprovalPending != pending || s.AskPending || s.Question != nil || s.ApprovalTool != "" || s.ApprovalTarget != "" {
			t.Fatalf("ACP row %s: state=%s approval_pending=%t ask_pending=%t question=%v tool=%q target=%q; want approval_pending=%t alone", s.Ref, s.State, s.ApprovalPending, s.AskPending, s.Question, s.ApprovalTool, s.ApprovalTarget, pending)
		}
	}
	remoteCount, remoteRows := projection.Manifest().AttentionSummary.NeedsYou, projection.NeedsYouPage(0, 1).Sessions
	if slices.Contains(row.Status.ActiveFlags, "waitingOnApproval") != pending || remoteCount != count || len(remoteRows) != len(needsYou) {
		t.Fatalf("connected owner: flags=%v needs-you count=%d rows=%d; want pending=%t", row.Status.ActiveFlags, remoteCount, len(remoteRows), pending)
	}
}

// The caller retries the identical start after the host signs in, then replays
// it after a hub restart. Only the typed refusal may release that key.
func checkACPStartBeforeSignIn(ctx context.Context, t *testing.T, client *appwire.Client, state string, params appwire.ThreadStartParams) {
	t.Helper()
	const genericKey = "ambiguous-start"
	// The first start's harness exits after receiving session/new without
	// answering, so a session may exist and the outcome is unknown. The second
	// is answered with a refusal, which created no session.
	for _, tc := range []struct {
		peerFile    string
		peerContent string
		wireCode    int
		key         string
		outcome     appwire.MutationOutcome
		disposition appwire.RetryDisposition
	}{
		{"session-new-exit", "1", appwire.CodeInternalError, genericKey, appwire.MutationOutcomeUnknown, appwire.RetryDispositionBlocked},
		{"session-new-error.json", `{"code":-32000,"message":"fixture"}`, appwire.CodeUnavailable, params.ClientMutationID, appwire.MutationOutcomeNotAccepted, appwire.RetryDispositionNone},
	} {
		steer := filepath.Join(params.CWD, tc.peerFile)
		if err := os.WriteFile(steer, []byte(tc.peerContent), 0600); err != nil {
			t.Fatal(err)
		}
		request := params
		request.ClientMutationID = tc.key
		_, err := clientRequest[appwire.ThreadStartResponse](ctx, client, appwire.MethodThreadStart, request)
		wire, data := wireErrorData(t, err)
		if wire.Code != tc.wireCode || data.ClientMutationID != tc.key || data.MutationOutcome != tc.outcome || data.RetryDisposition != tc.disposition {
			t.Fatalf("ACP start with %s: wire code=%d data=%+v", tc.peerFile, wire.Code, data)
		}
		if err := os.Remove(steer); err != nil {
			t.Fatal(err)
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
}
