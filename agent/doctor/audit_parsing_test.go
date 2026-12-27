package doctor

import (
	"strings"
	"testing"
)

func TestParseRunbook_AuditBlockAndManualSteps(t *testing.T) {
	rb := mustParseFixtureRunbook(t)
	if len(rb.Checks) != 2 {
		t.Fatalf("Checks = %d, want 2: %+v", len(rb.Checks), rb.Checks)
	}

	c0 := rb.Checks[0]
	if c0.Title != "Run-timeout jobs wasting budget" || c0.Severity != "high" || c0.Category != "timeout" {
		t.Errorf("check[0] = %+v", c0)
	}
	if len(c0.Conditions) != 1 || c0.Conditions[0].Metric != "jobs.run_timeout" || c0.Conditions[0].Op != ">=" {
		t.Errorf("check[0].Conditions = %+v", c0.Conditions)
	}
	if c0.SuggestedFix != "diagnosis" {
		t.Errorf("check[0].SuggestedFix = %q, want default diagnosis", c0.SuggestedFix)
	}

	c1 := rb.Checks[1]
	if c1.Title != "Long identical-error tool-call run" || c1.Severity != "medium" || c1.Category != "provider_error" {
		t.Errorf("check[1] = %+v", c1)
	}
	if len(c1.Conditions) != 2 {
		t.Fatalf("check[1].Conditions = %d, want 2 (the \"all\" compound form)", len(c1.Conditions))
	}
	if c1.Conditions[0].Metric != "longest_identical_run.errors" || c1.Conditions[1].Metric != "longest_identical_run.length" {
		t.Errorf("check[1].Conditions = %+v", c1.Conditions)
	}

	if len(rb.ManualSteps) != 1 {
		t.Fatalf("ManualSteps = %v, want exactly 1 (the prose step must never be silently skipped)", rb.ManualSteps)
	}
	if !strings.Contains(rb.ManualSteps[0], "Review any flagged session") {
		t.Errorf("ManualSteps[0] = %q", rb.ManualSteps[0])
	}
}

// TestParseRunbook_WrappedBulletJoinsContinuationLines is the final-review
// I2 fix: a CLASSIFY bullet wrapped across several physical lines (every
// standing runbook's prose bullets are written this way) must survive whole
// as one ManualStep, not get truncated to its first line.
func TestParseRunbook_WrappedBulletJoinsContinuationLines(t *testing.T) {
	md := `# Runbook: wrapped

## HEALTHY
- fine

## INSPECT
` + "```" + `
evener-doctor transcript <selector> --health --json
` + "```" + `

## CLASSIFY
- Read the flagged session's transcript around the identical run
  (` + "`evener-doctor transcript <sel> --format outline`" + `) to confirm the
  calls really are identical retries, not a legitimate scripted retry.
- A run below the threshold is not a Finding.
`
	rb, err := ParseRunbook("wrapped", []byte(md))
	if err != nil {
		t.Fatal(err)
	}
	if len(rb.ManualSteps) != 2 {
		t.Fatalf("ManualSteps = %v, want exactly 2", rb.ManualSteps)
	}
	want := "Read the flagged session's transcript around the identical run (`evener-doctor transcript <sel> --format outline`) to confirm the calls really are identical retries, not a legitimate scripted retry."
	if rb.ManualSteps[0] != want {
		t.Errorf("ManualSteps[0] = %q, want %q", rb.ManualSteps[0], want)
	}
	if rb.ManualSteps[1] != "A run below the threshold is not a Finding." {
		t.Errorf("ManualSteps[1] = %q", rb.ManualSteps[1])
	}
}

func TestParseRunbook_EmptyRunbookErrors(t *testing.T) {
	if _, err := ParseRunbook("empty", []byte("# Runbook: empty\n\nnothing here\n")); err == nil {
		t.Fatal("want error: no audit: block and no CLASSIFY prose, so nothing is audit-executable")
	}
}

// TestParseRunbook_DuplicateTitleDifferentCategoryIsAllowed proves the
// uniqueness constraint is scoped to (category, title), not title alone --
// two checks with the same title but different categories don't collide,
// since auditSignature includes category.
func TestParseRunbook_DuplicateTitleDifferentCategoryIsAllowed(t *testing.T) {
	ok := "## CLASSIFY\n```yaml\n" +
		"audit:\n" +
		"  - title: \"Budget waste\"\n" +
		"    severity: high\n" +
		"    category: timeout\n" +
		"    metric: jobs.run_timeout\n" +
		"    op: \">=\"\n" +
		"    value: 5\n" +
		"  - title: \"Budget waste\"\n" +
		"    severity: medium\n" +
		"    category: provider_error\n" +
		"    metric: longest_identical_run.length\n" +
		"    op: \">=\"\n" +
		"    value: 3\n" +
		"```\n"
	rb, err := ParseRunbook("ok", []byte(ok))
	if err != nil {
		t.Fatal(err)
	}
	if len(rb.Checks) != 2 {
		t.Fatalf("Checks = %d, want 2 (same title, different category, not a collision)", len(rb.Checks))
	}
}

// An audit check the doctor could not evaluate as written fails the whole
// runbook parse rather than silently checking nothing.
func TestParseRunbookRejectsAnInvalidCheck(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name            string
		runbookName     string
		content         string
		wantErrContains []string
	}{
		{name: "missing title", runbookName: "bad", content: "## CLASSIFY\n```yaml\naudit:\n  - severity: high\n    category: timeout\n    metric: jobs.run_timeout\n    op: \">=\"\n    value: 5\n```\n"},
		{name: "invalid suggested_fix", runbookName: "bad", content: "## CLASSIFY\n```yaml\naudit:\n  - title: x\n    severity: high\n    category: timeout\n    suggested_fix: unknown\n    metric: jobs.run_timeout\n    op: \">=\"\n    value: 5\n```\n"},
		{name: "missing metric", runbookName: "bad", content: "## CLASSIFY\n```yaml\naudit:\n  - title: x\n    severity: high\n    category: timeout\n    op: \">=\"\n    value: 5\n```\n"},
		{name: "both metric and all", runbookName: "bad", content: "## CLASSIFY\n```yaml\naudit:\n  - title: x\n    severity: high\n    category: timeout\n    metric: jobs.run_timeout\n    op: \">=\"\n    value: 5\n    all:\n      - metric: longest_identical_run.length\n        op: \">=\"\n        value: 3\n```\n"},
		{name: "all condition missing metric", runbookName: "bad", content: "## CLASSIFY\n```yaml\naudit:\n  - title: x\n    severity: high\n    category: timeout\n    all:\n      - op: \">=\"\n        value: 3\n```\n"},
		{name: "missing category", runbookName: "bad", content: "## CLASSIFY\n```yaml\naudit:\n  - title: x\n    severity: high\n    metric: jobs.run_timeout\n    op: \">=\"\n    value: 5\n```\n"},
		{name: "invalid severity", runbookName: "bad", content: "## CLASSIFY\n```yaml\naudit:\n  - title: x\n    severity: extreme\n    category: timeout\n    metric: jobs.run_timeout\n    op: \">=\"\n    value: 5\n```\n"},
		{name: "invalid op", runbookName: "bad", content: "## CLASSIFY\n```yaml\naudit:\n  - title: x\n    severity: high\n    category: timeout\n    metric: jobs.run_timeout\n    op: \"~=\"\n    value: 5\n```\n"},
		{
			// auditSignature keys on (category, title), so two checks sharing
			// that pair would silently collapse into one Finding at audit
			// time -- the second check's tripped sessions merging into the
			// first's evidence and freezing the wrong severity. That must be
			// caught at parse time instead.
			name:        "duplicate category and title",
			runbookName: "dup",
			content: "## CLASSIFY\n```yaml\naudit:\n" +
				"  - title: \"Run-timeout jobs wasting budget\"\n" +
				"    severity: high\n" +
				"    category: timeout\n" +
				"    metric: jobs.run_timeout\n" +
				"    op: \">=\"\n" +
				"    value: 5\n" +
				"  - title: \"Run-timeout jobs wasting budget\"\n" +
				"    severity: medium\n" +
				"    category: timeout\n" +
				"    metric: jobs.other_reason\n" +
				"    op: \">=\"\n" +
				"    value: 1\n" +
				"```\n",
			wantErrContains: []string{"duplicate", "Run-timeout jobs wasting budget", "timeout", "high", "medium"},
		},
		{
			// An audit: block must live inside CLASSIFY, per
			// writing-runbooks.md -- one placed elsewhere (e.g. under INSPECT)
			// must be caught loudly, not silently accepted.
			name:        "audit block outside classify",
			runbookName: "misplaced",
			content: "## INSPECT\n```yaml\naudit:\n" +
				"  - title: x\n" +
				"    severity: high\n" +
				"    category: timeout\n" +
				"    metric: jobs.run_timeout\n" +
				"    op: \">=\"\n" +
				"    value: 5\n" +
				"```\n",
			wantErrContains: []string{"CLASSIFY"},
		},
		{
			// inClassify starts false, so an audit: block appearing before
			// any "## " heading at all must error rather than accept a block
			// with no section context.
			name:        "audit block with no heading",
			runbookName: "no-heading",
			content: "```yaml\n" +
				"audit:\n" +
				"  - title: x\n" +
				"    severity: high\n" +
				"    category: timeout\n" +
				"    metric: jobs.run_timeout\n" +
				"    op: \">=\"\n" +
				"    value: 5\n" +
				"```\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseRunbook(tc.runbookName, []byte(tc.content))
			if err == nil {
				t.Fatal("ParseRunbook accepted the invalid check")
			}
			for _, want := range tc.wantErrContains {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error should mention %q, got: %v", want, err)
				}
			}
		})
	}
}

// An audit fence with no entries, or with no audit key at all, is not an audit
// block.
func TestParseAuditFenceEmptyList(t *testing.T) {
	t.Parallel()
	if _, found := parseAuditFence("audit: []"); found {
		t.Fatal("empty audit list should not be found")
	}
	if _, found := parseAuditFence("other: value"); found {
		t.Fatal("non-audit YAML should not be found")
	}
}

// A non-indented prose line closes the open manual step, so an indented line
// after the prose is not folded into that step.
func TestParseRunbookDefaultStepReset(t *testing.T) {
	t.Parallel()
	content := []byte("## CLASSIFY\n" +
		"- A manual step.\n" +
		"Some prose line that is not a bullet.\n" +
		"  indented after the prose.\n")
	rb, err := ParseRunbook("step-reset-test", content)
	if err != nil {
		t.Fatalf("ParseRunbook: %v", err)
	}
	if len(rb.ManualSteps) != 1 || rb.ManualSteps[0] != "A manual step." {
		t.Fatalf("manual steps = %q, want only the bullet's own text", rb.ManualSteps)
	}
}
