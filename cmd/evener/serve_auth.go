package main

import (
	"crypto/rand"
	"strings"
)

// resolveServeHubToken returns the bearer token a daemon requires on every
// request. A configured token wins. Without one, the daemon gets a fresh token
// that serve publishes in its rendezvous entry: an empty token must never
// authorize a request.
func resolveServeHubToken(configured string) string {
	if token := strings.TrimSpace(configured); token != "" {
		return token
	}
	return rand.Text()
}
