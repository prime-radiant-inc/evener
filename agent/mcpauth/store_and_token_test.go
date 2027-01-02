package mcpauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/internal/testwait"
)

const (
	storeTestIssuer        = "https://issuer.example.test/tenant/one"
	storeTestOtherIssuer   = "https://other-issuer.example.test/tenant/two"
	storeTestEndpoint      = "https://mcp.example.test/secret-server-path"
	storeTestOtherEndpoint = "https://other.example.test/other-path"
	storeTestRedirectURI   = "http://127.0.0.1:18901/mcp-oauth/callback"
	storeTestOtherRedirect = "https://client.example.test/callback"
)

func storeTestTokenRecord(issuer, endpoint string) TokenRecord {
	expiry := time.Date(2026, 12, 17, 8, 0, 0, 0, time.UTC)
	return TokenRecord{
		Version:                 1,
		Issuer:                  issuer,
		Endpoint:                endpoint,
		Resource:                endpoint,
		TokenEndpoint:           issuer + "/oauth/token",
		RevocationEndpoint:      issuer + "/oauth/revoke",
		TokenEndpointAuthMethod: "none",
		RevocationAuthMethod:    "none",
		ClientID:                "client-1",
		ClientSource:            ClientSourceDCR,
		RedirectURI:             storeTestRedirectURI,
		RequestedScopes:         []string{"files:read", "files:write"},
		GrantedScopes:           []string{"files:read"},
		PendingRequiredScopes:   []string{"files:write"},
		SignInID:                "signin-store-test",
		SignInGeneration:        2,
		DeniedScopeSets:         [][]string{{"files:write"}},
		AccessToken:             "access-token-1",
		RefreshToken:            "refresh-token-1",
		TokenType:               "Bearer",
		Expiry:                  &expiry,
		State:                   TokenStateOK,
	}
}

func storeTestChallengeRecord(endpoint string) ChallengeRecord {
	return ChallengeRecord{
		Version:             1,
		Endpoint:            endpoint,
		ConfigFingerprint:   "config-fingerprint-1",
		ResourceMetadataURL: "https://mcp.example.test/.well-known/oauth-protected-resource",
		Scopes:              []string{"files:read"},
		RequiredScopes:      []string{"files:write"},
		ObservedAt:          time.Date(2026, 12, 17, 7, 30, 0, 0, time.UTC),
	}
}

func storeTestClientRecord(issuer, redirectURI string) ClientRecord {
	registrationExpiry := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	secretExpiry := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC)
	return ClientRecord{
		Version:                 1,
		Issuer:                  issuer,
		Source:                  ClientSourceDCR,
		ClientID:                "client-1",
		ClientSecret:            "client-secret-1",
		RedirectURI:             redirectURI,
		TokenEndpointAuthMethod: "client_secret_basic",
		RevocationAuthMethod:    "client_secret_basic",
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		RegistrationAccessToken: "registration-token-1",
		RegistrationClientURI:   issuer + "/oauth/registration/1",
		RegistrationExpiry:      &registrationExpiry,
		ClientSecretExpiresAt:   &secretExpiry,
	}
}

func storeTestTokenPath(root, issuer, endpoint string) string {
	return filepath.Join(root, "tokens", EndpointKey(endpoint), CredentialKey(issuer, endpoint)+".json")
}

func storeTestChallengePath(root, endpoint string) string {
	return filepath.Join(root, "challenges", EndpointKey(endpoint)+".json")
}

func storeTestClientPath(root, issuer, redirectURI string) string {
	return filepath.Join(root, "clients", ClientKey(issuer, redirectURI)+".json")
}

func assertStoreTestPerm(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode = %04o, want %04o", path, got, want)
	}
}

func storeTestJSONMap(t *testing.T, value any) map[string]any {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal record: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("unmarshal record map: %v", err)
	}
	return out
}

func writeStoreTestRawBytes(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write raw record: %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatalf("chmod raw record: %v", err)
	}
	assertStoreTestPerm(t, path, 0o600)
}

func writeStoreTestRawJSON(t *testing.T, path string, value any) {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal raw record: %v", err)
	}
	writeStoreTestRawBytes(t, path, data)
}

func TestStoreLayoutAndLookup(t *testing.T) {
	t.Parallel()

	t.Run("hashed paths and roundtrip", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)

		endpointKey := EndpointKey(storeTestEndpoint)
		credentialKey := CredentialKey(storeTestIssuer, storeTestEndpoint)
		clientKey := ClientKey(storeTestIssuer, storeTestRedirectURI)
		for name, key := range map[string]string{
			"EndpointKey":   endpointKey,
			"CredentialKey": credentialKey,
			"ClientKey":     clientKey,
		} {
			if len(key) != sha256.Size*2 {
				t.Fatalf("%s length = %d, want %d", name, len(key), sha256.Size*2)
			}
			if _, err := hex.DecodeString(key); err != nil {
				t.Fatalf("%s is not hex: %v", name, err)
			}
		}

		token := storeTestTokenRecord(storeTestIssuer, storeTestEndpoint)
		saveStoreTestToken(t, store, token)
		challenge := storeTestChallengeRecord(storeTestEndpoint)
		if err := store.SaveChallenge(challenge); err != nil {
			t.Fatalf("SaveChallenge: %v", err)
		}
		client := storeTestClientRecord(storeTestIssuer, storeTestRedirectURI)
		if err := store.SaveClient(client); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}

		paths := []struct {
			name string
			path string
		}{
			{name: "token", path: storeTestTokenPath(root, storeTestIssuer, storeTestEndpoint)},
			{name: "challenge", path: storeTestChallengePath(root, storeTestEndpoint)},
			{name: "client", path: storeTestClientPath(root, storeTestIssuer, storeTestRedirectURI)},
		}
		for _, p := range paths {
			rel, err := filepath.Rel(root, p.path)
			if err != nil {
				t.Fatalf("rel path: %v", err)
			}
			if _, err := os.Stat(p.path); err != nil {
				t.Fatalf("%s record at %s: %v", p.name, rel, err)
			}
			assertStoreTestPerm(t, p.path, 0o600)
			for _, forbidden := range []string{
				"mcp.example.test",
				"secret-server-path",
				"issuer.example.test",
				"tenant",
				"callback",
				"prod-files",
			} {
				if strings.Contains(rel, forbidden) {
					t.Fatalf("%s record path %q contains %q", p.name, rel, forbidden)
				}
			}
		}
		for _, dir := range []string{
			root,
			filepath.Join(root, "tokens"),
			filepath.Join(root, "tokens", endpointKey),
			filepath.Join(root, "clients"),
			filepath.Join(root, "challenges"),
			filepath.Join(root, "locks"),
		} {
			assertStoreTestPerm(t, dir, 0o700)
		}

		rawToken, err := os.ReadFile(paths[0].path)
		if err != nil {
			t.Fatalf("read saved token: %v", err)
		}
		wantToken, err := json.Marshal(token)
		if err != nil {
			t.Fatalf("marshal token: %v", err)
		}
		if !bytes.Equal(rawToken, wantToken) {
			t.Fatalf("saved token bytes are not compact canonical JSON:\n got %s\nwant %s", rawToken, wantToken)
		}

		loadedToken, ok, err := store.LoadToken(storeTestIssuer, storeTestEndpoint)
		if err != nil || !ok {
			t.Fatalf("LoadToken = (_, %v, %v), want found", ok, err)
		}
		if !reflect.DeepEqual(loadedToken, token) {
			t.Fatalf("LoadToken = %#v, want %#v", loadedToken, token)
		}
		loadedChallenge, ok, err := store.LoadChallenge(storeTestEndpoint)
		if err != nil || !ok {
			t.Fatalf("LoadChallenge = (_, %v, %v), want found", ok, err)
		}
		if !reflect.DeepEqual(*loadedChallenge, challenge) {
			t.Fatalf("LoadChallenge = %#v, want %#v", *loadedChallenge, challenge)
		}
		loadedClient, ok, err := store.LoadClient(storeTestIssuer, storeTestRedirectURI)
		if err != nil || !ok {
			t.Fatalf("LoadClient = (_, %v, %v), want found", ok, err)
		}
		if !reflect.DeepEqual(loadedClient, client) {
			t.Fatalf("LoadClient = %#v, want %#v", loadedClient, client)
		}
	})

	t.Run("exact issuer and endpoint lookup", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)

		tokenA := storeTestTokenRecord(storeTestIssuer, storeTestEndpoint)
		tokenA.AccessToken = "access-token-a"
		tokenB := storeTestTokenRecord(storeTestOtherIssuer, storeTestEndpoint)
		tokenB.AccessToken = "access-token-b"
		saveStoreTestToken(t, store, tokenA)
		saveStoreTestToken(t, store, tokenB)

		gotA, ok, err := store.LoadToken(storeTestIssuer, storeTestEndpoint)
		if err != nil || !ok || gotA.AccessToken != "access-token-a" {
			t.Fatalf("LoadToken(issuer A) = (%#v, %v, %v)", gotA, ok, err)
		}
		gotB, ok, err := store.LoadToken(storeTestOtherIssuer, storeTestEndpoint)
		if err != nil || !ok || gotB.AccessToken != "access-token-b" {
			t.Fatalf("LoadToken(issuer B) = (%#v, %v, %v)", gotB, ok, err)
		}
		if _, ok, err := store.LoadToken("https://unknown-issuer.example.test", storeTestEndpoint); err != nil || ok {
			t.Fatalf("LoadToken(unknown issuer) = (_, %v, %v), want not found", ok, err)
		}
		if _, ok, err := store.LoadToken(storeTestIssuer, storeTestOtherEndpoint); err != nil || ok {
			t.Fatalf("LoadToken(other endpoint) = (_, %v, %v), want not found", ok, err)
		}

		offline, err := store.ListTokens(storeTestEndpoint)
		if err != nil {
			t.Fatalf("ListTokens: %v", err)
		}
		if len(offline) != 2 {
			t.Fatalf("ListTokens returned %d records, want 2", len(offline))
		}
		issuers := map[string]bool{}
		for _, record := range offline {
			issuers[record.Issuer] = true
		}
		if !issuers[storeTestIssuer] || !issuers[storeTestOtherIssuer] {
			t.Fatalf("ListTokens issuers = %v, want both exact issuers", issuers)
		}

		// A fsatomic temp file left by a crashed write is not a record.
		leftover := filepath.Join(root, "tokens", EndpointKey(storeTestEndpoint), "leftover.json.tmp-12345")
		writeStoreTestRawBytes(t, leftover, []byte("{partial"))
		offlineAgain, err := store.ListTokens(storeTestEndpoint)
		if err != nil || len(offlineAgain) != 2 {
			t.Fatalf("ListTokens with temp residue = (%d, %v), want 2", len(offlineAgain), err)
		}
	})

	t.Run("records survive reopen and server rename", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)
		token := storeTestTokenRecord(storeTestIssuer, storeTestEndpoint)
		saveStoreTestToken(t, store, token)

		// The store receives no server name: a renamed server or restarted
		// daemon resolving the same endpoint and issuer reads the same record.
		reopened, err := OpenStore(root)
		if err != nil {
			t.Fatalf("reopen OpenStore: %v", err)
		}
		loaded, ok, err := reopened.LoadToken(storeTestIssuer, storeTestEndpoint)
		if err != nil || !ok {
			t.Fatalf("LoadToken after reopen = (_, %v, %v), want found", ok, err)
		}
		if !reflect.DeepEqual(loaded, token) {
			t.Fatalf("LoadToken after reopen = %#v, want %#v", loaded, token)
		}
	})

	t.Run("delete removes records idempotently", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)
		token := storeTestTokenRecord(storeTestIssuer, storeTestEndpoint)
		saveStoreTestToken(t, store, token)
		if err := store.SaveChallenge(storeTestChallengeRecord(storeTestEndpoint)); err != nil {
			t.Fatalf("SaveChallenge: %v", err)
		}
		if err := store.SaveClient(storeTestClientRecord(storeTestIssuer, storeTestRedirectURI)); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}

		lock, err := store.AcquireTokenLock(context.Background(), storeTestIssuer, storeTestEndpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock: %v", err)
		}
		defer lock.Unlock()
		loaded, ok, err := lock.Load()
		if err != nil || !ok || loaded.AccessToken != token.AccessToken {
			t.Fatalf("TokenLock.Load = (%#v, %v, %v), want saved record", loaded, ok, err)
		}
		if err := lock.Delete(); err != nil {
			t.Fatalf("TokenLock.Delete: %v", err)
		}
		if _, ok, err := lock.Load(); err != nil || ok {
			t.Fatalf("TokenLock.Load after delete = (_, %v, %v), want not found", ok, err)
		}
		if err := lock.Delete(); err != nil {
			t.Fatalf("TokenLock.Delete absent: %v", err)
		}
		if _, err := os.Stat(storeTestTokenPath(root, storeTestIssuer, storeTestEndpoint)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("token record survived delete: %v", err)
		}

		if err := store.DeleteChallenge(storeTestEndpoint); err != nil {
			t.Fatalf("DeleteChallenge: %v", err)
		}
		if _, ok, err := store.LoadChallenge(storeTestEndpoint); err != nil || ok {
			t.Fatalf("LoadChallenge after delete = (_, %v, %v), want not found", ok, err)
		}
		if err := store.DeleteChallenge(storeTestEndpoint); err != nil {
			t.Fatalf("DeleteChallenge absent: %v", err)
		}

		if err := store.DeleteClient(storeTestIssuer, storeTestRedirectURI); err != nil {
			t.Fatalf("DeleteClient: %v", err)
		}
		if _, ok, err := store.LoadClient(storeTestIssuer, storeTestRedirectURI); err != nil || ok {
			t.Fatalf("LoadClient after delete = (_, %v, %v), want not found", ok, err)
		}
		if err := store.DeleteClient(storeTestIssuer, storeTestRedirectURI); err != nil {
			t.Fatalf("DeleteClient absent: %v", err)
		}
	})
}

func TestStoreRejectsLooseAndCorruptRecords(t *testing.T) {
	t.Parallel()

	t.Run("loose token record", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)
		saveStoreTestToken(t, store, storeTestTokenRecord(storeTestIssuer, storeTestEndpoint))
		path := storeTestTokenPath(root, storeTestIssuer, storeTestEndpoint)
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatalf("chmod loose token: %v", err)
		}
		assertStoreTestPerm(t, path, 0o644)

		if _, _, err := store.LoadToken(storeTestIssuer, storeTestEndpoint); err == nil {
			t.Fatal("LoadToken accepted a mode 0644 record")
		}
		if _, err := store.ListTokens(storeTestEndpoint); err == nil {
			t.Fatal("ListTokens accepted a mode 0644 record")
		}
	})

	t.Run("loose challenge record", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)
		if err := store.SaveChallenge(storeTestChallengeRecord(storeTestEndpoint)); err != nil {
			t.Fatalf("SaveChallenge: %v", err)
		}
		path := storeTestChallengePath(root, storeTestEndpoint)
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatalf("chmod loose challenge: %v", err)
		}
		assertStoreTestPerm(t, path, 0o644)

		if _, _, err := store.LoadChallenge(storeTestEndpoint); err == nil {
			t.Fatal("LoadChallenge accepted a mode 0644 record")
		}
	})

	t.Run("loose client record", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)
		if err := store.SaveClient(storeTestClientRecord(storeTestIssuer, storeTestRedirectURI)); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		path := storeTestClientPath(root, storeTestIssuer, storeTestRedirectURI)
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatalf("chmod loose client: %v", err)
		}
		assertStoreTestPerm(t, path, 0o644)

		if _, _, err := store.LoadClient(storeTestIssuer, storeTestRedirectURI); err == nil {
			t.Fatal("LoadClient accepted a mode 0644 record")
		}
	})

	t.Run("malformed JSON", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			path func(string) string
			load func(*Store) error
		}{
			{
				name: "token",
				path: func(root string) string {
					return storeTestTokenPath(root, storeTestIssuer, storeTestEndpoint)
				},
				load: func(s *Store) error { _, _, err := s.LoadToken(storeTestIssuer, storeTestEndpoint); return err },
			},
			{
				name: "challenge",
				path: func(root string) string {
					return storeTestChallengePath(root, storeTestEndpoint)
				},
				load: func(s *Store) error { _, _, err := s.LoadChallenge(storeTestEndpoint); return err },
			},
			{
				name: "client",
				path: func(root string) string {
					return storeTestClientPath(root, storeTestIssuer, storeTestRedirectURI)
				},
				load: func(s *Store) error {
					_, _, err := s.LoadClient(storeTestIssuer, storeTestRedirectURI)
					return err
				},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				store, root := newStoreTestRoot(t)
				writeStoreTestRawBytes(t, tc.path(root), []byte(`{"version":1,`))
				if err := tc.load(store); err == nil {
					t.Fatalf("Load%s accepted malformed JSON", tc.name)
				}
			})
		}
	})

	t.Run("wrong version and missing required fields", func(t *testing.T) {
		t.Parallel()
		type mutationCase struct {
			name   string
			mutate func(map[string]any)
		}

		tokenCases := []mutationCase{
			{name: "version", mutate: func(m map[string]any) { m["version"] = 2 }},
			{name: "zero version", mutate: func(m map[string]any) { m["version"] = 0 }},
			{name: "missing issuer", mutate: func(m map[string]any) { delete(m, "issuer") }},
			{name: "missing endpoint", mutate: func(m map[string]any) { delete(m, "endpoint") }},
			{name: "missing resource", mutate: func(m map[string]any) { delete(m, "resource") }},
			{name: "missing token endpoint", mutate: func(m map[string]any) { delete(m, "token_endpoint") }},
			{name: "missing client id", mutate: func(m map[string]any) { delete(m, "client_id") }},
			{name: "missing access token", mutate: func(m map[string]any) { delete(m, "access_token") }},
			{name: "missing state", mutate: func(m map[string]any) { delete(m, "state") }},
			{name: "invalid state", mutate: func(m map[string]any) { m["state"] = "unknown" }},
			{name: "invalid client source", mutate: func(m map[string]any) { m["client_source"] = "unknown" }},
		}
		for _, tc := range tokenCases {
			t.Run("token "+tc.name, func(t *testing.T) {
				t.Parallel()
				store, root := newStoreTestRoot(t)
				record := storeTestJSONMap(t, storeTestTokenRecord(storeTestIssuer, storeTestEndpoint))
				tc.mutate(record)
				writeStoreTestRawJSON(t, storeTestTokenPath(root, storeTestIssuer, storeTestEndpoint), record)
				if _, ok, err := store.LoadToken(storeTestIssuer, storeTestEndpoint); err == nil || ok {
					t.Fatalf("LoadToken accepted invalid token record: ok=%v err=%v", ok, err)
				}
				if _, err := store.ListTokens(storeTestEndpoint); err == nil {
					t.Fatal("ListTokens accepted invalid token record")
				}
			})
		}

		challengeCases := []mutationCase{
			{name: "version", mutate: func(m map[string]any) { m["version"] = 2 }},
			{name: "zero version", mutate: func(m map[string]any) { m["version"] = 0 }},
			{name: "missing endpoint", mutate: func(m map[string]any) { delete(m, "endpoint") }},
			{name: "missing config fingerprint", mutate: func(m map[string]any) { delete(m, "config_fingerprint") }},
			{name: "missing observed at", mutate: func(m map[string]any) { delete(m, "observed_at") }},
		}
		for _, tc := range challengeCases {
			t.Run("challenge "+tc.name, func(t *testing.T) {
				t.Parallel()
				store, root := newStoreTestRoot(t)
				record := storeTestJSONMap(t, storeTestChallengeRecord(storeTestEndpoint))
				tc.mutate(record)
				writeStoreTestRawJSON(t, storeTestChallengePath(root, storeTestEndpoint), record)
				if _, ok, err := store.LoadChallenge(storeTestEndpoint); err == nil || ok {
					t.Fatalf("LoadChallenge accepted invalid challenge record: ok=%v err=%v", ok, err)
				}
			})
		}

		clientCases := []mutationCase{
			{name: "version", mutate: func(m map[string]any) { m["version"] = 2 }},
			{name: "zero version", mutate: func(m map[string]any) { m["version"] = 0 }},
			{name: "missing issuer", mutate: func(m map[string]any) { delete(m, "issuer") }},
			{name: "missing source", mutate: func(m map[string]any) { delete(m, "source") }},
			{name: "config source", mutate: func(m map[string]any) { m["source"] = string(ClientSourceConfig) }},
			{name: "invalid source", mutate: func(m map[string]any) { m["source"] = "unknown" }},
			{name: "missing client id", mutate: func(m map[string]any) { delete(m, "client_id") }},
			{name: "missing redirect uri", mutate: func(m map[string]any) { delete(m, "redirect_uri") }},
		}
		for _, tc := range clientCases {
			t.Run("client "+tc.name, func(t *testing.T) {
				t.Parallel()
				store, root := newStoreTestRoot(t)
				record := storeTestJSONMap(t, storeTestClientRecord(storeTestIssuer, storeTestRedirectURI))
				tc.mutate(record)
				writeStoreTestRawJSON(t, storeTestClientPath(root, storeTestIssuer, storeTestRedirectURI), record)
				if _, ok, err := store.LoadClient(storeTestIssuer, storeTestRedirectURI); err == nil || ok {
					t.Fatalf("LoadClient accepted invalid client record: ok=%v err=%v", ok, err)
				}
			})
		}
	})

	t.Run("corrupt timestamp and enum errors do not leak raw values", func(t *testing.T) {
		t.Parallel()
		const (
			expirySecret       = "TOP-SECRET-EXPIRY-VALUE"
			stateSecret        = "TOP-SECRET-STATE-VALUE"
			clientSourceSecret = "TOP-SECRET-CLIENT-SOURCE-VALUE"
			registrationSecret = "TOP-SECRET-REGISTRATION-EXPIRY-VALUE"
			sourceSecret       = "TOP-SECRET-SOURCE-VALUE"
		)
		tokenRecord := func(t *testing.T) map[string]any {
			return storeTestJSONMap(t, storeTestTokenRecord(storeTestIssuer, storeTestEndpoint))
		}
		clientRecord := func(t *testing.T) map[string]any {
			return storeTestJSONMap(t, storeTestClientRecord(storeTestIssuer, storeTestRedirectURI))
		}
		cases := []struct {
			name   string
			path   func(string) string
			record func(*testing.T) map[string]any
			mutate func(map[string]any)
			load   func(*Store) error
			secret string
		}{
			{
				name:   "token bad expiry",
				path:   func(root string) string { return storeTestTokenPath(root, storeTestIssuer, storeTestEndpoint) },
				record: tokenRecord,
				mutate: func(m map[string]any) { m["expiry"] = expirySecret },
				load:   func(s *Store) error { _, _, err := s.LoadToken(storeTestIssuer, storeTestEndpoint); return err },
				secret: expirySecret,
			},
			{
				name:   "token bad state",
				path:   func(root string) string { return storeTestTokenPath(root, storeTestIssuer, storeTestEndpoint) },
				record: tokenRecord,
				mutate: func(m map[string]any) { m["state"] = stateSecret },
				load:   func(s *Store) error { _, _, err := s.LoadToken(storeTestIssuer, storeTestEndpoint); return err },
				secret: stateSecret,
			},
			{
				name:   "token bad client source",
				path:   func(root string) string { return storeTestTokenPath(root, storeTestIssuer, storeTestEndpoint) },
				record: tokenRecord,
				mutate: func(m map[string]any) { m["client_source"] = clientSourceSecret },
				load:   func(s *Store) error { _, _, err := s.LoadToken(storeTestIssuer, storeTestEndpoint); return err },
				secret: clientSourceSecret,
			},
			{
				name:   "client bad registration expiry",
				path:   func(root string) string { return storeTestClientPath(root, storeTestIssuer, storeTestRedirectURI) },
				record: clientRecord,
				mutate: func(m map[string]any) { m["registration_expiry"] = registrationSecret },
				load: func(s *Store) error {
					_, _, err := s.LoadClient(storeTestIssuer, storeTestRedirectURI)
					return err
				},
				secret: registrationSecret,
			},
			{
				name:   "client bad source",
				path:   func(root string) string { return storeTestClientPath(root, storeTestIssuer, storeTestRedirectURI) },
				record: clientRecord,
				mutate: func(m map[string]any) { m["source"] = sourceSecret },
				load: func(s *Store) error {
					_, _, err := s.LoadClient(storeTestIssuer, storeTestRedirectURI)
					return err
				},
				secret: sourceSecret,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				store, root := newStoreTestRoot(t)
				record := tc.record(t)
				tc.mutate(record)
				writeStoreTestRawJSON(t, tc.path(root), record)
				err := tc.load(store)
				if err == nil {
					t.Fatal("load accepted corrupt record")
				}
				if strings.Contains(err.Error(), tc.secret) {
					t.Fatalf("error leaked raw record value %q: %v", tc.secret, err)
				}
			})
		}
	})

	t.Run("save defaults zero version and rejects unsupported versions", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)

		token := storeTestTokenRecord(storeTestIssuer, storeTestEndpoint)
		token.Version = 0
		lock, err := store.AcquireTokenLock(context.Background(), storeTestIssuer, storeTestEndpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock: %v", err)
		}
		if err := lock.Save(token); err != nil {
			lock.Unlock()
			t.Fatalf("TokenLock.Save zero version: %v", err)
		}
		loadedToken, ok, err := lock.Load()
		if err != nil || !ok {
			lock.Unlock()
			t.Fatalf("TokenLock.Load after zero-version save = (_, %v, %v)", ok, err)
		}
		if loadedToken.Version != recordVersion {
			lock.Unlock()
			t.Fatalf("saved token version = %d, want %d", loadedToken.Version, recordVersion)
		}
		if loadedToken.AccessToken != token.AccessToken {
			lock.Unlock()
			t.Fatalf("saved token access token = %q, want %q", loadedToken.AccessToken, token.AccessToken)
		}
		unsupportedToken := storeTestTokenRecord(storeTestIssuer, storeTestEndpoint)
		unsupportedToken.Version = recordVersion + 1
		if err := lock.Save(unsupportedToken); err == nil {
			lock.Unlock()
			t.Fatal("TokenLock.Save accepted an unsupported version")
		}
		lock.Unlock()

		challenge := storeTestChallengeRecord(storeTestEndpoint)
		challenge.Version = 0
		if err := store.SaveChallenge(challenge); err != nil {
			t.Fatalf("SaveChallenge zero version: %v", err)
		}
		loadedChallenge, ok, err := store.LoadChallenge(storeTestEndpoint)
		if err != nil || !ok || loadedChallenge.Version != recordVersion {
			t.Fatalf("LoadChallenge after zero-version save = (%v, %v, %v)", loadedChallenge, ok, err)
		}
		unsupportedChallenge := storeTestChallengeRecord(storeTestEndpoint)
		unsupportedChallenge.Version = recordVersion + 1
		if err := store.SaveChallenge(unsupportedChallenge); err == nil {
			t.Fatal("SaveChallenge accepted an unsupported version")
		}

		client := storeTestClientRecord(storeTestIssuer, storeTestRedirectURI)
		client.Version = 0
		if err := store.SaveClient(client); err != nil {
			t.Fatalf("SaveClient zero version: %v", err)
		}
		loadedClient, ok, err := store.LoadClient(storeTestIssuer, storeTestRedirectURI)
		if err != nil || !ok || loadedClient.Version != recordVersion {
			t.Fatalf("LoadClient after zero-version save = (%v, %v, %v)", loadedClient, ok, err)
		}
		unsupportedClient := storeTestClientRecord(storeTestIssuer, storeTestRedirectURI)
		unsupportedClient.Version = recordVersion + 1
		if err := store.SaveClient(unsupportedClient); err == nil {
			t.Fatal("SaveClient accepted an unsupported version")
		}
	})

	t.Run("save rejects invalid and mismatched records", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)
		lock, err := store.AcquireTokenLock(context.Background(), storeTestIssuer, storeTestEndpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock: %v", err)
		}
		defer lock.Unlock()

		if err := lock.Save(TokenRecord{}); err == nil {
			t.Fatal("TokenLock.Save accepted an empty record")
		}
		mismatched := storeTestTokenRecord(storeTestOtherIssuer, storeTestEndpoint)
		if err := lock.Save(mismatched); err == nil {
			t.Fatal("TokenLock.Save accepted a record for another issuer")
		}
		if _, err := os.Stat(storeTestTokenPath(root, storeTestIssuer, storeTestEndpoint)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("invalid token Save created a record: %v", err)
		}
		if _, ok, err := lock.Load(); err != nil || ok {
			t.Fatalf("TokenLock.Load after rejected saves = (%v, %v), want not found", ok, err)
		}

		if err := store.SaveChallenge(ChallengeRecord{}); err == nil {
			t.Fatal("SaveChallenge accepted an empty record")
		}
		if _, err := os.Stat(storeTestChallengePath(root, storeTestEndpoint)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("invalid SaveChallenge created a record: %v", err)
		}

		configClient := storeTestClientRecord(storeTestIssuer, storeTestRedirectURI)
		configClient.Source = ClientSourceConfig
		if err := store.SaveClient(configClient); err == nil {
			t.Fatal("SaveClient accepted a config-source client")
		}
		if _, err := os.Stat(storeTestClientPath(root, storeTestIssuer, storeTestRedirectURI)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("invalid SaveClient created a record: %v", err)
		}
	})
}

func TestStoreLocksAreContextAware(t *testing.T) {
	t.Parallel()
	store, root := newStoreTestRoot(t)
	store2, err := OpenStore(root)
	if err != nil {
		t.Fatalf("second OpenStore: %v", err)
	}

	contention := make(chan struct{}, 4)
	store2.onLockContention = func() { contention <- struct{}{} }

	lock1, ok, err := store.TryTokenLock(storeTestIssuer, storeTestEndpoint)
	if err != nil || !ok || lock1 == nil {
		t.Fatalf("TryTokenLock = (%v, %v, %v), want acquired", lock1, ok, err)
	}
	t.Cleanup(lock1.Unlock)

	if other, ok, err := store2.TryTokenLock(storeTestIssuer, storeTestEndpoint); err != nil || ok || other != nil {
		t.Fatalf("TryTokenLock while held = (%v, %v, %v), want not acquired", other, ok, err)
	}

	lockDir := filepath.Join(root, "locks")
	entries, err := os.ReadDir(lockDir)
	if err != nil {
		t.Fatalf("read locks directory: %v", err)
	}
	wantLockName := "token-" + CredentialKey(storeTestIssuer, storeTestEndpoint) + ".lock"
	foundLock := false
	for _, entry := range entries {
		name := entry.Name()
		if strings.Contains(name, "mcp.example.test") || strings.Contains(name, "secret-server-path") {
			t.Fatalf("lock name %q leaks endpoint text", name)
		}
		if name == wantLockName {
			foundLock = true
		}
	}
	if !foundLock {
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("lock file %q not found under locks/: %v", wantLockName, names)
	}
	hashPart := strings.TrimSuffix(strings.TrimPrefix(wantLockName, "token-"), ".lock")
	if len(hashPart) != sha256.Size*2 {
		t.Fatalf("lock hash length = %d, want %d", len(hashPart), sha256.Size*2)
	}
	if _, err := hex.DecodeString(hashPart); err != nil {
		t.Fatalf("lock hash is not hex: %v", err)
	}
	assertStoreTestPerm(t, filepath.Join(lockDir, wantLockName), 0o600)

	type acquireResult struct {
		lock *TokenLock
		err  error
	}
	results := make(chan acquireResult, 1)
	waitCtx, cancelWait := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWait()
	go func() {
		lock, err := store2.AcquireTokenLock(waitCtx, storeTestIssuer, storeTestEndpoint)
		results <- acquireResult{lock: lock, err: err}
	}()
	testwait.Receive(t, "AcquireTokenLock to contend for the held lock", contention)
	select {
	case res := <-results:
		t.Fatalf("AcquireTokenLock returned while lock was held: lock=%v err=%v", res.lock, res.err)
	default:
	}

	lock1.Unlock()
	res := testwait.Receive(t, "AcquireTokenLock to return after the unlock", results)
	if res.err != nil || res.lock == nil {
		t.Fatalf("AcquireTokenLock after unlock = (%v, %v), want acquired", res.lock, res.err)
	}
	lock2 := res.lock
	t.Cleanup(lock2.Unlock)
	if other, ok, err := store.TryTokenLock(storeTestIssuer, storeTestEndpoint); err != nil || ok || other != nil {
		t.Fatalf("TryTokenLock while second lock held = (%v, %v, %v), want not acquired", other, ok, err)
	}
	lock2.Unlock()
	lock2.Unlock()

	lock3, ok, err := store.TryTokenLock(storeTestIssuer, storeTestEndpoint)
	if err != nil || !ok || lock3 == nil {
		t.Fatalf("TryTokenLock after unlock = (%v, %v, %v), want acquired", lock3, ok, err)
	}
	t.Cleanup(lock3.Unlock)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	canceledLock, err := store2.AcquireTokenLock(canceled, storeTestIssuer, storeTestEndpoint)
	if err == nil || canceledLock != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("AcquireTokenLock(canceled) = (%v, %v), want context.Canceled", canceledLock, err)
	}

	cancelResults := make(chan acquireResult, 1)
	waitCanceled, cancelWhileWaiting := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWhileWaiting()
	go func() {
		lock, err := store2.AcquireTokenLock(waitCanceled, storeTestIssuer, storeTestEndpoint)
		cancelResults <- acquireResult{lock: lock, err: err}
	}()
	testwait.Receive(t, "AcquireTokenLock to contend before cancellation", contention)
	cancelWhileWaiting()
	cancelRes := testwait.Receive(t, "the waiting AcquireTokenLock to return after cancellation", cancelResults)
	if cancelRes.err == nil || cancelRes.lock != nil || !errors.Is(cancelRes.err, context.Canceled) {
		t.Fatalf("canceled waiting AcquireTokenLock = (%v, %v), want context.Canceled", cancelRes.lock, cancelRes.err)
	}

	lock3.Unlock()
	afterCancel, ok, err := store2.TryTokenLock(storeTestIssuer, storeTestEndpoint)
	if err != nil || !ok || afterCancel == nil {
		t.Fatalf("TryTokenLock after canceled acquisition = (%v, %v, %v), want acquired", afterCancel, ok, err)
	}
	afterCancel.Unlock()
}

func TestCredentialFingerprint(t *testing.T) {
	t.Parallel()
	store, _ := newStoreTestRoot(t)

	fpEmpty, err := store.CredentialFingerprint(storeTestEndpoint)
	if err != nil {
		t.Fatalf("CredentialFingerprint(empty): %v", err)
	}
	if len(fpEmpty) != sha256.Size*2 {
		t.Fatalf("empty fingerprint length = %d, want %d", len(fpEmpty), sha256.Size*2)
	}
	if _, err := hex.DecodeString(fpEmpty); err != nil {
		t.Fatalf("empty fingerprint is not hex: %v", err)
	}
	fpEmptyAgain, err := store.CredentialFingerprint(storeTestEndpoint)
	if err != nil || fpEmptyAgain != fpEmpty {
		t.Fatalf("empty fingerprint not stable: %q vs %q (err=%v)", fpEmptyAgain, fpEmpty, err)
	}
	fpEmptyOther, err := store.CredentialFingerprint(storeTestOtherEndpoint)
	if err != nil || fpEmptyOther != fpEmpty {
		t.Fatalf("missing-entry fingerprint differs across endpoints: %q vs %q (err=%v)", fpEmptyOther, fpEmpty, err)
	}

	token := storeTestTokenRecord(storeTestIssuer, storeTestEndpoint)
	saveStoreTestToken(t, store, token)
	fpToken, err := store.CredentialFingerprint(storeTestEndpoint)
	if err != nil {
		t.Fatalf("CredentialFingerprint(token): %v", err)
	}
	if fpToken == fpEmpty {
		t.Fatal("token record did not change fingerprint")
	}

	challenge := storeTestChallengeRecord(storeTestEndpoint)
	if err := store.SaveChallenge(challenge); err != nil {
		t.Fatalf("SaveChallenge: %v", err)
	}
	fpBoth, err := store.CredentialFingerprint(storeTestEndpoint)
	if err != nil {
		t.Fatalf("CredentialFingerprint(challenge): %v", err)
	}
	if fpBoth == fpToken {
		t.Fatal("challenge record did not change fingerprint")
	}

	token.AccessToken = "access-token-2"
	saveStoreTestToken(t, store, token)
	fpTokenChanged, err := store.CredentialFingerprint(storeTestEndpoint)
	if err != nil {
		t.Fatalf("CredentialFingerprint(token change): %v", err)
	}
	if fpTokenChanged == fpBoth {
		t.Fatal("changed token record did not change fingerprint")
	}

	challenge.Scopes = []string{"files:read", "files:list"}
	if err := store.SaveChallenge(challenge); err != nil {
		t.Fatalf("SaveChallenge change: %v", err)
	}
	fpChallengeChanged, err := store.CredentialFingerprint(storeTestEndpoint)
	if err != nil {
		t.Fatalf("CredentialFingerprint(challenge change): %v", err)
	}
	if fpChallengeChanged == fpTokenChanged {
		t.Fatal("changed challenge record did not change fingerprint")
	}

	saveStoreTestToken(t, store, storeTestTokenRecord(storeTestIssuer, storeTestOtherEndpoint))
	if err := store.SaveChallenge(storeTestChallengeRecord(storeTestOtherEndpoint)); err != nil {
		t.Fatalf("SaveChallenge other endpoint: %v", err)
	}
	fpAfterOther, err := store.CredentialFingerprint(storeTestEndpoint)
	if err != nil {
		t.Fatalf("CredentialFingerprint after unrelated change: %v", err)
	}
	if fpAfterOther != fpChallengeChanged {
		t.Fatalf("unrelated endpoint changed fingerprint: %q vs %q", fpAfterOther, fpChallengeChanged)
	}
	fpOther, err := store.CredentialFingerprint(storeTestOtherEndpoint)
	if err != nil {
		t.Fatalf("CredentialFingerprint(other): %v", err)
	}
	if fpOther == fpEmpty || fpOther == fpChallengeChanged {
		t.Fatal("other endpoint fingerprint did not reflect its own records")
	}

	t.Run("error text does not leak record contents", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)
		looseEndpoint := "https://loose-token.example.test/mcp"
		looseToken := storeTestTokenRecord(storeTestIssuer, looseEndpoint)
		looseToken.AccessToken = "TOP-SECRET-ACCESS-TOKEN-VALUE"
		looseToken.RefreshToken = "TOP-SECRET-REFRESH-TOKEN-VALUE"
		saveStoreTestToken(t, store, looseToken)
		tokenPath := storeTestTokenPath(root, storeTestIssuer, looseEndpoint)
		if err := os.Chmod(tokenPath, 0o644); err != nil {
			t.Fatalf("chmod loose token: %v", err)
		}
		assertStoreTestPerm(t, tokenPath, 0o644)
		_, err := store.CredentialFingerprint(looseEndpoint)
		if err == nil {
			t.Fatal("CredentialFingerprint accepted a mode 0644 token record")
		}
		for _, leaked := range []string{looseToken.AccessToken, looseToken.RefreshToken, looseToken.ClientID} {
			if strings.Contains(err.Error(), leaked) {
				t.Fatalf("fingerprint error leaked record content %q: %v", leaked, err)
			}
		}

		looseChallengeEndpoint := "https://loose-challenge.example.test/mcp"
		looseChallenge := storeTestChallengeRecord(looseChallengeEndpoint)
		looseChallenge.ConfigFingerprint = "TOP-SECRET-CHALLENGE-FINGERPRINT"
		looseChallenge.ResourceMetadataURL = "https://metadata.example.test/secret-metadata"
		if err := store.SaveChallenge(looseChallenge); err != nil {
			t.Fatalf("SaveChallenge loose: %v", err)
		}
		challengePath := storeTestChallengePath(root, looseChallengeEndpoint)
		if err := os.Chmod(challengePath, 0o644); err != nil {
			t.Fatalf("chmod loose challenge: %v", err)
		}
		assertStoreTestPerm(t, challengePath, 0o644)
		_, err = store.CredentialFingerprint(looseChallengeEndpoint)
		if err == nil {
			t.Fatal("CredentialFingerprint accepted a mode 0644 challenge record")
		}
		for _, leaked := range []string{looseChallenge.ConfigFingerprint, looseChallenge.ResourceMetadataURL} {
			if strings.Contains(err.Error(), leaked) {
				t.Fatalf("fingerprint error leaked challenge content %q: %v", leaked, err)
			}
		}
	})

	t.Run("ignores temp and non-record files", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)
		endpoint := "https://stray-files.example.test/mcp"
		saveStoreTestToken(t, store, storeTestTokenRecord(storeTestIssuer, endpoint))
		before, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint before stray files: %v", err)
		}
		tokenDir := filepath.Join(root, "tokens", EndpointKey(endpoint))
		for name, data := range map[string][]byte{
			".DS_Store":              []byte("stray metadata"),
			"notes.txt":              []byte("stray note"),
			"partial.json.tmp-12345": []byte("{partial"),
		} {
			path := filepath.Join(tokenDir, name)
			if err := os.WriteFile(path, data, 0o644); err != nil {
				t.Fatalf("write stray file %s: %v", name, err)
			}
			if err := os.Chmod(path, 0o644); err != nil {
				t.Fatalf("chmod stray file %s: %v", name, err)
			}
			assertStoreTestPerm(t, path, 0o644)
		}
		after, err := store.CredentialFingerprint(endpoint)
		if err != nil {
			t.Fatalf("CredentialFingerprint with stray files: %v", err)
		}
		if after != before {
			t.Fatalf("stray files changed fingerprint: %q vs %q", after, before)
		}
		listed, err := store.ListTokens(endpoint)
		if err != nil || len(listed) != 1 {
			t.Fatalf("ListTokens with stray files = (%d, %v), want 1", len(listed), err)
		}
	})
}

func TestStoreRootResolution(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	stateDir := filepath.Join("var", "state", "evener")
	if got, want := StoreRootForStateDir(stateDir), filepath.Join(stateDir, "mcp-oauth"); got != want {
		t.Fatalf("StoreRootForStateDir = %q, want %q", got, want)
	}
	if got := StoreRootForStateDir(""); got != "" {
		t.Fatalf("StoreRootForStateDir(empty) = %q, want empty", got)
	}
	if _, err := OpenStore(""); err == nil {
		t.Fatal("OpenStore accepted an empty root")
	}

	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	root, err := DefaultStoreRoot()
	if err != nil {
		t.Fatalf("DefaultStoreRoot: %v", err)
	}
	if want := filepath.Join(stateHome, "evener", "mcp-oauth"); root != want {
		t.Fatalf("DefaultStoreRoot = %q, want %q", root, want)
	}
}

func TestStoreRootHelpers(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	defaultRoot := filepath.Join(stateHome, "evener", "mcp-oauth")

	t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", "")
	if got, err := StoreRootFromEnv(); err != nil || got != defaultRoot {
		t.Fatalf("StoreRootFromEnv with empty override = (%q, %v), want default %q", got, err, defaultRoot)
	}

	t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", filepath.Join("relative", "store"))
	if got, err := StoreRootFromEnv(); err != nil || got != defaultRoot {
		t.Fatalf("StoreRootFromEnv with relative override = (%q, %v), want default %q", got, err, defaultRoot)
	}

	absolute := filepath.Join(t.TempDir(), "carried", "mcp-oauth")
	t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", absolute)
	if got, err := StoreRootFromEnv(); err != nil || got != absolute {
		t.Fatalf("StoreRootFromEnv with absolute override = (%q, %v), want %q", got, err, absolute)
	}

	t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", "   ")
	if got, err := StoreRootFromEnv(); err != nil || got != defaultRoot {
		t.Fatalf("StoreRootFromEnv with whitespace-only override = (%q, %v), want default %q", got, err, defaultRoot)
	}
	t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", " "+absolute)
	if got, err := StoreRootFromEnv(); err != nil || got != defaultRoot {
		t.Fatalf("StoreRootFromEnv with leading-space override = (%q, %v), want default %q", got, err, defaultRoot)
	}
	trailing := absolute + " "
	t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", trailing)
	if got, err := StoreRootFromEnv(); err != nil || got != filepath.Clean(trailing) {
		t.Fatalf("StoreRootFromEnv with trailing-space override = (%q, %v), want %q", got, err, filepath.Clean(trailing))
	}
}

func TestAcquireTokenLockCanceledDoesNotTouchFilesystem(t *testing.T) {
	t.Parallel()
	store, root := newStoreTestRoot(t)
	locksDir := filepath.Join(root, "locks")
	if err := os.RemoveAll(locksDir); err != nil {
		t.Fatalf("RemoveAll locks: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	lock, err := store.AcquireTokenLock(ctx, storeTestIssuer, storeTestEndpoint)
	if lock != nil {
		lock.Unlock()
		t.Fatal("AcquireTokenLock returned lock for canceled context")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("AcquireTokenLock error = %v, want context.Canceled", err)
	}
	if _, statErr := os.Stat(locksDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("canceled AcquireTokenLock recreated %s (stat err=%v)", locksDir, statErr)
	}
}

func TestStore_ChallengeRecordValidatesScopes(t *testing.T) {
	t.Parallel()
	overlong := strings.Repeat("a", 129)
	tooMany := make([]string, 33)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("scope:%02d", i)
	}

	cases := []struct {
		name           string
		scopes         []string
		requiredScopes []string
	}{
		{name: "invalid token in scopes", scopes: []string{"valid", `bad"token`}},
		{name: "invalid token in required scopes", requiredScopes: []string{"bad scope"}},
		{name: "overlong scope", scopes: []string{overlong}},
		{name: "overlong required scope", requiredScopes: []string{overlong}},
		{name: "too many scopes", scopes: tooMany},
		{name: "too many required scopes", requiredScopes: tooMany},
	}

	for _, tc := range cases {
		t.Run("save/"+tc.name, func(t *testing.T) {
			t.Parallel()
			store, _ := newStoreTestRoot(t)
			rec := storeTestChallengeRecord(storeTestEndpoint)
			rec.Scopes = tc.scopes
			rec.RequiredScopes = tc.requiredScopes
			if err := store.SaveChallenge(rec); err == nil {
				t.Fatalf("SaveChallenge accepted invalid challenge scopes (%s)", tc.name)
			}
		})
		t.Run("load/"+tc.name, func(t *testing.T) {
			t.Parallel()
			store, root := newStoreTestRoot(t)
			rec := storeTestChallengeRecord(storeTestEndpoint)
			rec.Scopes = tc.scopes
			rec.RequiredScopes = tc.requiredScopes
			raw, err := json.Marshal(rec)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			writeStoreTestRawBytes(t, storeTestChallengePath(root, storeTestEndpoint), raw)
			if got, found, loadErr := store.LoadChallenge(storeTestEndpoint); loadErr == nil || found {
				t.Fatalf("LoadChallenge accepted invalid persisted scopes (%s): rec=%+v found=%v", tc.name, got, found)
			}
		})
	}
}

func TestOpenStore_EnforcesOwnerOnlyDirectoryPermissions(t *testing.T) {
	t.Parallel()

	t.Run("tightens pre-existing loose root and subdirectories to 0700 while preserving valid records", func(t *testing.T) {
		t.Parallel()
		root := filepath.Join(t.TempDir(), "mcp-oauth")
		endpointDir := filepath.Join(root, "tokens", EndpointKey(storeTestEndpoint))
		dirs := []struct {
			path string
			mode os.FileMode
		}{
			{path: root, mode: 0o755},
			{path: filepath.Join(root, "tokens"), mode: 0o777},
			{path: endpointDir, mode: 0o755},
			{path: filepath.Join(root, "clients"), mode: 0o777},
			{path: filepath.Join(root, "challenges"), mode: 0o755},
			{path: filepath.Join(root, "locks"), mode: 0o777},
		}
		for _, d := range dirs {
			if err := os.MkdirAll(d.path, 0o755); err != nil {
				t.Fatalf("MkdirAll %s: %v", d.path, err)
			}
			if err := os.Chmod(d.path, d.mode); err != nil {
				t.Fatalf("Chmod %s to %04o: %v", d.path, d.mode, err)
			}
			assertStoreTestPerm(t, d.path, d.mode)
		}

		token := storeTestTokenRecord(storeTestIssuer, storeTestEndpoint)
		writeStoreTestRawJSON(t, storeTestTokenPath(root, storeTestIssuer, storeTestEndpoint), token)

		store, err := OpenStore(root)
		if err != nil {
			t.Fatalf("OpenStore on pre-existing loose dirs: %v", err)
		}
		for _, d := range dirs {
			assertStoreTestPerm(t, d.path, 0o700)
		}
		loaded, found, err := store.LoadToken(storeTestIssuer, storeTestEndpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken after OpenStore tightening = (%+v, found=%v, err=%v), want found", loaded, found, err)
		}
		if !reflect.DeepEqual(loaded, token) {
			t.Fatalf("LoadToken = %#v, want %#v", loaded, token)
		}
	})

	t.Run("saveRecord tightens pre-existing loose endpoint directory to 0700", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)
		otherDir := filepath.Join(root, "tokens", EndpointKey(storeTestOtherEndpoint))
		if err := os.MkdirAll(otherDir, 0o755); err != nil {
			t.Fatalf("MkdirAll %s: %v", otherDir, err)
		}
		if err := os.Chmod(otherDir, 0o777); err != nil {
			t.Fatalf("Chmod %s: %v", otherDir, err)
		}
		assertStoreTestPerm(t, otherDir, 0o777)

		saveStoreTestToken(t, store, storeTestTokenRecord(storeTestIssuer, storeTestOtherEndpoint))
		assertStoreTestPerm(t, otherDir, 0o700)
	})

	t.Run("rejects symlinked store directory and symlinked record file", func(t *testing.T) {
		t.Parallel()
		root := filepath.Join(t.TempDir(), "mcp-oauth")
		targetDir := filepath.Join(t.TempDir(), "outside-clients")
		if err := os.MkdirAll(root, 0o700); err != nil {
			t.Fatalf("MkdirAll root: %v", err)
		}
		if err := os.MkdirAll(targetDir, 0o700); err != nil {
			t.Fatalf("MkdirAll targetDir: %v", err)
		}
		if err := os.Symlink(targetDir, filepath.Join(root, "clients")); err != nil {
			t.Fatalf("Symlink clients: %v", err)
		}
		if _, err := OpenStore(root); err == nil {
			t.Fatal("OpenStore accepted a symlinked store subdirectory")
		}

		store, validRoot := newStoreTestRoot(t)
		outsideToken := filepath.Join(t.TempDir(), "outside-token.json")
		writeStoreTestRawJSON(t, outsideToken, storeTestTokenRecord(storeTestIssuer, storeTestEndpoint))
		tokenPath := storeTestTokenPath(validRoot, storeTestIssuer, storeTestEndpoint)
		if err := os.MkdirAll(filepath.Dir(tokenPath), 0o700); err != nil {
			t.Fatalf("MkdirAll token dir: %v", err)
		}
		if err := os.Symlink(outsideToken, tokenPath); err != nil {
			t.Fatalf("Symlink token file: %v", err)
		}
		if _, _, err := store.LoadToken(storeTestIssuer, storeTestEndpoint); err == nil {
			t.Fatal("LoadToken accepted a symlinked record file")
		}
	})
}

func TestStoreChallengeResourceMetadataValidation(t *testing.T) {
	t.Parallel()

	store, _ := newStoreTestRoot(t)
	httpsEndpoint := "https://mcp.example.test/api"
	loopbackEndpoint := "http://127.0.0.1:8080/mcp"

	invalidCases := []struct {
		name     string
		endpoint string
		url      string
	}{
		{name: "http url on https endpoint", endpoint: httpsEndpoint, url: "http://mcp.example.test/.well-known/oauth-protected-resource"},
		{name: "loopback http url on https endpoint", endpoint: httpsEndpoint, url: "http://127.0.0.1:8080/.well-known/oauth-protected-resource"},
		{name: "different port loopback http url", endpoint: loopbackEndpoint, url: "http://127.0.0.1:9999/.well-known/oauth-protected-resource"},
		{name: "malformed url", endpoint: httpsEndpoint, url: "://bad-url"},
		{name: "url with fragment", endpoint: httpsEndpoint, url: "https://mcp.example.test/prm#frag"},
		{name: "url with whitespace", endpoint: httpsEndpoint, url: "https://mcp.example.test/prm bad"},
		{name: "oversized url", endpoint: httpsEndpoint, url: "https://mcp.example.test/" + strings.Repeat("a", 8192)},
	}
	for _, tc := range invalidCases {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			rec := storeTestChallengeRecord(tc.endpoint)
			rec.ResourceMetadataURL = tc.url
			if err := store.SaveChallenge(rec); err == nil {
				t.Fatalf("SaveChallenge accepted invalid resource_metadata_url %q", tc.name)
			}
		})
	}

	validCases := []struct {
		name     string
		endpoint string
		url      string
	}{
		{name: "https url on https endpoint", endpoint: httpsEndpoint, url: "https://mcp.example.test/.well-known/oauth-protected-resource"},
		{name: "same origin loopback http url", endpoint: loopbackEndpoint, url: "http://127.0.0.1:8080/.well-known/oauth-protected-resource"},
	}
	for _, tc := range validCases {
		t.Run("accepts "+tc.name, func(t *testing.T) {
			rec := storeTestChallengeRecord(tc.endpoint)
			rec.ResourceMetadataURL = tc.url
			if err := store.SaveChallenge(rec); err != nil {
				t.Fatalf("SaveChallenge(%s): %v", tc.name, err)
			}
		})
	}

	t.Run("LoadLiveChallenge revalidates stored URL and enforces TTL and fingerprint", func(t *testing.T) {
		liveStore, liveRoot := newStoreTestRoot(t)
		observedAt := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
		fp := EndpointFingerprint(httpsEndpoint, &Config{})
		rawRec := ChallengeRecord{
			Version:             recordVersion,
			Endpoint:            httpsEndpoint,
			ConfigFingerprint:   fp,
			ResourceMetadataURL: "http://evil.example.test/prm",
			Scopes:              []string{"files:read"},
			ObservedAt:          observedAt,
		}
		writeStoreTestRawJSON(t, storeTestChallengePath(liveRoot, httpsEndpoint), rawRec)

		got, err := liveStore.LoadLiveChallenge(httpsEndpoint, fp, observedAt.Add(ChallengeRecordTTL-time.Second))
		if err != nil || got == nil {
			t.Fatalf("LoadLiveChallenge live = (%+v, %v), want live record", got, err)
		}
		if got.ResourceMetadataURL != "" {
			t.Fatalf("LoadLiveChallenge ResourceMetadataURL = %q, want cleared invalid URL", got.ResourceMetadataURL)
		}
		if !slices.Equal(got.Scopes, []string{"files:read"}) {
			t.Fatalf("LoadLiveChallenge Scopes = %v, want [files:read]", got.Scopes)
		}
		if wrongFP, err := liveStore.LoadLiveChallenge(httpsEndpoint, "other-fingerprint", observedAt); err != nil || wrongFP != nil {
			t.Fatalf("LoadLiveChallenge wrong fingerprint = (%+v, %v), want (nil, nil)", wrongFP, err)
		}
		if expired, err := liveStore.LoadLiveChallenge(httpsEndpoint, fp, observedAt.Add(ChallengeRecordTTL)); err != nil || expired != nil {
			t.Fatalf("LoadLiveChallenge expired = (%+v, %v), want (nil, nil)", expired, err)
		}
		rawRec.ResourceMetadataURL = "https://mcp.example.test/" + strings.Repeat("a", maxChallengeResourceMetadataURLLength)
		writeStoreTestRawJSON(t, storeTestChallengePath(liveRoot, httpsEndpoint), rawRec)
		if _, err := liveStore.LoadLiveChallenge(httpsEndpoint, fp, observedAt); err == nil {
			t.Fatal("LoadLiveChallenge accepted oversized stored resource_metadata_url")
		}
	})
}

const (
	tokenTestRedirectURI = "http://127.0.0.1:18901/mcp-oauth/callback"
	tokenTestResource    = "https://mcp.example.test/mcp"
)

func tokenTestMeta(server *oauthTestServer) AuthServerMeta {
	return AuthServerMeta{
		Issuer:                        server.URL,
		AuthorizationEndpoint:         server.URL + "/authorize",
		TokenEndpoint:                 server.URL + "/token",
		RevocationEndpoint:            server.URL + "/revoke",
		CodeChallengeMethodsSupported: []string{"S256"},
	}
}

func tokenTestSuccessResponse() map[string]any {
	return map[string]any{
		"access_token":  "access-token-marker",
		"refresh_token": "refresh-token-marker",
		"token_type":    "Bearer",
		"scope":         "read write",
		"expires_in":    3600,
	}
}

func tokenTestForm(t *testing.T, request oauthRecordedRequest) url.Values {
	t.Helper()
	form, err := url.ParseQuery(string(request.Body))
	if err != nil {
		t.Fatalf("parse form body: %v", err)
	}
	return form
}

func tokenTestAssertForm(t *testing.T, form url.Values, want map[string]string) {
	t.Helper()
	if len(form) != len(want) {
		gotKeys := make([]string, 0, len(form))
		for key := range form {
			gotKeys = append(gotKeys, key)
		}
		wantKeys := make([]string, 0, len(want))
		for key := range want {
			wantKeys = append(wantKeys, key)
		}
		slices.Sort(gotKeys)
		slices.Sort(wantKeys)
		t.Fatalf("form keys = %v, want %v", gotKeys, wantKeys)
	}
	for key, wantValue := range want {
		values, ok := form[key]
		if !ok {
			t.Fatalf("form is missing %q", key)
		}
		if len(values) != 1 || values[0] != wantValue {
			t.Fatalf("form[%q] = %v, want [%q]", key, values, wantValue)
		}
	}
}

func tokenTestRequireFormRequest(t *testing.T, request oauthRecordedRequest, wantPath string) url.Values {
	t.Helper()
	if request.Method != http.MethodPost {
		t.Fatalf("request method = %q, want POST", request.Method)
	}
	if request.Path != wantPath {
		t.Fatalf("request path = %q, want %q", request.Path, wantPath)
	}
	if contentType := request.Header.Get("Content-Type"); !strings.HasPrefix(contentType, "application/x-www-form-urlencoded") {
		t.Fatalf("request Content-Type = %q, want application/x-www-form-urlencoded", contentType)
	}
	return tokenTestForm(t, request)
}

func tokenTestBasicCredentials(t *testing.T, authorization string) (string, string) {
	t.Helper()
	encoded, ok := strings.CutPrefix(authorization, "Basic ")
	if !ok {
		t.Fatalf("Authorization header = %q, want Basic scheme", authorization)
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode Basic credentials: %v", err)
	}
	clientID, clientSecret, ok := strings.Cut(string(decoded), ":")
	if !ok {
		t.Fatalf("decoded Basic credentials are not client_id:client_secret")
	}
	return clientID, clientSecret
}

func TestPKCEAndState(t *testing.T) {
	t.Parallel()

	first, err := NewPKCE()
	if err != nil {
		t.Fatalf("NewPKCE: %v", err)
	}
	second, err := NewPKCE()
	if err != nil {
		t.Fatalf("NewPKCE second: %v", err)
	}
	for _, pkce := range []PKCE{first, second} {
		if len(pkce.Verifier) < 43 || len(pkce.Verifier) > 128 {
			t.Fatalf("verifier length = %d, want 43..128", len(pkce.Verifier))
		}
		for i := 0; i < len(pkce.Verifier); i++ {
			c := pkce.Verifier[i]
			valid := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '.' || c == '_' || c == '~'
			if !valid {
				t.Fatalf("verifier contains invalid character %q", c)
			}
		}
		sum := sha256.Sum256([]byte(pkce.Verifier))
		if want := base64.RawURLEncoding.EncodeToString(sum[:]); pkce.Challenge != want {
			t.Fatalf("challenge = %q, want %q", pkce.Challenge, want)
		}
		if strings.Contains(pkce.Challenge, "=") {
			t.Fatalf("challenge = %q, must be unpadded base64url", pkce.Challenge)
		}
		decoded, err := base64.RawURLEncoding.DecodeString(pkce.Challenge)
		if err != nil {
			t.Fatalf("decode challenge: %v", err)
		}
		if len(decoded) != sha256.Size {
			t.Fatalf("decoded challenge length = %d, want %d", len(decoded), sha256.Size)
		}
	}
	if first.Verifier == second.Verifier || first.Challenge == second.Challenge {
		t.Fatalf("NewPKCE produced duplicate PKCE values")
	}

	states := make(map[string]bool)
	for range 8 {
		state, err := NewState()
		if err != nil {
			t.Fatalf("NewState: %v", err)
		}
		if len(state) < 32 {
			t.Fatalf("state length = %d, want at least 32", len(state))
		}
		if states[state] {
			t.Fatalf("NewState produced duplicate state %q", state)
		}
		states[state] = true
	}
}

func TestBuildAuthorizationURL(t *testing.T) {
	t.Parallel()

	meta := AuthServerMeta{
		Issuer:                "https://issuer.example.test",
		AuthorizationEndpoint: "https://issuer.example.test/authorize",
	}
	const (
		clientID    = "client-marker"
		state       = "state-marker"
		challenge   = "challenge-marker"
		resource    = "https://mcp.example.test/mcp"
		redirectURI = tokenTestRedirectURI
	)

	rawURL, err := BuildAuthorizationURL(meta, Config{}, clientID, redirectURI, state, challenge, []string{"read", "write"}, resource)
	if err != nil {
		t.Fatalf("BuildAuthorizationURL: %v", err)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse authorization URL: %v", err)
	}
	if parsed.Scheme != "https" || parsed.Host != "issuer.example.test" || parsed.Path != "/authorize" {
		t.Fatalf("authorization URL = %q", rawURL)
	}
	query := parsed.Query()
	tokenTestAssertForm(t, query, map[string]string{
		"response_type":         "code",
		"client_id":             clientID,
		"redirect_uri":          redirectURI,
		"scope":                 "read write",
		"state":                 state,
		"code_challenge":        challenge,
		"code_challenge_method": "S256",
		"resource":              resource,
	})
	for key, values := range query {
		if len(values) != 1 || values[0] == "" {
			t.Fatalf("authorization query[%q] = %v, want one non-empty value", key, values)
		}
	}

	rawURL, err = BuildAuthorizationURL(meta, Config{}, clientID, redirectURI, state, challenge, nil, "")
	if err != nil {
		t.Fatalf("BuildAuthorizationURL optional fields: %v", err)
	}
	parsed, err = url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse authorization URL: %v", err)
	}
	query = parsed.Query()
	tokenTestAssertForm(t, query, map[string]string{
		"response_type":         "code",
		"client_id":             clientID,
		"redirect_uri":          redirectURI,
		"state":                 state,
		"code_challenge":        challenge,
		"code_challenge_method": "S256",
	})
	if _, present := query["scope"]; present {
		t.Fatalf("empty scope parameter must be omitted")
	}
	if _, present := query["resource"]; present {
		t.Fatalf("empty resource parameter must be omitted")
	}

	rawURL, err = BuildAuthorizationURL(meta, Config{}, clientID, redirectURI, state, challenge, []string{"read", "read", "write"}, resource)
	if err != nil {
		t.Fatalf("BuildAuthorizationURL duplicate scopes: %v", err)
	}
	parsed, err = url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse authorization URL: %v", err)
	}
	if values := parsed.Query()["scope"]; len(values) != 1 || values[0] != "read write" {
		t.Fatalf("scope query = %v, want [read write]", values)
	}

	invalidCases := []struct {
		name      string
		meta      AuthServerMeta
		clientID  string
		redirect  string
		state     string
		challenge string
		scopes    []string
	}{
		{name: "non-https endpoint", meta: AuthServerMeta{AuthorizationEndpoint: "http://issuer.example.test/authorize"}, clientID: clientID, redirect: redirectURI, state: state, challenge: challenge},
		{name: "empty endpoint", meta: AuthServerMeta{}, clientID: clientID, redirect: redirectURI, state: state, challenge: challenge},
		{name: "empty client id", meta: meta, clientID: " ", redirect: redirectURI, state: state, challenge: challenge},
		{name: "invalid redirect", meta: meta, clientID: clientID, redirect: "http://issuer.example.test/callback", state: state, challenge: challenge},
		{name: "empty state", meta: meta, clientID: clientID, redirect: redirectURI, state: "", challenge: challenge},
		{name: "empty challenge", meta: meta, clientID: clientID, redirect: redirectURI, state: state, challenge: ""},
		{name: "invalid scope", meta: meta, clientID: clientID, redirect: redirectURI, state: state, challenge: challenge, scopes: []string{"read write"}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := BuildAuthorizationURL(tc.meta, Config{}, tc.clientID, tc.redirect, tc.state, tc.challenge, tc.scopes, "")
			requireAuthErrorKind(t, err, ErrKindConfiguration)
		})
	}
}

func TestClientAuthFor(t *testing.T) {
	t.Parallel()

	const (
		issuer = "https://issuer.example.test"
		secret = "client-secret-marker"
	)

	t.Run("public client negotiates none for both endpoints", func(t *testing.T) {
		t.Parallel()
		meta := AuthServerMeta{Issuer: issuer}
		rec := ClientRecord{ClientID: "public-client"}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		if auth.ClientID != "public-client" || auth.ClientSecret != "" ||
			auth.TokenEndpointAuthMethod != authMethodNone || auth.RevocationAuthMethod != authMethodNone {
			t.Fatalf("ClientAuthFor = %+v", auth)
		}
	})

	t.Run("confidential client negotiates distinct methods", func(t *testing.T) {
		t.Parallel()
		meta := AuthServerMeta{
			Issuer:                                 issuer,
			TokenEndpointAuthMethodsSupported:      []string{"client_secret_basic"},
			RevocationEndpointAuthMethodsSupported: []string{"client_secret_post"},
		}
		rec := ClientRecord{ClientID: "confidential-client", ClientSecret: secret}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		if auth.ClientID != "confidential-client" || auth.ClientSecret != secret ||
			auth.TokenEndpointAuthMethod != authMethodClientSecretBasic || auth.RevocationAuthMethod != authMethodClientSecretPost {
			t.Fatalf("ClientAuthFor = %+v", auth)
		}
	})

	t.Run("config client falls back to configured secret", func(t *testing.T) {
		t.Parallel()
		rec := ClientRecord{Source: ClientSourceConfig, ClientID: "config-client"}
		cfg := Config{ClientID: "config-client", ClientSecret: secret}
		auth, err := ClientAuthFor(AuthServerMeta{Issuer: issuer}, rec, cfg)
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		if auth.ClientSecret != secret || auth.TokenEndpointAuthMethod != authMethodClientSecretBasic {
			t.Fatalf("ClientAuthFor = %+v", auth)
		}
	})

	t.Run("missing client id and unsupported token method fail typed", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			meta AuthServerMeta
			rec  ClientRecord
		}{
			{name: "missing client id", meta: AuthServerMeta{Issuer: issuer}, rec: ClientRecord{}},
			{
				name: "unsupported token method",
				meta: AuthServerMeta{Issuer: issuer, TokenEndpointAuthMethodsSupported: []string{"private_key_jwt"}},
				rec:  ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				_, err := ClientAuthFor(tc.meta, tc.rec, Config{})
				requireAuthErrorKind(t, err, ErrKindConfiguration)
			})
		}
	})

	t.Run("revocation negotiation failure leaves revocation method empty and blocks revocation", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name      string
			meta      AuthServerMeta
			rec       ClientRecord
			wantToken string
		}{
			{
				name: "public client with unsupported revocation methods",
				meta: AuthServerMeta{
					Issuer:                                 issuer,
					TokenEndpointAuthMethodsSupported:      []string{authMethodNone},
					RevocationEndpointAuthMethodsSupported: []string{authMethodClientSecretBasic},
				},
				rec:       ClientRecord{ClientID: "public-client"},
				wantToken: authMethodNone,
			},
			{
				name: "confidential client with unsupported revocation methods",
				meta: AuthServerMeta{
					Issuer:                                 issuer,
					TokenEndpointAuthMethodsSupported:      []string{authMethodClientSecretBasic},
					RevocationEndpointAuthMethodsSupported: []string{"private_key_jwt"},
				},
				rec:       ClientRecord{ClientID: "confidential-client", ClientSecret: secret},
				wantToken: authMethodClientSecretBasic,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				auth, err := ClientAuthFor(tc.meta, tc.rec, Config{})
				if err != nil {
					t.Fatalf("ClientAuthFor: %v", err)
				}
				if auth.TokenEndpointAuthMethod != tc.wantToken || auth.RevocationAuthMethod != "" {
					t.Fatalf("ClientAuthFor = %+v, want token method %q and empty revocation method", auth, tc.wantToken)
				}
				err = RevokeToken(context.Background(), nil, "https://issuer.example.test/revoke", "refresh-token", "refresh_token", auth)
				requireAuthErrorKind(t, err, ErrKindConfiguration)
			})
		}
	})
}

func TestExchangeCode_RequestFieldsAndAuth(t *testing.T) {
	t.Parallel()

	const (
		code     = "authorization-code-marker"
		verifier = "pkce-verifier-marker"
	)

	t.Run("public client sends client id without secret", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", tokenTestSuccessResponse()))
		auth, err := ClientAuthFor(
			AuthServerMeta{Issuer: server.URL, TokenEndpoint: server.URL + "/token"},
			ClientRecord{Version: recordVersion, Issuer: server.URL, Source: ClientSourceDCR, ClientID: "public-client", RedirectURI: tokenTestRedirectURI},
			Config{},
		)
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		response, err := ExchangeCode(context.Background(), server.Client, server.URL+"/token", tokenTestResource, code, tokenTestRedirectURI, verifier, auth)
		if err != nil {
			t.Fatalf("ExchangeCode: %v", err)
		}
		if response.AccessToken != "access-token-marker" || response.RefreshToken != "refresh-token-marker" ||
			response.TokenType != "Bearer" || response.Scope != "read write" {
			t.Fatalf("TokenResponse = %+v", response)
		}
		if response.ExpiresIn == nil || *response.ExpiresIn != 3600*time.Second {
			t.Fatalf("ExpiresIn = %v, want 3600s", response.ExpiresIn)
		}

		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("token requests = %d, want 1", len(requests))
		}
		form := tokenTestRequireFormRequest(t, requests[0], "/token")
		if authHeader := requests[0].Header.Get("Authorization"); authHeader != "" {
			t.Fatalf("public client sent Authorization header %q", authHeader)
		}
		tokenTestAssertForm(t, form, map[string]string{
			"grant_type":    "authorization_code",
			"code":          code,
			"redirect_uri":  tokenTestRedirectURI,
			"code_verifier": verifier,
			"resource":      tokenTestResource,
			"client_id":     "public-client",
		})
		if form.Has("client_secret") {
			t.Fatalf("public client sent client_secret")
		}
		if form.Has("state") {
			t.Fatalf("token exchange sent authorization state")
		}
		if form.Get("grant_type") == "urn:ietf:params:oauth:grant-type:token-exchange" {
			t.Fatalf("token exchange used RFC 8693 enterprise token exchange")
		}
	})

	t.Run("confidential basic uses Authorization header without form secret", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", tokenTestSuccessResponse()))
		meta := tokenTestMeta(server)
		meta.TokenEndpointAuthMethodsSupported = []string{authMethodClientSecretBasic}
		rec := ClientRecord{
			Version:      recordVersion,
			Issuer:       server.URL,
			Source:       ClientSourceDCR,
			ClientID:     "basic-client",
			ClientSecret: "basic-secret-marker",
			RedirectURI:  tokenTestRedirectURI,
		}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		if auth.TokenEndpointAuthMethod != authMethodClientSecretBasic {
			t.Fatalf("token auth method = %q, want %q", auth.TokenEndpointAuthMethod, authMethodClientSecretBasic)
		}
		if _, err := ExchangeCode(context.Background(), server.Client, meta.TokenEndpoint, tokenTestResource, code, tokenTestRedirectURI, verifier, auth); err != nil {
			t.Fatalf("ExchangeCode: %v", err)
		}

		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("token requests = %d, want 1", len(requests))
		}
		form := tokenTestRequireFormRequest(t, requests[0], "/token")
		clientID, clientSecret := tokenTestBasicCredentials(t, requests[0].Header.Get("Authorization"))
		if clientID != "basic-client" || clientSecret != "basic-secret-marker" {
			t.Fatalf("Basic credentials = %q:%q", clientID, clientSecret)
		}
		tokenTestAssertForm(t, form, map[string]string{
			"grant_type":    "authorization_code",
			"code":          code,
			"redirect_uri":  tokenTestRedirectURI,
			"code_verifier": verifier,
			"resource":      tokenTestResource,
		})
		if form.Has("client_id") || form.Has("client_secret") {
			t.Fatalf("basic client sent credentials in form: %v", form)
		}
	})

	t.Run("confidential post sends secret in form", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", tokenTestSuccessResponse()))
		meta := tokenTestMeta(server)
		meta.TokenEndpointAuthMethodsSupported = []string{authMethodClientSecretPost}
		rec := ClientRecord{
			Version:      recordVersion,
			Issuer:       server.URL,
			Source:       ClientSourceDCR,
			ClientID:     "post-client",
			ClientSecret: "post-secret-marker",
			RedirectURI:  tokenTestRedirectURI,
		}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		if auth.TokenEndpointAuthMethod != authMethodClientSecretPost {
			t.Fatalf("token auth method = %q, want %q", auth.TokenEndpointAuthMethod, authMethodClientSecretPost)
		}
		if _, err := ExchangeCode(context.Background(), server.Client, meta.TokenEndpoint, tokenTestResource, code, tokenTestRedirectURI, verifier, auth); err != nil {
			t.Fatalf("ExchangeCode: %v", err)
		}

		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("token requests = %d, want 1", len(requests))
		}
		form := tokenTestRequireFormRequest(t, requests[0], "/token")
		if authHeader := requests[0].Header.Get("Authorization"); authHeader != "" {
			t.Fatalf("post client sent Authorization header %q", authHeader)
		}
		tokenTestAssertForm(t, form, map[string]string{
			"grant_type":    "authorization_code",
			"code":          code,
			"redirect_uri":  tokenTestRedirectURI,
			"code_verifier": verifier,
			"resource":      tokenTestResource,
			"client_id":     "post-client",
			"client_secret": "post-secret-marker",
		})
	})
}

func TestTokenScopeBounds(t *testing.T) {
	t.Parallel()
	tooMany := make([]string, maxChallengeScopes+1)
	for i := range tooMany {
		tooMany[i] = "sc:" + string(rune('a'+(i%26))) + string(rune('0'+(i/26)))
	}
	overlong := strings.Repeat("x", maxChallengeScopeLength+1)

	t.Run("BuildAuthorizationURL rejects excess and overlong scopes", func(t *testing.T) {
		t.Parallel()
		meta := AuthServerMeta{
			Issuer:                "https://as.example.test",
			AuthorizationEndpoint: "https://as.example.test/authorize",
		}
		for _, scopes := range [][]string{tooMany, {overlong}} {
			_, err := BuildAuthorizationURL(meta, Config{}, "client-1", tokenTestRedirectURI, "state-1", "challenge-1", scopes, tokenTestResource)
			requireAuthErrorKind(t, err, ErrKindConfiguration)
		}
	})

	t.Run("ExchangeCode rejects excess, overlong, or invalid token response scope", func(t *testing.T) {
		t.Parallel()
		auth := ClientAuth{ClientID: "client-1", TokenEndpointAuthMethod: authMethodNone}
		for _, scopeStr := range []string{
			strings.Join(tooMany, " "),
			overlong,
			`valid "quoted"`,
		} {
			server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", map[string]any{
				"access_token": "tok-1",
				"token_type":   "Bearer",
				"scope":        scopeStr,
			}))
			_, err := ExchangeCode(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "code-1", tokenTestRedirectURI, "verifier-1", auth)
			requireAuthErrorKind(t, err, ErrKindConfiguration)
		}
	})

	t.Run("RefreshToken rejects excess requested or returned scopes", func(t *testing.T) {
		t.Parallel()
		auth := ClientAuth{ClientID: "client-1", TokenEndpointAuthMethod: authMethodNone}
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", map[string]any{
			"access_token": "tok-2",
			"token_type":   "Bearer",
			"scope":        strings.Join(tooMany, " "),
		}))
		_, err := RefreshToken(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "ref-1", tooMany, auth)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		_, err = RefreshToken(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "ref-1", []string{overlong}, auth)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		_, err = RefreshToken(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "ref-1", []string{"ok:scope"}, auth)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
	})
}

func TestRefreshToken_RequestFields(t *testing.T) {
	t.Parallel()

	const refreshToken = "refresh-token-marker"
	response := map[string]any{
		"access_token": "refreshed-access-marker",
		"token_type":   "Bearer",
		"scope":        "read write",
	}

	t.Run("confidential client sends refresh grant with scope", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", response))
		meta := tokenTestMeta(server)
		meta.TokenEndpointAuthMethodsSupported = []string{authMethodClientSecretBasic}
		rec := ClientRecord{
			Version:      recordVersion,
			Issuer:       server.URL,
			Source:       ClientSourceDCR,
			ClientID:     "refresh-client",
			ClientSecret: "refresh-secret-marker",
			RedirectURI:  tokenTestRedirectURI,
		}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		tokenResponse, err := RefreshToken(context.Background(), server.Client, meta.TokenEndpoint, tokenTestResource, refreshToken, []string{"read", "write"}, auth)
		if err != nil {
			t.Fatalf("RefreshToken: %v", err)
		}
		if tokenResponse.AccessToken != "refreshed-access-marker" || tokenResponse.RefreshToken != "" ||
			tokenResponse.TokenType != "Bearer" || tokenResponse.Scope != "read write" || tokenResponse.ExpiresIn != nil {
			t.Fatalf("TokenResponse = %+v", tokenResponse)
		}

		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("token requests = %d, want 1", len(requests))
		}
		form := tokenTestRequireFormRequest(t, requests[0], "/token")
		clientID, clientSecret := tokenTestBasicCredentials(t, requests[0].Header.Get("Authorization"))
		if clientID != "refresh-client" || clientSecret != "refresh-secret-marker" {
			t.Fatalf("Basic credentials = %q:%q", clientID, clientSecret)
		}
		tokenTestAssertForm(t, form, map[string]string{
			"grant_type":    "refresh_token",
			"refresh_token": refreshToken,
			"scope":         "read write",
			"resource":      tokenTestResource,
		})
		for _, absent := range []string{"state", "redirect_uri", "code_verifier", "code", "client_id", "client_secret"} {
			if form.Has(absent) {
				t.Fatalf("refresh request sent %q", absent)
			}
		}
	})

	t.Run("public client omits empty scope", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", response))
		meta := tokenTestMeta(server)
		rec := ClientRecord{
			Version:     recordVersion,
			Issuer:      server.URL,
			Source:      ClientSourceDCR,
			ClientID:    "public-refresh-client",
			RedirectURI: tokenTestRedirectURI,
		}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		tokenResponse, err := RefreshToken(context.Background(), server.Client, meta.TokenEndpoint, tokenTestResource, refreshToken, nil, auth)
		if err != nil {
			t.Fatalf("RefreshToken: %v", err)
		}
		if tokenResponse.RefreshToken != "" || tokenResponse.ExpiresIn != nil {
			t.Fatalf("TokenResponse = %+v", tokenResponse)
		}

		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("token requests = %d, want 1", len(requests))
		}
		form := tokenTestRequireFormRequest(t, requests[0], "/token")
		if authHeader := requests[0].Header.Get("Authorization"); authHeader != "" {
			t.Fatalf("public client sent Authorization header %q", authHeader)
		}
		tokenTestAssertForm(t, form, map[string]string{
			"grant_type":    "refresh_token",
			"refresh_token": refreshToken,
			"resource":      tokenTestResource,
			"client_id":     "public-refresh-client",
		})
		if form.Has("scope") {
			t.Fatalf("empty scope must be omitted from refresh request")
		}
	})
}

func TestTokenErrorsSanitized(t *testing.T) {
	t.Parallel()

	auth := ClientAuth{ClientID: "error-client", TokenEndpointAuthMethod: authMethodNone}
	cases := []struct {
		name     string
		status   int
		body     string
		markers  []string
		wantKind AuthErrorKind
	}{
		{
			name:     "bad request body",
			status:   http.StatusBadRequest,
			body:     `{"error":"invalid_grant","error_description":"authorization code code-secret-400 token token-secret-400"}`,
			markers:  []string{"code-secret-400", "token-secret-400"},
			wantKind: ErrKindReauthRequired,
		},
		{
			name:     "unauthorized body",
			status:   http.StatusUnauthorized,
			body:     `{"error":"invalid_client","error_description":"client_secret secret-401 token token-secret-401"}`,
			markers:  []string{"secret-401", "token-secret-401"},
			wantKind: ErrKindClientRequired,
		},
		{
			name:     "server error body",
			status:   http.StatusInternalServerError,
			body:     `authorization code code-secret-500 token token-secret-500`,
			markers:  []string{"code-secret-500", "token-secret-500"},
			wantKind: ErrKindTransient,
		},
		{
			name:     "unknown error code body",
			status:   http.StatusBadRequest,
			body:     `{"error":"raw-error-code-marker","error_description":"raw-description-marker"}`,
			markers:  []string{"raw-error-code-marker", "raw-description-marker"},
			wantKind: ErrKindConfiguration,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := startTLSOAuthTestServer(t, newOAuthScript().handle("/token", oauthScriptResponse{
				Status:  tc.status,
				Body:    tc.body,
				Headers: map[string]string{"Content-Type": "application/json"},
			}))
			_, err := ExchangeCode(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "auth-code", tokenTestRedirectURI, "verifier", auth)
			requireAuthErrorKind(t, err, tc.wantKind)
			for _, marker := range tc.markers {
				if !strings.Contains(tc.body, marker) {
					t.Fatalf("test body does not contain marker %q", marker)
				}
				if strings.Contains(err.Error(), marker) {
					t.Fatalf("token error leaked body marker %q: %v", marker, err)
				}
			}
		})
	}

	t.Run("refresh error body is sanitized", func(t *testing.T) {
		t.Parallel()
		const marker = "refresh-error-secret-marker"
		server := startTLSOAuthTestServer(t, newOAuthScript().handle("/token", oauthScriptResponse{
			Status:  http.StatusBadRequest,
			Body:    `{"error":"invalid_grant","error_description":"` + marker + `"}`,
			Headers: map[string]string{"Content-Type": "application/json"},
		}))
		_, err := RefreshToken(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "refresh-token", nil, auth)
		requireAuthErrorKind(t, err, ErrKindReauthRequired)
		if strings.Contains(err.Error(), marker) {
			t.Fatalf("refresh error leaked body: %v", err)
		}
	})

	t.Run("revocation error body is sanitized", func(t *testing.T) {
		t.Parallel()
		const marker = "revocation-error-secret-marker"
		server := startTLSOAuthTestServer(t, newOAuthScript().handle("/revoke", oauthScriptResponse{
			Status:  http.StatusBadRequest,
			Body:    `{"error":"invalid_request","error_description":"` + marker + `"}`,
			Headers: map[string]string{"Content-Type": "application/json"},
		}))
		err := RevokeToken(context.Background(), server.Client, server.URL+"/revoke", "refresh-token", "refresh_token", ClientAuth{ClientID: "revoke-client", RevocationAuthMethod: authMethodNone})
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if strings.Contains(err.Error(), marker) {
			t.Fatalf("revocation error leaked body: %v", err)
		}
	})
}

func TestTokenResponseValidation(t *testing.T) {
	t.Parallel()

	auth := ClientAuth{ClientID: "validation-client", TokenEndpointAuthMethod: authMethodNone}
	base := map[string]any{
		"access_token": "access-token-marker",
		"token_type":   "Bearer",
	}
	cases := []struct {
		name string
		body string
	}{
		{name: "malformed JSON", body: `{`},
		{name: "missing access token", body: `{"token_type":"Bearer"}`},
		{name: "missing token type", body: `{"access_token":"access-token-marker"}`},
		{name: "non-bearer token type", body: `{"access_token":"access-token-marker","token_type":"mac"}`},
		{name: "invalid expires_in", body: `{"access_token":"access-token-marker","token_type":"Bearer","expires_in":"soon"}`},
		{name: "negative expires_in", body: `{"access_token":"access-token-marker","token_type":"Bearer","expires_in":-1}`},
		{name: "whitespace in access token", body: `{"access_token":"access token","token_type":"Bearer"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := startTLSOAuthTestServer(t, newOAuthScript().handle("/token", oauthScriptResponse{
				Body:    tc.body,
				Headers: map[string]string{"Content-Type": "application/json"},
			}))
			_, err := ExchangeCode(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "code", tokenTestRedirectURI, "verifier", auth)
			requireAuthErrorKind(t, err, ErrKindConfiguration)
		})
	}

	t.Run("missing expires_in yields nil expiry", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handleJSON("/token", base))
		response, err := ExchangeCode(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "code", tokenTestRedirectURI, "verifier", auth)
		if err != nil {
			t.Fatalf("ExchangeCode: %v", err)
		}
		if response.AccessToken != "access-token-marker" || response.TokenType != "Bearer" || response.ExpiresIn != nil {
			t.Fatalf("TokenResponse = %+v", response)
		}
	})

	t.Run("oversized response rejected without body leak", func(t *testing.T) {
		t.Parallel()
		const marker = "oversized-token-marker"
		server := startTLSOAuthTestServer(t, newOAuthScript().handle("/token", oauthScriptResponse{
			Body: marker + strings.Repeat("x", maxTokenResponseBytes),
		}))
		_, err := ExchangeCode(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "code", tokenTestRedirectURI, "verifier", auth)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if strings.Contains(err.Error(), marker) {
			t.Fatalf("oversized token response leaked body: %v", err)
		}
	})

	t.Run("oversized error responses preserve status classification", func(t *testing.T) {
		t.Parallel()
		const marker = "oversized-error-marker"
		cases := []struct {
			name     string
			status   int
			wantKind AuthErrorKind
		}{
			{name: "server error", status: http.StatusServiceUnavailable, wantKind: ErrKindTransient},
			{name: "rate limited", status: http.StatusTooManyRequests, wantKind: ErrKindTransient},
			{name: "request timeout", status: http.StatusRequestTimeout, wantKind: ErrKindTransient},
			{name: "unauthorized", status: http.StatusUnauthorized, wantKind: ErrKindReauthRequired},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				server := startTLSOAuthTestServer(t, newOAuthScript().handle("/token", oauthScriptResponse{
					Status: tc.status,
					Body:   marker + strings.Repeat("x", maxTokenResponseBytes),
				}))
				_, err := ExchangeCode(context.Background(), server.Client, server.URL+"/token", tokenTestResource, "code", tokenTestRedirectURI, "verifier", auth)
				requireAuthErrorKind(t, err, tc.wantKind)
				if strings.Contains(err.Error(), marker) {
					t.Fatalf("oversized error response leaked body: %v", err)
				}
			})
		}
	})
}

func TestRevokeToken(t *testing.T) {
	t.Parallel()

	const tokenMarker = "refresh-token-marker"

	t.Run("uses separately negotiated revocation method and endpoint", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handle("/revoke", oauthScriptResponse{Status: http.StatusOK}))
		meta := tokenTestMeta(server)
		meta.TokenEndpointAuthMethodsSupported = []string{authMethodClientSecretBasic}
		meta.RevocationEndpointAuthMethodsSupported = []string{authMethodClientSecretPost}
		rec := ClientRecord{
			Version:      recordVersion,
			Issuer:       server.URL,
			Source:       ClientSourceDCR,
			ClientID:     "revoke-client",
			ClientSecret: "revoke-secret-marker",
			RedirectURI:  tokenTestRedirectURI,
		}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		if auth.TokenEndpointAuthMethod != authMethodClientSecretBasic || auth.RevocationAuthMethod != authMethodClientSecretPost {
			t.Fatalf("ClientAuthFor = %+v", auth)
		}
		if err := RevokeToken(context.Background(), server.Client, meta.RevocationEndpoint, tokenMarker, "refresh_token", auth); err != nil {
			t.Fatalf("RevokeToken: %v", err)
		}

		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("revocation requests = %d, want 1", len(requests))
		}
		form := tokenTestRequireFormRequest(t, requests[0], "/revoke")
		if authHeader := requests[0].Header.Get("Authorization"); authHeader != "" {
			t.Fatalf("post revocation auth sent Authorization header %q", authHeader)
		}
		tokenTestAssertForm(t, form, map[string]string{
			"token":           tokenMarker,
			"token_type_hint": "refresh_token",
			"client_id":       "revoke-client",
			"client_secret":   "revoke-secret-marker",
		})
	})

	t.Run("basic revocation auth omits hint when empty", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handle("/revoke", oauthScriptResponse{Status: http.StatusOK}))
		meta := tokenTestMeta(server)
		meta.RevocationEndpointAuthMethodsSupported = []string{authMethodClientSecretBasic}
		rec := ClientRecord{
			Version:      recordVersion,
			Issuer:       server.URL,
			Source:       ClientSourceDCR,
			ClientID:     "revoke-basic-client",
			ClientSecret: "revoke-basic-secret",
			RedirectURI:  tokenTestRedirectURI,
		}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		if err := RevokeToken(context.Background(), server.Client, meta.RevocationEndpoint, tokenMarker, "", auth); err != nil {
			t.Fatalf("RevokeToken: %v", err)
		}

		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("revocation requests = %d, want 1", len(requests))
		}
		form := tokenTestRequireFormRequest(t, requests[0], "/revoke")
		clientID, clientSecret := tokenTestBasicCredentials(t, requests[0].Header.Get("Authorization"))
		if clientID != "revoke-basic-client" || clientSecret != "revoke-basic-secret" {
			t.Fatalf("Basic credentials = %q:%q", clientID, clientSecret)
		}
		tokenTestAssertForm(t, form, map[string]string{
			"token": tokenMarker,
		})
	})

	t.Run("public revocation auth sends client id only", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handle("/revoke", oauthScriptResponse{Status: http.StatusOK}))
		meta := tokenTestMeta(server)
		meta.RevocationEndpointAuthMethodsSupported = []string{authMethodNone}
		rec := ClientRecord{
			Version:     recordVersion,
			Issuer:      server.URL,
			Source:      ClientSourceDCR,
			ClientID:    "revoke-public-client",
			RedirectURI: tokenTestRedirectURI,
		}
		auth, err := ClientAuthFor(meta, rec, Config{})
		if err != nil {
			t.Fatalf("ClientAuthFor: %v", err)
		}
		if err := RevokeToken(context.Background(), server.Client, meta.RevocationEndpoint, tokenMarker, "refresh_token", auth); err != nil {
			t.Fatalf("RevokeToken: %v", err)
		}

		requests := server.Requests()
		if len(requests) != 1 {
			t.Fatalf("revocation requests = %d, want 1", len(requests))
		}
		form := tokenTestRequireFormRequest(t, requests[0], "/revoke")
		if authHeader := requests[0].Header.Get("Authorization"); authHeader != "" {
			t.Fatalf("public revocation auth sent Authorization header %q", authHeader)
		}
		tokenTestAssertForm(t, form, map[string]string{
			"token":           tokenMarker,
			"token_type_hint": "refresh_token",
			"client_id":       "revoke-public-client",
		})
	})
}
