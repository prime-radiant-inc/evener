package agent

import "primeradiant.com/evener/agent/internal/clock"

// SessionConfigWithClock runs a session the external agent_test package builds
// from cfg on c.
func SessionConfigWithClock(cfg SessionConfig, c clock.Clock) SessionConfig {
	cfg.clock = c
	return cfg
}
