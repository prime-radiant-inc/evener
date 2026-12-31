//go:build evenerfuzz

package agent

import (
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
)

// FuzzShellNotificationRenderProgram exercises durable-record projection,
// terminal excerpt resolution, and all three notification render shapes. The
// job store and output log live below t.TempDir; no process or provider runs.
func FuzzShellNotificationRenderProgram(f *testing.F) {
	f.Add(uint8(0), "short output\n", "exit_zero")
	f.Add(uint8(1), strings.Repeat("x", delivery.TerminalExcerptBytes+20), "done")
	f.Add(uint8(2), "frame", "output_match: ready")
	f.Add(uint8(3), "watch body", "event: ASSISTANT_TEXT_END")
	f.Add(uint8(4), "missing", "not_found")
	f.Add(uint8(5), "running", "")
	f.Add(uint8(6), strings.Repeat("delegate\n", 1200), "completed")
	f.Add(uint8(7), "ignored", "watch")
	f.Add(uint8(8), "", "empty_output")
	f.Add(uint8(9), "default event", "")
	f.Add(uint8(16), "lane output", "completed")
	f.Add(uint8(22), "lane output", "completed")

	f.Fuzz(func(t *testing.T, mode uint8, content, reason string) {
		if len(content) > delivery.TerminalExcerptBytes*2 {
			content = content[:delivery.TerminalExcerptBytes*2]
		}
		jm := newTestJM(t)
		defer func() { _ = jm.close() }()
		s := &Session{id: jm.sessionID, jobManager: jm}

		code := int(mode%7) - 2
		jobProv := provenance.WithWatch(nil, "watch-job", "gen", "delivery-job", jm.sessionID, "caller")
		noteProv := provenance.WithWatch(nil, "watch-note", "gen", "delivery-note", jm.sessionID, "caller")
		rec := &jobstore.JobRecord{
			JobID: "job_render", Type: jobstore.JobShell, Status: jobstore.StatusCompleted,
			Reason: reason, OutputBytes: int64(len(content)),
			ExitCode: &code, Provenance: jobProv,
		}
		if mode&4 != 0 {
			rec.NotificationProvenance = noteProv
		}
		n := delivery.FromRecord(rec)
		if n.Provenance == rec.Provenance || (rec.NotificationProvenance != nil && n.Provenance == rec.NotificationProvenance) {
			t.Fatal("notification provenance was not cloned")
		}

		var excerpt delivery.NotificationExcerpt
		terminalWithOutput := false
		switch mode % 8 {
		case 0, 1:
			writeFinishedJobWithOutput(t, jm, rec.JobID, rec.Type, content)
			terminalWithOutput = true
			excerpt = s.terminalNotificationExcerpt(n)
		case 2:
			n = delivery.WatchSendTokenNotification("job_render", jobstore.WatchSendState{
				Key:        jobstore.WatchSendKey{ResolvedWatchedIdentity: "job_render", ResolvedSendTo: "caller"},
				DeliveryID: "delivery-1", TriggerReason: reason,
			})
			n.WatchSendFrame = content
			excerpt = s.terminalNotificationExcerpt(n)
		case 3:
			n.JobID = ""
			n.Status = delivery.JobNotificationEventWatch
			excerpt = s.terminalNotificationExcerpt(n)
		case 4:
			excerpt = s.terminalNotificationExcerpt(n) // no durable record
		case 5:
			running, err := jm.createShell(createShellOpts{Command: "scripted"})
			if err != nil {
				t.Fatalf("create running shell: %v", err)
			}
			n.JobID = running.JobID
			n.Status = string(jobstore.StatusRunning)
			excerpt = s.terminalNotificationExcerpt(n)
		case 6:
		case 7:
			n.Status = delivery.JobNotificationEventWatch
			excerpt = s.terminalNotificationExcerpt(n)
		}
		if mode&8 != 0 {
			n.Status = ""
		}
		block := delivery.FormatJobNotificationBlock(n, excerpt, delivery.TranscriptReaderDirect)
		if !utf8.ValidString(block) || !strings.HasPrefix(block, "<job-notification ") || !strings.HasSuffix(block, "</job-notification>") {
			t.Fatalf("malformed notification block: %q", block)
		}
		if terminalWithOutput && content != "" && excerpt.Text == "" {
			t.Fatalf("terminal output was not excerpted: mode=%d len=%d", mode, len(content))
		}
		if !terminalWithOutput && excerpt != (delivery.NotificationExcerpt{}) {
			t.Fatalf("watch notification received terminal excerpt: %+v", excerpt)
		}
		if got := delivery.NotificationTranscriptRef(n); got == "" && n.JobID != "" {
			t.Fatal("job notification has no transcript reference fallback")
		}
		if mode&8 != 0 && n.WatchSend == nil && !strings.Contains(block, `event="running"`) {
			t.Fatalf("empty status did not render the default running event: %q", block)
		}
	})
}
