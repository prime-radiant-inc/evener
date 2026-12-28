package mcp

import "time"

// The everything server does not exit on stdin-EOF, so each manager teardown
// would otherwise pay the SDK's full 5s terminate timer before SIGTERM. Shrink
// it for tests; the server is being killed anyway and assertions run before
// Close. (Production keeps the SDK default — commandTerminateDuration stays 0.)
func init() {
	commandTerminateDuration = 200 * time.Millisecond
}
