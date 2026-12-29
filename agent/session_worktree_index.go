package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/worktree"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
)

// managedWorktrees is one operation's view of the worktrees evener owns for a
// project. A worktree is evener's when a record names its path. The directory
// new worktrees are created in only classifies worktrees that have no record:
// those list reports as unmanaged and adopt can take over.
type managedWorktrees struct {
	recordsDir string // <state dir>/worktrees/<project id>, with its links resolved
	metaDir    string
	createDir  string
	inCheckout bool // createDir is inside the main checkout, where sandboxed commands write
	byName     map[string]worktree.Sidecar
	byPath     map[string]worktree.Sidecar // keyed by recordedPath
}

// worktreeCreationDir is the directory new worktrees of project are created
// in. By default that is <state root>/worktrees/<project id>; recordsRoot is
// <state dir>/worktrees, and a state dir outside the <state root>/projects/<name>
// layout keeps its worktrees under itself, so an isolated run stays isolated.
// setting is worktree_dir: absolute, it replaces <state root>/worktrees; relative,
// it names a directory inside the main checkout. A directory in there is spelled
// from the checkout's canonical path, however setting reaches it. A refused setting
// returns the default alongside the error, for the operations that only read.
func worktreeCreationDir(recordsRoot string, project identifier.Project, setting string) (string, error) {
	stateDir := filepath.Dir(recordsRoot)
	if userdirs.StateHomeForBucketDir(stateDir) != "" {
		stateDir = filepath.Dir(filepath.Dir(stateDir))
	}
	fallback := filepath.Join(stateDir, "worktrees", project.ID)
	switch {
	case setting == "":
		return fallback, nil
	case filepath.IsAbs(setting):
		dir := filepath.Join(setting, project.ID)
		for i := range dir {
			if dir[i] != filepath.Separator {
				continue
			}
			if prefix := worktree.CanonicalOrClean(dir[:i]); identifier.PathUnder(prefix, project.CanonicalPath) {
				return prefix + dir[i:], nil
			}
		}
		return dir, nil
	case strings.HasPrefix(setting, "~") || !filepath.IsLocal(setting) || filepath.Clean(setting) == ".":
		return fallback, fmt.Errorf("worktree_dir %q must be an absolute path or a directory inside the main checkout", setting)
	}
	return filepath.Join(project.CanonicalPath, setting), nil
}

// prepareCheckoutDir readies the creation directory, inside the main checkout at
// checkout, for a worktree at lanePath. A link on the way there would send these
// writes, and the worktree, wherever it points, so it refuses one.
//
// It hides the directory with a .gitignore of its own, which ignores itself too,
// so the project's .gitignore is never edited. That is written whenever it is
// missing, unless the directory holds anything but recorded worktrees: that is
// not evener's to hide. It writes through files, under the sandbox's authority.
func prepareCheckoutDir(files execenv.FileMutator, owned managedWorktrees, checkout, lanePath string) error {
	if err := symlinkErrorDeep(lanePath, checkout); err != nil {
		return err
	}
	if err := os.MkdirAll(owned.createDir, 0o755); err != nil {
		return err
	}
	ignore := filepath.Join(owned.createDir, ".gitignore")
	if _, err := os.Lstat(ignore); !os.IsNotExist(err) {
		return err
	}
	only, err := owned.holdsOnlyWorktrees(owned.createDir)
	if err != nil || !only {
		return err
	}
	return files.WriteFileRaw(ignore, []byte("*\n"), 0o644)
}

// requireCreateDirInReach refuses to create the creation directory anew while a
// record names a worktree in it: on a disk that is not mounted, the new directory
// would make that worktree look deleted (see laneOutOfReach).
func (m managedWorktrees) requireCreateDirInReach() error {
	if directoryExists(m.createDir) {
		return nil
	}
	for path := range m.byPath {
		if isUnderManagedDir(path, m.createDir) {
			return fmt.Errorf("worktree_dir is missing %s, which holds worktrees such as %s: mount its disk, or create the directory if they were deleted", m.createDir, path)
		}
	}
	return nil
}

// holdsOnlyWorktrees reports whether everything in dir is a recorded worktree,
// or a directory on the way to one.
func (m managedWorktrees) holdsOnlyWorktrees(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if m.records(path) {
			continue
		}
		if !e.IsDir() {
			return false, nil
		}
		if only, err := m.holdsOnlyWorktrees(path); err != nil || !only {
			return false, err
		}
	}
	return true, nil
}

// grantWorktreeCreation lets a sandboxed control env add the worktree name
// in owned's creation directory when that is outside the main checkout. git runs
// the repository's checkout filters while adding, so the grant covers the new
// lane alone, never the directory other sessions' lanes share. The lane is made
// here, empty, because the sandbox can only bind a directory that exists;
// discard removes it again if the add fails. A directory inside the checkout is
// already writable, and granting it by path would follow a symlink a sandboxed
// command put there. Later lifecycle operations borrow a scoped holder grant
// solely for descriptor-safe host-side removal via worktreeRemovalControl.
func grantWorktreeCreation(control *execenv.LocalExecutionEnvironment, mainRepoRoot string, owned managedWorktrees, name string) (discard func(), err error) {
	discard = func() {}
	if control.Sandbox == nil || control.Sandbox.Mode == sandbox.ModeReadOnly || owned.inCheckout {
		return discard, nil
	}
	// Only the configured directory may be a link; the project's directory
	// under it and the lane are opened without following any.
	lane, made, err := execenv.MakeEmptyDirBelow(filepath.Dir(owned.createDir), filepath.Join(filepath.Base(owned.createDir), name))
	if err != nil {
		return discard, fmt.Errorf("create worktree directory: %w", err)
	}
	if made {
		discard = func() { _ = os.Remove(lane) }
	}
	if err := control.UseControlPolicy(mainRepoRoot, lane); err != nil {
		discard()
		return func() {}, err
	}
	return discard, nil
}

// managedWorktreesFor reads the records under recordsRoot for project. Records
// it cannot read are left out, so their worktrees are never removed as evener's.
// A lane that moved along with the creation directory is where git says it is.
func (s *Session) managedWorktreesFor(run worktree.GitRunner, recordsRoot string, project identifier.Project) managedWorktrees {
	recordsDir := worktree.CanonicalOrClean(filepath.Join(recordsRoot, project.ID))
	createDir, _ := worktreeCreationDir(recordsRoot, project, s.cfg.WorktreeDir) // create reports a refused setting
	m := managedWorktrees{
		recordsDir: recordsDir,
		metaDir:    metaDirForProject(recordsDir),
		createDir:  createDir,
		inCheckout: identifier.PathUnder(createDir, project.CanonicalPath),
		byName:     make(map[string]worktree.Sidecar),
		byPath:     make(map[string]worktree.Sidecar),
	}
	// A missing records directory means no records yet.
	records, _ := worktree.ListSidecars(m.metaDir)
	for _, sc := range records {
		// A removed worktree's record is about the branch it left, and claims
		// neither the name nor the path.
		if !sc.WorktreeRemoved {
			others := worktreesIfLaneMissing(run, sc.LanePath(recordsDir))
			if moved, ok := worktree.EntryAt(others, filepath.Join(createDir, filepath.FromSlash(sc.Name))); ok {
				sc.Path = moved.Path
			}
			m.byName[sc.Name] = sc
			m.byPath[recordedPath(sc, recordsDir)] = sc
		}
	}
	return m
}

// worktreesIfLaneMissing returns the linked worktrees git knows when nothing is at
// lanePath, a lane's recorded place, and git has no worktree there either. That is
// how a lane looks when it is deleted, and after git was told that it moved: then
// it is one of these. While the lane is in its place there are none to consider.
func worktreesIfLaneMissing(run worktree.GitRunner, lanePath string) []worktree.PorcelainEntry {
	if _, err := os.Lstat(lanePath); !os.IsNotExist(err) {
		return nil
	}
	porcelain, err := worktree.ReadPorcelain(run)
	if err != nil || len(porcelain) == 0 {
		return nil
	}
	if _, registered := worktree.EntryAt(porcelain, lanePath); registered {
		return nil
	}
	return porcelain[1:] // the first is the main checkout
}

// requireLaneNotMoved refuses to take a lane for deleted that git has elsewhere.
func requireLaneNotMoved(run worktree.GitRunner, sc worktree.Sidecar, lanePath string) error {
	for _, e := range worktreesIfLaneMissing(run, lanePath) {
		if e.Branch == "refs/heads/"+sc.BranchOrName() || !e.Prunable && wasLane(sc, lanePath, e.Path) {
			return fmt.Errorf("nothing is at %s, but git has the worktree of %s at %s; use git worktree move to bring that one back, or git worktree remove to delete it", lanePath, sc.BranchOrName(), e.Path)
		}
	}
	return nil
}

// wasLane reports whether the worktree at path is the lane of sc, moved there from
// lanePath, whatever it has checked out. Git names a registry entry after the
// directory a worktree is added at, with a number when that name is taken, and
// keeps the name when the worktree moves. Another worktree can have such a name
// too, so the entry's log must also tell that the lane's branch was left there.
func wasLane(sc worktree.Sidecar, lanePath, path string) bool {
	entry, registered := worktreeRegistryEntry(sc.OriginalRoot, worktree.CanonicalOrClean(path))
	numberless := func(path string) string { return strings.TrimRight(filepath.Base(path), "0123456789") }
	if !registered || numberless(entry) != numberless(lanePath) {
		return false
	}
	log, _ := os.ReadFile(filepath.Join(entry, "logs", "HEAD"))
	return strings.Contains(string(log), "checkout: moving from "+sc.BranchOrName()+" to ")
}

// recordedPath is the canonical path sc's record claims. A sandboxed command can
// put a link anywhere inside the checkout, the lane's own place included, so a
// path in there is taken as written: a link's target is never the record's.
// recordsDir is evener's own, and is passed with its links resolved.
func recordedPath(sc worktree.Sidecar, recordsDir string) string {
	path := filepath.Clean(sc.LanePath(recordsDir))
	if isUnderManagedDir(path, sc.OriginalRoot) {
		return path
	}
	return worktree.CanonicalOrClean(path)
}

// pathFor is where the worktree named name is, or would be created.
func (m managedWorktrees) pathFor(name string) string {
	if sc, ok := m.byName[name]; ok {
		return sc.LanePath(m.recordsDir)
	}
	return filepath.Join(m.createDir, filepath.FromSlash(name))
}

// lookup identifies the git-registered worktree at path. record is nil for a
// worktree that sits in the creation directory with no record of its own.
func (m managedWorktrees) lookup(path string) (name string, record *worktree.Sidecar, ok bool) {
	canonical := worktree.CanonicalOrClean(path)
	if sc, found := m.byPath[canonical]; found {
		return sc.Name, &sc, true
	}
	if rel, under := relPathUnderManagedDir(canonical, m.createDir); under {
		return filepath.ToSlash(rel), nil, true
	}
	return "", nil, false
}

// records reports whether a record names path as a worktree.
func (m managedWorktrees) records(path string) bool {
	_, ok := m.byPath[worktree.CanonicalOrClean(path)]
	return ok
}

// laneHolding returns the recorded worktree that path is in. As for git, a
// directory with a .git of its own starts another worktree, so one nested in a
// lane is not the lane.
func (m managedWorktrees) laneHolding(path string) (lanePath string, ok bool) {
	root := worktree.CanonicalOrClean(path)
	for {
		if _, recorded := m.byPath[root]; recorded {
			return root, true
		}
		parent := filepath.Dir(root)
		if parent == root || worktreeGitEntryExists(filepath.Join(root, ".git")) {
			return "", false
		}
		root = parent
	}
}

// entries filters git's worktree list to the recorded worktrees and the
// record-less ones in the creation directory, in git's order. Only an entry
// with a Record is evener's to lock, unlock or remove.
func (m managedWorktrees) entries(porcelain []worktree.PorcelainEntry) []managedEntry {
	var out []managedEntry
	for _, e := range porcelain {
		if name, record, ok := m.lookup(e.Path); ok {
			out = append(out, managedEntry{PorcelainEntry: e, Name: name, Record: record})
		}
	}
	return out
}

// laneRecord returns the record of the delegate lane at lanePath, named name, and
// the records directory holding it. Only the state directory is searched: a
// record beside a lane may be a sandboxed command's. The record of a removed lane
// is still the way to its branch, but not to a worktree added in its place. A lane
// with no record, for which err satisfies os.IsNotExist, is not evener's to unlock
// or delete.
func (s *Session) laneRecord(name, lanePath string) (metaDir string, sc worktree.Sidecar, err error) {
	stateDir := s.currentStateDir()
	if stateDir == "" {
		return "", worktree.Sidecar{}, os.ErrNotExist
	}
	recordsRoot := worktree.CanonicalOrClean(filepath.Join(stateDir, "worktrees"))
	projects, err := os.ReadDir(recordsRoot)
	if err != nil {
		return "", worktree.Sidecar{}, err
	}
	canonical, err := worktree.CanonicalOrClean(lanePath), os.ErrNotExist
	present := laneWorktreePresent(canonical)
	for _, p := range projects {
		recordsDir := filepath.Join(recordsRoot, p.Name())
		metaDir := metaDirForProject(recordsDir)
		sc, readErr := worktree.ReadSidecar(metaDir, name)
		switch {
		case readErr == nil && sc.WorktreeRemoved && present:
		case readErr == nil && recordedPath(sc, recordsDir) == canonical:
			return metaDir, sc, nil
		case readErr != nil && !os.IsNotExist(readErr):
			err = readErr
		}
	}
	return "", worktree.Sidecar{}, err
}
