package main

import (
	"net"
	"net/http"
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
		want      bool
	}{
		{"explicit flag cannot enable a persisted-off session", false, []string{"--session-spawning"}, false},
		{"persisted-on session stays enabled without the flag", true, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			const sessionID = "02wMz5Txv1C3Hut0M8GCeB"
			seedResumableSession(t, stateDir, sessionID, sessionID)
			meta, err := schema.LoadSessionMeta(stateDir, sessionID)
			if err != nil {
				t.Fatalf("load seeded session: %v", err)
			}
			meta.Config.SessionSpawning = tc.persisted
			if err := schema.SaveSessionMeta(stateDir, meta); err != nil {
				t.Fatalf("save seeded session: %v", err)
			}

			deps, state, baseArgs := newClearServeDeps(t)
			baseArgs[7] = stateDir
			args := append(append([]string(nil), baseArgs...), "--resume", sessionID)
			args = append(args, tc.extraArgs...)
			deps.serveHTTP = func(*http.Server, net.Listener) error {
				read := clearThreadRead(t, state.srv)
				if read.Thread.Evener.SessionSpawning != tc.want {
					t.Errorf("resumed thread.Evener.SessionSpawning = %v, want %v", read.Thread.Evener.SessionSpawning, tc.want)
				}
				state.srv.shutdown()
				return http.ErrServerClosed
			}
			if err := runServeWithDeps(args, deps); err != nil {
				t.Fatalf("resume: %v", err)
			}
			meta, err = schema.LoadSessionMeta(stateDir, sessionID)
			if err != nil {
				t.Fatalf("load resumed session: %v", err)
			}
			if meta.Config.SessionSpawning != tc.want {
				t.Fatalf("resumed meta.Config.SessionSpawning = %v, want %v", meta.Config.SessionSpawning, tc.want)
			}
		})
	}
}
