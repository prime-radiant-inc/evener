package doctor

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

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
