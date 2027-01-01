package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/plugin"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript/transcripttest"
	"primeradiant.com/evener/appwire"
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
	meta := resumeIntegrityMeta(sessionID)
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
	meta := resumeIntegrityMeta(requestedID)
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
	meta := resumeIntegrityMeta(sessionID)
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

func resumeIntegrityMeta(sessionID string) schema.SessionMeta {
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

	meta := schema.SessionMeta{
		ID:        id,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{}).toSnapshot(),
	}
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

	meta := schema.SessionMeta{
		ID:        id,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		TurnCount: 1, // fewer than the transcript's 2 persisted entries
		Config:    (SessionConfig{}).toSnapshot(),
	}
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
