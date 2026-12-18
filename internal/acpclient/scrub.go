package acpclient

import (
	"encoding/json"
	"maps"
	"regexp"
	"sort"
	"strings"

	acp "github.com/coder/acp-go-sdk"
)

// minSecretLen is the shortest secret value that is replaced: shorter values
// would also match unrelated text.
const minSecretLen = 8

var (
	// ansiSequence matches CSI and OSC escape sequences.
	ansiSequence = regexp.MustCompile(`\x1b\[[0-?]*[\x20-/]*[\x40-\x7e]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	// controlByte matches C0 controls and DEL other than newline and tab.
	controlByte = regexp.MustCompile(`[\x00-\x08\x0b-\x1f\x7f]`)
)

// scrub makes harness-written text safe to keep: it drops control sequences,
// forces valid UTF-8 and replaces each secret value with its placeholder,
// longest value first. A wrapped tail begins mid-line, so scrub drops through
// its first newline: a secret cut by the wrap could not be matched.
func scrub(text string, secrets map[string]string, wrapped bool) string {
	if wrapped {
		if _, rest, found := strings.Cut(text, "\n"); found {
			text = rest
		} else {
			text = ""
		}
	}
	text = strings.ToValidUTF8(text, "�")
	text = ansiSequence.ReplaceAllString(text, "")
	text = controlByte.ReplaceAllString(text, "")
	return secretReplacer(secrets).Replace(text)
}

// secretReplacer replaces in a single pass, preferring the longest secret at
// each position.
func secretReplacer(secrets map[string]string) *strings.Replacer {
	values := make([]string, 0, len(secrets))
	for value := range secrets {
		if len(value) >= minSecretLen {
			values = append(values, value)
		}
	}
	sort.Slice(values, func(i, j int) bool {
		if len(values[i]) != len(values[j]) {
			return len(values[i]) > len(values[j])
		}
		return values[i] < values[j]
	})
	pairs := make([]string, 0, 2*len(values))
	for _, value := range values {
		pairs = append(pairs, value, secrets[value])
	}
	return strings.NewReplacer(pairs...)
}

// maxIdentityLen bounds the harness name and version kept for diagnosis.
const maxIdentityLen = 256

// scrubIdentity scrubs a harness name or version and caps it at maxIdentityLen
// bytes, cutting on a UTF-8 boundary.
func scrubIdentity(text string, secrets map[string]string) string {
	return capUTF8(scrub(text, secrets, false), maxIdentityLen)
}

// capUTF8 cuts text to at most limit bytes without splitting a rune.
func capUTF8(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return strings.ToValidUTF8(text[:limit], "")
}

// scrubJSON scrubs every string in a JSON document and keeps it valid JSON.
// Scrubbing the encoded text could miss a secret split by JSON escaping. A
// document that does not parse is dropped.
func scrubJSON(data json.RawMessage, secrets map[string]string) json.RawMessage {
	var doc any
	if json.Unmarshal(data, &doc) != nil {
		return nil
	}
	out, err := json.Marshal(scrubValue(doc, secrets))
	if err != nil {
		return nil
	}
	return out
}

func scrubValue(v any, secrets map[string]string) any {
	switch v := v.(type) {
	case string:
		return scrub(v, secrets, false)
	case []any:
		for i := range v {
			v[i] = scrubValue(v[i], secrets)
		}
		return v
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[scrub(k, secrets, false)] = scrubValue(item, secrets)
		}
		return out
	}
	return v
}

// scrub replaces what the harness wrote with scrubbed text, so a LaunchError
// never holds raw harness output. stderrWrapped says the stderr tail lost its start.
func (e *LaunchError) scrub(secrets map[string]string, stderrWrapped bool) {
	e.Stderr = scrub(e.Stderr, secrets, stderrWrapped)
	e.InitializeName = scrubIdentity(e.InitializeName, secrets)
	e.InitializeVersion = scrubIdentity(e.InitializeVersion, secrets)
	if e.Peer != nil {
		peer := *e.Peer
		peer.Message = capUTF8(scrub(peer.Message, secrets, false), maxPeerErrorData)
		if peer.Data != nil {
			peer.Data = scrubJSON(peer.Data, secrets)
		}
		e.Peer = &peer
	}
}

// mcpEnvSecrets adds each MCP stdio env value to secrets as "$NAME" without
// changing the caller's map.
func mcpEnvSecrets(secrets map[string]string, servers []acp.McpServer) map[string]string {
	out := make(map[string]string, len(secrets))
	maps.Copy(out, secrets)
	for _, server := range servers {
		if server.Stdio == nil {
			continue
		}
		for _, env := range server.Stdio.Env {
			out[env.Value] = "$" + env.Name
		}
	}
	return out
}
