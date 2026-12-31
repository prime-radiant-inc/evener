package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/afero"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
)

// startBackgroundShellJob runs a real background shell command through the real
// tool registry and returns its job id. The command is short but not instant:
// the job must survive long enough to be a durable background job rather than
// an ephemeral inline completion.
func startBackgroundShellJob(t *testing.T, s *Session, command string) string {
	t.Helper()
	res := s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "bg1",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":` + mustJSONString(command) + `,"mode":"background"}`),
	})
	if res.IsError {
		t.Fatalf("background shell returned error: %s", res.Output)
	}
	var out struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil {
		t.Fatalf("unmarshal shell result: %v (output: %s)", err, res.Output)
	}
	if out.JobID == "" {
		t.Fatalf("background shell returned no job_id: %s", res.Output)
	}
	return out.JobID
}

func mustJSONString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// jobNotifyWatcher awaits a condition over job-notify state by re-checking it
// each time the session's own notify wake fires, rather than on a fixed
// polling interval. That wake (session.go's notify(), invoked by
// enqueueNotifications/enqueueJobNotificationAndNotify whenever a job
// notification becomes pending) is the production completion signal these
// tests actually care about: it is what wakes an idle session to run a
// notification turn.
type jobNotifyWatcher struct {
	woken chan struct{}
}

// newJobNotifyWatcher installs s's notify callback and returns a watcher that
// re-tests conditions each time it fires. onWake, if non-nil, runs on every
// wake before the watcher signals it (e.g. to record what the queue held at
// that instant). Call this before starting the job whose completion the test
// awaits, or an early wake can be missed.
func newJobNotifyWatcher(s *Session, onWake func()) *jobNotifyWatcher {
	w := &jobNotifyWatcher{woken: make(chan struct{}, 1)}
	s.SetNotifyFunc(func() {
		if onWake != nil {
			onWake()
		}
		select {
		case w.woken <- struct{}{}:
		default:
		}
	})
	return w
}

// await blocks until cond returns true, re-testing it once up front and again
// every time the session's notify wake fires.
func (w *jobNotifyWatcher) await(t *testing.T, what string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	deadline := time.After(30 * time.Second)
	for {
		select {
		case <-w.woken:
			if cond() {
				return
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// TestTerminalJobStatusReadConsumesPendingNotification pins the consume rule: a
// caller that reads a terminal job_status has LEARNED the job ended, so the
// queued terminal notification must not interrupt it later with the same news.
//
// The learning is durable and has its own terminal-notification state
// ("consumed"), distinct from "delivered": the jobstore's told-the-caller
// invariant stays truthful, and forensics can still tell a notification the
// model was shown from one the model went and looked up itself.
func TestPersistedTerminalJobStatusReadConsumesPendingNotification(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	watcher := newJobNotifyWatcher(s, nil)
	jobID := startBackgroundShellJob(t, s, "printf 'consume me\\n'")

	watcher.await(t, "terminal notification queued", func() bool {
		return s.peekNotifications() > 0
	})

	call := llm.ToolCallData{
		ID:        "status",
		Name:      "job_status",
		Arguments: json.RawMessage(`{"job_id":` + mustJSONString(jobID) + `}`),
	}
	result := s.reg.ExecuteCall(context.Background(), s.env, call)
	if result.IsError {
		t.Fatalf("job_status: %s", result.Output)
	}

	rec := loadShellRecord(t, s.jobManager, jobID)
	if !rec.Status.IsTerminal() {
		t.Fatalf("job status = %q, want terminal before asserting the consume", rec.Status)
	}
	if rec.NotifyState != jobstore.NotifyPending {
		t.Fatalf("terminal_notification_state before result persistence = %q, want %q",
			rec.NotifyState, jobstore.NotifyPending)
	}
	if err := s.persistToolResults(context.Background(), []llm.ToolCallData{call}, []tooldefs.ExecResult{result}); err != nil {
		t.Fatalf("persistToolResults: %v", err)
	}

	rec = loadShellRecord(t, s.jobManager, jobID)
	if rec.NotifyState != jobstore.NotifyConsumed {
		t.Fatalf("terminal_notification_state = %q, want %q after a terminal job_status read",
			rec.NotifyState, jobstore.NotifyConsumed)
	}
	if got := s.peekNotifications(); got != 0 {
		t.Fatalf("pending notifications = %d, want 0 after persisted terminal status", got)
	}

	// The session goes idle and takes its notification turn: there must be
	// nothing left to tell it about this job.
	if proceed := s.acceptNotificationInput(context.Background(), ""); proceed {
		t.Fatal("a notification turn ran after the caller already read the terminal status")
	}
}

func TestPersistedTerminalJobStatusPreservesQueuedSelfWatchNotification(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	if _, err := jobWatchTool(s, map[string]any{
		"operation": "create",
		"source":    "self",
		"events":    []any{"job.notification"},
	}, jobToolResultDefaultMaxChar); err != nil {
		t.Fatalf("job_watch create: %v", err)
	}

	watcher := newJobNotifyWatcher(s, nil)
	gate := filepath.Join(t.TempDir(), "release")
	jobID := startBackgroundShellJob(t, s, "while [ ! -f "+gate+" ]; do sleep 0.02; done; printf 'watched done\\n'")
	if err := os.WriteFile(gate, []byte("go\n"), 0o600); err != nil {
		t.Fatalf("release job: %v", err)
	}
	waitForShellDone(t, s.jobManager, jobID)
	watcher.await(t, "self watch and terminal notification queued", func() bool {
		s.pendingJobNotifsMu.Lock()
		defer s.pendingJobNotifsMu.Unlock()
		if len(pendingJobNotifications(&s.jobNotifs)) != 2 {
			return false
		}
		for _, notification := range pendingJobNotifications(&s.jobNotifs) {
			if notification.JobID != jobID {
				return false
			}
		}
		return true
	})

	call := llm.ToolCallData{
		ID:        "status",
		Name:      "job_status",
		Arguments: json.RawMessage(`{"job_id":` + mustJSONString(jobID) + `}`),
	}
	result := s.reg.ExecuteCall(context.Background(), s.env, call)
	if result.IsError {
		t.Fatalf("job_status: %s", result.Output)
	}
	if err := s.persistToolResults(context.Background(), []llm.ToolCallData{call}, []tooldefs.ExecResult{result}); err != nil {
		t.Fatalf("persistToolResults: %v", err)
	}

	rec := loadShellRecord(t, s.jobManager, jobID)
	if rec.NotifyState != jobstore.NotifyConsumed {
		t.Errorf("terminal_notification_state = %q, want %q after owner status read",
			rec.NotifyState, jobstore.NotifyConsumed)
	}
	if got := s.peekNotifications(); got != 1 {
		t.Errorf("pending notifications = %d, want the self-watch notification to remain", got)
	}

	historyLen := len(s.history)
	if proceed := s.acceptNotificationInput(context.Background(), ""); !proceed {
		t.Error("self-watch notification was not accepted after terminal status consumption")
	}
	if got := len(s.history); got != historyLen+1 {
		t.Errorf("history turns = %d, want %d after self-watch delivery", got, historyLen+1)
	} else if s.history[got-1].Kind != schema.TurnSteering {
		t.Errorf("delivered self-watch turn kind = %q, want %q", s.history[got-1].Kind, schema.TurnSteering)
	}
}

func TestTerminalJobStatusTranscriptFailureLeavesNotificationPending(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	watcher := newJobNotifyWatcher(s, nil)
	jobID := startBackgroundShellJob(t, s, "printf 'persist me\\n'")

	watcher.await(t, "terminal notification queued", func() bool {
		return s.peekNotifications() > 0
	})

	fs := &transcriptWriteFailFS{Fs: afero.NewMemMapFs()}
	writer, err := transcript.NewWriterWithFS(fs, "/session.jsonl", transcript.Header{SessionID: s.ID()})
	if err != nil {
		t.Fatalf("NewWriterWithFS: %v", err)
	}
	s.transcript = writer
	fs.fail = true

	call := llm.ToolCallData{
		ID:        "status",
		Name:      "job_status",
		Arguments: json.RawMessage(`{"job_id":` + mustJSONString(jobID) + `}`),
	}
	result := s.reg.ExecuteCall(context.Background(), s.env, call)
	if result.IsError {
		t.Fatalf("job_status: %s", result.Output)
	}

	historyLen := len(s.history)
	err = s.persistToolResults(context.Background(), []llm.ToolCallData{call}, []tooldefs.ExecResult{result})
	if !errors.Is(err, errInjectedTranscriptWrite) {
		t.Errorf("persistToolResults error = %v, want %v", err, errInjectedTranscriptWrite)
	}

	rec := loadShellRecord(t, s.jobManager, jobID)
	if rec.NotifyState != jobstore.NotifyPending {
		t.Errorf("terminal_notification_state = %q, want %q after transcript failure",
			rec.NotifyState, jobstore.NotifyPending)
	}
	if got := s.peekNotifications(); got != 1 {
		t.Errorf("pending notifications = %d, want 1 after transcript failure", got)
	}
	// The round ran, so the conversation keeps what it answered, and the disk
	// is owed the entry.
	if got := len(s.history); got != historyLen+1 {
		t.Errorf("history turns = %d, want %d after transcript failure", got, historyLen+1)
	}
	if _, ok := findToolResultInHistory(s.history, call.ID); !ok {
		t.Error("the job_status result the disk refused is missing from live history")
	}

	fs.fail = false
	if err := s.closeAttachedTranscript(); err != nil {
		t.Fatalf("close the transcript once the disk takes it: %v", err)
	}
	recorded := 0
	for _, entry := range decodeTranscriptEntries(t, fs, "/session.jsonl") {
		if _, ok := findToolResultInHistory([]schema.Turn{entry.Turn}, call.ID); ok {
			recorded++
		}
	}
	if recorded != 1 {
		t.Errorf("the transcript holds the job_status result %d times, want once", recorded)
	}
}

func TestParentTerminalJobStatusReadLeavesChildNotificationPending(t *testing.T) {
	t.Parallel()
	parent := newTestSession(t)
	child := newTestSession(t)
	child.jobManager.forward = parent.jobManager.forwardEvent
	child.jobManager.setParentJobID("job_PARENT")
	parent.subagents.track(&subagent{id: child.ID(), sess: child, status: SubagentRunning})

	watcher := newJobNotifyWatcher(child, nil)
	jobID := startBackgroundShellJob(t, child, "printf 'child done\\n'")
	watcher.await(t, "child terminal notification queued", func() bool {
		return child.peekNotifications() > 0
	})

	call := llm.ToolCallData{
		ID:        "status",
		Name:      "job_status",
		Arguments: json.RawMessage(`{"job_id":` + mustJSONString(jobID) + `}`),
	}
	result := parent.reg.ExecuteCall(context.Background(), parent.env, call)
	if result.IsError {
		t.Fatalf("parent job_status: %s", result.Output)
	}
	if err := parent.persistToolResults(context.Background(), []llm.ToolCallData{call}, []tooldefs.ExecResult{result}); err != nil {
		t.Fatalf("persistToolResults: %v", err)
	}

	rec := loadShellRecord(t, child.jobManager, jobID)
	if rec.NotifyState != jobstore.NotifyPending {
		t.Errorf("child terminal_notification_state = %q, want %q after parent status read",
			rec.NotifyState, jobstore.NotifyPending)
	}
	if got := child.peekNotifications(); got != 1 {
		t.Errorf("child pending notifications = %d, want 1 after parent status read", got)
	}
}

func TestTerminalJobStatusReadContinuesCurrentTurn(t *testing.T) {
	t.Parallel()

	client := llm.NewClient()
	adapter := &fakeAdapter{name: "openai"}
	client.Register(adapter)
	s, err := NewSession(
		client,
		NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()),
		SessionConfig{
			testOnly: testConfig{
				skipGitSnapshot:     true,
				minimalSystemPrompt: true,
				noSyncJobStore:      true,
			},
		},
	)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	t.Cleanup(func() { s.Close() })

	watcher := newJobNotifyWatcher(s, nil)
	jobID := startBackgroundShellJob(t, s, "printf 'done\\n'")
	watcher.await(t, "terminal notification queued", func() bool {
		return s.peekNotifications() > 0
	})

	adapter.setSteps([]func(llm.Request) llm.Response{
		func(llm.Request) llm.Response {
			return llm.Response{Message: llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentPart{{
					Kind: llm.ContentToolCall,
					ToolCall: &llm.ToolCallData{
						ID:        "status",
						Name:      "job_status",
						Arguments: json.RawMessage(`{"job_id":` + mustJSONString(jobID) + `}`),
						Type:      "function",
					},
				}},
			}}
		},
		func(llm.Request) llm.Response { return agenttest.FinalResponse("continued") },
	})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	output, err := s.ProcessInput(ctx, "finish after checking the job", nil)
	if err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}
	if output != "continued" {
		t.Fatalf("ProcessInput output = %q, want continued", output)
	}
	if got := len(adapter.Requests()); got != 2 {
		t.Fatalf("provider requests = %d, want 2", got)
	}
}

// TestRunningJobStatusReadLeavesNotificationArmed is the other half of the
// rule: reading a job that has NOT ended teaches the caller nothing about its
// completion, so the terminal notification stays armed.
func TestRunningJobStatusReadLeavesNotificationArmed(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	jobID := startBackgroundShellJob(t, s, idleShellCommand)
	t.Cleanup(func() { _, _ = s.jobManager.stop(jobID) })

	if _, err := jobStatusTool(s, map[string]any{"job_id": jobID}, 8000); err != nil {
		t.Fatalf("job_status: %v", err)
	}

	rec := loadShellRecord(t, s.jobManager, jobID)
	if rec.NotifyState == jobstore.NotifyConsumed {
		t.Fatal("a running job's status read must not consume its terminal notification")
	}
}

// keptForegroundShellCall runs a real foreground shell whose output is too big
// to ride inline, so the tool keeps it as a durable job and returns a digest
// with its job_id and terminal status.
func keptForegroundShellCall(t *testing.T, s *Session) (llm.ToolCallData, tooldefs.ExecResult, string) {
	t.Helper()
	call := llm.ToolCallData{
		ID:        "kept",
		Name:      "shell",
		Arguments: json.RawMessage(`{"command":"head -c 70000 </dev/zero | tr '\\0' 'x'"}`),
	}
	result := s.reg.ExecuteCall(context.Background(), s.env, call)
	if result.IsError {
		t.Fatalf("shell: %s", result.Output)
	}
	var out struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(result), &out); err != nil || out.JobID == "" {
		t.Fatalf("the large-output command was not kept as a job: %v (%s)", err, result.Output)
	}
	return call, result, out.JobID
}

// TestPersistedKeptForegroundShellIsNotRenotifiedOnRestore pins #4290. A
// kept foreground shell already told the caller, in its own tool reply, that
// the job ended. Once that reply is durable the job's notification is
// consumed, so a restore does not re-announce it and wake the session for a
// turn nobody asked for.
func TestPersistedKeptForegroundShellIsNotRenotifiedOnRestore(t *testing.T) {
	t.Parallel()
	s := newQueuePersistTestSession(t, t.TempDir())
	call, result, jobID := keptForegroundShellCall(t, s)
	if err := s.persistToolResults(context.Background(), []llm.ToolCallData{call}, []tooldefs.ExecResult{result}); err != nil {
		t.Fatalf("persistToolResults: %v", err)
	}
	s.Close()

	meta, err := schema.LoadSessionMeta(s.stateDir, s.id)
	if err != nil {
		t.Fatalf("load meta: %v", err)
	}
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	restored, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{StateDir: s.stateDir})
	if err != nil {
		t.Fatalf("restore: %v", err)
	}
	t.Cleanup(func() { restored.Close() })
	restored.mu.Lock()
	_, replied := findToolResultInHistory(restored.history, call.ID)
	restored.mu.Unlock()
	if !replied {
		t.Fatal("the kept shell's reply did not survive the restore")
	}
	if rec := loadShellRecord(t, restored.jobManager, jobID); rec.NotifyState != jobstore.NotifyConsumed {
		t.Fatalf("restored terminal_notification_state = %q, want %q", rec.NotifyState, jobstore.NotifyConsumed)
	}
	if got := restored.peekNotifications(); got != 0 {
		t.Fatalf("restore queued %d notification(s) for a result the caller already read", got)
	}
}

// TestUnpersistedKeptForegroundShellIsRenotifiedOnRestore pins the other side
// of #4290's fix: when the process stops before the kept shell's reply reaches
// the transcript, the caller never learned the job ended, so a restore still
// arms its notification.
func TestUnpersistedKeptForegroundShellIsRenotifiedOnRestore(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	_, _, jobID := keptForegroundShellCall(t, s)
	if err := s.jobManager.armPendingTerminalNotifications(); err != nil {
		t.Fatalf("arm pending: %v", err)
	}
	if rec := loadShellRecord(t, s.jobManager, jobID); rec.NotifyState != jobstore.NotifyPending {
		t.Fatalf("terminal_notification_state = %q, want %q for a reply that never persisted", rec.NotifyState, jobstore.NotifyPending)
	}
	if got := s.peekNotifications(); got != 1 {
		t.Fatalf("restore queued %d notification(s), want 1 for a reply that never persisted", got)
	}
}

// TestKeptForegroundShellTranscriptFailureLeavesNotificationUnsettled pins
// that the settlement waits for a reply that is actually durable: when the
// transcript write of a kept shell's reply fails, the caller never got it, so
// the job is left for restore to arm.
func TestKeptForegroundShellTranscriptFailureLeavesNotificationUnsettled(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	call, result, jobID := keptForegroundShellCall(t, s)

	fs := &transcriptWriteFailFS{Fs: afero.NewMemMapFs()}
	writer, err := transcript.NewWriterWithFS(fs, "/session.jsonl", transcript.Header{SessionID: s.ID()})
	if err != nil {
		t.Fatalf("NewWriterWithFS: %v", err)
	}
	s.transcript = writer
	fs.fail = true

	err = s.persistToolResults(context.Background(), []llm.ToolCallData{call}, []tooldefs.ExecResult{result})
	if !errors.Is(err, errInjectedTranscriptWrite) {
		t.Errorf("persistToolResults error = %v, want %v", err, errInjectedTranscriptWrite)
	}
	if rec := loadShellRecord(t, s.jobManager, jobID); rec.NotifyState != jobstore.NotifyNotArmed {
		t.Fatalf("terminal_notification_state = %q after a failed reply write, want %q", rec.NotifyState, jobstore.NotifyNotArmed)
	}
}

// TestKeptForegroundShellUnsyncedReplyLeavesNotificationUnsettled pins that a
// reply whose line reached the file but could not be synced (fsync and the
// rollback both failed, so the durable append retains it and reports success)
// does not settle the job: a crash could still lose that line, and restore
// must then be free to arm the notification.
func TestKeptForegroundShellUnsyncedReplyLeavesNotificationUnsettled(t *testing.T) {
	t.Parallel()
	s := newQueuePersistTestSession(t, t.TempDir())
	t.Cleanup(func() { s.Close() })
	call, result, jobID := keptForegroundShellCall(t, s)

	fs := attachEnvironmentFailureFS(t, s)
	syncFailure := errors.New("kept shell reply sync failure")
	fs.mu.Lock()
	fs.failure = syncFailure
	fs.rollbackFailure = errors.New("kept shell reply rollback failure")
	fs.onFailure = func() {
		fs.mu.Lock()
		fs.failure = syncFailure
		fs.mu.Unlock()
	}
	fs.mu.Unlock()

	_ = s.persistToolResults(context.Background(), []llm.ToolCallData{call}, []tooldefs.ExecResult{result})
	if rec := loadShellRecord(t, s.jobManager, jobID); rec.NotifyState != jobstore.NotifyNotArmed {
		t.Fatalf("terminal_notification_state = %q after an unsynced reply, want %q", rec.NotifyState, jobstore.NotifyNotArmed)
	}
}

// TestTerminalJobDurabilitySyncsOnceWhenCleanAndRetriesWhenDirty pins that
// settling a terminal job reply avoids a second fsync after a clean durable
// append, still fsyncs when a retained unsynced write left the writer dirty,
// and refuses to settle when that retry sync fails.
func TestTerminalJobDurabilitySyncsOnceWhenCleanAndRetriesWhenDirty(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name          string
		armFault      func(*environmentSyncFailureFS)
		wantSyncCalls int
		wantNotify    jobstore.NotifyState
	}{
		{
			name:          "clean durable append",
			wantSyncCalls: 1,
			wantNotify:    jobstore.NotifyConsumed,
		},
		{
			name: "retained unsynced append with retry succeeding",
			armFault: func(fs *environmentSyncFailureFS) {
				fs.mu.Lock()
				fs.failure = errors.New("initial sync failure")
				fs.rollbackFailure = errors.New("rollback failure")
				fs.mu.Unlock()
			},
			wantSyncCalls: 2,
			wantNotify:    jobstore.NotifyConsumed,
		},
		{
			name: "retained unsynced append with retry failing",
			armFault: func(fs *environmentSyncFailureFS) {
				syncFailure := errors.New("persistent sync failure")
				fs.mu.Lock()
				fs.failure = syncFailure
				fs.rollbackFailure = errors.New("rollback failure")
				fs.onFailure = func() {
					fs.mu.Lock()
					fs.failure = syncFailure
					fs.mu.Unlock()
				}
				fs.mu.Unlock()
			},
			wantSyncCalls: 2,
			wantNotify:    jobstore.NotifyNotArmed,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s := newQueuePersistTestSession(t, t.TempDir())
			t.Cleanup(func() { s.Close() })
			call, result, jobID := keptForegroundShellCall(t, s)

			if err := s.closeAttachedTranscript(); err != nil {
				t.Fatal(err)
			}
			faultFS := &environmentSyncFailureFS{Fs: afero.NewOsFs()}
			counter := &syncCountingFS{Fs: faultFS}
			writer, _, err := transcript.OpenWriterForSessionWithFS(counter, s.TranscriptPath(), s.ID())
			if err != nil {
				t.Fatal(err)
			}
			writer.SyncInterval = time.Hour
			s.attachTranscript(writer, nil)
			if tc.armFault != nil {
				tc.armFault(faultFS)
			}

			beforeSyncs, _ := counter.counts()
			if err := s.persistToolResults(context.Background(), []llm.ToolCallData{call}, []tooldefs.ExecResult{result}); err != nil {
				t.Fatalf("persistToolResults: %v", err)
			}
			_, covers := counter.counts()
			roundCovers := covers[beforeSyncs:]
			toolResultSyncs := 0
			for _, kind := range roundCovers {
				if kind == schema.TurnToolResults {
					toolResultSyncs++
				}
			}
			if toolResultSyncs != tc.wantSyncCalls {
				t.Fatalf("tool-result transcript fsyncs = %d (all round syncs %v), want %d", toolResultSyncs, roundCovers, tc.wantSyncCalls)
			}
			if rec := loadShellRecord(t, s.jobManager, jobID); rec.NotifyState != tc.wantNotify {
				t.Fatalf("terminal_notification_state = %q, want %q", rec.NotifyState, tc.wantNotify)
			}
		})
	}
}

// TestBackgroundShellReplyWithTerminalStatusLeavesNotificationPending pins
// that only a foreground completion settles a job's notification. A
// foreground command whose runtime timeout could not be finalized replies
// status failed / finalize_failed in background mode, which tells the caller
// the job carries on and will notify; if the retried finalization lands before
// that reply is persisted, its completion notification must stay pending.
func TestBackgroundShellReplyWithTerminalStatusLeavesNotificationPending(t *testing.T) {
	t.Parallel()
	s := newTestSession(t)
	watcher := newJobNotifyWatcher(s, nil)
	jobID := startBackgroundShellJob(t, s, "printf 'finishes later\\n'")
	watcher.await(t, "terminal notification queued", func() bool {
		return s.peekNotifications() > 0
	})

	reply := shelltool.Render(shelltool.Result{
		JobID:               jobID,
		Type:                string(jobstore.JobShell),
		Status:              string(jobstore.StatusFailed),
		Reason:              "finalize_failed",
		RunningInBackground: true,
	}, 100000, 0, shelltool.Notice{})
	state, err := json.Marshal(reply.State)
	if err != nil {
		t.Fatal(err)
	}
	call := llm.ToolCallData{ID: "fg-timeout", Name: "shell", Arguments: idleShellJSON(``)}
	result := tooldefs.ExecResult{ToolName: "shell", CallID: call.ID, Output: reply.Output, ToolState: state}
	if err := s.persistToolResults(context.Background(), []llm.ToolCallData{call}, []tooldefs.ExecResult{result}); err != nil {
		t.Fatalf("persistToolResults: %v", err)
	}
	if rec := loadShellRecord(t, s.jobManager, jobID); rec.NotifyState != jobstore.NotifyPending {
		t.Fatalf("terminal_notification_state = %q after a background reply, want %q", rec.NotifyState, jobstore.NotifyPending)
	}
}

// A durable notification whose job record is not in the store is dropped: it is
// neither delivered, retried, nor acknowledged as injected.
func TestFilterDeliverableJobNotificationsDropsAJobTheStoreDoesNotHold(t *testing.T) {
	t.Parallel()
	store, err := jobstore.OpenNoSync(filepath.Join(t.TempDir(), "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	s := &Session{jobManager: &jobManager{store: store}}

	survivors, retry, injected := s.filterDeliverableJobNotifications([]delivery.JobNotification{{JobID: "absent"}})
	if len(survivors) != 0 || len(retry) != 0 || len(injected) != 0 {
		t.Fatalf("absent record filtering = (%d,%d,%d), want (0,0,0)", len(survivors), len(retry), len(injected))
	}
}

// When the job store cannot be read, the notification is kept for retry rather
// than dropped.
func TestFilterDeliverableJobNotificationsRetriesWhenTheStoreCannotBeRead(t *testing.T) {
	t.Parallel()
	store, err := jobstore.OpenNoSync(filepath.Join(t.TempDir(), "jobs.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	s := &Session{jobManager: &jobManager{store: store}}

	survivors, retry, injected := s.filterDeliverableJobNotifications([]delivery.JobNotification{{JobID: "closed"}})
	if len(survivors) != 0 || len(retry) != 1 || len(injected) != 0 {
		t.Fatalf("closed-store filtering = (%d,%d,%d), want (0,1,0)", len(survivors), len(retry), len(injected))
	}
}

// With no job manager to consult, a durable notification is retried and a watch
// notification, which needs no job record, is delivered.
func TestFilterDeliverableJobNotificationsWithoutAJobManager(t *testing.T) {
	t.Parallel()
	s := &Session{}
	survivors, retry, injected := s.filterDeliverableJobNotifications([]delivery.JobNotification{{JobID: "missing"}})
	if len(survivors) != 0 || len(retry) != 1 || len(injected) != 0 {
		t.Fatalf("nil-manager filtering = (%d,%d,%d), want (0,1,0)", len(survivors), len(retry), len(injected))
	}
	survivors, retry, injected = s.filterDeliverableJobNotifications([]delivery.JobNotification{{Kind: delivery.JobNotificationKindWatch, Status: delivery.JobNotificationEventWatch}})
	if len(survivors) != 1 || len(retry) != 0 || len(injected) != 0 {
		t.Fatalf("watch-only filtering = (%d,%d,%d), want (1,0,0)", len(survivors), len(retry), len(injected))
	}
	survivors, retry, injected = s.filterDeliverableJobNotifications([]delivery.JobNotification{{
		Kind:    delivery.JobNotificationKindWatch,
		Status:  delivery.JobNotificationEventWatch,
		WatchID: "uncheckable-timer",
	}})
	if len(survivors) != 1 || len(retry) != 0 || len(injected) != 0 {
		t.Fatalf("uncheckable timer filtering = (%d,%d,%d), want fail-open (1,0,0)", len(survivors), len(retry), len(injected))
	}
}

// Only a completion notice for the job acknowledges its delivery. A watch
// header or an unterminated one carries no durable identity, and an empty job id
// matches nothing.
func TestJobNotificationAlreadyInjectedReadsOnlyCompletionHeaders(t *testing.T) {
	t.Parallel()
	const needle = `job_id="x"`
	for _, tc := range []struct {
		name string
		text string
		want bool
	}{
		{"completion header", `<job-notification status="completed" job_id="x"></job-notification>`, true},
		{"watch event header", `<job-notification event="watch" job_id="x"></job-notification>`, false},
		{"watch status header, never closed", `<job-notification status="watch" job_id="x">`, false},
		{"another job", `<job-notification status="completed" job_id="y"></job-notification>`, false},
		{"completion after a watch notice", `<job-notification event="watch" job_id="x"></job-notification><job-notification status="completed" job_id="x"></job-notification>`, true},
		{"header never ends", `<job-notification status="completed" job_id="x"`, false},
	} {
		if got := durableJobNotificationAlreadyInjected(tc.text, needle); got != tc.want {
			t.Errorf("%s: durableJobNotificationAlreadyInjected = %v, want %v", tc.name, got, tc.want)
		}
	}
	if (&Session{}).jobNotificationAlreadyInjected("") {
		t.Fatal("an empty job id was treated as injected")
	}
}

// Marking a delivery appends the delivered event for terminal notifications and
// reports each failed append for retry. A failed forward to the parent is not a
// failure of the delivery.
func TestMarkJobNotificationsDeliveredReportsOnlyFailedAppends(t *testing.T) {
	t.Parallel()
	var appended []string
	var calls []string
	var callTimes []time.Time
	tick := 0
	appendFails := true
	jm := &jobManager{
		appendEvent: func(ev jobstore.Event) error {
			calls = append(calls, "append:"+ev.JobID)
			callTimes = append(callTimes, ev.TS)
			if appendFails {
				return errors.New("append failed")
			}
			appended = append(appended, ev.JobID)
			return nil
		},
		forward: func(ev jobstore.Event) error {
			calls = append(calls, "forward:"+ev.JobID)
			callTimes = append(callTimes, ev.TS)
			return errors.New("forward failed")
		},
		parentJobID: "parent",
		now: func() time.Time {
			tick++
			return time.Unix(int64(tick), 0)
		},
	}
	s := &Session{jobManager: jm}

	if failed := s.markJobNotificationsDelivered([]deliverableJobNotification{{Notification: delivery.JobNotification{JobID: "nonterminal"}}}); len(failed) != 0 || len(appended) != 0 || len(calls) != 0 {
		t.Fatalf("nonterminal mark = %d retries, appended %v, calls %v, want none", len(failed), appended, calls)
	}
	terminal := []deliverableJobNotification{{Notification: delivery.JobNotification{JobID: "job"}, TerminalGen: "gen"}}
	if failed := s.markJobNotificationsDelivered(terminal); len(failed) != 1 || failed[0].JobID != "job" || len(calls) != 1 || calls[0] != "append:job" {
		t.Fatalf("append failure returned %+v, calls %v, want the one notification for retry and no forward", failed, calls)
	}
	appendFails = false
	if failed := s.markJobNotificationsDelivered(terminal); len(failed) != 0 || len(appended) != 1 || appended[0] != "job" {
		t.Fatalf("forward-only failure = %d retries, appended %v, want none retried and the job appended", len(failed), appended)
	}
	if len(calls) != 3 || calls[1] != "append:job" || calls[2] != "forward:job" {
		t.Fatalf("journal calls = %v, want the append attempt then the delivered append before its forward", calls)
	}
	if !callTimes[1].Equal(time.Unix(2, 0)) || !callTimes[2].Equal(time.Unix(3, 0)) {
		t.Fatalf("settlement timestamps = %v, want independent local and forward timestamps", callTimes)
	}
}

// External delivery has no transcript receipt. A failed record warns once
// and leaves the frame available for startup replay.
func TestSettleDeliveredWatchNotificationWarnsWhenTheRecordFails(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		failures int
	}{
		{"recorded", 0},
		{"record fails", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			s, jm, _ := installCallerCommunicateWatch(t)
			col := newChanCollector()
			go col.drain(s)
			attempts := failAppendN(jm, jobstore.EventWatchSendDelivered, tc.failures)
			fireCommunicate(jm, "first")
			fireCommunicate(jm, "latest")
			jm.enqueueOwnCallerWatchSendTokens()
			calls := 0
			s.DrainExternalNotifications(func(ExternalNotification) error {
				if attempts.Load() != 0 {
					t.Fatal("recorded delivery before the external callback succeeded")
				}
				calls++
				return nil
			})
			if calls != 1 || attempts.Load() != 1 || jm.hasPendingWatchSends() != (tc.failures > 0) {
				t.Fatalf("calls=%d records=%d pending=%t", calls, attempts.Load(), jm.hasPendingWatchSends())
			}
			if err := jm.retryRestoredPendingWatchSends(); err != nil {
				t.Fatal(err)
			}
			if err := s.DrainExternalNotificationsBatch(func(batch []ExternalNotification) error {
				if len(batch) != tc.failures {
					t.Fatalf("replayed %d frames, want %d unrecorded", len(batch), tc.failures)
				}
				return nil
			}); err != nil || jm.hasPendingWatchSends() || int(attempts.Load()) != 1+tc.failures {
				t.Fatalf("retry: err=%v pending=%t records=%d", err, jm.hasPendingWatchSends(), attempts.Load())
			}
			s.Close()
			<-col.done
			if got := len(col.warnings()); got != tc.failures {
				t.Fatalf("warnings = %d, want %d: %v", got, tc.failures, col.messages())
			}
		})
	}
}
