package gate

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	cilanes "primeradiant.com/evener/cmd/evener-cilanes"
)

var objectID = regexp.MustCompile(`^[0-9a-f]{40}$`)

// store is a git repository of its own that holds the commits other runs
// tested, without the contents of their files. It borrows the objects of the
// checkout, whose own history and settings fetching into it leaves alone.
type store struct{ dir string }

func openStore(repo, dir string) (store, error) {
	s := store{dir}
	objects, err := git(repo, "rev-parse", "--path-format=absolute", "--git-path", "objects")
	if err != nil {
		return s, err
	}
	origin, err := git(repo, "remote", "get-url", "origin")
	if err != nil {
		return s, err
	}
	if _, err := git(repo, "init", "-q", "--bare", dir); err != nil {
		return s, err
	}
	if err := os.WriteFile(filepath.Join(dir, "objects", "info", "alternates"), []byte(objects), 0o644); err != nil {
		return s, err
	}
	_, err = git(dir, "remote", "add", "origin", strings.TrimSpace(origin))
	return s, err
}

// fetch gets the commits and returns those that GitHub says are gone. One that
// is gone fails the others with it, so they are then asked for in ever smaller
// parts. Nothing is offered in return: the branches of a shallow checkout would
// promise GitHub their whole history, and it would leave that out.
func (s store) fetch(commits []string) (gone []string, err error) {
	if len(commits) == 0 {
		return nil, nil
	}
	_, err = fed(s.dir, commits, "git", "-c", "fetch.negotiationAlgorithm=noop", "fetch", "-q", "--no-tags", "--no-write-fetch-head", "--depth=1", "--filter=blob:none", "origin", "--stdin")
	if err == nil {
		return nil, nil
	}
	if !strings.Contains(err.Error(), "not our ref") {
		return nil, refuse(githubFailed, err)
	}
	if len(commits) == 1 {
		return commits, nil
	}
	half := len(commits) / 2
	gone, err = s.fetch(commits[:half])
	if err != nil {
		return nil, err
	}
	rest, err := s.fetch(commits[half:])
	return slices.Concat(gone, rest), err
}

// holding says for each commit, lane by lane, whether a result on it holds for
// tip. It leaves out the commits that are gone, and returns them.
func (s store) holding(a *analysis, tip string, commits []string) (holds map[string][]bool, gone []string, err error) {
	if gone, err = s.fetch(commits); err != nil {
		return nil, nil, err
	}
	differ, err := s.changes(tip, slices.DeleteFunc(slices.Clone(commits), func(commit string) bool { return slices.Contains(gone, commit) }))
	holds = map[string][]bool{}
	for commit, changes := range differ {
		holds[commit] = a.holds(changes)
	}
	return holds, gone, err
}

// change is a path at which another tree differs from this one, and the file's
// mode in each: 000000 where there is none.
type change struct{ path, here, there string }

// changes lists, for each commit, the paths at which it differs from tip.
func (s store) changes(tip string, commits []string) (map[string][]change, error) {
	pairs := make([]string, len(commits))
	found := make(map[string][]change, len(commits))
	for i, commit := range commits {
		// The second commit takes the place of the first one's parent, so
		// git prints the change from tip to commit.
		pairs[i] = commit + " " + tip
		found[commit] = nil
	}
	if len(commits) == 0 {
		return found, nil
	}
	out, err := fed(s.dir, pairs, "git", "diff-tree", "--stdin", "-r", "--no-renames", "--raw", "--no-abbrev", "-z")
	if err != nil {
		return nil, err
	}
	// "<commit>" opens each commit that differs at all, and every difference is
	// ":<mode> <mode> <id> <id> <status>" and then the path.
	commit := ""
	fields := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	for i := 0; i < len(fields); i++ {
		if raw, ok := strings.CutPrefix(fields[i], ":"); ok && commit != "" && i+1 < len(fields) {
			modes := strings.Fields(raw)
			i++
			found[commit] = append(found[commit], change{path: fields[i], here: modes[0], there: modes[1]})
			continue
		}
		commit = fields[i]
		if _, asked := found[commit]; !asked && commit != "" {
			return nil, fmt.Errorf("git diff-tree printed %q", commit)
		}
	}
	return found, nil
}

// holds reports, for each lane of the catalog in order, whether a result from
// a tree with these differences holds for this one: whether no path that
// differs, added, changed or deleted, is one the lane reads.
func (a *analysis) holds(changes []change) []bool {
	lanes := make([]bool, len(catalog))
	for i := range lanes {
		lanes[i] = true
	}
	for _, c := range changes {
		reads := a.readersOf(c)
		for i := range lanes {
			lanes[i] = lanes[i] && !reads[i]
		}
	}
	return lanes
}

// readersOf are the lanes that read a path at which another tree differs. A
// link or a submodule is read by every lane in whichever tree it is.
func (a *analysis) readersOf(c change) []bool {
	if slices.ContainsFunc([]string{c.here, c.there}, func(mode string) bool { return mode == linkMode || mode == submoduleMode }) {
		return slices.Repeat([]bool{true}, len(catalog))
	}
	lanes, ok := a.readers[c.path]
	if !ok {
		lanes = a.ws.lanesReading(c.path)
		a.readers[c.path] = lanes
	}
	return lanes
}

// isMachinery reports whether the path decides which checks run and how.
func (c change) isMachinery() bool {
	return slices.ContainsFunc(machinery, func(p string) bool { return cilanes.AtOrUnder(c.path, p) })
}

// commitsOf are the commits the runs tested, those that are known.
func commitsOf(runs []observed) []string {
	var commits []string
	for _, o := range runs {
		if o.Commit != "" {
			commits = append(commits, o.Commit)
		}
	}
	slices.Sort(commits)
	return slices.Compact(commits)
}
