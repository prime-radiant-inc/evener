package appwire

import (
	"strings"
	"unicode"
)

// HubNameRunes bounds the name a hub gives itself, on the hub that sends it
// and on the hub that keeps it.
const HubNameRunes = 64

// CleanHubName makes a hub's name fit to show on another machine: no control
// characters, no surrounding space, a bounded length.
func CleanHubName(raw string) string {
	name := []rune(strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, raw)))
	return strings.TrimSpace(string(name[:min(len(name), HubNameRunes)]))
}
