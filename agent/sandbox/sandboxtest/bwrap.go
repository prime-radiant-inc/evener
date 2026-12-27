package sandboxtest

import (
	"os"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
)

// realBwrapRequiredVar makes RealBwrap fail where it would skip. CI sets it in
// the step that provisions bubblewrap, where a skip would report success for a
// check that never ran.
const realBwrapRequiredVar = "EVENER_TEST_REAL_BWRAP_REQUIRED"

// RealBwrap returns the facts of a host whose bubblewrap can confine a command.
// It skips the test on any other host, and under -short, so the fast gate never
// shells out to bubblewrap.
func RealBwrap(t *testing.T) sandbox.HostFacts {
	t.Helper()
	unavailable := t.Skip
	if os.Getenv(realBwrapRequiredVar) != "" {
		unavailable = t.Fatal
	}
	if testing.Short() {
		unavailable("real-bwrap integration test skipped under -short")
	}
	facts := sandbox.RealProber{}.Probe()
	if facts.OS != "linux" || !facts.BwrapCapable || facts.BwrapPath == "" {
		unavailable("bwrap not capable on this host")
	}
	return facts
}
