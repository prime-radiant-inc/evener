//go:build linux || darwin

package sandbox

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Every file git reads configuration from through a config that is a link, or
// through an include below the home directory, is protected where a write root
// holds it: at its spelling and where it leads.
func TestConfigIncludesAreProtectedThroughLinks(t *testing.T) {
	requireGit(t)
	for name, tc := range map[string]struct {
		setup func(t *testing.T, cwd, outside string)
		want  []string // relative to the workspace
	}{
		"a linked config": {func(t *testing.T, cwd, outside string) {
			linkConfig(t, cwd, filepath.Join(outside, "shared.cfg"), filepath.Join(cwd, "included.cfg"))
		}, []string{"included.cfg"}},
		"a linked config's relative include": {func(t *testing.T, cwd, outside string) {
			linkConfig(t, cwd, filepath.Join(outside, "shared.cfg"), "../included.cfg")
		}, []string{"included.cfg"}},
		"a linked config inside the workspace": {func(t *testing.T, cwd, _ string) {
			linkConfig(t, cwd, filepath.Join(cwd, "shared.cfg"), "../included.cfg")
		}, []string{"shared.cfg", "included.cfg"}},
		"a linked include outside": {func(t *testing.T, cwd, outside string) {
			writeInclude(t, filepath.Join(outside, "real.cfg"), filepath.Join(cwd, "included.cfg"))
			symlink(t, filepath.Join(outside, "real.cfg"), filepath.Join(outside, "link.cfg"))
			writeInclude(t, filepath.Join(cwd, ".git", "config"), filepath.Join(outside, "link.cfg"))
		}, []string{"included.cfg"}},
		"an include outside that leads inside": {func(t *testing.T, cwd, outside string) {
			symlink(t, filepath.Join(cwd, "included.cfg"), filepath.Join(outside, "link.cfg"))
			writeInclude(t, filepath.Join(cwd, ".git", "config"), filepath.Join(outside, "link.cfg"))
		}, []string{"included.cfg"}},
		"a link between an include and its file": {func(t *testing.T, cwd, outside string) {
			symlink(t, filepath.Join(outside, "real.cfg"), filepath.Join(cwd, "between.cfg"))
			symlink(t, filepath.Join(cwd, "between.cfg"), filepath.Join(outside, "link.cfg"))
			writeInclude(t, filepath.Join(cwd, ".git", "config"), filepath.Join(outside, "link.cfg"))
		}, []string{"between.cfg"}},
		"an include linked within the workspace": {func(t *testing.T, cwd, _ string) {
			symlink(t, "real.cfg", filepath.Join(cwd, "link.cfg"))
			writeInclude(t, filepath.Join(cwd, ".git", "config"), "../link.cfg")
		}, []string{"link.cfg", "real.cfg"}},
		"an include above a linked folder": {func(t *testing.T, cwd, outside string) {
			if err := os.Mkdir(filepath.Join(cwd, "sub"), 0o755); err != nil {
				t.Fatal(err)
			}
			symlink(t, filepath.Join(cwd, "sub"), filepath.Join(outside, "to-sub"))
			writeInclude(t, filepath.Join(cwd, ".git", "config"), outside+"/to-sub/../included.cfg")
		}, []string{"included.cfg"}},
		"a home include": {func(t *testing.T, cwd, _ string) {
			t.Setenv("HOME", filepath.Dir(cwd))
			writeInclude(t, filepath.Join(cwd, ".git", "config"), "~/"+filepath.Base(cwd)+"/included.cfg")
		}, []string{"included.cfg"}},
		"a parent directory link outside the workspace": {func(t *testing.T, cwd, outside string) {
			alias := filepath.Join(outside, "parent")
			symlink(t, filepath.Dir(cwd), alias)
			writeInclude(t, filepath.Join(cwd, ".git", "config"), filepath.Join(alias, filepath.Base(cwd), "included.cfg"))
		}, []string{"included.cfg"}},
	} {
		t.Run(name, func(t *testing.T) {
			cwd, outside := materializeWorkspace(t, MainCheckout), clean(t.TempDir())
			tc.setup(t, cwd, outside)
			forEachSystem(t, HostFacts{Home: clean(t.TempDir())}, func(t *testing.T, facts HostFacts) {
				for _, mode := range []Mode{ModeRestricted, ModeWorkspaceWrite} {
					rp, err := Resolve(SandboxPolicy{Mode: mode}, facts, cwd)
					if err != nil {
						t.Fatalf("Resolve %v: %v", mode, err)
					}
					for _, rel := range tc.want {
						if p := filepath.Join(cwd, rel); !slices.Contains(rp.Git.ProtectedPaths, p) {
							t.Errorf("%v: %s is not protected: %v", mode, p, rp.Git.ProtectedPaths)
						}
					}
					if name == "a parent directory link outside the workspace" {
						alias := filepath.Join(outside, "parent")
						if slices.Contains(rp.Git.ProtectedPaths, alias) {
							t.Errorf("%v: parent symlink %s was added to ProtectedPaths: %v", mode, alias, rp.Git.ProtectedPaths)
						}
						if facts.OS == "darwin" {
							text, params := SeatbeltPolicy(rp, SessionDirs{}, nil)
							if writeDenied(text, params, alias) {
								t.Errorf("%v: Seatbelt write-denied parent symlink %s", mode, alias)
							}
						}
					}
				}
			})
		})
	}
}

// An include symlink inside an extra writable root is protected alongside its
// target file, while a symlinked parent directory outside every writable root
// stays unprotected.
func TestIncludeSymlinkInExtraWritableRootIsProtected(t *testing.T) {
	requireGit(t)
	cwd, extra, outside := materializeWorkspace(t, MainCheckout), clean(t.TempDir()), clean(t.TempDir())
	link := filepath.Join(extra, "link.cfg")
	target := filepath.Join(outside, "real.cfg")
	appendFile(t, target, "[user]\n\tname = one\n")
	symlink(t, target, link)
	writeInclude(t, filepath.Join(cwd, ".git", "config"), link)
	forEachSystem(t, HostFacts{Home: clean(t.TempDir())}, func(t *testing.T, facts HostFacts) {
		for _, mode := range []Mode{ModeRestricted, ModeWorkspaceWrite} {
			rp, err := Resolve(SandboxPolicy{Mode: mode, ExtraWritableRoots: []string{extra}}, facts, cwd)
			if err != nil {
				t.Fatalf("Resolve %v: %v", mode, err)
			}
			for _, p := range []string{link, target} {
				if !slices.Contains(rp.Git.ProtectedPaths, p) {
					t.Errorf("%v: %s is not protected: %v", mode, p, rp.Git.ProtectedPaths)
				}
			}
			if facts.OS == "darwin" {
				text, params := SeatbeltPolicy(rp, SessionDirs{}, nil)
				for _, p := range []string{link, target} {
					if !writeDenied(text, params, p) {
						t.Errorf("%v: Seatbelt did not write-deny %s", mode, p)
					}
				}
			}
		}
	})
}

// A linked config larger than the reader's bound is not read.
func TestALinkedConfigIsReadWithinItsBound(t *testing.T) {
	requireGit(t)
	cwd, outside := materializeWorkspace(t, MainCheckout), clean(t.TempDir())
	shared := filepath.Join(outside, "shared.cfg")
	linkConfig(t, cwd, shared, "../included.cfg")
	appendFile(t, shared, strings.Repeat("# pad\n", gitConfigMaxBytes/6+1))
	if l := classify(t, cwd); slices.Contains(l.ProtectedPaths, filepath.Join(cwd, "included.cfg")) {
		t.Errorf("a config over %d bytes was read: %v", gitConfigMaxBytes, l.ProtectedPaths)
	}
}

// linkConfig moves the workspace's git config to shared, including include, and
// leaves a link to it.
func linkConfig(t *testing.T, cwd, shared, include string) {
	t.Helper()
	config := filepath.Join(cwd, ".git", "config")
	writeInclude(t, config, include)
	if err := os.Rename(config, shared); err != nil {
		t.Fatal(err)
	}
	symlink(t, shared, config)
}

// writeInclude adds an include of path to the git config file.
func writeInclude(t *testing.T, file, path string) {
	t.Helper()
	appendFile(t, file, "[include]\n\tpath = "+path+"\n")
}

// A .git that is a link to a pointer file is read as git reads it, and the pointer
// file is protected in its place.
func TestALinkedGitPointerFileIsFollowed(t *testing.T) {
	requireGit(t)
	cwd := materializeWorkspace(t, LinkedWorktree)
	pointer := filepath.Join(cwd, "pointer")
	if err := os.Rename(filepath.Join(cwd, ".git"), pointer); err != nil {
		t.Fatal(err)
	}
	symlink(t, "pointer", filepath.Join(cwd, ".git"))
	l := classify(t, cwd)
	if l.Kind != LinkedWorktree || l.OutsideRefused {
		t.Errorf("classified as %v with outside grants refused %v, want %v and false", l.Kind, l.OutsideRefused, LinkedWorktree)
	}
	for _, p := range []string{filepath.Join(cwd, ".git"), pointer} {
		if !slices.Contains(l.ProtectedPaths, p) {
			t.Errorf("%s is not protected: %v", p, l.ProtectedPaths)
		}
	}
	forEachSystem(t, HostFacts{Home: clean(t.TempDir())}, func(t *testing.T, facts HostFacts) {
		if _, err := Resolve(SandboxPolicy{Mode: ModeReadOnly}, facts, cwd); err != nil {
			t.Errorf("read-only: %v", err)
		}
	})
}

// A config include naming a FIFO or a device is not read, so classification
// neither blocks nor reads without bound.
func TestClassifyDoesNotReadAnIncludeThatIsAFIFOOrDevice(t *testing.T) {
	requireGit(t)
	cwd := materializeWorkspace(t, MainCheckout)
	fifo := filepath.Join(cwd, "fifo")
	if err := unix.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	fifoLink, deviceLink := filepath.Join(cwd, "fifo-link"), filepath.Join(cwd, "device-link")
	symlink(t, fifo, fifoLink)
	symlink(t, "/dev/zero", deviceLink)
	// Written directly: git itself would block reading the FIFO include.
	config := filepath.Join(cwd, ".git", "config")
	f, err := os.OpenFile(config, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("[include]\n\tpath = " + fifo + "\n\tpath = /dev/zero\n\tpath = " + fifoLink + "\n\tpath = " + deviceLink + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := ClassifyWorkspace(cwd, nil)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ClassifyWorkspace: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("classification blocked on a FIFO or device include")
	}
}
