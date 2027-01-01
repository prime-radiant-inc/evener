package turn

import "primeradiant.com/evener/agent/schema"

const turnBudgetWarningRemaining = 5

const childTurnBudgetWarning = "You have 5 turns remaining in this session. Report your current status and evidence to your parent soon, and ask for direction if the task cannot be completed safely within the remaining budget."

const rootTurnBudgetWarning = "You have 5 turns remaining in this session. Report your current status and evidence soon, and ask for direction if the task cannot be completed safely within the remaining budget."

// TurnBudgetWarning selects the steering text for a session with at most five
// lifetime turns remaining under maxTurns. child selects the delegated-session
// warning. It reports false when the budget is unlimited or more than five
// turns remain.
func TurnBudgetWarning(maxTurns, turns int, child bool) (text string, ok bool) {
	if maxTurns <= 0 || maxTurns-turns > turnBudgetWarningRemaining {
		return "", false
	}
	if child {
		return childTurnBudgetWarning, true
	}
	return rootTurnBudgetWarning, true
}

// TurnBudgetWarningInHistory reports whether persisted steering already
// records a turn-budget warning.
func TurnBudgetWarningInHistory(history []schema.Turn) bool {
	for _, turn := range history {
		if turn.Kind != schema.TurnSteering {
			continue
		}
		text := turn.Message.Text()
		if text == childTurnBudgetWarning || text == rootTurnBudgetWarning {
			return true
		}
	}
	return false
}
