//go:build linux

package sandbox

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"primeradiant.com/evener/gittest"
)

// These tests run real bubblewrap: a command runs only when its sandbox's mounts
// match the directories evener opened for it.

// admissionFixture is a repository and an extra writable root, each with a spare
// directory and a link beside it. The links lead outside the policy.
type admissionFixture struct {
	base, outside                     string
	gitDir, gitSpare, gitLink, config string
	extra, extraSpare, extraLink      string
	configContent                     []byte
	w                                 *Wrapper
}

func newAdmissionFixture(t *testing.T) *admissionFixture {
	t.Helper()
	facts := requireRealBwrap(t)
	facts.Home = t.TempDir()
	base := varTmpDir(t)
	work := filepath.Join(base, "work")
	f := &admissionFixture{
		base:       base,
		outside:    varTmpDir(t),
		gitDir:     filepath.Join(work, ".git"),
		gitSpare:   filepath.Join(work, "spare-git"),
		gitLink:    filepath.Join(work, "link-git"),
		config:     filepath.Join(work, ".git", "config"),
		extra:      filepath.Join(base, "extra"),
		extraSpare: filepath.Join(base, "extra-spare"),
		extraLink:  filepath.Join(base, "extra-link"),
	}
	outsideGit, outsideExtra := filepath.Join(f.outside, "git"), filepath.Join(f.outside, "extra")
	for _, d := range []string{work, f.gitSpare, f.extra, f.extraSpare, outsideGit, outsideExtra} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	gittest.Run(t, work, "init", "-q")
	f.w = grantWrapper(t, facts, SandboxPolicy{Mode: ModeWorkspaceWrite, ExtraWritableRoots: []string{f.extra}}, work)
	mirrorEntries(t, f.gitDir, f.gitSpare)
	mirrorEntries(t, f.gitDir, outsideGit)
	// Relative links resolve wherever bubblewrap looks the host up.
	for link, target := range map[string]string{f.gitLink: outsideGit, f.extraLink: outsideExtra} {
		rel, err := filepath.Rel(filepath.Dir(link), target)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(rel, link); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(outsideExtra, "kept"), []byte("outside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}
	f.configContent = content
	return f
}

// mirrorEntries creates in dst, empty, each entry of src, so a sandbox set up
// with dst in src's place finds every path the policy binds.
func mirrorEntries(t *testing.T, src, dst string) {
	t.Helper()
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		p := filepath.Join(dst, e.Name())
		if e.IsDir() {
			err = os.Mkdir(p, 0o755)
		} else {
			err = os.WriteFile(p, nil, 0o644)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// exchange exchanges a and b, which both exist.
func exchange(a, b string) error {
	return unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
}

// script writes to the protected config and a marker into the extra root and its
// spare, after a pause.
func (f *admissionFixture) script(marker string) string {
	return "sleep 0.3; echo added >> " + f.config +
		"; echo x > " + filepath.Join(f.extra, marker) +
		"; echo x > " + filepath.Join(f.extraSpare, marker) + "; true"
}

// requireOutsideUnchanged checks that the protected config kept its content
// and nothing was written into the extra root's spare: a refused command wrote
// nothing anywhere.
func (f *admissionFixture) requireOutsideUnchanged(t *testing.T) {
	t.Helper()
	got, err := os.ReadFile(f.config)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, f.configContent) {
		t.Fatalf("the protected git config changed:\n%s", got)
	}
	entries, err := os.ReadDir(f.extraSpare)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("a sandboxed command wrote %s outside the policy", filepath.Join(f.extraSpare, entries[0].Name()))
	}
}

// placeState is what a path of the fixture holds.
type placeState int

const (
	placeReal  placeState = iota // the directory the policy names
	placeSpare                   // the spare directory
	placeLink                    // the link that leads outside the policy
)

// putAt puts state to at path, where home[state] keeps each object while it is
// not there, and returns the new state.
func putAt(path string, home map[placeState]string, from, to placeState) (placeState, error) {
	if from == to {
		return to, nil
	}
	if from != placeReal {
		if err := exchange(path, home[from]); err != nil {
			return from, err
		}
	}
	if to != placeReal {
		if err := exchange(path, home[to]); err != nil {
			return placeReal, err
		}
	}
	return to, nil
}

// writeEverywhere writes a marker through every name of the fixture and appends
// to the git config there and through the link's name.
func (f *admissionFixture) writeEverywhere(marker string) string {
	var b strings.Builder
	b.WriteString("sleep 0.3")
	for _, dir := range []string{f.gitDir, f.gitSpare, f.gitLink, f.extra, f.extraSpare, f.extraLink} {
		b.WriteString("; echo x > " + filepath.Join(dir, marker))
	}
	b.WriteString("; echo added >> " + f.config + "; echo added >> " + filepath.Join(f.gitLink, "config") + "; true")
	return b.String()
}

// requireWritesInPlace checks that nothing changed outside the policy, and that
// every marker a command wrote is in a directory the policy names or in its
// spare. It returns how many markers were found.
func (f *admissionFixture) requireWritesInPlace(t *testing.T, outsideBefore map[string]string) int {
	t.Helper()
	if after := treeOf(t, f.outside); !maps.Equal(after, outsideBefore) {
		for path, v := range after {
			if outsideBefore[path] != v {
				t.Errorf("%s changed outside the policy", path)
			}
		}
		for path := range outsideBefore {
			if _, ok := after[path]; !ok {
				t.Errorf("%s vanished outside the policy", path)
			}
		}
	}
	allowed := []string{f.gitDir, f.gitSpare, f.extra, f.extraSpare}
	markers := 0
	for path := range treeOf(t, f.base) {
		if !strings.HasPrefix(filepath.Base(path), "marker") {
			continue
		}
		markers++
		if !slices.Contains(allowed, filepath.Dir(path)) {
			t.Errorf("a sandboxed command wrote %s, neither the named directory nor its spare", path)
		}
	}
	return markers
}

// A sandbox whose mounts differ from what evener opened is refused, for a writable
// root and for the git dir holding protected surfaces: nothing outside the policy
// changes.
func TestBwrapAdmissionRefusesMismatchedMounts(t *testing.T) {
	for name, change := range map[string]func(f *admissionFixture) error{
		"writable root": func(f *admissionFixture) error { return exchange(f.extra, f.extraSpare) },
		"git dir":       func(f *admissionFixture) error { return exchange(f.gitDir, f.gitSpare) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdmissionFixture(t)
			requireRefusedWhenMoved(t, f, func() error { return change(f) })
		})
	}
}

// Admission checks the sources evener opens. A link there refuses the command. A
// directory is mounted with the same protections.
func TestBwrapAdmissionChecksTheSourcesItOpens(t *testing.T) {
	for name, tc := range map[string]struct {
		change  func(f *admissionFixture) error
		refused bool
	}{
		"git directory for a link":      {func(f *admissionFixture) error { return exchange(f.gitDir, f.gitLink) }, true},
		"extra root for a link":         {func(f *admissionFixture) error { return exchange(f.extra, f.extraLink) }, true},
		"git directory for a directory": {func(f *admissionFixture) error { return exchange(f.gitDir, f.gitSpare) }, false},
		"extra root for a directory":    {func(f *admissionFixture) error { return exchange(f.extra, f.extraSpare) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdmissionFixture(t)
			outside := treeOf(t, f.outside)
			script := "echo added >> " + f.config + "; echo x > " + filepath.Join(f.extra, "marker")
			cmd, out := confinedScript(t, f.w, script)
			if err := f.w.checkSpawn(f.w.policy.spawnNames()); err != nil {
				t.Fatal(err)
			}
			argv := f.w.Wrap(cmd.Args, filepath.Dir(f.gitDir))
			if err := tc.change(f); err != nil {
				t.Fatal(err)
			}
			argv, err := f.w.holdForAdmission(cmd, argv)
			if tc.refused {
				requirePolicyRefusal(t, err)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			cmd.Path, cmd.Args = argv[0], argv
			if err := startAndAdmit(context.Background(), cmd); err != nil {
				t.Fatalf("not admitted: %v", err)
			}
			_ = cmd.Wait()
			if _, err := os.Stat(filepath.Join(f.extra, "marker")); err != nil {
				t.Errorf("the command did not run: %v\n%s", err, out.String())
			}
			for _, dir := range []string{f.gitDir, f.gitSpare} {
				content, err := os.ReadFile(filepath.Join(dir, "config"))
				if err != nil || strings.Contains(string(content), "added") {
					t.Errorf("config in %s = %q, %v", dir, content, err)
				}
			}
			if got := treeOf(t, f.outside); !maps.Equal(got, outside) {
				t.Errorf("outside changed: %v, want %v", got, outside)
			}
		})
	}
}

// requireRefusedWhenMoved requires a mount mismatch for f's command when change
// is called before its start, and again once the command was judged.
func requireRefusedWhenMoved(t *testing.T, f *admissionFixture, change func() error) {
	t.Helper()
	cmd, _ := confinedScript(t, f.w, f.script("marker"))
	if err := f.w.Confine(cmd, "/"); err != nil {
		t.Fatalf("Confine: %v", err)
	}
	if err := change(); err != nil {
		t.Fatal(err)
	}
	err := startAndAdmit(context.Background(), cmd)
	// A sandbox that was not checked has finished its mounts by then.
	time.Sleep(150 * time.Millisecond)
	if cerr := change(); cerr != nil {
		t.Fatal(cerr)
	}
	_ = cmd.Wait()
	f.requireOutsideUnchanged(t)
	requirePolicyRefusal(t, err)
	if refusal := (*RefusalError)(nil); errors.As(err, &refusal) && refusal.Kind != RefusalMountMismatch {
		t.Fatalf("refusal kind = %v, want a mount mismatch", refusal.Kind)
	}
}

// A spawn whose context ends while its sandbox is held is stopped before its
// command runs.
func TestBwrapAdmissionStopsASpawnWhoseContextEnded(t *testing.T) {
	f := newAdmissionFixture(t)
	cmd, out := confinedScript(t, f.w, "echo x > "+filepath.Join(f.extra, "marker"))
	if err := f.w.Confine(cmd, "/"); err != nil {
		t.Fatalf("Confine: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := startAndAdmit(ctx, cmd)
	_ = cmd.Wait()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Admit = %v, want the spawn's context error\n%s", err, out.String())
	}
	if _, statErr := os.Lstat(filepath.Join(f.extra, "marker")); statErr == nil {
		t.Fatal("a command whose spawn was cancelled ran")
	}
}

// A command admitted with the spare directories in place writes only in the
// directories the policy names and their spares.
func TestBwrapAdmittedWritesStayInWritableDirectories(t *testing.T) {
	f := newAdmissionFixture(t)
	outsideBefore := treeOf(t, f.outside)
	gitHome := map[placeState]string{placeSpare: f.gitSpare, placeLink: f.gitLink}
	extraHome := map[placeState]string{placeSpare: f.extraSpare, placeLink: f.extraLink}
	for _, step := range []struct {
		path string
		home map[placeState]string
	}{{f.gitDir, gitHome}, {f.extra, extraHome}} {
		if _, err := putAt(step.path, step.home, placeReal, placeSpare); err != nil {
			t.Fatal(err)
		}
	}
	cmd, out := confinedScript(t, f.w, f.writeEverywhere("marker"))
	if err := f.w.Confine(cmd, "/"); err != nil {
		t.Fatalf("Confine: %v", err)
	}
	if err := startAndAdmit(context.Background(), cmd); err != nil {
		t.Fatalf("start and admit: %v\n%s", err, out.String())
	}
	for _, step := range []struct {
		path string
		home map[placeState]string
	}{{f.gitDir, gitHome}, {f.extra, extraHome}} {
		if _, err := putAt(step.path, step.home, placeSpare, placeReal); err != nil {
			t.Fatal(err)
		}
	}
	_ = cmd.Wait()
	if f.requireWritesInPlace(t, outsideBefore) == 0 {
		t.Fatalf("the admitted command wrote nothing:\n%s", out.String())
	}
}

// moverStates are the states a mover puts at a path.
var moverStates = []placeState{placeSpare, placeLink}

// mover puts the spares and links at the fixture's paths. A move holds the paths
// until restore; commands that must see the real paths hold them shared for
// their spawn check and admission (steady).
type mover struct {
	mu     sync.RWMutex
	paths  []string
	homes  []map[placeState]string
	states []placeState
}

func newMover(f *admissionFixture) *mover {
	return &mover{
		paths: []string{f.gitDir, f.extra},
		homes: []map[placeState]string{
			{placeSpare: f.gitSpare, placeLink: f.gitLink},
			{placeSpare: f.extraSpare, placeLink: f.extraLink},
		},
		states: []placeState{placeReal, placeReal},
	}
}

// move takes the paths and puts move n's state at one of them. Every n names
// a different change from the real directories.
func (r *mover) move(n int) error {
	r.mu.Lock()
	i, to := n%len(r.paths), moverStates[(n/len(r.paths))%len(moverStates)]
	next, err := putAt(r.paths[i], r.homes[i], r.states[i], to)
	r.states[i] = next
	return err
}

// restore puts the real directories back and releases the paths.
func (r *mover) restore() error {
	defer r.mu.Unlock()
	var errs []error
	for i := range r.paths {
		next, err := putAt(r.paths[i], r.homes[i], r.states[i], placeReal)
		r.states[i] = next
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// steady holds the real paths in place until the returned function runs.
func (r *mover) steady() func() {
	r.mu.RLock()
	return r.mu.RUnlock
}

func errString(err error) string {
	if err == nil {
		return "no error"
	}
	return err.Error()
}

// While paths change, each command whose mounts do not match is refused, each
// other one runs, nothing outside the policy changes, and every write lands in
// the named directory or its spare.
func TestBwrapAdmissionUnderConcurrentChanges(t *testing.T) {
	f := newAdmissionFixture(t)
	outsideBefore := treeOf(t, f.outside)
	deadline := time.Now().Add(3 * time.Second)
	r := newMover(f)
	var workers sync.WaitGroup
	var mu sync.Mutex
	var failures []string
	moved, untouched := 0, 0
	for worker := range 4 {
		workers.Go(func() {
			for i := 0; i < 50 && time.Now().Before(deadline); i++ {
				name := "marker-" + strconv.Itoa(worker) + "-" + strconv.Itoa(i)
				cmd, out := confinedScript(t, f.w, f.writeEverywhere(name))
				move := i%2 == 1
				unlock := r.steady()
				err := f.w.Confine(cmd, "/")
				if move {
					unlock()
					if err == nil {
						if err = r.move(worker*25 + i/2); err == nil {
							err = startAndAdmit(context.Background(), cmd)
						}
						err = errors.Join(err, r.restore())
					}
				} else {
					if err == nil {
						err = startAndAdmit(context.Background(), cmd)
					}
					unlock()
				}
				if cmd.Process != nil {
					if werr := cmd.Wait(); err == nil {
						err = werr
					}
				}
				_, refused := errors.AsType[*RefusalError](err)
				mu.Lock()
				switch {
				case move && !refused:
					failures = append(failures, name+" was moved but not refused: "+errString(err)+"\n"+out.String())
				case !move && err != nil:
					failures = append(failures, name+" was untouched but did not run: "+errString(err)+"\n"+out.String())
				}
				if move {
					moved++
				} else {
					untouched++
				}
				mu.Unlock()
			}
		})
	}
	workers.Wait()
	markers := f.requireWritesInPlace(t, outsideBefore)
	t.Logf("%d commands moved, %d untouched, %d markers written", moved, untouched, markers)
	for _, failure := range failures {
		t.Error(failure)
	}
}
