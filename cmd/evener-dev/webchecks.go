package dev

// web-checks is the frontend's single gate (make test-web): typecheck, unit
// tests and lint, through the shared web gate (webgate.go). The three are
// independent readers of the same sources, so they run at once and the wall
// time is the slowest one (vitest) rather than the sum. scripts/web/test-web.sh
// execs it. CI splits the gate over runners with a part argument
// (make test-web WEB_PART=): "checks" runs everything but the vitest suite, and
// k/n runs the k-th of vitest's n shards of that suite.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// webChecks are the checks in verdict order; each is `npm run <check>`.
var webChecks = []string{"typecheck", "test", "lint"}

// The "test" script is check-package-tests, then test:unit (the vitest run),
// then test:scripts, so webSupportChecks and every shard of vitestCheck
// together run what webChecks runs.
const vitestCheck = "test:unit"

var webSupportChecks = []string{"typecheck", "check-package-tests", "test:scripts", "lint"}

// newWebChecksGate is the web checks gate; the caller supplies where it runs
// (see runWebGate).
func newWebChecksGate() *webGate {
	return &webGate{
		name:         "web-checks",
		checks:       webChecks,
		spec:         func(check, root string) guardSpec { return webCheckSpec(check, root) },
		slots:        len(webChecks),
		checkTimeout: defaultCheckTimeout,
	}
}

// newWebPartGate is the web checks gate cut to one runner's part.
func newWebPartGate(part string) (*webGate, error) {
	gate := newWebChecksGate()
	switch {
	case part == "checks":
		gate.checks = webSupportChecks
	case strings.Contains(part, "/"):
		// vitest refuses a malformed shard itself.
		gate.checks = []string{vitestCheck}
		gate.spec = func(check, root string) guardSpec {
			return webCheckSpec(check, root, "--shard="+part)
		}
	default:
		return nil, fmt.Errorf("web-checks: the part must be checks or k/n (got %q)", part)
	}
	gate.slots = len(gate.checks)
	return gate, nil
}

// webCheckSpec runs check in the frontend with private HOME, TMPDIR and XDG
// roots under root, its own scratch directory, Vite's dep cache inside that
// root, and Node's compile cache off. vitestFlags go to the vitest run.
func webCheckSpec(check, root string, vitestFlags ...string) guardSpec {
	argv := []string{"npm", "run", check}
	if check == "test" || check == vitestCheck {
		// The timing ratchet reads the frontend's durations from the same vitest
		// run the gate already pays for (issue #144): EVENER_WEB_VITEST_JSON names
		// a file to receive vitest's JSON reporter, while the default reporter
		// keeps the human log. `npm run test -- ...` forwards the flags to vitest
		// (the script hands "$@" through), and the test check's own package.json
		// script only ever adds them to vitest, never to the node helper tests.
		if out := os.Getenv("EVENER_WEB_VITEST_JSON"); out != "" {
			vitestFlags = append(vitestFlags, "--reporter=default", "--reporter=json", "--outputFile.json="+out)
		}
		if len(vitestFlags) > 0 {
			argv = append(append(argv, "--"), vitestFlags...)
		}
	}
	return guardSpec{
		name: check,
		argv: argv,
		dir:  frontendDir,
		env: []string{
			"HOME=" + filepath.Join(root, "home"),
			"TMPDIR=" + filepath.Join(root, "tmp"),
			"XDG_CONFIG_HOME=" + filepath.Join(root, "xdg-config"),
			"XDG_CACHE_HOME=" + filepath.Join(root, "xdg-cache"),
			"XDG_STATE_HOME=" + filepath.Join(root, "xdg-state"),
			// Vite's dep-optimizer cache would otherwise land in the checkout's
			// .vite-cache, which a read-only checkout denies (issue #4193). The
			// root already holds a "vite-cache" dir (guardDirs).
			"EVENER_FRONTEND_VITE_CACHE_DIR=" + filepath.Join(root, "vite-cache"),
			"NODE_DISABLE_COMPILE_CACHE=1",
		},
		// npm exits on TERM without stopping the script's children (tsc,
		// vitest and its workers, biome), which an interrupt would orphan.
		group: true,
	}
}

// runWebChecks is `evener-dev dev web-checks [PART]`, run from the repository
// root; without a part it runs the whole gate.
func runWebChecks(args []string) int {
	if len(args) > 1 {
		_, _ = fmt.Fprintln(os.Stderr, "usage: evener-dev dev web-checks [checks|k/n]")
		return 2
	}
	gate := newWebChecksGate()
	if len(args) == 1 {
		var err error
		if gate, err = newWebPartGate(args[0]); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
	}
	return runWebGate(gate, "evener-test-web")
}
