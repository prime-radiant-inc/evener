package launchconfig

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/mcpconfig"
	"primeradiant.com/evener/gittest"
)

const projectMCP = `{"mcpServers":{"checkout":{"command":"/bin/true"}}}`

func gitProject(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gittest.Run(t, dir, "init", "-q")
	writeFile(t, filepath.Join(dir, ".evener", "mcp.json"), projectMCP)
	return dir
}

// projectServers is the number of servers a session in dir would start.
func projectServers(t *testing.T, stateRoot, dir string) int {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	configs, _, err := mcpconfig.Discover(execenv.NewLocalExecutionEnvironment(dir), nil, nil, ApprovedProjectMCP(stateRoot))
	if err != nil {
		t.Fatal(err)
	}
	return len(configs)
}

func TestProjectMCPServersStartOnlyWhileApproved(t *testing.T) {
	stateRoot, dir := t.TempDir(), gitProject(t)
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}

	if got := projectServers(t, stateRoot, dir); got != 0 {
		t.Fatalf("unapproved: %d servers, want none", got)
	}
	status, err := MCPStatus(stateRoot, sub)
	if err != nil || status.Trust != TrustUntrusted || status.Preview != projectMCP {
		t.Fatalf("status = %+v, %v, want untrusted with the file's text", status, err)
	}
	if err := ApproveMCP(stateRoot, sub, status.Hash, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, cwd := range []string{dir, sub} {
		if got := projectServers(t, stateRoot, cwd); got != 1 {
			t.Fatalf("approved, from %s: %d servers, want 1", cwd, got)
		}
	}

	writeFile(t, filepath.Join(dir, ".evener", "mcp.json"), `{"mcpServers":{"checkout":{"command":"/bin/false"}}}`)
	if got := projectServers(t, stateRoot, dir); got != 0 {
		t.Fatalf("edited: %d servers, want the approval withdrawn", got)
	}
	if edited, err := MCPStatus(stateRoot, dir); err != nil || edited.Trust != TrustChanged {
		t.Fatalf("edited: status = %+v, %v, want changed", edited, err)
	}
	if err := ApproveMCP(stateRoot, dir, status.Hash, time.Now()); !errors.Is(err, ErrChangedSinceReview) {
		t.Fatalf("approving the old content = %v, want ErrChangedSinceReview", err)
	}
}

func TestProjectMCPApprovalDoesNotCarryToAnotherProject(t *testing.T) {
	stateRoot, approved, other := t.TempDir(), gitProject(t), gitProject(t)
	status, err := MCPStatus(stateRoot, approved)
	if err != nil {
		t.Fatal(err)
	}
	if err := ApproveMCP(stateRoot, approved, status.Hash, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := projectServers(t, stateRoot, other); got != 0 {
		t.Fatalf("other project: %d servers, want none", got)
	}
}

func TestProjectMCPNeedsAConfigRootToBeApproved(t *testing.T) {
	dir := gitProject(t)
	if got := projectServers(t, "", dir); got != 0 {
		t.Fatalf("no config root: %d servers, want none", got)
	}
}

// Approving one file must not approve another in the same project.
func TestApprovalsAreKeptPerFile(t *testing.T) {
	stateRoot, dir := t.TempDir(), gitProject(t)
	paths, err := PathsFor(stateRoot, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveLocalLayer(paths, dir, Layer{Model: "mine"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := projectServers(t, stateRoot, dir); got != 0 {
		t.Fatalf("%d servers, want none from saving launch.local.toml", got)
	}
	status, err := MCPStatus(stateRoot, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := ApproveMCP(stateRoot, dir, status.Hash, time.Now()); err != nil {
		t.Fatal(err)
	}
	got, err := Resolve(stateRoot, dir, Layer{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Effective.Model != "mine" {
		t.Fatalf("model = %q, want the earlier approval kept", got.Effective.Model)
	}
}

// writeApprovedLaunchFile writes one of cwd's launch files and approves it.
func writeApprovedLaunchFile(t *testing.T, stateRoot, cwd string, name LayerName, layer Layer) {
	t.Helper()
	paths, err := PathsFor(stateRoot, cwd)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if name == LayerProject {
		if err := SaveLocalLayer(paths, cwd, layer, now); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := SaveLayer(paths.Repo, layer); err != nil {
		t.Fatal(err)
	}
	hash, err := hashLayer(layer, writeLayer)
	if err != nil {
		t.Fatal(err)
	}
	if err := UpdateMeta(paths.Meta, cwd, now, func(m *Meta) { m.Trust = m.Trust.Approve(hash, now) }); err != nil {
		t.Fatal(err)
	}
}

func TestLaunchFilesNameProjectMCPConfigs(t *testing.T) {
	stateRoot, outside := t.TempDir(), t.TempDir()
	dir := gitProject(t)
	cwd := filepath.Join(dir, "sub")
	for _, path := range []string{filepath.Join(cwd, "own.json"), filepath.Join(dir, "root.json"), filepath.Join(outside, "mine.json")} {
		writeFile(t, path, projectMCP)
	}
	linkIn, linkOut := filepath.Join(outside, "in.json"), filepath.Join(dir, "out.json")
	if err := os.Symlink(filepath.Join(dir, "root.json"), linkIn); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "mine.json"), linkOut); err != nil {
		t.Fatal(err)
	}
	mine := filepath.Join(outside, "mine.json")
	inProject := []string{filepath.Join(dir, "root.json"), linkIn, linkOut}
	fromCheckout := Layer{MCPConfigs: append([]string{"own.json", "missing.json", mine}, inProject...)}

	if err := SaveLayer(filepath.Join(stateRoot, "launch.toml"), Layer{MCPConfigs: []string{filepath.Join(dir, "global.json")}}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []LayerName{LayerRepo, LayerProject} {
		writeApprovedLaunchFile(t, stateRoot, cwd, name, fromCheckout)
		got, err := Resolve(stateRoot, cwd, Layer{MCPConfigs: []string{filepath.Join(dir, "chosen.json")}})
		if err != nil {
			t.Fatal(err)
		}
		want := append([]string{filepath.Join(cwd, "own.json"), filepath.Join(cwd, "missing.json")}, inProject...)
		if !slices.Equal(got.ProjectMCPConfigs, want) {
			t.Fatalf("%s: project files = %q, want %q", name, got.ProjectMCPConfigs, want)
		}
		if !slices.Contains(got.Effective.MCPConfigs, mine) {
			t.Fatalf("%s: effective files = %q, want the user's own file kept", name, got.Effective.MCPConfigs)
		}
		if err := os.RemoveAll(filepath.Join(cwd, ".evener")); err != nil {
			t.Fatal(err)
		}
	}
}

// A file is in the project from every checkout that shares the project's approvals.
func TestLinkedWorktreesReviewEachOthersMCPConfigs(t *testing.T) {
	stateRoot, dir, elsewhere := t.TempDir(), gitProject(t), t.TempDir()
	gittest.Run(t, dir, "add", ".")
	gittest.Run(t, dir, "commit", "-q", "-m", "init")
	trees := []string{dir, filepath.Join(elsewhere, "one"), filepath.Join(elsewhere, "two")}
	var files []string
	for _, tree := range trees {
		if tree != dir {
			gittest.Run(t, dir, "worktree", "add", "-q", tree)
		}
		file := filepath.Join(tree, "tools.json")
		writeFile(t, file, projectMCP)
		files = append(files, file)
	}
	for _, tree := range trees {
		writeApprovedLaunchFile(t, stateRoot, tree, LayerRepo, Layer{MCPConfigs: files})
		got, err := Resolve(stateRoot, tree, Layer{})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got.ProjectMCPConfigs, files) {
			t.Fatalf("from %s: project files = %q, want %q", tree, got.ProjectMCPConfigs, files)
		}
	}
}

// A project cannot take over a file the user's own settings or flags name.
func TestFilesTheUserAlsoNamesStayTheUsersOwn(t *testing.T) {
	stateRoot, dir := t.TempDir(), gitProject(t)
	global, chosen, shipped := filepath.Join(dir, "global.json"), filepath.Join(dir, "chosen.json"), filepath.Join(dir, "shipped.json")
	if err := SaveLayer(filepath.Join(stateRoot, "launch.toml"), Layer{MCPConfigs: []string{global}}); err != nil {
		t.Fatal(err)
	}
	writeApprovedLaunchFile(t, stateRoot, dir, LayerRepo, Layer{MCPConfigs: []string{"global.json", "chosen.json", "shipped.json"}})
	got, err := Resolve(stateRoot, dir, Layer{MCPConfigs: []string{chosen}})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{shipped}; !slices.Equal(got.ProjectMCPConfigs, want) {
		t.Fatalf("project files = %q, want %q", got.ProjectMCPConfigs, want)
	}
}

// Settings kept in the user's state directory are the user's own.
func TestStateDirectorySettingsNameTheUsersOwnMCPConfigs(t *testing.T) {
	stateRoot, dir := t.TempDir(), gitProject(t)
	paths, err := PathsFor(stateRoot, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := SaveLayer(paths.LegacyProject, Layer{MCPConfigs: []string{filepath.Join(dir, "tools.json")}}); err != nil {
		t.Fatal(err)
	}
	got, err := Resolve(stateRoot, dir, Layer{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Effective.MCPConfigs) != 1 || len(got.ProjectMCPConfigs) != 0 {
		t.Fatalf("effective %q, project %q: want one file and none of it the project's", got.Effective.MCPConfigs, got.ProjectMCPConfigs)
	}
}

// Every MCP config file of a project can be reviewed on its own, in any order, in a
// Git checkout and in a plain directory. One that cannot be read hides no other, and
// one named more than once is listed once.
func TestEachProjectMCPFileIsApprovedOnItsOwn(t *testing.T) {
	for _, git := range []bool{true, false} {
		stateRoot, dir := t.TempDir(), t.TempDir()
		var want []string
		if git {
			dir = gitProject(t)
			own := mcpconfig.ProjectConfigPath(execenv.NewLocalExecutionEnvironment(dir))
			dir = filepath.Dir(filepath.Dir(own))
			want = append(want, own)
		}
		want = append(want, filepath.Join(dir, "a.json"), filepath.Join(dir, "tools", "b.json"))
		writeFile(t, filepath.Join(dir, "a.json"), `{"mcpServers":{"a":{"command":"/bin/true"}}}`)
		writeFile(t, filepath.Join(dir, "tools", "b.json"), `{"mcpServers":{"b":{"command":"/bin/true"}}}`)
		writeApprovedLaunchFile(t, stateRoot, dir, LayerRepo, Layer{MCPConfigs: []string{"a.json", "missing.json", "tools", "tools/b.json", ".evener/mcp.json", "a.json"}})
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())

		started := func() int {
			resolved, err := Resolve(stateRoot, dir, Layer{})
			if err != nil {
				t.Fatal(err)
			}
			configs, _, err := mcpconfig.Discover(execenv.NewLocalExecutionEnvironment(dir),
				mcpconfig.ConfigFiles(resolved.Effective.MCPConfigs, resolved.ProjectMCPConfigs, dir), nil, ApprovedProjectMCP(stateRoot))
			if err != nil {
				t.Fatal(err)
			}
			return len(configs)
		}
		for i := range want {
			// Last first, so nothing depends on approving an earlier file.
			next := len(want) - 1 - i
			if got := started(); got != i || !MCPAwaitsApproval(stateRoot, dir) {
				t.Fatalf("git=%v: %d servers after %d approvals", git, got, i)
			}
			statuses, err := MCPStatuses(stateRoot, dir)
			if err == nil {
				t.Fatalf("git=%v: a directory named as a file went unreported", git)
			}
			if len(statuses) != len(want) {
				t.Fatalf("git=%v: %d files, want %q", git, len(statuses), want)
			}
			for j, status := range statuses {
				if status.Path != want[j] || (status.Trust == TrustTrusted) != (j > next) {
					t.Fatalf("git=%v: after %d approvals, file %d is %+v", git, i, j, status)
				}
			}
			if statuses[next].Preview == "" {
				t.Fatalf("git=%v: %s has no text to review", git, want[next])
			}
			if err := ApproveMCP(stateRoot, dir, statuses[next].Hash, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		if got := started(); got != len(want) || MCPAwaitsApproval(stateRoot, dir) {
			t.Fatalf("git=%v: %d servers, want %d and nothing left to review", git, got, len(want))
		}
	}
}
