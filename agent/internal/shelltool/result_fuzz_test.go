//go:build evenerfuzz

package shelltool

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/supervision/job"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// FuzzCtShellResultDisposition drives shellResultDisposition — the keep-vs-discard
// decision core lifted out of marshalCompleteOrHandleResult — over adversarial
// size inputs. Oracles: determinism; Keep matches the three-check predicate;
// the three reasons are mutually exclusive (embed short-circuits char-bound,
// which short-circuits line-bound); Keep monotone non-decreasing in output
// size, rendered length, and rendered line count; and Keep==false implies all
// sub-limits are satisfied.
func FuzzCtShellResultDisposition(f *testing.F) {
	f.Add(0, 0, 0, 1, 0, 6144)
	f.Add(100000, 50, 6000, 10, 120, 6144)
	f.Add(500, 100, 20, 10, 120, 6144)
	f.Add(1200, 1200, 6000, 151, 120, 6144)
	f.Add(9000, 5, 0, 1, 120, 6144)

	f.Fuzz(func(t *testing.T, rawOutputBytes, renderedRuneLen, maxChars, renderedLines, maxLines, rideWholeBytes int) {
		// Bound magnitudes so the +1 monotonicity probes cannot overflow int.
		rawOutputBytes %= 1 << 30
		renderedRuneLen %= 1 << 30
		maxChars %= 1 << 30
		renderedLines %= 1 << 30
		maxLines %= 1 << 30
		rideWholeBytes %= 1 << 30

		disp := shellResultDisposition(rawOutputBytes, renderedRuneLen, maxChars, renderedLines, maxLines, rideWholeBytes)
		if disp2 := shellResultDisposition(rawOutputBytes, renderedRuneLen, maxChars, renderedLines, maxLines, rideWholeBytes); disp != disp2 {
			t.Fatalf("non-deterministic: %+v vs %+v", disp, disp2)
		}

		wantKeep := rawOutputBytes > rideWholeBytes || (maxChars > 0 && renderedRuneLen > maxChars) || (maxLines > 0 && renderedLines > maxLines)
		if disp.Keep != wantKeep {
			t.Fatalf("Keep=%v want %v (raw=%d rendered=%d maxChars=%d lines=%d maxLines=%d ride=%d)",
				disp.Keep, wantKeep, rawOutputBytes, renderedRuneLen, maxChars, renderedLines, maxLines, rideWholeBytes)
		}
		reasons := 0
		for _, r := range []bool{disp.EmbedExceeded, disp.CharBoundExceeded, disp.LineBoundExceeded} {
			if r {
				reasons++
			}
		}
		if reasons > 1 {
			t.Fatalf("multiple reasons attributed: %+v", disp)
		}
		if !disp.Keep {
			if reasons != 0 {
				t.Fatalf("no keep but a reason set: %+v", disp)
			}
			if rawOutputBytes > rideWholeBytes {
				t.Fatalf("no keep but embed limit exceeded: %+v", disp)
			}
			if maxChars > 0 && renderedRuneLen > maxChars {
				t.Fatalf("no keep but char bound exceeded: %+v", disp)
			}
			if maxLines > 0 && renderedLines > maxLines {
				t.Fatalf("no keep but line bound exceeded: %+v", disp)
			}
		}
		// Monotone non-decreasing in rawOutputBytes, renderedRuneLen, and renderedLines.
		if disp.Keep {
			if !shellResultDisposition(rawOutputBytes+1, renderedRuneLen, maxChars, renderedLines, maxLines, rideWholeBytes).Keep {
				t.Fatalf("Keep regressed when raw output grew")
			}
			if !shellResultDisposition(rawOutputBytes, renderedRuneLen+1, maxChars, renderedLines, maxLines, rideWholeBytes).Keep {
				t.Fatalf("Keep regressed when rendered length grew")
			}
			if !shellResultDisposition(rawOutputBytes, renderedRuneLen, maxChars, renderedLines+1, maxLines, rideWholeBytes).Keep {
				t.Fatalf("Keep regressed when rendered lines grew")
			}
		}
	})
}

// FuzzShellMarshalProgram drives result marshaling and the start-only context
// adapter. Settlement is a local recorder, so this target cannot create a job.
func FuzzShellMarshalProgram(f *testing.F) {
	f.Add(uint8(0), "ok", 0, 30000)
	f.Add(uint8(1), strings.Repeat("x", shellRideWholeBytes+1), 1, 30000)
	f.Add(uint8(2), "unicode-世界", 2, 800)
	f.Add(uint8(3), "", 3, 0)

	f.Fuzz(func(t *testing.T, flags uint8, output string, exitCode, maxChars int) {
		if len(output) > shellRideWholeBytes*2 {
			output = output[:shellRideWholeBytes*2]
		}
		maxChars %= 40000
		settles := make([]bool, 0, 1)
		res := Result{
			Type: string(jobstore.JobShell), Status: string(jobstore.StatusCompleted),
			Reason: "exit_zero", ExitCode: &exitCode, Output: output,
			TotalBytes: int64(len(output)), DroppedBytes: int64(flags >> 5),
		}
		if flags&1 != 0 {
			res.Settle = func(keep bool) string {
				settles = append(settles, keep)
				if keep {
					return "job_kept"
				}
				return ""
			}
		} else {
			res.JobID = "job_running"
			res.RunningInBackground = flags&2 != 0
			res.Truncated = flags&4 != 0
			res.TimedOut = flags&8 != 0
		}
		got := Render(res, maxChars, 0, Notice{TurnEndsProcess: flags&16 != 0})
		state, ok := got.State.(State)
		if !ok {
			t.Fatalf("state type = %T", got.State)
		}
		if got.Output != state.Format() {
			t.Fatalf("render/state mismatch: %q %#v", got.Output, state)
		}
		if utf8.ValidString(output) && !utf8.ValidString(got.Output) {
			t.Fatalf("valid UTF-8 shell output rendered invalid UTF-8: %q", got.Output)
		}
		if res.RunningInBackground && maxChars > 0 && state.Output != nil && utf8.RuneCountInString(*state.Output) > maxChars {
			t.Fatalf("background output exceeds %d runes: %q", maxChars, *state.Output)
		}
		if res.Settle != nil && len(settles) != 1 {
			t.Fatalf("settle calls = %v", settles)
		}

		reg := tool.NewRegistry()
		if err := reg.Register(tool.RegisteredTool{
			Tool:  llm.Tool{Definition: tool.DefShell()},
			Limit: schema.ToolOutputLimit{MaxChars: maxChars},
			Exec:  func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return "", nil },
		}); err != nil {
			t.Fatalf("register shell limit probe: %v", err)
		}
		EnforceJSONLimit(reg)
		if got := MaxChars(reg); got < shellToolResultMinJSONChars {
			t.Fatalf("max chars = %d", got)
		}
		EnforceJSONLimit(nil)
		emptyReg := tool.NewRegistry()
		EnforceJSONLimit(emptyReg)
		_ = MaxChars(emptyReg)
		_ = MaxChars(nil)
		_ = job.ClampBlockTimeoutMS(exitCode)
		_ = job.FinalizeBackoff(exitCode & 15)

		key := struct{ name string }{"key"}
		parent := context.WithValue(context.Background(), key, "value")
		ctx, detach := job.NewStartOnlyContext(parent)
		if ctx.Value(key) != "value" {
			t.Fatal("context value not forwarded")
		}
		_, _ = ctx.Deadline()
		_ = ctx.Done()
		_ = ctx.Err()
		if flags&0x10 != 0 {
			ctx.Cancel(fmt.Errorf("scripted cancel"))
		} else {
			ctx.DetachAfterStart()
		}
		detach()
		_ = ctx.Err()
	})
}
