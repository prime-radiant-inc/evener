package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/skill"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/auth/githubcopilot"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/daemonprocess"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
	apilog "primeradiant.com/evener/llm/apilog"
	"primeradiant.com/evener/llm/providers/tokenauth"
	"primeradiant.com/evener/llm/registry"
	"primeradiant.com/evener/rendezvous"
	"primeradiant.com/evener/server"
)

func runServe(args []string) error {
	return runServeWithDeps(args, defaultServeDeps())
}

func serveTestAuthHeader(token string) http.Header {
	header := http.Header{}
	if token = strings.TrimSpace(token); token != "" {
		header.Set("Authorization", "Bearer "+token)
	}
	return header
}

func dialServeURL(ctx context.Context, url, token string) (*appwire.WSTransport, error) {
	return daemonprocess.DialAppWire(ctx, url, http.DefaultClient, serveTestAuthHeader(token))
}

func dialServeEntry(ctx context.Context, entry rendezvous.Entry) (*appwire.WSTransport, error) {
	return dialServeURL(ctx, entry.Endpoint, entry.HubToken)
}

func shutdownServeTestDaemon(ctx context.Context, entry rendezvous.Entry) error {
	sessionID := entry.SessionID
	transport, err := dialServeEntry(ctx, entry)
	if err != nil {
		return err
	}
	client := appwire.NewClient(transport)
	defer client.Close()
	client.Start(context.WithoutCancel(ctx))
	if _, err := client.Initialize(ctx, appwire.InitializeParams{
		ClientInfo: appwire.ClientInfo{Name: "serve-test-shutdown", Version: "test"},
	}); err != nil {
		return err
	}
	threads, err := client.ThreadList(ctx, appwire.ThreadListParams{})
	if err != nil {
		return err
	}
	if len(threads.Data) > 0 {
		sessionID = threads.Data[0].ID
	}
	return client.ThreadShutdown(ctx, appwire.ThreadShutdownParams{Ref: appwire.Ref{SourceID: "local", ThreadID: sessionID}.String()})
}

// A selection that cannot be honoured stops the startup before it seeds
// marketplaces. Ensuring the config dirs runs first and is not that work: it
// carries the legacy-data guard, which has to see the config root before
// anything — plugin resolution included — creates it.
func TestServePluginSelectionValidationPrecedesMarketplaceSeeding(t *testing.T) {
	root := t.TempDir()
	var order []string
	deps := defaultServeDeps()
	deps.resolvePlugins = func(_ context.Context, dirs []string, selected *[]string) (plugins.LaunchPluginResolution, error) {
		order = append(order, "resolve")
		if !reflect.DeepEqual(dirs, []string{root}) || selected == nil || !reflect.DeepEqual(*selected, []string{"missing-plugin"}) {
			t.Fatalf("resolver args = dirs %v selected %v", dirs, selected)
		}
		return plugins.LaunchPluginResolution{SelectionErrors: []plugins.PluginSelectionError{{Name: "missing-plugin", Reason: "no valid plugin candidate"}}}, nil
	}
	deps.ensureConfigDirs = func() error { order = append(order, "ensure-config"); return nil }
	deps.seedMarketplaces = func(context.Context) error { order = append(order, "seed-marketplaces"); return nil }

	err := runServeWithDeps([]string{"--plugin-dir", root, "--enabled-plugins=missing-plugin"}, deps)
	if !errors.Is(err, plugins.ErrSelectionUnavailable) {
		t.Fatalf("serve error = %v, want strict selection error", err)
	}
	if !reflect.DeepEqual(order, []string{"ensure-config", "resolve"}) {
		t.Fatalf("startup order = %v, want the config-dir guard and then the resolver", order)
	}
}

func TestServePassesResolvedPluginDirsToSessionConfig(t *testing.T) {
	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
	selectedDir := t.TempDir()
	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	deps.resolvePlugins = func(context.Context, []string, *[]string) (plugins.LaunchPluginResolution, error) {
		return plugins.LaunchPluginResolution{SelectedDirs: []string{selectedDir}}, nil
	}
	var got []string
	deps.provisionSandbox = func(_ *execenv.LocalExecutionEnvironment, cfg *agent.SessionConfig, _ string) error {
		got = append([]string(nil), cfg.PluginDirs...)
		return errors.New("stop after config")
	}
	err := runServeWithDeps([]string{
		"--model", "openai/gpt-test", "--dir", t.TempDir(), "--state-dir", t.TempDir(),
		"--enabled-plugins=alpha", "--plugin-dir", selectedDir,
	}, deps)
	if err == nil || !strings.Contains(err.Error(), "stop after config") {
		t.Fatalf("serve error = %v", err)
	}
	if !reflect.DeepEqual(got, []string{selectedDir}) {
		t.Fatalf("session plugin dirs = %v, want %v", got, []string{selectedDir})
	}
}

func TestServePluginRootFlagUsesHubValidatedRegistryAfterDisablement(t *testing.T) {
	hubRoot := filepath.Join(t.TempDir(), "hub-root")
	hubInstalledDir := filepath.Join(hubRoot, "installed-alpha")
	writeTask3Plugin(t, hubInstalledDir, "alpha")
	if err := plugins.SaveRegistry(filepath.Join(hubRoot, "installed_plugins.json"), plugins.Registry{
		Plugins: map[string][]plugins.InstallEntry{
			"alpha@acme": {{
				InstallPath: hubInstalledDir,
				Version:     "1.0.0",
				Enabled:     true,
				Source:      plugins.Source{Kind: plugins.SourceDirectory, Path: hubInstalledDir},
			}},
		},
	}); err != nil {
		t.Fatalf("SaveRegistry(enabled): %v", err)
	}
	selected := []string{"alpha"}
	if _, err := plugins.NewManager(hubRoot).ResolveForLaunch(context.Background(), nil, &selected); err != nil {
		t.Fatalf("hub validation ResolveForLaunch: %v", err)
	}
	if err := plugins.SaveRegistry(filepath.Join(hubRoot, "installed_plugins.json"), plugins.Registry{
		Plugins: map[string][]plugins.InstallEntry{
			"alpha@acme": {{
				InstallPath: hubInstalledDir,
				Version:     "1.0.0",
				Enabled:     false,
				Source:      plugins.Source{Kind: plugins.SourceDirectory, Path: hubInstalledDir},
			}},
		},
	}); err != nil {
		t.Fatalf("SaveRegistry(disabled): %v", err)
	}

	xdgConfigHome := filepath.Join(t.TempDir(), "ambient-config")
	ambientRoot := filepath.Join(xdgConfigHome, "evener", "plugins")
	ambientInstalledDir := filepath.Join(ambientRoot, "installed-alpha")
	writeTask3Plugin(t, ambientInstalledDir, "alpha")
	if err := plugins.SaveRegistry(filepath.Join(ambientRoot, "installed_plugins.json"), plugins.Registry{
		Plugins: map[string][]plugins.InstallEntry{
			"alpha@acme": {{
				InstallPath: ambientInstalledDir,
				Version:     "9.9.9",
				Enabled:     true,
				Source:      plugins.Source{Kind: plugins.SourceDirectory, Path: ambientInstalledDir},
			}},
		},
	}); err != nil {
		t.Fatalf("SaveRegistry(ambient): %v", err)
	}
	t.Setenv("XDG_CONFIG_HOME", xdgConfigHome)

	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	var got []string
	deps.provisionSandbox = func(_ *execenv.LocalExecutionEnvironment, cfg *agent.SessionConfig, _ string) error {
		got = append([]string(nil), cfg.PluginDirs...)
		return errors.New("stop after config")
	}

	err := runServeWithDeps([]string{
		"--model", "openai/gpt-test",
		"--dir", t.TempDir(),
		"--state-dir", t.TempDir(),
		"--plugin-root", hubRoot,
		"--enabled-plugins=alpha",
	}, deps)
	if err == nil || !strings.Contains(err.Error(), "stop after config") {
		t.Fatalf("serve error = %v", err)
	}
	// Off by default is not unavailable: the explicit selection loads the
	// plugin from the hub-validated root, and the ambient registry's same-name
	// copy stays out.
	if !reflect.DeepEqual(got, []string{hubInstalledDir}) {
		t.Fatalf("session plugin dirs = %v, want the hub-root copy %v", got, []string{hubInstalledDir})
	}
}

// TestServePluginFlagsReachTheSessionConfig covers both plugin resolution
// paths into the new session config: explicit --plugin-dir selections reach
// the session from the resolver, and --plugin-root selects the hub-validated
// registry copy even when disabled and a same-name ambient copy exists.
func TestServePluginFlagsReachTheSessionConfig(t *testing.T) {
	for _, tc := range []struct {
		name            string
		installProvider bool
		configure       func(t *testing.T, deps *serveDeps) (args []string, want []string)
	}{
		{
			name:            "resolved plugin directories reach the session config",
			installProvider: true,
			configure: func(t *testing.T, deps *serveDeps) ([]string, []string) {
				selectedDir := t.TempDir()
				wantDir := filepath.Join(filepath.Dir(selectedDir), filepath.Base(selectedDir))
				deps.resolvePlugins = func(context.Context, []string, *[]string) (plugins.LaunchPluginResolution, error) {
					return plugins.LaunchPluginResolution{SelectedDirs: []string{selectedDir}}, nil
				}
				return []string{
					"--model", "openai/gpt-test", "--dir", t.TempDir(), "--state-dir", t.TempDir(),
					"--enabled-plugins=alpha", "--plugin-dir", selectedDir,
				}, []string{wantDir}
			},
		},
		{
			name: "plugin root uses the hub-validated registry after disablement",
			configure: func(t *testing.T, deps *serveDeps) ([]string, []string) {
				hubRoot := filepath.Join(t.TempDir(), "hub-root")
				hubInstalledDir := filepath.Join(hubRoot, "installed-alpha")
				writeTask3Plugin(t, hubInstalledDir, "alpha")
				if err := plugins.SaveRegistry(filepath.Join(hubRoot, "installed_plugins.json"), plugins.Registry{
					Plugins: map[string][]plugins.InstallEntry{
						"alpha@acme": {{
							InstallPath: hubInstalledDir,
							Version:     "1.0.0",
							Enabled:     true,
							Source:      plugins.Source{Kind: plugins.SourceDirectory, Path: hubInstalledDir},
						}},
					},
				}); err != nil {
					t.Fatalf("SaveRegistry(enabled): %v", err)
				}
				selected := []string{"alpha"}
				if _, err := plugins.NewManager(hubRoot).ResolveForLaunch(context.Background(), nil, &selected); err != nil {
					t.Fatalf("hub validation ResolveForLaunch: %v", err)
				}
				if err := plugins.SaveRegistry(filepath.Join(hubRoot, "installed_plugins.json"), plugins.Registry{
					Plugins: map[string][]plugins.InstallEntry{
						"alpha@acme": {{
							InstallPath: hubInstalledDir,
							Version:     "1.0.0",
							Enabled:     false,
							Source:      plugins.Source{Kind: plugins.SourceDirectory, Path: hubInstalledDir},
						}},
					},
				}); err != nil {
					t.Fatalf("SaveRegistry(disabled): %v", err)
				}
				xdgConfigHome := filepath.Join(t.TempDir(), "ambient-config")
				ambientRoot := filepath.Join(xdgConfigHome, "evener", "plugins")
				ambientInstalledDir := filepath.Join(ambientRoot, "installed-alpha")
				writeTask3Plugin(t, ambientInstalledDir, "alpha")
				if err := plugins.SaveRegistry(filepath.Join(ambientRoot, "installed_plugins.json"), plugins.Registry{
					Plugins: map[string][]plugins.InstallEntry{
						"alpha@acme": {{
							InstallPath: ambientInstalledDir,
							Version:     "9.9.9",
							Enabled:     true,
							Source:      plugins.Source{Kind: plugins.SourceDirectory, Path: ambientInstalledDir},
						}},
					},
				}); err != nil {
					t.Fatalf("SaveRegistry(ambient): %v", err)
				}
				t.Setenv("XDG_CONFIG_HOME", xdgConfigHome)
				return []string{
					"--model", "openai/gpt-test",
					"--dir", t.TempDir(),
					"--state-dir", t.TempDir(),
					"--plugin-root", hubRoot,
					"--enabled-plugins=alpha",
				}, []string{filepath.Join(hubRoot, "installed-alpha")}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.installProvider {
				installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
			}
			deps := defaultServeDeps()
			deps.ensureConfigDirs = func() error { return nil }
			deps.seedMarketplaces = func(context.Context) error { return nil }
			var got []string
			deps.provisionSandbox = func(_ *execenv.LocalExecutionEnvironment, cfg *agent.SessionConfig, _ string) error {
				got = append([]string(nil), cfg.PluginDirs...)
				return errors.New("stop after config")
			}
			args, want := tc.configure(t, &deps)
			err := runServeWithDeps(args, deps)
			if err == nil || !strings.Contains(err.Error(), "stop after config") {
				t.Fatalf("serve error = %v", err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("session plugin dirs = %v, want %v", got, want)
			}
		})
	}
}

func TestAgentToServerDetailedStatus_DelegatesLossless(t *testing.T) {
	valid, resumable := true, false
	running, quiet, duration := int64(100), int64(40), int64(60)
	in := agent.DelegateStatusInfo{
		DelegateID: "dlg_bridge", RunGeneration: 2, OwnerSessionID: "owner", RootSessionID: "root", ChildSessionID: "child", TranscriptRef: "local:child",
		ParentDelegateID: "dlg_parent", Type: "delegate", Lifecycle: "idle", Phase: "idle", Status: "idle", Outcome: "exhausted",
		Reason: "tool_round_budget_exhausted", Terminal: true, Resumable: true, NeedsAttention: true, ProjectionRevision: 9,
		Task: "inspect", Description: "inspect carefully", AgentType: "explorer", RequestedModel: "openai/gpt-5",
		ResolvedProfileID: "openai", ResolvedModel: "gpt-5", Model: "gpt-5", ReasoningEffort: "high",
		OriginTurnID: "turn", OriginToolCallID: "call", OriginItemID: "item", RunStartedAt: "start", RunEndedAt: "end", LatestActivityAt: "latest",
		RunningForMS: &running, QuietForMS: &quiet, DurationMS: &duration, PacketKind: "reported", Message: json.RawMessage("null"),
		StructuredResult: json.RawMessage("null"), StructuredValid: &valid, StructuredReason: "valid null", Warnings: []string{"warning"}, Diagnostics: []string{"diagnostic"},
		ExhaustionBudget: "max_tool_rounds_per_input", ExhaustionLimit: 4, ExhaustionResumable: &resumable,
		DelegationAllowance: 2, ParentWatchGranted: true, Usage: &appwire.EvenerUsage{InputTokens: 11, OutputTokens: 7, CacheReadTokens: 3, TotalTokens: 18},
		Worktree: &appwire.JobActivityWorktree{Path: "/tmp/lane", Branch: "delegate/lane", HeadSHA: "abc", Ahead: 2, Dirty: true},
	}
	out := agentToServerDetailedStatus(agent.DetailedStatus{Delegates: []agent.DelegateStatusInfo{in}, TurnSlots: &agent.TurnSlotOccupancy{InUse: 3, Cap: 50, Jobs: 2, Drives: 1}})
	if len(out.Delegates) != 1 {
		t.Fatalf("delegates = %+v, want one", out.Delegates)
	}
	want := server.DelegateStatusInfo{
		DelegateID: in.DelegateID, RunGeneration: in.RunGeneration, OwnerSessionID: in.OwnerSessionID, RootSessionID: in.RootSessionID, ChildSessionID: in.ChildSessionID, TranscriptRef: in.TranscriptRef,
		ParentDelegateID: in.ParentDelegateID, Type: in.Type, Lifecycle: in.Lifecycle, Phase: in.Phase, Status: in.Status, Outcome: in.Outcome,
		Reason: in.Reason, Terminal: in.Terminal, Resumable: in.Resumable, NeedsAttention: in.NeedsAttention, NotResumableReason: in.NotResumableReason, ProjectionRevision: in.ProjectionRevision,
		Task: in.Task, Description: in.Description, AgentType: in.AgentType, RequestedModel: in.RequestedModel, ResolvedProfileID: in.ResolvedProfileID,
		ResolvedModel: in.ResolvedModel, Model: in.Model, ReasoningEffort: in.ReasoningEffort, OriginTurnID: in.OriginTurnID,
		OriginToolCallID: in.OriginToolCallID, OriginItemID: in.OriginItemID, RunStartedAt: in.RunStartedAt, RunEndedAt: in.RunEndedAt,
		LatestActivityAt: in.LatestActivityAt, RunningForMS: in.RunningForMS, QuietForMS: in.QuietForMS, DurationMS: in.DurationMS,
		PacketKind: in.PacketKind, Message: in.Message, StructuredResult: in.StructuredResult, StructuredValid: in.StructuredValid,
		StructuredReason: in.StructuredReason, Warnings: in.Warnings, Diagnostics: in.Diagnostics, ExhaustionBudget: in.ExhaustionBudget,
		ExhaustionLimit: in.ExhaustionLimit, ExhaustionResumable: in.ExhaustionResumable, DelegationAllowance: in.DelegationAllowance,
		ParentWatchGranted: in.ParentWatchGranted, Usage: in.Usage, Worktree: in.Worktree,
	}
	if !reflect.DeepEqual(out.Delegates[0], want) {
		t.Fatalf("delegate bridge lost fields:\ngot=%+v\nwant=%+v", out.Delegates[0], want)
	}
	if out.TurnSlots == nil || out.TurnSlots.InUse != 3 || out.TurnSlots.Cap != 50 || out.TurnSlots.Jobs != 2 || out.TurnSlots.Drives != 1 {
		t.Fatalf("turn slots = %+v", out.TurnSlots)
	}
}

// TestAgentToServerDetailedStatus_WatchesDeepCopied proves the watch bridge owns
// every inner slice: mutating the source's cadence, events, or delivery times
// after the bridge must not show through the copy (cloneServeWatches).
func TestAgentToServerDetailedStatus_WatchesDeepCopied(t *testing.T) {
	source := agent.WatchStatusInfo{
		ID:            "watch_1",
		Cadence:       []agent.WatchCadenceInfo{{Kind: "every", Seconds: 600}},
		Events:        []string{"job.completed"},
		DeliveryTimes: []string{"2026-08-05T14:58:00Z"},
	}
	out := agentToServerDetailedStatus(agent.DetailedStatus{Watches: []agent.WatchStatusInfo{source}})
	if len(out.Watches) != 1 {
		t.Fatalf("watches = %+v, want one", out.Watches)
	}
	// Mutate the source's inner slices exactly as a caller holding the status
	// snapshot could; the bridge copy must already be independent of them.
	source.Cadence[0].Kind = "mutated"
	source.Events[0] = "mutated"
	source.DeliveryTimes[0] = "mutated"
	if out.Watches[0].Cadence[0].Kind != "every" ||
		out.Watches[0].Events[0] != "job.completed" ||
		out.Watches[0].DeliveryTimes[0] != "2026-08-05T14:58:00Z" {
		t.Fatalf("source watch mutation reached the bridged copy: %+v", out.Watches[0])
	}
}

func TestProcessNextServeInputClaimsDurableStartAfterCoalescedWake(t *testing.T) {
	input := make(chan server.InputMessage, 1)
	input <- server.InputMessage{Text: "already queued"}
	durableStart := false
	var processed []string
	process := func(msg server.InputMessage) bool {
		if msg.ClientMutationStart {
			if !durableStart {
				return false
			}
			if msg.SessionID != "session-1" {
				t.Fatalf("durable session = %q, want session-1", msg.SessionID)
			}
			processed = append(processed, "durable")
			durableStart = false
			return true
		}
		if msg.QueuedInput {
			return false
		}
		processed = append(processed, msg.Text)
		durableStart = true
		input <- server.InputMessage{Text: "later queued"}
		return true
	}

	if !processNextServeInput(context.Background(), input, "session-1", process) {
		t.Fatal("first input iteration stopped")
	}
	if !processNextServeInput(context.Background(), input, "session-1", process) {
		t.Fatal("durable input iteration stopped")
	}
	if len(processed) != 2 || processed[0] != "already queued" || processed[1] != "durable" {
		t.Fatalf("processed = %#v, want queued input then durable start", processed)
	}
	select {
	case msg := <-input:
		if msg.Text != "later queued" {
			t.Fatalf("remaining input = %#v", msg)
		}
	default:
		t.Fatal("durable start did not take priority over the full wake channel")
	}
}

// TestProcessNextServeInputClaimsDurablePendingInputAfterLostWake pins the
// backstop for a wake that never arrives.
//
// A queued message or an accepted steer reaches ProcessPendingUserInput only
// through a QueuedInput message, and that message is a process-local channel
// send whose parked goroutine dies with the daemon. An accepted steer therefore
// has no second path to the work unless the loop asks on its own -- the same
// reason the durable-start probe above exists.
func TestProcessNextServeInputClaimsDurablePendingInputAfterLostWake(t *testing.T) {
	// An empty channel is the lost-wake case: no kick is ever sent, so the only
	// thing that can reach the work is the loop's own question.
	input := make(chan server.InputMessage, 1)
	// Closed rather than merely silent, so the test never waits on a real
	// timeout to prove that no wake is coming.
	close(input)
	claimed := false
	process := func(msg server.InputMessage) bool {
		if msg.ClientMutationStart {
			return false
		}
		if !msg.QueuedInput {
			t.Fatalf("processed %#v, want a queued-input probe", msg)
		}
		if msg.SessionID != "session-1" {
			t.Fatalf("pending input session = %q, want session-1", msg.SessionID)
		}
		claimed = true
		return true
	}

	if !processNextServeInput(context.Background(), input, "session-1", process) {
		t.Fatal("iteration stopped although durable pending input was runnable")
	}
	if !claimed {
		t.Fatal("pending user input was never claimed: a lost wake strands an accepted message")
	}
}

// TestProcessNextServeInputRunsNoDurableWorkAfterCancel pins that the probes
// stand down when the daemon is shutting down.
//
// Both probes claim real work and start a turn, so probing ahead of the
// cancellation check would keep a cancelled daemon starting turns instead of
// returning to its teardown. A supervisor waiting on that teardown -- the hub
// reaping a daemon, a host going down -- would wait for work nobody asked for.
func TestProcessNextServeInputRunsNoDurableWorkAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	input := make(chan server.InputMessage, 1)
	input <- server.InputMessage{Text: "queued before the cancel"}
	process := func(msg server.InputMessage) bool {
		t.Fatalf("processed %#v after cancel, want no durable work", msg)
		return true
	}

	if processNextServeInput(ctx, input, "session-1", process) {
		t.Fatal("iteration continued after cancel")
	}
}

// serveTestClient is a client on a hermetic registry carrying one custom
// instance, "work", behind openai.
func serveTestClient(t *testing.T) *llm.Client {
	t.Helper()
	r, err := registry.Load(
		registry.WithOffline(true), registry.WithoutCache(), registry.WithNoUserLayer(),
		registry.WithStateRoot(t.TempDir()),
		registry.WithEnv(func(string) (string, bool) { return "", false }),
		registry.WithInstances(map[string]registry.Provider{"work": {Base: "openai", APIKey: "test"}}),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	return llm.NewClient(llm.WithRegistry(r))
}

// TestBuildInitialProfile pins how buildInitialProfile resolves a launch model
// against the configured instances and curated ids, and how it refuses an
// invalid --output-schema or an unknown instance name.
func TestBuildInitialProfile(t *testing.T) {
	for _, tc := range []struct {
		name            string
		ref             cmdutil.ModelRef
		outputSchema    string
		wantProfileID   string
		wantProviderID  string
		wantErrSyntax   bool
		wantErrContains string
	}{
		{name: "configured instance resolves to its own profile", ref: cmdutil.ModelRef{Provider: "work", Model: "gpt-4o"}, wantProfileID: "work", wantProviderID: "openai"},
		{name: "invalid output schema is a syntax error", ref: cmdutil.ModelRef{Provider: "work", Model: "gpt-4o"}, outputSchema: "{not json", wantErrSyntax: true},
		{name: "unknown instance is refused", ref: cmdutil.ModelRef{Provider: "unknown", Model: "gpt-4o"}, wantErrContains: "unknown instance"},
		{name: "curated implicit instance resolves to its profile", ref: cmdutil.ModelRef{Provider: "openai", Model: "gpt-5"}, wantProfileID: "openai"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile, _, err := buildInitialProfile(context.Background(), serveTestClient(t), tc.ref, tc.outputSchema, profileLaunch{})
			if tc.wantErrSyntax || tc.wantErrContains != "" {
				if err == nil {
					t.Fatalf("buildInitialProfile(%s/%s) succeeded, want an error", tc.ref.Provider, tc.ref.Model)
				}
				if tc.wantErrSyntax {
					if _, ok := errors.AsType[*json.SyntaxError](err); !ok {
						t.Fatalf("error = %v, want the --output-schema JSON syntax error", err)
					}
				}
				if tc.wantErrContains != "" && !strings.Contains(err.Error(), tc.wantErrContains) {
					t.Fatalf("error=%q, want to contain %q", err.Error(), tc.wantErrContains)
				}
				return
			}
			if err != nil {
				t.Fatalf("buildInitialProfile: %v", err)
			}
			if profile.ID() != tc.wantProfileID {
				t.Fatalf("profile.ID() = %q, want %q", profile.ID(), tc.wantProfileID)
			}
			if tc.wantProviderID != "" && profile.ProviderID() != tc.wantProviderID {
				t.Fatalf("profile.ProviderID() = %q, want %q", profile.ProviderID(), tc.wantProviderID)
			}
		})
	}
}

func TestRunServe_BareModelRejected(t *testing.T) {
	err := runServe([]string{"--model", "gpt-5.2"})
	if err == nil {
		t.Fatal("expected error for bare model")
	}
	if got := err.Error(); got != `model "gpt-5.2" must use provider/model` {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestRunServe_MissingModel verifies runServe returns an error when no
// --model flag is set and EVENER_MODEL is unset.
func TestRunServe_MissingModel(t *testing.T) {
	old := os.Getenv("EVENER_MODEL")
	if err := os.Unsetenv("EVENER_MODEL"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if old != "" {
			os.Setenv("EVENER_MODEL", old)
		}
	}()

	err := runServe(nil)
	if err == nil {
		t.Fatal("expected error for missing model")
	}
	if got := err.Error(); got != "no model: use --model provider/model or set EVENER_MODEL=provider/model" {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestPrintServeEnvVars_IncludesOpenAIResponsesContinuation(t *testing.T) {
	var b strings.Builder
	printServeEnvVars(&b)
	if !strings.Contains(b.String(), envvars.EVENEROpenAIResponsesContinuation.Name) {
		t.Fatalf("serve env help missing %s: %s", envvars.EVENEROpenAIResponsesContinuation.Name, b.String())
	}
}

func TestServe_WritesAndRemovesRendezvousFile(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	if os.Getenv("EVENER_LIVE_TESTS") != "1" {
		t.Skip("set EVENER_LIVE_TESTS=1 to run live serve integration test")
	}
	if os.Getenv("OPENAI_API_KEY") == "" && os.Getenv("ANTHROPIC_API_KEY") == "" {
		t.Skip("requires an LLM API key for serve startup")
	}

	tmpHome := t.TempDir()
	t.Setenv("HOME", tmpHome)
	// TestMain already points XDG_STATE_HOME at its own package-wide throwaway
	// root; clear it here so the rendezvous dir this test inspects resolves
	// under tmpHome (the HOME fallback) rather than that shared root.
	t.Setenv("XDG_STATE_HOME", "")

	args := []string{
		"--model", os.Getenv("EVENER_TEST_PROVIDER") + "/" + os.Getenv("EVENER_TEST_MODEL"),
		"--addr", "127.0.0.1:0",
		"--dir", t.TempDir(),
	}
	if os.Getenv("EVENER_TEST_PROVIDER") == "" || os.Getenv("EVENER_TEST_MODEL") == "" {
		t.Skip("set EVENER_TEST_PROVIDER and EVENER_TEST_MODEL to run this test")
	}

	daemon := newServeTestDaemon(t, func() error { return runServe(args) })

	runDir := filepath.Join(tmpHome, ".local", "state", "evener", "run")
	pid := os.Getpid()
	target := filepath.Join(runDir, strconv.Itoa(pid)+".json")

	testwait.UntilSeen(t, "rendezvous file "+target, func() (bool, string) {
		if _, err := os.Stat(target); err != nil {
			return false, err.Error()
		}
		return true, ""
	})

	entries, err := rendezvous.List(runDir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("rendezvous.List returned err=%v entries=%v", err, entries)
	}
	if entries[0].SpawnedBy != "user" {
		t.Errorf("SpawnedBy: got %q, want %q", entries[0].SpawnedBy, "user")
	}
	if entries[0].Address == "" {
		t.Error("Address should not be empty")
	}

	daemon.entry = entries[0]
	daemon.shutdown(context.Background())

	select {
	case <-daemon.done:
	case <-time.After(5 * time.Second):
		t.Fatal("runServe did not exit after thread/shutdown")
	}

	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("rendezvous file should be removed, stat err=%v", err)
	}
}

func TestRunServeNonInteractiveFlagReachesTheSession(t *testing.T) {
	oldLoadClient := serveLoadClient
	serveLoadClient = func(string) (*llm.Client, error) {
		client := llm.NewClient()
		client.Register(serveLoggingAdapter{})
		return client, nil
	}
	t.Cleanup(func() {
		serveLoadClient = oldLoadClient
	})

	for _, tc := range []struct {
		name string
		flag bool
		want bool
	}{
		{name: "default interactive", flag: false, want: false},
		{name: "explicit non-interactive", flag: true, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runDir := t.TempDir()
			stateDir := t.TempDir()
			args := []string{
				"--model", "openai/gpt-5.2",
				"--addr", "127.0.0.1:0",
				"--dir", t.TempDir(),
				"--state-dir", stateDir,
				"--run-dir", runDir,
			}
			if tc.flag {
				args = append(args, "--non-interactive")
			}

			daemon := startServeTestDaemon(t, runDir, func() error { return runServe(args) })
			daemon.shutdown(context.Background())
			daemon.awaitExit(5 * time.Second)
			entry := daemon.entry

			meta, err := schema.LoadSessionMeta(stateDir, entry.SessionID)
			if err != nil {
				t.Fatalf("load session meta: %v", err)
			}
			if meta.Config.NonInteractive != tc.want {
				t.Fatalf("session config NonInteractive = %v, want %v", meta.Config.NonInteractive, tc.want)
			}
		})
	}
}

func TestServeWorkspaceExplicitProject(t *testing.T) {
	t.Setenv(envvars.XDGStateHome.Name, t.TempDir())
	wd := t.TempDir()
	want, bucket, err := cmdutil.DefaultProjectStateDir(wd)
	if err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{bucket, t.TempDir()} {
		_, sd, project, err := serveWorkspace(serveDeps{}, &launchFlags{workDir: &wd, stateDir: &state})
		if err != nil || sd != state {
			t.Fatalf("state=%q err=%v", sd, err)
		}
		if state == bucket && (project != want || project.ID == "") || state != bucket && project.ID != "" {
			t.Fatalf("state=%q project=%+v", state, project)
		}
	}
}

func TestRunServeRecordsAbsoluteStateDirectory(t *testing.T) {
	for _, fromEnv := range []bool{false, true} {
		t.Run(strconv.FormatBool(fromEnv), func(t *testing.T) {
			t.Chdir(t.TempDir())
			stateDir := "relative-state"
			want, err := filepath.Abs(stateDir)
			if err != nil {
				t.Fatal(err)
			}
			runDir := t.TempDir()
			args := []string{"--model", "openai/test", "--addr", "127.0.0.1:0", "--dir", t.TempDir(), "--run-dir", runDir}
			if fromEnv {
				t.Setenv("EVENER_STATE_DIR", stateDir)
			} else {
				args = append(args, "--state-dir", stateDir)
			}
			deps := defaultServeDeps()
			deps.newClient = func(string, io.Writer) (*llm.Client, func() error, error) {
				client := llm.NewClient()
				client.Register(serveLoggingAdapter{})
				return client, func() error { return nil }, nil
			}
			daemon := startServeTestDaemon(t, runDir, func() error { return runServeWithDeps(args, deps) })
			daemon.shutdown(t.Context())
			daemon.awaitExit(5 * time.Second)
			entry := daemon.entry
			if entry.StateDir != want {
				t.Fatalf("rendezvous stateDir=%q, want %q", entry.StateDir, want)
			}
			for _, suffix := range []string{".transcript.jsonl", ".api.jsonl"} {
				if _, err := os.Stat(filepath.Join(entry.StateDir, "sessions", entry.SessionID+suffix)); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestRunServeShutdownWaitsForInFlightInput(t *testing.T) {
	adapter := &shutdownBlockingAdapter{
		entered:   make(chan struct{}, 1),
		cancelled: make(chan struct{}, 1),
		release:   make(chan struct{}),
	}
	var releaseOnce sync.Once
	releaseAdapter := func() {
		releaseOnce.Do(func() {
			close(adapter.release)
		})
	}
	t.Cleanup(releaseAdapter)

	oldLoadClient := serveLoadClient
	serveLoadClient = func(string) (*llm.Client, error) {
		client := llm.NewClient()
		client.Register(adapter)
		return client, nil
	}
	t.Cleanup(func() {
		serveLoadClient = oldLoadClient
	})

	runDir := t.TempDir()
	args := []string{
		"--model", "openai/gpt-5.2",
		"--addr", "127.0.0.1:0",
		"--dir", t.TempDir(),
		"--state-dir", t.TempDir(),
		"--run-dir", runDir,
	}

	daemon := startServeTestDaemon(t, runDir, func() error { return runServe(args) })
	entry := daemon.entry
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client := daemon.dial(ctx, "serve-shutdown-test")
	defer client.Close()

	ref := appwire.Ref{SourceID: "local", ThreadID: entry.SessionID}.String()
	if _, err := client.ThreadRead(ctx, appwire.ThreadReadParams{Ref: ref, IncludeTurns: false, Subscribe: true}); err != nil {
		t.Fatalf("ThreadRead subscribe: %v", err)
	}
	closed := make(chan appwire.Notification, 1)
	go func() {
		for notification := range client.Notifications() {
			if notification.Method == appwire.NotifyThreadClosed {
				closed <- notification
				return
			}
		}
	}()
	if _, err := client.TurnStart(ctx, appwire.TurnStartParams{
		ClientMutationID:   "shutdown-in-flight",
		ExpectedInstanceID: entry.SessionID,
		Ref:                ref,
		Input:              []appwire.InputItem{{Type: "text", Text: "stay busy until shutdown"}},
	}); err != nil {
		t.Fatalf("TurnStart: %v", err)
	}

	select {
	case <-adapter.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("fake adapter was not called")
	}

	daemon.shutdown(context.Background())

	select {
	case <-adapter.cancelled:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight input was not cancelled by shutdown")
	}

	select {
	case err := <-daemon.done:
		t.Fatalf("runServe returned before in-flight input exited: %v", err)
	case <-time.After(250 * time.Millisecond):
	}

	releaseAdapter()

	daemon.awaitExit(5 * time.Second)
	select {
	case notification := <-closed:
		var params appwire.ThreadClosedParams
		if err := json.Unmarshal(notification.Params, &params); err != nil {
			t.Fatalf("decode thread/closed params: %v", err)
		}
		if params.Ref != ref || params.ThreadID != entry.SessionID {
			t.Fatalf("thread/closed params = %+v, want ref=%q threadId=%q", params, ref, entry.SessionID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("subscribed client did not receive thread/closed before serve shutdown")
	}
}

// waitForServeTestRendezvous waits for the serve process to write its
// rendezvous file and returns the ready entry. It uses filesystem
// notifications instead of sleep-polling so it responds immediately when the
// file appears. This is integration-test infrastructure: the server must
// start within 5 seconds.
func waitForServeTestRendezvous(t *testing.T, runDir string) rendezvous.Entry {
	t.Helper()
	return waitForServeTestRendezvousWithin(t, runDir, 5*time.Second, nil)
}

// waitForServeTestRendezvousWithin is waitForServeTestRendezvous with the
// startup ceiling named by the caller, for a serve that resumes a large
// transcript before it can register. A non-nil exited receives runServe's
// result; serve returning before it registers fails the wait at once instead
// of at the ceiling.
func waitForServeTestRendezvousWithin(t *testing.T, runDir string, within time.Duration, exited <-chan error) rendezvous.Entry {
	t.Helper()

	// Ensure the run directory exists before attaching the watcher.
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatalf("waitForServeTestRendezvousWithin: mkdir %s: %v", runDir, err)
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatalf("waitForServeTestRendezvousWithin: new watcher: %v", err)
	}
	defer watcher.Close()

	if err := watcher.Add(runDir); err != nil {
		t.Fatalf("waitForServeTestRendezvousWithin: watch %s: %v", runDir, err)
	}

	// findEntry scans the run dir for a ready rendezvous entry.
	findEntry := func() (rendezvous.Entry, bool) {
		entries, _ := rendezvous.List(runDir)
		for _, e := range entries {
			if e.Address != "" && e.SessionID != "" {
				return e, true
			}
		}
		return rendezvous.Entry{}, false
	}

	// Check once after installing the watcher to close the TOCTOU window: the
	// file may have been written between goroutine start and watcher.Add.
	if e, ok := findEntry(); ok {
		return e
	}

	deadline := time.After(within)
	for {
		select {
		case _, ok := <-watcher.Events:
			if !ok {
				t.Fatal("waitForServeTestRendezvousWithin: watcher closed unexpectedly")
			}
			if e, found := findEntry(); found {
				return e
			}
		case werr := <-watcher.Errors:
			t.Fatalf("waitForServeTestRendezvousWithin: watcher error: %v", werr)
		case err := <-exited:
			t.Fatalf("serve exited before registering: %v", err)
		case <-deadline:
			t.Fatalf("no rendezvous entry in %s after %s", runDir, within)
			return rendezvous.Entry{}
		}
	}
}

func TestServeClient_APILogWritesJSONL(t *testing.T) {
	stateDir := t.TempDir()
	called := make(chan struct{}, 1)

	oldLoadClient := serveLoadClient
	serveLoadClient = func(string) (*llm.Client, error) {
		client := llm.NewClient()
		client.Register(serveLoggingAdapter{called: called})
		return client, nil
	}
	t.Cleanup(func() {
		serveLoadClient = oldLoadClient
	})

	deps := defaultServeDeps()
	client, closeClient, err := deps.newClient(stateDir, nil)
	if err != nil {
		t.Fatalf("deps.newClient: %v", err)
	}
	defer func() {
		if closeErr := closeClient(); closeErr != nil {
			t.Errorf("closeClient: %v", closeErr)
		}
	}()
	_, closeAPILog, err := deps.attachAPILogger(client, stateDir, nil, true)
	if err != nil {
		t.Fatalf("deps.attachAPILogger: %v", err)
	}
	_, err = client.Complete(llm.WithAPILogContext(context.Background(), "serve-session"), llm.Request{
		Provider: "openai",
		Model:    "gpt-test",
		Messages: []llm.Message{llm.User("hi")},
	})
	if err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if err := closeAPILog(); err != nil {
		t.Fatalf("closeAPILog: %v", err)
	}

	path := filepath.Join(stateDir, "sessions", "serve-session.api.jsonl")
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open sessions/serve-session.api.jsonl: %v", err)
	}
	defer f.Close()
	decoder := apilog.NewDecoder(f, 1<<20)
	first, err := decoder.Next()
	if err != nil {
		t.Fatalf("decode attempt: %v", err)
	}
	attempt, ok := first.(apilog.APIAttemptRecord)
	if !ok || attempt.ProviderInstance != "openai" || attempt.RequestModel != "gpt-test" || attempt.Request.Model != "gpt-test" {
		t.Fatalf("canonical attempt = %+v", first)
	}
	second, err := decoder.Next()
	if err != nil {
		t.Fatalf("decode settlement: %v", err)
	}
	settlement, ok := second.(apilog.APIAttemptGroupSettlement)
	if !ok || settlement.AttemptGroupID != attempt.AttemptGroupID || settlement.FinalAttemptCount != 1 {
		t.Fatalf("canonical settlement = %+v", second)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "api.jsonl")); !os.IsNotExist(err) {
		t.Fatalf("frozen project-level api.jsonl was written (stat err=%v)", err)
	}
	select {
	case <-called:
	default:
		t.Fatal("fake adapter was not called")
	}
}

type serveLoggingAdapter struct {
	called chan<- struct{}
}

func (a serveLoggingAdapter) Name() string { return "openai" }

func (a serveLoggingAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	select {
	case a.called <- struct{}{}:
	default:
	}
	startedAt := time.Unix(1_700_000_000, 0).UTC()
	attempt := llm.BeginAPIAttempt(ctx, llm.APIAttemptMeta{
		ProviderInstance: req.Provider,
		RequestModel:     req.Model,
		Method:           http.MethodPost,
		Endpoint:         "https://example.test/v1/responses",
		RequestBody:      []byte(`{"input":"hi"}`),
		StartedAt:        startedAt,
	})
	resp := llm.Response{
		Provider: req.Provider,
		Model:    req.Model,
		Message:  llm.Assistant("ok"),
		Finish:   llm.FinishReason{Reason: llm.FinishReasonStop},
		Usage:    llm.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	}
	attempt.Complete(llm.APIAttemptResult{
		StatusCode:   http.StatusOK,
		ResponseBody: []byte(`{"output":"ok"}`),
		Response:     &resp,
		Outcome:      apilog.AttemptSuccess,
		FinishedAt:   startedAt.Add(time.Millisecond),
	})
	return resp, nil
}

func (a serveLoggingAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, io.EOF
}

type shutdownBlockingAdapter struct {
	entered   chan struct{}
	cancelled chan struct{}
	release   chan struct{}
}

func (a *shutdownBlockingAdapter) Name() string { return "openai" }

func (a *shutdownBlockingAdapter) Complete(ctx context.Context, req llm.Request) (llm.Response, error) {
	select {
	case a.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	select {
	case a.cancelled <- struct{}{}:
	default:
	}
	<-a.release
	return llm.Response{
		Provider: req.Provider,
		Model:    req.Model,
		Message:  llm.Assistant("ok"),
		Finish:   llm.FinishReason{Reason: llm.FinishReasonStop},
		Usage:    llm.Usage{InputTokens: 1, OutputTokens: 1, TotalTokens: 2},
	}, ctx.Err()
}

func (a *shutdownBlockingAdapter) Stream(context.Context, llm.Request) (llm.Stream, error) {
	return nil, llm.ErrStreamUnsupported
}

func TestAgentToServerDetailedStatus_Empty(t *testing.T) {
	got := agentToServerDetailedStatus(agent.DetailedStatus{})
	if len(got.Tools) != 0 {
		t.Errorf("Tools = %d, want 0", len(got.Tools))
	}
	if len(got.MCP) != 0 {
		t.Errorf("MCP = %d, want 0", len(got.MCP))
	}
	if len(got.Skills) != 0 {
		t.Errorf("Skills = %d, want 0", len(got.Skills))
	}
	if len(got.Plugins) != 0 {
		t.Errorf("Plugins = %d, want 0", len(got.Plugins))
	}
	if len(got.HookEvents) != 0 {
		t.Errorf("HookEvents = %d, want 0", len(got.HookEvents))
	}
	if len(got.Jobs) != 0 {
		t.Errorf("Jobs = %d, want 0", len(got.Jobs))
	}
	if len(got.Agents) != 0 {
		t.Errorf("Agents = %d, want 0", len(got.Agents))
	}
}

func TestAgentToServerDetailedStatus_PreservesPluginPresence(t *testing.T) {
	got := agentToServerDetailedStatus(agent.DetailedStatus{Plugins: []agent.PluginInfo{}})
	if got.Plugins == nil {
		t.Fatal("explicit empty Plugins became nil")
	}

	legacy := agentToServerDetailedStatus(agent.DetailedStatus{})
	if legacy.Plugins != nil {
		t.Fatalf("nil Plugins became non-nil: %#v", legacy.Plugins)
	}
}

func TestAgentToServerDetailedStatus_Partial(t *testing.T) {
	// Every field gets a distinct value so a transposed or dropped mapping
	// (e.g. SkillCount swapped with AgentCount, or Skills.Description dropped)
	// produces a detectable mismatch rather than silently passing.
	exitCode := 42
	ds := agent.DetailedStatus{
		Tools:      []agent.ToolInfo{{Name: "shell", Source: "core"}},
		MCP:        []mcpconfig.ServerInfo{{Name: "test-server", Tools: []string{"tool1", "tool2"}, Status: "degraded", Error: "boom"}},
		Skills:     []skill.SkillMeta{{Name: "test-skill", Description: "A test skill"}},
		Plugins:    []agent.PluginInfo{{Name: "test-plugin", Version: "1.0.0", SkillCount: 2, AgentCount: 3, HookCount: 4, MCPCount: 5}},
		HookEvents: []agent.HookEventStatus{{Event: plugin.HookPreToolUse, Count: 1}, {Event: plugin.HookPostToolUse, Count: 7}},
		Jobs:       []agent.JobStatusInfo{{JobID: "job1", JobType: "delegate", Status: "done", Reason: "finished", ExitCode: &exitCode, TranscriptRef: "ref1", OutputBytes: 100}},
		Agents:     []string{"explorer", "default"},
	}
	got := agentToServerDetailedStatus(ds)

	if len(got.Tools) != 1 {
		t.Fatalf("Tools = %v, want 1", got.Tools)
	}
	if got.Tools[0].Name != "shell" || got.Tools[0].Source != "core" {
		t.Errorf("Tools[0] = %+v, want {Name:shell Source:core}", got.Tools[0])
	}

	if len(got.MCP) != 1 {
		t.Fatalf("MCP = %v, want 1", got.MCP)
	}
	if got.MCP[0].Name != "test-server" {
		t.Errorf("MCP[0].Name = %q, want test-server", got.MCP[0].Name)
	}
	if len(got.MCP[0].Tools) != 2 || got.MCP[0].Tools[0] != "tool1" || got.MCP[0].Tools[1] != "tool2" {
		t.Errorf("MCP[0].Tools = %v, want [tool1 tool2]", got.MCP[0].Tools)
	}
	if got.MCP[0].Status != "degraded" {
		t.Errorf("MCP[0].Status = %q, want degraded", got.MCP[0].Status)
	}
	if got.MCP[0].Error != "boom" {
		t.Errorf("MCP[0].Error = %q, want boom", got.MCP[0].Error)
	}

	if len(got.Skills) != 1 {
		t.Fatalf("Skills = %v, want 1", got.Skills)
	}
	if got.Skills[0].Name != "test-skill" || got.Skills[0].Description != "A test skill" {
		t.Errorf("Skills[0] = %+v, want {Name:test-skill Description:A test skill}", got.Skills[0])
	}

	if len(got.Plugins) != 1 {
		t.Fatalf("Plugins = %v, want 1", got.Plugins)
	}
	p := got.Plugins[0]
	if p.Name != "test-plugin" || p.Version != "1.0.0" ||
		p.SkillCount != 2 || p.AgentCount != 3 || p.HookCount != 4 || p.MCPCount != 5 {
		t.Errorf("Plugins[0] = %+v, want {Name:test-plugin Version:1.0.0 SkillCount:2 AgentCount:3 HookCount:4 MCPCount:5}", p)
	}

	if len(got.HookEvents) != 2 {
		t.Fatalf("HookEvents = %d, want 2", len(got.HookEvents))
	}
	for _, he := range got.HookEvents {
		switch he.Event {
		case "PreToolUse":
			if he.Count != 1 {
				t.Errorf("HookEvents PreToolUse = %d, want 1", he.Count)
			}
		case "PostToolUse":
			if he.Count != 7 {
				t.Errorf("HookEvents PostToolUse = %d, want 7", he.Count)
			}
		}
	}

	if len(got.Jobs) != 1 {
		t.Fatalf("Jobs = %v, want 1", got.Jobs)
	}
	job := got.Jobs[0]
	if job.JobID != "job1" || job.JobType != "delegate" || job.Status != "done" ||
		job.Reason != "finished" || job.TranscriptRef != "ref1" || job.OutputBytes != 100 {
		t.Errorf("Jobs[0] = %+v, want job1/delegate/done/finished/ref1/100", job)
	}
	if job.ExitCode == nil || *job.ExitCode != 42 {
		t.Errorf("Jobs[0].ExitCode = %v, want 42", job.ExitCode)
	}

	if len(got.Agents) != 2 || got.Agents[0] != "explorer" || got.Agents[1] != "default" {
		t.Errorf("Agents = %v, want [explorer default]", got.Agents)
	}
}

// TestAgentToServerDetailedStatusCopiesRealSkillControls drives REAL
// discovery (skill.Discover over on-disk SKILL.md fixtures) through the
// daemon's agent-to-server conversion and proves the Stage 1 invocation
// controls, availability verdict, and allowed-tools metadata survive it.
// Skills are fixtures, not hand-set DTO fields: the controls under assertion
// are parsed from the frontmatter on disk.
func TestAgentToServerDetailedStatusCopiesRealSkillControls(t *testing.T) {
	skillsDir := t.TempDir()
	writeSkillFixture := func(dir, frontmatter string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(skillsDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		body := "---\n" + frontmatter + "\n---\n\nbody text\n"
		if err := os.WriteFile(filepath.Join(skillsDir, dir, "SKILL.md"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeSkillFixture("clean", "name: clean\ndescription: a plain user skill\nallowed-tools:\n  - read_file\n  - grep")
	writeSkillFixture("hidden", "name: hidden\ndescription: hidden from the model\ndisable-model-invocation: true")
	writeSkillFixture("private", "name: private\ndescription: not user invocable\nuser-invocable: false")
	writeSkillFixture("broken", "name: broken")

	catalog := skill.Discover(execenv.NewLocalExecutionEnvironment(t.TempDir()), skill.DiscoverOptions{
		ExtraDirs: []string{skillsDir},
	})

	// Mirror agent.(*Session).DetailedStatus (agent/status.go): the
	// inspection catalog carries every winner with its controls, and Skills
	// is its user-advertisement view.
	agentStatus := agent.DetailedStatus{SkillCatalog: catalog.InspectionEntries()}
	for _, descriptor := range agentStatus.SkillCatalog {
		if descriptor.Unavailable || !descriptor.Controls.UserInvocable {
			continue
		}
		meta := descriptor.Meta
		meta.Name, meta.Dir, meta.SkillFile = descriptor.CatalogName, "", ""
		agentStatus.Skills = append(agentStatus.Skills, meta)
	}

	got := agentToServerDetailedStatus(agentStatus)

	byName := map[string]server.SkillInfo{}
	for _, s := range got.Skills {
		byName[s.Name] = s
	}
	clean, ok := byName["clean"]
	if !ok {
		t.Fatalf("clean skill missing from advertised list: %+v", got.Skills)
	}
	if !clean.UserInvocable || !clean.Available || clean.DisableModelInvocation ||
		!reflect.DeepEqual(clean.AllowedTools, []string{"read_file", "grep"}) {
		t.Fatalf("clean skill controls = %+v, want user-invocable available with [read_file grep]", clean)
	}
	hidden, ok := byName["hidden"]
	if !ok {
		t.Fatalf("hidden skill missing from advertised list: %+v", got.Skills)
	}
	// disable-model-invocation hides the skill from the MODEL's advertisement
	// but not from user completion, so the wire must carry its real flag.
	if !hidden.DisableModelInvocation || !hidden.UserInvocable || !hidden.Available {
		t.Fatalf("hidden skill controls = %+v, want disable-model-invocation with user-invocable available", hidden)
	}
	// The completion predicate (Available && UserInvocable) keeps the
	// user-invocable skills and excludes the unavailable and not-user-invocable
	// ones, which real discovery never lists in the user view. Evener's
	// bundled skills are always part of the real catalog, so the kept set is
	// asserted by membership, not by exact equality.
	var kept []string
	for _, s := range got.Skills {
		if s.Available && s.UserInvocable {
			kept = append(kept, s.Name)
		}
	}
	if !slices.Contains(kept, "clean") || !slices.Contains(kept, "hidden") {
		t.Fatalf("completion predicate kept = %v, want clean and hidden", kept)
	}
	if _, listed := byName["broken"]; listed {
		t.Fatal("unavailable skill was advertised")
	}
	if _, listed := byName["private"]; listed {
		t.Fatal("not-user-invocable skill was advertised")
	}
}

func TestAgentToServerDetailedStatus_Exhaustion(t *testing.T) {
	resumable := true
	got := agentToServerDetailedStatus(agent.DetailedStatus{Jobs: []agent.JobStatusInfo{{
		JobID:            "job_exhausted",
		JobType:          "delegate",
		Status:           "exhausted",
		Reason:           "tool_round_budget_exhausted",
		ExhaustionBudget: "max_tool_rounds_per_input",
		ExhaustionLimit:  1,
		Resumable:        &resumable,
	}}})
	if len(got.Jobs) != 1 {
		t.Fatalf("jobs = %+v, want one exhausted job", got.Jobs)
	}
	job := got.Jobs[0]
	if job.Status != "exhausted" || job.Reason != "tool_round_budget_exhausted" ||
		job.ExhaustionBudget != "max_tool_rounds_per_input" || job.ExhaustionLimit != 1 ||
		job.Resumable == nil || !*job.Resumable {
		t.Fatalf("job = %+v", job)
	}
	raw, err := json.Marshal(job)
	if err != nil {
		t.Fatalf("marshal server job status: %v", err)
	}
	encoded := string(raw)
	if !strings.Contains(encoded, `"exhaustion_budget":"max_tool_rounds_per_input"`) || !strings.Contains(encoded, `"exhaustion_limit":1`) {
		t.Fatalf("server diagnostic JSON = %s", encoded)
	}
	if strings.Contains(encoded, "exhaustionBudget") || strings.Contains(encoded, "exhaustionLimit") {
		t.Fatalf("server diagnostic used AppWire camelCase: %s", encoded)
	}
}

// TestEvenerUsageFromLLM maps llm.Usage onto the status row's
// *appwire.EvenerUsage: all-zero totals map to nil, every nonzero field maps
// across (including CacheReadTokens dereferencing its *int pointer), and a
// nonzero cache-read alone still returns the usage.
func TestEvenerUsageFromLLM(t *testing.T) {
	cacheRead5, cacheRead7 := 5, 7
	for _, tc := range []struct {
		name  string
		usage llm.Usage
		want  *appwire.EvenerUsage
	}{
		{name: "zero totals map to nil", usage: llm.Usage{}, want: nil},
		{name: "maps every total", usage: llm.Usage{
			InputTokens:     10,
			OutputTokens:    20,
			TotalTokens:     30,
			CacheReadTokens: &cacheRead5,
		}, want: &appwire.EvenerUsage{InputTokens: 10, OutputTokens: 20, CacheReadTokens: 5, TotalTokens: 30}},
		{name: "cache read alone still returns usage", usage: llm.Usage{CacheReadTokens: &cacheRead7}, want: &appwire.EvenerUsage{CacheReadTokens: 7}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := evenerUsageFromLLM(tc.usage)
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Fatalf("evenerUsageFromLLM(%+v) = %+v, want %+v", tc.usage, got, tc.want)
			}
		})
	}
}

func TestRunServe_ResumeNonexistent(t *testing.T) {
	oldLoadClient := serveLoadClient
	serveLoadClient = func(string) (*llm.Client, error) {
		client := llm.NewClient()
		client.Register(serveLoggingAdapter{})
		return client, nil
	}
	t.Cleanup(func() { serveLoadClient = oldLoadClient })

	err := runServe([]string{
		"--model", "openai/gpt-test",
		"--resume", "NONEXISTENT",
		"--dir", t.TempDir(),
		"--state-dir", t.TempDir(),
	})
	if err == nil {
		t.Fatal("expected error for nonexistent resume session")
	}
	if !strings.Contains(err.Error(), "NONEXISTENT") {
		t.Fatalf("error = %v, want to mention NONEXISTENT", err)
	}
}

func TestServeResumeRunningReservesBeforeRestore(t *testing.T) {
	adapter := &scriptedProvider{name: "openai"}
	installServeScriptedProvider(t, adapter)
	tests := []struct {
		name string
		flag func(string) []string
	}{
		{name: "resume", flag: func(id string) []string { return []string{"--resume", id} }},
		{name: "resume-last", flag: func(string) []string { return []string{"--resume-last"} }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stateDir := t.TempDir()
			const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
			meta := schema.SessionMeta{
				ID: sessionID, ProfileID: "openai", Model: "gpt-test",
				CreatedAt: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(2, 0).UTC(),
			}
			if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
				t.Fatalf("SaveSessionMeta: %v", err)
			}
			sessionsDir := filepath.Join(stateDir, "sessions")
			transcriptPath := filepath.Join(sessionsDir, sessionID+".transcript.jsonl")
			if err := os.WriteFile(transcriptPath, []byte("transcript sentinel\n"), 0o600); err != nil {
				t.Fatalf("write transcript sentinel: %v", err)
			}
			jobsDir := filepath.Join(sessionsDir, sessionID)
			if err := os.Mkdir(jobsDir, 0o700); err != nil {
				t.Fatalf("mkdir jobs: %v", err)
			}
			jobsPath := filepath.Join(jobsDir, "jobs.jsonl")
			if err := os.WriteFile(jobsPath, []byte("jobs sentinel\n"), 0o600); err != nil {
				t.Fatalf("write jobs sentinel: %v", err)
			}
			apiPath := filepath.Join(sessionsDir, sessionID+".api.jsonl")
			owner, err := llm.NewAPILogger(apiPath)
			if err != nil {
				t.Fatalf("NewAPILogger owner: %v", err)
			}
			before := readResumeArtifacts(t, stateDir, sessionID, transcriptPath, jobsPath, apiPath)

			restoreCalled := false
			deps := defaultServeDeps()
			deps.ensureConfigDirs = func() error { return nil }
			deps.seedMarketplaces = func(context.Context) error { return nil }
			deps.restoreSession = func(*llm.Client, *provider.Profile, execenv.ExecutionEnvironment, schema.SessionMeta, agent.RestoreSessionConfig) (*agent.Session, error) {
				restoreCalled = true
				return nil, errors.New("restore reached")
			}
			args := []string{"--dir", stateDir, "--state-dir", stateDir, "--run-dir", t.TempDir()}
			args = append(args, tt.flag(sessionID)...)
			serveErr := runServeWithDeps(args, deps)
			if closeErr := owner.Close(); closeErr != nil {
				t.Fatalf("owner Close: %v", closeErr)
			}
			if !errors.Is(serveErr, llm.ErrAPILogTargetLocked) {
				t.Fatalf("serve error = %v, want the live-session refusal", serveErr)
			}
			if restoreCalled {
				t.Fatal("RestoreSessionFromMetaWithConfig was called before API-log ownership")
			}
			if got := len(adapter.Requests()); got != 0 {
				t.Fatalf("provider requests = %d, want 0", got)
			}
			after := readResumeArtifacts(t, stateDir, sessionID, transcriptPath, jobsPath, apiPath)
			if !equalResumeArtifacts(before, after) {
				t.Fatalf("resume lock conflict mutated session artifacts:\n before=%q\n  after=%q", before, after)
			}
		})
	}
}

// Resolving plugins can wait on the plugin store lock, so the wait has to be
// one an interrupt ends. That means the signal-derived context exists before
// plugin resolution rather than after it, when the daemon starts listening.
func TestServeResolvesPluginsOnTheSignalContext(t *testing.T) {
	deps := defaultServeDeps()
	var stopSignals context.CancelFunc
	deps.notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
		next, stop := context.WithCancel(ctx)
		stopSignals = stop
		return next, stop
	}
	var resolveCtx context.Context
	deps.resolvePlugins = func(ctx context.Context, _ []string, _ *[]string) (plugins.LaunchPluginResolution, error) {
		resolveCtx = ctx
		return plugins.LaunchPluginResolution{SelectionErrors: []plugins.PluginSelectionError{{Name: "missing-plugin", Reason: "no valid plugin candidate"}}}, nil
	}
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }

	err := runServeWithDeps([]string{"--enabled-plugins=missing-plugin"}, deps)
	if !errors.Is(err, plugins.ErrSelectionUnavailable) {
		t.Fatalf("serve error = %v, want the selection error that stops this startup", err)
	}
	if resolveCtx == nil {
		t.Fatal("plugin resolution never ran")
	}
	if stopSignals == nil {
		t.Fatal("the interrupt handler was not installed before plugin resolution")
	}
	stopSignals()
	if resolveCtx.Err() == nil {
		t.Error("plugin resolution ran on a context an interrupt cannot reach")
	}
}

// An interrupt that arrives during startup ends the startup. The steps between
// resolving plugins and binding the listener are the slow ones — seeding
// marketplaces takes the same store lock a plugin install holds, probing the
// login shell PATH and provisioning the sandbox run subprocesses — and
// net.ListenConfig.Listen on a literal address binds happily with a cancelled
// context, so without an explicit read of the context the daemon finishes
// startup, binds, shuts down again and exits 0 with nothing said.
func TestServeStopsStartupOnAnInterrupt(t *testing.T) {
	tests := []struct {
		name string
		// step names the gate the interrupt has to trip, so each arm proves
		// its own gate rather than being caught by a later one.
		step startupStep
		arm  func(t *testing.T, deps *serveDeps, interrupt func())
	}{
		{
			name: "seeding marketplaces",
			step: stepSeedingMarketplaces,
			arm: func(t *testing.T, deps *serveDeps, interrupt func()) {
				var seedCtx context.Context
				deps.seedMarketplaces = func(ctx context.Context) error {
					interrupt()
					seedCtx = ctx
					return nil
				}
				t.Cleanup(func() {
					if seedCtx == nil || seedCtx.Err() == nil {
						t.Errorf("seeding ran on %v, want the context an interrupt cancels", seedCtx)
					}
				})
			},
		},
		{
			name: "probing the login shell PATH",
			step: stepProbingLoginShellPath,
			arm: func(_ *testing.T, deps *serveDeps, interrupt func()) {
				// The probe takes no context, so an interrupt during it (or
				// during the profile work just before it) is only noticed by
				// the gate that follows it.
				applyCheap := deps.applyCheap
				deps.applyCheap = func(profile *provider.Profile, cheap string, client *llm.Client) (*provider.Profile, error) {
					interrupt()
					return applyCheap(profile, cheap, client)
				}
			},
		},
		{
			name: "provisioning the sandbox",
			step: stepProvisioningSandbox,
			arm: func(t *testing.T, deps *serveDeps, interrupt func()) {
				provisionServeScratchThatMustBeDisposed(t, deps, interrupt)
			},
		},
		{
			name: "creating the session",
			step: stepCreatingSession,
			arm: func(t *testing.T, deps *serveDeps, interrupt func()) {
				var sess *agent.Session
				newSession := deps.newSession
				deps.newSession = func(client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
					created, err := newSession(client, profile, env, cfg)
					sess = created
					interrupt()
					return created, err
				}
				// The session is live by the time this gate reads the context,
				// so ending the startup has to take it down: a returned-from
				// startup that leaves a session running leaks its environment
				// and its child processes.
				t.Cleanup(func() {
					if sess == nil {
						t.Error("the session was never created")
						return
					}
					if state := sess.State(); state != agent.SessionClosed {
						t.Errorf("session state = %v, want %v after the startup ended", state, agent.SessionClosed)
					}
				})
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
			deps := defaultServeDeps()
			var stopSignals context.CancelFunc
			deps.notifyContext = func(ctx context.Context, _ ...os.Signal) (context.Context, context.CancelFunc) {
				next, stop := context.WithCancel(ctx)
				stopSignals = stop
				return next, stop
			}
			deps.ensureConfigDirs = func() error { return nil }
			deps.seedMarketplaces = func(context.Context) error { return nil }
			listened := false
			deps.listen = func(context.Context, string, string) (net.Listener, error) {
				listened = true
				return nil, errors.New("a listener was bound after the interrupt")
			}
			tt.arm(t, &deps, func() { stopSignals() })

			err := runServeWithDeps([]string{
				"--model", "openai/gpt-test", "--dir", t.TempDir(), "--state-dir", t.TempDir(),
			}, deps)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("serve error = %v, want the interrupt that ended startup", err)
			}
			if interrupted, ok := errors.AsType[*startupInterruptedError](err); !ok || interrupted.step != tt.step {
				t.Errorf("serve error = %v, want an interrupt at %q", err, tt.step)
			}
			if listened {
				t.Error("bound a listener for a startup an interrupt had already ended")
			}
		})
	}
}

// launchScratchThatMustBeDisposed gives env the owned session scratch a
// sandboxed startup provisions — a write-blocked off policy takes that path
// without needing a kernel backend this host may not have — and holds the
// startup to disposing of it. Nothing releases the directory or the flock
// lease under it until a session owns the environment and its Close does, so
// every way out before that hand-off owes them.
func launchScratchThatMustBeDisposed(t *testing.T, env *execenv.LocalExecutionEnvironment) error {
	t.Helper()
	if err := env.EnableSandbox(&sandbox.ResolvedPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}); err != nil {
		return err
	}
	scratch := env.SessionScratchDir()
	// Registered before the assertion so it runs after it: a failing test must
	// not leave the scratch behind either.
	t.Cleanup(env.DisposeSandboxScratch)
	t.Cleanup(func() {
		if scratch == "" {
			t.Error("provisioning left no session scratch to dispose")
			return
		}
		if _, err := os.Stat(scratch); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("session scratch %s survived the abandoned startup: stat err = %v", scratch, err)
		}
	})
	return nil
}

// provisionServeScratchThatMustBeDisposed is launchScratchThatMustBeDisposed as
// a startup's sandbox-provisioning step, running then once the scratch is in
// place.
func provisionServeScratchThatMustBeDisposed(t *testing.T, deps *serveDeps, then func()) {
	t.Helper()
	deps.provisionSandbox = func(env *execenv.LocalExecutionEnvironment, _ *agent.SessionConfig, _ string) error {
		if err := launchScratchThatMustBeDisposed(t, env); err != nil {
			return err
		}
		then()
		return nil
	}
}

// TestServeDisposesTheSandboxScratchOnFailedStartup covers the starts that
// provision the session's sandbox scratch and then fail before a session can
// own it: the startup that provisioned the scratch owes its disposal.
func TestServeDisposesTheSandboxScratchOnFailedStartup(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(t *testing.T, deps *serveDeps) []string
		wantErr   error
	}{
		{
			name: "no session created",
			configure: func(t *testing.T, deps *serveDeps) []string {
				provisionServeScratchThatMustBeDisposed(t, deps, func() {})
				deps.newSession = func(*llm.Client, *provider.Profile, execenv.ExecutionEnvironment, agent.SessionConfig) (*agent.Session, error) {
					return nil, errNoSessionToday
				}
				return []string{
					"--model", "openai/gpt-test", "--dir", t.TempDir(), "--state-dir", t.TempDir(),
				}
			},
			wantErr: errNoSessionToday,
		},
		{
			name: "restore fails after provisioning",
			configure: func(t *testing.T, deps *serveDeps) []string {
				stateDir := t.TempDir()
				const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
				if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
					ID: sessionID, ProfileID: "openai", Model: "gpt-test",
					CreatedAt: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(2, 0).UTC(),
				}); err != nil {
					t.Fatalf("SaveSessionMeta: %v", err)
				}
				deps.restoreSession = func(_ *llm.Client, _ *provider.Profile, env execenv.ExecutionEnvironment, _ schema.SessionMeta, _ agent.RestoreSessionConfig) (*agent.Session, error) {
					local, ok := env.(*execenv.LocalExecutionEnvironment)
					if !ok {
						t.Fatalf("restore got a %T, want the local environment serve built", env)
					}
					if err := launchScratchThatMustBeDisposed(t, local); err != nil {
						return nil, err
					}
					return nil, errRestoreFailedAfterProvisioning
				}
				return []string{
					"--resume", sessionID, "--dir", stateDir, "--state-dir", stateDir, "--run-dir", t.TempDir(),
				}
			},
			wantErr: errRestoreFailedAfterProvisioning,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
			deps := defaultServeDeps()
			deps.ensureConfigDirs = func() error { return nil }
			deps.seedMarketplaces = func(context.Context) error { return nil }
			args := tc.configure(t, &deps)
			deps.listen = func(context.Context, string, string) (net.Listener, error) {
				t.Error("bound a listener for a startup that has no session")
				return nil, errors.New("a listener was bound without a session")
			}

			err := runServeWithDeps(args, deps)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("serve error = %v, want %v", err, tc.wantErr)
			}
		})
	}
}

// A hub hands every session it spawns the hub's own concrete AGENTS.md path,
// the way it hands over the plugin root, so a per-launch XDG_CONFIG_HOME
// override cannot make Settings and the session read different files.
func TestServeAgentsDocFlagReachesTheSessionConfig(t *testing.T) {
	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	wantPath := filepath.Join(t.TempDir(), "AGENTS.md")
	got := ""
	deps.newSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		got = cfg.AgentsDocPath
		return nil, errNoSessionToday
	}

	err := runServeWithDeps([]string{
		"--model", "openai/gpt-test", "--dir", t.TempDir(), "--state-dir", t.TempDir(),
		"--agents-doc", wantPath,
	}, deps)
	if !errors.Is(err, errNoSessionToday) {
		t.Fatalf("serve error = %v, want the session-creation failure", err)
	}
	if got != wantPath {
		t.Fatalf("SessionConfig.AgentsDocPath = %q, want %q", got, wantPath)
	}
}

// TestServeMaxSubagentDepthFlagReachesTheSessionConfig pins the serve flag
// boundary: the parser's -1 leaves the default in place, an explicit 0 becomes
// the config's disable choice, and a positive value becomes the depth.
func TestServeMaxSubagentDepthFlagReachesTheSessionConfig(t *testing.T) {
	for _, tc := range []struct {
		name         string
		args         []string
		wantDepth    int
		wantDisabled bool
	}{
		{"unset leaves the default", nil, 0, false},
		{"zero disables", []string{"--max-subagent-depth", "0"}, 0, true},
		{"positive sets the depth", []string{"--max-subagent-depth", "3"}, 3, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
			deps := defaultServeDeps()
			deps.ensureConfigDirs = func() error { return nil }
			deps.seedMarketplaces = func(context.Context) error { return nil }
			var got agent.SessionConfig
			deps.newSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
				got = cfg
				return nil, errNoSessionToday
			}

			args := []string{"--model", "openai/gpt-test", "--dir", t.TempDir(), "--state-dir", t.TempDir()}
			args = append(args, tc.args...)
			if err := runServeWithDeps(args, deps); !errors.Is(err, errNoSessionToday) {
				t.Fatalf("serve error = %v, want the session-creation failure", err)
			}
			if got.MaxSubagentDepth != tc.wantDepth || got.DisableSubagents != tc.wantDisabled {
				t.Fatalf("SessionConfig = depth %d disabled %v, want depth %d disabled %v", got.MaxSubagentDepth, got.DisableSubagents, tc.wantDepth, tc.wantDisabled)
			}
		})
	}
}

// TestServeCompactAtPercentFlagReachesTheSessionConfig pins the flag boundary:
// an unset flag leaves the session default, a value in range becomes the
// config's trigger, and a value out of range stops the launch before a
// session is built.
func TestServeCompactAtPercentFlagReachesTheSessionConfig(t *testing.T) {
	for _, tc := range []struct {
		name    string
		args    []string
		want    int
		refused bool
	}{
		{"unset leaves the default", nil, 0, false},
		{"in range", []string{"--compact-at-percent", "75"}, 75, false},
		{"below the floor", []string{"--compact-at-percent", "5"}, 0, true},
		{"above the window", []string{"--compact-at-percent", "101"}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
			deps := defaultServeDeps()
			deps.ensureConfigDirs = func() error { return nil }
			deps.seedMarketplaces = func(context.Context) error { return nil }
			built := false
			var got agent.SessionConfig
			deps.newSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
				built = true
				got = cfg
				return nil, errNoSessionToday
			}

			args := []string{"--model", "openai/gpt-test", "--dir", t.TempDir(), "--state-dir", t.TempDir()}
			args = append(args, tc.args...)
			err := runServeWithDeps(args, deps)
			if tc.refused {
				if err == nil || errors.Is(err, errNoSessionToday) || built {
					t.Fatalf("serve error = %v (session built: %v), want a refusal before any session", err, built)
				}
				return
			}
			if !errors.Is(err, errNoSessionToday) {
				t.Fatalf("serve error = %v, want the session-creation failure", err)
			}
			if got.CompactAtPercent != tc.want {
				t.Fatalf("SessionConfig.CompactAtPercent = %d, want %d", got.CompactAtPercent, tc.want)
			}
		})
	}
}

// TestServeFreshSessionConfigFlagsReachTheSessionConfig covers the flag
// boundaries for fresh-session configuration: --agents-doc supplies the
// AgentsDocPath, --max-subagent-depth maps the parser's -1, 0 and positive
// values onto the depth and disable choice, and --compact-at-percent accepts a
// value in range while refusing values outside it before a session is built.
func TestServeFreshSessionConfigFlagsReachTheSessionConfig(t *testing.T) {
	type flagCase struct {
		name  string
		args  []string
		check func(t *testing.T, err error, got agent.SessionConfig, built bool)
	}
	for _, tc := range []struct {
		name  string
		cases func(*testing.T) []flagCase
	}{
		{
			name: "agents doc flag reaches the session config",
			cases: func(t *testing.T) []flagCase {
				wantPath := filepath.Join(t.TempDir(), "AGENTS.md")
				flagPath := filepath.Join(filepath.Dir(wantPath), filepath.Base(wantPath))
				return []flagCase{{
					args: []string{"--agents-doc", flagPath},
					check: func(t *testing.T, err error, got agent.SessionConfig, _ bool) {
						if !errors.Is(err, errNoSessionToday) {
							t.Fatalf("serve error = %v, want the session-creation failure", err)
						}
						if got.AgentsDocPath != wantPath {
							t.Fatalf("SessionConfig.AgentsDocPath = %q, want %q", got.AgentsDocPath, wantPath)
						}
					},
				}}
			},
		},
		{
			name: "max subagent depth flag reaches the session config",
			cases: func(*testing.T) []flagCase {
				check := func(wantDepth int, wantDisabled bool) func(*testing.T, error, agent.SessionConfig, bool) {
					return func(t *testing.T, err error, got agent.SessionConfig, _ bool) {
						if !errors.Is(err, errNoSessionToday) {
							t.Fatalf("serve error = %v, want the session-creation failure", err)
						}
						if got.MaxSubagentDepth != wantDepth || got.DisableSubagents != wantDisabled {
							t.Fatalf("SessionConfig = depth %d disabled %v, want depth %d disabled %v", got.MaxSubagentDepth, got.DisableSubagents, wantDepth, wantDisabled)
						}
					}
				}
				return []flagCase{
					{name: "unset leaves the default", check: check(0, false)},
					{name: "zero disables", args: []string{"--max-subagent-depth", "0"}, check: check(0, true)},
					{name: "positive sets the depth", args: []string{"--max-subagent-depth", "3"}, check: check(3, false)},
				}
			},
		},
		{
			name: "compact at percent flag reaches the session config",
			cases: func(*testing.T) []flagCase {
				check := func(want int, refused bool) func(*testing.T, error, agent.SessionConfig, bool) {
					return func(t *testing.T, err error, got agent.SessionConfig, built bool) {
						if refused {
							if err == nil || errors.Is(err, errNoSessionToday) || built {
								t.Fatalf("serve error = %v (session built: %v), want a refusal before any session", err, built)
							}
							return
						}
						if !errors.Is(err, errNoSessionToday) {
							t.Fatalf("serve error = %v, want the session-creation failure", err)
						}
						if got.CompactAtPercent != want {
							t.Fatalf("SessionConfig.CompactAtPercent = %d, want %d", got.CompactAtPercent, want)
						}
					}
				}
				return []flagCase{
					{name: "unset leaves the default", check: check(0, false)},
					{name: "in range", args: []string{"--compact-at-percent", "75"}, check: check(75, false)},
					{name: "below the floor", args: []string{"--compact-at-percent", "5"}, check: check(0, true)},
					{name: "above the window", args: []string{"--compact-at-percent", "101"}, check: check(0, true)},
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, c := range tc.cases(t) {
				run := func(t *testing.T) {
					installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
					deps := defaultServeDeps()
					deps.ensureConfigDirs = func() error { return nil }
					deps.seedMarketplaces = func(context.Context) error { return nil }
					built := false
					var got agent.SessionConfig
					deps.newSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
						built = true
						got = cfg
						return nil, errNoSessionToday
					}
					args := []string{"--model", "openai/gpt-test", "--dir", t.TempDir(), "--state-dir", t.TempDir()}
					args = append(args, c.args...)
					err := runServeWithDeps(args, deps)
					c.check(t, err, got, built)
				}
				if c.name == "" {
					run(t)
				} else {
					t.Run(c.name, run)
				}
			}
		})
	}
}

func TestServePreloadToolFlagReachesTheSessionConfig(t *testing.T) {
	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	var got agent.SessionConfig
	deps.newSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		got = cfg
		return nil, errNoSessionToday
	}

	args := []string{
		"--model", "openai/gpt-test",
		"--dir", t.TempDir(),
		"--state-dir", t.TempDir(),
		"--preload-tool", "manage_worktree",
		"--preload-tool", "task_list",
	}
	if err := runServeWithDeps(args, deps); !errors.Is(err, errNoSessionToday) {
		t.Fatalf("serve error = %v, want session-creation sentinel", err)
	}
	if len(got.PreloadTools) != 2 || got.PreloadTools[0] != "manage_worktree" || got.PreloadTools[1] != "task_list" {
		t.Fatalf("SessionConfig.PreloadTools = %v, want [manage_worktree task_list]", got.PreloadTools)
	}

	stateDir := t.TempDir()
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID: sessionID, ProfileID: "openai", Model: "gpt-test",
		CreatedAt: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(2, 0).UTC(),
	}); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	var gotRestore []string
	deps.restoreSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, _ schema.SessionMeta, restoreCfg agent.RestoreSessionConfig) (*agent.Session, error) {
		gotRestore = restoreCfg.PreloadTools
		return nil, errNoSessionToday
	}
	if err := runServeWithDeps([]string{
		"--resume", sessionID, "--dir", stateDir, "--state-dir", stateDir, "--run-dir", t.TempDir(),
		"--preload-tool", "manage_worktree",
	}, deps); !errors.Is(err, errNoSessionToday) {
		t.Fatalf("serve resume error = %v, want session-creation sentinel", err)
	}
	if len(gotRestore) != 1 || gotRestore[0] != "manage_worktree" {
		t.Fatalf("RestoreSessionConfig.PreloadTools = %v, want [manage_worktree]", gotRestore)
	}
}

// A resume takes the flag too: the hub passes --agents-doc on every resume it
// spawns (buildResumeArgs), and the restore has to prefer it over the path
// frozen in the snapshot, which a pre-feature session never had and a moved
// hub no longer uses.
func TestServeAgentsDocFlagReachesTheRestoredSessionConfig(t *testing.T) {
	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
	stateDir := t.TempDir()
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID: sessionID, ProfileID: "openai", Model: "gpt-test",
		CreatedAt: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(2, 0).UTC(),
	}); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	wantPath := filepath.Join(t.TempDir(), "AGENTS.md")
	got := ""
	deps.restoreSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, _ schema.SessionMeta, restoreCfg agent.RestoreSessionConfig) (*agent.Session, error) {
		got = restoreCfg.AgentsDocPath
		return nil, errNoSessionToday
	}

	err := runServeWithDeps([]string{
		"--resume", sessionID, "--dir", stateDir, "--state-dir", stateDir, "--run-dir", t.TempDir(),
		"--agents-doc", wantPath,
	}, deps)
	if !errors.Is(err, errNoSessionToday) {
		t.Fatalf("serve error = %v, want the restore failure", err)
	}
	if got != wantPath {
		t.Fatalf("RestoreSessionConfig.AgentsDocPath = %q, want %q", got, wantPath)
	}
}

// TestRunServeRetriesBlockedRendezvousRemoval proves the exiting daemon does
// not leave its rendezvous entry behind after a removal that failed once.
//
// Registration.Remove deliberately stays retryable after a failure -- it keeps
// the entry registered so a later attempt can finish the job -- and shutdown
// spending exactly one attempt, with the error discarded, made that dead code.
// What is left behind is a PID artifact that discovery reads as a live daemon,
// at a PID the OS is free to hand to something else.
//
// The blocker is the real refusal: the artifact path replaced by a non-empty
// directory, which os.Remove will not take. It is cleared from inside the retry
// pause, so the removal is performed by the retry rather than by a test racing
// a timer.
func TestRunServeRetriesBlockedRendezvousRemoval(t *testing.T) {
	runDir := t.TempDir()
	artifact := filepath.Join(runDir, strconv.Itoa(os.Getpid())+".json")
	blocker := filepath.Join(artifact, "blocker")

	deps := defaultServeDeps()
	deps.newClient = func(string, io.Writer) (*llm.Client, func() error, error) {
		client := llm.NewClient()
		client.Register(serveLoggingAdapter{})
		return client, func() error { return nil }, nil
	}
	pauses := 0
	deps.rendezvousRetryPause = func() <-chan time.Time {
		pauses++
		if pauses == 1 {
			if err := os.Remove(blocker); err != nil {
				t.Errorf("clear rendezvous blocker: %v", err)
			}
		}
		elapsed := make(chan time.Time, 1)
		elapsed <- time.Now()
		return elapsed
	}

	args := []string{
		"--model", "openai/test",
		"--addr", "127.0.0.1:0",
		"--dir", t.TempDir(),
		"--state-dir", t.TempDir(),
		"--run-dir", runDir,
	}
	daemon := startServeTestDaemon(t, runDir, func() error { return runServeWithDeps(args, deps) })
	if err := os.Remove(artifact); err != nil {
		t.Fatalf("take the rendezvous artifact: %v", err)
	}
	if err := os.Mkdir(artifact, 0o700); err != nil {
		t.Fatalf("replace the rendezvous artifact with a directory: %v", err)
	}
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write the blocker: %v", err)
	}
	daemon.shutdown(t.Context())
	if err := <-daemon.done; err != nil {
		t.Fatalf("runServeWithDeps: %v", err)
	}

	if pauses == 0 {
		t.Fatal("shutdown never retried the blocked rendezvous removal")
	}
	if _, err := os.Stat(artifact); !os.IsNotExist(err) {
		t.Fatalf("shutdown left a stale rendezvous artifact behind: stat err=%v", err)
	}
}

// TestRemoveRendezvousAtShutdownReportsAnExhaustedBudget covers the other arm:
// a removal that fails every attempt is named rather than discarded, and it is
// bounded -- an exiting daemon does not retry forever over a directory that is
// never going to let go.
func TestRemoveRendezvousAtShutdownReportsAnExhaustedBudget(t *testing.T) {
	wantErr := errors.New("remove rendezvous file: device busy")
	attempts, pauses := 0, 0
	var reported error
	reports := 0
	removeRendezvousAtShutdown(
		func() error { attempts++; return wantErr },
		func() <-chan time.Time {
			pauses++
			elapsed := make(chan time.Time, 1)
			elapsed <- time.Now()
			return elapsed
		},
		func(err error) { reports++; reported = err },
	)
	if attempts != rendezvousRemovalAttempts {
		t.Fatalf("removal attempts = %d, want %d", attempts, rendezvousRemovalAttempts)
	}
	if pauses != rendezvousRemovalAttempts-1 {
		t.Fatalf("retry pauses = %d, want %d: the last attempt must not pause before giving up", pauses, rendezvousRemovalAttempts-1)
	}
	if reports != 1 || !errors.Is(reported, wantErr) {
		t.Fatalf("reports = %d with err = %v, want exactly one carrying %v", reports, reported, wantErr)
	}
}

// TestServeSessionLifetimeEndsWhenShutdownStarts pins what the daemon's
// session tree is allowed to outlive. Shutdown waits for the input loop before
// it closes the session, and work that runs synchronously on that loop -- a
// Notification hook is the one that can run for its own timeout -- is reached
// by nothing else. So the session's lifetime has to be the daemon's shutdown
// context, cancelled the moment shutdown starts rather than after the wait it
// is holding up.
//
// The HTTP server is closed by the shutdown goroutine before that wait, so
// serveHTTP returning is the observation point: whatever the lifetime context
// says there, it said at the start of shutdown.
func TestServeSessionLifetimeEndsWhenShutdownStarts(t *testing.T) {
	runDir := t.TempDir()
	deps := defaultServeDeps()
	deps.newClient = func(string, io.Writer) (*llm.Client, func() error, error) {
		client := llm.NewClient()
		client.Register(serveLoggingAdapter{})
		return client, func() error { return nil }, nil
	}
	var lifetime context.Context
	buildSession := deps.newSession
	deps.newSession = func(c *llm.Client, p *provider.Profile, e execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		lifetime = cfg.LifetimeContext
		return buildSession(c, p, e, cfg)
	}
	var lifetimeAtShutdown error
	var observedAtShutdown bool
	runHTTP := deps.serveHTTP
	deps.serveHTTP = func(s *http.Server, l net.Listener) error {
		err := runHTTP(s, l)
		if lifetime != nil {
			observedAtShutdown = true
			lifetimeAtShutdown = lifetime.Err()
		}
		return err
	}

	args := []string{
		"--model", "openai/test",
		"--addr", "127.0.0.1:0",
		"--dir", t.TempDir(),
		"--state-dir", t.TempDir(),
		"--run-dir", runDir,
	}
	daemon := startServeTestDaemon(t, runDir, func() error { return runServeWithDeps(args, deps) })
	daemon.shutdown(t.Context())
	if err := <-daemon.done; err != nil {
		t.Fatalf("runServeWithDeps: %v", err)
	}

	if !observedAtShutdown {
		t.Fatal("the daemon's session was built with no lifetime context; nothing shutdown cancels reaches work parked outside a turn")
	}
	if lifetimeAtShutdown == nil {
		t.Fatal("the session's lifetime context was still live when shutdown closed the listener; it does not end when shutdown starts")
	}
}

// The resumed daemon owes the same thing: --resume builds its session through
// RestoreSessionFromMetaWithConfig, which carries its own lifetime field.
func TestServeResumedSessionLifetimeIsTheShutdownContext(t *testing.T) {
	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
	stateDir := t.TempDir()
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
		ID: sessionID, ProfileID: "openai", Model: "gpt-test",
		CreatedAt: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(2, 0).UTC(),
	}); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	var lifetime context.Context
	var liveAtRestore bool
	deps.restoreSession = func(_ *llm.Client, _ *provider.Profile, _ execenv.ExecutionEnvironment, _ schema.SessionMeta, restoreCfg agent.RestoreSessionConfig) (*agent.Session, error) {
		lifetime = restoreCfg.LifetimeContext
		liveAtRestore = lifetime != nil && lifetime.Err() == nil
		return nil, errNoSessionToday
	}

	err := runServeWithDeps([]string{
		"--resume", sessionID, "--dir", stateDir, "--state-dir", stateDir, "--run-dir", t.TempDir(),
	}, deps)
	if !errors.Is(err, errNoSessionToday) {
		t.Fatalf("serve error = %v, want the restore failure", err)
	}
	if lifetime == nil {
		t.Fatal("the resumed session was built with no lifetime context")
	}
	if !liveAtRestore {
		t.Fatal("the resumed session's lifetime context was already over when the restore ran")
	}
	if lifetime.Err() == nil {
		t.Fatal("the resumed session's lifetime context outlives the daemon; it is not the shutdown context")
	}
}

// thread/clear builds the replacement session from a copy of the daemon's own
// SessionConfig, so the cleared thread has to inherit the same shutdown
// lifetime the session it replaces had. A replacement rooted at Background
// would put the daemon straight back into the state this branch fixes, for
// every thread after the first clear.
func TestRunServeClearSessionInheritsTheShutdownLifetime(t *testing.T) {
	deps, state, args := newClearServeDeps(t)
	var lifetime context.Context
	var liveAtClear bool
	buildClearSession := deps.newClearSession
	deps.newClearSession = func(c *llm.Client, p *provider.Profile, e execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		lifetime = cfg.LifetimeContext
		liveAtClear = lifetime != nil && lifetime.Err() == nil
		return buildClearSession(c, p, e, cfg)
	}

	obs := runClearAttempt(t, deps, state, args, nil)
	if obs.clearErr != nil {
		t.Fatalf("thread/clear: %v", obs.clearErr)
	}
	if lifetime == nil {
		t.Fatal("the cleared session was built with no lifetime context")
	}
	if !liveAtClear {
		t.Fatal("the cleared session's lifetime context was already over when the clear ran")
	}
}

// TestClearSupersededSessionSendsClearReason proves the clear close reports the
// one session end reason evener can prove. A session replaced by thread/clear is
// closed through closeSupersededSession, and its SessionEnd hook must see
// reason "clear" and be matched by a "clear" matcher — not silently skipped by a
// target evener never set.
func TestClearSupersededSessionSendsClearReason(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	pluginDir := filepath.Join(dir, "clear-hook-plugin")
	if err := os.MkdirAll(filepath.Join(pluginDir, ".claude-plugin"), 0o755); err != nil {
		t.Fatalf("mkdir plugin manifest dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, ".claude-plugin", "plugin.json"),
		[]byte(`{"name":"clear-hook-plugin","version":"1.0.0"}`), 0o644); err != nil {
		t.Fatalf("write plugin manifest: %v", err)
	}
	capture := filepath.Join(dir, "session-end-input.jsonl")
	clearMarker := filepath.Join(dir, "clear-matched")
	otherMarker := filepath.Join(dir, "other-matched")
	if err := os.MkdirAll(filepath.Join(pluginDir, "hooks"), 0o755); err != nil {
		t.Fatalf("mkdir hooks dir: %v", err)
	}
	hooksJSON := `{"hooks":{"SessionEnd":[` +
		`{"matcher":"*","hooks":[{"type":"command","timeout":5,"command":` + jsonString("cat >> "+shellquote.Literal(capture)+"; echo >> "+shellquote.Literal(capture)) + `}]},` +
		`{"matcher":"clear","hooks":[{"type":"command","timeout":5,"command":` + jsonString("touch "+shellquote.Literal(clearMarker)) + `}]},` +
		`{"matcher":"other","hooks":[{"type":"command","timeout":5,"command":` + jsonString("touch "+shellquote.Literal(otherMarker)) + `}]}` +
		`]}}`
	if err := os.WriteFile(filepath.Join(pluginDir, "hooks", "hooks.json"), []byte(hooksJSON), 0o644); err != nil {
		t.Fatalf("write hooks.json: %v", err)
	}

	client := llm.NewClient()
	client.Register(&closedStreamAdapter{})
	sess, err := agent.NewSession(client, provider.NewOpenAIProfile("test-model"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		agent.SessionConfig{PluginDirs: []string{pluginDir}})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	// The hook runner announces HookStart/HookEnd on the session's event stream;
	// a full buffer must not wedge the close.
	sess.ConsumeEventsLossless(func(events.SessionEvent) {}, func() {})

	closeSupersededSession(sess, false)

	data, err := os.ReadFile(capture)
	if err != nil {
		t.Fatalf("read SessionEnd capture: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 1 {
		t.Fatalf("SessionEnd ran %d time(s), want 1: %q", len(lines), string(data))
	}
	var got struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatalf("decode SessionEnd input: %v (%s)", err, lines[0])
	}
	if got.Reason != "clear" {
		t.Errorf("session end reason = %q, want clear", got.Reason)
	}
	if _, err := os.Stat(clearMarker); err != nil {
		t.Errorf("the clear-matched SessionEnd hook did not fire: %v", err)
	}
	if _, err := os.Stat(otherMarker); !os.IsNotExist(err) {
		t.Errorf("the other-matched SessionEnd hook fired for a clear; stat err = %v", err)
	}
}

// jsonString returns s as a JSON string literal.
func jsonString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// The daemon's detailed status carries every field the agent reports on a
// delegate, so the wire JSON of the bridged row equals the agent's own.
func TestAgentToServerDetailedStatus_DelegatesCarryEveryAgentField(t *testing.T) {
	var in agent.DelegateStatusInfo
	appwiretest.FillNonZero(&in)
	out := agentToServerDetailedStatus(agent.DetailedStatus{Delegates: []agent.DelegateStatusInfo{in}})
	if len(out.Delegates) != 1 {
		t.Fatalf("delegates = %+v, want one", out.Delegates)
	}
	want, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(out.Delegates[0])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("bridged delegate JSON differs from the agent's:\ngot=%s\nwant=%s", got, want)
	}
}

// serveCopilotClient builds a client for a Copilot instance whose listing
// endpoint is the returned test server, with a stored future-dated session so
// the fetch needs no network. The context binds the record's state root.
func serveCopilotClient(t *testing.T, body string) (*llm.Client, context.Context, *int) {
	t.Helper()
	return serveCopilotClientStatus(t, body, http.StatusOK)
}

// serveCopilotClientStatus is serveCopilotClient for a listing endpoint that
// answers with status.
func serveCopilotClientStatus(t *testing.T, body string, status int) (*llm.Client, context.Context, *int) {
	t.Helper()
	return serveCopilotClientConfig(t, body, status, "")
}

// serveCopilotClientConfig is serveCopilotClientStatus with extra providers.toml
// entries appended after the Copilot instance.
func serveCopilotClientConfig(t *testing.T, body string, status int, extraProviders string) (*llm.Client, context.Context, *int) {
	t.Helper()
	state := t.TempDir()
	if err := githubcopilot.SaveAuth(state, "work", githubcopilot.AuthRecord{
		Instance: "work", Scheme: githubcopilot.AuthScheme, Version: 1,
		AccessToken: "access", CopilotToken: "copilot", AccountID: "account-1",
		ObtainedAt: time.Now().Add(-time.Hour), CopilotExpiry: time.Now().Add(24 * time.Hour),
	}); err != nil {
		t.Fatalf("SaveAuth: %v", err)
	}
	hits := new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			http.NotFound(w, r)
			return
		}
		*hits++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	cfgPath := filepath.Join(t.TempDir(), "providers.toml")
	cfg := "[providers.work]\nbase = \"github-copilot\"\nbase_url = \"" + srv.URL + "/v1\"\n" + extraProviders
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	r, err := registry.Load(
		registry.WithConfigPath(cfgPath), registry.WithStateRoot(state),
		registry.WithOffline(true), registry.WithoutCache(),
	)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	client := llm.NewClient(llm.WithRegistry(r))
	ctx := llm.WithScopedAuthenticator(context.Background(), registry.AuthOAuthGitHubCopilot, tokenauth.ScopedCopilot(state))
	return client, ctx, hits
}

// TestBuildInitialProfileAuthoritativeAbsentModel pins the launch gate for an
// account-owned roster: a model the account does not list is refused with a
// typed error naming the models it does, after exactly one listing fetch.
func TestBuildInitialProfileAuthoritativeAbsentModel(t *testing.T) {
	client, ctx, hits := serveCopilotClient(t, `{"data":[
	 {"id":"claude-haiku-5.5","supported_endpoints":["/v1/messages"],"capabilities":{"family":"claude"}}
	]}`)
	_, _, err := buildInitialProfile(ctx, client, cmdutil.ModelRef{Provider: "work", Model: "gpt-5.6-sol"}, "", profileLaunch{})
	var absent *llm.ModelNotAvailableError
	if !errors.As(err, &absent) {
		t.Fatalf("error = %v, want a typed available-models error", err)
	}
	if !slices.Contains(absent.Available, "claude-haiku-5.5") {
		t.Fatalf("available = %v, want the account's row", absent.Available)
	}
	if *hits != 1 {
		t.Fatalf("listing fetches = %d, want 1", *hits)
	}
}

// TestBuildInitialProfileAuthoritativePresentModel pins the successful launch:
// the account lists the model, the profile resolves from that listing, and the
// session receives the same spelling for its primed hydration.
func TestBuildInitialProfileAuthoritativePresentModel(t *testing.T) {
	client, ctx, hits := serveCopilotClient(t, `{"data":[
	 {"id":"gpt-5.6-sol","supported_endpoints":["/responses"],"capabilities":{"family":"gpt","supports":{"tool_calls":true}}}
	]}`)
	profile, primed, err := buildInitialProfile(ctx, client, cmdutil.ModelRef{Provider: "work", Model: "gpt-5.6-sol"}, "", profileLaunch{})
	if err != nil {
		t.Fatalf("buildInitialProfile: %v", err)
	}
	if profile.Model() != "gpt-5.6-sol" {
		t.Fatalf("profile model = %q", profile.Model())
	}
	if primed == nil || !primed.Listing.Usable || len(primed.Listing.Models) != 1 {
		t.Fatalf("primed = %+v, want the one-row account listing", primed)
	}
	if got := primed.Listing.Models[0].Protocol; got != registry.ProtocolOpenAIResponses {
		t.Fatalf("primed protocol = %q, want responses", got)
	}
	if *hits != 1 {
		t.Fatalf("listing fetches = %d, want 1", *hits)
	}
}

// TestBuildInitialProfileResumeFallsBackWhenRosterUnreadable pins resume past
// a roster failure: the saved profile the session's metadata names still
// starts the session. A fresh launch keeps its listing error, and a cancelled
// caller gets cancellation instead of the static fallback.
func TestBuildInitialProfileResumeFallsBackWhenRosterUnreadable(t *testing.T) {
	client, ctx, hits := serveCopilotClientStatus(t, `{"message":"boom"}`, http.StatusInternalServerError)
	ref := cmdutil.ModelRef{Provider: "work", Model: "gpt-5.6-sol"}

	profile, primed, err := buildInitialProfile(ctx, client, ref, "", profileLaunch{resuming: true})
	if err != nil {
		t.Fatalf("resume with an unreadable roster: %v", err)
	}
	if profile.ID() != "work" || profile.Model() != "gpt-5.6-sol" {
		t.Fatalf("profile = %s/%s, want the saved work/gpt-5.6-sol", profile.ID(), profile.Model())
	}
	if primed != nil {
		t.Fatalf("primed listing = %+v, want none when the roster could not be read", primed)
	}
	if *hits != 1 {
		t.Fatalf("listing fetches = %d, want 1", *hits)
	}

	if _, _, err := buildInitialProfile(ctx, client, ref, "", profileLaunch{}); err == nil {
		t.Fatal("a fresh launch started without reading the account roster")
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	profile, primed, err = buildInitialProfile(cancelled, client, ref, "", profileLaunch{resuming: true})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled resume error = %v, want context.Canceled", err)
	}
	if profile != nil || primed != nil {
		t.Fatalf("cancelled resume returned profile %+v primed %+v, want neither", profile, primed)
	}
}

// TestBuildInitialProfileRosterMembership pins the three roster policies: a
// fresh launch and an explicit new model selection during resume are both
// refused when the account roster omits the model, while an ordinary resume
// reopens the saved profile with the fetched roster so the user can switch.
func TestBuildInitialProfileRosterMembership(t *testing.T) {
	const roster = `{"data":[
	 {"id":"claude-haiku-5.5","supported_endpoints":["/v1/messages"],"capabilities":{"family":"claude"}}
	]}`
	ref := cmdutil.ModelRef{Provider: "work", Model: "gpt-5.6-sol"}
	cases := []struct {
		name    string
		launch  profileLaunch
		refused bool
	}{
		{name: "fresh launch", launch: profileLaunch{}, refused: true},
		{name: "explicit resume selection", launch: profileLaunch{resuming: true, selectedModel: true}, refused: true},
		{name: "ordinary resume", launch: profileLaunch{resuming: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client, ctx, hits := serveCopilotClient(t, roster)
			profile, primed, err := buildInitialProfile(ctx, client, ref, "", tc.launch)
			if tc.refused {
				if _, ok := errors.AsType[*llm.ModelNotAvailableError](err); !ok {
					t.Fatalf("error = %v, want the available-models refusal", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ordinary resume with a roster that dropped the saved model: %v", err)
			}
			if profile == nil || profile.ID() != "work" || profile.Model() != "gpt-5.6-sol" {
				t.Fatalf("profile = %+v, want the saved work/gpt-5.6-sol", profile)
			}
			if primed == nil || primed.Instance != "work" || !primed.Listing.Usable || !listingHasModel(primed.Listing.Models, "claude-haiku-5.5") {
				t.Fatalf("primed = %+v, want the fetched work roster", primed)
			}
			if *hits != 1 {
				t.Fatalf("listing fetches = %d, want 1", *hits)
			}
		})
	}
}

func TestServeHubProjectBucketCreatesHTMLAppsDir(t *testing.T) {
	t.Setenv(envvars.XDGStateHome.Name, testfs.CanonicalTempDir(t))
	t.Setenv(envvars.EVENERHubSpawned.Name, "1")
	wd := testfs.CanonicalTempDir(t)
	t.Chdir(wd)
	_, bucket, err := cmdutil.DefaultProjectStateDir(wd)
	if err != nil {
		t.Fatal(err)
	}
	deps := defaultServeDeps()
	deps.newClient = func(string, io.Writer) (*llm.Client, func() error, error) {
		client := llm.NewClient()
		client.Register(serveLoggingAdapter{})
		return client, func() error { return nil }, nil
	}
	serve := func(t *testing.T, stateDir string, extra ...string) rendezvous.Entry {
		t.Helper()
		runDir := t.TempDir()
		args := []string{"--addr", "127.0.0.1:0", "--dir", wd, "--state-dir", stateDir, "--run-dir", runDir}
		daemon := startServeTestDaemonWithin(t, runDir, 5*time.Second, func() error {
			return runServeWithDeps(append(args, extra...), deps)
		})
		daemon.shutdown(t.Context())
		if err := <-daemon.done; err != nil {
			t.Fatal(err)
		}
		return daemon.entry
	}
	entry := serve(t, bucket, "--model", "openai/test")
	dir, err := schema.SessionDir(bucket, entry.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "apps"))
	if err != nil || !info.IsDir() {
		t.Fatalf("missing session apps directory: %v", err)
	}

	relative, err := filepath.Rel(wd, bucket)
	if err != nil {
		t.Fatal(err)
	}
	custom := testfs.CanonicalTempDir(t)
	customEntry := serve(t, custom, "--model", "openai/test")
	restore := deps.restoreSession
	for _, tc := range []struct {
		name, stateDir, wantApps string
		saved                    rendezvous.Entry
	}{
		{"absolute", bucket, filepath.Join(dir, "apps"), entry},
		{"relative", relative, filepath.Join(dir, "apps"), entry},
		{"custom", custom, "", customEntry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var restoredID, appsDir string
			var hasProject, displayHTML bool
			deps.restoreSession = func(client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, meta schema.SessionMeta, cfg agent.RestoreSessionConfig) (*agent.Session, error) {
				sess, err := restore(client, profile, env, meta, cfg)
				if err == nil {
					restoredID = sess.ID()
					hasProject = cfg.Project.ID != ""
					appsDir = env.(*execenv.LocalExecutionEnvironment).AppsDir()
					displayHTML = slices.ContainsFunc(sess.ToolDefinitions(), func(d llm.ToolDefinition) bool { return d.Name == "display_html" })
				}
				return sess, err
			}
			resumed := serve(t, tc.stateDir, "--resume", tc.saved.SessionID)
			if restoredID != tc.saved.SessionID || resumed.StateDir != tc.saved.StateDir {
				t.Fatalf("restored %q in %q, want %q in %q", restoredID, resumed.StateDir, tc.saved.SessionID, tc.saved.StateDir)
			}
			wantProject := tc.wantApps != ""
			if hasProject != wantProject || appsDir != tc.wantApps || displayHTML != wantProject {
				t.Errorf("restored project=%t apps=%q display_html=%t; want %t, %q, %t", hasProject, appsDir, displayHTML, wantProject, tc.wantApps, wantProject)
			}
		})
	}
}
