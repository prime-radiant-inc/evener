package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/cappedoutput"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
)

func registerShellTools(reg *tool.Registry, s *Session, deps *toolDeps) error {
	// shell
	if err := deps.register(reg, tool.RegisteredTool{
		Definition: tool.DefShell(),
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			shellArgs, err := parseShellToolArgs(ctx, args)
			if err != nil {
				return "", err
			}
			if err := s.refuseSleepOnlyShell(shellArgs.Command); err != nil {
				return "", err
			}
			// Resolve shellArgs.WorkingDir (the raw, possibly-relative model-supplied
			// cwd, or "" if omitted) against env now, once, for both the streaming and
			// buffered dispatch paths below. Recorded on the job (see
			// shellArgs.WorkingDir doc) for the manage_worktree remove/sweep live-work
			// guard (liveWorkUnder) regardless of whether the model chose it.
			resolvedWorkingDir, err := resolveShellWorkingDir(env, shellArgs.WorkingDir)
			if err != nil {
				return "", err
			}
			shellArgs.WorkingDir = resolvedWorkingDir
			if shellArgs.Mode == shellModeDetached {
				return runDetachedShell(ctx, env, s, shellArgs)
			}
			if se, ok := env.(execenv.StreamingExecutor); ok {
				if s == nil || s.jobManager == nil {
					return "", errors.New("shell jobs require an initialized JobManager")
				}
				shellArgs = applyShellTimeoutPolicy(deps, shellArgs)
				return marshalShellToolResultForMode(runShell(ctx, s.jobManager, se, shellArgs), shellToolResultMaxChars(reg), shellToolResultMaxLines(reg), s.cfg.TurnEndsProcess, s.resultToolName(), s.cfg.ToolsOnly, s.cfg.ToolsOnlyChild)
			}
			return runBufferedShell(ctx, env, deps, shellArgs)
		},
	}); err != nil {
		return err
	}

	return nil
}

var errDetachedShellTimeout = errors.New(`invalid_request: timeout_ms cannot be combined with mode "detached" because detached processes outlive the session without a runtime timer; use mode "background" for a timed background command or omit timeout_ms to launch detached`)

func parseShellToolArgs(ctx context.Context, args map[string]any) (shellArgs, error) {
	mode, err := parseShellMode(args)
	if err != nil {
		return shellArgs{}, err
	}
	parsed := shellArgs{
		Command:     fmt.Sprint(args["command"]),
		Description: tool.StringArg(args, "description"),
		// The registry stripped intent from args before dispatch; recover it
		// from the exec context (see tool.IntentFromContext).
		Intent:     tool.IntentFromContext(ctx),
		Mode:       mode,
		Background: mode == shellModeBackground,
		// WorkingDir is the raw model-supplied cwd, if any; "" means omitted. It is
		// resolved (relative paths joined against env.WorkingDirectory(), validated
		// against the active command policy) by resolveShellWorkingDir before
		// dispatch, which also supplies the env.WorkingDirectory() fallback.
		WorkingDir: tool.StringArg(args, "cwd"),
	}
	if strings.IndexByte(parsed.Command, 0) >= 0 {
		return shellArgs{}, errors.New("shell command contains an embedded NUL byte (0x00); in JavaScript template literals \\x00 and \\0 evaluate to literal NUL bytes, so use String.raw`...`, escape as \\\\x00/\\\\0, or write scripts via write_file")
	}
	var ok bool
	if parsed.MaxRuntimeMS, ok = tool.IntArg(args, "max_runtime_ms"); !ok {
		parsed.MaxRuntimeMS = 0
	}
	if parsed.MaxRuntimeMS < 0 {
		return shellArgs{}, errors.New("max_runtime_ms must be non-negative")
	}
	if parsed.MaxRuntimeMS > 0 && parsed.MaxRuntimeMS < minShellMaxRuntimeMS {
		parsed.MaxRuntimeMS = minShellMaxRuntimeMS
	}
	// Nested run_code tools.shell({ timeout_ms }) supplies an explicit per-command
	// deadline via context so direct DefShell schema stays untouched. Give the
	// foreground block window a small grace margin above MaxRuntimeMS so the
	// explicit deadline kills and reports timed_out: true instead of auto-backgrounding.
	if outerCallID, _ := ctx.Value(ctxOuterToolCallID).(string); outerCallID != "" {
		parsed.NotifyOnKeptSync = true
	}
	if nestedMS, ok := nestedShellTimeoutMSFromContext(ctx); ok && nestedMS > 0 {
		if parsed.Mode == shellModeDetached {
			return shellArgs{}, errDetachedShellTimeout
		}
		if parsed.MaxRuntimeMS == 0 || nestedMS < parsed.MaxRuntimeMS {
			parsed.MaxRuntimeMS = nestedMS
		}
		if parsed.Mode == shellModeForeground {
			parsed.WaitForRuntimeDeadline = true
			parsed.BlockTimeoutMS = min(parsed.MaxRuntimeMS+5000, job.MaxBlockTimeoutMS)
		}
	}
	return parsed, nil
}

func parseShellMode(args map[string]any) (shellMode, error) {
	raw, exists := args["mode"]
	if !exists {
		return shellModeForeground, nil
	}
	value, ok := raw.(string)
	if !ok {
		return "", errors.New(`mode must be one of "foreground", "background", or "detached"`)
	}
	switch shellMode(value) {
	case shellModeForeground, shellModeBackground, shellModeDetached:
		return shellMode(value), nil
	default:
		return "", errors.New(`mode must be one of "foreground", "background", or "detached"`)
	}
}

// resolveShellWorkingDir defaults an omitted cwd to the working directory,
// resolves relative paths against it, and checks explicit paths against the
// environment's command boundary and the filesystem before spawning. Off
// sessions permit cwd outside the workspace; confined policies keep their scope.
// Errors name the resolved path so the caller can correct the actual target.
func resolveShellWorkingDir(env execenv.ExecutionEnvironment, raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return env.WorkingDirectory(), nil
	}
	abs := raw
	if !filepath.IsAbs(abs) {
		abs = filepath.Join(env.WorkingDirectory(), abs)
	}
	abs = filepath.Clean(abs)
	if rb, ok := env.(execenv.CommandWorkingDirectoryBoundary); ok {
		if err := rb.EnsureCommandWorkingDirectory(abs); err != nil {
			return "", fmt.Errorf("cwd %q resolves to %s, which escapes the sandbox: %w; run the command with `cd %s && <command>` instead", raw, abs, err, shellSingleQuote(abs))
		}
	}
	if info, err := os.Stat(abs); err != nil || !info.IsDir() {
		if looksLikeShellFragment(raw) {
			return "", fmt.Errorf("cwd %q is not a directory: %w", raw, errShellCwdIsCommand)
		}
		return "", fmt.Errorf("cwd %q resolves to %s, which does not exist or is not a directory: %w", raw, abs, errShellCwdNotFound)
	}
	return abs, nil
}

var (
	// errShellCwdNotFound: cwd names no existing directory.
	errShellCwdNotFound = errors.New("cwd directory not found")
	// errShellCwdIsCommand: cwd holds shell syntax that did not resolve to a
	// directory. The model meant to put it in command.
	errShellCwdIsCommand = errors.New("cwd takes one directory path; put cd, redirections and pipelines in command")
)

// looksLikeShellFragment reports whether a cwd value that failed path
// validation reads as shell syntax: an operator, or whitespace-separated
// words led by a common command name. The command list stays short so a
// missing directory with spaces in its name keeps the ordinary error.
func looksLikeShellFragment(raw string) bool {
	if strings.ContainsAny(raw, "|&;<>`") || strings.Contains(raw, "$(") {
		return true
	}
	fields := strings.Fields(raw)
	return len(fields) > 1 && shellCommandWords[fields[0]]
}

var shellCommandWords = map[string]bool{
	"cd": true, "ls": true, "git": true, "sed": true, "grep": true, "cat": true,
	"find": true, "echo": true, "head": true, "tail": true, "awk": true,
	"mkdir": true, "rm": true, "cp": true, "mv": true, "make": true,
	"go": true, "npm": true, "test": true, "pwd": true,
}

// shellSingleQuote returns s as one literal word for a POSIX shell. The
// suggested cwd comes from the model, so its bytes must never run as shell
// syntax when the caller follows the suggestion.
func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

type detachedShellToolResult struct {
	Type   string `json:"type"`
	Mode   string `json:"mode"`
	Status string `json:"status"`
	PID    int    `json:"pid"`
}

func runDetachedShell(ctx context.Context, env execenv.ExecutionEnvironment, s *Session, args shellArgs) (tool.StateResult, error) {
	detacher, ok := env.(execenv.DetachedExecutor)
	if !ok {
		return tool.StateResult{}, execenv.ErrDetachUnsupported
	}
	started, err := detacher.DetachCommand(ctx, args.Command, args.WorkingDir, nil)
	if err != nil {
		return tool.StateResult{}, err
	}
	if started.PID <= 0 {
		return tool.StateResult{}, errors.New("detached command started without a valid pid")
	}
	if s != nil {
		s.recordDetachedProcess(started)
	}
	state := detachedShellToolResult{Type: "shell", Mode: string(shellModeDetached), Status: "started", PID: started.PID}
	b, _ := json.Marshal(state)
	sv := map[string]any{
		"type":   state.Type,
		"mode":   state.Mode,
		"status": state.Status,
		"pid":    state.PID,
	}
	return tool.StateResult{Output: string(b), State: state, StructuredValue: sv}, nil
}

// detachSupportedBy reports whether env can disown a command, through the
// optional execenv.DetachSupportReporter capability. An environment that does
// not report is treated as unable: the shell schema must not advertise a mode
// DetachCommand will refuse.
func detachSupportedBy(env execenv.ExecutionEnvironment) bool {
	reporter, ok := env.(execenv.DetachSupportReporter)
	return ok && reporter.DetachSupported()
}

// shellToolForDiagnostics returns the shell tool whose repair and schema-error
// prose preparation renders. Validation still uses the registry's compiled
// schema, so a mode:"detached" call passes preparation and reaches
// DetachCommand's refusal; this copy only replaces the mode property those
// diagnostics describe, because they must not list a mode this environment
// refuses (issue #4422). It preserves the registry's intent parameter, and
// returns every other tool and every capable environment unchanged.
func (s *Session) shellToolForDiagnostics(t *tool.RegisteredTool) *tool.RegisteredTool {
	if t == nil || t.Definition.Name != "shell" || detachSupportedBy(s.currentEnv()) {
		return t
	}
	mode := tool.ShellModeProperty(false)
	// Two shallow maps are enough: preparation only reads the nested schema
	// values, and replacing the mode property is the sole difference.
	properties := make(map[string]any, len(t.Definition.Parameters["properties"].(map[string]any)))
	maps.Copy(properties, t.Definition.Parameters["properties"].(map[string]any))
	properties["mode"] = mode
	params := make(map[string]any, len(t.Definition.Parameters))
	maps.Copy(params, t.Definition.Parameters)
	params["properties"] = properties
	narrowed := *t
	narrowed.Definition.Parameters = params
	return &narrowed
}

const (
	shellToolResultDefaultMaxChars = 6_000
	shellToolResultMinJSONChars    = 800
	minShellMaxRuntimeMS           = 1000
	maxShellStructuredBytes        = 256 << 10
)

func enforceShellToolJSONLimit(reg *tool.Registry) {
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

func shellToolResultMaxChars(reg *tool.Registry) int {
	if reg == nil {
		return shellToolResultDefaultMaxChars
	}
	registered := reg.Get("shell")
	if registered == nil || registered.Limit.MaxChars <= 0 {
		return shellToolResultDefaultMaxChars
	}
	if registered.Limit.MaxChars < shellToolResultMinJSONChars {
		return shellToolResultMinJSONChars
	}
	return registered.Limit.MaxChars
}

// shellToolResultMaxLines returns the registry line bound for shell output, or
// 0 when the registry imposes none.
func shellToolResultMaxLines(reg *tool.Registry) int {
	if reg == nil {
		return 0
	}
	registered := reg.Get("shell")
	if registered == nil {
		return 0
	}
	return registered.Limit.MaxLines
}

func marshalShellToolResult(res shellResult, maxChars, maxLines int, turnEndsProcess bool, resultToolName string) (tool.StateResult, error) {
	return marshalShellToolResultForMode(res, maxChars, maxLines, turnEndsProcess, resultToolName, false, false)
}

func marshalShellToolResultForMode(res shellResult, maxChars, maxLines int, turnEndsProcess bool, resultToolName string, noResultTool, noAutoWake bool) (tool.StateResult, error) {
	// complete-or-handle (spec §0.6): within-bound results carry a settle
	// closure. Apply both layers — ride-whole budget (shellRideWholeBytes)
	// and tool-result char bound (maxChars) — to decide keep vs discard.
	if res.settle != nil {
		return marshalCompleteOrHandleResult(res, maxChars, maxLines, turnEndsProcess)
	}

	out := shellToolResult{
		JobID:           res.JobID,
		Type:            res.Type,
		Status:          res.Status,
		Reason:          shellStringPtrOrNil(res.Reason),
		Mode:            string(shellModeForeground),
		TimedOut:        res.TimedOut,
		WaitElapsedMS:   res.WaitElapsedMS,
		ExitCode:        res.ExitCode,
		TotalBytes:      res.TotalBytes,
		DroppedBytes:    res.DroppedBytes,
		TurnEndsProcess: turnEndsProcess,
		ResultToolName:  resultToolName,
		NoResultTool:    noResultTool,
		NoAutoWake:      noAutoWake,
	}
	if res.RunningInBackground {
		out.Mode = string(shellModeBackground)
	}
	if !res.RunningInBackground || res.Output != "" {
		preview := res.Output
		truncated := res.Truncated
		if res.RunningInBackground && res.JobID != "" && maxChars > 0 {
			chromeRunes := len([]rune(formatShellResult(out)))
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
		Output: formatShellResult(out),
		State:  out,
		// A failed shell status means the machinery could not launch or
		// finalize the command; the model and the no-progress signal must see
		// that as a failed call, not a successful mutation.
		IsError:         res.Status == string(jobstore.StatusFailed),
		StructuredValue: shellStructuredValue(res, out),
	}, nil
}

// marshalCompleteOrHandleResult implements spec §0.6 for within-bound shell
// completions. It checks both layers:
//
//  1. Ride-whole budget (shellRideWholeBytes): output > 6KB cannot ride whole
//     in the inline result.
//  2. Tool-result char bound (maxChars): marshaled JSON > bound also exceeds.
//
// If either layer triggers → settle(true) keeps the delayed job (durable),
// returns a truncated tail + job_id. Otherwise → settle(false) discards the
// delayed job (ephemeral), returns complete output inline with no job_id.
func marshalCompleteOrHandleResult(res shellResult, maxChars, maxLines int, turnEndsProcess bool) (tool.StateResult, error) {
	falseVal := false
	out := shellToolResult{
		Type:            res.Type,
		Status:          res.Status,
		Reason:          shellStringPtrOrNil(res.Reason),
		Mode:            string(shellModeForeground),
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
	renderedInline := formatShellResult(out)
	renderedLines := strings.Count(renderedInline, "\n") + 1
	disp := shellResultDisposition(len(res.Output), len([]rune(renderedInline)), maxChars, renderedLines, maxLines, shellRideWholeBytes)
	if !disp.Keep {
		_ = res.settle(false)
		return tool.StateResult{
			Output: renderedInline,
			State:  out,
			// A failed shell status means the machinery could not finalize
			// the command; the model and the no-progress signal must see that
			// as a failed call, not a successful mutation.
			IsError:         res.Status == string(jobstore.StatusFailed),
			StructuredValue: shellStructuredValue(res, out),
		}, nil
	}

	// Keep: output cannot ride whole inline. Commit + finalize the delayed job.
	jobID := res.settle(true)
	out.JobID = jobID
	out.OutputStatus = outputWindowStatus(res.TotalBytes, res.DroppedBytes, true)

	// The model sees only a small head+tail digest + the job_id; it reads the rest
	// through the job transcript_ref. The full output is retained in the durable job.
	// Reserve the rendered footer (and its newline) from the character bound and
	// count it against the line bound so the registry never truncates away the
	// digest's omission marker and offset_bytes hint.
	out.Output = nil
	footer := formatShellResult(out)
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
	rendered := formatShellResult(out)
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
	}, nil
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

func shellStructuredValue(res shellResult, out shellToolResult) map[string]any {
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

func jsonCharLen(b []byte) int {
	return len([]rune(string(b)))
}

// formatShellResult renders a shell result as plain text for the model: the
// command output (a digest when windowed), then a bracketed footer carrying the
// structured signals — exit code, timeout/background status, the job_id to page a
// windowed or backgrounded job, and any retention-cap loss. The full structured
// result rides alongside as StateResult.State for the hub.
func formatShellResult(out shellToolResult) string {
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
	backgrounded := out.Mode == string(shellModeBackground) && out.JobID != ""
	promoted := backgrounded && out.TimedOut
	directBackground := backgrounded && !promoted

	var foot []string
	if out.ExitCode != nil && out.Mode != string(shellModeBackground) && !runTimeout {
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
		b.WriteString(systemReminder(formatBackgroundShellReminder(out, promoted)))
		b.WriteByte(' ')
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
func formatBackgroundShellReminder(out shellToolResult, promoted bool) string {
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

type shellToolResult struct {
	JobID    string  `json:"job_id,omitempty"`
	Type     string  `json:"type"`
	Status   string  `json:"status"`
	Reason   *string `json:"reason"`
	Mode     string  `json:"mode"`
	TimedOut bool    `json:"timed_out"`
	// WaitElapsedMS is the measured foreground wait (milliseconds) for a
	// promoted command; see shellResult.WaitElapsedMS. Zero for every other
	// result, so it is omitted from the JSON.
	WaitElapsedMS int64   `json:"wait_elapsed_ms,omitempty"`
	ExitCode      *int    `json:"exit_code,omitempty"`
	Output        *string `json:"output,omitempty"`
	Truncated     *bool   `json:"truncated,omitempty"`
	TotalBytes    int64   `json:"total_bytes,omitempty"`
	DroppedBytes  int64   `json:"dropped_bytes,omitempty"`
	OutputStatus  string  `json:"output_status,omitempty"`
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

func shellStringPtrOrNil(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func applyShellTimeoutPolicy(deps *toolDeps, args shellArgs) shellArgs {
	if deps == nil || deps.cmdTimeouts == nil {
		return args
	}
	defTimeout, maxTimeout := deps.cmdTimeouts()
	timeout := defTimeout
	if args.BlockTimeoutMS > 0 {
		timeout = args.BlockTimeoutMS
	}
	if maxTimeout > 0 && timeout > maxTimeout {
		timeout = maxTimeout
	}
	args.BlockTimeoutMS = timeout
	return args
}

func runBufferedShell(ctx context.Context, env execenv.ExecutionEnvironment, deps *toolDeps, args shellArgs) (tool.StructuredResult, error) {
	if args.Mode == shellModeDetached {
		return tool.StructuredResult{}, errors.New("invalid_request: detached execution is not yet available")
	}
	// A non-streaming environment has no job manager, so it cannot background a
	// command; making that explicit beats silently running it in the foreground.
	if args.Background {
		return tool.StructuredResult{}, errors.New("invalid_request: background requires a streaming execution environment")
	}
	args = applyShellTimeoutPolicy(deps, args)
	timeout := args.BlockTimeoutMS
	timeoutParam := "max_runtime_ms"
	if args.MaxRuntimeMS > 0 && (timeout == 0 || args.MaxRuntimeMS < timeout) {
		timeout = args.MaxRuntimeMS
	}
	res, err := env.ExecCommand(ctx, args.Command, timeout, args.WorkingDir, nil)

	// Return a line-oriented tool output so line truncation works as intended for shell output.
	var b strings.Builder
	if strings.TrimSpace(res.Stdout) != "" {
		b.WriteString(res.Stdout)
		if !strings.HasSuffix(res.Stdout, "\n") {
			b.WriteString("\n")
		}
	}
	if strings.TrimSpace(res.Stderr) != "" {
		b.WriteString(res.Stderr)
		if !strings.HasSuffix(res.Stderr, "\n") {
			b.WriteString("\n")
		}
	}
	if errors.Is(err, context.Canceled) && !res.TimedOut {
		b.WriteString("[ERROR: Command was canceled before completion. Partial output is shown above.]\n")
	} else if res.TimedOut {
		fmt.Fprintf(&b, "[ERROR: Command timed out after %dms. Partial output is shown above.\nYou can retry with a longer timeout by setting the %s parameter.]\n", timeout, timeoutParam)
	}
	fmt.Fprintf(&b, "exit_code=%d duration_ms=%d timed_out=%t\n", res.ExitCode, res.DurationMS, res.TimedOut)

	var stopStatus jobstore.Status
	if errors.Is(err, context.Canceled) && !res.TimedOut {
		stopStatus = jobstore.StatusCancelled
	}
	var waitErr error
	if err != nil && !errors.Is(err, execenv.ErrOutputTruncated) {
		_, isExitErr := errors.AsType[*exec.ExitError](err)
		_, isStartRefusal := errors.AsType[*execenv.CommandStartError](err)
		if !isExitErr && !isStartRefusal {
			waitErr = err
		}
	}
	status, _ := job.TerminalDecision(stopStatus, "", res.ExitCode, "", res.TimedOut, waitErr)

	var combined string
	switch {
	case res.Stdout == "":
		combined = res.Stderr
	case res.Stderr == "":
		combined = res.Stdout
	case strings.HasSuffix(res.Stdout, "\n"):
		combined = res.Stdout + res.Stderr
	default:
		combined = res.Stdout + "\n" + res.Stderr
	}
	captureTruncated := res.StdoutTruncated || res.StderrTruncated || errors.Is(err, execenv.ErrOutputTruncated)
	sv := map[string]any{
		"output":    boundShellStructuredOutput(combined, maxShellStructuredBytes),
		"stdout":    boundShellStructuredOutput(res.Stdout, maxShellStructuredBytes),
		"stderr":    boundShellStructuredOutput(res.Stderr, maxShellStructuredBytes),
		"status":    string(status),
		"mode":      string(shellModeForeground),
		"exit_code": res.ExitCode,
		"truncated": len(combined) > maxShellStructuredBytes || captureTruncated,
		"timed_out": res.TimedOut,
	}
	if !captureTruncated {
		sv["total_bytes"] = int64(len(res.Stdout) + len(res.Stderr))
	}
	return tool.StructuredResult{
		Output: b.String(),
		Value:  sv,
	}, err
}
