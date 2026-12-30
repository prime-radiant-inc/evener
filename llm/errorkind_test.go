package llm_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"primeradiant.com/evener/llm"
)

// statusErrorCase is one HTTP status or message classification shared by the
// Kind and DeclaredKind tables: both axes must agree on every row.
type statusErrorCase struct {
	name    string
	status  int
	message string
	raw     map[string]any
	want    llm.ErrorKind
}

// statusErrorCases covers every ErrorFromHTTPStatus branch that yields a
// distinct concrete error type, including the two body-driven
// reclassifications (429 and 403 usage limits) that the status alone misses.
var statusErrorCases = []statusErrorCase{
	{name: "400", status: 400, want: llm.KindInvalidRequest},
	{name: "422", status: 422, want: llm.KindInvalidRequest},
	{name: "401", status: 401, want: llm.KindAuthentication},
	{name: "402", status: http.StatusPaymentRequired, want: llm.KindQuotaExceeded},
	{name: "403", status: 403, want: llm.KindAccessDenied},
	{name: "404", status: 404, want: llm.KindNotFound},
	{name: "408", status: 408, want: llm.KindTimeout},
	{name: "413", status: 413, want: llm.KindContextLength},
	{name: "429", status: 429, want: llm.KindRateLimit},
	{name: "500", status: 500, want: llm.KindServer},
	{name: "503", status: 503, want: llm.KindServer},
	{name: "unmapped status", status: 418, want: llm.KindUnknown},
	{name: "message content filter", status: 400, message: "content filter triggered", want: llm.KindContentFilter},
	{name: "message context length", status: 400, message: "context length exceeded", want: llm.KindContextLength},
	{name: "message quota", status: 400, message: "quota exceeded", want: llm.KindQuotaExceeded},
	// Message text never reclassifies a 429; only a usage-limit error code
	// in the response body does (see TestUsageLimit429IsQuotaExceededAndNotRetryable).
	{name: "429 quota message", status: 429, message: "quota exceeded", want: llm.KindRateLimit},
	{
		name:   "429 usage limit body",
		status: http.StatusTooManyRequests,
		raw:    usageLimitRawBody(),
		want:   llm.KindQuotaExceeded,
	},
	{
		name:   "403 usage limit body",
		status: http.StatusForbidden,
		raw:    usageLimitRawBody(),
		want:   llm.KindQuotaExceeded,
	},
}

// TestKindStatusMapping pins the category each constructed HTTP error reports,
// and that wrapping is transparent. The unexported concrete types sit behind
// this contract.
func TestKindStatusMapping(t *testing.T) {
	t.Parallel()
	for _, tc := range statusErrorCases {
		t.Run(tc.name, func(t *testing.T) {
			err := llm.ErrorFromHTTPStatus("openai", tc.status, tc.message, tc.raw, nil)
			if got := llm.Kind(err); got != tc.want {
				t.Errorf("Kind(status=%d msg=%q) = %v, want %v", tc.status, tc.message, got, tc.want)
			}
			// Wrapping must be transparent (consumers wrap with %w).
			if got := llm.Kind(fmt.Errorf("provider error: %w", err)); got != tc.want {
				t.Errorf("Kind(wrapped status=%d) = %v, want %v", tc.status, got, tc.want)
			}
		})
	}
}

// TestDeclaredKindStatusMapping checks DeclaredKind's per-type methods against
// Kind's type switch. The two mappings are written separately -- Kind walks
// the chain, DeclaredKind asks the value in hand -- so they can disagree, and
// this is what catches it when they do.
func TestDeclaredKindStatusMapping(t *testing.T) {
	t.Parallel()
	for _, tc := range statusErrorCases {
		t.Run(tc.name, func(t *testing.T) {
			err := llm.ErrorFromHTTPStatus("openai", tc.status, tc.message, tc.raw, nil)
			if got := llm.Kind(err); got != tc.want {
				t.Fatalf("Kind = %v, want %v (fixture is wrong, fix it before reading the next assertion)", got, tc.want)
			}
			if got := llm.DeclaredKind(err); got != tc.want {
				t.Errorf("DeclaredKind = %v, want %v -- DeclaredKind's method set has drifted from Kind's switch", got, tc.want)
			}
		})
	}
}

// Every kind has its own name for logs; a kind added without one would fall
// through to the unknown name.
func TestErrorKindStringNamesEveryKindDistinctly(t *testing.T) {
	t.Parallel()
	seen := map[string]llm.ErrorKind{}
	for k := llm.KindUnknown; k <= llm.KindServer; k++ {
		name := k.String()
		if other, dup := seen[name]; dup {
			t.Errorf("kinds %d and %d share the name %q", other, k, name)
		}
		seen[name] = k
	}
	if got, want := (llm.KindServer + 1).String(), llm.KindUnknown.String(); got != want {
		t.Errorf("an out-of-range kind is named %q, want the unknown name %q", got, want)
	}
}

// TestProviderFailureSummary pins the sanitized failure summary's behavior:
// it is built from the structured kind and HTTP status, never from
// provider-supplied text, and the sign-in sentinel renders its own arm rather
// than the bare-kind fallback. The exact wording is copy a person reads —
// reviewed in diffs, not pinned here.
func TestProviderFailureSummary(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		// leaks is text this test embedded in the error; a sanitized summary
		// must never repeat it.
		leaks []string
		// bareKind: with no HTTP status to render, the documented fallback is
		// the error's structured kind token alone.
		bareKind bool
		// status: an HTTP failure's summary must carry the status code and
		// the kind token.
		status int
		// overridesKind: the sentinel renders its own arm rather than the
		// bare-kind fallback.
		overridesKind bool
	}{
		{"nil error", nil, nil, true, 0, false},
		{"foreign error", errors.New("totally unrelated"), []string{"totally unrelated"}, true, 0, false},
		{"sign-in sentinel", &llm.ConfigurationError{Message: "please sign in again", Cause: llm.ErrSignInRequired}, []string{"please sign in again"}, false, 0, true},
		{"HTTP failure", llm.ErrorFromHTTPStatus("openai", 401, "credential fragment in the body text", nil, nil), []string{"credential fragment in the body text"}, false, 401, false},
		{"non-HTTP failure", llm.NewRequestTimeoutError("openai", "deadline exceeded", nil), []string{"deadline exceeded"}, true, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := llm.ProviderFailureSummary(tc.err)
			kind := llm.Kind(tc.err).String()
			for _, leak := range tc.leaks {
				if strings.Contains(got, leak) {
					t.Fatalf("ProviderFailureSummary leaked provider-supplied text %q: %q", leak, got)
				}
			}
			switch {
			case tc.bareKind:
				if got != kind {
					t.Fatalf("ProviderFailureSummary = %q, want the structured kind token %q", got, kind)
				}
			case tc.status != 0:
				if !strings.Contains(got, strconv.Itoa(tc.status)) || !strings.Contains(got, kind) {
					t.Fatalf("ProviderFailureSummary = %q, want the status %d and the kind token %q", got, tc.status, kind)
				}
				if got == kind {
					t.Fatalf("ProviderFailureSummary = %q dropped the HTTP status", got)
				}
			default:
				if got == kind {
					t.Fatalf("ProviderFailureSummary = %q fell back to the kind token; the sign-in sentinel must render its own arm", got)
				}
			}
		})
	}
}

func usageLimitRawBody() map[string]any {
	return map[string]any{
		"error": map[string]any{
			"code":    "usage_limit_reached",
			"message": "The usage limit has been reached",
		},
	}
}

// TestKindAndDeclaredKindNonStatus pins the constructors that do not go
// through ErrorFromHTTPStatus, the safe defaults, and the one deliberate
// difference from Kind: DeclaredKind does not unwrap. DeclaredKind stops at
// the value in hand so it can be called on an error of unverified provenance
// without running caller-supplied Unwrap/Is/As code.
func TestKindAndDeclaredKindNonStatus(t *testing.T) {
	t.Parallel()
	inner := llm.ErrorFromHTTPStatus("openai", http.StatusTooManyRequests, "", usageLimitRawBody(), nil)
	cases := []struct {
		name             string
		err              error
		wantKind         llm.ErrorKind
		wantDeclaredKind llm.ErrorKind
	}{
		{
			name:             "non-HTTP timeout",
			err:              llm.NewRequestTimeoutError("openai", "deadline exceeded", context.DeadlineExceeded),
			wantKind:         llm.KindTimeout,
			wantDeclaredKind: llm.KindTimeout,
		},
		{
			name:             "request timeout without cause",
			err:              llm.NewRequestTimeoutError("openai", "deadline exceeded", nil),
			wantKind:         llm.KindTimeout,
			wantDeclaredKind: llm.KindTimeout,
		},
		{
			name:             "unsupported endpoint",
			err:              llm.NewUnsupportedEndpointError("gateway", "model did not speak the protocol", nil),
			wantKind:         llm.KindNotFound,
			wantDeclaredKind: llm.KindNotFound,
		},
		{name: "nil error", err: nil, wantKind: llm.KindUnknown, wantDeclaredKind: llm.KindUnknown},
		{name: "foreign error", err: errors.New("plain"), wantKind: llm.KindUnknown, wantDeclaredKind: llm.KindUnknown},
		{
			name:             "other foreign error",
			err:              errors.New("some other failure"),
			wantKind:         llm.KindUnknown,
			wantDeclaredKind: llm.KindUnknown,
		},
		{
			name:             "wrapped usage limit",
			err:              fmt.Errorf("session namer: %w", inner),
			wantKind:         llm.KindQuotaExceeded,
			wantDeclaredKind: llm.KindUnknown,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := llm.Kind(tc.err); got != tc.wantKind {
				t.Errorf("Kind = %v, want %v", got, tc.wantKind)
			}
			if got := llm.DeclaredKind(tc.err); got != tc.wantDeclaredKind {
				t.Errorf("DeclaredKind = %v, want %v", got, tc.wantDeclaredKind)
			}
		})
	}
}
