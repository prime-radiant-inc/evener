package gate

import (
	"slices"

	"primeradiant.com/evener/cmd/evener-cilanes/reach"
)

// gateBinaryPackage is the command that runs the split jobs' tests.
const gateBinaryPackage = "cmd/evener-dev/gatebin"

// catalog lists the lanes whose results the gate needs: every lane, with the
// binary that runs its tests among what a split job builds. The pull request
// plan leaves that binary out and says why it may; here nothing would run a
// lane that is skipped wrongly.
var catalog = func() []reach.Lane {
	lanes := slices.Clone(reach.Catalog)
	for i, l := range lanes {
		if slices.Contains([]string{"race-root-parts", "race-module-shards", "tests-parts"}, l.Job) {
			lanes[i].Builds = append(slices.Clone(l.Builds), gateBinaryPackage)
		}
	}
	return lanes
}()

// neverReused are the jobs whose result no other run's stands for: the base, a
// label, a review, a dispatch input or the results of the same run's other jobs
// decide it as well as the tree. The runner, the network and the clock can
// decide any result, and passLifetime bounds them.
var neverReused = []string{"go-dependency-review", "timing-budget"}

// outsideMergeGroups is the condition of a job that merge groups skip.
const outsideMergeGroups = "${{ !cancelled() && github.event_name != 'merge_group' }}"

// machinery decides which checks run and how, and so could make any check
// pass. A tree whose machinery is not main's reuses nothing.
var machinery = []string{".github", "Makefile", "make", "scripts", "cmd/evener-cilanes", "cmd/evener-gate"}
