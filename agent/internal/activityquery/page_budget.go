package activityquery

import "encoding/json"

const PageBytes = 256 << 10

// Leave room for the continuation or late count, pending-flag and epoch growth.
const EnvelopeLimit = PageBytes - 2048

type PageBudget struct {
	bytes    int
	rows     int
	fallback bool
}

func NewPageBudget(response any) PageBudget {
	encoded, err := json.Marshal(response)
	return PageBudget{bytes: len(encoded), fallback: err != nil}
}

func NewSummaryBudget(response any) PageBudget {
	budget := NewPageBudget(response)
	budget.bytes += len(`,"issues":[]`)
	return budget
}

func (budget PageBudget) Oversized() bool { return budget.bytes > EnvelopeLimit }
func (budget PageBudget) Empty() bool     { return budget.rows == 0 }

// The typed empty response owns the fixed envelope and array brackets. Each
// admitted row adds only its JSON bytes and, after the first row, one comma.
func (budget *PageBudget) Fits(row, response any) bool {
	if !budget.fallback {
		encoded, err := json.Marshal(row)
		if err == nil {
			candidateBytes := budget.bytes + len(encoded)
			if budget.rows > 0 {
				candidateBytes++
			}
			if candidateBytes > EnvelopeLimit {
				return false
			}
			budget.bytes = candidateBytes
			budget.rows++
			return true
		}
		// An admitted unencodable row remains in subsequent prefixes. Preserve
		// the full-response probe's error-ignored result for this entire page.
		budget.fallback = true
	}
	encoded, _ := json.Marshal(response)
	if len(encoded) > EnvelopeLimit {
		return false
	}
	budget.bytes = len(encoded)
	return true
}
