package hub

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmdutil"
)

// The hub owns the opening task's sender. It is never a thread/start option.
type sessionStarterKey struct{}

func (o *sessionOperations) spawnSession(ctx context.Context, caller appwire.ManagerView, req appwire.SessionSpawnRequest) (appwire.ThreadStartResponse, error) {
	binding, ok := ctx.Value(sessionBindingContextKey{}).(appwire.SessionBinding)
	if !ok || binding.BindingID == "" || binding.Ref != caller.Ref || binding.InstanceID != caller.InstanceID {
		return appwire.ThreadStartResponse{}, appwire.InvalidRequest("authenticated session binding is required")
	}
	read, err := o.read(ctx, appwire.ThreadReadParams{Ref: binding.Ref, LiveOnly: true}, false)
	if err != nil {
		return appwire.ThreadStartResponse{}, err
	}
	params, err := sessionSpawnParams(binding, read.Thread, req)
	if err != nil {
		return appwire.ThreadStartResponse{}, err
	}
	ctx = context.WithValue(ctx, sessionStarterKey{}, appwire.SessionActorProof{
		CallerRef: binding.Ref,
		Actor:     appwire.SessionActor{Kind: "agent", AgentSessionID: binding.InstanceID},
	})
	return hubThreadStart(ctx, o.cfg, o.sources, params)
}

func sessionSpawnParams(binding appwire.SessionBinding, parent appwire.Thread, req appwire.SessionSpawnRequest) (appwire.ThreadStartParams, error) {
	e := parent.Evener
	if e.Ref != binding.Ref || e.InstanceID != binding.InstanceID {
		return appwire.ThreadStartParams{}, appwire.SessionUnavailable("session instance changed during start")
	}
	if !e.SessionSpawning || e.ParentRef != "" || foreignHarness(e.Harness) {
		return appwire.ThreadStartParams{}, appwire.InvalidRequest("this session cannot start sessions")
	}
	if e.Access == nil || parent.CWD == "" || parent.ModelProvider == "" {
		return appwire.ThreadStartParams{}, appwire.SessionUnavailable("session launch settings unavailable")
	}

	// Start an ordinary session under the caller's restrictions. Leave its
	// spawn permission unset so it resolves the hub default at launch.
	overrides := &appwire.LaunchConfigLayer{Sandbox: e.Access.Sandbox}
	if e.Access.Sandbox != "off" {
		overrides.SandboxNet = &e.Access.Network
	}
	if e.NonInteractive {
		overrides.NonInteractive = new(true)
	}
	if e.DisableMemory {
		overrides.MemoryEnabled = new(false)
	}
	// Scope the creation key to the caller, independent of connection churn.
	key := sha256.Sum256([]byte(binding.Ref + "\x00" + binding.InstanceID + "\x00" + req.ClientMutationID))
	return appwire.ThreadStartParams{
		ClientMutationID: fmt.Sprintf("spawn-%x", key),
		CWD:              parent.CWD,
		Model:            cmdutil.ModelRef{Provider: e.Profile, Model: parent.ModelProvider}.Qualified(),
		ReasoningEffort:  cmp.Or(e.ReasoningEffort, e.DefaultReasoningEffort),
		LaunchOverrides:  overrides,
		Input:            []appwire.InputItem{{Type: "text", Text: req.Task}},
	}, nil
}
