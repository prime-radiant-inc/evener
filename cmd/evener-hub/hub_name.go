package hub

import (
	"strings"
	"unicode"
)

const hubNameRunes = 64

// hubDisplayName is the name the hub gives itself in the handshake: hub.toml's
// hub_name, else the computer's hostname without a trailing ".local". Empty
// means the hub has no name to send.
func hubDisplayName(setting, hostname string) string {
	if name := cleanHubName(setting); name != "" {
		return name
	}
	return cleanHubName(strings.TrimSuffix(strings.TrimSpace(hostname), ".local"))
}

// cleanHubName makes a name fit to show on another machine: no control
// characters, no surrounding space, a bounded length.
func cleanHubName(raw string) string {
	name := []rune(strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, raw)))
	return strings.TrimSpace(string(name[:min(len(name), hubNameRunes)]))
}
