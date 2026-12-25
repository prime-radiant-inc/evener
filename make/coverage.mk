.PHONY: e2e-cover coverage coverage-gaps coverage-history

# e2e-cover measures END-TO-END coverage of the real evener binary via
# `go build -cover` + GOCOVERDIR — the main()/CLI/dispatch/serve paths unit tests
# structurally can't reach. --merge-unit unions it with the unit profile for a
# combined whole-repo number; EVENER_E2E_LIVE=1 additionally runs the live provider
# scripts (needs real credentials). Local/on-demand, not a gate.
## Measure end-to-end coverage of the real evener binary via
## `go build -cover` + GOCOVERDIR, unioned with the unit profile.
## EVENER_E2E_LIVE=1 additionally runs the live provider scripts. Local and
## on-demand, not a gate.
e2e-cover:
	@scripts/coverage/e2e-cover.sh --merge-unit

# coverage is the repo's one coverage report: per area, what the ordinary test
# track reaches, and what it reaches together with the deterministic fuzz-seed
# replay. Bare invocation reports; AREA= narrows it; CHECK=1 fails on a drop
# below scripts/coverage/coverage-floors.txt; BLESS=1 raises floors. The
# counting arithmetic is pinned by internal/devtool/covstmt's tests plus the
# `evener-dev dev covstmt` contract test in cmd/evener-dev; the areas, and the
# rule for when a row may print a percentage, by the root package's
# coverage_floor_script_test.go, which runs the real script on a small
# workspace.
## The repo's one coverage report, one row per area: agent, hub, CLI and
## server, llm, the small modules, web, the shared client and the iOS kit.
## proves: Statement coverage per area reached by the ordinary test track,
##   with the deterministic fuzz-seed replay added in a second column, and
##   line coverage for web, the shared client and the iOS kit.
## trigger: Local/on-demand; a report, never a merge gate (heavier than make
##   test). AREA="agent llm" to narrow; CHECK=1 to compare with the floors in
##   scripts/coverage/coverage-floors.txt; BLESS=1 to raise them.
## requires: Deterministic; no provider calls. The iOS kit row needs a Mac
##   with Xcode. The fuzz half replays
##   committed seed corpora only (go test without -fuzz), never a search.
## fails-when: A row's tests failed, timed out or wrote no coverage: that
##   row prints no percentage. Under CHECK=1, also when a row falls below its
##   floor beyond the tolerance band.
coverage: $(if $(or $(if $(AREA),,all),$(filter web client,$(AREA))),web-preflight)
	@scripts/coverage/coverage-floor.sh $(if $(AREA),--area "$(AREA)") $(if $(CHECK),--check) $(if $(BLESS),--bless) $(COV_ARGS)

# coverage-gaps ranks where a coverage profile's UNCOVERED statements are, by
# count rather than percentage, so coverage work targets the largest real gaps.
# Takes a profile: `make coverage-gaps PROFILE=path/to.cov GAP_ARGS="--by file"`.
## Rank a coverage profile's uncovered statements by count, not percentage,
## so coverage work targets the largest real gaps.
## Takes a profile: `make coverage-gaps PROFILE=path/to.cov GAP_ARGS="--by file"`.
coverage-gaps:
	@scripts/coverage/coverage-gaps.sh $(PROFILE) $(GAP_ARGS)

## List the numbers the nightly coverage workflow posted on main, newest first.
## Needs a signed-in gh; `make coverage-history RUNS=60` goes further back.
coverage-history:
	@scripts/coverage/coverage-history.sh $(RUNS)
