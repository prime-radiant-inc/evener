//go:build evenerfuzz

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/transcriptview"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/fuzz/schemagen"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// FuzzSessionCompactionLifecycle drives the two Session-owned forced
// compaction entrances: an explicit idle Compact call and a compact-tool request
// consumed at a turn tail. The context manager itself has focused fuzz coverage;
// this target covers the Session lifecycle around it: copying history, emitting
// events, consuming the one-shot request, resetting the self-compact latch, and
// handing pinned notes and active goals forward.
//
// The only model boundary is an agenttest.ScriptedAdapter used by the real
// summarizer. The session uses a FakeClock and DenyEnv with an empty StateDir, so
// the target cannot use a provider, filesystem, network, shell, or process.
//
// Oracles:
//   - compaction reduces a history larger than PreserveRecentTurns and uses the
//     scripted summarizer;
//   - a pending force request is consumed exactly once and never leaks into the
//     next round;
//   - a pinned note is handed off exactly once and then cleared;
//   - an active goal remains active and is re-injected as steering;
//   - every compaction resets the self-compact nudge latch and emits a checkpoint
//     event; and
//   - rerunning the same byte program yields the same observable trace.
//
// This is intentionally a new target rather than an extension of
// FuzzLifecycleSequence: its state model distinguishes the explicit Compact API
// from the tool-round request tail, an invariant the broad turn-loop artifact
// does not retain.
func FuzzSessionCompactionLifecycle(f *testing.F) {
	for _, seed := range [][]byte{
		{0, 0, 0, 0, 0, 1}, // direct compaction, no handoff state
		{1, 1, 1, 1, 2, 3}, // pending request, pinned note, active goal
		{2, 2, 0, 1, 4, 5}, // direct compaction, pinned note
		{3, 0, 1, 1, 6, 7}, // pending request, active goal
		{},
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		program := sclDecode(data)
		first := sclRun(t, program)
		second := sclRun(t, program)
		if first != second {
			t.Fatalf("compaction lifecycle was not deterministic:\nfirst=%+v\nsecond=%+v", first, second)
		}
	})
}

type sclProgram struct {
	forceRequest bool
	note         string
	withGoal     bool
	historyLen   int
	instructions string
	seed         uint64
}

func sclDecode(data []byte) sclProgram {
	byteAt := func(i int) byte {
		if i >= len(data) {
			return 0
		}
		return data[i]
	}
	notes := []string{"", "SCL retain API boundary", "SCL retain migration state"}
	instructions := []string{"", "retain exact facts", "prefer concise checkpoint"}
	p := sclProgram{
		forceRequest: byteAt(0)&1 != 0,
		note:         notes[int(byteAt(1))%len(notes)],
		withGoal:     byteAt(2)&1 != 0,
		historyLen:   8 + int(byteAt(3)%16),
		instructions: instructions[int(byteAt(4))%len(instructions)],
	}
	for i := 0; i < 8; i++ {
		p.seed |= uint64(byteAt(5+i)) << (8 * i)
	}
	return p
}

type sclTrace struct {
	HistoryLen        int
	SummaryRequests   int
	CheckpointEvents  int
	NoteSteering      int
	GoalSteering      int
	NoteEvents        int
	GoalStatus        string
	GoalPresent       bool
	ForcePending      bool
	NudgeStillLatched bool
}

const sclGoalObjective = "SCL preserve active goal"

func sclRun(t *testing.T, p sclProgram) sclTrace {
	t.Helper()
	sess, adapter := sclNewSession(t, p)

	before := sclSeedHistory(sess, p.historyLen)
	if p.note != "" {
		sess.setPinnedNote(p.note)
	}
	if p.withGoal {
		started, err := sess.SetGoal(context.Background(), sclGoalObjective)
		if err != nil || started {
			t.Fatalf("SetGoal = started:%v err:%v, want armed without kick", started, err)
		}
	}
	// Each compaction path must clear this per-cycle latch through the shared
	// compaction emit function, rather than relying on a caller to reset it.
	sess.mu.Lock()
	sess.nudgedSinceCompact = true
	sess.mu.Unlock()

	if p.forceRequest {
		if err := sess.requestForceCompact(p.instructions); err != nil {
			t.Fatalf("requestForceCompact: %v", err)
		}
		sess.applyPendingForceCompact(context.Background())
	} else if err := sess.Compact(context.Background()); err != nil {
		t.Fatalf("Compact: %v", err)
	}

	history := sclHistory(sess)
	if len(history) >= before {
		t.Fatalf("compaction did not reduce history: before=%d after=%d", before, len(history))
	}
	if got := len(adapter.Requests()); got == 0 {
		t.Fatal("compaction never reached the scripted summarizer")
	}
	if _, ok := sess.takeForceRequest(); ok {
		t.Fatal("compaction left a force request pending for a later round")
	}
	sess.mu.Lock()
	forcePending := sess.forceRequested || sess.pendingInstructions != ""
	nudgeStillLatched := sess.nudgedSinceCompact
	sess.mu.Unlock()
	if forcePending {
		t.Fatal("compaction retained force-request state")
	}
	if nudgeStillLatched {
		t.Fatal("compaction did not reset the self-compact nudge latch")
	}

	noteSteering := sclCountSteering(history, renderNoteHandoff(p.note))
	if p.note == "" {
		if noteSteering != 0 {
			t.Fatalf("empty note produced %d note handoffs", noteSteering)
		}
	} else {
		if got := sess.pinnedNote(); got != "" {
			t.Fatalf("pinned note survived its one-shot compaction handoff: %q", got)
		}
		if noteSteering != 1 {
			t.Fatalf("note handoffs = %d, want 1", noteSteering)
		}
	}

	goalSteering := sclCountSteeringContaining(history, sclGoalObjective)
	status, _, goalPresent := sess.GoalStatus()
	if p.withGoal {
		if !goalPresent || status != "active" {
			t.Fatalf("compaction changed active goal: present=%v status=%q", goalPresent, status)
		}
		if goalSteering != 1 {
			t.Fatalf("goal steering turns = %d, want 1", goalSteering)
		}
	} else if goalPresent || goalSteering != 0 {
		t.Fatalf("compaction invented goal state: present=%v steering=%d", goalPresent, goalSteering)
	}

	// All events fit comfortably in the Session's fixed buffer for this compact
	// fixture, so close before draining to avoid a concurrent collector or timing
	// oracle.
	sess.Close()
	checkpointEvents, noteEvents := sclCompactionEvents(sess, p.note)
	if checkpointEvents == 0 {
		t.Fatal("compaction emitted no checkpoint event")
	}
	if p.note == "" {
		if noteEvents != 0 {
			t.Fatalf("empty note emitted %d steering events", noteEvents)
		}
	} else if noteEvents != 1 {
		t.Fatalf("note steering events = %d, want 1", noteEvents)
	}

	return sclTrace{
		HistoryLen:        len(history),
		SummaryRequests:   len(adapter.Requests()),
		CheckpointEvents:  checkpointEvents,
		NoteSteering:      noteSteering,
		GoalSteering:      goalSteering,
		NoteEvents:        noteEvents,
		GoalStatus:        status,
		GoalPresent:       goalPresent,
		ForcePending:      forcePending,
		NudgeStillLatched: nudgeStillLatched,
	}
}

func sclNewSession(t *testing.T, p sclProgram) (*Session, *agenttest.ScriptedAdapter) {
	t.Helper()
	adapter := &agenttest.ScriptedAdapter{
		Provider: "openai",
		// Plain text with a summary section: a communicate reply has no text,
		// and the summarizer rejects a reply without a filled section.
		Responder: func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("## Progress\nSCL scripted summary")}
		},
	}
	client := llm.NewClient()
	client.Register(adapter)
	clk := agenttest.NewFakeClock()
	cfg := SessionConfig{
		clock: clk,
		testOnly: testConfig{
			skipGitSnapshot:     true,
			minimalSystemPrompt: true,
			noSyncJobStore:      true,
			environmentInfo:     sclEnvironmentInfo,
		},
	}
	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), &agenttest.DenyEnv{
		WorkDir: t.TempDir(),
		Seed:    p.seed,
	}, cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess, adapter
}

func sclEnvironmentInfo(env execenv.ExecutionEnvironment, clk clock.Clock) schema.EnvironmentInfo {
	return schema.EnvironmentInfo{
		WorkingDir: env.WorkingDirectory(),
		Platform:   "compaction-fuzz",
		OSVersion:  "deny-env",
		Today:      clk.Now().UTC().Format("2006-01-02"),
	}
}

func sclSeedHistory(sess *Session, n int) int {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	for i := 0; i < n; i++ {
		sess.history = append(sess.history, schema.NewTurn(schema.TurnUserInput, llm.User("SCL history turn")))
	}
	return len(sess.history)
}

func sclHistory(sess *Session) []schema.Turn {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return append([]schema.Turn(nil), sess.history...)
}

func sclCountSteering(history []schema.Turn, text string) int {
	count := 0
	for _, turn := range history {
		if turn.Kind == schema.TurnSteering && turn.Message.Text() == text {
			count++
		}
	}
	return count
}

func sclCountSteeringContaining(history []schema.Turn, needle string) int {
	count := 0
	for _, turn := range history {
		if turn.Kind == schema.TurnSteering && strings.Contains(turn.Message.Text(), needle) {
			count++
		}
	}
	return count
}

func sclCompactionEvents(sess *Session, note string) (checkpointEvents, noteEvents int) {
	wantNote := renderNoteHandoff(note)
	for event := range sess.Events() {
		switch data := event.Data.(type) {
		case events.ContextCompactionData:
			if data.Layer == "checkpoint" {
				checkpointEvents++
			}
		case events.SteeringInjectedData:
			if note != "" && data.Text == wantNote {
				noteEvents++
			}
		}
	}
	return checkpointEvents, noteEvents
}

// FuzzSessionRestoreCloseStatusProgram drives the restore, managed-worktree
// close, and status surfaces through test-owned state. The worktree portion
// uses the package's scripted Git boundary plus structural .git fixtures, so
// no shell or Git process can run; the ordinary session uses a scripted LLM,
// DenyEnv, and FakeClock. Its oracles protect re-entry ownership, close-time
// unlock, persisted runtime settings, and status projection bounds.
func FuzzSessionRestoreCloseStatusProgram(f *testing.F) {
	for _, seed := range [][]byte{
		{0, 0, 0},   // empty re-entry, managed close, gpt-5.3
		{1, 1, 1},   // missing worktree, managed close, gpt-4.1
		{2, 0, 2},   // non-managed re-entry
		{3, 1, 3},   // managed unlocked re-entry
		{4, 0, 4},   // managed own-lock adoption
		{5, 1, 5},   // foreign-lock refusal
		{6, 0, 6},   // unregistered-worktree refusal
		{7, 1, 7},   // porcelain failure refusal
		{8, 2, 8},   // non-local restore, missing-sidecar disposal
		{9, 3, 9},   // ordinary non-managed re-entry (b476b5e72 deleted the second-porcelain-read branch this covered), unverifiable disposal
		{10, 4, 10}, // relock failure, foreign-lock preservation
		{11, 5, 11}, // restore without fallback root, unlock failure
		{3, 6, 12},  // init lock-state failure
		{4, 7, 13},  // init relock failure
		{5, 8, 14},  // missing lane at close, foreign init lock
		{6, 9, 15},  // unlocked close residue, tracked-init no-op
		{7, 10, 16}, // branch cleanup failure
		{4, 11, 17}, // pre-remove close hook
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		mode := srspByte(data, 0) % 12
		srspRestoreWorktree(t, mode)
		srspCloseWorktree(t)
		srspInitWorktree(t, srspByte(data, 2)%8)
		srspRuntimeAndStatus(t, srspByte(data, 2))
	})
}

func srspByte(data []byte, index int) byte {
	if index >= len(data) {
		return 0
	}
	return data[index]
}

func srspRestoreWorktree(t *testing.T, mode byte) {
	t.Helper()
	h := newScriptedWorktreeSession(t)
	if mode == 0 {
		h.s.resumeWorktreeReentry(schema.SessionMeta{})
		if got := h.s.currentEnv().WorkingDirectory(); got != h.root {
			t.Fatalf("empty worktree restore changed root to %q, want %q", got, h.root)
		}
		return
	}
	if mode == 1 {
		ghost := filepath.Join(h.root, "missing-lane")
		h.s.resumeWorktreeReentry(schema.SessionMeta{WorktreePath: ghost, WorktreeManaged: true, WorktreeRestoreRoot: h.root})
		if got := h.s.currentEnv().WorkingDirectory(); got != h.root {
			t.Fatalf("missing worktree restore landed at %q, want %q", got, h.root)
		}
		return
	}
	if mode == 8 {
		h.s.mu.Lock()
		h.s.env = &timeoutEnv{wd: h.root}
		h.s.mu.Unlock()
		h.s.resumeWorktreeReentry(schema.SessionMeta{WorktreePath: h.root})
		if _, ok := h.s.currentEnv().(*timeoutEnv); !ok {
			t.Fatal("non-local restore replaced the execution environment")
		}
		return
	}

	out, err := h.exec(map[string]any{"operation": "create", "name": "srsp-reentry"})
	if err != nil {
		t.Fatalf("create scripted worktree: %v", err)
	}
	path, ok := out["path"].(string)
	if !ok || path == "" {
		t.Fatalf("create path = %#v", out["path"])
	}
	entry := h.git.entry(path)
	if entry == nil {
		t.Fatalf("created worktree %q missing from scripted Git", path)
	}
	local, ok := h.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	if !ok {
		t.Fatal("scripted worktree session did not use LocalExecutionEnvironment")
	}
	h.s.mu.Lock()
	h.s.env = local.WithWorkingDirectory(h.root)
	h.s.worktree.SetCurrent("", h.s.worktree.CurrentManaged())
	h.s.worktree.SetCurrent(h.s.worktree.CurrentPath(), false)
	h.s.worktree.Reset(h.s.worktree.CurrentPath(), h.s.worktree.CurrentManaged(), nil)
	h.s.mu.Unlock()

	meta := schema.SessionMeta{ID: h.s.ID(), WorktreePath: path, WorktreeRestoreRoot: h.root}
	wantReentry := true
	switch mode {
	case 2:
		entry.lockReason = ""
	case 3:
		meta.WorktreeManaged = true
		entry.lockReason = ""
	case 4:
		meta.WorktreeManaged = true
		entry.lockReason = worktree.FormatSessionMarker(h.s.ID())
	case 5:
		meta.WorktreeManaged = true
		entry.lockReason = "evener:another-session"
		wantReentry = false
	case 6:
		meta.WorktreeManaged = true
		delete(h.git.entries, filepath.Clean(path))
		wantReentry = false
	case 7:
		meta.WorktreeManaged = true
		h.s.cfg.testOnly.worktree.gitRunner = func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner {
			return func(...string) (string, error) { return "", errors.New("srsp: porcelain unavailable") }
		}
		wantReentry = false
	case 9:
		// Historically: the FIRST worktree-list read (the registered-at-path
		// check) succeeds but a SECOND identical read (inside the managed lock
		// check) fails, landing at the restore root. b476b5e72 memoized that
		// listing — resumeWorktreeReentry now derives lock state from the read
		// it already has — and deleted the production branch this mode
		// exercised ("deleted rather than left unreachable"), removing
		// TestResumeWorktreeReentry_ManagedLockStateUnverifiableNoticesAndRestoresRoot
		// on the non-fuzz side for the same reason. No fault to inject any
		// more: this is now an ordinary successful non-managed re-entry (same
		// shape as mode 2 — the lane's creation-time lock is cleared because a
		// non-managed re-entry must land with none, spec §4).
		entry.lockReason = ""
	case 10:
		meta.WorktreeManaged = true
		entry.lockReason = ""
		faults := &worktreeFaults{git: h.git, lockErr: map[string]error{filepath.Clean(path): errors.New("srsp: lock denied")}}
		h.s.cfg.testOnly.worktree.gitRunner = func(context.Context, execenv.ExecutionEnvironment) worktree.GitRunner { return faults.run }
		wantReentry = false
	case 11:
		meta.WorktreeManaged = true
		meta.WorktreeRestoreRoot = ""
		entry.lockReason = "evener:another-session"
		wantReentry = false
	}

	h.s.resumeWorktreeReentry(meta)
	if !wantReentry {
		if got := h.s.currentEnv().WorkingDirectory(); got != h.root {
			t.Fatalf("refused worktree restore landed at %q, want restore root %q", got, h.root)
		}
		return
	}
	if got := h.s.currentEnv().WorkingDirectory(); got != path {
		t.Fatalf("re-entered working directory = %q, want %q", got, path)
	}
	h.s.mu.Lock()
	current, managed := h.s.worktree.CurrentPath(), h.s.worktree.CurrentManaged()
	h.s.mu.Unlock()
	if current != path || managed != meta.WorktreeManaged {
		t.Fatalf("restored occupancy = (%q,%t), want (%q,%t)", current, managed, path, meta.WorktreeManaged)
	}
	if meta.WorktreeManaged {
		if got, want := entry.lockReason, worktree.FormatSessionMarker(h.s.ID()); got != want {
			t.Fatalf("managed re-entry lock = %q, want %q", got, want)
		}
	} else if entry.lockReason != "" {
		t.Fatalf("non-managed re-entry changed lock to %q", entry.lockReason)
	}
}

func srspCloseWorktree(t *testing.T) {
	t.Helper()
	h := newScriptedWorktreeSession(t)
	out, err := h.exec(map[string]any{"operation": "create", "name": "srsp-close"})
	if err != nil {
		t.Fatalf("create own worktree: %v", err)
	}
	path := out["path"].(string)
	entry := h.git.entry(path)
	if entry == nil {
		t.Fatalf("own worktree %q missing from scripted Git", path)
	}
	local := h.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	entry.lockReason = ""
	h.s.mu.Lock()
	h.s.env = local.WithWorkingDirectory(path)
	h.s.worktree.SetCurrent("", h.s.worktree.CurrentManaged())
	h.s.worktree.SetCurrent(h.s.worktree.CurrentPath(), false)
	h.s.worktree.Reset(h.s.worktree.CurrentPath(), h.s.worktree.CurrentManaged(), nil)
	h.s.mu.Unlock()
	h.s.applyInitInsideWorktreeLock()
	if got, want := entry.lockReason, worktree.FormatSessionMarker(h.s.ID()); got != want {
		t.Fatalf("init occupancy lock = %q, want %q", got, want)
	}
	h.s.Close()
	if h.s.State() != SessionClosed {
		t.Fatalf("closed worktree session state = %q, want closed", h.s.State())
	}
	if entry.lockReason != "" {
		t.Fatalf("close did not unlock own managed worktree: %q", entry.lockReason)
	}
}

// srspInitWorktree drives one applyInitInsideWorktreeLock shape. mode 0 is the
// containment no-op (a Git checkout not under a managed lane); 1 the subagent
// return; 2 a non-local env; 3 a lock-listing failure; 4 a lock failure; 5 the
// own-marker adoption; 6 a foreign lock; 7 already-tracked re-entry.
func srspInitWorktree(t *testing.T, mode byte) {
	t.Helper()
	h, faults := newWorktreeFaultSession(t)
	if mode == 0 {
		// The launch cwd is a Git checkout but not under a managed lane: the
		// containment check makes this a no-op.
		h.s.applyInitInsideWorktreeLock()
		return
	}
	if mode == 1 {
		h.s.cfg.spawn.parentSessionID = "parent"
		h.s.applyInitInsideWorktreeLock()
		return
	}
	path := scriptedCreate(t, h, "srsp-init")
	entry := h.git.entry(path)
	entry.lockReason = ""
	local := h.s.currentEnv().(*execenv.LocalExecutionEnvironment)
	h.s.mu.Lock()
	h.s.env = local.WithWorkingDirectory(path)
	h.s.worktree.SetCurrent("", h.s.worktree.CurrentManaged())
	h.s.worktree.SetCurrent(h.s.worktree.CurrentPath(), false)
	h.s.mu.Unlock()
	switch mode {
	case 2:
		h.s.mu.Lock()
		h.s.env = &timeoutEnv{wd: path}
		h.s.mu.Unlock()
	case 3:
		faults.listErr = errors.New("srsp: lock inspection unavailable")
	case 4:
		faults.lockErr[filepath.Clean(path)] = errors.New("srsp: lock denied")
	case 5:
		entry.lockReason = worktree.FormatSessionMarker(h.s.id)
	case 6:
		entry.lockReason = "evener:another-session"
	case 7:
		h.s.worktree.SetCurrent(path, h.s.worktree.CurrentManaged())
	}
	h.s.applyInitInsideWorktreeLock()
	if mode == 5 && h.s.worktree.CurrentPath() != path {
		t.Fatalf("own init lock was not adopted: %q, want %q", h.s.worktree.CurrentPath(), path)
	}
}

func srspRuntimeAndStatus(t *testing.T, draw byte) {
	t.Helper()
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	clk := agenttest.NewFakeClock()
	sess, err := NewSession(srspClient(), NewOpenAIProfile("gpt-5.2"), &agenttest.DenyEnv{WorkDir: workspace, Seed: uint64(draw)}, SessionConfig{
		StateDir: stateDir,
		clock:    clk,
		testOnly: testConfig{
			skipGitSnapshot: true,
			noSyncJobStore:  true,
			environmentInfo: srspEnvironmentInfo,
		},
	})
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	defer sess.Close()

	model := []string{"gpt-5.3", "gpt-4.1"}[int(draw)&1]
	effort := []string{"high", "off", "none"}[int(draw)%3]
	name := "  srsp session  "
	sess.SetModel("", model)
	sess.SetReasoningEffort(effort)
	if err := sess.Rename(name); err != nil {
		t.Error(err)
	}
	sess.registerTool("srsp_custom", "status fixture", map[string]any{"type": "object"}, func(context.Context, any) (any, error) {
		return "unused", nil
	})

	status := sess.DetailedStatus()
	if !srspToolSource(status.Tools, "srsp_custom", "custom") || !srspToolsSorted(status.Tools) {
		t.Fatalf("status tools lost custom/sort invariant: %+v", status.Tools)
	}
	meta := sess.Meta()
	if meta.Model != model || meta.Config.ReasoningEffort != llm.NormalizeReasoningEffort(effort) || meta.Name != strings.TrimSpace(name) {
		t.Fatalf("runtime meta = %+v", meta)
	}

	req := &llm.Request{Model: model}
	sess.applyModelRequestMetadata(req)
	if req.SessionID != sess.ID() || req.ThreadID != sess.ID() || req.ClientMetadata == nil {
		t.Fatalf("request metadata missing session identity: %+v", req)
	}
	// The prompt-cache fields ride on every request now; the resolved row
	// decides which of them survive at dispatch (llm.ShapeRequest).
	if req.PromptCacheKey == "" || req.PromptCacheRetention != "24h" {
		t.Fatalf("prompt-cache metadata = %+v", req)
	}

	records := []*jobstore.JobRecord{{JobID: "active", Type: jobstore.JobShell, Status: jobstore.StatusRunning}}
	for i := 0; i < wantDetailedStatusTerminalJobs+2; i++ {
		records = append(records, &jobstore.JobRecord{JobID: "terminal-" + string(rune('a'+i)), Type: jobstore.JobShell, Status: jobstore.StatusCompleted, OutputBytes: int64(i)})
	}
	bounded := jobview.DetailedStatus(records)
	if len(bounded) != wantDetailedStatusTerminalJobs+1 || bounded[0].JobID != "active" {
		t.Fatalf("bounded status records = %d first=%+v", len(bounded), bounded[0])
	}
	projected := projectJobStatusInfos(bounded)
	if len(projected) != len(bounded) || projected[0].Status != string(jobstore.StatusRunning) {
		t.Fatalf("status projection = %+v", projected)
	}

	sess.Close()
	before := sess.Meta()
	sess.SetModel("", "gpt-5.4")
	sess.SetReasoningEffort("low")
	if err := sess.Rename("after close"); err != nil {
		t.Error(err)
	}
	after := sess.Meta()
	if after.Model != before.Model || after.Config.ReasoningEffort != before.Config.ReasoningEffort || after.Name != before.Name {
		t.Fatalf("closed setters mutated meta: before=%+v after=%+v", before, after)
	}
}

func srspClient() *llm.Client {
	client := llm.NewClient()
	client.Register(&agenttest.ScriptedAdapter{
		Provider: "openai",
		Responder: func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Assistant("srsp")}
		},
	})
	return client
}

func srspEnvironmentInfo(env execenv.ExecutionEnvironment, clk clock.Clock) schema.EnvironmentInfo {
	return schema.EnvironmentInfo{
		WorkingDir: env.WorkingDirectory(),
		Platform:   "srsp",
		OSVersion:  "deny-env",
		Today:      clk.Now().UTC().Format("2006-01-02"),
	}
}

func srspToolSource(tools []ToolInfo, name, source string) bool {
	for _, tool := range tools {
		if tool.Name == name && tool.Source == source {
			return true
		}
	}
	return false
}

func srspToolsSorted(tools []ToolInfo) bool {
	names := make([]string, 0, len(tools))
	for _, tool := range tools {
		names = append(names, tool.Name)
	}
	return slices.IsSorted(names)
}

// Fuzz targets for session reconstruction from persisted state — the deserialize
// seam where a fuzzed meta.json / transcript JSONL is turned back into a live
// Session (RestoreSessionFromMetaWithConfig) or branched into a child
// (ForkSession). Persisted-state decode is prime bug territory: a malformed meta,
// a corrupt transcript, or an out-of-range fork index must never panic and must
// leave a self-consistent result (a valid child id / restored session) or a clean
// error — never a half-built artifact.
//
// Both targets reuse the package's seqReader (below in this file) as a
// stable byte cursor so the persisted corpus keeps its meaning across edits.
// State lands in a real t.TempDir sandbox (both functions read/write the OS
// filesystem directly via os.* and schema.SaveSessionMeta), never real disk
// outside the sandbox, and model calls go through a scripted adapter — no
// network, no subprocess.
//
// Anti-collision lane token: rfz_.

// rfzTexts is a small, adversarial pool of message/label/name payloads: empty,
// whitespace, embedded newline, raw non-UTF8 bytes, and multibyte runes.
var rfzTexts = []string{"", "hello", "edited message", "  ", "line1\nline2", "\x00\xff", "很长"}

// rfzStrategies spans every context strategy selectStrategy accepts plus one
// bogus value, so the fuzzer reaches both the strategy-install success paths and
// the "unknown context strategy" clean-error return.
var rfzStrategies = []string{
	"", "compact", "recall", "session-log", "ooda",
	"rfz-bogus-strategy",
}

// rfzGoalStatuses covers the one status that triggers goal restore ("active")
// plus terminal/empty statuses that must be dropped without error.
var rfzGoalStatuses = []string{"active", "complete", "blocked", ""}

var rfzTurnKinds = []schema.TurnKind{schema.TurnUserInput, schema.TurnAssistant}

// FuzzRfzForkSession drives ForkSession against a fuzzer-built parent transcript
// (structured turns or raw corrupt bytes) with a fuzzed divergence index, edited
// message, and fork label. Beyond never panicking it asserts the fork contract:
//
//   - error  => empty child id (no leaked id on the failure path);
//   - success => the child id is a valid ULID; the child meta is persisted and
//     points back at the parent with the requested divergence and no inherited
//     label; the child transcript is readable, ends in a USER_INPUT turn (the
//     edited message), and holds exactly divergenceTurn entries (prefix of
//     divergenceTurn-1 plus the edited turn); a non-empty label lands on the
//     PARENT meta, never the child.
func FuzzRfzForkSession(f *testing.F) {
	seeds := [][]byte{
		{0, 3, 0, 1, 0, 3, 2},
		{1, 4, 0, 0, 0, 0, 5, 1},
		{2, 5, 1, 0, 1, 0, 1, 2, 6, 0},
		{3, 2, 9, 9, 9, 9},
		// Crafted success: mode 0, 2 user turns, divergence 1 (hits entry[0]),
		// label off — reaches the child-write + child-meta consistency oracle.
		{0, 2, 0, 0, 1, 1, 2, 1, 1},
		// Crafted labeled success: mode 0, 4 turns (U,A,U,A), divergence 3 (hits
		// entry[2]=U), label on — reaches the parent-meta label-update branch.
		{0, 4, 0, 1, 0, 1, 0, 0, 0, 0, 4, 0, 0, 2},
		{},
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &seqReader{data: data}
		stateDir := t.TempDir()
		parentID := ulid.Make().String()

		// A valid parent meta must exist: ForkSession loads it to copy fields.
		if err := schema.SaveSessionMeta(stateDir, schema.SessionMeta{
			ID:        parentID,
			ProfileID: "openai",
			Model:     "gpt-5",
		}); err != nil {
			t.Fatalf("save parent meta: %v", err)
		}

		mode := r.intn(4)
		numEntries := r.intn(8) // 0..7 parent turns
		kinds := make([]schema.TurnKind, numEntries)
		for i := range kinds {
			kinds[i] = rfzTurnKinds[r.intn(len(rfzTurnKinds))]
		}
		parentPath := schema.SessionTranscriptPath(stateDir, parentID)

		if mode == 3 {
			// Corrupt: raw fuzz bytes stand in for the parent transcript, exercising
			// the header-parse-error / empty / skip-corrupt-line branches.
			if err := os.MkdirAll(filepath.Dir(parentPath), 0o755); err != nil {
				t.Fatalf("mkdir sessions: %v", err)
			}
			if err := os.WriteFile(parentPath, data, 0o644); err != nil {
				t.Fatalf("write corrupt transcript: %v", err)
			}
		} else {
			w, err := transcript.NewWriter(parentPath, transcript.Header{
				SessionID: parentID,
				ProfileID: "openai",
				Model:     "gpt-5",
			})
			if err != nil {
				t.Fatalf("new parent writer: %v", err)
			}
			for _, k := range kinds {
				if _, err := w.Record(schema.NewTurn(k, llm.User(rfzTexts[r.intn(len(rfzTexts))])), transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
					t.Fatalf("append parent turn: %v", err)
				}
			}
			if err := w.Close(); err != nil {
				t.Fatalf("close parent writer: %v", err)
			}
		}

		divergenceTurn := r.intn(numEntries+4) - 1 // -1 .. numEntries+2 (in and out of range)
		editedMessage := rfzTexts[r.intn(len(rfzTexts))]
		label := ""
		if r.intn(2) == 0 {
			// A fork label is human-readable UI text (valid UTF-8 by contract). The
			// meta persists as JSON, which coerces invalid UTF-8 to U+FFFD, so the
			// byte-identity round-trip oracle below only holds for valid-UTF-8 labels;
			// coerce here rather than assert a round-trip JSON cannot provide. The raw
			// non-UTF-8 payload in rfzTexts still exercises message/name/note fields.
			label = strings.ToValidUTF8(rfzTexts[r.intn(len(rfzTexts))], "�")
		}

		childID, err := ForkSession(stateDir, parentID, divergenceTurn, editedMessage, label)

		if err != nil {
			if childID != "" {
				t.Fatalf("ForkSession error but non-empty childID %q: %v", childID, err)
			}
			return
		}

		// --- success oracle: a valid, internally consistent child branch ---
		// ForkSession mints the child id with identifier.NewSessionID, so
		// validate against the session-id domain validator (the identifier
		// refactor ended the ULID format guarantee for session ids).
		if verr := identifier.ValidateSessionID(childID); verr != nil {
			t.Fatalf("ForkSession success but childID %q is not a valid session id: %v", childID, verr)
		}
		childMeta, merr := schema.LoadSessionMeta(stateDir, childID)
		if merr != nil {
			t.Fatalf("child meta not persisted after successful fork: %v", merr)
		}
		if childMeta.ParentSessionID != parentID {
			t.Fatalf("child meta ParentSessionID = %q, want %q", childMeta.ParentSessionID, parentID)
		}
		if childMeta.DivergenceTurn != divergenceTurn {
			t.Fatalf("child meta DivergenceTurn = %d, want %d", childMeta.DivergenceTurn, divergenceTurn)
		}
		if childMeta.ForkLabel != "" {
			t.Fatalf("child meta carries fork label %q; the label belongs on the parent", childMeta.ForkLabel)
		}

		childPath := schema.SessionTranscriptPath(stateDir, childID)
		_, entries, _, rerr := transcriptview.ReadTranscript(context.Background(), childPath, "")
		if rerr != nil {
			t.Fatalf("child transcript unreadable after successful fork: %v", rerr)
		}
		if len(entries) != divergenceTurn {
			t.Fatalf("child transcript has %d entries, want divergenceTurn=%d (prefix+edited)", len(entries), divergenceTurn)
		}
		last := entries[len(entries)-1]
		if last.Turn.Kind != schema.TurnUserInput {
			t.Fatalf("child transcript last turn kind = %q, want USER_INPUT (edited message)", last.Turn.Kind)
		}

		if label != "" {
			reparent, lerr := schema.LoadSessionMeta(stateDir, parentID)
			if lerr != nil {
				t.Fatalf("reload parent meta after labeled fork: %v", lerr)
			}
			if reparent.ForkLabel != label {
				t.Fatalf("parent meta ForkLabel = %q, want %q", reparent.ForkLabel, label)
			}
		}
	})
}

// FuzzRfzRestoreSessionFromMeta drives RestoreSessionFromMetaWithConfig with a
// fuzzed SessionMeta (context strategy, goal, pinned note, fork linkage, cheap
// model, token/turn counts), a scripted adapter (optionally fault-injecting the
// model call), a DenyEnv, and an optionally-corrupt on-disk transcript. Beyond
// never panicking it asserts:
//
//   - error  => nil session (no half-built session on the failure path);
//   - success => the restored session's id, turn count, fork parent, and pinned
//     note match the meta they were reconstructed from — the post-state is a
//     faithful projection of the persisted meta, not a partially-applied one.
func FuzzRfzRestoreSessionFromMeta(f *testing.F) {
	seeds := [][]byte{
		{0, 1, 0, 0, 0},
		{2, 0, 1, 1, 3, 4, 5, 1, 0},
		{9, 9, 1, 0, 0, 1, 2},
		{1, 3, 0, 0, 0, 0, 0, 0, 0, 0},
		{},
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &seqReader{data: data}
		stateDir := t.TempDir()
		meta := rfzDecodeMeta(r)

		// Optionally seed a (fuzzed, possibly corrupt) transcript at the meta's
		// path so the history-recovery + ResumeHistory branch runs.
		if r.intn(2) == 0 && meta.ID != "" {
			tpath := schema.SessionTranscriptPath(stateDir, meta.ID)
			if err := os.MkdirAll(filepath.Dir(tpath), 0o755); err != nil {
				t.Fatalf("mkdir sessions: %v", err)
			}
			if err := os.WriteFile(tpath, data, 0o644); err != nil {
				t.Fatalf("seed transcript: %v", err)
			}
		}

		c := llm.NewClient()
		var faultResponder func(llm.Request) error
		if r.intn(4) == 0 {
			faultResponder = func(llm.Request) error { return errors.New("rfz injected model fault") }
		}
		c.Register(&agenttest.ScriptedAdapter{
			Provider:       "openai",
			Responder:      func(llm.Request) llm.Response { return agenttest.FinalResponse("done") },
			FaultResponder: faultResponder,
		})

		env := &agenttest.DenyEnv{WorkDir: t.TempDir()}
		restoreCfg := RestoreSessionConfig{
			StateDir:                stateDir,
			deferRestoreSideEffects: r.intn(2) == 0,
		}

		sess, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5"), env, meta, restoreCfg)
		if err != nil {
			if sess != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig error but non-nil session: %v", err)
			}
			return
		}
		defer sess.Close()

		// --- post-state consistency oracle ---
		if sess.id != meta.ID {
			t.Fatalf("restored session id = %q, want meta.ID %q", sess.id, meta.ID)
		}
		if sess.modelResponses != meta.TurnCount {
			t.Fatalf("restored modelResponses = %d, want meta.TurnCount %d", sess.modelResponses, meta.TurnCount)
		}
		if sess.fork.parentID != meta.ParentSessionID {
			t.Fatalf("restored fork.parentID = %q, want meta.ParentSessionID %q", sess.fork.parentID, meta.ParentSessionID)
		}
		if sess.pinnedNoteText != meta.PinnedNote {
			t.Fatalf("restored pinnedNoteText = %q, want meta.PinnedNote %q", sess.pinnedNoteText, meta.PinnedNote)
		}
	})
}

// rfzDecodeMeta builds a SessionMeta from the fuzzer's byte cursor. The ID is
// usually a fresh ULID (so restore has a stable path to write to) but sometimes
// empty, exercising the empty-id branch. Every other field is drawn to reach the
// meta-dependent restore branches: unknown/known context strategies, an active
// goal vs a dropped terminal goal, a cheap-model re-application, and fork linkage.
func rfzDecodeMeta(r *seqReader) schema.SessionMeta {
	id := ulid.Make().String()
	if r.intn(8) == 0 {
		id = ""
	}
	meta := schema.SessionMeta{
		ID:              id,
		ProfileID:       "openai",
		Model:           "gpt-5",
		TurnCount:       r.intn(5),
		LastInputTokens: r.intn(200000),
		PinnedNote:      rfzTexts[r.intn(len(rfzTexts))],
		Name:            rfzTexts[r.intn(len(rfzTexts))],
		OriginalPrompt:  rfzTexts[r.intn(len(rfzTexts))],
		ParentSessionID: rfzMaybeID(r),
		DivergenceTurn:  r.intn(6),
		ForkLabel:       rfzTexts[r.intn(len(rfzTexts))],
		Config: schema.ConfigSnapshot{
			ContextStrategy:  rfzStrategies[r.intn(len(rfzStrategies))],
			MaxSubagentDepth: r.intn(3),
			MaxTurns:         r.intn(4),
		},
	}
	if r.intn(3) == 0 {
		meta.CheapModel = "gpt-5-mini"
	}
	if r.intn(2) == 0 {
		meta.Goal = &schema.GoalSnapshot{
			Objective:  rfzTexts[r.intn(len(rfzTexts))],
			Status:     rfzGoalStatuses[r.intn(len(rfzGoalStatuses))],
			Iterations: r.intn(5),
		}
	}
	return meta
}

// rfzMaybeID returns a fresh ULID about half the time and the empty string the
// rest, so the fork-parent linkage is exercised both set and unset.
func rfzMaybeID(r *seqReader) string {
	if r.intn(2) == 0 {
		return ulid.Make().String()
	}
	return ""
}

// FuzzTranscriptReplay drives the transcript write/read and resume-replay seam
// (transcript.Writer + transcriptview.ReadTranscript/transcriptview.ReadTranscriptFull + ResumeHistory). Input
// is a transcript JSONL blob. Beyond no-panic it asserts:
//
//   - Write→read round-trip: every Turn survives the real Append + read path
//     (the daemon writes turns; the hub/resume reads them back). A dropped or
//     mis-tagged content field shows up as a turn divergence.
//   - ResumeHistory idempotence: re-resuming a resumed history is a fixed point.
//     A compaction-scan or orphan-repair regression breaks it.
func FuzzTranscriptReplay(f *testing.F) {
	seeds := []string{
		// Header + user + assistant(thinking/text/tool_call) + tool_results.
		`{"kind":"header","format_version":2,"session_id":"s1","created_at":"2026-06-01T10:00:00Z","profile_id":"openai","model":"gpt-5.5"}
{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[{"kind":"text","text":"hello"}]},"timestamp":"2026-06-01T10:00:00Z"}}
{"kind":"entry","seq":1,"turn":{"kind":"ASSISTANT","message":{"role":"assistant","content":[{"kind":"thinking","thinking":{"text":"hmm"}},{"kind":"text","text":"hi"},{"kind":"tool_call","tool_call":{"id":"c1","name":"shell","arguments":{"command":"ls"}}}]},"timestamp":"2026-06-01T10:00:01Z"}}
{"kind":"entry","seq":2,"turn":{"kind":"TOOL_RESULTS","message":{"role":"tool","content":[{"kind":"tool_result","tool_result":{"tool_call_id":"c1","name":"shell","content":"out","is_error":false}}]},"timestamp":"2026-06-01T10:00:02Z"}}`,
		// Compaction turn (SUMMARY) exercises the ResumeHistory compaction branch.
		`{"kind":"header","format_version":2,"session_id":"s2","created_at":"2026-06-01T10:00:00Z","profile_id":"openai","model":"gpt-5.5"}
{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[{"kind":"text","text":"old"}]},"timestamp":"2026-06-01T10:00:00Z"}}
{"kind":"entry","seq":1,"turn":{"kind":"SUMMARY","message":{"role":"assistant","content":[{"kind":"text","text":"summary so far"}]},"timestamp":"2026-06-01T10:00:01Z"}}
{"kind":"entry","seq":2,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[{"kind":"text","text":"new"}]},"timestamp":"2026-06-01T10:00:02Z"}}`,
		// Orphaned tool result (no preceding tool_call) exercises orphan repair.
		`{"kind":"header","format_version":2,"session_id":"s3","created_at":"2026-06-01T10:00:00Z","profile_id":"openai","model":"gpt-5.5"}
{"kind":"entry","seq":0,"turn":{"kind":"TOOL_RESULTS","message":{"role":"tool","content":[{"kind":"tool_result","tool_result":{"tool_call_id":"orphan","content":"dangling"}}]},"timestamp":"2026-06-01T10:00:00Z"}}`,
		// Orphaned tool CALL (assistant tool_call with no following tool_result)
		// forces ResumeHistory to insert a synthetic result (repairs > 0), which
		// exercises the post-repair re-scan invariant.
		`{"kind":"header","format_version":2,"session_id":"s5","created_at":"2026-06-01T10:00:00Z","profile_id":"openai","model":"gpt-5.5"}
{"kind":"entry","seq":0,"turn":{"kind":"USER_INPUT","message":{"role":"user","content":[{"kind":"text","text":"go"}]},"timestamp":"2026-06-01T10:00:00Z"}}
{"kind":"entry","seq":1,"turn":{"kind":"ASSISTANT","message":{"role":"assistant","content":[{"kind":"tool_call","tool_call":{"id":"c9","name":"shell","arguments":{"command":"ls"}}}]},"timestamp":"2026-06-01T10:00:01Z"}}`,
		// Header only.
		`{"kind":"header","format_version":2,"session_id":"s4","created_at":"2026-06-01T10:00:00Z","profile_id":"openai","model":"gpt-5.5"}`,
		`not a transcript`,
		``,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		inPath, data, err := readFuzzTranscript(t, raw)
		if err != nil {
			return // no header / unreadable: no-panic floor proven, stop
		}

		assertTranscriptWriteReadRoundTrip(t, filepath.Dir(inPath), data)
		assertResumeHistoryIdempotent(t, data.Entries)
		assertSemanticTranscriptJSONL(t, inPath, len(data.Entries))
		probeStrictChildReaders(inPath, data.Header.SessionID)
	})
}

func readFuzzTranscript(t *testing.T, raw []byte) (string, transcriptview.Data, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "in.jsonl")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatalf("write input transcript: %v", err)
	}
	data, err := transcriptview.ReadTranscriptFull(context.Background(), path, "")
	return path, data, err
}

// Session match, mismatch and per-line size rejection must never panic.
func probeStrictChildReaders(path, sid string) {
	_, _ = transcriptview.ReadStrictChildTranscript(path, "", sid, transcript.DefaultMaxLineBytes)
	_, _ = transcriptview.ValidateStrictChildTranscript(path, "", sid, transcript.DefaultMaxLineBytes)
	_, _ = transcriptview.ReadStrictChildTranscript(path, "", sid+"_mismatch", transcript.DefaultMaxLineBytes)
	_, _ = transcriptview.ReadStrictChildTranscript(path, "", sid, 4)
}

func assertSemanticTranscriptJSONL(t *testing.T, path string, entryCount int) {
	t.Helper()
	rangeSpec := ""
	if entryCount > 0 {
		rangeSpec = fmt.Sprintf("0-%d", entryCount-1)
	}
	envelope, err := transcriptview.ReadRaw(context.Background(), path, "", "", transcriptview.RawOptions{Range: rangeSpec})
	if err != nil {
		t.Fatalf("read semantic transcript JSONL: %v", err)
	}
	content := envelope.Content
	if strings.Contains(content, `"kind":"api_call"`) || strings.Contains(content, `"system_prompt"`) {
		t.Fatalf("semantic transcript JSONL exposed private records: %s", content)
	}
	for _, line := range strings.Split(strings.TrimSpace(content), "\n") {
		var record struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("decode semantic transcript JSONL: %v", err)
		}
		if record.Kind != "header" && record.Kind != "entry" {
			t.Fatalf("semantic transcript record kind = %q", record.Kind)
		}
	}
}

func assertTranscriptWriteReadRoundTrip(t *testing.T, dir string, data transcriptview.Data) {
	t.Helper()
	out := filepath.Join(dir, "out.jsonl")
	w, err := transcript.NewWriter(out, data.Header)
	if err != nil {
		t.Fatalf("new writer: %v", err)
	}
	for _, e := range data.Entries {
		if _, err := w.Record(e.Turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatalf("append turn: %v", err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	_, got, _, err := transcriptview.ReadTranscript(context.Background(), out, "")
	if err != nil {
		t.Fatalf("re-read transcript: %v", err)
	}
	if eq, a, b := jsonEqual(t, turnsOf(data.Entries), turnsOf(got)); !eq {
		t.Fatalf("transcript write/read round-trip diverged:\n in =%s\n out=%s", a, b)
	}
}

func assertResumeHistoryIdempotent(t *testing.T, entries []transcript.Entry) {
	t.Helper()
	h1 := ResumeHistory(entries)
	h2 := ResumeHistory(transcripttest.Entries(h1))
	if eq, a, b := jsonEqual(t, h1, h2); !eq {
		t.Fatalf("ResumeHistory is not idempotent:\n once =%s\n twice=%s", a, b)
	}
}

// transcriptStructuredSeeds steer the generator across its branches from the
// first bytes; the empty seed exercises the exhaustion-default path (header
// only).
var transcriptStructuredSeeds = [][]byte{
	{},
	{0x00},
	{0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08},
	bytes.Repeat([]byte{0xff}, 32),
	[]byte("structured-but-adversarial-transcript-seed"),
	{0x02, 0x02, 0x01, 0x05, 0x02, 0x07, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10},
	// Found by search: deterministically drives torn_tail=true (issue #156)
	// with one clean entry ahead of the torn one (header decodes, Entries==1,
	// Skipped==1), so a seed-only run (no -fuzz) exercises Gate A of
	// FuzzTranscriptReadersAgree against a torn tail without waiting on the
	// fuzzer to find one.
	{
		0x4f, 0x8e, 0x01, 0x15, 0xc4, 0xfe, 0x47, 0xd1, 0x3f, 0x11,
		0xe2, 0xcf, 0x2b, 0x75, 0x64, 0x1e, 0x48, 0xd4, 0x82, 0xea,
		0xc4, 0xe2, 0x27, 0x04, 0x42, 0x8e, 0x9c, 0x13, 0x21, 0x09,
	},
}

// FuzzTranscriptReplayStructured is roadmap lane 8.4: a structure-aware sibling of
// FuzzTranscriptReplay. It consumes fuzz bytes through generateTranscript to
// synthesize a valid-but-adversarial transcript, then drives it through the REAL
// transcriptview.ReadTranscriptFull / write-read / ResumeHistory / strict-child-reader path and
// asserts the IDENTICAL oracles as the raw-byte target: never panic, write→read
// round-trip fixed point and ResumeHistory idempotence.
// Because the transcripts are structurally valid, this target reaches the entry
// decoders, orphan-repair, and compaction-scan logic that random bytes almost
// never construct — see TestTranscriptGenReachesDeeper for the gap. A
// failure here on a valid transcript is a real bug, not a test artifact.
func FuzzTranscriptReplayStructured(f *testing.F) {
	for _, seed := range transcriptStructuredSeeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		raw, err := generateTranscript(schemagen.NewByteSource(data))
		if err != nil {
			// A transcript that won't even marshal is a generator defect.
			t.Fatalf("generateTranscript: %v", err)
		}

		inPath, d, err := readFuzzTranscript(t, raw)
		if err != nil {
			return // no header / unreadable: no-panic floor proven, stop
		}

		assertTranscriptWriteReadRoundTrip(t, filepath.Dir(inPath), d)
		assertResumeHistoryIdempotent(t, d.Entries)
		probeStrictChildReaders(inPath, d.Header.SessionID)
	})
}

// FuzzTranscriptReadersAgree checks that every semantic v2 reader returns the
// same header and entries for inputs accepted by the shared strict decoder.
func FuzzTranscriptReadersAgree(f *testing.F) {
	for _, seed := range transcriptStructuredSeeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		raw, err := generateTranscript(schemagen.NewByteSource(data))
		if err != nil {
			t.Fatalf("generateTranscript: %v", err)
		}

		path, full, fullErr := readFuzzTranscript(t, raw)
		if fullErr != nil {
			return // no valid header line: outside the agreement domain
		}

		// Gate A: the lenient scanner readers must agree on header + entries.
		lh, lentries, _, lerr := transcriptview.ReadTranscript(context.Background(), path, "")
		if lerr != nil {
			t.Fatalf("ReadTranscriptFull accepted the file but ReadTranscript rejected it: %v\n  transcript=%s", lerr, raw)
		}
		assertReaderHeadersEqual(t, "ReadTranscript", lh, "ReadTranscriptFull", full.Header, raw)
		assertReaderEntriesEqual(t, "ReadTranscript", lentries, "ReadTranscriptFull", full.Entries, raw)

		// Gate B: when every line decoded cleanly, the strict reader must also
		// accept and agree on header and entries.
		if full.Skipped != 0 {
			return
		}
		strict, strictErr := transcriptview.ReadStrictChildTranscript(path, "", full.Header.SessionID, transcript.DefaultMaxLineBytes)
		if strictErr != nil {
			t.Fatalf("full reader saw a clean transcript (0 skipped) but strict reader rejected it: %v\n  transcript=%s", strictErr, raw)
		}
		if strict.Skipped != 0 {
			t.Fatalf("strict reader skipped %d clean lines that the full reader accepted\n  transcript=%s", strict.Skipped, raw)
		}
		assertReaderHeadersEqual(t, "ReadTranscriptFull", full.Header, "strict", strict.Header, raw)
		assertReaderEntriesEqual(t, "ReadTranscriptFull", full.Entries, "strict", strict.Entries, raw)
	})
}

// This file fuzzes the model-call/stream-consumption seam of a Session:
//
//   - consumeModelStream (session_stream.go) — driven by a SCRIPTED llm.Stream
//     whose event sequence (text/tool-call/reasoning/finish/usage + a fault
//     ERROR event, plus a truncated-without-finish tail) is decoded from the
//     fuzzer's bytes. Oracle: it never panics; a stream that carries an ERROR
//     event or that ends without FINISH surfaces an error (never a lost turn);
//     and on success the assembled response is internally consistent (provider
//     /model stamped, finish usage/reason preserved, and the observation's
//     accumulator snapshot is never nil with a nonzero salvage count).
//
//   - callModelWithFallback (session_model_call.go) — driven through a real
//     Session and a fuzzed STREAMING adapter that faults at open (retryable /
//     permanent / stream-unsupported) or mid-stream, exercising RetryStream,
//     the responses-continuation full-history retry, and the model-fallback
//     chain. Oracle: it always terminates without panic, and a nil error
//     implies a well-formed response (stamped model/provider) and attempt
//     metadata.
//
//   - planResponsesContinuation (session_model_call.go) — driven
//     with a fuzzed request/config/plan against a matching anchor turn. Oracle:
//     it never panics; the returned request always carries a non-empty
//     HistoryMode; and whenever it selects the responses-delta continuation the
//     request is internally consistent (a previous-response id and continuation
//     metadata are both present). It is also re-run to assert determinism.
//
// Lane anti-collision: every new top-level identifier is prefixed msfz_ /
// msfz; the shared newSession/agenttest helpers are reused, never redefined.

// --- byte cursor -----------------------------------------------------------

// msfzReader is a stable cursor over the fuzzer's bytes (out of bytes -> 0), so
// a short input decodes deterministically and a longer one is a strict
// superset. It mirrors the lifecycle harness's seqReader but is a distinct type
// to avoid colliding with that file's identifiers.

type msfzReader struct {
	data []byte
	pos  int
}

func (r *msfzReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

func (r *msfzReader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next()) % n
}

func (r *msfzReader) boolean() bool { return r.next()&1 == 1 }

// --- scripted stream -------------------------------------------------------

// msfzStream is a scripted llm.Stream: it exposes a fixed, pre-filled, closed
// event channel — the SAME channel on every Events() call, as every real
// adapter stream does. A fresh-channel-per-call implementation would deadlock
// the client's providerStampStream.pump, which re-evaluates inner.Events() on
// every select iteration and would re-read the first event forever. The channel
// is buffered to hold the whole (bounded) program plus a slot, so the producer
// never blocks and no goroutine leaks even when the consumer stops early. Close
// is a no-op (nothing to release).
type msfzStream struct {
	ch chan llm.StreamEvent
}

func newMsfzStream(events []llm.StreamEvent) *msfzStream {
	ch := make(chan llm.StreamEvent, len(events)+1)
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return &msfzStream{ch: ch}
}

func (s *msfzStream) Events() <-chan llm.StreamEvent { return s.ch }

func (s *msfzStream) Close() error { return nil }

// msfzStreamPlan is the decoded event program plus the terminal outcome the
// oracle expects consumeModelStream to reach for it.
type msfzStreamPlan struct {
	events      []llm.StreamEvent
	hasError    bool // an ERROR event appears anywhere in the stream
	hasFinish   bool // a FINISH event appears anywhere in the stream
	lastUsage   llm.Usage
	lastReason  llm.FinishReason
	sawUsage    bool
	sawFinishFR bool
}

var msfzToolIDs = []string{"call_a", "call_b", ""}
var msfzToolNames = []string{"communicate", "read_file", "shell", ""}
var msfzTextDeltas = []string{"", "hi", "hello world", "x"}
var msfzToolArgs = []string{
	``,
	`{"message":"hel`,
	`{"message":"hello"}`,
	`{"file_path":"a.txt"}`,
	`{"message":"hé`,
	`not json`,
}

// decodeMsfzStreamPlan maps fuzzer bytes to a scripted stream event program and
// records what the consumer's terminal outcome must be. Bounded to a small
// number of events so the fuzzer explores interleavings rather than plateauing
// on pathological sizes.
func decodeMsfzStreamPlan(data []byte) msfzStreamPlan {
	r := &msfzReader{data: data}
	nEvents := r.intn(12) + 1
	plan := msfzStreamPlan{events: make([]llm.StreamEvent, 0, nEvents)}
	for i := 0; i < nEvents; i++ {
		switch r.intn(8) {
		case 0:
			plan.events = append(plan.events, llm.StreamEvent{
				Type:   llm.StreamEventTextStart,
				TextID: msfzTextID(r),
			})
		case 1:
			plan.events = append(plan.events, llm.StreamEvent{
				Type:   llm.StreamEventTextDelta,
				TextID: msfzTextID(r),
				Delta:  msfzTextDeltas[r.intn(len(msfzTextDeltas))],
			})
		case 2:
			plan.events = append(plan.events, llm.StreamEvent{
				Type:           llm.StreamEventReasoningDelta,
				ReasoningDelta: msfzTextDeltas[r.intn(len(msfzTextDeltas))],
			})
		case 3:
			plan.events = append(plan.events, llm.StreamEvent{
				Type:     llm.StreamEventToolCallStart,
				ToolCall: msfzToolCall(r),
			})
		case 4:
			plan.events = append(plan.events, llm.StreamEvent{
				Type:     llm.StreamEventToolCallDelta,
				ToolCall: msfzToolCall(r),
			})
		case 5:
			plan.events = append(plan.events, llm.StreamEvent{
				Type:     llm.StreamEventToolCallEnd,
				ToolCall: msfzToolCall(r),
			})
		case 6:
			reason := msfzFinishReason(r)
			usage := msfzUsage(r)
			plan.events = append(plan.events, llm.StreamEvent{
				Type:         llm.StreamEventFinish,
				FinishReason: &reason,
				Usage:        &usage,
			})
			plan.hasFinish = true
			plan.lastUsage = usage
			plan.sawUsage = true
			plan.lastReason = reason
			plan.sawFinishFR = true
		case 7:
			var err error
			if r.boolean() {
				err = llm.NewStreamError("openai", "fuzzed mid-stream error", nil)
			}
			plan.events = append(plan.events, llm.StreamEvent{
				Type: llm.StreamEventError,
				Err:  err,
			})
			plan.hasError = true
		}
	}
	return plan
}

func msfzTextID(r *msfzReader) string {
	switch r.intn(3) {
	case 0:
		return ""
	case 1:
		return "text_0"
	default:
		return "text_1"
	}
}

func msfzToolCall(r *msfzReader) *llm.ToolCallData {
	if r.intn(6) == 0 {
		return nil // exercises the nil-guard branches
	}
	return &llm.ToolCallData{
		ID:        msfzToolIDs[r.intn(len(msfzToolIDs))],
		Name:      msfzToolNames[r.intn(len(msfzToolNames))],
		Arguments: []byte(msfzToolArgs[r.intn(len(msfzToolArgs))]),
		Type:      "function",
	}
}

func msfzFinishReason(r *msfzReader) llm.FinishReason {
	switch r.intn(4) {
	case 0:
		return llm.FinishReason{Reason: llm.FinishReasonStop}
	case 1:
		return llm.FinishReason{Reason: llm.FinishReasonToolCalls}
	case 2:
		return llm.FinishReason{Reason: llm.FinishReasonLength}
	default:
		return llm.FinishReason{}
	}
}

func msfzUsage(r *msfzReader) llm.Usage {
	return llm.Usage{
		InputTokens:  r.intn(5000),
		OutputTokens: r.intn(5000),
		TotalTokens:  r.intn(10000),
	}
}

// --- consumeModelStream fuzz ----------------------------------------------

// FuzzMsfzConsumeModelStream drives consumeModelStream with a scripted,
// fuzzer-decoded event stream and asserts the terminal-outcome + assembled-
// response invariants.
func FuzzMsfzConsumeModelStream(f *testing.F) {
	f.Add([]byte{0, 1, 1, 6, 0})             // text start, delta, finish
	f.Add([]byte{6})                         // bare finish
	f.Add([]byte{7, 1})                      // error event (with Err)
	f.Add([]byte{7, 0})                      // error event (nil Err -> synthesized)
	f.Add([]byte{1, 1})                      // truncated: no finish
	f.Add([]byte{3, 1, 0, 4, 1, 0, 5, 1, 0}) // tool-call start/delta/end (communicate)
	f.Add([]byte{4, 1, 0, 1, 4, 1, 0, 2, 6}) // communicate preview deltas then finish
	f.Add([]byte{0, 1, 2, 3, 4, 5, 6, 7, 6}) // finish then error -> error wins
	f.Add([]byte{2, 2, 2, 6})                // reasoning then finish
	f.Add([]byte{3, 0, 0, 4, 0, 0, 5, 0, 0}) // nil tool-call guards
	f.Add([]byte{4, 1, 4, 4, 1, 4, 4, 1, 4}) // repeated partial-json communicate
	f.Add([]byte{1, 5, 1, 0, 0, 1, 7, 0})    // bare ToolCallEnd-with-args (google shape) then error, no delta

	f.Fuzz(func(t *testing.T, data []byte) {
		plan := decodeMsfzStreamPlan(data)
		sess := newSession(t)

		req := llm.Request{
			Provider: "openai",
			Model:    "gpt-5.2",
			Messages: []llm.Message{llm.User("hi")},
		}
		st := newMsfzStream(plan.events)

		ctx := context.Background()
		modelResp, obs, err := sess.consumeModelStream(ctx, req, st)

		// The observation's accumulator snapshot and its derived salvage count
		// must agree on both paths: no bytes claimed from a nil snapshot.
		if obs.Partial == nil && obs.SalvagedBytes != 0 {
			t.Fatalf("consumeModelStream: SalvagedBytes=%d with nil Partial", obs.SalvagedBytes)
		}

		expectErr := plan.hasError || !plan.hasFinish
		if expectErr {
			if err == nil {
				t.Fatalf("consumeModelStream: want error (hasError=%v hasFinish=%v), got nil", plan.hasError, plan.hasFinish)
			}
			// Every error return path yields the zero sessionModelResponse.
			if modelResp.StreamedAssistant {
				t.Fatalf("consumeModelStream: error path leaked StreamedAssistant=true")
			}
			if modelResp.Response.Provider != "" || modelResp.Response.Model != "" {
				t.Fatalf("consumeModelStream: error path leaked a non-zero response: %+v", modelResp.Response)
			}
			// Salvage and phase must agree: bytes were only salvaged because a
			// content event moved the accumulator, so a nonzero count implies
			// the attempt is classified as content-bearing (PhaseConsume).
			// Adapters that emit a tool call's complete arguments on
			// ToolCallEnd alone (no ToolCallDelta — e.g.
			// llm/providers/google/adapter.go) must not slip through as
			// PhaseFastReject/PhaseSilentStall with salvageable bytes.
			if obs.SalvagedBytes > 0 && obs.Phase != llm.PhaseConsume {
				t.Fatalf("consumeModelStream: SalvagedBytes=%d but Phase=%v, want PhaseConsume", obs.SalvagedBytes, obs.Phase)
			}
			return
		}

		if err != nil {
			t.Fatalf("consumeModelStream: unexpected error (hasFinish=%v): %v", plan.hasFinish, err)
		}
		// Success invariants: provider/model are always stamped (from req when
		// the stream did not carry them).
		if modelResp.Response.Provider == "" {
			t.Fatalf("consumeModelStream: success response missing Provider: %+v", modelResp.Response)
		}
		if modelResp.Response.Model == "" {
			t.Fatalf("consumeModelStream: success response missing Model: %+v", modelResp.Response)
		}
		// A finished stream always accumulates something, even an empty
		// placeholder content part, so the observation snapshot is never nil.
		if obs.Partial == nil {
			t.Fatalf("consumeModelStream: success path returned nil observation Partial")
		}
		// The finish event's usage and reason are preserved into the assembled
		// response (the last finish wins; no error means all events processed).
		if plan.sawUsage {
			got := modelResp.Response.Usage
			if got.InputTokens != plan.lastUsage.InputTokens ||
				got.OutputTokens != plan.lastUsage.OutputTokens ||
				got.TotalTokens != plan.lastUsage.TotalTokens {
				t.Fatalf("consumeModelStream: usage not preserved\n got  = %+v\n want = %+v", got, plan.lastUsage)
			}
		}
		if plan.sawFinishFR && modelResp.Response.Finish != plan.lastReason {
			t.Fatalf("consumeModelStream: finish reason not preserved: got %+v want %+v", modelResp.Response.Finish, plan.lastReason)
		}
	})
}

// --- callModelWithFallback fuzz -------------------------------------------

// msfzCallBehavior is the fuzz-derived per-attempt behavior of the streaming
// adapter driving callModelWithFallback.
type msfzCallBehavior struct {
	openErr  int // 0 none, 1 retryable, 2 permanent, 3 stream-unsupported
	events   []llm.StreamEvent
	complete int // Complete-path outcome: 0 ok, 1 retryable err, 2 permanent err
}

func decodeMsfzCallBehavior(data []byte) (msfzCallBehavior, *msfzReader) {
	r := &msfzReader{data: data}
	b := msfzCallBehavior{
		openErr:  r.intn(4),
		complete: r.intn(3),
	}
	// Reuse the stream decoder for the mid-stream events when the open succeeds.
	if b.openErr == 0 {
		b.events = decodeMsfzStreamPlan(data[msfzMin(len(data), r.pos):]).events
		if len(b.events) == 0 {
			reason := llm.FinishReason{Reason: llm.FinishReasonStop}
			b.events = []llm.StreamEvent{{Type: llm.StreamEventFinish, FinishReason: &reason, Usage: &llm.Usage{}}}
		}
	}
	return b, r
}

func msfzMin(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// msfzStreamAdapter is a fuzz-driven streaming llm.ProviderAdapter. It is
// constructed fresh per fuzz iteration (no shared mutable state across parallel
// fuzz executions). It never touches the network: Stream returns a scripted
// msfzStream or a synthetic error, and Complete returns a synthetic response or
// error.
type msfzStreamAdapter struct {
	provider string
	behavior msfzCallBehavior

	mu      sync.Mutex
	attempt int
}

func (a *msfzStreamAdapter) Name() string { return a.provider }

func (a *msfzStreamAdapter) Complete(_ context.Context, req llm.Request) (llm.Response, error) {
	switch a.behavior.complete {
	case 1:
		return llm.Response{}, llm.ErrorFromHTTPStatus(a.provider, 503, "fuzzed retryable complete", nil, nil)
	case 2:
		return llm.Response{}, llm.ErrorFromHTTPStatus(a.provider, 404, "fuzzed permanent complete", nil, nil)
	default:
		return llm.Response{
			Provider: a.provider,
			Model:    req.Model,
			Message:  llm.Assistant("done"),
			Finish:   llm.FinishReason{Reason: llm.FinishReasonStop},
		}, nil
	}
}

func (a *msfzStreamAdapter) Stream(_ context.Context, _ llm.Request) (llm.Stream, error) {
	a.mu.Lock()
	a.attempt++
	a.mu.Unlock()
	switch a.behavior.openErr {
	case 1:
		return nil, llm.ErrorFromHTTPStatus(a.provider, 503, "fuzzed retryable open", nil, nil)
	case 2:
		return nil, llm.ErrorFromHTTPStatus(a.provider, 404, "fuzzed permanent open", nil, nil)
	case 3:
		return nil, llm.ErrStreamUnsupported
	default:
		return newMsfzStream(a.behavior.events), nil
	}
}

// FuzzMsfzCallModelWithFallback drives callModelWithFallback end to end against
// a fuzzed streaming adapter, with a bounded retry policy and a same-provider
// fallback configured. It asserts the call always terminates without panic and
// that a nil error implies a well-formed response and attempt metadata.
func FuzzMsfzCallModelWithFallback(f *testing.F) {
	f.Add([]byte{0, 0, 6})    // stream open ok, finish
	f.Add([]byte{1, 0})       // retryable open error
	f.Add([]byte{2, 0})       // permanent open error -> fallback chain
	f.Add([]byte{3, 0})       // stream unsupported -> Complete path (ok)
	f.Add([]byte{3, 2})       // stream unsupported -> Complete permanent error
	f.Add([]byte{0, 0, 7, 1}) // stream open ok, mid-stream error
	f.Add([]byte{2, 1})       // permanent open, retryable complete (fallback)
	f.Add([]byte{0, 0, 1, 1, 6})

	f.Fuzz(func(t *testing.T, data []byte) {
		behavior, _ := decodeMsfzCallBehavior(data)

		adapter := &msfzStreamAdapter{provider: "openai", behavior: behavior}
		client := llm.NewClient()
		client.Register(adapter)

		policy := llm.RetryPolicy{MaxRetries: 2, BaseDelay: 0}
		cfg := SessionConfig{
			MaxSubagentDepth: 1,
			ModelFallbacks:   []string{"openai/gpt-5.4-mini"},
			LLMRetryPolicy:   &policy,
			LLMSleep: func(ctx context.Context, _ time.Duration) error {
				return ctx.Err()
			},
		}
		sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		t.Cleanup(sess.Close)

		profile := sess.currentProfile()
		req := sess.buildModelRequest(profile, "system", []llm.Message{llm.User("hi")}, nil, "", 0)

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		modelResp, usedReq, attempt, _, callErr := sess.callModelWithFallback(ctx, directPreparedModelCall(sess, profile, req, nil, ""))

		if callErr == nil {
			if usedReq.Model == "" {
				t.Fatalf("callModelWithFallback: success used-request has empty Model")
			}
			if modelResp.Response.Provider == "" || modelResp.Response.Model == "" {
				t.Fatalf("callModelWithFallback: success response missing provider/model: %+v", modelResp.Response)
			}
			if attempt.RequestModel == "" || attempt.AttemptGroupID == "" {
				t.Fatalf("callModelWithFallback: success attempt metadata incomplete: %+v", attempt)
			}
		} else if usedReq.Model == "" {
			// A failure must still return the request actually used (non-empty
			// model) so downstream logging is coherent — never a lost turn.
			t.Fatalf("callModelWithFallback: error path returned empty used-request Model: %v", callErr)
		}
	})
}

// --- planResponsesContinuation fuzz -------------------------

// msfzPlanConfig is the fuzz-derived configuration for the continuation-planning
// target: whether continuation is enabled, whether the plan permits storage,
// whether the shadow estimate is available, and the request's stream flag.
type msfzPlanConfig struct {
	auto            bool
	registryEnabled bool
	storageAllowed  bool
	shadowAvailable bool
	stream          bool
	withAnchor      bool
}

func decodeMsfzPlanConfig(data []byte) msfzPlanConfig {
	r := &msfzReader{data: data}
	return msfzPlanConfig{
		auto:            r.boolean(),
		registryEnabled: r.boolean(),
		storageAllowed:  r.boolean(),
		shadowAvailable: r.boolean(),
		stream:          r.boolean(),
		withAnchor:      r.boolean(),
	}
}

// FuzzMsfzContinuationAnchorPlanning drives planResponsesContinuation
// across the enabled/disabled, storage-allowed/denied, shadow-available/missing,
// and anchor-present/absent branches. Oracle: never panics; the returned request
// always carries a non-empty HistoryMode; a responses-delta selection is
// internally consistent (previous-response id and continuation metadata both
// present); and the decision is deterministic across two runs.
func FuzzMsfzContinuationAnchorPlanning(f *testing.F) {
	f.Add([]byte{0})           // all-false: non-auto early return
	f.Add([]byte{0xFF})        // all-true: full delta path
	f.Add([]byte{0b0000_0001}) // auto only, no registry -> early return
	f.Add([]byte{0b0000_0011}) // auto + registry, storage denied
	f.Add([]byte{0b0001_0111}) // auto + registry + storage, no shadow
	f.Add([]byte{0b0011_1111}) // auto + registry + storage + shadow + stream
	f.Add([]byte{0b0010_1111}) // ... without anchor
	f.Add([]byte{0x2A, 0x00, 0x11, 0x7F})

	f.Fuzz(func(t *testing.T, data []byte) {
		cfg := decodeMsfzPlanConfig(data)
		sess := msfzNewPlanningSession(t, cfg)

		history := []schema.Turn{
			schema.NewTurn(schema.TurnUserInput, llm.User("prior user marker")),
		}
		if cfg.withAnchor {
			history = append(history, phase9MatchingAnchor("resp_msfz_anchor"))
		}

		req := llm.Request{
			Provider: "openai",
			Model:    "gpt-5.4",
			Messages: []llm.Message{llm.System("system"), llm.User("current user marker")},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		out, fullHistory, _ := sess.planResponsesContinuation(ctx, sess.currentProfile(), sess.priceRoundRoute(sess.currentProfile(), req), req, history, cfg.stream, false)

		// Invariant: every return path leaves a concrete history mode.
		if out.HistoryMode == "" {
			t.Fatalf("planResponsesContinuation: returned empty HistoryMode: %+v", out)
		}
		// Invariant: a delta selection is internally consistent.
		if out.HistoryMode == llm.HistoryModeResponsesDelta {
			if out.PreviousResponseID == "" {
				t.Fatalf("delta selection has empty PreviousResponseID: %+v", out)
			}
			if out.Continuation == nil {
				t.Fatalf("delta selection has nil Continuation metadata: %+v", out)
			}
			// The retry a rejected anchor forces needs the history the delta
			// was cut from, so a delta always hands one back.
			if len(fullHistory) < len(out.Messages) {
				t.Fatalf("delta selection kept %d full-history messages for a %d-message delta", len(fullHistory), len(out.Messages))
			}
		} else if fullHistory != nil {
			t.Fatalf("non-delta selection kept a full-history list: %+v", fullHistory)
		}

		// Determinism: the same session state + request yields the same decision.
		again, _, _ := sess.planResponsesContinuation(ctx, sess.currentProfile(), sess.priceRoundRoute(sess.currentProfile(), req), req, history, cfg.stream, false)
		if again.HistoryMode != out.HistoryMode || again.PreviousResponseID != out.PreviousResponseID {
			t.Fatalf("planning not deterministic:\n first  = mode=%q prev=%q\n second = mode=%q prev=%q",
				out.HistoryMode, out.PreviousResponseID, again.HistoryMode, again.PreviousResponseID)
		}
	})
}

func msfzNewPlanningSession(t *testing.T, cfg msfzPlanConfig) *Session {
	t.Helper()
	dir := t.TempDir()

	adapter := &agenttest.FakeAdapter{
		Provider: "openai",
		PlanResponsesContinuationFunc: func(req llm.Request) (llm.ResponsesContinuationPlan, error) {
			plan := phase4DIContinuationPlan(req)
			plan.ContinuationStorageAllowed = cfg.storageAllowed
			return plan, nil
		},
	}
	client := llm.NewClient()
	client.Register(adapter)

	sc := SessionConfig{
		StateDir:         dir,
		MaxSubagentDepth: 1,
	}
	if cfg.auto {
		sc.OpenAIResponsesContinuation = "auto"
	}
	if cfg.registryEnabled {
		sc.testOnly.responsesContinuationSupportRegistry = map[llm.ResponsesEndpointFamily]llm.ResponsesContinuationSupport{
			llm.ResponsesEndpointFamilyOpenAIPublic: phase4DIEnabledSupport(),
		}
	}
	if !cfg.shadowAvailable {
		sc.testOnly.responsesContinuationShadowEstimateFunc = func(llm.Request) (int, bool) {
			return 0, false
		}
	}

	sess, err := NewSession(client, NewOpenAIProfile("gpt-5.4"), execenv.NewLocalExecutionEnvironment(dir), sc)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(sess.Close)
	return sess
}

// FuzzLifecycleSequence bridges the stateful lifecycle sequence fuzzer
// (TestLifecycleSeqFuzz, a rapid.Check property) into a native `go test -fuzz`
// target so the WHOLE agent turn-loop / handleModelError / drain / compaction /
// delegate / job orchestration it drives counts toward fuzz-reachable coverage
// (the `^Fuzz` metric skips rapid Test* functions) and go-fuzz can mutate whole
// op sequences. Each input is a JSON-encoded lifecycleArtifact; it is decoded and
// CLAMPED to a structurally valid op sequence, then replayed through the same
// offline harness (deny env, fake clock, scripted adapter) and checked by the
// same oracles via lifecycleOracleRun. The seed corpus drives the big paths
// end-to-end — every handleModelError fault arm, web-search/thinking content,
// foreground+background shell, delegate, background delegate, goal, interrupt,
// steer, compaction, close — so replaying the seeds alone reaches deep into the
// orchestration; mutation explores from there.
func FuzzLifecycleSequence(f *testing.F) {
	seeds := []lifecycleArtifact{
		// A plain tool-using turn to completion.
		{Ops: []opRecord{{Code: int(opProcessInput), Script: []int{int(kindReadFile), int(kindFinal)}, Text: "hi"}}},
		// Every handleModelError arm (one fault per op, one-shot).
		{Ops: []opRecord{{Code: int(opLLMError), Script: []int{int(kindFinal)}, Text: "x", FaultKind: int(faultContentFilter)}}},
		{Ops: []opRecord{{Code: int(opLLMError), Script: []int{int(kindFinal)}, Text: "x", FaultKind: int(faultAuth)}}},
		{Ops: []opRecord{{Code: int(opLLMError), Script: []int{int(kindFinal)}, Text: "x", FaultKind: int(faultContextLength)}}},
		{Ops: []opRecord{{Code: int(opLLMError), Script: []int{int(kindFinal)}, Text: "x", FaultKind: int(faultRateLimit)}}},
		{Ops: []opRecord{{Code: int(opLLMError), Script: []int{int(kindFinal)}, Text: "x", FaultKind: int(faultServer)}}},
		// Web-search + thinking content responses (recordResponseUsage + classify).
		{Ops: []opRecord{
			{Code: int(opProcessInput), Script: []int{int(kindWebSearch)}, Text: "x"},
			{Code: int(opProcessInput), Script: []int{int(kindThinking), int(kindFinal)}, Text: "y"},
		}},
		// Foreground shell + forced compaction in one turn.
		{Ops: []opRecord{{Code: int(opProcessInput), Script: []int{int(kindShell), int(kindCompact), int(kindFinal)}, Text: "run"}}},
		// Leaf delegate + background shell + background delegate.
		{Ops: []opRecord{{Code: int(opDelegate), Script: []int{int(kindDelegate)}, Text: "task", ChildScript: []int{int(kindFinal)}}}},
		{Ops: []opRecord{{Code: int(opBackgroundShell), Script: []int{int(kindShellBackground)}, Text: "bg"}}},
		{Ops: []opRecord{{Code: int(opBackgroundDelegate), Script: []int{int(kindDelegate)}, Text: "bg", ChildScript: []int{int(kindText), int(kindFinal)}}}},
		// Many tool rounds in one turn (persistToolResults over several results),
		// then usage-bearing text (recordResponseUsage record branch) to completion.
		{Ops: []opRecord{
			{Code: int(opProcessInput), Script: []int{int(kindReadFile), int(kindGrep), int(kindGlob), int(kindShell), int(kindText), int(kindFinal)}, Text: "work"},
		}},
		// Multi-turn conversation with an awaiting turn, its reply, then an enqueue.
		{Ops: []opRecord{
			{Code: int(opProcessInput), Script: []int{int(kindText), int(kindAwait)}, Text: "q1"},
			{Code: int(opProcessInput), Script: []int{int(kindFinal)}, Text: "q2"},
			{Code: int(opEnqueue), Text: "q3"},
		}},
		// Goal set/run/clear, and interrupt+steer+close.
		{Ops: []opRecord{{Code: int(opSetGoal), Text: "goal"}, {Code: int(opProcessInput), Script: []int{int(kindFinal)}, Text: "go"}, {Code: int(opClearGoal)}}},
		{Ops: []opRecord{
			{Code: int(opProcessInterrupted), Script: []int{int(kindReadFile), int(kindReadFile)}, Text: "x", IntAt: 1},
			{Code: int(opSteer), Text: "steer"},
			{Code: int(opClose)},
		}},
	}
	for _, s := range seeds {
		b, err := json.Marshal(s)
		if err != nil {
			f.Fatalf("marshal seed: %v", err)
		}
		f.Add(b)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		var art lifecycleArtifact
		if err := json.Unmarshal(data, &art); err != nil {
			return // not a valid artifact encoding — skip (not a corpus failure)
		}
		art = clampLifecycleArtifact(art)
		if len(art.Ops) == 0 {
			return
		}
		if fl := lifecycleOracleRun(art); fl != nil {
			t.Fatalf("lifecycle oracle: %s", fl.Detail)
		}
	})
}

// clampLifecycleArtifact maps an arbitrary decoded artifact onto the structurally
// valid space drawLifecycleArtifact produces, so a mutated/garbage input can never
// panic the harness itself (only a genuine defect in the code under test can): the
// op count and per-op script/child lengths are bounded, op codes and fault/response
// kinds are folded into range, and structural ops (delegate / background shell /
// background delegate) get their required scripts re-derived — mirroring the rapid
// draw — so those spawn paths stay reachable regardless of the raw bytes.
func clampLifecycleArtifact(art lifecycleArtifact) lifecycleArtifact {
	const maxOps, maxScript, maxChild = 24, 5, 4
	if len(art.Ops) > maxOps {
		art.Ops = art.Ops[:maxOps]
	}
	for i := range art.Ops {
		op := &art.Ops[i]
		code := allLifecycleOps[nonNegMod(op.Code, len(allLifecycleOps))]
		op.Code = int(code)
		op.FaultKind = nonNegMod(op.FaultKind, int(numFaultKinds))
		if op.Dur < 0 {
			op.Dur = 0
		} else if op.Dur > int64(5*time.Minute) {
			op.Dur = int64(5 * time.Minute)
		}
		if len(op.Script) > maxScript {
			op.Script = op.Script[:maxScript]
		}
		for j := range op.Script {
			op.Script[j] = nonNegMod(op.Script[j], int(numResponseKinds))
		}
		if len(op.ChildScript) > maxChild {
			op.ChildScript = op.ChildScript[:maxChild]
		}
		for j := range op.ChildScript {
			op.ChildScript[j] = nonNegMod(op.ChildScript[j], int(numResponseKinds))
		}
		switch code {
		case opProcessInput, opProcessInterrupted, opLLMError:
			if len(op.Script) == 0 {
				op.Script = []int{int(kindFinal)}
			}
			if op.IntAt < 0 {
				op.IntAt = 0
			} else if op.IntAt > len(op.Script) {
				op.IntAt = len(op.Script)
			}
		case opDelegate, opBackgroundDelegate:
			op.Script = []int{int(kindDelegate)}
			if len(op.ChildScript) == 0 {
				op.ChildScript = []int{int(kindFinal)}
			}
		case opBackgroundShell:
			op.Script = []int{int(kindShellBackground)}
		default:
			op.Script = nil
			op.ChildScript = nil
		}
	}
	return art
}

// nonNegMod returns x mod n folded into [0,n) (never negative); 0 when n<=0.
func nonNegMod(x, n int) int {
	if n <= 0 {
		return 0
	}
	x %= n
	if x < 0 {
		x += n
	}
	return x
}

// FuzzLifecycleSeq is the COVERAGE-GUIDED counterpart to TestLifecycleSeqFuzz
// (Phase 10 W3). TestLifecycleSeqFuzz draws op sequences with rapid (uniform
// random); this target decodes the fuzzer's []byte into the SAME lifecycleArtifact
// and runs the SAME oracle, so Go's coverage-guided engine steers the byte stream
// into deep op interleavings (delegate-during-compaction-during-background-shell,
// the fault op mid-sequence) that uniform sampling rarely reaches. It adds no new
// oracle — its value is REACH. The byte->op decode is intentionally stable so the
// persisted corpus keeps its meaning across edits (append new ops, never reorder).
func FuzzLifecycleSeq(f *testing.F) {
	// Seeds: short, valid op programs spanning the families. Bytes are op-stream
	// instructions, not raw transcript — see seqReader.
	f.Add([]byte{0, 1, 0, 0})                            // one process_input
	f.Add([]byte{3, 8, 0, 0, 9, 0, 1, 0, 13})            // delegate, bg-shell-ish, close-ish
	f.Add([]byte{6, 12, 0, 0, 12, 0, 0, 1, 0, 0, 13})    // llm_error fault then input
	f.Add([]byte{20, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}) // many ops

	f.Fuzz(func(t *testing.T, data []byte) {
		art := decodeLifecycleArtifact(data)
		if fail := lifecycleOracleRun(art); fail != nil {
			t.Fatalf("lifecycle oracle (coverage-guided): %s", fail.Detail)
		}
	})
}

// seqReader is a stable cursor over the fuzzer's bytes. Out of bytes -> 0, so a
// short input decodes deterministically (and a longer one is a strict superset).
type seqReader struct {
	data []byte
	pos  int
}

func (r *seqReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

// intn returns next() reduced into [0,n). n<=0 yields 0.
func (r *seqReader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next()) % n
}

// decodeLifecycleArtifact maps bytes to a lifecycleArtifact, mirroring
// drawLifecycleArtifact's per-op field shapes (so a decoded program is always a
// legal artifact the oracle can run) but driven by the coverage-guided bytes.
func decodeLifecycleArtifact(data []byte) lifecycleArtifact {
	r := &seqReader{data: data}
	nOps := r.intn(24) + 1
	ops := make([]opRecord, 0, nOps)
	for i := 0; i < nOps; i++ {
		code := allLifecycleOps[r.intn(len(allLifecycleOps))]
		rec := opRecord{Code: int(code)}
		switch code {
		case opProcessInput, opProcessInterrupted, opLLMError:
			scriptLen := r.intn(5) + 1
			rec.Script = make([]int, scriptLen)
			for j := range rec.Script {
				rec.Script[j] = r.intn(int(numResponseKinds))
			}
			rec.Text = inputTexts[r.intn(len(inputTexts))]
			if code == opProcessInterrupted {
				rec.IntAt = r.intn(scriptLen + 1)
			}
		case opSteer, opEnqueue, opSetGoal:
			rec.Text = inputTexts[r.intn(len(inputTexts))]
		case opAdvanceClock:
			rec.Dur = int64(r.next()) * int64(time.Second) // 0..255s, within the rapid range
		case opDelegate, opBackgroundDelegate:
			rec.Script = []int{int(kindDelegate)}
			rec.Text = inputTexts[r.intn(len(inputTexts))]
			csLen := r.intn(4) + 1
			rec.ChildScript = make([]int, csLen)
			for j := range rec.ChildScript {
				rec.ChildScript[j] = r.intn(int(numResponseKinds))
			}
		case opBackgroundShell:
			rec.Script = []int{int(kindShellBackground)}
			rec.Text = inputTexts[r.intn(len(inputTexts))]
		}
		ops = append(ops, rec)
	}
	return lifecycleArtifact{Ops: ops, EnvSeed: uint64(r.next())}
}

// This file fuzzes the pure durable-notification classification core extracted
// from filterDeliverableJobNotifications. delivery.ClassifyDurable takes only
// data snapshots (the drained durable notifications, the loaded job records, and
// a per-job already-injected map) and partitions the durable entries into fresh
// survivors and already-injected replays under the ShouldDeliver gate and the
// terminal-generation dedupe. Fuzzing it directly exercises the dedupe/partition
// logic that the live path buries under a store Load() and a history scan.
//
// The lx_ prefix marks helpers owned by this refactor/fuzz lane.

// lx_buildDurableInputs decodes the fuzz corpus into an adversarial classifier
// input: a list of durable notifications (with repeated job ids to force token
// dedupe), a records map keyed by job id (some job ids intentionally absent to
// exercise the rec==nil skip), and a per-job already-injected snapshot.

func lx_buildDurableInputs(data []byte) ([]delivery.JobNotification, map[string]*jobstore.JobRecord, map[string]bool) {
	durableRaw := make([]delivery.JobNotification, 0, len(data)/2+1)
	recs := make(map[string]*jobstore.JobRecord)
	alreadyInjected := make(map[string]bool)
	for i := 0; i+1 < len(data); i += 2 {
		b0 := data[i]
		b1 := data[i+1]
		jobID := fmt.Sprintf("job%d", b0%4)
		durableRaw = append(durableRaw, delivery.JobNotification{JobID: jobID})
		if _, ok := recs[jobID]; !ok {
			// A record is only introduced for some job ids; the rest resolve to
			// rec==nil and must be skipped by the classifier.
			if b0&0x40 == 0 {
				rec := &jobstore.JobRecord{
					JobID:            jobID,
					Type:             jobstore.JobShell,
					VisibleToSession: fmt.Sprintf("v%d", b1%2),
					TerminalGen:      fmt.Sprintf("g%d", (b1>>1)%2),
				}
				switch (b1 >> 2) % 3 {
				case 0:
					rec.NotifyState = jobstore.NotifyPending
				case 1:
					rec.NotifyState = jobstore.NotifyDelivered
				default:
					rec.NotifyState = jobstore.NotifyNotArmed
				}
				recs[jobID] = rec
				alreadyInjected[jobID] = (b1>>4)&1 == 1
			}
		}
	}
	return durableRaw, recs, alreadyInjected
}

func lx_sameDeliverables(a, b []deliverableJobNotification) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Notification.JobID != b[i].Notification.JobID ||
			a[i].TerminalGen != b[i].TerminalGen {
			return false
		}
	}
	return true
}

func FuzzLxClassifyDurableNotifications(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0, 0})
	f.Add([]byte{0, 0, 0, 0x10, 64, 0})
	f.Add([]byte{0, 0, 1, 4, 2, 8, 3, 16})
	f.Add([]byte{0, 0, 0, 0, 0, 0, 0, 0})

	f.Fuzz(func(t *testing.T, data []byte) {
		durableRaw, recs, alreadyInjected := lx_buildDurableInputs(data)

		survivors, injected := delivery.ClassifyDurable[watchSendSettlement](durableRaw, recs, alreadyInjected)

		// Determinism: identical snapshots yield identical partitions.
		s2, i2 := delivery.ClassifyDurable[watchSendSettlement](durableRaw, recs, alreadyInjected)
		if !lx_sameDeliverables(survivors, s2) || !lx_sameDeliverables(injected, i2) {
			t.Fatalf("delivery.ClassifyDurable nondeterministic")
		}

		outKeys := make(map[jobstore.DedupeKey]bool)
		checkOutput := func(kind string, d deliverableJobNotification, wantInjected bool) {
			rec := recs[d.Notification.JobID]
			// Validity: every output must resolve to a deliverable record.
			if rec == nil {
				t.Fatalf("%s references job %q with no record", kind, d.Notification.JobID)
			}
			if !jobstore.ShouldDeliver(rec) {
				t.Fatalf("%s emitted non-deliverable record for job %q (state=%v)", kind, rec.JobID, rec.NotifyState)
			}
			// Well-formedness: the deliverable is rebuilt from the record.
			if d.Notification.JobID != rec.JobID || d.TerminalGen != rec.TerminalGen {
				t.Fatalf("%s deliverable does not match its record: %+v vs %+v", kind, d, rec)
			}
			// Routing: survivors are fresh, injected are already present.
			if alreadyInjected[rec.JobID] != wantInjected {
				t.Fatalf("%s misrouted job %q (alreadyInjected=%v)", kind, rec.JobID, alreadyInjected[rec.JobID])
			}
			key := rec.DedupeKey()
			// Dedupe + disjointness: each terminal identity appears at most once
			// across the whole partition.
			if outKeys[key] {
				t.Fatalf("%s duplicate dedupe key %+v across partition", kind, key)
			}
			outKeys[key] = true
		}
		for _, d := range survivors {
			checkOutput("survivor", d, false)
		}
		for _, d := range injected {
			checkOutput("injected", d, true)
		}

		// Completeness: the set of terminal identities in the partition equals the
		// set of distinct deliverable dedupe keys referenced by the input. This is
		// computed as an order-independent set union, independent of the ordered
		// first-wins dedupe the function performs.
		wantKeys := make(map[jobstore.DedupeKey]bool)
		for _, n := range durableRaw {
			rec := recs[n.JobID]
			if rec == nil || !jobstore.ShouldDeliver(rec) {
				continue
			}
			wantKeys[rec.DedupeKey()] = true
		}
		if len(wantKeys) != len(outKeys) {
			t.Fatalf("partition dropped or invented keys: want %d distinct, got %d", len(wantKeys), len(outKeys))
		}
		for k := range wantKeys {
			if !outKeys[k] {
				t.Fatalf("partition missing eligible dedupe key %+v", k)
			}
		}
	})
}
