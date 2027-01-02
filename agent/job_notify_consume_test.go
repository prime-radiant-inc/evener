package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/afero"
	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision/job"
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
	child.jobManager.BindDelegateParent(nil, "", nil, parent.jobManager.ForwardEvent, nil)
	child.jobManager.TestSetParentJobID("job_PARENT")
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
	t.Cleanup(func() { _, _ = s.jobManager.Stop(jobID) })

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
	if err := s.jobManager.ArmPendingTerminalNotifications(); err != nil {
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
	s := &Session{jobManager: jobmgr.TestNewWithStore(store)}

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
	s := &Session{jobManager: jobmgr.TestNewWithStore(store)}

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
	jm := &jobmgr.Manager{}
	jm.TestSetParentJobID("parent")
	jm.SetTestHooks(jobmgr.TestHooks{
		WrapAppendEvent: func(func(jobstore.Event) error) func(jobstore.Event) error {
			return func(ev jobstore.Event) error {
				calls = append(calls, "append:"+ev.JobID)
				callTimes = append(callTimes, ev.TS)
				if appendFails {
					return errors.New("append failed")
				}
				appended = append(appended, ev.JobID)
				return nil
			}
		},
		WrapForward: func(func(jobstore.Event) error) func(jobstore.Event) error {
			return func(ev jobstore.Event) error {
				calls = append(calls, "forward:"+ev.JobID)
				callTimes = append(callTimes, ev.TS)
				return errors.New("forward failed")
			}
		},
		Now: func() time.Time {
			tick++
			return time.Unix(int64(tick), 0)
		},
	})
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
			jm.EnqueueOwnCallerWatchSendTokens()
			calls := 0
			s.DrainExternalNotifications(func(ExternalNotification) error {
				if attempts.Load() != 0 {
					t.Fatal("recorded delivery before the external callback succeeded")
				}
				calls++
				return nil
			})
			if calls != 1 || attempts.Load() != 1 || jm.HasPendingWatchSends() != (tc.failures > 0) {
				t.Fatalf("calls=%d records=%d pending=%t", calls, attempts.Load(), jm.HasPendingWatchSends())
			}
			if err := jm.RetryRestoredPendingWatchSends(); err != nil {
				t.Fatal(err)
			}
			if err := s.DrainExternalNotificationsBatch(func(batch []ExternalNotification) error {
				if len(batch) != tc.failures {
					t.Fatalf("replayed %d frames, want %d unrecorded", len(batch), tc.failures)
				}
				return nil
			}); err != nil || jm.HasPendingWatchSends() || int(attempts.Load()) != 1+tc.failures {
				t.Fatalf("retry: err=%v pending=%t records=%d", err, jm.HasPendingWatchSends(), attempts.Load())
			}
			s.Close()
			<-col.done
			if got := len(col.warnings()); got != tc.failures {
				t.Fatalf("warnings = %d, want %d: %v", got, tc.failures, col.messages())
			}
		})
	}
}

// TestCovArmPendingTerminalNotifications covers armPendingTerminalNotifications.
func TestCovArmPendingTerminalNotifications(t *testing.T) {
	t.Parallel()
	t.Run("not armed persists pending before enqueue", func(t *testing.T) {
		jm := newTestJM(t)
		var notifications []delivery.JobNotification
		jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
			return func(n delivery.JobNotification) { notifications = append(notifications, n) }
		}})

		startedAt := jm.Now()
		jobID := "job_" + jm.SessionID() + "_notarmed"
		if err := jm.Store().Append(jobstore.Event{Kind: jobstore.EventJobStarted, TS: startedAt, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: jm.SessionID(), StartedAt: &startedAt}); err != nil {
			t.Fatalf("append start: %v", err)
		}
		endedAt := jm.Now()
		exitCode := 0
		if err := jm.Store().Append(jobstore.Event{Kind: jobstore.EventJobFinished, TS: endedAt, JobID: jobID, Status: jobstore.StatusCompleted, Reason: "done", ExitCode: &exitCode, EndedAt: &endedAt, TerminalGen: "gen_notarmed"}); err != nil {
			t.Fatalf("append finish: %v", err)
		}
		_, before, err := jm.RecordForRead(jobID)
		if err != nil {
			t.Fatalf("load before restore: %v", err)
		}
		if before.NotifyState != jobstore.NotifyNotArmed {
			t.Fatalf("precondition notify state = %q, want not armed", before.NotifyState)
		}
		pendingAppends := 0
		jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(realAppend func(jobstore.Event) error) func(jobstore.Event) error {
			return func(event jobstore.Event) error {
				if event.Kind == jobstore.EventJobNotificationPending {
					pendingAppends++
				}
				return realAppend(event)
			}
		}})

		if err := jm.ArmPendingTerminalNotifications(); err != nil {
			t.Fatalf("armPendingTerminalNotifications: %v", err)
		}
		if pendingAppends != 1 {
			t.Fatalf("pending transitions appended = %d, want 1", pendingAppends)
		}
		_, gotRecord, err := jm.RecordForRead(jobID)
		if err != nil {
			t.Fatalf("reload after restore: %v", err)
		}
		if gotRecord.NotifyState != jobstore.NotifyPending || gotRecord.TerminalGen != "gen_notarmed" {
			t.Fatalf("restored record = %+v, want pending generation gen_notarmed", gotRecord)
		}
		if len(notifications) != 1 {
			t.Fatalf("restore enqueued %d notifications, want 1", len(notifications))
		}
		got := notifications[0]
		if got.JobID != jobID || got.JobType != string(jobstore.JobShell) || got.Status != string(jobstore.StatusCompleted) || got.Reason != "done" || got.ExitCode == nil || *got.ExitCode != 0 {
			t.Fatalf("restored notification = %+v, want completed shell %s", got, jobID)
		}
	})

	t.Run("already pending re-enqueues without duplicate transition", func(t *testing.T) {
		jm := newTestJM(t)
		var notifications []delivery.JobNotification
		jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
			return func(n delivery.JobNotification) { notifications = append(notifications, n) }
		}})
		startedAt := jm.Now()
		jobID := "job_" + jm.SessionID() + "_pending"
		if err := jm.Store().Append(jobstore.Event{Kind: jobstore.EventJobStarted, TS: startedAt, JobID: jobID, Type: jobstore.JobShell, OwnerSessionID: jm.SessionID(), StartedAt: &startedAt}); err != nil {
			t.Fatalf("append start: %v", err)
		}
		endedAt := jm.Now()
		exitCode := 7
		if err := jm.Store().Append(jobstore.Event{Kind: jobstore.EventJobFinished, TS: endedAt, JobID: jobID, Status: jobstore.StatusFailed, Reason: "boom", ExitCode: &exitCode, EndedAt: &endedAt, TerminalGen: "gen_pending"}); err != nil {
			t.Fatalf("append finish: %v", err)
		}
		if err := jm.Store().Append(jobstore.Event{Kind: jobstore.EventJobNotificationPending, TS: endedAt, JobID: jobID, TerminalGen: "gen_pending"}); err != nil {
			t.Fatalf("append pending: %v", err)
		}
		pendingAppends := 0
		jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(realAppend func(jobstore.Event) error) func(jobstore.Event) error {
			return func(event jobstore.Event) error {
				if event.Kind == jobstore.EventJobNotificationPending {
					pendingAppends++
				}
				return realAppend(event)
			}
		}})
		if err := jm.ArmPendingTerminalNotifications(); err != nil {
			t.Fatalf("armPendingTerminalNotifications: %v", err)
		}
		if pendingAppends != 0 {
			t.Fatalf("already-pending restore appended %d duplicate transitions", pendingAppends)
		}
		if len(notifications) != 1 {
			t.Fatalf("already-pending restore enqueued %d notifications, want 1", len(notifications))
		}
		got := notifications[0]
		if got.JobID != jobID || got.JobType != string(jobstore.JobShell) || got.Status != string(jobstore.StatusFailed) || got.Reason != "boom" || got.ExitCode == nil || *got.ExitCode != 7 {
			t.Fatalf("already-pending notification = %+v", got)
		}
	})
}

// TestCovEnqueueNotifications covers enqueueNotifications.
func TestCovEnqueueNotifications(t *testing.T) {
	t.Parallel()
	jm := newTestJM(t)

	// nil enqueue — returns false.
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(origEnqueue func(delivery.JobNotification)) func(delivery.JobNotification) { return nil }})
	if jm.EnqueueNotifications([]delivery.JobNotification{{JobID: "j1"}}) {
		t.Fatal("nil enqueue should return false")
	}
	// Note: origEnqueue is nil when jm was created without an enqueue func.
	// Empty notifs — returns false.
	var notifs []delivery.JobNotification
	if jm.EnqueueNotifications(notifs) {
		t.Fatal("empty notifs should return false")
	}

	// Non-empty with enqueue — returns true and enqueues each.
	var queued []delivery.JobNotification
	jm.SetTestHooks(jobmgr.TestHooks{WrapEnqueue: func(func(delivery.JobNotification)) func(delivery.JobNotification) {
		return func(n delivery.JobNotification) { queued = append(queued, n) }
	}})
	if !jm.EnqueueNotifications([]delivery.JobNotification{{JobID: "j1"}, {JobID: "j2"}}) {
		t.Fatal("non-empty notifs should return true")
	}
	if want := []delivery.JobNotification{{JobID: "j1"}, {JobID: "j2"}}; !reflect.DeepEqual(queued, want) {
		t.Fatalf("queued notifications = %+v, want %+v", queued, want)
	}

	// With holdWake.
	holdCalled := false
	releaseCalled := false
	jm.SetTestHooks(jobmgr.TestHooks{HoldWake: func() func() {
		holdCalled = true
		return func() { releaseCalled = true }
	}})
	queued = nil
	if !jm.EnqueueNotifications([]delivery.JobNotification{{JobID: "j3"}, {JobID: "j4"}}) {
		t.Fatal("held enqueue should return true")
	}
	if !holdCalled || !releaseCalled {
		t.Fatalf("hold/release calls = (%v, %v), want (true, true)", holdCalled, releaseCalled)
	}
	if want := []delivery.JobNotification{{JobID: "j3"}, {JobID: "j4"}}; !reflect.DeepEqual(queued, want) {
		t.Fatalf("held queued notifications = %+v, want %+v", queued, want)
	}
}

// TestCovConsumeTerminalJobNotification covers consumeTerminalJobNotification:
// the nil/empty guards, durable consumption, wake removal and forwarding.
func TestCovConsumeTerminalJobNotification(t *testing.T) {
	t.Parallel()
	t.Run("guards", func(t *testing.T) {
		jm := newTestJM(t)
		jm.TestSetParentJobID("job_parent")
		jm.SetTestHooks(jobmgr.TestHooks{WrapConsume: func(func(string)) func(string) {
			return func(id string) { t.Fatalf("unexpected wake removal for %s", id) }
		}})
		jm.SetTestHooks(jobmgr.TestHooks{WrapForward: func(func(jobstore.Event) error) func(jobstore.Event) error {
			return func(ev jobstore.Event) error {
				t.Fatalf("unexpected forward: %+v", ev)
				return nil
			}
		}})
		check := func(manager *jobmgr.Manager, reader string, rec *jobstore.JobRecord) {
			t.Helper()
			markErr, forwardErr := manager.ConsumeTerminalJobNotification(reader, rec)
			if markErr != nil || forwardErr != nil {
				t.Fatalf("guard returned (%v, %v) for %+v", markErr, forwardErr, rec)
			}
			if rec != nil && rec.NotifyState == jobstore.NotifyConsumed {
				t.Fatalf("guard consumed %+v", rec)
			}
		}
		// Each rejection must still hold when all the other checks pass.
		pending := jobstore.JobRecord{JobID: "job_X", TerminalGen: "gen_1", Status: jobstore.StatusCompleted, NotifyState: jobstore.NotifyPending}
		check(nil, jm.SessionID(), &pending)
		check(jm, jm.SessionID(), nil)
		missingGen := pending
		missingGen.TerminalGen = ""
		check(jm, jm.SessionID(), &missingGen)
		running := pending
		running.Status = jobstore.StatusRunning
		running.NotifyState = jobstore.NotifyNotArmed
		check(jm, jm.SessionID(), &running)
		delivered := pending
		delivered.NotifyState = jobstore.NotifyDelivered
		check(jm, jm.SessionID(), &delivered)
		other := pending
		other.OwnerSessionID = "other_session"
		check(jm, jm.SessionID(), &other)
		check(jm, "other_session", &pending)
		if evs, err := jm.Store().LoadEvents(); err != nil || len(evs) != 0 {
			t.Fatalf("guard journal = %+v, %v; want empty", evs, err)
		}
	})

	checkConsumed := func(t *testing.T, jm *jobmgr.Manager, rec *jobstore.JobRecord) {
		t.Helper()
		jobID := rec.JobID
		wantGen := rec.TerminalGen
		var consumedID string
		jm.SetTestHooks(jobmgr.TestHooks{WrapConsume: func(func(string)) func(string) { return func(id string) { consumedID = id } }})
		markErr, forwardErr := jm.ConsumeTerminalJobNotification(jm.SessionID(), rec)
		if markErr != nil || forwardErr != nil {
			t.Fatalf("consume = (%v, %v), want no errors", markErr, forwardErr)
		}
		if rec.NotifyState != jobstore.NotifyConsumed || consumedID != jobID {
			t.Fatalf("consumed state/callback = (%q, %q), want (%q, %q)", rec.NotifyState, consumedID, jobstore.NotifyConsumed, jobID)
		}
		if durable := loadShellRecord(t, jm, jobID); durable.NotifyState != jobstore.NotifyConsumed {
			t.Fatalf("durable notify state = %q, want consumed", durable.NotifyState)
		}
		evs, err := jm.Store().LoadEvents()
		if err != nil {
			t.Fatalf("load events: %v", err)
		}
		consumed := 0
		for _, ev := range evs {
			if ev.Kind != jobstore.EventJobNotificationConsumed {
				continue
			}
			consumed++
			if ev.JobID != jobID || ev.TerminalGen != wantGen || !ev.TS.Equal(jm.Now()) {
				t.Fatalf("consumed event = %+v, want the record's generation at the manager clock", ev)
			}
		}
		if consumed != 1 {
			t.Fatalf("durable consumed events = %d, want 1", consumed)
		}
	}

	t.Run("consumes pending generation durably", func(t *testing.T) {
		jm := newTestJM(t)
		jobID := "job_" + jm.SessionID() + "_consume"
		seedOwnedDurablePending(t, jm, jobID, jobstore.JobShell)
		checkConsumed(t, jm, loadShellRecord(t, jm, jobID))
	})

	t.Run("settles not armed record under fallback owner", func(t *testing.T) {
		jm := newTestJM(t)
		journalJobRecord(t, jm, "job_X", "", "", jobstore.StatusCompleted, "", "gen_1")
		rec := loadShellRecord(t, jm, "job_X")
		if rec.NotifyState != jobstore.NotifyNotArmed || rec.OwnerSessionID != "" {
			t.Fatalf("expected an unarmed job without an explicit owner, got %+v", rec)
		}
		checkConsumed(t, jm, rec)
	})

	t.Run("settles append before wake removal and forwarding", func(t *testing.T) {
		jm := newTestJM(t)
		parent := newTestJM(t)
		appendPendingJobNotificationRecord(t, jm, jm.SessionID())
		rec := loadShellRecord(t, jm, "job_X")
		jobID := rec.JobID
		wantGen := rec.TerminalGen
		var order []string
		var stateAtAppend jobstore.NotifyState
		jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(origAppend func(jobstore.Event) error) func(jobstore.Event) error {
			return func(e jobstore.Event) error {
				order = append(order, "append")
				stateAtAppend = rec.NotifyState
				return origAppend(e)
			}
		}})
		var consumedID string
		jm.SetTestHooks(jobmgr.TestHooks{WrapConsume: func(func(string)) func(string) {
			return func(id string) {
				order = append(order, "consume")
				consumedID = id
			}
		}})
		jm.TestSetParentJobID("job_parent")
		jm.SetTestHooks(jobmgr.TestHooks{WrapForward: func(func(jobstore.Event) error) func(jobstore.Event) error {
			return func(e jobstore.Event) error {
				order = append(order, "forward")
				return parent.ForwardEvent(e)
			}
		}})
		markErr, forwardErr := jm.ConsumeTerminalJobNotification(jm.SessionID(), rec)
		if markErr != nil || forwardErr != nil {
			t.Fatalf("consume = (%v, %v), want no errors", markErr, forwardErr)
		}
		if stateAtAppend != jobstore.NotifyPending {
			t.Fatalf("record state during append = %q, want %q before mutation", stateAtAppend, jobstore.NotifyPending)
		}
		if rec.NotifyState != jobstore.NotifyConsumed || consumedID != jobID {
			t.Fatalf("consumed state/callback = (%q, %q), want (%q, %q)", rec.NotifyState, consumedID, jobstore.NotifyConsumed, jobID)
		}
		if !reflect.DeepEqual(order, []string{"append", "consume", "forward"}) {
			t.Fatalf("manager calls = %v, want append, consume, forward", order)
		}
		evs, err := parent.Store().LoadEvents()
		if err != nil {
			t.Fatalf("load parent events: %v", err)
		}
		if len(evs) != 1 || evs[0].Kind != jobstore.EventJobNotificationConsumed || evs[0].JobID != jobID || evs[0].TerminalGen != wantGen || !evs[0].TS.Equal(jm.Now()) {
			t.Fatalf("forwarded events = %+v, want the consumed event", evs)
		}
	})

	t.Run("reports mark and forward failures separately", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			appendFail  bool
			forwardFail bool
		}{
			{name: "append fails", appendFail: true},
			{name: "forward fails", forwardFail: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				jm := newTestJM(t)
				appendPendingJobNotificationRecord(t, jm, jm.SessionID())
				rec := loadShellRecord(t, jm, "job_X")
				jobID := rec.JobID
				appendErr := errors.New("injected append failure")
				forwardErr := errors.New("injected forward failure")
				var order []string
				var stateAtAppend jobstore.NotifyState
				jm.SetTestHooks(jobmgr.TestHooks{WrapAppendEvent: func(origAppend func(jobstore.Event) error) func(jobstore.Event) error {
					return func(e jobstore.Event) error {
						order = append(order, "append")
						stateAtAppend = rec.NotifyState
						if tc.appendFail {
							return appendErr
						}
						return origAppend(e)
					}
				}})
				jm.SetTestHooks(jobmgr.TestHooks{WrapConsume: func(func(string)) func(string) {
					return func(id string) {
						if id != jobID {
							t.Errorf("wake removed for job %q, want %q", id, jobID)
						}
						order = append(order, "consume")
					}
				}})
				jm.TestSetParentJobID("job_parent")
				jm.SetTestHooks(jobmgr.TestHooks{WrapForward: func(func(jobstore.Event) error) func(jobstore.Event) error {
					return func(jobstore.Event) error {
						order = append(order, "forward")
						if tc.forwardFail {
							return forwardErr
						}
						return nil
					}
				}})
				markErr, gotForwardErr := jm.ConsumeTerminalJobNotification(jm.SessionID(), rec)
				if stateAtAppend != jobstore.NotifyPending {
					t.Fatalf("record state during append = %q, want %q before mutation", stateAtAppend, jobstore.NotifyPending)
				}
				if tc.appendFail {
					if !errors.Is(markErr, appendErr) || gotForwardErr != nil {
						t.Fatalf("consume errors = (%v, %v), want (%v, nil)", markErr, gotForwardErr, appendErr)
					}
					if rec.NotifyState != jobstore.NotifyPending {
						t.Fatalf("record state after failed append = %q, want %q", rec.NotifyState, jobstore.NotifyPending)
					}
					if !reflect.DeepEqual(order, []string{"append"}) {
						t.Fatalf("manager calls after failed append = %v, want only append", order)
					}
					return
				}
				if markErr != nil || !errors.Is(gotForwardErr, forwardErr) {
					t.Fatalf("consume errors = (%v, %v), want (nil, %v)", markErr, gotForwardErr, forwardErr)
				}
				if rec.NotifyState != jobstore.NotifyConsumed {
					t.Fatalf("record state after failed forward = %q, want %q", rec.NotifyState, jobstore.NotifyConsumed)
				}
				if !reflect.DeepEqual(order, []string{"append", "consume", "forward"}) {
					t.Fatalf("manager calls = %v, want append, consume, forward", order)
				}
			})
		}
	})
}

// TestConsumePersistedTerminalJobNotificationsReportsManagerFailures checks
// that the transcript-durable caller reports the manager's distinct settlement
// failures as session warnings and leaves the record in the state each failure
// produces.
func TestConsumePersistedTerminalJobNotificationsReportsManagerFailures(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name               string
		appendFail         bool
		wantState          jobstore.NotifyState
		wantConsumedEvents int
		wantCalls          int
	}{
		{name: "mark failure leaves pending", appendFail: true, wantState: jobstore.NotifyPending, wantConsumedEvents: 0, wantCalls: 0},
		{name: "forward failure leaves consumed", wantState: jobstore.NotifyConsumed, wantConsumedEvents: 1, wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestSession(t)
			collect := drainEventsLossless(s)
			jm := s.jobManager
			jobID := "job_" + s.id + "_consume_failure"
			seedOwnedDurablePending(t, jm, jobID, jobstore.JobShell)
			rec := loadShellRecord(t, jm, jobID)
			wantGen := rec.TerminalGen
			forwardCalls := 0
			jm.TestSetParentJobID("job_parent")
			jm.SetTestHooks(jobmgr.TestHooks{WrapForward: func(func(jobstore.Event) error) func(jobstore.Event) error {
				return func(jobstore.Event) error {
					forwardCalls++
					return errors.New("injected forward failure")
				}
			}})
			consumeCalls := 0
			jm.SetTestHooks(jobmgr.TestHooks{WrapConsume: func(origConsume func(string)) func(string) {
				return func(id string) {
					consumeCalls++
					origConsume(id)
				}
			}})
			if tc.appendFail {
				failAppendN(jm, jobstore.EventJobNotificationConsumed, 1)
			}
			call := llm.ToolCallData{
				ID:        "status",
				Name:      "job_status",
				Arguments: json.RawMessage(`{"job_id":` + mustJSONString(jobID) + `}`),
			}
			state, err := json.Marshal(map[string]string{"job_id": jobID, "status": string(jobstore.StatusCompleted)})
			if err != nil {
				t.Fatalf("marshal job_status state: %v", err)
			}
			result := tooldefs.ExecResult{ToolName: "job_status", CallID: call.ID, ToolState: state}
			s.consumePersistedTerminalJobNotifications([]llm.ToolCallData{call}, []tooldefs.ExecResult{result})
			if durable := loadShellRecord(t, jm, jobID); durable.NotifyState != tc.wantState {
				t.Fatalf("terminal_notification_state = %q, want %q", durable.NotifyState, tc.wantState)
			}
			evs, err := jm.Store().LoadEvents()
			if err != nil {
				t.Fatalf("load events: %v", err)
			}
			consumed := 0
			for _, ev := range evs {
				if ev.Kind == jobstore.EventJobNotificationConsumed && ev.JobID == jobID {
					consumed++
					if ev.TerminalGen != wantGen {
						t.Fatalf("consumed generation = %q, want %q", ev.TerminalGen, wantGen)
					}
				}
			}
			if consumed != tc.wantConsumedEvents {
				t.Fatalf("durable consumed events = %d, want %d", consumed, tc.wantConsumedEvents)
			}
			if forwardCalls != tc.wantCalls {
				t.Fatalf("forward calls = %d, want %d", forwardCalls, tc.wantCalls)
			}
			if consumeCalls != tc.wantCalls {
				t.Fatalf("wake removals = %d, want %d", consumeCalls, tc.wantCalls)
			}
			s.Close()
			warnings := 0
			for _, ev := range collect() {
				if ev.Kind == events.EventWarning {
					warnings++
				}
			}
			if warnings != 1 {
				t.Fatalf("warning events = %d, want 1", warnings)
			}
		})
	}
}

type reminderShellEnv struct {
	*execenv.LocalExecutionEnvironment
	mu       sync.Mutex
	releases []func()
}

func newReminderShellEnv(dir string) *reminderShellEnv {
	return &reminderShellEnv{
		LocalExecutionEnvironment: execenv.NewLocalExecutionEnvironment(dir),
	}
}

func (e *reminderShellEnv) StreamCommand(_ context.Context, command, _ string, _ map[string]string, _ io.Writer) (*execenv.StreamHandle, error) {
	if strings.TrimSpace(command) == "true" {
		return &execenv.StreamHandle{
			Wait:   func() (int, error) { return 0, nil },
			Signal: func() {},
		}, nil
	}
	done := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(done) }) }
	e.mu.Lock()
	e.releases = append(e.releases, release)
	e.mu.Unlock()
	return &execenv.StreamHandle{
		Wait: func() (int, error) {
			<-done
			return 0, nil
		},
		Signal: release,
	}, nil
}

func (e *reminderShellEnv) releaseAll() {
	e.mu.Lock()
	releases := slices.Clone(e.releases)
	e.mu.Unlock()
	for _, fn := range releases {
		fn()
	}
}

// reminderRig is a session on a fake clock whose wake func counts kicks, so a
// test can tell an idle session was woken without running its serve loop.
type reminderRig struct {
	sess  *Session
	clock *agenttest.FakeClock
	woken chan struct{}
}

func newReminderRig(t *testing.T, opts ...sessionOpt) *reminderRig {
	t.Helper()
	env := newReminderShellEnv(t.TempDir())
	r := &reminderRig{clock: agenttest.NewFakeClock(), woken: make(chan struct{}, 16)}
	r.sess = newSession(t, append([]sessionOpt{withEnv(env), withClock(r.clock)}, opts...)...)
	t.Cleanup(func() {
		env.releaseAll()
		waitForAllJobsSettled(t, r.sess.jobManager)
	})
	r.sess.jobManager.SetReminderClock(r.clock)
	r.sess.SetNotifyFunc(func() { r.woken <- struct{}{} })
	return r
}

func (r *reminderRig) startShell(t *testing.T) string {
	t.Helper()
	res := r.sess.reg.ExecuteCall(context.Background(), r.sess.env, llm.ToolCallData{
		ID: "start", Name: "shell",
		Arguments: idleShellJSON(`,"mode":"background"`),
	})
	if res.IsError {
		t.Fatalf("shell: %s", res.Output)
	}
	var out struct {
		JobID string `json:"job_id"`
	}
	if err := json.Unmarshal(toolResultJSON(res), &out); err != nil || out.JobID == "" {
		t.Fatalf("shell result has no job_id: %v (%s)", err, res.Output)
	}
	return out.JobID
}

// advance moves the fake clock and waits for the reminder callback it fired.
func (r *reminderRig) advance(d time.Duration) {
	r.clock.Advance(d)
	r.clock.Drain()
}

// reminders drains the session's pending notifications and returns the
// long-running-job reminders among them: watch-kind notifications that name no
// job. Everything else (job completions) is discarded.
func (r *reminderRig) reminders() []delivery.JobNotification {
	var out []delivery.JobNotification
	for _, n := range r.sess.drainJobNotifications() {
		if n.IsWatch() && n.JobID == "" {
			out = append(out, n)
		}
	}
	return out
}

// listed reports whether the reminder's rendered block names jobID.
func listed(n delivery.JobNotification, jobID string) bool {
	return strings.Contains(delivery.FormatJobNotificationBlock(n, delivery.NotificationExcerpt{}, delivery.TranscriptReaderAbsent), jobID)
}

func TestIdleSessionIsWokenWithLongRunningJobReminder(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	jobID := r.startShell(t)

	r.advance(delivery.LongRunningJobSilenceInterval - time.Minute)
	if got := len(r.woken); got != 0 {
		t.Fatalf("woken %d times before the job was %v old", got, delivery.LongRunningJobSilenceInterval)
	}

	for tick := 1; tick <= 2; tick++ {
		r.advance(delivery.LongRunningJobSilenceInterval)
		if got := len(r.woken); got != 1 {
			t.Fatalf("tick %d: wakes = %d, want 1", tick, got)
		}
		<-r.woken
		reminders := r.reminders()
		if len(reminders) != 1 || !listed(reminders[0], jobID) {
			t.Fatalf("tick %d: reminders = %+v, want one naming %s", tick, reminders, jobID)
		}
	}
}

func TestLongRunningJobReminderIsOnePerSession(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	ids := []string{r.startShell(t), r.startShell(t), r.startShell(t)}

	r.advance(delivery.LongRunningJobSilenceInterval)

	if got := len(r.woken); got != 1 {
		t.Fatalf("wakes = %d, want 1", got)
	}
	reminders := r.reminders()
	if len(reminders) != 1 {
		t.Fatalf("reminders = %d, want 1", len(reminders))
	}
	for _, id := range ids {
		if !listed(reminders[0], id) {
			t.Errorf("reminder does not list %s", id)
		}
	}
}

func TestActiveTurnReceivesLongRunningJobReminder(t *testing.T) {
	t.Parallel()
	var r *reminderRig
	age := llm.ToolCallData{ID: "age", Name: "age_jobs", Arguments: []byte(`{}`), Type: "function"}
	adapter := newFakeAdapter("openai", func(llm.Request) llm.Response { return agenttest.ToolCallResponse(age) }, func(llm.Request) llm.Response { return agenttest.FinalResponse("noted") }, func(llm.Request) llm.Response { return agenttest.FinalResponse("unexpected extra turn") })
	r = newReminderRig(t, withAdapter(adapter))
	jobID := r.startShell(t)
	r.sess.registerTool("age_jobs", "test-only: let the running job pass the reminder age",
		map[string]any{"type": "object", "properties": map[string]any{}},
		func(context.Context, any) (any, error) {
			r.advance(delivery.LongRunningJobSilenceInterval)
			return "aged", nil
		})

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := r.sess.ProcessInput(ctx, "start", nil); err != nil {
		t.Fatalf("ProcessInput: %v", err)
	}

	requests := adapter.Requests()
	if len(requests) != 2 {
		t.Fatalf("model requests = %d, want 2 (the tool round, then one carrying the reminder)", len(requests))
	}
	if !requestsContain(requests[1:], "<job-notification", jobID) {
		t.Fatal("the request after the tool round does not carry the reminder naming the job")
	}
	if pending := r.sess.peekNotifications(); pending != 0 {
		t.Fatalf("pending job notifications after the turn = %d, want 0: the reminder must be consumed in-turn", pending)
	}
}

func TestNoReminderAfterLongJobsFinish(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	first, second := r.startShell(t), r.startShell(t)

	r.advance(delivery.LongRunningJobSilenceInterval)
	if reminders := r.reminders(); len(reminders) != 1 || !listed(reminders[0], first) || !listed(reminders[0], second) {
		t.Fatalf("first tick reminders = %+v, want one naming both jobs", reminders)
	}

	if _, err := r.sess.jobManager.Stop(first); err != nil {
		t.Fatalf("stop %s: %v", first, err)
	}
	waitForShellDone(t, r.sess.jobManager, first)
	r.advance(delivery.LongRunningJobSilenceInterval)
	reminders := r.reminders()
	if len(reminders) != 1 || listed(reminders[0], first) || !listed(reminders[0], second) {
		t.Fatalf("second tick reminders = %+v, want one naming only %s", reminders, second)
	}

	if _, err := r.sess.jobManager.Stop(second); err != nil {
		t.Fatalf("stop %s: %v", second, err)
	}
	waitForShellDone(t, r.sess.jobManager, second)
	r.sess.drainJobNotifications()
	for len(r.woken) > 0 {
		<-r.woken
	}
	r.advance(delivery.LongRunningJobSilenceInterval)
	r.advance(delivery.LongRunningJobSilenceInterval)
	if got := r.reminders(); len(got) != 0 {
		t.Fatalf("reminders after every job finished = %+v, want none", got)
	}
	if got := len(r.woken); got != 0 {
		t.Fatalf("wakes after every job finished = %d, want 0", got)
	}
}

func TestPendingLongRunningJobReminderIsReplacedNotQueued(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	first, second := r.startShell(t), r.startShell(t)

	// Nothing drains the queue, as when an open question parks the session.
	r.advance(delivery.LongRunningJobSilenceInterval)
	if _, err := r.sess.jobManager.Stop(first); err != nil {
		t.Fatalf("stop %s: %v", first, err)
	}
	waitForShellDone(t, r.sess.jobManager, first)
	r.advance(delivery.LongRunningJobSilenceInterval)
	r.advance(delivery.LongRunningJobSilenceInterval)

	reminders := r.reminders()
	if len(reminders) != 1 {
		t.Fatalf("queued reminders = %d, want 1", len(reminders))
	}
	if listed(reminders[0], first) || !listed(reminders[0], second) {
		t.Fatalf("the surviving reminder must list only %s", second)
	}
}

func TestLongRunningJobReminderListsShellJobsOnly(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	shell := r.startShell(t)
	jm := r.sess.jobManager
	const delegateID = "job_delegate_not_listed"
	jm.TestStageRun(&job.Run{Rec: &jobstore.JobRecord{JobID: delegateID, Type: jobstore.JobType(jobstore.DelegateResourceType), StartedAt: jm.Now()}})
	defer jm.TestRemoveRun(delegateID)

	r.advance(delivery.LongRunningJobSilenceInterval)

	reminders := r.reminders()
	if len(reminders) != 1 || !listed(reminders[0], shell) || listed(reminders[0], delegateID) {
		t.Fatalf("reminders = %+v, want one naming only the shell job", reminders)
	}
}

func TestNoLongRunningJobReminderAfterClose(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	r.startShell(t)

	r.sess.Close()
	for len(r.woken) > 0 {
		<-r.woken
	}
	r.sess.drainJobNotifications()
	r.advance(delivery.LongRunningJobSilenceInterval)

	if got := r.reminders(); len(got) != 0 {
		t.Fatalf("reminders after close = %+v, want none", got)
	}
	if got := len(r.woken); got != 0 {
		t.Fatalf("wakes after close = %d, want 0", got)
	}
}

func TestForegroundShellThatCompletesNeverArmsTheReminder(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	before := r.clock.PendingCallbacks()

	res := r.sess.reg.ExecuteCall(context.Background(), r.sess.env, llm.ToolCallData{
		ID: "fg", Name: "shell",
		Arguments: json.RawMessage(`{"command":"true"}`),
	})
	if res.IsError {
		t.Fatalf("shell: %s", res.Output)
	}

	if got := r.clock.PendingCallbacks(); got != before {
		t.Fatalf("armed clock callbacks after a completed foreground shell = %d, want %d", got, before)
	}
}

func TestActiveShellOutputSuppressesLongRunningReminder(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	jobID := r.startShell(t)

	var offset int64
	chunk := []byte("progress\n")
	for step := range 9 {
		r.advance(20 * time.Minute)
		offset += int64(len(chunk))
		r.sess.jobManager.FeedJobOutputWithProvenance(jobID, chunk, offset, nil)
		if got := len(r.woken); got != 0 {
			t.Fatalf("step %d: wakes = %d while shell produces output, want 0", step, got)
		}
		if got := r.reminders(); len(got) != 0 {
			t.Fatalf("step %d: reminders = %+v while shell produces output, want none", step, got)
		}
	}

	r.advance(delivery.LongRunningJobSilenceInterval - time.Minute)
	if got := len(r.woken); got != 0 {
		t.Fatalf("wakes before %v of silence = %d, want 0", delivery.LongRunningJobSilenceInterval, got)
	}

	r.advance(time.Minute)
	if got := len(r.woken); got != 1 {
		t.Fatalf("wakes after %v of silence = %d, want 1", delivery.LongRunningJobSilenceInterval, got)
	}
	<-r.woken
	reminders := r.reminders()
	if len(reminders) != 1 || !listed(reminders[0], jobID) {
		t.Fatalf("reminders after silence = %+v, want one naming %s", reminders, jobID)
	}
}

func TestLongRunningReminderCapsAtTwoAndResetsOnNewOutput(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	jobID := r.startShell(t)

	r.advance(delivery.LongRunningJobSilenceInterval)
	if got := len(r.woken); got != 1 {
		t.Fatalf("first wake count = %d, want 1", got)
	}
	<-r.woken
	first := r.reminders()
	if len(first) != 1 || !listed(first[0], jobID) {
		t.Fatalf("first reminder = %+v, want one naming %s", first, jobID)
	}
	if len(first[0].FinalSilenceReminderJobs) != 0 {
		t.Fatalf("first reminder FinalSilenceReminderJobs = %v, want empty", first[0].FinalSilenceReminderJobs)
	}

	r.advance(delivery.LongRunningJobSilenceInterval)
	if got := len(r.woken); got != 1 {
		t.Fatalf("second wake count = %d, want 1", got)
	}
	<-r.woken
	second := r.reminders()
	if len(second) != 1 || !listed(second[0], jobID) {
		t.Fatalf("second reminder = %+v, want one naming %s", second, jobID)
	}
	if !slices.Equal(second[0].FinalSilenceReminderJobs, []string{jobID}) {
		t.Fatalf("second reminder FinalSilenceReminderJobs = %v, want [%s]", second[0].FinalSilenceReminderJobs, jobID)
	}

	// Past the two-reminder cap, the silent stretch emits no further wakes and drops its timer.
	if got := r.clock.PendingCallbacks(); got != 0 {
		t.Fatalf("pending clock callbacks after cap = %d, want 0", got)
	}
	r.advance(delivery.LongRunningJobSilenceInterval)
	r.advance(2 * time.Hour)
	if got := len(r.woken); got != 0 {
		t.Fatalf("wakes after cap = %d, want 0", got)
	}
	if got := r.reminders(); len(got) != 0 {
		t.Fatalf("reminders after cap = %+v, want none", got)
	}

	// New output proves the job is alive and resets the cadence for a future silent stretch.
	chunk := []byte("alive again\n")
	r.sess.jobManager.FeedJobOutputWithProvenance(jobID, chunk, int64(len(chunk)), nil)
	r.advance(delivery.LongRunningJobSilenceInterval - time.Minute)
	if got := len(r.woken); got != 0 {
		t.Fatalf("wakes before fresh silence window = %d, want 0", got)
	}
	r.advance(time.Minute)
	if got := len(r.woken); got != 1 {
		t.Fatalf("wakes after fresh silence window = %d, want 1", got)
	}
	<-r.woken
	restarted := r.reminders()
	if len(restarted) != 1 || !listed(restarted[0], jobID) {
		t.Fatalf("restarted reminder = %+v, want one naming %s", restarted, jobID)
	}
	if len(restarted[0].FinalSilenceReminderJobs) != 0 {
		t.Fatalf("restarted first reminder FinalSilenceReminderJobs = %v, want empty", restarted[0].FinalSilenceReminderJobs)
	}
}

func TestLongRunningReminderPullsTimerForwardAndRearmsAfterCap(t *testing.T) {
	t.Parallel()

	t.Run("pulls timer forward for earlier promoted shell", func(t *testing.T) {
		t.Parallel()
		r := newReminderRig(t)
		jm := r.sess.jobManager

		// Job B starts in foreground at T=0 (not armed yet).
		t0 := r.clock.Now()
		r.advance(time.Minute)
		// Job A starts in background at T=1m, arming the timer for T=56m.
		jobA := r.startShell(t)

		r.advance(time.Minute) // T=2m
		const jobB = "job_promoted_earlier"
		jm.TestStageRun(&job.Run{
			Rec: &jobstore.JobRecord{
				JobID:        jobB,
				Type:         jobstore.JobShell,
				Command:      "slow-build",
				StartedAt:    t0,
				LastActivity: &t0,
			},
		})
		t.Cleanup(func() {
			jm.TestRemoveRun(jobB)
		})
		jm.ArmLongRunningReminder()

		// At T=55m (53m later), Job B must wake before Job A's T=56m deadline.
		r.advance(delivery.LongRunningJobSilenceInterval - 2*time.Minute)
		if got := len(r.woken); got != 1 {
			t.Fatalf("wakes at T=55m = %d, want 1", got)
		}
		<-r.woken
		first := r.reminders()
		if len(first) != 1 || !listed(first[0], jobB) || listed(first[0], jobA) {
			t.Fatalf("T=55m reminder = %+v, want only %s", first, jobB)
		}

		// One minute later (T=56m), Job A wakes on its own 55m silence mark.
		r.advance(time.Minute)
		if got := len(r.woken); got != 1 {
			t.Fatalf("wakes at T=56m = %d, want 1", got)
		}
		<-r.woken
		second := r.reminders()
		if len(second) != 1 || !listed(second[0], jobA) || listed(second[0], jobB) {
			t.Fatalf("T=56m reminder = %+v, want only %s", second, jobA)
		}
	})

	t.Run("rearms timer for new job after earlier job hit cap", func(t *testing.T) {
		t.Parallel()
		r := newReminderRig(t)
		jobA := r.startShell(t)

		// Exhaust Job A's two reminders so the manager timer goes dormant.
		r.advance(delivery.LongRunningJobSilenceInterval)
		<-r.woken
		r.reminders()
		r.advance(delivery.LongRunningJobSilenceInterval)
		<-r.woken
		r.reminders()

		jobB := r.startShell(t)
		r.advance(delivery.LongRunningJobSilenceInterval)
		if got := len(r.woken); got != 1 {
			t.Fatalf("wakes for new job after earlier cap = %d, want 1", got)
		}
		<-r.woken
		got := r.reminders()
		if len(got) != 1 || !listed(got[0], jobB) || listed(got[0], jobA) {
			t.Fatalf("new-job reminder = %+v, want only %s", got, jobB)
		}
	})

	t.Run("defers to in-flight callback when pull-forward Stop returns false", func(t *testing.T) {
		t.Parallel()
		r := newReminderRig(t)
		jm := r.sess.jobManager
		t0 := r.clock.Now()
		jobA := r.startShell(t)

		// Hold jm.mu while advancing the clock so the armed timer fires and its
		// callback blocks waiting for jm.mu. Calling reconcileLongRunningTimerLocked
		// with an earlier deadline then observes Timer.Stop() == false and must
		// let the in-flight callback process both jobs without leaking a second timer.
		const jobB = "job_earlier_during_fire"
		earlier := t0.Add(-time.Minute)
		r.clock.Advance(delivery.LongRunningJobSilenceInterval)
		jm.TestStageRun(&job.Run{
			Rec: &jobstore.JobRecord{
				JobID:        jobB,
				Type:         jobstore.JobShell,
				Command:      "slow-earlier",
				StartedAt:    earlier,
				LastActivity: &earlier,
			},
		})
		jm.TestReconcileLongRunningTimer(jm.Now())
		t.Cleanup(func() {
			jm.TestRemoveRun(jobB)
		})
		r.clock.Drain()

		if got := len(r.woken); got != 1 {
			t.Fatalf("wakes = %d, want 1", got)
		}
		<-r.woken
		got := r.reminders()
		if len(got) != 1 || !listed(got[0], jobA) || !listed(got[0], jobB) {
			t.Fatalf("reminder = %+v, want one naming both %s and %s", got, jobA, jobB)
		}
		if pending := r.clock.PendingCallbacks(); pending != 1 {
			t.Fatalf("pending clock callbacks after reconcile = %d, want 1 (no leaked timer)", pending)
		}
	})
}

func TestFinalLongRunningReminderEmitsSystemNotificationForCappedJobsOnly(t *testing.T) {
	t.Parallel()
	r := newReminderRig(t)
	jobA := r.startShell(t)

	// First wake for jobA must not carry a final-wake system notification.
	r.advance(delivery.LongRunningJobSilenceInterval)
	<-r.woken
	first := r.reminders()
	if len(first) != 1 {
		t.Fatalf("first reminder count = %d, want 1", len(first))
	}
	firstRendered := r.sess.formatJobNotificationReminder([]deliverableJobNotification{{Notification: first[0]}})
	if strings.Contains(firstRendered, llm.SystemNotificationOpenTag) {
		t.Fatalf("first reminder unexpectedly carried %s:\n%s", llm.SystemNotificationOpenTag, firstRendered)
	}

	// Start jobB at T=55m; at T=110m jobA hits its second (final) reminder while
	// jobB hits its first. One block lists both jobs; the trailing system
	// notification names only jobA.
	jobB := r.startShell(t)
	r.advance(delivery.LongRunningJobSilenceInterval)
	<-r.woken
	second := r.reminders()
	if len(second) != 1 {
		t.Fatalf("second reminder count = %d, want 1", len(second))
	}
	if !slices.Equal(second[0].FinalSilenceReminderJobs, []string{jobA}) {
		t.Fatalf("FinalSilenceReminderJobs = %v, want [%s]", second[0].FinalSilenceReminderJobs, jobA)
	}

	withWatch := r.sess.formatJobNotificationReminder([]deliverableJobNotification{{Notification: second[0]}})
	if !strings.Contains(withWatch, jobA) || !strings.Contains(withWatch, jobB) {
		t.Fatalf("second reminder must list both %s and %s:\n%s", jobA, jobB, withWatch)
	}
	_, tailWithWatch, found := strings.Cut(withWatch, llm.SystemNotificationOpenTag)
	if !found {
		t.Fatalf("second reminder missing %s:\n%s", llm.SystemNotificationOpenTag, withWatch)
	}
	if !strings.Contains(tailWithWatch, jobA) || strings.Contains(tailWithWatch, jobB) {
		t.Fatalf("final system-notification tail must name only %s, got:\n%s", jobA, tailWithWatch)
	}
	if !strings.Contains(tailWithWatch, "job_watch") {
		t.Fatalf("session with job_watch missing job_watch in final system-notification tail:\n%s", tailWithWatch)
	}

	// Verify live Session rendering honors tool revocation on job_watch.
	r.sess.reg.Remove("job_watch")
	refreshModelFacingCaches(r.sess)
	liveRendered := r.sess.formatJobNotificationReminder([]deliverableJobNotification{{Notification: second[0]}})
	_, liveTail, found := strings.Cut(liveRendered, llm.SystemNotificationOpenTag)
	if !found {
		t.Fatalf("live session final reminder missing %s:\n%s", llm.SystemNotificationOpenTag, liveRendered)
	}
	if !strings.Contains(liveTail, jobA) || strings.Contains(liveTail, "job_watch") {
		t.Fatalf("live session with unregistered job_watch must name %s and omit job_watch, got:\n%s", jobA, liveTail)
	}
}

func TestPendingLongRunningJobReminderPreservesStillSilentJobsOnReplacement(t *testing.T) {
	t.Parallel()

	t.Run("preserves undelivered cap notice when another job ticks", func(t *testing.T) {
		t.Parallel()
		r := newReminderRig(t)
		jobA := r.startShell(t)

		// Model sees jobA's first reminder at T=55m.
		r.advance(delivery.LongRunningJobSilenceInterval)
		<-r.woken
		r.reminders()

		// jobB starts at T=56m; the session is then parked with no queue drains.
		r.advance(time.Minute)
		jobB := r.startShell(t)

		// At T=110m, jobA hits its second (final) reminder while parked.
		r.advance(delivery.LongRunningJobSilenceInterval - time.Minute)
		// At T=111m, jobB hits its first reminder and replaces the queued snapshot.
		r.advance(time.Minute)

		reminders := r.reminders()
		if len(reminders) != 1 {
			t.Fatalf("queued reminders = %d, want 1", len(reminders))
		}
		if !listed(reminders[0], jobA) || !listed(reminders[0], jobB) {
			t.Fatalf("surviving reminder must list both %s and %s, got:\n%s", jobA, jobB, reminders[0].Note)
		}
		if !slices.Equal(reminders[0].FinalSilenceReminderJobs, []string{jobA}) {
			t.Fatalf("FinalSilenceReminderJobs = %v, want [%s]", reminders[0].FinalSilenceReminderJobs, jobA)
		}
		rendered := r.sess.formatJobNotificationReminder([]deliverableJobNotification{{Notification: reminders[0]}})
		_, tail, found := strings.Cut(rendered, llm.SystemNotificationOpenTag)
		if !found || !strings.Contains(tail, jobA) || strings.Contains(tail, jobB) {
			t.Fatalf("rendered tail must carry final notice for %s only, got:\n%s", jobA, rendered)
		}

		// Once drained, advancing 55m brings jobB to its #2 (final) reminder and jobC
		// to its #1; already-delivered capped jobA must not reappear in the listing
		// or in FinalSilenceReminderJobs.
		jobC := r.startShell(t)
		r.advance(delivery.LongRunningJobSilenceInterval)
		afterDrain := r.reminders()
		if len(afterDrain) != 1 || !listed(afterDrain[0], jobB) || !listed(afterDrain[0], jobC) || listed(afterDrain[0], jobA) {
			t.Fatalf("post-drain reminder must list %s and %s without already-delivered %s, got:\n%+v", jobB, jobC, jobA, afterDrain)
		}
		if !slices.Equal(afterDrain[0].FinalSilenceReminderJobs, []string{jobB}) {
			t.Fatalf("post-drain FinalSilenceReminderJobs = %v, want [%s]", afterDrain[0].FinalSilenceReminderJobs, jobB)
		}
	})

	t.Run("drops carried job if it emits output before replacement", func(t *testing.T) {
		t.Parallel()
		r := newReminderRig(t)
		jobA := r.startShell(t)

		r.advance(delivery.LongRunningJobSilenceInterval)
		<-r.woken
		r.reminders()

		r.advance(time.Minute)
		jobB := r.startShell(t)

		// At T=110m, jobA hits cap while parked.
		r.advance(delivery.LongRunningJobSilenceInterval - time.Minute)
		// Before jobB fires at T=111m, jobA emits output and leaves the silent stretch.
		chunk := []byte("alive\n")
		r.sess.jobManager.FeedJobOutputWithProvenance(jobA, chunk, int64(len(chunk)), nil)
		r.advance(time.Minute)

		reminders := r.reminders()
		if len(reminders) != 1 {
			t.Fatalf("queued reminders = %d, want 1", len(reminders))
		}
		if listed(reminders[0], jobA) || !listed(reminders[0], jobB) {
			t.Fatalf("surviving reminder must list only %s after %s emitted output, got:\n%s", jobB, jobA, reminders[0].Note)
		}
		if len(reminders[0].FinalSilenceReminderJobs) != 0 {
			t.Fatalf("FinalSilenceReminderJobs = %v, want empty", reminders[0].FinalSilenceReminderJobs)
		}
	})

	t.Run("requeue preserves undelivered cap notice across later tick", func(t *testing.T) {
		t.Parallel()
		r := newReminderRig(t)
		jobA := r.startShell(t)

		r.advance(delivery.LongRunningJobSilenceInterval)
		<-r.woken
		r.reminders()

		r.advance(time.Minute)
		jobB := r.startShell(t)

		// At T=110m, jobA's final reminder is drained for an in-flight turn that later requeues it.
		r.advance(delivery.LongRunningJobSilenceInterval - time.Minute)
		inFlight := r.reminders()
		if len(inFlight) != 1 || !slices.Equal(inFlight[0].FinalSilenceReminderJobs, []string{jobA}) {
			t.Fatalf("in-flight reminder = %+v, want final reminder for %s", inFlight, jobA)
		}

		// While in-flight, jobB ticks at T=111m, then the failed turn requeues inFlight.
		r.advance(time.Minute)
		r.sess.requeueJobNotifications(inFlight)

		reminders := r.reminders()
		if len(reminders) != 1 {
			t.Fatalf("requeued reminders = %d, want 1", len(reminders))
		}
		if !listed(reminders[0], jobA) || !listed(reminders[0], jobB) {
			t.Fatalf("requeued reminder must list both %s and %s, got:\n%s", jobA, jobB, reminders[0].Note)
		}
		if !slices.Equal(reminders[0].FinalSilenceReminderJobs, []string{jobA}) {
			t.Fatalf("requeued FinalSilenceReminderJobs = %v, want [%s]", reminders[0].FinalSilenceReminderJobs, jobA)
		}
	})

	t.Run("drops stale queued reminder on delivery when output resumes", func(t *testing.T) {
		t.Parallel()
		r := newReminderRig(t)
		jobA := r.startShell(t)

		// Model sees jobA's first reminder at T=55m.
		r.advance(delivery.LongRunningJobSilenceInterval)
		<-r.woken
		r.reminders()

		// jobA hits its second (final) reminder at T=110m while the session is parked.
		r.advance(delivery.LongRunningJobSilenceInterval)
		// Before delivery, jobA resumes printing and ends its silent stretch.
		chunk := []byte("resumed\n")
		r.sess.jobManager.FeedJobOutputWithProvenance(jobA, chunk, int64(len(chunk)), nil)

		survivors, _, _ := r.sess.filterDeliverableJobNotifications(r.sess.drainJobNotifications())
		if len(survivors) != 0 {
			t.Fatalf("deliverable reminders after %s resumed output = %+v, want none", jobA, survivors)
		}

		// When two jobs are queued and only one resumes printing before delivery,
		// the surviving reminder drops the active job and keeps the still-silent one.
		r2 := newReminderRig(t)
		stillSilent := r2.startShell(t)
		resumed := r2.startShell(t)
		r2.advance(delivery.LongRunningJobSilenceInterval)
		<-r2.woken
		r2.reminders()
		// Both hit their final reminder at T=110m while parked, then resumed prints.
		r2.advance(delivery.LongRunningJobSilenceInterval)
		r2.sess.jobManager.FeedJobOutputWithProvenance(resumed, chunk, int64(len(chunk)), nil)

		kept, _, _ := r2.sess.filterDeliverableJobNotifications(r2.sess.drainJobNotifications())
		if len(kept) != 1 {
			t.Fatalf("deliverable reminders with one still-silent job = %d, want 1", len(kept))
		}
		if listed(kept[0].Notification, resumed) || !listed(kept[0].Notification, stillSilent) {
			t.Fatalf("surviving reminder must list only %s, got:\n%s", stillSilent, kept[0].Notification.Note)
		}
		if !slices.Equal(kept[0].Notification.FinalSilenceReminderJobs, []string{stillSilent}) {
			t.Fatalf("surviving FinalSilenceReminderJobs = %v, want [%s]", kept[0].Notification.FinalSilenceReminderJobs, stillSilent)
		}
	})
}

// TestGoalHoldActiveOutputShellReceivesBoundedWakes reproduces the continuously
// producing unwatched shell scenario: while an active goal is parked on a
// background shell, ongoing output cannot postpone the timer indefinitely — the
// existing job timer delivers bounded wakes and releases the hold once its wake
// budget is exhausted, while non-goal sessions keep silence-only reminders.
func TestGoalHoldActiveOutputShellReceivesBoundedWakes(t *testing.T) {
	t.Parallel()
	const quietArgs = `{"content":"waiting on background shell","next":"log_quietly_and_end_turn"}`

	t.Run("parked goal wakes on bounded cadence and releases hold when budget exhausts", func(t *testing.T) {
		t.Parallel()
		kicks := 0
		r := newReminderRig(t, withSteps(
			func(llm.Request) llm.Response { return quietYieldResponse("q1", quietArgs) },
			func(llm.Request) llm.Response { return quietYieldResponse("q2", quietArgs) },
			func(llm.Request) llm.Response { return quietYieldResponse("q3", quietArgs) },
		))
		r.sess.SetKickFunc(func(string) { kicks++ })
		jobID := r.startShell(t)
		r.sess.getOrCreateGoalStore().Set("investigate service logs", r.clock.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := r.sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("initial continuation: %v", err)
		}
		if kicks != 0 {
			t.Fatalf("kicks after initial park = %d, want 0", kicks)
		}

		// Continuously emit output every 20m (well inside the 55m silence window).
		var offset int64
		emitHeartbeat := func() {
			chunk := []byte("heartbeat\n")
			offset += int64(len(chunk))
			r.sess.jobManager.FeedJobOutputWithProvenance(jobID, chunk, offset, nil)
		}

		// Wake 1: three 20m intervals (60m > 55m) must still fire a bounded wake
		// despite continuous output.
		for range 3 {
			r.advance(20 * time.Minute)
			emitHeartbeat()
		}
		if got := len(r.woken); got == 0 {
			t.Fatal("parked goal received no wake after 60m of continuous background shell output")
		}
		for len(r.woken) > 0 {
			<-r.woken
		}
		// Ongoing output after the wake fired must not drop the queued goal-hold reminder.
		emitHeartbeat()
		if _, err := r.sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("first reminder notification turn: %v", err)
		}
		if kicks != 0 {
			t.Fatalf("kicks after first wake re-park = %d, want 0 (one reminder still remaining)", kicks)
		}

		// Wake 2 (final): another 60m of continuous output fires the final wake
		// and exhausts the shell's automatic goal-hold wake budget without
		// falsely labeling an actively printing job as a final silence reminder.
		for range 3 {
			r.advance(20 * time.Minute)
			emitHeartbeat()
		}
		if got := len(r.woken); got == 0 {
			t.Fatal("parked goal received no second (final) wake after 120m of continuous output")
		}
		for len(r.woken) > 0 {
			<-r.woken
		}
		r.sess.pendingJobNotifsMu.Lock()
		for _, n := range pendingJobNotifications(&r.sess.jobNotifs) {
			if n.IsLongRunningJobsReminder() && len(n.FinalSilenceReminderJobs) > 0 {
				r.sess.pendingJobNotifsMu.Unlock()
				t.Fatalf("continuously printing job check-in set FinalSilenceReminderJobs = %v, want empty", n.FinalSilenceReminderJobs)
			}
		}
		r.sess.pendingJobNotifsMu.Unlock()
		if r.sess.jobManager.HasSupervisedRunningJobs() {
			t.Fatal("after exhausting automatic goal-hold wakes, unwatched shell must stop holding the goal")
		}
		if _, err := r.sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("final reminder notification turn: %v", err)
		}
		if kicks != 1 {
			t.Fatalf("kicks after final wake exhausted budget = %d, want 1 (goal hold must release)", kicks)
		}
	})

	t.Run("non-goal session preserves silence-only reminders for active output", func(t *testing.T) {
		t.Parallel()
		r := newReminderRig(t)
		jobID := r.startShell(t)
		var offset int64
		for range 6 {
			r.advance(20 * time.Minute)
			chunk := []byte("heartbeat\n")
			offset += int64(len(chunk))
			r.sess.jobManager.FeedJobOutputWithProvenance(jobID, chunk, offset, nil)
		}
		if got := len(r.woken); got != 0 {
			t.Fatalf("wakes for actively printing shell with no parked goal = %d, want 0", got)
		}
		if reminders := r.reminders(); len(reminders) != 0 {
			t.Fatalf("reminders for actively printing shell with no parked goal = %+v, want none", reminders)
		}
	})

	t.Run("fresh output after exhausted silence stretch re-arms goal hold", func(t *testing.T) {
		t.Parallel()
		kicks := 0
		r := newReminderRig(t, withSteps(
			func(llm.Request) llm.Response { return quietYieldResponse("q1", quietArgs) },
			func(llm.Request) llm.Response { return quietYieldResponse("q2", quietArgs) },
			func(llm.Request) llm.Response { return quietYieldResponse("q3", quietArgs) },
		))
		r.sess.SetKickFunc(func(string) { kicks++ })
		jobID := r.startShell(t)
		r.sess.getOrCreateGoalStore().Set("wait across phases", r.clock.Now())

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := r.sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("initial continuation: %v", err)
		}
		if kicks != 0 {
			t.Fatalf("kicks after initial park = %d, want 0", kicks)
		}

		// Advance silently through both 55m silence reminders so both counters cap out.
		r.advance(delivery.LongRunningJobSilenceInterval)
		for len(r.woken) > 0 {
			<-r.woken
		}
		if _, err := r.sess.ProcessInputKind(ctx, "", nil, EntryNotification); err != nil {
			t.Fatalf("first silence reminder turn: %v", err)
		}
		r.advance(delivery.LongRunningJobSilenceInterval)
		for len(r.woken) > 0 {
			<-r.woken
		}
		if r.sess.jobManager.HasSupervisedRunningJobs() {
			t.Fatal("after exhausting both silence reminders, unwatched silent shell must not hold the goal")
		}

		// Fresh output ends the exhausted silence stretch and re-arms the reminder
		// budget so a subsequent quiet yield holds the goal for the next phase.
		chunk := []byte("phase 2 started\n")
		r.sess.jobManager.FeedJobOutputWithProvenance(jobID, chunk, int64(len(chunk)), nil)
		if !r.sess.jobManager.HasSupervisedRunningJobs() {
			t.Fatal("fresh output after an exhausted silence stretch must re-arm goal supervision")
		}
		if _, err := r.sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("post-output continuation: %v", err)
		}
		if kicks != 0 {
			t.Fatalf("kicks after fresh output re-armed hold = %d, want 0", kicks)
		}
	})

	t.Run("exhausted silent shell does not fire check-in while another shell holds goal", func(t *testing.T) {
		t.Parallel()
		kicks := 0
		r := newReminderRig(t, withSteps(
			func(llm.Request) llm.Response { return quietYieldResponse("q1", quietArgs) },
		))
		r.sess.SetKickFunc(func(string) { kicks++ })
		exhaustedJob := r.startShell(t)
		holderJob := r.startShell(t)

		// Exhaust exhaustedJob's silence reminders while holderJob keeps printing
		// and no goal is parked yet, leaving the goal check-in budget unused.
		var holderOff int64
		pingHolder := func() {
			chunk := []byte("still running\n")
			holderOff += int64(len(chunk))
			r.sess.jobManager.FeedJobOutputWithProvenance(holderJob, chunk, holderOff, nil)
		}
		for range 6 {
			r.advance(20 * time.Minute)
			pingHolder()
		}
		for len(r.woken) > 0 {
			<-r.woken
		}
		r.reminders()

		// Park an active goal: holderJob sustains the hold, while exhaustedJob
		// is ineligible and must not receive another check-in.
		r.sess.getOrCreateGoalStore().Set("wait on holder", r.clock.Now())
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if _, err := r.sess.ProcessInputKind(ctx, "continue", nil, EntryContinuation); err != nil {
			t.Fatalf("park continuation: %v", err)
		}
		if kicks != 0 {
			t.Fatalf("kicks after parking on holderJob = %d, want 0", kicks)
		}

		for range 3 {
			r.advance(20 * time.Minute)
			pingHolder()
		}
		reminders := r.reminders()
		if len(reminders) != 1 {
			t.Fatalf("reminders = %d, want 1 (for %s)", len(reminders), holderJob)
		}
		if !listed(reminders[0], holderJob) {
			t.Fatalf("reminder must list %s, got:\n%s", holderJob, reminders[0].Note)
		}
		if listed(reminders[0], exhaustedJob) {
			t.Fatalf("exhausted silent shell %s must not receive a goal-hold check-in, got:\n%s", exhaustedJob, reminders[0].Note)
		}
	})
}
