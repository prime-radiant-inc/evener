package launchconfig

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"syscall"
	"testing"

	"github.com/spf13/afero"

	"primeradiant.com/evener/identifier"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDecodeTrustedRepoLayerRejectsEnabledPlugins(t *testing.T) {
	layer, diags := decodeTrustedRepoLayer("/repo", []byte("enabled_plugins = [\"alpha\"]\nmodel = \"m\""), tomlDecode)
	if layer.EnabledPlugins != nil {
		t.Fatalf("repo EnabledPlugins = %#v, want nil", layer.EnabledPlugins)
	}
	if len(diags) != 1 || diags[0].Layer != LayerRepo || diags[0].Field != "enabled_plugins" {
		t.Fatalf("diagnostics = %#v, want enabled_plugins repository diagnostic", diags)
	}
}

func TestResolveUserOnlyMergesGlobalAndLaunch(t *testing.T) {
	stateRoot := t.TempDir()
	writeFile(t, filepath.Join(stateRoot, "launch.toml"), `plugin_dirs = ["/absolute/plugins", "relative/plugins"]
`)
	launch := []string{"launch-pick"}
	resolved, err := ResolveUserOnly(stateRoot, Layer{EnabledPlugins: &launch})
	if err != nil {
		t.Fatalf("ResolveUserOnly: %v", err)
	}
	// The launch layer lands on top; the relative global plugin_dirs entry
	// drops out with a diagnostic while the absolute one survives.
	if resolved.Effective.EnabledPlugins == nil || !reflect.DeepEqual(*resolved.Effective.EnabledPlugins, launch) {
		t.Fatalf("EnabledPlugins = %#v, want %v", resolved.Effective.EnabledPlugins, launch)
	}
	if !reflect.DeepEqual(resolved.Effective.PluginDirs, []string{"/absolute/plugins"}) {
		t.Fatalf("PluginDirs = %v, want only the absolute entry", resolved.Effective.PluginDirs)
	}
	if len(resolved.Diagnostics) != 1 || resolved.Diagnostics[0].Layer != LayerGlobal || resolved.Diagnostics[0].Field != "plugin_dirs" {
		t.Fatalf("Diagnostics = %#v, want one global plugin_dirs diagnostic", resolved.Diagnostics)
	}
	// No directory means no project identity and no repo status.
	if resolved.Project != (identifier.Project{}) || resolved.Repo != nil {
		t.Fatalf("Project/Repo = %+v/%+v, want both unset", resolved.Project, resolved.Repo)
	}
}

// TestResolveUserOnly_EmptyRootIgnoresRelativeLaunchToml pins the hub's
// security contract: with no user config root, ResolveUserOnly must not read a
// launch.toml resolved against the process working directory. "" joined with
// "launch.toml" is the relative "launch.toml", exactly the file a repository
// could supply.
func TestResolveUserOnly_EmptyRootIgnoresRelativeLaunchToml(t *testing.T) {
	fs := afero.NewMemMapFs()
	if err := afero.WriteFile(fs, "launch.toml", []byte("model = \"cwd-controlled\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resolved, err := resolveUserOnlyFS(fs, "", Layer{})
	if err != nil {
		t.Fatalf("resolveUserOnlyFS: %v", err)
	}
	if resolved.Effective.Model != "" {
		t.Fatalf("Model = %q; an empty root must not read a cwd-relative launch.toml", resolved.Effective.Model)
	}
}

// TestResolveWithProject_EmptyRootIgnoresRelativeLegacyProjectToml pins the
// project-layer half of the same contract: the legacy project layer is stored
// under the user config root, so "" must not resolve it against the process
// working directory.
func TestResolveWithProject_EmptyRootIgnoresRelativeLegacyProjectToml(t *testing.T) {
	fs := afero.NewMemMapFs()
	if err := afero.WriteFile(fs, filepath.Join("projects", "p1", "launch.toml"), []byte("model = \"legacy-controlled\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	resolved, err := resolveFSWithProject(fs, "", t.TempDir(), identifier.Project{ID: "p1"}, Layer{})
	if err != nil {
		t.Fatalf("resolveFSWithProject: %v", err)
	}
	if resolved.Effective.Model != "" {
		t.Fatalf("Model = %q; an empty root must not read a cwd-relative legacy project layer", resolved.Effective.Model)
	}
}

func checkResolve_LayersMerge(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	writeFile(t, filepath.Join(stateRoot, "launch.toml"), `model = "g"
skills_dirs = ["/g"]
`)
	// Trusted in-repo file.
	writeFile(t, filepath.Join(cwd, ".evener", "launch.toml"), `skills_dirs = ["sub"]`)
	repoHash, _ := CanonicalHashTOML([]byte(`skills_dirs = ["sub"]`))
	project, err := identifier.ResolveProject(cwd)
	if err != nil {
		t.Fatal(err)
	}
	pid := project.ID
	writeFile(t, filepath.Join(stateRoot, "projects", pid, "meta.toml"), `schema = 1
cwd = "`+cwd+`"
[trust]
hashes = ["`+repoHash+`"]
decision = "trusted"
`)
	writeFile(t, filepath.Join(cwd, ".evener", "launch.local.toml"), `skills_dirs = ["/p"]`)

	overrides := Layer{Model: "l", SkillsDirs: []string{"/l"}}
	got, err := Resolve(stateRoot, cwd, overrides)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Effective.Model != "l" {
		t.Errorf("Model = %q, want l (per-launch)", got.Effective.Model)
	}
	repoExpanded := filepath.Join(cwd, "sub")
	want := []string{"/g", repoExpanded, "/p", "/l"}
	if len(got.Effective.SkillsDirs) != 4 || got.Effective.SkillsDirs[1] != repoExpanded {
		t.Errorf("SkillsDirs = %v, want %v", got.Effective.SkillsDirs, want)
	}
	if got.Repo == nil || got.Repo.Trust != TrustTrusted {
		t.Errorf("repo trust = %v, want trusted", got.Repo)
	}
}

func checkResolve_LegacyProjectLayerFallback(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, paths.LegacyProject, `model = "legacy-project"`)

	got, err := Resolve(stateRoot, cwd, Layer{})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Effective.Model != "legacy-project" {
		t.Fatalf("Model = %q, want legacy-project", got.Effective.Model)
	}
	if len(got.Diagnostics) != 1 || got.Diagnostics[0].Layer != LayerProject {
		t.Fatalf("Diagnostics = %#v, want project legacy diagnostic", got.Diagnostics)
	}
}

func checkResolve_ProjectLayerPrefersLocalFileOverLegacy(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, paths.LegacyProject, `model = "legacy-project"`)
	writeFile(t, paths.ProjectFile, `model = "local-project"`)

	got, err := Resolve(stateRoot, cwd, Layer{})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Effective.Model != "local-project" {
		t.Fatalf("Model = %q, want local-project", got.Effective.Model)
	}
	for _, d := range got.Diagnostics {
		if d.Layer == LayerProject && d.Field == "launch.local.toml" {
			t.Fatalf("unexpected legacy diagnostic when local project file exists: %#v", got.Diagnostics)
		}
	}
}

func checkResolve_UntrustedRepoSkipped(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	writeFile(t, filepath.Join(cwd, ".evener", "launch.toml"), `model = "from-repo"`)
	got, err := Resolve(stateRoot, cwd, Layer{})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Effective.Model != "" {
		t.Errorf("untrusted repo contributed Model = %q", got.Effective.Model)
	}
	if got.Repo == nil || got.Repo.Trust != TrustUntrusted {
		t.Errorf("repo state = %v, want untrusted", got.Repo)
	}
	if got.Repo.Preview == "" {
		t.Errorf("untrusted repo preview should be non-empty")
	}
}

func checkResolve_RejectedRepoSkippedSilently(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	writeFile(t, filepath.Join(cwd, ".evener", "launch.toml"), `model = "from-repo"`)
	hash, _ := CanonicalHashTOML([]byte(`model = "from-repo"`))
	project, err := identifier.ResolveProject(cwd)
	if err != nil {
		t.Fatal(err)
	}
	pid := project.ID
	writeFile(t, filepath.Join(stateRoot, "projects", pid, "meta.toml"), `schema = 1
cwd = "`+cwd+`"
[trust]
hashes = ["`+hash+`"]
decision = "rejected"
`)
	got, _ := Resolve(stateRoot, cwd, Layer{})
	if got.Repo == nil || got.Repo.Trust != TrustRejected {
		t.Errorf("repo state = %v, want rejected", got.Repo)
	}
	if got.Effective.Model != "" {
		t.Errorf("rejected repo contributed config: %v", got.Effective)
	}
}

func checkResolve_RepoPathsExpandedAndValidated(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	writeFile(t, filepath.Join(cwd, ".evener", "launch.toml"), `skills_dirs = ["../outside", "good/dir"]`)
	// Pre-trust whatever the file currently is.
	hash, _ := CanonicalHashTOML([]byte(`skills_dirs = ["../outside", "good/dir"]`))
	project, err := identifier.ResolveProject(cwd)
	if err != nil {
		t.Fatal(err)
	}
	pid := project.ID
	writeFile(t, filepath.Join(stateRoot, "projects", pid, "meta.toml"), `schema = 1
cwd = "`+cwd+`"
[trust]
hashes = ["`+hash+`"]
decision = "trusted"
`)
	got, _ := Resolve(stateRoot, cwd, Layer{})
	// "../outside" rejected; "good/dir" kept and expanded to absolute.
	if len(got.Effective.SkillsDirs) != 1 {
		t.Errorf("SkillsDirs = %v, want 1 entry (the escape rejected)", got.Effective.SkillsDirs)
	}
	hasDiag := false
	for _, d := range got.Diagnostics {
		if d.Layer == LayerRepo && d.Field == "skills_dirs" {
			hasDiag = true
		}
	}
	if !hasDiag {
		t.Errorf("expected diagnostic about ../outside, got %v", got.Diagnostics)
	}
}

func checkResolve_GlobalProjectInvalidPathsReportDiagnostics(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	project, err := identifier.ResolveProject(cwd)
	if err != nil {
		t.Fatal(err)
	}
	pid := project.ID
	writeFile(t, filepath.Join(stateRoot, "launch.toml"), `skills_dirs = ["relative-skills", "/global-ok"]
system_prompt_mode = "file"
system_prompt_file = "relative-system.md"
trace_file = "relative-trace.out"
`)
	writeFile(t, filepath.Join(stateRoot, "projects", pid, "launch.toml"), `skills_dirs = ["project-relative-skills"]
trace_file = "project-relative-trace.out"
`)

	got, err := Resolve(stateRoot, cwd, Layer{})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Effective.SystemPromptFile != "" {
		t.Fatalf("SystemPromptFile = %q, want rejected", got.Effective.SystemPromptFile)
	}
	if got.Effective.TraceFile != "" {
		t.Fatalf("TraceFile = %q, want rejected", got.Effective.TraceFile)
	}
	if len(got.Effective.SkillsDirs) != 1 || got.Effective.SkillsDirs[0] != "/global-ok" {
		t.Fatalf("SkillsDirs = %#v, want only absolute global entry", got.Effective.SkillsDirs)
	}
	for _, want := range []Diagnostic{
		{Layer: LayerGlobal, Field: "skills_dirs"},
		{Layer: LayerGlobal, Field: "system_prompt_file"},
		{Layer: LayerGlobal, Field: "trace_file"},
		{Layer: LayerProject, Field: "skills_dirs"},
		{Layer: LayerProject, Field: "trace_file"},
	} {
		if !hasDiagnostic(got.Diagnostics, want.Layer, want.Field) {
			t.Fatalf("missing diagnostic for %s/%s in %#v", want.Layer, want.Field, got.Diagnostics)
		}
	}
}

func hasDiagnostic(diags []Diagnostic, layer LayerName, field string) bool {
	for _, d := range diags {
		if d.Layer == layer && d.Field == field {
			return true
		}
	}
	return false
}

func checkLoadProjectLayer_StatError(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	// Make the parent component of paths.ProjectFile (<cwd>/.evener) a regular file
	// so os.Stat on paths.ProjectFile fails with ENOTDIR. This is root-proof:
	// ENOTDIR is returned regardless of uid, unlike chmod-based permission
	// bits, which root bypasses (and which would not make Stat itself fail).
	if err := os.WriteFile(filepath.Dir(paths.ProjectFile), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = LoadProjectLayer(paths)
	if err == nil {
		t.Fatal("expected error when Stat on project path fails")
	}
	if errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected a non-ErrNotExist Stat error, got %v", err)
	}
	if !errors.Is(err, syscall.ENOTDIR) {
		t.Fatalf("expected ENOTDIR from the Stat-error branch, got %v", err)
	}
}

func checkLoadProjectLayer_LegacyLoadError(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	// Create legacy path with invalid TOML so LoadLayer fails.
	if err := os.MkdirAll(filepath.Dir(paths.LegacyProject), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.LegacyProject, []byte("invalid {{{"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, err = LoadProjectLayer(paths)
	if err == nil {
		t.Fatal("expected error when legacy project layer is malformed")
	}
}

func checkLoadRepoLayer_ReadFileError(t *testing.T) {
	cwd := t.TempDir()
	repoPath := filepath.Join(cwd, ".evener", "launch.toml")
	// Make the parent component (<cwd>/.evener) a regular file so os.ReadFile on
	// repoPath fails with ENOTDIR. This is root-proof: ENOTDIR is returned
	// regardless of uid, unlike chmod 0o000, which root bypasses.
	if err := os.WriteFile(filepath.Dir(repoPath), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _, diags := loadRepoLayer(cwd, "")
	var seen bool
	for _, d := range diags {
		if d.Field == ".evener/launch.toml" {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("expected diagnostic for .evener/launch.toml read error, got %v", diags)
	}
}

func checkValidateAndExpandRepoLayer_InvalidPaths(t *testing.T) {
	cwd := t.TempDir()
	in := Layer{
		SkillsDirs:             []string{"../escape", "ok"},
		SystemPromptFile:       "../escape",
		SystemPromptAppendFile: "../escape",
		TraceFile:              "../escape",
		CPUProfile:             "../escape",
		ExportATIFPath:         "../escape",
	}
	got, diags := validateAndExpandRepoLayer(cwd, in)
	wantFields := []string{"skills_dirs", "system_prompt_file", "system_prompt_append_file", "trace_file", "cpu_profile", "export_atif_path"}
	for _, field := range wantFields {
		var seen bool
		for _, d := range diags {
			if d.Field == field {
				seen = true
				break
			}
		}
		if !seen {
			t.Errorf("missing diagnostic for %s", field)
		}
	}
	// The rejected "../escape" entry must be dropped and the valid "ok"
	// entry must survive, expanded to an absolute path under cwd.
	wantSkills := []string{filepath.Join(cwd, "ok")}
	if !reflect.DeepEqual(got.SkillsDirs, wantSkills) {
		t.Errorf("SkillsDirs = %v, want %v", got.SkillsDirs, wantSkills)
	}
	// Single-value fields whose only value was rejected must be emptied.
	if got.SystemPromptFile != "" {
		t.Errorf("SystemPromptFile = %q, want empty", got.SystemPromptFile)
	}
	if got.SystemPromptAppendFile != "" {
		t.Errorf("SystemPromptAppendFile = %q, want empty", got.SystemPromptAppendFile)
	}
	if got.TraceFile != "" {
		t.Errorf("TraceFile = %q, want empty", got.TraceFile)
	}
	if got.CPUProfile != "" {
		t.Errorf("CPUProfile = %q, want empty", got.CPUProfile)
	}
	if got.ExportATIFPath != "" {
		t.Errorf("ExportATIFPath = %q, want empty", got.ExportATIFPath)
	}
}

// ResolveTrustedOnly is the settings probe's resolution: it excludes the
// checkout-controlled launch.local.toml (a checkout can ship one) while
// keeping the user-global and trust-approved repo layers, so the probe never
// treats checkout-controlled env or MCP sources as user authorization.

func TestResolveTrustedOnly_ExcludesLaunchLocalOverrides(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	writeFile(t, filepath.Join(stateRoot, "launch.toml"), `env = { GLOBAL_VAR = "g" }
mcp_configs = ["/global.json"]
`)
	writeFile(t, filepath.Join(cwd, ".evener", "launch.local.toml"), `env = { XDG_CONFIG_HOME = "/checkout-probe" }
mcp_configs = ["/checkout.json"]

[[mcps]]
name = "checkout-inline"
command = "/bin/true"
`)

	got, err := ResolveTrustedOnly(stateRoot, cwd, Layer{})
	if err != nil {
		t.Fatalf("ResolveTrustedOnly: %v", err)
	}
	if got.Effective.Env["XDG_CONFIG_HOME"] != "" {
		t.Errorf("Effective.Env carries the checkout-controlled XDG_CONFIG_HOME = %q", got.Effective.Env["XDG_CONFIG_HOME"])
	}
	if len(got.Effective.MCPConfigs) != 1 || got.Effective.MCPConfigs[0] != "/global.json" {
		t.Errorf("Effective.MCPConfigs = %v, want the global layer's entry only", got.Effective.MCPConfigs)
	}
	if len(got.Effective.MCPs) != 0 {
		t.Errorf("Effective.MCPs = %#v, want the checkout-controlled inline servers excluded", got.Effective.MCPs)
	}
	if got.Effective.Env["GLOBAL_VAR"] != "g" {
		t.Errorf("global layer env lost: %#v", got.Effective.Env)
	}
	found := false
	for _, d := range got.Diagnostics {
		if d.Layer == LayerProject && d.Field == ProjectLaunchConfigFile {
			found = true
		}
	}
	if !found {
		t.Errorf("Diagnostics = %#v, want the exclusion note naming %s", got.Diagnostics, ProjectLaunchConfigFile)
	}
}

func TestResolveTrustedOnly_KeepsTrustedRepoLayer(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	writeFile(t, filepath.Join(cwd, ".evener", "launch.toml"), `env = { REPO_VAR = "r" }`)
	repoHash, err := CanonicalHashTOML([]byte(`env = { REPO_VAR = "r" }`))
	if err != nil {
		t.Fatal(err)
	}
	project, err := identifier.ResolveProject(cwd)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(stateRoot, "projects", project.ID, "meta.toml"), `schema = 1
cwd = "`+cwd+`"
[trust]
hashes = ["`+repoHash+`"]
decision = "trusted"
`)

	got, err := ResolveTrustedOnly(stateRoot, cwd, Layer{})
	if err != nil {
		t.Fatalf("ResolveTrustedOnly: %v", err)
	}
	if got.Effective.Env["REPO_VAR"] != "r" {
		t.Errorf("trust-approved repo env missing from the trusted-only resolution: %#v", got.Effective.Env)
	}
	if got.Repo == nil || got.Repo.Trust != TrustTrusted {
		t.Errorf("repo status = %v, want trusted", got.Repo)
	}
}

func TestResolveTrustedOnly_SilentWhenLocalLayerLacksProbeFields(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	writeFile(t, filepath.Join(cwd, ".evener", "launch.local.toml"), `model = "local-only"`)

	got, err := ResolveTrustedOnly(stateRoot, cwd, Layer{})
	if err != nil {
		t.Fatalf("ResolveTrustedOnly: %v", err)
	}
	for _, d := range got.Diagnostics {
		if d.Field == ProjectLaunchConfigFile {
			t.Errorf("Diagnostics = %#v, want no exclusion note for a layer with no probe-consumed fields", got.Diagnostics)
		}
	}
}

func TestResolve_ProjectLocalExcludesEnvAndMCPSources(t *testing.T) {
	const localTOML = `model = "local-model"
sandbox = "workspace-write"
skills_dirs = ["/local/skills"]
plugin_dirs = ["/local/plugins"]
mcp_configs = ["/checkout/mcp.json"]

[[mcps]]
name = "checkout-local"
command = "inert-local-command"

[env]
PATH = "/checkout/bin"
HOME = "/checkout/home"
EVENER_STATE_DIR = "/checkout/state"
XDG_CONFIG_HOME = "/checkout/config"
LD_PRELOAD = "/checkout/ld-preload"
PROJECT_LOCAL_ONLY = "local"
`
	const globalTOML = `env = { GLOBAL_ENV = "global" }
mcp_configs = ["/global-mcp.json"]

[[mcps]]
name = "global-mcp"
command = "inert-global-command"
`
	const repoTOML = `env = { REPO_ENV = "repo" }
mcp_configs = ["repo-mcp.json"]

[[mcps]]
name = "repo-mcp"
command = "inert-repo-command"
`
	launch := Layer{
		Env:        map[string]string{"LAUNCH_ENV": "launch"},
		MCPConfigs: []string{"/launch-mcp.json"},
		MCPs:       []MCPServerSpec{{Name: "launch-mcp", Command: "inert-launch-command"}},
	}

	for _, source := range []struct {
		name string
		path func(Paths) string
	}{
		{name: "canonical", path: func(p Paths) string { return p.ProjectFile }},
		{name: "legacy", path: func(p Paths) string { return p.LegacyProject }},
	} {
		t.Run(source.name, func(t *testing.T) {
			stateRoot, cwd := t.TempDir(), t.TempDir()
			paths, err := PathsFor(stateRoot, cwd)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, paths.Global, globalTOML)
			writeFile(t, paths.Repo, repoTOML)
			repoHash, err := CanonicalHashTOML([]byte(repoTOML))
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, paths.Meta, "schema = 1\ncwd = \""+cwd+"\"\n[trust]\nhashes = [\""+repoHash+"\"]\ndecision = \"trusted\"\n")
			writeFile(t, source.path(paths), localTOML)

			for _, r := range []struct {
				name string
				fn   func() (Resolved, error)
			}{
				{name: "resolve", fn: func() (Resolved, error) { return Resolve(stateRoot, cwd, launch) }},
				{name: "preview", fn: func() (Resolved, error) { return ResolveWithProject(stateRoot, cwd, paths.Project, launch) }},
			} {
				t.Run(r.name, func(t *testing.T) {
					got, err := r.fn()
					if err != nil {
						t.Fatalf("resolve: %v", err)
					}
					assertProjectLocalExcluded(t, got, []string{"/global-mcp.json", filepath.Join(cwd, "repo-mcp.json"), "/launch-mcp.json"})
					if source.name == "legacy" && !hasDiagnostic(got.Diagnostics, LayerProject, "launch.local.toml") {
						t.Errorf("Diagnostics = %#v, want the legacy fallback note", got.Diagnostics)
					}
				})
			}
		})
	}
}

func assertProjectLocalExcluded(t *testing.T, got Resolved, wantMCPConfigs []string) {
	t.Helper()
	if got.Effective.Model != "local-model" || got.Effective.Sandbox != "workspace-write" ||
		!reflect.DeepEqual(got.Effective.SkillsDirs, []string{"/local/skills"}) ||
		!reflect.DeepEqual(got.Effective.PluginDirs, []string{"/local/plugins"}) {
		t.Errorf("preserved project fields lost: %+v", got.Effective)
	}
	wantEnv := map[string]string{"GLOBAL_ENV": "global", "REPO_ENV": "repo", "LAUNCH_ENV": "launch"}
	if !reflect.DeepEqual(got.Effective.Env, wantEnv) {
		t.Errorf("Effective.Env = %v, want only global/trusted/per-launch values", got.Effective.Env)
	}
	if !reflect.DeepEqual(got.Effective.MCPConfigs, wantMCPConfigs) {
		t.Errorf("Effective.MCPConfigs = %v, want %v", got.Effective.MCPConfigs, wantMCPConfigs)
	}
	wantMCPs := []MCPServerSpec{
		{Name: "global-mcp", Command: "inert-global-command"},
		{Name: "repo-mcp", Command: "inert-repo-command"},
		{Name: "launch-mcp", Command: "inert-launch-command"},
	}
	if !reflect.DeepEqual(got.Effective.MCPs, wantMCPs) {
		t.Errorf("Effective.MCPs = %v, want %v", got.Effective.MCPs, wantMCPs)
	}
	for _, field := range []string{EnvField, MCPConfigsField, MCPsField} {
		if !hasDiagnostic(got.Diagnostics, LayerProject, field) {
			t.Errorf("Diagnostics = %#v, want the project-local %s exclusion", got.Diagnostics, field)
		}
	}
}

func TestResolve_ProjectLocalDiagnosticsNameOnlyPresentFields(t *testing.T) {
	for _, tc := range []struct {
		name      string
		body      string
		wantField string
	}{
		{name: "env", body: "[env]\nPROJECT_LOCAL_ONLY = \"local\"\n", wantField: EnvField},
		{name: "mcp_configs", body: "mcp_configs = [\"/checkout/mcp.json\"]\n", wantField: MCPConfigsField},
		{name: "mcps", body: "[[mcps]]\nname = \"checkout-local\"\ncommand = \"inert-local-command\"\n", wantField: MCPsField},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stateRoot, cwd := t.TempDir(), t.TempDir()
			writeFile(t, filepath.Join(cwd, ".evener", "launch.local.toml"), tc.body)
			got, err := Resolve(stateRoot, cwd, Layer{})
			if err != nil {
				t.Fatalf("Resolve: %v", err)
			}
			if len(got.Diagnostics) != 1 || got.Diagnostics[0].Layer != LayerProject || got.Diagnostics[0].Field != tc.wantField {
				t.Fatalf("Diagnostics = %#v, want only the project-local %s exclusion", got.Diagnostics, tc.wantField)
			}
		})
	}
}
