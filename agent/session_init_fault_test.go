package agent

import (
	"errors"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest/jobtest"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/schema"
)

// restoreSideEffectFaultPoints are the steps that settle a resumed session's
// jobs, watches and notifications. A resume runs them inline, or a caller that
// deferred them runs them later through runDeferredRestoreSideEffects.
var restoreSideEffectFaultPoints = []string{
	"reconcile_lost_jobs",
	"recover_terminal",
	"watch_end_notices",
	"retry_watch_sends",
	"arm_notifications",
	"recover_notifications",
}

func failInitAt(want string, err error) func(string) error {
	return func(point string) error {
		if point == want {
			return err
		}
		return nil
	}
}

// restoreWithInitFault resumes a session that has no transcript yet.
func restoreWithInitFault(t *testing.T, deferSideEffects bool, fault func(string) error) (*Session, error) {
	t.Helper()
	return restoreWithInitFaultState(t, t.TempDir(), deferSideEffects, fault)
}

func restoreWithInitFaultState(t *testing.T, stateDir string, deferSideEffects bool, fault func(string) error) (*Session, error) {
	t.Helper()
	client := w3init_restoreClient()
	meta := schema.SessionMeta{
		ID:        jobtest.OwnerSessionID,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		Config:    (SessionConfig{MaxSubagentDepth: 1}).toSnapshot(),
	}
	sess, err := RestoreSessionFromMetaWithConfig(client, NewOpenAIProfile("gpt-5.2"),
		execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
			StateDir:                stateDir,
			deferRestoreSideEffects: deferSideEffects,
			testOnly:                testConfig{skipGitSnapshot: true, noSyncJobStore: true, sessionInitFault: fault},
		})
	if sess != nil {
		t.Cleanup(sess.Close)
	}
	return sess, err
}

// A failed start step stops the session from starting: a session missing its
// job manager, agents, plugins or tools is never handed to the caller.
func TestNewSession_StartStepFailureIsReturned(t *testing.T) {
	t.Parallel()
	for _, point := range []string{"new_job_manager", "builtin_agents", "init_plugins", "register_core_tools", "register_minimal_tools"} {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			injected := errors.New("injected " + point)
			client := w3init_restoreClient()
			sess, err := NewSession(client, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), SessionConfig{
				MaxSubagentDepth: 1,
				testOnly: testConfig{
					skipGitSnapshot:             true,
					minimalWorktreeToolRegistry: point == "register_minimal_tools",
					sessionInitFault:            failInitAt(point, injected),
				},
			})
			if sess != nil {
				t.Cleanup(sess.Close)
			}
			if !errors.Is(err, injected) || sess != nil {
				t.Fatalf("NewSession = (%p, %v), want no session and the injected fault", sess, err)
			}
		})
	}
}

// TestTranscriptCreateFailedWarningRidesAfterSessionStart (kata et0x) asserts
// that a transcript-create failure during NewSession no longer jumps the
// SESSION_START envelope. Before the fix this warning was emitted via a bare
// s.emit call at the point of failure — strictly before
// s.emitSessionStartEnvelope ran later in the same function — making it the
// one construction-time diagnostic a client could see before being told the
// session had started at all. It is now buffered into
// pendingTranscriptWarnings and flushed by emitSessionStartEnvelope, same as
// the pre-existing plugin/hook/MCP buffers.
//
// Mirrors mcp_integration_test.go's TestMCPWarningFlush_NewSession
// (same fault-injection-then-drain-then-assert-order shape), forcing the
// transcript.NewWriter failure via the sessionInitFault("new_transcript")
// test seam, and asserts the WARNING's position on the stream.
func TestTranscriptCreateFailedWarningRidesAfterSessionStart(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{}
	cfg.StateDir = t.TempDir()
	cfg.testOnly.sessionInitFault = failInitAt("new_transcript", errors.New("injected transcript create fault"))

	sess, err := NewSession(w3init_restoreClient(), NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), cfg)
	if err != nil {
		t.Fatalf("NewSession must survive a transcript-create failure (fail-open), got: %v", err)
	}

	evs := transcriptWarningOrderingDrainAll(t, sess)
	sessionStartIdx := -1
	warningIdx := -1
	for i, ev := range evs {
		switch ev.Kind {
		case events.EventSessionStart:
			if sessionStartIdx == -1 {
				sessionStartIdx = i
			}
		case events.EventWarning:
			if w, ok := ev.Data.(events.WarningData); ok && strings.Contains(w.Message, "transcript create failed") && warningIdx == -1 {
				warningIdx = i
			}
		}
	}
	if sessionStartIdx == -1 {
		t.Fatalf("no SESSION_START event found; got %d events", len(evs))
	}
	if warningIdx == -1 {
		t.Fatalf(`no "transcript create failed" WARNING event found; got %+v`, evs)
	}
	if warningIdx <= sessionStartIdx {
		t.Fatalf("transcript-create-failed WARNING event (index %d) did not arrive after SESSION_START (index %d)", warningIdx, sessionStartIdx)
	}
}

// A resume that cannot create its transcript, or cannot settle its jobs and
// notifications, fails closed instead of running untracked.
func TestRestoreSession_StepFailureIsReturned(t *testing.T) {
	t.Parallel()
	for _, point := range append([]string{"restore_new_transcript"}, restoreSideEffectFaultPoints...) {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			injected := errors.New("injected " + point)
			sess, err := restoreWithInitFault(t, false, failInitAt(point, injected))
			if !errors.Is(err, injected) || sess != nil {
				t.Fatalf("restore = (%p, %v), want no session and the injected fault", sess, err)
			}
		})
	}
}

func TestRunDeferredRestoreSideEffects_StepFailureIsReturned(t *testing.T) {
	t.Parallel()
	for _, point := range restoreSideEffectFaultPoints {
		t.Run(point, func(t *testing.T) {
			t.Parallel()
			injected := errors.New("injected " + point)
			sess, err := restoreWithInitFault(t, true, failInitAt(point, injected))
			if err != nil {
				t.Fatalf("restore with deferred side effects: %v", err)
			}
			if err := sess.runDeferredRestoreSideEffects(); !errors.Is(err, injected) {
				t.Fatalf("deferred side effects = %v, want the injected fault", err)
			}
		})
	}
}

// A session with no job manager has no restore side effects to settle, and a
// nil session has nothing to run.
func TestRunDeferredRestoreSideEffects_NothingToSettleIsNoError(t *testing.T) {
	t.Parallel()
	var nilSession *Session
	if err := nilSession.runDeferredRestoreSideEffects(); err != nil {
		t.Fatalf("nil session: %v", err)
	}
	if err := (&Session{}).runDeferredRestoreSideEffects(); err != nil {
		t.Fatalf("session without a job manager: %v", err)
	}
}

// Restored watch invalidations are published by the manager before reconcile
// can fail, in one batch, and the lost records remain for the later notices.
func TestRunDeferredRestoreSideEffects_PublishesRestoredWatchesBeforeReconcileError(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	original, err := jobmgr.NewNoSync(stateDir, jobtest.OwnerSessionID, nil)
	if err != nil {
		t.Fatal(err)
	}
	freezeClock(original)
	for range 3 {
		rec, err := createTestShell(original, createShellOpts{Command: "go test ./..."})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := original.ConfigureWatch(watch.Request{Target: rec.JobID, OutputMatch: "FAIL"}); err != nil {
			t.Fatal(err)
		}
	}
	crashJobManager(t, original)
	var sess *Session
	var atReconcile []string
	injected := errors.New("injected reconcile_lost_jobs")
	sess, err = restoreWithInitFaultState(t, stateDir, true, func(point string) error {
		if point == "reconcile_lost_jobs" {
			if sess != nil {
				for _, invalidation := range drainSessionWatchInvalidations(sess) {
					atReconcile = append(atReconcile, invalidation.SessionID)
				}
			}
			return injected
		}
		return nil
	})
	if err != nil {
		t.Fatalf("restore with deferred side effects: %v", err)
	}
	if err := sess.runDeferredRestoreSideEffects(); !errors.Is(err, injected) {
		t.Fatalf("deferred side effects = %v, want the injected fault", err)
	}
	if len(atReconcile) != 1 || atReconcile[0] != jobtest.OwnerSessionID {
		t.Fatalf("watch invalidations at reconcile = %v, want one for %s published before the fault", atReconcile, jobtest.OwnerSessionID)
	}
	if remaining := drainSessionWatchInvalidations(sess); len(remaining) != 0 {
		t.Fatalf("watch invalidations after the reconcile fault = %+v, want none beyond the publication at reconcile", remaining)
	}
	if got := sess.jobManager.TestSnapshot().WatchesLostAtRestore; got != 3 {
		t.Fatalf("lost watch records after publication = %d, want 3 kept for later notices", got)
	}
}
