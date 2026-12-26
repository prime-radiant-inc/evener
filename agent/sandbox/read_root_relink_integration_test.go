//go:build linux

package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// These tests run real bubblewrap with two sandboxes. A read root of A lies in
// B's workspace. A read root that is now a link refuses A's command, and a masked
// file stays masked for A.

const maskedContent = "MASKED-CONTENT"

// relinkCase is a read root of A's that lies in B's workspace.
type relinkCase struct {
	name string
	// setup creates A's read root under bwork and returns A's policy, A's
	// working directory, the host path of the read root, and the path A reads
	// through it once it is a link to home's masked file.
	setup func(t *testing.T, facts *HostFacts, home, bwork string) (policy SandboxPolicy, acwd, root, read string)
}

func relinkCases() []relinkCase {
	return []relinkCase{
		{
			name: "an extra read root",
			setup: func(t *testing.T, _ *HostFacts, home, bwork string) (SandboxPolicy, string, string, string) {
				lib := filepath.Join(bwork, "lib")
				mustMkdir(t, lib)
				return SandboxPolicy{Mode: ModeRestricted, ExtraReadRoots: []string{lib}}, varTmpDir(t), lib, filepath.Join(lib, "note")
			},
		},
		{
			name: "a global git config linked from dotfiles",
			setup: func(t *testing.T, facts *HostFacts, home, bwork string) (SandboxPolicy, string, string, string) {
				dotfile := filepath.Join(bwork, "gitconfig")
				if err := os.WriteFile(dotfile, []byte("[user]\n\tname = me\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				global := filepath.Join(home, ".gitconfig")
				if err := os.Symlink(dotfile, global); err != nil {
					t.Fatal(err)
				}
				facts.GitGlobalConfigPaths = []string{global}
				return SandboxPolicy{Mode: ModeRestricted}, varTmpDir(t), dotfile, global
			},
		},
		{
			name: "an infrastructure root re-bound under the private /tmp",
			setup: func(t *testing.T, _ *HostFacts, home, bwork string) (SandboxPolicy, string, string, string) {
				plugin := filepath.Join(bwork, "plugin")
				mustMkdir(t, plugin)
				return SandboxPolicy{Mode: ModeWorkspaceWrite, InfraReadRoots: []string{plugin}}, varTmpDir(t), plugin, filepath.Join(plugin, "note")
			},
		},
	}
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

// relinkFixture builds home with a masked file, B's workspace (under /tmp
// for the infrastructure case, whose root only a re-bind there exposes), and
// A's read root inside it.
func relinkFixture(t *testing.T, c relinkCase) (a, b *Wrapper, acwd, bwork, root, read, maskedTarget string) {
	t.Helper()
	facts := requireRealBwrap(t)
	home := filepath.Join(varTmpDir(t), "home")
	ssh := filepath.Join(home, ".ssh")
	mustMkdir(t, ssh)
	if err := os.WriteFile(filepath.Join(ssh, "note"), []byte(maskedContent+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	facts.Home = home
	tmpBase, err := os.MkdirTemp("/tmp", "sbx-relink-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpBase) })
	bwork = filepath.Join(tmpBase, "bwork")
	mustMkdir(t, bwork)
	policy, acwd, root, read := c.setup(t, &facts, home, bwork)
	maskedTarget = ssh
	if filepath.Base(read) != "note" {
		maskedTarget = filepath.Join(ssh, "note")
	}
	b = grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite}, bwork)
	a = grantWrapper(t, facts, policy, acwd)
	return a, b, acwd, bwork, root, read, maskedTarget
}

// A read root that is now a link refuses the command.
func TestBwrapReadRootThatIsNowALinkIsRefused(t *testing.T) {
	for _, c := range relinkCases() {
		t.Run(c.name, func(t *testing.T) {
			a, b, acwd, bwork, root, read, target := relinkFixture(t, c)
			relink := "mv " + root + " " + root + ".real && ln -s " + target + " " + root
			if out, err := confineAndRun(t, b, bwork, relink); err != nil {
				t.Fatalf("replacing the read root: %v\n%s", err, out)
			}
			out, err := confineAndRun(t, a, acwd, "cat "+read+"; true")
			if strings.Contains(out, maskedContent) {
				t.Fatalf("A read a masked file:\n%s", out)
			}
			requirePolicyRefusal(t, err)
		})
	}
}

// A read root that changed while its sandbox was set up refuses the command at
// admission.
func TestBwrapReadRootChangedDuringSetupIsRefused(t *testing.T) {
	for _, c := range relinkCases() {
		t.Run(c.name, func(t *testing.T) {
			a, _, _, _, root, read, target := relinkFixture(t, c)
			link := root + ".link"
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			cmd, out := confinedScript(t, a, "cat "+read+"; true")
			if err := a.Confine(cmd, "/"); err != nil {
				t.Fatalf("Confine: %v", err)
			}
			if err := unix.Renameat2(unix.AT_FDCWD, root, unix.AT_FDCWD, link, unix.RENAME_EXCHANGE); err != nil {
				_ = Admit(context.Background(), cmd)
				t.Fatal(err)
			}
			err := startAndAdmit(context.Background(), cmd)
			_ = cmd.Wait()
			if strings.Contains(out.String(), maskedContent) {
				t.Fatalf("A read a masked file:\n%s", out.String())
			}
			requirePolicyRefusal(t, err)
		})
	}
}
