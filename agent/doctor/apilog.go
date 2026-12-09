package doctor

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"primeradiant.com/evener/agent/internal/runetrim"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
	"primeradiant.com/evener/llm/apilog"
	"primeradiant.com/evener/llm/providers/anthropic"
	"primeradiant.com/evener/llm/providers/chatcompletions"
	"primeradiant.com/evener/llm/providers/google"
	"primeradiant.com/evener/llm/providers/responses"
	"primeradiant.com/evener/llm/registry"
)

// APILogOpts selects which calls to display. Filters narrow the rows shown; the
// totals always reflect the whole session.
type APILogOpts struct {
	EmptyOnly   bool
	ErrorsOnly  bool
	CacheSpikes bool
	// SpikeThreshold is the uncached-input-token floor for CacheSpikes. Zero
	// means use the default (defaultSpikeThreshold).
	SpikeThreshold int
	SummaryOnly    bool
	// Recompute re-extracts text/tool-call counts from stored response
	// bodies for rows whose recorded TextLength and ToolCalls are both zero
	// (historical records from before the accumulated-item settlement fix
	// -- see responses.ExtractRecordedResponse). It reads bodies
	// on demand for those rows only; it does not change the decoder mode
	// APILog otherwise uses for the whole log.
	Recompute bool
}

const defaultSpikeThreshold = 50000
const doctorAPILogMaxLineBytes = 128 << 20
const doctorAPILogMaxCalls = 100
const doctorAPILogMaxSettlements = 100
const doctorAPILogMaxEndpointFamilies = 16
const doctorAPILogOtherEndpointFamily = "other"
const doctorAPILogMaxRefusalCategories = 16

// newAPILogDecoder is the decoder-construction seam tests swap to count how
// many times a command decodes an API log.
var newAPILogDecoder = apilog.NewDecoder

const (
	SettlementSettled             = "settled"
	SettlementUnsettled           = "unsettled"
	SettlementUnknownOutsideRange = "unknown_outside_range"
)

// APICallRow is one canonical provider attempt's metrics and durable identity.
type APICallRow struct {
	AttemptID          string                     `json:"attempt_id"`
	AttemptGroupID     string                     `json:"attempt_group_id"`
	AttemptIndex       int                        `json:"attempt_index"`
	ProviderInstance   string                     `json:"provider_instance"`
	Model              string                     `json:"model"`
	LatencyMs          int64                      `json:"latency_ms"`
	InputTokens        *int                       `json:"input_tokens,omitempty"`
	OutputTokens       *int                       `json:"output_tokens,omitempty"`
	CacheRead          *int                       `json:"cache_read_tokens,omitempty"`
	CacheWrite         *int                       `json:"cache_write_tokens,omitempty"`
	CacheWrite1h       *int                       `json:"cache_write_1h_tokens,omitempty"`
	UncachedInput      *int                       `json:"uncached_input_tokens,omitempty"`
	FinishReason       string                     `json:"finish_reason,omitempty"`
	TextLength         *int                       `json:"text_length,omitempty"`
	ToolCalls          *int                       `json:"tool_call_count,omitempty"`
	Empty              bool                       `json:"empty"`
	Outcome            apilog.AttemptOutcomeClass `json:"outcome"`
	StatusCode         *int                       `json:"status_code,omitempty"`
	ErrorClass         string                     `json:"error_class,omitempty"`
	Final              bool                       `json:"final"`
	SettlementState    string                     `json:"settlement_state"`
	FinalAttemptCount  *int                       `json:"final_attempt_count,omitempty"`
	ForensicIncomplete bool                       `json:"forensic_incomplete"`
	// RecomputedTextLength/RecomputedToolCalls hold --recompute's
	// re-extracted counts for a row whose recorded TextLength and ToolCalls
	// were both zero. They are set only when recomputation ran and produced
	// a value for this row (regardless of whether that value is itself
	// zero) -- their presence, not their value, is what distinguishes
	// "recomputed and still empty" from "not attempted".
	RecomputedTextLength *int `json:"recomputed_text_length,omitempty"`
	RecomputedToolCalls  *int `json:"recomputed_tool_calls,omitempty"`
}

// APIGroupSettlementRow is one outer model-call settlement. It remains
// independent of provider-attempt filters so zero-attempt and incomplete
// groups stay observable without fabricating a call row.
type APIGroupSettlementRow struct {
	AttemptGroupID     string                     `json:"attempt_group_id"`
	FinalAttemptID     string                     `json:"final_attempt_id"`
	FinalAttemptCount  int                        `json:"final_attempt_count"`
	Outcome            apilog.AttemptOutcomeClass `json:"outcome"`
	ForensicIncomplete bool                       `json:"forensic_incomplete"`
	SettledAt          time.Time                  `json:"settled_at"`
}

type APIGroupSettlements struct {
	Records   []APIGroupSettlementRow `json:"records"`
	Total     int                     `json:"total"`
	Truncated bool                    `json:"truncated"`
}

// APILogTotals aggregates available evidence from every attempt in the session,
// regardless of row filter. Optional totals remain absent when the log contains
// no corresponding provider evidence.
type APILogTotals struct {
	Calls                        int                                      `json:"calls"`
	Empties                      int                                      `json:"empties"`
	Errors                       int                                      `json:"errors"`
	InputTokens                  *int                                     `json:"input_tokens,omitempty"`
	OutputTokens                 *int                                     `json:"output_tokens,omitempty"`
	CacheReadTokens              *int                                     `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens             *int                                     `json:"cache_write_tokens,omitempty"`
	CacheWrite1hTokens           *int                                     `json:"cache_write_1h_tokens,omitempty"`
	TotalTokens                  *int                                     `json:"total_tokens,omitempty"`
	AvgLatencyMs                 int64                                    `json:"avg_latency_ms"`
	ContinuationByEndpointFamily map[string]ContinuationHistoryModeCounts `json:"continuation_by_endpoint_family,omitempty"`
	// RecomputedNonEmpty counts --recompute rows (across the whole session,
	// not just retained/displayed rows) whose re-extraction found nonzero
	// text or tool calls where the recorded counts were both zero. Zero
	// when --recompute was not requested.
	RecomputedNonEmpty int `json:"recomputed_nonempty,omitempty"`
}

type ContinuationHistoryModeCounts struct {
	ResponsesDelta      int `json:"responses_delta,omitempty"`
	FullHistory         int `json:"full_history,omitempty"`
	FullHistoryFallback int `json:"full_history_fallback,omitempty"`
}

type APILogResult struct {
	SessionID      string              `json:"session_id"`
	Calls          []APICallRow        `json:"calls"`
	MatchingCalls  int                 `json:"matching_calls"`
	CallsTruncated bool                `json:"calls_truncated"`
	Settlements    APIGroupSettlements `json:"settlements"`
	Totals         APILogTotals        `json:"totals"`
}

// APILog decodes the private canonical API log and owns only its diagnostic
// projection. Provider bodies and headers never enter the result.
//
// Summarization only reads scalar fields (model, tokens, TextLength, ...),
// never provider body content, so it decodes metadata-only to avoid paying
// for base64 body decode/revalidation on large logs. ValidateAPILog (the
// --validate path) keeps the strict default.
func APILog(ctx context.Context, stateBase, selector string, opts APILogOpts) (APILogResult, error) {
	return apiLog(ctx, stateBase, selector, opts, apilog.DecodeMetadataOnly)
}

// apiLog is APILog's implementation, parameterized on decode mode so tests
// can pin that metadata-only summarization is identical to strict
// summarization over the same log.
func apiLog(ctx context.Context, stateBase, selector string, opts APILogOpts, mode apilog.DecodeMode) (APILogResult, error) {
	paths, err := Locate(stateBase, selector)
	if err != nil {
		return APILogResult{}, err
	}
	return apiLogForPaths(ctx, paths, opts, mode)
}

// apiLogScan decodes every record of path in mode, calling visit once per
// record. partialTail reports an unterminated final record (an in-flight
// append rather than a defect).
func apiLogScan(ctx context.Context, path string, mode apilog.DecodeMode, visit func(apilog.APILogRecord)) (partialTail bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return false, fmt.Errorf("open API log %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	var decoderOpts []apilog.DecoderOption
	if mode == apilog.DecodeMetadataOnly {
		decoderOpts = append(decoderOpts, apilog.WithMetadataOnly())
	}
	decoder := newAPILogDecoder(f, doctorAPILogMaxLineBytes, decoderOpts...)
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		record, decodeErr := decoder.Next()
		if errors.Is(decodeErr, io.EOF) {
			return false, nil
		}
		if errors.Is(decodeErr, apilog.ErrPartialTail) {
			return true, nil
		}
		if decodeErr != nil {
			return false, fmt.Errorf("decode API log %s: %w", path, decodeErr)
		}
		visit(record)
	}
}

// apiLogAccumulator builds APILogResult one decoded record at a time, so one
// scan can feed it alongside another accumulator.
type apiLogAccumulator struct {
	res       APILogResult
	opts      APILogOpts
	threshold int

	retainedCalls       apiCallRetention
	retainedSettlements apiGroupSettlementRetention
	latencySum          int64
	inputTokens         optionalIntSum
	outputTokens        optionalIntSum
	cacheReadTokens     optionalIntSum
	cacheWriteTokens    optionalIntSum
	cacheWrite1hTokens  optionalIntSum
	totalTokens         optionalIntSum
}

func newAPILogAccumulator(sessionID string, opts APILogOpts) *apiLogAccumulator {
	threshold := opts.SpikeThreshold
	if threshold <= 0 {
		threshold = defaultSpikeThreshold
	}
	return &apiLogAccumulator{
		res:       APILogResult{SessionID: sessionID},
		opts:      opts,
		threshold: threshold,
	}
}

func (a *apiLogAccumulator) add(record apilog.APILogRecord) {
	switch record := record.(type) {
	case apilog.APIAttemptRecord:
		row := rowFromAttempt(record)
		a.res.Totals.Calls++
		a.inputTokens.add(row.InputTokens)
		a.outputTokens.add(row.OutputTokens)
		a.cacheReadTokens.add(row.CacheRead)
		a.cacheWriteTokens.add(row.CacheWrite)
		a.cacheWrite1hTokens.add(row.CacheWrite1h)
		if record.Response != nil {
			a.totalTokens.add(record.Response.Usage.TotalTokens)
		}
		a.latencySum += row.LatencyMs
		if row.Outcome != apilog.AttemptSuccess {
			a.res.Totals.Errors++
		}
		if row.Empty {
			a.res.Totals.Empties++
		}
		if a.opts.Recompute && recomputeRow(&row, record) {
			a.res.Totals.RecomputedNonEmpty++
		}
		recordContinuationHistoryMode(&a.res.Totals, record.Request.EndpointFamily, llm.HistoryMode(record.Request.HistoryMode))
		if rowMatchesFilter(row, a.opts, a.threshold) {
			a.retainedCalls.add(row)
		}
	case apilog.APIAttemptGroupSettlement:
		a.retainedCalls.settle(record)
		a.retainedSettlements.add(record)
	}
}

func (a *apiLogAccumulator) result(partialTail bool) APILogResult {
	res := a.res
	res.Calls, res.MatchingCalls, res.CallsTruncated = a.retainedCalls.result(partialTail)
	res.Settlements = a.retainedSettlements.result()
	res.Totals.InputTokens = a.inputTokens.result()
	res.Totals.OutputTokens = a.outputTokens.result()
	res.Totals.CacheReadTokens = a.cacheReadTokens.result()
	res.Totals.CacheWriteTokens = a.cacheWriteTokens.result()
	res.Totals.CacheWrite1hTokens = a.cacheWrite1hTokens.result()
	res.Totals.TotalTokens = a.totalTokens.result()
	if res.Totals.Calls > 0 {
		res.Totals.AvgLatencyMs = a.latencySum / int64(res.Totals.Calls)
	}
	return res
}

// apiLogForPaths decodes the API log of an already-resolved session.
func apiLogForPaths(ctx context.Context, paths Paths, opts APILogOpts, mode apilog.DecodeMode) (APILogResult, error) {
	acc := newAPILogAccumulator(paths.SessionID, opts)
	partialTail, err := apiLogScan(ctx, paths.APILogPath, mode, acc.add)
	if err != nil {
		return APILogResult{}, err
	}
	return acc.result(partialTail), nil
}

// apiHealthRetryStormThreshold is the attempt-group size ("this many
// attempts before it's providers or budget worth inspecting, not routine
// retry") that RetryStormGroups counts against -- matching the plan's own
// "attempt groups with >=3 attempts" definition.
const apiHealthRetryStormThreshold = 3

const (
	apiErrorClassQuota     = "quota"
	apiErrorClassPermanent = "permanent"
	apiErrorClassRetryable = "retryable"
)

// apiHealthRecordedEmptyCaveat documents why RecordedEmpty may not be the
// final word: it counts a call as empty from the compact counts recorded at
// call time (text_length==0 && tool_call_count==0), not from a re-decode of
// the response body. `apilog --recompute` re-extracts
// those counts from the stored body for rows recorded as empty -- historical
// records from before the accumulated-item settlement fix -- and reports a
// recomputed_nonempty total. This field is emitted unconditionally rather
// than gated behind a check so the caveat is always visible next to the
// count it qualifies; --health itself does not run --recompute (see
// cmdAPILog's flag composition doc).
const apiHealthRecordedEmptyCaveat = "recorded_empty reflects the compact counts (text_length/tool_call_count) recorded at call time, not a re-decode of the response body; run apilog --recompute to re-extract from the stored body for zeroed pre-fix records -- it reports a recomputed_nonempty figure alongside this one"

// apiHealthErrorsByClassQuotaCaveat documents what a zero in the
// errors_by_class "quota" bucket does and does not prove, for anyone reading
// only the tool's output (not classifyAPIErrorClass's doc comment).
//
// The bucket is live for attempts recorded since the transport layer began
// classifying from the adapter's typed error rather than the HTTP status
// (explicitAPIAttemptErrorClass): a quota-exhausted 429 now lands as
// error_class="quota_exceeded", distinct from an ordinary rate-limit 429.
//
// A zero still falls short of "no quota errors", for two separate reasons:
//
//   - Coverage. Only an attempt the adapter reported as a provider rejection
//     (an HTTP error status) has its typed error consulted at all. A quota
//     condition that surfaces mid-stream on a 200, or under a status the
//     transport does not map to a kind (402, say), records as
//     error_class="unknown" and is counted under retryable. So the bucket
//     counts quota-classified provider rejections, not quota events.
//   - Age. Older logs recorded both 429 conditions as error_class="rate_limit",
//     so on one of those a zero means "cannot tell" rather than anything about
//     quota at all.
//
// Emitted unconditionally, like RecordedEmptyCaveat, so the caveat travels with
// the count it qualifies rather than living only in source comments.
const apiHealthErrorsByClassQuotaCaveat = "errors_by_class.quota counts attempts recorded with error_class=\"quota_exceeded\", which the transport layer emits when a provider rejects a call with an error its adapter typed as a spent allowance. A 0 therefore means \"no quota-classified provider rejections\", not \"no quota errors\": a quota condition that surfaces mid-stream on a 200, or under a status the transport does not map to a kind (e.g. 402), is recorded as error_class=\"unknown\" and counted under retryable. Logs written before that classification existed recorded a quota-exhausted 429 and an ordinary rate-limit 429 identically (status_code=429, error_class=\"rate_limit\"), so a 0 on an older session means \"cannot tell\". A runbook check on apilog.errors_by_class.quota is meaningful only against logs from a current build, and only for quota the provider surfaced as a rejection."

// APIHealthResult is apilog --health's one-line verdict: every attempt group
// in a session's whole API log (never truncated the way APILog's row/
// settlement caps are -- there is nothing here to page through) reduced to
// the counts a batch study needs to decide "does this session's provider
// traffic deserve a closer look."
type APIHealthResult struct {
	SessionID string `json:"session_id"`

	// Attempts is the total provider-attempt count across the whole log.
	Attempts int `json:"attempts"`

	// RecordedEmpty is the count of successful attempts recorded as empty
	// (no text, no tool calls) -- see RecordedEmptyCaveat.
	RecordedEmpty       int    `json:"recorded_empty"`
	RecordedEmptyCaveat string `json:"recorded_empty_caveat"`

	// RetryStormGroups is the count of attempt groups with
	// apiHealthRetryStormThreshold or more recorded attempts, whether or
	// not the group ever settled.
	RetryStormGroups int `json:"retry_storm_groups"`
	// UnsettledGroups is the count of attempt groups with no
	// attempt_group_settlement record anywhere in the log. A partial-tail
	// EOF (an in-flight append) can inflate this by one for whichever group
	// was mid-write -- routine, not a defect; see APILog's SettlementState
	// handling of the same condition for the row-level analogue.
	UnsettledGroups int `json:"unsettled_groups"`

	// ModelFallbacks counts attempts with an Anthropic fallback block or model-family shift.
	ModelFallbacks int `json:"model_fallbacks"`

	// Refusals counts settled provider refusals; RefusalCategories buckets by category.
	Refusals          int            `json:"refusals"`
	RefusalCategories map[string]int `json:"refusal_categories,omitempty"`

	// ErrorsByClass buckets every non-success attempt into one of three
	// retry-disposition classes -- see classifyAPIErrorClass's doc comment
	// for the recorded-field mapping and its judgment calls. Always carries
	// all three keys ("quota", "permanent", "retryable"), zero or not, so a
	// consumer never has to guess whether an absent key means zero or
	// "not computed."
	ErrorsByClass map[string]int `json:"errors_by_class"`
	// ErrorsByClassQuotaCaveat documents ErrorsByClass["quota"]'s
	// confident-zero trap -- see apiHealthErrorsByClassQuotaCaveat.
	ErrorsByClassQuotaCaveat string `json:"errors_by_class_quota_caveat"`

	// APILogEnabled indicates whether API requests were logged for this session.
	// False when model turns were processed but the API log contains 0 attempts.
	APILogEnabled bool `json:"api_log_enabled"`

	// Unrecorded is true when the session processed model turns (turn_count > 0 or
	// assistant turns recorded in transcript) but API logging recorded 0 attempts.
	Unrecorded bool `json:"unrecorded"`

	// Status is "not_recorded" when Unrecorded is true, or "recorded" otherwise.
	Status string `json:"status,omitempty"`
}

// apiHealthGroup is one attempt group's running tally while APIHealth scans
// the log once, independent of the row/settlement retention caps APILog
// applies for interactive display.
type apiHealthGroup struct {
	attempts int
	settled  bool
}

// APIHealth computes APIHealthResult for one session: a single pass over the
// whole canonical API log, independent of APILog's row/settlement caps so a
// batch study's verdict never silently drops evidence from a long session.
func APIHealth(ctx context.Context, stateBase, selector string) (APIHealthResult, error) {
	paths, err := Locate(stateBase, selector)
	if err != nil {
		return APIHealthResult{}, err
	}
	return apiHealthForPaths(ctx, paths)
}

// apiHealthAccumulator builds APIHealthResult one decoded record at a time,
// so one scan can feed it alongside another accumulator.
type apiHealthAccumulator struct {
	res    APIHealthResult
	groups map[string]*apiHealthGroup
}

func newAPIHealthAccumulator(sessionID string) *apiHealthAccumulator {
	return &apiHealthAccumulator{
		res: APIHealthResult{
			SessionID:                sessionID,
			RecordedEmptyCaveat:      apiHealthRecordedEmptyCaveat,
			ErrorsByClassQuotaCaveat: apiHealthErrorsByClassQuotaCaveat,
			ErrorsByClass: map[string]int{
				apiErrorClassQuota:     0,
				apiErrorClassPermanent: 0,
				apiErrorClassRetryable: 0,
			},
		},
		groups: map[string]*apiHealthGroup{},
	}
}

func (a *apiHealthAccumulator) groupFor(id string) *apiHealthGroup {
	g := a.groups[id]
	if g == nil {
		g = &apiHealthGroup{}
		a.groups[id] = g
	}
	return g
}

func (a *apiHealthAccumulator) add(record apilog.APILogRecord) {
	switch record := record.(type) {
	case apilog.APIAttemptRecord:
		a.res.Attempts++
		a.groupFor(record.AttemptGroupID).attempts++
		row := rowFromAttempt(record)
		if row.Empty {
			a.res.RecordedEmpty++
		}
		if row.Outcome != apilog.AttemptSuccess {
			a.res.ErrorsByClass[classifyAPIErrorClass(row.Outcome, row.StatusCode, row.ErrorClass)]++
		} else if record.Response != nil {
			recordAPIHealthRefusal(&a.res, record.Response)
		}
		if attemptHasModelFallback(record) {
			a.res.ModelFallbacks++
		}
	case apilog.APIAttemptGroupSettlement:
		a.groupFor(record.AttemptGroupID).settled = true
	}
}

func (a *apiHealthAccumulator) result(ctx context.Context, paths Paths) (APIHealthResult, error) {
	res := a.res
	for _, g := range a.groups {
		if g.attempts >= apiHealthRetryStormThreshold {
			res.RetryStormGroups++
		}
		if !g.settled {
			res.UnsettledGroups++
		}
	}
	if res.Attempts == 0 {
		if err := ctx.Err(); err != nil {
			return APIHealthResult{}, err
		}
		ranTurns := false
		if meta, err := schema.LoadSessionMeta(paths.BucketDir, paths.SessionID); err == nil && meta.TurnCount > 0 {
			ranTurns = true
		} else {
			doc, err := loadTranscriptContext(ctx, paths.TranscriptPath)
			if err != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return APIHealthResult{}, ctxErr
				}
				if !errors.Is(err, os.ErrNotExist) {
					return APIHealthResult{}, fmt.Errorf("read transcript %s: %w", paths.TranscriptPath, err)
				}
			} else {
				for _, entry := range doc.Entries {
					if entry.Turn.Kind == schema.TurnAssistant || entry.Turn.Kind == schema.TurnFailure || entry.Turn.Message.Role == llm.RoleAssistant {
						ranTurns = true
						break
					}
				}
			}
		}
		if ranTurns {
			res.APILogEnabled = false
			res.Unrecorded = true
			res.Status = "not_recorded"
		} else {
			res.APILogEnabled = true
			res.Status = "recorded"
		}
	} else {
		res.APILogEnabled = true
		res.Status = "recorded"
	}
	return res, nil
}

// apiHealthForPaths scans the API log of an already-resolved session. Like
// APILog it decodes metadata-only; the refusal and model-fallback classifiers
// decode the specific response bodies they need on demand.
func apiHealthForPaths(ctx context.Context, paths Paths) (APIHealthResult, error) {
	acc := newAPIHealthAccumulator(paths.SessionID)
	if _, err := apiLogScan(ctx, paths.APILogPath, apilog.DecodeMetadataOnly, acc.add); err != nil && !errors.Is(err, os.ErrNotExist) {
		return APIHealthResult{}, err
	}
	return acc.result(ctx, paths)
}

// apiLogAndHealth decodes one session's API log once and accumulates APILog's
// summary and APIHealth's counts from that same metadata-only pass. Provider
// bodies stay encoded except where a health classifier decodes one on demand.
func apiLogAndHealth(ctx context.Context, paths Paths, opts APILogOpts) (APILogResult, APIHealthResult, error) {
	logAcc := newAPILogAccumulator(paths.SessionID, opts)
	healthAcc := newAPIHealthAccumulator(paths.SessionID)
	partialTail, err := apiLogScan(ctx, paths.APILogPath, apilog.DecodeMetadataOnly, func(record apilog.APILogRecord) {
		logAcc.add(record)
		healthAcc.add(record)
	})
	if err != nil {
		return APILogResult{}, APIHealthResult{}, err
	}
	healthRes, err := healthAcc.result(ctx, paths)
	if err != nil {
		return APILogResult{}, APIHealthResult{}, err
	}
	return logAcc.result(partialTail), healthRes, nil
}

// classifyAPIErrorClass maps one attempt's *recorded* fields -- outcome,
// status_code, and error_class (despite the field name, this is
// llm.Kind(err).String(), the category axis, not llm.ErrorClass's
// retry-disposition axis -- see APIAttemptRecord.ErrorClass and
// llm/errorkind.go's doc comment) -- to one of three retry-disposition
// buckets. It mirrors llm.Classify's status-code/Kind table (llm/classify.go)
// over durable evidence instead of a live error value, and documents where
// that substitution is a judgment call rather than an exact reconstruction:
//
//   - quota: reached only via an explicit error_class=="quota_exceeded"
//     (llm.KindQuotaExceeded.String()). This function makes no inference of
//     its own -- it reads a verdict the transport layer already recorded
//     (explicitAPIAttemptErrorClass,
//     llm/providers/internal/transport/api_attempt.go) from the adapter's
//     typed *quotaExceededError, so the distinction between a spent allowance
//     and an ordinary rate limit survives into the log without apilog having
//     to persist the response body.
//
//     What that verdict is worth is the producer's business, and the producer
//     is not uniform: llm/errors.go builds *quotaExceededError from a parsed
//     usage-limit body on a 429 or 403, but on a 400/422 classifyByMessage
//     also builds one from a bare "quota"/"billing" substring in the error
//     message. So a quota count can include a message-derived classification.
//     That is the producer's judgment call to revisit; the doctor's contract
//     is to report the recorded class faithfully rather than to re-derive or
//     second-guess it, and in particular never to guess quota from text the
//     producer did not classify that way.
//
//     Logs written before the transport layer read the typed error recorded a
//     quota-exhausted 429 as error_class="rate_limit" and land in retryable
//     instead -- see apiHealthErrorsByClassQuotaCaveat.
//
//   - permanent: outcome==caller_cancellation (mirrors Classify's
//     context.Canceled/*AbortError branch), or status_code in
//     {400,401,403,404,413,422}, or -- when no status_code is recorded --
//     error_class in {invalid_request, authentication, access_denied,
//     not_found, context_length, content_filter}.
//
//   - retryable: status_code in {408,429,500,502,503,504}, or -- when no
//     status_code is recorded -- error_class in {timeout, rate_limit,
//     server}, or anything else. This default (not permanent) mirrors
//     Classify's own conservative fallback for an unclassified error.
func classifyAPIErrorClass(outcome apilog.AttemptOutcomeClass, statusCode *int, errorClass string) string {
	if errorClass == llm.KindQuotaExceeded.String() {
		return apiErrorClassQuota
	}
	if outcome == apilog.AttemptCallerCancel {
		return apiErrorClassPermanent
	}
	if statusCode != nil {
		switch *statusCode {
		case 400, 401, 403, 404, 413, 422:
			return apiErrorClassPermanent
		case 408, 429, 500, 502, 503, 504:
			return apiErrorClassRetryable
		}
	}
	switch errorClass {
	case llm.KindInvalidRequest.String(), llm.KindAuthentication.String(), llm.KindAccessDenied.String(),
		llm.KindNotFound.String(), llm.KindContextLength.String(), llm.KindContentFilter.String():
		return apiErrorClassPermanent
	case llm.KindTimeout.String(), llm.KindRateLimit.String(), llm.KindServer.String():
		return apiErrorClassRetryable
	}
	return apiErrorClassRetryable
}

// RenderAPIHealth renders an APIHealthResult as a one-line verdict a batch
// study scans across many sessions at once, plus a `*`-marked footnote reading
// ErrorsByClassQuotaCaveat -- the verdict line alone would let a reader mistake
// "quota=0" for "no quota errors occurred" rather than the narrower "no quota
// the provider surfaced as a rejection, in a log new enough to record it."
func RenderAPIHealth(r APIHealthResult) string {
	var b strings.Builder
	prefix := ""
	if (r.Unrecorded || r.Status == "not_recorded") && r.Attempts == 0 {
		prefix = "api_log=not_recorded "
	}
	fmt.Fprintf(&b, "session %s: %sattempts=%d recorded_empty=%d retry_storm_groups=%d unsettled_groups=%d model_fallbacks=%d refusals=%d",
		r.SessionID, prefix, r.Attempts, r.RecordedEmpty, r.RetryStormGroups, r.UnsettledGroups, r.ModelFallbacks, r.Refusals)
	if len(r.RefusalCategories) > 0 {
		parts := make([]string, 0, len(r.RefusalCategories))
		for _, cat := range slices.Sorted(maps.Keys(r.RefusalCategories)) {
			parts = append(parts, fmt.Sprintf("%s=%d", runetrim.OneLine(cat), r.RefusalCategories[cat]))
		}
		fmt.Fprintf(&b, "(%s)", strings.Join(parts, ","))
	}
	fmt.Fprintf(&b, " errors_by_class(quota=%d* permanent=%d retryable=%d)\n* %s\n",
		r.ErrorsByClass[apiErrorClassQuota], r.ErrorsByClass[apiErrorClassPermanent], r.ErrorsByClass[apiErrorClassRetryable], r.ErrorsByClassQuotaCaveat)
	return b.String()
}

func attemptHasModelFallback(record apilog.APIAttemptRecord) bool {
	if record.Response == nil {
		return false
	}
	if (record.Request.Protocol == registry.ProtocolAnthropic || record.Request.EndpointFamily == "anthropic_messages") &&
		(record.Response.Body.Encoding != apilog.BodyUTF8 || strings.Contains(record.Response.Body.Data, "fallback")) {
		if body, err := apilog.DecodeBody(record.Response.Body); err == nil && anthropic.HasRecordedFallback(body) {
			return true
		}
	}
	if !registry.ModelFamilyShifted(cmp.Or(strings.TrimSpace(record.RequestModel), strings.TrimSpace(record.Request.Model)), record.Response.Model) {
		return false
	}
	var wire struct{ Model string }
	if body, err := apilog.DecodeBody(record.Request.Body); err == nil && json.Unmarshal(body, &wire) == nil && wire.Model != "" {
		return registry.ModelFamilyShifted(wire.Model, record.Response.Model)
	}
	return true
}

func recordAPIHealthRefusal(res *APIHealthResult, resp *apilog.APIAttemptResponse) {
	refusalFinish := resp.FinishReason == llm.FinishReasonContentFilter || resp.FinishReason == llm.WarningCodeRefusal
	if !refusalFinish && resp.Body.Encoding != apilog.BodyBase64 && !strings.Contains(resp.Body.Data, `"refusal"`) {
		return
	}
	rawCategory, refused := "", false
	if body, err := apilog.DecodeBody(resp.Body); err == nil {
		rawCategory, refused = anthropic.ParseRefusalBody(body)
	}
	if !refused && !refusalFinish {
		return
	}
	res.Refusals++
	cat := runetrim.Cut(strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && !unicode.IsSpace(r) {
			return -1
		}
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, rawCategory)), 64)
	if cat == "" {
		return
	}
	if res.RefusalCategories == nil {
		res.RefusalCategories = map[string]int{}
	}
	if _, exists := res.RefusalCategories[cat]; !exists && len(res.RefusalCategories) >= doctorAPILogMaxRefusalCategories-1 {
		cat = doctorAPILogOtherEndpointFamily
	}
	res.RefusalCategories[cat]++
}

// doctorAPILogValidationMaxProblems bounds retained validation problems, like
// doctorAPILogMaxCalls/doctorAPILogMaxSettlements bound APILog's rows. Unlike
// those (which retain the latest activity for live debugging), validation
// retains the FIRST N problems: for a corruption scan the earliest trouble is
// the most diagnostic, and everything after it may just be cascade.
const doctorAPILogValidationMaxProblems = 100

// APILogValidationIssue is one complete or interior record that Next rejected
// during whole-history validation: corrupt bytes, a malformed shape, an
// oversized record, or an unsupported record kind. Offset and Line pinpoint
// it in the file; Message is the decoder's own error text verbatim (it
// already carries the offset/line plus the specific defect, so this avoids
// re-deriving or hand-parsing a second description of the same failure).
type APILogValidationIssue struct {
	Offset  int64  `json:"offset"`
	Line    int    `json:"line"`
	Message string `json:"message"`
}

// APILogPartialTail reports a final record fragment that hit EOF before a
// terminating newline. It is not a defect: an in-flight append can leave
// exactly this shape. Its presence means whole-history validation could not
// reach a clean EOF -- it does not, by itself, mean anything is wrong, and it
// is never counted as a Problem.
type APILogPartialTail struct {
	Offset int64 `json:"offset"`
	Line   int   `json:"line"`
}

// APILogValidationResult is the whole-history structural-integrity outcome:
// every complete record from offset zero through clean EOF (or a trailing
// partial fragment) was strictly decoded with apilog.Decoder.
type APILogValidationResult struct {
	SessionID         string                  `json:"session_id"`
	APILogPath        string                  `json:"api_log_path"`
	FileSize          int64                   `json:"file_size"`
	RecordsOK         int                     `json:"records_ok"`
	Problems          []APILogValidationIssue `json:"problems"`
	ProblemCount      int                     `json:"problem_count"`
	ProblemsTruncated bool                    `json:"problems_truncated"`
	PartialTail       *APILogPartialTail      `json:"partial_tail,omitempty"`
	// Clean is true iff ProblemCount is zero. A bare partial tail does not
	// clear it: that is routine (an in-flight append), not corruption -- see
	// APILogPartialTail.
	Clean bool `json:"clean"`
}

// ValidateAPILog strictly decodes every complete record in a session's
// canonical API log from offset zero through clean EOF, reusing
// apilog.Decoder as the sole decode authority -- no second decoder. Unlike
// APILog (which stops at the first decode error), this scan never stops
// early: it keeps decoding past a corrupt/malformed/oversized/unsupported
// record and reports every one it finds, each with its byte offset, instead
// of surfacing only the first. This is explicit operator diagnostics, so the
// scan is allowed to be proportional to file size; it is never run at logger
// open (see llm/apilog.ScanRecovery for the bounded open-time recovery scan
// this deliberately does not replace).
func ValidateAPILog(stateBase, selector string) (APILogValidationResult, error) {
	paths, err := Locate(stateBase, selector)
	if err != nil {
		return APILogValidationResult{}, err
	}
	f, err := os.Open(paths.APILogPath)
	if err != nil {
		return APILogValidationResult{}, fmt.Errorf("open API log %s: %w", paths.APILogPath, err)
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return APILogValidationResult{}, fmt.Errorf("stat API log %s: %w", paths.APILogPath, err)
	}

	res := APILogValidationResult{
		SessionID:  paths.SessionID,
		APILogPath: paths.APILogPath,
		FileSize:   info.Size(),
	}
	decoder := apilog.NewDecoder(f, doctorAPILogMaxLineBytes)
	for {
		_, decodeErr := decoder.Next()
		if errors.Is(decodeErr, io.EOF) {
			break
		}
		if errors.Is(decodeErr, apilog.ErrPartialTail) {
			res.PartialTail = &APILogPartialTail{Offset: decoder.RecordOffset(), Line: decoder.RecordLine()}
			break
		}
		if decodeErr != nil {
			res.ProblemCount++
			if len(res.Problems) < doctorAPILogValidationMaxProblems {
				res.Problems = append(res.Problems, APILogValidationIssue{
					Offset:  decoder.RecordOffset(),
					Line:    decoder.RecordLine(),
					Message: decodeErr.Error(),
				})
			}
			continue
		}
		res.RecordsOK++
	}
	res.ProblemsTruncated = res.ProblemCount > len(res.Problems)
	res.Clean = res.ProblemCount == 0
	return res, nil
}

// RenderAPILogValidation renders a whole-history validation result as fixed
// human text: a summary line, a problems table (offset/line/message) when any
// were found, a truncation footer when the retained list was capped, a
// partial-tail note when the file ended mid-record, and a final clean/dirty
// line.
func RenderAPILogValidation(r APILogValidationResult) string {
	var b strings.Builder
	fmt.Fprintf(&b, "session %s\n", r.SessionID)
	fmt.Fprintf(&b, "api log %s\n", r.APILogPath)
	fmt.Fprintf(&b, "file_size=%d records_ok=%d problems=%d\n", r.FileSize, r.RecordsOK, r.ProblemCount)
	if len(r.Problems) == 0 {
		fmt.Fprintln(&b, "(no structural problems)")
	} else {
		fmt.Fprintf(&b, "%-12s %-6s %s\n", "offset", "line", "message")
		for _, p := range r.Problems {
			fmt.Fprintf(&b, "%-12d %-6d %s\n", p.Offset, p.Line, p.Message)
		}
	}
	if r.ProblemsTruncated {
		fmt.Fprintf(&b, "problems=%d/%d (earliest; truncated)\n", len(r.Problems), r.ProblemCount)
	}
	if r.PartialTail != nil {
		fmt.Fprintf(&b, "partial tail at offset %d (line %d): incomplete final fragment, unknown finality -- not counted as a problem\n",
			r.PartialTail.Offset, r.PartialTail.Line)
	}
	if r.Clean {
		fmt.Fprintln(&b, "clean: every complete record decoded through EOF")
	} else {
		fmt.Fprintln(&b, "not clean: see problems above")
	}
	return b.String()
}

type optionalIntSum struct {
	total int
	seen  bool
}

func (s *optionalIntSum) add(value *int) {
	if value == nil {
		return
	}
	s.total += *value
	s.seen = true
}

func (s optionalIntSum) result() *int {
	if !s.seen {
		return nil
	}
	value := s.total
	return &value
}

type apiCallRetention struct {
	records []APICallRow
	total   int
	next    int
}

func (r *apiCallRetention) add(row APICallRow) {
	r.total++
	if len(r.records) < doctorAPILogMaxCalls {
		r.records = append(r.records, row)
		return
	}
	r.records[r.next] = row
	r.next = (r.next + 1) % doctorAPILogMaxCalls
}

func (r *apiCallRetention) settle(settlement apilog.APIAttemptGroupSettlement) {
	for i := range r.records {
		row := &r.records[i]
		if row.AttemptGroupID != settlement.AttemptGroupID {
			continue
		}
		count := settlement.FinalAttemptCount
		row.FinalAttemptCount = &count
		row.Final = row.AttemptID == settlement.FinalAttemptID
		row.SettlementState = SettlementSettled
		row.ForensicIncomplete = settlement.ForensicIncomplete
	}
}

func (r *apiCallRetention) result(partialTail bool) ([]APICallRow, int, bool) {
	records := append([]APICallRow(nil), r.records...)
	if len(records) == doctorAPILogMaxCalls && r.next > 0 {
		ordered := make([]APICallRow, 0, doctorAPILogMaxCalls)
		ordered = append(ordered, records[r.next:]...)
		ordered = append(ordered, records[:r.next]...)
		records = ordered
	}
	for i := range records {
		if records[i].SettlementState != "" {
			continue
		}
		if partialTail {
			records[i].SettlementState = SettlementUnknownOutsideRange
		} else {
			records[i].SettlementState = SettlementUnsettled
		}
	}
	return records, r.total, r.total > len(records)
}

type apiGroupSettlementRetention struct {
	records []APIGroupSettlementRow
	total   int
	next    int
}

func (r *apiGroupSettlementRetention) add(settlement apilog.APIAttemptGroupSettlement) {
	row := APIGroupSettlementRow{
		AttemptGroupID:     settlement.AttemptGroupID,
		FinalAttemptID:     settlement.FinalAttemptID,
		FinalAttemptCount:  settlement.FinalAttemptCount,
		Outcome:            settlement.Outcome,
		ForensicIncomplete: settlement.ForensicIncomplete,
		SettledAt:          settlement.SettledAt,
	}
	r.total++
	if len(r.records) < doctorAPILogMaxSettlements {
		r.records = append(r.records, row)
		return
	}
	r.records[r.next] = row
	r.next = (r.next + 1) % doctorAPILogMaxSettlements
}

func (r *apiGroupSettlementRetention) result() APIGroupSettlements {
	records := append([]APIGroupSettlementRow(nil), r.records...)
	if len(records) == doctorAPILogMaxSettlements && r.next > 0 {
		ordered := make([]APIGroupSettlementRow, 0, doctorAPILogMaxSettlements)
		ordered = append(ordered, records[r.next:]...)
		ordered = append(ordered, records[:r.next]...)
		records = ordered
	}
	return APIGroupSettlements{
		Records:   records,
		Total:     r.total,
		Truncated: r.total > len(records),
	}
}

func recordContinuationHistoryMode(totals *APILogTotals, endpointFamily string, mode llm.HistoryMode) {
	endpointFamily = strings.TrimSpace(endpointFamily)
	if endpointFamily == "" {
		return
	}
	counts := totals.ContinuationByEndpointFamily
	if counts == nil {
		counts = map[string]ContinuationHistoryModeCounts{}
		totals.ContinuationByEndpointFamily = counts
	}
	if _, exists := counts[endpointFamily]; !exists && len(counts) >= doctorAPILogMaxEndpointFamilies-1 {
		endpointFamily = doctorAPILogOtherEndpointFamily
	}
	next := counts[endpointFamily]
	switch mode {
	case llm.HistoryModeResponsesDelta:
		next.ResponsesDelta++
	case llm.HistoryModeFullHistory:
		next.FullHistory++
	case llm.HistoryModeFullHistoryFallback:
		next.FullHistoryFallback++
	default:
		return
	}
	counts[endpointFamily] = next
}

func rowFromAttempt(attempt apilog.APIAttemptRecord) APICallRow {
	row := APICallRow{
		AttemptID:        attempt.AttemptID,
		AttemptGroupID:   attempt.AttemptGroupID,
		AttemptIndex:     attempt.AttemptIndex,
		ProviderInstance: attempt.ProviderInstance,
		Model:            attempt.RequestModel,
		LatencyMs:        attempt.LatencyMS,
		Outcome:          attempt.Outcome,
		ErrorClass:       attempt.ErrorClass,
	}
	if attempt.Response != nil {
		row.StatusCode = attempt.Response.StatusCode
		row.FinishReason = attempt.Response.FinishReason
		row.TextLength = attempt.Response.TextLength
		row.ToolCalls = attempt.Response.ToolCallCount
		row.InputTokens = attempt.Response.Usage.InputTokens
		row.OutputTokens = attempt.Response.Usage.OutputTokens
		row.CacheRead = attempt.Response.Usage.CacheReadTokens
		row.CacheWrite = attempt.Response.Usage.CacheWriteTokens
		row.CacheWrite1h = attempt.Response.Usage.CacheWrite1hTokens
		row.Empty = attempt.Outcome == apilog.AttemptSuccess &&
			row.TextLength != nil && *row.TextLength == 0 &&
			row.ToolCalls != nil && *row.ToolCalls == 0
	}
	// llm.Usage.InputTokens is already normalized to uncached input by the
	// provider adapter. CacheRead is reported separately and must not be
	// subtracted a second time.
	row.UncachedInput = row.InputTokens
	return row
}

// recomputeExtractors maps an EndpointFamily to the protocol-package
// function that re-extracts a settled llm.Response from a stored body of
// that family's own wire shape, each reusing that family's real live
// decoder rather than a second hand-rolled one:
//   - openai_public / openai_codex: the Responses API, whichever transport
//     recorded it.
//   - openai_chat_completions: the Chat Completions API, JSON or stream.
//   - openai_compatible_chat_completions: the same wire shape under the
//     family name a log written before the registry carries. No new record
//     uses it; reading old ones is what --recompute is for.
//
// Other protocols' bodies are a different wire shape entirely and are left
// alone.
var recomputeExtractors = map[string]func(body []byte, requestedModel string) (llm.Response, error){
	"openai_public":                      responses.ExtractRecordedResponse,
	"openai_codex":                       responses.ExtractRecordedResponse,
	"openai_chat_completions":            chatcompletions.ExtractRecordedResponse,
	"openai_compatible_chat_completions": chatcompletions.ExtractRecordedResponse,
	"google_interactions":                google.ExtractRecordedResponse,
	"google_interactions_stream":         google.ExtractRecordedResponse,
}

// recomputeRow re-extracts TextLength/ToolCalls from record's stored
// response body for a row whose recorded counts are both zero, setting
// row.RecomputedTextLength/RecomputedToolCalls when it succeeds. It reports
// whether recomputation found nonzero text or tool calls, for the caller's
// recomputed_nonempty tally; it leaves the row's recorded fields untouched
// either way -- "recorded" and "recomputed" are reported side by side; see
// APICallRow.
func recomputeRow(row *APICallRow, record apilog.APIAttemptRecord) bool {
	if record.Response == nil {
		return false
	}
	if row.TextLength == nil || *row.TextLength != 0 || row.ToolCalls == nil || *row.ToolCalls != 0 {
		return false
	}
	extract, ok := recomputeExtractors[record.Request.EndpointFamily]
	if !ok {
		return false
	}
	body, err := apilog.DecodeBody(record.Response.Body)
	if err != nil || len(body) == 0 {
		return false
	}
	resp, err := extract(body, record.RequestModel)
	if err != nil {
		return false
	}
	textLen := len(resp.Text())
	toolCalls := len(resp.ToolCalls())
	row.RecomputedTextLength = &textLen
	row.RecomputedToolCalls = &toolCalls
	return textLen > 0 || toolCalls > 0
}

func rowMatchesFilter(row APICallRow, opts APILogOpts, threshold int) bool {
	if opts.EmptyOnly && !row.Empty {
		return false
	}
	if opts.ErrorsOnly && row.Outcome == apilog.AttemptSuccess {
		return false
	}
	if opts.CacheSpikes && (row.UncachedInput == nil || *row.UncachedInput < threshold) {
		return false
	}
	return true
}

func RenderAPILog(r APILogResult, opts APILogOpts) string {
	var b strings.Builder
	t := r.Totals
	fmt.Fprintf(&b, "session %s\n", r.SessionID)
	fmt.Fprintf(&b, "calls=%d empties=%d errors=%d  tokens in=%s out=%s cache_read=%s total=%s  avg_latency=%dms\n",
		t.Calls, t.Empties, t.Errors, optionalIntString(t.InputTokens), optionalIntString(t.OutputTokens),
		optionalIntString(t.CacheReadTokens), optionalIntString(t.TotalTokens), t.AvgLatencyMs)
	if opts.Recompute {
		fmt.Fprintf(&b, "recomputed_nonempty=%d\n", t.RecomputedNonEmpty)
	}
	if opts.SummaryOnly {
		return b.String()
	}
	if len(r.Calls) == 0 {
		fmt.Fprintln(&b, "(no calls match)")
	} else {
		header := "%-26s %-26s %-8s %-18s %-18s %-25s %6s %-24s %-7s %-24s %-19s %-19s %8s %8s %8s %9s %6s %-5s"
		row := "%-26s %-26s %-8d %-18s %-18s %-25s %6s %-24s %-7t %-24s %-19s %-19t %7dms %8s %8s %9s %6s %-5s"
		if opts.Recompute {
			header += " %-15s %-16s"
			row += " %-15s %-16s"
		}
		headerArgs := []any{
			"attempt_id", "attempt_group_id", "index", "provider", "model", "outcome", "status", "error_class", "empty", "settlement", "final_attempt_count", "forensic_incomplete", "latency", "in_tok", "out_tok", "uncached", "txt", "tools",
		}
		if opts.Recompute {
			headerArgs = append(headerArgs, "recomputed_txt", "recomputed_tools")
		}
		fmt.Fprintf(&b, header+"\n", headerArgs...)
		for _, c := range r.Calls {
			settlement := c.SettlementState
			if c.Final {
				settlement += " final"
			}
			finalAttemptCount := "-"
			if c.FinalAttemptCount != nil {
				finalAttemptCount = strconv.Itoa(*c.FinalAttemptCount)
			}
			status := optionalIntString(c.StatusCode)
			errorClass := c.ErrorClass
			if errorClass == "" {
				errorClass = "-"
			}
			rowArgs := []any{
				Truncate(c.AttemptID, 26), Truncate(c.AttemptGroupID, 26), c.AttemptIndex, Truncate(c.ProviderInstance, 18),
				Truncate(c.Model, 18), c.Outcome, status, Truncate(errorClass, 24), c.Empty, Truncate(settlement, 24), finalAttemptCount,
				c.ForensicIncomplete, c.LatencyMs, optionalIntString(c.InputTokens), optionalIntString(c.OutputTokens),
				optionalIntString(c.UncachedInput), optionalIntString(c.TextLength), optionalIntString(c.ToolCalls),
			}
			if opts.Recompute {
				rowArgs = append(rowArgs, optionalIntString(c.RecomputedTextLength), optionalIntString(c.RecomputedToolCalls))
			}
			fmt.Fprintf(&b, row+"\n", rowArgs...)
		}
	}
	fmt.Fprintf(&b, "call_rows=%d/%d", len(r.Calls), r.MatchingCalls)
	if r.CallsTruncated {
		fmt.Fprint(&b, " (latest; truncated)")
	}
	fmt.Fprintln(&b)
	fmt.Fprintf(&b, "settlements=%d/%d", len(r.Settlements.Records), r.Settlements.Total)
	if r.Settlements.Truncated {
		fmt.Fprint(&b, " (latest; truncated)")
	}
	fmt.Fprintln(&b)
	if len(r.Settlements.Records) == 0 {
		fmt.Fprintln(&b, "(no settlements)")
		return b.String()
	}
	fmt.Fprintf(&b, "%-26s %-26s %-19s %-25s %-19s %s\n",
		"attempt_group_id", "final_attempt_id", "final_attempt_count", "outcome", "forensic_incomplete", "settled_at")
	for _, settlement := range r.Settlements.Records {
		finalAttemptID := settlement.FinalAttemptID
		if finalAttemptID == "" {
			finalAttemptID = "-"
		}
		fmt.Fprintf(&b, "%-26s %-26s %-19d %-25s %-19t %s\n",
			Truncate(settlement.AttemptGroupID, 26), Truncate(finalAttemptID, 26), settlement.FinalAttemptCount,
			settlement.Outcome, settlement.ForensicIncomplete, settlement.SettledAt.Format(time.RFC3339Nano))
	}
	return b.String()
}

func optionalIntString(value *int) string {
	if value == nil {
		return "-"
	}
	return strconv.Itoa(*value)
}
