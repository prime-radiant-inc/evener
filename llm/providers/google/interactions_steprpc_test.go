package google

import (
	"encoding/json"
	"errors"
	"strconv"
	"testing"

	"primeradiant.com/evener/llm"
)

// grpcStepStatus builds a step error map whose code has the json.Number type
// that the adapters' UseNumber decode produces on the wire.
func grpcStepStatus(code int, message string) map[string]any {
	return map[string]any{"code": json.Number(strconv.Itoa(code)), "message": message}
}

// withStepDetails attaches a details array to a step error map.
func withStepDetails(status map[string]any, details []any) map[string]any {
	status["details"] = details
	return status
}

// withNestedStepError attaches an already-normalized error envelope.
func withNestedStepError(status map[string]any, nested map[string]any) map[string]any {
	status["error"] = nested
	return status
}

// stepRPCErrorInteraction builds an interaction whose single empty
// model_output step carries a gRPC status object, then returns the error
// fromInteraction settles for it.
func stepRPCErrorInteraction(t *testing.T, status string, stepError map[string]any) error {
	t.Helper()
	raw := interactionResponse("int_step_rpc", status, map[string]any{"type": "model_output", "error": stepError})
	_, settleErr := fromInteraction(raw, "gemini-4-neon", nil, "gemini-prod", "gemini-4-neon")
	return settleErr
}

func quotaFailureDetails(values ...string) []any {
	violations := make([]any, 0, len(values))
	for _, value := range values {
		violations = append(violations, map[string]any{"quotaValue": value})
	}
	return []any{map[string]any{
		"@type":      "type.googleapis.com/google.rpc.QuotaFailure",
		"violations": violations,
	}}
}

// assertStepRPCErrorClass checks the retry disposition of a settled step-RPC
// error and returns it as a typed llm.Error for callers that also check the
// HTTP status.
func assertStepRPCErrorClass(t *testing.T, err error, wantKind llm.ErrorKind, wantRetry bool) llm.Error {
	t.Helper()
	if err == nil {
		t.Fatal("expected a terminal error, got none")
	}
	var le llm.Error
	if !errors.As(err, &le) {
		t.Fatalf("settled error is not a typed llm.Error: %T %v", err, err)
	}
	if got := llm.Kind(err); got != wantKind {
		t.Fatalf("Kind = %v, want %v: %v", got, wantKind, err)
	}
	if got := le.Retryable(); got != wantRetry {
		t.Fatalf("Retryable = %v, want %v: %v", got, wantRetry, err)
	}
	wantClass := llm.ErrorClassPermanent
	if wantRetry {
		wantClass = llm.ErrorClassRetryable
	}
	if got := llm.Classify(err); got != wantClass {
		t.Fatalf("Classify = %v, want %v: %v", got, wantClass, err)
	}
	if _, ok := llm.UsageLimitResetAt(err); ok {
		t.Fatalf("UsageLimitResetAt = true, want no reset instant: %v", err)
	}
	return le
}

func TestStepRPCStatus_ResourceExhaustedQuota(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		stepError map[string]any
		wantKind  llm.ErrorKind
		wantRetry bool
	}{
		{
			name: "zero quota structural detail is an exhausted allowance",
			stepError: withStepDetails(
				grpcStepStatus(8, "Resource has been exhausted (e.g. check quota)."),
				quotaFailureDetails("0"),
			),
			wantKind:  llm.KindQuotaExceeded,
			wantRetry: false,
		},
		{
			name: "nonzero quota detail stays retryable",
			stepError: withStepDetails(
				grpcStepStatus(8, "Resource has been exhausted (e.g. check quota)."),
				quotaFailureDetails("60"),
			),
			wantKind:  llm.KindRateLimit,
			wantRetry: true,
		},
		{
			name:      "no details stays retryable",
			stepError: grpcStepStatus(8, "Resource has been exhausted (e.g. check quota)."),
			wantKind:  llm.KindRateLimit,
			wantRetry: true,
		},
		{
			name:      "spent quota prose is an exhausted allowance",
			stepError: grpcStepStatus(8, "You exceeded your current quota, please check your plan and billing details."),
			wantKind:  llm.KindQuotaExceeded,
			wantRetry: false,
		},
		{
			name:      "zero limit prose is an exhausted allowance",
			stepError: grpcStepStatus(8, "Quota exceeded for quota metric 'generate content requests' and limit: 0"),
			wantKind:  llm.KindQuotaExceeded,
			wantRetry: false,
		},
		{
			name: "already wrapped error envelope keeps its quota detail",
			stepError: withNestedStepError(
				grpcStepStatus(8, "Resource has been exhausted (e.g. check quota)."),
				map[string]any{"details": quotaFailureDetails("0")},
			),
			wantKind:  llm.KindQuotaExceeded,
			wantRetry: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := stepRPCErrorInteraction(t, "completed", tc.stepError)
			assertStepRPCErrorClass(t, err, tc.wantKind, tc.wantRetry)
		})
	}
}

func TestStepRPCStatus_TerminalStepFailurePreservesQuotaClassification(t *testing.T) {
	t.Parallel()

	err := stepRPCErrorInteraction(t, "budget_exceeded", withStepDetails(
		grpcStepStatus(8, "Resource has been exhausted (e.g. check quota)."),
		quotaFailureDetails("0"),
	))
	if !errors.Is(err, ErrTerminalStatusStepFailure) {
		t.Fatalf("err = %T %v, want ErrTerminalStatusStepFailure", err, err)
	}
	assertStepRPCErrorClass(t, err, llm.KindQuotaExceeded, false)
}

func TestStepRPCStatus_NonQuotaCodesRetainHTTPClassification(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		code       int
		wantStatus int
		wantKind   llm.ErrorKind
		wantRetry  bool
	}{
		{"invalid argument", 3, 400, llm.KindInvalidRequest, false},
		{"deadline exceeded", 4, 408, llm.KindTimeout, true},
		{"not found", 5, 404, llm.KindNotFound, false},
		{"permission denied", 7, 403, llm.KindAccessDenied, false},
		{"internal", 13, 503, llm.KindServer, true},
		{"unavailable", 14, 503, llm.KindServer, true},
		{"unknown code", 99, 500, llm.KindServer, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := stepRPCErrorInteraction(t, "completed", grpcStepStatus(tc.code, "provider failure"))
			le := assertStepRPCErrorClass(t, err, tc.wantKind, tc.wantRetry)
			if got := le.StatusCode(); got != tc.wantStatus {
				t.Fatalf("StatusCode = %d, want %d: %v", got, tc.wantStatus, err)
			}
		})
	}
}
