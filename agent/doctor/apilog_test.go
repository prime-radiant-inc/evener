package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/identifier"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/apilog"
)

func apilogFixture(t *testing.T) (base, sid string, attempts []apilog.APIAttemptRecord) {
	t.Helper()
	base = t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	sid = sidA
	attempts = []apilog.APIAttemptRecord{
		doctorAttempt("ag_normal", 1, apilog.AttemptSuccess, 1200, 10000, 200, 9000, 40, 1),
		doctorAttempt("ag_empty", 1, apilog.AttemptSuccess, 800, 11000, 0, 11000, 0, 0),
		doctorAttempt("ag_error", 1, apilog.AttemptProviderTimeout, 50, 0, 0, 0, 0, 0),
		doctorAttempt("ag_spike", 1, apilog.AttemptSuccess, 3000, 60000, 500, 1000, 100, 0),
	}
	records := make([]apilog.APILogRecord, 0, len(attempts)*2)
	for _, attempt := range attempts {
		records = append(records, attempt, doctorSettlement(attempt, 1))
	}
	writeRichSession(t, bucket, sid, nil, records, schema.SessionMeta{})
	return base, sid, attempts
}

func TestAPILogCanonicalTotalsFiltersAndSettlementIdentity(t *testing.T) {
	base, sid, attempts := apilogFixture(t)
	res, err := APILog(context.Background(), base, sid, APILogOpts{})
	if err != nil {
		t.Fatal(err)
	}
	tot := res.Totals
	if tot.Calls != 4 || tot.Empties != 1 || tot.Errors != 1 {
		t.Fatalf("calls/empties/errors = %d/%d/%d, want 4/1/1", tot.Calls, tot.Empties, tot.Errors)
	}
	if !hasIntValue(tot.InputTokens, 81000) || !hasIntValue(tot.OutputTokens, 700) ||
		!hasIntValue(tot.CacheReadTokens, 21000) || !hasIntValue(tot.TotalTokens, 81700) {
		t.Fatalf("token totals = %+v", tot)
	}
	if tot.AvgLatencyMs != 1262 {
		t.Fatalf("average latency = %d, want 1262", tot.AvgLatencyMs)
	}
	if len(res.Calls) != 4 {
		t.Fatalf("rows = %d, want 4", len(res.Calls))
	}
	first := res.Calls[0]
	if first.AttemptID != attempts[0].AttemptID || first.AttemptGroupID != "ag_normal" || first.AttemptIndex != 1 {
		t.Fatalf("attempt identity = %+v", first)
	}
	if first.ProviderInstance != "openai-primary" || first.Outcome != apilog.AttemptSuccess {
		t.Fatalf("provider/outcome = %q/%q", first.ProviderInstance, first.Outcome)
	}
	if !first.Final || first.SettlementState != SettlementSettled || first.FinalAttemptCount == nil || *first.FinalAttemptCount != 1 {
		t.Fatalf("finality = final %v state %q count %v", first.Final, first.SettlementState, first.FinalAttemptCount)
	}

	empty, err := APILog(context.Background(), base, sid, APILogOpts{EmptyOnly: true})
	if err != nil || len(empty.Calls) != 1 || !empty.Calls[0].Empty {
		t.Fatalf("empty filter = %+v, err %v", empty.Calls, err)
	}
	failures, err := APILog(context.Background(), base, sid, APILogOpts{ErrorsOnly: true})
	if err != nil || len(failures.Calls) != 1 || failures.Calls[0].Outcome != apilog.AttemptProviderTimeout {
		t.Fatalf("error filter = %+v, err %v", failures.Calls, err)
	}
	spikes, err := APILog(context.Background(), base, sid, APILogOpts{CacheSpikes: true})
	if err != nil || len(spikes.Calls) != 1 || !hasIntValue(spikes.Calls[0].UncachedInput, 60000) {
		t.Fatalf("spike filter = %+v, err %v", spikes.Calls, err)
	}
	low, err := APILog(context.Background(), base, sid, APILogOpts{CacheSpikes: true, SpikeThreshold: 500})
	if err != nil || len(low.Calls) != 3 {
		t.Fatalf("low spike filter rows = %d, err %v", len(low.Calls), err)
	}
}

// TestAPILogMetadataOnlyDecodeMatchesStrictDecode verifies that APILog's
// metadata-only decoding produces a summary over a fixture log byte-for-byte
// identical to strict decoding, across every opts filter combination the
// other APILog tests exercise.
func TestAPILogMetadataOnlyDecodeMatchesStrictDecode(t *testing.T) {
	base, sid, _ := apilogFixture(t)
	for _, opts := range []APILogOpts{
		{},
		{EmptyOnly: true},
		{ErrorsOnly: true},
		{CacheSpikes: true},
		{CacheSpikes: true, SpikeThreshold: 500},
		{SummaryOnly: true},
	} {
		strict, err := apiLog(context.Background(), base, sid, opts, apilog.DecodeStrict)
		if err != nil {
			t.Fatalf("apiLog(context.Background(), strict, %+v): %v", opts, err)
		}
		metadataOnly, err := apiLog(context.Background(), base, sid, opts, apilog.DecodeMetadataOnly)
		if err != nil {
			t.Fatalf("apiLog(context.Background(), metadata-only, %+v): %v", opts, err)
		}
		if !reflect.DeepEqual(strict, metadataOnly) {
			t.Fatalf("opts %+v: metadata-only result diverges from strict\nstrict:        %+v\nmetadata-only: %+v", opts, strict, metadataOnly)
		}
	}
}

func TestAPILogOmittedCompactCountsAreNotEmptyEvidence(t *testing.T) {
	attempt := doctorAttempt("ag_omitted_counts", 1, apilog.AttemptSuccess, 1, 0, 0, 0, 0, 0)
	attempt.Response.TextLength = nil
	attempt.Response.ToolCallCount = nil
	row := rowFromAttempt(attempt)
	if row.Empty {
		t.Fatal("successful attempt with omitted compact counts was classified as empty")
	}
}

func TestAPILogPreservesOptionalNumericPresence(t *testing.T) {
	for _, tc := range []struct {
		name    string
		present bool
	}{
		{name: "omitted"},
		{name: "explicit zero", present: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			bucket := stateHomeBucket(base, hash1)
			attempt := doctorAttempt("ag_numeric_presence", 1, apilog.AttemptSuccess, 1, 0, 0, 0, 0, 0)
			if tc.present {
				attempt.Response.StatusCode = new(0)
			} else {
				attempt.Response.StatusCode = nil
				attempt.Response.TextLength = nil
				attempt.Response.ToolCallCount = nil
				attempt.Response.Usage = apilog.Usage{}
			}
			writeRichSession(t, bucket, sidA, nil, []apilog.APILogRecord{attempt}, schema.SessionMeta{})

			result, err := APILog(context.Background(), base, sidA, APILogOpts{})
			if err != nil {
				t.Fatal(err)
			}
			encoded, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			var document struct {
				Calls  []map[string]json.RawMessage `json:"calls"`
				Totals map[string]json.RawMessage   `json:"totals"`
			}
			if err := json.Unmarshal(encoded, &document); err != nil {
				t.Fatal(err)
			}
			if len(document.Calls) != 1 {
				t.Fatalf("JSON calls = %d, want 1", len(document.Calls))
			}
			for _, field := range []string{
				"status_code", "input_tokens", "output_tokens", "cache_read_tokens",
				"uncached_input_tokens", "text_length", "tool_call_count",
			} {
				_, got := document.Calls[0][field]
				if got != tc.present {
					t.Errorf("call field %q present = %v, want %v: %s", field, got, tc.present, encoded)
				}
			}
			for _, field := range []string{"input_tokens", "output_tokens", "cache_read_tokens", "total_tokens"} {
				_, got := document.Totals[field]
				if got != tc.present {
					t.Errorf("totals field %q present = %v, want %v: %s", field, got, tc.present, encoded)
				}
			}

			human := RenderAPILog(result, APILogOpts{})
			want := "-"
			if tc.present {
				want = "0"
			}
			for _, column := range []string{"status", "in_tok", "out_tok", "uncached", "txt", "tools"} {
				if got := apilogHumanColumn(t, human, attempt.AttemptID, column); got != want {
					t.Errorf("human %s = %q, want %q\n%s", column, got, want, human)
				}
			}
			wantSummary := "tokens in=- out=- cache_read=- total=-"
			if tc.present {
				wantSummary = "tokens in=0 out=0 cache_read=0 total=0"
			}
			if !strings.Contains(human, wantSummary) {
				t.Errorf("human totals lost numeric presence; want %q\n%s", wantSummary, human)
			}
		})
	}
}

func TestAPILogRetainsLatestBoundedCallRowsAndScansAllTotals(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	const maxCallRows = 100
	const callCount = maxCallRows + 3
	records := make([]apilog.APILogRecord, 0, callCount)
	for i := range callCount {
		records = append(records, doctorAttempt(fmt.Sprintf("ag_call_%03d", i), 1, apilog.AttemptSuccess, 1, 1, 2, 0, 1, 0))
	}
	writeRichSession(t, bucket, sidA, nil, records, schema.SessionMeta{})

	result, err := APILog(context.Background(), base, sidA, APILogOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Calls) != maxCallRows {
		t.Fatalf("retained calls = %d, want %d", len(result.Calls), maxCallRows)
	}
	if result.Calls[0].AttemptGroupID != "ag_call_003" || result.Calls[len(result.Calls)-1].AttemptGroupID != "ag_call_102" {
		t.Fatalf("retained call range = %q..%q, want latest 100", result.Calls[0].AttemptGroupID, result.Calls[len(result.Calls)-1].AttemptGroupID)
	}
	if result.Totals.Calls != callCount {
		t.Fatalf("totals.calls = %d, want all %d scanned calls", result.Totals.Calls, callCount)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &document); err != nil {
		t.Fatal(err)
	}
	if string(document["matching_calls"]) != "103" || string(document["calls_truncated"]) != "true" {
		t.Fatalf("bounded call metadata missing from %s", encoded)
	}
	if human := RenderAPILog(result, APILogOpts{}); !strings.Contains(human, "call_rows=100/103 (latest; truncated)") {
		t.Fatalf("human output omits bounded call evidence:\n%s", human)
	}
}

func TestAPILogCacheSpikesUseNormalizedUncachedInput(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	attempt := doctorAttempt("ag_normalized", 1, apilog.AttemptSuccess, 1, 100, 0, 90, 1, 0)
	writeRichSession(t, bucket, sidA, nil, []apilog.APILogRecord{attempt, doctorSettlement(attempt, 1)}, schema.SessionMeta{})

	res, err := APILog(context.Background(), base, sidA, APILogOpts{CacheSpikes: true, SpikeThreshold: 50})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Calls) != 1 {
		t.Fatalf("cache spike rows = %d, want 1: InputTokens is already normalized uncached input", len(res.Calls))
	}
	if got := res.Calls[0].UncachedInput; !hasIntValue(got, 100) {
		t.Fatalf("uncached_input_tokens = %v, want normalized input_tokens 100", got)
	}
}

func TestAPILogContinuationCountsByEndpointFamily(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	modes := []string{"responses_delta", "full_history", "full_history_fallback"}
	var records []apilog.APILogRecord
	for i, mode := range modes {
		attempt := doctorAttempt("ag_mode_"+mode, 1, apilog.AttemptSuccess, 1, 10*(i+1), 0, 0, 1, 0)
		attempt.Request.HistoryMode = mode
		records = append(records, attempt, doctorSettlement(attempt, 1))
	}
	writeRichSession(t, bucket, sidA, nil, records, schema.SessionMeta{})
	res, err := APILog(context.Background(), base, sidA, APILogOpts{})
	if err != nil {
		t.Fatal(err)
	}
	got := res.Totals.ContinuationByEndpointFamily["openai_public"]
	if got.ResponsesDelta != 1 || got.FullHistory != 1 || got.FullHistoryFallback != 1 {
		t.Fatalf("openai_public counts = %+v", got)
	}
}

func TestAPILogContinuationEndpointFamiliesAreBounded(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	records := make([]apilog.APILogRecord, 0, doctorAPILogMaxEndpointFamilies*2)
	for i := range doctorAPILogMaxEndpointFamilies * 2 {
		attempt := doctorAttempt(fmt.Sprintf("ag_family_%03d", i), 1, apilog.AttemptSuccess, 1, 1, 0, 0, 1, 0)
		attempt.Request.EndpointFamily = fmt.Sprintf("family_%03d", i)
		attempt.Request.HistoryMode = string(llm.HistoryModeResponsesDelta)
		records = append(records, attempt)
	}
	writeRichSession(t, bucket, sidA, nil, records, schema.SessionMeta{})

	result, err := APILog(context.Background(), base, sidA, APILogOpts{})
	if err != nil {
		t.Fatal(err)
	}
	got := result.Totals.ContinuationByEndpointFamily
	if len(got) != doctorAPILogMaxEndpointFamilies {
		t.Fatalf("continuation endpoint families = %d, want bounded %d", len(got), doctorAPILogMaxEndpointFamilies)
	}
	overflow := got[doctorAPILogOtherEndpointFamily]
	wantOverflow := doctorAPILogMaxEndpointFamilies + 1
	if overflow.ResponsesDelta != wantOverflow {
		t.Fatalf("overflow responses_delta = %d, want %d", overflow.ResponsesDelta, wantOverflow)
	}
}

func TestAPILogCleanEOFMakesMissingSettlementUnsettled(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	attempt := doctorAttempt("ag_crash", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0)
	writeRichSession(t, bucket, sidA, nil, []apilog.APILogRecord{attempt}, schema.SessionMeta{})

	res, err := APILog(context.Background(), base, sidA, APILogOpts{})
	if err != nil {
		t.Fatal(err)
	}
	row := res.Calls[0]
	if row.SettlementState != SettlementUnsettled || row.Final || row.FinalAttemptCount != nil {
		t.Fatalf("unsettled row = %+v", row)
	}
}

func TestAPILogPartialTailMakesUnsettledGroupUnknown(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	attempt := doctorAttempt("ag_partial", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0)
	writeRichSession(t, bucket, sidA, nil, []apilog.APILogRecord{attempt}, schema.SessionMeta{})
	path := filepath.Join(bucket, "sessions", sidA+".api.jsonl")
	appendRawLine(t, path, "{\"kind\":\"attempt_group_settlement\"")

	res, err := APILog(context.Background(), base, sidA, APILogOpts{})
	if err != nil {
		t.Fatal(err)
	}
	row := res.Calls[0]
	if row.SettlementState != SettlementUnknownOutsideRange || row.Final || row.FinalAttemptCount != nil {
		t.Fatalf("partial-tail row = %+v", row)
	}
}

func TestAPILogInteriorCorruptionIsError(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	attempt := doctorAttempt("ag_corrupt", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0)
	writeRichSession(t, bucket, sidA, nil, []apilog.APILogRecord{attempt}, schema.SessionMeta{})
	path := filepath.Join(bucket, "sessions", sidA+".api.jsonl")
	appendRawLine(t, path, "{bad json}\n")
	if _, err := APILog(context.Background(), base, sidA, APILogOpts{}); err == nil {
		t.Fatal("APILog accepted interior corruption")
	}
}

func TestRenderAPILogSummaryAndIdentity(t *testing.T) {
	base, sid, attempts := apilogFixture(t)
	res, err := APILog(context.Background(), base, sid, APILogOpts{})
	if err != nil {
		t.Fatal(err)
	}
	summary := RenderAPILog(res, APILogOpts{SummaryOnly: true})
	if !strings.Contains(summary, "calls=4") || strings.Contains(summary, "attempt_id") {
		t.Fatalf("summary output = %q", summary)
	}
	out := RenderAPILog(res, APILogOpts{})
	if !strings.Contains(out, "attempt_id") || !strings.Contains(out, "settled") {
		t.Fatalf("detailed output missing canonical identity/finality:\n%s", out)
	}
	if got := apilogHumanColumn(t, out, attempts[0].AttemptID, "attempt_group_id"); got != "ag_normal" {
		t.Fatalf("attempt_group_id column = %q, want ag_normal\n%s", got, out)
	}
	if got := apilogHumanColumn(t, out, attempts[0].AttemptID, "final_attempt_count"); got != "1" {
		t.Fatalf("final_attempt_count column = %q, want 1\n%s", got, out)
	}

	unsettled := RenderAPILog(APILogResult{
		SessionID: sid,
		Calls: []APICallRow{{
			AttemptID:       attempts[0].AttemptID,
			AttemptGroupID:  "ag_unsettled",
			AttemptIndex:    1,
			SettlementState: SettlementUnsettled,
		}},
	}, APILogOpts{})
	if got := apilogHumanColumn(t, unsettled, attempts[0].AttemptID, "final_attempt_count"); got != "-" {
		t.Fatalf("unsettled final_attempt_count column = %q, want -\n%s", got, unsettled)
	}
}

func TestRenderAPILogKeepsStructuredFailureColumnsSeparate(t *testing.T) {
	attemptID := identifier.MustNewAPIAttemptID()
	result := APILogResult{
		SessionID: sidA,
		Calls: []APICallRow{{
			AttemptID:        attemptID,
			AttemptGroupID:   "ag_error_columns",
			AttemptIndex:     1,
			ProviderInstance: "openai-primary",
			Model:            "gpt-5.2-codex",
			Outcome:          apilog.AttemptProviderTimeout,
			StatusCode:       new(504),
			ErrorClass:       "provider_timeout",
			SettlementState:  SettlementUnsettled,
		}},
	}

	out := RenderAPILog(result, APILogOpts{})
	if got := apilogHumanColumn(t, out, attemptID, "outcome"); got != string(apilog.AttemptProviderTimeout) {
		t.Fatalf("outcome column = %q, want exact class %q\n%s", got, apilog.AttemptProviderTimeout, out)
	}
	if got := apilogHumanColumn(t, out, attemptID, "status"); got != "504" {
		t.Fatalf("status column = %q, want 504\n%s", got, out)
	}
	if got := apilogHumanColumn(t, out, attemptID, "error_class"); got != "provider_timeout" {
		t.Fatalf("error_class column = %q, want provider_timeout\n%s", got, out)
	}
}

func TestAPILogProjectsStructuredFailureWithoutProviderBodyMessage(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	attempt := doctorAttempt("ag_structured_failure", 1, apilog.AttemptProviderReject, 25, 0, 0, 0, 0, 0)
	attempt.ErrorClass = "rate_limit"
	attempt.ErrorMessage = "provider-body-sentinel: quota detail"
	attempt.Response = &apilog.APIAttemptResponse{
		StatusCode: new(429),
		Body:       apilog.EncodeBody([]byte("provider-body-sentinel")),
	}
	writeRichSession(t, bucket, sidA, nil, []apilog.APILogRecord{attempt, doctorSettlement(attempt, 1)}, schema.SessionMeta{})

	result, err := APILog(context.Background(), base, sidA, APILogOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(result.Calls))
	}
	row := result.Calls[0]
	if !hasIntValue(row.StatusCode, http.StatusTooManyRequests) || row.ErrorClass != "rate_limit" || row.Outcome != apilog.AttemptProviderReject {
		t.Fatalf("structured failure = status %v class %q outcome %q", row.StatusCode, row.ErrorClass, row.Outcome)
	}
	jsonResult, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	humanResult := RenderAPILog(result, APILogOpts{})
	for name, output := range map[string]string{"json": string(jsonResult), "human": humanResult} {
		if strings.Contains(output, "provider-body-sentinel") || strings.Contains(output, "quota detail") {
			t.Fatalf("%s doctor output exposed provider body-derived error text: %s", name, output)
		}
	}
	if got := apilogHumanColumn(t, humanResult, attempt.AttemptID, "status"); got != "429" {
		t.Fatalf("status column = %q, want 429\n%s", got, humanResult)
	}
	if got := apilogHumanColumn(t, humanResult, attempt.AttemptID, "error_class"); got != "rate_limit" {
		t.Fatalf("error_class column = %q, want rate_limit\n%s", got, humanResult)
	}
}

func TestAPILogSettlementCollectionIsBoundedAndIndependentOfCallFilters(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	const fillerSettlements = 103
	records := make([]apilog.APILogRecord, 0, fillerSettlements+3)
	for i := range fillerSettlements {
		records = append(records, apilog.APIAttemptGroupSettlement{
			Kind:              "attempt_group_settlement",
			SchemaVersion:     1,
			AttemptGroupID:    fmt.Sprintf("ag_filler_%03d", i),
			FinalAttemptCount: 0,
			Outcome:           apilog.AttemptCallerCancel,
			SettledAt:         time.Date(2026, 7, 15, 13, 0, i, 0, time.UTC),
		})
	}
	filteredAttempt := doctorAttempt("ag_filtered_success", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0)
	filteredSettlement := doctorSettlement(filteredAttempt, 1)
	filteredSettlement.ForensicIncomplete = true
	zeroAttemptSettlement := apilog.APIAttemptGroupSettlement{
		Kind:               "attempt_group_settlement",
		SchemaVersion:      1,
		AttemptGroupID:     "ag_zero_attempt",
		FinalAttemptCount:  0,
		Outcome:            apilog.AttemptCallerCancel,
		ForensicIncomplete: true,
		SettledAt:          time.Date(2026, 7, 15, 14, 0, 0, 0, time.UTC),
	}
	records = append(records, filteredAttempt, filteredSettlement, zeroAttemptSettlement)
	writeRichSession(t, bucket, sidA, nil, records, schema.SessionMeta{})

	result, err := APILog(context.Background(), base, sidA, APILogOpts{ErrorsOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Calls) != 0 {
		t.Fatalf("errors filter retained success calls: %+v", result.Calls)
	}
	if result.Settlements.Total != fillerSettlements+2 || !result.Settlements.Truncated || len(result.Settlements.Records) != 100 {
		t.Fatalf("bounded settlements = %+v", result.Settlements)
	}
	wantGroups := make([]string, 0, doctorAPILogMaxSettlements)
	for i := 5; i < fillerSettlements; i++ {
		wantGroups = append(wantGroups, fmt.Sprintf("ag_filler_%03d", i))
	}
	wantGroups = append(wantGroups, "ag_filtered_success", "ag_zero_attempt")
	for i, settlement := range result.Settlements.Records {
		if settlement.AttemptGroupID != wantGroups[i] {
			t.Fatalf("settlement[%d].attempt_group_id = %q, want %q", i, settlement.AttemptGroupID, wantGroups[i])
		}
		if i >= len(wantGroups)-2 && !settlement.ForensicIncomplete {
			t.Errorf("settlement[%d] %s lost forensic_incomplete", i, settlement.AttemptGroupID)
		}
		if settlement.AttemptGroupID == "ag_zero_attempt" && (settlement.FinalAttemptID != "" || settlement.FinalAttemptCount != 0) {
			t.Fatalf("zero-attempt settlement fabricated provider identity: %+v", settlement)
		}
	}
	human := RenderAPILog(result, APILogOpts{ErrorsOnly: true})
	for _, group := range []string{"ag_filtered_success", "ag_zero_attempt"} {
		if !strings.Contains(human, group) {
			t.Errorf("filtered human output erased settlement %s:\n%s", group, human)
		}
	}
}

// apilogFileSize returns the current byte size of a session's on-disk API
// log, used to compute the exact offset a subsequent appendRawLine call
// will land at.
func apilogFileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Size()
}

func TestValidateAPILog_CleanEmptyAndMissing(t *testing.T) {
	t.Run("clean whole file", func(t *testing.T) {
		base, sid, _ := apilogFixture(t)
		path := filepath.Join(stateHomeBucket(base, hash1), "sessions", sid+".api.jsonl")
		wantSize := apilogFileSize(t, path)
		res, err := ValidateAPILog(base, sid)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Clean || res.RecordsOK != 8 || len(res.Problems) != 0 || res.ProblemCount != 0 || res.ProblemsTruncated ||
			res.PartialTail != nil || res.FileSize != wantSize || res.SessionID != sid || res.APILogPath != path {
			t.Fatalf("clean API log validation = %+v, want clean 8 records size=%d path=%q", res, wantSize, path)
		}
	})
	t.Run("empty file", func(t *testing.T) {
		base := t.TempDir()
		bucket := stateHomeBucket(base, hash1)
		writeRichSession(t, bucket, sidA, nil, nil, schema.SessionMeta{})
		if err := os.WriteFile(filepath.Join(bucket, "sessions", sidA+".api.jsonl"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := ValidateAPILog(base, sidA)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Clean || res.RecordsOK != 0 || res.FileSize != 0 || len(res.Problems) != 0 || res.PartialTail != nil {
			t.Fatalf("empty API log validation = %+v, want a clean zero-record result", res)
		}
	})
	t.Run("missing file", func(t *testing.T) {
		base := t.TempDir()
		writeSession(t, stateHomeBucket(base, hash1), sidA)
		if _, err := ValidateAPILog(base, sidA); err == nil {
			t.Fatal("ValidateAPILog accepted a session with no API log file")
		}
	})
}

// TestValidateAPILog_ReportsInteriorCorruptionWithOffsetAndKeepsScanning
// verifies that unlike APILog (which hard-stops at the first decode error),
// ValidateAPILog keeps decoding past a corrupt record and still finds the
// good record after it.
func TestValidateAPILog_ReportsInteriorCorruptionWithOffsetAndKeepsScanning(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	attemptA := doctorAttempt("ag_before", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0)
	attemptB := doctorAttempt("ag_after", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0)
	writeRichSession(t, bucket, sidA, nil, []apilog.APILogRecord{attemptA}, schema.SessionMeta{})
	path := filepath.Join(bucket, "sessions", sidA+".api.jsonl")

	offsetBeforeCorrupt := apilogFileSize(t, path)
	appendRawLine(t, path, "{bad json}\n")
	attemptBLine, err := json.Marshal(attemptB)
	if err != nil {
		t.Fatal(err)
	}
	appendRawLine(t, path, string(attemptBLine)+"\n")

	res, err := ValidateAPILog(base, sidA)
	if err != nil {
		t.Fatal(err)
	}
	if res.Clean {
		t.Fatal("validation reported clean despite interior corruption")
	}
	if res.RecordsOK != 2 {
		t.Fatalf("records_ok = %d, want 2 (the record before AND after the corrupt line)", res.RecordsOK)
	}
	if len(res.Problems) != 1 || res.ProblemCount != 1 {
		t.Fatalf("problems = %+v, count %d, want exactly 1", res.Problems, res.ProblemCount)
	}
	problem := res.Problems[0]
	if problem.Offset != offsetBeforeCorrupt {
		t.Fatalf("problem offset = %d, want %d", problem.Offset, offsetBeforeCorrupt)
	}
	if problem.Line != 2 {
		t.Fatalf("problem line = %d, want 2", problem.Line)
	}
	if !strings.Contains(problem.Message, "line 2") {
		t.Fatalf("problem message = %q, want it to mention line 2", problem.Message)
	}
}

func TestValidateAPILog_ReportsMultipleDistinctProblemsWithOffsets(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	attempt := doctorAttempt("ag_only", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0)
	writeRichSession(t, bucket, sidA, nil, []apilog.APILogRecord{attempt}, schema.SessionMeta{})
	path := filepath.Join(bucket, "sessions", sidA+".api.jsonl")

	firstCorruptOffset := apilogFileSize(t, path)
	appendRawLine(t, path, "{bad json 1}\n")
	secondCorruptOffset := apilogFileSize(t, path)
	appendRawLine(t, path, "{bad json 2}\n")

	res, err := ValidateAPILog(base, sidA)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Problems) != 2 || res.ProblemCount != 2 {
		t.Fatalf("problems = %+v, count %d, want exactly 2", res.Problems, res.ProblemCount)
	}
	if res.Problems[0].Offset != firstCorruptOffset || res.Problems[1].Offset != secondCorruptOffset {
		t.Fatalf("problem offsets = %d,%d want %d,%d", res.Problems[0].Offset, res.Problems[1].Offset, firstCorruptOffset, secondCorruptOffset)
	}
}

func TestValidateAPILog_PartialTailIsSeparateFromProblemsAndStaysClean(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	attempt := doctorAttempt("ag_only", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0)
	writeRichSession(t, bucket, sidA, nil, []apilog.APILogRecord{attempt}, schema.SessionMeta{})
	path := filepath.Join(bucket, "sessions", sidA+".api.jsonl")

	partialOffset := apilogFileSize(t, path)
	appendRawLine(t, path, `{"kind":"attempt_group_settlement"`)

	res, err := ValidateAPILog(base, sidA)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Clean {
		t.Fatalf("a bare partial tail must not make validation unclean: %+v", res)
	}
	if len(res.Problems) != 0 || res.ProblemCount != 0 {
		t.Fatalf("partial tail must not be reported as a problem: %+v", res.Problems)
	}
	if res.PartialTail == nil {
		t.Fatal("partial tail was not reported")
	}
	if res.PartialTail.Offset != partialOffset || res.PartialTail.Line != 2 {
		t.Fatalf("partial tail = %+v, want offset %d line 2", res.PartialTail, partialOffset)
	}
	if res.RecordsOK != 1 {
		t.Fatalf("records_ok = %d, want 1", res.RecordsOK)
	}
}

func TestValidateAPILog_ProblemsAreBoundedToFirstNAndCountStaysHonest(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	seed := doctorAttempt("ag_seed", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0)
	writeRichSession(t, bucket, sidA, nil, []apilog.APILogRecord{seed}, schema.SessionMeta{})
	path := filepath.Join(bucket, "sessions", sidA+".api.jsonl")

	// Every corrupt line is the same fixed byte length, so each one's expected
	// offset/line is computable arithmetic -- the precise, non-string-parsed
	// way to prove retention kept the FIRST 100, not an arbitrary 100.
	const extraProblems = doctorAPILogValidationMaxProblems + 3
	seedOffset := apilogFileSize(t, path)
	corruptLine := "{bad json}\n"
	var b strings.Builder
	for range extraProblems {
		b.WriteString(corruptLine)
	}
	appendRawLine(t, path, b.String())

	res, err := ValidateAPILog(base, sidA)
	if err != nil {
		t.Fatal(err)
	}
	if res.ProblemCount != extraProblems {
		t.Fatalf("problem_count = %d, want %d", res.ProblemCount, extraProblems)
	}
	if len(res.Problems) != doctorAPILogValidationMaxProblems {
		t.Fatalf("retained problems = %d, want %d", len(res.Problems), doctorAPILogValidationMaxProblems)
	}
	if !res.ProblemsTruncated {
		t.Fatal("problems_truncated = false, want true")
	}
	// Retention keeps the FIRST N (earliest trouble is most diagnostic for a
	// corruption scan) -- unlike the calls/settlements tables, which keep the
	// latest because live debugging cares about recent activity. The first
	// retained problem is the very first corrupt line (line 2, right after the
	// seed record); the last retained problem is the 100th corrupt line, not
	// the 103rd.
	first := res.Problems[0]
	if first.Offset != seedOffset || first.Line != 2 {
		t.Fatalf("first retained problem = %+v, want offset %d line 2", first, seedOffset)
	}
	last := res.Problems[len(res.Problems)-1]
	wantLastOffset := seedOffset + int64((doctorAPILogValidationMaxProblems-1)*len(corruptLine))
	wantLastLine := 1 + doctorAPILogValidationMaxProblems
	if last.Offset != wantLastOffset || last.Line != wantLastLine {
		t.Fatalf("last retained problem = %+v, want offset %d line %d", last, wantLastOffset, wantLastLine)
	}
}

func TestRenderAPILogValidation_ProblemsShowsOffsetLineMessageAndTruncation(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	seed := doctorAttempt("ag_seed", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0)
	writeRichSession(t, bucket, sidA, nil, []apilog.APILogRecord{seed}, schema.SessionMeta{})
	path := filepath.Join(bucket, "sessions", sidA+".api.jsonl")
	const extraProblems = doctorAPILogValidationMaxProblems + 3
	var b strings.Builder
	for range extraProblems {
		b.WriteString("{bad json}\n")
	}
	appendRawLine(t, path, b.String())

	res, err := ValidateAPILog(base, sidA)
	if err != nil {
		t.Fatal(err)
	}
	if !res.ProblemsTruncated || len(res.Problems) != doctorAPILogValidationMaxProblems || res.ProblemCount != extraProblems {
		t.Fatalf("problems = %d retained / %d total, truncated=%v, want %d/%d truncated",
			len(res.Problems), res.ProblemCount, res.ProblemsTruncated, doctorAPILogValidationMaxProblems, extraProblems)
	}
	out := RenderAPILogValidation(res)
	first := res.Problems[0]
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	wantOffset := strconv.FormatInt(first.Offset, 10)
	wantLine := strconv.Itoa(first.Line)
	rowMessage := ""
	rowFound := false
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != wantOffset || fields[1] != wantLine {
			continue
		}
		rowFound = true
		rowMessage = strings.Join(fields[2:], " ")
		break
	}
	if !rowFound {
		t.Fatalf("problems render has no row with leading fields offset %s and line %s:\n%s", wantOffset, wantLine, out)
	}
	if rowMessage != first.Message {
		t.Fatalf("problem row message = %q, want %q:\n%s", rowMessage, first.Message, out)
	}
	wantFooter := strconv.Itoa(len(res.Problems)) + "/" + strconv.Itoa(res.ProblemCount)
	footerFound := false
	statusFound := false
	for _, line := range lines {
		if strings.HasPrefix(line, "problems=") && strings.Contains(line, wantFooter) {
			footerFound = true
		}
		if line == "not clean: see problems above" {
			statusFound = true
		}
	}
	if !footerFound {
		t.Fatalf("problems render missing truncation footer %q:\n%s", wantFooter, out)
	}
	if !statusFound {
		t.Fatalf("problems render missing unclean status line:\n%s", out)
	}
}

func TestRenderAPILogValidation_CleanReportShowsCounts(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	records := []apilog.APILogRecord{
		doctorAttempt("ag_one", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0),
		doctorAttempt("ag_two", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0),
		doctorAttempt("ag_three", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0),
		doctorAttempt("ag_four", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0),
	}
	writeRichSession(t, bucket, sidA, nil, records, schema.SessionMeta{})
	res, err := ValidateAPILog(base, sidA)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Clean || res.RecordsOK != 4 || res.ProblemCount != 0 || len(res.Problems) != 0 {
		t.Fatalf("clean report = %+v, want 4 clean records", res)
	}
	path := filepath.Join(bucket, "sessions", sidA+".api.jsonl")
	if res.APILogPath != path {
		t.Fatalf("APILogPath = %q, want %q", res.APILogPath, path)
	}
	out := RenderAPILogValidation(res)
	lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	headerID := ""
	pathValue := ""
	summary := ""
	foundNoProblems := false
	foundClean := false
	for _, line := range lines {
		if value, ok := strings.CutPrefix(line, "session "); ok {
			headerID = value
		}
		if value, ok := strings.CutPrefix(line, "api log "); ok {
			pathValue = value
		}
		if value, ok := strings.CutPrefix(line, "file_size="); ok {
			summary = value
		}
		if line == "(no structural problems)" {
			foundNoProblems = true
		}
		if line == "clean: every complete record decoded through EOF" {
			foundClean = true
		}
	}
	if headerID != res.SessionID {
		t.Errorf("clean render session header = %q, want %q:\n%s", headerID, res.SessionID, out)
	}
	if pathValue != res.APILogPath {
		t.Errorf("clean render API-log path = %q, want %q:\n%s", pathValue, res.APILogPath, out)
	}
	if want := fmt.Sprintf("%d records_ok=4 problems=0", res.FileSize); summary != want {
		t.Errorf("clean render summary = %q, want %q:\n%s", summary, want, out)
	}
	if !foundNoProblems {
		t.Errorf("clean render missing no-problems marker:\n%s", out)
	}
	if !foundClean {
		t.Errorf("clean render missing clean status line:\n%s", out)
	}
}

func TestRenderAPILogValidation_PartialTailRendersOffsetAndLine(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	records := []apilog.APILogRecord{
		doctorAttempt("ag_one", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0),
		doctorAttempt("ag_two", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0),
		doctorAttempt("ag_three", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0),
		doctorAttempt("ag_four", 1, apilog.AttemptSuccess, 1, 1, 1, 0, 1, 0),
	}
	writeRichSession(t, bucket, sidA, nil, records, schema.SessionMeta{})
	path := filepath.Join(bucket, "sessions", sidA+".api.jsonl")
	partialOffset := apilogFileSize(t, path)
	appendRawLine(t, path, `{"kind":"attempt_group_settlement"`)
	res, err := ValidateAPILog(base, sidA)
	if err != nil {
		t.Fatal(err)
	}
	if res.PartialTail == nil || res.PartialTail.Offset != partialOffset || res.PartialTail.Line != 5 {
		t.Fatalf("PartialTail = %+v, want offset %d line 5", res.PartialTail, partialOffset)
	}
	out := RenderAPILogValidation(res)
	wantOffset := strconv.FormatInt(res.PartialTail.Offset, 10)
	wantLine := strconv.Itoa(res.PartialTail.Line)
	for line := range strings.SplitSeq(out, "\n") {
		numeric := make(map[string]bool)
		for field := range strings.FieldsSeq(line) {
			numeric[strings.Trim(field, "(),:;.")] = true
		}
		if numeric[wantOffset] && numeric[wantLine] {
			return
		}
	}
	t.Errorf("partial tail render missing numeric tokens %q and %q on one line:\n%s", wantOffset, wantLine, out)
}

func apilogHumanColumn(t *testing.T, output, attemptID, column string) string {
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
	if header == "" {
		t.Fatalf("API-log output has no table header:\n%s", output)
	}
	if row == "" {
		t.Fatalf("API-log output has no row for %s:\n%s", attemptID, output)
	}
	start := strings.Index(header, column)
	if start < 0 {
		t.Fatalf("API-log table has no %s column:\n%s", column, output)
	}
	end := len(row)
	for field := range strings.FieldsSeq(header) {
		fieldStart := strings.Index(header, field)
		if fieldStart > start && fieldStart < end {
			end = fieldStart
		}
	}
	if start >= len(row) {
		return ""
	}
	if end > len(row) {
		end = len(row)
	}
	return strings.TrimSpace(row[start:end])
}

// apiHealthAttempt builds a bare-minimum valid apilog.APIAttemptRecord for
// APIHealth fixtures, letting callers set Response/ErrorClass explicitly
// (unlike doctorAttempt, which always builds a Success response or a fixed
// "context_deadline" failure).
func apiHealthAttempt(group string, index int, outcome apilog.AttemptOutcomeClass) apilog.APIAttemptRecord {
	return apilog.APIAttemptRecord{
		Kind:             "api_attempt",
		SchemaVersion:    1,
		AttemptID:        identifier.MustNewAPIAttemptID(),
		AttemptGroupID:   group,
		AttemptIndex:     index,
		Timestamp:        time.Date(2026, 7, 15, 14, index, 0, 0, time.UTC),
		LatencyMS:        10,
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
}

// TestAPIHealthVerdict is the API health fixture: a 4-attempt group
// (a retry storm), an unsettled tail (no settlement record at all), and a
// 403 (a permanent provider error) -- covering every APIHealthResult field.
func TestAPIHealthVerdict(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	var records []apilog.APILogRecord

	// A 4-attempt retry storm: three provider timeouts, then a success that
	// settles the group.
	var stormFinal apilog.APIAttemptRecord
	for i := 1; i <= 4; i++ {
		outcome := apilog.AttemptProviderTimeout
		if i == 4 {
			outcome = apilog.AttemptSuccess
		}
		attempt := apiHealthAttempt("ag_storm", i, outcome)
		if outcome == apilog.AttemptSuccess {
			attempt.Response = &apilog.APIAttemptResponse{
				StatusCode:    new(200),
				Body:          apilog.EncodeBody([]byte("{}")),
				TextLength:    new(1),
				ToolCallCount: new(0),
			}
			stormFinal = attempt
		} else {
			attempt.ErrorClass = "timeout"
			attempt.ErrorMessage = "context deadline exceeded"
		}
		records = append(records, attempt)
	}
	records = append(records, doctorSettlement(stormFinal, 4))

	// An unsettled tail: one successful attempt, no settlement record at
	// all (clean EOF, not a partial-tail write race).
	tail := apiHealthAttempt("ag_tail", 1, apilog.AttemptSuccess)
	tail.Response = &apilog.APIAttemptResponse{
		StatusCode:    new(200),
		Body:          apilog.EncodeBody([]byte("{}")),
		TextLength:    new(1),
		ToolCallCount: new(0),
	}
	records = append(records, tail)

	// A single-attempt group rejected 403 (permanent).
	forbidden := apiHealthAttempt("ag_403", 1, apilog.AttemptProviderReject)
	forbidden.ErrorClass = "access_denied"
	forbidden.ErrorMessage = "forbidden"
	forbidden.Response = &apilog.APIAttemptResponse{
		StatusCode: new(403),
		Body:       apilog.EncodeBody([]byte("{}")),
	}
	records = append(records, forbidden, doctorSettlement(forbidden, 1))

	writeRichSession(t, bucket, sidA, nil, records, schema.SessionMeta{})

	res, err := APIHealth(context.Background(), base, sidA)
	if err != nil {
		t.Fatal(err)
	}
	if res.SessionID != sidA {
		t.Fatalf("session_id = %q, want %q", res.SessionID, sidA)
	}
	if res.Attempts != 6 {
		t.Fatalf("attempts = %d, want 6 (4 storm + 1 tail + 1 forbidden)", res.Attempts)
	}
	if res.RetryStormGroups != 1 {
		t.Fatalf("retry_storm_groups = %d, want 1 (ag_storm has 4 attempts)", res.RetryStormGroups)
	}
	if res.UnsettledGroups != 1 {
		t.Fatalf("unsettled_groups = %d, want 1 (ag_tail has no settlement)", res.UnsettledGroups)
	}
	if res.ErrorsByClass[apiErrorClassRetryable] != 3 {
		t.Fatalf("retryable errors = %d, want 3 (the storm's three timeouts)", res.ErrorsByClass[apiErrorClassRetryable])
	}
	if res.ErrorsByClass[apiErrorClassPermanent] != 1 {
		t.Fatalf("permanent errors = %d, want 1 (the 403)", res.ErrorsByClass[apiErrorClassPermanent])
	}
	if res.ErrorsByClass[apiErrorClassQuota] != 0 {
		t.Fatalf("quota errors = %d, want 0: this fixture's 429 carries error_class=rate_limit, so it belongs in retryable", res.ErrorsByClass[apiErrorClassQuota])
	}
	if res.RecordedEmptyCaveat == "" || !strings.Contains(res.RecordedEmptyCaveat, "apilog --recompute") {
		t.Fatalf("recorded_empty_caveat must point at apilog --recompute; got %q", res.RecordedEmptyCaveat)
	}
	if res.ErrorsByClassQuotaCaveat == "" || !strings.Contains(res.ErrorsByClassQuotaCaveat, "quota") || !strings.Contains(res.ErrorsByClassQuotaCaveat, "rate-limit") {
		t.Fatalf("errors_by_class_quota_caveat must explain what a quota zero proves on a pre-fix log; got %q", res.ErrorsByClassQuotaCaveat)
	}

	human := RenderAPIHealth(res)
	for _, want := range []string{"session " + sidA, "attempts=6", "recorded_empty=0", "retry_storm_groups=1", "unsettled_groups=1", "quota=0*", "permanent=1", "retryable=3", res.ErrorsByClassQuotaCaveat} {
		if !strings.Contains(human, want) {
			t.Fatalf("verdict missing %q:\n%s", want, human)
		}
	}
	// The verdict is a one-line summary plus a `*`-marked footnote on
	// quota's confident-zero trap -- never more than that.
	if strings.Count(human, "\n") != 2 {
		t.Fatalf("verdict must be a summary line plus one footnote line, got:\n%s", human)
	}
}

func TestAPIHealthCountsExplicitQuotaExceeded(t *testing.T) {
	// An explicit error_class=="quota_exceeded" overrides the 429 or 402
	// status that would otherwise read as retryable. That is the value the
	// transport layer records for a quota-exhausted 429
	// (explicitAPIAttemptErrorClass classifies from the adapter's typed
	// error), so this bucket counts real traffic rather than reading as
	// an unsupported class.
	for _, tc := range []struct {
		name   string
		status int
	}{
		{name: "429 explicit quota_exceeded", status: http.StatusTooManyRequests},
		{name: "402 explicit quota_exceeded", status: http.StatusPaymentRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			bucket := stateHomeBucket(base, hash1)
			attempt := apiHealthAttempt("ag_quota", 1, apilog.AttemptProviderReject)
			attempt.ErrorClass = llm.KindQuotaExceeded.String()
			attempt.ErrorMessage = "quota exceeded"
			attempt.Response = &apilog.APIAttemptResponse{
				StatusCode: intp(tc.status),
				Body:       apilog.EncodeBody([]byte("{}")),
			}
			writeRichSession(t, bucket, sidA, nil, []apilog.APILogRecord{attempt, doctorSettlement(attempt, 1)}, schema.SessionMeta{})

			res, err := APIHealth(context.Background(), base, sidA)
			if err != nil {
				t.Fatal(err)
			}
			if res.ErrorsByClass[apiErrorClassQuota] != 1 {
				t.Fatalf("quota errors = %d, want 1 (explicit error_class=quota_exceeded overrides status %d)", res.ErrorsByClass[apiErrorClassQuota], tc.status)
			}
			if res.ErrorsByClass[apiErrorClassRetryable] != 0 {
				t.Fatalf("retryable errors = %d, want 0", res.ErrorsByClass[apiErrorClassRetryable])
			}
			if res.ErrorsByClass[apiErrorClassPermanent] != 0 {
				t.Fatalf("permanent errors = %d, want 0", res.ErrorsByClass[apiErrorClassPermanent])
			}
		})
	}
}

// TestAPIHealthRecordedEmptyCountsCompactZeroResponses exercises the
// recorded_empty count directly, independent of the retry-storm/error-class
// fixture above.
func TestAPIHealthRecordedEmptyCountsCompactZeroResponses(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	attempt := doctorAttempt("ag_empty_health", 1, apilog.AttemptSuccess, 1, 0, 0, 0, 0, 0)
	writeRichSession(t, bucket, sidA, nil, []apilog.APILogRecord{attempt, doctorSettlement(attempt, 1)}, schema.SessionMeta{})

	res, err := APIHealth(context.Background(), base, sidA)
	if err != nil {
		t.Fatal(err)
	}
	if res.RecordedEmpty != 1 {
		t.Fatalf("recorded_empty = %d, want 1", res.RecordedEmpty)
	}
	if res.UnsettledGroups != 0 || res.RetryStormGroups != 0 {
		t.Fatalf("unsettled/retry_storm = %d/%d, want 0/0", res.UnsettledGroups, res.RetryStormGroups)
	}
}

func TestAPIHealth_ModelFallbacks(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)

	mkAttempt := func(group, protocol, family, reqModel, reqBody, respModel, respBody string) apilog.APIAttemptRecord {
		a := apiHealthAttempt(group, 1, apilog.AttemptSuccess)
		a.RequestModel = reqModel
		a.Request.Model = reqModel
		a.Request.Protocol = protocol
		a.Request.EndpointFamily = family
		a.Request.Body = apilog.EncodeBody([]byte(reqBody))
		a.Response = &apilog.APIAttemptResponse{
			StatusCode:    new(200),
			Model:         respModel,
			Body:          apilog.EncodeBody([]byte(respBody)),
			TextLength:    new(2),
			ToolCallCount: new(0),
		}
		return a
	}

	attempts := []apilog.APIAttemptRecord{
		// 1. Anthropic non-streaming fallback block with unchanged response.model -> counted.
		mkAttempt("ag_fb_json", "anthropic", "anthropic_messages",
			"claude-fable-5", `{"model":"claude-fable-5"}`,
			"claude-fable-5", `{"id":"m1","model":"claude-fable-5","content":[{"type":"fallback","from":{"model":"claude-fable-5"},"to":{"model":"claude-sonnet-5"}},{"type":"text","text":"hi"}]}`),
		// 2. Anthropic streaming SSE fallback block with unchanged response.model -> counted.
		mkAttempt("ag_fb_sse", "anthropic", "anthropic_messages",
			"claude-fable-5", `{"model":"claude-fable-5"}`,
			"claude-fable-5", "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"fallback\",\"from\":{\"model\":\"claude-fable-5\"},\"to\":{\"model\":\"claude-sonnet-5\"}}}\n\n"),
		// 3. Both fallback block AND shifted response.model -> counted once, not twice.
		mkAttempt("ag_fb_both", "anthropic", "anthropic_messages",
			"claude-opus-5-5", `{"model":"claude-opus-5-5"}`,
			"claude-opus-5", `{"id":"m3","model":"claude-opus-5","content":[{"type":"fallback","from":{"model":"claude-opus-5-5"},"to":{"model":"claude-opus-5"}}]}`),
		// 4. Silent served-vs-requested model-family shift -> counted.
		mkAttempt("ag_fb_shift", "anthropic", "anthropic_messages",
			"claude-opus-5-5", `{"model":"claude-opus-5-5"}`,
			"claude-opus-5-20260801", `{"id":"m4","model":"claude-opus-5-20260801","content":[{"type":"text","text":"ok"}]}`),
		// 5. Anthropic dated snapshot of same model -> not a fallback.
		mkAttempt("ag_ok_anth_date", "anthropic", "anthropic_messages",
			"claude-opus-5-5", `{"model":"claude-opus-5-5"}`,
			"claude-opus-5-5-20260901", `{"id":"m5","model":"claude-opus-5-5-20260901","content":[{"type":"text","text":"ok"}]}`),
		// 6. OpenAI dated snapshot of same model -> not a fallback.
		mkAttempt("ag_ok_oai_date", "openai-responses", "openai_public",
			"gpt-5", `{"model":"gpt-5"}`,
			"gpt-5-2026-08-01", `{}`),
		// 7. Intentional wire-ID alias (Codex gpt-5.6 -> gpt-5.6-sol) -> not a fallback.
		mkAttempt("ag_ok_wire_alias", "openai-responses", "openai_codex",
			"gpt-5.6", `{"model":"gpt-5.6-sol"}`,
			"gpt-5.6-sol-2026-08-01", `{}`),
		// 8. Assistant prose mentioning "fallback" -> not a fallback.
		mkAttempt("ag_ok_prose", "anthropic", "anthropic_messages",
			"claude-opus-5", `{"model":"claude-opus-5"}`,
			"claude-opus-5", `{"id":"m8","model":"claude-opus-5","content":[{"type":"text","text":"{\"type\":\"fallback\"}"}]}`),
	}

	var records []apilog.APILogRecord
	for _, a := range attempts {
		records = append(records, a, doctorSettlement(a, 1))
	}
	writeRichSession(t, bucket, sidA, nil, records, schema.SessionMeta{})

	res, err := APIHealth(context.Background(), base, sidA)
	if err != nil {
		t.Fatal(err)
	}
	if res.ModelFallbacks != 4 {
		t.Fatalf("model_fallbacks = %d, want 4", res.ModelFallbacks)
	}

	encoded, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(encoded, &doc); err != nil {
		t.Fatal(err)
	}
	if got, ok := doc["model_fallbacks"].(float64); !ok || int(got) != 4 {
		t.Fatalf("JSON model_fallbacks = %v, want 4 (%s)", doc["model_fallbacks"], encoded)
	}

	human := RenderAPIHealth(res)
	if !strings.Contains(human, "model_fallbacks=4") {
		t.Fatalf("RenderAPIHealth missing model_fallbacks=4:\n%s", human)
	}
	if strings.Count(human, "\n") != 2 {
		t.Fatalf("verdict must stay one summary line plus one footnote line, got:\n%s", human)
	}
}

func TestRenderAPIHealth_OmitsUnrecordedOnZeroValuedStructWithAttempts(t *testing.T) {
	// A struct literal omitting APILogEnabled must not render api_log=not_recorded
	// when attempts were made.
	res := APIHealthResult{
		SessionID: "s1",
		Attempts:  6,
		ErrorsByClass: map[string]int{
			apiErrorClassQuota:     0,
			apiErrorClassPermanent: 0,
			apiErrorClassRetryable: 0,
		},
	}
	human := RenderAPIHealth(res)
	if strings.Contains(human, "api_log=not_recorded") {
		t.Errorf("RenderAPIHealth rendered api_log=not_recorded for struct with attempts:\n%s", human)
	}
	if !strings.Contains(human, "session s1: attempts=6") {
		t.Errorf("RenderAPIHealth missing 'session s1: attempts=6':\n%s", human)
	}
}

func TestAPIHealth_MissingAPILogFileHandledAsUnrecorded(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	turns := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("hello")}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{assistantText("hi")}}),
	}
	// No .api.jsonl file created
	writeRichSession(t, bucket, sidA, turns, nil, schema.SessionMeta{TurnCount: 1})

	res, err := APIHealth(context.Background(), base, sidA)
	if err != nil {
		t.Fatalf("APIHealth failed on missing api log: %v", err)
	}
	if res.Attempts != 0 {
		t.Fatalf("attempts = %d, want 0", res.Attempts)
	}
	if res.APILogEnabled || !res.Unrecorded || res.Status != "not_recorded" {
		t.Errorf("got api_log_enabled=%t unrecorded=%t status=%q, want false/true/not_recorded",
			res.APILogEnabled, res.Unrecorded, res.Status)
	}
	human := RenderAPIHealth(res)
	if !strings.Contains(human, "api_log=not_recorded") {
		t.Errorf("RenderAPIHealth missing api_log=not_recorded:\n%s", human)
	}
}

// writeEmptyAPILogFile writes the 0-byte API log file created by
// NewSessionOwnershipAPILogger when discardRecords is true.
func writeEmptyAPILogFile(t *testing.T, bucket string) {
	t.Helper()
	apiPath := filepath.Join(bucket, "sessions", sidA+".api.jsonl")
	if err := os.WriteFile(apiPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestAPIHealth_Status checks whether an API log counts as recorded from the
// transcript turns, recorded metadata turn count, and presence of the log file.
func TestAPIHealth_Status(t *testing.T) {
	userAndAssistant := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("hello")}}),
		schema.NewTurn(schema.TurnAssistant, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentPart{assistantText("hi")}}),
	}
	userAndTurnFailure := []schema.Turn{
		schema.NewTurn(schema.TurnUserInput, llm.Message{Role: llm.RoleUser, Content: []llm.ContentPart{assistantText("hello")}}),
		schema.NewTurn(schema.TurnFailure, llm.Message{Role: llm.RoleSystem, Content: []llm.ContentPart{assistantText("provider 401 unauthorized")}}),
	}
	for _, tc := range []struct {
		name              string
		turns             []schema.Turn
		metaTurnCount     int
		wantAPILogEnabled bool
		wantUnrecorded    bool
		wantStatus        string
		wantHuman         string
	}{
		{
			name:              "zero attempts with turns ran",
			turns:             userAndAssistant,
			metaTurnCount:     1,
			wantAPILogEnabled: false,
			wantUnrecorded:    true,
			wantStatus:        "not_recorded",
			wantHuman:         "api_log=not_recorded",
		},
		{
			name:              "zero attempts and no turns ran",
			turns:             nil,
			metaTurnCount:     0,
			wantAPILogEnabled: true,
			wantUnrecorded:    false,
			wantStatus:        "recorded",
			wantHuman:         "attempts=0",
		},
		{
			// Meta TurnCount is 0, but the transcript has an assistant turn.
			name:              "assistant turn in transcript",
			turns:             userAndAssistant,
			metaTurnCount:     0,
			wantAPILogEnabled: false,
			wantUnrecorded:    true,
			wantStatus:        "not_recorded",
			wantHuman:         "api_log=not_recorded",
		},
		{
			// Meta TurnCount is 0, but the transcript records a TurnFailure from
			// a rejected initial request.
			name:              "failure turn in transcript",
			turns:             userAndTurnFailure,
			metaTurnCount:     0,
			wantAPILogEnabled: false,
			wantUnrecorded:    true,
			wantStatus:        "not_recorded",
			wantHuman:         "api_log=not_recorded",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			bucket := stateHomeBucket(base, hash1)
			writeRichSession(t, bucket, sidA, tc.turns, nil, schema.SessionMeta{TurnCount: tc.metaTurnCount})
			writeEmptyAPILogFile(t, bucket)

			res, err := APIHealth(context.Background(), base, sidA)
			if err != nil {
				t.Fatal(err)
			}
			if res.Attempts != 0 {
				t.Fatalf("attempts = %d, want 0", res.Attempts)
			}
			if res.APILogEnabled != tc.wantAPILogEnabled {
				t.Errorf("api_log_enabled = %t, want %t", res.APILogEnabled, tc.wantAPILogEnabled)
			}
			if res.Unrecorded != tc.wantUnrecorded {
				t.Errorf("unrecorded = %t, want %t", res.Unrecorded, tc.wantUnrecorded)
			}
			if res.Status != tc.wantStatus {
				t.Errorf("status = %q, want %q", res.Status, tc.wantStatus)
			}
			human := RenderAPIHealth(res)
			if !strings.Contains(human, tc.wantHuman) {
				t.Errorf("RenderAPIHealth missing %q:\n%s", tc.wantHuman, human)
			}
		})
	}
}

// TestAPIHealthToleratesCorruptProviderBody pins APIHealth's metadata-only
// contract: it reads scalar recorded fields, so a provider body that cannot
// be decoded must not fail the health scan. The refusal and model-fallback
// classifiers decode only the specific bodies they can use and ignore a body
// they cannot.
func TestAPIHealthToleratesCorruptProviderBody(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	attempt := doctorAttempt("ag_corrupt_body", 1, apilog.AttemptSuccess, 1, 10, 5, 0, 3, 0)
	attempt.Response.Body = apilog.EncodedBody{Encoding: apilog.BodyBase64, Data: "!!!not-base64", ByteCount: 1, Exact: true}
	writeRichSession(t, bucket, sidA, nil, []apilog.APILogRecord{attempt}, schema.SessionMeta{})

	res, err := APIHealth(context.Background(), base, sidA)
	if err != nil {
		t.Fatalf("APIHealth with an undecodable provider body: %v", err)
	}
	if res.Attempts != 1 || res.Status != "recorded" {
		t.Fatalf("attempts=%d status=%q, want 1 and recorded", res.Attempts, res.Status)
	}
}

func TestAPIHealth_MalformedTranscriptPropagatesError(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeRichSession(t, bucket, sidA, nil, nil, schema.SessionMeta{TurnCount: 0})
	// Overwrite transcript with invalid json
	transcriptPath := filepath.Join(bucket, "sessions", sidA+".transcript.jsonl")
	if err := os.WriteFile(transcriptPath, []byte("invalid json line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	apiPath := filepath.Join(bucket, "sessions", sidA+".api.jsonl")
	if err := os.WriteFile(apiPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := APIHealth(context.Background(), base, sidA)
	if err == nil {
		t.Fatal("expected error for malformed transcript, got nil")
	}
}

func TestAPIHealth_HonorsContextCancellation(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	writeRichSession(t, bucket, sidA, nil, nil, schema.SessionMeta{TurnCount: 0})

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := APIHealth(ctx, base, sidA)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

// classifyAPIErrorClass sorts a failed attempt into quota, permanent or
// retryable: a quota class first, a caller cancel as permanent, then the status
// code, then the error kind, and retryable when nothing says otherwise.
func TestClassifyAPIErrorClass_AllBranches(t *testing.T) {
	sc400 := 400
	sc402 := 402
	sc429 := 429
	sc500 := 500
	sc200 := 200 // unknown status code

	tests := []struct {
		name       string
		outcome    apilog.AttemptOutcomeClass
		statusCode *int
		errorClass string
		want       string
	}{
		{"quota class", apilog.AttemptProviderReject, &sc429, llm.KindQuotaExceeded.String(), apiErrorClassQuota},
		{"402 quota class", apilog.AttemptProviderReject, &sc402, llm.KindQuotaExceeded.String(), apiErrorClassQuota},
		{"caller cancel", apilog.AttemptCallerCancel, nil, "", apiErrorClassPermanent},
		{"400 permanent", apilog.AttemptProviderReject, &sc400, "", apiErrorClassPermanent},
		{"429 retryable by status", apilog.AttemptProviderReject, &sc429, "", apiErrorClassRetryable},
		{"500 retryable by status", apilog.AttemptProviderReject, &sc500, "", apiErrorClassRetryable},
		{"invalid_request class", apilog.AttemptProviderReject, nil, llm.KindInvalidRequest.String(), apiErrorClassPermanent},
		{"authentication class", apilog.AttemptProviderReject, nil, llm.KindAuthentication.String(), apiErrorClassPermanent},
		{"access_denied class", apilog.AttemptProviderReject, nil, llm.KindAccessDenied.String(), apiErrorClassPermanent},
		{"not_found class", apilog.AttemptProviderReject, nil, llm.KindNotFound.String(), apiErrorClassPermanent},
		{"context_length class", apilog.AttemptProviderReject, nil, llm.KindContextLength.String(), apiErrorClassPermanent},
		{"content_filter class", apilog.AttemptProviderReject, nil, llm.KindContentFilter.String(), apiErrorClassPermanent},
		{"timeout class", apilog.AttemptProviderReject, nil, llm.KindTimeout.String(), apiErrorClassRetryable},
		{"rate_limit class", apilog.AttemptProviderReject, nil, llm.KindRateLimit.String(), apiErrorClassRetryable},
		{"server class", apilog.AttemptProviderReject, nil, llm.KindServer.String(), apiErrorClassRetryable},
		{"unknown fallback", apilog.AttemptProviderReject, &sc200, "unknown_class", apiErrorClassRetryable},
		{"empty fallback", apilog.AttemptProviderReject, nil, "", apiErrorClassRetryable},
	}
	for _, tc := range tests {
		if got := classifyAPIErrorClass(tc.outcome, tc.statusCode, tc.errorClass); got != tc.want {
			t.Errorf("%s: classifyAPIErrorClass(%v, %v, %q) = %q, want %q",
				tc.name, tc.outcome, tc.statusCode, tc.errorClass, got, tc.want)
		}
	}
}

func TestAPIHealth_SurfacesProviderRefusals(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)

	// 1. Normal JSON response whose text mentions "refusal" must not count.
	proseMention := apiHealthAttempt("ag_prose", 1, apilog.AttemptSuccess)
	proseMention.Request.EndpointFamily = "anthropic_messages"
	proseMention.Response = &apilog.APIAttemptResponse{
		StatusCode:    new(200),
		Body:          apilog.EncodeBody([]byte(`{"id":"msg_prose","model":"claude-fable-5","content":[{"type":"text","text":"stop_reason can be \"refusal\""}],"stop_reason":"end_turn"}`)),
		Model:         "claude-fable-5",
		FinishReason:  llm.FinishReasonStop,
		TextLength:    new(28),
		ToolCallCount: new(0),
	}

	// 2. Non-streaming Anthropic JSON refusal with category and explanation.
	jsonRefusal := apiHealthAttempt("ag_json_refusal", 1, apilog.AttemptSuccess)
	jsonRefusal.Request.EndpointFamily = "anthropic_messages"
	jsonRefusal.Response = &apilog.APIAttemptResponse{
		StatusCode:    new(200),
		Body:          apilog.EncodeBody([]byte(`{"id":"msg_r_json","model":"claude-fable-5","content":[{"type":"text","text":"no"}],"stop_reason":"refusal","stop_details":{"type":"refusal","category":"cyber","explanation":"malware-sentinel"}}`)),
		Model:         "claude-fable-5",
		FinishReason:  llm.FinishReasonContentFilter,
		TextLength:    new(2),
		ToolCallCount: new(0),
	}

	// 3. Streaming Anthropic SSE refusal with category and explanation.
	sseBody := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_r_sse","model":"claude-sonnet-5"}}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"refusal","stop_details":{"type":"refusal","category":"bio","explanation":"bio-sentinel"}},"usage":{"output_tokens":3}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
		``,
	}, "\n")
	sseRefusal := apiHealthAttempt("ag_sse_refusal", 1, apilog.AttemptSuccess)
	sseRefusal.Request.EndpointFamily = "anthropic_messages"
	sseRefusal.Response = &apilog.APIAttemptResponse{
		StatusCode:    new(200),
		Body:          apilog.EncodeBody([]byte(sseBody)),
		Model:         "claude-sonnet-5",
		FinishReason:  llm.FinishReasonContentFilter,
		TextLength:    new(0),
		ToolCallCount: new(0),
	}

	// 4. Bare content_filter finish reason without stop_details (e.g. Google/OpenAI or omitted body).
	bareFilter := apiHealthAttempt("ag_bare_filter", 1, apilog.AttemptSuccess)
	bareFilter.Response = &apilog.APIAttemptResponse{
		StatusCode:    new(200),
		Body:          apilog.EncodeBody([]byte(`{}`)),
		Model:         "gemini-3-pro",
		FinishReason:  llm.FinishReasonContentFilter,
		TextLength:    new(0),
		ToolCallCount: new(0),
	}

	// 5. Normal SSE response whose text_delta mentions "refusal" must not count.
	sseNormal := apiHealthAttempt("ag_sse_ok", 1, apilog.AttemptSuccess)
	sseNormal.Request.EndpointFamily = "anthropic_messages"
	sseNormal.Response = &apilog.APIAttemptResponse{
		StatusCode: new(200),
		Body: apilog.EncodeBody([]byte(strings.Join([]string{
			`event: content_block_delta`,
			`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"\"refusal\""}}`,
			``,
			`event: message_delta`,
			`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"}}`,
			``,
			`event: message_stop`,
			`data: {"type":"message_stop"}`,
			``,
			``,
		}, "\n"))),
		Model:         "claude-sonnet-5",
		FinishReason:  llm.FinishReasonStop,
		TextLength:    new(9),
		ToolCallCount: new(0),
	}

	// 6. HTTP 400 content_filter provider rejection belongs in errors_by_class, not Refusals.
	httpReject := apiHealthAttempt("ag_400_cf", 1, apilog.AttemptProviderReject)
	httpReject.ErrorClass = llm.KindContentFilter.String()
	httpReject.Response = &apilog.APIAttemptResponse{
		StatusCode: new(400),
		Body:       apilog.EncodeBody([]byte(`{"type":"error","error":{"type":"invalid_request_error"}}`)),
	}

	// 7. Anthropic JSON refusal with null category / non-string explanation still counts without failing.
	nullCatRefusal := apiHealthAttempt("ag_null_cat", 1, apilog.AttemptSuccess)
	nullCatRefusal.Request.EndpointFamily = "anthropic_messages"
	nullCatRefusal.Response = &apilog.APIAttemptResponse{
		StatusCode:    new(200),
		Body:          apilog.EncodeBody([]byte(`{"stop_reason":"refusal","stop_details":{"type":"refusal","category":null,"explanation":7}}`)),
		Model:         "claude-sonnet-5",
		TextLength:    new(0),
		ToolCallCount: new(0),
	}

	records := []apilog.APILogRecord{
		proseMention, doctorSettlement(proseMention, 1),
		jsonRefusal, doctorSettlement(jsonRefusal, 1),
		sseRefusal, doctorSettlement(sseRefusal, 1),
		bareFilter, doctorSettlement(bareFilter, 1),
		sseNormal, doctorSettlement(sseNormal, 1),
		httpReject, doctorSettlement(httpReject, 1),
		nullCatRefusal, doctorSettlement(nullCatRefusal, 1),
	}
	writeRichSession(t, bucket, sidA, nil, records, schema.SessionMeta{})

	res, err := APIHealth(context.Background(), base, sidA)
	if err != nil {
		t.Fatal(err)
	}
	if res.Refusals != 4 {
		t.Fatalf("refusals = %d, want 4", res.Refusals)
	}
	wantCats := map[string]int{"bio": 1, "cyber": 1}
	if !reflect.DeepEqual(res.RefusalCategories, wantCats) {
		t.Fatalf("refusal_categories = %+v, want %+v", res.RefusalCategories, wantCats)
	}
	if res.ErrorsByClass[apiErrorClassPermanent] != 1 {
		t.Errorf("permanent errors = %d, want 1", res.ErrorsByClass[apiErrorClassPermanent])
	}
	encoded, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "malware-sentinel") || strings.Contains(string(encoded), "bio-sentinel") {
		t.Errorf("APIHealth JSON leaked provider body prose: %s", encoded)
	}

	human := RenderAPIHealth(res)
	if !strings.Contains(human, "refusals=4(bio=1,cyber=1)") {
		t.Errorf("RenderAPIHealth missing refusal summary:\n%s", human)
	}
	if strings.Count(human, "\n") != 2 {
		t.Errorf("RenderAPIHealth must stay two lines, got:\n%s", human)
	}
}

func TestAPIHealth_RefusalBoundsAndCategorySanitization(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	const total = doctorAPILogMaxRefusalCategories + 4
	records := make([]apilog.APILogRecord, 0, total*2)
	for i := range total {
		a := apiHealthAttempt(fmt.Sprintf("ag_ref_%02d", i), 1, apilog.AttemptSuccess)
		cat := fmt.Sprintf("cat_%02d", i)
		if i == 0 {
			cat = "cat_00\n\x1b[2Kinjected"
		}
		body, err := json.Marshal(map[string]any{
			"stop_reason": "refusal",
			"stop_details": map[string]any{
				"type":        "refusal",
				"category":    cat,
				"explanation": "exp",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		a.Response = &apilog.APIAttemptResponse{
			StatusCode:    new(200),
			Body:          apilog.EncodeBody(body),
			FinishReason:  llm.FinishReasonContentFilter,
			TextLength:    new(0),
			ToolCallCount: new(0),
		}
		records = append(records, a, doctorSettlement(a, 1))
	}
	writeRichSession(t, bucket, sidA, nil, records, schema.SessionMeta{})

	res, err := APIHealth(context.Background(), base, sidA)
	if err != nil {
		t.Fatal(err)
	}
	if res.Refusals != total {
		t.Fatalf("refusals = %d, want %d", res.Refusals, total)
	}
	if len(res.RefusalCategories) != doctorAPILogMaxRefusalCategories {
		t.Fatalf("refusal_categories len = %d, want bounded %d (%+v)", len(res.RefusalCategories), doctorAPILogMaxRefusalCategories, res.RefusalCategories)
	}
	if res.RefusalCategories["cat_00 [2Kinjected"] != 1 {
		t.Fatalf("sanitized category missing: %+v", res.RefusalCategories)
	}
	if res.RefusalCategories[doctorAPILogOtherEndpointFamily] != total-(doctorAPILogMaxRefusalCategories-1) {
		t.Fatalf("other refusal category count = %d, want %d", res.RefusalCategories[doctorAPILogOtherEndpointFamily], total-(doctorAPILogMaxRefusalCategories-1))
	}
	if human := RenderAPIHealth(res); strings.Count(human, "\n") != 2 {
		t.Fatalf("RenderAPIHealth broke two-line invariant on newline category:\n%s", human)
	}
}

// TestAPILogExposesDisjointCacheWriteTiers pins issue #946 on the doctor
// projection: the canonical record's disjoint 5-minute and 1-hour cache-write
// usage must reach both the typed call rows and the session totals (the
// `evener doctor apilog --json` surface), and must not be folded into cache
// reads or uncached input.
func TestAPILogExposesDisjointCacheWriteTiers(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	attempt := doctorAttempt("ag_cache_write", 1, apilog.AttemptSuccess, 10, 100, 20, 30, 5, 0)
	fiveMinute := 44
	attempt.Response.Usage.CacheWriteTokens = &fiveMinute
	oneHour := 17
	attempt.Response.Usage.CacheWrite1hTokens = &oneHour
	writeRichSession(t, bucket, sidA, nil, []apilog.APILogRecord{attempt, doctorSettlement(attempt, 1)}, schema.SessionMeta{})

	result, err := APILog(context.Background(), base, sidA, APILogOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(result.Calls))
	}
	row := result.Calls[0]
	if !hasIntValue(row.CacheWrite, fiveMinute) {
		t.Errorf("row 5-minute cache write = %v, want %d", row.CacheWrite, fiveMinute)
	}
	if !hasIntValue(row.CacheWrite1h, oneHour) {
		t.Errorf("row 1-hour cache write = %v, want %d", row.CacheWrite1h, oneHour)
	}
	if !hasIntValue(result.Totals.CacheWriteTokens, fiveMinute) {
		t.Errorf("totals 5-minute cache write = %v, want %d", result.Totals.CacheWriteTokens, fiveMinute)
	}
	if !hasIntValue(result.Totals.CacheWrite1hTokens, oneHour) {
		t.Errorf("totals 1-hour cache write = %v, want %d", result.Totals.CacheWrite1hTokens, oneHour)
	}
	// Disjointness: cache writes remain separate from cache reads and from
	// the already-uncached input; neither is subtracted nor double-counted.
	if !hasIntValue(row.CacheRead, 30) {
		t.Errorf("row cache read = %v, want 30", row.CacheRead)
	}
	if !hasIntValue(row.UncachedInput, 100) {
		t.Errorf("row uncached input = %v, want 100", row.UncachedInput)
	}
	if !hasIntValue(result.Totals.InputTokens, 100) {
		t.Errorf("totals input = %v, want 100", result.Totals.InputTokens)
	}
	if !hasIntValue(result.Totals.CacheReadTokens, 30) {
		t.Errorf("totals cache read = %v, want 30", result.Totals.CacheReadTokens)
	}

	// The JSON surface is what downstream accounting consumes; assert the
	// fields are actually present (not just zero-valued) there.
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	var document struct {
		Calls  []map[string]json.RawMessage `json:"calls"`
		Totals map[string]json.RawMessage   `json:"totals"`
	}
	if err := json.Unmarshal(encoded, &document); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		field string
		want  int
	}{
		{"cache_write_tokens", fiveMinute},
		{"cache_write_1h_tokens", oneHour},
	} {
		if raw, ok := document.Calls[0][tc.field]; !ok {
			t.Errorf("json call omitted %q: %s", tc.field, encoded)
		} else if got := rawInt(t, raw); got != tc.want {
			t.Errorf("json call %q = %d, want %d", tc.field, got, tc.want)
		}
		if raw, ok := document.Totals[tc.field]; !ok {
			t.Errorf("json totals omitted %q: %s", tc.field, encoded)
		} else if got := rawInt(t, raw); got != tc.want {
			t.Errorf("json totals %q = %d, want %d", tc.field, got, tc.want)
		}
	}
}

func rawInt(t *testing.T, raw json.RawMessage) int {
	t.Helper()
	var got int
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	return got
}

// syntheticZeroedResponsesSSE mirrors the affected Responses-API wire shape
// pinned by llm/providers/responses/recompute_test.go: a function_call and
// a text message item
// arrive via response.output_item.done events, but the terminal
// response.completed payload's "output" is empty. Pre-fix, this is exactly
// the stored body shape whose TextLength/ToolCalls were recorded as zero.
func syntheticZeroedResponsesSSE() string {
	var b strings.Builder
	write := func(event, data string) {
		b.WriteString("event: ")
		b.WriteString(event)
		b.WriteString("\ndata: ")
		b.WriteString(data)
		b.WriteString("\n\n")
	}
	write("response.created", `{"type":"response.created","response":{"id":"resp_1"}}`)
	write("response.output_item.added", `{"type":"response.output_item.added","item":{"type":"function_call","call_id":"call_1","id":"item_1","name":"write_file"}}`)
	write("response.function_call_arguments.delta", `{"type":"response.function_call_arguments.delta","call_id":"call_1","delta":"{\"path\":\"x\"}"}`)
	write("response.output_item.done", `{"type":"response.output_item.done","item":{"type":"function_call","call_id":"call_1","id":"item_1","name":"write_file","arguments":"{\"path\":\"x\"}"}}`)
	write("response.output_text.delta", `{"type":"response.output_text.delta","delta":"Hello"}`)
	write("response.output_item.done", `{"type":"response.output_item.done","item":{"type":"message","content":[{"type":"output_text","text":"Hello"}]}}`)
	write("response.completed", `{"type":"response.completed","response":{"id":"resp_1","model":"gpt-5.2","output":[],"usage":{"input_tokens":1,"output_tokens":2,"total_tokens":3}}}`)
	return b.String()
}

// zeroedResponsesAttempt builds one successful api_attempt record recorded
// as empty (TextLength=0, ToolCalls=0) whose stored response body is
// syntheticZeroedResponsesSSE -- the historical-bug shape --recompute exists
// to re-extract.
func zeroedResponsesAttempt(group string) apilog.APIAttemptRecord {
	return apilog.APIAttemptRecord{
		Kind:             "api_attempt",
		SchemaVersion:    1,
		AttemptID:        identifier.MustNewAPIAttemptID(),
		AttemptGroupID:   group,
		AttemptIndex:     1,
		Timestamp:        time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC),
		LatencyMS:        900,
		ProviderInstance: "openai-primary",
		RequestModel:     "gpt-5.2",
		Request: apilog.APIAttemptRequest{
			Method:         "POST",
			Endpoint:       "https://provider.test/v1/responses",
			Body:           apilog.EncodeBody([]byte("{}")),
			Model:          "gpt-5.2",
			EndpointFamily: "openai_public",
		},
		Outcome: apilog.AttemptSuccess,
		Response: &apilog.APIAttemptResponse{
			StatusCode:    new(200),
			Body:          apilog.EncodeBody([]byte(syntheticZeroedResponsesSSE())),
			Model:         "gpt-5.2",
			FinishReason:  "stop",
			TextLength:    new(0),
			ToolCallCount: new(0),
			Usage: apilog.Usage{
				InputTokens:  new(1),
				OutputTokens: new(2),
				TotalTokens:  new(3),
			},
		},
	}
}

func TestAPILogRecomputeReExtractsZeroedResponsesRecord(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	attempt := zeroedResponsesAttempt("ag_zeroed")
	writeRichSession(t, bucket, sidA, nil, []apilog.APILogRecord{attempt, doctorSettlement(attempt, 1)}, schema.SessionMeta{})

	// Without --recompute, the row and totals report the recorded zeros
	// verbatim; recomputation must not run unbidden.
	plain, err := APILog(context.Background(), base, sidA, APILogOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if len(plain.Calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(plain.Calls))
	}
	if plain.Calls[0].RecomputedTextLength != nil || plain.Calls[0].RecomputedToolCalls != nil {
		t.Fatalf("recomputed fields set without --recompute: %+v", plain.Calls[0])
	}
	if plain.Totals.RecomputedNonEmpty != 0 {
		t.Fatalf("recomputed_nonempty = %d without --recompute, want 0", plain.Totals.RecomputedNonEmpty)
	}

	result, err := APILog(context.Background(), base, sidA, APILogOpts{Recompute: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(result.Calls))
	}
	row := result.Calls[0]
	if row.TextLength == nil || *row.TextLength != 0 || row.ToolCalls == nil || *row.ToolCalls != 0 {
		t.Fatalf("recorded counts changed by --recompute: text=%v tools=%v", row.TextLength, row.ToolCalls)
	}
	if row.RecomputedTextLength == nil || *row.RecomputedTextLength != len("Hello") {
		t.Fatalf("recomputed text length = %v, want %d", row.RecomputedTextLength, len("Hello"))
	}
	if row.RecomputedToolCalls == nil || *row.RecomputedToolCalls != 1 {
		t.Fatalf("recomputed tool calls = %v, want 1", row.RecomputedToolCalls)
	}
	if result.Totals.RecomputedNonEmpty != 1 {
		t.Fatalf("totals.recomputed_nonempty = %d, want 1", result.Totals.RecomputedNonEmpty)
	}

	human := RenderAPILog(result, APILogOpts{Recompute: true})
	if !strings.Contains(human, "recomputed_nonempty=1") {
		t.Fatalf("summary omits recomputed_nonempty=1:\n%s", human)
	}
	if got := apilogHumanColumn(t, human, attempt.AttemptID, "recomputed_txt"); got != "5" {
		t.Fatalf("recomputed_txt column = %q, want %q\n%s", got, "5", human)
	}
	if got := apilogHumanColumn(t, human, attempt.AttemptID, "recomputed_tools"); got != "1" {
		t.Fatalf("recomputed_tools column = %q, want %q\n%s", got, "1", human)
	}
}

// zeroedCompatChatAttempt builds a successful api_attempt recorded as empty
// under the retired openai_compatible_chat_completions family, whose stored
// body is an ordinary Chat Completions JSON response. Records like this are
// what --recompute exists for: they were written before the settlement fix
// and no new record will ever carry that family again.
func zeroedCompatChatAttempt(group string) apilog.APIAttemptRecord {
	const body = `{"id":"chatcmpl_1","model":"glm-5","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"Hello"}}]}`
	return apilog.APIAttemptRecord{
		Kind:             "api_attempt",
		SchemaVersion:    1,
		AttemptID:        identifier.MustNewAPIAttemptID(),
		AttemptGroupID:   group,
		AttemptIndex:     1,
		Timestamp:        time.Date(2026, 8, 6, 12, 0, 0, 0, time.UTC),
		LatencyMS:        700,
		ProviderInstance: "compat-primary",
		RequestModel:     "glm-5",
		Request: apilog.APIAttemptRequest{
			Method:         "POST",
			Endpoint:       "https://provider.test/v1/chat/completions",
			Body:           apilog.EncodeBody([]byte("{}")),
			Model:          "glm-5",
			EndpointFamily: "openai_compatible_chat_completions",
		},
		Outcome: apilog.AttemptSuccess,
		Response: &apilog.APIAttemptResponse{
			StatusCode:    new(200),
			Body:          apilog.EncodeBody([]byte(body)),
			Model:         "glm-5",
			FinishReason:  "stop",
			TextLength:    new(0),
			ToolCallCount: new(0),
		},
	}
}

// TestAPILogRecomputeReExtractsRetiredCompatChatRecord pins that reading old
// data still works after the flag day: the registry emits one chat family
// now, but a log written before it carries the retired
// openai_compatible_chat_completions family over the same wire shape, and
// the merged chatcompletions extractor decodes it unchanged.
func TestAPILogRecomputeReExtractsRetiredCompatChatRecord(t *testing.T) {
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)
	attempt := zeroedCompatChatAttempt("ag_zeroed_compat")
	writeRichSession(t, bucket, sidA, nil, []apilog.APILogRecord{attempt, doctorSettlement(attempt, 1)}, schema.SessionMeta{})

	result, err := APILog(context.Background(), base, sidA, APILogOpts{Recompute: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(result.Calls))
	}
	row := result.Calls[0]
	if row.RecomputedTextLength == nil || *row.RecomputedTextLength != len("Hello") {
		t.Fatalf("recomputed text length = %v, want %d", row.RecomputedTextLength, len("Hello"))
	}
	if result.Totals.RecomputedNonEmpty != 1 {
		t.Fatalf("totals.recomputed_nonempty = %d, want 1", result.Totals.RecomputedNonEmpty)
	}
}

func zeroedGoogleAttempt(group, family string, body string) apilog.APIAttemptRecord {
	return apilog.APIAttemptRecord{
		Kind:             "api_attempt",
		SchemaVersion:    1,
		AttemptID:        identifier.MustNewAPIAttemptID(),
		AttemptGroupID:   group,
		AttemptIndex:     1,
		Timestamp:        time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC),
		LatencyMS:        500,
		ProviderInstance: "google",
		RequestModel:     "gemini-4-neon",
		Request: apilog.APIAttemptRequest{
			Method:         "POST",
			Endpoint:       "https://generativelanguage.googleapis.com/v1beta/interactions",
			Body:           apilog.EncodeBody([]byte("{}")),
			Model:          "gemini-4-neon",
			EndpointFamily: family,
		},
		Outcome: apilog.AttemptSuccess,
		Response: &apilog.APIAttemptResponse{
			StatusCode:    new(200),
			Body:          apilog.EncodeBody([]byte(body)),
			Model:         "gemini-4-neon",
			FinishReason:  "stop",
			TextLength:    new(0),
			ToolCallCount: new(0),
		},
	}
}

func TestAPILogRecompute_GoogleInteractionsAndMixedHistoricalSkip(t *testing.T) {
	t.Parallel()
	base := t.TempDir()
	bucket := stateHomeBucket(base, hash1)

	interactionsJSON := `{"id":"int_1","model":"gemini-4-neon","status":"completed","steps":[{"type":"model_output","content":[{"type":"text","text":"Hello"}]},{"type":"function_call","id":"fc_1","name":"read_file","arguments":{"path":"a.go"}}]}`
	interactionsSSE := "event: step.start\ndata: {\"event_type\":\"step.start\",\"index\":0,\"step\":{\"type\":\"model_output\"}}\n\n" +
		"event: step.delta\ndata: {\"event_type\":\"step.delta\",\"index\":0,\"delta\":{\"type\":\"text\",\"text\":\"World\"}}\n\n" +
		"event: step.stop\ndata: {\"event_type\":\"step.stop\",\"index\":0}\n\n" +
		"event: interaction.completed\ndata: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"int_2\",\"status\":\"completed\"}}\n\n"
	legacyJSON := `{"candidates":[{"content":{"parts":[{"text":"legacy"}]}}]}`
	legacySSE := "data: {\"candidates\":[{\"content\":{\"parts\":[{\"text\":\"legacy\"}]}}]}\n\n"
	misfiledChoices := `{"id":"c1","choices":[{"message":{"content":"wrong"}}]}`
	misfiledCandidates := `{"candidates":[{"content":{"parts":[{"text":"wrong"}]}}]}`

	a1 := zeroedGoogleAttempt("ag_1", "google_interactions", interactionsJSON)
	a2 := zeroedGoogleAttempt("ag_2", "google_interactions_stream", interactionsSSE)
	a3 := zeroedGoogleAttempt("ag_3", "google_generate_content", legacyJSON)
	a4 := zeroedGoogleAttempt("ag_4", "google_stream_generate_content", legacySSE)
	a5 := zeroedGoogleAttempt("ag_5", "google_interactions", misfiledChoices)
	a6 := zeroedGoogleAttempt("ag_6", "google_interactions", misfiledCandidates)

	records := []apilog.APILogRecord{
		a1, doctorSettlement(a1, 1),
		a2, doctorSettlement(a2, 2),
		a3, doctorSettlement(a3, 3),
		a4, doctorSettlement(a4, 4),
		a5, doctorSettlement(a5, 5),
		a6, doctorSettlement(a6, 6),
	}
	writeRichSession(t, bucket, sidA, nil, records, schema.SessionMeta{})

	result, err := APILog(context.Background(), base, sidA, APILogOpts{Recompute: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Calls) != 6 {
		t.Fatalf("calls = %d, want 6", len(result.Calls))
	}
	if result.Calls[0].RecomputedTextLength == nil || *result.Calls[0].RecomputedTextLength != len("Hello") ||
		result.Calls[0].RecomputedToolCalls == nil || *result.Calls[0].RecomputedToolCalls != 1 {
		t.Fatalf("google_interactions JSON row = %+v", result.Calls[0])
	}
	if result.Calls[1].RecomputedTextLength == nil || *result.Calls[1].RecomputedTextLength != len("World") ||
		result.Calls[1].RecomputedToolCalls == nil || *result.Calls[1].RecomputedToolCalls != 0 {
		t.Fatalf("google_interactions_stream SSE row = %+v", result.Calls[1])
	}
	for i := 2; i < 6; i++ {
		if result.Calls[i].RecomputedTextLength != nil || result.Calls[i].RecomputedToolCalls != nil {
			t.Fatalf("row %d (%s) should not recompute: %+v", i, records[i*2].(apilog.APIAttemptRecord).Request.EndpointFamily, result.Calls[i])
		}
	}
	if result.Totals.RecomputedNonEmpty != 2 {
		t.Fatalf("recomputed_nonempty = %d, want 2", result.Totals.RecomputedNonEmpty)
	}
}
