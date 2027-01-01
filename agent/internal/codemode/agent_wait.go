package codemode

// AgentWait owns the single receiver and follower lifetime and result handoff
// for one inline agent handle's wait calls. At most one call is the receiver
// that drains the handle's delivery; any concurrent call follows its
// completion channel and shares its result or error. It holds no lock:
// callers serialize every call with the handle's own state lock. The zero
// value is ready to use.
type AgentWait struct {
	done   chan struct{}
	err    error
	result *BridgeAgentResult
}

// Begin installs a new receiver and clears any previous receiver error. A
// result already recorded for the handle stays available.
func (w *AgentWait) Begin() {
	w.done = make(chan struct{})
	w.err = nil
}

// Active returns the active receiver's completion channel, or nil when no
// receiver is waiting.
func (w *AgentWait) Active() <-chan struct{} {
	if w.done == nil {
		return nil
	}
	return w.done
}

// Complete records the receiver's result for followers and later calls.
func (w *AgentWait) Complete(result BridgeAgentResult) {
	w.result = &result
}

// Outcome returns the recorded result or receiver error. A recorded result
// takes precedence and reports ok.
func (w *AgentWait) Outcome() (BridgeAgentResult, bool, error) {
	if w.result != nil {
		return *w.result, true, nil
	}
	return BridgeAgentResult{}, false, w.err
}

// Finish clears the active receiver and records err when non-nil. It returns
// the receiver's completion channel for the caller to close after releasing
// its lock, so followers wake only once the outcome is visible.
func (w *AgentWait) Finish(err error) chan struct{} {
	if err != nil {
		w.err = err
	}
	done := w.done
	w.done = nil
	return done
}
