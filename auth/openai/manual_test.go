package openai

import (
	"errors"
	"testing"
)

func TestParseRedirectURLExtractsCodeAndState(t *testing.T) {
	code, state, err := ParseRedirectURL("http://127.0.0.1:1455/callback?code=auth-code&state=expected-state")
	if err != nil {
		t.Fatalf("ParseRedirectURL() error = %v", err)
	}

	if code != "auth-code" {
		t.Fatalf("code = %q, want %q", code, "auth-code")
	}
	if state != "expected-state" {
		t.Fatalf("state = %q, want %q", state, "expected-state")
	}
}

func requireRedirectError(t *testing.T, rawURL string, want error) {
	t.Helper()
	_, _, err := ParseRedirectURL(rawURL)
	if err == nil {
		t.Fatalf("ParseRedirectURL(%q) error = nil, want %v", rawURL, want)
	}
	if !errors.Is(err, want) {
		t.Fatalf("ParseRedirectURL(%q) error = %v, want %v", rawURL, err, want)
	}
}

func TestParseRedirectURLRejectsMissingCode(t *testing.T) {
	requireRedirectError(t, "http://127.0.0.1:1455/callback?state=expected-state", ErrMissingCode)
}

func TestParseRedirectURLRejectsInvalidURLShape(t *testing.T) {
	requireRedirectError(t, "http://%", ErrInvalidRedirectURL)
}

func TestParseRedirectURLRejectsUnparseableInput(t *testing.T) {
	// A raw control character makes url.Parse fail before the scheme/host checks.
	requireRedirectError(t, "http://example.com/\x7f?code=c", ErrInvalidRedirectURL)
}

func TestValidateStateAcceptsMatchingState(t *testing.T) {
	if err := ValidateState("expected-state", "expected-state"); err != nil {
		t.Fatalf("ValidateState() error = %v", err)
	}
}

func TestValidateStateRejectsMismatchedState(t *testing.T) {
	err := ValidateState("expected-state", "other-state")
	if err == nil {
		t.Fatal("ValidateState() error = nil, want mismatch error")
	}
	if !errors.Is(err, ErrStateMismatch) {
		t.Fatalf("ValidateState() error = %v, want ErrStateMismatch", err)
	}
}

func TestValidateStateRejectsEmptyReturnedState(t *testing.T) {
	if err := ValidateState("expected", ""); !errors.Is(err, ErrStateMismatch) {
		t.Fatalf("ValidateState(expected, \"\") = %v, want ErrStateMismatch", err)
	}
	if err := ValidateState("", "returned"); !errors.Is(err, ErrStateMismatch) {
		t.Fatalf("ValidateState(\"\", returned) = %v, want ErrStateMismatch", err)
	}
}
