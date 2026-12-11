package server

import (
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
)

// SetACPHarnessFailure leaves the owner serving its transcript and receipts.
// No future input can reach this generation's harness.
func (s *Server) SetACPHarnessFailure(reason string) {
	s.appServer.CommitProjection(func() []appserver.SequencedNotification {
		s.mu.Lock()
		s.appEnvelope.Failure = &appwire.ThreadFailure{Title: reason}
		s.status.State = appwire.ThreadStatusSystemError
		if s.processing {
			s.appTurnEndStated = true
		}
		id, ref := s.appRootIdentityLocked()
		s.mu.Unlock()
		return s.recordAppNotifications(id, []pendingAppNotification{{
			threadID: id, ref: ref, method: appwire.NotifyThreadStatusChanged,
			params: appwire.ThreadStatusChangedParams{ThreadID: id, Ref: ref, Status: appwire.ThreadStatus{Type: appwire.ThreadStatusSystemError}},
		}})
	})
}
