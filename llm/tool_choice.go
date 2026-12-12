package llm

import "strings"

// NormalizeToolChoice validates a request's tool choice and returns its
// provider-independent mode: one of "auto" (which the empty spelling also
// means), "none", "required", or "named" — the four modes every provider's
// wire shape maps. A mode no provider recognizes keeps its trimmed spelling
// so the caller's unsupported-mode error or backward-compat fallback still
// sees what the request said. "named" without a name is the one invalid
// combination, and it is every provider's error to reject the same way.
func NormalizeToolChoice(tc ToolChoice) (string, error) {
	mode := strings.ToLower(strings.TrimSpace(tc.Mode))
	switch mode {
	case "", "auto":
		return "auto", nil
	case "none":
		return "none", nil
	case "required":
		return "required", nil
	case "named":
		if strings.TrimSpace(tc.Name) == "" {
			return "", &ConfigurationError{Message: "tool_choice mode=named requires name"}
		}
		return "named", nil
	default:
		return mode, nil
	}
}
