package appsource

import "context"

// newRelaySessionForTest creates a relaySession for unit testing.
func newRelaySessionForTest() *relaySession {
	ctx, cancel := context.WithCancel(context.Background())
	return &relaySession{
		ctx:         ctx,
		cancel:      cancel,
		leases:      map[uint64]*relaySessionLease{},
		listeners:   map[uint64]*relayListener{},
		commandGate: make(chan struct{}, 1),
		// Pre-fill the command gate so read() can proceed past the gate
	}
}
