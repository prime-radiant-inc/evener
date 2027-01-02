package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/mutationstore"
	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm"
)

func TestUnstartedSessionRetiresAndRestoresStartupContext(t *testing.T) {
	for _, mode := range []string{"resident", "restart"} {
		t.Run(mode, func(t *testing.T) {
			pluginDir, stateDir, workDir := makePluginDir(t, "bootstrap"), t.TempDir(), t.TempDir()
			writeFile(t, pluginDir, ".claude-plugin/plugin.json", `{
				"name":"bootstrap",
				"hooks":{"SessionStart":[{"matcher":"startup|clear|compact","hooks":[
					{"type":"command","command":"echo BOOT_A"},
					{"type":"command","command":"echo BOOT_B"}
				]},{"matcher":"startup|resume","hooks":[{"type":"command","command":"echo BOTH_EVENTS"}]}]}
			}`)
			client := llm.NewClient()
			adapter := newFakeAdapter("openai", func(llm.Request) llm.Response {
				return agenttest.FinalResponse("done")
			})
			client.Register(adapter)
			profile := withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))
			s, err := NewSession(client, profile, execenv.NewLocalExecutionEnvironment(workDir), SessionConfig{StateDir: stateDir, PluginDirs: []string{pluginDir}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(s.Close)
			collect := drainEvents(s)
			if s.State() != SessionIdle || s.queueDepth() != 0 || adapter.cursor() != 0 {
				t.Fatal("startup context started work before a prompt")
			}
			clk := agenttest.NewFakeClockAt(time.Unix(12345, 0))
			c, err := NewRetirementController(time.Hour, clk)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.AttachRoot(s); err != nil {
				t.Fatal(err)
			}
			settleRetirement(c)
			clk.Advance(2 * time.Hour)
			claim, snap, err := c.TryClaim(false)
			if err != nil || claim == nil {
				t.Errorf("idle retirement: %v %+v", err, snap)
			} else if err := c.Abort(claim, ""); err != nil {
				t.Fatal(err)
			}
			want := []string{"BOOT_A", "BOOT_B", "BOTH_EVENTS"}
			bothCount := 1
			if mode == "restart" {
				if n := closeAndCountSessionStartHooks(t, s, collect); n != 3 {
					t.Fatalf("startup hooks=%d", n)
				}
				meta, err := schema.LoadSessionMeta(stateDir, s.ID())
				if err != nil || meta.TurnCount != 0 {
					t.Fatalf("zero-turn metadata: turns=%d err=%v", meta.TurnCount, err)
				}
				s, err = RestoreSessionFromMetaWithConfig(client, profile, execenv.NewLocalExecutionEnvironment(workDir), meta, RestoreSessionConfig{StateDir: stateDir})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(s.Close)
				collect = drainEvents(s)
				want = append(want, "BOTH_EVENTS")
				bothCount++
			}
			if turns, responses := s.conversationSignals(); turns != 0 || responses != 0 || s.Meta().TurnCount != 0 || len(adapter.Requests()) != 0 {
				t.Fatalf("before first prompt: history=%d responses=%d metadata=%d requests=%d", turns, responses, s.Meta().TurnCount, len(adapter.Requests()))
			}
			if _, err := s.ProcessInput(t.Context(), "FIRST_PROMPT", nil); err != nil {
				t.Fatal(err)
			}
			requests := adapter.Requests()
			if len(requests) != 1 {
				t.Fatalf("model requests=%d", len(requests))
			}
			text := requestText(requests[0])
			for marker, count := range map[string]int{"BOOT_A": 1, "BOOT_B": 1, "BOTH_EVENTS": bothCount} {
				if n := strings.Count(text, marker); n != count {
					t.Fatalf("first request has %d copies of %s", n, marker)
				}
			}
			requireRequestContainsInOrder(t, requests[0], append(want, "FIRST_PROMPT")...)
			if mode == "restart" && closeAndCountSessionStartHooks(t, s, collect) != 1 {
				t.Fatal("expected one resume hook dispatch")
			}
		})
	}
}

func TestStartupContextWaitsForInputWithoutWritableTranscript(t *testing.T) {
	pluginDir := writePluginHooks(t, "startup-context", `{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"echo BOOT_MARKER"}]}]}}`)
	s := newSession(t, withConfig(SessionConfig{PluginDirs: []string{pluginDir}}))
	drainEvents(s)
	if queued := s.SteeringQueueSnapshot(); len(queued) != 1 || !strings.Contains(queued[0].Text, "BOOT_MARKER") {
		t.Fatalf("startup without writer: %+v", queued)
	}
	if err := s.Steer("REAL_INPUT"); err != nil {
		t.Fatal(err)
	}
	failSessionTranscript(t, s)
	s.persistStartupHookContext()
	if len(s.pendingTranscriptWarnings) == 0 {
		t.Fatal("missing startup write failure diagnostic")
	}
	if queued := s.SteeringQueueSnapshot(); len(queued) != 2 || !strings.Contains(queued[0].Text, "BOOT_MARKER") || queued[1].Text != "REAL_INPUT" {
		t.Fatalf("queued after failed write: %+v", queued)
	}
	for _, turn := range s.delegateModelHistorySnapshot() {
		if turn.SteeringKind == events.SteeringKindHookContext {
			t.Fatal("unrecorded startup context entered model history")
		}
	}
	if blockers := s.retirementInputBlockers(); len(blockers) != 1 || blockers[0].Category != "input" {
		t.Fatalf("failed write blockers = %+v", blockers)
	}
}

func newResumeHookPluginDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	pluginDir := filepath.Join(dir, "resume-hook-plugin")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatalf("mkdir plugin dir: %v", err)
	}
	manifest := `{
  "name": "resume-hook-plugin",
  "version": "0.0.1",
  "hooks": {
    "SessionStart": [
      {
        "matcher": "resume",
        "hooks": [
          {
            "type": "command",
            "command": "printf '{\"systemMessage\":\"RESUME_HOOK_USER_MESSAGE\",\"hookSpecificOutput\":{\"additionalContext\":\"RESUME_HOOK_CONTEXT\"}}\\n'",
            "timeout": 5
          }
        ]
      }
    ]
  }
}`
	metaDir := filepath.Join(pluginDir, ".claude-plugin")
	if err := os.MkdirAll(metaDir, 0o755); err != nil {
		t.Fatalf("mkdir plugin metadata dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(metaDir, "plugin.json"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write plugin manifest: %v", err)
	}
	return pluginDir
}

func restoredSessionWithResumeHook(t *testing.T, adapter *fakeAdapter) *Session {
	t.Helper()
	stateDir := t.TempDir()
	meta := schema.SessionMeta{
		ID:        "01KRESUMEHOOKTEST0000000000",
		ProfileID: "test",
		Model:     "gpt-5.2",
		Config: schema.ConfigSnapshot{
			PluginDirs: []string{newResumeHookPluginDir(t)},
		},
		TurnCount: 1,
	}
	transcripttest.SeedTranscript(t, stateDir, meta,
		schema.NewTurn(schema.TurnUserInput, llm.User("prior user task")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("prior assistant answer")),
	)
	client := llm.NewClient()
	client.Register(adapter)
	return restoreSession(
		t,
		stateDir,
		meta,
		withRestoreClient(client),
		withRestoreProfile(withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2"))),
		withRestoreEnv(execenv.NewLocalExecutionEnvironment(t.TempDir())),
	)
}

func closeAndCountSessionStartHooks(t *testing.T, sess *Session, collect func() []events.SessionEvent) int {
	t.Helper()
	sess.Close()
	return countHookStarts(collect(), plugin.HookSessionStart)
}

func TestRestoreSessionDefersResumeSessionStartHooksUntilUserInput(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		requireRequestContainsInOrder(t, req,
			"prior user task",
			"prior assistant answer",
			"RESUME_HOOK_CONTEXT",
			"current user task",
		)
		return agenttest.FinalResponse("done")
	})
	sess := restoredSessionWithResumeHook(t, adapter)
	collect := drainEvents(sess)

	preHistory := sessionHistoryText(sess)
	if strings.Contains(preHistory, "RESUME_HOOK_CONTEXT") || strings.Contains(preHistory, "RESUME_HOOK_USER_MESSAGE") {
		t.Fatalf("resume hook output was injected during restore; history:\n%s", preHistory)
	}

	// These tests assert resume-hook drain ordering, not ProcessInput latency. A
	// fixed wall-clock deadline here flaked under concurrent test-suite load,
	// where scheduling delays (not a hang) could exceed a few seconds. t.Context()
	// is the real deadline, so a genuine hang still fails the run.
	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "current user task", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("adapter requests = %d, want 1", got)
	}
	if got := closeAndCountSessionStartHooks(t, sess, collect); got != 1 {
		t.Fatalf("SessionStart hook starts after first user input = %d, want 1", got)
	}
}

func TestRestoreSessionNotificationDoesNotDrainResumeSessionStartHooks(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		text := requestText(req)
		if strings.Contains(text, "RESUME_HOOK_CONTEXT") || strings.Contains(text, "RESUME_HOOK_USER_MESSAGE") {
			t.Fatalf("notification request drained resume hooks; text:\n%s", text)
		}
		if !strings.Contains(text, "notification steering without resume hooks") {
			t.Fatalf("notification request missing steering text; text:\n%s", text)
		}
		return agenttest.FinalResponse("notification done")
	}, func(req llm.Request) llm.Response {
		requireRequestContainsInOrder(t, req, "RESUME_HOOK_CONTEXT", "first real user")
		return agenttest.FinalResponse("user done")
	})
	sess := restoredSessionWithResumeHook(t, adapter)
	collect := drainEvents(sess)
	sess.Steer("notification steering without resume hooks")

	// These tests assert resume-hook drain ordering, not ProcessInput latency. A
	// fixed wall-clock deadline here flaked under concurrent test-suite load,
	// where scheduling delays (not a hang) could exceed a few seconds. t.Context()
	// is the real deadline, so a genuine hang still fails the run.
	ctx := t.Context()
	if _, err := sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
		t.Fatalf("ProcessInputKind(EntryNotification): %v", err)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("adapter requests after notification = %d, want 1", got)
	}
	if _, err := sess.ProcessInput(ctx, "first real user", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := len(adapter.Requests()); got != 2 {
		t.Fatalf("adapter requests after user = %d, want 2", got)
	}
	if got := closeAndCountSessionStartHooks(t, sess, collect); got != 1 {
		t.Fatalf("SessionStart hook starts after notification plus user input = %d, want 1", got)
	}
}

func TestRestoreSessionStartHooksDrainOnlyOnce(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		requireRequestContainsInOrder(t, req, "RESUME_HOOK_CONTEXT", "first user")
		return agenttest.FinalResponse("first done")
	}, func(req llm.Request) llm.Response {
		text := requestText(req)
		if strings.Count(text, "RESUME_HOOK_CONTEXT") != 1 {
			t.Fatalf("resume hook context count across second request = %d, want 1; text:\n%s", strings.Count(text, "RESUME_HOOK_CONTEXT"), text)
		}
		if !strings.Contains(text, "second user") {
			t.Fatalf("second request missing second user prompt; text:\n%s", text)
		}
		return agenttest.FinalResponse("second done")
	})
	sess := restoredSessionWithResumeHook(t, adapter)
	collect := drainEvents(sess)

	// These tests assert resume-hook drain ordering, not ProcessInput latency. A
	// fixed wall-clock deadline here flaked under concurrent test-suite load,
	// where scheduling delays (not a hang) could exceed a few seconds. t.Context()
	// is the real deadline, so a genuine hang still fails the run.
	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "first user", nil); err != nil {
		t.Fatalf("first ProcessInput: %v", err)
	}
	if _, err := sess.ProcessInput(ctx, "second user", nil); err != nil {
		t.Fatalf("second ProcessInput: %v", err)
	}
	if got := closeAndCountSessionStartHooks(t, sess, collect); got != 1 {
		t.Fatalf("SessionStart hook starts across two user inputs = %d, want 1", got)
	}
}

func TestRestoreSessionMaxTurnsRejectedUserInputKeepsPendingResumeHooks(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		text := requestText(req)
		if strings.Contains(text, "rejected by max turns") {
			t.Fatalf("MaxTurns-rejected prompt leaked into accepted request; text:\n%s", text)
		}
		requireRequestContainsInOrder(t, req,
			"prior user task",
			"prior assistant answer",
			"RESUME_HOOK_CONTEXT",
			"accepted after max turns",
		)
		return agenttest.FinalResponse("done")
	})
	sess := restoredSessionWithResumeHook(t, adapter)
	collect := drainEvents(sess)

	sess.mu.Lock()
	sess.cfg.MaxTurns = 1
	sess.turns = 1
	sess.mu.Unlock()

	// These tests assert resume-hook drain ordering, not ProcessInput latency. A
	// fixed wall-clock deadline here flaked under concurrent test-suite load,
	// where scheduling delays (not a hang) could exceed a few seconds. t.Context()
	// is the real deadline, so a genuine hang still fails the run.
	ctx := t.Context()
	_, err := sess.ProcessInput(ctx, "rejected by max turns", nil)
	requireBudgetExhaustion(t, err, exhaustedBudgetTurns, 1, false)
	if got := len(adapter.Requests()); got != 0 {
		t.Fatalf("adapter requests after MaxTurns rejection = %d, want 0", got)
	}
	rejectedHistory := sessionHistoryText(sess)
	if strings.Contains(rejectedHistory, "RESUME_HOOK_CONTEXT") || strings.Contains(rejectedHistory, "rejected by max turns") {
		t.Fatalf("MaxTurns-rejected input consumed resume hooks or appended prompt; history:\n%s", rejectedHistory)
	}

	sess.mu.Lock()
	sess.cfg.MaxTurns = 0
	sess.mu.Unlock()

	if _, err := sess.ProcessInput(ctx, "accepted after max turns", nil); err != nil {
		t.Fatalf("accepted ProcessInput: %v", err)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("adapter requests after accepted input = %d, want 1", got)
	}
	if got := closeAndCountSessionStartHooks(t, sess, collect); got != 1 {
		t.Fatalf("SessionStart hook starts after MaxTurns rejection plus accepted input = %d, want 1", got)
	}
}

func TestRestoreSessionRejectedUserInputKeepsPendingResumeHooks(t *testing.T) {
	t.Parallel()
	adapter := newFakeAdapter("openai", func(req llm.Request) llm.Response {
		requireRequestContainsInOrder(t, req, "RESUME_HOOK_CONTEXT", "accepted user")
		return agenttest.FinalResponse("done")
	})
	sess := restoredSessionWithResumeHook(t, adapter)
	collect := drainEvents(sess)

	if err := sess.Enqueue(context.Background(), ""); err == nil {
		t.Fatal("empty enqueue succeeded, want rejection")
	}
	// These tests assert resume-hook drain ordering, not ProcessInput latency. A
	// fixed wall-clock deadline here flaked under concurrent test-suite load,
	// where scheduling delays (not a hang) could exceed a few seconds. t.Context()
	// is the real deadline, so a genuine hang still fails the run.
	ctx := t.Context()
	if _, err := sess.ProcessInput(ctx, "accepted user", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if got := len(adapter.Requests()); got != 1 {
		t.Fatalf("adapter requests = %d, want 1", got)
	}
	if got := closeAndCountSessionStartHooks(t, sess, collect); got != 1 {
		t.Fatalf("SessionStart hook starts after rejected enqueue plus accepted input = %d, want 1", got)
	}
}

func TestRestoreSessionRejectsCorruptTranscriptWithoutMutation(t *testing.T) {
	t.Parallel()
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	stateDir := t.TempDir()
	meta := resumeSessionMeta(sessionID)
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	path := schema.SessionTranscriptPath(stateDir, sessionID)
	body := `{"kind":"header","format_version":2,"session_id":"` + sessionID + `"}` + "\n{malformed}\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile transcript: %v", err)
	}
	before := snapshotResumeIntegrityTree(t, stateDir)

	sess, err := restoreIntegritySession(stateDir, meta)
	if sess != nil {
		sess.Close()
	}
	if err == nil {
		t.Fatal("RestoreSessionFromMeta accepted a corrupt complete transcript line")
	}
	if after := snapshotResumeIntegrityTree(t, stateDir); after != before {
		t.Fatalf("failed resume mutated artifacts:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestRestoreSessionRejectsTranscriptSessionMismatchWithoutMutation(t *testing.T) {
	t.Parallel()
	const requestedID = "02wMz5Txv1C3Hut0M8GCeB"
	stateDir := t.TempDir()
	meta := resumeSessionMeta(requestedID)
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	path := schema.SessionTranscriptPath(stateDir, requestedID)
	body := `{"kind":"header","format_version":2,"session_id":"02wMz5Txv2enqVTitaig6F"}` + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile transcript: %v", err)
	}
	before := snapshotResumeIntegrityTree(t, stateDir)

	sess, err := restoreIntegritySession(stateDir, meta)
	if sess != nil {
		sess.Close()
	}
	if err == nil {
		t.Fatal("RestoreSessionFromMeta accepted another session's transcript")
	}
	if after := snapshotResumeIntegrityTree(t, stateDir); after != before {
		t.Fatalf("failed resume mutated artifacts:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

func TestRestoreSessionRejectsSymlinkTranscriptWithoutMutation(t *testing.T) {
	t.Parallel()
	const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
	stateDir := t.TempDir()
	meta := resumeSessionMeta(sessionID)
	if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
		t.Fatalf("SaveSessionMeta: %v", err)
	}
	target := filepath.Join(t.TempDir(), "target.jsonl")
	body := `{"kind":"header","format_version":2,"session_id":"` + sessionID + `"}` + "\npartial-tail"
	if err := os.WriteFile(target, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile target: %v", err)
	}
	path := schema.SessionTranscriptPath(stateDir, sessionID)
	if err := os.Symlink(target, path); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	before := snapshotResumeIntegrityTree(t, stateDir)

	sess, err := restoreIntegritySession(stateDir, meta)
	if sess != nil {
		sess.Close()
	}
	if err == nil {
		t.Fatal("RestoreSessionFromMeta followed a transcript symlink")
	}
	if after := snapshotResumeIntegrityTree(t, stateDir); after != before {
		t.Fatalf("failed resume mutated artifacts:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	got, readErr := os.ReadFile(target)
	if readErr != nil {
		t.Fatalf("ReadFile target: %v", readErr)
	}
	if string(got) != body {
		t.Fatalf("symlink target changed: got %q want %q", got, body)
	}
}

func resumeSessionMeta(sessionID string) schema.SessionMeta {
	return schema.SessionMeta{
		ID:        sessionID,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{}).toSnapshot(),
	}
}

func restoreIntegritySession(stateDir string, meta schema.SessionMeta) (*Session, error) {
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	return RestoreSessionFromMetaWithConfig(
		client,
		NewOpenAIProfile(meta.Model),
		execenv.NewLocalExecutionEnvironment(stateDir),
		meta,
		RestoreSessionConfig{StateDir: stateDir, testOnly: testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true}},
	)
}

func snapshotResumeIntegrityTree(t *testing.T, root string) string {
	t.Helper()
	var snapshot strings.Builder
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		snapshot.WriteString(rel)
		snapshot.WriteByte(' ')
		snapshot.WriteString(info.Mode().String())
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			snapshot.WriteString(" -> ")
			snapshot.WriteString(target)
		case info.Mode().IsRegular():
			contents, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			snapshot.WriteString(" = ")
			snapshot.Write(contents)
		}
		snapshot.WriteByte('\n')
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("snapshot artifacts: %v", err)
	}
	return snapshot.String()
}

// TestRestoreSessionStartCarriesTranscriptEntryCount (kata eptj) verifies that
// RestoreSessionFromMeta stamps SessionStartData.TranscriptEntries with the
// exact number of entries transcript.OpenWriterForSession validated on this
// resume — the same count internal/apptranscript's reload path would reach
// scanning the identical file (it numbers turn ids by entry index). A live
// event consumer (internal/appprojector) seeds its own turn-id counter from
// this field so a resumed session's first live turn never mints an id the
// reload path already assigned to a persisted entry.
//
// s.modelResponses (the SessionStartData.Turns field) is deliberately NOT
// this count: it tracks LLM round-trips only, and undercounts whenever a
// non-model-response entry (e.g. a durable steering reminder,
// session_lifecycle.go's appendSteeringTurnDurablyForOwner) was appended to the transcript.
// This test's transcript has exactly 2 entries, both ordinary turns, so a
// regression that quietly swapped the field back to s.modelResponses would
// still pass here — TestRestoreSessionStartTranscriptEntryCountExceedsTurns
// below is the one that forces the distinction.
func TestRestoreSessionStartCarriesTranscriptEntryCount(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	id := "01RESUMETURNSEED0000001"

	meta := resumeSessionMeta(id)
	transcripttest.SeedTranscript(t, dir, meta,
		schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
		schema.NewTurn(schema.TurnAssistant, llm.Assistant("hi")),
	)
	restored, err := RestoreSessionFromMeta(newAskRestoreClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, dir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}

	data, ok := resumeTurnSeedFindSessionStart(t, restored)
	restored.Close()
	if !ok {
		t.Fatal("no SESSION_START event found on the restored session's stream")
	}
	if data.TranscriptEntries != 2 {
		t.Fatalf("SessionStartData.TranscriptEntries = %d, want 2 (the transcript's two persisted entries)", data.TranscriptEntries)
	}
}

// TestRestoreSessionStartTranscriptEntryCountExceedsTurns (kata eptj) proves
// SessionStartData.TranscriptEntries is not just an alias for the pre-existing
// Turns field (s.modelResponses). The transcript here has 2 persisted entries,
// but the persisted meta claims only 1 model round-trip (TurnCount: 1) — the
// gap a real session leaves whenever it durably appends a non-model-response
// entry, e.g. session_lifecycle.go's reconnect steering reminder
// (appendSteeringTurnDurablyForOwner(...)). If a future edit collapsed
// TranscriptEntries back to reading s.modelResponses, this test would still
// see 1, not the 2 the reload path's entry-index numbering would actually
// reach for this same file.
func TestRestoreSessionStartTranscriptEntryCountExceedsTurns(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	id := "01RESUMETURNSEED0000002"

	meta := resumeSessionMeta(id)
	meta.TurnCount = 1 // fewer than the transcript's 2 persisted entries
	transcripttest.SeedTranscript(t, dir, meta,
		schema.NewTurn(schema.TurnUserInput, llm.User("hello")),
		// A durable non-model-response entry (schema.TurnSteering), mirroring what
		// session_lifecycle.go's reconnect steering reminder persists via
		// appendSteeringTurnDurablyForOwner — a second transcript entry that never increments
		// s.modelResponses.
		schema.NewTurn(schema.TurnSteering, llm.User("reminder: ...")),
	)
	restored, err := RestoreSessionFromMeta(newAskRestoreClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, dir)
	if err != nil {
		t.Fatalf("RestoreSessionFromMeta: %v", err)
	}

	data, ok := resumeTurnSeedFindSessionStart(t, restored)
	restored.Close()
	if !ok {
		t.Fatal("no SESSION_START event found on the restored session's stream")
	}
	if data.Turns != 1 {
		t.Fatalf("test setup: SessionStartData.Turns = %d, want 1 (meta.TurnCount passthrough)", data.Turns)
	}
	if data.TranscriptEntries != 2 {
		t.Fatalf("SessionStartData.TranscriptEntries = %d, want 2 — must count persisted entries, not s.modelResponses (Turns=%d)", data.TranscriptEntries, data.Turns)
	}
}

// resumeTurnSeedFindSessionStart drains sess.Events() non-destructively up to
// the first SESSION_START (every event up to and including it was already
// queued synchronously during construction, so this never blocks).
func resumeTurnSeedFindSessionStart(t *testing.T, sess *Session) (events.SessionStartData, bool) {
	t.Helper()
	for {
		select {
		case ev := <-sess.Events():
			if ev.Kind == events.EventSessionStart {
				data, ok := ev.Data.(events.SessionStartData)
				return data, ok
			}
		default:
			return events.SessionStartData{}, false
		}
	}
}

// resumeForMessage restores the session a dead daemon left in dir, as a message
// that wakes it does. The model runs first on its first request.
func resumeForMessage(t *testing.T, dir, id string, first func(sess *Session)) *Session {
	t.Helper()
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("load the session: %v", err)
	}
	var restored *Session
	client := llm.NewClient()
	client.Register(newFakeAdapter("openai", answers(func(llm.Request) llm.Response {
		first(restored)
		return agenttest.FinalResponse("done")
	})...))
	restored, err = RestoreSessionFromMetaWithConfig(client, withTestSessionNamer(client, NewOpenAIProfile("gpt-5.2")), execenv.NewLocalExecutionEnvironment(dir), meta,
		RestoreSessionConfig{StateDir: dir, testOnly: sharingHostProbe(testConfig{})})
	if err != nil {
		t.Fatalf("restore the session: %v", err)
	}
	t.Cleanup(restored.Close)
	return restored
}

// The person who wakes a session sends a message to a session at rest. The
// daemon may first take what the last one left, and the message waits for that
// instead of coming back to the person.
func TestTheMessageThatWakesASessionRunsBehindTheWorkItLeft(t *testing.T) {
	t.Parallel()

	t.Run("messages that waited in the queue", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		queueOneMutation(t, crashed, "cm-waiting", "waiting")
		queueOneMutation(t, crashed, "cm-next", "next")
		crashed.Close()

		restored := resumeForMessage(t, dir, crashed.ID(), func(sess *Session) {
			startMutation(t, sess, "woke")
			// Its answer was lost, so the client sends it again.
			startMutation(t, sess, "woke")
		})
		runServeProbes(t, restored)
		assertRanInOrder(t, restored, "waiting", "next", "woke")
	})

	t.Run("a queued message the last daemon was running, with one more behind it", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		queueOneMutation(t, crashed, "cm-running", "running")
		claimed := crashed.popQueueHead()
		if claimed.ClientMutationID != "cm-running" {
			t.Fatalf("claimed %q, want the queued message", claimed.ClientMutationID)
		}
		crashed.beginExecution(claimed.StableTurnID)
		if err := crashed.acceptUserInput(withQueuedClientMutation(tripwireCtx(t), claimed), claimed.Text, nil, nil, true); err != nil {
			t.Fatalf("leave the turn running: %v", err)
		}
		queueOneMutation(t, crashed, "cm-behind", "behind")
		crashed.Close()

		restored := resumeForMessage(t, dir, crashed.ID(), func(sess *Session) { startMutation(t, sess, "woke") })
		runServeProbes(t, restored)
		assertRanInOrder(t, restored, "running", "behind", "woke")
	})

	t.Run("a queued message the last daemon had only taken", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		queueOneMutation(t, crashed, "cm-taken", "taken")
		if claimed := crashed.popQueueHead(); claimed.ClientMutationID != "cm-taken" {
			t.Fatalf("claimed %q, want the queued message", claimed.ClientMutationID)
		}
		crashed.Close()

		restored := resumeForMessage(t, dir, crashed.ID(), func(sess *Session) { startMutation(t, sess, "woke") })
		runServeProbes(t, restored)
		assertRanInOrder(t, restored, "taken", "woke")
	})

	t.Run("another client's message sent meanwhile", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		queueOneMutation(t, crashed, "cm-waiting", "waiting")
		crashed.Close()

		restored := resumeForMessage(t, dir, crashed.ID(), func(sess *Session) {
			startMutation(t, sess, "other")
			startMutation(t, sess, "woke")
		})
		runServeProbes(t, restored)
		assertRanInOrder(t, restored, "waiting", "other", "woke")
	})

	t.Run("a start this daemon has not taken yet", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		startMutation(t, crashed, "waiting")
		crashed.Close()

		restored := resumeForMessage(t, dir, crashed.ID(), func(*Session) {})
		startMutation(t, restored, "woke")
		runServeProbes(t, restored)
		assertRanInOrder(t, restored, "waiting", "woke")
	})

	t.Run("a Stop of the work it found", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		crashed := newOrderTestSession(t, dir, nil)
		startMutation(t, crashed, "stopped")
		crashed.Close()

		restored := resumeForMessage(t, dir, crashed.ID(), func(*Session) {})
		startMutation(t, restored, "woke")
		stopped, err := restored.InterruptClientMutation(tripwireCtx(t), appwire.TurnInterruptParams{ClientMutationID: "stop"}, func() {})
		if err != nil {
			t.Fatalf("stop: %v", err)
		}
		if got := restored.clientMutations.Snapshot().Journal["cm-stopped"].StableTurnID; stopped.Receipt.TurnID != got {
			t.Fatalf("Stop ended turn %q, want the message that was waiting first, %q", stopped.Receipt.TurnID, got)
		}
		runServeProbes(t, restored)
		assertRanInOrder(t, restored, "woke")
	})
}

// recoveredTurnSession builds the reported flow's durable state: a turn/start
// accepted into a session whose process then died before the turn was ever
// claimed. It returns the restored session (closed by t.Cleanup), the stable id
// of the turn this process inherited, and the client mutation id the dead
// prompt was accepted under.
func recoveredTurnSession(t *testing.T) (restored *Session, inheritedTurnID, deadMutationID string) {
	t.Helper()
	dir := t.TempDir()
	crashed := newQueuePersistTestSession(t, dir)
	id := crashed.ID()
	deadMutationID = "cm-dead-turn"
	started, err := crashed.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: deadMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "the prompt that died mid-turn"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart (dead turn): %v", err)
	}
	// The process dies here: the turn/start is durably accepted and names the
	// active turn, but nothing ever ran it.
	crashed.Close()

	restored = restoreQueuePersistTestSession(t, dir, id)
	t.Cleanup(restored.Close)
	if got := restored.admission.RecoveredTurnID(); got != started.Turn.ID {
		t.Fatalf("recoveredTurnID = %q, want the inherited turn %q", got, started.Turn.ID)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != started.Turn.ID {
		t.Fatalf("restored ActiveTurnID = %q, want the inherited turn %q", got, started.Turn.ID)
	}
	return restored, started.Turn.ID, deadMutationID
}

// recoveredIncorporatedTurnSession builds the durable state the live mid-turn
// e2e leaves behind: the dead process had CLAIMED the start and INCORPORATED
// its user transcript entry before it was killed with the model round in
// flight. Unlike recoveredTurnSession, the inherited pending execution reads
// "incorporated" after restore and never becomes "claimed" again -- restore
// only resets a CLAIMED start to accepted for the runner to reclaim, and the
// runner's reclaim of an incorporated start leaves the incorporation mark as it
// found it.
func recoveredIncorporatedTurnSession(t *testing.T) (restored *Session, inheritedTurnID, deadMutationID string) {
	t.Helper()
	dir := t.TempDir()
	crashed := newQueuePersistTestSession(t, dir)
	id := crashed.ID()
	deadMutationID = "cm-dead-turn"
	started, err := crashed.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: deadMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "the prompt that died mid-turn"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart (dead turn): %v", err)
	}
	claimed, ok, err := crashed.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim the dead turn: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.StableTurnID != started.Turn.ID {
		t.Fatalf("claim = %q, want the dead turn %q", claimed.StableTurnID, started.Turn.ID)
	}
	// The user input turn is written to the transcript and its store mark set
	// before the model round, so a kill during the round leaves the execution
	// incorporated.
	if err := crashed.markClaimedUserTranscriptIncorporated(deadMutationID); err != nil {
		t.Fatalf("mark the dead turn incorporated: %v", err)
	}
	crashed.Close()

	restored = restoreQueuePersistTestSession(t, dir, id)
	t.Cleanup(restored.Close)
	if got := restored.admission.RecoveredTurnID(); got != started.Turn.ID {
		t.Fatalf("recoveredTurnID = %q, want the inherited turn %q", got, started.Turn.ID)
	}
	return restored, started.Turn.ID, deadMutationID
}

func isClientMutationConflict(err error) bool {
	var wire appwire.WireError
	return errors.As(err, &wire) && wire.Code == appwire.CodeConflict
}

func acceptFollowUp(t *testing.T, s *Session, id, text string) appwire.TurnStartResponse {
	t.Helper()
	response, err := s.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: id,
		Input:            []appwire.InputItem{{Type: "text", Text: text}},
	})
	if err != nil {
		t.Fatalf("turn/start behind the recovered turn was refused: %v", err)
	}
	return response
}

// TestClaimOrdersALegacyInheritedTurnBeforeTheFollowUp keeps the rule the
// inherited priority exists for: an inherited turn whose id is a legacy
// "turn_11" spelling carries no reserved sequence to compare, so only the
// explicit priority orders it ahead of a follow-up admitted behind it.
func TestClaimOrdersALegacyInheritedTurnBeforeTheFollowUp(t *testing.T) {
	t.Parallel()
	restored, _, deadMutationID := recoveredTurnSession(t)

	const legacy = "turn_11"
	if err := restored.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		pending := snapshot.PendingExecutions[deadMutationID]
		pending.TurnID = legacy
		snapshot.PendingExecutions[deadMutationID] = pending
		record := snapshot.Journal[deadMutationID]
		record.StableTurnID = legacy
		snapshot.Journal[deadMutationID] = record
		snapshot.ActiveTurnID = legacy
		return nil
	}); err != nil {
		t.Fatalf("rewrite the inherited turn id: %v", err)
	}
	restored.admission.SetRecoveredTurnID(legacy)

	// The follow-up is admitted while the inherited turn is claimed, and the
	// inherited claim is then handed back -- the state the recovered give-back
	// leaves -- so both starts are claimable together.
	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the legacy inherited turn: ok=%v err=%v", ok, err)
	}
	acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	if err := restored.returnClaimedClientMutationStart(deadMutationID); err != nil {
		t.Fatalf("hand the legacy inherited claim back: %v", err)
	}

	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.StableTurnID != legacy {
		t.Fatalf("claim = %q, want the legacy inherited turn %q first", claimed.StableTurnID, legacy)
	}
}

// TestClaimOrdersTheOlderFollowUpWhenANewerOneIsCapturedAsInherited pins the
// crash the unconditional inherited priority caused. Once the recovered turn
// completes, the accept side names the slot only when it is FREE, so a NEWER
// follow-up can hold the freed slot while an OLDER follow-up is still pending
// accepted. If the process dies before the claim re-names the slot, restore
// captures that NEWER turn as the inherited one. Prioritising the inherited turn
// unconditionally then runs the newer prompt before the older one -- the very
// out-of-order replay this ordering exists to prevent. Sequence order already
// puts a genuinely inherited turn first (it was reserved earlier), so the
// priority must apply only when the inherited id has no sequence to compare.
func TestClaimOrdersTheOlderFollowUpWhenANewerOneIsCapturedAsInherited(t *testing.T) {
	t.Parallel()
	restored, _, deadMutationID := recoveredTurnSession(t)

	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the inherited turn: ok=%v err=%v", ok, err)
	}
	older := acceptFollowUp(t, restored, "cm-follow-up-older", "the older follow-up")
	newer := acceptFollowUp(t, restored, "cm-follow-up-newer", "the newer follow-up")
	if older.Turn.ID == newer.Turn.ID {
		t.Fatalf("fixture: both follow-ups have turn id %q", older.Turn.ID)
	}

	// The recovered turn finished and released the slot; a crash before the claim
	// re-named it left the NEWER follow-up holding the slot, so restore captures
	// it as the inherited turn.
	if err := restored.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		delete(snapshot.PendingExecutions, deadMutationID)
		delete(snapshot.Journal, deadMutationID)
		snapshot.ActiveTurnID = newer.Turn.ID
		return nil
	}); err != nil {
		t.Fatalf("model the crash capture: %v", err)
	}
	restored.admission.SetRecoveredTurnID(newer.Turn.ID)

	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.StableTurnID != older.Turn.ID {
		t.Fatalf("claim = %q, want the OLDER follow-up %q before the newer %q captured as inherited",
			claimed.StableTurnID, older.Turn.ID, newer.Turn.ID)
	}
}

// TestRunnableNamesTheIncorporatedQueueTurnTheClaimTakesWhenAStartIsAlsoClaimable
// pins the runnable predicate to the claim path's precedence. With a claimable
// start AND an incorporated queue turn that owns the active slot, the claim
// path resumes the queue turn first; a predicate that answered from the map's
// iteration order could name a different turn, arming cancellation for a turn
// the claim does not take.
func TestRunnableNamesTheIncorporatedQueueTurnTheClaimTakesWhenAStartIsAlsoClaimable(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	t.Cleanup(sess.Close)

	// A queue entry the transcript already holds: queued, claimed through the
	// queue path, then marked incorporated -- the queue branch's qualifying shape.
	queueOneMutation(t, sess, "cm-incorporated-queue", "a queued message")
	// A claimable start.
	started, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-pending-start",
		Input:            []appwire.InputItem{{Type: "text", Text: "the pending start"}},
	})
	if err != nil {
		t.Fatalf("accept the start: %v", err)
	}
	queued, refusal := sess.popQueueHeadRefusingPoison()
	if refusal != nil || queued.ClientMutationID != "cm-incorporated-queue" {
		t.Fatalf("claim the queued message: queued=%#v refusal=%v", queued, refusal)
	}
	queueTurnID := queued.StableTurnID
	if queueTurnID == "" {
		t.Fatal("fixture: the claimed queued message has no stable turn id")
	}
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		pending := snapshot.PendingExecutions["cm-incorporated-queue"]
		pending.ExecutionState = "incorporated"
		snapshot.PendingExecutions["cm-incorporated-queue"] = pending
		record := snapshot.Journal["cm-incorporated-queue"]
		record.ExecutionState = "incorporated"
		snapshot.Journal["cm-incorporated-queue"] = record
		snapshot.ActiveTurnID = queueTurnID
		return nil
	}); err != nil {
		t.Fatalf("mark the queued mutation incorporated: %v", err)
	}
	startTurnID := started.Turn.ID

	named, runnable := sess.runnableClientMutationStartTurnID()
	if !runnable {
		t.Fatal("the incorporated queue turn was not reported runnable")
	}
	if named != queueTurnID {
		t.Fatalf("runnable named %q, want the incorporated queue turn %q that owns the active slot, not the start %q", named, queueTurnID, startTurnID)
	}

	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.StableTurnID != named {
		t.Fatalf("the claim took %q but the runnable predicate named %q", claimed.StableTurnID, named)
	}
	if claimed.StableTurnID != queueTurnID {
		t.Fatalf("claim = %q, want the incorporated queue turn %q the predicate named", claimed.StableTurnID, queueTurnID)
	}
}

// TestAcceptBehindRecoveredTurnBeforeItIsClaimed covers the window in which the
// inherited turn is only accepted: restore resets a claimed start so that the
// runner can reclaim it. A follow-up is admitted there like any other, takes
// neither the slot nor the place of the inherited turn, and runs after it.
func TestAcceptBehindRecoveredTurnBeforeItIsClaimed(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, deadMutationID := recoveredTurnSession(t)

	pending := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID]
	if pending.ExecutionState != "accepted" {
		t.Fatalf("inherited pending state = %q, want it merely accepted before any claim", pending.ExecutionState)
	}
	response := acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	if response.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("receipt disposition = %q, want applied", response.Receipt.Disposition)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != inheritedTurnID {
		t.Fatalf("ActiveTurnID after the follow-up = %q, want the inherited turn %q untouched", got, inheritedTurnID)
	}

	for _, want := range []string{inheritedTurnID, response.Turn.ID} {
		claimed, ok, err := restored.claimClientMutationStart()
		if err != nil || !ok || claimed.StableTurnID != want {
			t.Fatalf("claim = %q ok=%v err=%v, want %q", claimed.StableTurnID, ok, err, want)
		}
	}
}

// TestAcceptBehindRecoveredTurnAdmittedOnceItRuns covers the durable state the
// live mid-turn e2e leaves: an INCORPORATED inherited start is already running,
// and the follow-up is admitted behind it.
func TestAcceptBehindRecoveredTurnAdmittedOnceItRuns(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, deadMutationID := recoveredIncorporatedTurnSession(t)

	pending := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID]
	if pending.ExecutionState != "incorporated" {
		t.Fatalf("inherited pending state = %q, want incorporated", pending.ExecutionState)
	}
	response := acceptFollowUp(t, restored, "cm-new-prompt", "the prompt sent after the crash")
	if response.Receipt.Disposition != appwire.MutationDispositionApplied {
		t.Fatalf("receipt disposition = %q, want applied", response.Receipt.Disposition)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != inheritedTurnID {
		t.Fatalf("ActiveTurnID after the follow-up was admitted = %q, want the inherited running turn %q", got, inheritedTurnID)
	}
}

// TestAcceptBehindRecoveredTurnKeepsTheRunningName pins the ownership rule: an
// accepted follow-up does NOT rename the active slot. The slot names the turn
// that is RUNNING, so repointing it at an accepted-but-unrun follow-up would
// aim a Stop at the wrong turn. The follow-up names the slot when it is CLAIMED
// instead.
func TestAcceptBehindRecoveredTurnKeepsTheRunningName(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, _ := recoveredTurnSession(t)
	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the inherited turn: ok=%v err=%v", ok, err)
	}
	response := acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	if response.Turn.ID == inheritedTurnID {
		t.Fatalf("the follow-up reused the inherited turn id %q", inheritedTurnID)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != inheritedTurnID {
		t.Fatalf("ActiveTurnID after accepting the follow-up = %q, want the inherited running turn %q", got, inheritedTurnID)
	}
}

// TestClaimBehindRecoveredTurnTakesTheInheritedTurnFirstThenTheFollowUp pins
// FIFO claim order. Ranging over a Go map has no ordering guarantee, so the
// inherited turn and the follow-up admitted behind it were claimable in
// arbitrary order and the serve loop runs whatever it claims. The reserved turn
// sequence is the order the user spoke: the inherited turn was reserved before
// the crash, so it is claimed first and the follow-up runs after it.
func TestClaimBehindRecoveredTurnTakesTheInheritedTurnFirstThenTheFollowUp(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, _ := recoveredTurnSession(t)

	first, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("first claim: claimed=%#v ok=%v err=%v", first, ok, err)
	}
	if first.StableTurnID != inheritedTurnID {
		t.Fatalf("first claim = %q, want the inherited turn %q claimed first", first.StableTurnID, inheritedTurnID)
	}

	response := acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	followUpTurnID := response.Turn.ID

	second, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("second claim: claimed=%#v ok=%v err=%v", second, ok, err)
	}
	if second.StableTurnID != followUpTurnID {
		t.Fatalf("second claim = %q, want the follow-up %q claimed next", second.StableTurnID, followUpTurnID)
	}
}

// TestClaimAfterRecoveredTurnReleasedNamesTheClaimedTurnActive pins the claim's
// authority over the slot when a free-slot grab races it.
//
// Accept names the slot only when it is free, so once the recovered turn
// settles and clears the slot, a NEW follow-up can be accepted into it and name
// the slot before the serve loop claims the OLDEST pending start. The claim
// must re-name the slot for the turn it is about to run, or a Stop fences the
// free-slot grab -- dropping its prompt -- while the turn actually running is
// never stopped.
func TestClaimAfterRecoveredTurnReleasedNamesTheClaimedTurnActive(t *testing.T) {
	t.Parallel()
	restored, _, deadMutationID := recoveredTurnSession(t)

	// The inherited turn runs and the older follow-up is admitted behind it, so
	// it does NOT take the slot.
	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the inherited turn: ok=%v err=%v", ok, err)
	}
	olderResponse := acceptFollowUp(t, restored, "cm-older-follow-up", "the older follow-up")
	olderTurnID := olderResponse.Turn.ID

	// The inherited turn settles through the ordinary path, releasing the slot.
	if err := restored.markClaimedUserTranscriptIncorporated(deadMutationID); err != nil {
		t.Fatalf("mark inherited turn incorporated: %v", err)
	}
	if err := restored.completeClientMutationTurn(deadMutationID); err != nil {
		t.Fatalf("complete inherited turn: %v", err)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != "" {
		t.Fatalf("ActiveTurnID after the inherited turn settled = %q, want the slot released", got)
	}

	// The newer follow-up is accepted into the now-free slot and the accept-side
	// rule names it.
	newerResponse := acceptFollowUp(t, restored, "cm-newer-follow-up", "the newer follow-up")
	newerTurnID := newerResponse.Turn.ID
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != newerTurnID {
		t.Fatalf("ActiveTurnID after the free-slot grab = %q, want %q", got, newerTurnID)
	}

	// The claim takes the OLDEST pending start and is authoritative about the
	// slot: it re-names it for the turn about to run.
	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim the older follow-up: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.StableTurnID != olderTurnID {
		t.Fatalf("claim = %q, want the OLDEST pending start %q", claimed.StableTurnID, olderTurnID)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != olderTurnID {
		t.Fatalf("ActiveTurnID after the claim = %q, want the claimed turn %q (the free-slot grab named %q)",
			got, olderTurnID, newerTurnID)
	}

	// A Stop now fences the turn that is actually running.
	interrupt, err := restored.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "cm-stop",
	}, func() {})
	if err != nil {
		t.Fatalf("interrupt after the claim: %v", err)
	}
	if interrupt.Receipt.TurnID != olderTurnID {
		t.Fatalf("Stop fenced %q, want the claimed running turn %q", interrupt.Receipt.TurnID, olderTurnID)
	}
	snapshot := restored.clientMutations.Snapshot()
	if record := snapshot.Journal["cm-older-follow-up"]; record.ExecutionState != "interrupted" {
		t.Fatalf("older follow-up after the Stop = %#v, want it interrupted", record)
	}
	if newer, ok := snapshot.PendingExecutions["cm-newer-follow-up"]; !ok || newer.ExecutionState != "accepted" {
		t.Fatalf("newer follow-up after the Stop = %#v ok=%v, want it still accepted", newer, ok)
	}
}

// TestInterruptWhileRecoveredTurnRunsFencesTheInheritedTurn pins the Stop
// target: the accepted follow-up must not steal the Stop from the running
// inherited turn. The interrupt names no turn; it fences whatever the durable
// slot names. If accepting the follow-up renamed the slot, a Stop would fence
// the follow-up -- cancelling the running turn while marking the user's
// brand-new pending start interrupted and clearing the slot, silently dropping
// the prompt they just sent.
func TestInterruptWhileRecoveredTurnRunsFencesTheInheritedTurn(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, _ := recoveredTurnSession(t)

	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the inherited turn: ok=%v err=%v", ok, err)
	}
	followUpResponse := acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	followUpTurnID := followUpResponse.Turn.ID

	cancels := 0
	interrupt, err := restored.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "cm-stop",
	}, func() { cancels++ })
	if err != nil {
		t.Fatalf("interrupt while the inherited turn runs: %v", err)
	}
	if cancels != 1 {
		t.Fatalf("interrupt cancelled %d times, want 1", cancels)
	}
	if interrupt.Receipt.TurnID != inheritedTurnID {
		t.Fatalf("Stop fenced %q, want the inherited running turn %q (the follow-up is %q)",
			interrupt.Receipt.TurnID, inheritedTurnID, followUpTurnID)
	}
	snapshot := restored.clientMutations.Snapshot()
	if record := snapshot.Journal["cm-dead-turn"]; record.ExecutionState != "interrupted" {
		t.Fatalf("inherited turn record after the Stop = %#v, want it interrupted", record)
	}
	if _, still := snapshot.PendingExecutions["cm-dead-turn"]; still {
		t.Fatal("the interrupted inherited turn remained a pending execution")
	}
	followUp, ok := snapshot.PendingExecutions["cm-follow-up"]
	if !ok || followUp.ExecutionState != "accepted" {
		t.Fatalf("follow-up pending after the Stop = %#v ok=%v, want it still accepted", followUp, ok)
	}
	if record := snapshot.Journal["cm-follow-up"]; record.ExecutionState == "interrupted" ||
		record.OperationState == mutationstore.OperationTerminal {
		t.Fatalf("the Stop retired the follow-up's pending start: %#v", record)
	}
}

// TestClaimDuringInterruptFenceLeavesTheFollowUpPending is the race the review
// found: a Stop that lands between the claim's armed callback and the claim
// itself.
//
// An interrupt fence names the turn a Stop is ending and is finalized against
// that turn alone. A start claim that slips in behind the fence would take the
// follow-up admitted behind the fenced turn: the Stop's cancellation unwinds
// the fenced turn, finalization never reaches the follow-up, and the claimed
// start is left with no runner to run it and no interrupt to release it. The
// claim refuses while the fence exists, and the follow-up stays pending until
// the fence is finalized -- and is claimable the moment it clears.
func TestClaimDuringInterruptFenceLeavesTheFollowUpPending(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, _ := recoveredTurnSession(t)

	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the inherited turn: ok=%v err=%v", ok, err)
	}
	followUpResponse := acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	followUpTurnID := followUpResponse.Turn.ID

	// The Stop races this claim. Its fence is durable -- set by the accept below
	// -- while the claim is already in flight, and it finalizes only after the
	// claim has run. cancelAndWait is what holds it open, and the hook is the
	// claim's OWN armed callback, so the fence is provably set in the window
	// between that callback and the claim's serializer.
	fenceSet := make(chan struct{})
	releaseCancel := make(chan struct{})
	stopDone := make(chan error, 1)
	var claimOnce sync.Once
	restored.cfg.testOnly.clientMutationStartClaiming = func() {
		claimOnce.Do(func() {
			go func() {
				_, stopErr := restored.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
					ClientMutationID: "cm-stop",
				}, func() {
					close(fenceSet)
					<-releaseCancel
				})
				stopDone <- stopErr
			}()
			<-fenceSet
		})
	}

	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil {
		t.Fatalf("claim during the interrupt fence: %v", err)
	}
	if ok {
		t.Fatalf("claim during the interrupt fence claimed %q, want nothing claimed", claimed.StableTurnID)
	}

	snapshot := restored.clientMutations.Snapshot()
	if snapshot.InterruptFence == nil {
		t.Fatal("the fence was not set when the claim ran; the race was not reached")
	}
	followUp, ok := snapshot.PendingExecutions["cm-follow-up"]
	if !ok || followUp.ExecutionState != "accepted" {
		t.Fatalf("follow-up during the fence = %#v ok=%v, want it still accepted and unclaimed", followUp, ok)
	}
	if got := snapshot.ActiveTurnID; got != inheritedTurnID {
		t.Fatalf("ActiveTurnID during the fence = %q, want the fenced turn %q still running", got, inheritedTurnID)
	}

	// The Stop finalizes. It retires the fenced turn alone, so the follow-up is
	// still there, still accepted, and claimable the moment the fence is gone.
	close(releaseCancel)
	if err := <-stopDone; err != nil {
		t.Fatalf("interrupt: %v", err)
	}
	snapshot = restored.clientMutations.Snapshot()
	if snapshot.InterruptFence != nil {
		t.Fatalf("fence after the Stop finalized = %#v, want nil", snapshot.InterruptFence)
	}
	followUp, ok = snapshot.PendingExecutions["cm-follow-up"]
	if !ok || followUp.ExecutionState != "accepted" {
		t.Fatalf("follow-up after the fence finalized = %#v ok=%v, want it still accepted", followUp, ok)
	}

	claimed, ok, err = restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim after the fence finalized: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.StableTurnID != followUpTurnID {
		t.Fatalf("claim after the fence finalized = %q, want the follow-up %q", claimed.StableTurnID, followUpTurnID)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != followUpTurnID {
		t.Fatalf("ActiveTurnID after the follow-up is claimed = %q, want %q", got, followUpTurnID)
	}
}

// TestClearedInterruptFenceWakesThePendingFollowUp pins the fix for the
// stranding the fence guard trades for. The claim path refuses every start
// while a fence exists, so a follow-up admitted behind the recovered turn waits
// for the fence to clear -- and nothing else wakes the start path: the Stop
// parked the queue and the steering wake only serves steering. Without an
// explicit start wake the follow-up is accepted and never runs.
func TestClearedInterruptFenceWakesThePendingFollowUp(t *testing.T) {
	t.Parallel()
	restored, _, _ := recoveredTurnSession(t)

	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the inherited turn: ok=%v err=%v", ok, err)
	}
	followUpResponse := acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	followUpTurnID := followUpResponse.Turn.ID

	woke := make(chan struct{}, 8)
	restored.SetClientMutationStartWakeFunc(func() {
		select {
		case woke <- struct{}{}:
		default:
		}
	})
	// Installing the wake fires it once if a start is already runnable; drain
	// that so the signal below can only be the fence clearing.
drain:
	for {
		select {
		case <-woke:
		default:
			break drain
		}
	}

	if _, err := restored.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
		ClientMutationID: "cm-stop",
	}, func() {}); err != nil {
		t.Fatalf("interrupt while the follow-up waits: %v", err)
	}

	select {
	case <-woke:
	default:
		t.Fatal("clearing the interrupt fence did not wake the pending follow-up start")
	}

	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim after the fence cleared: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.StableTurnID != followUpTurnID {
		t.Fatalf("claim after the fence cleared = %q, want the follow-up %q", claimed.StableTurnID, followUpTurnID)
	}
}

// TestInterruptFenceHoldsTheFollowUpOutOfTheRunnableCheck pins the runnable
// predicate to the claim guard it feeds. The claim path refuses EVERY start
// while an interrupt fence exists, so the runnable check must report the same
// thing. The old check skipped only a pending start whose turn id equalled the
// fence's ExpectedTurnID -- the fenced turn -- so a follow-up admitted behind
// the running recovered turn still read as runnable: ProcessClientMutationStart
// armed cancellation for it, the claim then refused it, and the runner was
// cleared, a spurious arm/clear on every wake. hasRunnableClientMutationStart
// also feeds sessionWorkPending and WireState, so the session read as processing
// while the fence blocked its only pending work.
//
// The fence here names the RUNNING inherited turn, which is exactly the case the
// equality-only check let through: the follow-up's id differs from
// ExpectedTurnID, so it was reported runnable under the fence.
func TestInterruptFenceHoldsTheFollowUpOutOfTheRunnableCheck(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, _ := recoveredTurnSession(t)

	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the inherited turn: ok=%v err=%v", ok, err)
	}
	followUpResponse := acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	followUpTurnID := followUpResponse.Turn.ID

	if id, runnable := restored.runnableClientMutationStartTurnID(); !runnable || id != followUpTurnID {
		t.Fatalf("before the fence: runnable=(%q,%v), want the follow-up %q runnable", id, runnable, followUpTurnID)
	}

	// A Stop fences the inherited turn, which is still running. The follow-up is
	// a different turn, so the fence does not name it.
	if err := restored.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		snapshot.InterruptFence = &mutationstore.InterruptFence{
			ClientMutationID: "cm-stop",
			ExpectedTurnID:   inheritedTurnID,
		}
		return nil
	}); err != nil {
		t.Fatalf("arm interrupt fence: %v", err)
	}

	if id, runnable := restored.runnableClientMutationStartTurnID(); runnable {
		t.Fatalf("under the fence: runnable=(%q,%v), want no start runnable while the fence exists", id, runnable)
	}
	if restored.hasRunnableClientMutationStart() {
		t.Fatal("hasRunnableClientMutationStart reported work while the fence blocks the only pending start")
	}

	disarmTestInterruptFence(t, restored)

	if id, runnable := restored.runnableClientMutationStartTurnID(); !runnable || id != followUpTurnID {
		t.Fatalf("after the fence cleared: runnable=(%q,%v), want the follow-up %q runnable", id, runnable, followUpTurnID)
	}
	if !restored.hasRunnableClientMutationStart() {
		t.Fatal("hasRunnableClientMutationStart did not report the follow-up runnable after the fence cleared")
	}
}

// TestRunnableStartNamesTheOldestReservedFollowUpLikeTheClaim pins the runnable
// predicate to the claim path's order. Two follow-ups are admitted behind the
// recovered turn, so PendingExecutions holds two claimable starts; ranging that
// map gives no order, so a predicate that returned whichever start it reached
// first could name a different turn than the claim path -- which deliberately
// claims the oldest reserved turn -- and cancellation would be armed for the
// wrong turn. The predicate must name exactly the turn the claim takes.
func TestRunnableStartNamesTheOldestReservedFollowUpLikeTheClaim(t *testing.T) {
	t.Parallel()
	restored, _, _ := recoveredTurnSession(t)

	if _, ok, err := restored.claimClientMutationStart(); err != nil || !ok {
		t.Fatalf("claim the inherited turn: ok=%v err=%v", ok, err)
	}
	// The two follow-ups are admitted in this order, and each reserve is minted
	// monotonically from snapshot.NextTurnSequence, so the first is the OLDER of
	// the two -- the one the claim path must take.
	oldest := acceptFollowUp(t, restored, "cm-follow-up-oldest", "the older follow-up")
	newer := acceptFollowUp(t, restored, "cm-follow-up-newer", "the newer follow-up")
	if oldest.Turn.ID == newer.Turn.ID {
		t.Fatalf("the two follow-ups share a turn id %q", oldest.Turn.ID)
	}

	runnableID, runnable := restored.runnableClientMutationStartTurnID()
	if !runnable {
		t.Fatal("the admitted follow-ups are not runnable")
	}
	if runnableID != oldest.Turn.ID {
		t.Fatalf("runnable start = %q, want the oldest reserved follow-up %q (the newer is %q)",
			runnableID, oldest.Turn.ID, newer.Turn.ID)
	}

	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim the follow-up: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.StableTurnID != runnableID {
		t.Fatalf("claim took %q but the runnable check named %q", claimed.StableTurnID, runnableID)
	}
	if claimed.StableTurnID != oldest.Turn.ID {
		t.Fatalf("claim took %q, want the oldest reserved follow-up %q", claimed.StableTurnID, oldest.Turn.ID)
	}
}

// TestFailedRecoveredTurnGivesItsClaimBackSoTheFollowUpCannotJumpAhead pins the
// fix for the failure path the review found. A follow-up can be admitted while
// the recovered turn is claimed, but if that turn's run then
// fails BEFORE its prompt is recorded -- a failure that is not a transcript
// refusal -- ProcessClientMutationStart would leave it claimed. The claim
// selection offers only accepted/incorporated starts, so the recovered turn
// would be skipped, the follow-up would be claimed next, and ActiveTurnID would
// move off the recovered turn; restart recovery would then replay the recovered
// turn after the newer prompt. The recovered turn's claim is handed back
// instead, so it is claimed again before the follow-up.
func TestFailedRecoveredTurnGivesItsClaimBackSoTheFollowUpCannotJumpAhead(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, deadMutationID := recoveredTurnSession(t)

	// The follow-up arrives once the recovered turn is claimed. The announce seam
	// is that instant -- the claim has committed and the turn is about to run.
	var followUp appwire.TurnStartResponse
	var announceOnce sync.Once
	restored.cfg.testOnly.clientMutationStartAnnounced = func() {
		announceOnce.Do(func() {
			followUp = acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
		})
	}
	restored.cfg.testOnly.failTurnBeforeRecording = func() error { return errors.New("pre-turn failure") }
	_, processed, runErr := restored.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {})
	if runErr == nil {
		t.Fatal("the recovered turn's run did not fail")
	}
	if !processed {
		t.Fatalf("the recovered turn was never claimed: processed=%v err=%v", processed, runErr)
	}
	if followUp.Turn.ID == "" {
		t.Fatal("the follow-up was not admitted behind the claimed recovered turn; the scenario was not reached")
	}

	// The claim is back as accepted: left claimed instead, the follow-up
	// admitted behind it is claimed next and ActiveTurnID moves off the
	// recovered turn, which restart recovery then replays out of order.
	if got := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID].ExecutionState; got != "accepted" {
		t.Fatalf("recovered pending after its prompt failed to record = %q, want it handed back as accepted; left claimed, the follow-up %q is claimed first", got, followUp.Turn.ID)
	}
	// The slot still names the recovered turn, and a later prompt waits behind
	// it too.
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != inheritedTurnID {
		t.Fatalf("ActiveTurnID after the failed recovered turn = %q, want the recovered turn %q", got, inheritedTurnID)
	}
	acceptFollowUp(t, restored, "cm-later", "another prompt")

	// The recovered-first ordering re-claims the recovered turn, not the
	// follow-up admitted behind it.
	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim after the failed recovered turn: ok=%v err=%v", ok, err)
	}
	if claimed.StableTurnID != inheritedTurnID {
		t.Fatalf("claim after the failed recovered turn = %q, want the recovered turn %q before the follow-up %q",
			claimed.StableTurnID, inheritedTurnID, followUp.Turn.ID)
	}
}

// TestTranscriptRefusalDoesNotSpendTheRecoveredOneShotRetry pins the case the
// pre-existing give-back owns. When the recovered turn's run fails as a
// transcript refusal, that give-back returns the claim; the recovered-turn
// branch must not then spend its one retry on the same, already-returned claim.
// Spending it would leave the recovered turn with no in-process retry left for a
// later genuine pre-incorporation failure, which is the retry the bound allows.
//
// The transcript refusal is delivered through the run seam (the writer is not
// actually broken), so the session can still run the turn again afterwards.
func TestTranscriptRefusalDoesNotSpendTheRecoveredOneShotRetry(t *testing.T) {
	t.Parallel()
	restored, _, deadMutationID := recoveredTurnSession(t)

	var refusal error
	refusal = transcript.ErrWriterClosed
	restored.cfg.testOnly.failTurnBeforeRecording = func() error { return refusal }

	// First failure: a transcript refusal. The pre-existing give-back returns the
	// claim; the recovered branch must leave the one-shot unspent.
	if _, processed, runErr := restored.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {}); runErr == nil || !processed {
		t.Fatalf("the transcript refusal run: processed=%v err=%v", processed, runErr)
	}
	if restored.admission.RecoveredTurnClaimReturned() {
		t.Fatal("a transcript refusal spent the recovered turn's one-shot retry on an already-returned claim")
	}
	if got := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID].ExecutionState; got != "accepted" {
		t.Fatalf("recovered pending after the transcript refusal = %q, want the pre-existing give-back to have returned it", got)
	}

	// The retry is still available: a later genuine pre-incorporation failure of
	// the same turn hands the claim back and only then spends the one-shot.
	refusal = errors.New("pre-turn failure")
	if _, processed, runErr := restored.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {}); runErr == nil || !processed {
		t.Fatalf("the genuine failure run: processed=%v err=%v", processed, runErr)
	}
	if !restored.admission.RecoveredTurnClaimReturned() {
		t.Fatal("the genuine pre-incorporation failure did not use the retry the transcript refusal left unspent")
	}
	if got := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID].ExecutionState; got != "accepted" {
		t.Fatalf("recovered pending after the genuine failure = %q, want it handed back as accepted", got)
	}
}

// TestAGiveBackTheDiskRefusesStillHolds pins that the store write returning the
// claim need not succeed: the recovered turn is accepted again in memory, so it
// still runs ahead of a follow-up admitted behind it, and the one retry is
// spent like any other.
//
// The store fault is armed at the announce seam -- after the claim committed and
// before the run -- so the give-back's own write is the next store mutation.
func TestAGiveBackTheDiskRefusesStillHolds(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, deadMutationID := recoveredTurnSession(t)

	var announceOnce sync.Once
	restored.cfg.testOnly.clientMutationStartAnnounced = func() {
		announceOnce.Do(func() {
			acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
			restored.clientMutations.Faults.BeforeEffectSnapshotRename = func() error {
				restored.clientMutations.Faults.BeforeEffectSnapshotRename = nil
				return errors.New("store write failed")
			}
		})
	}
	restored.cfg.testOnly.failTurnBeforeRecording = func() error { return errors.New("pre-turn failure") }

	_, processed, runErr := restored.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {})
	if runErr == nil || !processed {
		t.Fatalf("the recovered turn's run: processed=%v err=%v, want the claim committed and the run failed", processed, runErr)
	}
	if !restored.admission.RecoveredTurnClaimReturned() {
		t.Fatal("the give-back did not spend the one-shot retry")
	}
	if got := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID].ExecutionState; got != "accepted" {
		t.Fatalf("recovered pending after the give-back = %q, want it handed back as accepted", got)
	}
	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim after the give-back: ok=%v err=%v", ok, err)
	}
	if claimed.StableTurnID != inheritedTurnID {
		t.Fatalf("claim after the give-back = %q, want the recovered turn %q ahead of the follow-up", claimed.StableTurnID, inheritedTurnID)
	}
}

// TestRecordedRecoveredTurnIsNotHandedBackEvenWhenTheMarkWriteFailed pins the
// duplicate the give-back must not cause. The user-input turn is durably appended
// BEFORE the store's incorporation mark is written, so a mark write that fails
// leaves a pending the store still calls "claimed" whose turn is already on disk.
// Gated on the mark alone, the give-back would return that claim, the runner
// would re-claim it, and the recovered prompt's user turn would be appended --
// and its model round run -- a second time.
//
// The mark failure itself has no seam, so the test builds the exact state it
// leaves: the recovered turn's user entry is in the transcript, the pending is
// still claimed, and the run then fails.
func TestRecordedRecoveredTurnIsNotHandedBackEvenWhenTheMarkWriteFailed(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, deadMutationID := recoveredTurnSession(t)

	var announceOnce sync.Once
	restored.cfg.testOnly.clientMutationStartAnnounced = func() {
		announceOnce.Do(func() {
			// The entry lands; the mark write is the step that failed.
			turn := schema.NewTurn(schema.TurnUserInput, llm.User("the prompt that died mid-turn"))
			turn.ClientMutationID = deadMutationID
			turn.StableTurnID = inheritedTurnID
			if err := restored.appendUserInputTurnRefusingPoison(turn); err != nil {
				t.Errorf("append the recovered turn's user entry: %v", err)
			}
		})
	}
	restored.cfg.testOnly.failTurnBeforeRecording = func() error { return errors.New("run failed after the entry landed") }

	if _, processed, runErr := restored.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {}); runErr == nil || !processed {
		t.Fatalf("the recovered turn's run: processed=%v err=%v, want the claim committed and the run failed", processed, runErr)
	}
	if got := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID].ExecutionState; got != "claimed" {
		t.Fatalf("recovered pending after a failure whose user entry already landed = %q, want it left claimed: handing it back would append the prompt twice", got)
	}
	if restored.admission.RecoveredTurnClaimReturned() {
		t.Fatal("the give-back fired for a turn whose user entry is already in the transcript")
	}

	// Nothing may run again: the recorded turn is not re-claimable, so no second
	// append and no second model round.
	_, again, againErr := restored.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {})
	if again {
		t.Fatalf("the recovered turn ran again after its prompt was already recorded (err=%v)", againErr)
	}
	count := 0
	for _, entry := range restored.history {
		if entry.ClientMutationID == deadMutationID {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("the transcript holds %d user turns for the recovered prompt %q, want exactly 1", count, deadMutationID)
	}
}

// TestFailedRecoveredTurnGivesItsClaimBackOnlyOnce pins the BOUND on the
// give-back: one in-process retry for a failure that may be transient, then the
// claim is left claimed so restart recovery owns it rather than the process
// spinning on a persistent failure. The cost is pinned honestly, not smoothed
// over: once the one-shot is spent and the recovered turn is stuck claimed, the
// claim selection skips it and the follow-up admitted behind it IS claimed next,
// moving ActiveTurnID onto the follow-up. Restart recovery still replays the
// recovered turn, so its prompt is not lost -- it just runs after the follow-up
// in that case.
func TestFailedRecoveredTurnGivesItsClaimBackOnlyOnce(t *testing.T) {
	t.Parallel()
	restored, inheritedTurnID, deadMutationID := recoveredTurnSession(t)

	var followUp appwire.TurnStartResponse
	var announceOnce sync.Once
	restored.cfg.testOnly.clientMutationStartAnnounced = func() {
		announceOnce.Do(func() {
			followUp = acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
		})
	}
	restored.cfg.testOnly.failTurnBeforeRecording = func() error { return errors.New("pre-turn failure") }

	// First failure: the claim is handed back, so the recovered turn is
	// claimable again and runs ahead of the follow-up.
	if _, processed, runErr := restored.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {}); runErr == nil || !processed {
		t.Fatalf("first run of the recovered turn: processed=%v err=%v", processed, runErr)
	}
	if got := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID].ExecutionState; got != "accepted" {
		t.Fatalf("recovered pending after the first failure = %q, want it handed back as accepted", got)
	}
	if !restored.admission.RecoveredTurnClaimReturned() {
		t.Fatal("the give-back did not spend its one-shot for the recovered turn")
	}

	// Second consecutive failure of the same turn: the bound is spent, so the
	// claim stays claimed -- today's behaviour -- and restart recovery owns it.
	if _, processed, runErr := restored.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {}); runErr == nil || !processed {
		t.Fatalf("second run of the recovered turn: processed=%v err=%v", processed, runErr)
	}
	if got := restored.clientMutations.Snapshot().PendingExecutions[deadMutationID].ExecutionState; got != "claimed" {
		t.Fatalf("recovered pending after the SECOND failure = %q, want it left claimed: the give-back is bounded to one retry", got)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != inheritedTurnID {
		t.Fatalf("ActiveTurnID after the second failure = %q, want the recovered turn %q still claimed", got, inheritedTurnID)
	}

	// The known cost of the bound, pinned: stuck claimed, the recovered turn is
	// skipped by the selection, so the follow-up IS claimed next and takes the
	// slot -- it runs before the recovered turn, which restart recovery replays.
	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claim after the bounded second failure: ok=%v err=%v", ok, err)
	}
	if claimed.StableTurnID != followUp.Turn.ID {
		t.Fatalf("claim after the bounded second failure = %q, want the follow-up %q claimed ahead of the stuck recovered turn %q (the known cost of the bound)",
			claimed.StableTurnID, followUp.Turn.ID, inheritedTurnID)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != followUp.Turn.ID {
		t.Fatalf("ActiveTurnID once the follow-up is claimed = %q, want %q", got, followUp.Turn.ID)
	}
}

// TestFailedOrdinaryTurnKeepsItsClaim pins what must NOT change: a turn this
// process started, failing the same way before its prompt is recorded, keeps its
// claim exactly as it does today. Only the inherited recovered turn's claim is
// handed back.
func TestFailedOrdinaryTurnKeepsItsClaim(t *testing.T) {
	t.Parallel()
	sess := newQueuePersistTestSession(t, t.TempDir())
	t.Cleanup(sess.Close)
	if _, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-ordinary-turn",
		Input:            []appwire.InputItem{{Type: "text", Text: "an ordinary prompt"}},
	}); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	if sess.admission.RecoveredTurnID() != "" {
		t.Fatalf("fixture: recoveredTurnID = %q, want an ordinary session", sess.admission.RecoveredTurnID())
	}

	sess.cfg.testOnly.failTurnBeforeRecording = func() error { return errors.New("pre-turn failure") }
	_, processed, runErr := sess.ProcessClientMutationStart(t.Context(), func(string, ClientMutationStartPhase) {})
	if runErr == nil || !processed {
		t.Fatalf("ordinary turn: processed=%v err=%v, want the claim committed and the run failed", processed, runErr)
	}
	if got := sess.clientMutations.Snapshot().PendingExecutions["cm-ordinary-turn"].ExecutionState; got != "claimed" {
		t.Fatalf("ordinary turn pending after the failure = %q, want it still claimed as today", got)
	}
}

// TestQueueOriginInheritedTurnLeavesNoRecoveredTurn pins the queue-origin
// exception. A queued message that was mid-run at the crash also leaves
// ActiveTurnID set, but no turn/start owns it, so it leaves recoveredTurnID
// empty. A follow-up start waits behind it all the same.
func TestQueueOriginInheritedTurnLeavesNoRecoveredTurn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	crashed := newQueuePersistTestSession(t, dir)
	id := crashed.ID()
	const queueMutationID = "cm-queued-turn"

	if _, err := crashed.AcceptClientMutationQueue(appwire.TurnQueueParams{
		ClientMutationID: queueMutationID,
		Input:            []appwire.InputItem{{Type: "text", Text: "a queued message that died mid-run"}},
	}); err != nil {
		t.Fatalf("turn/queue: %v", err)
	}
	queued := crashed.popQueueHead()
	if queued.ClientMutationID != queueMutationID {
		t.Fatalf("popQueueHead = %#v, want the queued message %q", queued, queueMutationID)
	}
	queueTurnID := queued.StableTurnID
	if queueTurnID == "" {
		t.Fatal("the claimed queued message has no stable turn id")
	}
	// Its user turn was incorporated before the process died.
	if err := crashed.markClaimedUserTranscriptIncorporated(queueMutationID); err != nil {
		t.Fatalf("mark the queued turn incorporated: %v", err)
	}
	crashed.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	t.Cleanup(restored.Close)
	if got := restored.admission.RecoveredTurnID(); got != "" {
		t.Fatalf("recoveredTurnID = %q, want empty for a queue-origin inherited turn", got)
	}
	if got := restored.clientMutations.Snapshot().ActiveTurnID; got != queueTurnID {
		t.Fatalf("restored ActiveTurnID = %q, want the inherited queue turn %q", got, queueTurnID)
	}
	acceptFollowUp(t, restored, "cm-follow-up", "the follow-up")
	for _, want := range []string{queueMutationID, "cm-follow-up"} {
		claimed, ok, err := restored.claimClientMutationStart()
		if err != nil || !ok || claimed.ClientMutationID != want {
			t.Fatalf("claim = %q ok=%v err=%v, want %q", claimed.ClientMutationID, ok, err, want)
		}
		if _, err := restored.completeClientMutationTurnWithState(want, "terminal"); err != nil {
			t.Fatalf("settle %q: %v", want, err)
		}
	}
}

// TestUnnamedContinuationOwnsItsSteering pins #4599: a client turn/start can
// reserve the durable active-turn name in the window before a goal continuation
// is admitted, which makes the continuation run unnamed (the refusal itself is
// pinned by TestMintRunningTurnIDRefusesWhenATurnIsAlreadyNamed). Steering
// recorded during that run must name the execution that is actually running,
// not the reserved turn that is not. Both recording sites are covered: a queued
// steer drained by the continuation's acceptance and a steer appended directly
// mid-turn.
func TestUnnamedContinuationOwnsItsSteering(t *testing.T) {
	t.Parallel()
	const drainedText = "daemon steer drained by the continuation"
	const appendedText = "daemon steer appended during the continuation"

	var sess *Session
	var runningID string
	step := func(llm.Request) llm.Response {
		sess.mu.Lock()
		runningID = sess.execution.turnID
		sess.mu.Unlock()
		sess.appendSteeringTurn(appendedText, events.SteeringKindTaskInactive)
		return agenttest.FinalResponse("continued")
	}
	sess = newTestSessionForEnvctx(t, withSteps(step))
	serveSessionWithMutationStore(t, sess)
	if err := sess.steerKind(drainedText, events.SteeringKindTaskInactive); err != nil {
		t.Fatalf("queue the steer the continuation drains: %v", err)
	}

	// The real admission path reserves the slot the way the daemon does: the
	// start is accepted but never claimed, so ActiveTurnID names a turn that is
	// not running when the continuation is admitted.
	accepted, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-continuation-owner",
		Input:            []appwire.InputItem{{Type: "text", Text: "reserve the active turn"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	held := accepted.Turn.ID
	if held == "" {
		t.Fatal("turn/start reserved no active turn; the test is not in the state it means to be")
	}

	if _, err := sess.ProcessInputKind(context.Background(), "keep going", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind(EntryContinuation): %v", err)
	}

	owners := make(map[string]string)
	sess.mu.Lock()
	for _, turn := range sess.history {
		if turn.Kind == schema.TurnSteering && (turn.Message.Text() == drainedText || turn.Message.Text() == appendedText) {
			owners[turn.Message.Text()] = turn.OwningTurnID
		}
	}
	sess.mu.Unlock()

	if runningID == "" || runningID == held {
		t.Fatalf("continuation ran under %q, want its own execution id distinct from the held %q", runningID, held)
	}
	for _, text := range []string{drainedText, appendedText} {
		if owners[text] != runningID {
			t.Fatalf("steering %q OwningTurnID = %q, want the running execution %q (held turn %q)",
				text, owners[text], runningID, held)
		}
	}
	if got := sess.clientMutations.Snapshot().ActiveTurnID; got != held {
		t.Fatalf("ActiveTurnID = %q after the continuation, want the held %q untouched", got, held)
	}
}

// TestStopDuringUnnamedContinuationTargetsRunningTurn pins #5802: a Stop
// accepted while an unnamed continuation runs must fence the execution that is
// running, not the reserved mutation turn that holds the durable active-turn
// slot. The fence is captured from inside the running step, before the turn can
// finalize.
func TestStopDuringUnnamedContinuationTargetsRunningTurn(t *testing.T) {
	t.Parallel()

	var sess *Session
	var runningID, fencedID string
	step := func(llm.Request) llm.Response {
		sess.mu.Lock()
		runningID = sess.execution.turnID
		sess.mu.Unlock()
		// The fence is read inside cancelAndWait: it is persisted before the
		// cancellation and finalized after it, so this is the only point where
		// it is still visible.
		cancelAndWait := func() {
			if fence := sess.clientMutations.Snapshot().InterruptFence; fence != nil {
				fencedID = fence.ExpectedTurnID
			}
		}
		if _, err := sess.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
			ClientMutationID: "cm-stop-during-continuation",
		}, cancelAndWait); err != nil {
			t.Errorf("InterruptClientMutation during the continuation: %v", err)
		}
		return agenttest.FinalResponse("continued")
	}
	sess = newTestSessionForEnvctx(t, withSteps(step))
	serveSessionWithMutationStore(t, sess)

	accepted, err := sess.AcceptClientMutationStart(appwire.TurnStartParams{
		ClientMutationID: "cm-reserved-for-stop",
		Input:            []appwire.InputItem{{Type: "text", Text: "reserve the active turn"}},
	})
	if err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	held := accepted.Turn.ID
	if held == "" {
		t.Fatal("turn/start reserved no active turn; the test is not in the state it means to be")
	}

	if _, err := sess.ProcessInputKind(context.Background(), "keep going", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind(EntryContinuation): %v", err)
	}

	if runningID == "" || runningID == held {
		t.Fatalf("continuation ran under %q, want its own execution id distinct from the held %q", runningID, held)
	}
	if fencedID != runningID {
		t.Fatalf("Stop fenced turn %q, want the running execution %q (held reserved turn %q)", fencedID, runningID, held)
	}
}

// TestStopDuringRecoveredLegacyTurnFencesThePendingMutation pins the other half
// of #5802's fence contract: a recovered legacy turn runs under a fresh t_* id
// while PendingExecutions keeps the recorded turn_<n> name, and that pending
// name -- not the execution id -- is what finalization and recovery match. A
// fence naming the execution id would skip the stopped mutation, leaving it to
// rerun after the restart.
func TestStopDuringRecoveredLegacyTurnFencesThePendingMutation(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	start := appwire.TurnStartParams{
		ClientMutationID: "start-legacy-stop",
		Input:            []appwire.InputItem{{Type: "text", Text: "a turn recorded with a legacy name"}},
	}
	if _, err := sess.AcceptClientMutationStart(start); err != nil {
		t.Fatalf("AcceptClientMutationStart: %v", err)
	}
	claimed, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if err := sess.acceptUserInput(
		withQueuedClientMutation(context.Background(), claimed),
		claimed.Text,
		claimed.Images,
		nil,
		false,
	); err != nil {
		t.Fatalf("incorporate start: %v", err)
	}
	// Rewrite the incorporated start to the legacy spelling a pre-identity
	// store carries: the pending mutation keeps turn_11 while a resumed
	// execution mints a fresh t_* id.
	if err := sess.clientMutations.Mutate(func(snapshot *mutationstore.Snapshot) error {
		pending := snapshot.PendingExecutions[start.ClientMutationID]
		pending.TurnID = "turn_11"
		snapshot.PendingExecutions[start.ClientMutationID] = pending
		record := snapshot.Journal[start.ClientMutationID]
		record.StableTurnID = "turn_11"
		snapshot.Journal[start.ClientMutationID] = record
		snapshot.ActiveTurnID = "turn_11"
		return nil
	}); err != nil {
		t.Fatalf("rewrite to legacy identity: %v", err)
	}

	sess.beginExecution("turn_11")
	sess.mu.Lock()
	runningID := sess.execution.turnID
	sess.mu.Unlock()
	if runningID == "" || runningID == "turn_11" {
		t.Fatalf("legacy execution ran under %q, want a fresh id distinct from turn_11", runningID)
	}

	injected := errors.New("crash after the legacy interrupt fence")
	sess.clientMutations.Faults.AfterReservation = func() error { return injected }
	interrupt := appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-legacy-recovery",
	}
	if _, err := sess.InterruptClientMutation(context.Background(), interrupt, func() {}); !errors.Is(err, injected) {
		t.Fatalf("InterruptClientMutation error = %v, want %v", err, injected)
	}
	fenced := sess.clientMutations.Snapshot()
	if fenced.InterruptFence == nil {
		t.Fatal("no interrupt fence was persisted")
	}
	if got := fenced.InterruptFence.ExpectedTurnID; got != "turn_11" {
		t.Fatalf("fence names %q, want the pending legacy mutation turn_11 (running execution %q)", got, runningID)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	recovered := restored.clientMutations.Snapshot()
	if got := recovered.Journal[start.ClientMutationID].ExecutionState; got != "interrupted" {
		t.Fatalf("recovered target execution state = %q, want interrupted", got)
	}
	if _, still := recovered.PendingExecutions[start.ClientMutationID]; still {
		t.Fatal("recovered stopped legacy turn is still pending and can rerun")
	}
	if recovered.ActiveTurnID != "" || recovered.InterruptFence != nil {
		t.Fatalf("recovered terminal state: active=%q fence=%#v", recovered.ActiveTurnID, recovered.InterruptFence)
	}
	if claimed, ok, err := restored.claimClientMutationStart(); err != nil || ok {
		t.Fatalf("stopped legacy turn remained claimable after recovery: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
}

// TestStopAfterSamplingFencesTheSuccessorClaim covers the window between the
// interrupt's execution sample and its fence reservation. If the sampled turn
// finishes and a successor start is claimed in that window, the fence must name
// the claimed successor: a stale execution id would finalize the wrong
// mutation and leave the successor claimed until restart.
func TestStopAfterSamplingFencesTheSuccessorClaim(t *testing.T) {
	t.Parallel()

	sess := newQueuePersistTestSession(t, t.TempDir())
	defer sess.Close()
	running := appwire.TurnStartParams{
		ClientMutationID: "start-sampled-running",
		Input:            []appwire.InputItem{{Type: "text", Text: "the turn sampled by the Stop"}},
	}
	if _, err := sess.AcceptClientMutationStart(running); err != nil {
		t.Fatalf("AcceptClientMutationStart(running): %v", err)
	}
	claimedRunning, ok, err := sess.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("claimClientMutationStart(running): claimed=%#v ok=%v err=%v", claimedRunning, ok, err)
	}
	sess.beginExecution(claimedRunning.StableTurnID)
	if err := sess.acceptUserInput(
		withQueuedClientMutation(context.Background(), claimedRunning),
		claimedRunning.Text,
		claimedRunning.Images,
		nil,
		false,
	); err != nil {
		t.Fatalf("incorporate running start: %v", err)
	}
	sess.mu.Lock()
	runningID := sess.execution.turnID
	sess.mu.Unlock()

	successor := appwire.TurnStartParams{
		ClientMutationID: "start-claimed-successor",
		Input:            []appwire.InputItem{{Type: "text", Text: "claimed after the Stop sampled"}},
	}

	var (
		interruptSampledOnce sync.Once
		successorID          string
	)
	sess.cfg.testOnly.interruptSampled = func() {
		interruptSampledOnce.Do(func() {
			sess.completeExecution(schema.TurnCompleted)
			if err := sess.completeClientMutationTurn(claimedRunning.ClientMutationID); err != nil {
				t.Errorf("completeClientMutationTurn(running) in the sampled window: %v", err)
				return
			}
			if _, err := sess.AcceptClientMutationStart(successor); err != nil {
				t.Errorf("AcceptClientMutationStart(successor) in the sampled window: %v", err)
				return
			}
			claimed, ok, err := sess.claimClientMutationStart()
			if err != nil || !ok {
				t.Errorf("claimClientMutationStart(successor) in the sampled window: claimed=%#v ok=%v err=%v", claimed, ok, err)
				return
			}
			successorID = claimed.StableTurnID
		})
	}
	interrupt := appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-after-sampling",
	}
	if _, err := sess.InterruptClientMutation(context.Background(), interrupt, nil); err != nil {
		t.Fatalf("InterruptClientMutation: %v", err)
	}
	if successorID == "" {
		t.Fatal("the successor was not claimed; the test did not exercise the sampling-to-reservation window")
	}
	if successorID == runningID {
		t.Fatalf("successor claimed the running turn's id %q; the window was not exercised", successorID)
	}
	snapshot := sess.clientMutations.Snapshot()
	if got := snapshot.Journal[interrupt.ClientMutationID].StableTurnID; got != successorID {
		t.Fatalf("interrupt finalized against %q, want the claimed successor %q (sampled execution %q)", got, successorID, runningID)
	}
	if got := snapshot.Journal[successor.ClientMutationID].ExecutionState; got != "interrupted" {
		t.Fatalf("claimed successor state = %q, want interrupted", got)
	}
	if _, still := snapshot.PendingExecutions[successor.ClientMutationID]; still {
		t.Fatal("claimed successor remained pending after the Stop finalized")
	}
}

// TestStopDuringContinuationAdmissionKeepsTheReservedStart covers the window
// after the session marks itself processing but before beginExecution registers
// the continuation: the execution sample is empty while the durable slot names
// an accepted-but-unrun start. The fence must not name that bystander, because
// finalizing would delete the accepted input it never ran.
func TestStopDuringContinuationAdmissionKeepsTheReservedStart(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	sess := newQueuePersistTestSession(t, dir)
	id := sess.ID()
	reserved := appwire.TurnStartParams{
		ClientMutationID: "start-reserved-beside-continuation",
		Input:            []appwire.InputItem{{Type: "text", Text: "input that must survive the Stop"}},
	}
	if _, err := sess.AcceptClientMutationStart(reserved); err != nil {
		t.Fatalf("AcceptClientMutationStart(reserved): %v", err)
	}
	// processOneInput has entered SessionProcessing, but beginExecution has not
	// registered the continuation yet, so the execution sample is empty.
	sess.mu.Lock()
	sess.state = SessionProcessing
	sess.mu.Unlock()
	var interruptSampledOnce sync.Once
	sess.cfg.testOnly.interruptSampled = func() {
		interruptSampledOnce.Do(func() {
			// The continuation starts before the fence is reserved, but its id was
			// not in the sample. The fence must still leave the accepted start
			// alone: it never ran, and the cancellation ends the continuation.
			sess.beginExecution("")
		})
	}
	interrupt := appwire.TurnInterruptParams{
		ClientMutationID: "interrupt-during-continuation-admission",
	}
	if _, err := sess.InterruptClientMutation(context.Background(), interrupt, nil); err != nil {
		t.Fatalf("InterruptClientMutation: %v", err)
	}
	snapshot := sess.clientMutations.Snapshot()
	pending, ok := snapshot.PendingExecutions[reserved.ClientMutationID]
	if !ok {
		t.Fatal("the accepted start was deleted by an interrupt that never ran it")
	}
	if pending.ExecutionState != "accepted" {
		t.Fatalf("accepted start state = %q, want accepted", pending.ExecutionState)
	}
	if len(snapshot.Journal[reserved.ClientMutationID].Payload) == 0 {
		t.Fatal("the accepted start's payload was cleared by an interrupt that never ran it")
	}
	if got := snapshot.Journal[interrupt.ClientMutationID].StableTurnID; got != "" {
		t.Fatalf("interrupt targeted %q, want no durable target during continuation admission", got)
	}
	sess.Close()

	restored := restoreQueuePersistTestSession(t, dir, id)
	defer restored.Close()
	recovered := restored.clientMutations.Snapshot()
	recoveredPending, ok := recovered.PendingExecutions[reserved.ClientMutationID]
	if !ok || recoveredPending.ExecutionState != "accepted" {
		t.Fatalf("recovered accepted start = %#v, present=%v; want an accepted pending execution", recoveredPending, ok)
	}
	if len(recovered.Journal[reserved.ClientMutationID].Payload) == 0 {
		t.Fatal("recovery lost the accepted start's payload")
	}
	claimed, ok, err := restored.claimClientMutationStart()
	if err != nil || !ok {
		t.Fatalf("reserved start not claimable after recovery: claimed=%#v ok=%v err=%v", claimed, ok, err)
	}
	if claimed.ClientMutationID != reserved.ClientMutationID {
		t.Fatalf("recovered claim = %q, want the reserved start %q", claimed.ClientMutationID, reserved.ClientMutationID)
	}
}

// TestStopAtCommunicateBoundaryKeepsTheReservedStart covers the other half of
// the admission window: deliverIfCommunicated has already set the session idle
// while the continuation's execution is still running. The Stop must still
// treat the accepted start as a bystander, not retire input it never ran.
func TestStopAtCommunicateBoundaryKeepsTheReservedStart(t *testing.T) {
	t.Parallel()

	var sess *Session
	var interruptErr error
	step := func(llm.Request) llm.Response {
		return agenttest.ToolCallResponse(communicateCall("boundary-communicate", "done"))
	}
	sess = newTestSessionForEnvctx(t, withSteps(step))
	serveSessionWithMutationStore(t, sess)

	reserved := appwire.TurnStartParams{
		ClientMutationID: "start-reserved-at-communicate-boundary",
		Input:            []appwire.InputItem{{Type: "text", Text: "input that must survive the boundary Stop"}},
	}
	if _, err := sess.AcceptClientMutationStart(reserved); err != nil {
		t.Fatalf("AcceptClientMutationStart(reserved): %v", err)
	}
	var boundaryOnce sync.Once
	sess.cfg.testOnly.afterCommunicateBoundary = func(s *Session) {
		boundaryOnce.Do(func() {
			_, interruptErr = s.InterruptClientMutation(context.Background(), appwire.TurnInterruptParams{
				ClientMutationID: "interrupt-at-communicate-boundary",
			}, nil)
		})
	}
	if _, err := sess.ProcessInputKind(context.Background(), "keep going", nil, EntryContinuation); err != nil {
		t.Fatalf("ProcessInputKind(EntryContinuation): %v", err)
	}
	if interruptErr != nil {
		t.Fatalf("InterruptClientMutation at the communicate boundary: %v", interruptErr)
	}
	snapshot := sess.clientMutations.Snapshot()
	pending, ok := snapshot.PendingExecutions[reserved.ClientMutationID]
	if !ok || pending.ExecutionState != "accepted" {
		t.Fatalf("reserved start at the boundary = %#v, present=%v; want an accepted pending execution", pending, ok)
	}
	if len(snapshot.Journal[reserved.ClientMutationID].Payload) == 0 {
		t.Fatal("the boundary Stop cleared the reserved start's payload")
	}
}

// These tests cover issue #4528: the manual retire's wait pre-check must see
// the obligations whose read used to block (a running job, a watch, a journal
// only NotifyPending record, and the attention registry), so a retire that
// lands beside one refuses at once instead of waiting out the namer (#4055's
// red/green shape). A source that cannot be read without waiting contributes
// no evidence and keeps today's wait.

// assertManualRetireRefusedAtOnce requires the retire to refuse without
// parking its timer on the namer, and the refusal snapshot to name category.
func assertManualRetireRefusedAtOnce(t *testing.T, c *RetirementController, clk *agenttest.FakeClock, category, sessionID string) {
	t.Helper()
	done := startManualClaim(c)
	select {
	case got := <-done:
		if got.err != nil || got.claim != nil {
			t.Fatalf("manual retire beside %s = claim %v, %v; want a refusal", category, got.claim, got.err)
		}
		if !hasRetirementBlockerFor(got.snapshot.Blockers, category, sessionID) {
			t.Fatalf("refusal snapshot lost the %s obligation: %+v", category, got.snapshot.Blockers)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("manual retire waited for the namer beside %s", category)
	}
	if n := clk.BlockedCount(); n != 0 {
		t.Fatalf("manual retire parked %d timer(s) beside %s", n, category)
	}
}

// assertManualRetireWaitsThenClaims requires the next retire to wait for the
// namer (the obligation that previously skipped the wait is gone) and to claim
// once the namer is released.
func assertManualRetireWaitsThenClaims(t *testing.T, c *RetirementController, clk *agenttest.FakeClock, release func()) {
	t.Helper()
	done := startManualClaim(c)
	awaitManualClaimWaiting(t, clk, done)
	release()
	got := <-done
	if got.err != nil || got.claim == nil {
		t.Fatalf("manual retire after the obligation settled = %+v, %v; want a claim", got.snapshot, got.err)
	}
	if err := c.Abort(got.claim, ""); err != nil {
		t.Fatal(err)
	}
}

// startRunningRetirementShell registers a real job-manager run without spawning
// a process (createShell only appends job_started and records the run), and
// settles it at cleanup without an owner notification.
func startRunningRetirementShell(t *testing.T, root *Session) *jobstore.JobRecord {
	t.Helper()
	rec, err := root.jobManager.createShell(createShellOpts{Command: "sleep 300", Description: "original running job"})
	if err != nil {
		t.Fatalf("start running shell: %v", err)
	}
	t.Cleanup(func() {
		if err := finalizeRetirementShell(root, rec.JobID); err != nil {
			t.Errorf("finalize fixture shell: %v", err)
		}
	})
	return rec
}

// finalizeRetirementShell settles a fixture run with no notification: there is
// no owner result to deliver in these tests, and a NotifyPending record would
// itself be evidence the transition assertions must not see.
func finalizeRetirementShell(root *Session, jobID string) error {
	jm := root.jobManager
	run, _, _ := jm.recordForRead(jobID)
	if run == nil {
		return nil
	}
	return jm.finalizeKeptSync(run, jobstore.StatusCompleted, "fixture_cleanup", nil)
}

func appendRetirementJournalEvents(t *testing.T, root *Session, events ...jobstore.Event) {
	t.Helper()
	for _, event := range events {
		if err := root.jobManager.store.Append(event); err != nil {
			t.Fatalf("append job journal event %s: %v", event.Kind, err)
		}
	}
}

// seedJournalPendingJob writes a terminal job whose notification survives only
// in the journal, the state rematerializeDurablePendings exists to recover.
func seedJournalPendingJob(t *testing.T, root *Session, jobID, generation string) {
	t.Helper()
	now := time.Now()
	startedAt := now
	appendRetirementJournalEvents(t, root,
		jobstore.Event{Kind: jobstore.EventJobStarted, TS: now, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: root.ID(), VisibleToSession: root.ID(), StartedAt: &startedAt},
		jobstore.Event{Kind: jobstore.EventJobFinished, TS: now, JobID: jobID, Status: jobstore.StatusCompleted, Reason: "exit_zero", TerminalGen: generation},
		jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: now, JobID: jobID, TerminalGen: generation},
	)
}

// TestManualRetireDoesNotWaitForARunningJobBesideTheNamer is #4528's running
// job case: the run is in-memory owner state, so the pre-check can read it
// without touching the journal.
func TestManualRetireDoesNotWaitForARunningJobBesideTheNamer(t *testing.T) {
	t.Parallel()
	root, c, clk, release := blockedNamerSession(t)
	rec := startRunningRetirementShell(t, root)

	assertManualRetireRefusedAtOnce(t, c, clk, "job", root.ID())

	// Transition back to useful operation: once the run is settled, the
	// evidence is gone and the retire waits for the namer as #3921 requires.
	if err := finalizeRetirementShell(root, rec.JobID); err != nil {
		t.Fatal(err)
	}
	assertManualRetireWaitsThenClaims(t, c, clk, release)
}

// TestManualRetireDoesNotWaitForAnActiveWatchBesideTheNamer is #4528's watch
// case: watches are in-memory counters too.
func TestManualRetireDoesNotWaitForAnActiveWatchBesideTheNamer(t *testing.T) {
	t.Parallel()
	root, c, clk, release := blockedNamerSession(t)
	registered, err := root.jobManager.configureWatch(watch.Request{Target: "caller", Source: "self", AfterSeconds: 60})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = root.jobManager.clearWatchByID(registered.WatchID)
	})

	assertManualRetireRefusedAtOnce(t, c, clk, "watch", root.ID())

	if _, err := root.jobManager.clearWatchByID(registered.WatchID); err != nil {
		t.Fatal(err)
	}
	assertManualRetireWaitsThenClaims(t, c, clk, release)
}

// TestManualRetireDoesNotWaitForAJournalOnlyPendingNotificationBesideTheNamer
// is #4528's journal case: the inbox queue does not mirror this record, so the
// read has to see the journal itself.
func TestManualRetireDoesNotWaitForAJournalOnlyPendingNotificationBesideTheNamer(t *testing.T) {
	t.Parallel()
	root, c, clk, release := blockedNamerSession(t)
	const jobID = "job-4528-journal"
	const generation = "gen-4528-journal"
	seedJournalPendingJob(t, root, jobID, generation)
	if pending := root.peekNotifications(); pending != 0 {
		t.Fatalf("fixture journal pending also reached the in-memory queue: %d", pending)
	}

	assertManualRetireRefusedAtOnce(t, c, clk, "notification", root.ID())

	// The delivery marker settles the durable notification; the retire then
	// waits for the namer again.
	appendRetirementJournalEvents(t, root, jobstore.Event{Kind: jobstore.EventJobNotificationDelivered, TS: time.Now(), JobID: jobID, TerminalGen: generation})
	assertManualRetireWaitsThenClaims(t, c, clk, release)
}

// TestManualRetireDoesNotWaitForPendingAttentionBesideTheNamer is #4528's
// attention case. The registry is set directly, as the attention tests do; the
// read under attentionMu is the production predicate.
func TestManualRetireDoesNotWaitForPendingAttentionBesideTheNamer(t *testing.T) {
	t.Parallel()
	root, c, clk, release := blockedNamerSession(t)
	const attentionID = "attention-4528"
	root.attentionMu.Lock()
	if root.rootAttentionWakeIDs == nil {
		root.rootAttentionWakeIDs = make(map[string]struct{})
	}
	root.rootAttentionWakeIDs[attentionID] = struct{}{}
	root.attentionMu.Unlock()

	assertManualRetireRefusedAtOnce(t, c, clk, "notification", root.ID())

	root.attentionMu.Lock()
	delete(root.rootAttentionWakeIDs, attentionID)
	root.attentionMu.Unlock()
	assertManualRetireWaitsThenClaims(t, c, clk, release)
}

// TestManualRetireKeepsWaitingWhenAttentionIsBusy pins the fail-closed branch:
// attentionMu is held across durable transcript work, so a busy registry
// reports no evidence and the retire keeps today's wait rather than skipping
// it on an unreadable source.
func TestManualRetireKeepsWaitingWhenAttentionIsBusy(t *testing.T) {
	t.Parallel()
	root, c, clk, release := blockedNamerSession(t)
	root.attentionMu.Lock()
	unlock := sync.OnceFunc(root.attentionMu.Unlock)
	defer unlock()
	assertManualRetireWaitsThenClaims(t, c, clk, func() {
		unlock()
		release()
	})
}

// TestManualRetireKeepsWaitingWhenJobStateIsBusy is the same fail-closed
// branch for jm.mu, which is held across durable store reads. The fixture
// journal is deliberately empty, so the counter read is the only job evidence
// and its contention is what the wait proves.
func TestManualRetireKeepsWaitingWhenJobStateIsBusy(t *testing.T) {
	t.Parallel()
	root, c, clk, release := blockedNamerSession(t)
	root.jobManager.mu.Lock()
	unlock := sync.OnceFunc(root.jobManager.mu.Unlock)
	defer unlock()
	assertManualRetireWaitsThenClaims(t, c, clk, func() {
		unlock()
		release()
	})
}

// TestManualRetireSnapshotCautionsWhenAttentionCannotBeRead proves the busy
// registry is still reported as an unknown, possibly-held source in the
// diagnostic snapshot. The namer lease already refuses the claim, so the
// placeholder gates nothing.
func TestManualRetireSnapshotCautionsWhenAttentionCannotBeRead(t *testing.T) {
	t.Parallel()
	root, c, _, _ := blockedNamerSession(t)
	root.attentionMu.Lock()
	unlock := sync.OnceFunc(root.attentionMu.Unlock)
	defer unlock()
	claim, snapshot, err := c.TryClaim(true)
	unlock()
	if claim != nil {
		_ = c.Abort(claim, "")
		t.Fatalf("claim passed a held attention registry: %+v", snapshot)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !hasRetirementBlockerFor(snapshot.Blockers, "notification", root.ID()) {
		t.Fatalf("refusal snapshot lost the unreadable attention caution: %+v", snapshot.Blockers)
	}
}

// TestManualRetireSnapshotCautionsWhenJobStateIsBusy is the same caution for a
// busy jm.mu. The namer lease already refuses the claim, so the placeholder
// gates nothing.
func TestManualRetireSnapshotCautionsWhenJobStateIsBusy(t *testing.T) {
	t.Parallel()
	root, c, _, _ := blockedNamerSession(t)
	root.jobManager.mu.Lock()
	unlock := sync.OnceFunc(root.jobManager.mu.Unlock)
	defer unlock()
	claim, snapshot, err := c.TryClaim(true)
	unlock()
	if claim != nil {
		_ = c.Abort(claim, "")
		t.Fatalf("claim passed a held job manager: %+v", snapshot)
	}
	if err != nil {
		t.Fatal(err)
	}
	if !hasRetirementBlockerFor(snapshot.Blockers, "job", root.ID()) {
		t.Fatalf("refusal snapshot lost the unreadable job-state caution: %+v", snapshot.Blockers)
	}
}

// A manual retire that arrives while evidence-only work holds the process
// beside the namer is refused at once: the namer cannot clear that work, so
// waiting it out would only delay a refusal the retire already owes (#4055).
// Here the evidence is an armed job notification, which holds no lease.
func TestManualRetireDoesNotWaitForEvidenceBesideTheNamer(t *testing.T) {
	t.Parallel()
	root, c, clk, _ := blockedNamerSession(t)
	root.pendingJobNotifsMu.Lock()
	root.jobNotifs.Enqueue(delivery.JobNotification{
		Kind:   delivery.JobNotificationKindTerminal,
		JobID:  "job-4055-evidence",
		Status: "completed",
	})
	root.pendingJobNotifsMu.Unlock()

	done := startManualClaim(c)
	select {
	case got := <-done:
		if got.err != nil || got.claim != nil {
			t.Fatalf("manual retire with an armed notification beside the namer = claim %v, %v; want a refusal", got.claim, got.err)
		}
		if !hasRetirementBlockerFor(got.snapshot.Blockers, "notification", root.ID()) {
			t.Fatalf("refusal snapshot lost the armed notification: %+v", got.snapshot.Blockers)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("manual retire waited for the namer despite an armed notification beside it")
	}
	if n := clk.BlockedCount(); n != 0 {
		t.Fatalf("manual retire parked %d timer(s) on the namer despite evidence beside it", n)
	}
}

// naming.pending and an active goal both report the "autonomous" category, so
// the retire's wait decision must drop only the namer's own contribution. An
// active goal beside the namer therefore refuses at once, not after the wait.
func TestManualRetireDoesNotWaitForAnActiveGoalBesideTheNamer(t *testing.T) {
	t.Parallel()
	root, c, clk, _ := blockedNamerSession(t)
	root.getOrCreateGoalStore().Set("finish the job", time.Now())

	done := startManualClaim(c)
	select {
	case got := <-done:
		if got.err != nil || got.claim != nil {
			t.Fatalf("manual retire with an active goal beside the namer = claim %v, %v; want a refusal", got.claim, got.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("manual retire waited for the namer despite an active goal beside it")
	}
	if n := clk.BlockedCount(); n != 0 {
		t.Fatalf("manual retire parked %d timer(s) on the namer despite an active goal beside it", n)
	}
}

// The wait pre-check must not turn a stale read into a skip: namingExcludedEvidence
// runs the evidence read without the controller lock and then discards it if the
// root or generation moved, so evidence read from a root the controller no longer
// The shared tree's owner mutex is held across a durable append, so the wait
// pre-check cannot read the tree then. An unread tree is not evidence: the retire
// must keep today's wait rather than skip on the fail-closed "delegate"
// placeholder the decision snapshot uses (#4055).
func TestManualRetireKeepsWaitingWhenTheTreeCannotBeRead(t *testing.T) {
	t.Parallel()
	root, c, clk, release := blockedNamerSession(t)
	tree := root.delegateController
	if tree == nil {
		t.Fatal("fixture has no shared delegate tree; the wait pre-check tree path is not exercised")
	}
	tree.mu.Lock()
	unlockTree := sync.OnceFunc(tree.mu.Unlock)
	defer unlockTree()
	done := startManualClaim(c)
	awaitManualClaimWaiting(t, clk, done)
	unlockTree()
	release()
	select {
	case got := <-done:
		if got.claim != nil {
			_ = c.Abort(got.claim, "")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("manual retire did not return after the tree became readable")
	}
}

// The root runtime is read without the tree's owner mutex, so tree contention
// must not hide the root's own obligations: with an armed notification on the
// root beside the namer, the retire refuses at once even while the tree lock is
// held, and the refusal names the notification (#4055).
func TestManualRetireSkipsTheWaitWhenTreeContentionHidesOnlyTreeEvidence(t *testing.T) {
	t.Parallel()
	root, c, clk, _ := blockedNamerSession(t)
	root.pendingJobNotifsMu.Lock()
	root.jobNotifs.Enqueue(delivery.JobNotification{
		Kind:   delivery.JobNotificationKindTerminal,
		JobID:  "job-4055-contended",
		Status: "completed",
	})
	root.pendingJobNotifsMu.Unlock()

	tree := root.delegateController
	if tree == nil {
		t.Fatal("fixture has no shared delegate tree; the wait pre-check tree path is not exercised")
	}
	tree.mu.Lock()
	unlockTree := sync.OnceFunc(tree.mu.Unlock)
	defer unlockTree()
	done := startManualClaim(c)
	select {
	case got := <-done:
		unlockTree()
		if got.err != nil || got.claim != nil {
			t.Fatalf("manual retire under tree contention beside a root notification = claim %v, %v; want a refusal", got.claim, got.err)
		}
		if !hasRetirementBlockerFor(got.snapshot.Blockers, "notification", root.ID()) {
			t.Fatalf("refusal snapshot lost the root notification under tree contention: %+v", got.snapshot.Blockers)
		}
		if n := clk.BlockedCount(); n != 0 {
			t.Fatalf("manual retire parked %d timer(s) under tree contention despite a root notification", n)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("manual retire waited out the namer under tree contention beside a root notification")
	}
}

type manualClaimResult struct {
	claim    *RetirementClaim
	snapshot RetirementSnapshot
	err      error
}

// fakeClockRetirementRoot is a session attached to a retirement controller
// that runs on a fake clock.
func fakeClockRetirementRoot(t *testing.T) (*Session, *RetirementController, *agenttest.FakeClock) {
	t.Helper()
	root := newSession(t, withConfig(SessionConfig{StateDir: t.TempDir()}))
	clk := agenttest.NewFakeClockAt(time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC))
	c, err := NewRetirementController(0, clk)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.AttachRoot(root); err != nil {
		t.Fatal(err)
	}
	return root, c, clk
}

// blockedNamerSession is fakeClockRetirementRoot with the session's
// initial-prompt namer blocked in its provider call until release is called.
func blockedNamerSession(t *testing.T) (*Session, *RetirementController, *agenttest.FakeClock, func()) {
	t.Helper()
	root, c, clk := fakeClockRetirementRoot(t)
	entered, unblock := make(chan struct{}), make(chan struct{})
	enter := sync.OnceFunc(func() { close(entered) })
	release := sync.OnceFunc(func() { close(unblock) })
	t.Cleanup(func() {
		release()
		root.sendersWG.Wait()
	})
	namer := llm.NewClient()
	namer.Register(&agenttest.ScriptedAdapter{Provider: root.currentProfile().CheapProvider(), Responder: func(llm.Request) llm.Response {
		enter()
		<-unblock
		return llm.Response{Message: llm.Assistant(`{"name":"Named Session"}`)}
	}})
	updateSessionTestConfig(root, func(cfg *testConfig) { cfg.namerClient = namer })
	root.launchInitialPromptNamer(context.Background(), "the opening prompt")
	<-entered
	return root, c, clk, release
}

// awaitManualClaimWaiting returns once the retire in done is waiting on the
// namer, its timer parked on clk, and fails if it answered without waiting.
func awaitManualClaimWaiting(t *testing.T, clk *agenttest.FakeClock, done <-chan manualClaimResult) {
	t.Helper()
	testwait.Until(t, "the manual retire to wait on the namer", func() bool {
		select {
		case got := <-done:
			t.Fatalf("manual retire answered without waiting for the namer: claim %v, %+v, %v", got.claim, got.snapshot, got.err)
		default:
		}
		return clk.BlockedCount() == 1
	})
}

// assertRefusedAtOnce fails unless the retire in done is refused without
// waiting; during names the work held when it was asked.
func assertRefusedAtOnce(t *testing.T, done <-chan manualClaimResult, during string) {
	t.Helper()
	select {
	case got := <-done:
		if got.err != nil || got.claim != nil {
			t.Fatalf("manual retire during %s = claim %v, %v; want a refusal", during, got.claim, got.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("manual retire waited for the namer during %s", during)
	}
}

func startManualClaim(c *RetirementController) <-chan manualClaimResult {
	done := make(chan manualClaimResult, 1)
	go func() {
		claim, snapshot, err := c.TryManualClaim(context.Background())
		done <- manualClaimResult{claim, snapshot, err}
	}()
	return done
}

// A user's retire that arrives while the session namer is still naming the
// session waits for it to settle and then retires, rather than being refused
// over decoration (#3921).
func TestManualRetireWaitsForTheSessionNamer(t *testing.T) {
	t.Parallel()
	_, c, clk, release := blockedNamerSession(t)
	done := startManualClaim(c)
	awaitManualClaimWaiting(t, clk, done)
	release()
	got := <-done
	if got.err != nil || got.claim == nil {
		t.Fatalf("manual retire after the namer settled = %+v, %v; want a claim", got.snapshot, got.err)
	}
	if err := c.Abort(got.claim, ""); err != nil {
		t.Fatal(err)
	}
}

// The wait is bounded by the namer's own timeout: a namer still running then
// refuses the retire as before.
func TestManualRetireStopsWaitingForTheNamerAtItsTimeout(t *testing.T) {
	t.Parallel()
	_, c, clk, _ := blockedNamerSession(t)
	done := startManualClaim(c)
	awaitManualClaimWaiting(t, clk, done)
	clk.Advance(naming.Timeout)
	got := <-done
	if got.err != nil || got.claim != nil {
		t.Fatalf("manual retire past the namer's timeout = claim %v, %v; want a refusal", got.claim, got.err)
	}
}

// Only the namer is waited for: other autonomous work, such as a goal's
// lease, refuses a manual retire at once, as before.
func TestManualRetireDoesNotWaitForOtherAutonomousWork(t *testing.T) {
	t.Parallel()
	root, c, _ := fakeClockRetirementRoot(t)
	release, err := root.beginRetirementMutation("autonomous") // as SetGoal holds it
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	assertRefusedAtOnce(t, startManualClaim(c), "a goal's lease")
}

// A namer runs inside the turn that launched it, and goal turns can run
// beside one: when anything but a namer holds the process, the retire is
// refused at once rather than after waiting out the namer for a refusal.
func TestManualRetireDoesNotWaitForTheNamerBesideOtherWork(t *testing.T) {
	t.Parallel()
	root, c, _, _ := blockedNamerSession(t)
	release, err := root.beginRetirementMutation("turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	assertRefusedAtOnce(t, startManualClaim(c), "a turn beside the namer")
}

// Other work that starts while the retire waits on the namer ends the wait:
// the retire is refused then, not after the namer settles.
func TestManualRetireStopsWaitingWhenOtherWorkStarts(t *testing.T) {
	t.Parallel()
	root, c, clk, _ := blockedNamerSession(t)
	done := startManualClaim(c)
	awaitManualClaimWaiting(t, clk, done)
	release, err := root.beginRetirementMutation("turn")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	assertRefusedAtOnce(t, done, "a turn begun while it waited")
}

// A retire whose caller gave up while it waited on the namer answers with
// the context's error and never goes on to claim.
func TestManualRetireCancelledWhileWaitingDoesNotClaim(t *testing.T) {
	t.Parallel()
	_, c, clk, _ := blockedNamerSession(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan manualClaimResult, 1)
	go func() {
		claim, snapshot, err := c.TryManualClaim(ctx)
		done <- manualClaimResult{claim, snapshot, err}
	}()
	awaitManualClaimWaiting(t, clk, done)
	cancel()
	got := <-done
	if got.claim != nil {
		_ = c.Abort(got.claim, "")
	}
	if got.claim != nil || !errors.Is(got.err, context.Canceled) {
		t.Fatalf("cancelled manual retire = claim %v, %v; want no claim and context.Canceled", got.claim, got.err)
	}
}

// Two namers can overlap (the initial-prompt one and a compaction one): the
// retire waits for both, still waiting after the first settles.
func TestManualRetireWaitsForEveryNamer(t *testing.T) {
	t.Parallel()
	root, c, clk := fakeClockRetirementRoot(t)
	var calls atomic.Int32
	firstIn, secondIn := make(chan struct{}), make(chan struct{})
	firstGate, secondGate := make(chan struct{}), make(chan struct{})
	releaseFirst := sync.OnceFunc(func() { close(firstGate) })
	releaseSecond := sync.OnceFunc(func() { close(secondGate) })
	t.Cleanup(func() {
		releaseFirst()
		releaseSecond()
		root.sendersWG.Wait()
	})
	namer := llm.NewClient()
	namer.Register(&agenttest.ScriptedAdapter{Provider: root.currentProfile().CheapProvider(), Responder: func(llm.Request) llm.Response {
		if calls.Add(1) == 1 {
			close(firstIn)
			<-firstGate
			return llm.Response{Message: llm.Assistant(`{"name":"First Name"}`)}
		}
		close(secondIn)
		<-secondGate
		return llm.Response{Message: llm.Assistant(`{"name":"Second Name"}`)}
	}})
	updateSessionTestConfig(root, func(cfg *testConfig) { cfg.namerClient = namer })
	root.launchInitialPromptNamer(context.Background(), "the opening prompt")
	<-firstIn
	root.launchCompactionNamer(context.Background(), schema.Turn{Kind: schema.TurnSummary, Message: llm.Assistant("a compaction summary")})
	<-secondIn
	done := startManualClaim(c)
	awaitManualClaimWaiting(t, clk, done)
	releaseFirst()
	testwait.Until(t, "the first namer to settle", func() bool {
		root.mu.Lock()
		defer root.mu.Unlock()
		return root.naming.Status().Pending == 1
	})
	select {
	case got := <-done:
		t.Fatalf("manual retire answered after only the first namer settled: claim %v, %v", got.claim, got.err)
	default:
	}
	releaseSecond()
	got := <-done
	if got.err != nil || got.claim == nil {
		t.Fatalf("manual retire after both namers settled = %+v, %v; want a claim", got.snapshot, got.err)
	}
	if err := c.Abort(got.claim, ""); err != nil {
		t.Fatal(err)
	}
}

// TestGitStatusPromptStructure checks that the rendered <git> block includes
// branch metadata and includes/omits status counts according to
// promptData.GitStatusUnknown.
func TestGitStatusPromptStructure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		unknown bool
	}{
		{"status-known", false},
		{"status-unknown", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			data := promptData{IsGitRepo: true, GitBranch: "main", GitModifiedFiles: 3, GitUntrackedFiles: 2, GitStatusUnknown: tc.unknown}
			out, err := executeSystemPromptTemplate(data)
			if err != nil {
				t.Fatal(err)
			}
			frag := gitFragment(out)
			if !strings.HasPrefix(frag, "<git>") || !strings.HasSuffix(frag, "</git>") {
				t.Fatalf("missing <git> wrapper:\n%s", frag)
			}
			if !strings.Contains(frag, "Branch: main") {
				t.Fatalf("missing branch data:\n%s", frag)
			}
			hasCounts := strings.Contains(frag, "Modified files: 3") && strings.Contains(frag, "Untracked files: 2")
			if hasCounts == tc.unknown {
				t.Fatalf("status counts present=%v, want %v:\n%s", hasCounts, !tc.unknown, frag)
			}
		})
	}
}

// TestGitSnapshotFailurePromptStructure checks that a failed git probe renders
// a distinct <git> block without claiming a non-repo state, and still emits
// captured branch/count/commit fields when present.
func TestGitSnapshotFailurePromptStructure(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		data   promptData
		inRepo bool
	}{
		{
			name: "probe-failed-not-in-repo",
			data: promptData{GitSnapshotFailed: true},
		},
		{
			name:   "probe-failed-in-repo",
			inRepo: true,
			data: promptData{
				GitSnapshotFailed:     true,
				IsGitRepo:             true,
				GitBranch:             "main",
				GitModifiedFiles:      3,
				GitUntrackedFiles:     2,
				GitRecentCommitTitles: []string{"abc first"},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			out, err := executeSystemPromptTemplate(tc.data)
			if err != nil {
				t.Fatal(err)
			}
			frag := gitFragment(out)
			if !strings.HasPrefix(frag, "<git>") || !strings.HasSuffix(frag, "</git>") {
				t.Fatalf("missing <git> wrapper:\n%s", frag)
			}
			baselineData := tc.data
			baselineData.GitSnapshotFailed = false
			baselineOut, err := executeSystemPromptTemplate(baselineData)
			if err != nil {
				t.Fatal(err)
			}
			if frag == gitFragment(baselineOut) {
				t.Fatalf("failed probe rendered identically to non-failed baseline:\n%s", frag)
			}
			if tc.inRepo {
				for _, want := range []string{"Branch: main", "Modified files: 3", "Untracked files: 2", "- abc first"} {
					if !strings.Contains(frag, want) {
						t.Fatalf("missing %q in failed in-repo git block:\n%s", want, frag)
					}
				}
			} else if strings.Contains(frag, "Branch:") || strings.Contains(frag, "Modified files:") {
				t.Fatalf("unexpected repo fields in failed non-repo git block:\n%s", frag)
			}
		})
	}
}

// gitFragment returns the rendered prompt's <git> block.
func gitFragment(prompt string) string {
	if i := strings.Index(prompt, "<git>"); i >= 0 {
		if j := strings.Index(prompt[i:], "</git>"); j >= 0 {
			return prompt[i : i+j+len("</git>")]
		}
	}
	return prompt
}
