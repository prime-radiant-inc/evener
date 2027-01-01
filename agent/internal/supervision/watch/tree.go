package watch

import (
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
)

// Tree supplies the Stop fences and receiver for a stable watch send.
type Tree interface {
	ReserveWatch(jobstore.WatchSendState) (Reservation, error)
	AcquireWatch(jobstore.WatchSendState) (Receipt, error)
	CheckWatchReplay(*jobstore.Store, jobstore.WatchSendState) (ReplayAction, error)
	ResolveWatchTarget(sessionID, delegateID, attentionID string) (FrameTarget, error)
	ForgetWatchCause(attentionID string)
}

// Reservation fences an enqueue until its journal append succeeds or fails.
type Reservation interface {
	Abort()
	Promote() (Receipt, error)
}

// Receipt releases the original tree's delivery fence after settlement.
type Receipt interface {
	// Park ends active use. A stop may reclaim a parked receipt; the next
	// attempt must reacquire publication authority before touching a receiver.
	Park()
	Complete() error
}

// FrameTarget binds append and arm to one receiver for this delivery attempt.
type FrameTarget interface {
	Append(content string, cause *provenance.Causal) error
	Arm() error
}
