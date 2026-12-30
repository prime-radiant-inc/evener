package shelltool

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/internal/cappedoutput"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
)

const (
	// shellRideWholeBytes is the ride-whole threshold: completed output at or below
	// this rides back inline (ephemeral, no durable job); above it the output
	// becomes a navigable handle (job_id + a small peek tail). Kept small so the
	// tool manages the agent's context instead of auto-injecting large output.
	shellRideWholeBytes         = 6 * 1024
	DefaultMaxChars             = 6_000
	shellToolResultMinJSONChars = 800
	maxShellStructuredBytes     = 256 << 10
)

func EnforceJSONLimit(reg *tool.Registry) {
	if reg == nil {
		return
	}
	registered := reg.Get("shell")
	if registered == nil || registered.Limit.MaxChars >= shellToolResultMinJSONChars {
		return
	}
	reg.OverrideLimits(map[string]schema.ToolOutputLimit{
		"shell": {MaxChars: shellToolResultMinJSONChars},
	})
}

func MaxChars(reg *tool.Registry) int {
	if reg == nil {
		return DefaultMaxChars
	}
	registered := reg.Get("shell")
	if registered == nil || registered.Limit.MaxChars <= 0 {
		return DefaultMaxChars
	}
	if registered.Limit.MaxChars < shellToolResultMinJSONChars {
		return shellToolResultMinJSONChars
	}
	return registered.Limit.MaxChars
}

// MaxLines returns the registry line bound for shell output, or
// 0 when the registry imposes none.
func MaxLines(reg *tool.Registry) int {
	if reg == nil {
		return 0
	}
	registered := reg.Get("shell")
	if registered == nil {
		return 0
	}
	return registered.Limit.MaxLines
}

type Result struct {
	JobID               string
	Type                string
	Status              string
	Reason              string
	RunningInBackground bool
	TimedOut            bool
	// WaitElapsedMS is the measured foreground wait for a promoted command:
	// how long the tool actually blocked before the wait bound expired and the
	// command became a durable background job. Zero for every non-promoted
	// result. It lets the model's pacing arithmetic use the real wait
	// (~max_wait_ms) rather than the command's intended duration (#501).
	WaitElapsedMS int64
	ExitCode      *int
	Output        string
	Truncated     bool
	TotalBytes    int64
	DroppedBytes  int64
	// Settle is non-nil when the command finished within its max_wait_ms bound.
	// Calling Settle(true) commits the delayed job (making it durable) and
	// finalizes it, returning its job_id. Calling Settle(false) discards the
	// delayed job (ephemeral result). See complete-or-handle invariant (spec §0.6).
	Settle func(keep bool) string `json:"-"`
}

type DetachedState struct {
	Type   string `json:"type"`
	Mode   string `json:"mode"`
	Status string `json:"status"`
	PID    int    `json:"pid"`
}

func DetachedResult(pid int) (tool.StateResult, error) {
	if pid <= 0 {
		return tool.StateResult{}, errors.New("detached command started without a valid pid")
	}
	state := DetachedState{Type: "shell", Mode: string(Detached), Status: "started", PID: pid}
	b, _ := json.Marshal(state)
	sv := map[string]any{
		"type":   state.Type,
		"mode":   state.Mode,
		"status": state.Status,
		"pid":    state.PID,
	}
	return tool.StateResult{Output: string(b), State: state, StructuredValue: sv}, nil
}

// Render settles completed foreground jobs once and projects their bounded
// output, structured value and wire state together.
func Render(res Result, maxChars, maxLines int, notice Notice) tool.StateResult {
	if res.Settle != nil {
		return marshalCompleteOrHandleResult(res, maxChars, maxLines, notice.TurnEndsProcess)
	}

	out := State{
		JobID:         res.JobID,
		Type:          res.Type,
		Status:        res.Status,
		Reason:        shellStringPtrOrNil(res.Reason),
		Mode:          string(Foreground),
		TimedOut:      res.TimedOut,
		WaitElapsedMS: res.WaitElapsedMS,
		ExitCode:      res.ExitCode,
		TotalBytes:    res.TotalBytes,
		DroppedBytes:  res.DroppedBytes,
		Notice:        notice,
	}
	if res.RunningInBackground {
		out.Mode = string(Background)
	}
	if !res.RunningInBackground || res.Output != "" {
		preview := res.Output
		truncated := res.Truncated
		if res.RunningInBackground && res.JobID != "" && maxChars > 0 {
			chromeRunes := len([]rune(out.Format()))
			previewBudget := maxChars - chromeRunes - 1
			if runes := []rune(preview); len(runes) > previewBudget {
				if previewBudget <= 0 {
					preview = ""
				} else {
					preview = string(runes[len(runes)-previewBudget:])
				}
				truncated = true
			}
		}
		out.Output = &preview
		out.Truncated = &truncated
		out.OutputStatus = outputWindowStatus(res.TotalBytes, res.DroppedBytes, truncated)
	}
	return tool.StateResult{
		Output: out.Format(),
		State:  out,
		// A failed shell status means the machinery could not launch or
		// finalize the command; the model and the no-progress signal must see
		// that as a failed call, not a successful mutation.
		IsError:         res.Status == string(jobstore.StatusFailed),
		StructuredValue: shellStructuredValue(res, out),
	}
}

func marshalCompleteOrHandleResult(res Result, maxChars, maxLines int, turnEndsProcess bool) tool.StateResult {
	falseVal := false
	out := State{
		Type:            res.Type,
		Status:          res.Status,
		Reason:          shellStringPtrOrNil(res.Reason),
		Mode:            string(Foreground),
		TimedOut:        res.TimedOut,
		ExitCode:        res.ExitCode,
		Output:          &res.Output,
		Truncated:       &falseVal,
		TotalBytes:      res.TotalBytes,
		DroppedBytes:    res.DroppedBytes,
		TurnEndsProcess: turnEndsProcess,
	}

	out.OutputStatus = outputWindowStatus(res.TotalBytes, res.DroppedBytes, false)

	// Three checks decide keep vs ephemeral: the ride-whole byte budget, the
	// rendered char bound (maxChars), and the rendered line bound (maxLines).
	// Any overflow keeps a durable job so the model receives a bounded digest
	// and job ref; otherwise return the complete output inline and discard.
	renderedInline := out.Format()
	renderedLines := strings.Count(renderedInline, "\n") + 1
	disp := shellResultDisposition(len(res.Output), len([]rune(renderedInline)), maxChars, renderedLines, maxLines, shellRideWholeBytes)
	if !disp.Keep {
		_ = res.Settle(false)
		return tool.StateResult{
			Output: renderedInline,
			State:  out,
			// A failed shell status means the machinery could not finalize
			// the command; the model and the no-progress signal must see that
			// as a failed call, not a successful mutation.
			IsError:         res.Status == string(jobstore.StatusFailed),
			StructuredValue: shellStructuredValue(res, out),
		}
	}

	// Keep: output cannot ride whole inline. Commit + finalize the delayed job.
	jobID := res.Settle(true)
	out.JobID = jobID
	out.OutputStatus = outputWindowStatus(res.TotalBytes, res.DroppedBytes, true)

	// The model sees only a small head+tail digest + the job_id; it reads the rest
	// through the job transcript_ref. The full output is retained in the durable job.
	// Reserve the rendered footer (and its newline) from the character bound and
	// count it against the line bound so the registry never truncates away the
	// digest's omission marker and offset_bytes hint.
	out.Output = nil
	footer := out.Format()
	charBudget := 0
	if maxChars > 0 {
		charBudget = max(maxChars-(len([]rune(footer))+1), 1)
	}
	ref := ""
	if jobID != "" {
		ref = jobstore.ShellTranscriptRef(jobID)
	}
	digest := jobview.InlineDigest(res.Output, res.TotalBytes, res.DroppedBytes, maxLines, charBudget, ref)
	peekTruncated := true
	out.Output = &digest
	out.Truncated = &peekTruncated
	rendered := out.Format()
	if maxLines == 1 {
		// With a one-line limit, put the marker and footer on the same line so
		// the registry keeps exit status, job reference, and offset_bytes together.
		rendered = strings.TrimSuffix(digest, "\n") + " " + footer
	}
	isErr := res.Status == string(jobstore.StatusFailed)
	var uncachedTurnOutput string
	// Every disp.Keep completion (byte, char, or line bound) replaces rendered
	// with a compact digest, so every retained foreground completion receives a
	// bounded one-turn preview before folding to that digest on the next turn.
	if !isErr && ref != "" && len(res.Output) > 0 && maxLines != 1 {
		uncachedTurnOutput = jobview.OneTurnPreview(res.Output, res.TotalBytes, res.DroppedBytes, ref, footer)
	}
	return tool.StateResult{
		Output:             rendered,
		UncachedTurnOutput: uncachedTurnOutput,
		State:              out,
		IsError:            isErr,
		StructuredValue:    shellStructuredValue(res, out),
	}
}

// boundShellStructuredOutput returns s unchanged when within maxBytes, or a
// UTF-8-safe head+tail excerpt with an explicit omission marker strictly within
// maxBytes.
func boundShellStructuredOutput(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	const maxMarkerBytes = 64
	if maxBytes <= maxMarkerBytes {
		return runetrim.Cut(s, maxBytes)
	}
	bodyBudget := maxBytes - maxMarkerBytes
	headBudget := bodyBudget / 2
	tailBudget := bodyBudget - headBudget
	head := runetrim.Cut(s, headBudget)
	tail := runetrim.TrimLeadingPartialString(s[len(s)-tailBudget:])
	omitted := len(s) - len(head) - len(tail)
	return head + fmt.Sprintf(cappedoutput.OmissionMarker, omitted) + tail
}

func shellStructuredValue(res Result, out State) map[string]any {
	structuredOut := boundShellStructuredOutput(res.Output, maxShellStructuredBytes)
	sv := map[string]any{
		"output":      structuredOut,
		"status":      out.Status,
		"mode":        out.Mode,
		"truncated":   len(res.Output) > maxShellStructuredBytes || res.DroppedBytes > 0 || res.Truncated,
		"total_bytes": res.TotalBytes,
		"timed_out":   out.TimedOut || res.Reason == "run_timeout",
	}
	if out.ExitCode != nil {
		sv["exit_code"] = *out.ExitCode
	}
	if out.JobID != "" {
		sv["job_id"] = out.JobID
		sv["transcript_ref"] = "job:" + out.JobID
	}
	return sv
}

// shellSettleDisposition is the keep-vs-discard decision for a within-bound
// shell completion (spec §6.4c). Keep reports whether the delayed job must be
// retained; EmbedExceeded, CharBoundExceeded, and LineBoundExceeded attribute
// why. The reasons are mutually exclusive in that priority order.
type shellSettleDisposition struct{ Keep, EmbedExceeded, CharBoundExceeded, LineBoundExceeded bool }

// shellResultDisposition decides whether a within-bound shell completion must
// keep its delayed job. rawOutputBytes is the byte length of the full output;
// renderedRuneLen and renderedLines are the rune and line counts of the
// rendered tool result. Output larger than rideWholeBytes cannot ride whole
// inline (EmbedExceeded); otherwise overflowing positive maxChars
// (CharBoundExceeded) or positive maxLines (LineBoundExceeded) keeps the job.
func shellResultDisposition(rawOutputBytes, renderedRuneLen, maxChars, renderedLines, maxLines, rideWholeBytes int) shellSettleDisposition {
	embedExceeded := rawOutputBytes > rideWholeBytes
	charBoundExceeded := !embedExceeded && maxChars > 0 && renderedRuneLen > maxChars
	lineBoundExceeded := !embedExceeded && !charBoundExceeded && maxLines > 0 && renderedLines > maxLines
	return shellSettleDisposition{
		Keep:              embedExceeded || charBoundExceeded || lineBoundExceeded,
		EmbedExceeded:     embedExceeded,
		CharBoundExceeded: charBoundExceeded,
		LineBoundExceeded: lineBoundExceeded,
	}
}

// outputWindowStatus classifies an output window for the model: "all_retained"
// when the returned window is the whole retained log, "windowed" when the full
// log is retained but only a slice was returned (read the rest via the job
// transcript_ref), and "evicted" when the oldest bytes were permanently dropped
// past the retention cap. It describes the WINDOW, not the job lifecycle — a
// running job whose window covers everything-so-far still reports "all_retained".
func outputWindowStatus(_, dropped int64, truncated bool) string {
	if dropped > 0 {
		return "evicted"
	}
	if truncated {
		return "windowed"
	}
	return "all_retained"
}

func shellStringPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
