package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/testwait"
)

func TestToolsOnlySessionLifecycleAndToolDispatch(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	stateDir := t.TempDir()

	// Seed a workspace file so read_file and edit_file exercise real execenv + readGuard.
	target := filepath.Join(workDir, "sample.txt")
	if err := os.WriteFile(target, []byte("alpha\nbeta\n"), 0o644); err != nil {
		t.Fatalf("write seed file: %v", err)
	}
	// Seed a tiny valid 1x1 PNG to verify ImageData round-trips out of read_file
	// without needing an Evener vision provider.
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
	imgPath := filepath.Join(workDir, "pixel.png")
	if err := os.WriteFile(imgPath, pngBytes, 0o644); err != nil {
		t.Fatalf("write seed png: %v", err)
	}

	var metaUpdates int
	var savedHumanNote = "PRESERVED_HUMAN_NOTE"
	var savedAgentNote string
	nameMap := map[string]string{
		"read_file": "mcp__evener__read_file",
		"edit_file": "mcp__evener__edit_file",
		"shell":     "mcp__evener__shell",
	}
	prof := provider.NewExternalHarnessProfile(provider.ExternalHarnessProfileOptions{
		HarnessID:        "test-harness",
		ToolNameMap:      nameMap,
		ToolResultImages: true,
	})
	sess, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		ToolsOnly:               true,
		StateDir:                stateDir,
		UserInstructionOverride: "SENTINEL_TOOLS_ONLY_PROMPT_42",
		ExternalUpdateMeta: func(update func(*schema.SessionMeta)) error {
			metaUpdates++
			m := schema.SessionMeta{HumanNote: savedHumanNote}
			update(&m)
			savedHumanNote = m.HumanNote
			savedAgentNote = m.AgentNote
			return nil
		},
		testOnly: testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession(ToolsOnly): %v", err)
	}
	defer sess.Close()
	if metaUpdates != 0 {
		t.Fatalf("NewSession(ToolsOnly) must not auto-save meta on init, got %d calls", metaUpdates)
	}

	// ProcessInput is refused with ErrToolsOnlySession.
	if _, err := sess.ProcessInput(t.Context(), "hi", nil); !errors.Is(err, ErrToolsOnlySession) {
		t.Fatalf("ProcessInput err = %v, want ErrToolsOnlySession", err)
	}

	// No competing transcript.jsonl or meta.json is written by a ToolsOnly session.
	if _, err := os.Stat(schema.SessionTranscriptPath(stateDir, sess.ID())); !os.IsNotExist(err) {
		t.Fatalf("expected no transcript.jsonl for ToolsOnly session, stat err = %v", err)
	}
	if _, err := os.Stat(schema.SessionMetaPath(stateDir, sess.ID())); !os.IsNotExist(err) {
		t.Fatalf("expected no direct meta.json overwrite for ToolsOnly session, stat err = %v", err)
	}

	// Tool registry omits communicate and compact_context (when ExternalCompaction is nil),
	// and retains core Evener tools.
	defs := sess.ExternalToolDefinitions()
	defNames := make([]string, 0, len(defs))
	for _, d := range defs {
		defNames = append(defNames, d.Name)
	}
	for _, want := range []string{"read_file", "edit_file", "write_file", "shell", "task_list", "notes_agent_set"} {
		if !slices.Contains(defNames, want) {
			t.Fatalf("ExternalToolDefinitions missing %q (got %v)", want, defNames)
		}
	}
	for _, forbidden := range []string{"communicate", "compact_context", "ask_user", "delegate", "delegate_send", "manage_worktree"} {
		if slices.Contains(defNames, forbidden) {
			t.Fatalf("ExternalToolDefinitions must omit %q in ToolsOnly mode", forbidden)
		}
	}
	// Job tool descriptions must never contain empty-backtick placeholders when resultToolName is empty.
	for _, d := range defs {
		if strings.Contains(d.Description, "``") {
			t.Fatalf("tool %q description contains empty-backtick placeholder: %q", d.Name, d.Description)
		}
	}

	// Frozen system prompt carries caller sentinel and has no ResultToolName.
	prompt := sess.SystemPrompt()
	if !strings.Contains(prompt, "SENTINEL_TOOLS_ONLY_PROMPT_42") {
		t.Fatalf("SystemPrompt missing caller sentinel")
	}

	// Dispatch via wire-mapped name (mcp__evener__read_file) and canonical name.
	readRes, err := sess.InvokeExternalTool(t.Context(), "call-read-1", "mcp__evener__read_file", json.RawMessage(`{"file_path":"sample.txt"}`))
	if err != nil {
		t.Fatalf("InvokeExternalTool(read_file): %v", err)
	}
	if readRes.IsError || readRes.ToolName != "read_file" || !strings.Contains(readRes.Output, "beta") {
		t.Fatalf("unexpected read_file result: %+v", readRes)
	}

	// Image read returns raw ImageData + image/png without a vision provider.
	imgRes, err := sess.InvokeExternalTool(t.Context(), "call-img-1", "read_file", json.RawMessage(`{"file_path":"pixel.png"}`))
	if err != nil {
		t.Fatalf("InvokeExternalTool(read_file image): %v", err)
	}
	if imgRes.IsError || len(imgRes.ImageData) == 0 || imgRes.ImageMediaType != "image/png" {
		t.Fatalf("expected image bytes and image/png, got isError=%v len=%d mime=%q out=%q", imgRes.IsError, len(imgRes.ImageData), imgRes.ImageMediaType, imgRes.Output)
	}

	// edit_file mutates the real file on disk.
	editRes, err := sess.InvokeExternalTool(t.Context(), "call-edit-1", "mcp__evener__edit_file", json.RawMessage(`{"file_path":"sample.txt","old_string":"beta","new_string":"gamma"}`))
	if err != nil || editRes.IsError {
		t.Fatalf("InvokeExternalTool(edit_file): res=%+v err=%v", editRes, err)
	}
	updated, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read updated file: %v", err)
	}
	if string(updated) != "alpha\ngamma\n" {
		t.Fatalf("updated file = %q, want %q", string(updated), "alpha\ngamma\n")
	}

	// notes_agent_set persists through ExternalUpdateMeta without clobbering HumanNote.
	noteRes, err := sess.InvokeExternalTool(t.Context(), "call-note-1", "notes_agent_set", json.RawMessage(`{"content":"SENTINEL_NOTE_99"}`))
	if err != nil || noteRes.IsError {
		t.Fatalf("InvokeExternalTool(notes_agent_set): res=%+v err=%v", noteRes, err)
	}
	if metaUpdates == 0 || savedAgentNote != "SENTINEL_NOTE_99" || savedHumanNote != "PRESERVED_HUMAN_NOTE" {
		t.Fatalf("ExternalUpdateMeta calls=%d agent=%q human=%q, want >=1, SENTINEL_NOTE_99, PRESERVED_HUMAN_NOTE", metaUpdates, savedAgentNote, savedHumanNote)
	}

	// dispatchedToolArgs must not retain payloads across external calls.
	sess.mu.Lock()
	retainedArgs := len(sess.dispatchedToolArgs)
	sess.mu.Unlock()
	if retainedArgs != 0 {
		t.Fatalf("dispatchedToolArgs retained %d entries after InvokeExternalTool, want 0", retainedArgs)
	}

	// Background shell AND task_list daemon steering both trigger SetNotifyFunc.
	var wakeCount atomic.Int64
	sess.SetNotifyFunc(func() {
		wakeCount.Add(1)
	})
	taskRes, err := sess.InvokeExternalTool(t.Context(), "call-task-1", "task_list", json.RawMessage(`{"add":[{"description":"Check steering wakeup","prompt":"Verify steering wake"}]}`))
	if err != nil || taskRes.IsError {
		t.Fatalf("InvokeExternalTool(task_list add): res=%+v err=%v", taskRes, err)
	}
	taskStartRes, err := sess.InvokeExternalTool(t.Context(), "call-task-2", "task_list", json.RawMessage(`{"update":[{"id":1,"status":"in_progress"}]}`))
	if err != nil || taskStartRes.IsError {
		t.Fatalf("InvokeExternalTool(task_list start): res=%+v err=%v", taskStartRes, err)
	}
	testwait.Until(t, "task_list steering wake notification", func() bool {
		return wakeCount.Load() > 0
	})
	var taskNotifs []ExternalNotification
	sess.DrainExternalNotifications(func(n ExternalNotification) error {
		taskNotifs = append(taskNotifs, n)
		return nil
	})
	if len(taskNotifs) == 0 {
		t.Fatal("expected task_list steering notification to drain")
	}
	beforeShellWakes := wakeCount.Load()
	shRes, err := sess.InvokeExternalTool(t.Context(), "call-sh-1", "mcp__evener__shell", json.RawMessage(`{"command":"printf 'BG_DONE_MARKER'","mode":"background"}`))
	if err != nil || shRes.IsError {
		t.Fatalf("InvokeExternalTool(shell background): res=%+v err=%v", shRes, err)
	}
	// ToolsOnly sessions have no communicate tool; background reminders must not instruct it.
	if strings.Contains(shRes.Output, "communicate") {
		t.Fatalf("ToolsOnly background shell output must not instruct communicate: %q", shRes.Output)
	}
	var notifs []ExternalNotification
	testwait.Until(t, "background shell completion notification", func() bool {
		if wakeCount.Load() <= beforeShellWakes {
			return false
		}
		sess.DrainExternalNotifications(func(n ExternalNotification) error {
			notifs = append(notifs, n)
			return nil
		})
		return len(notifs) > 0
	})
	if len(notifs) == 0 || notifs[0].Kind != events.SteeringKindNotification || !strings.Contains(notifs[0].Text, "BG_DONE_MARKER") {
		t.Fatalf("expected %q carrying BG_DONE_MARKER, got %+v", events.SteeringKindNotification, notifs)
	}
	// Draining must settle durable job notification delivery on disk.
	if recs, err := sess.jobManager.store.Load(); err != nil {
		t.Fatalf("load job store: %v", err)
	} else if rec := recs[notifs[0].JobID]; rec == nil || jobstore.ShouldDeliver(rec) {
		t.Fatalf("expected delivered job notification to settle delivery state, rec=%+v", rec)
	}

	// Delivery failure must requeue steering without losing it.
	if err := sess.steerKind("RETRY_STEER_MARKER", events.SteeringKindCurrentTask); err != nil {
		t.Fatalf("steerKind: %v", err)
	}
	sess.DrainExternalNotifications(func(ExternalNotification) error {
		return errors.New("transient failure")
	})
	var retried []ExternalNotification
	sess.DrainExternalNotifications(func(n ExternalNotification) error {
		retried = append(retried, n)
		return nil
	})
	if len(retried) != 1 || retried[0].Text != "RETRY_STEER_MARKER" {
		t.Fatalf("expected failed steering to requeue, got %+v", retried)
	}
}

func TestToolsOnlyChildEnforcesSubagentIsolation(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	prof := provider.NewExternalHarnessProfile(provider.ExternalHarnessProfileOptions{HarnessID: "antigravity"})
	sess, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		ToolsOnly:        true,
		ToolsOnlyChild:   true,
		DisableSubagents: true,
		NonInteractive:   true,
		MemoryStateRoot:  t.TempDir(),
		MemoryProjectID:  "proj-1",
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession(ToolsOnlyChild): %v", err)
	}
	defer sess.Close()

	defs := sess.ExternalToolDefinitions()
	defNames := make([]string, 0, len(defs))
	for _, d := range defs {
		defNames = append(defNames, d.Name)
	}
	for _, forbidden := range []string{"memory_write", "memory_edit", "memory_delete", "urls_add", "urls_remove", "manage_worktree", "job_watch", "ask_user", "delegate", "delegate_send", "communicate"} {
		if slices.Contains(defNames, forbidden) {
			t.Fatalf("ToolsOnlyChild must omit %q (got %v)", forbidden, defNames)
		}
	}
	if !slices.Contains(defNames, "read_file") || !slices.Contains(defNames, "memory_read") {
		t.Fatalf("ToolsOnlyChild should retain read_file and memory_read (got %v)", defNames)
	}

	// Background shell reminders on ToolsOnlyChild must not promise the root's
	// automatic wake loop or instruct communicate/job_watch.
	rootSess, err := NewSession(nil, prof, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{
		ToolsOnly:        true,
		DisableSubagents: true,
		testOnly:         testConfig{skipGitSnapshot: true},
	})
	if err != nil {
		t.Fatalf("NewSession(ToolsOnly root): %v", err)
	}
	defer rootSess.Close()
	childShell, err := sess.InvokeExternalTool(t.Context(), "child-bg-1", "shell", json.RawMessage(`{"command":"printf 'CHILD_BG'","mode":"background"}`))
	if err != nil || childShell.IsError {
		t.Fatalf("child background shell: res=%+v err=%v", childShell, err)
	}
	rootShell, err := rootSess.InvokeExternalTool(t.Context(), "root-bg-1", "shell", json.RawMessage(`{"command":"printf 'ROOT_BG'","mode":"background"}`))
	if err != nil || rootShell.IsError {
		t.Fatalf("root background shell: res=%+v err=%v", rootShell, err)
	}
	stripJobID := func(out string) string {
		start := strings.Index(out, "<system-reminder>")
		end := strings.Index(out, "</system-reminder>")
		if start < 0 || end < start {
			return ""
		}
		rem := out[start:end]
		if idx := strings.Index(rem, "log job:"); idx >= 0 {
			if closeIdx := strings.Index(rem[idx:], ")"); closeIdx >= 0 {
				rem = rem[:idx] + "log job:<id>" + rem[idx+closeIdx:]
			}
		}
		return rem
	}
	childRem := stripJobID(childShell.Output)
	rootRem := stripJobID(rootShell.Output)
	if childRem == "" || rootRem == "" {
		t.Fatalf("expected <system-reminder> on both child (%q) and root (%q)", childShell.Output, rootShell.Output)
	}
	if childRem == rootRem {
		t.Fatalf("ToolsOnlyChild background shell reminder must differ from ToolsOnly root wake-loop reminder: both=%q", childRem)
	}
	if strings.Contains(childRem, "communicate") || strings.Contains(childRem, "job_watch") {
		t.Fatalf("ToolsOnlyChild reminder must not instruct unavailable tools: %q", childRem)
	}
}

func TestInvokeExternalToolRefusesNativeSession(t *testing.T) {
	t.Parallel()
	sess := newTestSession(t)
	if _, err := sess.InvokeExternalTool(t.Context(), "call-native-1", "read_file", json.RawMessage(`{"file_path":"sample.txt"}`)); !errors.Is(err, ErrNotToolsOnlySession) {
		t.Fatalf("InvokeExternalTool on native session err = %v, want ErrNotToolsOnlySession", err)
	}
}
