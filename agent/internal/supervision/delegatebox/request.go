// Package delegatebox resolves delegate sandbox requests and persisted floors.
package delegatebox

import (
	"errors"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/sandbox"
)

type ErrorClass string

const InvalidRequest ErrorClass = "invalid_request"

// RequestError preserves the model-facing explanation while
// exposing the machine-readable rejection class and fields to in-process
// callers. The structured data is the behavioral contract; Error remains the
// human-facing repair guidance.
type RequestError struct {
	Class             ErrorClass
	InvalidParameters []string
	cause             error
}

func newRequestError(cause error, invalidParameters ...string) error {
	return &RequestError{
		Class:             InvalidRequest,
		InvalidParameters: append([]string(nil), invalidParameters...),
		cause:             cause,
	}
}

func (e *RequestError) Error() string { return e.cause.Error() }

func (e *RequestError) Unwrap() error { return e.cause }

// RejectUnavailableControls protects explicit confinement
// requests from generic argument repair. Capability-derived delegate schemas
// omit controls that the current session cannot enforce; because those schemas
// also forbid additional properties, RepairArgs would otherwise classify the
// controls as hallucinated keys and silently delete the requested boundary.
// Inspect schema membership before repair and reject every supplied control the
// schema cannot honor. Other tools, supported controls, and unrelated unknown
// fields retain the generic repair behavior.
func RejectUnavailableControls(toolName string, parameters, args map[string]any) error {
	if toolName != "delegate" {
		return nil
	}
	properties, _ := parameters["properties"].(map[string]any)
	// A hub-creation call never launches the ordinary delegate this guard
	// protects, so on the composed Manager delegate — the only schema that
	// declares hub — the hub-branch refusal owns those calls: it names
	// every rejected argument, placeholders included, and the guard must not
	// preempt it with the ordinary surface's availability message. A plain
	// delegate schema declares no hub and has no hub-branch refusal: a hub
	// object a caller sends there is repair's unknown to drop, and the
	// confinement request traveling beside it is exactly what this guard
	// must refuse. A null hub marks an ordinary call on both schemas and
	// keeps the guard.
	if _, hubDeclared := properties["hub"]; hubDeclared {
		if hub, hubCall := args["hub"]; hubCall && hub != nil {
			return nil
		}
	}
	invalid := make([]string, 0, 2)
	// sandbox_net is checked even though the combined-enum schema has no such
	// property: a caller holding the old two-field contract who passes it must
	// be refused, not silently dropped by argument repair — a dropped
	// sandbox_net=false would launch the delegate with network enabled while
	// the caller believes it disabled egress.
	for _, field := range []string{"sandbox", "sandbox_net"} {
		if _, supplied := args[field]; !supplied {
			continue
		}
		if _, supported := properties[field]; supported {
			continue
		}
		invalid = append(invalid, field)
	}
	if len(invalid) == 0 {
		return nil
	}
	if len(invalid) == 1 && invalid[0] == "sandbox_net" {
		return newRequestError(
			errors.New("invalid_request: sandbox_net is not a parameter on this surface; encode network isolation in the sandbox enum (e.g. sandbox=\"read-only+nonet\") and retry"),
			"sandbox",
		)
	}
	return newRequestError(
		fmt.Errorf("invalid_request: delegate sandbox controls unavailable in this session: %s; omit every listed parameter", strings.Join(invalid, ", ")),
		invalid...,
	)
}

// BackendAvailable reports that the host has an OS sandbox
// backend for delegates. A bwrap check that has not answered counts: its boxes
// wait for confirmation before any command runs (sandbox.Wrapper.Confirm), and
// only a definitive "no", at probe time or on a recheck, leaves the host
// without a backend (sandbox.HostFacts.BwrapAvailable).
func BackendAvailable(host sandbox.HostFacts) bool {
	switch host.OS {
	case "linux":
		return host.BwrapAvailable()
	case "darwin":
		return host.SeatbeltAvailable()
	default:
		return false
	}
}

// Resolve turns a delegate's (sandbox, sandbox_net) request
// plus the parent's effective (mode, network) into the policy to enforce, or an
// invalid_request error. It returns (nil, nil) when NEITHER arg is set — the
// inherit path. An explicit sandbox_net WITHOUT a mode inherits the parent's mode
// (a net-only tightening): under a sandboxed parent that yields the parent's mode
// with the requested network; under an unsandboxed (off) parent it is an error,
// because network confinement is meaningless without a sandbox and silently
// dropping the flag would be a surprising no-op. The floor is then applied by
// buildPolicy. Pure, so the whole decision is table-testable.
func Resolve(sandboxMode string, sandboxNet *bool, parentMode sandbox.Mode, parentNet bool) (*sandbox.SandboxPolicy, error) {
	mode := strings.TrimSpace(sandboxMode)
	if mode == "" && sandboxNet == nil {
		return nil, nil
	}
	if mode == "" {
		if parentMode == sandbox.ModeOff {
			return nil, newRequestError(
				errors.New("invalid_request: sandbox_net requires a sandbox mode; your session is not sandboxed, so pass sandbox=... as well"),
				"sandbox", "sandbox_net",
			)
		}
		mode = parentMode.String()
	}
	return buildPolicy(mode, sandboxNet, parentMode, parentNet)
}

// AllowedModes lists, in AllModes order, the sandbox modes a delegate may
// request under a parent in the given mode — those at least as confining as the
// parent on both axes. A separate write block may narrow the schema further.
func AllowedModes(parentMode sandbox.Mode) []string {
	var names []string
	for _, m := range sandbox.AllModes() {
		if m.AtLeastAsConfining(parentMode) {
			names = append(names, m.String())
		}
	}
	return names
}

// buildPolicy validates an explicit per-delegate sandbox request
// against the parent session's effective (mode, network) and returns the policy to
// enforce for the delegate, or an invalid_request error when the request would
// grant MORE access than the parent has — the no-escalation floor (security
// invariant). The mode must be at least as confining as the parent's on both axes;
// the network may be turned off (tighter) but never on. An omitted sandbox_net
// inherits the parent's effective network, so a delegate under a net-off parent
// stays net-off. The parent's effective network is passed by the caller (off/
// unsandboxed parents are net-on, i.e. unrestricted). It is pure so the floor is
// exhaustively table-testable without minting a delegate.
func buildPolicy(sandboxMode string, sandboxNet *bool, parentMode sandbox.Mode, parentNet bool) (*sandbox.SandboxPolicy, error) {
	requested, err := sandbox.ParseMode(sandboxMode)
	if err != nil {
		return nil, newRequestError(fmt.Errorf("invalid_request: %w", err), "sandbox")
	}
	// The modes are a PARTIAL order (read-only and restricted are incomparable), so a
	// refusal must not read as "looser" — a read-only parent refusing a restricted
	// child is really a WRITE-axis mismatch, not "restricted grants more access".
	// Name the confinement failure and list the recoverable set, mirroring the
	// delegation-allowance error's "valid grants" house style.
	if !requested.AtLeastAsConfining(parentMode) {
		return nil, newRequestError(
			fmt.Errorf("invalid_request: sandbox %q allows access on an axis your %s sandbox forbids (it is not at least as confining on both reads and writes); modes allowed under your %s sandbox: %s", requested, parentMode, parentMode, strings.Join(AllowedModes(parentMode), ", ")),
			"sandbox",
		)
	}
	// off applies NO network confinement — Resolve hard-codes net on for ModeOff and
	// EnableSandbox treats a non-enforced policy as a no-op — so an explicit
	// sandbox_net alongside sandbox="off" would silently run with full network while
	// the caller believes egress is off. Refuse the contradiction (BEFORE the
	// inherit short-circuit below) rather than drop the flag.
	if requested == sandbox.ModeOff && sandboxNet != nil {
		return nil, newRequestError(
			errors.New(`invalid_request: sandbox="off" applies no network confinement, so a +nonet request alongside it has nothing to disable; pass a non-off sandbox mode with the +nonet suffix or drop the suffix`),
			"sandbox", "sandbox_net",
		)
	}
	// An explicit sandbox="off" that passes the floor (only under an off parent) is
	// exactly the inherit path: returning nil lets createDelegate skip the clone +
	// EnableSandbox(off) round-trip and just inherit the (off) parent env.
	if requested == sandbox.ModeOff {
		return nil, nil
	}
	net := parentNet
	if sandboxNet != nil {
		net = *sandboxNet
	}
	if net && !parentNet {
		return nil, newRequestError(
			errors.New("invalid_request: requesting network on grants more network access than your own sandbox (network off); a delegate cannot be less restricted than you; drop the +nonet suffix"),
			"sandbox_net",
		)
	}
	// The floor compares MODE and NETWORK only, and the returned policy carries only
	// those two axes — deliberately. SandboxPolicy also has denylist deltas
	// (DenylistAdd/DenylistRemove) and extra roots (ExtraRead/WritableRoots), but NO
	// production path originates a non-empty value for them today: they are only ever
	// round-tripped through snapshots (Snapshot and
	// PolicyFromSnapshot), and both origination surfaces — the CLI
	// (sandbox.ResolveNamed) and the launch-config path — are mode+net only. So a
	// same-mode delegate cannot be looser on those axes than its parent: parity holds
	// trivially because the parent's values are empty too.
	//
	// IF a config surface for those axes is ever added (e.g. a launch-config
	// `denylist_add`, or per-session extra read roots), THIS FLOOR MUST BE EXTENDED to
	// carry the parent's TIGHTENING axes (DenylistAdd, and the read/write root
	// scoping) into the child's policy — otherwise a same-mode delegate could read a
	// path its parent masks (a DenylistRemove or an ExtraReadRoot the parent lacks),
	// re-opening the escalation this floor exists to prevent. Do not add speculative
	// propagation now; add it WITH the surface that first needs it.
	return &sandbox.SandboxPolicy{Mode: requested, Network: &net}, nil
}

// FallbackHint closes the host-capability repair loop in the
// first rejection. When no backend can enforce a requested sandbox and the
// caller also supplied sandbox_net, the only enforceable fallback is
// sandbox="off" with sandbox_net omitted. The explicit value is never dropped;
// this only makes the rejection actionable before a retry.
func FallbackHint(network *bool, err error, probe func() sandbox.HostFacts) error {
	if err == nil || network == nil || BackendAvailable(probe()) {
		return err
	}
	if _, ok := errors.AsType[*sandbox.RefusalError](err); !ok {
		return err
	}
	return newRequestError(
		fmt.Errorf(`%w; change sandbox to "off" and omit sandbox_net`, err),
		"sandbox", "sandbox_net",
	)
}
