package agent

import (
	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
)

// terminalNotificationExcerpt resolves the bounded result excerpt for a
// finished job notification (shell full-or-head+tail, delegate head), re-read
// from the job's output at render time. Watch frames, no-job watch events,
// empty outputs, and failed reads return the zero value.
func (s *Session) terminalNotificationExcerpt(n delivery.JobNotification) delivery.NotificationExcerpt {
	// Watch frames and watch events (with or without a job id) are not terminal
	// job_finished notifications and carry no result excerpt.
	if n.WatchSend != nil || n.JobID == "" || n.Status == delivery.JobNotificationEventWatch {
		return delivery.NotificationExcerpt{}
	}
	jm, rec, err := s.nestedOrLocalJobManager(n.JobID)
	if err != nil || jm == nil {
		return delivery.NotificationExcerpt{}
	}
	// Only an actually-terminal job has a result to excerpt.
	if rec == nil || !rec.Status.IsTerminal() {
		return delivery.NotificationExcerpt{}
	}
	if rec.Type == jobstore.JobShell {
		parts, err := jm.ReadOutputHeadTail(n.JobID, delivery.TerminalShellInlineMaxBytes, delivery.TerminalShellHeadBytes, delivery.TerminalShellTailBytes)
		if err != nil {
			return delivery.NotificationExcerpt{}
		}
		return delivery.FormatShellNotificationExcerpt(parts, delivery.NotificationTranscriptRef(n), s.transcriptReader())
	}
	excerpt, _, truncated, err := jm.ReadOutputFromHead(n.JobID, delivery.TerminalExcerptBytes)
	if err != nil || excerpt == "" {
		return delivery.NotificationExcerpt{}
	}
	return delivery.FormatTruncatedHeadExcerpt(excerpt, truncated)
}
