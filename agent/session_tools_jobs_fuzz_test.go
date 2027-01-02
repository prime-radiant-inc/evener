//go:build evenerfuzz

package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/clock"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	tooldefs "primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/fuzz/fault"
	"primeradiant.com/evener/fuzz/oracle"
	"primeradiant.com/evener/llm"
)

// This file fuzzes the job-tool surface in session_tools_jobs.go — the read /
// list / stop / watch tools an agent calls to inspect and control its jobs, plus
// the pure formatters those tools render through. Two targets split the surface
// by what property is truthful to assert:
//
//   - FuzzJobtoolsExec drives the STATEFUL tool handlers (jobListTool,
//     jobStopTool, jobWatchTool) against a real Session whose
//     jobstore is populated from fuzzed job/watch events, with fuzzed tool-call
//     args and a fuzzer-derived FAULT PLAN wired onto the store's append seams so
//     the persist-error branches (which adversarial input alone cannot reach) run.
//     Oracles: never-panic; the clean-error contract (a rejected call returns the
//     empty string and a non-nil error, never a partial value or a panic); a
//     success result is a well-formed StateResult whose State marshals to JSON;
//     and read-only tools are deterministic across back-to-back calls on an
//     unchanged store.
//
//   - FuzzJobtoolsFormat drives the PURE formatters (formatJobList, formatJobWatch,
//     formatJobStop, formatJobReadOutput) on fuzzed result structs, asserting they
//     are deterministic and never panic on adversarial field content that the exec
//     path rarely reaches (deep watch/delegate/recent-watch rows, every optional
//     pointer field set).
//
// The jobstore's afero-fs fault path (open/read/write/sync failures at the file
// layer) is owned by internal/jobstore/store_fault_fuzz_test.go, which can reach
// the unexported openFs seam. From the agent package the reachable effect seam is
// the appendEvent/appendEvents closure the jobManager persists through, so this
// harness injects fault.ErrInjected there — the same clean-error contract a real
// disk-write failure surfaces.

// jobtools_reader is a stable cursor over the fuzzer's bytes: out of bytes -> 0,
// so a short input decodes deterministically and a longer one is a strict
// superset (append new draws, never reorder, to keep the corpus meaning stable).
type jobtools_reader struct {
	data []byte
	pos  int
}

func (r *jobtools_reader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

// intn returns next() reduced into [0,n). n<=0 yields 0.
func (r *jobtools_reader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next()) % n
}

// booln draws a bool.
func (r *jobtools_reader) booln() bool { return r.next()%2 == 0 }

// str draws a short string from a fixed adversarial alphabet, so ids, reasons,
// commands, and grep patterns stay legible while still exercising escaping,
// unicode, and empty values.
func (r *jobtools_reader) str() string {
	n := r.intn(len(jobtools_strings))
	return jobtools_strings[n]
}

// bytesN draws up to n raw bytes for a job's output log.
func (r *jobtools_reader) bytesN(n int) []byte {
	if n <= 0 {
		return nil
	}
	out := make([]byte, r.intn(n))
	for i := range out {
		out[i] = r.next()
	}
	return out
}

// jobtools_strings is the adversarial value alphabet: empty, plain, whitespace,
// a path-traversal shape, unicode, a lone-surrogate-ish escape, a regex
// metacharacter run, and long-ish content, plus real job-id prefixes the tools
// special-case (dlg_/job_).
var jobtools_strings = []string{
	"",
	"job_a",
	"job_",
	"dlg_x",
	"self",
	"parent",
	"caller",
	"*",
	"  spaced  ",
	"../escape",
	"ünïçødé",
	"line1\nline2\nline3\n",
	"a(b|c)*d",
	"[",
	`"quoted"`,
	"stop_pending",
}

// jobtools_jobTypes / jobtools_statuses are the enum draws for seeded records.
var jobtools_jobTypes = []jobstore.JobType{jobstore.JobShell, "bogus"}
var jobtools_statuses = []jobstore.Status{
	jobstore.StatusRunning,
	jobstore.StatusCompleted,
	jobstore.StatusCommandExitedNonzero,
	jobstore.StatusCommandKilled,
	jobstore.StatusFailed,
	jobstore.StatusCancelled,
	jobstore.StatusStopped,
	"weird",
}

// jobtools_faultPlan trips sparse, deterministic persist faults from fuzzer
// bytes, mirroring fault.Schedule's ~1-in-4 cadence (whose trip() is unexported)
// so the success paths still run and the fuzzer explores interleavings of
// failure and progress. It returns fault.ErrInjected — the same generic disk
// fault the fs-level rig injects — honoring the append seam's contract (return an
// error OR delegate to the real store, never both).
type jobtools_faultPlan struct {
	plan []byte
	n    atomic.Uint64
}

func (p *jobtools_faultPlan) trip() error {
	if p == nil || len(p.plan) == 0 {
		return nil
	}
	i := p.n.Add(1) - 1
	if p.plan[int(i%uint64(len(p.plan)))]%4 != 0 {
		return nil
	}
	return fault.ErrInjected
}

// FuzzJobtoolsExec fuzzes the stateful job-tool handlers against a real Session
// seeded from fuzzed events, with fuzzed args and an injected persist-fault plan.
func FuzzJobtoolsExec(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1, 1, 0, 0, 0, 0, 2, 3, 5})
	f.Add([]byte{2, 0, 1, 3, 4, 1, 0, 0, 7, 9, 2, 5, 6, 8, 1, 1, 1})
	f.Add([]byte{3, 4, 2, 1, 0, 2, 5, 7, 9, 11, 13, 3, 3, 3, 3, 3, 0, 0, 0, 0, 200})
	f.Add([]byte{1, 3, 3, 0, 12, 5, 1, 1, 1, 1, 255, 255, 255, 255})

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &jobtools_reader{data: data}
		sess := newSession(t)
		jm := sess.jobManager

		// Deterministic clock so seeded timestamps and any now() reads are stable.
		freezeClock(jm)
		now := agenttest.ClockStart()

		// Seed 0..4 jobs from fuzzed events. Each is a started (+ maybe finished)
		// record owned by and visible to this session, with an optional on-disk
		// output log so the read/grep/line-slice windows have bytes to slice.
		nJobs := r.intn(5)
		seededIDs := make([]string, 0, nJobs)
		for i := 0; i < nJobs; i++ {
			jobID := "job_seed" + string(rune('a'+i))
			started := now
			startEv := jobstore.Event{
				Kind:             jobstore.EventJobStarted,
				TS:               now,
				JobID:            jobID,
				Type:             jobtools_jobTypes[r.intn(len(jobtools_jobTypes))],
				OwnerSessionID:   sess.ID(),
				VisibleToSession: sess.ID(),
				StartedAt:        &started,
				Command:          r.str(),
				Description:      r.str(),
			}
			if err := jm.Store().Append(startEv); err != nil {
				continue // a marshal/write hiccup on seeding is not the target
			}
			seededIDs = append(seededIDs, jobID)

			// Optional on-disk output within the temp-dir sandbox. The byte count
			// is recorded on the finished event below so the terminal
			// output-metadata check accepts it and the read/grep/line-slice
			// windows actually read content instead of short-circuiting on a
			// mismatch error.
			var outBytes int64
			if out := r.bytesN(96); len(out) > 0 {
				logPath := filepath.Join(jm.Dir(), "jobs", jobID+".log")
				if os.WriteFile(logPath, out, 0o644) == nil {
					outBytes = int64(len(out))
				}
			}

			if r.booln() {
				ended := now
				exit := r.intn(4) - 1
				finEv := jobstore.Event{
					Kind:        jobstore.EventJobFinished,
					TS:          now,
					JobID:       jobID,
					Status:      jobtools_statuses[r.intn(len(jobtools_statuses))],
					Reason:      r.str(),
					EndedAt:     &ended,
					ExitCode:    &exit,
					OutputBytes: outBytes,
					TerminalGen: jobstore.NewTerminalGeneration(),
				}
				_ = jm.Store().Append(finEv)
			}
		}

		ctx := context.Background()
		const maxChars = jobToolResultDefaultMaxChar

		// A job id the tools will operate on: a seeded one, or a fuzzed value that
		// drives the not-found / bad-prefix rejection branches.
		targetID := r.str()
		if len(seededIDs) > 0 && r.booln() {
			targetID = seededIDs[r.intn(len(seededIDs))]
		}

		// Determinism oracle (PRE-fault, read-only): job_list must render
		// byte-identically across back-to-back calls on an unchanged store. Faults
		// are armed only afterward, so this stays a pure read.
		listArgs := jobtools_listArgs(r)
		jobtools_assertReadDeterministic(t, func() (any, error) {
			return jobListTool(sess, jobtools_cloneArgs(listArgs), maxChars)
		})

		// Arm the persist-fault plan on the append seams.
		plan := &jobtools_faultPlan{plan: r.bytesN(16)}
		jm.SetTestHooks(jobmgr.TestHooks{
			WrapAppendEvent: func(origAppend func(jobstore.Event) error) func(jobstore.Event) error {
				return func(e jobstore.Event) error {
					if err := plan.trip(); err != nil {
						return err
					}
					return origAppend(e)
				}
			},
			WrapAppendEvents: func(origAppends func([]jobstore.Event) error) func([]jobstore.Event) error {
				return func(es []jobstore.Event) error {
					if err := plan.trip(); err != nil {
						return err
					}
					return origAppends(es)
				}
			},
		})

		// Never-panic + clean-error + well-formed across the whole family, now
		// with faults live. A rejected call must return ("", non-nil err).
		res, err := jobListTool(sess, jobtools_cloneArgs(listArgs), maxChars)
		jobtools_assertClean(t, "job_list", res, err)

		res, err = jobWatchTool(sess, jobtools_watchArgs(r, targetID), maxChars)
		jobtools_assertClean(t, "job_watch", res, err)

		res, err = jobStopTool(ctx, sess, jobtools_stopArgs(r, targetID), maxChars)
		jobtools_assertClean(t, "job_stop", res, err)
	})
}

// jobtools_listArgs builds a fuzzed job_list arg map. status/type arrays draw
// from valid + invalid values so both the accept and the reject branches run.
func jobtools_listArgs(r *jobtools_reader) map[string]any {
	args := map[string]any{}
	if r.booln() {
		args["limit"] = float64(r.intn(220) - 10) // spans <=0, valid, and over-cap
	}
	if r.booln() {
		args["include_nested"] = r.booln()
	}
	if r.booln() {
		args["include_descendants"] = r.booln()
	}
	if r.booln() {
		args["status"] = []any{jobtools_statusArg(r)}
	}
	if r.booln() {
		args["type"] = []any{string(jobtools_jobTypes[r.intn(len(jobtools_jobTypes))])}
	}
	return args
}

func jobtools_statusArg(r *jobtools_reader) any {
	return string(jobtools_statuses[r.intn(len(jobtools_statuses))])
}

// jobtools_watchArgs builds a fuzzed job_watch arg map across all operations.
func jobtools_watchArgs(r *jobtools_reader, jobID string) map[string]any {
	ops := []string{"create", "clear", "list", "inspect", "", "bogus"}
	args := map[string]any{"operation": ops[r.intn(len(ops))]}
	if r.booln() {
		args["source"] = r.str()
	}
	if r.booln() {
		args["watch_id"] = r.str()
	}
	if r.booln() {
		args["output_match"] = r.str()
	}
	if r.booln() {
		args["events"] = []any{r.str()}
	}
	if r.booln() {
		args["progress_interval_ms"] = float64(r.intn(120000) - 1000)
	}
	if r.booln() {
		args["event_filter"] = map[string]any{"tool_name": r.str(), "status": r.str()}
	}
	return args
}

// jobtools_stopArgs builds a fuzzed job_stop arg map.
func jobtools_stopArgs(r *jobtools_reader, jobID string) map[string]any {
	args := map[string]any{"job_id": jobID}
	if r.booln() {
		args["max_wait_ms"] = float64(r.intn(120000) - 1000)
	}
	if r.booln() {
		args["include_children"] = r.booln()
	}
	return args
}

func jobtools_cloneArgs(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// jobtools_assertClean enforces the tool contract: never panic (a panic aborts
// the test), and either a non-nil error with the empty-string sentinel result,
// or a nil error with a well-formed StateResult / string whose State marshals to
// JSON and whose text output is valid UTF-8.
func jobtools_assertClean(t *testing.T, name string, res any, err error) {
	t.Helper()
	if err != nil {
		if s, ok := res.(string); !ok || s != "" {
			t.Fatalf("%s: error result must be the empty string, got %T %#v (err=%v)", name, res, res, err)
		}
		return
	}
	switch v := res.(type) {
	case string:
		if !utf8.ValidString(v) {
			t.Fatalf("%s: success string is not valid UTF-8", name)
		}
	case tooldefs.StateResult:
		if !utf8.ValidString(v.Output) {
			t.Fatalf("%s: StateResult.Output is not valid UTF-8", name)
		}
		if _, mErr := json.Marshal(v.State); mErr != nil {
			t.Fatalf("%s: StateResult.State is not JSON-marshalable: %v", name, mErr)
		}
	default:
		t.Fatalf("%s: unexpected success result type %T", name, res)
	}
}

// jobtools_assertReadDeterministic calls a read-only tool twice and requires the
// rendered (error, output) to agree — a hidden clock read, map-iteration order,
// or global-state dependency reddens the target.
func jobtools_assertReadDeterministic(t *testing.T, call func() (any, error)) {
	t.Helper()
	oracle.Deterministic(t, func(_ struct{}) string {
		res, err := call()
		return jobtools_render(res, err)
	}, struct{}{}, func(a, b string) bool { return a == b })
}

// jobtools_render canonicalizes a tool result for comparison.
func jobtools_render(res any, err error) string {
	if err != nil {
		return "ERR:" + err.Error()
	}
	switch v := res.(type) {
	case string:
		return "S:" + v
	case tooldefs.StateResult:
		state, _ := json.Marshal(v.State)
		return "OUT:" + v.Output + "|STATE:" + string(state)
	default:
		return "?"
	}
}

// FuzzJobtoolsFormat fuzzes the pure job-tool formatters on adversarial result
// structs: deterministic output, never-panic, valid UTF-8.
func FuzzJobtoolsFormat(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1, 1, 1, 1, 1, 1, 1, 1})
	f.Add([]byte{2, 3, 0, 5, 7, 9, 11, 1, 1, 0, 0, 4, 6})
	f.Add([]byte{3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3, 3})
	// Zero jobs/events keep the prefix short; the tail selects a delegate stop
	// with a non-empty previous status, pinning the delegate-only footer oracle.
	f.Add([]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 1, 1, 1, 0, 1, 1, 1})

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &jobtools_reader{data: data}

		list := jobtools_buildListResult(r)
		oracle.Deterministic(t, func(out jobListResult) string { return formatJobList(out, jobToolResultDefaultMaxChar) }, list, func(a, b string) bool { return a == b })
		if s := formatJobList(list, jobToolResultDefaultMaxChar); !utf8.ValidString(s) {
			t.Fatalf("formatJobList produced invalid UTF-8")
		}

		result := jobtools_buildWatchResult(r)
		oracle.Deterministic(t, watch.FormatResult, result, func(a, b string) bool { return a == b })
		if s := watch.FormatResult(result); !utf8.ValidString(s) {
			t.Fatalf("watch.FormatResult produced invalid UTF-8")
		}

		stop := jobStopResult{
			JobID:          r.str(),
			Status:         r.str(),
			Reason:         jobtools_optStr(r),
			PreviousStatus: r.str(),
			Outcome:        r.str(),
		}
		// Append new draws after the established fields so existing corpus inputs
		// retain their stable cursor meaning.
		stop.Type = []string{"shell", "delegate"}[r.intn(2)]
		oracle.Deterministic(t, formatJobStop, stop, func(a, b string) bool { return a == b })
	})
}

func jobtools_optStr(r *jobtools_reader) *string {
	if r.booln() {
		return nil
	}
	s := r.str()
	return &s
}

func jobtools_optInt(r *jobtools_reader) *int {
	if r.booln() {
		return nil
	}
	n := r.intn(512) - 128
	return &n
}

func jobtools_buildListResult(r *jobtools_reader) jobListResult {
	nJobs := r.intn(4)
	jobs := make([]jobListEntry, 0, nJobs)
	for i := 0; i < nJobs; i++ {
		e := jobListEntry{
			JobID:          r.str(),
			Kind:           r.str(),
			Type:           r.str(),
			Status:         r.str(),
			Reason:         jobtools_optStr(r),
			Description:    r.str(),
			OwnerSessionID: r.str(),
			StartedAt:      r.str(),
			ExitCode:       jobtools_optInt(r),
			TotalBytes:     int64(r.intn(1 << 20)),
			Depth:          r.intn(4),
		}
		if r.booln() {
			cmd := r.str()
			e.Command = &cmd
		}
		if r.booln() {
			b := r.booln()
			e.Resumable = &b
		}
		jobs = append(jobs, e)
	}
	res := jobListResult{Jobs: jobs, Count: len(jobs), DelegationAllowance: r.intn(6)}
	nW := r.intn(3)
	for i := 0; i < nW; i++ {
		res.Watches = append(res.Watches, watch.Summary{
			ID:         r.str(),
			Source:     r.str(),
			Condition:  r.str(),
			Deliveries: r.intn(10),
			CreatedAt:  r.str(),
		})
	}
	nR := r.intn(3)
	for i := 0; i < nR; i++ {
		res.RecentWatches = append(res.RecentWatches, watch.RecentSummary{
			ID:         r.str(),
			Source:     r.str(),
			Condition:  r.str(),
			Deliveries: r.intn(10),
			EndReason:  r.str(),
			EndedAt:    r.str(),
		})
	}
	return res
}

func jobtools_buildWatchResult(r *jobtools_reader) watch.ToolResult {
	out := watch.ToolResult{
		WatchID:            r.str(),
		Source:             r.str(),
		Watching:           r.booln(),
		OutputMatch:        r.str(),
		ProgressIntervalMS: r.intn(120000),
		ReplacedExisting:   r.booln(),
		Fired:              r.booln(),
		TerminalCatchup:    r.booln(),
		Status:             r.str(),
	}
	nE := r.intn(3)
	for i := 0; i < nE; i++ {
		out.Events = append(out.Events, r.str())
	}
	if r.booln() {
		out.EventFilter = &watch.ToolEventFilter{ToolName: r.str(), Status: r.str()}
	}
	if r.booln() {
		out.Send = &watch.ToolSend{To: r.str()}
	}
	out.Every = r.intn(5)
	return out
}

// FuzzJobtoolsContractProgram covers the job-tool result and validation branches
// that do not require a live provider. It uses a real durable job manager for
// status, list, and idempotent terminal-stop behavior, then exercises the same
// bounded result encoders used by stable delegate create/send tools.
func FuzzJobtoolsContractProgram(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{1, 0, 1, 0, 1, 0, 1, 0})
	f.Add([]byte{2, 1, 2, 1, 2, 1, 2, 1, 32})
	f.Add([]byte{255, 254, 253, 252, 251, 250, 249, 248, 247})

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &jobtools_reader{data: data}
		s := newSession(t)
		freezeClock(s.jobManager)

		jobID := "job_contract"
		started := agenttest.ClockStart().Add(-2 * time.Second)
		ended := agenttest.ClockStart().Add(-time.Second)
		exitCode := r.intn(4)
		if err := s.jobManager.Store().AppendBatch([]jobstore.Event{
			{
				Kind:             jobstore.EventJobStarted,
				TS:               started,
				JobID:            jobID,
				Type:             jobstore.JobShell,
				OwnerSessionID:   s.ID(),
				VisibleToSession: s.ID(),
				StartedAt:        &started,
				Command:          "contract shell",
				Description:      "contract job",
			},
			{
				Kind:        jobstore.EventJobFinished,
				TS:          ended,
				JobID:       jobID,
				Status:      jobstore.StatusCompleted,
				Reason:      "done",
				EndedAt:     &ended,
				ExitCode:    &exitCode,
				TerminalGen: jobstore.NewTerminalGeneration(),
			},
		}); err != nil {
			t.Fatalf("seed terminal job: %v", err)
		}

		for name, call := range map[string]func() (any, error){
			"status": func() (any, error) {
				return jobStatusTool(s, map[string]any{"job_id": jobID}, jobToolResultDefaultMaxChar)
			},
			"list": func() (any, error) {
				return jobListTool(s, map[string]any{
					"status": []any{string(jobstore.StatusCompleted)},
					"type":   []any{string(jobstore.JobShell)},
				}, jobToolResultDefaultMaxChar)
			},
			"stop": func() (any, error) {
				return jobStopTool(context.Background(), s, map[string]any{
					"job_id": jobID, "include_children": r.booln(),
				}, jobToolResultDefaultMaxChar)
			},
		} {
			result, err := call()
			if err != nil {
				t.Fatalf("%s terminal job: %v", name, err)
			}
			state, ok := result.(tooldefs.StateResult)
			if !ok || state.Output == "" {
				t.Fatalf("%s result = %#v, want non-empty StateResult", name, result)
			}
			if _, err := json.Marshal(state.State); err != nil {
				t.Fatalf("%s state: %v", name, err)
			}
		}

		output := strings.Repeat(r.str()+"\n", 1+r.intn(16))
		ordinarySend := sendMessageResult{
			DelegateID:               "dlg_contract",
			Type:                     jobstore.DelegateResourceType,
			Status:                   jobstore.StatusCompleted,
			Reason:                   "complete",
			Action:                   "started",
			Output:                   output,
			Truncated:                r.booln(),
			StructuredResult:         map[string]any{"value": r.str()},
			StructuredResultValidSet: true,
			StructuredResultValid:    r.booln(),
		}
		jobtoolsAssertStableStateResult(t, func() (any, error) {
			return marshalDelegateSendResult(ordinarySend, 1+r.intn(2048))
		})

		delegate := delegateCreateResult{
			DelegateID:     "dlg_contract",
			ChildSessionID: "child-dlg_contract",
			Type:           jobstore.DelegateResourceType,
			Status:         string(jobstore.StatusRunning),
			TranscriptRef:  "local:child-dlg_contract",
			Model:          r.str(),
			Sandbox:        &delegateSandboxReport{Mode: "workspace-write", Network: r.booln()},
		}
		maxChars := 800 + r.intn(1200)
		first, firstErr := marshalDelegateCreateResult(delegate, maxChars)
		second, secondErr := marshalDelegateCreateResult(delegate, maxChars)
		if (firstErr == nil) != (secondErr == nil) || first != second {
			t.Fatalf("delegate result is non-deterministic: (%q, %v) != (%q, %v)", first, firstErr, second, secondErr)
		}
		if firstErr == nil {
			if !json.Valid([]byte(first)) || utf8.RuneCount([]byte(first)) > maxChars {
				t.Fatalf("delegate result violates JSON budget %d: %q", maxChars, first)
			}
		}
	})
}

func jobtoolsAssertStableStateResult(t *testing.T, call func() (any, error)) {
	t.Helper()
	first, firstErr := call()
	second, secondErr := call()
	if firstErr != nil || secondErr != nil {
		t.Fatalf("state result errors: (%v, %v)", firstErr, secondErr)
	}
	firstState, firstOK := first.(tooldefs.StateResult)
	secondState, secondOK := second.(tooldefs.StateResult)
	if !firstOK || !secondOK {
		t.Fatalf("state result types = (%T, %T)", first, second)
	}
	firstJSON, err := json.Marshal(firstState.State)
	if err != nil {
		t.Fatalf("marshal first state: %v", err)
	}
	secondJSON, err := json.Marshal(secondState.State)
	if err != nil {
		t.Fatalf("marshal second state: %v", err)
	}
	if firstState.Output != secondState.Output || string(firstJSON) != string(secondJSON) {
		t.Fatalf("state result is non-deterministic")
	}
}

// FuzzJobtoolsLifecycleProgram drives the job-tool lifecycle through a real
// parent Session and a real durable shell job.
//
// The program verifies durable job identity across the tool results, stable
// list rendering on unchanged state, and the watch create/list/inspect/clear
// lifecycle. The existing FuzzJobtoolsExec owns adversarial handler maps; this
// target specifically covers the public wrapper and shell lifecycle.
func FuzzJobtoolsLifecycleProgram(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte{0, 0, 0, 0, 0, 0})
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8})
	f.Add([]byte{255, 254, 253, 252, 251, 250, 249, 248})
	// The fixed replay drives every shell, list, and watch-message control below.
	// Short corpus inputs still exercise defaulting.
	for readMode := byte(0); readMode < 6; readMode++ {
		f.Add([]byte{
			1, 2, 3, 4, 0, 1, 2, // message and shell controls
			readMode & 1, // include_nested
			readMode,     // read-window mode
			5 - readMode, // watch message
		})
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		r := &jtlpReader{data: data}
		root := jtlpNewRootSession(t)
		freezeClock(root.jobManager)

		for _, name := range []string{"job_status", "job_list", "job_watch"} {
			if registered := root.reg.Get(name); registered == nil || registered.Exec == nil {
				t.Fatalf("jobtools lifecycle: %q is not executable", name)
			}
		}

		shell := jtlpSeedTerminalShell(t, root, r)

		statusCall := jtlpExecute(t, root, "job_status", map[string]any{"job_id": shell.JobID})
		if statusCall.IsError {
			t.Fatalf("job_status(%q) failed: %s", shell.JobID, statusCall.Output)
		}
		var status jobview.JobStatus
		jtlpDecode(t, statusCall, &status)
		if status.JobID != shell.JobID || status.Status == "" || !utf8.ValidString(status.TranscriptRef) {
			t.Fatalf("job_status(%q) = %+v", shell.JobID, status)
		}

		listArgs := map[string]any{"limit": float64(defaultJobListLimit), "include_nested": r.bool()}
		first := jtlpExecute(t, root, "job_list", listArgs)
		second := jtlpExecute(t, root, "job_list", listArgs)
		if first.IsError || second.IsError {
			t.Fatalf("job_list errors = (%q, %q)", first.Output, second.Output)
		}
		if len(first.ToolState) == 0 || len(second.ToolState) == 0 {
			t.Fatalf("job_list public wrapper omitted structured state: (%q, %q)", first.ToolState, second.ToolState)
		}
		var list, secondList jobListResult
		jtlpDecode(t, first, &list)
		jtlpDecode(t, second, &secondList)
		if list.Count != len(list.Items) || !jtlpContainsJob(list.Items, shell.JobID) {
			t.Fatalf("job_list state = %#v, want shell row", list)
		}
		if secondList.Count != list.Count || !jtlpContainsJob(secondList.Items, shell.JobID) {
			t.Fatalf("second job_list state = %#v, want same stable shell identity as %#v", secondList, list)
		}

		watchCall := jtlpExecute(t, root, "job_watch", map[string]any{
			"operation": "create",
			"source":    "self",
			"events":    []string{"communicate"},
		})
		if watchCall.IsError {
			t.Fatalf("job_watch create failed: %s", watchCall.Output)
		}
		var result watch.ToolResult
		jtlpDecode(t, watchCall, &result)
		if result.WatchID == "" || !result.Watching {
			t.Fatalf("job_watch create = %+v", result)
		}

		listWatch := jtlpExecute(t, root, "job_watch", map[string]any{"operation": "list"})
		if listWatch.IsError {
			t.Fatalf("job_watch list failed: %s", listWatch.Output)
		}
		var watches watch.ListResult
		jtlpDecode(t, listWatch, &watches)
		if !jtlpContainsWatch(watches.Watches, result.WatchID) {
			t.Fatalf("job_watch list = %+v, want %q", watches, result.WatchID)
		}

		inspect := jtlpExecute(t, root, "job_watch", map[string]any{"operation": "inspect", "watch_id": result.WatchID})
		if inspect.IsError {
			t.Fatalf("job_watch inspect failed: %s", inspect.Output)
		}
		var inspected watch.InspectResult
		jtlpDecode(t, inspect, &inspected)
		if !inspected.Watching || inspected.WatchID != result.WatchID {
			t.Fatalf("job_watch inspect = %+v", inspected)
		}

		cleared := jtlpExecute(t, root, "job_watch", map[string]any{"operation": "clear", "watch_id": result.WatchID})
		if cleared.IsError {
			t.Fatalf("job_watch clear failed: %s", cleared.Output)
		}
		jtlpDecode(t, cleared, &result)
		if result.Watching {
			t.Fatalf("job_watch clear left watch active: %+v", result)
		}
		if got := root.jobManager.WatchCount(); got != 0 {
			t.Fatalf("job_watch clear left %d live watches", got)
		}
		listedAfterClear := jtlpExecute(t, root, "job_watch", map[string]any{"operation": "list"})
		if listedAfterClear.IsError {
			t.Fatalf("job_watch list after clear failed: %s", listedAfterClear.Output)
		}
		var watchesAfterClear watch.ListResult
		jtlpDecode(t, listedAfterClear, &watchesAfterClear)
		if jtlpContainsWatch(watchesAfterClear.Watches, result.WatchID) {
			t.Fatalf("job_watch list retained cleared watch %q: %+v", result.WatchID, watchesAfterClear)
		}
		inspectAfterClear := jtlpExecute(t, root, "job_watch", map[string]any{"operation": "inspect", "watch_id": result.WatchID})
		if inspectAfterClear.IsError {
			t.Fatalf("job_watch inspect after clear failed: %s", inspectAfterClear.Output)
		}
		var clearedInspect watch.InspectResult
		jtlpDecode(t, inspectAfterClear, &clearedInspect)
		if clearedInspect.Watching || clearedInspect.WatchID != result.WatchID {
			t.Fatalf("job_watch inspect retained cleared watch: %+v", clearedInspect)
		}
	})
}

type jtlpReader struct {
	data []byte
	pos  int
}

func (r *jtlpReader) next() byte {
	if r.pos >= len(r.data) {
		return 0
	}
	b := r.data[r.pos]
	r.pos++
	return b
}

func (r *jtlpReader) intn(n int) int {
	if n <= 0 {
		return 0
	}
	return int(r.next()) % n
}

func (r *jtlpReader) bool() bool { return r.next()&1 == 1 }

func jtlpMessage(r *jtlpReader) string {
	return []string{"alpha", "needle", "multi line", "unicode", "quoted value"}[r.intn(5)]
}

func jtlpNewRootSession(t *testing.T) *Session {
	t.Helper()
	cfg := SessionConfig{
		StateDir:         t.TempDir(),
		MaxSubagentDepth: 2,
		clock:            agenttest.NewFakeClock(),
	}
	cfg.testOnly = testConfig{
		skipGitSnapshot:     true,
		environmentInfo:     jtlpEnvironmentInfo,
		minimalSystemPrompt: true,
		noSyncJobStore:      true,
	}
	root := newSession(t, withConfig(cfg))
	return root
}

func jtlpEnvironmentInfo(env execenv.ExecutionEnvironment, clk clock.Clock) schema.EnvironmentInfo {
	return schema.EnvironmentInfo{
		WorkingDir: env.WorkingDirectory(),
		Platform:   "jtlp",
		OSVersion:  "jtlp",
		Today:      clk.Now().UTC().Format("2006-01-02"),
	}
}

func jtlpExecute(t *testing.T, s *Session, name string, args map[string]any) tooldefs.ExecResult {
	t.Helper()
	b, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal %s args: %v", name, err)
	}
	return s.reg.ExecuteCall(context.Background(), s.env, llm.ToolCallData{
		ID:        "jtlp-" + name,
		Name:      name,
		Arguments: b,
		Type:      "function",
	})
}

func jtlpDecode(t *testing.T, res tooldefs.ExecResult, out any) {
	t.Helper()
	if err := json.Unmarshal(toolResultJSON(res), out); err != nil {
		t.Fatalf("decode %s result %q: %v", res.ToolName, res.Output, err)
	}
}

func jtlpDecodeValue(t *testing.T, value any, out any) {
	t.Helper()
	b, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal tool state: %v", err)
	}
	if err := json.Unmarshal(b, out); err != nil {
		t.Fatalf("decode tool state %q: %v", b, err)
	}
}

func jtlpSeedTerminalShell(t *testing.T, s *Session, r *jtlpReader) *jobstore.JobRecord {
	t.Helper()
	rec, err := createTestShell(s.jobManager, createShellOpts{Command: "jtlp shell " + jtlpMessage(r)})
	if err != nil {
		t.Fatalf("create shell: %v", err)
	}
	run, _, _ := s.jobManager.RecordForRead(rec.JobID)
	if run == nil || run.Output == nil {
		t.Fatalf("missing shell runtime for %q", rec.JobID)
	}
	output := []byte("first line\nneedle " + jtlpMessage(r) + "\nlast line\n")
	if _, err := s.jobManager.AppendJobOutput(rec.JobID, run.Output, output); err != nil {
		t.Fatalf("append shell output: %v", err)
	}
	if err := s.jobManager.Finalize(rec.JobID, jobstore.StatusCompleted, "jtlp_done", nil); err != nil {
		t.Fatalf("finalize shell: %v", err)
	}
	return rec
}

func jtlpContainsJob(jobs []jobListEntry, id string) bool {
	for _, job := range jobs {
		if job.JobID == id {
			return true
		}
	}
	return false
}

func jtlpContainsWatch(watches []watch.InspectResult, id string) bool {
	for _, watch := range watches {
		if watch.WatchID == id {
			return true
		}
	}
	return false
}
