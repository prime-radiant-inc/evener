package delegatebox

import (
	"errors"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
)

// Floor holds the parent restrictions that a delegate must preserve. A
// restricted read-only role keeps narrow reads while blocking writes separately.
type Floor struct {
	Mode         sandbox.Mode
	Network      bool
	WriteBlocked bool
}

// Parent checks FileToolConfined because a degraded parent still denies file
// writes even though it has no OS sandbox and its mode is off.
func Parent(env execenv.ExecutionEnvironment) Floor {
	if le, ok := env.(*execenv.LocalExecutionEnvironment); ok && le.Sandbox != nil && le.Sandbox.FileToolConfined() {
		return Floor{Mode: le.Sandbox.Mode, Network: le.Sandbox.Network, WriteBlocked: le.Sandbox.WriteBlocked}
	}
	return Floor{Mode: sandbox.ModeOff, Network: true}
}

// ResolveForLaunch keeps the delegate's own box in the repository and
// workspace its parent's was chosen for.
func ResolveForLaunch(local *execenv.LocalExecutionEnvironment, policy sandbox.SandboxPolicy, host sandbox.HostFacts) (sandbox.ResolvedPolicy, error) {
	resolved, err := sandbox.Resolve(policy, host, local.WorkingDirectory())
	if err != nil {
		return resolved, err
	}
	return local.Sandbox.AcceptDerived(resolved)
}

// ReadOnly returns the box for a structured read-only delegate
// scope. A restricted parent already has a narrower read surface than
// ModeReadOnly, so the two modes are incomparable; in that case the child keeps
// ModeRestricted and removes every persistent write root instead of widening its
// reads. The ordinary off/workspace-write/read-only parent cases can safely
// tighten to ModeReadOnly.
//
// Where no backend can enforce ModeReadOnly the scope DEGRADES to write-blocked
// off rather than refusing: choosing a read-only agent type is not a request for
// an OS sandbox, and coupling the two made every explorer delegate fail outright
// on an ordinary unprivileged container — the model usually abandoned delegation
// rather than retrying. The degraded box removes every file-tool write root and
// masks the credential denylist, both of which the advisory scope that let a
// delegate delete its parent's deliverable had neither of; only the shell is left
// unconfined. It is not a pure superset of that scope: the file-tool layer also
// refuses to traverse a symlinked directory, which a plain-off delegate could, so
// the delegate's prompt says so. Both the delegate and its parent are told what
// holds and what does not. A caller that EXPLICITLY asks for sandbox="read-only"
// gets no such degrade — see resolveReadOnly.
func (parent Floor) ReadOnly(probe func() sandbox.HostFacts, fileTools func() bool) (*sandbox.SandboxPolicy, error) {
	if parent.Mode == sandbox.ModeRestricted {
		return &sandbox.SandboxPolicy{
			Mode:         sandbox.ModeRestricted,
			WriteBlocked: true,
			Network:      &parent.Network,
		}, nil
	}
	// Checked AFTER the restricted-parent case: an enforced parent proves the host
	// has a working backend, and inheriting its narrower box is never the degrade.
	// The degrade needs a file-tool layer that can actually hold the boundary, so a
	// host with neither an OS backend nor file-tool enforcement keeps the refusal
	// rather than handing back a delegate whose file tools all fail closed. Only an
	// unsandboxed parent degrades: the degraded scope's shell is unconfined, which
	// is wider than any box a sandboxed parent runs in, so a sandboxed parent's
	// delegate keeps the read-only request and refuses if it cannot be enforced.
	host := probe()
	if parent.Mode == sandbox.ModeOff && !BackendAvailable(host) && sandbox.FileToolEnforceable(host) && fileTools() {
		return &sandbox.SandboxPolicy{Mode: sandbox.ModeOff, WriteBlocked: true}, nil
	}
	return Resolve(sandbox.ModeReadOnly.String(), nil, parent.Mode, parent.Network)
}

// ReadOnlyScope reports whether an explicitly tool-scoped agent
// lacks direct workspace mutation capability. Shell is intentionally not in
// this list: the bundled explorer/reviewer/verifier roles need shell for
// inspection, but a shell is still a write-capable process unless the child's
// execution environment supplies a kernel boundary. The boundary is therefore
// derived from the structured tool scope, never from role prose.
func ReadOnlyScope(allTools bool, allowed []string) bool {
	if allTools || len(allowed) == 0 {
		return false
	}
	for _, name := range allowed {
		switch name {
		case "write_file", "edit_file", "apply_patch", "manage_worktree":
			return false
		}
	}
	return true
}

// RoleCapabilityTags returns the fixed capability tags for a delegate role's
// canonical tool ceiling, in the summary's display order, and the custom tool
// names outside coreToolNames in ceiling order. An empty ceiling yields no
// tags, and an empty coreToolNames set tracks no custom names. The caller maps
// custom names to provider-visible names and appends them after these tags.
func RoleCapabilityTags(canonical []string, coreToolNames map[string]bool, parentReadOnly bool) (tags, custom []string) {
	if len(canonical) == 0 {
		return nil, nil
	}
	var hasDelegate, hasDoctor, hasWebFetch, hasWorktrees, hasNotes bool
	trackCustom := len(coreToolNames) > 0
	for _, tn := range canonical {
		switch tn {
		case "delegate":
			hasDelegate = true
		case "doctor_evener":
			hasDoctor = true
		case "web_fetch":
			hasWebFetch = true
		case "manage_worktree":
			hasWorktrees = true
		case "notes_agent_set", "notes_read":
			hasNotes = true
		}
		if trackCustom && !coreToolNames[tn] {
			custom = append(custom, tn)
		}
	}
	tags = make([]string, 0, 6)
	if parentReadOnly || ReadOnlyScope(false, canonical) {
		tags = append(tags, "read-only")
	} else {
		tags = append(tags, "read/write")
	}
	if hasDelegate {
		tags = append(tags, "delegate")
	}
	if hasDoctor {
		tags = append(tags, "doctor_evener")
	}
	if hasWebFetch {
		tags = append(tags, "web_fetch")
	}
	if hasWorktrees {
		tags = append(tags, "worktrees")
	}
	if hasNotes {
		tags = append(tags, "notes")
	}
	return tags, custom
}

// Requested resolves the sandbox policy a delegate create asks
// for: a read-only tool scope derives its own, an explicit request is
// narrowed against the parent's, and no request leaves the policy to the
// descriptor's defaults (nil).
func Requested(mode string, network *bool, toolNameCeiling []string, currentEnv func() execenv.ExecutionEnvironment, probe func() sandbox.HostFacts, fileTools func() bool) (*sandbox.SandboxPolicy, error) {
	mode = strings.TrimSpace(mode)
	if network != nil && mode == "" && !BackendAvailable(probe()) {
		return nil, newRequestError(
			errors.New("invalid_request: sandbox cannot be enforced on this host because no sandbox backend is available; omit the sandbox parameter"),
			"sandbox",
		)
	}
	if ReadOnlyScope(false, toolNameCeiling) {
		parent := Parent(currentEnv())
		floor, err := Parent(currentEnv()).ReadOnly(probe, fileTools)
		if err != nil {
			return nil, err
		}
		return parent.resolveReadOnly(mode, network, floor)
	}
	if mode == "" && network == nil {
		return nil, nil
	}
	parent := Parent(currentEnv())
	requested, err := Resolve(mode, network, parent.Mode, parent.Network)
	if err != nil {
		return nil, err
	}
	return Parent(currentEnv()).applyWriteBlocked(mode, requested)
}

// resolveReadOnly applies the structured read-only role's
// write-confinement floor to the caller's explicit per-delegate request. A
// mode that grants persistent writes is not silently tightened: explicit
// sandbox requests are part of the caller-visible contract, so an incompatible
// request is refused. A net-only request is compatible because it changes only
// the network axis; apply it to the role floor rather than the parent's
// potentially write-capable mode.
func (parent Floor) resolveReadOnly(sandboxMode string, sandboxNet *bool, floor *sandbox.SandboxPolicy) (*sandbox.SandboxPolicy, error) {
	if strings.TrimSpace(sandboxMode) == "" {
		if sandboxNet == nil {
			return floor, nil
		}
		requested, err := buildPolicy(floor.Mode.String(), sandboxNet, parent.Mode, parent.Network)
		if err != nil {
			return nil, err
		}
		requested.WriteBlocked = floor.WriteBlocked
		return requested, nil
	}
	requested, err := Resolve(sandboxMode, sandboxNet, parent.Mode, parent.Network)
	if err != nil {
		return nil, err
	}
	if !blocksPersistentWrites(requested) {
		return nil, fmt.Errorf("invalid_request: sandbox %q permits persistent workspace writes, but this delegate's structured tool scope requires a write-blocked sandbox; use sandbox=%q or omit the sandbox arguments", strings.TrimSpace(sandboxMode), sandbox.ModeReadOnly)
	}
	return requested, nil
}

// blocksPersistentWrites reports whether a policy removes every
// persistent workspace write from the delegate's FILE TOOLS. ModeOff alone does
// not — it is the inherit/unconfined request — but off WITH WriteBlocked does:
// that is the degraded read-only box, whose file-tool layer denies exactly the
// writes an enforced read-only box denies.
func blocksPersistentWrites(policy *sandbox.SandboxPolicy) bool {
	if policy == nil {
		return false
	}
	return policy.Mode == sandbox.ModeReadOnly || policy.WriteBlocked
}

// applyWriteBlocked prevents an explicitly sandboxed child from
// dropping a parent's delegate-only WriteBlocked axis. A net-only request does
// not ask to change filesystem policy, so it inherits the write block; an
// explicit write-capable mode is contradictory and fails before admission.
func (parent Floor) applyWriteBlocked(sandboxMode string, policy *sandbox.SandboxPolicy) (*sandbox.SandboxPolicy, error) {
	if !parent.WriteBlocked {
		return policy, nil
	}
	if strings.TrimSpace(sandboxMode) == "" {
		if policy == nil {
			return nil, errors.New("invalid_request: sandbox_net could not preserve the parent's write-blocked sandbox")
		}
		policy.WriteBlocked = true
		return policy, nil
	}
	if !blocksPersistentWrites(policy) {
		return nil, fmt.Errorf("invalid_request: sandbox %q permits persistent workspace writes that the parent sandbox forbids", strings.TrimSpace(sandboxMode))
	}
	return policy, nil
}

// ModeAllowed applies the same explicit-request validation used by
// Requested, including the separate parent WriteBlocked floor. Keeping the
// schema predicate on that path prevents it from advertising a mode that create
// will reject after provider validation.
func (parent Floor) ModeAllowed(mode sandbox.Mode) bool {
	policy, err := buildPolicy(mode.String(), nil, parent.Mode, parent.Network)
	if err != nil {
		return false
	}
	_, err = parent.applyWriteBlocked(mode.String(), policy)
	return err == nil
}
