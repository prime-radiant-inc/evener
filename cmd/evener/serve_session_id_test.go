package main

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

// serveNamedSession runs serve up to its new session, which it creates for real
// and closes, and reports that session's ID; "" when serve created none.
func serveNamedSession(t *testing.T, stateDir string, args ...string) (sessionID string, serveErr error) {
	t.Helper()
	deps := defaultServeDeps()
	deps.ensureConfigDirs = func() error { return nil }
	deps.seedMarketplaces = func(context.Context) error { return nil }
	stop := errors.New("session created")
	newSession := deps.newSession
	deps.newSession = func(client *llm.Client, profile *provider.Profile, env execenv.ExecutionEnvironment, cfg agent.SessionConfig) (*agent.Session, error) {
		if closeContender, err := cmdutil.AttachAPILogger(llm.NewClient(), stateDir, nil, cfg.SessionID); !errors.Is(err, llm.ErrAPILogTargetLocked) {
			t.Errorf("another program could take session %q before it was created: %v", cfg.SessionID, err)
			if closeContender != nil {
				_ = closeContender()
			}
		}
		sess, err := newSession(client, profile, env, cfg)
		if err != nil {
			return nil, err
		}
		sessionID = sess.ID()
		sess.Close()
		return nil, stop
	}
	serveErr = runServeWithDeps(append([]string{
		"--model", "openai/gpt-test", "--dir", t.TempDir(), "--state-dir", stateDir, "--run-dir", t.TempDir(),
	}, args...), deps)
	if errors.Is(serveErr, stop) {
		serveErr = nil
	}
	return sessionID, serveErr
}

func TestServeSessionID(t *testing.T) {
	installServeScriptedProvider(t, &scriptedProvider{name: "openai"})
	id := identifier.MustNewSessionID()

	t.Run("names the new session", func(t *testing.T) {
		if got, err := serveNamedSession(t, t.TempDir(), "--session-id", id); err != nil || got != id {
			t.Fatalf("session = %q, %v; want %q", got, err, id)
		}
	})
	t.Run("starts over files of a session that was never saved", func(t *testing.T) {
		stateDir := t.TempDir()
		if err := os.MkdirAll(schema.SessionsDir(stateDir), 0o700); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{schema.SessionTranscriptPath(stateDir, id), schema.SessionAPILogPath(stateDir, id)} {
			if err := os.WriteFile(path, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if got, err := serveNamedSession(t, stateDir, "--session-id", id); err != nil || got != id {
			t.Fatalf("session = %q, %v; want %q", got, err, id)
		}
	})
	t.Run("refuses a saved session", func(t *testing.T) {
		stateDir := t.TempDir()
		meta := schema.SessionMeta{ID: id, ProfileID: "openai", Model: "gpt-test", CreatedAt: time.Unix(1, 0).UTC(), UpdatedAt: time.Unix(2, 0).UTC()}
		if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
			t.Fatal(err)
		}
		if got, err := serveNamedSession(t, stateDir, "--session-id", id); err == nil || got != "" {
			t.Fatalf("session = %q, %v; want a refusal", got, err)
		}
	})
	t.Run("refuses a session another program holds", func(t *testing.T) {
		stateDir := t.TempDir()
		release, err := cmdutil.AttachAPILogger(llm.NewClient(), stateDir, nil, id)
		if err != nil {
			t.Fatal(err)
		}
		defer release() //nolint:errcheck
		if got, err := serveNamedSession(t, stateDir, "--session-id", id); !errors.Is(err, llm.ErrAPILogTargetLocked) || got != "" {
			t.Fatalf("session = %q, %v; want the refusal of a held session", got, err)
		}
	})
	t.Run("refuses what is no ID and a resume", func(t *testing.T) {
		for _, args := range [][]string{{"--session-id", "../other"}, {"--session-id", id, "--resume", id}, {"--session-id", id, "--resume-last"}} {
			if got, err := serveNamedSession(t, t.TempDir(), args...); err == nil || got != "" {
				t.Fatalf("serve %v: session = %q, %v; want a refusal", args, got, err)
			}
		}
	})
}
