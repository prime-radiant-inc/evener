package sandbox

import (
	"slices"
	"strings"
	"unicode"
)

// secretNameMarkers are the credential markers IsSecretEnvName matches anywhere
// in a name: words distinctive enough that they mark a credential even run
// together with another word, as in PGPASSWORD, NGROK_AUTHTOKEN or
// OPENAIAPIKEY.
var secretNameMarkers = []string{"SECRET", "PASSWORD", "CREDENTIAL", "TOKEN", "APIKEY", "API_KEY"}

// secretNameSegments are the credential markers IsSecretEnvName matches only as
// a whole name segment, because as substrings they occur in ordinary names:
// PATH holds PAT, KEYCHAIN_PATH and MONKEY hold KEY, SSH_ASKPASS holds PASS.
var secretNameSegments = map[string]bool{
	"KEY": true, "PRIVATE": true, "PAT": true, "PASS": true, "PASSWD": true,
}

// gitConfigKeyPrefix names git's GIT_CONFIG_KEY_<n> variables. Each holds a
// config key name, and git refuses to run when GIT_CONFIG_COUNT promises a key
// that is missing, so the KEY segment rule never applies to them.
const gitConfigKeyPrefix = "GIT_CONFIG_KEY_"

// IsSecretEnvName reports whether an environment variable NAME marks it as a
// credential that must not survive into a spawned process. It is the single deny
// predicate shared by every spawn surface (execenv shell/exec, plugin command
// hooks, stdio MCP servers), so a spawned command never inherits evener's
// provider key or other ambient secrets. Matching is case-insensitive: a name is
// a credential when it contains SECRET, PASSWORD, CREDENTIAL, TOKEN, APIKEY or
// API_KEY anywhere, or when one of its segments (split at every character that
// is not a letter or digit), less trailing digits and a plural S, is KEY,
// PRIVATE, PAT, PASS or PASSWD. The TOKENIZ stem (TOKENIZER, TOKENIZE,
// TOKENIZATION) does not count as TOKEN, so TOKENIZERS_PARALLELISM is kept, and
// git's GIT_CONFIG_KEY_<n> names are exempt from the segment rule.
func IsSecretEnvName(name string) bool {
	u := strings.ReplaceAll(strings.ToUpper(name), "TOKENIZ", "")
	for _, marker := range secretNameMarkers {
		if strings.Contains(u, marker) {
			return true
		}
	}
	if strings.HasPrefix(u, gitConfigKeyPrefix) {
		return false
	}
	segments := strings.FieldsFunc(u, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	return slices.ContainsFunc(segments, isSecretNameSegment)
}

// isSecretNameSegment reports whether one upper-cased name segment is a
// credential marker, also when numbered (KEY2) or plural (KEYS).
func isSecretNameSegment(segment string) bool {
	segment = strings.TrimRightFunc(segment, unicode.IsDigit)
	if secretNameSegments[segment] {
		return true
	}
	singular, plural := strings.CutSuffix(segment, "S")
	return plural && secretNameSegments[singular]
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
