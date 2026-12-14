package agent

import (
	"bytes"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/envvars"
)

type deliverableJobNotification struct {
	notification jobNotification
	terminalGen  string
	watchJM      *jobManager
	watchCfg     *watchConfig
	watchState   jobstore.WatchSendState
}

const jobNotificationEventWatch = "watch"

// terminalExcerptBytes bounds the delegate head excerpt; shell completions
// inline up to terminalShellInlineMaxBytes and otherwise stitch head+tail.
const (
	terminalExcerptBytes        = 8000
	terminalExcerptMaxChars     = 8000
	terminalShellInlineMaxBytes = 6144
	terminalShellHeadBytes      = 2048
	terminalShellTailBytes      = 4096
)

// Bounds for the failure-marker block a failed shell job's notification
// carries alongside its excerpt: the first terminalShellFailureHits marker
// lines (each with terminalShellFailureContext lines of assertion detail
// under it), line- and block-capped so a failed gate's evidence stays a
// bounded digest of the full retained output.
const (
	terminalShellFailureBytes     = 2048
	terminalShellFailureHits      = 6
	terminalShellFailureContext   = 2
	terminalShellFailureLineChars = 300
)

// failureMarkerRe matches the line shapes gate and test runners print when a
// run fails: go test's "--- FAIL:" blocks, unindented compiler and lint
// findings ("file.go:42:"), pytest/cargo error lines, and the shell-level
// diagnostics a failed command leaves in the log. A location line is a
// marker only at the start of an unindented line: go test indents a passing
// test's t.Log locations ("    file_test.go:42:"), and that progress noise
// must not spend the block's hit budget before the real failure appears. The
// broad alternatives ("error", "FAILED", "fatal") match whole words only, so
// a passing test whose name carries one of them (TestApplyError,
// TestFailedRetry) is routine progress and cannot spend the block's hit
// budget either. It is recall-biased: a stray line like "0 errors" costs one
// of the block's capped hits, while a missed true failure costs the
// diagnosis the block exists to deliver. The failed-job instruction
// interpolates this same pattern, so the evidence block and the search it
// points the model at recognize the same diagnostics.
var failureMarkerRe = regexp.MustCompile(`(?i)(--- FAIL|^FAIL|\bFAILED\b|^[^ \t]*\.go:[0-9]+:|\berrors?\b|panic:|\bfatal\b|command not found|permission denied|no such file or directory)`)

// assertionContextRe matches the indented location-diagnostic shape go test
// prints for a test's own t.Log and assertion output. An indented location
// line is progress noise as a standalone hit, but in a verbose run the
// failing test's assertion prints immediately before its "--- FAIL:" line,
// so the evidence block keeps such a line from a match's Before context.
var assertionContextRe = regexp.MustCompile(`^[ \t]+\S+\.go:[0-9]+:`)

// recordNotificationProvenance is the causal provenance a record's notification
// carries: the explicit NotificationProvenance set at finish time, falling back
// to the record's own Provenance. Callers wrap the result with provenance.Clone.
func recordNotificationProvenance(rec *jobstore.JobRecord) *provenance.Causal {
	if rec.NotificationProvenance != nil {
		return rec.NotificationProvenance
	}
	return rec.Provenance
}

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

// jobRecordNotificationLabel is the label a job notification carries for its
// job: the record's own gloss (the shell tool's separate `description`
// argument), falling back to the delegate task. NEVER the command: this label
// renders on the web card's head line beside the title, where the command
// would headline a failed job with its invocation instead of its purpose.
// Identification-by-command stays with the jobs listing
// (projectJobRecordAt's jobRecordDisplayLabel).
func jobRecordNotificationLabel(rec *jobstore.JobRecord) string {
	return envvars.FirstNonEmpty(rec.Description, rec.Task)
}

func jobNotificationFromRecord(rec *jobstore.JobRecord) jobNotification {
	return jobNotification{
		JobID:            rec.JobID,
		TerminalGen:      rec.TerminalGen,
		JobType:          string(rec.Type),
		Description:      jobRecordNotificationLabel(rec),
		Intent:           rec.Intent,
		Status:           string(rec.Status),
		Reason:           rec.Reason,
		ExhaustionBudget: rec.ExhaustionBudget,
		ExhaustionLimit:  rec.ExhaustionLimit,
		TranscriptRef:    jobTranscriptRef(rec),
		OutputBytes:      rec.OutputBytes,
		ExitCode:         rec.ExitCode,
		Provenance:       provenance.Clone(recordNotificationProvenance(rec)),
	}
}

// jobFinishedEventIdentity stamps a job.notification watch's default (thin)
// jobNotification with the concrete completed job's identity, read straight
// off the triggering EventJobFinished payload rather than a store record — a
// self/parent-target watch fires under jm.mu (onSessionEvent),
// where a jobNotificationFromRecord-style store read would deadlock against
// jm.liveJobRecords. jobs.go's emitJobFinished builds that payload from the
// same job record jobNotificationFromRecord reads at terminal-flush time and
// stamps the record's own label and intent on it, so this mirrors that
// mapping — including the never-the-command label policy
// (jobRecordNotificationLabel) — instead of diverging into a second, thinner
// notification shape. data.Command stays the jobs listing's identification
// field and is never a label source here (kata 673k: without the identity
// stamp, self-watch JOB_FINISHED frames carry job_id="" and no way to tell
// which of several concurrent jobs finished).
func jobFinishedEventIdentity(n jobNotification, data events.JobFinishedData) jobNotification {
	n.JobID = data.JobID
	n.JobType = data.JobType
	n.Description = envvars.FirstNonEmpty(data.Description, data.Task)
	n.Intent = data.Intent
	n.Status = data.Status
	n.Reason = data.Reason
	n.ExhaustionBudget = data.ExhaustionBudget
	n.ExhaustionLimit = data.ExhaustionLimit
	n.Resumable = data.Resumable
	n.TranscriptRef = data.TranscriptRef
	n.OutputBytes = data.OutputBytes
	n.ExitCode = data.ExitCode
	return n
}

// notificationExcerpt is a rendered terminal-result excerpt plus whether it
// contains the job's complete output. Completeness drives the body wording:
// a complete excerpt needs no transcript-read instruction.
type notificationExcerpt struct {
	text     string
	complete bool
	// failureLines carries the first failure-marker lines from a failed
	// shell job's full retained output — the mid-log evidence the head+tail
	// excerpt elides — rendered as its own body section.
	failureLines string
}

// terminalNotificationExcerpt resolves the bounded result excerpt for a
// finished job notification (shell full-or-head+tail, delegate head), re-read
// from the job's output at render time. Watch frames, no-job watch events,
// empty outputs, and failed reads return the zero value.
func (s *Session) terminalNotificationExcerpt(n jobNotification) notificationExcerpt {
	// Watch frames and watch events (with or without a job id) are not terminal
	// job_finished notifications and carry no result excerpt.
	if n.WatchSend != nil || n.JobID == "" || n.Status == jobNotificationEventWatch {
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
		excerpt := formatShellNotificationExcerpt(parts, notificationTranscriptRef(n), s.transcriptReader())
		attachFailedShellEvidence(&excerpt, jm.outputPathForJob(rec, n.JobID), n, rec, parts.retainedStart)
		return excerpt
	}
	excerpt, _, truncated, err := jm.readOutputFromHead(n.JobID, terminalExcerptBytes)
	if err != nil || excerpt == "" {
		return notificationExcerpt{}
	}
	return formatTruncatedHeadExcerpt(excerpt, truncated)
}

func formatTruncatedHeadExcerpt(excerpt string, truncated bool) notificationExcerpt {
	rendered := limitWatchText(strings.ToValidUTF8(excerpt, "\uFFFD"), terminalExcerptMaxChars)
	if truncated {
		rendered += "\n[excerpt truncated]"
	}
	return notificationExcerpt{text: rendered, complete: !truncated}
}

func formatShellNotificationExcerpt(parts jobOutputExcerptParts, transcriptRef string, reader transcriptReaderMode) notificationExcerpt {
	if parts.head == "" && parts.tail == "" {
		return notificationExcerpt{}
	}
	if !parts.truncated {
		return notificationExcerpt{
			text:     limitWatchText(strings.ToValidUTF8(parts.head, "\uFFFD"), terminalExcerptMaxChars),
			complete: true,
		}
	}
	if parts.tail == "" {
		prefix := fmt.Sprintf("[... %d bytes dropped past retention cap ...]\n", parts.retainedStart)
		return notificationExcerpt{
			text:     limitWatchText(prefix+strings.ToValidUTF8(parts.head, "\uFFFD"), terminalExcerptMaxChars),
			complete: false,
		}
	}
	omitStart := parts.retainedStart + int64(len(parts.head))
	omitEnd := max(parts.totalBytes-int64(len(parts.tail)), omitStart)
	hint := shellNotificationElisionHint(omitEnd-omitStart, parts.retainedStart, omitStart, transcriptRef, reader)
	headText := strings.ToValidUTF8(parts.head, "\uFFFD")
	tailText := strings.ToValidUTF8(parts.tail, "\uFFFD")
	var b strings.Builder
	b.WriteString(headText)
	if headText != "" && !strings.HasSuffix(headText, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString(hint)
	b.WriteByte('\n')
	b.WriteString(tailText)
	return notificationExcerpt{text: limitWatchText(b.String(), terminalExcerptMaxChars), complete: false}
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

// attachFailedShellEvidence fills a failed shell job's excerpt with the
// first failure-marker lines from its retained output. A failed command
// prints its findings mid-run, in exactly the bytes the head+tail excerpt
// elides, so the notice must carry them separately; a complete excerpt
// already shows the whole output inline. Both live delivery and daemon-restart
// replay route through this, so a pending notification keeps its evidence
// across a restart.
func attachFailedShellEvidence(excerpt *notificationExcerpt, path string, n jobNotification, rec *jobstore.JobRecord, visibleStart int64) {
	// Only a genuinely failed command carries failure evidence. The exit code
	// alone cannot tell failures from stops: job_stop and run timeouts record
	// exit -1 exactly like a crash signal does, and an administratively
	// stopped job's log is not failure evidence. Status draws the line the
	// notification body and the iOS card already draw: a nonzero exit and a
	// crash-signal kill are failures; a stop is not.
	failed := rec.Status == jobstore.StatusCommandExitedNonzero || rec.Status == jobstore.StatusCommandKilled
	if !failed || excerpt.complete {
		return
	}
	excerpt.failureLines = failedJobFailureLines(path, n, rec, visibleStart)
}

// failedJobFailureLines returns the first failure-marker lines from a failed
// job's retained output, searched from the reader's visible start so the
// notice never shows bytes the model cannot retrieve. The visible window is
// read and validated once — the per-window reader re-validates the whole file
// for every 16 KiB page a search touches, and a synchronous completion notice
// must not hash the log once per page — then searched in place under the same
// limits read_transcript's output_match uses, so the block and the search it
// teaches surface the same matches. The partial first line is skipped exactly
// as every reader skips it. Each match leads with its marker line so row
// previews name the failure, keeps a verbose run's assertion printed ahead of
// the marker from its Before context, and then its terminalShellFailureContext
// lines of what printed under it; a line already emitted under an earlier
// match's context is not repeated, so the block never spends its byte budget
// on duplicates. Emitted lines are clipped to the block's per-line cap with
// a marker-aware window, so a marker deep inside a huge line stays visible
// in one slot. Lines and the whole block are capped. A marker-free log or
// unreadable output returns "".
func failedJobFailureLines(path string, n jobNotification, rec *jobstore.JobRecord, visibleStart int64) string {
	target := localJobRetainedTarget{
		JobID:      n.JobID,
		Record:     rec,
		OutputPath: path,
	}
	snapshot, err := readLocalJobOutputWindowSnapshot(path, visibleStart, int(rec.OutputBytes-visibleStart))
	if err != nil {
		return ""
	}
	if err := validateLocalJobRetainedTotal(target, snapshot.TotalBytes); err != nil {
		return ""
	}
	envelope, err := searchRetainedOutput(
		artifactSearchSource{reader: bytes.NewReader(snapshot.Content), total: int64(len(snapshot.Content))},
		retainedSearchOptions{
			Regexp:            failureMarkerRe,
			SkipPartialPrefix: snapshot.RetainedStartPartial && visibleStart == snapshot.RetainedStart,
			MaxMatches:        terminalShellFailureHits,
			ContextLines:      terminalShellFailureContext,
		},
	)
	if err != nil {
		return ""
	}
	var b strings.Builder
	emitted := make(map[int]bool, len(envelope.Matches))
	for _, match := range envelope.Matches {
		// The marker leads its group so row previews name the failure; a
		// verbose run's assertion rides in from the match's Before context.
		lines := make([]string, 0, 1+len(match.Before)+len(match.After))
		offsets := make([]int, 0, cap(lines))
		lines = append(lines, match.Line)
		offsets = append(offsets, match.LineOffset)
		for i, line := range match.Before {
			if !assertionContextRe.MatchString(line) {
				continue
			}
			lines = append(lines, line)
			offsets = append(offsets, match.LineOffset-len(match.Before)+i)
		}
		lines = append(lines, match.After...)
		for i := range match.After {
			offsets = append(offsets, match.LineOffset+1+i)
		}
		for i, line := range lines {
			// Adjacent matches sit inside each other's context window; a line
			// already emitted under an earlier match is skipped by its offset.
			if emitted[offsets[i]] {
				continue
			}
			emitted[offsets[i]] = true
			line = failureEvidenceLine(line, terminalShellFailureLineChars)
			if b.Len()+len(line)+1 > terminalShellFailureBytes {
				return b.String()
			}
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// failureEvidenceLine bounds one failure-block line to limit characters,
// keeping the diagnostic visible: a plain head-truncate would show only the
// prefix when the marker sits deep in a long line, so a line whose marker
// starts past the limit windows around the marker instead. Every original
// line stays exactly one line — a standalone truncation marker would take
// a context slot from the details printed under the assertion.
func failureEvidenceLine(line string, limit int) string {
	if len(line) <= limit {
		return line
	}
	loc := failureMarkerRe.FindStringIndex(line)
	if len(loc) < 2 || loc[0] < limit {
		// 3 bytes of room for the ellipsis, byte-wise like the window below,
		// so the emit loop's cap never re-truncates the line
		return line[:limit-3] + "…"
	}
	start := max(loc[0]-80, 0)
	// leave room for the leading ellipsis byte-wise so the emit loop's cap
	// never re-truncates the window
	end := start + limit - 3
	if end >= len(line) {
		return "…" + line[start:]
	}
	return "…" + line[start:end]
}

func notificationTranscriptRef(n jobNotification) string {
	if n.TranscriptRef != "" {
		return n.TranscriptRef
	}
	if n.JobID != "" {
		return "job:" + n.JobID
	}
	return ""
}

// escapeNotificationText makes text safe to interpolate into a
// <job-notification> wrapper, in two steps. First, invalid UTF-8 (job output
// and agent-composed text carry no encoding guarantee) is replaced with
// U+FFFD via strings.ToValidUTF8, so the returned block is always valid
// UTF-8. Before 522f25ab9, attribute values were rendered with fmt's %q verb,
// which escapes invalid UTF-8 as a side effect; that commit switched
// attributes to this function without also carrying over the ToValidUTF8 call
// the body-text call sites already had, so a raw invalid byte in a value like
// a job's Reason reached the rendered block unescaped (the
// FuzzShellNotificationRenderProgram regression corpus catches it). Second, &
// < > " are HTML-entity-escaped so the content cannot prematurely close an
// attribute value, close the opening tag early, terminate the block via a
// literal </job-notification>, or forge a second block. & is escaped first so
// the other entities are not themselves escaped a second time.
// decodeNotificationAttributeEntities in the shared TypeScript parser is the
// paired decoder.
func escapeNotificationText(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, `"`, "&quot;")
	return s
}

// escapeNotificationBody makes text safe to interpolate into the body of a
// notification wrapper. Escape & first to preserve literal entity text, then
// < to prevent forged tags. The shared TypeScript decodeNotificationEntities
// decodes exactly those two entities once. Quotes and > stay literal because
// body text is not inside a quoted attribute. Invalid UTF-8 becomes U+FFFD.
func escapeNotificationBody(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	return s
}

// withNotificationNote appends a watch's note to a rendered notification body.
// The note is the watch's own prose payload — the reason the model armed it —
// so every fire shows it back, whatever the watch triggers on.
func withNotificationNote(body, note string) string {
	if note == "" {
		return body
	}
	return body + "\nNote: " + escapeNotificationBody(note)
}

// notificationAttr renders one key="value" wrapper attribute with value
// escaped by escapeNotificationText, so a delimiter inside value cannot move
// the opening tag's own boundary (the web parser's tag match is naive about
// quoting and stops at the first literal '>').
func notificationAttr(key, value string) string {
	return key + `="` + escapeNotificationText(value) + `"`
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
func formatJobNotificationBlock(n jobNotification, excerpt notificationExcerpt, reader transcriptReaderMode) string {
	block := formatJobNotificationBody(n, excerpt, reader)
	if n.ownMessageHops > 0 {
		block += "\n" + ownMessageNotice(n.ownMessageHops)
	}
	if n.backstopFires > 0 {
		block += "\n" + watchBackstopNotice(n.OriginWatchID, n.backstopFires)
	}
	return block
}

// formatJobNotificationBody renders the <job-notification> block itself.
func formatJobNotificationBody(n jobNotification, excerpt notificationExcerpt, reader transcriptReaderMode) string {
	if n.WatchSend != nil {
		attrs := []string{
			notificationAttr("job_id", n.JobID),
			`event="watch_send"`,
			notificationAttr("delivery_id", n.WatchSend.DeliveryID),
			notificationAttr("trigger", n.Reason),
		}
		return fmt.Sprintf("<job-notification %s>\n%s\n</job-notification>",
			strings.Join(attrs, " "), escapeNotificationBody(n.watchSendFrame))
	}

	event := n.Status
	if event == "" {
		event = "running"
	}

	attrs := []string{
		notificationAttr("job_id", n.JobID),
		notificationAttr("event", event),
		notificationAttr("job_type", n.JobType),
		notificationAttr("description", n.Description),
		notificationAttr("status", n.Status),
		notificationAttr("reason", n.Reason),
	}
	// The intent attribute is always present, even empty: an explicit empty
	// value marks a post-split block whose caller gave no rationale, so the
	// parser can trust the description attr as a producer gloss and never
	// as the old display-label fallback (which shipped the raw command and
	// has no intent attr at all).
	attrs = append(attrs,
		notificationAttr("intent", n.Intent),
		notificationAttr("output_bytes", strconv.FormatInt(n.OutputBytes, 10)),
	)
	if n.Status == string(jobstore.StatusExhausted) {
		attrs = append(attrs,
			notificationAttr("budget", n.ExhaustionBudget),
			notificationAttr("limit", strconv.Itoa(n.ExhaustionLimit)),
			notificationAttr("resumable", strconv.FormatBool(n.Resumable != nil && *n.Resumable)),
		)
	}
	if n.ExitCode != nil {
		attrs = append(attrs, notificationAttr("exit_code", strconv.Itoa(*n.ExitCode)))
	}
	if n.TranscriptRef != "" {
		attrs = append(attrs, notificationAttr("transcript_ref", n.TranscriptRef))
	}
	// A job-targeted fire, teardown notice, or send-rail diagnostic carries
	// no timer WatchID, but its originating watch rides OriginWatchID — emit
	// it so a reader can identify which watch to inspect or clear. Timers
	// keep their existing emit path below; the WatchID guard keeps the two
	// from ever doubling the attribute.
	if n.OriginWatchID != "" && n.WatchID == "" {
		attrs = append(attrs, notificationAttr("watch_id", n.OriginWatchID))
	}
	if n.Status == jobNotificationEventWatch && n.JobID == "" {
		if n.WatchID != "" {
			attrs = append(attrs, notificationAttr("watch_id", n.WatchID))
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
		if n.isLongRunningJobsReminder() {
			return fmt.Sprintf("<job-notification %s>\n%s\n</job-notification>", strings.Join(attrs, " "), escapeNotificationBody(n.Note))
		}
		body := fmt.Sprintf("Watch event triggered: %s.", escapeNotificationBody(n.Reason))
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
					// the failure lines with the same pattern the evidence block
					// matched, rather than paging the whole log into context. The
					// pattern concatenates in raw, not quoted with %q, so its
					// backslashes reach the model as the regex they are.
					instruction = fmt.Sprintf("The retained output is searchable; search failures with read_transcript(transcript_ref=%q, ", ref) +
						`output_match="` + failureMarkerRe.String() + `", context_lines=5) instead of paging the whole log.`
				}
			}
		case transcriptReaderNested:
			// The code_mode_only surface rejects a plain read_transcript call;
			// its reader is served inside run_code as tools.read_transcript.
			// The pattern rides in a JavaScript string literal, where an
			// unescaped \b is a backspace, so it is quoted for the bridge and
			// the reader receives the same regex the evidence block matched.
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
	// The failure-lines block rides inside the excerpt section: the web and
	// native cards parse the body from "excerpt:" onward, so evidence placed
	// before it would reach the model but never the card. Its own excerpt
	// label closes the block, so preview consumers can split the bounded
	// diagnostic from the log excerpt that follows.
	if excerpt.failureLines != "" {
		body += "\nexcerpt:\nfirst failure lines:\n" + escapeNotificationBody(excerpt.failureLines)
		if excerpt.text != "" {
			body += "\nexcerpt:\n" + escapeNotificationBody(excerpt.text)
		}
	} else if excerpt.text != "" {
		body += "\nexcerpt:\n" + escapeNotificationBody(excerpt.text)
	}
	return fmt.Sprintf(
		"<job-notification %s>\n%s\n</job-notification>",
		strings.Join(attrs, " "),
		body,
	)
}
