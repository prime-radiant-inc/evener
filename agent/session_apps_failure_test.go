//go:build linux || darwin

package agent

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
)

func assertFailedInitReleasedApps(t *testing.T, env *execenv.LocalExecutionEnvironment, state, id string, err, want error) {
	t.Helper()
	defer env.CloseAppsDir()
	if !errors.Is(err, want) {
		t.Fatalf("constructor error = %v, want %v", err, want)
	}
	apps := filepath.Join(state, schema.SessionsSubdir, id, "apps")
	if writeErr := os.WriteFile(filepath.Join(apps, "probe.html"), []byte("probe"), 0o600); writeErr != nil {
		t.Fatalf("constructor never bound an authoring root at %s: %v", apps, writeErr)
	}
	if f, openErr := env.OpenHTMLApp("probe.html"); openErr == nil {
		f.Close()
		t.Errorf("failed constructor left the caller's env holding the pinned apps descriptor over %q", apps)
	}
}

func TestFailedNewSessionReleasesPinnedAppsDescriptor(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	want := errors.New("ownership refused")
	_, err := NewSession(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), env, SessionConfig{
		StateDir:                state,
		SessionID:               "02wMz5Txv1C3Hut0M8GCeB",
		Project:                 identifier.Project{ID: "project"},
		AcquireSessionOwnership: func(string) error { return want },
	})
	assertFailedInitReleasedApps(t, env, state, "02wMz5Txv1C3Hut0M8GCeB", err, want)
}
func TestFailedRestoreReleasesPinnedAppsDescriptor(t *testing.T) {
	t.Parallel()
	state := t.TempDir()
	meta := schema.SessionMeta{ID: "02wMz5Txv1C3Hut0M8GCeB"}
	if err := schema.SaveSessionMeta(state, meta); err != nil {
		t.Fatal(err)
	}
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	want := errors.New("injected restore failure")
	_, err := RestoreSessionFromMetaWithConfig(llm.NewClient(), NewOpenAIProfile("gpt-5.2"), env, meta, RestoreSessionConfig{
		StateDir: state,
		Project:  identifier.Project{ID: "project"},
		testOnly: testConfig{sessionInitFault: func(point string) error {
			if point == "builtin_agents" {
				return want
			}
			return nil
		}},
	})
	assertFailedInitReleasedApps(t, env, state, meta.ID, err, want)
}
