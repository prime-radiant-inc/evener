package mcpauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	storeTestIssuer        = "https://issuer.example.test/tenant/one"
	storeTestOtherIssuer   = "https://other-issuer.example.test/tenant/two"
	storeTestEndpoint      = "https://mcp.example.test/secret-server-path"
	storeTestOtherEndpoint = "https://other.example.test/other-path"
	storeTestRedirectURI   = "http://127.0.0.1:18901/mcp-oauth/callback"
	storeTestOtherRedirect = "https://client.example.test/callback"
)

func newStoreTestRoot(t *testing.T) (*Store, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "mcp-oauth")
	store, err := OpenStore(root)
	if err != nil {
		t.Fatalf("OpenStore: %v", err)
	}
	return store, root
}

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

func saveStoreTestToken(t *testing.T, store *Store, record TokenRecord) {
	t.Helper()
	lock, err := store.AcquireTokenLock(context.Background(), record.Issuer, record.Endpoint)
	if err != nil {
		t.Fatalf("AcquireTokenLock: %v", err)
	}
	defer lock.Unlock()
	if err := lock.Save(record); err != nil {
		t.Fatalf("TokenLock.Save: %v", err)
	}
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

	t.Run("list all, offline list works across endpoints and record kinds", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)

		tokenA := storeTestTokenRecord(storeTestIssuer, storeTestEndpoint)
		tokenB := storeTestTokenRecord(storeTestOtherIssuer, storeTestEndpoint)
		tokenC := storeTestTokenRecord(storeTestIssuer, storeTestOtherEndpoint)
		saveStoreTestToken(t, store, tokenA)
		saveStoreTestToken(t, store, tokenB)
		saveStoreTestToken(t, store, tokenC)

		all, err := store.ListAllTokens()
		if err != nil {
			t.Fatalf("ListAllTokens: %v", err)
		}
		if len(all) != 3 {
			t.Fatalf("ListAllTokens returned %d records, want 3", len(all))
		}
		seen := map[string]bool{}
		for _, record := range all {
			seen[record.Issuer+"|"+record.Endpoint] = true
		}
		for _, key := range []string{
			storeTestIssuer + "|" + storeTestEndpoint,
			storeTestOtherIssuer + "|" + storeTestEndpoint,
			storeTestIssuer + "|" + storeTestOtherEndpoint,
		} {
			if !seen[key] {
				t.Fatalf("ListAllTokens missing %q: %v", key, seen)
			}
		}

		if err := store.SaveChallenge(storeTestChallengeRecord(storeTestEndpoint)); err != nil {
			t.Fatalf("SaveChallenge endpoint A: %v", err)
		}
		if err := store.SaveChallenge(storeTestChallengeRecord(storeTestOtherEndpoint)); err != nil {
			t.Fatalf("SaveChallenge endpoint B: %v", err)
		}
		challenges, err := store.ListChallenges()
		if err != nil {
			t.Fatalf("ListChallenges: %v", err)
		}
		if len(challenges) != 2 {
			t.Fatalf("ListChallenges returned %d records, want 2", len(challenges))
		}

		if err := store.SaveClient(storeTestClientRecord(storeTestIssuer, storeTestRedirectURI)); err != nil {
			t.Fatalf("SaveClient A: %v", err)
		}
		if err := store.SaveClient(storeTestClientRecord(storeTestIssuer, storeTestOtherRedirect)); err != nil {
			t.Fatalf("SaveClient B: %v", err)
		}
		clients, err := store.ListClients()
		if err != nil {
			t.Fatalf("ListClients: %v", err)
		}
		if len(clients) != 2 {
			t.Fatalf("ListClients returned %d records, want 2", len(clients))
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
		if _, err := store.ListChallenges(); err == nil {
			t.Fatal("ListChallenges accepted a mode 0644 record")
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
		if _, err := store.ListClients(); err == nil {
			t.Fatal("ListClients accepted a mode 0644 record")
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
				if _, err := store.ListChallenges(); err == nil {
					t.Fatal("ListChallenges accepted invalid challenge record")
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
				if _, err := store.ListClients(); err == nil {
					t.Fatal("ListClients accepted invalid client record")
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
	select {
	case <-contention:
	case <-time.After(2 * time.Second):
		t.Fatal("AcquireTokenLock did not contend for a held lock")
	}
	select {
	case res := <-results:
		t.Fatalf("AcquireTokenLock returned while lock was held: lock=%v err=%v", res.lock, res.err)
	default:
	}

	lock1.Unlock()
	var lock2 *TokenLock
	select {
	case res := <-results:
		if res.err != nil || res.lock == nil {
			t.Fatalf("AcquireTokenLock after unlock = (%v, %v), want acquired", res.lock, res.err)
		}
		lock2 = res.lock
	case <-time.After(2 * time.Second):
		t.Fatal("AcquireTokenLock did not acquire after unlock")
	}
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
	start := time.Now()
	canceledLock, err := store2.AcquireTokenLock(canceled, storeTestIssuer, storeTestEndpoint)
	if err == nil || canceledLock != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("AcquireTokenLock(canceled) = (%v, %v), want context.Canceled", canceledLock, err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("AcquireTokenLock(canceled) took %s, want prompt return", elapsed)
	}

	cancelResults := make(chan acquireResult, 1)
	waitCanceled, cancelWhileWaiting := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelWhileWaiting()
	go func() {
		lock, err := store2.AcquireTokenLock(waitCanceled, storeTestIssuer, storeTestEndpoint)
		cancelResults <- acquireResult{lock: lock, err: err}
	}()
	select {
	case <-contention:
	case <-time.After(2 * time.Second):
		t.Fatal("AcquireTokenLock did not contend before cancellation")
	}
	cancelWhileWaiting()
	select {
	case res := <-cancelResults:
		if res.err == nil || res.lock != nil || !errors.Is(res.err, context.Canceled) {
			t.Fatalf("canceled waiting AcquireTokenLock = (%v, %v), want context.Canceled", res.lock, res.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiting AcquireTokenLock did not return promptly after cancellation")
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
		for _, secret := range []string{looseToken.AccessToken, looseToken.RefreshToken, looseToken.ClientID} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("fingerprint error leaked record content %q: %v", secret, err)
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
		for _, secret := range []string{looseChallenge.ConfigFingerprint, looseChallenge.ResourceMetadataURL} {
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("fingerprint error leaked challenge content %q: %v", secret, err)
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

	stateDir := filepath.Join("var", "state", "session")
	if got, want := StoreRootForStateDir(stateDir), filepath.Join(stateDir, "mcp-oauth"); got != want {
		t.Fatalf("StoreRootForStateDir = %q, want %q", got, want)
	}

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
