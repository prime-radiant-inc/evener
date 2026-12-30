package agent

import (
	"context"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/llm"
)

const scheduleToolName = "schedule"

// DefSchedule returns the Manager-only schedule tool definition matching the
// scheduled-jobs model-facing schema. Every object level closes
// additionalProperties and Strict is explicitly false so optional action
// fields remain optional across strict-tool providers.
func DefSchedule() llm.ToolDefinition {
	return hubtool.ScheduleDefinition(scheduleToolName)
}

func (s *Session) composeHubScheduleTool() {
	if s.hubToolDenied(scheduleToolName) {
		s.reg.Remove(scheduleToolName)
		return
	}
	registered := tool.RegisteredTool{
		Definition: DefSchedule(),
		Exec: func(ctx context.Context, _ execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			return s.invokeHubSchedule(ctx, args)
		},
	}
	_ = s.reg.Register(registered)
}

func (s *Session) invokeHubSchedule(ctx context.Context, args map[string]any) (any, error) {
	req, err := hubtool.DecodeSchedule(args)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	client, enabled := s.hubClient, s.hubEnabled
	denied := s.hubToolDenied(scheduleToolName)
	s.mu.Unlock()
	if client == nil && enabled && !denied {
		client = s.waitForHubClient(ctx, hubClientBindingWait)
	}
	if !enabled || denied || client == nil {
		return nil, appwire.InvalidRequest("Manager tool unavailable")
	}
	return hubtool.ScheduleResult(client.Invoke(ctx, appwire.SessionOperationRequest{Schedule: &req}))
}
