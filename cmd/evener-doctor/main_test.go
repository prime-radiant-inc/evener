package doctor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/doctor"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/agent/transcript"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/internal/acpdiag"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/plugins"
	"primeradiant.com/evener/internal/schedule"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/apilog"
)

// fixture writes a session state tree with a runaway-fuse drop, using raw JSONL.
// The cmd/ layer cannot import agent/internal/jobstore (the internal wall —
// exactly why agent/doctor is the facade), so this wiring test writes the on-disk
// bytes directly; the fold semantics are covered by agent/doctor tests.
func fixture(t *testing.T) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	sid = "02wLIRxqmq3AUo6vl2OW37"
	bucket := filepath.Join(base, "evener", "projects", "project-test-0123456789")
	sess := filepath.Join(bucket, "sessions")
	if err := os.MkdirAll(filepath.Join(sess, sid), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(sess, sid+".transcript.jsonl"), `{"kind":"header","format_version":2,"session_id":"`+sid+`"}`+"\n")
	mustWrite(t, filepath.Join(sess, sid+".meta.json"), `{"id":"`+sid+`"}`)

	jobs := strings.Join([]string{
		`{"kind":"watch_registered","seq":1,"job_id":"","watch_id":"w1","watch":{"generation":"g1","owner_session_id":"o","visible_session_id":"v","target":"job:x","config_hash":"h"}}`,
		// A delivered send the runtime stamped self-influenced (bounded, depth 2).
		`{"kind":"watch_send_delivered","seq":2,"job_id":"","watch_id":"w1","watch_send":{"key":{"watch_id":"w1","watch_target":"infl"},"delivery_id":"dl","self_influence_depth":2}}`,
		// dr: the runaway fuse firing — a dropped send rejected at depth 8.
		`{"kind":"watch_send_dropped","seq":3,"job_id":"","watch_id":"w1","watch_send":{"key":{"watch_id":"w1","watch_target":"runaway"},"delivery_id":"dr","self_influence_depth":8,"diagnostic_reason":"runaway"}}`,
	}, "\n") + "\n"
	mustWrite(t, filepath.Join(sess, sid, "jobs.jsonl"), jobs)
	return base, sid
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestRun_LocateHuman(t *testing.T) {
	base, sid := fixture(t)
	var out, errb bytes.Buffer
	if code := run([]string{"locate", "--state-dir", base, sid}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), filepath.Join("sessions", sid, "jobs.jsonl")) {
		t.Errorf("locate output missing jobs subdir path:\n%s", out.String())
	}
	if !strings.Contains(out.String(), filepath.Join("sessions", sid+".api.jsonl")) {
		t.Errorf("locate output missing canonical API log path:\n%s", out.String())
	}
}

func TestRun_LocateJSON(t *testing.T) {
	base, sid := fixture(t)
	var out, errb bytes.Buffer
	if code := run([]string{"locate", "--json", "--state-dir", base, sid}, &out, &errb); code != 0 {
		t.Fatal(errb.String())
	}
	var p struct {
		JobsPath   string `json:"jobs_path"`
		APILogPath string `json:"api_log_path"`
	}
	if err := json.Unmarshal(out.Bytes(), &p); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if !strings.HasSuffix(p.JobsPath, filepath.Join("sessions", sid, "jobs.jsonl")) {
		t.Errorf("jobs_path = %q, want the subdir form", p.JobsPath)
	}
	if !strings.HasSuffix(p.APILogPath, filepath.Join("sessions", sid+".api.jsonl")) {
		t.Errorf("api_log_path = %q, want the sibling canonical API log", p.APILogPath)
	}
}

// The client-mutation store settles "did the user's input reach the daemon", so
// locate has to point a diagnostician at it like it does every other artifact.
func TestRun_LocateListsMutationsStore(t *testing.T) {
	base, sid := fixture(t)
	var out, errb bytes.Buffer
	if code := run([]string{"locate", "--state-dir", base, sid}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), filepath.Join("mutations", sid+".json")) {
		t.Errorf("locate output missing the client-mutation store path:\n%s", out.String())
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"locate", "--json", "--state-dir", base, sid}, &out, &errb); code != 0 {
		t.Fatal(errb.String())
	}
	var p struct {
		MutationsPath string `json:"mutations_path"`
	}
	if err := json.Unmarshal(out.Bytes(), &p); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if !strings.HasSuffix(p.MutationsPath, filepath.Join("mutations", sid+".json")) {
		t.Errorf("mutations_path = %q, want the bucket-level mutations/<sid>.json form", p.MutationsPath)
	}
}

func TestRun_WatchesRunawayFuse(t *testing.T) {
	base, sid := fixture(t)
	var out, errb bytes.Buffer
	if code := run([]string{"watches", "--state-dir", base, "--self-loops", sid}, &out, &errb); code != 0 {
		t.Fatal(errb.String())
	}
	if !strings.Contains(out.String(), "runaway") {
		t.Errorf("watches --self-loops should surface the fired runaway fuse:\n%s", out.String())
	}
}

func TestRun_TranscriptHealthHuman(t *testing.T) {
	base, sid := fixture(t)
	var out, errb bytes.Buffer
	if code := run([]string{"transcript", sid, "--state-dir", base, "--health"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	for _, want := range []string{sid, "longest_identical_run:", "truncation_warnings:", "stale_notifications:", "user_corrections (proxy):"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("--health output missing %q:\n%s", want, out.String())
		}
	}
}

func TestRun_TranscriptHealthJSON(t *testing.T) {
	base, sid := fixture(t)
	var out, errb bytes.Buffer
	if code := run([]string{"transcript", sid, "--state-dir", base, "--health", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	var res struct {
		SessionID string `json:"session_id"`
		Jobs      struct {
			ByTerminalReason map[string]int `json:"by_terminal_reason"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if res.SessionID != sid {
		t.Errorf("session_id = %q, want %q", res.SessionID, sid)
	}
}

// Flags must parse when they follow the selector — the documented
// `evener-doctor <cmd> <selector> [flags]` form. Go's flag package stops at the
// first non-flag arg, so without the leading-selector peel these are dropped.
func TestRun_FlagsAfterSelector(t *testing.T) {
	base, sid := fixture(t)

	// Both --state-dir and --count follow the selector here.
	var out, errb bytes.Buffer
	if code := run([]string{"transcript", sid, "--state-dir", base, "--count", "communicate"}, &out, &errb); code != 0 {
		t.Fatal(errb.String())
	}
	if !strings.Contains(out.String(), "communicate: 0 calls") {
		t.Errorf("--count after the selector was not applied; got:\n%s", out.String())
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"watches", sid, "--state-dir", base, "--watch", "nonexistent"}, &out, &errb); code != 0 {
		t.Fatal(errb.String())
	}
	if !strings.Contains(out.String(), "watch nonexistent not found") {
		t.Errorf("--watch after the selector was not applied; got:\n%s", out.String())
	}
}

func TestRun_UnknownSubcommand(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"frobnicate"}, &out, &errb); code != 2 {
		t.Errorf("unknown subcommand exit = %d, want 2", code)
	}
}

func TestRun_Help(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"--help"}, &out, &errb); code != 0 {
		t.Errorf("help exit = %d, want 0", code)
	}
	got := out.String()
	// Match the SUBCOMMANDS block's own line shape ("  <name>  <description>"),
	// not a bare substring: "jobs" and "watches" also appear in the prose above it.
	for _, sub := range []string{"locate", "transcript", "apilog", "jobs", "mutations", "watches", "tree", "plugins", "schedules", "lifecycle", "harnesses"} {
		if !strings.Contains(got, "\n  "+sub+" ") {
			t.Errorf("help should list subcommand %q; got:\n%s", sub, got)
		}
	}
}

func TestRun_NoSelectorErrors(t *testing.T) {
	base, _ := fixture(t)
	var out, errb bytes.Buffer
	if code := run([]string{"locate", "--state-dir", base}, &out, &errb); code != 1 {
		t.Errorf("no selector should exit 1, got %d", code)
	}
}

func TestRun_Lifecycle(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"lifecycle"}, &out, &errb); code != 0 {
		t.Fatalf("lifecycle exit = %d, stderr=%s", code, errb.String())
	}
	text := out.String()
	for _, kind := range []string{"session", "turn", "job", "delegate", "watch", "task", "goal", "hostOperation"} {
		if !strings.Contains(text, kind) {
			t.Errorf("lifecycle text omits machine %q", kind)
		}
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"lifecycle", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("lifecycle --json exit = %d, stderr=%s", code, errb.String())
	}
	var machines []struct {
		Kind   string `json:"kind"`
		States []struct {
			Name string `json:"name"`
		} `json:"states"`
	}
	if err := json.Unmarshal(out.Bytes(), &machines); err != nil {
		t.Fatalf("lifecycle --json is not a machine array: %v\n%s", err, out.String())
	}
	if len(machines) == 0 {
		t.Fatal("lifecycle --json returned no machines")
	}
	for _, machine := range machines {
		if machine.Kind == "" || len(machine.States) == 0 {
			t.Errorf("machine without kind or states: %+v", machine)
		}
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"lifecycle", "local:abc"}, &out, &errb); code != 2 {
		t.Errorf("stray selector exit = %d, want 2", code)
	}
}

// fixtureWithAPILogData writes canonical attempts and settlements beside a
// semantic transcript so cmdAPILog can aggregate and filter them.
const (
	normalAPIAttemptID     = "att_02wMz5TxuyedWwYBSOAa00"
	emptyAPIAttemptID      = "att_02wMz5TxuyedWwYBSOAa42"
	errorAPIAttemptID      = "att_02wMz5TxuyedWwYBSOAa01"
	cacheSpikeAPIAttemptID = "att_02wMz5TxuyedWwYBSOAa02"
)

func fixtureWithAPILogData(t *testing.T) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	sid = "02wLIRxqmq3AUo6vl2OW37"
	bucket := filepath.Join(base, "evener", "projects", "project-test-0123456789")
	sess := filepath.Join(bucket, "sessions")
	if err := os.MkdirAll(filepath.Join(sess, sid), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(sess, sid+".transcript.jsonl"), `{"kind":"header","format_version":2,"session_id":"`+sid+`"}`+"\n")

	attempts := []apilog.APIAttemptRecord{
		commandAPIAttempt(1, apilog.AttemptSuccess, 120, 1000, 200, 200, 42, 1),
		commandAPIAttempt(2, apilog.AttemptSuccess, 80, 500, 0, 100, 0, 0),
		commandAPIAttempt(3, apilog.AttemptProviderTimeout, 200, 0, 0, 0, 0, 0),
		commandAPIAttempt(4, apilog.AttemptSuccess, 300, 60000, 500, 1000, 100, 2),
	}
	// Keep the attempt IDs stable so filter assertions can identify table rows.
	// The empty row intentionally contains the normal row's text-length marker;
	// unrelated identity fields must not be mistaken for filtered-out row data.
	attempts[0].AttemptID = normalAPIAttemptID
	attempts[1].AttemptID = emptyAPIAttemptID
	attempts[2].AttemptID = errorAPIAttemptID
	attempts[3].AttemptID = cacheSpikeAPIAttemptID
	var lines []string
	for _, attempt := range attempts {
		attemptLine, err := json.Marshal(attempt)
		if err != nil {
			t.Fatal(err)
		}
		settlement := apilog.APIAttemptGroupSettlement{
			Kind:              "attempt_group_settlement",
			SchemaVersion:     1,
			AttemptGroupID:    attempt.AttemptGroupID,
			FinalAttemptID:    attempt.AttemptID,
			FinalAttemptCount: 1,
			Outcome:           attempt.Outcome,
			SettledAt:         attempt.Timestamp.Add(time.Second),
		}
		settlementLine, err := json.Marshal(settlement)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, string(attemptLine), string(settlementLine))
	}
	mustWrite(t, filepath.Join(sess, sid+".api.jsonl"), strings.Join(lines, "\n")+"\n")
	mustWrite(t, filepath.Join(sess, sid+".meta.json"), `{"id":"`+sid+`"}`)
	mustWrite(t, filepath.Join(sess, sid, "jobs.jsonl"), "")
	return base, sid
}

func commandAPIAttempt(index int, outcome apilog.AttemptOutcomeClass, latency int64, input, output, cacheRead, textLength, toolCalls int) apilog.APIAttemptRecord {
	attempt := apilog.APIAttemptRecord{
		Kind:             "api_attempt",
		SchemaVersion:    1,
		AttemptID:        identifier.MustNewAPIAttemptID(),
		AttemptGroupID:   fmt.Sprintf("ag_command_%d", index),
		AttemptIndex:     1,
		Timestamp:        time.Unix(int64(index), 0).UTC(),
		LatencyMS:        latency,
		ProviderInstance: "openai",
		RequestModel:     "gpt-test",
		Request: apilog.APIAttemptRequest{
			Method:         "POST",
			Endpoint:       "https://provider.test/v1/responses",
			Body:           apilog.EncodeBody([]byte("{}")),
			Model:          "gpt-test",
			EndpointFamily: "chat",
			HistoryMode:    "full_history",
		},
		Outcome: outcome,
	}
	if outcome == apilog.AttemptSuccess {
		attempt.Response = &apilog.APIAttemptResponse{
			StatusCode:    new(200),
			Body:          apilog.EncodeBody([]byte("{}")),
			Model:         "gpt-test",
			FinishReason:  "stop",
			TextLength:    new(textLength),
			ToolCallCount: new(toolCalls),
			Usage: apilog.Usage{
				InputTokens:     new(input),
				OutputTokens:    new(output),
				TotalTokens:     new(input + output),
				CacheReadTokens: &cacheRead,
			},
		}
	} else {
		attempt.ErrorClass = "timeout"
		attempt.ErrorMessage = "provider-body-sentinel: quota detail"
	}
	return attempt
}

func requireAPILogTableRow(t *testing.T, output, wantAttemptID, wantMarker string) {
	t.Helper()
	var rows []string
	for line := range strings.SplitSeq(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && identifier.ValidateAPIAttemptID(fields[0]) == nil {
			rows = append(rows, line)
		}
	}
	if len(rows) != 1 {
		t.Fatalf("rendered API log table has %d rows, want 1:\n%s", len(rows), output)
	}
	fields := strings.Fields(rows[0])
	if fields[0] != wantAttemptID {
		t.Errorf("rendered API log attempt = %q, want %q; row:\n%s", fields[0], wantAttemptID, rows[0])
	}
	if !strings.Contains(rows[0], wantMarker) {
		t.Errorf("rendered API log row missing %q:\n%s", wantMarker, rows[0])
	}
}

func requireAPILogTableColumn(t *testing.T, output, attemptID, column, want string) {
	t.Helper()
	lines := strings.Split(output, "\n")
	var header, row string
	for _, line := range lines {
		if strings.HasPrefix(line, "attempt_id ") {
			header = line
		}
		if strings.HasPrefix(line, attemptID+" ") {
			row = line
		}
	}
	if header == "" || row == "" {
		t.Fatalf("API-log table missing header or row for %s:\n%s", attemptID, output)
	}
	start := strings.Index(header, column)
	if start < 0 {
		t.Fatalf("API-log table has no %q column:\n%s", column, output)
	}
	end := len(row)
	for field := range strings.FieldsSeq(header) {
		position := strings.Index(header, field)
		if position > start && position < end {
			end = position
		}
	}
	if start >= len(row) {
		t.Fatalf("API-log row ends before %q column:\n%s", column, output)
	}
	if end > len(row) {
		end = len(row)
	}
	if got := strings.TrimSpace(row[start:end]); got != want {
		t.Fatalf("API-log %s column = %q, want %q:\n%s", column, got, want, output)
	}
}

// treeGrandchildSID is the delegate two hops below the root in
// fixtureWithTreeData; it is only reachable when the depth limit allows a
// second expansion hop.
const treeGrandchildSID = "02wLIRxqmq3AUo6vl2OW38"

// fixtureWithTreeData writes a session state tree with stable delegate events
// in the root's delegates.jsonl and observed_by in meta.json so cmdTree has
// edges to walk. The tree is two delegate hops deep (root -> child ->
// grandchild) so depth limits have a visible effect.
func fixtureWithTreeData(t *testing.T) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	sid = "02wLIRxqmq3AUo6vl2OW37"
	childSID := "02wLIRxqmq3AUo6vl2OW39"
	grandchildSID := treeGrandchildSID
	observerSID := "02wLIRxqmq3AUo6vl2OW3A"
	bucket := filepath.Join(base, "evener", "projects", "project-test-0123456789")
	sess := filepath.Join(bucket, "sessions")
	if err := os.MkdirAll(filepath.Join(sess, sid), 0o755); err != nil {
		t.Fatal(err)
	}
	// Create a child session directory so the tree can resolve it.
	if err := os.MkdirAll(filepath.Join(sess, childSID), 0o755); err != nil {
		t.Fatal(err)
	}
	// Create a grandchild session directory (delegate under the child).
	if err := os.MkdirAll(filepath.Join(sess, grandchildSID), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(sess, sid+".transcript.jsonl"),
		`{"kind":"header","format_version":2,"session_id":"`+sid+`"}`+"\n")
	// Child transcript (minimal).
	mustWrite(t, filepath.Join(sess, childSID+".transcript.jsonl"),
		`{"kind":"header","format_version":2,"session_id":"`+childSID+`"}`+"\n")
	// Grandchild transcript (minimal).
	mustWrite(t, filepath.Join(sess, grandchildSID+".transcript.jsonl"),
		`{"kind":"header","format_version":2,"session_id":"`+grandchildSID+`"}`+"\n")
	// Root meta with observed_by for observer edges.
	mustWrite(t, filepath.Join(sess, sid+".meta.json"),
		`{"id":"`+sid+`","observed_by":["`+observerSID+`"]}`)
	// Child and grandchild meta point back to the root-session controller store.
	mustWrite(t, filepath.Join(sess, childSID+".meta.json"), `{"id":"`+childSID+`","job_tree_root_session_id":"`+sid+`"}`)
	mustWrite(t, filepath.Join(sess, grandchildSID+".meta.json"), `{"id":"`+grandchildSID+`","job_tree_root_session_id":"`+sid+`"}`)
	// One root-owned stable journal carries both delegate descriptors. Nested
	// ownership and parent_delegate_id provide the two tree hops.
	delegates := strings.Join([]string{
		`{"version":1}`,
		`{"events":[{"kind":"delegate_created","seq":1,"delegate_id":"d1","created":{"descriptor":{"child_session_id":"` + childSID + `","transcript_ref":"proj:project-test-0123456789:` + childSID + `","owner_session_id":"` + sid + `","task":"child task","agent_type":"test-agent","tool_name_ceiling":["communicate"],"resumable":true}}},{"kind":"delegate_run_started","seq":2,"delegate_id":"d1","run_started":{"generation":1,"trigger":"initial","started_at":"2026-07-31T18:00:00Z"}},{"kind":"delegate_created","seq":3,"delegate_id":"d2","created":{"descriptor":{"child_session_id":"` + grandchildSID + `","transcript_ref":"proj:project-test-0123456789:` + grandchildSID + `","parent_delegate_id":"d1","owner_session_id":"` + childSID + `","task":"grandchild task","agent_type":"test-agent","tool_name_ceiling":["communicate"],"resumable":true}}},{"kind":"delegate_run_started","seq":4,"delegate_id":"d2","run_started":{"generation":1,"trigger":"initial","started_at":"2026-07-31T18:00:01Z"}}]}`,
	}, "\n") + "\n"
	mustWrite(t, filepath.Join(sess, sid, "delegates.jsonl"), delegates)
	return base, sid
}

func TestRun_APILogHuman(t *testing.T) {
	base, sid := fixtureWithAPILogData(t)
	var out, errb bytes.Buffer
	if code := run([]string{"apilog", "--state-dir", base, sid}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	outStr := out.String()
	if !strings.Contains(outStr, "session") {
		t.Errorf("apilog output missing session line:\n%s", outStr)
	}
	if !strings.Contains(outStr, "calls=4") {
		t.Errorf("apilog output missing totals; got:\n%s", outStr)
	}
	if !strings.Contains(outStr, "settlements=4/4") {
		t.Errorf("apilog output missing settlement truth; got:\n%s", outStr)
	}
	if strings.Contains(outStr, "provider-body-sentinel") || strings.Contains(outStr, "quota detail") {
		t.Errorf("apilog human output exposed provider body-derived error text:\n%s", outStr)
	}
}

func TestRun_APILogJSON(t *testing.T) {
	base, sid := fixtureWithAPILogData(t)
	var out, errb bytes.Buffer
	if code := run([]string{"apilog", "--json", "--state-dir", base, sid}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	var res struct {
		SessionID string `json:"session_id"`
		Calls     []struct {
			Outcome    apilog.AttemptOutcomeClass `json:"outcome"`
			ErrorClass string                     `json:"error_class"`
			StatusCode int                        `json:"status_code"`
		} `json:"calls"`
		Settlements struct {
			Total     int  `json:"total"`
			Truncated bool `json:"truncated"`
			Records   []struct {
				AttemptGroupID     string `json:"attempt_group_id"`
				ForensicIncomplete bool   `json:"forensic_incomplete"`
			} `json:"records"`
		} `json:"settlements"`
		Totals struct {
			Calls int `json:"calls"`
		} `json:"totals"`
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if res.SessionID != sid {
		t.Errorf("session_id = %q, want %q", res.SessionID, sid)
	}
	if res.Totals.Calls != 4 {
		t.Errorf("totals.calls = %d, want 4", res.Totals.Calls)
	}
	if res.Settlements.Total != 4 || res.Settlements.Truncated || len(res.Settlements.Records) != 4 {
		t.Errorf("settlements = %+v, want four complete records", res.Settlements)
	}
	if strings.Contains(out.String(), "provider-body-sentinel") || strings.Contains(out.String(), "quota detail") {
		t.Errorf("apilog JSON exposed provider body-derived error text:\n%s", out.String())
	}
}

func TestRun_APILogFlags(t *testing.T) {
	base, sid := fixtureWithAPILogData(t)

	t.Run("empty", func(t *testing.T) {
		var out, errb bytes.Buffer
		if code := run([]string{"apilog", "--state-dir", base, "--empty", sid}, &out, &errb); code != 0 {
			t.Fatalf("exit %d, stderr=%s", code, errb.String())
		}
		requireAPILogTableColumn(t, out.String(), emptyAPIAttemptID, "empty", "true")
	})

	t.Run("errors", func(t *testing.T) {
		var out, errb bytes.Buffer
		if code := run([]string{"apilog", "--state-dir", base, "--errors", sid}, &out, &errb); code != 0 {
			t.Fatalf("exit %d, stderr=%s", code, errb.String())
		}
		requireAPILogTableColumn(t, out.String(), errorAPIAttemptID, "outcome", string(apilog.AttemptProviderTimeout))
		requireAPILogTableColumn(t, out.String(), errorAPIAttemptID, "error_class", "timeout")
		if strings.Contains(out.String(), "provider-body-sentinel") || strings.Contains(out.String(), "quota detail") {
			t.Fatalf("--errors output exposed provider body-derived error text:\n%s", out.String())
		}
	})

	t.Run("cache-spikes", func(t *testing.T) {
		var out, errb bytes.Buffer
		if code := run([]string{"apilog", "--state-dir", base, "--cache-spikes", sid}, &out, &errb); code != 0 {
			t.Fatalf("exit %d, stderr=%s", code, errb.String())
		}
		requireAPILogTableRow(t, out.String(), cacheSpikeAPIAttemptID, "60000")
	})

	t.Run("summary", func(t *testing.T) {
		// The per-call table emits a header column "uncached" and per-call model
		// rows ("gpt-test"). The summary view must omit the whole table.
		var full, fullErr bytes.Buffer
		if code := run([]string{"apilog", "--state-dir", base, sid}, &full, &fullErr); code != 0 {
			t.Fatalf("full run exit %d, stderr=%s", code, fullErr.String())
		}
		if !strings.Contains(full.String(), "uncached") {
			t.Fatalf("full apilog should render the per-call table header; got:\n%s", full.String())
		}

		var out, errb bytes.Buffer
		if code := run([]string{"apilog", "--state-dir", base, "--summary", sid}, &out, &errb); code != 0 {
			t.Fatalf("exit %d, stderr=%s", code, errb.String())
		}
		if strings.Contains(out.String(), "uncached") {
			t.Errorf("--summary should omit the per-call table header; got:\n%s", out.String())
		}
		if strings.Contains(out.String(), "gpt-test") {
			t.Errorf("--summary should not list per-call model rows; got:\n%s", out.String())
		}
		if !strings.Contains(out.String(), "calls=4") {
			t.Errorf("--summary must still include the aggregate totals line; got:\n%s", out.String())
		}
	})
}

func TestRun_APILogNoSelector(t *testing.T) {
	base, _ := fixtureWithAPILogData(t)
	var out, errb bytes.Buffer
	if code := run([]string{"apilog", "--state-dir", base}, &out, &errb); code != 1 {
		t.Errorf("no selector should exit 1, got %d", code)
	}
}

// fixtureWithCorruptAPILogData writes a session whose API log has one valid
// attempt followed by one corrupt raw line, for exercising `apilog
// --validate`'s problem-reporting and nonzero-exit path.
func fixtureWithCorruptAPILogData(t *testing.T) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	sid = "02wLIRxqmq3AUo6vl2OW38"
	bucket := filepath.Join(base, "evener", "projects", "project-test-0123456789")
	sess := filepath.Join(bucket, "sessions")
	if err := os.MkdirAll(filepath.Join(sess, sid), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(sess, sid+".transcript.jsonl"), `{"kind":"header","format_version":2,"session_id":"`+sid+`"}`+"\n")
	mustWrite(t, filepath.Join(sess, sid+".meta.json"), `{"id":"`+sid+`"}`)
	mustWrite(t, filepath.Join(sess, sid, "jobs.jsonl"), "")

	attempt := commandAPIAttempt(1, apilog.AttemptSuccess, 100, 10, 5, 0, 1, 0)
	attemptLine, err := json.Marshal(attempt)
	if err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(sess, sid+".api.jsonl"), string(attemptLine)+"\n"+"{bad json}\n")
	return base, sid
}

func TestRun_APILogValidateHuman(t *testing.T) {
	base, sid := fixtureWithAPILogData(t)
	var out, errb bytes.Buffer
	if code := run([]string{"apilog", "--state-dir", base, "--validate", sid}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	outStr := out.String()
	if !strings.Contains(outStr, "records_ok=8") {
		t.Errorf("validate output missing records_ok=8 (4 attempts + 4 settlements); got:\n%s", outStr)
	}
}

func TestRun_APILogValidateJSON(t *testing.T) {
	base, sid := fixtureWithAPILogData(t)
	var out, errb bytes.Buffer
	if code := run([]string{"apilog", "--json", "--state-dir", base, "--validate", sid}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	var res struct {
		SessionID    string `json:"session_id"`
		RecordsOK    int    `json:"records_ok"`
		Problems     []any  `json:"problems"`
		ProblemCount int    `json:"problem_count"`
		Clean        bool   `json:"clean"`
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if res.SessionID != sid || res.RecordsOK != 8 || !res.Clean || res.ProblemCount != 0 {
		t.Errorf("validate json = %+v", res)
	}
}

// TestRun_APILogHealthHuman covers `apilog --health`'s one-line verdict over
// fixtureWithAPILogData: four attempts, each its own settled single-attempt
// group (so no retry storm, no unsettled group), one recorded-empty
// success, and one provider-timeout error (recorded error_class "timeout",
// which classifyAPIErrorClass buckets retryable).
func TestRun_APILogHealthHuman(t *testing.T) {
	base, sid := fixtureWithAPILogData(t)
	var out, errb bytes.Buffer
	if code := run([]string{"apilog", "--state-dir", base, "--health", sid}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	outStr := out.String()
	// The `*` on quota must carry a footnote explaining what a zero proves, so
	// a reader of a pre-fix log does not read "quota=0" as "no quota errors".
	for _, want := range []string{"session " + sid, "attempts=4", "recorded_empty=1", "retry_storm_groups=0", "unsettled_groups=0", "quota=0*", "permanent=0", "retryable=1", "errors_by_class.quota", "cannot tell"} {
		if !strings.Contains(outStr, want) {
			t.Errorf("apilog --health output missing %q; got:\n%s", want, outStr)
		}
	}
}

func TestRun_SchedulesWithHubConfig(t *testing.T) {
	hubRoot := t.TempDir()
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("EVENER_STATE_DIR", "")
	schedDir := filepath.Join(hubRoot, "schedules")
	if err := os.MkdirAll(schedDir, 0o755); err != nil {
		t.Fatal(err)
	}

	sid := identifier.MustNewSessionID()
	bucket := filepath.Join(stateHome, "evener", "projects", "project-sched-0123456789")
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(bucket, "sessions", sid+".transcript.jsonl"),
		`{"kind":"header","format_version":2,"session_id":"`+sid+`"}`+"\n")
	if err := schema.SaveSessionMeta(bucket, schema.SessionMeta{
		ID:        sid,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/work/old"},
	}); err != nil {
		t.Fatal(err)
	}

	mustWrite(t, filepath.Join(schedDir, "morning.toml"), `
id = "morning"
enabled = true
cron = "0 8 * * *"
timezone = "America/New_York"
session = "sticky"
model = "openai/gpt-5.2"
cwd = "/work/new"
prompt = "morning check"
`)
	mustWrite(t, filepath.Join(schedDir, "state.json"),
		`{"version":1,"jobs":{"morning":{"last_slot":"2099-01-01T00:00:00Z","target_session":"local:`+sid+`","runs":[]}}}`+"\n")

	hubToml := filepath.Join(t.TempDir(), "hub.toml")
	mustWrite(t, hubToml, fmt.Sprintf("hub_state_root = %q\n", hubRoot))

	var out, errb bytes.Buffer
	if code := run([]string{"schedules", "--hub-config", hubToml, "--json"}, &out, &errb); code != 0 {
		t.Fatalf("schedules --json exit %d, stderr=%s", code, errb.String())
	}
	var findings []schedule.Finding
	if err := json.Unmarshal(out.Bytes(), &findings); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	var sawSummary bool
	for _, f := range findings {
		if f.JobID == "morning" && f.Condition == schedule.ConditionJobSummary {
			sawSummary = true
		}
		if f.JobID == "morning" && f.Condition == schedule.ConditionStickySessionGone {
			t.Fatalf("falsely reported sticky_session_gone: %+v", findings)
		}
	}
	if !sawSummary {
		t.Fatalf("expected job_summary; got %+v", findings)
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"schedules", "--hub-config", hubToml}, &out, &errb); code != 0 {
		t.Fatalf("schedules human exit %d, stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), "morning") {
		t.Errorf("schedules human output missing job id:\n%s", out.String())
	}
}

func TestRun_SchedulesHubConfigUsesDefaultStateRoot(t *testing.T) {
	hubRoot := t.TempDir()
	defaultStateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", defaultStateHome)
	t.Setenv("EVENER_STATE_DIR", "")

	schedDir := filepath.Join(hubRoot, "schedules")
	if err := os.MkdirAll(schedDir, 0o755); err != nil {
		t.Fatal(err)
	}

	sid := identifier.MustNewSessionID()
	bucket := filepath.Join(defaultStateHome, "evener", "projects", "project-default-0123456789")
	if err := os.MkdirAll(filepath.Join(bucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(bucket, "sessions", sid+".transcript.jsonl"),
		`{"kind":"header","format_version":2,"session_id":"`+sid+`"}`+"\n")
	if err := schema.SaveSessionMeta(bucket, schema.SessionMeta{
		ID:        sid,
		ProfileID: "openai",
		Model:     "gpt-5.2",
		EnvInfo:   schema.EnvironmentInfo{WorkingDir: "/work/default-old"},
	}); err != nil {
		t.Fatal(err)
	}

	mustWrite(t, filepath.Join(schedDir, "nightly.toml"), `
id = "nightly"
enabled = true
cron = "0 8 * * *"
timezone = "UTC"
session = "sticky"
model = "openai/gpt-5.2"
cwd = "/work/default-new"
prompt = "nightly check"
`)
	mustWrite(t, filepath.Join(schedDir, "state.json"),
		`{"version":1,"jobs":{"nightly":{"last_slot":"2099-01-01T00:00:00Z","target_session":"local:`+sid+`","runs":[]}}}`+"\n")

	// hub.toml overrides only hub_state_root: sessions must still resolve under
	// the default state home, not under hub_state_root.
	hubToml := filepath.Join(t.TempDir(), "hub.toml")
	mustWrite(t, hubToml, fmt.Sprintf("hub_state_root = %q\n", hubRoot))

	var out, errb bytes.Buffer
	if code := run([]string{"schedules", "--hub-config", hubToml, "--json"}, &out, &errb); code != 0 {
		t.Fatalf("schedules --json exit %d, stderr=%s", code, errb.String())
	}
	var findings []schedule.Finding
	if err := json.Unmarshal(out.Bytes(), &findings); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	var sawSummary bool
	for _, f := range findings {
		if f.JobID == "nightly" && f.Condition == schedule.ConditionJobSummary {
			sawSummary = true
		}
		if f.JobID == "nightly" && f.Condition == schedule.ConditionStickySessionGone {
			t.Fatalf("falsely reported sticky_session_gone when session exists in default state root: %+v", findings)
		}
	}
	if !sawSummary {
		t.Fatalf("expected job_summary from default state root session; got %+v", findings)
	}
}

func TestRun_SchedulesDefaultPathIgnoresEVENERStateDir(t *testing.T) {
	stateHome := t.TempDir()
	unrelatedBucket := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("EVENER_STATE_DIR", unrelatedBucket)

	hubRoot := filepath.Join(stateHome, "evener")
	schedDir := filepath.Join(hubRoot, "schedules")
	sid := identifier.MustNewSessionID()
	realBucket := filepath.Join(hubRoot, "projects", "proj-0123456789")
	if err := os.MkdirAll(schedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(realBucket, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(realBucket, "sessions", sid+".meta.json"),
		`{"id":"`+sid+`","model":"openai/gpt-5.2","env_info":{"working_dir":"/work/repo"},"config":{}}`+"\n")
	mustWrite(t, filepath.Join(schedDir, "daily.toml"), `
id = "daily"
enabled = true
cron = "0 8 * * *"
timezone = "UTC"
session = "sticky"
model = "openai/gpt-5.2"
cwd = "/work/repo"
prompt = "check"
`)
	mustWrite(t, filepath.Join(schedDir, "state.json"),
		`{"version":1,"jobs":{"daily":{"last_slot":"2099-01-01T00:00:00Z","target_session":"local:`+sid+`","runs":[]}}}`+"\n")

	var out, errb bytes.Buffer
	if code := run([]string{"schedules", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("schedules --json exit %d, stderr=%s", code, errb.String())
	}
	var findings []schedule.Finding
	if err := json.Unmarshal(out.Bytes(), &findings); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	for _, f := range findings {
		if f.Condition == schedule.ConditionStickySessionGone || f.Condition == schedule.ConditionExplicitSessionMissing {
			t.Fatalf("EVENER_STATE_DIR leaked into default schedule doctor path: %+v", findings)
		}
	}
}

func TestRun_SchedulesUsesHubConfigStateGlobAndPrecedence(t *testing.T) {
	emptyStateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", emptyStateHome)
	t.Setenv("EVENER_STATE_DIR", "")

	hubRoot := filepath.Join(t.TempDir(), "hub-state")
	schedDir := filepath.Join(hubRoot, "schedules")
	customBase := filepath.Join(t.TempDir(), "custom-buckets")
	customBucket := filepath.Join(customBase, "proj-custom")
	sid := identifier.MustNewSessionID()
	for _, dir := range []string{schedDir, filepath.Join(customBucket, "sessions")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite(t, filepath.Join(customBucket, "sessions", sid+".meta.json"),
		`{"id":"`+sid+`","model":"openai/gpt-5.2","env_info":{"working_dir":"/work/repo"},"config":{}}`+"\n")
	mustWrite(t, filepath.Join(schedDir, "explicit.toml"), `
id = "explicit"
enabled = true
cron = "0 8 * * *"
timezone = "UTC"
session = "local:`+sid+`"
prompt = "ping"
`)
	hubCfgPath := filepath.Join(t.TempDir(), "hub.toml")
	mustWrite(t, hubCfgPath,
		fmt.Sprintf("hub_state_root = %q\nstate_glob = %q\n", hubRoot, filepath.Join(customBase, "*")))

	// 1) Configured state_glob finds the local target without --state-dir.
	var out, errb bytes.Buffer
	if code := run([]string{"schedules", "--hub-config", hubCfgPath, "--json"}, &out, &errb); code != 0 {
		t.Fatalf("schedules --hub-config exit %d, stderr=%s", code, errb.String())
	}
	var findings []schedule.Finding
	if err := json.Unmarshal(out.Bytes(), &findings); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	for _, f := range findings {
		if f.Condition == schedule.ConditionExplicitSessionMissing || f.Condition == schedule.ConditionSessionCheckUnavailable {
			t.Fatalf("configured state_glob missed local target: %+v", findings)
		}
	}

	// 2) Explicit --state-dir takes precedence over configured state_glob.
	out.Reset()
	errb.Reset()
	overrideEmpty := t.TempDir()
	if code := run([]string{"schedules", "--hub-config", hubCfgPath, "--state-dir", overrideEmpty, "--json"}, &out, &errb); code != 0 {
		t.Fatalf("schedules --hub-config --state-dir exit %d, stderr=%s", code, errb.String())
	}
	findings = nil
	if err := json.Unmarshal(out.Bytes(), &findings); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	foundMissing := false
	for _, f := range findings {
		if f.Condition == schedule.ConditionExplicitSessionMissing {
			foundMissing = true
		}
	}
	if !foundMissing {
		t.Fatalf("--state-dir did not override state_glob: %+v", findings)
	}

	// 3) Uninspectable state_glob (bad pattern or relative path) reports session_check_unavailable instead of FAIL.
	for _, badGlob := range []string{"[unclosed", "relative/projects/*"} {
		badCfgPath := filepath.Join(t.TempDir(), "hub-bad.toml")
		mustWrite(t, badCfgPath, fmt.Sprintf("hub_state_root = %q\nstate_glob = %q\n", hubRoot, badGlob))
		out.Reset()
		errb.Reset()
		if code := run([]string{"schedules", "--hub-config", badCfgPath, "--json"}, &out, &errb); code != 0 {
			t.Fatalf("schedules bad state_glob=%q exit %d, stderr=%s", badGlob, code, errb.String())
		}
		findings = nil
		if err := json.Unmarshal(out.Bytes(), &findings); err != nil {
			t.Fatalf("invalid json: %v\n%s", err, out.String())
		}
		sawUnavailable := false
		for _, f := range findings {
			if f.Condition == schedule.ConditionExplicitSessionMissing {
				t.Fatalf("bad state_glob=%q emitted false explicit_session_missing: %+v", badGlob, findings)
			}
			if f.Condition == schedule.ConditionSessionCheckUnavailable {
				sawUnavailable = true
			}
		}
		if !sawUnavailable {
			t.Fatalf("bad state_glob=%q missing session_check_unavailable: %+v", badGlob, findings)
		}
	}
}

func TestRun_SchedulesDirAndStateDirFlags(t *testing.T) {
	schedDir := t.TempDir()
	stateDir := t.TempDir()
	missingSID := identifier.MustNewSessionID()

	mustWrite(t, filepath.Join(schedDir, "explicit.toml"), `
id = "explicit"
enabled = true
cron = "0 8 * * *"
timezone = "UTC"
session = "local:`+missingSID+`"
prompt = "ping"
`)
	mustWrite(t, filepath.Join(schedDir, "state.json"),
		`{"version":1,"jobs":{"explicit":{"last_slot":"2099-01-01T00:00:00Z","runs":[]}}}`+"\n")

	// Without --state-dir: lists job, reports session check unavailable instead of false missing.
	var out, errb bytes.Buffer
	if code := run([]string{"schedules", "--schedules-dir", schedDir, "--json"}, &out, &errb); code != 0 {
		t.Fatalf("schedules without --state-dir exit %d, stderr=%s", code, errb.String())
	}
	var withoutState []schedule.Finding
	if err := json.Unmarshal(out.Bytes(), &withoutState); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	var sawUnavailable, sawMissing bool
	for _, f := range withoutState {
		if f.JobID == "explicit" && f.Condition == schedule.ConditionSessionCheckUnavailable {
			sawUnavailable = true
		}
		if f.JobID == "explicit" && f.Condition == schedule.ConditionExplicitSessionMissing {
			sawMissing = true
		}
	}
	if !sawUnavailable || sawMissing {
		t.Fatalf("without --state-dir: want session_check_unavailable and no missing; got %+v", withoutState)
	}

	// With --state-dir: runs local session existence check and finds explicit_session_missing.
	out.Reset()
	errb.Reset()
	if code := run([]string{"schedules", "--schedules-dir", schedDir, "--state-dir", stateDir, "--json"}, &out, &errb); code != 0 {
		t.Fatalf("schedules with --state-dir exit %d, stderr=%s", code, errb.String())
	}
	var withState []schedule.Finding
	if err := json.Unmarshal(out.Bytes(), &withState); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	sawMissing = false
	for _, f := range withState {
		if f.JobID == "explicit" && f.Condition == schedule.ConditionExplicitSessionMissing {
			sawMissing = true
		}
	}
	if !sawMissing {
		t.Fatalf("with --state-dir: want explicit_session_missing; got %+v", withState)
	}
}

func TestRun_SchedulesDefaultHubConfigFallback(t *testing.T) {
	xdgConfig := t.TempDir()
	xdgState := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdgConfig)
	t.Setenv("XDG_STATE_HOME", xdgState)
	t.Setenv("EVENER_STATE_DIR", "")

	schedDir := filepath.Join(xdgState, "evener", "schedules")
	if err := os.MkdirAll(schedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(schedDir, "default-job.toml"), `
id = "default-job"
enabled = true
cron = "0 8 * * *"
timezone = "UTC"
session = "fresh"
model = "openai/gpt-5.2"
cwd = "/work/default"
prompt = "default check"
`)

	var out, errb bytes.Buffer
	if code := run([]string{"schedules", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("schedules default exit %d, stderr=%s", code, errb.String())
	}
	var findings []schedule.Finding
	if err := json.Unmarshal(out.Bytes(), &findings); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if len(findings) == 0 || findings[0].JobID != "default-job" || findings[0].Condition != schedule.ConditionJobSummary {
		t.Fatalf("expected default-job summary; got %+v", findings)
	}
}

func TestRun_SchedulesFlagErrors(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"schedules", "--hub-config", "/a", "--schedules-dir", "/b"}, &out, &errb); code != 1 {
		t.Errorf("mutually exclusive flags exit = %d, want 1", code)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"schedules", "--hub-config", filepath.Join(t.TempDir(), "missing.toml")}, &out, &errb); code != 1 {
		t.Errorf("missing explicit --hub-config exit = %d, want 1", code)
	}
	badCfg := filepath.Join(t.TempDir(), "hub.toml")
	mustWrite(t, badCfg, "hub_state_root = [invalid\n")
	out.Reset()
	errb.Reset()
	if code := run([]string{"schedules", "--hub-config", badCfg}, &out, &errb); code != 1 {
		t.Errorf("invalid --hub-config exit = %d, want 1", code)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"schedules", "local:abc"}, &out, &errb); code != 2 {
		t.Errorf("stray selector exit = %d, want 2", code)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"schedules", "--definitely-invalid"}, &out, &errb); code != 2 {
		t.Errorf("invalid flag exit = %d, want 2", code)
	}
}

func TestRun_APILogHealthJSON(t *testing.T) {
	base, sid := fixtureWithAPILogData(t)
	var out, errb bytes.Buffer
	if code := run([]string{"apilog", "--json", "--state-dir", base, "--health", sid}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	var res struct {
		SessionID                string         `json:"session_id"`
		Attempts                 int            `json:"attempts"`
		RecordedEmpty            int            `json:"recorded_empty"`
		RecordedEmptyCaveat      string         `json:"recorded_empty_caveat"`
		RetryStormGroups         int            `json:"retry_storm_groups"`
		UnsettledGroups          int            `json:"unsettled_groups"`
		ErrorsByClass            map[string]int `json:"errors_by_class"`
		ErrorsByClassQuotaCaveat string         `json:"errors_by_class_quota_caveat"`
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if res.SessionID != sid || res.Attempts != 4 || res.RecordedEmpty != 1 || res.RetryStormGroups != 0 || res.UnsettledGroups != 0 {
		t.Errorf("health json = %+v", res)
	}
	if res.ErrorsByClass["retryable"] != 1 || res.ErrorsByClass["permanent"] != 0 || res.ErrorsByClass["quota"] != 0 {
		t.Errorf("errors_by_class = %+v, want retryable=1 permanent=0 quota=0", res.ErrorsByClass)
	}
	if res.RecordedEmptyCaveat == "" {
		t.Errorf("recorded_empty_caveat must be present")
	}
	if res.ErrorsByClassQuotaCaveat == "" || !strings.Contains(res.ErrorsByClassQuotaCaveat, "quota") {
		t.Errorf("errors_by_class_quota_caveat must be present and explain what a quota zero proves on a pre-fix log; got %q", res.ErrorsByClassQuotaCaveat)
	}
	if strings.Contains(out.String(), "provider-body-sentinel") || strings.Contains(out.String(), "quota detail") {
		t.Errorf("apilog --health JSON exposed provider body-derived error text:\n%s", out.String())
	}
}

// TestRun_APILogValidateReportsProblemsAndNonzeroExit is the load-bearing CLI
// test: --validate is the first evener-doctor subcommand whose exit code
// signals "findings", not just "the tool ran" (recorded in kata 7x84's
// exit-code decision).
func TestRun_APILogValidateReportsProblemsAndNonzeroExit(t *testing.T) {
	base, sid := fixtureWithCorruptAPILogData(t)
	var out, errb bytes.Buffer
	code := run([]string{"apilog", "--state-dir", base, "--validate", sid}, &out, &errb)
	if code != 1 {
		t.Fatalf("exit = %d, want 1 (structural problems found); stdout=%s stderr=%s", code, out.String(), errb.String())
	}
	outStr := out.String()
	if !strings.Contains(outStr, "offset") {
		t.Errorf("validate output missing offset column; got:\n%s", outStr)
	}
}

func TestRun_APILogValidateNoSelector(t *testing.T) {
	base, _ := fixtureWithAPILogData(t)
	var out, errb bytes.Buffer
	if code := run([]string{"apilog", "--state-dir", base, "--validate"}, &out, &errb); code != 1 {
		t.Errorf("no selector should exit 1, got %d", code)
	}
}

// fixtureWithJobsData writes a session whose jobs.jsonl records one completed
// job and one the run timeout stopped with no output — the shape the 2026-07-31
// diagnosis could only reach through the live daemon's /status endpoint.
const (
	commandCompletedJobID = "job_02wLIRxqmq3AUo6vl2OW40"
	commandTimeoutJobID   = "job_02wLIRxqmq3AUo6vl2OW41"
)

func fixtureWithJobsData(t *testing.T) (base, sid string) {
	t.Helper()
	base = t.TempDir()
	sid = "02wLIRxqmq3AUo6vl2OW37"
	bucket := filepath.Join(base, "evener", "projects", "project-test-0123456789")
	sess := filepath.Join(bucket, "sessions")
	if err := os.MkdirAll(filepath.Join(sess, sid), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(sess, sid+".transcript.jsonl"), `{"kind":"header","format_version":2,"session_id":"`+sid+`"}`+"\n")
	mustWrite(t, filepath.Join(sess, sid+".meta.json"), `{"id":"`+sid+`"}`)

	jobs := strings.Join([]string{
		`{"kind":"job_started","seq":1,"job_id":"` + commandCompletedJobID + `","type":"shell","command":"make test","started_at":"2026-07-31T18:00:00Z"}`,
		`{"kind":"job_finished","seq":2,"job_id":"` + commandCompletedJobID + `","status":"completed","exit_code":0,"ended_at":"2026-07-31T18:01:00Z","output_bytes":4096}`,
		`{"kind":"job_started","seq":3,"job_id":"` + commandTimeoutJobID + `","type":"shell","command":"npm run dev","started_at":"2026-07-31T18:00:00Z"}`,
		`{"kind":"job_finished","seq":4,"job_id":"` + commandTimeoutJobID + `","status":"stopped","reason":"run_timeout","exit_code":-1,"ended_at":"2026-07-31T18:02:00Z","output_bytes":0}`,
		// A watch on the stopped job, ended unfired: the row whose target state
		// is the answer to "why didn't my watch fire".
		`{"kind":"watch_registered","seq":5,"job_id":"","watch_id":"w1","watch":{"generation":"g1","owner_session_id":"` + sid + `","visible_session_id":"` + sid + `","target":"` + commandTimeoutJobID + `","send_to":"caller","condition":"output_match:ready","config_hash":"h"}}`,
		`{"kind":"watch_cleared","seq":6,"job_id":"","watch_id":"w1","watch":{"generation":"g1","end_reason":"auto_removed_terminal"}}`,
	}, "\n") + "\n"
	mustWrite(t, filepath.Join(sess, sid, "jobs.jsonl"), jobs)
	return base, sid
}

func TestRun_JobsHuman(t *testing.T) {
	base, sid := fixtureWithJobsData(t)
	var out, errb bytes.Buffer
	if code := run([]string{"jobs", "--state-dir", base, sid}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	got := out.String()
	for _, want := range []string{
		"job " + commandCompletedJobID + "  (completed)",
		"job " + commandTimeoutJobID + "  (stopped: run_timeout)",
		"exit=-1",
		"output_bytes=0",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("jobs output missing %q:\n%s", want, got)
		}
	}
}

func TestRun_JobsJSON(t *testing.T) {
	base, sid := fixtureWithJobsData(t)
	var out, errb bytes.Buffer
	if code := run([]string{"jobs", "--json", "--state-dir", base, sid}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	var res struct {
		SessionID string `json:"session_id"`
		Jobs      []struct {
			JobID       string `json:"job_id"`
			Status      string `json:"status"`
			Reason      string `json:"reason"`
			ExitCode    *int   `json:"exit_code"`
			OutputBytes int64  `json:"output_bytes"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if res.SessionID != sid {
		t.Errorf("session_id = %q, want %q", res.SessionID, sid)
	}
	if len(res.Jobs) != 2 {
		t.Fatalf("jobs = %d, want 2:\n%s", len(res.Jobs), out.String())
	}
	stopped := res.Jobs[1]
	if stopped.JobID != commandTimeoutJobID || stopped.Status != "stopped" || stopped.Reason != "run_timeout" {
		t.Errorf("stopped job = %+v", stopped)
	}
	if stopped.ExitCode == nil || *stopped.ExitCode != -1 || stopped.OutputBytes != 0 {
		t.Errorf("stopped job exit/output = %v/%d, want -1/0", stopped.ExitCode, stopped.OutputBytes)
	}
}

// --job must parse after the selector, the documented flag position.
func TestRun_JobsJobFilterAfterSelector(t *testing.T) {
	base, sid := fixtureWithJobsData(t)
	var out, errb bytes.Buffer
	if code := run([]string{"jobs", sid, "--state-dir", base, "--job", commandTimeoutJobID}, &out, &errb); code != 0 {
		t.Fatal(errb.String())
	}
	if strings.Contains(out.String(), commandCompletedJobID) {
		t.Errorf("--job should scope to one job; got:\n%s", out.String())
	}
	if !strings.Contains(out.String(), commandTimeoutJobID) {
		t.Errorf("--job should render the named job; got:\n%s", out.String())
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"jobs", sid, "--state-dir", base, "--job", "job_nonexistent"}, &out, &errb); code != 0 {
		t.Fatal(errb.String())
	}
	if !strings.Contains(out.String(), "job job_nonexistent not found") {
		t.Errorf("unmatched --job should say so; got:\n%s", out.String())
	}
}

func TestRun_JobsNoSelector(t *testing.T) {
	base, _ := fixtureWithJobsData(t)
	var out, errb bytes.Buffer
	if code := run([]string{"jobs", "--state-dir", base}, &out, &errb); code != 1 {
		t.Errorf("no selector should exit 1, got %d", code)
	}
}

// The watch row must carry its target job's state all the way out to stdout:
// ended unfired, zero deliveries, target already stopped with no output.
func TestRun_WatchesShowsTargetJobState(t *testing.T) {
	base, sid := fixtureWithJobsData(t)
	var out, errb bytes.Buffer
	if code := run([]string{"watches", "--state-dir", base, sid}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	got := out.String()
	for _, want := range []string{
		"(ended: auto_removed_terminal)",
		"target job: status=stopped  reason=run_timeout  exit=-1  output_bytes=0",
		"deliveries: 0 distinct",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("watches output missing %q:\n%s", want, got)
		}
	}
}

func TestRun_TreeHuman(t *testing.T) {
	base, sid := fixtureWithTreeData(t)
	var out, errb bytes.Buffer
	if code := run([]string{"tree", "--state-dir", base, sid}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	outStr := out.String()
	if !strings.Contains(outStr, sid) {
		t.Errorf("tree output missing root session id:\n%s", outStr)
	}
	if !strings.Contains(outStr, "delegate") {
		t.Errorf("tree output missing delegate edge:\n%s", outStr)
	}
}

func TestRun_TreeJSON(t *testing.T) {
	base, sid := fixtureWithTreeData(t)
	var out, errb bytes.Buffer
	if code := run([]string{"tree", "--json", "--state-dir", base, sid}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	var root struct {
		SessionID string `json:"session_id"`
		Children  []struct {
			Edge string `json:"edge"`
		} `json:"children"`
	}
	if err := json.Unmarshal(out.Bytes(), &root); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if root.SessionID != sid {
		t.Errorf("session_id = %q, want %q", root.SessionID, sid)
	}
	hasDelegate := false
	for _, c := range root.Children {
		if c.Edge == "delegate" {
			hasDelegate = true
		}
	}
	if !hasDelegate {
		t.Errorf("no delegate child in tree; got:\n%s", out.String())
	}
}

func TestRun_TreeDepthAndObservers(t *testing.T) {
	base, sid := fixtureWithTreeData(t)

	t.Run("depth", func(t *testing.T) {
		// At --depth=1 the child is shown but its grandchild is elided, with a
		// depth-limit note marking the truncation.
		var shallow, shallowErr bytes.Buffer
		if code := run([]string{"tree", "--json", "--state-dir", base, "--depth", "1", sid}, &shallow, &shallowErr); code != 0 {
			t.Fatalf("exit %d, stderr=%s", code, shallowErr.String())
		}
		var root doctor.TreeNode
		if err := json.Unmarshal(shallow.Bytes(), &root); err != nil {
			t.Fatalf("invalid json: %v\n%s", err, shallow.String())
		}
		if len(root.Children) == 0 {
			t.Fatalf("--depth=1 should show the child; got:\n%s", shallow.String())
		}
		for _, child := range root.Children {
			if child.Edge == "delegate" && child.Note == "" {
				t.Errorf("--depth=1 should note the elided grandchild on %s; got:\n%s", child.SessionID, shallow.String())
			}
			if len(child.Children) != 0 {
				t.Errorf("--depth=1 should not expand to the grandchild; got:\n%s", shallow.String())
			}
		}

		// At --depth=2 the grandchild is reached and printed.
		var deep, deepErr bytes.Buffer
		if code := run([]string{"tree", "--state-dir", base, "--depth", "2", sid}, &deep, &deepErr); code != 0 {
			t.Fatalf("exit %d, stderr=%s", code, deepErr.String())
		}
		if !strings.Contains(deep.String(), treeGrandchildSID) {
			t.Errorf("--depth=2 should expand to the grandchild; got:\n%s", deep.String())
		}
	})

	t.Run("observers", func(t *testing.T) {
		var out, errb bytes.Buffer
		if code := run([]string{"tree", "--state-dir", base, "--observers", sid}, &out, &errb); code != 0 {
			t.Fatalf("exit %d, stderr=%s", code, errb.String())
		}
		if !strings.Contains(out.String(), "observer") {
			t.Errorf("--observers should show observer edge; got:\n%s", out.String())
		}
	})
}

func TestRun_TreeNoSelector(t *testing.T) {
	base, _ := fixtureWithTreeData(t)
	var out, errb bytes.Buffer
	if code := run([]string{"tree", "--state-dir", base}, &out, &errb); code != 1 {
		t.Errorf("no selector should exit 1, got %d", code)
	}
}

// pluginsFixture writes a plugin store (installed_plugins.json only — the
// registry format is a stable on-disk contract, §5.2 of the design spec) with
// one healthy, in-place plugin and one orphaned registry entry (install path
// never created), so cmdPlugins has both an OK and a FAIL to render.
func pluginsFixture(t *testing.T) (root string) {
	t.Helper()
	root = t.TempDir()
	dir := filepath.Join(t.TempDir(), "widget")
	if err := os.MkdirAll(filepath.Join(dir, ".claude-plugin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".claude-plugin", "plugin.json"),
		[]byte(`{"name":"widget","version":"1.0.0"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := plugins.Registry{Plugins: map[string][]plugins.InstallEntry{
		"widget@acme": {{
			InstallPath: dir, Version: "1.0.0", Enabled: true,
			Source: plugins.Source{Kind: plugins.SourceDirectory, Path: dir},
		}},
		"broken@acme": {{
			InstallPath: filepath.Join(root, "nonexistent"), Version: "1.0.0", Enabled: true,
			Source: plugins.Source{Kind: plugins.SourceDirectory, Path: filepath.Join(root, "nonexistent")},
		}},
	}}
	if err := plugins.SaveRegistry(filepath.Join(root, "installed_plugins.json"), reg); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestRun_PluginsHuman(t *testing.T) {
	root := pluginsFixture(t)
	var out, errb bytes.Buffer
	if code := run([]string{"plugins", "--store-root", root}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	got := out.String()
	if !strings.Contains(got, "widget@acme") {
		t.Errorf("plugins output missing healthy plugin:\n%s", got)
	}
	if !strings.Contains(got, "broken@acme") {
		t.Errorf("plugins output missing orphaned entry:\n%s", got)
	}
	if !strings.Contains(got, "FAIL") {
		t.Errorf("plugins output missing a FAIL marker:\n%s", got)
	}
}

func TestRun_PluginsJSON(t *testing.T) {
	root := pluginsFixture(t)
	var out, errb bytes.Buffer
	if code := run([]string{"plugins", "--json", "--store-root", root}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	var findings []plugins.DoctorFinding
	if err := json.Unmarshal(out.Bytes(), &findings); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	foundFail, foundOK := false, false
	for _, f := range findings {
		switch f.Level {
		case plugins.LevelFail:
			foundFail = true
		case plugins.LevelOK:
			foundOK = true
		}
	}
	if !foundFail {
		t.Errorf("expected at least one FAIL finding; got %+v", findings)
	}
	if !foundOK {
		t.Errorf("expected at least one OK finding; got %+v", findings)
	}
}

func TestRun_PluginsUnwritableStoreRoot(t *testing.T) {
	// A store root inside a nonexistent parent dir with no way to create it
	// isn't representative on most CI, so this instead checks the flag wires
	// through to a fresh, empty store rather than the real default root: an
	// empty temp dir must produce only environment-category findings and no
	// registry/marketplace/component findings at all.
	root := t.TempDir()
	var out, errb bytes.Buffer
	if code := run([]string{"plugins", "--json", "--store-root", root}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	var findings []plugins.DoctorFinding
	if err := json.Unmarshal(out.Bytes(), &findings); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	for _, f := range findings {
		if f.Category != "environment" {
			t.Errorf("empty store should only produce environment findings; got %+v", f)
		}
	}
}

// mutationStore writes the fixture session's client-mutation store: one accepted
// turn/start and one rejected turn/steer, plus an input still queued.
func mutationStore(t *testing.T, base, sid string) {
	t.Helper()
	dir := filepath.Join(base, "evener", "projects", "project-test-0123456789", "mutations")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(dir, sid+".json"), `{"version":1,"session_id":"`+sid+`","accepted_turns":1,
	  "journal":{
	    "cm-start":{"client_mutation_id":"cm-start","method":"turn/start","payload_hash":"h1",
	      "stable_turn_id":"01TURNSTART","operation_state":"applied","execution_state":"running",
	      "projection_state":"reflected","attempt_generation":1},
	    "cm-steer":{"client_mutation_id":"cm-steer","method":"turn/steer","payload_hash":"h2",
	      "operation_state":"rejected","execution_state":"rejected","projection_state":"removed",
	      "attempt_generation":1,
	      "rejection":{"code":-32013,"message":"turn is not running","data":{"evener_error_info":"conflict"}}}},
	  "input_queue":[{"id":"q1","client_mutation_id":"cm-queued","input":[{"type":"text","text":"queued reply"}]}],
	  "queue_revision":2,"budget_reservations":{},"pending_executions":{}}`)
}

// The client-mutation store is what settles "did the user's message reach the
// daemon", so the doctor renders its journal instead of leaving it to jq.
func TestRun_MutationsRendersJournalAndQueue(t *testing.T) {
	base, sid := fixture(t)
	mutationStore(t, base, sid)

	var out, errb bytes.Buffer
	if code := run([]string{"mutations", sid, "--state-dir", base}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	for _, want := range []string{
		"accepted turns: 1  queue revision: 2",
		"journal: 2 mutations (1 rejected)",
		"cm-start  method=turn/start  operation=applied  execution=running  turn=01TURNSTART",
		`cm-steer  method=turn/steer  operation=rejected  execution=rejected  rejection=-32013 "turn is not running"`,
		"input queue: 1 entry",
		"pending executions: 0",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("mutations output missing %q:\n%s", want, out.String())
		}
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"mutations", "--json", "--state-dir", base, sid}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	var report struct {
		Present bool `json:"present"`
		Journal []struct {
			ClientMutationID string `json:"client_mutation_id"`
			OperationState   string `json:"operation_state"`
		} `json:"journal"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if !report.Present || len(report.Journal) != 2 || report.Journal[1].OperationState != "rejected" {
		t.Errorf("mutations --json = %+v, want a present store with a rejected second record", report)
	}
}

// A session that accepted no client mutations has no store; that is an answer,
// so it exits clean and says so rather than reporting an unreadable artifact.
func TestRun_MutationsMissingStoreExitsClean(t *testing.T) {
	base, sid := fixture(t)
	var out, errb bytes.Buffer
	if code := run([]string{"mutations", sid, "--json", "--state-dir", base}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	var report struct {
		Present bool `json:"present"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if report.Present {
		t.Errorf("missing store reported as present:\n%s", out.String())
	}
}

func TestRun_MutationsMalformedStoreFailsNamingTheFile(t *testing.T) {
	base, sid := fixture(t)
	path := filepath.Join(base, "evener", "projects", "project-test-0123456789", "mutations", sid+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, path, `{"version":1,"session_id":"`+sid+`"}`)

	var out, errb bytes.Buffer
	if code := run([]string{"mutations", sid, "--state-dir", base}, &out, &errb); code != 1 {
		t.Fatalf("exit %d, want 1; stdout=%s stderr=%s", code, out.String(), errb.String())
	}
	if !strings.Contains(errb.String(), "evener doctor mutations:") || !strings.Contains(errb.String(), path) {
		t.Errorf("error does not name the subcommand and the file: %s", errb.String())
	}
}

// fixtureWithSalvagedLoop writes a session whose one assistant turn carries far
// more text than the default cap. This is the shape a salvaged partial response
// leaves behind (agent/salvage.go): the model's repeated tool calls survive as
// turn *text*, so --count and --health see nothing and only the rendered text
// can show the loop. Written through the durable record types so the fixture
// cannot drift from the on-disk format.
func fixtureWithSalvagedLoop(t *testing.T) (base, sid, turnText string) {
	t.Helper()
	base = t.TempDir()
	sid = "02wLIRxqmq3AUo6vl2OW37"
	sess := filepath.Join(base, "evener", "projects", "project-test-0123456789", "sessions")
	if err := os.MkdirAll(sess, 0o755); err != nil {
		t.Fatal(err)
	}
	turnText = strings.Repeat(`manage_worktree({"op":"list"}) `, 60) + "END_OF_SALVAGED_TEXT"
	w, err := transcript.NewWriter(filepath.Join(sess, sid+".transcript.jsonl"), transcript.Header{SessionID: sid})
	if err != nil {
		t.Fatal(err)
	}
	turn := schema.NewTurn(schema.TurnAssistant, llm.Message{
		Role:    llm.RoleAssistant,
		Content: []llm.ContentPart{{Kind: llm.ContentText, Text: turnText}},
	})
	if _, err := w.Record(turn, transcript.RecordOptions{Door: transcript.DoorBuffered}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return base, sid, turnText
}

// The kata's stop condition is about the binary, not the library: an operator
// investigating a repetition loop must be able to get the untruncated turn text
// out of evener-doctor, and the default output must stay as it is today.
func TestRun_TranscriptFullTextAndDefaultCap(t *testing.T) {
	base, sid, turnText := fixtureWithSalvagedLoop(t)

	var out, errb bytes.Buffer
	if code := run([]string{"transcript", sid, "--state-dir", base}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	if strings.Contains(out.String(), "END_OF_SALVAGED_TEXT") {
		t.Errorf("the default render must stay capped, not print the whole turn:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "…") {
		t.Errorf("the default render should mark its elision:\n%s", out.String())
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"transcript", sid, "--state-dir", base, "--full-text"}, &out, &errb); code != 0 {
		t.Fatalf("--full-text exit %d, stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), turnText) {
		t.Errorf("--full-text did not print the whole turn text (%d bytes of it):\n%s", len(turnText), out.String())
	}

	// --json carries the same text, so the cap hides the loop there too.
	out.Reset()
	errb.Reset()
	if code := run([]string{"transcript", sid, "--state-dir", base, "--full-text", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("--full-text --json exit %d, stderr=%s", code, errb.String())
	}
	var res struct {
		Turns []struct {
			Text string `json:"text"`
		} `json:"turns"`
	}
	if err := json.Unmarshal(out.Bytes(), &res); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out.String())
	}
	if len(res.Turns) != 1 || res.Turns[0].Text != turnText {
		t.Errorf("--full-text --json turn text is not the whole turn: %+v", res)
	}
}

// --text-max is the middle ground: an agent operator reading through a shell
// tool wants the shape of the loop without pulling tens of kilobytes into its
// context, and --full-text must win when both are given.
func TestRun_TranscriptTextMaxCapAndPrecedence(t *testing.T) {
	base, sid, turnText := fixtureWithSalvagedLoop(t)

	var out, errb bytes.Buffer
	if code := run([]string{"transcript", sid, "--state-dir", base, "--text-max", "600"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), turnText[:600]) {
		t.Errorf("--text-max 600 did not widen the cap to 600 bytes:\n%s", out.String())
	}
	if strings.Contains(out.String(), "END_OF_SALVAGED_TEXT") {
		t.Errorf("--text-max 600 should still cap a %d-byte turn:\n%s", len(turnText), out.String())
	}

	out.Reset()
	errb.Reset()
	if code := run([]string{"transcript", sid, "--state-dir", base, "--text-max", "600", "--full-text"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d, stderr=%s", code, errb.String())
	}
	if !strings.Contains(out.String(), turnText) {
		t.Errorf("--full-text must take precedence over --text-max:\n%s", out.String())
	}
}

// TestRun_TranscriptRejectsNonPositiveTextMax pins the one spelling that could
// still mislead. The kata that produced --full-text suggested "--text-max N
// (0 = unbounded)", and the usual CLI convention reads any non-positive cap the
// same way. Silently applying the 200-byte default to it would answer "lift the
// cap" by applying one, which is the failure this flag exists to fix.
func TestRun_TranscriptRejectsNonPositiveTextMax(t *testing.T) {
	base, sid, turnText := fixtureWithSalvagedLoop(t)

	for _, arg := range []string{"0", "-1"} {
		var out, errb bytes.Buffer
		code := run([]string{"transcript", sid, "--state-dir", base, "--text-max", arg}, &out, &errb)
		if code == 0 {
			t.Errorf("--text-max %s: exit 0, want non-zero", arg)
		}
		if !strings.Contains(errb.String(), "--full-text") {
			t.Errorf("--text-max %s: error must name --full-text, got %q", arg, errb.String())
		}
		if strings.Contains(out.String(), turnText[:200]) {
			t.Errorf("--text-max %s rendered a capped transcript instead of refusing:\n%s", arg, out.String())
		}
	}
}

// --full-text is documented to take precedence over --text-max, so giving both
// must never be an error — even when the --text-max value alone would be
// refused. Refusing `--text-max 0 --full-text` with "use --full-text" tells the
// user to pass the flag they already passed.
func TestRun_TranscriptFullTextOverridesNonPositiveTextMax(t *testing.T) {
	base, sid, turnText := fixtureWithSalvagedLoop(t)

	for _, arg := range []string{"0", "-1"} {
		var out, errb bytes.Buffer
		if code := run([]string{"transcript", sid, "--state-dir", base, "--text-max", arg, "--full-text"}, &out, &errb); code != 0 {
			t.Fatalf("--text-max %s --full-text: exit %d, want 0; stderr=%s", arg, code, errb.String())
		}
		if !strings.Contains(out.String(), turnText) {
			t.Errorf("--text-max %s --full-text did not render the whole turn text:\n%s", arg, out.String())
		}
	}
}

// --count and --health never consume --text-max, so a non-positive value must
// not refuse them: the validation guards only the transcript render that will
// actually apply the cap.
func TestRun_TranscriptCountAndHealthIgnoreTextMax(t *testing.T) {
	base, sid, _ := fixtureWithSalvagedLoop(t)

	for _, extra := range [][]string{
		{"--count", "manage_worktree"},
		{"--health"},
	} {
		var out, errb bytes.Buffer
		args := append([]string{"transcript", sid, "--state-dir", base, "--text-max", "0"}, extra...)
		if code := run(args, &out, &errb); code != 0 {
			t.Errorf("%v with --text-max 0: exit %d, want 0; stderr=%s", extra, code, errb.String())
		}
	}
}

// harnessesRoot points the host state root at a temp XDG_STATE_HOME and returns
// <state home>/evener, creating it.
func harnessesRoot(t *testing.T) string {
	t.Helper()
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	root := filepath.Join(stateHome, "evener")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	return root
}

func writeHarnessFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func runHarnessesJSON(t *testing.T, args ...string) (code int, report doctor.HarnessReport, combined string) {
	t.Helper()
	var out, errb bytes.Buffer
	code = run(append([]string{"harnesses", "--json"}, args...), &out, &errb)
	combined = out.String() + errb.String()
	if code == 0 || out.Len() > 0 && out.Bytes()[0] == '{' {
		if err := json.Unmarshal(out.Bytes(), &report); err != nil {
			t.Fatalf("harnesses --json is not a report: %v\n%s", err, combined)
		}
	}
	return code, report, combined
}

func TestRun_HarnessesExitStatus(t *testing.T) {
	root := harnessesRoot(t)
	t.Setenv("PATH", t.TempDir())
	writeHarnessFile(t, filepath.Join(root, "acp-harnesses.toml"), "[[harness]]\nid='mine'\ncommand='/bin/sh'\n")
	failure, err := json.Marshal(map[string]any{"id": "mine", "class": "harness_error"})
	if err != nil {
		t.Fatal(err)
	}
	writeHarnessFile(t, filepath.Join(root, "harness-diagnostics", "mine.json"), string(failure))

	// A launchable profile with a recorded failure still exits 0.
	if code, _, out := runHarnessesJSON(t); code != 0 {
		t.Fatalf("launchable profile with a recorded failure: exit = %d\n%s", code, out)
	}

	// A registered built-in whose agent is missing exits 1.
	writeHarnessFile(t, filepath.Join(root, "acp-harnesses-managed.toml"), "enabled = [\"pi\"]\n")
	code, report, out := runHarnessesJSON(t)
	if code != 1 {
		t.Fatalf("registered profile with a missing agent: exit = %d\n%s", code, out)
	}
	for _, p := range report.Profiles {
		if p.ID == "pi" && (!p.Registered || p.Launchable) {
			t.Errorf("pi registered=%v launchable=%v, want registered and not launchable", p.Registered, p.Launchable)
		}
	}
}

func TestRun_HarnessesPrintsRoot(t *testing.T) {
	root := harnessesRoot(t)
	t.Setenv("PATH", t.TempDir())
	code, report, out := runHarnessesJSON(t)
	if code != 0 {
		t.Fatalf("exit = %d\n%s", code, out)
	}
	if report.Root != root {
		t.Errorf("Root = %q, want %q", report.Root, root)
	}
}

func TestRun_HarnessesRejectsStateDir(t *testing.T) {
	harnessesRoot(t)
	var out, errb bytes.Buffer
	if code := run([]string{"harnesses", "--state-dir", "x"}, &out, &errb); code != 2 {
		t.Errorf("--state-dir exit = %d, want 2", code)
	}
	out.Reset()
	errb.Reset()
	if code := run([]string{"harnesses", "local:abc"}, &out, &errb); code != 2 {
		t.Errorf("stray selector exit = %d, want 2", code)
	}
}

func TestRun_HarnessesUnknownFilter(t *testing.T) {
	harnessesRoot(t)
	t.Setenv("PATH", t.TempDir())
	if code, _, out := runHarnessesJSON(t, "--harness", "nonesuch"); code != 1 {
		t.Errorf("unknown --harness exit = %d, want 1\n%s", code, out)
	}
}

func TestRun_HarnessesUnreadableRecord(t *testing.T) {
	root := harnessesRoot(t)
	t.Setenv("PATH", t.TempDir())
	writeHarnessFile(t, filepath.Join(root, "acp-harnesses.toml"), "[[harness]]\nid='mine'\ncommand='/bin/sh'\n[[harness]]\nid='other'\ncommand='/bin/sh'\n")
	writeHarnessFile(t, filepath.Join(root, "harness-diagnostics", "mine.json"), `{"id":"mi`)

	code, report, out := runHarnessesJSON(t)
	if code != 0 {
		t.Fatalf("exit = %d, want 0 (a damaged record never changes the exit code)\n%s", code, out)
	}
	seen := map[string]doctor.HarnessProfileReport{}
	for _, p := range report.Profiles {
		seen[p.ID] = p
	}
	if seen["mine"].RecordError == "" {
		t.Error("mine has no RecordError")
	}
	if _, ok := seen["other"]; !ok || seen["other"].RecordError != "" {
		t.Errorf("other = %+v, want reported without an error", seen["other"])
	}
}

func TestRun_HarnessesMalformedRegistry(t *testing.T) {
	root := harnessesRoot(t)
	t.Setenv("PATH", t.TempDir())
	registry := filepath.Join(root, "acp-harnesses.toml")
	writeHarnessFile(t, registry, "[[harness]\nid=")

	code, _, out := runHarnessesJSON(t)
	if code != 1 {
		t.Errorf("exit = %d, want 1", code)
	}
	if !strings.Contains(out, registry) {
		t.Errorf("output does not name the registry file %s:\n%s", registry, out)
	}
}

func TestRun_HarnessesRegistryValidationErrorNamesFile(t *testing.T) {
	for _, name := range []string{"acp-harnesses.toml", "acp-harnesses-managed.toml"} {
		t.Run(name, func(t *testing.T) {
			root := harnessesRoot(t)
			t.Setenv("PATH", t.TempDir())
			registry := filepath.Join(root, name)
			writeHarnessFile(t, registry, "bogus_key = 1\n")

			code, _, out := runHarnessesJSON(t)
			if code != 1 {
				t.Errorf("exit = %d, want 1", code)
			}
			if !strings.Contains(out, registry) || !strings.Contains(out, "bogus_key") {
				t.Errorf("output does not name %s and the bad key:\n%s", registry, out)
			}
		})
	}
}

func TestRun_HarnessesJSONKeysAreSnakeCase(t *testing.T) {
	root := harnessesRoot(t)
	// A registered pi whose agent is missing and whose PATH holds a copy the
	// launcher would reject fills the nested missing and shadowed objects.
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	writeHarnessFile(t, filepath.Join(bin, "pi"), "not executable")
	writeHarnessFile(t, filepath.Join(root, "acp-harnesses-managed.toml"), "enabled = [\"pi\"]\n")
	if err := os.MkdirAll(filepath.Join(root, "harnesses", "pi", "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "harnesses", "pi", "bin", "pi-acp"), []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatal(err)
	}
	failure := acpdiag.Diagnostic{
		ID: "pi", Class: acpdiag.ClassHarnessError, ElapsedMS: 1500,
		Resolution: acpdiag.Resolution{
			Missing:  &acpprofile.MissingFact{Program: "pi", Install: "x"},
			Shadowed: []acpprofile.Candidate{{Program: "pi", Path: "/p/pi", State: acpprofile.CandidateShadowed}},
		},
	}
	if err := acpdiag.Record(root, failure); err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	if code := run([]string{"harnesses", "--json", "--harness", "pi"}, &out, &errb); code != 1 {
		t.Fatalf("exit = %d\n%s%s", code, out.String(), errb.String())
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(out.Bytes(), &top); err != nil {
		t.Fatal(err)
	}
	var profiles []map[string]json.RawMessage
	if err := json.Unmarshal(top["profiles"], &profiles); err != nil || len(profiles) != 1 {
		t.Fatalf("profiles = %s (%v), want one profile under the key profiles", top["profiles"], err)
	}
	var walk func(path string, v any)
	walk = func(path string, v any) {
		switch v := v.(type) {
		case map[string]any:
			for key, item := range v {
				if strings.ToLower(key) != key {
					t.Errorf("JSON key %s.%q is not snake_case", path, key)
				}
				walk(path+"."+key, item)
			}
		case []any:
			for _, item := range v {
				walk(path+"[]", item)
			}
		}
	}
	var whole any
	if err := json.Unmarshal(out.Bytes(), &whole); err != nil {
		t.Fatal(err)
	}
	walk("", whole)
	var last struct {
		ElapsedMS  *int64 `json:"elapsed_ms"`
		Resolution struct {
			Missing  map[string]any   `json:"missing"`
			Shadowed []map[string]any `json:"shadowed"`
		}
	}
	if err := json.Unmarshal(profiles[0]["last_failure"], &last); err != nil {
		t.Fatal(err)
	}
	if last.ElapsedMS == nil || *last.ElapsedMS != 1500 || last.Resolution.Missing == nil || len(last.Resolution.Shadowed) != 1 {
		t.Fatalf("last_failure %s lacks elapsed_ms, missing or shadowed", profiles[0]["last_failure"])
	}
	for _, key := range []string{"id", "registered", "launchable", "resolution", "last_failure", "shell_differs"} {
		if _, ok := profiles[0][key]; !ok {
			t.Errorf("profile lacks key %q: %v", key, profiles[0])
		}
	}
	if _, ok := top["root"]; !ok {
		t.Error("report lacks key root")
	}
}

type commandRejectionCase struct {
	name       string
	args       []string
	fixture    string
	wantCode   int
	wantStderr string
}

func TestRun_CommandRejections(t *testing.T) {
	tests := []commandRejectionCase{
		{name: "no arguments", wantCode: 2},
		{name: "unknown subcommand", args: []string{"frobnicate"}, wantCode: 2},
		{name: "schedules rejects mutually exclusive flags", args: []string{"schedules", "--hub-config", "/a", "--schedules-dir", "/b"}, wantCode: 1},
		{name: "schedules rejects missing explicit hub config", args: []string{"schedules", "--hub-config", "$STATE"}, fixture: "schedules-missing", wantCode: 1},
		{name: "schedules rejects invalid explicit hub config", args: []string{"schedules", "--hub-config", "$STATE"}, fixture: "schedules-invalid", wantCode: 1},
		{name: "schedules rejects stray selector", args: []string{"schedules", "local:abc"}, wantCode: 2},
		{name: "schedules rejects invalid flag", args: []string{"schedules", "--definitely-invalid"}, wantCode: 2},
		{name: "harnesses rejects state dir", args: []string{"harnesses", "--state-dir", "x"}, fixture: "harnesses", wantCode: 2},
		{name: "harnesses rejects stray selector", args: []string{"harnesses", "local:abc"}, fixture: "harnesses", wantCode: 2},
		{name: "locate without selector", args: []string{"locate", "--state-dir", "$STATE"}, fixture: "session", wantCode: 1},
		{name: "apilog without selector", args: []string{"apilog", "--state-dir", "$STATE"}, fixture: "apilog", wantCode: 1},
		{name: "apilog validate without selector", args: []string{"apilog", "--state-dir", "$STATE", "--validate"}, fixture: "apilog", wantCode: 1},
		{name: "jobs without selector", args: []string{"jobs", "--state-dir", "$STATE"}, fixture: "jobs", wantCode: 1},
		{name: "tree without selector", args: []string{"tree", "--state-dir", "$STATE"}, fixture: "tree", wantCode: 1},
		{name: "transcript missing selector", args: []string{"transcript", "--state-dir", "$STATE", "missing"}, fixture: "tempdir", wantCode: 1, wantStderr: "transcript"},
		{name: "apilog missing selector", args: []string{"apilog", "--state-dir", "$STATE", "missing"}, fixture: "tempdir", wantCode: 1, wantStderr: "apilog"},
		{name: "jobs missing selector", args: []string{"jobs", "--state-dir", "$STATE", "missing"}, fixture: "tempdir", wantCode: 1, wantStderr: "jobs"},
		{name: "mutations missing selector", args: []string{"mutations", "--state-dir", "$STATE", "missing"}, fixture: "tempdir", wantCode: 1, wantStderr: "mutations"},
		{name: "watches missing selector", args: []string{"watches", "--state-dir", "$STATE", "missing"}, fixture: "tempdir", wantCode: 1, wantStderr: "watches"},
		{name: "tree missing selector", args: []string{"tree", "--state-dir", "$STATE", "missing"}, fixture: "tempdir", wantCode: 1, wantStderr: "tree"},
		{name: "transcript count missing selector", args: []string{"transcript", "--count", "x", "--state-dir", "$STATE", "missing"}, fixture: "tempdir", wantCode: 1},
		{name: "plugins broken store root", args: []string{"plugins", "--store-root", "$STATE"}, fixture: "plugins-broken", wantCode: 1},
	}
	for _, sub := range []string{"locate", "transcript", "apilog", "jobs", "mutations", "watches", "tree", "plugins"} {
		tests = append(tests, commandRejectionCase{
			name:     sub + " rejects invalid flag",
			args:     []string{sub, "--definitely-invalid"},
			wantCode: 2,
		})
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var state string
			switch tt.fixture {
			case "session":
				state, _ = fixture(t)
			case "apilog":
				state, _ = fixtureWithAPILogData(t)
			case "jobs":
				state, _ = fixtureWithJobsData(t)
			case "tree":
				state, _ = fixtureWithTreeData(t)
			case "harnesses":
				harnessesRoot(t)
			case "tempdir":
				state = t.TempDir()
			case "plugins-broken":
				state = t.TempDir() + "/not-a-directory"
				if err := os.WriteFile(state, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "schedules-missing":
				state = filepath.Join(t.TempDir(), "missing.toml")
			case "schedules-invalid":
				state = filepath.Join(t.TempDir(), "hub.toml")
				mustWrite(t, state, "hub_state_root = [invalid\n")
			}
			args := tt.args
			if len(args) > 0 {
				args = append([]string(nil), args...)
				for i, arg := range args {
					if arg == "$STATE" {
						args[i] = state
					}
				}
			}
			var out, errb bytes.Buffer
			if code := run(args, &out, &errb); code != tt.wantCode {
				t.Errorf("run(%v) = %d, want %d; stderr=%q", args, code, tt.wantCode, errb.String())
			}
			if tt.wantStderr != "" && !strings.Contains(errb.String(), tt.wantStderr) {
				t.Errorf("run(%v) stderr = %q, want %q", args, errb.String(), tt.wantStderr)
			}
		})
	}
}
