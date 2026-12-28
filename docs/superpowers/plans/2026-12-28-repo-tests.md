# Repository Tests Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Move the repository suite out of the top level and document where new tests go.

**Architecture:** Keep the suite together. Set its working directory in `TestMain` and change the CI package selectors in lockstep.

**Tech Stack:** Go, Bash, GitHub Actions.

**Spec:** [Repository tests](../specs/2026-12-28-repo-tests-design.md)

## Global Constraints

Keep test names, CI job names, and both timing limits unchanged.

## Review Focus

Check discovery, root-relative reads, whole-tree selection, internal package routing and timing attribution.

## Task 1: Relocate the suite and its callers together

- [ ] Save `scripts/ops/test-inventory.sh go .` outside the worktree.
- [ ] Use `test/repo` in `cmd/evener-cilanes/plan_test.go`, `gaterootshards_test.go` and `ci_lane_parts_test.go`. Run `go test -short . ./cmd/evener-cilanes` with `-run 'RootPackage|RootRestPackages|CIRootLanes'` to expose routing failures.
- [ ] Move the root `*_test.go` files. Run a repo test before and after setting the working directory to `../..` in `TestMain` to verify path resolution.
- [ ] Update the classifier in `cmd/evener-cilanes`, separate the module prefix from the repo package in `scripts/lib/gate-root-shards.sh`, and move both keys in `testing-budget.json` without changing their values.
- [ ] Document placement in `docs/developing-evener/testing.md` and fix the hook command in `README.md` there.
- [ ] Compare `scripts/ops/test-inventory.sh go test/repo` to the saved inventory with the script's `diff` command. Expect no differences. Run `go test ./test/repo ./cmd/evener-cilanes` and `make lint-changed`, check the budget keys and review the renames before submitting.
