package responses

import (
	"strings"

	"primeradiant.com/evener/llm"
)

func toolResultHasProviderImage(result *llm.ToolResultData) bool {
	if result == nil || len(result.ImageData) == 0 {
		return false
	}
	mediaType := strings.ToLower(strings.TrimSpace(result.ImageMediaType))
	return mediaType == "" || strings.HasPrefix(mediaType, "image/")
}

// normalizeImageInput delegates to llm.NormalizeOpenAIImageInput so Responses
// request assembly and session preflight share one canonical rule.
func normalizeImageInput(data []byte, claimedMediaType string) ([]byte, string, error) {
	return llm.NormalizeOpenAIImageInput(data, claimedMediaType)
}
