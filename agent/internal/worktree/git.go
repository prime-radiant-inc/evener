package worktree

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"primeradiant.com/evener/agent/execenv"
)

// GitTimeoutMS bounds each git lifecycle subprocess the manage_worktree
// tool forks. `git worktree add` checks out a fresh tree and `git status` can
// take real time on a large repo, so the ceiling is generous.
const GitTimeoutMS = 300_000

// ShortSHA trims a commit SHA to its first 12 chars for legible messages,
// leaving shorter strings untouched.
func ShortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// gitCmdError carries a git subprocess's non-zero exit through the
// GitRunner contract. It satisfies interface{ ExitCode() int } so the
// worktree predicates can distinguish an expected negative result (e.g.
// `merge-base --is-ancestor` exiting 1) from a genuine failure.
type gitCmdError struct {
	code   int
	args   []string
	stderr string
}

func (e *gitCmdError) Error() string {
	msg := fmt.Sprintf("git %s: exit %d", strings.Join(e.args, " "), e.code)
	if e.stderr != "" {
		msg += ": " + e.stderr
	}
	return msg
}

func (e *gitCmdError) ExitCode() int { return e.code }

// safeWorktreeGitArgs disables repository hooks and fsmonitor daemons on
// internal managed-worktree git subprocesses so untrusted hooks cannot
// execute and fsmonitor--daemon cannot block worktree removal. User shell git
// commands remain untouched so normal pre-commit hooks still run.
var safeWorktreeGitArgs = []string{
	"-c", "core.hooksPath=/dev/null",
	"-c", "core.fsmonitor=false",
}

// NewGitRunner runs managed Git commands in the main checkout's control
// environment. RunGit passes argv directly when possible and shell-escapes
// it otherwise. The runner resolves a linked checkout's "-C <dir>" through
// the registry and returns ErrNotInWorktree if the directory is unknown.
//
// A nonzero exit preserves stdout, exit code and stderr. Successful commands
// require complete stdout only when callers parse it as records. Rejecting
// truncated progress from a completed add would strand the new checkout.
func NewGitRunner(ctx context.Context, env execenv.ExecutionEnvironment) GitRunner {
	return func(args ...string) (string, error) {
		located, err := worktreeGitArgs(env.WorkingDirectory(), args)
		if err != nil {
			return "", err
		}
		fullArgs := make([]string, 0, len(safeWorktreeGitArgs)+len(located))
		fullArgs = append(fullArgs, safeWorktreeGitArgs...)
		fullArgs = append(fullArgs, located...)
		res, err := execenv.RunGit(ctx, env, "", GitTimeoutMS, fullArgs...)
		if res.ExitCode != 0 {
			return res.Stdout, &gitCmdError{code: res.ExitCode, args: args, stderr: strings.TrimSpace(res.Stderr)}
		}
		if err != nil {
			return res.Stdout, err
		}
		// Only a capped STDOUT poisons a parsed command: the parsed stream is
		// stdout, so a stderr cap is the command's diagnostics, not its records.
		if res.StdoutTruncated && OutputIsParsed(args) {
			return res.Stdout, fmt.Errorf("git %s: %w", strings.Join(args, " "), execenv.ErrOutputTruncated)
		}
		return res.Stdout, nil
	}
}

// worktreeGitArgs replaces "-C <dir>" for a directory in a linked worktree of the
// repository at mainRoot by that worktree and git's registry entry for it. The
// worktree's own .git file is among the files sessions work on, so it is no
// evidence of either. A worktree the registry does not know is an error.
func worktreeGitArgs(mainRoot string, args []string) ([]string, error) {
	if len(args) < 2 || args[0] != "-C" {
		return args, nil
	}
	mainRoot = CanonicalOrClean(mainRoot)
	for _, root := range []string{filepath.Clean(args[1]), CanonicalOrClean(args[1])} {
		for {
			if root == mainRoot {
				return args, nil
			}
			if entry, ok := RegistryEntry(mainRoot, root); ok {
				return append([]string{"--git-dir=" + entry, "--work-tree=" + root}, args[2:]...), nil
			}
			parent := filepath.Dir(root)
			if parent == root || CheckoutPresent(root) {
				break
			}
			root = parent
		}
	}
	return nil, fmt.Errorf("%s is %w at %s; if it is a worktree that was moved, git worktree repair, run in it, tells git", args[1], ErrNotInWorktree, mainRoot)
}

// ErrNotInWorktree means Git's registry has no worktree for the directory.
var ErrNotInWorktree = errors.New("not in a worktree of the repository")
