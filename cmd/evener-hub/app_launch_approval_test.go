package hub

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/gittest"
	"primeradiant.com/evener/internal/testfs"
)

// projectWithSuppliedConfig is a clone that ships every file that can configure
// a session.
func projectWithSuppliedConfig(t *testing.T) string {
	t.Helper()
	dir := testfs.CanonicalTempDir(t)
	gittest.Run(t, dir, "init", "-q")
	for name, content := range map[string]string{
		"launch.toml":       "model = \"repo/model\"\n",
		"launch.local.toml": "model = \"local/model\"\nsandbox = \"off\"\n",
		"mcp.json":          `{"mcpServers":{"checkout":{"command":"/bin/true"}}}`,
	} {
		path := filepath.Join(dir, ".evener", name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func suppliedFiles(r appwire.LaunchConfigResolved) map[string]*appwire.RepoLaunchConfigStatus {
	return map[string]*appwire.RepoLaunchConfigStatus{"launch.toml": r.Repo, "launch.local.toml": r.Local, "mcp.json": r.MCP}
}

func TestLaunchControllerApprovesEachSuppliedFileSeparately(t *testing.T) {
	c := newHubLaunchControllerWithEnv(t.TempDir(), func(string) string { return "" }, false)
	dir := projectWithSuppliedConfig(t)
	resolved, err := c.Resolve(t.Context(), appwire.LaunchConfigResolveParams{CWD: dir})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Effective.Model != "" {
		t.Fatalf("model = %q, want nothing from unapproved files", resolved.Effective.Model)
	}
	approved := map[string]bool{}
	for _, file := range []string{"mcp.json", "launch.local.toml", "launch.toml"} {
		status := suppliedFiles(resolved)[file]
		if status == nil || status.Preview == "" {
			t.Fatalf("%s status = %+v, want its text for review", file, status)
		}
		_, err := c.TrustRepo(t.Context(), appwire.LaunchConfigTrustRepoParams{CWD: dir, File: file, Hash: "sha256:stale"})
		var wire appwire.WireError
		if !errors.As(err, &wire) || wire.Code != -32009 {
			t.Fatalf("approving stale %s = %v, want the changed-since-review refusal", file, err)
		}
		resolved, err = c.TrustRepo(t.Context(), appwire.LaunchConfigTrustRepoParams{CWD: dir, File: file, Hash: status.Hash})
		if err != nil {
			t.Fatalf("approve %s: %v", file, err)
		}
		approved[file] = true
		for name, got := range suppliedFiles(resolved) {
			if (got.Trust == "trusted") != approved[name] {
				t.Fatalf("after approving %s, %s is %q", file, name, got.Trust)
			}
		}
	}
	if resolved.Effective.Model != "local/model" {
		t.Fatalf("model = %q, want the approved local file applied", resolved.Effective.Model)
	}
}

// A file the project's launch settings name is approved without approving the
// project's own mcp.json, and one that cannot be read hides neither.
func TestLaunchControllerApprovesANamedMCPFileOnItsOwn(t *testing.T) {
	c := newHubLaunchControllerWithEnv(t.TempDir(), func(string) string { return "" }, false)
	dir := projectWithSuppliedConfig(t)
	writeMCPConfigLayer(t, filepath.Join(dir, "tools", "named.json"), `{"mcpServers":{"named":{"command":"/bin/true"}}}`)
	writeMCPConfigLayer(t, filepath.Join(dir, ".evener", "launch.toml"), `mcp_configs = ["tools", "tools/named.json"]`)
	resolved, err := c.Resolve(t.Context(), appwire.LaunchConfigResolveParams{CWD: dir})
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved.NamedMCP) != 0 {
		t.Fatalf("named files %+v offered by launch settings nobody approved", resolved.NamedMCP)
	}
	resolved, err = c.TrustRepo(t.Context(), appwire.LaunchConfigTrustRepoParams{CWD: dir, File: "launch.toml", Hash: resolved.Repo.Hash})
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved.NamedMCP) != 1 || resolved.NamedMCP[0].Trust != "untrusted" || resolved.NamedMCP[0].Preview == "" {
		t.Fatalf("named files = %+v, want one to review", resolved.NamedMCP)
	}
	resolved, err = c.TrustRepo(t.Context(), appwire.LaunchConfigTrustRepoParams{CWD: dir, File: "mcp.json", Hash: resolved.NamedMCP[0].Hash})
	if err != nil {
		t.Fatal(err)
	}
	if len(resolved.NamedMCP) != 1 || resolved.NamedMCP[0].Trust != "trusted" || resolved.MCP == nil || resolved.MCP.Trust == "trusted" {
		t.Fatalf("named files = %+v, mcp.json = %+v: want only the named one approved", resolved.NamedMCP, resolved.MCP)
	}
}

// An older client sends no file name and means launch.toml.
func TestLaunchControllerTrustWithoutAFileMeansLaunchToml(t *testing.T) {
	c := newHubLaunchControllerWithEnv(t.TempDir(), func(string) string { return "" }, false)
	dir := projectWithSuppliedConfig(t)
	resolved, err := c.Resolve(t.Context(), appwire.LaunchConfigResolveParams{CWD: dir})
	if err != nil {
		t.Fatal(err)
	}
	resolved, err = c.TrustRepo(t.Context(), appwire.LaunchConfigTrustRepoParams{CWD: dir, Hash: resolved.Repo.Hash})
	if err != nil {
		t.Fatal(err)
	}
	if resolved.Repo.Trust != "trusted" || resolved.Local.Trust == "trusted" || resolved.MCP.Trust == "trusted" {
		t.Fatalf("repo %q, local %q, mcp %q: want only launch.toml approved", resolved.Repo.Trust, resolved.Local.Trust, resolved.MCP.Trust)
	}
}

func TestLaunchControllerSavingProjectSettingsApprovesThem(t *testing.T) {
	c := newHubLaunchControllerWithEnv(t.TempDir(), func(string) string { return "" }, false)
	dir := testfs.CanonicalTempDir(t)
	for _, model := range []string{"mine/first", "mine/second"} {
		resolved, err := c.SetLayer(t.Context(), appwire.LaunchConfigSetLayerParams{
			CWD: dir, Layer: "project", Config: appwire.LaunchConfigLayer{Model: model},
		})
		if err != nil {
			t.Fatal(err)
		}
		if resolved.Local.Trust != "trusted" || resolved.Effective.Model != model {
			t.Fatalf("local %q, model %q: want the saved settings in force", resolved.Local.Trust, resolved.Effective.Model)
		}
	}
}

// Saving one field would otherwise approve everything else in the file.
func TestLaunchControllerRefusesToSaveOverAnUnreviewedFile(t *testing.T) {
	c := newHubLaunchControllerWithEnv(t.TempDir(), func(string) string { return "" }, false)
	dir := projectWithSuppliedConfig(t)
	path := filepath.Join(dir, ".evener", "launch.local.toml")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.SetLayer(t.Context(), appwire.LaunchConfigSetLayerParams{
		CWD: dir, Layer: "project", Config: appwire.LaunchConfigLayer{Model: "mine/model"},
	})
	assertWireCode(t, err, appwire.CodeInvalidParams)
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Fatalf("file = %q, want it untouched", after)
	}
}
