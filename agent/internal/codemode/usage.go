package codemode

import "primeradiant.com/evener/llm"

// UsageTotalTokens extracts total wire tokens from llm.Usage consistently
// with evalCollector and TurnToolResults rollups.
func UsageTotalTokens(u llm.Usage) int64 {
	if u.TotalTokens > 0 {
		return int64(u.TotalTokens)
	}
	total := u.InputTokens + u.OutputTokens
	if total < 0 {
		return 0
	}
	return int64(total)
}
