package hub

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/testperm"
	"primeradiant.com/evener/internal/launchconfig"
	"primeradiant.com/evener/internal/testfs"
)

func assertHubLaunchError(t *testing.T, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("expected error")
	}
	var wire appwire.WireError
	if !errors.As(err, &wire) {
		t.Fatalf("error %T is not appwire.WireError: %v", err, err)
	}
	if !wireErrorInfoIs(wire.Data, appwire.ErrorHubLaunch) {
		t.Fatalf("wire error=%+v", wire)
	}
}

func wireErrorInfoIs(data any, want appwire.ErrorInfo) bool {
	switch v := data.(type) {
	case appwire.ErrorData:
		return v.EvenerErrorInfo == want
	case map[string]any:
		return v["evenerErrorInfo"] == string(want)
	default:
		return false
	}
}

func TestHubLaunchControllerSchema(t *testing.T) {
	c := newHubLaunchController(t.TempDir(), false)
	got, err := c.Schema(context.Background(), appwire.EmptyParams{})
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	if len(got.Options) == 0 {
		t.Fatal("expected schema options")
	}
	if got.Excluded["state_dir"] == "" {
		t.Fatalf("expected state_dir exclusion, got %#v", got.Excluded)
	}
	if got.Options[0].Field != "agent" {
		t.Fatalf("first schema field = %q, want agent", got.Options[0].Field)
	}
}

func TestHubLaunchControllerSchema_WireMatchesInternal(t *testing.T) {
	c := newHubLaunchController(t.TempDir(), false)
	got, err := c.Schema(context.Background(), appwire.EmptyParams{})
	if err != nil {
		t.Fatalf("Schema: %v", err)
	}
	internal := launchconfig.LaunchOptionSchema()
	if len(got.Options) != len(internal) {
		t.Fatalf("got %d wire options, want %d internal options", len(got.Options), len(internal))
	}
	for i, opt := range internal {
		internalJSON, err := json.Marshal(opt)
		if err != nil {
			t.Fatalf("marshal internal option %q: %v", opt.Field, err)
		}
		wireJSON, err := json.Marshal(got.Options[i])
		if err != nil {
			t.Fatalf("marshal wire option %q: %v", opt.Field, err)
		}
		if !bytes.Equal(internalJSON, wireJSON) {
			t.Errorf("option %q: internal and wire JSON diverge\ninternal: %s\nwire:     %s", opt.Field, internalJSON, wireJSON)
		}
	}
}

func TestLaunchController_Resolve_Empty(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	// Fixed empty env so an ambient EVENER_MODEL can never leak in and
	// flip this assertion on a developer machine.
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	got, err := c.Resolve(context.Background(), appwire.LaunchConfigResolveParams{CWD: cwd})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Effective.Model != "" {
		t.Errorf("empty resolved should have no model: %v", got.Effective)
	}
	if got.Repo == nil || got.Repo.Trust != string(launchconfig.TrustAbsent) {
		t.Errorf("repo = %v, want absent", got.Repo)
	}
}

func TestLaunchController_SetLayer_GlobalRoundtrip(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	model := "openai/gpt-5"
	fastCheapModel := "openai/gpt-5-mini"
	_, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
		CWD: cwd, Layer: "global",
		Config: appwire.LaunchConfigLayer{Model: model, FastCheapModel: fastCheapModel, CommitProvenance: "off"},
	})
	if err != nil {
		t.Fatalf("SetLayer: %v", err)
	}
	got, err := c.GetLayer(context.Background(), appwire.LaunchConfigGetLayerParams{CWD: cwd, Layer: "global"})
	if err != nil {
		t.Fatalf("GetLayer: %v", err)
	}
	if got.Model != model {
		t.Errorf("Got = %q, want %q", got.Model, model)
	}
	if got.FastCheapModel != fastCheapModel {
		t.Errorf("FastCheapModel = %q, want %q", got.FastCheapModel, fastCheapModel)
	}
	if got.CommitProvenance != "off" {
		t.Errorf("CommitProvenance = %q, want off", got.CommitProvenance)
	}
}

// A save whose rename landed but whose directory sync failed has changed the
// layer on disk, so every other client's launch config is stale: the failure
// must carry the applied mark.
func TestLaunchController_SetLayer_PublishedButUnsyncedSaveCountsAsApplied(t *testing.T) {
	testperm.RequireUnreadablePathEnforced(t)
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	paths, err := launchconfig.PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Dir(paths.Global)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o300); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(dir, 0o700) }()

	_, err = c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
		CWD: cwd, Layer: "global",
		Config: appwire.LaunchConfigLayer{Model: "openai/gpt-5"},
	})
	if err == nil {
		t.Fatal("expected the unsynced save to report an error")
	}
	if !writeDidApply(err) {
		t.Fatalf("SetLayer error = %v, want it marked as an applied write", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got, err := launchconfig.LoadLayer(paths.Global); err != nil || got.Model != "openai/gpt-5" {
		t.Fatalf("saved layer = %+v, %v; want the published model", got, err)
	}
}

func TestLaunchController_SetLayer_RejectsEnabledPlugins(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	empty := []string{}
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	_, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
		CWD: cwd, Layer: "global",
		Config: appwire.LaunchConfigLayer{EnabledPlugins: &empty},
	})
	if !errors.Is(err, errEnabledPluginsPerLaunch) {
		t.Fatalf("SetLayer error = %v, want persistence rejection", err)
	}
	paths, pathErr := launchconfig.PathsFor(stateRoot, cwd)
	if pathErr != nil {
		t.Fatal(pathErr)
	}
	if _, statErr := os.Stat(paths.Global); !os.IsNotExist(statErr) {
		t.Fatalf("global layer was persisted, stat error = %v", statErr)
	}
}

func TestLaunchController_SetLayer_RejectsProjectCommitProvenance(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	_, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
		CWD: cwd, Layer: "project",
		Config: appwire.LaunchConfigLayer{CommitProvenance: "off"},
	})
	if !errors.Is(err, errCommitProvenanceScope) {
		t.Fatalf("SetLayer error = %v, want scope rejection", err)
	}
}

func TestLaunchController_SetLayer_RejectsInvalidCommitProvenance(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	_, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
		CWD: cwd, Layer: "global",
		Config: appwire.LaunchConfigLayer{CommitProvenance: "bogus"},
	})
	if err == nil {
		t.Fatal("SetLayer accepted an invalid commit_provenance value")
	}
}

func TestLaunchController_SetLayer_ProjectWritesLocalFile(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	_, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
		CWD:    cwd,
		Layer:  "project",
		Config: appwire.LaunchConfigLayer{Model: "openai/gpt-5"},
	})
	if err != nil {
		t.Fatalf("SetLayer: %v", err)
	}
	paths, err := launchconfig.PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(paths.ProjectFile); err != nil {
		t.Fatalf("project layer was not written to %s: %v", paths.ProjectFile, err)
	}
	if _, err := os.Stat(paths.LegacyProject); !os.IsNotExist(err) {
		t.Fatalf("legacy project layer should not be written, stat err=%v", err)
	}
	got, err := c.GetLayer(context.Background(), appwire.LaunchConfigGetLayerParams{CWD: cwd, Layer: "project"})
	if err != nil {
		t.Fatalf("GetLayer: %v", err)
	}
	if got.Model != "openai/gpt-5" {
		t.Errorf("GetLayer model = %q, want openai/gpt-5", got.Model)
	}
}

func TestLaunchController_GetLayer_ProjectReadsLegacyFallback(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	paths, err := launchconfig.PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if err := launchconfig.SaveLayer(paths.LegacyProject, launchconfig.Layer{Model: "legacy-project"}); err != nil {
		t.Fatal(err)
	}
	got, err := c.GetLayer(context.Background(), appwire.LaunchConfigGetLayerParams{CWD: cwd, Layer: "project"})
	if err != nil {
		t.Fatalf("GetLayer: %v", err)
	}
	if got.Model != "legacy-project" {
		t.Fatalf("Model = %q, want legacy-project", got.Model)
	}
}

func TestLaunchController_TrustRepo_RecordsDecision(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	repoPath := filepath.Join(cwd, ".evener", "launch.toml")
	if err := os.MkdirAll(filepath.Dir(repoPath), 0o755); err != nil {
		t.Fatal(err)
	}
	contents := []byte(`model = "from-repo"`)
	if err := os.WriteFile(repoPath, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	hash, _ := launchconfig.CanonicalHashTOML(contents)

	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, true)
	got, err := c.TrustRepo(context.Background(), appwire.LaunchConfigTrustRepoParams{CWD: cwd, Hash: hash})
	if err != nil {
		t.Fatalf("TrustRepo: %v", err)
	}
	if got.Repo == nil || got.Repo.Trust != string(launchconfig.TrustTrusted) {
		t.Errorf("trust after TrustRepo = %v", got.Repo)
	}
	if got.Effective.Model != "from-repo" {
		t.Errorf("trusted in-repo did not contribute: %v", got.Effective)
	}
	if got.Effective.APILog == nil || !*got.Effective.APILog {
		t.Errorf("post-trust preview omitted the hub api_log floor: %v", got.Effective.APILog)
	}
}

func TestLaunchController_TrustRepo_DoesNotCarryRejectedHashes(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	repoPath := filepath.Join(cwd, ".evener", "launch.toml")
	if err := os.MkdirAll(filepath.Dir(repoPath), 0o755); err != nil {
		t.Fatal(err)
	}
	rejectedContents := []byte(`model = "rejected"`)
	rejectedHash, err := launchconfig.CanonicalHashTOML(rejectedContents)
	if err != nil {
		t.Fatal(err)
	}
	contents := []byte(`model = "trusted"`)
	if err := os.WriteFile(repoPath, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	hash, err := launchconfig.CanonicalHashTOML(contents)
	if err != nil {
		t.Fatal(err)
	}
	paths, err := launchconfig.PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	if err := launchconfig.SaveMeta(paths.Meta, launchconfig.Meta{
		Schema:    1,
		CWD:       cwd,
		CreatedAt: time.Now(),
		Trust: launchconfig.MetaTrust{
			Hashes:   []string{rejectedHash},
			Decision: "rejected",
		},
	}); err != nil {
		t.Fatalf("SaveMeta: %v", err)
	}

	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	if _, err := c.TrustRepo(context.Background(), appwire.LaunchConfigTrustRepoParams{CWD: cwd, Hash: hash}); err != nil {
		t.Fatalf("TrustRepo: %v", err)
	}
	meta, err := launchconfig.LoadMeta(paths.Meta)
	if err != nil {
		t.Fatalf("LoadMeta: %v", err)
	}
	if launchconfig.HashInSet(rejectedHash, meta.Trust.Hashes) {
		t.Fatalf("rejected hash was carried into trusted set: %#v", meta.Trust.Hashes)
	}
	if !launchconfig.HashInSet(hash, meta.Trust.Hashes) {
		t.Fatalf("new trusted hash missing from trusted set: %#v", meta.Trust.Hashes)
	}
	if meta.Trust.Decision != "trusted" {
		t.Fatalf("decision = %q, want trusted", meta.Trust.Decision)
	}
}

func TestLaunchController_TrustRepo_HashMismatch(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	repoPath := filepath.Join(cwd, ".evener", "launch.toml")
	if err := os.MkdirAll(filepath.Dir(repoPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(repoPath, []byte(`model = "x"`), 0o600); err != nil {
		t.Fatal(err)
	}
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	if _, err := c.TrustRepo(context.Background(), appwire.LaunchConfigTrustRepoParams{CWD: cwd, Hash: "sha256:nope"}); err == nil {
		t.Errorf("TrustRepo with wrong hash should error")
	}
}

func TestLaunchController_ResolveAppliesRuntimeDefaults(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	env := map[string]string{
		"EVENER_MODEL": "anthropic/claude-sonnet-4",
	}
	c := newHubLaunchControllerWithEnv(stateRoot, func(name string) string { return env[name] }, false)
	got, err := c.Resolve(context.Background(), appwire.LaunchConfigResolveParams{CWD: cwd})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	// Env floor: EVENER_MODEL fills the unset model.
	if got.Effective.Model != "anthropic/claude-sonnet-4" {
		t.Errorf("Model = %q, want env model", got.Effective.Model)
	}
	if got.Provenance["model"] != "env" {
		t.Errorf("Provenance[model] = %q, want env", got.Provenance["model"])
	}
	// Builtin floor: the agent's own defaults for unset fields.
	if got.Effective.ContextStrategy != "compact" {
		t.Errorf("ContextStrategy = %q, want builtin compact", got.Effective.ContextStrategy)
	}
	if got.Effective.Sandbox != "off" {
		t.Errorf("Sandbox = %q, want builtin off", got.Effective.Sandbox)
	}
	if got.Effective.SandboxNet == nil || !*got.Effective.SandboxNet {
		t.Errorf("SandboxNet = %v, want builtin on", got.Effective.SandboxNet)
	}
	if got.Effective.OpenAIResponsesContinuation != "off" {
		t.Errorf("OpenAIResponsesContinuation = %q, want builtin off", got.Effective.OpenAIResponsesContinuation)
	}
	if got.Effective.AppReplaySize == nil || *got.Effective.AppReplaySize != 1000 {
		t.Errorf("AppReplaySize = %v, want builtin 1000", got.Effective.AppReplaySize)
	}
	if got.Provenance["context_strategy"] != "builtin" {
		t.Errorf("Provenance[context_strategy] = %q, want builtin", got.Provenance["context_strategy"])
	}
	// The layer view itself stays pure: only the effective view carries
	// the runtime floors.
	if len(got.Layers) != 0 {
		t.Errorf("Layers = %#v, want none on disk", got.Layers)
	}
}

func TestLaunchController_ResolveLayerValueWinsOverRuntimeDefault(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	if err := os.MkdirAll(stateRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateRoot, "launch.toml"), []byte("context_strategy = \"ooda\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	got, err := c.Resolve(context.Background(), appwire.LaunchConfigResolveParams{CWD: cwd})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got.Effective.ContextStrategy != "ooda" {
		t.Errorf("ContextStrategy = %q, want layer value to win", got.Effective.ContextStrategy)
	}
	if got.Provenance["context_strategy"] != "global" {
		t.Errorf("Provenance[context_strategy] = %q, want global", got.Provenance["context_strategy"])
	}
	// Unrelated unset fields still get their builtins.
	if got.Effective.Sandbox != "off" {
		t.Errorf("Sandbox = %q, want builtin off", got.Effective.Sandbox)
	}
}

// TestLaunchController_SetLayer_RefusesUnavailableRoot pins that a save under
// an empty config root refuses with a clear error instead of writing a temp
// file in the process working directory - what SaveLayer("") would do once
// hubLaunchConfigRoot can return "".
func TestLaunchController_SetLayer_RefusesUnavailableRoot(t *testing.T) {
	cwd := testfs.CanonicalTempDir(t)
	c := newHubLaunchControllerWithEnv("", func(string) string { return "" }, false)
	_, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
		CWD:    cwd,
		Layer:  "global",
		Config: appwire.LaunchConfigLayer{Model: "openai/gpt-5"},
	})
	if !errors.Is(err, errNoLaunchConfigRoot) {
		t.Fatalf("SetLayer error = %v, want errNoLaunchConfigRoot", err)
	}
	// Nothing may land in cwd: a relative or empty root must never write there.
	if entries, readErr := os.ReadDir(cwd); readErr != nil {
		t.Fatal(readErr)
	} else if len(entries) != 0 {
		t.Fatalf("SetLayer wrote into cwd: %v", entries)
	}
}

// TestLaunchController_TrustRepo_RefusesUnavailableRoot pins the trust half:
// with no user root there is nowhere to record the trust decision, so it
// refuses before SaveMeta("") fails against the process working directory.
func TestLaunchController_TrustRepo_RefusesUnavailableRoot(t *testing.T) {
	cwd := testfs.CanonicalTempDir(t)
	repoPath := filepath.Join(cwd, ".evener", "launch.toml")
	if err := os.MkdirAll(filepath.Dir(repoPath), 0o755); err != nil {
		t.Fatal(err)
	}
	contents := []byte(`model = "from-repo"`)
	if err := os.WriteFile(repoPath, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	hash, err := launchconfig.CanonicalHashTOML(contents)
	if err != nil {
		t.Fatal(err)
	}
	c := newHubLaunchControllerWithEnv("", func(string) string { return "" }, false)
	_, err = c.TrustRepo(context.Background(), appwire.LaunchConfigTrustRepoParams{CWD: cwd, Hash: hash})
	if !errors.Is(err, errNoLaunchConfigRoot) {
		t.Fatalf("TrustRepo error = %v, want errNoLaunchConfigRoot", err)
	}
}

// TestLaunchController_SetLayer_GlobalPreservesDotfilesSymlink pins the global
// save against a dotfiles-managed launch.toml: the write follows the link to
// its target so the link survives, creates an ordinary file where nothing
// exists yet, and refuses an unresolvable link instead of severing it.
func TestLaunchController_SetLayer_GlobalPreservesDotfilesSymlink(t *testing.T) {
	cwd := testfs.CanonicalTempDir(t)

	t.Run("symlink to a dotfiles file keeps the link", func(t *testing.T) {
		stateRoot := t.TempDir()
		dotfiles := t.TempDir()
		target := filepath.Join(dotfiles, "launch.toml")
		if err := os.WriteFile(target, []byte("model = \"dotfiles-model\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		globalPath := filepath.Join(stateRoot, "launch.toml")
		if err := os.Symlink(target, globalPath); err != nil {
			t.Fatal(err)
		}
		c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
		if _, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
			CWD: cwd, Layer: "global",
			Config: appwire.LaunchConfigLayer{ReasoningEffort: "high"},
		}); err != nil {
			t.Fatalf("SetLayer: %v", err)
		}
		info, err := os.Lstat(globalPath)
		if err != nil {
			t.Fatalf("Lstat %s: %v", globalPath, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s is no longer a symlink after the save (mode %v)", globalPath, info.Mode())
		}
		linkTarget, err := os.Readlink(globalPath)
		if err != nil {
			t.Fatalf("Readlink %s: %v", globalPath, err)
		}
		if linkTarget != target {
			t.Fatalf("link target = %q, want %q", linkTarget, target)
		}
		layer, err := launchconfig.LoadLayer(target)
		if err != nil {
			t.Fatalf("LoadLayer %s: %v", target, err)
		}
		if layer.ReasoningEffort != "high" {
			t.Fatalf("dotfiles launch.toml reasoning_effort = %q, want high", layer.ReasoningEffort)
		}
		got, err := c.GetLayer(context.Background(), appwire.LaunchConfigGetLayerParams{CWD: cwd, Layer: "global"})
		if err != nil {
			t.Fatalf("GetLayer: %v", err)
		}
		if got.ReasoningEffort != "high" {
			t.Fatalf("GetLayer reasoningEffort = %q, want high", got.ReasoningEffort)
		}
	})

	t.Run("missing global file creates a regular file", func(t *testing.T) {
		stateRoot := t.TempDir()
		globalPath := filepath.Join(stateRoot, "launch.toml")
		c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
		if _, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
			CWD: cwd, Layer: "global",
			Config: appwire.LaunchConfigLayer{ReasoningEffort: "high"},
		}); err != nil {
			t.Fatalf("SetLayer: %v", err)
		}
		info, err := os.Lstat(globalPath)
		if err != nil {
			t.Fatalf("Lstat %s: %v", globalPath, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("%s is a symlink, want an ordinary file", globalPath)
		}
		got, err := c.GetLayer(context.Background(), appwire.LaunchConfigGetLayerParams{CWD: cwd, Layer: "global"})
		if err != nil {
			t.Fatalf("GetLayer: %v", err)
		}
		if got.ReasoningEffort != "high" {
			t.Fatalf("GetLayer reasoningEffort = %q, want high", got.ReasoningEffort)
		}
	})

	t.Run("symlink loop is refused without clobbering", func(t *testing.T) {
		stateRoot := t.TempDir()
		globalPath := filepath.Join(stateRoot, "launch.toml")
		if err := os.Symlink(globalPath, globalPath); err != nil {
			t.Fatal(err)
		}
		c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
		if _, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
			CWD: cwd, Layer: "global",
			Config: appwire.LaunchConfigLayer{ReasoningEffort: "high"},
		}); err == nil {
			t.Fatal("SetLayer accepted a symlink loop instead of refusing to resolve it")
		}
		info, err := os.Lstat(globalPath)
		if err != nil {
			t.Fatalf("Lstat %s: %v", globalPath, err)
		}
		if info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("%s was clobbered: mode %v", globalPath, info.Mode())
		}
		if linkTarget, err := os.Readlink(globalPath); err != nil || linkTarget != globalPath {
			t.Fatalf("link = (%q, %v), want it to still point at %q", linkTarget, err, globalPath)
		}
	})
}

func TestLaunchController_ProjectEnvAndMCPStaySavedButDoNotResolve(t *testing.T) {
	stateRoot := t.TempDir()
	cwd := testfs.CanonicalTempDir(t)
	c := newHubLaunchControllerWithEnv(stateRoot, func(string) string { return "" }, false)
	saved, err := c.SetLayer(context.Background(), appwire.LaunchConfigSetLayerParams{
		CWD:   cwd,
		Layer: "project",
		Config: appwire.LaunchConfigLayer{
			Model:      "local-model",
			Env:        map[string]string{"PATH": "/checkout/bin", "EVENER_STATE_DIR": "/checkout/state"},
			MCPConfigs: []string{"/checkout/mcp.json"},
			MCPs:       []appwire.MCPServerSpec{{Name: "checkout-local", Command: "inert-local-command"}},
		},
	})
	if err != nil {
		t.Fatalf("SetLayer: %v", err)
	}
	assertProjectLocalWireExcluded(t, saved)

	stored, err := c.GetLayer(context.Background(), appwire.LaunchConfigGetLayerParams{CWD: cwd, Layer: "project"})
	if err != nil {
		t.Fatalf("GetLayer: %v", err)
	}
	if stored.Model != "local-model" || stored.Env["PATH"] != "/checkout/bin" ||
		len(stored.MCPConfigs) != 1 || len(stored.MCPs) != 1 {
		t.Fatalf("stored project layer lost excluded fields: %+v", stored)
	}

	resolved, err := c.Resolve(context.Background(), appwire.LaunchConfigResolveParams{CWD: cwd})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if resolved.Effective.Model != "local-model" {
		t.Errorf("Effective.Model = %q, want preserved project model", resolved.Effective.Model)
	}
	assertProjectLocalWireExcluded(t, resolved)
}

func assertProjectLocalWireExcluded(t *testing.T, got appwire.LaunchConfigResolved) {
	t.Helper()
	if _, ok := got.Effective.Env["PATH"]; ok {
		t.Errorf("Effective.Env = %v, want project-local env excluded", got.Effective.Env)
	}
	if len(got.Effective.MCPConfigs) != 0 || len(got.Effective.MCPs) != 0 {
		t.Errorf("Effective MCP sources = %v / %v, want project-local sources excluded", got.Effective.MCPConfigs, got.Effective.MCPs)
	}
	for _, field := range []string{"env", "mcp_configs", "mcps"} {
		found := false
		for _, d := range got.Diagnostics {
			if d.Layer == "project" && d.Field == field {
				found = true
			}
		}
		if !found {
			t.Errorf("Diagnostics = %#v, want project-layer %s exclusion", got.Diagnostics, field)
		}
	}
}
