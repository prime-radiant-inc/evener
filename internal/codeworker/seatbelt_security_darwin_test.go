//go:build darwin

package codeworker_test

import (
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
)

func requireDarwinSeatbeltFacts(t *testing.T) sandbox.HostFacts {
	t.Helper()
	facts := sandbox.RealProber{}.Probe()
	if !facts.SeatbeltAvailable() {
		t.Skipf("real Seatbelt unavailable on host: os=%q path=%q", facts.OS, facts.SandboxExecPath)
	}
	return facts
}

// TestSeatbeltCodeWorker_OSContainmentEnforcesZeroFSZeroNetZeroEnv verifies
// macOS Seatbelt confinement for _code-worker on darwin hosts/CI.
//
// Not parallel: uses t.Setenv to plant a canary credential in parent env.
func TestSeatbeltCodeWorker_OSContainmentEnforcesZeroFSZeroNetZeroEnv(t *testing.T) {
	rep := runContainmentProbe(t, requireDarwinSeatbeltFacts(t))

	for _, kv := range rep.Env {
		if kv == "GOMEMLIMIT=128MiB" || kv == "TZ=UTC" || strings.HasPrefix(kv, "PWD=") {
			continue
		}
		t.Fatalf("Seatbelt worker env leaked unexpected entry %q (full env=%v)", kv, rep.Env)
	}
	if !slices.Contains(rep.Env, "GOMEMLIMIT=128MiB") || !slices.Contains(rep.Env, "TZ=UTC") {
		t.Fatalf("Seatbelt worker env missing required scrubbed entries: %v", rep.Env)
	}
}
