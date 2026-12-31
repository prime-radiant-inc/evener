package delivery

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/llm"
)

// The label and cause share a bounded line, without terminal controls.
func TestWarningDataFromErrorCarriesItsCause(t *testing.T) {
	t.Parallel()
	const label = "@7f"
	prefix := strings.Repeat("€", warningCauseLimit/len("€"))
	for _, tc := range []struct {
		err  error
		want string
	}{
		{errors.New("A1"), label + ": A1"},
		{errors.Join(errors.New("A1"), errors.New("B2")), label + ": A1; B2"},
		{nil, label},
		{errors.New("  "), label},
		{errors.New("A1\rB2"), label + ": A1 B2"},
		{errors.New("A1\x1b[2K\x1b[1GB\b2\x7f"), label + ": A1[2K[1GB2"},
		{errors.New("A1\tB2"), label + ": A1 B2"},
		{errors.New(prefix + "€"), label + ": " + prefix},
	} {
		if got := WarningDataFromError("  "+label+" ", tc.err); got.Message != tc.want {
			t.Fatalf("cause %q: got %q, want %q", tc.err, got.Message, tc.want)
		}
	}
}

// A provider's error can echo the user's request, so the retry warnings that
// carry one stay bare: the label, with the classification in Title and Hint.
func TestBareWarningDataFromErrorKeepsTheLabel(t *testing.T) {
	t.Parallel()
	const label = "@7f"
	if got := BareWarningDataFromError("  "+label+" ", errors.New("#bd17")); got.Message != label {
		t.Fatalf("bare message = %q", got.Message)
	}
}

func TestS5Cov_EnrichDiagnosticData(t *testing.T) {
	t.Parallel()
	w := EnrichDiagnosticData(events.WarningData{Message: "rate limit hit"})
	if wd, ok := w.(events.WarningData); !ok || wd.Source == "" {
		t.Errorf("warning not enriched: %#v", w)
	}
	e := EnrichDiagnosticData(events.ErrorData{Error: "rendezvous lost"})
	if ed, ok := e.(events.ErrorData); !ok || ed.Source == "" {
		t.Errorf("error not enriched: %#v", e)
	}
	// Payloads that carry no diagnostic fields pass through unchanged.
	if _, ok := EnrichDiagnosticData(events.ContextCompactionData{}).(events.ContextCompactionData); !ok {
		t.Error("non-diagnostic payload should return unchanged")
	}
}

func TestS5Cov_ProviderCauseFromError(t *testing.T) {
	t.Parallel()
	if ProviderCauseFromError(nil, "m") != nil {
		t.Error("nil error → nil cause")
	}
	if ProviderCauseFromError(errors.New("boom"), "m") != nil {
		t.Error("non-llm error → nil cause")
	}
	le := llm.ErrorFromHTTPStatus("openai", 429, "rate limited", nil, nil)
	cause := ProviderCauseFromError(le, "gpt-5")
	if cause == nil || cause.Provider != "openai" || cause.Model != "gpt-5" || cause.Status != 429 {
		t.Errorf("provider cause = %+v", cause)
	}
}

// A sign-in ConfigurationError names its instance and classifies as
// signInRequired, so a failed turn can say "<instance> sign-in expired" rather
// than record no cause and read as a generic Evener configuration error (#2705).
func TestS5Cov_ProviderCauseFromError_SignInRequired(t *testing.T) {
	t.Parallel()
	signIn := &llm.ConfigurationError{
		Message:          `instance "openai-codex": openai login required`,
		Cause:            llm.ErrSignInRequired,
		ProviderInstance: "openai-codex",
	}
	// Wrapped: the client and transport may wrap the Apply error on the way up.
	cause := ProviderCauseFromError(fmt.Errorf("dispatch: %w", signIn), "gpt-5")
	if cause == nil || cause.Kind != "signInRequired" || cause.Provider != "openai-codex" {
		t.Fatalf("sign-in cause = %+v", cause)
	}
	// A ConfigurationError without the sentinel stays "source unknown".
	if ProviderCauseFromError(&llm.ConfigurationError{Message: "bad config", ProviderInstance: "x"}, "m") != nil {
		t.Fatal("plain ConfigurationError must not produce a cause")
	}
}
