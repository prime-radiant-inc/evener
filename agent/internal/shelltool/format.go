package shelltool

import (
	"fmt"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
)

type State struct {
	JobID    string  `json:"job_id,omitempty"`
	Type     string  `json:"type"`
	Status   string  `json:"status"`
	Reason   *string `json:"reason"`
	Mode     string  `json:"mode"`
	TimedOut bool    `json:"timed_out"`
	// WaitElapsedMS is the measured foreground wait (milliseconds) for a
	// promoted command; see Result.WaitElapsedMS. Zero for every other
	// result, so it is omitted from the JSON.
	WaitElapsedMS int64   `json:"wait_elapsed_ms,omitempty"`
	ExitCode      *int    `json:"exit_code,omitempty"`
	Output        *string `json:"output,omitempty"`
	Truncated     *bool   `json:"truncated,omitempty"`
	TotalBytes    int64   `json:"total_bytes,omitempty"`
	DroppedBytes  int64   `json:"dropped_bytes,omitempty"`
	OutputStatus  string  `json:"output_status,omitempty"`
	Notice        `json:"-"`
}

// Notice selects background guidance without changing the wire state.
type Notice struct {
	// TurnEndsProcess marks a one-shot run (`evener run`, and any delegate that
	// inherits it): the process exits once this turn's work drains, so an
	// unwatched background job is stopped rather than left to notify later. It
	// selects the background reminder wording and is presentation-only, never
	// part of the structured result the hub sees.
	TurnEndsProcess bool `json:"-"`
	// ResultToolName is the session's active result tool name for background
	// reminder copy; presentation-only and never serialized.
	ResultToolName string `json:"-"`
	// NoResultTool marks a ToolsOnly session that has no result tool so
	// background reminders tell the model to end its turn without calling a tool.
	NoResultTool bool `json:"-"`
	// NoAutoWake marks a ToolsOnlyChild session whose delegated run has no
	// background wake loop so background reminders never promise an auto-wake.
	NoAutoWake bool `json:"-"`
}

// Format renders a shell result as plain text for the model: the
// command output (a digest when windowed), then a bracketed footer carrying the
// structured signals — exit code, timeout/background status, the job_id to page a
// windowed or backgrounded job, and any retention-cap loss. The full structured
// result rides alongside as StateResult.State for the hub.
func (out State) Format() string {
	var b strings.Builder
	if out.Output != nil && *out.Output != "" {
		b.WriteString(*out.Output)
		if !strings.HasSuffix(*out.Output, "\n") {
			b.WriteByte('\n')
		}
	}
	// runTimeout is a genuine stopped/run_timeout terminal result (job-control.md
	// §"Defaults and timeout semantics"): the process was still running after
	// max_runtime_ms, so evener killed it. That is not the command failing on its
	// own and exit_code is a sentinel for it (job-control.md:802), so the footer
	// must not present it as an ordinary exit.
	runTimeout := out.Status == string(jobstore.StatusStopped) && out.Reason != nil && *out.Reason == "run_timeout"
	// promoted is the foreground-wait-timeout promotion (job-control.md:210,214):
	// the command itself did not time out — the foreground wait did, and the
	// command keeps running as a durable background job.
	backgrounded := out.Mode == string(Background) && out.JobID != ""
	promoted := backgrounded && out.TimedOut
	directBackground := backgrounded && !promoted

	var foot []string
	if out.ExitCode != nil && out.Mode != string(Background) && !runTimeout {
		foot = append(foot, fmt.Sprintf("exit %d", *out.ExitCode))
	}
	if out.TimedOut && !promoted {
		foot = append(foot, "timed out")
	}
	switch {
	case runTimeout:
		foot = append(foot, "stopped by evener's runtime limit (max_runtime_ms) — not a command failure")
		if out.Output == nil || *out.Output == "" {
			foot = append(foot, "no output before the limit — it may still have been working, e.g. compiling")
		}
	case promoted:
		guidance := "completion arrives by notification — do not relaunch or poll"
		if out.NoAutoWake || out.TurnEndsProcess {
			guidance = "do not relaunch or poll"
		}
		foot = append(foot,
			foregroundWaitEndedLine(out.WaitElapsedMS),
			fmt.Sprintf("read_transcript(transcript_ref=%q)", "job:"+out.JobID),
			guidance,
		)
	case directBackground:
		// The identifying footer is appended after optional retention details so
		// the job ID remains at the absolute tail.
	case out.JobID != "":
		foot = append(foot, "output windowed", fmt.Sprintf("read_transcript(transcript_ref=%q)", "job:"+out.JobID))
	}
	if out.DroppedBytes > 0 {
		foot = append(foot, fmt.Sprintf("%d bytes dropped (retention cap)", out.DroppedBytes))
	}
	if promoted {
		foot = append(foot, "still running as "+out.JobID)
	} else if directBackground {
		foot = append(foot, "running in background as "+out.JobID)
	}
	if backgrounded {
		b.WriteString("<system-reminder>")
		b.WriteString(formatBackgroundShellReminder(out, promoted))
		b.WriteString("</system-reminder> ")
	}
	if len(foot) > 0 {
		b.WriteString("[")
		b.WriteString(strings.Join(foot, " · "))
		b.WriteString("]")
	}
	return strings.TrimRight(b.String(), "\n")
}

// formatBackgroundShellReminder explains auto-backgrounding, stdout/pipe
// buffering, automatic job-notification surfacing, and the exact waiting
// contract for both one-shot and persistent sessions.
func formatBackgroundShellReminder(out State, promoted bool) string {
	var lead string
	if promoted {
		lead = "Still running (not failed; quiet output is often stdout/pipe buffering)."
	} else {
		lead = fmt.Sprintf("Running in background (log job:%s).", out.JobID)
	}
	if out.NoResultTool {
		if out.NoAutoWake {
			return lead + " Nothing wakes this run automatically. Collect results before ending your turn. If the job is still pending, tell the parent and include the job ID."
		}
		if out.TurnEndsProcess {
			return fmt.Sprintf(
				`%s This one-shot run can exit and stop unwatched jobs. If you need completion, call job_watch(operation="create", source=%q, progress_interval_ms=180000), then work or end your turn without calling a tool (no sleep/polling/killing). Use output_match instead to wake when ready.`,
				lead, out.JobID,
			)
		}
		return lead + ` Completion notifies and wakes you automatically; do other work or end your turn without calling a tool instead of sleep/polling/killing.`
	}
	resultTool := out.ResultToolName
	if resultTool == "" {
		resultTool = tool.DefaultResultToolName
	}
	if out.TurnEndsProcess {
		return fmt.Sprintf(
			`%s This one-shot run can exit and stop unwatched jobs. If you need completion, call job_watch(operation="create", source=%q, progress_interval_ms=180000), then work or call %s(next="log_quietly_and_end_turn", content="Waiting.") (no sleep/polling/killing). Use output_match instead to wake when ready.`,
			lead, out.JobID, resultTool,
		)
	}
	return fmt.Sprintf(
		`%s Completion notifies and wakes you automatically; do other work or call %s(next="log_quietly_and_end_turn", content="Waiting.") instead of sleep/polling/killing.`,
		lead, resultTool,
	)
}

// foregroundWaitEndedLine is the promoted-command footer line. When the caller
// measured the foreground wait, it states how long the tool actually blocked
// (e.g. "after 2m") so the model's pacing arithmetic uses the real wait
// rather than the command's intended duration (#501). Without a measured wait
// it keeps the unqualified wording.
func foregroundWaitEndedLine(waitElapsedMS int64) string {
	if waitElapsedMS <= 0 {
		return "the foreground wait ended, not the command"
	}
	return fmt.Sprintf("the foreground wait ended after %s, not the command",
		formatQuietWindow(time.Duration(waitElapsedMS)*time.Millisecond))
}

// formatQuietWindow abbreviates whole minutes without rounding a measured wait.
func formatQuietWindow(window time.Duration) string {
	if window >= time.Minute && window%time.Minute == 0 {
		return fmt.Sprintf("%dm", window/time.Minute)
	}
	return window.String()
}
