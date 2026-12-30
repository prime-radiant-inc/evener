package agent

import (
	"context"
	"errors"
	"strings"
	"time"

	"primeradiant.com/evener/agent/internal/delivery"
	"primeradiant.com/evener/agent/internal/goal"
	"primeradiant.com/evener/agent/internal/singlecall"
)

const (
	goalProgressEvalTimeout          = 15 * time.Second
	goalProgressMaxShellSummaries    = 8
	goalProgressMaxShellCommandRunes = 100
)

func (s *Session) goalProgressRuntimeSnapshot() goal.ProgressRuntime {
	var rt goal.ProgressRuntime
	if s.jobManager != nil {
		shells := s.jobManager.runningBackgroundShells()
		if len(shells) > goalProgressMaxShellSummaries {
			shells = shells[:goalProgressMaxShellSummaries]
		}
		if len(shells) > 0 {
			rt.RunningBackgroundShells = make([]string, 0, len(shells))
			for _, sh := range shells {
				cmd := delivery.LimitWatchText(strings.Join(strings.Fields(sh.Command), " "), goalProgressMaxShellCommandRunes)
				rt.RunningBackgroundShells = append(rt.RunningBackgroundShells, sh.ID+": "+cmd)
			}
		}
	}
	if s.delegateController != nil {
		rt.RunningDelegates = s.delegateController.wakePendingDelegateCountFor(s, 0)
	}
	return rt
}

func (s *Session) evaluateGoalProgress(ctx context.Context, eval goal.EvalState, loopDetected bool) (goal.ProgressVerdict, error) {
	if eval.ObjectiveTooLarge() {
		// Never evaluate or apply a stall verdict from a clipped objective:
		// fail open so oversized pasted plans keep running without false stalls.
		return goal.ProgressVerdict{Status: goal.ProgressUncertain}, nil
	}
	if s.auxLLM == nil {
		return goal.ProgressVerdict{}, errors.New("goal progress evaluator: cheap caller unavailable")
	}
	profile := s.currentProfile()
	if profile == nil {
		return goal.ProgressVerdict{}, errors.New("goal progress evaluator: profile unavailable")
	}

	s.mu.Lock()
	hist := goal.ProgressHistoryTail(s.history)
	s.mu.Unlock()
	// Older resident turns may carry stubbed bodies on sessions with a durable
	// transcript; hydrate the bounded tail outside s.mu so the evaluator sees
	// real tool outputs and steering turns.
	hist = s.hydration.HydrateTurnsBestEffort(s.TranscriptPath(), s.stateDir, hist)

	rt := s.goalProgressRuntimeSnapshot()
	userPrompt := goal.BuildProgressPrompt(eval, rt, hist, loopDetected)

	callCtx, cancel := context.WithTimeout(s.apiLogContext(ctx), goalProgressEvalTimeout)
	defer cancel()

	req := goal.ProgressRequest(userPrompt)

	completion, err := s.auxLLM.Complete(callCtx, profile, singlecall.CompleteRequest{Request: req})
	if err != nil {
		return goal.ProgressVerdict{}, err
	}
	return goal.ParseProgressVerdict(completion.Response.Text())
}
