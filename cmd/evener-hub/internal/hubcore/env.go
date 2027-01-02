package hubcore

import "strings"

// EnvToMap converts KEY=VALUE environment entries into a map, ignoring entries
// without '='. Later entries override earlier ones with the same key.
func EnvToMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, kv := range env {
		key, value, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		out[key] = value
	}
	return out
}
