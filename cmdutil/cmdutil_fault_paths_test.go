package cmdutil

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/llm"
)

func TestCmdutilFaultPaths(t *testing.T) {
	t.Run("api logger close reports its error", checkCmdutilAttachAPILoggerClose)
	t.Run("reasoning none resolves explicitly", checkCmdutilReasoningNone)
	t.Run("config home file reports load error", checkCmdutilConfigHomeFileReportsLoadError)
	t.Run("absent providers config loads", checkCmdutilAbsentProvidersConfigLoads)
	t.Run("invalid providers config fails load", checkCmdutilInvalidProvidersConfigFailsLoad)
	t.Run("second profiler start fails", checkCmdutilSecondProfilerStartFails)
	t.Run("sessions file fails resolution", checkCmdutilResolveSessionMetaBadStateDir)
	t.Run("credentials config errors", checkCmdutilCredentialsConfigErrors)
	t.Run("providers config loads", func(t *testing.T) {
		for _, tc := range cmdutilSeedConfigs {
			t.Run(tc.name, func(t *testing.T) {
				checkCmdutilSeedProvidersConfig(t, tc)
			})
		}
	})
}

type cmdutilSeedConfig struct {
	name          string
	providersTOML []byte
	wantErr       bool
	wantDefault   string
	wantContains  []string
}

var cmdutilSeedConfigs = []cmdutilSeedConfig{
	{
		name:          "empty config",
		providersTOML: []byte(""),
		wantContains:  []string{"ollama"},
	},
	{
		name:          "invalid toml",
		providersTOML: []byte("["),
		wantErr:       true,
	},
	{
		name:          "default gateway provider",
		providersTOML: []byte("default = \"gw\"\n[providers.gw]\nbase = \"openai\"\n"),
		wantDefault:   "gw",
		wantContains:  []string{"gw"},
	},
	{
		name:          "work instance",
		providersTOML: []byte("[instances.work]\ntype = \"openai\"\n"),
		wantErr:       true,
	},
}

// isolateCmdutilFaultEnv points every user config and state root at temporary
// directories so no case can read a real file outside its test's temp dirs.
func isolateCmdutilFaultEnv(t *testing.T) {
	t.Helper()
	unsetForTest(t, envvars.EVENERProvidersConfig.Name, envvars.EVENERCredentialsConfig.Name)
	t.Setenv(envvars.XDGConfigHome.Name, t.TempDir())
	t.Setenv(envvars.XDGStateHome.Name, t.TempDir())
	t.Setenv(envvars.Home.Name, t.TempDir())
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

func checkCmdutilConfigHomeFileReportsLoadError(t *testing.T) {
	t.Helper()
	isolateCmdutilFaultEnv(t)
	badConfigHome := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(badConfigHome, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// With EVENER_PROVIDERS_CONFIG unset, the providers path resolves under
	// XDG_CONFIG_HOME; a file there makes LoadClient return that path error.
	t.Setenv(envvars.XDGConfigHome.Name, badConfigHome)
	client, err := LoadClient("")
	if err == nil {
		t.Fatal("LoadClient() with a file as config home error = nil, want error")
	}
	if client != nil {
		t.Fatal("LoadClient() client != nil with a file as config home")
	}
}

func checkCmdutilAbsentProvidersConfigLoads(t *testing.T) {
	t.Helper()
	isolateCmdutilFaultEnv(t)
	t.Setenv(envvars.EVENERProvidersConfig.Name, filepath.Join(t.TempDir(), "absent.toml"))
	client, err := LoadClient("")
	if err != nil {
		t.Fatalf("an absent providers.toml is a valid configuration: %v", err)
	}
	if client == nil {
		t.Fatal("LoadClient() client = nil with absent providers.toml")
	}
}

func checkCmdutilInvalidProvidersConfigFailsLoad(t *testing.T) {
	t.Helper()
	isolateCmdutilFaultEnv(t)
	validRoot := t.TempDir()
	t.Setenv(envvars.XDGConfigHome.Name, validRoot)
	invalidConfig := filepath.Join(validRoot, "invalid.toml")
	if err := os.WriteFile(invalidConfig, []byte("["), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envvars.EVENERProvidersConfig.Name, invalidConfig)
	if _, err := LoadClient(""); err == nil {
		t.Fatal("LoadClient() with invalid providers.toml error = nil, want error")
	}
	if _, err := LoadClientAt(invalidConfig, ""); err == nil {
		t.Fatal("LoadClientAt() with invalid providers.toml error = nil, want error")
	}
}

func checkCmdutilSecondProfilerStartFails(t *testing.T) {
	t.Helper()
	isolateCmdutilFaultEnv(t)
	cpu := filepath.Join(t.TempDir(), "cpu")
	stopCPU, err := StartCPUProfile(cpu)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StartCPUProfile(filepath.Join(t.TempDir(), "second")); err == nil {
		stopCPU()
		t.Fatal("second StartCPUProfile() error = nil, want error")
	}
	stopCPU()

	trace := filepath.Join(t.TempDir(), "trace")
	stopTrace, err := StartTrace(trace)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := StartTrace(filepath.Join(t.TempDir(), "second-trace")); err == nil {
		stopTrace()
		t.Fatal("second StartTrace() error = nil, want error")
	}
	stopTrace()
}

func checkCmdutilResolveSessionMetaBadStateDir(t *testing.T) {
	t.Helper()
	isolateCmdutilFaultEnv(t)
	badSessions := filepath.Join(t.TempDir(), "sessions-file")
	if err := os.WriteFile(badSessions, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ResolveSessionMeta(badSessions, "", true); err == nil {
		t.Fatal("ResolveSessionMeta() with a file as state dir error = nil, want error")
	}
}

func checkCmdutilCredentialsConfigErrors(t *testing.T) {
	t.Helper()
	isolateCmdutilFaultEnv(t)
	credentialDir := t.TempDir()
	credentialConfig := filepath.Join(credentialDir, "providers.toml")
	if err := os.WriteFile(credentialConfig, []byte(gatewayProvidersToml("http://offline.invalid")), 0o600); err != nil {
		t.Fatal(err)
	}
	credentialsPath := filepath.Join(credentialDir, "credentials.toml")
	if err := os.WriteFile(credentialsPath, []byte("["), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envvars.EVENERProvidersConfig.Name, credentialConfig)
	t.Setenv(envvars.EVENERCredentialsConfig.Name, credentialsPath)
	t.Setenv(envvars.XDGStateHome.Name, t.TempDir())
	if _, err := LoadClient(""); err == nil {
		t.Fatal("a corrupt credentials.toml must fail the load")
	}
	if err := os.Remove(credentialsPath); err != nil {
		t.Fatal(err)
	}
	client, err := LoadClient("")
	if err != nil {
		t.Fatalf("an absent credentials.toml is an empty store: %v", err)
	}
	if client == nil {
		t.Fatal("LoadClient() client = nil with absent credentials.toml")
	}
}

func checkCmdutilFuzzedProvidersLoad(t *testing.T, providersTOML []byte) {
	t.Helper()
	client, err := loadCmdutilFuzzedProviders(t, providersTOML)
	assertCmdutilProvidersLoadVerdict(t, client, err)
}

func loadCmdutilFuzzedProviders(t *testing.T, providersTOML []byte) (*llm.Client, error) {
	t.Helper()
	isolateCmdutilFaultEnv(t)
	fuzzedRoot := t.TempDir()
	fuzzedConfig := filepath.Join(fuzzedRoot, "providers.toml")
	if err := os.WriteFile(fuzzedConfig, providersTOML, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(envvars.EVENERProvidersConfig.Name, fuzzedConfig)
	t.Setenv(envvars.EVENERCredentialsConfig.Name, filepath.Join(fuzzedRoot, "credentials.toml"))
	return LoadClient("")
}

func assertCmdutilProvidersLoadVerdict(t *testing.T, client *llm.Client, err error) {
	t.Helper()
	if err != nil {
		if client != nil {
			t.Fatal("LoadClient() client != nil with error")
		}
		return
	}
	if client == nil {
		t.Fatal("LoadClient() client = nil with nil error")
	}
	names := client.ProviderNames()
	defaultProvider := client.DefaultProvider()
	if defaultProvider != "" && !containsString(names, defaultProvider) {
		t.Fatalf("DefaultProvider() = %q, not in ProviderNames() = %v", defaultProvider, names)
	}
}

func checkCmdutilSeedProvidersConfig(t *testing.T, tc cmdutilSeedConfig) {
	t.Helper()
	client, err := loadCmdutilFuzzedProviders(t, tc.providersTOML)
	assertCmdutilProvidersLoadVerdict(t, client, err)
	if tc.wantErr {
		if err == nil {
			t.Fatal("LoadClient() error = nil, want error")
		}
		return
	}
	if err != nil {
		t.Fatalf("LoadClient() error = %v", err)
	}
	if got := client.DefaultProvider(); got != tc.wantDefault {
		t.Fatalf("DefaultProvider() = %q, want %q", got, tc.wantDefault)
	}
	got := client.ProviderNames()
	for _, want := range tc.wantContains {
		if !containsString(got, want) {
			t.Fatalf("ProviderNames() = %v, want it to contain %q", got, want)
		}
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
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
