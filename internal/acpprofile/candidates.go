package acpprofile

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
)

// CandidateState says why a copy of a program on PATH is not the one launched.
type CandidateState string

const (
	// CandidateShadowed is an executable copy behind the chosen one.
	CandidateShadowed CandidateState = "shadowed"
	// CandidateNotExecutable is a present entry the launcher would reject,
	// including a dangling symlink.
	CandidateNotExecutable CandidateState = "not_executable"
)

// Candidate is a copy of a program found in a search directory other than the
// one chosen.
type Candidate struct {
	Program string         `json:"program"`
	Path    string         `json:"path"`
	State   CandidateState `json:"state"`
}

// walkCandidates is the one place that decides whether a program is
// executable. It returns the first executable copy of name in dirs and every
// other present copy, in search order, so the reported choice is always the
// one launched.
func walkCandidates(name string, dirs []string) (chosen string, others []Candidate) {
	seen := map[string]bool{}
	var executables []os.FileInfo
	for _, dir := range dirs {
		candidate := filepath.Join(dir, name)
		if seen[candidate] {
			continue
		}
		seen[candidate] = true
		if _, err := os.Lstat(candidate); err != nil {
			continue
		}
		path, err := exec.LookPath(candidate)
		if err != nil {
			others = append(others, Candidate{Program: name, Path: candidate, State: CandidateNotExecutable})
			continue
		}
		// A copy reached through an aliased directory (a symlinked or
		// merged /bin) is the same file, not another copy.
		info, err := os.Stat(path)
		if err == nil && slices.ContainsFunc(executables, func(other os.FileInfo) bool { return os.SameFile(info, other) }) {
			continue
		}
		if err == nil {
			executables = append(executables, info)
		}
		if chosen == "" {
			chosen = path
		} else {
			others = append(others, Candidate{Program: name, Path: path, State: CandidateShadowed})
		}
	}
	return chosen, others
}
