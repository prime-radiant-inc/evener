package jobview

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/identifier"
)

const outputTestProject = "current-0000000001"

func TestOpenJobOutputFileRefusesNonRegularLeaf(t *testing.T) {
	for _, replacement := range []string{"symlink", "fifo"} {
		t.Run(replacement, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "output.log")
			switch replacement {
			case "symlink":
				target := filepath.Join(dir, "target.log")
				if err := os.WriteFile(target, []byte("must not read\n"), 0o600); err != nil {
					t.Fatalf("write symlink target: %v", err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Skipf("symlinks unavailable: %v", err)
				}
			case "fifo":
				if _, err := exec.LookPath("mkfifo"); err != nil {
					t.Skip("mkfifo unavailable")
				}
				if out, err := exec.Command("mkfifo", path).CombinedOutput(); err != nil {
					t.Skipf("mkfifo unavailable: %v (%s)", err, out)
				}
			}

			type result struct {
				f   *os.File
				err error
			}
			done := make(chan result, 1)
			go func() {
				f, err := openJobOutputFile(path)
				done <- result{f: f, err: err}
			}()
			select {
			case got := <-done:
				if got.err == nil {
					if got.f != nil {
						_ = got.f.Close()
					}
					t.Fatal("openJobOutputFile accepted a non-regular leaf")
				}
			case <-time.After(3 * time.Second):
				if replacement == "fifo" {
					unblock, err := os.OpenFile(path, os.O_RDWR, 0)
					if err == nil {
						_ = unblock.Close()
					}
				}
				t.Fatal("openJobOutputFile blocked on a FIFO")
			}
		})
	}
}

func checkSymlinkedOutputDir(t *testing.T, link, target, relativeOutput string) {
	t.Helper()
	attackerPath := filepath.Join(target, relativeOutput)
	if err := os.MkdirAll(filepath.Dir(attackerPath), 0o700); err != nil {
		t.Fatalf("create attacker tree: %v", err)
	}
	if err := os.WriteFile(attackerPath, []byte("must not read\n"), 0o600); err != nil {
		t.Fatalf("write attacker output: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	path := filepath.Join(link, relativeOutput)
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("output must be reachable through the symlink: %v", err)
	}
	f, err := openJobOutputFile(path)
	if f != nil {
		_ = f.Close()
	}
	if err == nil || f != nil {
		t.Fatalf("openJobOutputFile(%q) = %v, %v, want symlink refusal", path, f, err)
	}
}

func TestOpenJobOutputFileRefusesSymlinkedIntermediateDir(t *testing.T) {
	sessions := filepath.Join(t.TempDir(), "evener", "projects", "deadbeef", "sessions")
	checkSymlinkedOutputDir(t, sessions, filepath.Join(t.TempDir(), "sessions"), filepath.Join("owner", "jobs", "output.log"))
}

func TestOpenJobOutputFileOpensLegacyNamedBucket(t *testing.T) {
	stateHome := t.TempDir()
	path := filepath.Join(stateHome, "evener", "projects", "deadbeef", "sessions", "owner", "jobs", "output.log")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("create legacy bucket tree: %v", err)
	}
	if err := os.WriteFile(path, []byte("legacy bucket output\n"), 0o600); err != nil {
		t.Fatalf("write output: %v", err)
	}

	f, err := openJobOutputFile(path)
	if err != nil {
		t.Fatalf("openJobOutputFile: %v", err)
	}
	defer func() { _ = f.Close() }()
	got, err := io.ReadAll(f)
	if err != nil {
		t.Fatalf("read output: %v", err)
	}
	if string(got) != "legacy bucket output\n" {
		t.Fatalf("content = %q, want legacy bucket output", got)
	}
}

func TestOpenJobOutputFileRefusesRegularReplacementDuringOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "output.log")
	if err := os.WriteFile(path, []byte("original\n"), 0o600); err != nil {
		t.Fatalf("write original: %v", err)
	}

	originalLstat := lstatJobOutputFile
	t.Cleanup(func() { lstatJobOutputFile = originalLstat })
	lstatJobOutputFile = func(name string) (os.FileInfo, error) {
		info, err := originalLstat(name)
		if err != nil || name != path {
			return info, err
		}
		replacement := path + ".replacement"
		if err := os.WriteFile(replacement, []byte("replacement\n"), 0o600); err != nil {
			return nil, err
		}
		if err := os.Rename(replacement, path); err != nil {
			return nil, err
		}
		return info, nil
	}

	f, err := openJobOutputFile(path)
	if f != nil {
		_ = f.Close()
	}
	if err == nil {
		t.Fatal("openJobOutputFile accepted a regular replacement between Lstat and open")
	}
}

func TestReadLocalJobOutputSnapshotsRetryWithFreshDescriptor(t *testing.T) {
	for _, api := range []string{"snapshot", "window"} {
		t.Run(api, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "output.log")
			output, err := jobstore.CreateOutputNoSync(path, 4)
			if err != nil {
				t.Fatalf("create output: %v", err)
			}
			t.Cleanup(func() { _ = output.Close() })
			if _, err := output.Append([]byte("AAAA")); err != nil {
				t.Fatalf("append original: %v", err)
			}
			stale, err := os.Open(path)
			if err != nil {
				t.Fatalf("open pre-prune output: %v", err)
			}
			// Five bytes take the file past twice the cap, so this append
			// compacts and replaces the file the stale descriptor holds.
			if _, err := output.Append([]byte("BBBBB")); err != nil {
				_ = stale.Close()
				t.Fatalf("append replacement: %v", err)
			}

			originalOpen := openJobOutputFile
			t.Cleanup(func() { openJobOutputFile = originalOpen })
			opens := 0
			openJobOutputFile = func(name string) (*os.File, error) {
				opens++
				if opens == 1 {
					return stale, nil
				}
				return originalOpen(name)
			}

			var content []byte
			switch api {
			case "snapshot":
				got, err := ReadClosedOutput(path, nil, 4, false)
				if err != nil {
					t.Fatalf("readLocalJobOutputSnapshot: %v", err)
				}
				content = got.Content
			case "window":
				got, err := ReadOutputWindow(path, output.RetainedStart(), 4)
				if err != nil {
					t.Fatalf("readLocalJobOutputWindowSnapshot: %v", err)
				}
				content = got.Content
			}
			if opens != 2 || string(content) != "BBBB" {
				t.Fatalf("opens=%d content=%q, want two opens and post-prune bytes", opens, content)
			}
		})
	}
}

// TestJobOutputOpenRootAnchorsAtProjects pins the descriptor-walk root for a
// job output path in the evener projects layout. The walk must be bounded to
// the projects directory that contains the path's bucket, not re-rooted at the
// state home: the state home's evener/ and evener/projects/ prefixes and the
// bucket are already validated by the locate step (validateLayoutPrefix), so
// rooting the walk above projects/ only walks ancestors the read does not need.
func TestJobOutputOpenRootAnchorsAtProjects(t *testing.T) {
	t.Parallel()
	stateHome := t.TempDir()
	bucket := filepath.Join(stateHome, "evener", "projects", outputTestProject)
	owner := identifier.MustNewSessionID()
	jobID := identifier.MustNewJobID(owner)
	projectsDir := filepath.Join(stateHome, "evener", "projects")

	outputPath := filepath.Join(bucket, "sessions", owner, "jobs", jobID+".log")
	if got := jobOutputOpenRoot(outputPath); got != projectsDir {
		t.Fatalf("jobOutputOpenRoot = %q, want projects dir %q", got, projectsDir)
	}

	// A legacy-named bucket (not a valid project id) is anchored the same way,
	// never a deeper ancestor below projects/.
	legacyBucket := filepath.Join(stateHome, "evener", "projects", "deadbeef")
	legacyOutput := filepath.Join(legacyBucket, "sessions", owner, "jobs", jobID+".log")
	if got := jobOutputOpenRoot(legacyOutput); got != projectsDir {
		t.Fatalf("legacy jobOutputOpenRoot = %q, want projects dir %q", got, projectsDir)
	}

	// A path outside the layout has no walk root; the open falls back to the
	// no-follow leaf form.
	if got := jobOutputOpenRoot(filepath.Join(t.TempDir(), "output.log")); got != "" {
		t.Fatalf("non-layout jobOutputOpenRoot = %q, want empty", got)
	}
}

// TestOpenJobOutputFileRefusesSymlinkedProjectsRoot proves the projects-dir
// anchor is no-followed: a projects directory swapped for a symlink after the
// locate is refused at the root open (O_NOFOLLOW), not followed. Without the
// no-follow root open this path would resolve through the symlink and read the
// attacker tree's output.
func TestOpenJobOutputFileRefusesSymlinkedProjectsRoot(t *testing.T) {
	t.Parallel()
	projects := filepath.Join(t.TempDir(), "evener", "projects")
	checkSymlinkedOutputDir(t, projects, filepath.Join(t.TempDir(), "projects"), filepath.Join(outputTestProject, "sessions", "owner", "jobs", "output.log"))
}
