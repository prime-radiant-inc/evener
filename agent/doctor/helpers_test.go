package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/internal/delegatestore"
	"primeradiant.com/evener/agent/internal/jobstore"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/apilog"
)

const (
	sidA  = "02wMz5TxvEMoJEDTDGOTil"
	sidB  = "02wMz5TxvEMoJEDTDGOTim"
	hash1 = "Project-one-0123456789"
	hash2 = "Project-two-0123456789"
)

// sidC is a third session id, for sweeps that span two buckets.
const sidC = "02wMz5TxvEMoJEDTDGOTin"

var (
	jobStartedAt = time.Date(2026, 7, 31, 18, 0, 0, 0, time.UTC)
	jobEndedAt   = time.Date(2026, 7, 31, 18, 2, 0, 0, time.UTC)
)

// newSessionsTestSID mints a real, validator-passing session id — the fixed
// consts (sidA, sidB, hash1, hash2) shared across doctor's tests cover only
// two session ids, so a three-session fixture needs a generator.
func newSessionsTestSID(t testing.TB) string {
	t.Helper()
	sid, err := identifier.NewSessionID()
	if err != nil {
		t.Fatal(err)
	}
	return sid
}

func assistantText(s string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentText, Text: s}
}

func toolCall(name, args string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
		ID: "tc-" + name, Name: name, Arguments: json.RawMessage(args)}}
}

// rejectedToolCall is toolCall for a call whose arguments were not valid
// JSON: Arguments holds the replay-safe {} placeholder while raw_arguments
// carries the model's bytes.
func rejectedToolCall(name, raw string) llm.ContentPart {
	return rejectedToolCallWithID("tc-"+name, name, raw)
}

// rejectedToolCallWithID is rejectedToolCall with an explicit ID, for fixtures
// holding several distinct rejected calls to the same tool.
func rejectedToolCallWithID(id, name, raw string) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentToolCall, ToolCall: &llm.ToolCallData{
		ID: id, Name: name, Arguments: json.RawMessage(`{}`), RawArguments: raw}}
}

func toolResult(name string, content any, isError bool) llm.ContentPart {
	return llm.ContentPart{Kind: llm.ContentToolResult, ToolResult: &llm.ToolResultData{
		ToolCallID: "tc-" + name,
		Name:       name,
		Content:    content,
		IsError:    isError,
	}}
}

//go:fix inline
func intp(n int) *int { return new(n) }

func hasIntValue(value *int, want int) bool {
	return value != nil && *value == want
}

func doctorAttempt(group string, index int, outcome apilog.AttemptOutcomeClass, latency int64, input, output, cache, text, tools int) apilog.APIAttemptRecord {
	attempt := apilog.APIAttemptRecord{
		Kind:             "api_attempt",
		SchemaVersion:    1,
		AttemptID:        identifier.MustNewAPIAttemptID(),
		AttemptGroupID:   group,
		AttemptIndex:     index,
		Timestamp:        time.Date(2026, 7, 15, 12, index, 0, 0, time.UTC),
		LatencyMS:        latency,
		ProviderInstance: "openai-primary",
		RequestModel:     "gpt-5.2-codex",
		Request: apilog.APIAttemptRequest{
			Method:         "POST",
			Endpoint:       "https://provider.test/v1/responses",
			Body:           apilog.EncodeBody([]byte("{}")),
			Model:          "gpt-5.2-codex",
			EndpointFamily: "openai_public",
		},
		Outcome: outcome,
	}
	if outcome == apilog.AttemptSuccess {
		attempt.Response = &apilog.APIAttemptResponse{
			StatusCode:    new(200),
			Body:          apilog.EncodeBody([]byte("{}")),
			Model:         "gpt-5.2-codex",
			FinishReason:  "stop",
			TextLength:    new(text),
			ToolCallCount: new(tools),
			Usage: apilog.Usage{
				InputTokens:     new(input),
				OutputTokens:    new(output),
				TotalTokens:     new(input + output),
				CacheReadTokens: new(cache),
			},
		}
	} else {
		attempt.ErrorClass = "context_deadline"
		attempt.ErrorMessage = "context deadline exceeded"
	}
	return attempt
}

func doctorSettlement(attempt apilog.APIAttemptRecord, count int) apilog.APIAttemptGroupSettlement {
	return apilog.APIAttemptGroupSettlement{
		Kind:              "attempt_group_settlement",
		SchemaVersion:     1,
		AttemptGroupID:    attempt.AttemptGroupID,
		FinalAttemptID:    attempt.AttemptID,
		FinalAttemptCount: count,
		Outcome:           attempt.Outcome,
		SettledAt:         attempt.Timestamp.Add(time.Second),
	}
}

// foldCopy returns a shallow copy of turn stamped as a compaction replay copy
// of original ordinal ord.
func foldCopy(turn schema.Turn, ord uint64) schema.Turn {
	turn.OriginalOrdinal = &ord
	return turn
}

// writeFile writes content to path, creating parent dirs. Test-only helper.
func writeFile(t testing.TB, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeSession lays out a session under bucketDir: the flat transcript + meta
// files and the per-session jobs.jsonl SUBDIR.
func writeSession(t *testing.T, bucketDir, sid string) {
	t.Helper()
	sess := filepath.Join(bucketDir, "sessions")
	writeFile(t, filepath.Join(sess, sid+".transcript.jsonl"),
		`{"kind":"header","session_id":"`+sid+`"}`+"\n")
	writeFile(t, filepath.Join(sess, sid+".meta.json"), `{"id":"`+sid+`"}`)
	writeFile(t, filepath.Join(sess, sid, "jobs.jsonl"), "")
}

// stateHomeBucket returns the bucket dir for a hash under an XDG state home.
func stateHomeBucket(base, hash string) string {
	return filepath.Join(base, "evener", "projects", hash)
}

func writeDelegateEvents(t testing.TB, delegatesPath string, events []delegatestore.Event) {
	t.Helper()
	store, err := delegatestore.Open(delegatesPath)
	if err != nil {
		t.Fatal(err)
	}
	existing, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	state, err := delegatestore.Fold(existing)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.AppendBatch(state, events); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
}

// writeJobsEvents appends events to a session's jobs.jsonl via the real Store,
// so the on-disk bytes are exactly what evener writes.
func writeJobsEvents(t testing.TB, jobsPath string, events []jobstore.Event) {
	t.Helper()
	st, err := jobstore.OpenNoSync(jobsPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if err := st.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
}

// appendRawLine appends raw bytes directly to an on-disk journal, bypassing
// the canonical writer -- the only way to construct a deliberately corrupt
// or partial fixture. Test-only.
func appendRawLine(t testing.TB, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

// legacyFailureJournalEvents builds the jobs-journal fixture the bounded
// legacy-failure fold tests share: the retired delegate activation as the
// journal's oldest record, then padding shell jobs pushing any later corrupt
// line far beyond a shrunk head window.
func legacyFailureJournalEvents(sid string, startedAt time.Time) []jobstore.Event {
	events := []jobstore.Event{{
		// The retired activation format: a delegate-type job, the oldest
		// record in the journal and the one the failures fold exists to find.
		Kind: jobstore.EventJobStarted, TS: startedAt, JobID: "delegate_legacy", Type: jobstore.JobType("delegate"), OwnerSessionID: sid, VisibleToSession: sid, StartedAt: &startedAt,
	}}
	for i := range 12 {
		ts := startedAt.Add(time.Duration(i) * time.Second)
		events = append(events, jobstore.Event{Kind: jobstore.EventJobStarted, TS: ts, JobID: fmt.Sprintf("shell_%02d", i), Type: jobstore.JobShell, OwnerSessionID: sid, VisibleToSession: sid, Command: "echo padding", StartedAt: &ts})
	}
	return events
}

// hasFailureCode reports whether failures carries the given diagnostic code.
func hasFailureCode(failures []StateFailure, code string) bool {
	for _, failure := range failures {
		if failure.Code == code {
			return true
		}
	}
	return false
}

// writeRichSession writes the semantic transcript, canonical API log, and meta
// file through Evener's durable record types so fixtures match production.
func writeRichSession(t *testing.T, bucket, sid string, turns []schema.Turn, apiRecords []apilog.APILogRecord, meta schema.SessionMeta) {
	t.Helper()
	path := filepath.Join(bucket, "sessions", sid+".transcript.jsonl")
	w, err := transcript.NewWriterNoSync(path, transcript.Header{SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	w.SyncInterval = time.Hour
	for _, turn := range turns {
		if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if len(apiRecords) > 0 {
		apiPath := filepath.Join(bucket, "sessions", sid+".api.jsonl")
		f, err := os.OpenFile(apiPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		for _, record := range apiRecords {
			line, err := json.Marshal(record)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.Write(append(line, '\n')); err != nil {
				t.Fatal(err)
			}
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	meta.ID = sid
	if err := schema.SaveSessionMeta(bucket, meta); err != nil {
		t.Fatal(err)
	}
}

// fixtureRunbookMD is the fixture runbook: two mechanical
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

// auditFixture builds the two-session set: tripSID trips BOTH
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
