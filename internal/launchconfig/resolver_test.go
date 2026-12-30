package launchconfig

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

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

func TestResolve_LayersMerge(t *testing.T) {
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
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveLocalLayer(paths, cwd, Layer{SkillsDirs: []string{"/p"}}, time.Now()); err != nil {
		t.Fatal(err)
	}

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

func TestResolve_LegacyProjectLayerFallback(t *testing.T) {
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

func TestResolve_ProjectLayerPrefersLocalFileOverLegacy(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, paths.LegacyProject, `model = "legacy-project"`)
	if err := SaveLocalLayer(paths, cwd, Layer{Model: "local-project"}, time.Now()); err != nil {
		t.Fatal(err)
	}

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

func TestResolve_UntrustedRepoSkipped(t *testing.T) {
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

func TestResolve_RejectedRepoSkippedSilently(t *testing.T) {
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

func TestResolve_RepoPathsExpandedAndValidated(t *testing.T) {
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

func TestResolve_GlobalProjectInvalidPathsReportDiagnostics(t *testing.T) {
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

func TestLoadProjectLayer_StatError(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	// Make the parent component of paths.ProjectFile (<cwd>/.evener) a regular file,
	// so reading the project file fails with ENOTDIR whatever the uid.
	if err := os.WriteFile(filepath.Dir(paths.ProjectFile), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeFile(t, paths.LegacyProject, `model = "my/model"`)
	layer, err := LoadProjectLayer(paths)
	if err != nil || layer.Model != "my/model" {
		t.Fatalf("model = %q, err = %v, want the user's own settings", layer.Model, err)
	}
}

// An editor given an empty layer in place of a file it could not read would save
// over the user's settings.
func TestLoadProjectLayer_LegacyLoadError(t *testing.T) {
	paths, err := PathsFor(t.TempDir(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, paths.LegacyProject, "invalid {{{")
	if _, err := LoadProjectLayer(paths); !errors.Is(err, errProjectSettingsUnusable) {
		t.Fatalf("err = %v, want the unusable file reported", err)
	}
}

func TestLoadRepoFile_ReadFileError(t *testing.T) {
	cwd := t.TempDir()
	repoPath := filepath.Join(cwd, ".evener", "launch.toml")
	// Make the parent component (<cwd>/.evener) a regular file so os.ReadFile on
	// repoPath fails with ENOTDIR. This is root-proof: ENOTDIR is returned
	// regardless of uid, unlike chmod 0o000, which root bypasses.
	if err := os.WriteFile(filepath.Dir(repoPath), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	paths, err := PathsFor(t.TempDir(), cwd)
	if err != nil {
		t.Fatal(err)
	}
	_, _, diags := loadRepoFileFS(afero.NewOsFs(), paths)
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

func TestResolvePaths_InvalidRepoPaths(t *testing.T) {
	cwd := t.TempDir()
	in := Layer{
		SkillsDirs:             []string{"../escape", "/abs/escape", "ok"},
		SystemPromptFile:       "../escape",
		SystemPromptAppendFile: "/abs/escape",
		TraceFile:              "../escape",
		CPUProfile:             "/abs/escape",
		ExportATIFPath:         "~/escape",
	}
	got, diags := resolvePaths(LayerRepo, in, func(path string) (string, error) { return repoFilePath(afero.NewOsFs(), cwd, path) })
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

// A launch must not run without settings the user saved, such as a sandbox, so it
// stops. Listing MCP servers runs nothing under them, so it goes on and names the
// file it could not read.
func TestResolveMalformedLegacyProjectFile(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, paths.LegacyProject, "sandbox = \"restricted\"\ninvalid {{{")
	writeFile(t, paths.Global, `model = "my/model"`)

	if _, err := Resolve(stateRoot, cwd, Layer{}); !errors.Is(err, errProjectSettingsUnusable) {
		t.Fatalf("Resolve error = %v, want the launch stopped", err)
	}
	got, err := ResolveForMCPListing(stateRoot, cwd)
	if err != nil || got.Effective.Model != "my/model" {
		t.Fatalf("model = %q, err = %v, want the rest of the configuration listed", got.Effective.Model, err)
	}
	if notes := got.MCPDiagnostics(); len(notes) != 1 || !strings.Contains(notes[0], paths.LegacyProject) {
		t.Fatalf("MCP diagnostics = %q, want the unusable file named", notes)
	}

	writeFile(t, paths.Global, "invalid {{{")
	if _, err := ResolveForMCPListing(stateRoot, cwd); err == nil {
		t.Fatal("listing hid an unusable global file")
	}
}

func TestLoadProjectLayerLegacyStatError(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := t.TempDir()
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	sentinel := errors.New("legacy stat failed")
	fs := &statFailureFS{Fs: afero.NewMemMapFs(), path: paths.LegacyProject, err: sentinel}
	_, diags, err := loadLegacyProjectLayerFS(fs, paths)
	if !errors.Is(err, sentinel) || !hasDiagnostic(diags, LayerProject, legacyProjectLaunchFile) {
		t.Fatalf("error = %v, diagnostics = %#v, want the stat failure reported", err, diags)
	}
}

type statFailureFS struct {
	afero.Fs
	path string
	err  error
}

func (fs *statFailureFS) Stat(name string) (os.FileInfo, error) {
	if name == fs.path {
		return nil, fs.err
	}
	return fs.Fs.Stat(name)
}
