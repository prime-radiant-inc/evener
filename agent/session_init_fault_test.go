package agent

import (
	"errors"
	"os"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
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
	client := llm.NewClient()
	client.Register(&fakeAdapter{name: "openai"})
	meta := schema.SessionMeta{
		ID:        "01JSESSIONINITFAULT000000001",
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
			client := llm.NewClient()
			client.Register(&fakeAdapter{name: "openai"})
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
	const sessionID = "01JSESSIONINITFAULT000000001"
	if err := os.MkdirAll(schema.SessionWorkDir(stateDir, sessionID)+"/jobs", 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := jobstore.OpenNoSync(schema.SessionWorkDir(stateDir, sessionID) + "/jobs.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	for _, watchID := range []string{"watch_one", "watch_two", "watch_three"} {
		if err := st.Append(jobstore.Event{
			Kind:    jobstore.EventWatchRegistered,
			TS:      time.Unix(1, 0).UTC(),
			WatchID: watchID,
			Watch: &jobstore.WatchEvent{
				Generation:       "wg_" + watchID,
				OwnerSessionID:   sessionID,
				VisibleSessionID: sessionID,
				Target:           "job_lost",
				ConfigHash:       "hash_" + watchID,
			},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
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
	if len(atReconcile) != 1 || atReconcile[0] != sessionID {
		t.Fatalf("watch invalidations at reconcile = %v, want one for %s published before the fault", atReconcile, sessionID)
	}
	if remaining := drainSessionWatchInvalidations(sess); len(remaining) != 0 {
		t.Fatalf("watch invalidations after the reconcile fault = %+v, want none beyond the publication at reconcile", remaining)
	}
	if got := len(sess.jobManager.watchesLostAtRestore); got != 3 {
		t.Fatalf("lost watch records after publication = %d, want 3 kept for later notices", got)
	}
}
