package agent

import (
	"primeradiant.com/evener/agent/internal/model/replay"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

// preparedModelCall carries one round's complete model-call inputs by value so
// a later preparation cannot replace the source, priced route, or projected
// request another round still holds. The primary and fallback targets share
// the system prompt, but each projects the captured turns for its own model.
type preparedModelCall struct {
	profile         *provider.Profile
	systemPrompt    string
	history         []llm.Message
	request         llm.Request
	omitted         replay.OmittedToolImages
	fullHistory     []llm.Message
	reasoningEffort string
	fallbackSource  roundFallbackSource
}
