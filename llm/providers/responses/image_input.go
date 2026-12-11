package responses

import (
	"primeradiant.com/evener/llm"
)

func toolResultHasProviderImage(result *llm.ToolResultData) bool {
	if result == nil || len(result.ImageData) == 0 {
		return false
	}
	return llm.IsImageMediaType(result.ImageMediaType)
}

// normalizeImageInput delegates to llm.NormalizeOpenAIImageInput so Responses
// request assembly and session preflight share one canonical rule.
func normalizeImageInput(data []byte, claimedMediaType string) ([]byte, string, error) {
	return llm.NormalizeOpenAIImageInput(data, claimedMediaType)
}
