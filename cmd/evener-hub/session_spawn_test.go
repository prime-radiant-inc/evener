package hub

import (
	"context"
	"errors"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/launchconfig"
)

func TestSessionSpawnRequiresBoundCaller(t *testing.T) {
	caller := appwire.ManagerView{Ref: "local:parent", InstanceID: "first", Manager: true}
	req := appwire.SessionOperationRequest{Spawn: &appwire.SessionSpawnRequest{Task: "read the release notes", ClientMutationID: "call-1"}}
	if err := req.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, ctx := range []context.Context{
		t.Context(),
		context.WithValue(t.Context(), sessionBindingContextKey{}, appwire.SessionBinding{Ref: caller.Ref, InstanceID: "replaced", BindingID: "bound"}),
	} {
		_, err := (&sessionOperations{}).Invoke(ctx, caller, req)
		var wire appwire.WireError
		if !errors.As(err, &wire) || wire.Code != appwire.CodeInvalidRequest {
			t.Fatalf("unbound spawn: %v", err)
		}
	}
}

func TestSessionSpawnRequiresLiveGrant(t *testing.T) {
	binding := appwire.SessionBinding{Ref: "local:parent", InstanceID: "first", BindingID: "bound"}
	req := appwire.SessionSpawnRequest{Task: "read the release notes", ClientMutationID: "call-1"}
	for _, tc := range []struct {
		name   string
		change func(*appwire.EvenerThread)
	}{
		{"disabled", func(e *appwire.EvenerThread) { e.SessionSpawning = false }},
		{"manager without grant", func(e *appwire.EvenerThread) { e.Manager, e.SessionSpawning = true, false }},
		{"different session", func(e *appwire.EvenerThread) { e.Ref = "local:other" }},
		{"replaced", func(e *appwire.EvenerThread) { e.InstanceID = "second" }},
		{"delegate", func(e *appwire.EvenerThread) { e.ParentRef = "local:owner" }},
		{"foreign harness", func(e *appwire.EvenerThread) { e.Harness = "pi" }},
		{"unknown access", func(e *appwire.EvenerThread) { e.Access = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := appwire.Thread{CWD: t.TempDir(), ModelProvider: "example/model", Evener: appwire.EvenerThread{
				Ref: binding.Ref, InstanceID: binding.InstanceID, SessionSpawning: true, Access: appwire.SessionAccess("off", nil),
			}}
			tc.change(&parent.Evener)
			if _, err := sessionSpawnParams(binding, parent, req); err == nil {
				t.Fatal("start permitted")
			}
		})
	}
}

func sessionSpawnStarter(t *testing.T) (context.Context, appwire.SessionBinding) {
	binding := appwire.SessionBinding{Ref: "local:parent", InstanceID: "first", BindingID: "bound"}
	ctx := context.WithValue(t.Context(), sessionStarterKey{}, appwire.SessionActorProof{
		CallerRef: binding.Ref,
		Actor:     appwire.SessionActor{Kind: "agent", AgentSessionID: binding.InstanceID},
	})
	return ctx, binding
}

func TestSessionSpawnSandbox(t *testing.T) {
	ctx, binding := sessionSpawnStarter(t)
	req := appwire.SessionSpawnRequest{Task: "read the release notes", ClientMutationID: "call-1"}
	for _, tc := range []struct {
		name, parent, host string
		parentNet, hostNet *bool
		want               string
		wantNet            bool
	}{
		{"host tightened", "off", "read-only", nil, nil, "read-only", true},
		{"parent stricter, host offline", "read-only", "workspace-write", nil, new(false), "read-only", false},
		{"host stricter, parent offline", "workspace-write", "restricted", new(false), new(true), "restricted", false},
		{"incomparable", "restricted", "read-only", nil, nil, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := appwire.Thread{CWD: t.TempDir(), ModelProvider: "gpt-5", Evener: appwire.EvenerThread{
				Ref: binding.Ref, InstanceID: binding.InstanceID, SessionSpawning: true, Profile: "openai",
				Access: appwire.SessionAccess(tc.parent, tc.parentNet),
			}}
			params, err := sessionSpawnParams(binding, parent, req)
			if err != nil {
				t.Fatal(err)
			}
			cfg := hubcore.WebConfig{LaunchConfigRoot: t.TempDir(), Spawner: &fakeRPCSpawner{}}
			paths, err := launchconfig.PathsFor(cfg.LaunchConfigRoot, parent.CWD)
			if err != nil {
				t.Fatal(err)
			}
			if err := launchconfig.SaveLayer(paths.Global, launchconfig.Layer{Sandbox: tc.host, SandboxNet: tc.hostNet}); err != nil {
				t.Fatal(err)
			}
			plan, err := prepareLocalSpawn(ctx, cfg, params)
			if tc.want == "" {
				wire, _ := wireErrorData(t, err)
				if wire.Code != appwire.CodeInvalidParams {
					t.Fatalf("refusal code = %d, want %d", wire.Code, appwire.CodeInvalidParams)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			eff := plan.resolved.Effective
			if got := appwire.SessionAccess(eff.Sandbox, eff.SandboxNet); got.Sandbox != tc.want || got.Network != tc.wantNet {
				t.Fatalf("child access = %+v, want sandbox %q, network %t", got, tc.want, tc.wantNet)
			}
		})
	}
}

func TestSessionSpawnIndependentTask(t *testing.T) {
	binding := appwire.SessionBinding{Ref: "local:parent", InstanceID: "first", BindingID: "bound"}
	parent := appwire.Thread{CWD: t.TempDir(), ModelProvider: "example/model", Evener: appwire.EvenerThread{
		Ref: binding.Ref, InstanceID: binding.InstanceID, SessionSpawning: true, Manager: true,
		Access: appwire.SessionAccess("read-only", new(false)), NonInteractive: true, DisableMemory: true,
		ReasoningEffort: "high", Profile: "provider",
	}}
	req := appwire.SessionSpawnRequest{Task: "read the release notes", ClientMutationID: "call-1"}
	start := func() appwire.ThreadStartParams {
		t.Helper()
		p, err := sessionSpawnParams(binding, parent, req)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	p := start()
	if p.Manager || p.Source != "" || p.Harness != "" || p.CWD != parent.CWD || p.Model != "provider/example/model" || p.Profile != "" || p.ReasoningEffort != "high" || len(p.Input) != 1 || p.Input[0].Type != "text" || p.Input[0].Text != req.Task {
		t.Fatalf("unexpected child: %+v", p)
	}
	o := p.LaunchOverrides
	if o == nil || o.SessionSpawning != nil || o.Sandbox != "read-only" || o.SandboxNet == nil || *o.SandboxNet || o.MemoryEnabled == nil || *o.MemoryEnabled || o.NonInteractive == nil || !*o.NonInteractive {
		t.Fatalf("child overrides: %+v", o)
	}
	parent.Evener.Manager = false
	binding.BindingID = "reconnected"
	if p.ClientMutationID == "" || p.ClientMutationID == req.ClientMutationID || start().ClientMutationID != p.ClientMutationID {
		t.Fatal("creation key not stable across reconnect")
	}
	binding.Ref, parent.Evener.Ref = "local:other", "local:other"
	if start().ClientMutationID == p.ClientMutationID {
		t.Fatal("sessions share creation key")
	}
}
