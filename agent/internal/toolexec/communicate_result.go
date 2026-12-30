package toolexec

import (
	"encoding/json"
	"fmt"
	"strings"

	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/schema"
)

// CommunicateVerdict describes the outcome known to live dispatch or replay.
type CommunicateVerdict struct {
	Next            string
	Accepted        bool
	Inbox           []string
	Update          *DelegateUpdateDelivery
	RunningJobIDs   []string
	TurnEndsProcess bool
	QuietNote       string
}

// Encode keeps durable acceptance evidence in typed state because the registry
// may truncate the model-facing output before transcript persistence.
func (v CommunicateVerdict) Encode() (string, schema.CommunicateToolState) {
	accepted := v.Accepted
	endTurn := v.Next != tool.CommunicateNextSendAndContinue
	response := map[string]any{"accepted": accepted, "next": v.Next, "inbox": v.Inbox}
	state := schema.CommunicateToolState{Accepted: &accepted, EndTurn: &endTurn}
	switch v.Next {
	case tool.CommunicateNextSendAndAwaitAnswer:
		response["await_answer"] = true
		state.AwaitAnswer = &accepted
	case tool.CommunicateNextLogQuietlyAndEndTurn:
		response["quiet"] = true
		state.Quiet = &accepted
		state.QuietNote = v.QuietNote
	}
	if v.Update != nil {
		response["delivery"] = v.Update.Status
		if v.Update.Reason != "" {
			response["reason"] = v.Update.Reason
		}
	}
	if len(v.RunningJobIDs) > 0 {
		response["warning"] = runningJobsEndTurnWarning(v.RunningJobIDs, v.TurnEndsProcess)
	}
	b, _ := json.Marshal(response)
	return string(b), state
}

// DelegateUpdateDelivery is where a delegate's update stands when its
// communicate(next="send_and_continue") call returns: the result's delivery and reason.
type DelegateUpdateDelivery struct {
	Status string
	Reason string
}

// runningJobsEndTurnWarning builds the send_and_end_turn warning naming this
// session's still-running managed jobs, detached processes, or live stable
// delegates. Warn-first (2026-08-06 ruling): the communicate call still
// succeeds, there is no refusal path.
//
// The promise the warning can make about managed jobs depends on whether the
// session outlives the turn. Where it does, the warning complements
// docs/internals/job-control.md's notification contract rather than duplicating it —
// those jobs remain notification-armed and report on their own when they
// finish.
//
// Where turnEndsProcess holds, that promise is false: a one-shot `evener run`
// exits once the turn's work is drained, so a job that keeps running is killed
// rather than reported on. The drain gives such a job a further turn to be
// disposed of (see undisposedBackgroundJobsMessage), which is a remedy, not a
// reprieve — so this warning must not imply the job is safe. That shell-job
// guidance is reserved for warnings that list a managed job; a delegate-only
// warning leaves it out.
func runningJobsEndTurnWarning(jobIDs []string, turnEndsProcess bool) string {
	hasJob := false
	detached := false
	delegate := false
	for _, id := range jobIDs {
		switch {
		case strings.HasPrefix(id, "detached process "):
			detached = true
		case strings.HasPrefix(id, "delegate "):
			delegate = true
		default:
			hasJob = true
		}
	}
	var nouns []string
	if hasJob {
		nouns = append(nouns, "job(s)")
	}
	if detached {
		nouns = append(nouns, "detached process(es)")
	}
	if delegate {
		nouns = append(nouns, "delegate(s)")
	}
	noun := strings.Join(nouns, " or ")
	outcome := ""
	switch {
	case detached:
		outcome = "a detached process has no completion notification, so its result is not collected by this run."
	case hasJob && turnEndsProcess:
		outcome = "a job that finishes is reported in a further turn, but this run's process exits once that work is drained, so a job that keeps running is killed at exit rather than reported on later."
	case hasJob:
		outcome = "each job remains notification-armed and will report separately on completion."
	}
	warning := fmt.Sprintf("ending turn while %d %s are still running: %s. The call still succeeds",
		len(jobIDs), noun, strings.Join(jobIDs, ", "))
	if outcome != "" {
		warning += "; " + outcome
	}
	return warning + "."
}
