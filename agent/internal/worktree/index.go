package worktree

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/identifier"
)

// Index is one operation's view of a project's worktrees. A record naming a
// path establishes ownership. The creation directory also scopes the unrecorded
// worktrees that list can report and adopt can take over.
type Index struct {
	RecordsDir string // <state dir>/worktrees/<project id>, with its links resolved
	MetaDir    string
	CreateDir  string
	configured bool // worktree_dir was set explicitly
	inCheckout bool // CreateDir is inside the main checkout, where sandboxed commands write
	byName     map[string]Sidecar
	byPath     map[string]Sidecar // keyed by recordedPath
}

// CreationDir is the directory new worktrees of project are created
// in. By default that is <state root>/worktrees/<project id>; recordsRoot is
// <state dir>/worktrees, and a state dir outside the <state root>/projects/<name>
// layout keeps its worktrees under itself, so an isolated run stays isolated.
// setting is worktree_dir: absolute, it replaces <state root>/worktrees; relative,
// it names a directory inside the main checkout. A directory in there is spelled
// from the checkout's canonical path, however setting reaches it. A refused setting
// returns the default alongside the error, for the operations that only read.
func CreationDir(recordsRoot string, project identifier.Project, setting string) (string, error) {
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
			if prefix := CanonicalOrClean(dir[:i]); identifier.PathUnder(prefix, project.CanonicalPath) {
				return prefix + dir[i:], nil
			}
		}
		return dir, nil
	case strings.HasPrefix(setting, "~") || !filepath.IsLocal(setting) || filepath.Clean(setting) == ".":
		return fallback, fmt.Errorf("worktree_dir %q must be an absolute path or a directory inside the main checkout", setting)
	}
	return filepath.Join(project.CanonicalPath, setting), nil
}

// CreationPath is the path git will receive for a new lane, before resolving links.
func (m Index) CreationPath(name string) string {
	return filepath.Join(m.CreateDir, filepath.FromSlash(name))
}

// RequireCreateDirInReach refuses to recreate a configured external directory while a
// record names a worktree in it: on a disk that is not mounted, the new directory
// would make that worktree look deleted.
func (m Index) RequireCreateDirInReach() error {
	if !m.configured || m.inCheckout {
		return nil
	}
	if dir, err := os.Stat(m.CreateDir); err == nil && dir.IsDir() {
		return nil
	}
	for path := range m.byPath {
		if UnderManagedDir(path, m.CreateDir) {
			return fmt.Errorf("worktree_dir is missing %s, which holds worktrees such as %s: mount its disk, or create the directory if they were deleted", m.CreateDir, path)
		}
	}
	return nil
}

// holdsOnlyWorktrees reports whether everything in dir is a recorded worktree,
// or a directory on the way to one.
func (m Index) holdsOnlyWorktrees(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		path := filepath.Join(dir, e.Name())
		if m.Records(path) {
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

// ReadIndex reads the records under recordsRoot for project. Records
// it cannot read are left out, so their worktrees are never removed as evener's.
// A lane that moved along with the creation directory is where git says it is.
func ReadIndex(run GitRunner, recordsRoot string, project identifier.Project, setting string) Index {
	recordsDir := CanonicalOrClean(filepath.Join(recordsRoot, project.ID))
	createDir, _ := CreationDir(recordsRoot, project, setting) // create reports a refused setting
	m := Index{
		RecordsDir: recordsDir,
		MetaDir:    MetaDir(recordsDir),
		CreateDir:  createDir,
		configured: setting != "",
		inCheckout: identifier.PathUnder(createDir, project.CanonicalPath),
		byName:     make(map[string]Sidecar),
		byPath:     make(map[string]Sidecar),
	}
	// A missing records directory means no records yet.
	records, _ := ListSidecars(m.MetaDir)
	for _, sc := range records {
		// A removed worktree's record is about the branch it left, and claims
		// neither the name nor the path.
		if !sc.WorktreeRemoved {
			others := worktreesIfLaneMissing(run, sc.LanePath(recordsDir))
			if moved, ok := EntryAt(others, m.CreationPath(sc.Name)); ok {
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
func worktreesIfLaneMissing(run GitRunner, lanePath string) []PorcelainEntry {
	if _, err := os.Lstat(lanePath); !os.IsNotExist(err) {
		return nil
	}
	porcelain, err := ReadPorcelain(run)
	if err != nil || len(porcelain) == 0 {
		return nil
	}
	if _, registered := EntryAt(porcelain, lanePath); registered {
		return nil
	}
	return porcelain[1:] // the first is the main checkout
}

// RequireLaneNotMoved refuses to take a lane for deleted that git has elsewhere.
func RequireLaneNotMoved(run GitRunner, sc Sidecar, lanePath string) error {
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
func wasLane(sc Sidecar, lanePath, path string) bool {
	entry, registered := RegistryEntry(sc.OriginalRoot, CanonicalOrClean(path))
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
func recordedPath(sc Sidecar, recordsDir string) string {
	path := filepath.Clean(sc.LanePath(recordsDir))
	if UnderManagedDir(path, sc.OriginalRoot) {
		return path
	}
	return CanonicalOrClean(path)
}

// ByName returns the recorded path and record, or the proposed path and nil
// when no record claims the name.
func (m Index) ByName(name string) (string, *Sidecar) {
	if sc, ok := m.byName[name]; ok {
		return sc.LanePath(m.RecordsDir), &sc
	}
	return m.CreationPath(name), nil
}

// Lookup identifies the git-registered worktree at path. record is nil for a
// worktree that sits in the creation directory with no record of its own.
func (m Index) Lookup(path string) (name string, record *Sidecar, ok bool) {
	canonical := CanonicalOrClean(path)
	if sc, found := m.byPath[canonical]; found {
		return sc.Name, &sc, true
	}
	if rel, under := relPathUnderManagedDir(canonical, m.CreateDir); under {
		return filepath.ToSlash(rel), nil, true
	}
	return "", nil, false
}

// Records reports whether a record names path as a worktree.
func (m Index) Records(path string) bool {
	_, ok := m.byPath[CanonicalOrClean(path)]
	return ok
}

// LaneHolding returns the recorded worktree that path is in. As for git, a
// directory with a .git of its own starts another worktree, so one nested in a
// lane is not the lane.
func (m Index) LaneHolding(path string) (lanePath string, ok bool) {
	root := CanonicalOrClean(path)
	for {
		if _, recorded := m.byPath[root]; recorded {
			return root, true
		}
		parent := filepath.Dir(root)
		if parent == root || CheckoutPresent(root) {
			return "", false
		}
		root = parent
	}
}

// Entries filters git's worktree list to the recorded worktrees and the
// record-less ones in the creation directory, in git's order. Only an entry
// with a Record is evener's to lock, unlock or remove.
func (m Index) Entries(porcelain []PorcelainEntry) []ManagedEntry {
	var out []ManagedEntry
	for _, e := range porcelain {
		if name, record, ok := m.Lookup(e.Path); ok {
			out = append(out, ManagedEntry{PorcelainEntry: e, Name: name, Record: record})
		}
	}
	return out
}

// LaneRecord returns the record of the delegate lane at lanePath, named name, and
// the records directory holding it. Only the state directory is searched: a
// record beside a lane may be a sandboxed command's. The record of a removed lane
// is still the way to its branch, but not to a worktree added in its place. A lane
// with no record, for which err satisfies os.IsNotExist, is not evener's to unlock
// or delete.
func LaneRecord(stateDir, name, lanePath string) (metaDir string, sc Sidecar, err error) {
	if stateDir == "" {
		return "", Sidecar{}, os.ErrNotExist
	}
	recordsRoot := CanonicalOrClean(filepath.Join(stateDir, "worktrees"))
	projects, err := os.ReadDir(recordsRoot)
	if err != nil {
		return "", Sidecar{}, err
	}
	canonical, err := CanonicalOrClean(lanePath), os.ErrNotExist
	present := CheckoutPresent(canonical)
	for _, p := range projects {
		recordsDir := filepath.Join(recordsRoot, p.Name())
		metaDir := MetaDir(recordsDir)
		sc, readErr := ReadSidecar(metaDir, name)
		switch {
		case readErr == nil && sc.WorktreeRemoved && present:
		case readErr == nil && recordedPath(sc, recordsDir) == canonical:
			return metaDir, sc, nil
		case readErr != nil && !os.IsNotExist(readErr):
			err = readErr
		}
	}
	return "", Sidecar{}, err
}
