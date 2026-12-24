package sandbox

import (
	"slices"
	"strings"
	"unicode"
)

// secretNameSegments are the credential markers IsSecretEnvName matches as a
// whole name segment. Matching segments rather than substrings is what keeps
// PATH (which holds PAT), KEYCHAIN_PATH and MONKEY (which hold KEY), and
// TOKENIZERS_PARALLELISM (which holds TOKEN) in a spawned tool's environment.
var secretNameSegments = map[string]bool{
	"KEY": true, "APIKEY": true, "PRIVATE": true,
	"TOKEN": true, "TOKENS": true, "PAT": true,
	"PASS": true, "PASSWD": true,
}

// secretNameMarkers are the credential markers IsSecretEnvName matches anywhere
// in a name: words distinctive enough that they mark a credential even run
// together with another word, as in PGPASSWORD.
var secretNameMarkers = []string{"SECRET", "PASSWORD", "CREDENTIAL"}

// IsSecretEnvName reports whether an environment variable NAME marks it as a
// credential that must not survive into a spawned process. It is the single deny
// predicate shared by every spawn surface (execenv shell/exec, plugin command
// hooks, stdio MCP servers), so a spawned command never inherits evener's
// provider key or other ambient secrets. Matching is case-insensitive: a name is
// a credential when one of its segments (split at every character that is not a
// letter or digit) is KEY, APIKEY, PRIVATE, TOKEN, TOKENS, PAT, PASS or PASSWD,
// or when it contains SECRET, PASSWORD or CREDENTIAL anywhere.
func IsSecretEnvName(name string) bool {
	u := strings.ToUpper(name)
	for _, marker := range secretNameMarkers {
		if strings.Contains(u, marker) {
			return true
		}
	}
	segments := strings.FieldsFunc(u, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	return slices.ContainsFunc(segments, func(segment string) bool { return secretNameSegments[segment] })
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
