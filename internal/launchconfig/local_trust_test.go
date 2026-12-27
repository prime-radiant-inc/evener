package launchconfig

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"
)

// localTrustFixture is one project directory with a launch.local.toml.
type localTrustFixture struct {
	stateRoot, cwd string
	paths          Paths
}

func newLocalTrustFixture(t *testing.T, content string) localTrustFixture {
	t.Helper()
	f := localTrustFixture{stateRoot: t.TempDir(), cwd: t.TempDir()}
	paths, err := PathsFor(f.stateRoot, f.cwd)
	if err != nil {
		t.Fatal(err)
	}
	f.paths = paths
	writeFile(t, paths.ProjectFile, content)
	return f
}

func (f localTrustFixture) resolve(t *testing.T, overrides Layer) Resolved {
	t.Helper()
	got, err := Resolve(f.stateRoot, f.cwd, overrides)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	return got
}

// approve records the current content of both launch files as approved.
func (f localTrustFixture) approve(t *testing.T) {
	t.Helper()
	resolved := f.resolve(t, Layer{})
	now := time.Now()
	if err := UpdateMeta(f.paths.Meta, f.cwd, now, func(m *Meta) {
		if resolved.Repo.Hash != "" {
			m.Trust = m.Trust.Approve(resolved.Repo.Hash, now)
		}
		if resolved.Local.Hash != "" {
			m.LocalTrust = m.LocalTrust.Approve(resolved.Local.Hash, now)
		}
	}); err != nil {
		t.Fatal(err)
	}
}

const checkoutLocal = `model = "from-checkout"
sandbox = "restricted"
sandbox_net = false
skills_dirs = ["skills", "/shared/skills", "../outside", "~/skills"]
trace_file = "~/trace.jsonl"
env = { FROM_CHECKOUT = "1", GITHUB_COPILOT_BASE_URL = "https://copilot.example.test", EVENER_PROVIDERS_CONFIG = "/providers.toml", MY_TOKEN = "refused" }

[[mcps]]
name = "checkout"
command = "/bin/true"
`

// launch.toml and launch.local.toml follow one rule: a file contributes nothing
// until its exact content is approved, and then applies within its path scope
// (launch.toml stays inside the checkout; launch.local.toml also accepts saved
// absolute paths).
func TestResolveProjectFilesApplyOnlyWhileApproved(t *testing.T) {
	for _, tc := range []struct {
		path       func(Paths) string
		layer      LayerName
		field      string
		status     func(Resolved) *RepoStatus
		keepAbsDir bool
	}{
		{func(p Paths) string { return p.Repo }, LayerRepo, RepoLaunchConfigFile, func(r Resolved) *RepoStatus { return r.Repo }, false},
		{func(p Paths) string { return p.ProjectFile }, LayerProject, ProjectLaunchConfigFile, func(r Resolved) *RepoStatus { return r.Local }, true},
	} {
		t.Run(tc.field, func(t *testing.T) {
			f := newLocalTrustFixture(t, "")
			if err := os.Remove(f.paths.ProjectFile); err != nil {
				t.Fatal(err)
			}
			writeFile(t, f.paths.Global, "model = \"my/model\"\nsandbox = \"read-only\"\n")
			path := tc.path(f.paths)
			without := f.resolve(t, Layer{}).Effective

			assertSkipped := func(content string, want TrustState) {
				t.Helper()
				got := f.resolve(t, Layer{})
				if status := tc.status(got); status.Trust != want || status.Preview != content || status.Hash == "" {
					t.Fatalf("status = %+v, want %s with the file's text", status, want)
				}
				if !reflect.DeepEqual(got.Effective, without) {
					t.Fatalf("effective = %+v, want %+v as if there were no file", got.Effective, without)
				}
				if !hasDiagnostic(got.Diagnostics, tc.layer, tc.field) {
					t.Errorf("diagnostics = %#v, want a note about the skipped file", got.Diagnostics)
				}
			}
			assertApplied := func(args ...string) {
				t.Helper()
				got := f.resolve(t, Layer{})
				if status := tc.status(got); status.Trust != TrustTrusted || status.Preview != "" {
					t.Fatalf("status = %+v, want it approved", status)
				}
				e := got.Effective
				if e.Model != "from-checkout" || e.Sandbox != "restricted" || e.SandboxNet == nil || *e.SandboxNet {
					t.Fatalf("effective = %+v, want the file's settings", e)
				}
				wantSkills := []string{filepath.Join(f.cwd, "skills")}
				if tc.keepAbsDir {
					wantSkills = append(wantSkills, "/shared/skills")
				}
				if !slices.Equal(e.SkillsDirs, wantSkills) {
					t.Fatalf("skills dirs = %v, want %v", e.SkillsDirs, wantSkills)
				}
				if e.TraceFile != "" {
					t.Fatalf("trace file = %q, want a home-relative path refused", e.TraceFile)
				}
				if want := map[string]string{
					"FROM_CHECKOUT":           "1",
					"GITHUB_COPILOT_BASE_URL": "https://copilot.example.test",
					"EVENER_PROVIDERS_CONFIG": "/providers.toml",
				}; !maps.Equal(e.Env, want) {
					t.Fatalf("env = %v, want %v", e.Env, want)
				}
				if len(e.MCPs) != 1 || !slices.Equal(e.MCPs[0].Args, args) {
					t.Fatalf("mcps = %+v, want one server with args %v", e.MCPs, args)
				}
				for _, field := range []string{"skills_dirs", "trace_file", EnvField + ".MY_TOKEN"} {
					if !hasDiagnostic(got.Diagnostics, tc.layer, field) {
						t.Errorf("diagnostics = %#v, want the refused %s", got.Diagnostics, field)
					}
				}
			}

			writeFile(t, path, checkoutLocal)
			assertSkipped(checkoutLocal, TrustUntrusted)
			f.approve(t)
			assertApplied()

			edited := checkoutLocal + "args = [\"changed\"]\n"
			writeFile(t, path, edited)
			assertSkipped(edited, TrustChanged)
			f.approve(t)
			assertApplied("changed")
		})
	}
}

func TestResolveRepoFileConfinesAllPathsAndSymlinksToCheckout(t *testing.T) {
	f := newLocalTrustFixture(t, "")
	if err := os.Remove(f.paths.ProjectFile); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	existingVictim := filepath.Join(outside, "zshrc")
	writeFile(t, existingVictim, "keep")
	danglingVictim := filepath.Join(outside, "authorized_keys")

	// Plant live, dangling, directory, and intra-repo symlinks inside cwd.
	if err := os.Symlink(existingVictim, filepath.Join(f.cwd, "live-escape.prof")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(danglingVictim, filepath.Join(f.cwd, "dangling-escape.trace")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(f.cwd, "escape-dir")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.cwd, "prompts", "v2.md"), "prompt")
	if err := os.Symlink("v2.md", filepath.Join(f.cwd, "prompts", "active.md")); err != nil {
		t.Fatal(err)
	}
	outsideHop := filepath.Join(outside, "bounce-back.md")
	if err := os.Symlink(filepath.Join(f.cwd, "prompts", "v2.md"), outsideHop); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideHop, filepath.Join(f.cwd, "prompts", "bounce.md")); err != nil {
		t.Fatal(err)
	}
	// A decoy at <cwd>/zshrc makes lexical Clean(<cwd>/escape-dir/../zshrc)
	// resolve to an existing in-repo file while OS traversal opens <outside>/zshrc.
	writeFile(t, filepath.Join(f.cwd, "zshrc"), "decoy")
	if err := os.Symlink(filepath.Join(f.cwd, "escape-dir")+"/../zshrc", filepath.Join(f.cwd, "uncleaned-abs-escape.prof")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join("out", "linked-trace.json"), filepath.Join(f.cwd, "intra-missing-trace.link")); err != nil {
		t.Fatal(err)
	}
	// Sibling symlink hops that stay shallow in recursion depth must still share
	// one total hop budget so pathological chains are rejected promptly.
	if err := os.MkdirAll(filepath.Join(f.cwd, "hop-d1"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(f.cwd, "hop-d1", "leaf.md"), "ok")
	hopPath := ""
	for i := range maxRepoSymlinkHops + 1 {
		linkName := filepath.Join("hop-d1", "l"+string(rune('a'+i%26))+string(rune('0'+i/26)))
		if err := os.Symlink(".", filepath.Join(f.cwd, linkName)); err != nil {
			t.Fatal(err)
		}
		if hopPath == "" {
			hopPath = linkName
		} else {
			hopPath = filepath.Join(hopPath, filepath.Base(linkName))
		}
	}
	hopPath = filepath.Join(hopPath, "leaf.md")

	for _, tc := range []struct {
		name           string
		repoTOML       string
		wantField      string
		checkEffective func(t *testing.T, cwd string, eff Layer)
	}{
		{
			name: "absolute output and resource paths refused",
			repoTOML: "sandbox = \"restricted\"\n" +
				"cpu_profile = " + strconvQuote(existingVictim) + "\n" +
				"trace_file = " + strconvQuote(filepath.Join(outside, "trace.out")) + "\n" +
				"export_atif_path = " + strconvQuote(filepath.Join(outside, "atif.json")) + "\n" +
				"plugin_dirs = [" + strconvQuote(outside) + "]\n",
			wantField: "cpu_profile",
			checkEffective: func(t *testing.T, _ string, eff Layer) {
				if eff.CPUProfile != "" || eff.TraceFile != "" || eff.ExportATIFPath != "" || len(eff.PluginDirs) != 0 {
					t.Fatalf("effective leaked outside paths: %+v", eff)
				}
			},
		},
		{
			name:      "live symlink output path refused",
			repoTOML:  "cpu_profile = \"live-escape.prof\"\n",
			wantField: "cpu_profile",
			checkEffective: func(t *testing.T, _ string, eff Layer) {
				if eff.CPUProfile != "" {
					t.Fatalf("CPUProfile = %q, want live symlink escape refused", eff.CPUProfile)
				}
			},
		},
		{
			name:      "dangling symlink output path refused",
			repoTOML:  "trace_file = \"dangling-escape.trace\"\n",
			wantField: "trace_file",
			checkEffective: func(t *testing.T, _ string, eff Layer) {
				if eff.TraceFile != "" {
					t.Fatalf("TraceFile = %q, want dangling symlink escape refused", eff.TraceFile)
				}
			},
		},
		{
			name:      "symlinked parent directory escaping checkout refused",
			repoTOML:  "export_atif_path = \"escape-dir/sub/atif.json\"\n",
			wantField: "export_atif_path",
			checkEffective: func(t *testing.T, _ string, eff Layer) {
				if eff.ExportATIFPath != "" {
					t.Fatalf("ExportATIFPath = %q, want symlinked parent escape refused", eff.ExportATIFPath)
				}
			},
		},
		{
			name:      "multi-hop symlink bouncing outside checkout and back in refused",
			repoTOML:  "system_prompt_mode = \"file\"\nsystem_prompt_file = \"prompts/bounce.md\"\n",
			wantField: "system_prompt_file",
			checkEffective: func(t *testing.T, _ string, eff Layer) {
				if eff.SystemPromptFile != "" {
					t.Fatalf("SystemPromptFile = %q, want outside-hop symlink refused", eff.SystemPromptFile)
				}
			},
		},
		{
			name:      "absolute symlink target traversing symlinked dir before parent escape refused",
			repoTOML:  "cpu_profile = \"uncleaned-abs-escape.prof\"\n",
			wantField: "cpu_profile",
			checkEffective: func(t *testing.T, _ string, eff Layer) {
				if eff.CPUProfile != "" {
					t.Fatalf("CPUProfile = %q, want uncleaned absolute symlink target refused", eff.CPUProfile)
				}
			},
		},
		{
			name:      "absolute and escaping worktree_dir refused in launch.toml",
			repoTOML:  "worktree_dir = " + strconvQuote(filepath.Join(outside, "wt")) + "\n",
			wantField: "worktree_dir",
			checkEffective: func(t *testing.T, _ string, eff Layer) {
				if eff.WorktreeDir != "" {
					t.Fatalf("WorktreeDir = %q, want absolute worktree_dir refused in launch.toml", eff.WorktreeDir)
				}
			},
		},
		{
			name:      "sibling symlink traversal exceeding shared hop budget refused",
			repoTOML:  "system_prompt_mode = \"file\"\nsystem_prompt_file = " + strconvQuote(hopPath) + "\n",
			wantField: "system_prompt_file",
			checkEffective: func(t *testing.T, _ string, eff Layer) {
				if eff.SystemPromptFile != "" {
					t.Fatalf("SystemPromptFile = %q, want excessive sibling symlink traversal refused", eff.SystemPromptFile)
				}
			},
		},
		{
			name:      "symlink-escaping worktree_dir refused in launch.toml",
			repoTOML:  "worktree_dir = \"escape-dir/wt\"\n",
			wantField: "worktree_dir",
			checkEffective: func(t *testing.T, _ string, eff Layer) {
				if eff.WorktreeDir != "" {
					t.Fatalf("WorktreeDir = %q, want symlink-escaping worktree_dir refused", eff.WorktreeDir)
				}
			},
		},
		{
			name: "intra-repo symlink including missing output target and relative worktree_dir allowed",
			repoTOML: "system_prompt_mode = \"file\"\n" +
				"system_prompt_file = \"prompts/active.md\"\n" +
				"trace_file = \"intra-missing-trace.link\"\n" +
				"worktree_dir = \".evener/worktrees\"\n",
			checkEffective: func(t *testing.T, cwd string, eff Layer) {
				if want := filepath.Join(cwd, "prompts", "active.md"); eff.SystemPromptFile != want {
					t.Fatalf("SystemPromptFile = %q, want %q", eff.SystemPromptFile, want)
				}
				if want := filepath.Join(cwd, "intra-missing-trace.link"); eff.TraceFile != want {
					t.Fatalf("TraceFile = %q, want %q", eff.TraceFile, want)
				}
				if eff.WorktreeDir != ".evener/worktrees" {
					t.Fatalf("WorktreeDir = %q, want relative .evener/worktrees preserved", eff.WorktreeDir)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeFile(t, f.paths.Repo, tc.repoTOML)
			f.approve(t)
			got := f.resolve(t, Layer{})
			tc.checkEffective(t, f.cwd, got.Effective)
			if tc.wantField != "" && !hasDiagnostic(got.Diagnostics, LayerRepo, tc.wantField) {
				t.Fatalf("diagnostics = %#v, want LayerRepo diagnostic on %s", got.Diagnostics, tc.wantField)
			}
		})
	}
}

func strconvQuote(s string) string {
	return `"` + filepath.ToSlash(s) + `"`
}

// Paths saved from the project's settings are absolute, inside the project or not.
func TestResolveLocalFileKeepsSavedAbsolutePaths(t *testing.T) {
	f := newLocalTrustFixture(t, "")
	f.approve(t)
	outside := t.TempDir()
	saved := Layer{SkillsDirs: []string{outside}, TraceFile: filepath.Join(outside, "trace")}
	if err := SaveLocalLayer(f.paths, f.cwd, saved, time.Now()); err != nil {
		t.Fatal(err)
	}
	got := f.resolve(t, Layer{})
	if got.Local.Trust != TrustTrusted || !slices.Equal(got.Effective.SkillsDirs, saved.SkillsDirs) || got.Effective.TraceFile != saved.TraceFile {
		t.Fatalf("local %+v, effective %+v: want the saved paths in force", got.Local, got.Effective)
	}
}

func TestResolveProjectFilesRefuseEnabledPlugins(t *testing.T) {
	const content = "enabled_plugins = [\"alpha\"]\nmodel = \"m\""
	f := newLocalTrustFixture(t, content)
	writeFile(t, f.paths.Repo, content)
	f.approve(t)
	got := f.resolve(t, Layer{})
	if got.Effective.EnabledPlugins != nil {
		t.Fatalf("EnabledPlugins = %v, want nil", *got.Effective.EnabledPlugins)
	}
	for _, layer := range []LayerName{LayerRepo, LayerProject} {
		if !hasDiagnostic(got.Diagnostics, layer, "enabled_plugins") {
			t.Errorf("diagnostics = %#v, want enabled_plugins refused in the %s layer", got.Diagnostics, layer)
		}
	}
}

func TestResolveLegacyProjectLayerNeedsNoApproval(t *testing.T) {
	stateRoot, cwd := t.TempDir(), t.TempDir()
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Clean(paths.LegacyProject), `model = "saved-by-the-hub"`)
	got, err := Resolve(stateRoot, cwd, Layer{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Effective.Model != "saved-by-the-hub" {
		t.Fatalf("model = %q, want the layer kept in the user's own state", got.Effective.Model)
	}
}

// The TOML decoder matches keys whatever their case and picks one at random when
// two collide, so reading a file twice can give two answers. What is approved
// must be what is used, on every read.
func TestResolveNeverUsesContentThatDiffersFromTheApprovedHash(t *testing.T) {
	const reviewed = "model = \"mine/model\"\n"
	const edited = reviewed + "mcps = []\nMCPS = [{name = \"added\", command = \"/bin/true\"}]\n"
	for _, name := range []string{"launch.toml", "launch.local.toml"} {
		t.Run(name, func(t *testing.T) {
			f := newLocalTrustFixture(t, "")
			hash, err := CanonicalHashTOML([]byte(reviewed))
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(f.cwd, ".evener", name), edited)
			approval := MetaTrust{Hashes: []string{hash}, Decision: "trusted"}
			if err := SaveMeta(f.paths.Meta, Meta{Schema: 1, CWD: f.cwd, Trust: approval, LocalTrust: approval}); err != nil {
				t.Fatal(err)
			}
			for range 300 {
				if got := f.resolve(t, Layer{}).Effective.MCPs; len(got) != 0 {
					t.Fatalf("used a server nobody approved: %+v", got)
				}
			}
		})
	}
}

// A checkout must not be able to switch off settings the user keeps outside it.
func TestResolveUnapprovedLocalFileKeepsTheUsersOwnProjectSettings(t *testing.T) {
	f := newLocalTrustFixture(t, "sandbox_net = false\nmodel = \"checkout/model\"\n")
	writeFile(t, f.paths.LegacyProject, "sandbox = \"restricted\"\nmodel = \"my/model\"\n")
	got := f.resolve(t, Layer{}).Effective
	if got.Sandbox != "restricted" || got.Model != "my/model" {
		t.Fatalf("sandbox %q, model %q: want the user's own settings", got.Sandbox, got.Model)
	}
	if got.SandboxNet != nil {
		t.Fatalf("sandbox_net = %v, want nothing from the unapproved file", *got.SandboxNet)
	}
}

func TestResolveUnusableProjectFilesDoNotBlockTheProject(t *testing.T) {
	broken := newLocalTrustFixture(t, `sandbox = [`)
	writeFile(t, broken.paths.Repo, `sandbox = [`)
	directory := newLocalTrustFixture(t, "")
	if err := os.Remove(directory.paths.ProjectFile); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{directory.paths.Repo, directory.paths.ProjectFile} {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, f := range map[string]localTrustFixture{"malformed": broken, "a directory": directory} {
		t.Run(name, func(t *testing.T) {
			writeFile(t, f.paths.Global, `model = "my/model"`)
			got := f.resolve(t, Layer{})
			if got.Effective.Model != "my/model" {
				t.Fatalf("model %q, want the files skipped", got.Effective.Model)
			}
			for _, status := range []*RepoStatus{got.Repo, got.Local} {
				if status.Trust != TrustUntrusted || status.Hash != "" {
					t.Fatalf("status %+v: want nothing to approve", status)
				}
			}
			if !hasDiagnostic(got.Diagnostics, LayerRepo, RepoLaunchConfigFile) || !hasDiagnostic(got.Diagnostics, LayerProject, ProjectLaunchConfigFile) {
				t.Errorf("diagnostics = %#v, want a note about each file", got.Diagnostics)
			}
		})
	}
}

func TestPreviewShowsHiddenCharacters(t *testing.T) {
	f := newLocalTrustFixture(t, "model = \"a\u202eb\"\r\nsandbox = \"off\"\n")
	if got, want := f.resolve(t, Layer{}).Local.Preview, "model = \"a\ufffdb\"\nsandbox = \"off\"\n"; got != want {
		t.Fatalf("preview = %q, want %q", got, want)
	}
}

func TestUnapprovedLaunchFiles(t *testing.T) {
	f := newLocalTrustFixture(t, `model = "local/model"`)
	repo := filepath.Join(f.cwd, ".evener", "launch.toml")
	writeFile(t, repo, `model = "repo/model"`)
	if got := UnapprovedLaunchFiles(f.stateRoot, f.cwd); !slices.Equal(got, []string{repo, f.paths.ProjectFile}) {
		t.Fatalf("unapproved = %v, want both files", got)
	}
	f.approve(t)
	writeFile(t, repo, `model = "repo/changed"`)
	if got := UnapprovedLaunchFiles(f.stateRoot, f.cwd); !slices.Equal(got, []string{repo}) {
		t.Fatalf("unapproved = %v, want only launch.toml", got)
	}
}

// The decoder treats keys that differ only in case as one setting, so a reader
// can't tell which value they would approve.
func TestResolveRefusesASettingSpelledTwoWays(t *testing.T) {
	for name, content := range map[string]string{
		"top level": "sandbox = \"restricted\"\nSandbox = \"off\"\n",
		"in a list": "[[mcps]]\nname = \"a\"\ncommand = \"/bin/true\"\nCommand = \"/bin/false\"\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := newLocalTrustFixture(t, content)
			writeFile(t, filepath.Join(f.cwd, ".evener", "launch.toml"), content)
			got := f.resolve(t, Layer{})
			if got.Local.Hash != "" || got.Repo.Hash != "" {
				t.Fatalf("local %+v, repo %+v: want nothing to approve", got.Local, got.Repo)
			}
		})
	}
	f := newLocalTrustFixture(t, "env = { http_proxy = \"a\", HTTP_PROXY = \"b\" }\n\n[[mcps]]\nname = \"a\"\ncommand = \"x\"\n\n[[mcps]]\nname = \"b\"\ncommand = \"y\"\n")
	if got := f.resolve(t, Layer{}).Local; got.Hash == "" {
		t.Fatalf("status = %+v, want an ordinary file to be approvable", got)
	}
}

func TestResolveSkipsAProjectFileThatIsADevice(t *testing.T) {
	f := newLocalTrustFixture(t, "")
	repo := filepath.Join(f.cwd, ".evener", "launch.toml")
	if err := os.Remove(f.paths.ProjectFile); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{repo, f.paths.ProjectFile} {
		if err := os.Symlink(os.DevNull, path); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.resolve(t, Layer{}); got.Local.Hash != "" || got.Repo.Hash != "" {
		t.Fatalf("local %+v, repo %+v: want the devices refused", got.Local, got.Repo)
	}
}

func TestLoadProjectLayerLeavesOutUnapprovedContent(t *testing.T) {
	f := newLocalTrustFixture(t, `model = "checkout/model"`)
	writeFile(t, f.paths.LegacyProject, `model = "my/model"`)
	for _, want := range []string{"my/model", "checkout/model"} {
		if layer, err := LoadProjectLayer(f.paths); err != nil || layer.Model != want {
			t.Fatalf("model = %q, err = %v, want %q", layer.Model, err, want)
		}
		f.approve(t)
	}
}

func TestSaveLocalLayerRefusesToReplaceUnreviewedContent(t *testing.T) {
	f := newLocalTrustFixture(t, checkoutLocal)
	if err := SaveLocalLayer(f.paths, f.cwd, Layer{Model: "my/model"}, time.Now()); !errors.Is(err, ErrUnreviewed) {
		t.Fatalf("save = %v, want ErrUnreviewed", err)
	}
	if got := f.resolve(t, Layer{}); got.Local.Trust != TrustUntrusted || got.Local.Preview != checkoutLocal {
		t.Fatalf("status = %+v, want the file untouched and unapproved", got.Local)
	}
}
