package main

import (
	"context"
	"sync"

	"primeradiant.com/evener/agent"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener/internal/rvreg"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/appserver"
	"primeradiant.com/evener/rendezvous"
	"primeradiant.com/evener/server"
)

// ACP roots never clear into a new identity. The registration and the vendor
// binding belong to this worker until its store closes.
func (w *acpWorker) installRetirement(srv *server.Server, registration *rvreg.Registration, cancel context.CancelFunc, confirmArchive func(context.Context, string, string) bool) (func(), error) {
	c := w.retirement.Load()
	var root *agent.Session
	if w.fullHost != nil {
		root = w.fullHost.session
	}
	// A short configured timeout is not consent to lose a vendor conversation.
	// Publish the archive decision and deadline together. Once a claim enters
	// preparation Retarget refuses writes, but the Hub can still save an unarchive.
	var policy sync.Mutex
	archived := false
	evidence := func() []agent.RetirementBlocker {
		policy.Lock()
		allowLoss := archived
		policy.Unlock()
		if category := w.retirementBlocker(allowLoss); category != "" {
			return []agent.RetirementBlocker{{SessionID: w.id, Category: category}}
		}
		return nil
	}
	if err := c.AttachExternalRoot(root, evidence); err != nil {
		return nil, err
	}
	installRetirementAdmission(srv, c, func() string { return w.id })
	status := func() appwire.DaemonLifecycle {
		snap := c.Snapshot()
		if snap.Phase == "resident" && len(snap.Blockers) == 0 {
			snap.Blockers = evidence()
		}
		return server.DaemonLifecycleFromSnapshot(snap)
	}
	retire := func(ctx context.Context, claim *agent.RetirementClaim) error {
		// The claim fences new work. Check whether releasing this root or a
		// child actually depends on permission to lose a live conversation.
		if w.retirementBlocker(false) != "" {
			entry, ok := registration.Entry()
			if !ok || !confirmArchive(ctx, envvars.EVENERHubStateRoot.Getenv(), rendezvous.OwnershipFingerprint(entry)) {
				_ = c.Abort(claim, "prepare_failed")
				return appwire.Unavailable("cannot confirm that the session is still archived")
			}
		}
		if err := c.Commit(claim); err != nil {
			_ = c.Abort(claim, "prepare_failed")
			return err
		}
		// Use the signal teardown path. Explicit shutdown permanently closes
		// delegated conversations, whereas retirement must preserve their journals.
		w.shuttingDown.Store(true)
		drain, stop := context.WithTimeout(w.ctx, retirementReaderDrainBudget)
		if err := c.DrainReaders(drain); err != nil {
			serveLogf(w.serveDiag, w.id, "ACP retirement reader drain: %v", err)
		}
		stop()
		if !appserver.AfterResponseWritten(ctx, cancel) {
			cancel()
		}
		return nil
	}
	srv.SetDaemonLifecycle(status, func(ctx context.Context, p appwire.DaemonRetireParams) (appwire.DaemonRetireResponse, error) {
		if err := requireExactOwnership(registration, p.Identity.Generation); err != nil {
			return appwire.DaemonRetireResponse{}, err
		}
		claim, snap, err := c.TryManualClaim(ctx)
		if claim == nil {
			return appwire.DaemonRetireResponse{Lifecycle: server.DaemonLifecycleFromSnapshot(snap)}, err
		}
		err = retire(ctx, claim)
		return appwire.DaemonRetireResponse{Accepted: err == nil, Lifecycle: status()}, err
	})
	srv.SetDaemonIdleTimeoutSet(func(_ context.Context, p appwire.DaemonIdleTimeoutSetParams) (appwire.DaemonIdleTimeoutSetResponse, error) {
		if err := requireExactOwnership(registration, p.Identity.Generation); err != nil {
			return appwire.DaemonIdleTimeoutSetResponse{}, err
		}
		timeout, err := daemonIdleDuration(p.TimeoutMillis)
		if err != nil {
			return appwire.DaemonIdleTimeoutSetResponse{}, err
		}
		policy.Lock()
		_, _, err = c.Retarget(timeout)
		if err == nil {
			archived = p.Archived
		}
		policy.Unlock()
		return appwire.DaemonIdleTimeoutSetResponse{Lifecycle: status()}, err
	})
	return func() { _ = c.Run(w.ctx, retire, nil) }, nil
}

func (w *acpWorker) retirementBlocker(archived bool) string {
	if category := w.localRetirementBlocker(archived); category != "" {
		return category
	}
	if w.delegateRetirementBlocked(archived) {
		return "delegate"
	}
	return ""
}

func (w *acpWorker) localRetirementBlocker(archived bool) string {
	if !w.mu.TryLock() {
		return "admission"
	}
	defer w.mu.Unlock()
	if w.active != nil || w.pendingCompaction != nil {
		return "turn"
	}
	if len(w.pending) > 0 || w.askPendingLocked() {
		return "question"
	}
	if w.input != nil {
		queue, pending := w.input.QueueProjection()
		if queue.Depth > 0 || len(pending) > 0 {
			return "input"
		}
	}
	if w.receiptFallbackMutation != "" || w.receiptFallbackTurn != "" {
		return "persistence"
	}
	if !archived && !w.dead && w.child != nil && (!w.child.SupportsResume() || w.store.VendorID() == "") {
		return "unsupported"
	}
	return ""
}
