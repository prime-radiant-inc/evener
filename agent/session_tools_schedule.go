package agent

import (
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/llm"
)

const (
	scheduleToolName     = "schedule"
	startSessionToolName = "start_session"
)

// DefSchedule returns the Manager-only schedule tool definition matching the
// scheduled-jobs model-facing schema. Every object level closes
// additionalProperties and Strict is explicitly false so optional action
// fields remain optional across strict-tool providers.
func DefSchedule() llm.ToolDefinition {
	return hubtool.ScheduleDefinition(scheduleToolName)
}

// DefStartSession starts an independent top-level session from a task. The
// model supplies only the task; the runtime supplies the idempotency key.
func DefStartSession() llm.ToolDefinition {
	return hubtool.StartSessionDefinition(startSessionToolName)
}
