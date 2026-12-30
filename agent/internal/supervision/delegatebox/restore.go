package delegatebox

import (
	"errors"
	"fmt"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/sandbox"
)

// Restore validates and, for a legacy descriptor with no
// sandbox snapshot, derives every mandatory parent/role floor before any cold
// runtime is constructed. The descriptor's structured tool ceiling is
// authoritative; role prose is deliberately irrelevant. Persisted write-capable
// policies fail closed instead of being silently rewritten.
func Restore(descriptor *delegatestore.Descriptor, currentEnv func() execenv.ExecutionEnvironment, probe func() sandbox.HostFacts, fileTools func() bool) (*sandbox.SandboxPolicy, error) {
	if descriptor == nil {
		return nil, errors.New("invalid_request: committed delegate descriptor is unavailable")
	}
	policy := PolicyFromSnapshot(descriptor.Sandbox)
	if descriptor.Sandbox != nil && policy == nil {
		return nil, fmt.Errorf("invalid_request: committed delegate sandbox mode %q is invalid", descriptor.Sandbox.Mode)
	}
	// No spawn ever PERSISTS an off box: a snapshot of one records nothing, and the
	// degraded read-only box is re-derived against the host each restore rather than
	// replayed. A committed "off" carrying a write block is therefore a corrupt or
	// hand-edited descriptor asking to be trusted as write-blocked on the strength of
	// a flag no code path wrote. Refuse it rather than admit a runtime whose claimed
	// boundary nothing derived.
	if policy != nil && policy.Mode == sandbox.ModeOff && policy.WriteBlocked {
		return nil, errors.New(`invalid_request: committed delegate sandbox records mode "off" with a write block, which no spawn produces`)
	}
	readOnlyScope := ReadOnlyScope(false, descriptor.ToolNameCeiling)
	parent := Parent(currentEnv())
	if policy == nil && readOnlyScope {
		var err error
		policy, err = Parent(currentEnv()).ReadOnly(probe, fileTools)
		if err != nil {
			return nil, fmt.Errorf("read-only delegate sandbox: %w", err)
		}
	}
	// Paired with Parent: whatever reported the write block
	// is what the child inherits, so this reads the same predicate. Requiring an OS
	// sandbox here would make every child of a DEGRADED parent fail to restore, the
	// moment that parent started reporting the block it really enforces.
	if policy == nil && parent.WriteBlocked {
		local, ok := currentEnv().(*execenv.LocalExecutionEnvironment)
		if !ok || local.Sandbox == nil || !local.Sandbox.FileToolConfined() {
			return nil, errors.New("invalid_request: current parent write-blocked sandbox is unavailable during delegate restore")
		}
		inherited := local.Sandbox.Inputs()
		policy = &inherited
	}
	// A derived floor with an OS box to record backfills the descriptor. The
	// degraded read-only box records nothing — it is off, so there is no mode to
	// persist and no resume to re-apply it to — and the descriptor keeps the empty
	// snapshot the create path wrote, which is exactly what re-derives this same
	// floor against the host the next resume actually runs on.
	if snapshot := Snapshot(policy); snapshot != nil && descriptor.Sandbox == nil {
		descriptor.Sandbox = snapshot
		descriptor.Config.Sandbox = snapshot.Mode
		descriptor.Config.SandboxNet = nil
		if snapshot.Network != nil {
			network := *snapshot.Network
			descriptor.Config.SandboxNet = &network
		}
	}
	if readOnlyScope && !blocksPersistentWrites(policy) {
		return nil, fmt.Errorf("invalid_request: committed sandbox %q permits persistent workspace writes for a delegate whose structured tool scope requires a write-blocked sandbox", policy.Mode)
	}
	if parent.WriteBlocked && !blocksPersistentWrites(policy) {
		return nil, fmt.Errorf("invalid_request: committed sandbox %q permits persistent workspace writes that the current parent sandbox forbids", policy.Mode)
	}
	if policy == nil {
		return nil, nil
	}
	if !policy.Mode.AtLeastAsConfining(parent.Mode) {
		return nil, fmt.Errorf("invalid_request: committed sandbox %q is not at least as confining as the current parent sandbox %q", policy.Mode, parent.Mode)
	}
	network := true
	if policy.Network != nil {
		network = *policy.Network
	}
	if network && !parent.Network {
		return nil, errors.New("invalid_request: committed delegate sandbox grants network access that the current parent sandbox forbids")
	}
	return policy, nil
}

// SnapshotFromEnv captures the durable sandbox policy INPUTS from a
// (possibly re-rooted) execution environment, mirroring how localEnvPolicyName
// captures the env var policy. It returns nil for an unsandboxed env (off, a nil
// policy, or a non-local env), so an off delegate's descriptor stays byte-
// identical to today. The captured value is the lane-INDEPENDENT policy request
// (mode/net/denylist-deltas/extra-roots), so a resumed delegate re-resolves it
// against its own lane rather than replaying a parent's worktree-anchored roots.
func SnapshotFromEnv(env execenv.ExecutionEnvironment) *delegatestore.SandboxSnapshot {
	le, ok := env.(*execenv.LocalExecutionEnvironment)
	if !ok || le.Sandbox == nil || !le.Sandbox.Enforced() {
		return nil
	}
	inputs := le.Sandbox.Inputs()
	return Snapshot(&inputs)
}

// Snapshot converts a live SandboxPolicy request into its durable
// snapshot, decoupling the persisted schema from the live type. An off request
// persists nothing.
func Snapshot(policy *sandbox.SandboxPolicy) *delegatestore.SandboxSnapshot {
	if policy == nil || policy.Mode == sandbox.ModeOff {
		return nil
	}
	result := &delegatestore.SandboxSnapshot{
		Mode:               policy.Mode.String(),
		WriteBlocked:       policy.WriteBlocked,
		DenylistAdd:        append([]string(nil), policy.DenylistAdd...),
		DenylistRemove:     append([]string(nil), policy.DenylistRemove...),
		ExtraWritableRoots: append([]string(nil), policy.ExtraWritableRoots...),
		ExtraReadRoots:     append([]string(nil), policy.ExtraReadRoots...),
	}
	if policy.Network != nil {
		network := *policy.Network
		result.Network = &network
	}
	return result
}

// PolicyFromSnapshot returns detached policy inputs, or nil for a missing or invalid snapshot.
func PolicyFromSnapshot(snapshot *delegatestore.SandboxSnapshot) *sandbox.SandboxPolicy {
	if snapshot == nil {
		return nil
	}
	mode, err := sandbox.ParseMode(snapshot.Mode)
	if err != nil {
		return nil
	}
	policy := &sandbox.SandboxPolicy{
		Mode:               mode,
		WriteBlocked:       snapshot.WriteBlocked,
		DenylistAdd:        append([]string(nil), snapshot.DenylistAdd...),
		DenylistRemove:     append([]string(nil), snapshot.DenylistRemove...),
		ExtraWritableRoots: append([]string(nil), snapshot.ExtraWritableRoots...),
		ExtraReadRoots:     append([]string(nil), snapshot.ExtraReadRoots...),
	}
	if snapshot.Network != nil {
		network := *snapshot.Network
		policy.Network = &network
	}
	return policy
}
