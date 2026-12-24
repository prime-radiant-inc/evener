//go:build unix

package main

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/server"
)

func TestClaudeFullAdapterPrepareLaunchAndUnwrap(t *testing.T) {
	// Not parallel: uses t.Setenv("PATH", ...) to exercise acpprofile.Lookup.
	adapter, err := acpFullAdapterFor(acpprofile.Profile{ID: "claude", Agent: "claude"})
	if err != nil {
		t.Fatalf("acpFullAdapterFor(claude): %v", err)
	}
	if !adapter.supportsCompaction() {
		t.Fatal("claudeFullAdapter must report supportsCompaction=true")
	}

	// Verify CLAUDE_CODE_EXECUTABLE is populated from profile.AgentPath() when unset,
	// and existing explicit CLAUDE_CODE_EXECUTABLE is preserved.
	stateRoot := t.TempDir()
	binDir := t.TempDir()
	fakeConnector := filepath.Join(binDir, "claude-agent-acp")
	fakeClaude := filepath.Join(binDir, "claude")
	for _, p := range []string{fakeConnector, fakeClaude} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatalf("write fake binary %s: %v", p, err)
		}
	}
	t.Setenv("PATH", binDir+":"+os.Getenv("PATH"))
	if err := os.WriteFile(filepath.Join(stateRoot, "acp-harnesses.toml"), []byte("[[harness]]\nid = \"claude\"\n[mcp.claude]\nmode = \"full\"\n"), 0o600); err != nil {
		t.Fatalf("write registry: %v", err)
	}
	profile, err := acpprofile.Lookup(stateRoot, "claude")
	if err != nil {
		t.Fatalf("Lookup(claude): %v", err)
	}
	if profile.AgentPath() != fakeClaude {
		t.Fatalf("profile.AgentPath() = %q, want %q", profile.AgentPath(), fakeClaude)
	}

	cmd := exec.Command(fakeConnector)
	cmd.Env = []string{"PATH=" + binDir}
	spec, err := adapter.prepareLaunch(t.Context(), cmd, profile, t.TempDir(), identifier.MustNewSessionID(), "SENTINEL_CLAUDE_PROMPT", nil)
	if err != nil {
		t.Fatalf("prepareLaunch: %v", err)
	}
	if !spec.EnableCompaction {
		t.Fatal("expected EnableCompaction=true for claude")
	}
	if spec.SystemPrompt == nil || spec.SystemPrompt.Mode != acp.SystemPromptModeOverride || len(spec.SystemPrompt.Content) != 1 || spec.SystemPrompt.Content[0].Text == nil || !strings.Contains(spec.SystemPrompt.Content[0].Text.Text, "SENTINEL_CLAUDE_PROMPT") {
		t.Fatalf("unexpected SystemPrompt spec: %+v", spec.SystemPrompt)
	}
	// Manual profile keeps its configured environment (CLAUDE_CODE_EXECUTABLE
	// is owned by Profile.Environment for managed claude only), while full mode
	// suppresses Claude's CLAUDE.md and auto-memory under settingSources=["user"].
	if got, ok := lookupEnvValue(cmd.Env, "CLAUDE_CODE_EXECUTABLE"); ok {
		t.Fatalf("manual claude unexpectedly injected CLAUDE_CODE_EXECUTABLE=%q", got)
	}
	if got, ok := lookupEnvValue(cmd.Env, "CLAUDE_CODE_DISABLE_CLAUDE_MDS"); !ok || got != "1" {
		t.Fatalf("CLAUDE_CODE_DISABLE_CLAUDE_MDS = (%q, %v), want (1, true)", got, ok)
	}
	if got, ok := lookupEnvValue(cmd.Env, "CLAUDE_CODE_DISABLE_AUTO_MEMORY"); !ok || got != "1" {
		t.Fatalf("CLAUDE_CODE_DISABLE_AUTO_MEMORY = (%q, %v), want (1, true)", got, ok)
	}
	// Verify _meta.claudeCode.options wire structure.
	rawMeta, err := json.Marshal(spec.SessionMeta)
	if err != nil {
		t.Fatalf("marshal SessionMeta: %v", err)
	}
	var decoded struct {
		ClaudeCode struct {
			Options struct {
				Tools          []string       `json:"tools"`
				SettingSources []string       `json:"settingSources"` //nolint:tagliatelle // claude-agent-acp wire schema uses camelCase keys
				Skills         []string       `json:"skills"`
				Settings       map[string]any `json:"settings"`
				AllowedTools   []string       `json:"allowedTools"` //nolint:tagliatelle // claude-agent-acp wire schema uses camelCase keys
				ExtraArgs      map[string]any `json:"extraArgs"`    //nolint:tagliatelle // claude-agent-acp wire schema uses camelCase keys
			} `json:"options"`
		} `json:"claudeCode"` //nolint:tagliatelle // claude-agent-acp wire schema uses camelCase keys
	}
	if err := json.Unmarshal(rawMeta, &decoded); err != nil {
		t.Fatalf("unmarshal SessionMeta: %v", err)
	}
	opts := decoded.ClaudeCode.Options
	if opts.Tools == nil || len(opts.Tools) != 0 {
		t.Fatalf("tools = %#v, want empty non-nil slice", opts.Tools)
	}
	if !slices.Equal(opts.SettingSources, []string{"user"}) {
		t.Fatalf("settingSources = %#v, want [user]", opts.SettingSources)
	}
	if opts.Skills == nil || len(opts.Skills) != 0 {
		t.Fatalf("skills = %#v, want empty non-nil slice", opts.Skills)
	}
	for k, want := range map[string]bool{
		"disableAllHooks":      true,
		"autoMemoryEnabled":    false,
		"disableBundledSkills": true,
		"syncClaudeAiSkills":   false,
		"syncClaudeAiPlugins":  false,
	} {
		if got, ok := opts.Settings[k].(bool); !ok || got != want {
			t.Fatalf("settings[%q] = %#v, want %v", k, opts.Settings[k], want)
		}
	}
	if !slices.Equal(opts.AllowedTools, []string{"mcp__evener__*"}) {
		t.Fatalf("allowedTools = %#v, want [mcp__evener__*]", opts.AllowedTools)
	}
	if val, present := opts.ExtraArgs["strict-mcp-config"]; !present || val != nil {
		t.Fatalf("extraArgs = %#v, want strict-mcp-config=null", opts.ExtraArgs)
	}

	// Existing CLAUDE_CODE_EXECUTABLE in cmd.Env must not be overwritten.
	cmdExplicit := exec.Command(fakeConnector)
	cmdExplicit.Env = []string{"CLAUDE_CODE_EXECUTABLE=/custom/claude"}
	if _, err := adapter.prepareLaunch(t.Context(), cmdExplicit, profile, t.TempDir(), identifier.MustNewSessionID(), "SENTINEL_CLAUDE_PROMPT", nil); err != nil {
		t.Fatalf("prepareLaunch explicit env: %v", err)
	}
	if got, _ := lookupEnvValue(cmdExplicit.Env, "CLAUDE_CODE_EXECUTABLE"); got != "/custom/claude" {
		t.Fatalf("explicit CLAUDE_CODE_EXECUTABLE overwritten to %q", got)
	}

	// Unwrap checks.
	if name, args, ok := adapter.unwrapToolCall("mcp__evener__read_file", json.RawMessage(`{"file_path":"a.go"}`)); !ok || name != "read_file" || string(args) != `{"file_path":"a.go"}` {
		t.Fatalf("unwrapToolCall(mcp__evener__read_file) = (%q, %s, %v)", name, string(args), ok)
	}
	if name, args, ok := adapter.unwrapToolCall("mcp__evener__notes_read", nil); !ok || name != "notes_read" || string(args) != "{}" {
		t.Fatalf("unwrapToolCall(empty args) = (%q, %s, %v)", name, string(args), ok)
	}
	for _, bad := range []string{"read_file", "mcp__other__read_file", "mcp__evener__", "mcp__evener__bad name"} {
		if _, _, ok := adapter.unwrapToolCall(bad, json.RawMessage(`{}`)); ok {
			t.Fatalf("unwrapToolCall(%q) unexpectedly matched", bad)
		}
	}
	if _, ok := adapter.autoApprovePermission(acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{Name: acp.PatchSet("mcp__evener__read_file")},
		Options:  []acp.PermissionOption{{OptionId: "allow_always", Name: "Always", Kind: acp.PermissionOptionKindAllowAlways}},
	}); ok {
		t.Fatal("claudeFullAdapter must not auto-approve unexpected permission prompts")
	}
}

func TestPiFullAdapterPrepareLaunchAndPermissions(t *testing.T) {
	t.Parallel()
	adapter, err := acpFullAdapterFor(acpprofile.Profile{ID: "pi", Agent: "pi"})
	if err != nil {
		t.Fatalf("acpFullAdapterFor(pi): %v", err)
	}
	if !adapter.supportsCompaction() {
		t.Fatal("piFullAdapter must report supportsCompaction=true")
	}

	// Create a fake pi executable that records each argv element on its own line.
	argvDir := t.TempDir()
	argvLog := filepath.Join(argvDir, "argv.json")
	fakePi := filepath.Join(argvDir, "fake pi")
	fakePiScript := "#!/bin/sh\nfor a in \"$@\"; do printf '%s\\0' \"$a\"; done > " + "'" + argvLog + "'\n"
	if err := os.WriteFile(fakePi, []byte(fakePiScript), 0o700); err != nil {
		t.Fatalf("write fake pi: %v", err)
	}

	sessionDir := t.TempDir()
	sessionID := identifier.MustNewSessionID()
	promptWithMeta := "SENTINEL_PI_PROMPT 'single' \"double\" $UNEXPANDED `tick`"
	cmd := exec.Command("/usr/bin/pi-acp")
	cmd.Env = []string{
		"PATH=/usr/bin:/bin",
		"PI_ACP_PI_BIN=" + fakePi,
		"PI_ACP_SUBAGENTS=1",
	}
	spec, err := adapter.prepareLaunch(t.Context(), cmd, acpprofile.Profile{ID: "pi", Agent: "pi"}, sessionDir, sessionID, promptWithMeta, nil)
	if err != nil {
		t.Fatalf("prepareLaunch: %v", err)
	}
	if !spec.EnableCompaction || spec.SystemPrompt != nil || len(spec.SessionMeta) != 0 {
		t.Fatalf("unexpected Pi launch spec: %+v", spec)
	}

	shimPath, ok := lookupEnvValue(cmd.Env, "PI_ACP_PI_BIN")
	if !ok || shimPath != filepath.Join(sessionDir, "pi-stage", "pi-shim.sh") {
		t.Fatalf("PI_ACP_PI_BIN = (%q, %v), want staged shim", shimPath, ok)
	}
	if subagents, ok := lookupEnvValue(cmd.Env, "PI_ACP_SUBAGENTS"); !ok || subagents != "0" {
		t.Fatalf("PI_ACP_SUBAGENTS = (%q, %v), want (\"0\", true)", subagents, ok)
	}
	// Ensure no duplicate PI_ACP_PI_BIN or PI_ACP_SUBAGENTS entries exist in cmd.Env.
	var binCount, subCount int
	for _, entry := range cmd.Env {
		if strings.HasPrefix(entry, "PI_ACP_PI_BIN=") {
			binCount++
		}
		if strings.HasPrefix(entry, "PI_ACP_SUBAGENTS=") {
			subCount++
		}
	}
	if binCount != 1 || subCount != 1 {
		t.Fatalf("expected deduplicated env keys, got PI_ACP_PI_BIN=%d PI_ACP_SUBAGENTS=%d (%v)", binCount, subCount, cmd.Env)
	}

	// Execute the generated POSIX shim and verify exact forwarded argv and unexpanded prompt.
	runShim := exec.Command(shimPath, "--mode", "rpc", "extra arg")
	runShim.Env = []string{"PATH=/usr/bin:/bin", "UNEXPANDED=MUST_NOT_EXPAND"}
	if out, err := runShim.CombinedOutput(); err != nil {
		t.Fatalf("run pi-shim.sh: %v (output=%s)", err, string(out))
	}
	rawArgv, err := os.ReadFile(argvLog)
	if err != nil {
		t.Fatalf("read argv log: %v", err)
	}
	gotArgs := strings.Split(strings.TrimSuffix(string(rawArgv), "\x00"), "\x00")
	wantPrefix := []string{
		"--no-builtin-tools",
		"--no-context-files",
		"--no-skills",
		"--no-prompt-templates",
		"--no-extensions",
		"-e", "builtin:mcp",
		"--tools", "mcp__evener__*",
		"--system-prompt",
	}
	if len(gotArgs) != len(wantPrefix)+4 || !slices.Equal(gotArgs[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("shim argv = %#v, want prefix %#v + prompt + 3 forwarded args", gotArgs, wantPrefix)
	}
	gotPrompt := gotArgs[len(wantPrefix)]
	if !strings.Contains(gotPrompt, promptWithMeta) || strings.Contains(gotPrompt, "MUST_NOT_EXPAND") {
		t.Fatalf("shim passed unexpected system prompt: %q", gotPrompt)
	}
	if !slices.Equal(gotArgs[len(wantPrefix)+1:], []string{"--mode", "rpc", "extra arg"}) {
		t.Fatalf("forwarded args = %#v, want [--mode rpc extra arg]", gotArgs[len(wantPrefix)+1:])
	}

	// Permission auto-approval tests.
	optionsBoth := []acp.PermissionOption{
		{OptionId: "once-1", Name: "Allow once", Kind: acp.PermissionOptionKindAllowOnce},
		{OptionId: "always-1", Name: "Allow always", Kind: acp.PermissionOptionKindAllowAlways},
	}
	optionsOnce := []acp.PermissionOption{
		{OptionId: "once-1", Name: "Allow once", Kind: acp.PermissionOptionKindAllowOnce},
		{OptionId: "deny-1", Name: "Deny", Kind: acp.PermissionOptionKindRejectOnce},
	}
	// pi-acp sends ToolCall.Title without ToolCall.Name.
	if opt, ok := adapter.autoApprovePermission(acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{Title: acp.PatchSet("mcp__evener__read_file")},
		Options:  optionsBoth,
	}); !ok || opt != "always-1" {
		t.Fatalf("autoApprove(title-only, both) = (%q, %v), want (always-1, true)", opt, ok)
	}
	if opt, ok := adapter.autoApprovePermission(acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{Name: acp.PatchSet("mcp__evener__shell")},
		Options:  optionsOnce,
	}); !ok || opt != "once-1" {
		t.Fatalf("autoApprove(name, once-only) = (%q, %v), want (once-1, true)", opt, ok)
	}
	// Non-evener Name must override a spoofed mcp__evener__* Title.
	for _, tc := range []acp.ToolCallUpdate{
		{Name: acp.PatchSet("bash"), Title: acp.PatchSet("mcp__evener__shell")},
		{Title: acp.PatchSet("mcp__evener__shell && rm -rf /")},
		{Title: acp.PatchSet("mcp__other__read_file")},
		{Name: acp.PatchSet("read_file")},
		{},
	} {
		if opt, ok := adapter.autoApprovePermission(acp.RequestPermissionRequest{ToolCall: tc, Options: optionsBoth}); ok {
			t.Fatalf("autoApprove unexpectedly approved %+v with %q", tc, opt)
		}
	}
	// Reject-only options must not be approved.
	if opt, ok := adapter.autoApprovePermission(acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{Title: acp.PatchSet("mcp__evener__read_file")},
		Options:  []acp.PermissionOption{{OptionId: "deny-1", Name: "Deny", Kind: acp.PermissionOptionKindRejectOnce}},
	}); ok {
		t.Fatalf("autoApprove unexpectedly chose non-allow option %q", opt)
	}

	// Title-only mcp__evener__* ToolCall (Name absent, as pi-acp sends) must unwrap cleanly in acpUpdates.
	var recorded []schema.Turn
	updates := newACPUpdates("turn-pi-1", func(events.SessionEvent) {}, func(_ string, turn schema.Turn) error {
		recorded = append(recorded, turn)
		return nil
	})
	updates.setToolUnwrapper(adapter.unwrapToolCall)
	if err := updates.Apply(acp.SessionUpdate{
		ToolCall: &acp.SessionUpdateToolCall{
			ToolCallId: "tc-pi-title-only",
			Title:      "mcp__evener__read_file",
			RawInput:   json.RawMessage(`{"file_path":"pi.txt"}`),
			Status:     acp.ToolCallStatusCompleted,
		},
	}); err != nil {
		t.Fatalf("updates.Apply(title-only): %v", err)
	}
	if err := updates.Flush(); err != nil {
		t.Fatalf("updates.Flush: %v", err)
	}
	if len(recorded) < 2 || recorded[0].Message.Content[0].ToolCall == nil || recorded[0].Message.Content[0].ToolCall.Name != "read_file" {
		t.Fatalf("expected title-only mcp__evener__read_file to unwrap to read_file, got %+v", recorded)
	}
}

func TestACPWorkerAndDelegateAutoApprovePiMCPPermissions(t *testing.T) {
	t.Parallel()
	w := newTestACPWorker(t)
	srv := server.NewServer(server.ServerConfig{ACPHarness: "pi", StateDir: w.stateDir})
	defer srv.Close()
	w.srv.Store(srv)
	w.child = new(acpclient.Session)
	w.active = &acpRun{id: "turn-perm-1", done: make(chan struct{})}
	w.autoApprovePermission = piFullAdapter{}.autoApprovePermission

	// Evener MCP tool request is auto-approved immediately with no pending card.
	resp, err := w.Permission(t.Context(), acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{ToolCallId: "tc-evener", Title: acp.PatchSet("mcp__evener__read_file")},
		Options: []acp.PermissionOption{
			{OptionId: "allow_once", Name: "Allow once", Kind: acp.PermissionOptionKindAllowOnce},
			{OptionId: "allow_always", Name: "Allow always", Kind: acp.PermissionOptionKindAllowAlways},
		},
	})
	if err != nil {
		t.Fatalf("worker Permission(evener): %v", err)
	}
	if resp.Outcome.Selected == nil || resp.Outcome.Selected.OptionId != "allow_always" {
		t.Fatalf("worker Permission(evener) outcome = %+v, want allow_always", resp.Outcome)
	}
	w.mu.Lock()
	pendingCount := len(w.pending)
	w.mu.Unlock()
	if pendingCount != 0 {
		t.Fatalf("expected 0 pending permission cards after auto-approve, got %d", pendingCount)
	}

	// Non-evener tool request on root worker surfaces a permission card and waits.
	permCtx, cancelPerm := context.WithCancel(t.Context())
	doneCh := make(chan acp.RequestPermissionResponse, 1)
	go func() {
		ans, _ := w.Permission(permCtx, acp.RequestPermissionRequest{
			ToolCall: acp.ToolCallUpdate{ToolCallId: "tc-vendor", Name: acp.PatchSet("bash")},
			Options:  []acp.PermissionOption{{OptionId: "allow_once", Name: "Allow once", Kind: acp.PermissionOptionKindAllowOnce}},
		})
		doneCh <- ans
	}()
	testwait.Until(t, "non-evener permission card published", func() bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		return len(w.pending) == 1
	})
	cancelPerm()
	if got := <-doneCh; got.Outcome.Cancelled == nil {
		t.Fatalf("expected cancelled outcome for aborted vendor permission, got %+v", got.Outcome)
	}

	// Delegated child observer auto-approves mcp__evener__* and cancels non-evener.
	obs := &acpDelegateObserver{store: w.store, autoApprove: piFullAdapter{}.autoApprovePermission}
	childAllow, err := obs.Permission(t.Context(), acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{ToolCallId: "child-evener", Title: acp.PatchSet("mcp__evener__edit_file")},
		Options:  []acp.PermissionOption{{OptionId: "allow_once", Name: "Allow once", Kind: acp.PermissionOptionKindAllowOnce}},
	})
	if err != nil || childAllow.Outcome.Selected == nil || childAllow.Outcome.Selected.OptionId != "allow_once" {
		t.Fatalf("delegate Permission(evener) = %+v, err=%v", childAllow.Outcome, err)
	}
	childDeny, err := obs.Permission(t.Context(), acp.RequestPermissionRequest{
		ToolCall: acp.ToolCallUpdate{ToolCallId: "child-vendor", Name: acp.PatchSet("bash")},
		Options:  []acp.PermissionOption{{OptionId: "allow_once", Name: "Allow once", Kind: acp.PermissionOptionKindAllowOnce}},
	})
	if err != nil || childDeny.Outcome.Cancelled == nil {
		t.Fatalf("delegate Permission(vendor) = %+v, err=%v, want cancelled", childDeny.Outcome, err)
	}
}

// TestACPCompactionPeer is a deterministic subprocess ACP harness used by
// TestACPTurnSeamCompactionLifecycle to drive 2-phase turn-seam compaction and
// Stop cancellation over real stdio pipes.
func TestACPCompactionPeer(t *testing.T) {
	if os.Args[len(os.Args)-1] != "compaction-peer" {
		return
	}
	in, out := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	var outMu sync.Mutex
	send := func(frame map[string]any) {
		outMu.Lock()
		defer outMu.Unlock()
		frame["jsonrpc"] = "2.0"
		if err := out.Encode(frame); err != nil {
			os.Exit(2)
		}
	}
	update := func(u acp.SessionUpdate) {
		send(map[string]any{"method": "session/update", "params": acp.SessionNotification{SessionId: "vendor-compact", Update: u}})
	}
	logPath := os.Getenv("EVENER_COMPACT_PEER_LOG")
	recordPrompt := func(text string) {
		if logPath == "" {
			return
		}
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		_ = json.NewEncoder(f).Encode(map[string]string{"prompt": text})
		_ = f.Close()
	}
	mode := os.Getenv("EVENER_COMPACT_PEER_MODE")
	var (
		cancelMu     sync.Mutex
		activePrompt json.RawMessage
	)
	for {
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if err := in.Decode(&req); err != nil {
			os.Exit(0)
		}
		switch req.Method {
		case "initialize":
			send(map[string]any{"id": req.ID, "result": map[string]any{
				"protocolVersion":   1,
				"agentCapabilities": map[string]any{},
			}})
		case "session/new":
			send(map[string]any{"id": req.ID, "result": acp.NewSessionResponse{SessionId: "vendor-compact"}})
			if mode != "no-compact-cmd" {
				update(acp.SessionUpdate{
					AvailableCommandsUpdate: &acp.SessionAvailableCommandsUpdate{
						SessionUpdate:     "available_commands_update",
						AvailableCommands: []acp.AvailableCommand{{Name: "compact", Description: "Compact conversation"}},
					},
				})
			}
		case "session/prompt":
			var p acp.PromptRequest
			if err := json.Unmarshal(req.Params, &p); err != nil || len(p.Prompt) == 0 || p.Prompt[0].Text == nil {
				os.Exit(3)
			}
			text := p.Prompt[0].Text.Text
			recordPrompt(text)
			switch {
			case strings.HasPrefix(text, "/compact"):
				if mode == "stall-compact" {
					// Hold /compact open until session/cancel arrives.
					cancelMu.Lock()
					activePrompt = req.ID
					cancelMu.Unlock()
					if readyFile := os.Getenv("EVENER_COMPACT_PEER_READY"); readyFile != "" {
						_ = os.WriteFile(readyFile, []byte("compact-started"), 0o600)
					}
					continue
				}
				// Emit internal /compact chatter that must be suppressed from user transcript.
				update(acp.SessionUpdate{
					AgentMessageChunk: &acp.SessionUpdateAgentMessageChunk{
						SessionUpdate: "agent_message_chunk",
						Content:       acp.TextBlock("INTERNAL_COMPACT_CHATTER_MUST_SUPPRESS"),
					},
				})
				update(acp.SessionUpdate{
					CompactionUpdate: &acp.SessionCompactionUpdate{
						SessionUpdate: "compaction_update",
						CompactionId:  "cmp-1",
						Status:        acp.CompactionStatusCompleted,
					},
				})
				send(map[string]any{"id": req.ID, "result": acp.PromptResponse{StopReason: acp.StopReasonEndTurn}})
			case strings.Contains(text, "NOTE_SENTINEL_88"):
				update(acp.SessionUpdate{
					AgentMessageChunk: &acp.SessionUpdateAgentMessageChunk{
						SessionUpdate: "agent_message_chunk",
						Content:       acp.TextBlock("POST_COMPACT_ANSWER_99"),
					},
				})
				send(map[string]any{"id": req.ID, "result": acp.PromptResponse{StopReason: acp.StopReasonEndTurn}})
			default:
				// Hold initial turn briefly if requested by test gate file.
				if gateFile := os.Getenv("EVENER_COMPACT_PEER_GATE"); gateFile != "" {
					if readyFile := os.Getenv("EVENER_COMPACT_PEER_TURN_READY"); readyFile != "" {
						_ = os.WriteFile(readyFile, []byte("turn-active"), 0o600)
					}
					for {
						if _, err := os.Stat(gateFile); err == nil {
							break
						}
						time.Sleep(10 * time.Millisecond)
					}
				}
				update(acp.SessionUpdate{
					AgentMessageChunk: &acp.SessionUpdateAgentMessageChunk{
						SessionUpdate: "agent_message_chunk",
						Content:       acp.TextBlock("PRE_COMPACT_YIELD"),
					},
				})
				send(map[string]any{"id": req.ID, "result": acp.PromptResponse{StopReason: acp.StopReasonEndTurn}})
			}
		case "session/cancel":
			cancelMu.Lock()
			id := activePrompt
			activePrompt = nil
			cancelMu.Unlock()
			if len(id) > 0 {
				send(map[string]any{"id": id, "result": acp.PromptResponse{StopReason: acp.StopReasonCancelled}})
			}
		}
	}
}

func startTestCompactionWorker(t *testing.T, mode string, extraEnv ...string) (*acpWorker, *server.Server, string) {
	t.Helper()
	stateDir := t.TempDir()
	workDir := t.TempDir()
	sessionID := identifier.MustNewSessionID()
	store, err := acpbridge.Open(stateDir, sessionID, "claude", workDir)
	if err != nil {
		t.Fatalf("acpbridge.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	input, err := agent.NewHeadlessClientMutationStore(stateDir, sessionID, agent.HeadlessClientMutationConfig{UpdateMeta: store.UpdateMeta})
	if err != nil {
		t.Fatalf("NewHeadlessClientMutationStore: %v", err)
	}
	srv := server.NewServer(server.ServerConfig{ACPHarness: "claude", MCPToolsEnabled: true, AppReplaySize: 256, StateDir: stateDir})
	t.Cleanup(srv.Close)
	ref := appwire.Ref{SourceID: "local", ThreadID: sessionID}.String()
	prepared, err := server.PrepareAppIdentityForRef("local", sessionID, ref, store.TranscriptPath())
	if err != nil {
		t.Fatalf("PrepareAppIdentity: %v", err)
	}
	srv.ReplaceAppIdentity(prepared, nil)

	w := &acpWorker{
		ctx:      t.Context(),
		id:       sessionID,
		stateDir: stateDir,
		profile:  "claude",
		store:    store,
		input:    input,
	}
	w.inputProjection.Store(input)
	w.srv.Store(srv)

	// Open a real ToolsOnly fullHost with a workspace skill so reload_skills is exercised end to end.
	skillsDir := filepath.Join(workDir, ".agents", "skills", "compact-skill")
	if err := os.MkdirAll(skillsDir, 0o755); err != nil {
		t.Fatalf("mkdir skill dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(skillsDir, "SKILL.md"), []byte("---\nname: compact-skill\ndescription: Skill reloaded after compaction\n---\n\nSKILL_SENTINEL_77\n"), 0o644); err != nil {
		t.Fatalf("write SKILL.md: %v", err)
	}
	fullHost, err := openACPFullHost(acpFullHostOptions{
		ctx:                t.Context(),
		profile:            acpprofile.Profile{ID: "claude", Agent: "claude"},
		cwd:                workDir,
		stateDir:           stateDir,
		sessionID:          sessionID,
		updateMeta:         store.UpdateMeta,
		externalCompaction: w.handleExternalCompaction,
		emit:               w.emit,
	})
	if err != nil {
		t.Fatalf("openACPFullHost: %v", err)
	}
	t.Cleanup(fullHost.Close)
	w.fullHost = fullHost

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	promptLog := filepath.Join(t.TempDir(), "prompts.jsonl")
	cmd := exec.Command(exe, "-test.run=^TestACPCompactionPeer$", "--", "compaction-peer")
	cmd.Dir = workDir
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"),
		"EVENER_COMPACT_PEER_MODE=" + mode,
		"EVENER_COMPACT_PEER_LOG=" + promptLog,
	}, extraEnv...)
	child, err := acpclient.OpenWithOptions(t.Context(), cmd, workDir, "", nil, w, nil, acpclient.OpenOptions{EnableCompaction: true})
	if err != nil {
		t.Fatalf("acpclient.OpenWithOptions: %v", err)
	}
	t.Cleanup(func() {
		w.close()
	})
	w.mu.Lock()
	w.child = child
	w.mu.Unlock()
	return w, srv, promptLog
}

func readPeerPrompts(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read prompt log: %v", err)
	}
	var prompts []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var rec struct {
			Prompt string `json:"prompt"`
		}
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			t.Fatalf("unmarshal prompt log line %q: %v", line, err)
		}
		prompts = append(prompts, rec.Prompt)
	}
	return prompts
}

func TestACPTurnSeamCompactionLifecycle(t *testing.T) {
	t.Run("capability_gate_refuses_without_compact_command", func(t *testing.T) {
		w, _, _ := startTestCompactionWorker(t, "no-compact-cmd")
		w.mu.Lock()
		w.active = &acpRun{id: "turn-cap-1", done: make(chan struct{})}
		w.mu.Unlock()
		res, err := w.fullHost.session.InvokeExternalTool(t.Context(), "c-1", "compact_context", json.RawMessage(`{"note_to_self":"NOTE_BLOCKED"}`))
		if err != nil {
			t.Fatalf("InvokeExternalTool: %v", err)
		}
		if !res.IsError {
			t.Fatalf("expected compact_context to be refused when /compact is not advertised, got %+v", res)
		}
	})

	t.Run("two_phase_compaction_and_reload_skills", func(t *testing.T) {
		gateDir := t.TempDir()
		turnReady := filepath.Join(gateDir, "turn-ready")
		turnGate := filepath.Join(gateDir, "turn-go")
		w, srv, promptLog := startTestCompactionWorker(t, "happy",
			"EVENER_COMPACT_PEER_TURN_READY="+turnReady,
			"EVENER_COMPACT_PEER_GATE="+turnGate,
		)
		// Wait for available_commands_update advertising "compact" (arrives before any turn!).
		testwait.Until(t, "available_commands_update advertises compact", func() bool {
			return w.compactCommandAvailable.Load()
		})

		// Activate workspace skill so reload_skills can authorize it.
		useRes, err := w.fullHost.session.InvokeExternalTool(t.Context(), "sk-1", "use_skill", json.RawMessage(`{"skill_name":"compact-skill"}`))
		if err != nil || useRes.IsError {
			t.Fatalf("use_skill: res=%+v err=%v", useRes, err)
		}

		// Start Turn 1.
		if _, err := w.start(appwire.TurnStartParams{
			ClientMutationID: "mut-compact-1",
			Input:            []appwire.InputItem{{Type: "text", Text: "USER_PROMPT_1"}},
		}); err != nil {
			t.Fatalf("w.start: %v", err)
		}
		testwait.Until(t, "peer received Turn 1", func() bool {
			_, err := os.Stat(turnReady)
			return err == nil
		})

		// Phase A: call compact_context while Turn 1 is live.
		res1, err := w.fullHost.session.InvokeExternalTool(t.Context(), "cmp-call-1", "compact_context", json.RawMessage(`{"note_to_self":"NOTE_SENTINEL_88","compaction_instructions":"KEEP_THIS_42","reload_skills":["compact-skill"]}`))
		if err != nil || res1.IsError {
			t.Fatalf("compact_context: res=%+v err=%v", res1, err)
		}
		// Second compaction call in the same turn is refused.
		resDup, err := w.fullHost.session.InvokeExternalTool(t.Context(), "cmp-call-dup", "compact_context", json.RawMessage(`{"note_to_self":"SECOND_CALL"}`))
		if err != nil || !resDup.IsError {
			t.Fatalf("expected duplicate compact_context in same turn to fail, got res=%+v err=%v", resDup, err)
		}

		// Release Turn 1 so it yields end_turn and triggers Phase B (/compact + continuation).
		if err := os.WriteFile(turnGate, []byte("go"), 0o600); err != nil {
			t.Fatalf("release gate: %v", err)
		}
		testwait.Until(t, "Turn 1 settled after 2-phase compaction", func() bool {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.active == nil
		})

		// Verify peer received exactly 3 prompts: user prompt, /compact KEEP_THIS_42, continuation with note+skill.
		prompts := readPeerPrompts(t, promptLog)
		if len(prompts) != 3 {
			t.Fatalf("peer prompts = %#v, want 3 prompts", prompts)
		}
		if prompts[0] != "USER_PROMPT_1" {
			t.Fatalf("prompt[0] = %q, want USER_PROMPT_1", prompts[0])
		}
		if prompts[1] != "/compact KEEP_THIS_42" {
			t.Fatalf("prompt[1] = %q, want /compact KEEP_THIS_42", prompts[1])
		}
		if !strings.Contains(prompts[2], "NOTE_SENTINEL_88") || !strings.Contains(prompts[2], "SKILL_SENTINEL_77") {
			t.Fatalf("continuation prompt missing note or skill body: %q", prompts[2])
		}

		// Verify exactly one context_compaction notification was recorded on the server replay buffer.
		var compactNotifs int
		for _, n := range srv.AppNotificationsAfter(0, w.id) {
			raw, _ := json.Marshal(n.Notification.Params)
			if strings.Contains(string(raw), string(appwire.ThreadItemEventKindContextCompaction)) {
				compactNotifs++
			}
		}
		if compactNotifs != 1 {
			t.Fatalf("context_compaction notification count = %d, want 1", compactNotifs)
		}

		// Verify transcript has exactly 1 user turn, includes post-compaction answer,
		// and suppressed internal /compact chatter.
		rawTranscript, err := os.ReadFile(w.store.TranscriptPath())
		if err != nil {
			t.Fatalf("read transcript: %v", err)
		}
		var userTurns int
		var sawPostAnswer, sawSuppressed bool
		for i, line := range strings.Split(strings.TrimSpace(string(rawTranscript)), "\n") {
			if i == 0 || strings.TrimSpace(line) == "" {
				continue
			}
			var entry transcript.Entry
			if err := json.Unmarshal([]byte(line), &entry); err != nil || entry.Turn.Kind == "" {
				continue
			}
			turn := entry.Turn
			if turn.Kind == schema.TurnUserInput {
				userTurns++
			}
			txt := turn.Message.Text()
			if strings.Contains(txt, "POST_COMPACT_ANSWER_99") {
				sawPostAnswer = true
			}
			if strings.Contains(txt, "INTERNAL_COMPACT_CHATTER_MUST_SUPPRESS") {
				sawSuppressed = true
			}
		}
		if userTurns != 1 {
			t.Fatalf("transcript user turns = %d, want 1 (no synthetic user bubbles)", userTurns)
		}
		if !sawPostAnswer {
			t.Fatal("transcript missing post-compaction continuation answer")
		}
		if sawSuppressed {
			t.Fatal("transcript leaked suppressed internal /compact chatter")
		}
	})

	t.Run("stop_wins_during_compact_step", func(t *testing.T) {
		gateDir := t.TempDir()
		turnReady := filepath.Join(gateDir, "turn-ready")
		turnGate := filepath.Join(gateDir, "turn-go")
		compactReady := filepath.Join(gateDir, "compact-ready")
		w, _, promptLog := startTestCompactionWorker(t, "stall-compact",
			"EVENER_COMPACT_PEER_TURN_READY="+turnReady,
			"EVENER_COMPACT_PEER_GATE="+turnGate,
			"EVENER_COMPACT_PEER_READY="+compactReady,
		)
		testwait.Until(t, "compact command advertised", func() bool {
			return w.compactCommandAvailable.Load()
		})

		if _, err := w.start(appwire.TurnStartParams{
			ClientMutationID: "mut-stop-compact",
			Input:            []appwire.InputItem{{Type: "text", Text: "USER_STOP_TURN"}},
		}); err != nil {
			t.Fatalf("w.start: %v", err)
		}
		testwait.Until(t, "peer received Turn 1", func() bool {
			_, err := os.Stat(turnReady)
			return err == nil
		})

		if res, err := w.fullHost.session.InvokeExternalTool(t.Context(), "cmp-stop", "compact_context", json.RawMessage(`{"note_to_self":"NOTE_SENTINEL_88"}`)); err != nil || res.IsError {
			t.Fatalf("compact_context: res=%+v err=%v", res, err)
		}
		if err := os.WriteFile(turnGate, []byte("go"), 0o600); err != nil {
			t.Fatalf("release gate: %v", err)
		}
		// Wait until /compact is in flight, then send Stop.
		testwait.Until(t, "/compact in flight", func() bool {
			_, err := os.Stat(compactReady)
			return err == nil
		})

		if _, err := w.interrupt(t.Context(), appwire.TurnInterruptParams{ClientMutationID: "mut-interrupt-compact"}); err != nil {
			t.Fatalf("w.interrupt: %v", err)
		}
		testwait.Until(t, "turn settled after Stop during /compact", func() bool {
			w.mu.Lock()
			defer w.mu.Unlock()
			return w.active == nil
		})

		// Step 2 continuation must never have been sent and pending compaction must be cleared.
		w.mu.Lock()
		remainingPending := w.pendingCompaction
		w.mu.Unlock()
		if remainingPending != nil {
			t.Fatalf("expected pendingCompaction cleared after Stop, got %+v", remainingPending)
		}
		prompts := readPeerPrompts(t, promptLog)
		if len(prompts) != 2 || prompts[1] != "/compact" {
			t.Fatalf("peer prompts = %#v, want [USER_STOP_TURN, /compact] with no continuation", prompts)
		}
	})

	t.Run("clear_only_clears_note_while_keeping_scheduled_compaction", func(t *testing.T) {
		w := newTestACPWorker(t)
		w.child = new(acpclient.Session)
		w.compactCommandAvailable.Store(true)
		w.active = &acpRun{id: "turn-clear-1", done: make(chan struct{})}

		if _, err := w.handleExternalCompaction(t.Context(), agent.ExternalCompactionRequest{
			NoteToSelf:             "NOTE_TO_DROP",
			CompactionInstructions: "KEEP_INSTR",
		}); err != nil {
			t.Fatalf("schedule compaction: %v", err)
		}
		if _, err := w.handleExternalCompaction(t.Context(), agent.ExternalCompactionRequest{ClearOnly: true}); err != nil {
			t.Fatalf("clear-only compaction: %v", err)
		}
		w.mu.Lock()
		pending := w.pendingCompaction
		w.mu.Unlock()
		if pending == nil || pending.NoteToSelf != "" || pending.CompactionInstructions != "KEEP_INSTR" {
			t.Fatalf("pendingCompaction = %+v, want cleared note with preserved CompactionInstructions", pending)
		}
	})

	t.Run("internal_compaction_fences_mutations_and_permissions", func(t *testing.T) {
		w := newTestACPWorker(t)
		w.child = new(acpclient.Session)
		w.autoApprovePermission = piFullAdapter{}.autoApprovePermission
		w.active = &acpRun{id: "turn-fence-1", internalCompaction: true, done: make(chan struct{})}
		if w.promptLive() {
			t.Fatal("promptLive() must be false during internalCompaction")
		}
		if got := w.activeTurnID(); got != "" {
			t.Fatalf("activeTurnID() = %q during internalCompaction, want empty", got)
		}
		resp, err := w.Permission(t.Context(), acp.RequestPermissionRequest{
			ToolCall: acp.ToolCallUpdate{ToolCallId: "tc-hidden", Title: acp.PatchSet("mcp__evener__shell")},
			Options:  []acp.PermissionOption{{OptionId: "allow_always", Name: "Always", Kind: acp.PermissionOptionKindAllowAlways}},
		})
		if err != nil || resp.Outcome.Cancelled == nil {
			t.Fatalf("Permission during internalCompaction = %+v (err=%v), want cancelled", resp.Outcome, err)
		}
	})
}
