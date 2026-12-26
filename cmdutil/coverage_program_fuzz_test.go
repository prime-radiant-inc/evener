//go:build evenerfuzz

package cmdutil

import "testing"

// FuzzCmdutilCoverage is a deterministic union seed for dependency-bound
// cmdutil branches, plus a fuzzed providers.toml at EVENER_PROVIDERS_CONFIG:
// LoadClient must either build a client or report an error for arbitrary
// bytes, never panic. All HTTP is intercepted before it reaches a transport.
func FuzzCmdutilCoverage(f *testing.F) {
	for i, tc := range cmdutilSeedConfigs {
		f.Add(uint8(i), tc.providersTOML)
	}
	f.Fuzz(func(t *testing.T, _ uint8, providersTOML []byte) {
		exerciseCmdutilPaths(t, providersTOML)
	})
}
