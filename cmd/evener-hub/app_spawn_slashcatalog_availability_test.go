package hub

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/envvars"
	"primeradiant.com/evener/internal/launchconfig"
)

// TestHubSpawnSlashCatalogOffersGardeningMemoryToFreshRoot pins the pre-session
// side of the shared availability seam: a fresh hub root gets the default memory
// binding and every save tool, so its catalog still offers the bundled skill.
func TestHubSpawnSlashCatalogOffersGardeningMemoryToFreshRoot(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cwd := t.TempDir()
	writeSlashCatalogSkill(t, filepath.Join(cwd, "skills"), "project-skill", "project-skill", "Project skill")
	resp, err := hubSpawnSlashCatalog(context.Background(), hubcore.WebConfig{}, appwire.SpawnSlashCatalogParams{CWD: cwd})
	if err != nil {
		t.Fatalf("hubSpawnSlashCatalog: %v", err)
	}
	byName := make(map[string]appwire.EvenerSkillInfo, len(resp.Skills))
	for _, entry := range resp.Skills {
		byName[entry.Name] = entry
	}
	gardening, ok := byName["gardening-memory"]
	if !ok {
		t.Fatalf("fresh-root catalog does not offer gardening-memory: %+v", resp.Skills)
	}
	if !gardening.Available || !gardening.UserInvocable || gardening.DisableModelInvocation {
		t.Fatalf("gardening-memory flags = {Available:%t UserInvocable:%t DisableModelInvocation:%t}, want offered", gardening.Available, gardening.UserInvocable, gardening.DisableModelInvocation)
	}
	if _, ok := byName["project-skill"]; !ok {
		t.Fatalf("fresh-root catalog dropped the project skill: %+v", resp.Skills)
	}
}

// TestFreshSpawnSkillAvailabilityHasNoLaunchMemoryControl guards the invariant
// behind freshSpawnSkillAvailability, which the memory_enabled launch control
// now exercises: the helper derives from the resolved launch layer, and the
// control rides argv only — env stays clean of it.
func TestFreshSpawnSkillAvailabilityDerivesFromLaunchMemory(t *testing.T) {
	for _, tc := range []struct {
		name string
		eff  launchconfig.Layer
		want bool
	}{
		{"unset (builtin default on)", launchconfig.Layer{}, true},
		{"explicit on", launchconfig.Layer{MemoryEnabled: new(true)}, true},
		{"off", launchconfig.Layer{MemoryEnabled: new(false)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := freshSpawnSkillAvailability(tc.eff); got.MemorySaveAvailable != tc.want {
				t.Fatalf("freshSpawnSkillAvailability = %+v, want MemorySaveAvailable %t", got, tc.want)
			}
		})
	}
	// The control rides argv (the --disable-memory token), never env.
	args := launchconfig.ToArgs(launchconfig.Resolved{Effective: launchconfig.Layer{MemoryEnabled: new(false)}})
	if !slices.ContainsFunc(args, func(arg string) bool { return arg == "--disable-memory=true" }) {
		t.Fatalf("launch argv %v, want the --disable-memory=true token", args)
	}
	env := launchconfig.ToEnv(launchconfig.EnvInputs{
		RunDir:   "/run",
		StateDir: "/state",
		HubToken: "token",
	})
	for _, entry := range env {
		if strings.Contains(strings.ToLower(entry), "memory") {
			t.Fatalf("launch env gained memory control %q; the control rides argv", entry)
		}
	}
}

// TestHubSpawnSlashCatalogHidesGardeningMemoryWhenLaunchDisables: a
// memory-disabled launch must hide gardening-memory, or the composer would
// offer a skill the started session cannot load.
func TestHubSpawnSlashCatalogHidesGardeningMemoryWhenLaunchDisables(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cwd := t.TempDir()
	writeSlashCatalogSkill(t, filepath.Join(cwd, "skills"), "project-skill", "project-skill", "Project skill")
	resp, err := hubSpawnSlashCatalog(context.Background(), hubcore.WebConfig{}, appwire.SpawnSlashCatalogParams{
		CWD:             cwd,
		LaunchOverrides: &appwire.LaunchConfigLayer{MemoryEnabled: new(false)},
	})
	if err != nil {
		t.Fatalf("hubSpawnSlashCatalog: %v", err)
	}
	assertCatalogHidesGardeningMemory(t, resp)
}

// TestHubSpawnSlashCatalogHidesGardeningMemoryUnderGlobalDefault: a saved
// global memory_enabled = false layer hides the skill too, without any
// per-launch override. The file's key spelling is pinned by writing the TOML
// bytes directly.
func TestHubSpawnSlashCatalogHidesGardeningMemoryUnderGlobalDefault(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	launchRoot := t.TempDir()
	cwd := t.TempDir()
	if err := os.MkdirAll(launchRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(launchRoot, "launch.toml"), []byte("memory_enabled = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeSlashCatalogSkill(t, filepath.Join(cwd, "skills"), "project-skill", "project-skill", "Project skill")
	resp, err := hubSpawnSlashCatalog(context.Background(), hubcore.WebConfig{LaunchConfigRoot: launchRoot}, appwire.SpawnSlashCatalogParams{CWD: cwd})
	if err != nil {
		t.Fatalf("hubSpawnSlashCatalog: %v", err)
	}
	assertCatalogHidesGardeningMemory(t, resp)
}

// assertCatalogHidesGardeningMemory pins both halves of the memory-off
// catalog: the governed skill is gone, and an unrelated skill stays offered.
func assertCatalogHidesGardeningMemory(t *testing.T, resp appwire.SpawnSlashCatalogResponse) {
	t.Helper()
	if hasSkill(resp.Skills, "gardening-memory") {
		t.Fatalf("memory-disabled catalog still offers gardening-memory: %+v", resp.Skills)
	}
	if !hasSkill(resp.Skills, "project-skill") {
		t.Fatalf("memory-disabled catalog dropped the project skill: %+v", resp.Skills)
	}
}

// TestHubSpawnSlashCatalogOffersHTMLGuideForInteractiveProjectLaunch pins the
// pre-session side of the HTML authoring boundary: a fresh interactive root in
// a project would load the guide, so its composer must offer it alongside the
// user-defined and memory skills. Naming the project's own default bucket
// explicitly is still a project-bound launch, because the child normalizes the
// path before binding.
func TestHubSpawnSlashCatalogOffersHTMLGuideForInteractiveProjectLaunch(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, tc := range []struct {
		name string
		env  func(t *testing.T, cwd string) map[string]string
	}{
		{"implicit default", func(*testing.T, string) map[string]string { return nil }},
		{"default bucket with a trailing separator", func(t *testing.T, cwd string) map[string]string {
			_, bucket, err := cmdutil.DefaultProjectStateDir(cwd)
			if err != nil {
				t.Fatal(err)
			}
			return map[string]string{envvars.EVENERStateDir.Name: bucket + string(os.PathSeparator)}
		}},
		{"launch state home", func(t *testing.T, cwd string) map[string]string {
			return map[string]string{envvars.XDGStateHome.Name: t.TempDir()}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			writeSlashCatalogSkill(t, filepath.Join(cwd, "skills"), "project-skill", "project-skill", "Project skill")
			resp, err := hubSpawnSlashCatalog(context.Background(), hubcore.WebConfig{}, appwire.SpawnSlashCatalogParams{
				CWD:             cwd,
				LaunchOverrides: &appwire.LaunchConfigLayer{Env: tc.env(t, cwd)},
			})
			if err != nil {
				t.Fatalf("hubSpawnSlashCatalog: %v", err)
			}
			guide, ok := slashCatalogSkill(resp, "building-html-apps")
			if !ok || !guide.Available || !guide.UserInvocable {
				t.Fatalf("interactive project catalog does not offer building-html-apps: %+v", resp.Skills)
			}
			if !hasSkill(resp.Skills, "gardening-memory") || !hasSkill(resp.Skills, "project-skill") {
				t.Fatalf("catalog dropped memory or user-defined skills: %+v", resp.Skills)
			}
		})
	}
}

// TestHubSpawnSlashCatalogHidesHTMLGuideForIneligibleLaunches pins the other
// side: an unattended launch and a launch on a custom state directory both
// start without HTML authoring, so the catalog must not offer the guide. The
// unrelated skills stay, proving only the capability-gated guide changes.
func TestHubSpawnSlashCatalogHidesHTMLGuideForIneligibleLaunches(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	for _, tc := range []struct {
		name      string
		overrides func(t *testing.T, cwd string) *appwire.LaunchConfigLayer
	}{
		{"unattended", func(*testing.T, string) *appwire.LaunchConfigLayer {
			return &appwire.LaunchConfigLayer{NonInteractive: new(true)}
		}},
		{"custom state directory", func(t *testing.T, cwd string) *appwire.LaunchConfigLayer {
			return &appwire.LaunchConfigLayer{Env: map[string]string{envvars.EVENERStateDir.Name: t.TempDir()}}
		}},
		{"launch state home with the hub default bucket", func(t *testing.T, cwd string) *appwire.LaunchConfigLayer {
			_, bucket, err := cmdutil.DefaultProjectStateDir(cwd)
			if err != nil {
				t.Fatal(err)
			}
			return &appwire.LaunchConfigLayer{Env: map[string]string{
				envvars.XDGStateHome.Name:   t.TempDir(),
				envvars.EVENERStateDir.Name: bucket,
			}}
		}},
		{"launch home fallback with the hub default bucket", func(t *testing.T, cwd string) *appwire.LaunchConfigLayer {
			_, bucket, err := cmdutil.DefaultProjectStateDir(cwd)
			if err != nil {
				t.Fatal(err)
			}
			return &appwire.LaunchConfigLayer{Env: map[string]string{
				envvars.XDGStateHome.Name:   "",
				"HOME":                      t.TempDir(),
				envvars.EVENERStateDir.Name: bucket,
			}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cwd := t.TempDir()
			writeSlashCatalogSkill(t, filepath.Join(cwd, "skills"), "project-skill", "project-skill", "Project skill")
			resp, err := hubSpawnSlashCatalog(context.Background(), hubcore.WebConfig{}, appwire.SpawnSlashCatalogParams{
				CWD:             cwd,
				LaunchOverrides: tc.overrides(t, cwd),
			})
			if err != nil {
				t.Fatalf("hubSpawnSlashCatalog: %v", err)
			}
			if hasSkill(resp.Skills, "building-html-apps") {
				t.Fatalf("ineligible launch catalog offers building-html-apps: %+v", resp.Skills)
			}
			if !hasSkill(resp.Skills, "gardening-memory") || !hasSkill(resp.Skills, "project-skill") {
				t.Fatalf("catalog dropped memory or user-defined skills: %+v", resp.Skills)
			}
		})
	}
}

func slashCatalogSkill(resp appwire.SpawnSlashCatalogResponse, name string) (appwire.EvenerSkillInfo, bool) {
	for _, entry := range resp.Skills {
		if entry.Name == name {
			return entry, true
		}
	}
	return appwire.EvenerSkillInfo{}, false
}
