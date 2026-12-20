package server

import (
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/internal/appserver"
)

// SetACPHarnessFailure leaves the owner serving its transcript and receipts.
// No future input can reach this generation's harness. The failure title is
// served only by thread/read, so open clients are asked to re-read.
func (s *Server) SetACPHarnessFailure(reason string) {
	s.appServer.CommitProjection(func() []appserver.SequencedNotification {
		s.mu.Lock()
		s.appEnvelope.Failure = &appwire.ThreadFailure{Title: reason}
		s.status.State = appwire.ThreadStatusSystemError
		if s.processing {
			s.appTurnEndStated = true
		}
		id, ref := s.appRootIdentityLocked()
		resync := s.appResyncNotificationLocked(id, ref, s.appHistories.get(id))
		s.mu.Unlock()
		return s.recordAppNotifications(id, []pendingAppNotification{{
			threadID: id, ref: ref, method: appwire.NotifyThreadStatusChanged,
			params: appwire.ThreadStatusChangedParams{ThreadID: id, Ref: ref, Status: appwire.ThreadStatus{Type: appwire.ThreadStatusSystemError}},
		}, resync})
	})
}

// SetACPHarnessDiagnostic records the Detail-tier diagnostic of the failure the
// ACP thread rests on, with its plain-text rendering, re-announces the
// current status, and asks open clients to re-read the thread: the status
// frame carries no diagnostic fields, only thread/read does.
// The owner takes ownership of d.
func (s *Server) SetACPHarnessDiagnostic(d *appwire.HarnessDiagnostic, text string) {
	s.appServer.CommitProjection(func() []appserver.SequencedNotification {
		s.mu.Lock()
		s.appEnvelope.HarnessFailure = d
		s.appEnvelope.HarnessFailureText = text
		statusType := appStatus(s.status.State, s.processing)
		id, ref := s.appRootIdentityLocked()
		resync := s.appResyncNotificationLocked(id, ref, s.appHistories.get(id))
		s.mu.Unlock()
		return s.recordAppNotifications(id, []pendingAppNotification{{
			threadID: id, ref: ref, method: appwire.NotifyThreadStatusChanged,
			params: appwire.ThreadStatusChangedParams{ThreadID: id, Ref: ref, Status: appwire.ThreadStatus{Type: statusType}},
		}, resync})
	})
}
