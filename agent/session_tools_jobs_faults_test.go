package agent

import (
	"context"
	"errors"
	"maps"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

// jobToolCalls runs each job tool front door against s with an otherwise valid
// request for a job that does not exist.
func jobToolCalls(s *Session) map[string]func() (any, error) {
	return map[string]func() (any, error){
		"job_status": func() (any, error) { return jobStatusTool(s, map[string]any{"job_id": "job_x"}, 4096) },
		"job_list":   func() (any, error) { return jobListTool(s, map[string]any{}, 4096) },
		"job_stop": func() (any, error) {
			return jobStopTool(context.Background(), s, map[string]any{"job_id": "job_x"}, 4096)
		},
		"job_watch": func() (any, error) {
			return jobWatchTool(s, map[string]any{"operation": "clear", "watch_id": "watch_x"}, 4096)
		},
	}
}

// With no session, or a session without a job manager, every job tool refuses
// instead of dereferencing nil.
func TestJobToolsRefuseWithoutAJobManager(t *testing.T) {
	t.Parallel()
	for name, sess := range map[string]*Session{"nil_session": nil, "no_job_manager": {}} {
		for toolName, call := range jobToolCalls(sess) {
			t.Run(name+"/"+toolName, func(t *testing.T) {
				t.Parallel()
				if _, err := call(); err == nil {
					t.Fatalf("%s accepted a request without a job manager", toolName)
				}
			})
		}
	}
}

// When the job store is gone every job tool reports the store's error rather
// than an empty or not-found answer.
func TestJobToolsReportAClosedJobStore(t *testing.T) {
	t.Parallel()
	for _, toolName := range []string{"job_status", "job_list", "job_stop", "job_watch"} {
		t.Run(toolName, func(t *testing.T) {
			t.Parallel()
			s := newSession(t)
			if err := s.jobManager.closeStoreOnly(); err != nil {
				t.Fatal(err)
			}
			if _, err := jobToolCalls(s)[toolName](); !errors.Is(err, jobstore.ErrStoreClosed) {
				t.Fatalf("%s on a closed store = %v, want ErrStoreClosed", toolName, err)
			}
		})
	}
}

// Registering the job tools stops at the first registration that fails and
// reports that failure.
func TestRegisterJobToolsReturnsTheFirstRegistrationFault(t *testing.T) {
	t.Parallel()
	want := errors.New("register fault")
	total := 0
	if err := registerJobToolsWith(tool.NewRegistry(), func(tool.RegisteredTool) error { total++; return nil }, newSession(t)); err != nil {
		t.Fatalf("registering with a healthy registry: %v", err)
	}
	if total == 0 {
		t.Fatal("no job tools were registered")
	}
	for failAt := 1; failAt <= total; failAt++ {
		calls := 0
		err := registerJobToolsWith(tool.NewRegistry(), func(tool.RegisteredTool) error {
			calls++
			if calls == failAt {
				return want
			}
			return nil
		}, newSession(t))
		if !errors.Is(err, want) || calls != failAt {
			t.Fatalf("registration %d failing: err=%v after %d registrations, want the fault after %d", failAt, err, calls, failAt)
		}
	}
}

// A stop whose job is still finishing when the caller stops waiting reports the
// request as pending, with the job still running, rather than as cancelled.
func TestJobStopWhoseWaitEndsBeforeTheJobFinishesIsPending(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	journalJob(t, s.jobManager, "job_slow", s.ID(), "", agenttest.ClockStart())
	signals := runLiveJob(s.jobManager, "job_slow", "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	out, err := jobStopTool(ctx, s, map[string]any{"job_id": "job_slow", "max_wait_ms": 1000}, 4096)
	if err != nil {
		t.Fatalf("job_stop: %v", err)
	}
	stop, ok := out.(tool.StateResult).State.(jobStopResult)
	if !ok {
		t.Fatalf("job_stop state = %#v, want a jobStopResult", out)
	}
	if stop.Reason == nil || *stop.Reason != "stop_pending" || stop.Outcome != "stop_requested" || stop.Status != string(jobstore.StatusRunning) || *signals != 1 {
		t.Fatalf("job_stop = %+v after %d signals, want a pending stop of a still-running job signalled once", stop, *signals)
	}
}

// A registered job tool limit too small to hold a JSON result is raised to the
// smallest usable one, keeping its truncation strategy; unregistered or unset
// limits use the default.
func TestJobToolResultLimitsRaiseTooSmallRegisteredLimits(t *testing.T) {
	t.Parallel()
	reg := tool.NewRegistry()
	register := func(name string, maxChars int) {
		t.Helper()
		if err := reg.Register(tool.RegisteredTool{
			Definition: llm.ToolDefinition{Name: name, Description: "test tool", Parameters: map[string]any{"type": "object"}},
			Exec:       func(context.Context, execenv.ExecutionEnvironment, map[string]any) (any, error) { return "", nil },
			Limit:      schema.ToolOutputLimit{MaxChars: maxChars, Strategy: schema.TruncHead},
		}); err != nil {
			t.Fatal(err)
		}
	}
	register("job_status", 1)
	register("job_list", jobToolResultMinJSONChars)
	register("job_stop", jobToolResultMinJSONChars+5000)

	if got := jobToolResultMaxChars(reg, "job_status"); got != jobToolResultMinJSONChars {
		t.Fatalf("too-small limit = %d, want %d", got, jobToolResultMinJSONChars)
	}
	if got := jobToolResultMaxChars(reg, "job_stop"); got != jobToolResultMinJSONChars+5000 {
		t.Fatalf("roomy limit = %d, want it kept", got)
	}
	if got := jobToolResultMaxChars(reg, "unregistered"); got != jobToolResultDefaultMaxChar {
		t.Fatalf("unregistered limit = %d, want the default", got)
	}

	enforceJobToolJSONLimits(reg)
	for name, want := range map[string]int{"job_status": jobToolResultMinJSONChars, "job_list": jobToolResultMinJSONChars, "job_stop": jobToolResultMinJSONChars + 5000} {
		got := reg.Get(name)
		if got.Limit.MaxChars != want || got.Limit.Strategy != schema.TruncHead {
			t.Fatalf("%s limit after enforcement = %+v, want %d with the head strategy kept", name, got.Limit, want)
		}
	}
	enforceJobToolJSONLimits(nil)
}

// A status that cannot fit the tool's output limit is refused rather than cut
// into invalid JSON.
func TestJobStatusRefusesAResultLargerThanItsLimit(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	journalJob(t, s.jobManager, "job_status_size", s.ID(), "", agenttest.ClockStart())

	if _, err := jobStatusTool(s, map[string]any{"job_id": "job_status_size"}, 1); err == nil {
		t.Fatal("job_status returned a result larger than its limit")
	}
	if _, err := jobStatusTool(s, map[string]any{"job_id": "job_status_size"}, 1<<16); err != nil {
		t.Fatalf("job_status within its limit: %v", err)
	}
}

// A delegate the session cannot see is not controllable: status and stop refuse.
func TestJobToolsRefuseDelegatesTheSessionCannotSee(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	if _, err := jobStatusTool(s, map[string]any{"job_id": "dlg_unseen"}, 4096); err == nil {
		t.Fatal("job_status described a delegate the session cannot see")
	}
	if _, err := jobStopTool(context.Background(), s, map[string]any{"job_id": "dlg_unseen"}, 4096); !errors.Is(err, errDelegateNotControllable) {
		t.Fatalf("job_stop of an unseen delegate = %v, want errDelegateNotControllable", err)
	}
}

// A watch request that is malformed, or names a source that is not there,
// arms nothing, while the same request without the flaw arms a watch.
func TestJobWatchRefusesInvalidRequestsWithoutArmingAnything(t *testing.T) {
	t.Parallel()
	valid := func(overrides map[string]any) map[string]any {
		args := map[string]any{"operation": "create", "source": "self", "events": []any{"assistant.tool"}}
		maps.Copy(args, overrides)
		return args
	}
	armed := func(s *Session) int {
		t.Helper()
		watches, err := s.jobManager.store.LoadWatches()
		if err != nil {
			t.Fatal(err)
		}
		return len(watches)
	}

	baseline := newSession(t)
	if _, err := jobWatchTool(baseline, valid(nil), 4096); err != nil || armed(baseline) != 1 {
		t.Fatalf("a valid watch request armed %d watches, err=%v; want one", armed(baseline), err)
	}

	for name, args := range map[string]map[string]any{
		"unknown_operation":  valid(map[string]any{"operation": "wat"}),
		"missing_operation":  valid(map[string]any{"operation": ""}),
		"events_not_a_list":  valid(map[string]any{"events": "bad"}),
		"filter_not_a_map":   valid(map[string]any{"event_filter": "bad"}),
		"unknown_job_source": valid(map[string]any{"source": "job_missing"}),
		"wildcard_source":    valid(map[string]any{"source": "*"}),
		"unwatchable_source": valid(map[string]any{"source": "garbage"}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSession(t)
			if _, err := jobWatchTool(s, args, 4096); err == nil {
				t.Fatalf("job_watch accepted %v", args)
			}
			if n := armed(s); n != 0 {
				t.Fatalf("refused request armed %d watches", n)
			}
		})
	}
}

// job_list refuses a status or type filter it does not know instead of
// listing everything.
func TestJobListRefusesUnknownStatusOrTypeFilters(t *testing.T) {
	t.Parallel()
	s := newSession(t)
	for name, args := range map[string]map[string]any{
		"status": {"status": []any{"bogus"}},
		"type":   {"type": []any{"bogus"}},
	} {
		if _, err := jobListTool(s, args, 4096); err == nil {
			t.Fatalf("%s: job_list accepted %v", name, args)
		}
	}
}

// A session that cannot create delegates reports the failed start rather than
// panicking, and no delegate exists afterwards.
func TestDelegateCreateWithoutAControllerReportsAFailedStart(t *testing.T) {
	t.Parallel()
	for name, owner := range map[string]*Session{"nil_session": nil, "no_controller": {}} {
		result := delegateRuntime{owner: owner}.create(context.Background(), delegateArgs{Task: "x"})
		if result.Err == nil || result.DelegateID != "" {
			t.Fatalf("%s: create = %+v, want a failed start without a delegate id", name, result)
		}
	}
}
