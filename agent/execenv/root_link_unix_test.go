//go:build linux || darwin

package execenv

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/sandbox"
)

// The file tools open a chosen root with no symlink in its path: a workspace
// that is now a link to somewhere else is refused rather than followed.
func TestFileToolsRefuseAWorkspaceThatIsNowALink(t *testing.T) {
	laneA, _, home := twoLanes(t)
	env := NewLocalExecutionEnvironment(laneA)
	env.Sandbox = resolvedAt(t, home, laneA, sandbox.ModeWorkspaceWrite)

	elsewhere := evalSym(t, t.TempDir())
	if err := os.Rename(laneA, laneA+"-moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, laneA); err != nil {
		t.Fatal(err)
	}
	if _, err := env.WriteFile(filepath.Join(laneA, "written"), "x"); err == nil {
		t.Error("a write through a workspace that is now a link succeeded")
	}
	if _, err := os.Lstat(filepath.Join(elsewhere, "written")); !os.IsNotExist(err) {
		t.Errorf("a write landed behind the link: %v", err)
	}
}

// An extra writable root missing when the policy was built and created since
// as a link is never written through.
func TestFileToolsRefuseAMissingExtraRootCreatedAsALink(t *testing.T) {
	laneA, _, home := twoLanes(t)
	base := evalSym(t, t.TempDir())
	extra, outside := filepath.Join(base, "extra"), filepath.Join(base, "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	net := true
	rp, err := sandbox.Resolve(
		sandbox.SandboxPolicy{Mode: sandbox.ModeWorkspaceWrite, Network: &net, ExtraWritableRoots: []string{extra}},
		sandbox.HostFacts{OS: "linux", Home: home, BwrapPath: "/usr/bin/bwrap", BwrapCapable: true},
		laneA)
	if err != nil {
		t.Fatal(err)
	}
	env := NewLocalExecutionEnvironment(laneA)
	env.Sandbox = &rp
	if err := os.Symlink(outside, extra); err != nil {
		t.Fatal(err)
	}
	if _, err := env.WriteFile(filepath.Join(extra, "written"), "x"); err == nil {
		t.Error("a write through an extra root created as a link succeeded")
	}
	if _, err := os.Lstat(filepath.Join(outside, "written")); !os.IsNotExist(err) {
		t.Errorf("a write landed behind the link: %v", err)
	}
}
