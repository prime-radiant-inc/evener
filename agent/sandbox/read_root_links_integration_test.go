//go:build linux

package sandbox

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A read root that is, or is reached through, a link works at its own spelling
// wherever the link and its target are. Where the root is read-only, neither
// spelling lets a command write it.
func TestBwrapReadRootsReachedThroughALink(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	places := []string{"workspace", "elsewhere", "granted"}
	for _, tc := range []struct {
		name string
		mode Mode
		base func(*testing.T) string
	}{
		{"restricted", ModeRestricted, varTmpDir},
		{"workspace-write under tmp", ModeWorkspaceWrite, func(t *testing.T) string { return clean(t.TempDir()) }},
		{"read-only under tmp", ModeReadOnly, func(t *testing.T) string { return clean(t.TempDir()) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := tc.base(t)
			work := filepath.Join(base, "workspace")
			var roots, reads, writes []string
			for _, targetIn := range places {
				if err := os.MkdirAll(filepath.Join(base, targetIn), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			for _, linkIn := range places {
				for _, targetIn := range places {
					dir := filepath.Join(base, targetIn, "target-of-"+linkIn)
					file := filepath.Join(dir, "file")
					if err := errors.Join(os.Mkdir(dir, 0o755), os.WriteFile(file, []byte(dir+"\n"), 0o644)); err != nil {
						t.Fatal(err)
					}
					direct, through := filepath.Join(base, linkIn, "file-in-"+targetIn), filepath.Join(base, linkIn, "dir-in-"+targetIn)
					symlink(t, file, direct)
					symlink(t, dir, through)
					roots = append(roots, direct, filepath.Join(through, "file"))
					for _, root := range roots[len(roots)-2:] {
						reads = append(reads, "[ \"$(cat "+root+")\" = "+dir+" ] || echo cannot read "+root)
						if tc.mode == ModeRestricted || targetIn != "workspace" {
							writes = append(writes, "for f in "+root+" "+file+"; do echo x 2>/dev/null >>$f && echo wrote $f; done")
						}
					}
				}
			}
			w := grantWrapper(t, facts, SandboxPolicy{Mode: tc.mode, ExtraReadRoots: []string{filepath.Join(base, "granted")}, InfraReadRoots: roots}, work)
			for _, lines := range [][]string{reads, writes} {
				if out, err := confineAndRun(t, w, work, strings.Join(lines, "\n")+"\ntrue"); err != nil || out != "" {
					t.Errorf("%v\n%s", err, out)
				}
			}
		})
	}
}

// A global git config the session names through a link in the checkout stays
// readable, and its target read-only. If the link leads elsewhere later, commands
// are refused until it is put back.
func TestBwrapGitConfigThroughALinkInTheCheckout(t *testing.T) {
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	work := varTmpDir(t)
	link := filepath.Join(work, "link")
	for _, name := range []string{"config", "other"} {
		if err := os.WriteFile(filepath.Join(work, name), []byte("[user]\n\tname = "+name+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	symlink(t, "config", link)
	t.Setenv("GIT_CONFIG_GLOBAL", link)
	facts.GitGlobalConfigPaths = []string{link}
	w := grantWrapper(t, facts, SandboxPolicy{Mode: ModeRestricted}, work)
	if out, err := confineAndRun(t, w, work, "git config --global user.name; echo x >> config || true"); err != nil || out[:min(len(out), 7)] != "config\n" {
		t.Fatalf("git's global config: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(filepath.Join(work, "config")); err != nil || string(got) != "[user]\n\tname = config\n" {
		t.Errorf("the config changed: %q, %v", got, err)
	}
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	symlink(t, "other", link)
	_, err := confineAndRun(t, w, work, "true")
	requirePolicyRefusal(t, err)
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	symlink(t, "config", link)
	if out, err := confineAndRun(t, w, work, "git config --global user.name"); err != nil || out != "config\n" {
		t.Errorf("after the link was put back: %v\n%s", err, out)
	}
}
