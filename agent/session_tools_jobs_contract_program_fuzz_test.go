//go:build evenerfuzz

package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/tool"
)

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
		if err := s.jobManager.appendEvents([]jobstore.Event{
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
			state, ok := result.(tool.StateResult)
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
	firstState, firstOK := first.(tool.StateResult)
	secondState, secondOK := second.(tool.StateResult)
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
