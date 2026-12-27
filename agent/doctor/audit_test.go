package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/apilog"
)

// fixtureRunbookMD is the Task 3 Step 1 fixture runbook: two mechanical
// checks (a single-condition threshold and a compound "all" threshold) plus
// one CLASSIFY prose bullet that only an LLM operator can judge — exercising
// dedup, the summary table, contract-valid Finding JSON, and the
// never-silently-skipped manual step in one document.
const fixtureRunbookMD = `# Runbook: fixture-runbook

**Question:** did this session waste budget on run-timeout jobs, or get stuck
in a long identical-error tool-call loop?

## HEALTHY
- No run_timeout terminal jobs at or above the threshold.
- No identical-error tool-call run at or above the threshold.

## INSPECT
` + "```" + `
evener-doctor transcript <selector> --health --json
` + "```" + `

## CLASSIFY
` + "```" + `yaml
audit:
  - title: "Run-timeout jobs wasting budget"
    severity: high
    category: timeout
    metric: jobs.run_timeout
    op: ">="
    value: 5
  - title: "Long identical-error tool-call run"
    severity: medium
    category: provider_error
    all:
      - metric: longest_identical_run.errors
        op: "=="
        value: true
      - metric: longest_identical_run.length
        op: ">="
        value: 3
` + "```" + `
- Review any flagged session's transcript manually to confirm root cause before filing a fix.
`

func mustParseFixtureRunbook(t *testing.T) Runbook {
	t.Helper()
	rb, err := ParseRunbook("fixture-runbook", []byte(fixtureRunbookMD))
	if err != nil {
		t.Fatal(err)
	}
	return rb
}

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

func TestParseRunbook_MissingCategoryErrors(t *testing.T) {
	bad := "## CLASSIFY\n```yaml\naudit:\n  - title: x\n    severity: high\n    metric: jobs.run_timeout\n    op: \">=\"\n    value: 5\n```\n"
	if _, err := ParseRunbook("bad", []byte(bad)); err == nil {
		t.Fatal("want error for missing category")
	}
}

func TestParseRunbook_InvalidSeverityErrors(t *testing.T) {
	bad := "## CLASSIFY\n```yaml\naudit:\n  - title: x\n    severity: extreme\n    category: timeout\n    metric: jobs.run_timeout\n    op: \">=\"\n    value: 5\n```\n"
	if _, err := ParseRunbook("bad", []byte(bad)); err == nil {
		t.Fatal("want error for invalid severity")
	}
}

func TestParseRunbook_InvalidOpErrors(t *testing.T) {
	bad := "## CLASSIFY\n```yaml\naudit:\n  - title: x\n    severity: high\n    category: timeout\n    metric: jobs.run_timeout\n    op: \"~=\"\n    value: 5\n```\n"
	if _, err := ParseRunbook("bad", []byte(bad)); err == nil {
		t.Fatal("want error for invalid op")
	}
}

func TestParseRunbook_EmptyRunbookErrors(t *testing.T) {
	if _, err := ParseRunbook("empty", []byte("# Runbook: empty\n\nnothing here\n")); err == nil {
		t.Fatal("want error: no audit: block and no CLASSIFY prose, so nothing is audit-executable")
	}
}

// TestParseRunbook_DuplicateCategoryTitleErrors is the fix-round-1 Important
// finding's regression test: auditSignature keys on (category, title), so
// two checks sharing that pair would silently collapse into one Finding at
// audit time -- the second check's tripped sessions merging into the
// first's evidence and freezing the wrong severity. That must be caught at
// parse time instead.
func TestParseRunbook_DuplicateCategoryTitleErrors(t *testing.T) {
	bad := "## CLASSIFY\n```yaml\n" +
		"audit:\n" +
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
		"```\n"
	_, err := ParseRunbook("dup", []byte(bad))
	if err == nil {
		t.Fatal("want error for duplicate (category, title) pair")
	}
	if !strings.Contains(err.Error(), "duplicate") {
		t.Errorf("error should say duplicate, got: %v", err)
	}
	for _, want := range []string{"Run-timeout jobs wasting budget", "timeout", "high", "medium"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should name both colliding checks (want %q), got: %v", want, err)
		}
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

// TestParseRunbook_AuditBlockOutsideClassifyErrors is the fix-round-1 Minor
// finding's regression test: an audit: block must live inside CLASSIFY, per
// writing-runbooks.md -- one placed elsewhere (e.g. under INSPECT) must be
// caught loudly, not silently accepted.
func TestParseRunbook_AuditBlockOutsideClassifyErrors(t *testing.T) {
	bad := "## INSPECT\n```yaml\n" +
		"audit:\n" +
		"  - title: x\n" +
		"    severity: high\n" +
		"    category: timeout\n" +
		"    metric: jobs.run_timeout\n" +
		"    op: \">=\"\n" +
		"    value: 5\n" +
		"```\n"
	_, err := ParseRunbook("misplaced", []byte(bad))
	if err == nil {
		t.Fatal("want error: audit: block outside CLASSIFY")
	}
	if !strings.Contains(err.Error(), "CLASSIFY") {
		t.Errorf("error should name CLASSIFY, got: %v", err)
	}
}

// TestParseRunbook_AuditBlockWithNoHeadingErrors covers the no-heading-yet
// case (an audit: block appearing before any "## " heading at all) --
// inClassify starts false, so this must also error rather than accepting a
// block with no section context.
func TestParseRunbook_AuditBlockWithNoHeadingErrors(t *testing.T) {
	bad := "```yaml\n" +
		"audit:\n" +
		"  - title: x\n" +
		"    severity: high\n" +
		"    category: timeout\n" +
		"    metric: jobs.run_timeout\n" +
		"    op: \">=\"\n" +
		"    value: 5\n" +
		"```\n"
	_, err := ParseRunbook("no-heading", []byte(bad))
	if err == nil {
		t.Fatal("want error: audit: block with no CLASSIFY heading in scope")
	}
}

// TestMetricSourceResolve_TrailingJunkIsLoudError is the final-review minor
// fix: writing-runbooks.md promises a malformed metric path is a loud
// parse/eval error, never a silent zero. Trailing junk on a scalar metric
// (no sub-path of its own) and on jobs.zero_output_terminal (a scalar
// wrapped inside the jobs.* namespace) both used to resolve silently via
// the jobs map's zero-value-on-miss behavior; both must now error.
func TestMetricSourceResolve_TrailingJunkIsLoudError(t *testing.T) {
	src := metricSource{health: HealthResult{Jobs: JobsHealth{ByTerminalReason: map[string]int{}}}}
	for _, path := range []string{
		"truncation_warnings.junk",
		"stale_notifications.x",
		"user_corrections.x",
		"jobs.zero_output_terminal.x",
	} {
		if _, err := src.resolve(path); err == nil {
			t.Errorf("resolve(%q): want error, got nil", path)
		}
	}
	// A legitimate jobs.<reason> path (a reason name is just a bare string,
	// never dotted) still resolves, silently zero when absent.
	if v, err := src.resolve("jobs.run_timeout"); err != nil || v != 0 {
		t.Errorf("resolve(\"jobs.run_timeout\") = %v, %v; want 0, nil", v, err)
	}
}

// fiveRunTimeoutJobsFor builds five terminal, zero-output run_timeout jobs
// owned by sid -- enough to trip the fixture's `jobs.run_timeout >= 5` check.
func fiveRunTimeoutJobsFor(sid string) []jobstore.Event {
	var events []jobstore.Event
	exitTimeout := -1
	for i := range 5 {
		id := fmt.Sprintf("job_%s_%d", sid, i)
		events = append(events,
			jobstore.Event{Kind: jobstore.EventJobStarted, JobID: id, Type: jobstore.JobShell, Command: "x",
				OwnerSessionID: sid, VisibleToSession: sid, StartedAt: &jobStartedAt},
			jobstore.Event{Kind: jobstore.EventJobFinished, JobID: id, Status: jobstore.StatusStopped, Reason: "run_timeout",
				ExitCode: &exitTimeout, EndedAt: &jobEndedAt, OutputBytes: 0},
		)
	}
	return events
}

// fourIdenticalFailingShellTurns builds four identical, failing "shell"
// tool-call turns -- enough to trip the fixture's
// `longest_identical_run.errors && length >= 3` compound check.
func fourIdenticalFailingShellTurns() []schema.Turn {
	var turns []schema.Turn
	for i := range 4 {
		id := fmt.Sprintf("c%d", i)
		turns = append(turns,
			schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
				healthToolCall(id, "shell", `{"cmd":"flaky"}`),
			}}),
			schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
				healthToolResult(id, "shell", "boom", true),
			}}),
		)
	}
	return turns
}

func oneCleanReadFileTurns() []schema.Turn {
	return []schema.Turn{
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{
			healthToolCall("h1", "read_file", `{"path":"a"}`),
		}}),
		schema.NewTurn(schema.TurnToolResults, llm.Message{Role: llm.RoleTool, Content: []llm.ContentPart{
			healthToolResult("h1", "read_file", "ok", false),
		}}),
	}
}

func writeAuditSession(t *testing.T, bucket, sid string, turns []schema.Turn, jobEvents []jobstore.Event) {
	t.Helper()
	writeRichSession(t, bucket, sid, turns, nil, schema.SessionMeta{})
	jobsPath := filepath.Join(bucket, "sessions", sid, "jobs.jsonl")
	writeFile(t, jobsPath, "")
	if len(jobEvents) > 0 {
		writeJobsEvents(t, jobsPath, jobEvents)
	}
}

// auditFixture builds the Task 3 Step 1 two-session set: tripSID trips BOTH
// fixture checks (five run_timeout jobs, a four-call identical failing
// shell run), healthySID trips neither.
func auditFixture(t *testing.T) (base, tripSID, healthySID string) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	tripSID, healthySID = sidA, sidB

	writeAuditSession(t, bucket, tripSID, fourIdenticalFailingShellTurns(), fiveRunTimeoutJobsFor(tripSID))
	writeAuditSession(t, bucket, healthySID, oneCleanReadFileTurns(), nil)

	return base, tripSID, healthySID
}

// runFixtureAudit parses the fixture runbook and audits base with opts,
// failing the test on any audit error.
func runFixtureAudit(t *testing.T, base string, opts AuditOpts) AuditResult {
	t.Helper()
	res, err := RunAudit(context.Background(), base, mustParseFixtureRunbook(t), opts)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// runTimeoutFinding returns the fixture runbook's run-timeout Finding — the
// one check every seeded session trips — failing the test when it is absent.
func runTimeoutFinding(t *testing.T, res AuditResult) *Finding {
	t.Helper()
	for i := range res.Findings {
		if strings.Contains(res.Findings[i].Title, "Run-timeout") {
			return &res.Findings[i]
		}
	}
	t.Fatalf("no run-timeout finding: %+v", res.Findings)
	return nil
}

// dualMetricRunbookMD has one check on APILogTotals and one on APIHealthResult,
// so RunAudit needs both metric families from the same API log.
const dualMetricRunbookMD = `# Runbook: dual-metric-fixture

**Question:** does this session show API calls and recorded-empty responses?

## HEALTHY
- No API calls, no recorded-empty responses.

## INSPECT
` + "```" + `
evener-doctor apilog <selector> --health --json
` + "```" + `

## CLASSIFY
` + "```" + `yaml
audit:
  - title: "Any API calls"
    severity: low
    category: provider_error
    metric: apilog.calls
    op: ">="
    value: 1
  - title: "Recorded-empty response"
    severity: low
    category: provider_error
    metric: apilog.recorded_empty
    op: ">="
    value: 1
` + "```" + `
`

// writeDualMetricSession writes a session that trips both dualMetricRunbookMD
// checks: one successful attempt recorded as empty, with its settlement.
func writeDualMetricSession(t *testing.T, bucket, sid string) {
	t.Helper()
	attempt := apiHealthAttempt("ag_"+sid, 1, apilog.AttemptSuccess)
	attempt.Response = &apilog.APIAttemptResponse{
		StatusCode:    new(200),
		Body:          apilog.EncodeBody([]byte("{}")),
		TextLength:    new(0),
		ToolCallCount: new(0),
	}
	writeRichSession(t, bucket, sid, nil, []apilog.APILogRecord{attempt, doctorSettlement(attempt, 1)}, schema.SessionMeta{})
}

func TestRunAuditEnumeratesBucketsOnce(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sids := []string{sidA, sidB, sidC}
	for _, sid := range sids {
		writeDualMetricSession(t, bucket, sid)
	}
	rb, err := ParseRunbook("api-health-fixture", []byte(apiHealthAuditRunbookMD))
	if err != nil {
		t.Fatal(err)
	}

	originalGlob := globProjectBuckets
	globs := 0
	globProjectBuckets = func(pattern string) ([]string, error) {
		globs++
		return originalGlob(pattern)
	}
	t.Cleanup(func() { globProjectBuckets = originalGlob })

	res, err := RunAudit(context.Background(), base, rb, AuditOpts{Sessions: sids})
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionsChecked != len(sids) {
		t.Fatalf("SessionsChecked = %d, want %d: %+v", res.SessionsChecked, len(sids), res.Unreadable)
	}
	if globs != 1 {
		t.Fatalf("project bucket enumerations = %d, want 1 for the whole audit", globs)
	}
}

func TestRunAuditEvaluatesBothAPIMetricFamilies(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sids := []string{sidA, sidB, sidC}
	for _, sid := range sids {
		writeDualMetricSession(t, bucket, sid)
	}
	rb, err := ParseRunbook("dual-metric-fixture", []byte(dualMetricRunbookMD))
	if err != nil {
		t.Fatal(err)
	}
	if !rb.needsAPILog() || !rb.needsAPIHealth() {
		t.Fatalf("fixture runbook must need both API metric families (log=%t health=%t)", rb.needsAPILog(), rb.needsAPIHealth())
	}

	res, err := RunAudit(context.Background(), base, rb, AuditOpts{Sessions: sids})
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionsChecked != len(sids) {
		t.Fatalf("SessionsChecked = %d, want %d: %+v", res.SessionsChecked, len(sids), res.Unreadable)
	}
	wantTitles := map[string]bool{"Any API calls": false, "Recorded-empty response": false}
	for _, f := range res.Findings {
		if _, ok := wantTitles[f.Title]; ok {
			wantTitles[f.Title] = true
		}
	}
	for title, tripped := range wantTitles {
		if !tripped {
			t.Errorf("check %q did not trip: %+v", title, res.Findings)
		}
	}
}

// writeDuplicateSIDAuditSessions seeds the same session id, tripping the
// fixture's run-timeout check, into two named project buckets.
func writeDuplicateSIDAuditSessions(t *testing.T, base, nameA, nameB, sid string) {
	t.Helper()
	for _, name := range []string{nameA, nameB} {
		writeAuditSession(t, stateHomeBucket(base, name), sid, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(sid))
	}
}

// seedRunTimeoutSessions writes n distinct sessions that each trip the
// fixture runbook's run-timeout check into bucket, returning their sids.
func seedRunTimeoutSessions(t *testing.T, bucket string, n int) []string {
	t.Helper()
	sids := make([]string, n)
	for i := range sids {
		sids[i] = newSessionsTestSID(t)
		writeAuditSession(t, bucket, sids[i], oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(sids[i]))
	}
	return sids
}

func TestRunAudit_DedupAndSummary(t *testing.T) {
	base, tripSID, healthySID := auditFixture(t)

	res := runFixtureAudit(t, base, AuditOpts{Sessions: []string{tripSID, healthySID}})
	if res.SessionsChecked != 2 {
		t.Fatalf("SessionsChecked = %d, want 2", res.SessionsChecked)
	}
	if len(res.Unreadable) != 0 {
		t.Fatalf("Unreadable = %+v, want none", res.Unreadable)
	}
	if len(res.Findings) != 2 {
		t.Fatalf("Findings = %d, want 2 (one per tripped check): %+v", len(res.Findings), res.Findings)
	}
	for _, f := range res.Findings {
		if len(f.Evidence.SessionRefs) != 1 || !strings.Contains(f.Evidence.SessionRefs[0], tripSID) {
			t.Errorf("finding %q sessionRefs = %v, want exactly one ref naming %s", f.Title, f.Evidence.SessionRefs, tripSID)
		}
		if f.Signature == "" {
			t.Errorf("finding %q missing signature", f.Title)
		}
		if f.Category == "" {
			t.Errorf("finding %q missing category", f.Title)
		}
		if f.Evidence.DoctorCommand == "" {
			t.Errorf("finding %q missing evidence.doctorCommand", f.Title)
		}
		if f.SuggestedFix.Type != "diagnosis" {
			t.Errorf("finding %q suggestedFix.type = %q, want diagnosis", f.Title, f.SuggestedFix.Type)
		}
	}
	if len(res.Summary) != 2 {
		t.Fatalf("Summary = %d rows, want 2", len(res.Summary))
	}
	for _, s := range res.Summary {
		if s.Sessions != 1 {
			t.Errorf("summary %q sessions = %d, want 1", s.Title, s.Sessions)
		}
	}
	if len(res.Manual) != 1 {
		t.Fatalf("Manual = %v, want the runbook's one prose step surfaced, never silently skipped", res.Manual)
	}
}

func TestRunAudit_HealthySessionEmitsZeroFindings(t *testing.T) {
	base, _, healthySID := auditFixture(t)
	res := runFixtureAudit(t, base, AuditOpts{Sessions: []string{healthySID}})
	if len(res.Findings) != 0 {
		t.Errorf("Findings = %+v, want none — a healthy run emits zero findings", res.Findings)
	}
}

// TestRunAudit_DedupAcrossMultipleSessions is the load-bearing dedup
// assertion beyond the brief's baseline: a third session trips only the
// run_timeout check, so that Finding's evidence must list BOTH sessions
// (one Finding, N affected sessions), while the identical-run Finding still
// lists only tripSID.
func TestRunAudit_DedupAcrossMultipleSessions(t *testing.T) {
	base, tripSID, healthySID := auditFixture(t)
	bucket := stateHomeBucket(base, hash1)
	thirdSID := newSessionsTestSID(t)
	writeAuditSession(t, bucket, thirdSID, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(thirdSID))

	res := runFixtureAudit(t, base, AuditOpts{Sessions: []string{tripSID, healthySID, thirdSID}})
	if res.SessionsChecked != 3 {
		t.Fatalf("SessionsChecked = %d, want 3", res.SessionsChecked)
	}

	var runTimeout, identicalRun *Finding
	for i := range res.Findings {
		switch {
		case strings.Contains(res.Findings[i].Title, "Run-timeout"):
			runTimeout = &res.Findings[i]
		case strings.Contains(res.Findings[i].Title, "identical-error"):
			identicalRun = &res.Findings[i]
		}
	}
	if runTimeout == nil {
		t.Fatalf("no run-timeout finding: %+v", res.Findings)
	}
	if len(runTimeout.Evidence.SessionRefs) != 2 {
		t.Errorf("run-timeout finding sessionRefs = %v, want 2 (tripSID and thirdSID deduped into one Finding)", runTimeout.Evidence.SessionRefs)
	}
	if identicalRun == nil {
		t.Fatalf("no identical-run finding: %+v", res.Findings)
	}
	if len(identicalRun.Evidence.SessionRefs) != 1 {
		t.Errorf("identical-run finding sessionRefs = %v, want 1 (only tripSID)", identicalRun.Evidence.SessionRefs)
	}
}

// apiHealthAuditRunbookMD checks every WS9 Task 4 apilog.* health metric
// added to the audit metric namespace: recorded_empty, retry_storm_groups,
// unsettled_groups, and errors_by_class.<class>.
const apiHealthAuditRunbookMD = `# Runbook: api-health-fixture

**Question:** does this session show provider retry-storm, unsettled-group,
recorded-empty, or permanent-error strain?

## HEALTHY
- No recorded-empty responses, no attempt group has 3+ attempts, every
  attempt group settled, no permanent-class provider error.

## INSPECT
` + "```" + `
evener-doctor apilog <selector> --health --json
` + "```" + `

## CLASSIFY
` + "```" + `yaml
audit:
  - title: "Recorded-empty response"
    severity: low
    category: provider_error
    metric: apilog.recorded_empty
    op: ">="
    value: 1
  - title: "Retry storm"
    severity: medium
    category: provider_error
    metric: apilog.retry_storm_groups
    op: ">="
    value: 1
  - title: "Unsettled attempt group"
    severity: medium
    category: provider_error
    metric: apilog.unsettled_groups
    op: ">="
    value: 1
  - title: "Permanent provider error"
    severity: high
    category: provider_error
    metric: apilog.errors_by_class.permanent
    op: ">="
    value: 1
` + "```" + `
`

// TestRunAudit_APIHealthMetricsAreAddressable builds one session tripping
// all four apilog.* health checks: an empty response, a 4-attempt group
// (retry storm), an unsettled tail (no settlement record), and a settled
// 403 (permanent).
func TestRunAudit_APIHealthMetricsAreAddressable(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	var records []apilog.APILogRecord

	var stormFinal apilog.APIAttemptRecord
	for i := 1; i <= 4; i++ {
		outcome := apilog.AttemptProviderTimeout
		if i == 4 {
			outcome = apilog.AttemptSuccess
		}
		attempt := apiHealthAttempt("ag_storm", i, outcome)
		if outcome == apilog.AttemptSuccess {
			attempt.Response = &apilog.APIAttemptResponse{StatusCode: new(200), Body: apilog.EncodeBody([]byte("{}")), TextLength: new(1), ToolCallCount: new(0)}
			stormFinal = attempt
		} else {
			attempt.ErrorClass = "timeout"
		}
		records = append(records, attempt)
	}
	records = append(records, doctorSettlement(stormFinal, 4))

	tail := apiHealthAttempt("ag_tail", 1, apilog.AttemptSuccess)
	tail.Response = &apilog.APIAttemptResponse{StatusCode: new(200), Body: apilog.EncodeBody([]byte("{}")), TextLength: new(1), ToolCallCount: new(0)}
	records = append(records, tail)

	forbidden := apiHealthAttempt("ag_403", 1, apilog.AttemptProviderReject)
	forbidden.ErrorClass = "access_denied"
	forbidden.Response = &apilog.APIAttemptResponse{StatusCode: new(403), Body: apilog.EncodeBody([]byte("{}"))}
	records = append(records, forbidden, doctorSettlement(forbidden, 1))

	empty := apiHealthAttempt("ag_empty", 1, apilog.AttemptSuccess)
	empty.Response = &apilog.APIAttemptResponse{StatusCode: new(200), Body: apilog.EncodeBody([]byte("{}")), TextLength: new(0), ToolCallCount: new(0)}
	records = append(records, empty, doctorSettlement(empty, 1))

	writeRichSession(t, bucket, sidA, nil, records, schema.SessionMeta{})

	rb, err := ParseRunbook("api-health-fixture", []byte(apiHealthAuditRunbookMD))
	if err != nil {
		t.Fatal(err)
	}
	res, err := RunAudit(context.Background(), base, rb, AuditOpts{Sessions: []string{sidA}})
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionsChecked != 1 {
		t.Fatalf("SessionsChecked = %d, want 1", res.SessionsChecked)
	}
	wantTitles := map[string]bool{"Recorded-empty response": false, "Retry storm": false, "Unsettled attempt group": false, "Permanent provider error": false}
	for _, f := range res.Findings {
		if _, ok := wantTitles[f.Title]; !ok {
			t.Errorf("unexpected finding %q", f.Title)
			continue
		}
		wantTitles[f.Title] = true
	}
	for title, tripped := range wantTitles {
		if !tripped {
			t.Errorf("check %q did not trip: %+v", title, res.Findings)
		}
	}
}

func TestRunAudit_UnrecordedSessionReportedAsUnreadableWhenAPIHealthNeeded(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("hello")}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{assistantText("hi")}}),
	}
	// Session with model turns but no .api.jsonl file
	writeRichSession(t, bucket, sidA, turns, nil, schema.SessionMeta{TurnCount: 1})

	rb, err := ParseRunbook("api-health-fixture", []byte(apiHealthAuditRunbookMD))
	if err != nil {
		t.Fatal(err)
	}
	res, err := RunAudit(context.Background(), base, rb, AuditOpts{Sessions: []string{sidA}})
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionsChecked != 0 {
		t.Errorf("SessionsChecked = %d, want 0", res.SessionsChecked)
	}
	if len(res.Unreadable) != 1 || res.Unreadable[0].SessionID != sidA {
		t.Fatalf("Unreadable = %+v, want exactly sidA", res.Unreadable)
	}
}

func TestRunAudit_UnreadableExplicitSessionSurfacedNotSkipped(t *testing.T) {
	base, tripSID, _ := auditFixture(t)
	res := runFixtureAudit(t, base, AuditOpts{Sessions: []string{tripSID, "02wMz5TxvEMoJEDTDGOTix"}})
	if len(res.Unreadable) != 1 {
		t.Fatalf("Unreadable = %+v, want 1 (the nonexistent session, never silently dropped)", res.Unreadable)
	}
	if res.SessionsChecked != 1 {
		t.Errorf("SessionsChecked = %d, want 1 (only tripSID actually resolved)", res.SessionsChecked)
	}
}

func TestRunAudit_SinceSurfacesSweepUnreadable(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeSessionsFixtureSession(t, bucket, sidB,
		transcript.Header{CreatedAt: time.Now(), Model: "m"}, nil, schema.SessionMeta{Model: "m"}, nil, time.Now())
	corruptPath := filepath.Join(bucket, "sessions", sidA+".transcript.jsonl")
	writeFile(t, corruptPath, "not valid json\n")
	if err := schema.SaveSessionMeta(bucket, schema.SessionMeta{ID: sidA}); err != nil {
		t.Fatal(err)
	}

	res := runFixtureAudit(t, base, AuditOpts{Since: 24 * time.Hour})
	if len(res.Unreadable) != 1 || res.Unreadable[0].SessionID != sidA {
		t.Fatalf("Unreadable = %+v, want sidA listed (the sweep's unreadable session, surfaced the same way `sessions` surfaces it)", res.Unreadable)
	}
	if res.SessionsChecked != 1 {
		t.Errorf("SessionsChecked = %d, want 1 (sidB only)", res.SessionsChecked)
	}
}

func TestRunAudit_RequiresSessionsOrSince(t *testing.T) {
	rb := mustParseFixtureRunbook(t)
	if _, err := RunAudit(context.Background(), t.TempDir(), rb, AuditOpts{}); err == nil {
		t.Fatal("want error when neither --sessions nor --since is given")
	}
}

func TestMetricSourceResolve_AssistantFabrications(t *testing.T) {
	t.Parallel()

	emptySrc := metricSource{health: HealthResult{}}
	for _, path := range []string{
		"assistant_fabrications",
		"assistant_fabrications.harness_envelope",
		"assistant_fabrications.tool_markup",
	} {
		got, err := emptySrc.resolve(path)
		if err != nil || got != 0 {
			t.Fatalf("empty resolve(%q) = (%v, %v), want (0, nil)", path, got, err)
		}
	}

	populated := metricSource{
		health: HealthResult{
			AssistantFabrications: 3,
			AssistantFabricationsByKind: map[string]int{
				fabricationKindHarnessEnvelope: 2,
				fabricationKindToolMarkup:      1,
			},
		},
	}
	if got, err := populated.resolve("assistant_fabrications"); err != nil || got != 3 {
		t.Fatalf("resolve(assistant_fabrications) = (%v, %v), want (3, nil)", got, err)
	}
	if got, err := populated.resolve("assistant_fabrications.harness_envelope"); err != nil || got != 2 {
		t.Fatalf("resolve(harness_envelope) = (%v, %v), want (2, nil)", got, err)
	}
	if got, err := populated.resolve("assistant_fabrications.tool_markup"); err != nil || got != 1 {
		t.Fatalf("resolve(tool_markup) = (%v, %v), want (1, nil)", got, err)
	}
	for _, invalid := range []string{
		"assistant_fabrications.bogus",
		"assistant_fabrications.harness_envelope.extra",
	} {
		if _, err := populated.resolve(invalid); err == nil {
			t.Fatalf("resolve(%q) succeeded, want loud error", invalid)
		}
	}
}

// TestRunAudit_SinceAuditsLegacyNamedBuckets proves the --since audit set
// covers buckets whose directory names the agent ref grammar cannot consume
// (round 3's refFor emits no TranscriptRef for them): the session is audited
// via its bare id — never recorded as a blank-identity unreadable with the
// misleading "no session selector" error — so the operator keeps both the
// coverage and the identity of every swept session.
func TestRunAudit_SinceAuditsLegacyNamedBuckets(t *testing.T) {
	base := t.TempDir()
	legacyBucket := stateHomeBucket(base, "0123456789abcdef")
	writeSessionsFixtureSession(t, legacyBucket, sidA,
		transcript.Header{CreatedAt: time.Now(), Model: "m"}, nil, schema.SessionMeta{Model: "m"}, nil, time.Now())

	res := runFixtureAudit(t, base, AuditOpts{Since: 24 * time.Hour})
	if res.SessionsChecked != 1 {
		t.Fatalf("SessionsChecked = %d, want 1 — the legacy-named bucket's session must be audited", res.SessionsChecked)
	}
	// Invariant: no Unreadable entry ever carries a blank identity.
	for _, u := range res.Unreadable {
		if u.SessionID == "" {
			t.Errorf("Unreadable entry with a blank session_id: %+v", u)
		}
	}
	if len(res.Unreadable) != 0 {
		t.Fatalf("Unreadable = %+v, want none — a session with no emitted ref is audited, not skipped as unreadable", res.Unreadable)
	}
}

// TestRunAudit_LegacyBucketEvidenceNamesSessions covers the evidence path for
// buckets whose directory names fail every qualifier: refFor emits no
// TranscriptRef (identifier.ValidateProjectID rejects the backslash), and
// safeTokenForRepro also rejects the backslash (path separator), so
// followSelector falls back to a bare id — the pre-FU2 behavior, now
// scoped to this reproduction-unsafe class only. (Shell-safe legacy names
// like "0123456789abcdef" now get proj: refs via safeTokenForRepro — see
// TestRunAudit_HexNamedLegacyBucketsAuditedWithProjRefs.) A check tripping
// in such sessions must name EVERY affected session by bare id — not
// collapse them into one empty-string entry — so the affected-session
// count, the --sessions reproduction line, and a re-run of that line
// against RunAudit all keep working.
func TestRunAudit_LegacyBucketEvidenceNamesSessions(t *testing.T) {
	base := t.TempDir()
	legacyBucket := stateHomeBucket(base, "back\\slash-bucket")
	writeAuditSession(t, legacyBucket, sidA, fourIdenticalFailingShellTurns(), fiveRunTimeoutJobsFor(sidA))
	writeAuditSession(t, legacyBucket, sidB, fourIdenticalFailingShellTurns(), fiveRunTimeoutJobsFor(sidB))

	rb := mustParseFixtureRunbook(t)
	res := runFixtureAudit(t, base, AuditOpts{Since: 24 * time.Hour})
	if res.SessionsChecked != 2 {
		t.Fatalf("SessionsChecked = %d, want 2", res.SessionsChecked)
	}
	if len(res.Findings) != 2 {
		t.Fatalf("Findings = %d, want 2 (both checks trip in both sessions): %+v", len(res.Findings), res.Findings)
	}
	for _, f := range res.Findings {
		if len(f.Evidence.SessionRefs) != 2 {
			t.Errorf("finding %q SessionRefs = %v, want both affected sessions listed", f.Title, f.Evidence.SessionRefs)
		}
		named := map[string]bool{}
		for _, ref := range f.Evidence.SessionRefs {
			if ref == "" {
				t.Errorf("finding %q carries a blank evidence ref: %v", f.Title, f.Evidence.SessionRefs)
				continue
			}
			named[ref] = true
		}
		if !named[sidA] || !named[sidB] {
			t.Errorf("finding %q SessionRefs = %v, want %q and %q by bare id", f.Title, f.Evidence.SessionRefs, sidA, sidB)
		}
		if !strings.Contains(f.Evidence.DoctorCommand, sidA) || !strings.Contains(f.Evidence.DoctorCommand, sidB) {
			t.Errorf("finding %q DoctorCommand = %q, want the reproduction line to name both sessions by bare id", f.Title, f.Evidence.DoctorCommand)
		}
		// The reproduction line must actually re-run: feeding the evidence
		// refs back as --sessions audits both sessions again, with no
		// blank-identity unreadable rows.
		res2, err := RunAudit(context.Background(), base, rb, AuditOpts{Sessions: f.Evidence.SessionRefs})
		if err != nil {
			t.Fatalf("re-running %q DoctorCommand refs: %v", f.Title, err)
		}
		if res2.SessionsChecked != 2 || len(res2.Unreadable) != 0 {
			t.Errorf("re-running %q evidence refs: SessionsChecked=%d Unreadable=%+v, want 2 and none", f.Title, res2.SessionsChecked, res2.Unreadable)
		}
	}
}

// TestRunAudit_DuplicateSIDAcrossBucketsAuditsBoth is the FU2 RED case: when
// the SAME session id is present in two different project buckets whose
// directory names pass identifier.ValidateProjectID (so refFor emits proj:
// refs and followSelector returns them), each row is addressed precisely
// via locateInBucket, so both audit and evidence names each by its proj:
// ref. ListSessions coverage (two rows, one per bucket) must match audit
// coverage (two checked).
//
// Note: refFor already emitted proj: refs for ValidateProjectID-valid names
// before FU2, so this test is base-immune — it passes on pre-FU2 code. It
// guards the feature (proj: ref routing for duplicate SIDs across valid
// buckets) by failing if followSelector were changed to return bare ids:
// SessionsChecked would drop to 0 (bare id ambiguous across two buckets).
// The companion TestRunAudit_DuplicateSIDAcrossBucketsBareIDFallback guards
// the other side of the boundary (safeTokenForRepro-unsafe names → bare
// id → both Unreadable). TestRunAudit_HexNamedLegacyBucketsAuditedWithProjRefs
// guards the middle branch (shell-safe non-canonical names → proj: refs).
func TestRunAudit_DuplicateSIDAcrossBucketsAuditsBoth(t *testing.T) {
	base := t.TempDir()
	// Both names pass identifier.ValidateProjectID (readable-<10 base62>
	// structure), so refFor emits proj: refs and followSelector returns them
	// — addressing each row precisely via locateInBucket.
	bucketA := stateHomeBucket(base, hash1)
	bucketB := stateHomeBucket(base, hash2)
	writeAuditSession(t, bucketA, sidA, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(sidA))
	writeAuditSession(t, bucketB, sidA, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(sidA))

	// ListSessions enumerates one row per (bucket, session): two rows for the
	// duplicate sid across two buckets — the coverage the audit must match.
	sweep, err := ListSessions(context.Background(), base, SessionsOpts{Since: 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if len(sweep.Sessions) != 2 {
		t.Fatalf("ListSessions enumerated %d rows, want 2 (one per bucket for the duplicate sid)", len(sweep.Sessions))
	}

	rb := mustParseFixtureRunbook(t)
	res := runFixtureAudit(t, base, AuditOpts{Since: 24 * time.Hour})
	// Base-immune: hash1/hash2 are ValidateProjectID-valid, so refFor
	// already emitted proj: refs before FU2 — both rows always audited
	// here. The test guards that followSelector keeps routing them via
	// proj: refs (not bare ids, which would be ambiguous across two
	// buckets and drop SessionsChecked to 0).
	if res.SessionsChecked != 2 {
		t.Fatalf("SessionsChecked = %d, want 2 — the duplicate sid across two selector-safe buckets must both audit (FU2)", res.SessionsChecked)
	}
	if len(res.Unreadable) != 0 {
		t.Fatalf("Unreadable = %+v, want none — neither row should be skipped as ambiguous", res.Unreadable)
	}
	// Coverage match: audit checks exactly the sessions the sweep enumerated.
	if res.SessionsChecked != len(sweep.Sessions) {
		t.Errorf("audit coverage %d != ListSessions coverage %d", res.SessionsChecked, len(sweep.Sessions))
	}
	// The run-timeout check trips in both; evidence must name each by its
	// bucket-qualified proj: ref, not collapse to one bare-id entry.
	runTimeout := runTimeoutFinding(t, res)
	if len(runTimeout.Evidence.SessionRefs) != 2 {
		t.Fatalf("run-timeout finding SessionRefs = %v, want 2 (one proj: ref per bucket)", runTimeout.Evidence.SessionRefs)
	}
	wantA := "proj:" + hash1 + ":" + sidA
	wantB := "proj:" + hash2 + ":" + sidA
	refs := map[string]bool{}
	for _, ref := range runTimeout.Evidence.SessionRefs {
		refs[ref] = true
	}
	if !refs[wantA] || !refs[wantB] {
		t.Errorf("run-timeout SessionRefs = %v, want both %q and %q", runTimeout.Evidence.SessionRefs, wantA, wantB)
	}
	// The reproduction line must re-run: feeding the evidence refs back as
	// --sessions audits both again, with no unreadable rows.
	res2, err := RunAudit(context.Background(), base, rb, AuditOpts{Sessions: runTimeout.Evidence.SessionRefs})
	if err != nil {
		t.Fatalf("re-running evidence refs: %v", err)
	}
	if res2.SessionsChecked != 2 || len(res2.Unreadable) != 0 {
		t.Errorf("re-running evidence refs: SessionsChecked=%d Unreadable=%+v, want 2 and none", res2.SessionsChecked, res2.Unreadable)
	}
}

// TestRunAudit_DuplicateSIDAcrossBucketsBareIDFallback guards the feature
// boundary: the same session id in two buckets whose names FAIL
// safeTokenForRepro (so followSelector falls back to the bare session id).
// The bare id is ambiguous across the two buckets, so both rows land
// Unreadable and SessionsChecked=0 — the pre-FU2 behavior this boundary
// preserves. This negative case contrasts with
// TestRunAudit_HexNamedLegacyBucketsAuditedWithProjRefs (shell-safe legacy
// names → proj: refs → both audit). Together they guard both sides of the
// feature: safe names get precise proj: refs, unsafe names fall back to
// bare ids.
func TestRunAudit_DuplicateSIDAcrossBucketsBareIDFallback(t *testing.T) {
	base := t.TempDir()
	// Both names fail safeTokenForRepro: backslash is a path separator, so
	// followSelector falls back to the bare session id.
	writeDuplicateSIDAuditSessions(t, base, "back\\slash-a", "back\\slash-b", sidA)

	res := runFixtureAudit(t, base, AuditOpts{Since: 24 * time.Hour})
	// The bare id is ambiguous across the two buckets: both rows Unreadable.
	if res.SessionsChecked != 0 {
		t.Fatalf("SessionsChecked = %d, want 0 — the bare id is ambiguous across two safeTokenForRepro-unsafe buckets, so both rows must land Unreadable", res.SessionsChecked)
	}
	if len(res.Unreadable) != 2 {
		t.Fatalf("Unreadable = %d rows, want 2 (one per bucket)", len(res.Unreadable))
	}
}

// TestRunAudit_ColonNamedBucketRoundTripsViaProjRef verifies that a bucket
// name containing a colon (e.g. "a:b") — which passes safeTokenForRepro
// because the colon is the proj:<id>:<sid> grammar separator, not a shell
// or comma-joined-grammar injection vector — emits a proj:a:b:<sid> ref in
// DoctorCommand that round-trips through Locate. The selector parser cuts at
// the LAST colon (parseSelector, selector.go), so proj:a:b:<sid> parses to
// projectID="a:b", sid=<sid> — the colon in the bucket name is preserved.
// Round 14 finding 1 incorrectly added ':' to safeTokenForRepro's reject
// set; this test (and the removal of ':' from that set) inverts that error.
func TestRunAudit_ColonNamedBucketRoundTripsViaProjRef(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, "a:b")
	writeAuditSession(t, bucket, sidA, fourIdenticalFailingShellTurns(), fiveRunTimeoutJobsFor(sidA))

	res := runFixtureAudit(t, base, AuditOpts{Since: 24 * time.Hour})
	if res.SessionsChecked != 1 {
		t.Fatalf("SessionsChecked = %d, want 1", res.SessionsChecked)
	}
	if len(res.Findings) == 0 {
		t.Fatalf("no findings — the check should trip")
	}
	dc := res.Findings[0].Evidence.DoctorCommand

	// DoctorCommand must carry proj:a:b:<sid> — the colon in the bucket
	// name is the grammar separator, not an injection vector.
	wantRef := "proj:a:b:" + sidA
	prefix := "evener doctor audit --runbook fixture-runbook --sessions "
	if !strings.HasPrefix(dc, prefix) {
		t.Fatalf("DoctorCommand = %q, want prefix %q", dc, prefix)
	}
	sessionsValue := strings.TrimPrefix(dc, prefix)
	if sessionsValue != wantRef {
		t.Fatalf("DoctorCommand --sessions = %q, want %q (colon-named bucket should emit proj:a:b:<sid>)", sessionsValue, wantRef)
	}
	// The ref must round-trip through Locate: parseSelector cuts at the last
	// colon, so proj:a:b:<sid> resolves to projectID="a:b", sid=<sid>.
	if _, err := Locate(base, wantRef); err != nil {
		t.Errorf("Locate(base, %q) failed: %v (proj: ref with colon in bucket name must round-trip)", wantRef, err)
	}
}

// TestRunAudit_HexNamedLegacyBucketsAuditedWithProjRefs verifies that
// hex-style legacy bucket names (e.g. 0123456789abcdef) — shell- and
// comma-safe but failing identifier.ValidateProjectID — are audited via
// followSelector's middle branch (safeTokenForRepro): the DoctorCommand
// reproduction line carries doctor-consumable proj:<hex>:<sid> refs that
// the doctor CLI round-trips fine. Round 6 (finding 3) decoupled
// SessionRefs from DoctorCommand: SessionRefs now carries the honest
// session identifier (the bare session id — agent-side read_transcript
// rejects proj:<hex>:<sid> via ValidateProjectID), because the
// proj:<hex>:<sid> form is rejected by the agent's transcript tools
// (ValidateProjectID fails for hex names). The bare id is the honest
// session handle and a doctor-CLI/human identifier on this tree
// (cross-bucket agent resolution arrives with #2205). It is shared
// across both buckets, so it appears once (deduped); the true count (2)
// is in the Description and Summary, and the DoctorCommand carries both
// proj: refs for reproduction.
func TestRunAudit_HexNamedLegacyBucketsAuditedWithProjRefs(t *testing.T) {
	base := t.TempDir()
	// Hex-style legacy bucket names: shell- and comma-safe, but fail
	// ValidateProjectID (no readable-<10 base62> structure).
	writeDuplicateSIDAuditSessions(t, base, "0123456789abcdef", "fedcba9876543210", sidA)

	rb := mustParseFixtureRunbook(t)
	res := runFixtureAudit(t, base, AuditOpts{Since: 24 * time.Hour})
	// Both rows must audit — the hex names are safe enough for proj: refs.
	if res.SessionsChecked != 2 {
		t.Fatalf("SessionsChecked = %d, want 2 — hex-named legacy buckets should both audit via proj: refs", res.SessionsChecked)
	}
	if len(res.Unreadable) != 0 {
		t.Fatalf("Unreadable = %+v, want none", res.Unreadable)
	}
	// Evidence must name each by its bucket-qualified proj: ref.
	runTimeout := runTimeoutFinding(t, res)
	// SessionRefs carries the honest session identifier: the bare session
	// id (the proj:<hex>:<sid> form is rejected by agent-side read_transcript
	// because ValidateProjectID fails for hex names — finding 3). The bare
	// id is the honest session handle and a doctor-CLI/human identifier on
	// this tree (cross-bucket agent resolution arrives with #2205). It is
	// shared across both buckets, so it appears once (deduped).
	if len(runTimeout.Evidence.SessionRefs) != 1 || runTimeout.Evidence.SessionRefs[0] != sidA {
		t.Errorf("run-timeout SessionRefs = %v, want [%q] (honest bare id, deduped across both hex buckets)", runTimeout.Evidence.SessionRefs, sidA)
	}
	// The summary count must reflect 2 sessions, not 1 (the bare id is
	// deduped in SessionRefs, but both sessions were audited).
	for _, s := range res.Summary {
		if strings.Contains(s.Title, "Run-timeout") && s.Sessions != 2 {
			t.Errorf("summary %q sessions = %d, want 2 — both hex-named sessions were audited (finding 2)", s.Title, s.Sessions)
		}
	}
	// DoctorCommand keeps the doctor-consumable proj:<hex>:<sid> form for
	// both buckets — the doctor CLI round-trips it fine (finding 3).
	dc := runTimeout.Evidence.DoctorCommand
	wantA := "proj:0123456789abcdef:" + sidA
	wantB := "proj:fedcba9876543210:" + sidA
	if !strings.Contains(dc, wantA) || !strings.Contains(dc, wantB) {
		t.Errorf("DoctorCommand %q must carry both %q and %q (doctor-consumable proj: refs)", dc, wantA, wantB)
	}
	// The reproduction line must re-run: feeding the DoctorCommand's
	// --sessions refs back audits both again, with no unreadable rows.
	prefix := "evener doctor audit --runbook fixture-runbook --sessions "
	sessionsValue, ok := strings.CutPrefix(dc, prefix)
	if !ok {
		t.Fatalf("DoctorCommand %q missing prefix %q", dc, prefix)
	}
	reproRefs := strings.Split(sessionsValue, ",")
	res2, err := RunAudit(context.Background(), base, rb, AuditOpts{Sessions: reproRefs})
	if err != nil {
		t.Fatalf("re-running evidence refs: %v", err)
	}
	if res2.SessionsChecked != 2 || len(res2.Unreadable) != 0 {
		t.Errorf("re-running evidence refs: SessionsChecked=%d Unreadable=%+v, want 2 and none", res2.SessionsChecked, res2.Unreadable)
	}
}

// TestRunAudit_ExplicitProjSelectorForLegacyBucket verifies that an
// explicit --sessions proj:<legacy-name>:<sid> selector audits the
// selected session (Locate resolves it; the reads use the user-supplied
// selector). Round 3 fixed the discard bug (the selector is preserved for
// reading). Round 6 (finding 3) decoupled SessionRefs from DoctorCommand:
// SessionRefs carries the honest bare sid (the proj:<hex>:<sid>
// form is rejected by agent-side read_transcript), while DoctorCommand
// carries the doctor-consumable proj: ref.
func TestRunAudit_ExplicitProjSelectorForLegacyBucket(t *testing.T) {
	base := t.TempDir()
	// Hex-style legacy bucket name: shell- and comma-safe, but fails
	// ValidateProjectID, so refFor emits no ref.
	bucket := stateHomeBucket(base, "0123456789abcdef")
	writeAuditSession(t, bucket, sidA, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(sidA))

	// Also seed a second bucket with the same sid to make the bare id
	// ambiguous — proving the discard bug.
	bucket2 := stateHomeBucket(base, "fedcba9876543210")
	writeAuditSession(t, bucket2, sidA, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(sidA))

	sel := "proj:0123456789abcdef:" + sidA
	res := runFixtureAudit(t, base, AuditOpts{Sessions: []string{sel}})
	// The explicitly selected session must audit — the selector already
	// resolved via Locate, so RunAudit must not discard it.
	if res.SessionsChecked != 1 {
		t.Fatalf("SessionsChecked = %d, want 1 — the explicit proj:<legacy>:<sid> selector should audit exactly that session", res.SessionsChecked)
	}
	if len(res.Unreadable) != 0 {
		t.Fatalf("Unreadable = %+v, want none — the explicitly selected session must not be reported unreadable", res.Unreadable)
	}
	// Evidence must carry the original proj: selector, not a bare id.
	if len(res.Findings) == 0 {
		t.Fatalf("no findings — the run-timeout check should trip")
	}
	runTimeout := runTimeoutFinding(t, res)
	// SessionRefs carries the honest bare sid (the proj:<hex>:<sid>
	// form is rejected by agent-side read_transcript — finding 3).
	if len(runTimeout.Evidence.SessionRefs) != 1 || runTimeout.Evidence.SessionRefs[0] != sidA {
		t.Errorf("run-timeout SessionRefs = %v, want [%q] — the honest bare id (finding 3)", runTimeout.Evidence.SessionRefs, sidA)
	}
	// DoctorCommand carries the doctor-consumable proj: ref.
	if !strings.Contains(runTimeout.Evidence.DoctorCommand, sel) {
		t.Errorf("DoctorCommand %q must carry the doctor-consumable %q (finding 3)", runTimeout.Evidence.DoctorCommand, sel)
	}
}

// TestRunAudit_ExplicitUnsafeSelectorEmitsSafeEvidence is the roborev fix
// round 4 RED case: when an explicit --sessions proj:<unsafe-name>:<sid>
// selector is supplied (a name that passes projectTokenOK so parseSelector
// and Locate accept it, but fails safeTokenForRepro so it is unsafe in the
// comma-joined --sessions reproduction line), RunAudit reads the session
// via the user-supplied ref (honoring the selection) but must NOT emit the
// raw selector into SessionRefs or DoctorCommand — it would word-split (a
// space), comma-split (the CLI), or shell-expand ($, backtick, ;) in the
// "runnable" reproduction line. The fix derives the evidence selector from
// paths via followSelector (same safe proj:/bare form the sweep emits).
func TestRunAudit_ExplicitUnsafeSelectorEmitsSafeEvidence(t *testing.T) {
	// Bucket names that pass projectTokenOK but fail safeTokenForRepro:
	// a space (shell word-break), a '$' (shell expansion).
	for _, bucketName := range []string{"has space", "dollar$bucket"} {
		t.Run(bucketName, func(t *testing.T) {
			base := t.TempDir()
			bucket := stateHomeBucket(base, bucketName)
			writeAuditSession(t, bucket, sidA, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(sidA))

			rb := mustParseFixtureRunbook(t)
			sel := "proj:" + bucketName + ":" + sidA
			res, err := RunAudit(context.Background(), base, rb, AuditOpts{Sessions: []string{sel}})
			if err != nil {
				t.Fatal(err)
			}
			// The explicitly selected session must still be read — the
			// user's selection is honored via Locate.
			if res.SessionsChecked != 1 {
				t.Fatalf("SessionsChecked = %d, want 1 — the explicitly selected session must still be audited", res.SessionsChecked)
			}
			if len(res.Unreadable) != 0 {
				t.Fatalf("Unreadable = %+v, want none", res.Unreadable)
			}
			// The DoctorCommand reproduction line must be shell-safe.
			if len(res.Findings) == 0 {
				t.Fatalf("no findings — the run-timeout check should trip")
			}
			runTimeout := runTimeoutFinding(t, res)
			dc := runTimeout.Evidence.DoctorCommand
			prefix := "evener doctor audit --runbook fixture-runbook --sessions "
			if !strings.HasPrefix(dc, prefix) {
				t.Fatalf("DoctorCommand = %q, want prefix %q", dc, prefix)
			}
			sessionsValue := strings.TrimPrefix(dc, prefix)
			// The --sessions value must survive the CLI's comma-split and
			// contain no shell-word-break or shell-expansion characters.
			for ref := range strings.SplitSeq(sessionsValue, ",") {
				if strings.ContainsAny(ref, ", \t\r\n$`;|&()<>=!#~\"'{}*?[]") {
					t.Errorf("DoctorCommand %q: ref %q contains a character unsafe for a shell reproduction line", dc, ref)
				}
			}
			// The evidence SessionRefs must likewise be safe.
			for _, ref := range runTimeout.Evidence.SessionRefs {
				if strings.ContainsAny(ref, ", \t\r\n$`;|&()<>=!#~\"'{}*?[]") {
					t.Errorf("SessionRefs %q contains a character unsafe for a shell reproduction line", ref)
				}
			}
		})
	}
}

// TestRunAudit_DistinctSessionsSharingSIDAcrossUnsafeBucketsEachCounted pins
// that distinct sessions sharing one SID across multiple shell-unsafe buckets
// all downgrade to the same bare SID in evidenceSel, and appendUniqueString
// collapses them — the audit checked two sessions while SessionRefs (and the
// summary count) show one, and the disclosure comment names the SID once. The
// audit must track each non-reproducible session individually (with bucket
// context) so the count and disclosure reflect both.
func TestRunAudit_DistinctSessionsSharingSIDAcrossUnsafeBucketsEachCounted(t *testing.T) {
	base := t.TempDir()
	// Two unsafe buckets with the same sid: both explicitly selected, both
	// non-reproducible (bare sid ambiguous across the two buckets).
	writeDuplicateSIDAuditSessions(t, base, "has space-a", "has space-b", sidA)

	res := runFixtureAudit(t, base, AuditOpts{Sessions: []string{
		"proj:has space-a:" + sidA,
		"proj:has space-b:" + sidA,
	}})
	if res.SessionsChecked != 2 {
		t.Fatalf("SessionsChecked = %d, want 2 — both explicitly selected sessions must be audited", res.SessionsChecked)
	}
	if len(res.Findings) == 0 {
		t.Fatal("no findings — the run-timeout check should trip")
	}
	runTimeout := runTimeoutFinding(t, res)
	// The summary count must reflect 2 sessions, not 1 (appendUniqueString
	// collapses the shared bare SID, but both sessions were audited).
	for _, s := range res.Summary {
		if strings.Contains(s.Title, "Run-timeout") && s.Sessions != 2 {
			t.Errorf("summary %q sessions = %d, want 2 — two distinct sessions sharing one SID across different unsafe buckets must each be counted (finding 2)", s.Title, s.Sessions)
		}
	}
	// The disclosure must name each session with its bucket, not the SID
	// once — two distinct sessions are non-reproducible. Round 9 finding 2
	// moved the disclosure to Description prose.
	desc := runTimeout.Description
	if !strings.Contains(desc, "has space-a") || !strings.Contains(desc, "has space-b") {
		t.Errorf("Description %q must disclose each non-reproducible session with its bucket name so two sessions sharing one SID are distinguishable (finding 2)", desc)
	}
}

func TestRunAudit_SessionsAndSinceMutuallyExclusive(t *testing.T) {
	rb := mustParseFixtureRunbook(t)
	if _, err := RunAudit(context.Background(), t.TempDir(), rb, AuditOpts{Sessions: []string{"x"}, Since: time.Hour}); err == nil {
		t.Fatal("want error when both --sessions and --since are given")
	}
}

// TestFinding_JSONContractShape asserts the emitted Finding JSON matches
// finding-contract.md's exact field spelling (camelCase evidence/suggestedFix),
// not this package's usual snake_case.
func TestFinding_JSONContractShape(t *testing.T) {
	base, tripSID, healthySID := auditFixture(t)
	res := runFixtureAudit(t, base, AuditOpts{Sessions: []string{tripSID, healthySID}})
	if len(res.Findings) == 0 {
		t.Fatal("no findings to check shape of")
	}
	b, err := json.Marshal(res.Findings[0])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"signature", "severity", "category", "title", "description", "evidence", "suggestedFix"} {
		if _, ok := m[key]; !ok {
			t.Errorf("Finding JSON missing %q: %s", key, b)
		}
	}
	evidence, _ := m["evidence"].(map[string]any)
	if _, ok := evidence["sessionRefs"]; !ok {
		t.Errorf("evidence missing sessionRefs: %s", b)
	}
	if _, ok := evidence["doctorCommand"]; !ok {
		t.Errorf("evidence missing doctorCommand: %s", b)
	}
	fix, _ := m["suggestedFix"].(map[string]any)
	if _, ok := fix["type"]; !ok {
		t.Errorf("suggestedFix missing type: %s", b)
	}
}

func TestRenderAudit_SummaryTableFindingsManualUnreadable(t *testing.T) {
	base, tripSID, healthySID := auditFixture(t)
	res := runFixtureAudit(t, base, AuditOpts{Sessions: []string{tripSID, healthySID, "02wMz5TxvEMoJEDTDGOTix"}})
	out := RenderAudit(res)
	for _, want := range []string{
		"fixture-runbook", "sessions_checked=2", "findings=2",
		"high", "medium", "Run-timeout jobs wasting budget", "Long identical-error tool-call run",
		"manual step", "Review any flagged session",
		"could not be read", "02wMz5TxvEMoJEDTDGOTix",
		"\"signature\"", "\"suggestedFix\"",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered audit missing %q:\n%s", want, out)
		}
	}
}

func TestRenderAudit_HealthyRunSaysSo(t *testing.T) {
	base, _, healthySID := auditFixture(t)
	res := runFixtureAudit(t, base, AuditOpts{Sessions: []string{healthySID}})
	out := RenderAudit(res)
	if !strings.Contains(out, "healthy") {
		t.Errorf("rendered audit for a healthy session should say so:\n%s", out)
	}
}

// TestRunAudit_R9F1_SinceUnsafeBucketCollisionAudited is the roborev round 9
// finding-1 RED case: a --since audit of two sessions sharing one SID across
// two shell-unsafe buckets (names passing projectTokenOK but failing
// safeTokenForRepro) currently yields both as Unreadable because
// followSelector falls back to the bare SID, which is ambiguous. After the
// fix, the internal read selector uses the bucket-qualified form
// (proj:<name>:<sid>) that Locate accepts, so both sessions are audited.
// DoctorCommand still uses the shell-safe emission selector (bare SID, since
// the bucket name is unsafe for a shell line).
func TestRunAudit_R9F1_SinceUnsafeBucketCollisionAudited(t *testing.T) {
	base := t.TempDir()
	// Dollar-sign bucket names: pass projectTokenOK (no path separators),
	// fail safeTokenForRepro ($ is a shell metacharacter), so followSelector
	// falls back to the bare session id. The bare id is ambiguous across
	// the two buckets, so both rows currently land Unreadable.
	writeDuplicateSIDAuditSessions(t, base, "dollar$bucket-a", "dollar$bucket-b", sidA)

	// Verify Locate accepts the bucket-qualified form for these names.
	if _, err := Locate(base, "proj:dollar$bucket-a:"+sidA); err != nil {
		t.Fatalf("Locate should accept proj:dollar$bucket-a:%s but got: %v (verify-first: projectTokenOK admits $)", sidA, err)
	}
	if _, err := Locate(base, "proj:dollar$bucket-b:"+sidA); err != nil {
		t.Fatalf("Locate should accept proj:dollar$bucket-b:%s but got: %v", sidA, err)
	}

	res := runFixtureAudit(t, base, AuditOpts{Since: 24 * time.Hour})
	// After the fix, both sessions must be audited, not Unreadable.
	if res.SessionsChecked != 2 {
		t.Fatalf("SessionsChecked = %d, want 2 — both colliding unsafe-bucket sessions must be audited via the bucket-qualified internal read selector (round 9 finding 1)", res.SessionsChecked)
	}
	if len(res.Unreadable) != 0 {
		t.Fatalf("Unreadable = %+v, want none — the bucket-qualified read selector resolves each session unambiguously (round 9 finding 1)", res.Unreadable)
	}
}

// TestRunAudit_GlobFailureReportsSessionsUnreadable pins the fail-closed
// enumeration contract: when the audit's one bucket enumeration fails, every
// explicitly selected session is reported unreadable and nothing is checked.
func TestRunAudit_GlobFailureReportsSessionsUnreadable(t *testing.T) {
	base := t.TempDir()
	hexBucket := stateHomeBucket(base, "0123456789abcdef")
	sid := newSessionsTestSID(t)
	writeAuditSession(t, hexBucket, sid, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(sid))

	originalGlob := globProjectBuckets
	globProjectBuckets = func(string) ([]string, error) {
		return nil, errors.New("scripted glob failure")
	}
	t.Cleanup(func() { globProjectBuckets = originalGlob })

	res := runFixtureAudit(t, base, AuditOpts{Sessions: []string{"proj:0123456789abcdef:" + sid}})
	if res.SessionsChecked != 0 {
		t.Errorf("SessionsChecked = %d, want 0 when bucket enumeration fails", res.SessionsChecked)
	}
	if len(res.Unreadable) != 1 {
		t.Fatalf("Unreadable = %+v, want the one selected session", res.Unreadable)
	}
	if len(res.Findings) != 0 {
		t.Errorf("Findings = %+v, want none when bucket enumeration fails", res.Findings)
	}
}

// TestRunAudit_SessionLocationsForNonReproducible verifies the #2666
// operator-facing improvement: sessions that cannot enter SessionRefs (bare
// sid ambiguous across shell-unsafe buckets) and cannot be reproduced by
// DoctorCommand are today represented by Description prose only. They must
// also carry a lossless, machine-readable (bucket, sessionId) identity in
// Evidence.SessionLocations, sorted deterministically by bucket then sid.
func TestRunAudit_SessionLocationsForNonReproducible(t *testing.T) {
	base := t.TempDir()
	// Two shell-unsafe buckets sharing one sid: the bare sid is ambiguous, so
	// both sessions are non-reproducible.
	bucketA := stateHomeBucket(base, "has space-a")
	bucketB := stateHomeBucket(base, "has space-b")
	sid := newSessionsTestSID(t)
	writeAuditSession(t, bucketA, sid, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(sid))
	writeAuditSession(t, bucketB, sid, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(sid))

	// The --since sweep resolves both sessions via readSelector (bucket-
	// qualified), but the emission selector falls back to the bare sid, so
	// both land as non-reproducible.
	res := runFixtureAudit(t, base, AuditOpts{Since: 24 * time.Hour})
	runTimeout := runTimeoutFinding(t, res)
	// DoctorCommand must stay honest: nothing is reproducible.
	if dc := runTimeout.Evidence.DoctorCommand; dc != "" {
		t.Errorf("DoctorCommand = %q, want empty (all sessions non-reproducible)", dc)
	}
	want := []SessionLocation{
		{Bucket: "has space-a", SessionID: sid},
		{Bucket: "has space-b", SessionID: sid},
	}
	got := runTimeout.Evidence.SessionLocations
	if len(got) != len(want) {
		t.Fatalf("SessionLocations = %+v, want %+v (one lossless identity per non-reproducible session)", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("SessionLocations[%d] = %+v, want %+v (sorted by bucket then sid)", i, got[i], want[i])
		}
	}
	// The wire contract is camelCase: sessionLocations[].bucket / .sessionId.
	b, err := json.Marshal(runTimeout)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	evidence, _ := m["evidence"].(map[string]any)
	locs, _ := evidence["sessionLocations"].([]any)
	if len(locs) != len(want) {
		t.Fatalf("JSON evidence.sessionLocations = %v, want %d entries (%s)", evidence["sessionLocations"], len(want), b)
	}
	first, _ := locs[0].(map[string]any)
	if first["bucket"] != "has space-a" || first["sessionId"] != sid {
		t.Errorf("JSON sessionLocations[0] = %v, want bucket=%q sessionId=%q (camelCase wire contract)", first, "has space-a", sid)
	}
}

// doctorCommandSessionRefs extracts the --sessions selectors from a
// DoctorCommand reproduction line.
func doctorCommandSessionRefs(t *testing.T, dc string) []string {
	t.Helper()
	const prefix = "evener doctor audit --runbook fixture-runbook --sessions "
	value, ok := strings.CutPrefix(dc, prefix)
	if !ok {
		t.Fatalf("DoctorCommand %q missing prefix %q", dc, prefix)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		t.Fatalf("DoctorCommand %q has an empty --sessions value", dc)
	}
	return strings.Split(value, ",")
}

// TestRunAudit_EvidenceRefBudget checks how the shared evidenceSessionRefCap
// budget is split between reproducible refs, the reproduction command, and
// non-reproducible session locations across the budget shapes.
func TestRunAudit_EvidenceRefBudget(t *testing.T) {
	t.Parallel()
	const (
		unsafeA = "has space-a"
		unsafeB = "has space-b"
	)
	cases := []struct {
		name              string
		seed              func(t *testing.T, base string)
		wantSessions      int
		wantRefs          int
		wantLocations     int
		wantCommand       int
		wantDescSelectors int
		wantDescLocations int
		wantDescExact     string
		wantDescContains  []string
		wantDescAbsent    []string
	}{
		{
			name: "reproducible refs over cap",
			seed: func(t *testing.T, base string) {
				seedRunTimeoutSessions(t, stateHomeBucket(base, hash1), evidenceSessionRefCap+1)
			},
			wantSessions:      201,
			wantRefs:          200,
			wantLocations:     0,
			wantCommand:       200,
			wantDescSelectors: 200,
			wantDescLocations: 0,
			wantDescContains: []string{
				"…and 1 more",
			},
			wantDescAbsent: []string{"omitted from command", "not reproducible:"},
		},
		{
			name: "shared ids across non-canonical buckets",
			seed: func(t *testing.T, base string) {
				const pairs = 101
				bucketA := stateHomeBucket(base, "safe_a")
				bucketB := stateHomeBucket(base, "safe_b")
				for range pairs {
					s := newSessionsTestSID(t)
					writeAuditSession(t, bucketA, s, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(s))
					writeAuditSession(t, bucketB, s, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(s))
				}
			},
			wantSessions:      202,
			wantRefs:          101,
			wantLocations:     0,
			wantCommand:       200,
			wantDescSelectors: 200,
			wantDescLocations: 0,
			wantDescContains: []string{
				"…and 2 more",
			},
			wantDescAbsent: []string{"omitted from command", "not reproducible:"},
		},
		{
			name: "zero budget for non-reproducible sessions",
			seed: func(t *testing.T, base string) {
				seedRunTimeoutSessions(t, stateHomeBucket(base, hash1), evidenceSessionRefCap)
				s := newSessionsTestSID(t)
				writeAuditSession(t, stateHomeBucket(base, unsafeA), s, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(s))
				writeAuditSession(t, stateHomeBucket(base, unsafeB), s, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(s))
			},
			wantSessions:      202,
			wantRefs:          200,
			wantLocations:     0,
			wantCommand:       200,
			wantDescSelectors: 200,
			wantDescLocations: 0,
			wantDescContains: []string{
				"; 2 non-reproducible sessions omitted (cap 200)",
			},
			wantDescAbsent: []string{
				"more non-reproducible sessions omitted",
				"not reproducible:",
				"…and",
			},
		},
		{
			name: "shared budget across reproducible and non-reproducible sessions",
			seed: func(t *testing.T, base string) {
				const (
					reproCount    = 150
					nonReproPairs = 50
				)
				seedRunTimeoutSessions(t, stateHomeBucket(base, hash1), reproCount)
				for range nonReproPairs {
					s := newSessionsTestSID(t)
					writeAuditSession(t, stateHomeBucket(base, unsafeA), s, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(s))
					writeAuditSession(t, stateHomeBucket(base, unsafeB), s, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(s))
				}
			},
			wantSessions:      250,
			wantRefs:          150,
			wantLocations:     50,
			wantCommand:       150,
			wantDescSelectors: 150,
			wantDescLocations: 50,
			wantDescContains: []string{
				"; 50 more non-reproducible sessions omitted (cap 200)",
				"not reproducible: ",
				"(bucket name shell-unsafe, bare id ambiguous across buckets)",
			},
			wantDescAbsent: []string{"…and", "omitted from command"},
		},
		{
			name: "all sessions non-reproducible under budget",
			seed: func(t *testing.T, base string) {
				writeDuplicateSIDAuditSessions(t, base, unsafeA, unsafeB, sidA)
			},
			wantSessions:      2,
			wantRefs:          0,
			wantLocations:     2,
			wantCommand:       0,
			wantDescSelectors: 0,
			wantDescLocations: 2,
			wantDescExact:     `Runbook "fixture-runbook" check "Run-timeout jobs wasting budget" tripped (jobs.run_timeout >= 5) in 2 session(s): not reproducible: 02wMz5TxvEMoJEDTDGOTil in bucket "has space-a", 02wMz5TxvEMoJEDTDGOTil in bucket "has space-b" (bucket name shell-unsafe, bare id ambiguous across buckets)`,
			wantDescAbsent:    []string{"…and", "omitted from command", "proj:", "local:"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			tc.seed(t, base)
			res := runFixtureAudit(t, base, AuditOpts{Since: 24 * time.Hour})
			if res.SessionsChecked != tc.wantSessions {
				t.Fatalf("SessionsChecked = %d, want %d", res.SessionsChecked, tc.wantSessions)
			}
			runTimeout := runTimeoutFinding(t, res)
			if got := len(runTimeout.Evidence.SessionRefs); got != tc.wantRefs {
				t.Errorf("len(SessionRefs) = %d, want %d", got, tc.wantRefs)
			}
			if got := runTimeout.Evidence.TotalSessionRefs; got != tc.wantSessions {
				t.Errorf("TotalSessionRefs = %d, want %d", got, tc.wantSessions)
			}
			if got := len(runTimeout.Evidence.SessionLocations); got != tc.wantLocations {
				t.Errorf("len(SessionLocations) = %d, want %d", got, tc.wantLocations)
			}
			commandRefs := 0
			if dc := runTimeout.Evidence.DoctorCommand; dc != "" {
				commandRefs = len(doctorCommandSessionRefs(t, dc))
			}
			if commandRefs != tc.wantCommand {
				t.Errorf("DoctorCommand has %d session refs, want %d", commandRefs, tc.wantCommand)
			}
			desc := runTimeout.Description
			if tc.wantDescExact != "" && desc != tc.wantDescExact {
				t.Errorf("Description = %q, want %q", desc, tc.wantDescExact)
			}
			descSelectors := strings.Count(desc, "proj:") + strings.Count(desc, "local:")
			if descSelectors != tc.wantDescSelectors {
				t.Errorf("Description names %d command selectors, want %d: %q", descSelectors, tc.wantDescSelectors, desc)
			}
			descLocations := strings.Count(desc, ` in bucket "`)
			if descLocations != tc.wantDescLocations {
				t.Errorf("Description names %d non-reproducible locations, want %d: %q", descLocations, tc.wantDescLocations, desc)
			}
			for _, want := range tc.wantDescContains {
				if !strings.Contains(desc, want) {
					t.Errorf("Description %q missing %q", desc, want)
				}
			}
			for _, absent := range tc.wantDescAbsent {
				if strings.Contains(desc, absent) {
					t.Errorf("Description %q must not contain %q", desc, absent)
				}
			}
			if tc.wantDescLocations > 0 {
				_, nonReproPart, ok := strings.Cut(desc, "not reproducible: ")
				if !ok {
					t.Fatalf("Description %q missing non-reproducible section", desc)
				}
				if before, _, cut := strings.Cut(nonReproPart, "; "); cut {
					nonReproPart = before
				}
				nonReproPart = strings.TrimSuffix(nonReproPart, " (bucket name shell-unsafe, bare id ambiguous across buckets)")
				entries := strings.Split(nonReproPart, ", ")
				locs := runTimeout.Evidence.SessionLocations
				if len(entries) != len(locs) {
					t.Fatalf("Description names %d non-reproducible locations, SessionLocations has %d: %q", len(entries), len(locs), desc)
				}
				for i, loc := range locs {
					want := loc.SessionID + ` in bucket "` + loc.Bucket + `"`
					if entries[i] != want {
						t.Errorf("Description non-reproducible location %d = %q, want %q", i, entries[i], want)
					}
				}
			}
		})
	}
}

func TestRunAudit_ExplicitAmbiguousUnsafeBucketEvidence(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	writeDuplicateSIDAuditSessions(t, base, "has space-a", "has space-b", sidA)

	res := runFixtureAudit(t, base, AuditOpts{Sessions: []string{"proj:has space-a:" + sidA}})
	if res.SessionsChecked != 1 {
		t.Fatalf("SessionsChecked = %d, want 1", res.SessionsChecked)
	}
	if len(res.Unreadable) != 0 {
		t.Fatalf("Unreadable = %+v, want none", res.Unreadable)
	}
	runTimeout := runTimeoutFinding(t, res)
	if desc := runTimeout.Description; !strings.Contains(desc, "not reproducible") {
		t.Errorf("Description %q must disclose the non-reproducible session", desc)
	}
	if dc := runTimeout.Evidence.DoctorCommand; dc != "" {
		t.Errorf("DoctorCommand = %q, want empty when every affected session is non-reproducible", dc)
	}
	if got := runTimeout.Evidence.SessionRefs; len(got) != 0 {
		t.Errorf("SessionRefs = %v, want empty when the bare id is ambiguous across buckets", got)
	}
	if got := runTimeout.Evidence.TotalSessionRefs; got != 1 {
		t.Errorf("TotalSessionRefs = %d, want 1", got)
	}
	wantLoc := SessionLocation{Bucket: "has space-a", SessionID: sidA}
	if got := runTimeout.Evidence.SessionLocations; len(got) != 1 || got[0] != wantLoc {
		t.Errorf("SessionLocations = %+v, want [%+v]", got, wantLoc)
	}
	b, err := json.Marshal(runTimeout)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	evidence, _ := m["evidence"].(map[string]any)
	if _, ok := evidence["doctorCommand"]; !ok {
		t.Errorf("Finding JSON %s omits doctorCommand", b)
	}
	if _, ok := evidence["sessionLocations"]; !ok {
		t.Errorf("Finding JSON %s omits sessionLocations", b)
	}
}

func TestRunAudit_CollidingBareSidOmittedFromSessionRefs(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		opts        func(sid string) AuditOpts
		wantChecked int
	}{
		{
			name:        "since sweep",
			opts:        func(string) AuditOpts { return AuditOpts{Since: 24 * time.Hour} },
			wantChecked: 2,
		},
		{
			name:        "explicit selector",
			opts:        func(sid string) AuditOpts { return AuditOpts{Sessions: []string{"proj:0123456789abcdef:" + sid}} },
			wantChecked: 1,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			hexBucket := stateHomeBucket(base, "0123456789abcdef")
			canonicalBucket := stateHomeBucket(base, hash1)
			sid := newSessionsTestSID(t)
			writeAuditSession(t, hexBucket, sid, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(sid))
			writeAuditSession(t, canonicalBucket, sid, oneCleanReadFileTurns(), nil)

			res := runFixtureAudit(t, base, tc.opts(sid))
			if res.SessionsChecked != tc.wantChecked {
				t.Fatalf("SessionsChecked = %d, want %d", res.SessionsChecked, tc.wantChecked)
			}
			runTimeout := runTimeoutFinding(t, res)
			for _, ref := range runTimeout.Evidence.SessionRefs {
				if ref == sid {
					t.Errorf("SessionRefs contains bare sid %q that also exists in a canonical bucket", ref)
				}
			}
			if got := runTimeout.Evidence.SessionRefs; len(got) != 0 {
				t.Errorf("SessionRefs = %v, want empty", got)
			}
			if got := runTimeout.Evidence.TotalSessionRefs; got != 1 {
				t.Errorf("TotalSessionRefs = %d, want 1", got)
			}
			wantRef := "proj:0123456789abcdef:" + sid
			refs := doctorCommandSessionRefs(t, runTimeout.Evidence.DoctorCommand)
			if len(refs) != 1 || refs[0] != wantRef {
				t.Errorf("DoctorCommand refs = %v, want [%q]", refs, wantRef)
			}
			desc := runTimeout.Description
			if !strings.Contains(desc, sid) {
				t.Errorf("Description %q must name the session sid %q", desc, sid)
			}
			if !strings.Contains(desc, "0123456789abcdef") {
				t.Errorf("Description %q must name the hex bucket for the colliding session", desc)
			}
		})
	}
}

func TestRunAudit_DoctorCommandOmitsUnsafeBucketNames(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		bucket string
	}{
		{name: "comma", bucket: "a,b"},
		{name: "space", bucket: "has space"},
		{name: "dollar", bucket: "dollar$bucket"},
		{name: "star", bucket: "a*b"},
		{name: "percent in name", bucket: "a%PATH%b"},
		{name: "caret", bucket: "a^b"},
		{name: "vertical tab", bucket: "a\x0bb"},
		{name: "form feed", bucket: "a\x0cb"},
		{name: "cmd variable", bucket: "%PATH%"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			bucket := stateHomeBucket(base, tc.bucket)
			writeAuditSession(t, bucket, sidA, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(sidA))

			res := runFixtureAudit(t, base, AuditOpts{Since: 24 * time.Hour})
			if res.SessionsChecked != 1 {
				t.Fatalf("SessionsChecked = %d, want 1", res.SessionsChecked)
			}
			runTimeout := runTimeoutFinding(t, res)
			dc := runTimeout.Evidence.DoctorCommand
			if strings.Contains(dc, tc.bucket) {
				t.Errorf("DoctorCommand %q contains unsafe bucket name %q", dc, tc.bucket)
			}
			refs := doctorCommandSessionRefs(t, dc)
			for _, ref := range refs {
				if _, err := Locate(base, ref); err != nil {
					t.Errorf("DoctorCommand ref %q does not resolve via Locate: %v", ref, err)
				}
				if strings.ContainsAny(ref, ", \t\x0b\x0c$\x00*?[]%^") {
					t.Errorf("DoctorCommand ref %q contains a character unsafe for the CLI --sessions grammar", ref)
				}
			}
		})
	}
}

func TestRunAudit_MixedSafeAndUnsafeBucketsDiscloseUnsafeLocation(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	safeBucket := stateHomeBucket(base, hash1)
	unsafeBucket := stateHomeBucket(base, "has space")
	writeAuditSession(t, safeBucket, sidA, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(sidA))
	writeAuditSession(t, unsafeBucket, sidA, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(sidA))

	res := runFixtureAudit(t, base, AuditOpts{Since: 24 * time.Hour})
	if res.SessionsChecked != 2 {
		t.Fatalf("SessionsChecked = %d, want 2", res.SessionsChecked)
	}
	runTimeout := runTimeoutFinding(t, res)
	if desc := runTimeout.Description; !strings.Contains(desc, "not reproducible") {
		t.Errorf("Description %q must disclose the unsafe session", desc)
	}
	dc := runTimeout.Evidence.DoctorCommand
	if strings.Contains(dc, "#") {
		t.Errorf("DoctorCommand %q contains '#', which cmd.exe does not treat as a comment", dc)
	}
	wantRef := "proj:" + hash1 + ":" + sidA
	if got := runTimeout.Evidence.SessionRefs; len(got) != 1 || got[0] != wantRef {
		t.Errorf("SessionRefs = %v, want [%q]", got, wantRef)
	}
	if got := runTimeout.Evidence.TotalSessionRefs; got != 2 {
		t.Errorf("TotalSessionRefs = %d, want 2", got)
	}
	wantLoc := SessionLocation{Bucket: "has space", SessionID: sidA}
	if got := runTimeout.Evidence.SessionLocations; len(got) != 1 || got[0] != wantLoc {
		t.Errorf("SessionLocations = %+v, want [%+v]", got, wantLoc)
	}
	refs := doctorCommandSessionRefs(t, dc)
	if len(refs) != 1 || refs[0] != wantRef {
		t.Errorf("DoctorCommand refs = %v, want [%q]", refs, wantRef)
	}
}

func TestRunAudit_AllNonReproducibleSessionsDisclosedAsLocations(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucketA := stateHomeBucket(base, "has space-a")
	bucketB := stateHomeBucket(base, "has space-b")
	const pairs = 3
	for range pairs {
		sid := newSessionsTestSID(t)
		writeAuditSession(t, bucketA, sid, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(sid))
		writeAuditSession(t, bucketB, sid, oneCleanReadFileTurns(), fiveRunTimeoutJobsFor(sid))
	}

	res := runFixtureAudit(t, base, AuditOpts{Since: 24 * time.Hour})
	const total = pairs * 2
	if res.SessionsChecked != total {
		t.Fatalf("SessionsChecked = %d, want %d", res.SessionsChecked, total)
	}
	runTimeout := runTimeoutFinding(t, res)
	desc := runTimeout.Description
	if !strings.Contains(desc, "not reproducible") {
		t.Errorf("Description %q must disclose every non-reproducible session", desc)
	}
	if strings.Contains(desc, "…and") {
		t.Errorf("Description %q contains a spurious ref-portion cap marker", desc)
	}
	if dc := runTimeout.Evidence.DoctorCommand; dc != "" {
		t.Errorf("DoctorCommand = %q, want empty when every affected session is non-reproducible", dc)
	}
	if got := runTimeout.Evidence.SessionRefs; len(got) != 0 {
		t.Errorf("SessionRefs = %v, want empty", got)
	}
	if got := runTimeout.Evidence.TotalSessionRefs; got != total {
		t.Errorf("TotalSessionRefs = %d, want %d", got, total)
	}
	locs := runTimeout.Evidence.SessionLocations
	if len(locs) != total {
		t.Fatalf("SessionLocations = %+v, want %d entries", locs, total)
	}
	seen := map[SessionLocation]bool{}
	counts := map[string]int{}
	for i, loc := range locs {
		if i > 0 {
			prev := locs[i-1]
			if prev.Bucket > loc.Bucket || (prev.Bucket == loc.Bucket && prev.SessionID > loc.SessionID) {
				t.Errorf("SessionLocations not sorted at %d: %+v then %+v", i, prev, loc)
			}
		}
		if seen[loc] {
			t.Errorf("duplicate SessionLocation %+v", loc)
		}
		seen[loc] = true
		counts[loc.Bucket]++
	}
	if counts["has space-a"] != pairs || counts["has space-b"] != pairs {
		t.Errorf("SessionLocations bucket counts = %v, want %d in each bucket", counts, pairs)
	}
}

// An explicit-session audit honors cancellation too: cancelled before the
// first session, between sessions, and after the last one all return the
// cancellation error with no partial result.
func TestRunAudit_ExplicitSessionsHonorCancellation(t *testing.T) {
	base := t.TempDir()
	sids := seedRunTimeoutSessions(t, stateHomeBucket(base, hash1), 2)
	rb := mustParseFixtureRunbook(t)

	for name, tc := range map[string]struct {
		allow    int32
		sessions []string
	}{
		"before first session":   {allow: 0, sessions: sids},
		"between sessions":       {allow: 1, sessions: sids},
		"after the last session": {allow: 1, sessions: sids[:1]},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := &agenttest.CountdownContext{Context: context.Background(), Allow: tc.allow}
			res, err := RunAudit(ctx, base, rb, AuditOpts{Sessions: tc.sessions})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err = %v, want context.Canceled", err)
			}
			if res.SessionsChecked != 0 || len(res.Findings) != 0 {
				t.Errorf("cancelled audit returned partial result: %+v", res)
			}
		})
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

// RenderAudit surfaces every part of the result: the summary rows, each
// manual step, each unreadable session, and each finding.
func TestRenderAuditShowsEveryPartOfTheResult(t *testing.T) {
	t.Parallel()
	out := RenderAudit(AuditResult{
		Runbook:         "runbook-sentinel",
		SessionsChecked: 1,
		Findings: []Finding{{
			Signature: "signature-sentinel", Severity: "high", Category: "cat", Title: "finding-title-sentinel",
			Description:  "desc",
			SuggestedFix: SuggestedFix{Type: "diagnosis"},
		}},
		Summary:    []AuditSummaryRow{{Title: "summary-title-sentinel", Severity: "high", Sessions: 1}},
		Manual:     []string{"manual-step-sentinel"},
		Unreadable: []UnreadableSession{{SessionID: "session-sentinel", TranscriptRef: "local:session-sentinel", Error: "error-sentinel"}},
	})
	for _, want := range []string{"runbook-sentinel", "summary-title-sentinel", "manual-step-sentinel", "session-sentinel", "error-sentinel", "signature-sentinel"} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered audit missing %q:\n%s", want, out)
		}
	}
}

func TestRunAudit_SweepListError(t *testing.T) {
	t.Parallel()
	// A file (not a directory) as state base makes the --since sweep's
	// session listing fail, and the audit reports that failure.
	rb := mustParseFixtureRunbook(t)
	tmpFile := t.TempDir() + "/notadir"
	writeFile(t, tmpFile, "x")
	if _, err := RunAudit(context.Background(), tmpFile, rb, AuditOpts{Since: time.Hour}); err == nil {
		t.Fatal("want error from ListSessions sweep on invalid state base")
	}
}
