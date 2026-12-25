package agent

import (
	"context"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// TestTurnEndsProcessReachesChildSessions: children are built from the
// parent's own toSnapshot (delegate_runtime describe, subagents' frozen
// descriptor), so the flag has to ride the snapshot to reach them. Its json
// tag alone is inert — SessionConfig persists through ConfigSnapshot, not
// directly. A delegate of a one-shot run dies with the same process, so it
// needs the same answer.
func TestTurnEndsProcessReachesChildSessions(t *testing.T) {
	t.Parallel()
	parent := SessionConfig{TurnEndsProcess: true}
	child := configFromSnapshot(parent.toSnapshot().Clone())
	if !child.TurnEndsProcess {
		t.Error("TurnEndsProcess did not survive the parent->child snapshot: a delegate of a one-shot run would not know its process dies with the turn")
	}
}

// TestRestoreTakesTurnEndsProcessFromTheRestoringProcess: whether the process
// outlives the turn belongs to whoever is restoring the session, not to the
// session on disk. The same session id resumed by one-shot `evener run` dies
// with its turn; resumed by the daemon it does not. So restore REPLACES the
// persisted value rather than inheriting it — otherwise a run-created session
// resumed under serve would treat background jobs as dying with the turn.
func TestRestoreTakesTurnEndsProcessFromTheRestoringProcess(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		persisted bool
		restorer  bool
	}{
		{name: "serve resuming a one-shot session", persisted: true, restorer: false},
		{name: "one-shot resuming a serve session", persisted: false, restorer: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := llm.NewClient()
			client.Register(&fakeAdapter{name: "openai"})
			meta := schema.SessionMeta{
				ID:        "01KTURNENDSPROCESS000000000",
				ProfileID: "openai",
				Model:     "gpt-5.2",
				Config:    schema.ConfigSnapshot{TurnEndsProcess: tt.persisted, NonInteractive: true},
			}
			sess, err := RestoreSessionFromMetaWithConfig(
				client,
				NewOpenAIProfile("gpt-5.2"),
				execenv.NewLocalExecutionEnvironment(t.TempDir()),
				meta,
				RestoreSessionConfig{StateDir: t.TempDir(), TurnEndsProcess: tt.restorer},
			)
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			t.Cleanup(sess.Close)
			if got := sess.cfg.TurnEndsProcess; got != tt.restorer {
				t.Fatalf("restored TurnEndsProcess = %v, want the restoring process's %v (persisted was %v)", got, tt.restorer, tt.persisted)
			}
		})
	}
}

// TestAskResponderAttachedIsLiveOnly: a responder belongs to the process that
// attached it, not to the session. The flag offers ask_user in this process,
// never reaches the snapshot, and leaves the persisted NonInteractive as the
// session set it, so a resumed session is exactly what a plain run saves.
func TestAskResponderAttachedIsLiveOnly(t *testing.T) {
	t.Parallel()
	cfg := SessionConfig{NonInteractive: true, AskResponderAttached: true}
	if cfg.noOneToAsk() {
		t.Error("a session with a responder attached reports nobody to ask")
	}
	snap := cfg.toSnapshot()
	if !snap.NonInteractive {
		t.Error("attaching a responder changed the persisted NonInteractive")
	}
	if configFromSnapshot(snap.Clone()).AskResponderAttached {
		t.Error("AskResponderAttached survived the snapshot; a resume would think a responder is attached")
	}
	if !(&SessionConfig{NonInteractive: true}).noOneToAsk() {
		t.Error("a non-interactive session with no responder reports someone to ask")
	}
}

// TestRestoreKeepsPersistedNonInteractive: restore takes NonInteractive from
// the snapshot whoever restores, so a serve-created interactive session
// resumed once by one-shot `evener run` is still interactive under serve.
func TestRestoreKeepsPersistedNonInteractive(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name      string
		persisted bool
		oneShot   bool
		want      bool
	}{
		{name: "one-shot resuming an interactive session", persisted: false, oneShot: true, want: false},
		{name: "one-shot resuming a non-interactive session", persisted: true, oneShot: true, want: true},
		{name: "serve resuming an interactive session", persisted: false, oneShot: false, want: false},
		{name: "serve resuming a non-interactive session", persisted: true, oneShot: false, want: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client := llm.NewClient()
			client.Register(&fakeAdapter{name: "openai"})
			meta := schema.SessionMeta{
				ID:        "01KONESHOTNONINTERACTIVE000",
				ProfileID: "openai",
				Model:     "gpt-5.2",
				Config:    schema.ConfigSnapshot{NonInteractive: tt.persisted},
			}
			sess, err := RestoreSessionFromMetaWithConfig(
				client,
				NewOpenAIProfile("gpt-5.2"),
				execenv.NewLocalExecutionEnvironment(t.TempDir()),
				meta,
				RestoreSessionConfig{StateDir: t.TempDir(), TurnEndsProcess: tt.oneShot},
			)
			if err != nil {
				t.Fatalf("RestoreSessionFromMetaWithConfig: %v", err)
			}
			t.Cleanup(sess.Close)
			if got := sess.cfg.NonInteractive; got != tt.want {
				t.Fatalf("restored NonInteractive = %v, want %v (persisted %v, one-shot restorer %v)", got, tt.want, tt.persisted, tt.oneShot)
			}
		})
	}
}

// TestFrozenDescriptorTakesTurnEndsProcessFromTheLiveParent pins the third
// path, which the drain-guidance attempt missed: a stable delegate restarted
// from its frozen descriptor. The descriptor's snapshot answers "what was this
// delegate asked to be"; process lifetime belongs to the process now hosting
// it. A descriptor frozen during a one-shot run and restarted under serve must
// not carry true into the daemon, nor false the other way.
func TestFrozenDescriptorTakesTurnEndsProcessFromTheLiveParent(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		frozen bool
		parent bool
	}{
		{name: "one-shot descriptor restarted under serve", frozen: true, parent: false},
		{name: "serve descriptor restarted under one-shot", frozen: false, parent: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			frozenConfig := SessionConfig{TurnEndsProcess: tt.frozen, NonInteractive: true}.toSnapshot()
			parentCfg := SessionConfig{TurnEndsProcess: tt.parent}
			got := subagentConfigFromFrozenDescriptor(frozenConfig, parentCfg)
			if got.TurnEndsProcess != tt.parent {
				t.Fatalf("frozen-descriptor TurnEndsProcess = %v, want the live parent's %v (frozen was %v)", got.TurnEndsProcess, tt.parent, tt.frozen)
			}
			if !got.NonInteractive {
				t.Fatal("frozen-descriptor merge dropped a descriptor-scoped field; the helper must still start from the snapshot")
			}
		})
	}
}

func TestFrozenDescriptorTakesLifetimeContextFromLiveParent(t *testing.T) {
	t.Parallel()
	owner, cancelOwner := context.WithCancel(context.Background())
	got := subagentConfigFromFrozenDescriptor(
		SessionConfig{NonInteractive: true}.toSnapshot(),
		SessionConfig{LifetimeContext: owner},
	)
	if got.LifetimeContext == nil {
		t.Fatal("frozen delegate dropped the live parent's lifetime context")
	}
	cancelOwner()
	select {
	case <-got.LifetimeContext.Done():
	default:
		t.Fatal("frozen delegate lifetime outlived the live parent")
	}
}
