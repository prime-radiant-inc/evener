// Package gate says which checks of a merge candidate need not run because
// they have already passed on the same files. GitHub says how the checks ended
// in other runs and which commits those runs tested, git says at which paths
// those commits differ from the candidate, and the rules of this package say
// which checks read those paths. Nothing a run says about itself is believed.
//
// It decides nothing. CI runs every check, and beside them two jobs of
// .github/workflows/ci.yml run this command: judge says which checks it would
// have reused and which it would have run, and record sets each decision beside
// the check's real result. tally adds those records up.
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
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Run runs the command args name: judge and record in a job of the workflow
// run GitHub's environment variables describe, tally anywhere.
func Run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("evener-gate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "usage: evener-gate judge|record [--repo DIR] --verdict FILE [--index FILE]")
		_, _ = fmt.Fprintln(stderr, "       evener-gate tally --since DURATION")
		flags.PrintDefaults()
	}
	repo := flags.String("repo", ".", "repository root; HEAD is the commit the run checked out")
	verdictFile := flags.String("verdict", "", "the verdict, which judge writes and record reads")
	indexFile := flags.String("index", "", "where record writes the next index, in a run on main")
	since := flags.Duration("since", 0, "how far back tally counts")
	usage := func() int {
		flags.Usage()
		return 2
	}
	if len(args) == 0 {
		return usage()
	}
	if err := flags.Parse(args[1:]); err != nil {
		return 2
	}
	now := time.Now().UTC().Truncate(time.Second)
	hub := github{repository: os.Getenv("GITHUB_REPOSITORY"), requests: &atomic.Int64{}}
	var err error
	switch command := args[0]; {
	case command == "tally" && *since > 0 && flags.NArg() == 0:
		err = tallyCommand(hub, now.Add(-*since), now, stdout)
	case (command == "judge" || command == "record") && *verdictFile != "" && flags.NArg() == 0:
		job := shadowJob{github: hub, repo: *repo, verdict: *verdictFile, index: *indexFile, now: now}
		err = job.run(command, stdout)
	default:
		return usage()
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "evener-gate: %v\n", err)
		return 1
	}
	return 0
}

// run gives the job the run it belongs to and a store of its own.
func (job shadowJob) run(command string, report io.Writer) (err error) {
	if job.runID, err = strconv.ParseInt(os.Getenv("GITHUB_RUN_ID"), 10, 64); err != nil {
		return fmt.Errorf("GITHUB_RUN_ID: %w", err)
	}
	dir, err := os.MkdirTemp("", "evener-gate-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	if job.store, err = openStore(job.repo, dir); err != nil {
		return err
	}
	if command == "judge" {
		return judgeCommand(job, report)
	}
	return recordCommand(job, report)
}

// git runs git in dir and returns its standard output.
func git(dir string, args ...string) (string, error) {
	out, err := output(dir, "git", args...)
	return string(out), err
}

// output runs a program in dir and returns its standard output.
func output(dir, program string, args ...string) ([]byte, error) {
	return fed(dir, nil, program, args...)
}

// fed is output with lines for the program to read.
func fed(dir string, lines []string, program string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(context.Background(), program, args...)
	cmd.Dir = dir
	if lines != nil {
		cmd.Stdin = strings.NewReader(strings.Join(lines, "\n") + "\n")
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, errors.Join(fmt.Errorf("%s %s: %w", program, strings.Join(args, " "), err), errors.New(strings.TrimSpace(stderr.String())))
	}
	return out, nil
}
