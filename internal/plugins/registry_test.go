package plugins

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadRegistry_AbsentReturnsEmptyV2(t *testing.T) {
	r, err := LoadRegistry(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil {
		t.Fatalf("LoadRegistry absent: %v", err)
	}
	if r.Version != 2 || r.Plugins == nil || len(r.Plugins) != 0 {
		t.Fatalf("absent registry = %+v, want {Version:2, Plugins:{}}", r)
	}
}

func TestSaveLoadRegistry_RoundTrip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "installed_plugins.json")
	in := Registry{
		Version: 2,
		Plugins: map[string][]InstallEntry{
			"widget@acme": {{
				InstallPath:  "/store/cache/acme/widget/abc123",
				Version:      "1.0.0",
				GitCommitSha: "abc123",
				InstalledAt:  time.Unix(1000, 0).UTC(),
				LastUpdated:  time.Unix(2000, 0).UTC(),
				Enabled:      true,
				Source:       Source{Kind: SourceDirectory, Path: "/store/cache/acme/widget"},
			}},
		},
	}
	if err := SaveRegistry(p, in); err != nil {
		t.Fatalf("SaveRegistry: %v", err)
	}
	out, err := LoadRegistry(p)
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	got := out.Plugins["widget@acme"][0]
	if got.InstallPath != "/store/cache/acme/widget/abc123" || got.Version != "1.0.0" || !got.Enabled {
		t.Fatalf("round-trip entry = %+v", got)
	}
}

func TestLoadRegistry_LeavesNonLegacyInstallPathAlone(t *testing.T) {
	p := filepath.Join(t.TempDir(), "installed_plugins.json")
	body := `{"version":2,"plugins":{"widget@acme":[{"installPath":"/store/cache/acme/widget/abc123","version":"1.0.0","enabled":true}]}}`
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := LoadRegistry(p)
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	if got := r.Plugins["widget@acme"][0].InstallPath; got != "/store/cache/acme/widget/abc123" {
		t.Fatalf("InstallPath = %q, want unchanged", got)
	}
}

func TestLoadRegistry_RejectsUnknownVersion(t *testing.T) {
	p := filepath.Join(t.TempDir(), "installed_plugins.json")
	os.WriteFile(p, []byte(`{"version":99,"plugins":{}}`), 0o644)
	if _, err := LoadRegistry(p); err == nil {
		t.Fatal("expected error for unsupported schema version 99")
	}
}

func TestLoadRegistry_AFileWithNoPluginsMapLoadsWithAnEmptyOne(t *testing.T) {
	p := filepath.Join(t.TempDir(), "installed_plugins.json")
	if err := os.WriteFile(p, []byte(`{"version":2}`), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := LoadRegistry(p)
	if err != nil {
		t.Fatalf("LoadRegistry: %v", err)
	}
	if r.Plugins == nil {
		t.Fatal("Plugins is nil; callers write into it")
	}
}

func TestLoadRegistry_RejectsMalformedJSON(t *testing.T) {
	p := filepath.Join(t.TempDir(), "installed_plugins.json")
	if err := os.WriteFile(p, []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRegistry(p); err == nil {
		t.Fatal("LoadRegistry accepted malformed JSON")
	}
}

func TestSaveRegistry_FailsWhereTheStoreCannotBeCreated(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SaveRegistry(filepath.Join(blocker, "installed_plugins.json"), Registry{}); err == nil {
		t.Fatal("SaveRegistry succeeded below a regular file")
	}
}

func TestSaveRegistry_WritesAnEmptyPluginsObjectForANilMap(t *testing.T) {
	p := filepath.Join(t.TempDir(), "installed_plugins.json")
	if err := SaveRegistry(p, Registry{}); err != nil {
		t.Fatal(err)
	}
	r, err := LoadRegistry(p)
	if err != nil || r.Version != 2 || r.Plugins == nil {
		t.Fatalf("LoadRegistry = %+v, %v; want version 2 and a non-nil map", r, err)
	}
}
