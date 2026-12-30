package agent

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/sysmsg"
)

// terminalExcerptBytes bounds the delegate head excerpt; shell completions
// inline up to terminalShellInlineMaxBytes and otherwise stitch head+tail.
const (
	terminalExcerptBytes        = 8000
	terminalExcerptMaxChars     = 8000
	terminalShellInlineMaxBytes = 6144
	terminalShellHeadBytes      = 2048
	terminalShellTailBytes      = 4096
)

// failureMarkerRe matches the line shapes gate and test runners print when a
// run fails: go test's "--- FAIL:" blocks, unindented compiler and lint
// findings ("file.go:42:"), pytest/cargo error lines, and the shell-level
// diagnostics a failed command leaves in the log. A location line is a
// marker only at the start of an unindented line: go test indents a passing
// test's t.Log locations ("    file_test.go:42:"), and that progress noise
// must not crowd out the real failure in a search hit list. The broad
// alternatives ("error", "FAILED", "fatal") match whole words only, so a
// passing test whose name carries one of them (TestApplyError,
// TestFailedRetry) is routine progress and cannot crowd out the real failure
// either. It is recall-biased: a stray line like "0 errors" costs one
// search hit, while a missed true failure costs the diagnosis the search
// exists to deliver. The failed-job instruction interpolates this same
// pattern, so the search it teaches recognizes these same diagnostics.
var failureMarkerRe = regexp.MustCompile(`(?i)(--- FAIL|^FAIL|\bFAILED\b|^[^ \t]*\.go:[0-9]+:|\berrors?\b|panic:|\bfatal\b|command not found|permission denied|no such file or directory)`)

func jobRecordDisplayLabel(rec *jobstore.JobRecord) string {
	description := rec.Description
	if description == "" {
		description = rec.Command
	}
	if description == "" {
		description = rec.Task
	}
	return description
}

// notificationExcerpt is a rendered terminal-result excerpt plus whether it
// contains the job's complete output. Completeness drives the body wording:
// a complete excerpt needs no transcript-read instruction.
type notificationExcerpt struct {
	text     string
	complete bool
}

// terminalNotificationExcerpt resolves the bounded result excerpt for a
// finished job notification (shell full-or-head+tail, delegate head), re-read
// from the job's output at render time. Watch frames, no-job watch events,
// empty outputs, and failed reads return the zero value.
func (s *Session) terminalNotificationExcerpt(n delivery.JobNotification) notificationExcerpt {
	// Watch frames and watch events (with or without a job id) are not terminal
	// job_finished notifications and carry no result excerpt.
	if n.WatchSend != nil || n.JobID == "" || n.Status == delivery.JobNotificationEventWatch {
		return notificationExcerpt{}
	}
	jm, rec, err := s.nestedOrLocalJobManager(n.JobID)
	if err != nil || jm == nil {
		return notificationExcerpt{}
	}
	// Only an actually-terminal job has a result to excerpt.
	if rec == nil || !rec.Status.IsTerminal() {
		return notificationExcerpt{}
	}
	if rec.Type == jobstore.JobShell {
		parts, err := jm.readOutputHeadTail(n.JobID, terminalShellInlineMaxBytes, terminalShellHeadBytes, terminalShellTailBytes)
		if err != nil {
			return notificationExcerpt{}
		}
		return formatShellNotificationExcerpt(parts, notificationTranscriptRef(n), s.transcriptReader())
	}
	excerpt, _, truncated, err := jm.readOutputFromHead(n.JobID, terminalExcerptBytes)
	if err != nil || excerpt == "" {
		return notificationExcerpt{}
	}
	return formatTruncatedHeadExcerpt(excerpt, truncated)
}

func formatTruncatedHeadExcerpt(excerpt string, truncated bool) notificationExcerpt {
	rendered := delivery.LimitWatchText(strings.ToValidUTF8(excerpt, "\uFFFD"), terminalExcerptMaxChars)
	if truncated {
		rendered += "\n[excerpt truncated]"
	}
	return notificationExcerpt{text: rendered, complete: !truncated}
}

func formatShellNotificationExcerpt(parts jobview.OutputExcerpt, transcriptRef string, reader transcriptReaderMode) notificationExcerpt {
	if parts.Head == "" && parts.Tail == "" {
		return notificationExcerpt{}
	}
	if !parts.Truncated {
		return notificationExcerpt{
			text:     delivery.LimitWatchText(strings.ToValidUTF8(parts.Head, "\uFFFD"), terminalExcerptMaxChars),
			complete: true,
		}
	}
	if parts.Tail == "" {
		prefix := fmt.Sprintf("[... %d bytes dropped past retention cap ...]\n", parts.RetainedStart)
		return notificationExcerpt{
			text:     delivery.LimitWatchText(prefix+strings.ToValidUTF8(parts.Head, "\uFFFD"), terminalExcerptMaxChars),
			complete: false,
		}
	}
	omitStart := parts.RetainedStart + int64(len(parts.Head))
	omitEnd := max(parts.TotalBytes-int64(len(parts.Tail)), omitStart)
	hint := shellNotificationElisionHint(omitEnd-omitStart, parts.RetainedStart, omitStart, transcriptRef, reader)
	headText := strings.ToValidUTF8(parts.Head, "\uFFFD")
	tailText := strings.ToValidUTF8(parts.Tail, "\uFFFD")
	var b strings.Builder
	b.WriteString(headText)
	if headText != "" && !strings.HasSuffix(headText, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString(hint)
	b.WriteByte('\n')
	b.WriteString(tailText)
	return notificationExcerpt{text: delivery.LimitWatchText(b.String(), terminalExcerptMaxChars), complete: false}
}

func shellNotificationElisionHint(elidedBytes, retainedStart, offsetBytes int64, transcriptRef string, reader transcriptReaderMode) string {
	var retention string
	if retainedStart > 0 {
		retention = fmt.Sprintf(" (%d bytes dropped past retention cap)", retainedStart)
	}
	if reader == transcriptReaderDirect && transcriptRef != "" {
		return fmt.Sprintf(
			"[... %d bytes elided%s; inspect with read_transcript(transcript_ref=%q, offset_bytes=%d) or output_match=... ...]",
			elidedBytes, retention, transcriptRef, offsetBytes,
		)
	}
	if reader == transcriptReaderNested && transcriptRef != "" {
		return fmt.Sprintf(
			"[... %d bytes elided%s; inspect with run_code's tools.read_transcript({transcript_ref: %q, offset_bytes: %d}) or an output_match search ...]",
			elidedBytes, retention, transcriptRef, offsetBytes,
		)
	}
	return fmt.Sprintf("[... %d bytes elided%s ...]", elidedBytes, retention)
}

func notificationTranscriptRef(n delivery.JobNotification) string {
	if n.TranscriptRef != "" {
		return n.TranscriptRef
	}
	if n.JobID != "" {
		return "job:" + n.JobID
	}
	return ""
}

// withNotificationNote appends a watch's note to a rendered notification body.
// The note is the watch's own prose payload — the reason the model armed it —
// so every fire shows it back, whatever the watch triggers on.
func withNotificationNote(body, note string) string {
	if note == "" {
		return body
	}
	return body + "\nNote: " + sysmsg.EscapeNotificationBody(note)
}

// formatJobNotificationBlock renders one notification block. excerpt is the
// bounded result excerpt for a finished job (shell tail / delegate head),
// appended only to the terminal job_finished branch; it is ignored for watch
// frames and no-job watch events.
//
// reader is the receiving session's answer to "how can I read a retained
// transcript": absent drops the output pointer rather than pointing at a
// tool the receiver cannot call, and nested routes the pointer through
// run_code's tools.read_transcript because the code_mode_only surface
// rejects a plain call.
func formatJobNotificationBlock(n delivery.JobNotification, excerpt notificationExcerpt, reader transcriptReaderMode) string {
	block := formatJobNotificationBody(n, excerpt, reader)
	if n.OwnMessageHops > 0 {
		block += "\n" + ownMessageNotice(n.OwnMessageHops)
	}
	if n.BackstopFires > 0 {
		block += "\n" + watchBackstopNotice(n.OriginWatchID, n.BackstopFires)
	}
	return block
}

// formatJobNotificationBody renders the <job-notification> block itself.
func formatJobNotificationBody(n delivery.JobNotification, excerpt notificationExcerpt, reader transcriptReaderMode) string {
	if n.WatchSend != nil {
		attrs := []string{
			sysmsg.NotificationAttr("job_id", n.JobID),
			`event="watch_send"`,
			sysmsg.NotificationAttr("delivery_id", n.WatchSend.DeliveryID),
			sysmsg.NotificationAttr("trigger", n.Reason),
		}
		return fmt.Sprintf("<job-notification %s>\n%s\n</job-notification>",
			strings.Join(attrs, " "), sysmsg.EscapeNotificationBody(n.WatchSendFrame))
	}

	event := n.Status
	if event == "" {
		event = "running"
	}

	attrs := []string{
		sysmsg.NotificationAttr("job_id", n.JobID),
		sysmsg.NotificationAttr("event", event),
		sysmsg.NotificationAttr("job_type", n.JobType),
		sysmsg.NotificationAttr("description", n.Description),
		sysmsg.NotificationAttr("status", n.Status),
		sysmsg.NotificationAttr("reason", n.Reason),
	}
	// The intent attribute is always present, even empty: an explicit empty
	// value marks a post-split block whose caller gave no rationale, so the
	// parser can trust the description attr as a producer gloss and never
	// as the old display-label fallback (which shipped the raw command and
	// has no intent attr at all).
	attrs = append(attrs,
		sysmsg.NotificationAttr("intent", n.Intent),
		sysmsg.NotificationAttr("output_bytes", strconv.FormatInt(n.OutputBytes, 10)),
	)
	if n.Status == string(jobstore.StatusExhausted) {
		attrs = append(attrs,
			sysmsg.NotificationAttr("budget", n.ExhaustionBudget),
			sysmsg.NotificationAttr("limit", strconv.Itoa(n.ExhaustionLimit)),
			sysmsg.NotificationAttr("resumable", strconv.FormatBool(n.Resumable != nil && *n.Resumable)),
		)
	}
	if n.ExitCode != nil {
		attrs = append(attrs, sysmsg.NotificationAttr("exit_code", strconv.Itoa(*n.ExitCode)))
	}
	if n.TranscriptRef != "" {
		attrs = append(attrs, sysmsg.NotificationAttr("transcript_ref", n.TranscriptRef))
	}
	// A job-targeted fire, teardown notice, or send-rail diagnostic carries
	// no timer WatchID, but its originating watch rides OriginWatchID — emit
	// it so a reader can identify which watch to inspect or clear. Timers
	// keep their existing emit path below; the WatchID guard keeps the two
	// from ever doubling the attribute.
	if n.OriginWatchID != "" && n.WatchID == "" {
		attrs = append(attrs, sysmsg.NotificationAttr("watch_id", n.OriginWatchID))
	}
	if n.Status == delivery.JobNotificationEventWatch && n.JobID == "" {
		if n.WatchID != "" {
			attrs = append(attrs, sysmsg.NotificationAttr("watch_id", n.WatchID))
			var sentence string
			switch {
			case n.Terminal:
				sentence = fmt.Sprintf("Timer fired after %ds.", n.IntervalSeconds)
			case n.Fires > 1:
				sentence = fmt.Sprintf("Timer fired (every %ds), %d times since your last turn.", n.IntervalSeconds, n.Fires)
			default:
				sentence = fmt.Sprintf("Timer fired (every %ds).", n.IntervalSeconds)
			}
			return fmt.Sprintf("<job-notification %s>\n%s\n</job-notification>", strings.Join(attrs, " "), withNotificationNote(sentence, n.Note))
		}
		if n.IsLongRunningJobsReminder() {
			return fmt.Sprintf("<job-notification %s>\n%s\n</job-notification>", strings.Join(attrs, " "), sysmsg.EscapeNotificationBody(n.Note))
		}
		body := fmt.Sprintf("Watch event triggered: %s.", sysmsg.EscapeNotificationBody(n.Reason))
		return fmt.Sprintf("<job-notification %s>\n%s\n</job-notification>", strings.Join(attrs, " "), withNotificationNote(body, n.Note))
	}

	// A resumable exhaustion needs an explicit recovery cue even when its
	// short report fits in the excerpt. Otherwise, the complete-output wording
	// hides that the delegate stopped before reporting completion.
	instruction := ""
	resumableExhaustion := n.Status == string(jobstore.StatusExhausted) && n.Resumable != nil && *n.Resumable
	if resumableExhaustion {
		instruction = fmt.Sprintf(
			"Delegate stopped after reaching %s=%d and did not report completion. Inspect the delegate's progress and current state, then either ask it to continue its work or send a course correction. Treat this as an incomplete, resumable checkpoint—not success.",
			n.ExhaustionBudget,
			n.ExhaustionLimit,
		)
	} else {
		switch reader {
		case transcriptReaderDirect:
			instruction = "Output is available through read_transcript if needed."
			if ref := notificationTranscriptRef(n); ref != "" {
				instruction = fmt.Sprintf("Output is available through read_transcript(transcript_ref=%q) if needed.", ref)
				// Only a command that ran to a failed exit has findings to search
				// for; a killed job keeps the neutral availability line, since
				// whatever it printed before the signal is not "failures".
				if n.Status == string(jobstore.StatusCommandExitedNonzero) && n.OutputBytes > 0 {
					// A failed job's retained output is searchable; point the model at
					// its failure lines rather than paging the whole log into context.
					// %q renders the pattern in its JSON argument form, so a verbatim
					// copy into the call's arguments decodes to the same regex; raw
					// backslashes inside displayed quotes would make that copy an
					// invalid JSON string (\. is not a JSON escape).
					instruction = fmt.Sprintf("The retained output is searchable; search failures with read_transcript(transcript_ref=%q, output_match=%q, context_lines=5) instead of paging the whole log.", ref, failureMarkerRe.String())
				}
			}
		case transcriptReaderNested:
			// The code_mode_only surface rejects a plain read_transcript call;
			// its reader is served inside run_code as tools.read_transcript.
			// The pattern rides in a JavaScript string literal, where an
			// unescaped \b is a backspace, so it is quoted for the bridge and
			// the reader receives the same regex.
			instruction = "Output is available through run_code's tools.read_transcript if needed."
			if ref := notificationTranscriptRef(n); ref != "" {
				instruction = fmt.Sprintf("Output is available through run_code's tools.read_transcript({transcript_ref: %q}) if needed.", ref)
				if n.Status == string(jobstore.StatusCommandExitedNonzero) && n.OutputBytes > 0 {
					instruction = fmt.Sprintf("The retained output is searchable; search failures with run_code's tools.read_transcript({transcript_ref: %q, ", ref) +
						`output_match: ` + strconv.Quote(failureMarkerRe.String()) + `, context_lines: 5}) instead of paging the whole log.`
				}
			}
		}
		if excerpt.text != "" && excerpt.complete {
			instruction = "Complete output below."
		}
	}
	body := withNotificationNote(strings.TrimSpace(fmt.Sprintf("Job %s %s. %s", n.JobID, event, instruction)), n.Note)
	if excerpt.text != "" {
		body += "\nexcerpt:\n" + sysmsg.EscapeNotificationBody(excerpt.text)
	}
	return fmt.Sprintf(
		"<job-notification %s>\n%s\n</job-notification>",
		strings.Join(attrs, " "),
		body,
	)
}
