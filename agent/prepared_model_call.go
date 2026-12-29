package agent

import (
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

// preparedModelCall carries one round's complete model-call inputs by value so
// a later preparation cannot replace the source, priced route, or projected
// request another round still holds. The fallback source keeps the unprojected
// prompt and expanded history, plus the round's priced route and pending tool
// previews; its messages stay unbuilt until a fallback actually runs (#6442).
type preparedModelCall struct {
	profile         *provider.Profile
	systemPrompt    string
	history         []llm.Message
	request         llm.Request
	fullHistory     []llm.Message
	reasoningEffort string
	fallbackSource  roundFallbackSource
	// fallbackSourceSet reports that the unprojected history snapshot came from
	// a real preparation. Direct callers supply only a route and keep their
	// own full-history shadow.
	fallbackSourceSet bool
}
