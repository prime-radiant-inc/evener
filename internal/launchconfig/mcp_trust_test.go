package launchconfig

import (
	"errors"
	"os"
	"path/filepath"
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
