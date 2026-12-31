package hub

import (
	"strings"

	"primeradiant.com/evener/appwire"
)

// hubDisplayName is the name the hub gives itself in the handshake: hub.toml's
// hub_name, else the computer's hostname without a trailing ".local". Empty
// means the hub has no name to send.
func hubDisplayName(setting, hostname string) string {
	if name := appwire.CleanHubName(setting); name != "" {
		return name
	}
	return appwire.CleanHubName(strings.TrimSuffix(strings.TrimSpace(hostname), ".local"))
}
