package agent

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// Callers control Close: crash recovery can restore while the original
// session still holds an unincorporated queue entry.
func newQueueSession(t *testing.T, dir string, cfg SessionConfig) *Session {
	t.Helper()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	sess, err := NewSession(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), cfg)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	return sess
}

func enqueueTexts(t *testing.T, sess *Session, messages ...string) {
	t.Helper()
	for _, msg := range messages {
		if err := sess.Enqueue(context.Background(), msg); err != nil {
			t.Fatalf("Enqueue %s: %v", msg, err)
		}
	}
}

func newQueuePersistTestSession(t *testing.T, dir string) *Session {
	t.Helper()
	return newQueueSession(t, dir, SessionConfig{StateDir: dir, testOnly: sharingHostProbe(testConfig{})})
}

// restoreQueuePersistTestSession reconstructs the session with id from dir the
// way a real daemon resume does: load the persisted SessionMeta, then call
// RestoreSessionFromMetaWithConfig (agent/session_restore.go), the exact function
// `evener serve --resume` uses.
func restoreQueuePersistTestSession(t *testing.T, dir, id string) *Session {
	t.Helper()
	return restoreQueuePersistTestSessionWith(t, dir, id, RestoreSessionConfig{})
}

// restoreQueuePersistTestSessionWith is restoreQueuePersistTestSession with
// restoreCfg; it supplies StateDir.
func restoreQueuePersistTestSessionWith(t *testing.T, dir, id string, restoreCfg RestoreSessionConfig) *Session {
	t.Helper()
	meta, err := schema.LoadSessionMeta(dir, id)
	if err != nil {
		t.Fatalf("LoadSessionMeta: %v", err)
	}
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	restoreCfg.StateDir = dir
	restoreCfg.testOnly = sharingHostProbe(restoreCfg.testOnly)
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(dir), meta, restoreCfg)
	if err != nil {
		t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
	}
	return restored
}
