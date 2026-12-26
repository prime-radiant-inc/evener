//go:build evenerfuzz

package cmdutil

import (
	"testing"

	"primeradiant.com/evener/llm"
)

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

func checkCmdutilFuzzedProvidersLoad(t *testing.T, providersTOML []byte) {
	t.Helper()
	client, err := loadCmdutilFuzzedProviders(t, providersTOML)
	assertCmdutilProvidersLoadVerdict(t, client, err)
}

func checkCmdutilAttachAPILoggerClose(t *testing.T) {
	t.Helper()
	isolateCmdutilFaultEnv(t)
	closeLog, err := AttachAPILogger(llm.NewClient(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := closeLog(); err != nil {
		t.Fatalf("close api logger: %v", err)
	}
}

func checkCmdutilReasoningNone(t *testing.T) {
	t.Helper()
	isolateCmdutilFaultEnv(t)
	got, err := ResolveReasoningEffort("none", "")
	if err != nil {
		t.Fatalf("ResolveReasoningEffort() error = %v", err)
	}
	if !got.Set || got.Value != "none" {
		t.Fatalf("ResolveReasoningEffort() = %+v, want explicit none", got)
	}
}

func exerciseCmdutilPaths(t *testing.T, providersTOML []byte) {
	t.Helper()
	checkCmdutilAttachAPILoggerClose(t)
	checkCmdutilReasoningNone(t)
	checkCmdutilConfigHomeFileReportsLoadError(t)
	checkCmdutilAbsentProvidersConfigLoads(t)
	checkCmdutilInvalidProvidersConfigFailsLoad(t)
	checkCmdutilSecondProfilerStartFails(t)
	checkCmdutilResolveSessionMetaBadStateDir(t)
	checkCmdutilCredentialsConfigErrors(t)
	checkCmdutilFuzzedProvidersLoad(t, providersTOML)
}
