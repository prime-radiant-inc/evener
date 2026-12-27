package sandboxtest

import (
	"os"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
)

// realBwrapRequiredVar makes SkipWithoutBwrap fail the test. CI sets it in the
// steps that provision bubblewrap, where a skip would report success for a check
// that never ran.
const realBwrapRequiredVar = "EVENER_TEST_REAL_BWRAP_REQUIRED"

// SkipWithoutBwrap skips a test this host's bubblewrap cannot run, or fails it
// where CI has provisioned one.
func SkipWithoutBwrap(t *testing.T, format string, args ...any) {
	t.Helper()
	if os.Getenv(realBwrapRequiredVar) != "" {
		t.Fatalf(format, args...)
	}
	t.Skipf(format, args...)
}

// RealBwrap returns the facts of a host whose bubblewrap can confine a command.
// It skips the test on any other host, and under -short, so the fast gate never
// shells out to bubblewrap.
func RealBwrap(t *testing.T) sandbox.HostFacts {
	t.Helper()
	if testing.Short() {
		SkipWithoutBwrap(t, "real-bwrap integration test skipped under -short")
	}
	facts := sandbox.RealProber{}.Probe()
	if facts.OS != "linux" || !facts.BwrapCapable || facts.BwrapPath == "" {
		SkipWithoutBwrap(t, "bwrap not capable on this host")
	}
	return facts
}
