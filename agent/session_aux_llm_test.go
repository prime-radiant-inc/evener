package agent

import (
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/llm"
)

// newAuxCaller builds the shared auxiliary caller a session routes side calls
// through, so tests construct the same seam initSessionState passes in.
func newAuxCaller(client *llm.Client) *singlecall.Caller {
	return singlecall.New(singlecall.Config{Client: client})
}
