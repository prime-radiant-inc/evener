package agent

import (
	"errors"
	"strings"
	"testing"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/provider"
)

// TestResolveDelegateRestoreProfileRef_NilResolver_MismatchedProfile covers
// the nil-resolver path where profileID differs from base.ID() (lines 130-132).
func TestResolveDelegateRestoreProfileRef_NilResolver_MismatchedProfile(t *testing.T) {
	t.Parallel()
	base := newAnthropicProfile("claude-3.5")
	s := &Session{}
	_, err := s.resolveDelegateRestoreProfileRef(base, "openai", "gpt-4")
	if err == nil {
		t.Fatal("expected error for mismatched profileID with nil resolver")
	}
}

// TestResolveDelegateRestoreProfileRef_NilResolver_MatchingProfile covers
// the nil-resolver path where profileID matches base.ID() (lines 133).
func TestResolveDelegateRestoreProfileRef_NilResolver_MatchingProfile(t *testing.T) {
	t.Parallel()
	base := newAnthropicProfile("claude-3.5")
	s := &Session{}
	p, err := s.resolveDelegateRestoreProfileRef(base, base.ID(), "claude-3.5")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p == nil {
		t.Fatal("expected non-nil profile")
	}
}

// TestResolveDelegateRestoreProfileRef_ResolverError covers the resolver
// returning an error (lines 118-120).
func TestResolveDelegateRestoreProfileRef_ResolverError(t *testing.T) {
	t.Parallel()
	base := newAnthropicProfile("claude-3.5")
	s := &Session{
		resolveProfile: func(ref string) (*provider.Profile, error) {
			return nil, errors.New("resolver boom")
		},
	}
	_, err := s.resolveDelegateRestoreProfileRef(base, "openai", "gpt-4")
	if err == nil || err.Error() != "resolver boom" {
		t.Fatalf("expected resolver error, got %v", err)
	}
}

// TestResolveDelegateRestoreProfileRef_ResolverNilProfile covers the resolver
// returning a nil profile (lines 122-123).
func TestResolveDelegateRestoreProfileRef_ResolverNilProfile(t *testing.T) {
	t.Parallel()
	base := newAnthropicProfile("claude-3.5")
	s := &Session{
		resolveProfile: func(ref string) (*provider.Profile, error) {
			return nil, nil
		},
	}
	_, err := s.resolveDelegateRestoreProfileRef(base, "openai", "gpt-4")
	if err == nil {
		t.Fatal("expected error for nil resolved profile")
	}
}

// TestResolveDelegateRestoreProfileRef_ResolverSameID covers the resolver
// returning a profile with the same ID as base (lines 125, 128).
func TestResolveDelegateRestoreProfileRef_ResolverSameID(t *testing.T) {
	t.Parallel()
	base := newAnthropicProfile("claude-3.5")
	resolved := newAnthropicProfile("claude-3.5")
	s := &Session{
		resolveProfile: func(ref string) (*provider.Profile, error) {
			return resolved, nil
		},
	}
	p, err := s.resolveDelegateRestoreProfileRef(base, base.ID(), "claude-3.5")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p == nil {
		t.Fatal("expected non-nil profile")
	}
}

// TestResolveDelegateRestoreProfileRef_ResolverDifferentID covers the resolver
// returning a profile with a different ID from base, triggering
// WithCommunicateOverridesFrom (lines 125-127).
func TestResolveDelegateRestoreProfileRef_ResolverDifferentID(t *testing.T) {
	t.Parallel()
	base := newAnthropicProfile("claude-3.5")
	resolved := provider.NewOpenAIProfile("gpt-4")
	s := &Session{
		resolveProfile: func(ref string) (*provider.Profile, error) {
			return resolved, nil
		},
	}
	p, err := s.resolveDelegateRestoreProfileRef(base, "openai", "gpt-4")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p == nil {
		t.Fatal("expected non-nil profile")
	}
	if p.ID() == base.ID() {
		t.Fatal("expected different ID after WithCommunicateOverridesFrom")
	}
}

// TestDelegateWorktreeReport_EmptyWorkDir covers the empty working-directory
// path (line 189-191).
func TestDelegateWorktreeReport_EmptyWorkDir(t *testing.T) {
	t.Parallel()
	s := &Session{}
	if got := s.delegateWorktreeReport("worktree", ""); got != nil {
		t.Fatalf("expected nil for empty workdir, got %+v", got)
	}
	if got := s.delegateWorktreeReport("worktree", "  "); got != nil {
		t.Fatalf("expected nil for whitespace workdir, got %+v", got)
	}
}

// TestUseDelegateWorktreeControlPolicy_CustomPolicy covers the custom policy
// path (lines 248-249).
func TestUseDelegateWorktreeControlPolicy_CustomPolicy(t *testing.T) {
	orig := delegateWorktreeControlPolicy
	called := false
	delegateWorktreeControlPolicy = func(env *execenv.LocalExecutionEnvironment, mainRoot string) error {
		called = true
		return errors.New("custom policy error")
	}
	defer func() { delegateWorktreeControlPolicy = orig }()

	s := &Session{}
	err := s.useDelegateWorktreeControlPolicy(nil, "/some/root")
	if !called {
		t.Fatal("expected custom policy to be called")
	}
	if err == nil || !strings.Contains(err.Error(), "custom policy error") {
		t.Fatalf("error = %v, want custom policy error", err)
	}
}

// TestValidGrantRange covers the validGrantRange function (lines 150-154).
func TestValidGrantRange(t *testing.T) {
	t.Parallel()
	if got := validGrantRange(0); got != "0" {
		t.Fatalf("validGrantRange(0) = %q, want '0'", got)
	}
	if got := validGrantRange(1); got != "0" {
		t.Fatalf("validGrantRange(1) = %q, want '0'", got)
	}
	if got := validGrantRange(5); got != "0..4" {
		t.Fatalf("validGrantRange(5) = %q, want '0..4'", got)
	}
}

// TestValidateDelegateGrant covers the validateDelegateGrant function
// (lines 157-158).
func TestValidateDelegateGrant(t *testing.T) {
	t.Parallel()
	// requested < own: valid.
	ok, rangeStr := validateDelegateGrant(2, 5)
	if !ok || rangeStr != "0..4" {
		t.Fatalf("validateDelegateGrant(2, 5) = (%v, %q), want (true, '0..4')", ok, rangeStr)
	}
	// requested >= own: invalid.
	ok, rangeStr = validateDelegateGrant(5, 5)
	if ok || rangeStr != "0..4" {
		t.Fatalf("validateDelegateGrant(5, 5) = (%v, %q), want (false, '0..4')", ok, rangeStr)
	}
}
