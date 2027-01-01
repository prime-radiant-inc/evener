package agent

import (
	"errors"
	"regexp"
	"strings"

	"primeradiant.com/evener/agent/internal/jobview"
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
		if st.RunningForMS == nil {
			return ""
		}
		return st.Status + "/" + st.Phase
	case delegateStatusResult:
		if st.RunningForMS == nil {
			return ""
		}
		return st.pollState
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
	if state == "" {
		s.jobStatusPolls.Forget(target)
		return value, nil
	}
	if s.jobStatusPolls.RepeatsWithoutNews(target, state) {
		return "", s.waitRefusal(target + " is still running and its status and phase have not changed since your last job_status call.")
	}
	return value, nil
}

var (
	sleepSegment  = regexp.MustCompile(`^(exec +|command +)?(/usr/bin/|/bin/)?sleep +([0-9]+(\.[0-9]+)?[smhd]?|infinity)$`)
	fillerSegment = regexp.MustCompile(`^(echo|printf)( +[^ ].*)?$|^(true|:)$`)
	loopHeader    = regexp.MustCompile(`^(while +(true|:)|for +[A-Za-z_][A-Za-z0-9_]* +in +[A-Za-z0-9_{}. ]+)$`)
)

// isSleepOnlyCommand reports whether command does nothing but sleep: sleep
// segments, optionally with echo/printf/true filler, or a bare loop whose body
// is only sleep. It is deliberately conservative: any construct it does not
// recognise (pipes, redirects, substitution, other commands) means the command
// may be doing real work, so it is allowed. Quotes count as such a construct: a
// quoted string may hold separators that are text, not commands.
func isSleepOnlyCommand(command string) bool {
	if strings.ContainsAny(command, "`|<>\\()'\"") || strings.Contains(command, "$") {
		return false
	}
	command = strings.ReplaceAll(command, "&&", ";")
	if strings.Contains(command, "&") {
		return false
	}
	command = strings.ReplaceAll(command, "\n", ";")
	sleeps, filler, loops := 0, 0, false
	for seg := range strings.SplitSeq(command, ";") {
		seg = strings.Join(strings.Fields(seg), " ")
		seg = strings.TrimPrefix(seg, "do ")
		switch {
		case seg == "" || seg == "do" || seg == "done":
			loops = loops || seg != ""
		case loopHeader.MatchString(seg):
			loops = true
		case sleepSegment.MatchString(seg):
			sleeps++
		case fillerSegment.MatchString(seg):
			filler++
		default:
			return false
		}
	}
	return sleeps > 0 && (!loops || filler == 0)
}

// refuseSleepOnlyShell refuses a shell command that only sleeps.
func (s *Session) refuseSleepOnlyShell(command string) error {
	if !isSleepOnlyCommand(command) {
		return nil
	}
	return s.waitRefusal("this command only sleeps, and it was not run. Run the work you are waiting for as a background job, then do other work or stop.")
}
