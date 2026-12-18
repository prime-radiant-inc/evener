package acpprofile

import (
	"os"
	"os/exec"
	"path/filepath"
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
	Program, Path string
	State         CandidateState
}

// walkCandidates is the one place that decides whether a program is
// executable. It returns the first executable copy of name in dirs and every
// other present copy, in search order, so the reported choice is always the
// one launched.
func walkCandidates(name string, dirs []string) (chosen string, others []Candidate) {
	for _, dir := range dirs {
		candidate := filepath.Join(dir, name)
		if _, err := os.Lstat(candidate); err != nil {
			continue
		}
		path, err := exec.LookPath(candidate)
		switch {
		case err != nil:
			others = append(others, Candidate{Program: name, Path: candidate, State: CandidateNotExecutable})
		case chosen == "":
			chosen = path
		default:
			others = append(others, Candidate{Program: name, Path: path, State: CandidateShadowed})
		}
	}
	return chosen, others
}
