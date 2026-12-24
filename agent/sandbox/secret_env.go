package sandbox

import "strings"

// secretNameMarkers are the substrings that mark an environment variable name as
// a credential.
var secretNameMarkers = []string{"API_KEY", "SECRET", "TOKEN", "PASSWORD", "CREDENTIAL"}

// IsSecretEnvName reports whether an environment variable NAME marks it as a
// credential that must not survive into a spawned process. It is the single deny
// predicate shared by every spawn surface (execenv shell/exec, plugin command
// hooks, stdio MCP servers), so a spawned command never inherits evener's
// provider key or other ambient secrets. A name is a credential when it contains
// API_KEY, SECRET, TOKEN, PASSWORD or CREDENTIAL, case-insensitively. The TOKENIZ
// stem (TOKENIZER, TOKENIZE, TOKENIZATION) does not count as TOKEN, so
// TOKENIZERS_PARALLELISM is kept.
func IsSecretEnvName(name string) bool {
	u := strings.ReplaceAll(strings.ToUpper(name), "TOKENIZ", "")
	for _, marker := range secretNameMarkers {
		if strings.Contains(u, marker) {
			return true
		}
	}
	return false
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
