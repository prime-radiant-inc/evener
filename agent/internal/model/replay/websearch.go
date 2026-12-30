package replay

import "primeradiant.com/evener/llm"

// ResponseHasServerWebSearch reports whether a response's content includes a
// server-side web-search part, whose combined (~2x) usage baseline is skipped for
// pressure calculation.
func ResponseHasServerWebSearch(content []llm.ContentPart) bool {
	for _, p := range content {
		if p.Kind == llm.ContentWebSearch {
			return true
		}
	}
	return false
}
