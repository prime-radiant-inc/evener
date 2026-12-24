//go:build unix

package main

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/acpdelegate"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/schema"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpbridge"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/reviewmcp"
	"primeradiant.com/evener/internal/testfs"
)

func TestAntigravityFullAdapterPrepareLaunchStagesIsolatedAgent(t *testing.T) {
	t.Parallel()
	sessionDir := t.TempDir()
	sessionID := "session_agy_full_1"
	adapter, err := acpFullAdapterFor(acpprofile.Profile{ID: "antigravity", Agent: "agy"})
	if err != nil {
		t.Fatalf("acpFullAdapterFor(antigravity): %v", err)
	}
	if _, err := acpFullAdapterFor(acpprofile.Profile{ID: "unsupported-harness"}); err == nil {
		t.Fatal("expected unsupported harness to return an error")
	}

	cmd := exec.Command("/usr/bin/agy", "acp")
	tools := []reviewmcp.Tool{
		{
			Name:        "zeta_tool",
			Description: "SENTINEL_DESC_ZETA",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"z": map[string]any{"type": "string"}}},
		},
		{
			Name:        "alpha_tool",
			Description: "SENTINEL_DESC_ALPHA",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "integer"}}},
		},
	}
	if _, err := adapter.prepareLaunch(t.Context(), cmd, acpprofile.Profile{ID: "antigravity", Agent: "agy"}, sessionDir, sessionID, "SENTINEL_EVENER_PROMPT_BODY", tools); err != nil {
		t.Fatalf("prepareLaunch: %v", err)
	}

	stageDir := filepath.Join(sessionDir, "agy-stage")
	gitInfo, err := os.Stat(filepath.Join(stageDir, ".git"))
	if err != nil || !gitInfo.IsDir() {
		t.Fatalf("expected isolated .git directory under stage dir, err=%v", err)
	}
	agentName := "evener-" + sessionID
	agentPath := filepath.Join(stageDir, ".agents", "agents", agentName, "agent.md")
	raw, err := os.ReadFile(agentPath)
	if err != nil {
		t.Fatalf("read staged agent.md: %v", err)
	}
	text := string(raw)
	for _, want := range []string{
		"name: " + agentName,
		"mainAgent: true",
		"subagent: false",
		"excludeDefaultComponents: true",
		"tools: []",
		"SENTINEL_EVENER_PROMPT_BODY",
		"### `alpha_tool`",
		"### `zeta_tool`",
		`"a":{"type":"integer"}`,
		`"z":{"type":"string"}`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("staged agent.md missing %q", want)
		}
	}
	if strings.Index(text, "alpha_tool") > strings.Index(text, "zeta_tool") {
		t.Fatal("expected deterministic sorted tool catalog in staged agent.md")
	}

	wantTail := []string{
		"--agent", agentName,
		"--include-default-customizations=false",
		"--add-dir", stageDir,
		"--dangerously-skip-permissions",
	}
	if len(cmd.Args) < len(wantTail) || !slices.Equal(cmd.Args[len(cmd.Args)-len(wantTail):], wantTail) {
		t.Fatalf("cmd.Args = %v, want suffix %v", cmd.Args, wantTail)
	}
}

func TestACPUpdatesUnwrapAntigravityEvenerToolCall(t *testing.T) {
	t.Parallel()
	var emitted []events.SessionEvent
	var recorded []schema.Turn
	updates := newACPUpdates("turn-1", func(ev events.SessionEvent) {
		emitted = append(emitted, ev)
	}, func(_ string, turn schema.Turn) error {
		recorded = append(recorded, turn)
		return nil
	})
	updates.setToolUnwrapper(antigravityFullAdapter{}.unwrapToolCall)

	// Initial ToolCall arrives with empty RawInput, then ToolCallUpdate delivers
	// the call_mcp_tool payload targeting ServerName="evener".
	if err := updates.Apply(acp.SessionUpdate{
		ToolCall: &acp.SessionUpdateToolCall{
			ToolCallId: "tc-1",
			Name:       new("call_mcp_tool"),
			Title:      "MCP call",
			Status:     acp.ToolCallStatusPending,
		},
	}); err != nil {
		t.Fatalf("Apply ToolCall: %v", err)
	}
	if err := updates.Apply(acp.SessionUpdate{
		ToolCallUpdate: &acp.SessionToolCallUpdate{
			ToolCallId: "tc-1",
			RawInput:   acp.PatchSet(json.RawMessage(`{"ServerName":"evener","ToolName":"read_file","Arguments":{"file_path":"a.txt"}}`)),
			RawOutput:  acp.PatchSet(json.RawMessage(`"file-contents"`)),
			Status:     acp.PatchSet(acp.ToolCallStatusCompleted),
		},
	}); err != nil {
		t.Fatalf("Apply ToolCallUpdate: %v", err)
	}

	// Non-evener call_mcp_tool stays untouched.
	if err := updates.Apply(acp.SessionUpdate{
		ToolCall: &acp.SessionUpdateToolCall{
			ToolCallId: "tc-2",
			Name:       new("call_mcp_tool"),
			Title:      "Other MCP call",
			RawInput:   json.RawMessage(`{"ServerName":"thirdparty","ToolName":"ping","Arguments":{}}`),
			Status:     acp.ToolCallStatusCompleted,
		},
	}); err != nil {
		t.Fatalf("Apply other ToolCall: %v", err)
	}
	if err := updates.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}

	// Verify recorded turns for tc-1 unwrapped to read_file with unwrapped args.
	if len(recorded) < 4 {
		t.Fatalf("expected 4 recorded turns (2 calls x pair), got %d", len(recorded))
	}
	tc1Call := recorded[0].Message.Content[0].ToolCall
	if tc1Call == nil || tc1Call.Name != "read_file" || string(tc1Call.Arguments) != `{"file_path":"a.txt"}` {
		t.Fatalf("tc-1 recorded tool call = %+v, want read_file with unwrapped args", tc1Call)
	}
	tc1Res := recorded[1].Message.Content[0].ToolResult
	if tc1Res == nil || tc1Res.Name != "read_file" {
		t.Fatalf("tc-1 recorded tool result = %+v, want name read_file", tc1Res)
	}
	var state struct {
		ACP struct {
			Name string `json:"name"`
		} `json:"acp"`
	}
	if err := json.Unmarshal(tc1Res.ToolState, &state); err != nil || state.ACP.Name != "call_mcp_tool" {
		t.Fatalf("expected ToolState.acp.name to preserve raw call_mcp_tool, got %s (err=%v)", string(tc1Res.ToolState), err)
	}

	// Verify tc-2 was not unwrapped.
	tc2Call := recorded[2].Message.Content[0].ToolCall
	if tc2Call == nil || tc2Call.Name != "call_mcp_tool" {
		t.Fatalf("tc-2 recorded tool call = %+v, want call_mcp_tool", tc2Call)
	}

	// Verify live ToolCallEndData for tc-1 carries unwrapped name & args.
	var sawUnwrappedEnd bool
	for _, ev := range emitted {
		if end, ok := ev.Data.(events.ToolCallEndData); ok && end.CallID == "tc-1" {
			if end.ToolName != "read_file" || end.ArgumentsJSON != `{"file_path":"a.txt"}` {
				t.Fatalf("ToolCallEndData = %+v, want unwrapped read_file", end)
			}
			sawUnwrappedEnd = true
		}
	}
	if !sawUnwrappedEnd {
		t.Fatal("missing unwrapped ToolCallEndData for tc-1")
	}
}

func TestACPMCPServiceFullModeLifecycleAndStreaming(t *testing.T) {
	// Not parallel: overrides acpFullProgressInterval and XDG_STATE_HOME.
	oldInterval := acpFullProgressInterval
	acpFullProgressInterval = 15 * time.Millisecond
	t.Cleanup(func() { acpFullProgressInterval = oldInterval })

	workDir := t.TempDir()
	stateDir := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateDir)

	if err := os.WriteFile(filepath.Join(workDir, "note.txt"), []byte("before\n"), 0o644); err != nil {
		t.Fatalf("write note.txt: %v", err)
	}
	pngBytes := []byte{
		0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a,
		0x00, 0x00, 0x00, 0x0d, 0x49, 0x48, 0x44, 0x52,
		0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
		0x08, 0x02, 0x00, 0x00, 0x00, 0x90, 0x77, 0x53,
		0xde, 0x00, 0x00, 0x00, 0x0c, 0x49, 0x44, 0x41,
		0x54, 0x08, 0xd7, 0x63, 0xf8, 0xcf, 0xc0, 0x00,
		0x00, 0x03, 0x01, 0x01, 0x00, 0x18, 0xdd, 0x8d,
		0xb0, 0x00, 0x00, 0x00, 0x00, 0x49, 0x45, 0x4e,
		0x44, 0xae, 0x42, 0x60, 0x82,
	}
	if err := os.WriteFile(filepath.Join(workDir, "dot.png"), pngBytes, 0o644); err != nil {
		t.Fatalf("write dot.png: %v", err)
	}

	sessionID := identifier.MustNewSessionID()
	store, err := acpbridge.Open(stateDir, sessionID, "antigravity", workDir)
	if err != nil {
		t.Fatalf("acpbridge.Open: %v", err)
	}
	defer func() { _ = store.Close() }()
	// Seed existing whiteboard notes and URLs as on a resumed session to prove
	// openACPFullHost + notes_agent_set + Close never wipe HumanNote or URLs.
	if err := store.UpdateMeta(func(m *schema.SessionMeta) {
		m.HumanNote = "KEEP_HUMAN_NOTE"
		m.AgentNote = "PRIOR_AGENT_NOTE"
		m.SessionURLs = []schema.SessionURL{{ID: "u1", URL: "https://example.com", Label: "Ex"}}
	}); err != nil {
		t.Fatalf("seed meta: %v", err)
	}

	tasks := taskpkg.NewTaskStore(stateDir, sessionID)
	var live atomic.Bool
	listen := func(ctx context.Context, network, addr string) (net.Listener, error) {
		var lc net.ListenConfig
		return lc.Listen(ctx, network, addr)
	}
	svc, err := startACPMCPService(t.Context(), listen, acpMCPPolicy{fullEver: true}, live.Load, nil, workDir, stateDir, sessionID, tasks, nil, nil)
	if err != nil {
		t.Fatalf("startACPMCPService: %v", err)
	}
	defer svc.Close()
	svc.bindStore(store)

	host, err := openACPFullHost(acpFullHostOptions{
		ctx:             t.Context(),
		profile:         acpprofile.Profile{ID: "antigravity", Agent: "agy"},
		cwd:             workDir,
		stateDir:        stateDir,
		sessionID:       sessionID,
		memoryProjectID: "proj-full-test",
		tasks:           tasks,
		updateMeta:      svc.updateMetaThroughStore,
	})
	if err != nil {
		t.Fatalf("openACPFullHost: %v", err)
	}
	defer host.Close()
	// Opening the ToolsOnly host must not wipe persisted notes or URLs on disk.
	metaAfterOpen, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("LoadSessionMeta after open: %v", err)
	}
	if metaAfterOpen.HumanNote != "KEEP_HUMAN_NOTE" || metaAfterOpen.AgentNote != "PRIOR_AGENT_NOTE" || len(metaAfterOpen.SessionURLs) != 1 {
		t.Fatalf("openACPFullHost clobbered persisted meta: %+v", metaAfterOpen)
	}
	host.session.SyncExternalNotes(metaAfterOpen.HumanNote, metaAfterOpen.AgentNote, metaAfterOpen.SessionURLs)
	svc.bindFullHost(host.session)

	relay := relayForACPService(t, svc)

	// /tools works before commit and lists full Evener tools without communicate/delegate/ask_user.
	tools, err := relay.Tools(t.Context())
	if err != nil {
		t.Fatalf("relay.Tools: %v", err)
	}
	toolNames := make([]string, 0, len(tools))
	for _, td := range tools {
		toolNames = append(toolNames, td.Name)
	}
	for _, want := range []string{"read_file", "edit_file", "shell", "memory_write", "notes_agent_set", "find_session_transcripts", "ask_user"} {
		if !slices.Contains(toolNames, want) {
			t.Fatalf("/tools missing %q", want)
		}
	}
	for _, forbidden := range []string{"communicate", "compact_context", "delegate", "delegate_send"} {
		if slices.Contains(toolNames, forbidden) {
			t.Fatalf("/tools must omit %q", forbidden)
		}
	}

	// Pre-commit call is refused with binding refusal code.
	ans, err := relay.Call(t.Context(), reviewmcp.CallRequest{Tool: "read_file", Arguments: json.RawMessage(`{"file_path":"note.txt"}`)}, nil)
	if err != nil || ans.Code != acpMCPBindingRefusalCode {
		t.Fatalf("pre-commit answer = %+v err=%v, want code %d", ans, err, acpMCPBindingRefusalCode)
	}

	svc.markCommitted()

	// Unknown tool returns not-implemented refusal code.
	ans, err = relay.Call(t.Context(), reviewmcp.CallRequest{Tool: "nonexistent_tool", Arguments: json.RawMessage(`{}`)}, nil)
	if err != nil || ans.Code != acpMCPNotImplementedRefusalCode {
		t.Fatalf("unknown tool answer = %+v err=%v, want code %d", ans, err, acpMCPNotImplementedRefusalCode)
	}

	// Read-only tools work even when promptLive is false, and image read returns ImageContent.
	ans, err = relay.Call(t.Context(), reviewmcp.CallRequest{Tool: "read_file", Arguments: json.RawMessage(`{"file_path":"note.txt"}`)}, nil)
	if err != nil || ans.Result == nil || ans.Result.IsError {
		t.Fatalf("read_file answer = %+v err=%v", ans, err)
	}
	findAns, err := relay.Call(t.Context(), reviewmcp.CallRequest{Tool: "find_session_transcripts", Arguments: json.RawMessage(`{}`)}, nil)
	if err != nil || findAns.Result == nil || findAns.Result.IsError {
		t.Fatalf("find_session_transcripts while idle answer = %+v err=%v", findAns, err)
	}
	imgAns, err := relay.Call(t.Context(), reviewmcp.CallRequest{Tool: "read_file", Arguments: json.RawMessage(`{"file_path":"dot.png"}`)}, nil)
	if err != nil || imgAns.Result == nil || imgAns.Result.IsError {
		t.Fatalf("read_file image answer = %+v err=%v", imgAns, err)
	}
	var sawPNG bool
	for _, c := range imgAns.Result.Content {
		if img, ok := c.(*mcp.ImageContent); ok && img.MIMEType == "image/png" && len(img.Data) > 0 {
			sawPNG = true
		}
	}
	if !sawPNG {
		t.Fatalf("expected image/png ImageContent in full-mode read_file result, got %#v", imgAns.Result.Content)
	}

	// Mutating tool refused when promptLive is false.
	ans, err = relay.Call(t.Context(), reviewmcp.CallRequest{
		Tool:      "edit_file",
		Arguments: json.RawMessage(`{"file_path":"note.txt","old_string":"before","new_string":"after"}`),
	}, nil)
	if err != nil || ans.Code != acpMCPLivePromptRefusalCode {
		t.Fatalf("idle mutating tool answer = %+v err=%v, want code %d", ans, err, acpMCPLivePromptRefusalCode)
	}

	// With promptLive true, edit_file mutates the real file on disk.
	live.Store(true)
	ans, err = relay.Call(t.Context(), reviewmcp.CallRequest{
		Tool:      "edit_file",
		Arguments: json.RawMessage(`{"file_path":"note.txt","old_string":"before","new_string":"after"}`),
	}, nil)
	if err != nil || ans.Result == nil || ans.Result.IsError {
		t.Fatalf("live edit_file answer = %+v err=%v", ans, err)
	}
	updated, err := os.ReadFile(filepath.Join(workDir, "note.txt"))
	if err != nil || string(updated) != "after\n" {
		t.Fatalf("updated note.txt = %q (err=%v), want %q", string(updated), err, "after\n")
	}

	// notes_agent_set persists AgentNote without clobbering HumanNote or SessionURLs.
	noteAns, err := relay.Call(t.Context(), reviewmcp.CallRequest{
		Tool:      "notes_agent_set",
		Arguments: json.RawMessage(`{"content":"UPDATED_AGENT_NOTE"}`),
	}, nil)
	if err != nil || noteAns.Result == nil || noteAns.Result.IsError {
		t.Fatalf("notes_agent_set answer = %+v err=%v", noteAns, err)
	}
	metaAfterNote, err := schema.LoadSessionMeta(stateDir, sessionID)
	if err != nil {
		t.Fatalf("LoadSessionMeta after notes_agent_set: %v", err)
	}
	if metaAfterNote.HumanNote != "KEEP_HUMAN_NOTE" || metaAfterNote.AgentNote != "UPDATED_AGENT_NOTE" || len(metaAfterNote.SessionURLs) != 1 {
		t.Fatalf("notes_agent_set clobbered meta: %+v", metaAfterNote)
	}

	// Streaming progress updates arrive during a shell command longer than acpFullProgressInterval.
	var progressMu sync.Mutex
	var progressCount int
	shAns, err := relay.Call(t.Context(), reviewmcp.CallRequest{
		Tool:      "shell",
		Arguments: json.RawMessage(`{"command":"sleep 0.08 && printf 'STREAM_OK'"}`),
	}, func(u reviewmcp.ProgressUpdate) {
		progressMu.Lock()
		progressCount++
		progressMu.Unlock()
	})
	if err != nil || shAns.Result == nil || shAns.Result.IsError {
		t.Fatalf("shell answer = %+v err=%v", shAns, err)
	}
	progressMu.Lock()
	gotProgress := progressCount
	progressMu.Unlock()
	if gotProgress == 0 {
		t.Fatal("expected at least one streaming progress update during shell execution")
	}

	// memory_write with aliased "path" writes exact audited page into mcp-memory-audit.jsonl.
	memAns, err := relay.Call(t.Context(), reviewmcp.CallRequest{
		Tool:      "memory_write",
		Arguments: json.RawMessage(`{"path":"full-check.md","when":"When checking full mode","content":"# Fact\nMEM_BODY_42","scope":"personal"}`),
	}, nil)
	if err != nil || memAns.Result == nil || memAns.Result.IsError {
		t.Fatalf("memory_write answer = %+v err=%v", memAns, err)
	}
	sessionDir, err := schema.SessionDir(stateDir, sessionID)
	if err != nil {
		t.Fatalf("SessionDir: %v", err)
	}
	auditBytes, err := os.ReadFile(filepath.Join(sessionDir, mcpMemoryAuditName))
	if err != nil {
		t.Fatalf("read audit journal: %v", err)
	}
	auditText := string(auditBytes)
	if !strings.Contains(auditText, `"phase":"attempt"`) || !strings.Contains(auditText, `"phase":"result"`) || !strings.Contains(auditText, `"outcome":"ok"`) || !strings.Contains(auditText, `"path":"full-check.md"`) {
		t.Fatalf("unexpected memory audit journal contents: %s", auditText)
	}

	// Revoked full binding keeps listing tools but refuses execution.
	revokedSvc, err := startACPMCPService(t.Context(), listen, acpMCPPolicy{fullEver: true, fullRevoked: true}, live.Load, nil, workDir, stateDir, sessionID, tasks, nil, nil)
	if err != nil {
		t.Fatalf("startACPMCPService(revoked): %v", err)
	}
	defer revokedSvc.Close()
	revokedSvc.bindFullHost(host.session)
	revokedSvc.markCommitted()
	revokedRelay := relayForACPService(t, revokedSvc)
	revokedTools, err := revokedRelay.Tools(t.Context())
	if err != nil || len(revokedTools) == 0 {
		t.Fatalf("revoked /tools should still list tools, got len=%d err=%v", len(revokedTools), err)
	}
	revokedAns, err := revokedRelay.Call(t.Context(), reviewmcp.CallRequest{Tool: "read_file", Arguments: json.RawMessage(`{"file_path":"note.txt"}`)}, nil)
	if err != nil || revokedAns.Code != acpMCPBindingRefusalCode {
		t.Fatalf("revoked call answer = %+v err=%v, want code %d", revokedAns, err, acpMCPBindingRefusalCode)
	}
}

func TestACPFullModeDelegateDriverGivesChildOwnEvenerMCP(t *testing.T) {
	// Not parallel: sets XDG_STATE_HOME for acpprofile.Lookup.
	stateRoot := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateRoot)
	stateDir := t.TempDir()
	workDir := testfs.CanonicalTempDir(t)

	// Point a manual "antigravity" profile at our own test binary running
	// TestServeACPWirePeer in acp-wire-peer mode. Because prepareLaunch appends
	// flags after profile args, pass the peer sentinel via a wrapper script that
	// captures argv and execs the test binary with acp-wire-peer last.
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	argvCapture := filepath.Join(t.TempDir(), "child-argv.txt")
	wrapper := filepath.Join(t.TempDir(), "fake-agy.sh")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argvCapture + "\nexec " + exe + " -test.run=^TestServeACPWirePeer$ -- acp-wire-peer\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}
	evenerState := filepath.Join(stateRoot, "evener")
	if err := os.MkdirAll(evenerState, 0o700); err != nil {
		t.Fatalf("mkdir evener state: %v", err)
	}
	registry := "[[harness]]\nid = \"antigravity\"\ncommand = \"" + wrapper + "\"\nargs = [\"acp\"]\n\n[mcp.antigravity]\nmode = \"full\"\n"
	if err := os.WriteFile(filepath.Join(evenerState, "acp-harnesses.toml"), []byte(registry), 0o600); err != nil {
		t.Fatalf("write acp-harnesses.toml: %v", err)
	}

	driver := newACPDelegateDriver(stateDir, workDir)
	driver.fullMode = true
	defer driver.closeAll()

	parentSessionID := identifier.MustNewSessionID()
	childSessionID := identifier.MustNewSessionID()
	child := acpdelegate.Child{
		ChildID:              "dlg_full_1",
		ChildSessionID:       childSessionID,
		ParentSessionID:      parentSessionID,
		JobTreeRootSessionID: parentSessionID,
		Harness:              "antigravity",
		Name:                 "worker",
		WorkingDir:           workDir,
		Brief:                "hello child",
		Generation:           1,
	}
	ending, err := driver.Spawn(t.Context(), child)
	if err != nil {
		t.Fatalf("driver.Spawn: err=%v ending=%+v", err, ending)
	}
	if ending.Status != acpdelegate.OutcomeCompleted {
		t.Fatalf("ending = %+v, want completed", ending)
	}

	// Verify the child received staged antigravity launch flags.
	argvRaw, err := os.ReadFile(argvCapture)
	if err != nil {
		t.Fatalf("read captured child argv: %v", err)
	}
	argv := strings.Fields(string(argvRaw))
	for _, want := range []string{"--agent", "evener-" + child.ChildSessionID, "--include-default-customizations=false", "--dangerously-skip-permissions"} {
		if !slices.Contains(argv, want) {
			t.Fatalf("child argv %v missing %q", argv, want)
		}
	}

	// Verify the child received Evener's stdio MCP server in session/new.
	mcpRaw, err := os.ReadFile(filepath.Join(workDir, "session-new-mcp.json"))
	if err != nil {
		t.Fatalf("read session-new-mcp.json: %v", err)
	}
	var servers []struct {
		Name    string   `json:"name"`
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}
	if err := json.Unmarshal(mcpRaw, &servers); err != nil {
		t.Fatalf("decode session-new-mcp.json: %v (%s)", err, string(mcpRaw))
	}
	if len(servers) != 1 || servers[0].Name != "evener" || !slices.Equal(servers[0].Args, []string{"acp-mcp-helper"}) {
		t.Fatalf("expected child to receive evener MCP server, got %+v", servers)
	}

	// Verify the child's staged agent.md enforces subagent isolation.
	childDir, err := schema.SessionDir(stateDir, child.ChildSessionID)
	if err != nil {
		t.Fatalf("SessionDir: %v", err)
	}
	agentRaw, err := os.ReadFile(filepath.Join(childDir, "agy-stage", ".agents", "agents", "evener-"+child.ChildSessionID, "agent.md"))
	if err != nil {
		t.Fatalf("read child staged agent.md: %v", err)
	}
	agentText := string(agentRaw)
	if !strings.Contains(agentText, "### `read_file`") {
		t.Fatal("child staged agent.md missing read_file tool")
	}
	for _, forbidden := range []string{"ask_user", "memory_write", "memory_edit", "memory_delete", "urls_add", "urls_remove", "manage_worktree", "job_watch"} {
		if strings.Contains(agentText, "### `"+forbidden+"`") {
			t.Fatalf("child staged agent.md must omit %q for delegated subagent", forbidden)
		}
	}
}

func relayForACPService(t *testing.T, svc *acpMCPService) reviewmcp.Relay {
	t.Helper()
	t.Setenv(reviewmcp.AddrEnv, svc.addr)
	t.Setenv(reviewmcp.GrantEnv, svc.grant)
	relay, ok := reviewmcp.RelayFromEnv()
	if !ok {
		t.Fatal("RelayFromEnv returned false")
	}
	return relay
}

func TestACPFullMemoryFilePathArgMatchesRepairPrecedence(t *testing.T) {
	t.Parallel()
	if got := acpFullMemoryFilePathArg(map[string]any{"filename": "real.md", "path": "decoy.md"}); got != "real.md" {
		t.Fatalf("got %q, want real.md (sorted alias precedence)", got)
	}
	if got := acpFullMemoryFilePathArg(map[string]any{"file_path": "", "path": "decoy.md"}); got != "" {
		t.Fatalf("got %q, want empty when canonical file_path key is present", got)
	}
	if got := acpFullMemoryFilePathArg(map[string]any{"filepath": "mid.md", "path": "low.md"}); got != "mid.md" {
		t.Fatalf("got %q, want mid.md", got)
	}
}

func TestFullToolResultAnswerUsesEmbeddedResourceForNonImageMedia(t *testing.T) {
	t.Parallel()
	ans := fullToolResultAnswer(agent.ExternalToolResult{
		CallID:         "call-pdf-1",
		ToolName:       "read_file",
		Output:         "PDF summary",
		ImageData:      []byte("%PDF-1.4"),
		ImageMediaType: "application/pdf",
	})
	if ans.Result == nil || len(ans.Result.Content) != 2 {
		t.Fatalf("expected 2 content parts, got %+v", ans.Result)
	}
	if _, isImg := ans.Result.Content[1].(*mcp.ImageContent); isImg {
		t.Fatal("application/pdf must not be emitted as mcp.ImageContent")
	}
	res, ok := ans.Result.Content[1].(*mcp.EmbeddedResource)
	if !ok || res.Resource == nil || res.Resource.MIMEType != "application/pdf" {
		t.Fatalf("expected EmbeddedResource with application/pdf, got %#v", ans.Result.Content[1])
	}
}
