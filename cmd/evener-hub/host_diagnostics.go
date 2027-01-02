package hub

import (
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hostops"
	"primeradiant.com/evener/cmd/evener-hub/internal/hosts"
)

var (
	errTargetPathMismatch = hosts.ErrTargetPathMismatch
	classifyHostError     = hosts.ClassifyError
	cloneHostDiagnostic   = hosts.CloneDiagnostic
)

// recordTerminalDiagnostic writes one terminal outcome — its state, result,
// structured diagnostic, and progress line — in one atomic store write,
// logging a failure to record it. diag, when non-nil, is the classification
// persisted beside the human message every result consumer already reads.
func (m *hubHostManager) recordTerminalDiagnostic(id string, state hostops.State, ok bool, message string, diag *appwire.HostDiagnostic) {
	result := &hostops.Result{OK: ok, Message: message}
	if diag != nil {
		result.Diagnostic = cloneHostDiagnostic(diag)
	}
	if _, err := m.opsStore().TransitionToState(id, state, result, message); err != nil {
		m.logf("operation %s: could not record its %s outcome %q: %v", id, state, message, err)
	}
}
