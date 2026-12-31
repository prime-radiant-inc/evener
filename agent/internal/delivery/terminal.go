package delivery

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/sysmsg"
)

// TerminalExcerptBytes bounds the delegate head excerpt; shell completions
// inline up to TerminalShellInlineMaxBytes and otherwise stitch head+tail.
const (
	TerminalExcerptBytes        = 8000
	terminalExcerptMaxChars     = 8000
	TerminalShellInlineMaxBytes = 6144
	TerminalShellHeadBytes      = 2048
	TerminalShellTailBytes      = 4096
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

// TranscriptReaderMode says how a notification's canned text can tell the
// model to read a retained transcript: the direct read_transcript tool,
// run_code's tools.read_transcript bridge when the code_mode_only surface
// rejects a plain call, or nothing at all.
type TranscriptReaderMode int

const (
	TranscriptReaderAbsent TranscriptReaderMode = iota
	TranscriptReaderNested
	TranscriptReaderDirect
)

// NotificationExcerpt is a rendered terminal-result excerpt plus whether it
// contains the job's complete output. Completeness drives the body wording:
// a complete excerpt needs no transcript-read instruction.
type NotificationExcerpt struct {
	Text     string
	Complete bool
}

// FormatTruncatedHeadExcerpt renders the bounded head of a terminal result
// whose output was truncated at the read limit.
func FormatTruncatedHeadExcerpt(excerpt string, truncated bool) NotificationExcerpt {
	rendered := LimitWatchText(strings.ToValidUTF8(excerpt, "\uFFFD"), terminalExcerptMaxChars)
	if truncated {
		rendered += "\n[excerpt truncated]"
	}
	return NotificationExcerpt{Text: rendered, Complete: !truncated}
}

// FormatShellNotificationExcerpt renders a shell job's inline or head+tail
// output as a terminal-result excerpt, pointing at the retained transcript
// when the reader mode allows it.
func FormatShellNotificationExcerpt(parts jobview.OutputExcerpt, transcriptRef string, reader TranscriptReaderMode) NotificationExcerpt {
	if parts.Head == "" && parts.Tail == "" {
		return NotificationExcerpt{}
	}
	if !parts.Truncated {
		return NotificationExcerpt{
			Text:     LimitWatchText(strings.ToValidUTF8(parts.Head, "\uFFFD"), terminalExcerptMaxChars),
			Complete: true,
		}
	}
	if parts.Tail == "" {
		prefix := fmt.Sprintf("[... %d bytes dropped past retention cap ...]\n", parts.RetainedStart)
		return NotificationExcerpt{
			Text:     LimitWatchText(prefix+strings.ToValidUTF8(parts.Head, "\uFFFD"), terminalExcerptMaxChars),
			Complete: false,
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
	return NotificationExcerpt{Text: LimitWatchText(b.String(), terminalExcerptMaxChars), Complete: false}
}

func shellNotificationElisionHint(elidedBytes, retainedStart, offsetBytes int64, transcriptRef string, reader TranscriptReaderMode) string {
	var retention string
	if retainedStart > 0 {
		retention = fmt.Sprintf(" (%d bytes dropped past retention cap)", retainedStart)
	}
	if reader == TranscriptReaderDirect && transcriptRef != "" {
		return fmt.Sprintf(
			"[... %d bytes elided%s; inspect with read_transcript(transcript_ref=%q, offset_bytes=%d) or output_match=... ...]",
			elidedBytes, retention, transcriptRef, offsetBytes,
		)
	}
	if reader == TranscriptReaderNested && transcriptRef != "" {
		return fmt.Sprintf(
			"[... %d bytes elided%s; inspect with run_code's tools.read_transcript({transcript_ref: %q, offset_bytes: %d}) or an output_match search ...]",
			elidedBytes, retention, transcriptRef, offsetBytes,
		)
	}
	return fmt.Sprintf("[... %d bytes elided%s ...]", elidedBytes, retention)
}

// NotificationTranscriptRef is the transcript reference a job notification's
// output pointer names: its explicit ref when set, otherwise the job's own
// transcript.
func NotificationTranscriptRef(n JobNotification) string {
	if n.TranscriptRef != "" {
		return n.TranscriptRef
	}
	if n.JobID != "" {
		return "job:" + n.JobID
	}
	return ""
}

// transcriptReadCall spells how the receiving session's reader invokes
// read_transcript for ref, searching the retained output for failures when
// searchable. An empty ref names the tool alone. The two spellings quote the
// failure pattern so the reader receives the original backslashes.
func transcriptReadCall(reader TranscriptReaderMode, ref string, searchable bool) string {
	switch reader {
	case TranscriptReaderDirect:
		switch {
		case ref == "":
			return "read_transcript"
		case searchable:
			return fmt.Sprintf("read_transcript(transcript_ref=%q, output_match=%q, context_lines=5)", ref, failureMarkerRe.String())
		default:
			return fmt.Sprintf("read_transcript(transcript_ref=%q)", ref)
		}
	case TranscriptReaderNested:
		switch {
		case ref == "":
			return "run_code's tools.read_transcript"
		case searchable:
			return fmt.Sprintf("run_code's tools.read_transcript({transcript_ref: %q, output_match: %q, context_lines: 5})", ref, failureMarkerRe.String())
		default:
			return fmt.Sprintf("run_code's tools.read_transcript({transcript_ref: %q})", ref)
		}
	}
	return ""
}

// OwnMessageNotice marks a delivery whose event was directly caused by the
// receiving session's own message, hops of them in this back-and-forth.
func OwnMessageNotice(hops int) string {
	return sysmsg.Notification(fmt.Sprintf("This event was directly caused by your own message (exchange %d of this back-and-forth).", hops))
}

// WatchBackstopNotice is the hourly backstop's notice for watchID, which has
// delivered fires times within the last hour.
func WatchBackstopNotice(watchID string, fires int) string {
	return sysmsg.Notification(fmt.Sprintf("Watch %s has delivered %d times in the last hour. Its deliveries continue. To get fewer, re-create it with a higher `every`; to stop them, clear it with job_watch(operation=\"clear\", watch_id=%q).", watchID, fires, watchID))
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

// FormatJobReminder appends a single system notice for jobs that reached
// their last automatic reminder in the current silent stretch.
func FormatJobReminder(n JobNotification, excerpt NotificationExcerpt, reader TranscriptReaderMode, canInstruct func(string) bool) string {
	block := FormatJobNotificationBlock(n, excerpt, reader)
	if len(n.FinalSilenceReminderJobs) == 0 {
		return block
	}
	suffix := "."
	if canInstruct("job_watch") {
		suffix = "; set a watch with job_watch if you want another check-in."
	}
	return block + "\n" + sysmsg.Notification(fmt.Sprintf("This is the final automatic silence reminder for %s unless new output arrives. Exit still wakes you automatically%s", strings.Join(n.FinalSilenceReminderJobs, ", "), suffix))
}

// FormatJobNotificationBlock renders one notification block. excerpt is the
// bounded result excerpt for a finished job (shell tail / delegate head),
// appended only to the terminal job_finished branch; it is ignored for watch
// frames and no-job watch events.
//
// reader is the receiving session's answer to "how can I read a retained
// transcript": absent drops the output pointer rather than pointing at a
// tool the receiver cannot call, and nested routes the pointer through
// run_code's tools.read_transcript because the code_mode_only surface
// rejects a plain call.
func FormatJobNotificationBlock(n JobNotification, excerpt NotificationExcerpt, reader TranscriptReaderMode) string {
	block := formatJobNotificationBody(n, excerpt, reader)
	if n.OwnMessageHops > 0 {
		block += "\n" + OwnMessageNotice(n.OwnMessageHops)
	}
	if n.BackstopFires > 0 {
		block += "\n" + WatchBackstopNotice(n.OriginWatchID, n.BackstopFires)
	}
	return block
}

// formatJobNotificationBody renders the <job-notification> block itself.
func formatJobNotificationBody(n JobNotification, excerpt NotificationExcerpt, reader TranscriptReaderMode) string {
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
	if n.Status == JobNotificationEventWatch && n.JobID == "" {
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
	} else if excerpt.Text != "" && excerpt.Complete {
		instruction = "Complete output below."
	} else {
		ref := NotificationTranscriptRef(n)
		// Only a failed exit has findings to search for. A killed job keeps
		// the neutral availability line. Quote the pattern for both JSON and
		// JavaScript so the reader receives the original backslashes.
		searchable := ref != "" && n.Status == string(jobstore.StatusCommandExitedNonzero) && n.OutputBytes > 0
		switch call := transcriptReadCall(reader, ref, searchable); {
		case reader == TranscriptReaderAbsent:
		case searchable:
			instruction = fmt.Sprintf("The retained output is searchable; search failures with %s instead of paging the whole log.", call)
		case ref != "":
			instruction = fmt.Sprintf("Output is available through %s if needed.", call)
		default:
			instruction = "Output is available through " + call + " if needed."
		}
	}
	body := withNotificationNote(strings.TrimSpace(fmt.Sprintf("Job %s %s. %s", n.JobID, event, instruction)), n.Note)
	if excerpt.Text != "" {
		body += "\nexcerpt:\n" + sysmsg.EscapeNotificationBody(excerpt.Text)
	}
	return fmt.Sprintf(
		"<job-notification %s>\n%s\n</job-notification>",
		strings.Join(attrs, " "),
		body,
	)
}
