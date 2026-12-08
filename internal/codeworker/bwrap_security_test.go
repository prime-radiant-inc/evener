//go:build linux

package codeworker_test

import (
	"slices"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
)

func requireLinuxBwrapFacts(t *testing.T) sandbox.HostFacts {
	t.Helper()
	facts := sandbox.RealProber{}.Probe()
	if facts.OS != "linux" || !facts.BwrapAvailable() || facts.BwrapPath == "" {
		t.Skipf("real bwrap unavailable on host: os=%q available=%v path=%q", facts.OS, facts.BwrapAvailable(), facts.BwrapPath)
	}
	return facts
}

// TestBwrapCodeWorker_OSContainmentEnforcesZeroFSZeroNetZeroEnv verifies that
// sandbox.NewCodeWorkerWrapper's real Linux bwrap --tmpfs / --unshare-net
// confinement and scrubbed env block host filesystem reads, loopback TCP
// connections, and parent credential env vars even for native code inside the
// worker namespace.
//
// Not parallel: uses t.Setenv to plant a canary credential in parent env.
func TestBwrapCodeWorker_OSContainmentEnforcesZeroFSZeroNetZeroEnv(t *testing.T) {
	rep := runContainmentProbe(t, requireLinuxBwrapFacts(t))

	// Bubblewrap may set PWD=/ for the minimal --tmpfs / root; every other
	// variable must be strictly from the scrubbed env allowlist.
	allowedEnv := []string{"GOMEMLIMIT=128MiB", "TZ=UTC"}
	if !slices.Equal(rep.Env, allowedEnv) && !slices.Equal(rep.Env, []string{"GOMEMLIMIT=128MiB", "PWD=/", "TZ=UTC"}) {
		t.Fatalf("bwrap worker env = %v, want only scrubbed allowlist (plus optional PWD=/)", rep.Env)
	}
	if !slices.Equal(rep.RootEntries, []string{"dev", "evener", "proc"}) {
		t.Fatalf("static bwrap worker root entries = %v, want strictly [dev evener proc]", rep.RootEntries)
	}
	if rep.PID != 1 {
		t.Fatalf("bwrap worker pid = %d, want 1 (--as-pid-1 eliminates abandoned bwrap reaper)", rep.PID)
	}
}
