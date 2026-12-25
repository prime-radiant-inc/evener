// Package cilanes decides which CI lanes a pull request can skip. It reads
// the change between a base revision and HEAD, the go.work modules' import
// graph, and the paths Go source names, and prints the skippable jobs and
// matrix cells as GitHub step outputs for .github/workflows/ci.yml.
//
// A lane is skipped only when the change provably cannot reach it; every
// path the rules cannot place runs every lane. CI runs it on pull requests
// alone: merge groups and pushes to main run every lane. Its main lives in
// ./bin, apart from cmd/evener-dev/bin, because the CI job that runs it gates
// every lane and must build in seconds.
//
// Run it locally to preview a branch's plan:
//
//	go run ./cmd/evener-cilanes/bin --base origin/main
//
// docs/developing-evener/testing.md ("Pull Requests Skip Lanes a Change
// Cannot Reach") describes the rules.
package cilanes

import (
	"bytes"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"primeradiant.com/evener/cmd/evener-cilanes/reach"
)

// Run diffs --base against HEAD in --repo, writes the step outputs to
// stdout and the per-lane report to stderr. On any failure it writes no
// outputs, so the workflow runs every lane.
func Run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("evener-cilanes", flag.ContinueOnError)
	flags.SetOutput(stderr)
	repo := flags.String("repo", ".", "repository root")
	base := flags.String("base", "", "base revision; the change is base...HEAD (required)")
	flags.Usage = func() {
		_, _ = fmt.Fprintln(stderr, "usage: evener-cilanes --base REV [--repo DIR]")
		_, _ = fmt.Fprintln(stderr, "Prints the CI lanes the change base...HEAD can skip, as GitHub step outputs.")
		flags.PrintDefaults()
	}
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if *base == "" || flags.NArg() > 0 {
		flags.Usage()
		return 2
	}
	var outputs bytes.Buffer
	err := classify(*repo, *base, &outputs, stderr)
	if err == nil {
		_, err = stdout.Write(outputs.Bytes())
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "evener-cilanes: %v\n", err)
		return 1
	}
	return 0
}

func classify(repo, base string, outputs, report io.Writer) error {
	// --no-renames lists a moved file under both names, so the package it
	// left counts as changed too. Each path follows its modes.
	raw, err := reach.GitPaths(repo, "diff", "--raw", "-z", "--no-renames", base+"...HEAD")
	if err != nil {
		return err
	}
	var changed []reach.Change
	for entry := range slices.Chunk(raw, 2) {
		modes := strings.Fields(entry[0])
		changed = append(changed, reach.Change{Path: entry[1], There: strings.TrimPrefix(modes[0], ":"), Here: modes[1]})
	}
	p, err := planChange(repo, changed)
	if err != nil {
		return err
	}
	if err := p.writeReport(report); err != nil {
		return err
	}
	return p.writeOutputs(outputs)
}
