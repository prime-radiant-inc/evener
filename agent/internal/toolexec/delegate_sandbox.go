package toolexec

import (
	"errors"
	"fmt"
	"strings"
)

type delegateSandboxErrorClass string

const DelegateSandboxErrorClassInvalidRequest delegateSandboxErrorClass = "invalid_request"

// DelegateSandboxRequestError preserves the model-facing explanation while
// exposing the machine-readable rejection class and fields to in-process
// callers. The structured data is the behavioral contract; Error remains the
// human-facing repair guidance.
type DelegateSandboxRequestError struct {
	Class             delegateSandboxErrorClass
	InvalidParameters []string
	cause             error
}

func NewDelegateSandboxRequestError(cause error, invalidParameters ...string) error {
	return &DelegateSandboxRequestError{
		Class:             DelegateSandboxErrorClassInvalidRequest,
		InvalidParameters: append([]string(nil), invalidParameters...),
		cause:             cause,
	}
}

func (e *DelegateSandboxRequestError) Error() string { return e.cause.Error() }

func (e *DelegateSandboxRequestError) Unwrap() error { return e.cause }

// RejectUnavailableDelegateSandboxControls protects explicit confinement
// requests from generic argument repair. Capability-derived delegate schemas
// omit controls that the current session cannot enforce; because those schemas
// also forbid additional properties, RepairArgs would otherwise classify the
// controls as hallucinated keys and silently delete the requested boundary.
// Inspect schema membership before repair and reject every supplied control the
// schema cannot honor. Other tools, supported controls, and unrelated unknown
// fields retain the generic repair behavior.
func RejectUnavailableDelegateSandboxControls(toolName string, parameters, args map[string]any) error {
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
		return NewDelegateSandboxRequestError(
			errors.New("invalid_request: sandbox_net is not a parameter on this surface; encode network isolation in the sandbox enum (e.g. sandbox=\"read-only+nonet\") and retry"),
			"sandbox",
		)
	}
	return NewDelegateSandboxRequestError(
		fmt.Errorf("invalid_request: delegate sandbox controls unavailable in this session: %s; omit every listed parameter", strings.Join(invalid, ", ")),
		invalid...,
	)
}
