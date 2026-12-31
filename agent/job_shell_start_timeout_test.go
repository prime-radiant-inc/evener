package agent

import (
	"context"
	"io"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/internal/shelltool"
)

// neverStartingExecutor is a command whose sandbox is still being set up when its
// context ends.
type neverStartingExecutor struct{}

func (neverStartingExecutor) StreamCommand(ctx context.Context, _, _ string, _ map[string]string, _ io.Writer) (*execenv.StreamHandle, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A shell command's runtime limit covers its start: one still starting when its
// time runs out is stopped and reported as any other that ran out of time.
func TestRunShellTimeoutCoversTheStart(t *testing.T) {
	t.Parallel()
	for name, background := range map[string]bool{"foreground": false, "background": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			jm := newTestJM(t)
			res := runShell(t.Context(), jm, neverStartingExecutor{}, shelltool.Request{Command: "x", MaxRuntimeMS: 20, Background: background})
			if res.Status != string(jobstore.StatusStopped) || res.Reason != "run_timeout" || res.RunningInBackground {
				t.Fatalf("result = %+v, want a stopped job that ran out of time", res)
			}
			if rec := loadShellRecord(t, jm, res.JobID); rec.Status != jobstore.StatusStopped || rec.Reason != "run_timeout" {
				t.Errorf("the job is recorded as %s, %s", rec.Status, rec.Reason)
			}
		})
	}
}
