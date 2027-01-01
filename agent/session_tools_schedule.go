package agent

import (
	"primeradiant.com/evener/agent/internal/hubtool"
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
