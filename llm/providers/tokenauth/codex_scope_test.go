package tokenauth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	authopenai "primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/llm/registry"
)

func TestCodexAuthScopeReadsTheInstanceRecord(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	record := authopenai.AuthRecord{Version: 1, Provider: "openai-codex", Source: authopenai.AuthSourceOAuth, TokenType: "Bearer", AccessToken: "tok", RefreshToken: "refresh", AccountID: "acct_1", WorkspaceID: "ws_1", ObtainedAt: time.Now(), Expiry: time.Now().Add(time.Hour)}
	if err := authopenai.SaveAuth(stateDir, "openai-codex", record); err != nil {
		t.Fatal(err)
	}
	c := &Codex{StateDir: stateDir}
	account, workspace, err := c.AuthScope(context.Background(), registry.Resolved{Instance: "openai-codex", Credential: registry.Credential{Source: "oauth"}})
	if err != nil || account != "acct_1" || workspace != "ws_1" {
		t.Fatalf("AuthScope: %q %q %v", account, workspace, err)
	}
	if _, _, err := c.AuthScope(context.Background(), registry.Resolved{Instance: "work", Credential: registry.Credential{Source: "none"}}); err == nil {
		t.Fatal("no record, no scope")
	}
}

// TestCodexAuthScopeFallsBackToTheIDTokenClaims covers a record written
// before the claims were persisted as their own fields: Apply's account
// lookup has always read them back off the id token, and the scope the
// continuation hashes must agree with it.
func TestCodexAuthScopeFallsBackToTheIDTokenClaims(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	record := authopenai.AuthRecord{Version: 1, Provider: "openai-codex", Source: authopenai.AuthSourceOAuth, TokenType: "Bearer", AccessToken: "tok", RefreshToken: "refresh", ObtainedAt: time.Now(), Expiry: time.Now().Add(time.Hour),
		IDToken: idTokenWithClaims(t, map[string]any{"chatgpt_account_id": "acct_claims", "workspace_id": "ws_claims"})}
	if err := authopenai.SaveAuth(stateDir, "openai-codex", record); err != nil {
		t.Fatal(err)
	}
	c := &Codex{StateDir: stateDir}
	res := registry.Resolved{Instance: "openai-codex", Credential: registry.Credential{Source: "oauth"}}
	account, workspace, err := c.AuthScope(context.Background(), res)
	if err != nil || account != "acct_claims" || workspace != "ws_claims" {
		t.Fatalf("AuthScope: %q %q %v", account, workspace, err)
	}
	if id := c.accountID("openai-codex"); id != account {
		t.Fatalf("the account Apply sends and the account the scope hashes must agree: %q vs %q", id, account)
	}
}

// idTokenWithClaims builds a JWT whose payload carries claims; only the
// payload segment is read back.
func idTokenWithClaims(t *testing.T, claims map[string]any) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return "header." + base64.RawURLEncoding.EncodeToString(payload) + ".signature"
}

// TestCodexScopedPreservesCredentialsSeam pins the M5 fix: a scope must
// inherit the receiver's Credentials seam (and ScopedCodex the shared
// instance's), or fetches built on scopes silently fall back to real
// filesystem/network resolution wherever a test or caller set a mock.
func TestCodexScopedPreservesCredentialsSeam(t *testing.T) {
	// Not parallel: swaps the package's DefaultCodex.Credentials seam.
	called := false
	seam := func(context.Context, string, string) (authopenai.RuntimeCredentials, error) {
		called = true
		return authopenai.RuntimeCredentials{}, nil
	}
	c := &Codex{StateDir: "root", Credentials: seam}
	if _, err := c.ScopedFrom("other").credentials(context.Background(), "inst"); !called {
		t.Fatalf("ScopedFrom scope did not use the receiver's Credentials seam: %v", err)
	}
	prev := DefaultCodex.Credentials
	DefaultCodex.Credentials = seam
	defer func() { DefaultCodex.Credentials = prev }()
	called = false
	if _, err := ScopedCodex("root").credentials(context.Background(), "inst"); !called {
		t.Fatalf("ScopedCodex scope did not use DefaultCodex's Credentials seam: %v", err)
	}
}

// With no state directory configured and no home to derive one from, the Codex
// scope lookup reports that instead of reading a record relative to the working
// directory.
func TestCodexAuthScopeWithoutStateHomeIsAnError(t *testing.T) {
	// Not parallel: uses t.Setenv.
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HOME", "home") // relative: names no home
	c := &Codex{}
	_, _, err := c.AuthScope(context.Background(), registry.Resolved{Instance: "openai-codex", Credential: registry.Credential{Source: "oauth"}})
	if !errors.Is(err, userdirs.ErrNoStateHome) {
		t.Fatalf("AuthScope error = %v, want ErrNoStateHome", err)
	}
}
