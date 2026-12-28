package main

import (
	"testing"

	"primeradiant.com/evener/agent/schema"
)

func TestWorkspaceIdentityClearKeepsSessionSpawning(t *testing.T) {
	deps, state, args := newClearServeDeps(t)
	args = append(args, "--session-spawning")
	obs := runClearAttempt(t, deps, state, args, func(*clearObservation) {
		if !state.session(0).Meta().Config.SessionSpawning {
			t.Error("initial session metadata lost SessionSpawning=true")
		}
		if !state.session(1).Meta().Config.SessionSpawning {
			t.Error("cleared session metadata lost SessionSpawning=true")
		}
		if read := clearThreadRead(t, state.srv); !read.Thread.Evener.SessionSpawning {
			t.Error("cleared public projection lost SessionSpawning=true")
		}
	})
	if obs.clearErr != nil {
		t.Fatalf("clear: %v", obs.clearErr)
	}
}

// A resumed daemon must take SessionSpawning from the persisted session meta:
// an explicit resume-time --session-spawning cannot enable it, and an enabled
// session stays enabled when resumed without the flag.
func TestResumeSessionSpawningFollowsPersistedMeta(t *testing.T) {
	for _, tc := range []struct {
		name      string
		persisted bool
		extraArgs []string
	}{
		{"explicit flag cannot enable a persisted-off session", false, []string{"--session-spawning"}},
		{"persisted-on session stays enabled without the flag", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deps, state, args := newClearServeDeps(t)
			stateDir := serveFlagValue(t, args, "--state-dir")
			const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
			seedResumableSession(t, stateDir, sessionID, sessionID)
			meta, err := schema.LoadSessionMeta(stateDir, sessionID)
			if err != nil {
				t.Fatalf("load seeded session: %v", err)
			}
			meta.Config.SessionSpawning = tc.persisted
			saveMeta(t, stateDir, meta)

			args = append(args, "--resume", sessionID)
			args = append(args, tc.extraArgs...)
			if err := serveUntilShutdown(t, deps, state, args, func() {
				read := clearThreadRead(t, state.srv)
				if read.Thread.Evener.SessionSpawning != tc.persisted {
					t.Errorf("resumed thread.Evener.SessionSpawning = %v, want %v", read.Thread.Evener.SessionSpawning, tc.persisted)
				}
			}); err != nil {
				t.Fatalf("resume: %v", err)
			}
			meta, err = schema.LoadSessionMeta(stateDir, sessionID)
			if err != nil {
				t.Fatalf("load resumed session: %v", err)
			}
			if meta.Config.SessionSpawning != tc.persisted {
				t.Fatalf("resumed meta.Config.SessionSpawning = %v, want %v", meta.Config.SessionSpawning, tc.persisted)
			}
		})
	}
}
