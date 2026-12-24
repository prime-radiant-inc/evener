package cmdutil

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/buildinfo"
	"primeradiant.com/evener/llm/providers/tokenauth"
	"primeradiant.com/evener/llm/registry"
)

// isolateRoots points XDG_CONFIG_HOME, XDG_STATE_HOME, and HOME at fresh
// temp dirs and clears the two EVENER_*_CONFIG env vars so each test starts
// from a clean, predictable tri-state. t.Setenv("", ...) before os.Unsetenv
// registers the pre-test value for cleanup-time restore; os.Unsetenv alone
// (without the preceding t.Setenv) would leave the var unset for the rest of
// the test binary once this test returns.
func isolateRoots(t *testing.T) (configRoot, stateRoot string) {
	t.Helper()
	configHome, stateHome := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("HOME", t.TempDir())
	for _, name := range []string{"EVENER_PROVIDERS_CONFIG", "EVENER_CREDENTIALS_CONFIG"} {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
	return filepath.Join(configHome, "evener"), filepath.Join(stateHome, "evener")
}

func TestProvidersConfigPathTriState(t *testing.T) {
	configRoot, _ := isolateRoots(t)
	if path, none := ProvidersConfigPath(); none || path != filepath.Join(configRoot, "providers.toml") {
		t.Fatalf("unset: %q %v", path, none)
	}
	t.Setenv("EVENER_PROVIDERS_CONFIG", "")
	if path, none := ProvidersConfigPath(); !none || path != "" {
		t.Fatalf("present and empty means no user layer (spec §10): %q %v", path, none)
	}
	t.Setenv("EVENER_PROVIDERS_CONFIG", "/x/providers.toml")
	if path, none := ProvidersConfigPath(); none || path != "/x/providers.toml" {
		t.Fatalf("set: %q %v", path, none)
	}
}

// unsetForTest clears names for the rest of the test and restores them after.
func unsetForTest(t *testing.T, names ...string) {
	t.Helper()
	for _, name := range names {
		t.Setenv(name, "")
		os.Unsetenv(name)
	}
}

// A process started without HOME resolves the user layer under the home the
// account database records, so it keeps the user's providers and keys.
func TestProvidersConfigPathWithoutHOMEUsesTheAccountHome(t *testing.T) {
	account, err := user.Current()
	if err != nil || !filepath.IsAbs(account.HomeDir) {
		t.Skipf("no absolute account home for the current user: %v", err)
	}
	unsetForTest(t, "HOME", "XDG_CONFIG_HOME", "EVENER_PROVIDERS_CONFIG", "EVENER_CREDENTIALS_CONFIG")
	root := filepath.Join(account.HomeDir, ".config", "evener")
	if path, none := ProvidersConfigPath(); none || path != filepath.Join(root, "providers.toml") {
		t.Fatalf("providers path = %q %v, want it under the account home", path, none)
	}
	if got := CredentialsPath(); got != filepath.Join(root, "credentials.toml") {
		t.Fatalf("credentials path = %q, want it under the account home", got)
	}
}

// With no absolute config root (only relative HOME and XDG_CONFIG_HOME) there
// is no user layer and no credentials file: neither resolves against the
// working directory.
func TestProvidersConfigPathWithoutConfigRoot(t *testing.T) {
	unsetForTest(t, "EVENER_PROVIDERS_CONFIG", "EVENER_CREDENTIALS_CONFIG")
	t.Setenv("HOME", "home")
	t.Setenv("XDG_CONFIG_HOME", "xdg")
	if path, none := ProvidersConfigPath(); !none || path != "" {
		t.Fatalf("no config root: %q %v, want empty path and no user layer", path, none)
	}
	if got := CredentialsPath(); got != "" {
		t.Fatalf("credentials path = %q, want none without a config root", got)
	}
	t.Setenv("EVENER_PROVIDERS_CONFIG", "/x/providers.toml")
	if path, none := ProvidersConfigPath(); none || path != "/x/providers.toml" {
		t.Fatalf("explicit override without a config root: %q %v", path, none)
	}
	if got := CredentialsPath(); got != "/x/credentials.toml" {
		t.Fatalf("credentials path = %q, want the explicit providers path's sibling", got)
	}
}

// Without a config root the registry loads no user layer and no stored keys,
// even when the working directory holds files at every relative spelling of
// one.
func TestLoadRegistryWithoutConfigRootIgnoresTheWorkingDirectory(t *testing.T) {
	isolateRoots(t)
	t.Setenv("HOME", "home")
	t.Setenv("XDG_CONFIG_HOME", "xdg")
	cwd := t.TempDir()
	t.Chdir(cwd)
	for _, dir := range []string{
		filepath.Join(".config", "evener"),
		filepath.Join("xdg", "evener"),
		filepath.Join("home", ".config", "evener"),
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "providers.toml"), []byte("default = \"work\"\n[providers.work]\nbase = \"openai\"\nbase_url = \"https://gw.example.com/v1\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "credentials.toml"), []byte("schema = 1\n[providers.work]\napi_key = \"from-cwd\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r, store, err := LoadRegistry(registry.WithOffline(true), registry.WithoutCache())
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	if _, err := r.Resolve("work/gpt-5.5"); err == nil {
		t.Fatal("a providers.toml under the working directory became the user layer")
	}
	if key, ok := store.Get("work"); ok {
		t.Fatalf("a credentials.toml under the working directory was loaded: %q", key)
	}
}

func TestCredentialsPathPrecedence(t *testing.T) {
	configRoot, _ := isolateRoots(t)
	if got := CredentialsPath(); got != filepath.Join(configRoot, "credentials.toml") {
		t.Fatalf("default: %q", got)
	}
	t.Setenv("EVENER_PROVIDERS_CONFIG", "/x/providers.toml")
	if got := CredentialsPath(); got != "/x/credentials.toml" {
		t.Fatalf("sibling of the providers path: %q", got)
	}
	t.Setenv("EVENER_PROVIDERS_CONFIG", "")
	if got := CredentialsPath(); got != filepath.Join(configRoot, "credentials.toml") {
		t.Fatalf("no user layer falls back to the config root: %q", got)
	}
	t.Setenv("EVENER_CREDENTIALS_CONFIG", "/y/creds.toml")
	if got := CredentialsPath(); got != "/y/creds.toml" {
		t.Fatalf("explicit wins: %q", got)
	}
}

func TestLoadRegistryUsesStoreAndUserLayer(t *testing.T) {
	configRoot, stateRoot := isolateRoots(t)
	if err := os.MkdirAll(configRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configRoot, "providers.toml"), []byte("default = \"work\"\n[providers.work]\nbase = \"openai\"\nbase_url = \"https://gw.example.com/v1\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configRoot, "credentials.toml"), []byte("schema = 1\n[providers.work]\napi_key = \"from-store\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r, store, err := LoadRegistry(registry.WithOffline(true), registry.WithoutCache())
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	if store == nil || r.StateRoot() != stateRoot {
		t.Fatalf("store %v, state root %q", store, r.StateRoot())
	}
	res, err := r.Resolve("work/gpt-5.5")
	if err != nil || res.Credential.Source != "store" || res.Credential.Value != "from-store" {
		t.Fatalf("the store's file layer is looked up by instance name (spec §10): %v %+v", err, res.Credential)
	}
	if !strings.Contains(r.UserLayerNote(), "providers.toml") {
		t.Fatalf("user layer note: %q", r.UserLayerNote())
	}
}

func TestLoadRegistryReportsOldSchema(t *testing.T) {
	configRoot, _ := isolateRoots(t)
	if err := os.MkdirAll(configRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configRoot, "providers.toml"), []byte("default = \"openai\"\n[instances.openai]\ntype = \"openai\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, err := LoadRegistry(registry.WithOffline(true), registry.WithoutCache())
	if !errors.Is(err, registry.ErrOldSchema) {
		t.Fatalf("want ErrOldSchema, got %v", err)
	}
}

func TestLoadRegistryHonorsEmptyProvidersConfig(t *testing.T) {
	configRoot, _ := isolateRoots(t)
	if err := os.MkdirAll(configRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configRoot, "providers.toml"), []byte("default = \"work\"\n[providers.work]\nbase = \"openai\"\nbase_url = \"https://gw.example.com/v1\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("EVENER_PROVIDERS_CONFIG", "")
	r, _, err := LoadRegistry(registry.WithOffline(true), registry.WithoutCache())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Resolve("work/gpt-5.5"); err == nil {
		t.Fatal("present and empty EVENER_PROVIDERS_CONFIG still loaded the default user layer")
	}
}

// A caller's explicit providers.toml wins over the default user layer, even
// when no config root resolves.
func TestLoadRegistryCallerConfigPathWinsWithoutConfigRoot(t *testing.T) {
	isolateRoots(t)
	t.Setenv("HOME", "home")
	t.Setenv("XDG_CONFIG_HOME", "xdg")
	path := filepath.Join(t.TempDir(), "providers.toml")
	if err := os.WriteFile(path, []byte("default = \"work\"\n[providers.work]\nbase = \"openai\"\nbase_url = \"https://gw.example.com/v1\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, _, err := LoadRegistry(registry.WithOffline(true), registry.WithoutCache(), registry.WithConfigPath(path))
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	if _, err := r.Resolve("work/gpt-5.5"); err != nil {
		t.Fatalf("the caller's providers.toml was not loaded: %v", err)
	}
}

func TestNewRegistryClientWiresTheProcessSeams(t *testing.T) {
	_, stateRoot := isolateRoots(t)
	r, _, err := LoadRegistry(registry.WithOffline(true), registry.WithoutCache())
	if err != nil {
		t.Fatal(err)
	}
	c := NewRegistryClient(r, t.TempDir())
	if c == nil || c.Registry() != r {
		t.Fatal("client carries the registry")
	}
	if tokenauth.DefaultCodex.StateDir != stateRoot || tokenauth.ClientVersion != buildinfo.Version() {
		t.Fatalf("seams: %q %q", tokenauth.DefaultCodex.StateDir, tokenauth.ClientVersion)
	}
}

// With no state home the registry still loads for read-only use, from the
// embedded catalog and with no state root; a caller that names its own root
// gets it.
func TestLoadRegistryWithoutStateHomeLoadsRootless(t *testing.T) {
	isolateRoots(t)
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "home") // relative: names no usable home

	r, _, err := LoadRegistry(registry.WithOffline(true), registry.WithoutCache())
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	if r.StateRoot() != "" {
		t.Fatalf("StateRoot = %q, want empty", r.StateRoot())
	}

	chosen := t.TempDir()
	r, _, err = LoadRegistry(registry.WithOffline(true), registry.WithoutCache(), registry.WithStateRoot(chosen))
	if err != nil {
		t.Fatalf("LoadRegistry with WithStateRoot: %v", err)
	}
	if r.StateRoot() != chosen {
		t.Fatalf("StateRoot = %q, want %q", r.StateRoot(), chosen)
	}
}
