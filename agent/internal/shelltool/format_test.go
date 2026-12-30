package shelltool

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
)

func shellFooterFields(t *testing.T, footer string) []string {
	t.Helper()
	if !strings.HasPrefix(footer, "[") || !strings.HasSuffix(footer, "]") {
		t.Fatalf("expected bracketed shell footer, got %q", footer)
	}
	fields := strings.Split(footer[1:len(footer)-1], " · ")
	for _, field := range fields {
		if strings.TrimSpace(field) == "" {
			t.Fatalf("empty field in shell footer %q", footer)
		}
	}
	return fields
}

// A foreground promotion preserves the measured wait and the durable job.
func TestFormatShellResultPromotionFooter(t *testing.T) {
	t.Parallel()
	ordinary := State{Type: "shell", Mode: "foreground", Status: string(jobstore.StatusStopped), TimedOut: true}
	timeout := shellFooterFields(t, ordinary.Format())
	ordinary.TimedOut = false
	if len(timeout) != 1 || ordinary.Format() != "" {
		t.Fatalf("ordinary foreground timeout = %q, without timeout = %q", timeout, ordinary.Format())
	}

	reason := "foreground_timeout"
	output := "partial output\n"
	state := State{
		JobID:         "job_promoted",
		Type:          "shell",
		Status:        string(jobstore.StatusRunning),
		Reason:        &reason,
		Mode:          "background",
		TimedOut:      true,
		WaitElapsedMS: 120000,
		Output:        &output,
	}
	route := fmt.Sprintf(`read_transcript(transcript_ref=%q)`, "job:"+state.JobID)
	wait := regexp.MustCompile(`\b2m\b`)
	background := func(s State) (string, []string) {
		t.Helper()
		got := s.Format()
		reminder, footer, ok := strings.Cut(got, "</system-reminder> ")
		if !ok || !strings.HasPrefix(reminder, output+"<system-reminder>") || strings.Contains(got, timeout[0]) {
			t.Fatalf("background result = %q, ordinary timeout signal = %q", got, timeout[0])
		}
		const yield = `communicate(next="log_quietly_and_end_turn"`
		if strings.Contains(reminder, yield) == s.NoResultTool || strings.Contains(footer, yield) {
			t.Fatalf("background result route (no result tool: %t) = %q", s.NoResultTool, got)
		}
		if strings.Contains(reminder, route) || wait.MatchString(reminder) {
			t.Fatalf("promotion fields leaked into reminder %q", reminder)
		}
		return reminder, shellFooterFields(t, footer)
	}

	_, auto := background(state)
	if len(auto) != 4 || !wait.MatchString(auto[0]) || auto[1] != route || !strings.HasSuffix(auto[3], state.JobID) {
		t.Fatalf("promoted job fields = %q", auto)
	}
	shorter := state
	shorter.WaitElapsedMS = 90000
	_, shortWait := background(shorter)
	if shortWait[0] != wait.ReplaceAllString(auto[0], "1m30s") || !slices.Equal(shortWait[1:], auto[1:]) {
		t.Fatalf("promotion fields for 120s = %q, 90s = %q", auto, shortWait)
	}
	direct := state
	direct.TimedOut, direct.Reason, direct.WaitElapsedMS = false, nil, 0
	reminder, running := background(direct)
	if len(running) != 1 || running[0] == auto[3] || !strings.HasSuffix(running[0], state.JobID) ||
		!strings.Contains(reminder, "job:"+state.JobID) || strings.Contains(running[0], route) || wait.MatchString(running[0]) {
		t.Fatalf("direct background reminder = %q, fields = %q", reminder, running)
	}

	// Automatic notification adds guidance to the same manual waiting instructions.
	state.NoAutoWake = true
	_, manual := background(state)
	if len(manual) != 4 || !slices.Equal(auto[:2], manual[:2]) || auto[3] != manual[3] ||
		auto[2] == manual[2] || !strings.HasSuffix(auto[2], manual[2]) {
		t.Fatalf("promotion fields: auto=%q, manual=%q", auto, manual)
	}
	state.Notice = Notice{TurnEndsProcess: true}
	if _, oneShot := background(state); !slices.Equal(oneShot, manual) {
		t.Fatalf("one-shot promotion fields = %q, manual = %q", oneShot, manual)
	}
	state.Notice = Notice{NoResultTool: true}
	autoReminder, autoWithoutTool := background(state)
	state.NoAutoWake = true
	manualReminder, manualWithoutTool := background(state)
	if autoReminder == manualReminder || !slices.Equal(autoWithoutTool, auto) || !slices.Equal(manualWithoutTool, manual) {
		t.Fatalf("promotion without result tool: auto=%q %q, manual=%q %q", autoReminder, autoWithoutTool, manualReminder, manualWithoutTool)
	}
}

// TestFormatShellResultBackgroundReminderOneShot pins #2644: the background-job
// reminder must not promise a wake that a one-shot run cannot deliver. Under
// `evener run` (TurnEndsProcess) the process exits once the turn's work drains,
// and a background job still running then is stopped unless a job_watch is set.
// The serve-mode reminder keeps its notify-and-wake wording.
func TestFormatShellResultBackgroundReminderOneShot(t *testing.T) {
	t.Parallel()
	fgTimeoutReason := "foreground_timeout"
	cases := []struct {
		name string
		res  State
	}{
		{
			name: "direct",
			res: State{
				JobID:  "job_direct",
				Type:   "shell",
				Status: string(jobstore.StatusRunning),
				Mode:   "background",
			},
		},
		{
			name: "promoted",
			res: State{
				JobID:         "job_promoted",
				Type:          "shell",
				Status:        string(jobstore.StatusRunning),
				Reason:        &fgTimeoutReason,
				Mode:          "background",
				TimedOut:      true,
				WaitElapsedMS: 120000,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reason := ""
			if tc.res.Reason != nil {
				reason = *tc.res.Reason
			}
			res := Result{
				JobID:               tc.res.JobID,
				Type:                tc.res.Type,
				Status:              tc.res.Status,
				Reason:              reason,
				RunningInBackground: true,
				TimedOut:            tc.res.TimedOut,
				WaitElapsedMS:       tc.res.WaitElapsedMS,
			}

			normal := Render(res, 30000, 0, Notice{}).Output
			if !strings.Contains(normal, "<system-reminder>") || !strings.Contains(normal, "</system-reminder>") {
				t.Fatalf("serve-mode reminder = %q, want <system-reminder> wrapper", normal)
			}
			if strings.Contains(normal, "job_watch") {
				t.Fatalf("serve-mode reminder = %q, must not mention the one-shot job_watch remedy", normal)
			}
			if !strings.Contains(normal, tc.res.JobID) {
				t.Fatalf("serve-mode result = %q, want job id %q", normal, tc.res.JobID)
			}
			for _, token := range []string{
				"job:" + tc.res.JobID,
				`next="log_quietly_and_end_turn"`,
			} {
				if !strings.Contains(normal, token) {
					t.Fatalf("serve-mode reminder = %q, want API contract token %q", normal, token)
				}
			}

			oneShot := Render(res, 30000, 0, Notice{TurnEndsProcess: true}).Output
			for _, token := range []string{
				"<system-reminder>",
				"</system-reminder>",
				"job:" + tc.res.JobID,
				"job_watch",
				`operation="create"`,
				fmt.Sprintf(`source=%q`, tc.res.JobID),
				"progress_interval_ms",
				"output_match",
				`next="log_quietly_and_end_turn"`,
			} {
				if !strings.Contains(oneShot, token) {
					t.Fatalf("one-shot reminder = %q, want API contract token %q", oneShot, token)
				}
			}
			// The progress-watch and quiet-yield sequence must be gated on
			// needing completion, with output_match named for readiness wakes
			// (e.g., local servers that should not hold one-shot drain open).
			before, after, _ := strings.Cut(oneShot, `next="log_quietly_and_end_turn"`)
			if !strings.Contains(before, "progress_interval_ms") || !strings.Contains(after, "output_match") {
				t.Fatalf("one-shot wait and readiness sequence = %q", oneShot)
			}

			// A realistic 39-char job ID plus >8 MiB retention overflow and
			// preview output must still fit inside shellToolResultMinJSONChars
			// (800 runes) without losing the retention notice or wait calls.
			overflowRes := res
			overflowRes.JobID = "job_035514ILLd2AItKGBsTeAf_5W7EwEDzQi0B"
			overflowRes.Output = strings.Repeat("x", 600)
			overflowRes.TotalBytes = 108 * 1024 * 1024
			overflowRes.DroppedBytes = 100 * 1024 * 1024
			overflowOut := Render(overflowRes, shellToolResultMinJSONChars, 0, Notice{TurnEndsProcess: true})
			if gotRunes := len([]rune(overflowOut.Output)); gotRunes > shellToolResultMinJSONChars {
				t.Fatalf("one-shot retention-overflow output = %d runes, want <= %d: %q", gotRunes, shellToolResultMinJSONChars, overflowOut.Output)
			}
			for _, token := range []string{
				overflowRes.JobID,
				strconv.FormatInt(overflowRes.DroppedBytes, 10),
				fmt.Sprintf(`job_watch(operation="create", source=%q, progress_interval_ms=180000)`, overflowRes.JobID),
				`communicate(next="log_quietly_and_end_turn", content=`,
				"output_match",
			} {
				if !strings.Contains(overflowOut.Output, token) {
					t.Fatalf("one-shot retention-overflow output missing %q: %q", token, overflowOut.Output)
				}
			}

			// The tool-result reminder must never emit a literal <job-notification
			// tag; reserve that wire frame strictly for delivered notifications.
			if strings.Contains(oneShot, "<job-notification") {
				t.Fatalf("one-shot reminder = %q, must not contain literal <job-notification frame tag", oneShot)
			}
			if strings.Contains(normal, "<job-notification") {
				t.Fatalf("serve-mode reminder = %q, must not contain literal <job-notification frame tag", normal)
			}

			namedOut := Render(res, 30000, 0, Notice{TurnEndsProcess: true, ResultToolName: "reply_parent"})
			if !strings.Contains(namedOut.Output, `reply_parent(next="log_quietly_and_end_turn"`) {
				t.Fatalf("custom result tool reminder = %q, want reply_parent call", namedOut.Output)
			}
		})
	}
}

func runTimeoutFields(t *testing.T, output *string) []string {
	t.Helper()
	exitCode := -1
	footer := func(status jobstore.Status, reason string) []string {
		t.Helper()
		got := State{
			Type:     "shell",
			Status:   string(status),
			Reason:   &reason,
			Mode:     "foreground",
			ExitCode: &exitCode,
			Output:   output,
		}.Format()
		if output != nil {
			if !strings.HasPrefix(got, *output) {
				t.Fatalf("%s lost output %q: %q", reason, *output, got)
			}
			got = strings.TrimPrefix(got, *output)
		}
		return shellFooterFields(t, got)
	}
	timedOut := footer(jobstore.StatusStopped, "run_timeout")
	cancelled := footer(jobstore.StatusStopped, "cancelled")
	killed := footer(jobstore.StatusCommandKilled, "killed_by_signal")
	code := strconv.Itoa(exitCode)
	exitField, ok := strings.CutSuffix(killed[0], code)
	if !ok || exitField == "" || len(killed) != 1 || !slices.Equal(killed, cancelled) || strings.Contains(killed[0], "max_runtime_ms") {
		t.Fatalf("ordinary terminal fields: killed=%q, cancelled=%q", killed, cancelled)
	}
	if !strings.Contains(timedOut[0], "max_runtime_ms") {
		t.Fatalf("run_timeout fields = %q", timedOut)
	}
	for _, field := range timedOut {
		if strings.HasPrefix(field, exitField) || strings.Contains(field, code) {
			t.Fatalf("run_timeout fields = %q, ordinary exit = %q", timedOut, killed)
		}
	}
	return timedOut
}

// A runtime stop must hide the synthetic exit code.
func TestFormatShellResultRunTimeoutFooter(t *testing.T) {
	t.Parallel()
	output := "built most of the way\n"
	if fields := runTimeoutFields(t, &output); len(fields) != 1 {
		t.Fatalf("run_timeout fields = %q", fields)
	}
}

// TestFormatShellResultRunTimeoutZeroOutputFooter pins the zero-output case of
// a genuine run_timeout stop: the footer must additionally say the process
// produced no output before the limit, since a silent process may simply
// still have been working (e.g. compiling).
func TestFormatShellResultRunTimeoutZeroOutputFooter(t *testing.T) {
	t.Parallel()
	empty := ""
	output := "partial\n"
	silent := runTimeoutFields(t, nil)
	emptyOutput := runTimeoutFields(t, &empty)
	withOutput := runTimeoutFields(t, &output)
	if len(silent) != 2 || !slices.Equal(silent[:1], withOutput) || silent[1] == silent[0] || !slices.Equal(silent, emptyOutput) {
		t.Fatalf("run_timeout fields: silent=%q, empty=%q, with output=%q", silent, emptyOutput, withOutput)
	}
}

func TestFormatQuietWindow(t *testing.T) {
	t.Parallel()
	tests := []struct {
		window time.Duration
		want   string
	}{
		{time.Minute, "1m"},
		{10 * time.Minute, "10m"},
		{30 * time.Second, "30s"},
		{90 * time.Second, "1m30s"},
		{50 * time.Millisecond, "50ms"},
		{0, "0s"},
	}
	for _, tc := range tests {
		if got := formatQuietWindow(tc.window); got != tc.want {
			t.Errorf("formatQuietWindow(%v) = %q, want %q", tc.window, got, tc.want)
		}
	}
}
