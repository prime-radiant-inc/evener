//go:build !linux

package hub

// runSpawnNiceInitialThreadProbe is inert outside Linux: the launch it probes
// raises a per-thread niceness that Linux copies to the forked daemon, so the
// initial-thread guard it pins is a Linux property.
func runSpawnNiceInitialThreadProbe() {}
