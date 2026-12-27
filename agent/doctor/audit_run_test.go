package doctor

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/agenttest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/apilog"
)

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

func TestRunAudit_SessionsAndSinceMutuallyExclusive(t *testing.T) {
	rb := mustParseFixtureRunbook(t)
	if _, err := RunAudit(context.Background(), t.TempDir(), rb, AuditOpts{Sessions: []string{"x"}, Since: time.Hour}); err == nil {
		t.Fatal("want error when both --sessions and --since are given")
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
