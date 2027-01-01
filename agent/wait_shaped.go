package agent

import (
	"errors"

	"primeradiant.com/evener/agent/internal/jobview"
	"primeradiant.com/evener/agent/internal/shelltool"
	"primeradiant.com/evener/agent/internal/supervision"
	"primeradiant.com/evener/agent/internal/tool"
)

// errWaitRefused marks a call refused because its only purpose is to wait. The
// runtime offers no wait primitive: an agent with nothing else to do ends its
// turn and the completion wakes it.
var errWaitRefused = errors.New("wait-shaped call")

// waitRefusalError is the refusal's error. Its text follows the breaker's park
// convention (tool.ParkPrefix), which other layers count refusals by.
type waitRefusalError struct{ text string }

func (e waitRefusalError) Error() string        { return tool.ParkPrefix + e.text }
func (e waitRefusalError) Is(target error) bool { return target == errWaitRefused }

func (s *Session) waitRefusal(what string) error {
	return waitRefusalError{what + " " + tool.EndTurnToWait(s.resultToolName())}
}

// jobStatusPollState is the state a running target's job_status result reports
// apart from its ever-advancing clocks, or "" when the target is not running
// (a finished target is always worth reading).
func jobStatusPollState(state any) string {
	switch st := state.(type) {
	case jobview.JobStatus:
		return supervision.JobStatusPollState(st.Status, st.Phase, st.RunningForMS)
	case delegateStatusResult:
		return st.jobStatusPollState()
	}
	return ""
}

// refuseRepeatedJobStatus turns a job_status result into a refusal when it
// repeats the previous call's news-free state. Results that are not a status
// projection pass through.
func (s *Session) refuseRepeatedJobStatus(target string, value any, err error) (any, error) {
	if err != nil {
		return value, err
	}
	sr, ok := value.(tool.StateResult)
	if !ok {
		return value, nil
	}
	state := jobStatusPollState(sr.State)
	if s.jobStatusPolls.RepeatsWithoutNews(target, state) {
		return "", s.waitRefusal(target + " is still running and its status and phase have not changed since your last job_status call.")
	}
	return value, nil
}

// refuseSleepOnlyShell refuses a shell command that only sleeps.
func (s *Session) refuseSleepOnlyShell(command string) error {
	if !shelltool.IsSleepOnlyCommand(command) {
		return nil
	}
	return s.waitRefusal("this command only sleeps, and it was not run. Run the work you are waiting for as a background job, then do other work or stop.")
}
