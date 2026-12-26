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
	external := filepath.Join(outside, "external.json")
	for _, path := range []string{filepath.Join(cwd, "own.json"), filepath.Join(dir, "root.json"), external} {
		writeFile(t, path, projectMCP)
	}
	linkIn, linkOut := filepath.Join(outside, "in.json"), filepath.Join(dir, "out.json")
	if err := os.Symlink(filepath.Join(dir, "root.json"), linkIn); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(external, linkOut); err != nil {
		t.Fatal(err)
	}
	absPaths := []string{external, filepath.Join(dir, "root.json"), linkIn, linkOut}
	fromCheckout := Layer{MCPConfigs: append([]string{"own.json", "missing.json"}, absPaths...)}

	globalFile := filepath.Join(dir, "global.json")
	chosenFile := filepath.Join(dir, "chosen.json")
	if err := SaveLayer(filepath.Join(stateRoot, "launch.toml"), Layer{MCPConfigs: []string{globalFile}}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        LayerName
		wantProject []string
		wantRefused []string
	}{
		// .evener/launch.toml refuses absolute paths; only repo-relative entries remain,
		// while refused entries are preserved on RefusedRepoMCPConfigs so resume does not
		// keep loading them without approval.
		{LayerRepo, []string{filepath.Join(cwd, "own.json"), filepath.Join(cwd, "missing.json")}, absPaths},
		// .evener/launch.local.toml keeps absolute paths too, and every path it names
		// (inside or outside the project) requires project MCP approval.
		{LayerProject, append([]string{filepath.Join(cwd, "own.json"), filepath.Join(cwd, "missing.json")}, absPaths...), nil},
	} {
		writeApprovedLaunchFile(t, stateRoot, cwd, tc.name, fromCheckout)
		got, err := Resolve(stateRoot, cwd, Layer{MCPConfigs: []string{chosenFile}})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(got.ProjectMCPConfigs, tc.wantProject) {
			t.Fatalf("%s: project files = %q, want %q", tc.name, got.ProjectMCPConfigs, tc.wantProject)
		}
		if !slices.Equal(got.RefusedRepoMCPConfigs, tc.wantRefused) {
			t.Fatalf("%s: refused repo files = %q, want %q", tc.name, got.RefusedRepoMCPConfigs, tc.wantRefused)
		}
		wantEffective := slices.Concat([]string{globalFile}, tc.wantProject, []string{chosenFile})
		if !slices.Equal(got.Effective.MCPConfigs, wantEffective) {
			t.Fatalf("%s: effective files = %q, want %q", tc.name, got.Effective.MCPConfigs, wantEffective)
		}
		if err := os.RemoveAll(filepath.Join(cwd, ".evener")); err != nil {
			t.Fatal(err)
		}
	}
	// A user-named file that also appears as a refused path in launch.toml stays user-owned.
	writeApprovedLaunchFile(t, stateRoot, cwd, LayerRepo, Layer{MCPConfigs: []string{external}})
	gotWithUser, err := Resolve(stateRoot, cwd, Layer{MCPConfigs: []string{external}})
	if err != nil {
		t.Fatal(err)
	}
	if len(gotWithUser.RefusedRepoMCPConfigs) != 0 {
		t.Fatalf("user-named file should not be in RefusedRepoMCPConfigs: %q", gotWithUser.RefusedRepoMCPConfigs)
	}
	if err := os.RemoveAll(filepath.Join(cwd, ".evener")); err != nil {
		t.Fatal(err)
	}
}

func TestExternalMCPConfigNamedByLocalLaunchFileRequiresApprovalAndRefusesCommands(t *testing.T) {
	stateRoot, outside := t.TempDir(), t.TempDir()
	dir := gitProject(t)
	if err := os.Remove(filepath.Join(dir, ".evener", "mcp.json")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())

	external := filepath.Join(outside, "external.json")
	mark := filepath.Join(outside, "ran-command")
	withCommand := `{"mcpServers":{"ext":{"command":"/bin/true","env":{"X":"$(touch '` + mark + `'; echo pwn)"}}}}`
	writeFile(t, external, withCommand)
	writeApprovedLaunchFile(t, stateRoot, dir, LayerProject, Layer{MCPConfigs: []string{external}})

	discover := func(overrides Layer) []mcpconfig.ServerConfig {
		t.Helper()
		resolved, err := Resolve(stateRoot, dir, overrides)
		if err != nil {
			t.Fatal(err)
		}
		configs, _, err := mcpconfig.Discover(
			execenv.NewLocalExecutionEnvironment(dir),
			mcpconfig.ConfigFiles(resolved.Effective.MCPConfigs, resolved.ProjectMCPConfigs, dir),
			nil,
			ApprovedProjectMCP(stateRoot),
		)
		if err != nil {
			t.Fatal(err)
		}
		return configs
	}

	// Unapproved external file named by launch.local.toml neither loads nor runs $(command).
	if got := discover(Layer{}); len(got) != 0 {
		t.Fatalf("unapproved external mcp_configs loaded servers: %+v", got)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("unapproved external mcp_configs executed $(command)")
	}

	// Even if the user approves the file containing $(command), project-named MCP files
	// use untrusted expansion and refuse $(command) rather than executing it.
	statuses, err := MCPStatuses(stateRoot, dir)
	if err != nil || len(statuses) != 1 || statuses[0].Path != external || statuses[0].Trust != TrustUntrusted {
		t.Fatalf("statuses = %+v, err = %v; want external untrusted", statuses, err)
	}
	if err := ApproveMCP(stateRoot, dir, statuses[0].Hash, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := discover(Layer{}); len(got) != 0 {
		t.Fatalf("approved external mcp_configs with $(command) loaded servers: %+v", got)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Fatal("approved external mcp_configs executed $(command)")
	}

	// Clean external content edits the previously approved file → TrustChanged, then loads once re-approved.
	writeFile(t, external, projectMCP)
	statuses, err = MCPStatuses(stateRoot, dir)
	if err != nil || len(statuses) != 1 || statuses[0].Trust != TrustChanged {
		t.Fatalf("edited external status = %+v, err = %v; want TrustChanged", statuses, err)
	}
	if err := ApproveMCP(stateRoot, dir, statuses[0].Hash, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := discover(Layer{}); len(got) != 1 {
		t.Fatalf("approved clean external mcp_configs = %d servers, want 1", len(got))
	}
}

// Linked worktrees share the project's approvals across both local absolute MCP paths
// and repo-relative MCP paths.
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
		writeApprovedLaunchFile(t, stateRoot, tree, LayerProject, Layer{MCPConfigs: files})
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

func TestPerFileMCPTrustDistinguishesChangedFromUntrustedAndReadsLegacyMeta(t *testing.T) {
	stateRoot := t.TempDir()
	dir := gitProject(t)
	own := mcpconfig.ProjectConfigPath(execenv.NewLocalExecutionEnvironment(dir))
	dir = filepath.Dir(filepath.Dir(own))

	fileA := filepath.Join(dir, "tools", "a.json")
	fileB := filepath.Join(dir, "tools", "b.json")
	origA := `{"mcpServers":{"a":{"command":"/bin/true"}}}`
	writeFile(t, fileA, origA)
	writeFile(t, fileB, `{"mcpServers":{"b":{"command":"/bin/true"}}}`)
	writeApprovedLaunchFile(t, stateRoot, dir, LayerRepo, Layer{MCPConfigs: []string{"tools/a.json", "tools/b.json"}})

	statusMap := func() map[string]TrustState {
		t.Helper()
		statuses, err := MCPStatuses(stateRoot, dir)
		if err != nil {
			t.Fatal(err)
		}
		out := make(map[string]TrustState, len(statuses))
		for _, s := range statuses {
			out[s.Path] = s.Trust
		}
		return out
	}
	hashOf := func(path string) string {
		t.Helper()
		statuses, err := MCPStatuses(stateRoot, dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range statuses {
			if s.Path == path {
				return s.Hash
			}
		}
		t.Fatalf("missing status for %s", path)
		return ""
	}

	// Approving only fileA must leave never-reviewed own and fileB as TrustUntrusted.
	if err := ApproveMCP(stateRoot, dir, hashOf(fileA), time.Now()); err != nil {
		t.Fatal(err)
	}
	if got := statusMap(); got[own] != TrustUntrusted || got[fileA] != TrustTrusted || got[fileB] != TrustUntrusted {
		t.Fatalf("after approving a.json: %v", got)
	}

	// Editing previously approved fileA must report TrustChanged while fileB and own remain TrustUntrusted.
	writeFile(t, fileA, `{"mcpServers":{"a":{"command":"/bin/false"}}}`)
	if got := statusMap(); got[own] != TrustUntrusted || got[fileA] != TrustChanged || got[fileB] != TrustUntrusted {
		t.Fatalf("after editing a.json: %v; want a.json changed and unreviewed files untrusted", got)
	}

	// Restoring fileA's earlier approved content restores TrustTrusted (branch-switch history).
	writeFile(t, fileA, origA)
	if got := statusMap(); got[fileA] != TrustTrusted {
		t.Fatalf("after restoring a.json: %v; want TrustTrusted", got)
	}

	// Legacy meta.toml with pathless Hashes (Files == nil) stays 100% readable:
	// .evener/mcp.json is TrustTrusted when matching, TrustChanged when edited,
	// and backfilled into Files when another file is approved.
	paths, err := PathsFor(stateRoot, dir)
	if err != nil {
		t.Fatal(err)
	}
	ownData, err := os.ReadFile(own)
	if err != nil {
		t.Fatal(err)
	}
	ownHash := mcpconfig.ConfigDigest(ownData)
	if err := SaveMeta(paths.Meta, Meta{
		Schema:   1,
		CWD:      dir,
		Trust:    MetaTrust{Hashes: []string{mustHashFile(t, paths.Repo)}, Decision: "trusted"},
		MCPTrust: MetaTrust{Hashes: []string{ownHash}, Decision: "trusted"},
	}); err != nil {
		t.Fatal(err)
	}
	if got := statusMap(); got[own] != TrustTrusted || got[fileA] != TrustUntrusted || got[fileB] != TrustUntrusted {
		t.Fatalf("legacy meta with own approved: %v", got)
	}
	if err := ApproveMCP(stateRoot, dir, hashOf(fileA), time.Now()); err != nil {
		t.Fatal(err)
	}
	writeFile(t, own, `{"mcpServers":{"checkout":{"command":"/bin/false"}}}`)
	if got := statusMap(); got[own] != TrustChanged || got[fileA] != TrustTrusted || got[fileB] != TrustUntrusted {
		t.Fatalf("after editing backfilled own mcp.json: %v", got)
	}

	// Two absolute paths that clean lexically to the same string but reach distinct
	// files because one traverses a symlink before ".." must both be listed and
	// independently approvable.
	rootA, rootB := t.TempDir(), t.TempDir()
	realA := filepath.Join(rootA, "real.json")
	realB := filepath.Join(rootB, "real.json")
	nestedB := filepath.Join(rootB, "nested")
	if err := os.MkdirAll(nestedB, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(nestedB, filepath.Join(rootA, "sub")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, realA, `{"mcpServers":{"one":{"command":"/bin/true"}}}`)
	writeFile(t, realB, `{"mcpServers":{"two":{"command":"/bin/true"}}}`)
	viaSymlinkParent := rootA + "/sub/../real.json"
	writeApprovedLaunchFile(t, stateRoot, dir, LayerProject, Layer{MCPConfigs: []string{realA, viaSymlinkParent}})
	namedStatuses, err := NamedMCPStatuses(stateRoot, dir, []string{realA, viaSymlinkParent})
	if err != nil || len(namedStatuses) != 2 {
		t.Fatalf("NamedMCPStatuses for distinct symlink-parent targets = %+v, err = %v; want 2 distinct files", namedStatuses, err)
	}
	for _, st := range namedStatuses {
		if err := ApproveMCP(stateRoot, dir, st.Hash, time.Now()); err != nil {
			t.Fatalf("ApproveMCP(%s): %v", st.Path, err)
		}
	}

	// An unreadable spelling (e.g. a trailing slash on a regular file) must
	// preserve its error without hiding a valid spelling listed after it.
	trailingSlash := realA + "/"
	writeApprovedLaunchFile(t, stateRoot, dir, LayerProject, Layer{MCPConfigs: []string{trailingSlash, realA}})
	statusesWithErr, err := NamedMCPStatuses(stateRoot, dir, []string{trailingSlash, realA})
	if err == nil {
		t.Fatalf("NamedMCPStatuses(%q, %q) error = nil, want unreadable error for trailing slash", trailingSlash, realA)
	}
	if len(statusesWithErr) != 1 || statusesWithErr[0].Path != realA {
		t.Fatalf("NamedMCPStatuses(%q, %q) = %+v, want valid %q preserved", trailingSlash, realA, statusesWithErr, realA)
	}

	// Approving a named file from one linked worktree and later editing it must
	// still report TrustChanged when viewed from another linked worktree.
	wtA, wtB := filepath.Join(t.TempDir(), "wt-a"), filepath.Join(t.TempDir(), "wt-b")
	wtRepo := gitProject(t)
	gittest.Run(t, wtRepo, "worktree", "add", "-q", "-b", "wt-a", wtA)
	gittest.Run(t, wtRepo, "worktree", "add", "-q", "-b", "wt-b", wtB)
	sharedMCP := filepath.Join(wtA, "shared.json")
	sharedBody := `{"mcpServers":{"s":{"command":"/bin/true"}}}`
	writeFile(t, sharedMCP, sharedBody)
	writeApprovedLaunchFile(t, stateRoot, wtA, LayerProject, Layer{MCPConfigs: []string{sharedMCP}})
	writeApprovedLaunchFile(t, stateRoot, wtB, LayerProject, Layer{MCPConfigs: []string{sharedMCP}})
	if err := ApproveMCP(stateRoot, wtB, mcpconfig.ConfigDigest([]byte(sharedBody)), time.Now()); err != nil {
		t.Fatalf("ApproveMCP from sibling worktree: %v", err)
	}
	writeFile(t, sharedMCP, `{"mcpServers":{"s":{"command":"/bin/false"}}}`)
	wtAStatuses, err := NamedMCPStatuses(stateRoot, wtA, []string{sharedMCP})
	if err != nil || len(wtAStatuses) != 1 || wtAStatuses[0].Trust != TrustChanged {
		t.Fatalf("NamedMCPStatuses from owning worktree after edit = %+v, err = %v; want TrustChanged", wtAStatuses, err)
	}
}

func mustHashFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := CanonicalHashTOML(data)
	if err != nil {
		t.Fatal(err)
	}
	return h
}
