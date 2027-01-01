package agent

import (
	"context"
	"time"

	"primeradiant.com/evener/agent/internal/naming"
	"primeradiant.com/evener/agent/internal/retirement"
)

// RetirementClock exposes the existing injectable clock boundary to daemon
// callers.
type RetirementClock = retirement.Clock

// RetirementTimer exposes the existing injectable timer boundary to daemon
// callers.
type RetirementTimer = retirement.Timer

// RetirementTicker exposes the existing injectable ticker boundary to daemon
// callers.
type RetirementTicker = retirement.Ticker

// ErrRetirementUnavailable means the process admission fence is closed.
var ErrRetirementUnavailable = retirement.ErrUnavailable

// RetirementBlocker identifies an obligation that prevents retirement.
type RetirementBlocker = retirement.Blocker

// RetirementSnapshot describes process retirement, not conversation state.
type RetirementSnapshot = retirement.Snapshot

// RetirementAttempt records why an automatic retirement attempt did not
// retire the process.
type RetirementAttempt = retirement.Attempt

// RetirementController owns the process admission fence.
type RetirementController = retirement.Controller[*Session, *delegateTreeController, *RetirementPreparation]

// RetirementClaim is an identity-bound preparing fence owned by its controller.
type RetirementClaim = retirement.Claim[*Session, *delegateTreeController]

var retirementHooks = retirement.Hooks[*Session, *delegateTreeController, *RetirementPreparation]{
	NamingTimeout: naming.Timeout,
	AttachRoot: func(root *Session, c *RetirementController) bool {
		return root.retirementController.CompareAndSwap(nil, c) || root.retirementController.Load() == c
	},
	Tree: func(root *Session) *delegateTreeController {
		return root.delegateController
	},
	NonBlockingEvidence: func(root *Session, includeNaming bool) []RetirementBlocker {
		return root.retirementNonBlockingEvidenceWithNaming(includeNaming)
	},
	TreeNonBlockingEvidence: func(tree *delegateTreeController, includeNaming bool) []RetirementBlocker {
		return tree.retirementNonBlockingEvidenceRead(includeNaming)
	},
	Evidence: func(root *Session) ([]RetirementBlocker, error) {
		return root.retirementEvidence()
	},
	SetTreeFence: func(tree *delegateTreeController, claim *RetirementClaim) error {
		return tree.setRetirementFence(claim)
	},
	TreeEvidence: func(tree *delegateTreeController) ([]RetirementBlocker, error) {
		blockers, _, err := tree.retirementEvidence()
		return blockers, err
	},
	ClearTreeFence: func(tree *delegateTreeController, claim *RetirementClaim) {
		tree.clearRetirementFence(claim)
	},
	WakeRunnableInput: func(root *Session) {
		root.wakeRunnableInputAfterResidency()
	},
	Prepare: func(ctx context.Context, claim *RetirementClaim, root *Session, generation uint64, tree *delegateTreeController, recheck func() bool) (*RetirementPreparation, error) {
		return prepareRetirement(ctx, claim, root, generation, tree, recheck)
	},
}

// NewRetirementController constructs a dormant process admission controller.
func NewRetirementController(timeout time.Duration, clk RetirementClock) (*RetirementController, error) {
	return retirement.NewController(timeout, clk, retirementHooks)
}

// RealRetirementClock returns the production wall clock for daemon callers
// (cmd/evener serve) that cannot import the agent-internal clock package.
func RealRetirementClock() RetirementClock { return retirement.RealClock() }
