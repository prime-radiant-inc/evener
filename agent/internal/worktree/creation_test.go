package worktree

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/testfs"
)

func creationIndex(t *testing.T, setting string, mode sandbox.Mode) (Index, *execenv.LocalExecutionEnvironment) {
	t.Helper()
	root := testfs.CanonicalTempDir(t)
	testfs.WriteFile(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/main\n")
	project := identifier.Project{ID: "project", CanonicalPath: root}
	records := filepath.Join(testfs.CanonicalTempDir(t), "worktrees")
	control := execenv.NewLocalExecutionEnvironment(root)
	t.Cleanup(control.Cleanup)
	if mode != sandbox.ModeOff {
		policy, err := sandbox.Resolve(sandbox.SandboxPolicy{Mode: mode}, sandbox.HostFacts{
			OS: "linux", Home: t.TempDir(), BwrapPath: "/usr/bin/bwrap", BwrapCapable: true, OverlaySupported: true,
		}, root)
		if err != nil {
			t.Fatal(err)
		}
		control.Sandbox = &policy
		if err := control.UseControlPolicy(root); err != nil {
			t.Fatal(err)
		}
	}
	return ReadIndex(nil, records, project, setting), control
}

func TestPrepareCreationCheckoutEntries(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, existing, wantIgnore string }{
		{"missing directory", "", "*\n"},
		{"existing ignore", ".gitignore", "mine\n"},
		{"unrecorded file", "other/file", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owned, control := creationIndex(t, ".lanes", sandbox.ModeOff)
			if tc.existing != "" {
				testfs.WriteFile(t, filepath.Join(owned.CreateDir, tc.existing), "mine\n")
			}
			discard, err := owned.PrepareCreation(control, "topic/lane", EvCreate)
			if err != nil {
				t.Fatal(err)
			}
			discard()
			if info, err := os.Stat(filepath.Join(owned.CreateDir, "topic")); err != nil || !info.IsDir() {
				t.Fatalf("nested worktree parent: %v, %v", info, err)
			}
			got, err := os.ReadFile(filepath.Join(owned.CreateDir, ".gitignore"))
			if tc.wantIgnore == "" {
				if !os.IsNotExist(err) {
					t.Fatalf("unrecorded file hidden: ignore=%q err=%v", got, err)
				}
			} else if err != nil || string(got) != tc.wantIgnore {
				t.Fatalf("ignore=%q err=%v, want %q", got, err, tc.wantIgnore)
			}
		})
	}
}

func TestPrepareCreationRefusesCheckoutLink(t *testing.T) {
	t.Parallel()
	owned, control := creationIndex(t, ".lanes", sandbox.ModeOff)
	target := t.TempDir()
	if err := os.Symlink(target, owned.CreateDir); err != nil {
		t.Fatal(err)
	}
	if _, err := owned.PrepareCreation(control, "topic/lane", EvCreate); err == nil {
		t.Fatal("accepted a link in the checkout")
	}
	if got, err := os.Readlink(owned.CreateDir); err != nil || got != target {
		t.Fatalf("original link=%q err=%v, want %q", got, err, target)
	}
	if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
		t.Fatalf("link target: %v, %v", entries, err)
	}
}

func TestPrepareCreationExternalGrantAndDiscard(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name             string
		exists, populate bool
	}{
		{name: "new"},
		{name: "existing", exists: true},
		{name: "populated after preparation", populate: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owned, control := creationIndex(t, "", sandbox.ModeWorkspaceWrite)
			lane := filepath.Join(owned.CreateDir, "topic", "lane")
			if tc.exists {
				if err := os.MkdirAll(lane, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			before := len(control.Sandbox.Spawned.WriteRoots)
			discard, err := owned.PrepareCreation(control, "topic/lane", EvDelegateCreate)
			if err != nil {
				t.Fatal(err)
			}
			if roots := control.Sandbox.Spawned.WriteRoots; len(roots) != before+1 || !slices.Contains(roots, lane) {
				t.Fatalf("git write roots: %v, want only %s added", roots, lane)
			}
			var denied *sandbox.DeniedError
			if err := control.WriteFileRaw(filepath.Join(owned.CreateDir, "topic", "sibling"), nil, 0o644); !errors.As(err, &denied) {
				t.Fatalf("sibling write: %v, want denial", err)
			}
			if tc.populate {
				if err := control.WriteFileRaw(filepath.Join(lane, "work"), []byte("mine"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			discard()
			entries, err := os.ReadDir(lane)
			switch {
			case tc.exists:
				if err != nil || len(entries) != 0 {
					t.Fatalf("existing lane after discard: %v, %v", entries, err)
				}
			case tc.populate:
				if err != nil || len(entries) != 1 || entries[0].Name() != "work" {
					t.Fatalf("populated lane after discard: %v, %v", entries, err)
				}
			default:
				if !os.IsNotExist(err) {
					t.Fatalf("new lane after discard: %v, %v", entries, err)
				}
			}
		})
	}
}

func TestPrepareCreationHonorsReadOnlyControl(t *testing.T) {
	t.Parallel()
	checkout, control := creationIndex(t, ".lanes", sandbox.ModeReadOnly)
	var denied *sandbox.DeniedError
	if _, err := checkout.PrepareCreation(control, "lane", EvCreate); !errors.As(err, &denied) {
		t.Fatalf("ignore write: %v, want denial", err)
	}
	external, control := creationIndex(t, "", sandbox.ModeReadOnly)
	if _, err := external.PrepareCreation(control, "lane", EvCreate); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(external.CreateDir, "lane")); !os.IsNotExist(err) {
		t.Fatalf("read-only preparation made a lane: %v", err)
	}
}

func TestPrepareCreationFailedGrantDiscardsLane(t *testing.T) {
	t.Parallel()
	owned, control := creationIndex(t, "", sandbox.ModeOff)
	// A policy without its original resolution inputs cannot grant another root.
	control.Sandbox = &sandbox.ResolvedPolicy{Mode: sandbox.ModeWorkspaceWrite}
	var refusal *sandbox.RefusalError
	if _, err := owned.PrepareCreation(control, "lane", EvCreate); !errors.As(err, &refusal) {
		t.Fatalf("grant: %v, want refusal", err)
	}
	if _, err := os.Lstat(filepath.Join(owned.CreateDir, "lane")); !os.IsNotExist(err) {
		t.Fatalf("failed grant left a lane: %v", err)
	}
}
