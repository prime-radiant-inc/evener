package sandbox

import "strings"

// IsSecretEnvName reports whether an environment variable NAME marks it as a
// credential that must not survive into a spawned process. It is the single deny
// predicate shared by every spawn surface (execenv shell/exec, plugin command
// hooks, stdio MCP servers). A name is a credential when it contains API_KEY,
// SECRET, TOKEN, PASSWORD or CREDENTIAL, case-insensitively. The TOKENIZ stem
// (TOKENIZER, TOKENIZE, TOKENIZATION) does not count as TOKEN, so
// TOKENIZERS_PARALLELISM is kept. Every other name is kept, so a key held in a
// variable such as GATEWAY_KEY does reach spawned processes.
func IsSecretEnvName(name string) bool {
	u := strings.ReplaceAll(strings.ToUpper(name), "TOKENIZ", "")
	return strings.Contains(u, "API_KEY") ||
		strings.Contains(u, "SECRET") ||
		strings.Contains(u, "TOKEN") ||
		strings.Contains(u, "PASSWORD") ||
		strings.Contains(u, "CREDENTIAL")
}

// ScrubSecretEnv returns a copy of env ("NAME=VALUE" entries) with every
// credential-named variable removed (IsSecretEnvName). Entries without an '='
// are passed through unchanged. It never mutates its input.
func ScrubSecretEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		name, _, ok := strings.Cut(kv, "=")
		if ok && IsSecretEnvName(name) {
			continue
		}
		out = append(out, kv)
	}
	return out
}
