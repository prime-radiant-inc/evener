// Package gate keeps the merge gate's proofs. A check's key is a digest of
// everything its result depends on, worked out from a git tree without running
// anything. A run of CI proves its checks: each result is recorded under the
// check's key. A verdict says which checks of another tree those proofs
// already answer.
//
// It decides nothing. CI runs every check, and beside them two jobs of
// .github/workflows/ci.yml run this command: judge says which checks it would
// have reused and which it would have run, and record writes what the run
// proved and sets each decision beside the check's real result.
//
// docs/developing-evener/testing.md ("The Shadow Gate") describes the rules.
package gate

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

// commands are the subcommands. Each writes its files to a directory and its
// explanation to report.
var commands = map[string]func(job shadowJob, report io.Writer) error{
	"judge":  judgeCommand,
	"record": recordCommand,
}

// Run runs the command args name, in a job of the workflow run GitHub's
// environment variables describe.
func Run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("evener-gate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		_, _ = fmt.Fprintf(stderr, "usage: evener-gate %s [--repo DIR] --out DIR\n", strings.Join(slices.Sorted(maps.Keys(commands)), "|"))
		flags.PrintDefaults()
	}
	repo := flags.String("repo", ".", "repository root; HEAD is the tree the run checked out")
	out := flags.String("out", "", "directory for the files to upload as artifacts (required)")
	if len(args) == 0 || commands[args[0]] == nil {
		flags.Usage()
		return 2
	}
	if err := flags.Parse(args[1:]); err != nil {
		return 2
	}
	if *out == "" || flags.NArg() > 0 {
		flags.Usage()
		return 2
	}
	err := func() error {
		runID, err := strconv.ParseInt(os.Getenv("GITHUB_RUN_ID"), 10, 64)
		if err != nil {
			return fmt.Errorf("GITHUB_RUN_ID: %w", err)
		}
		return commands[args[0]](shadowJob{
			github: github{repository: os.Getenv("GITHUB_REPOSITORY")},
			runID:  runID, repo: *repo, out: *out, now: time.Now().UTC(),
		}, stdout)
	}()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "evener-gate: %v\n", err)
		return 1
	}
	return 0
}

func gitPaths(repo string, args ...string) ([]string, error) {
	out, err := git(repo, args...)
	if err != nil {
		return nil, err
	}
	var paths []string
	for p := range strings.SplitSeq(out, "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// git runs git in dir and returns its standard output.
func git(dir string, args ...string) (string, error) {
	out, err := output(dir, "git", args...)
	return string(out), err
}

// output runs a program in dir and returns its standard output.
func output(dir, program string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(context.Background(), program, args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("%s %s: %w", program, strings.Join(args, " "), err), errors.New(strings.TrimSpace(stderr.String())))
	}
	return out, nil
}
