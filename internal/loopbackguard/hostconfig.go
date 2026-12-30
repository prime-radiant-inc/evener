package loopbackguard

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"primeradiant.com/evener/envvars"
)

// retiredHostConfigEnvVars are names the product no longer declares but that a
// developer machine may still export from when it did. envvars cannot list them,
// so they are carried here.
var retiredHostConfigEnvVars = []string{"EVENER_API_TOKEN", "EVENER_HUB_ADDR"}

// HostConfigEnvVars is every variable Evener reads its configuration from: the
// EVENER_* set, and the provider keys, base URLs and cloud projects. A test
// setup clears the lot, bar the host temp bases a sandboxtest redirect set.
// Deriving the set from envvars rather than writing it out is the point: a
// variable added to the product is isolated from the tests the day it exists,
// which a hand-kept list does not manage (EVENER_PROVIDERS_CONFIG was missing
// from one for as long as it took a developer to export it).
//
// A key alone must never make a test use a real service, so the provider
// variables stay only for a run that opts in to one, which reads its keys from
// them.
//
// The harness's own EVENER_-prefixed variables, such as EVENER_LIVE_TESTS,
// EVENER_TEST_PROVIDER and EVENER_TEST_MODEL, name the test rig, not the
// product, so they are absent from envvars and survive.
func HostConfigEnvVars() []envvars.Var {
	live := OptedIn(os.Environ())
	out := []envvars.Var{}
	for _, v := range envvars.All() {
		if strings.HasPrefix(v.Name, "EVENER_") || v.Visibility == envvars.Public && !live {
			out = append(out, v)
		}
	}
	for _, name := range retiredHostConfigEnvVars {
		out = append(out, envvars.Var{Name: name})
	}
	return out
}

// hostConfigProbeEnv marks the re-exec'd child of RequireHostConfigCleared. It
// is deliberately not an EVENER_* name, which the TestMain under test may clear.
const hostConfigProbeEnv = "HOST_CONFIG_PROBE_CHILD"

// RequireHostConfigCleared proves the calling package's TestMain keeps the
// host's configuration from its tests: it re-execs the test binary with every
// HostConfigEnvVars variable set, and fails when one reaches the calling test.
// A TestMain may put a value of its own in a variable's place.
func RequireHostConfigCleared(t *testing.T) {
	t.Helper()
	const hostValue = "host-value-that-must-not-survive"
	if os.Getenv(hostConfigProbeEnv) != "" {
		for _, v := range HostConfigEnvVars() {
			if os.Getenv(v.Name) == hostValue {
				t.Errorf("%s survived TestMain; everything these tests start inherits it", v.Name)
			}
		}
		return
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v=true", "-test.count=1")
	cmd.Env = append(os.Environ(), hostConfigProbeEnv+"=1")
	for _, v := range HostConfigEnvVars() {
		cmd.Env = append(cmd.Env, v.Assignment(hostValue))
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("probe child failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "=== RUN   "+t.Name()+"\n") {
		t.Fatalf("the probe child did not run %s, so it proves nothing\n%s", t.Name(), out)
	}
}
