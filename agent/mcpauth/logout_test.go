package mcpauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"primeradiant.com/evener/internal/testwait"
)

func logoutTestTokenRecord(tokenEndpoint, revocationEndpoint, issuer, endpoint string) TokenRecord {
	record := tokenManagerTestRecord(tokenEndpoint, issuer, endpoint)
	record.RevocationEndpoint = revocationEndpoint
	record.AccessToken = "secret-access-token-marker"
	record.RefreshToken = "secret-refresh-token-marker"
	return record
}

func assertNoSecretMarkers(t *testing.T, text string, markers ...string) {
	t.Helper()
	for _, marker := range markers {
		if strings.Contains(text, marker) {
			t.Fatalf("text leaked marker %q: %s", marker, text)
		}
	}
}

func walkStoreFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		files = append(files, path)
		return nil
	})
	if err != nil {
		t.Fatalf("walk store root: %v", err)
	}
	return files
}

func TestTokenManager_Logout(t *testing.T) {
	t.Parallel()

	t.Run("absent endpoint is idempotent success", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		manager := NewTokenManager(store, ManagerOptions{})
		for range 2 {
			result, err := manager.Logout(context.Background(), tokenManagerTestEndpoint)
			if err != nil {
				t.Fatalf("Logout: %v", err)
			}
			if result.Removed || result.Warning != "" {
				t.Fatalf("result = %+v, want zero result", result)
			}
		}
	})

	t.Run("revokes refresh token and leaves cached clients", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().handle("/revoke", oauthScriptResponse{Status: http.StatusOK})
		server := startTLSOAuthTestServer(t, script)
		store, _ := newStoreTestRoot(t)
		record := logoutTestTokenRecord(server.URL+"/token", server.URL+"/revoke", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveStoreTestToken(t, store, record)
		challenge := storeTestChallengeRecord(record.Endpoint)
		if err := store.SaveChallenge(challenge); err != nil {
			t.Fatalf("SaveChallenge: %v", err)
		}
		clientRecord := storeTestClientRecord(tokenManagerTestIssuer, tokenManagerTestRedirect)
		clientRecord.ClientID = record.ClientID
		if err := store.SaveClient(clientRecord); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		manager := NewTokenManager(store, ManagerOptions{HTTPClient: server.Client})
		result, err := manager.Logout(context.Background(), record.Endpoint)
		if err != nil {
			t.Fatalf("Logout: %v", err)
		}
		if !result.Removed {
			t.Fatal("Logout reported Removed=false for a stored credential")
		}
		if result.Warning != "" {
			t.Fatalf("Logout warning = %q, want empty on successful revocation", result.Warning)
		}
		requests := server.Requests()
		if len(requests) != 1 || requests[0].Path != "/revoke" {
			t.Fatalf("revocation requests = %+v, want one POST to /revoke", requests)
		}
		form, err := url.ParseQuery(string(requests[0].Body))
		if err != nil {
			t.Fatalf("parse revocation form: %v", err)
		}
		if form.Get("token") != record.RefreshToken {
			t.Fatalf("revocation token = %q, want refresh token", form.Get("token"))
		}
		if form.Get("token_type_hint") != "refresh_token" {
			t.Fatalf("token_type_hint = %q, want refresh_token", form.Get("token_type_hint"))
		}
		if form.Get("client_id") != record.ClientID {
			t.Fatalf("client_id = %q, want %q", form.Get("client_id"), record.ClientID)
		}
		if _, found, err := store.LoadToken(record.Issuer, record.Endpoint); err != nil || found {
			t.Fatalf("LoadToken after Logout: found=%v, err=%v, want absent", found, err)
		}
		if _, found, err := store.LoadChallenge(record.Endpoint); err != nil || found {
			t.Fatalf("LoadChallenge after Logout: found=%v, err=%v, want absent", found, err)
		}
		if _, found, err := store.LoadClient(clientRecord.Issuer, clientRecord.RedirectURI); err != nil || !found {
			t.Fatalf("LoadClient after Logout: found=%v, err=%v, want cached client retained", found, err)
		}
	})

	t.Run("revocation failure returns sanitized warning and removes local files", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().handle("/revoke", oauthScriptResponse{
			Status: http.StatusInternalServerError,
			Body:   "revocation server secret-error-body-marker",
		})
		server := startTLSOAuthTestServer(t, script)
		store, _ := newStoreTestRoot(t)
		record := logoutTestTokenRecord(server.URL+"/token", server.URL+"/revoke", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveStoreTestToken(t, store, record)
		if err := store.SaveChallenge(storeTestChallengeRecord(record.Endpoint)); err != nil {
			t.Fatalf("SaveChallenge: %v", err)
		}
		manager := NewTokenManager(store, ManagerOptions{HTTPClient: server.Client})
		result, err := manager.Logout(context.Background(), record.Endpoint)
		if err != nil {
			t.Fatalf("Logout: %v", err)
		}
		if !result.Removed {
			t.Fatal("Logout reported Removed=false despite removing local credentials")
		}
		if result.Warning == "" {
			t.Fatal("Logout warning is empty after revocation failure")
		}
		assertNoSecretMarkers(t, result.Warning, "secret-access-token-marker", "secret-refresh-token-marker", "secret-error-body-marker")
		if requests := server.Requests(); len(requests) != 1 || requests[0].Path != "/revoke" {
			t.Fatalf("revocation requests = %+v, want one POST to /revoke", requests)
		}
		if _, found, err := store.LoadToken(record.Issuer, record.Endpoint); err != nil || found {
			t.Fatalf("LoadToken after Logout: found=%v, err=%v, want absent", found, err)
		}
		if _, found, err := store.LoadChallenge(record.Endpoint); err != nil || found {
			t.Fatalf("LoadChallenge after Logout: found=%v, err=%v, want absent", found, err)
		}
	})

	for _, tc := range []struct {
		name    string
		mutate  func(*TokenRecord)
		cfg     *Config
		secrets []string
	}{
		{
			name:   "unsupported revocation method yields warning without request",
			mutate: func(r *TokenRecord) { r.RevocationAuthMethod = "private_key_jwt" },
		},
		{
			name:   "missing revocation auth method yields warning without request",
			mutate: func(r *TokenRecord) { r.RevocationAuthMethod = "" },
		},
		{
			name: "config-source confidential logout without config secret warns and removes locally",
			mutate: func(r *TokenRecord) {
				r.ClientID = "config-client"
				r.ClientSource = ClientSourceConfig
				r.TokenEndpointAuthMethod = authMethodClientSecretBasic
				r.RevocationAuthMethod = authMethodClientSecretBasic
			},
		},
		{
			name: "config-source logout ignores config secret for another client id",
			mutate: func(r *TokenRecord) {
				r.ClientID = "config-client"
				r.ClientSource = ClientSourceConfig
				r.TokenEndpointAuthMethod = authMethodClientSecretBasic
				r.RevocationAuthMethod = authMethodClientSecretBasic
			},
			cfg:     &Config{ClientID: "other-client", ClientSecret: "mismatched-config-secret-marker"},
			secrets: []string{"mismatched-config-secret-marker"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server := startTLSOAuthTestServer(t, newOAuthScript().handle("/revoke", oauthScriptResponse{Status: http.StatusOK}))
			store, _ := newStoreTestRoot(t)
			record := logoutTestTokenRecord(server.URL+"/token", server.URL+"/revoke", tokenManagerTestIssuer, tokenManagerTestEndpoint)
			tc.mutate(&record)
			saveStoreTestToken(t, store, record)
			manager := NewTokenManager(store, ManagerOptions{HTTPClient: server.Client})
			var (
				result LogoutResult
				err    error
			)
			if tc.cfg != nil {
				result, err = manager.LogoutWithConfig(context.Background(), record.Endpoint, *tc.cfg)
			} else {
				result, err = manager.Logout(context.Background(), record.Endpoint)
			}
			if err != nil {
				t.Fatalf("Logout: %v", err)
			}
			if !result.Removed || result.Warning == "" {
				t.Fatalf("Logout result = %+v, want Removed=true and non-empty Warning", result)
			}
			assertNoSecretMarkers(t, result.Warning, append([]string{"secret-access-token-marker", "secret-refresh-token-marker"}, tc.secrets...)...)
			if requests := server.Requests(); len(requests) != 0 {
				t.Fatalf("revocation requests = %+v, want none", requests)
			}
			if _, found, loadErr := store.LoadToken(record.Issuer, record.Endpoint); loadErr != nil || found {
				t.Fatalf("LoadToken after Logout: found=%v, err=%v, want absent", found, loadErr)
			}
		})
	}

	t.Run("config-source confidential client revokes with config secret", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().handle("/revoke", oauthScriptResponse{Status: http.StatusOK})
		server := startTLSOAuthTestServer(t, script)
		store, _ := newStoreTestRoot(t)
		record := logoutTestTokenRecord(server.URL+"/token", server.URL+"/revoke", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		record.ClientID = "config-client"
		record.ClientSource = ClientSourceConfig
		record.TokenEndpointAuthMethod = authMethodClientSecretBasic
		record.RevocationAuthMethod = authMethodClientSecretBasic
		saveStoreTestToken(t, store, record)
		manager := NewTokenManager(store, ManagerOptions{HTTPClient: server.Client})
		cfg := Config{ClientID: "config-client", ClientSecret: "config-client-secret-marker"}
		result, err := manager.LogoutWithConfig(context.Background(), record.Endpoint, cfg)
		if err != nil {
			t.Fatalf("LogoutWithConfig: %v", err)
		}
		if !result.Removed {
			t.Fatal("LogoutWithConfig reported Removed=false")
		}
		if result.Warning != "" {
			t.Fatalf("LogoutWithConfig warning = %q, want empty", result.Warning)
		}
		assertNoSecretMarkers(t, result.Warning, "config-client-secret-marker", "secret-access-token-marker", "secret-refresh-token-marker")
		requests := server.Requests()
		if len(requests) != 1 || requests[0].Path != "/revoke" {
			t.Fatalf("revocation requests = %+v, want one POST to /revoke", requests)
		}
		clientID, clientSecret := tokenTestBasicCredentials(t, requests[0].Header.Get("Authorization"))
		if clientID != "config-client" || clientSecret != "config-client-secret-marker" {
			t.Fatalf("Basic credentials = %q/%q, want config client credentials", clientID, clientSecret)
		}
		form, err := url.ParseQuery(string(requests[0].Body))
		if err != nil {
			t.Fatalf("parse revocation form: %v", err)
		}
		if form.Get("token") != record.RefreshToken {
			t.Fatalf("revocation token = %q, want refresh token", form.Get("token"))
		}
		if form.Get("token_type_hint") != "refresh_token" {
			t.Fatalf("token_type_hint = %q, want refresh_token", form.Get("token_type_hint"))
		}
		if _, found, err := store.LoadToken(record.Issuer, record.Endpoint); err != nil || found {
			t.Fatalf("LoadToken after LogoutWithConfig: found=%v, err=%v, want absent", found, err)
		}
	})

	t.Run("DCR logout uses stored client secret over config", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().handle("/revoke", oauthScriptResponse{Status: http.StatusOK})
		server := startTLSOAuthTestServer(t, script)
		store, _ := newStoreTestRoot(t)
		record := logoutTestTokenRecord(server.URL+"/token", server.URL+"/revoke", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		record.ClientID = "dcr-client"
		record.ClientSource = ClientSourceDCR
		record.RedirectURI = tokenManagerTestRedirect
		record.TokenEndpointAuthMethod = authMethodClientSecretBasic
		record.RevocationAuthMethod = authMethodClientSecretBasic
		saveStoreTestToken(t, store, record)
		expiresAt := tokenManagerTestNow.Add(time.Hour)
		clientRecord := storeTestClientRecord(record.Issuer, tokenManagerTestRedirect)
		clientRecord.ClientID = "dcr-client"
		clientRecord.ClientSecret = "dcr-stored-secret-marker"
		clientRecord.ClientSecretExpiresAt = &expiresAt
		if err := store.SaveClient(clientRecord); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient: server.Client,
			Now:        func() time.Time { return tokenManagerTestNow },
		})
		cfg := Config{ClientID: "dcr-client", ClientSecret: "config-should-not-be-used-marker"}
		result, err := manager.LogoutWithConfig(context.Background(), record.Endpoint, cfg)
		if err != nil {
			t.Fatalf("LogoutWithConfig: %v", err)
		}
		if !result.Removed {
			t.Fatal("LogoutWithConfig reported Removed=false")
		}
		if result.Warning != "" {
			t.Fatalf("LogoutWithConfig warning = %q, want empty", result.Warning)
		}
		requests := server.Requests()
		if len(requests) != 1 || requests[0].Path != "/revoke" {
			t.Fatalf("revocation requests = %+v, want one POST to /revoke", requests)
		}
		clientID, clientSecret := tokenTestBasicCredentials(t, requests[0].Header.Get("Authorization"))
		if clientID != "dcr-client" || clientSecret != "dcr-stored-secret-marker" {
			t.Fatalf("Basic credentials = %q/%q, want cached DCR client secret", clientID, clientSecret)
		}
		if _, found, err := store.LoadToken(record.Issuer, record.Endpoint); err != nil || found {
			t.Fatalf("LoadToken after LogoutWithConfig: found=%v, err=%v, want absent", found, err)
		}
	})

	t.Run("local lock failure returns error", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord("https://issuer.example.test/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveStoreTestToken(t, store, record)
		_, lockPath := store.tokenLockPath(record.Issuer, record.Endpoint)
		locksDir := filepath.Dir(lockPath)
		if err := os.RemoveAll(locksDir); err != nil {
			t.Fatalf("remove lock directory: %v", err)
		}
		if err := os.WriteFile(locksDir, []byte("not a directory"), 0o600); err != nil {
			t.Fatalf("replace lock directory with file: %v", err)
		}
		manager := NewTokenManager(store, ManagerOptions{})
		result, err := manager.Logout(context.Background(), record.Endpoint)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if strings.Contains(err.Error(), store.root) || strings.Contains(err.Error(), "not a directory") {
			t.Fatalf("Logout lock error exposed filesystem detail: %v", err)
		}
		if result.Removed {
			t.Fatalf("Logout reported Removed=true despite lock failure: %+v", result)
		}
		if _, found, loadErr := store.LoadToken(record.Issuer, record.Endpoint); loadErr != nil || !found {
			t.Fatalf("LoadToken after failed Logout: found=%v, err=%v, want retained", found, loadErr)
		}
	})

	t.Run("local unlink failure returns error", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord("https://issuer.example.test/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveStoreTestToken(t, store, record)
		tokenDir := store.tokenDir(record.Endpoint)
		if err := os.Chmod(tokenDir, 0o500); err != nil {
			t.Fatalf("chmod token directory: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(tokenDir, 0o700) })
		manager := NewTokenManager(store, ManagerOptions{})
		result, err := manager.Logout(context.Background(), record.Endpoint)
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if strings.Contains(err.Error(), store.root) || strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("Logout unlink error exposed filesystem detail: %v", err)
		}
		if result.Removed {
			t.Fatalf("Logout reported Removed=true despite unlink failure: %+v", result)
		}
		if err := os.Chmod(tokenDir, 0o700); err != nil {
			t.Fatalf("restore token directory permissions: %v", err)
		}
		if _, found, loadErr := store.LoadToken(record.Issuer, record.Endpoint); loadErr != nil || !found {
			t.Fatalf("LoadToken after failed Logout: found=%v, err=%v, want retained", found, loadErr)
		}
	})

	t.Run("LogoutAll removes tokens, challenges, and clients", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)
		firstRecord := tokenManagerTestRecord("https://issuer.example.test/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		firstRecord.AccessToken = "all-access-token-marker"
		firstRecord.RefreshToken = "all-refresh-token-marker"
		secondIssuer := "https://other-issuer.example.test/tenant"
		secondEndpoint := "https://other.example.test/mcp"
		secondRecord := tokenManagerTestRecord("https://other-issuer.example.test/token", secondIssuer, secondEndpoint)
		secondRecord.AccessToken = "second-access-token-marker"
		secondRecord.RefreshToken = "second-refresh-token-marker"
		saveStoreTestToken(t, store, firstRecord)
		saveStoreTestToken(t, store, secondRecord)
		for _, endpoint := range []string{firstRecord.Endpoint, secondRecord.Endpoint} {
			if err := store.SaveChallenge(storeTestChallengeRecord(endpoint)); err != nil {
				t.Fatalf("SaveChallenge: %v", err)
			}
		}
		firstClient := storeTestClientRecord(firstRecord.Issuer, tokenManagerTestRedirect)
		firstClient.ClientSecret = "all-client-secret-marker"
		firstClient.RegistrationAccessToken = "all-registration-token-marker"
		secondClient := storeTestClientRecord(secondIssuer, tokenManagerTestRedirect)
		secondClient.ClientID = "second-client"
		secondClient.ClientSecret = "second-client-secret-marker"
		for _, clientRecord := range []ClientRecord{firstClient, secondClient} {
			if err := store.SaveClient(clientRecord); err != nil {
				t.Fatalf("SaveClient: %v", err)
			}
		}
		manager := NewTokenManager(store, ManagerOptions{})
		result, err := manager.LogoutAll(context.Background())
		if err != nil {
			t.Fatalf("LogoutAll: %v", err)
		}
		if !result.Removed {
			t.Fatal("LogoutAll reported Removed=false")
		}
		if result.Warning != "" {
			t.Fatalf("LogoutAll warning = %q, want empty", result.Warning)
		}
		for _, record := range []TokenRecord{firstRecord, secondRecord} {
			if _, found, loadErr := store.LoadToken(record.Issuer, record.Endpoint); loadErr != nil || found {
				t.Fatalf("token after LogoutAll: found=%v err=%v, want absent", found, loadErr)
			}
		}
		for _, endpoint := range []string{firstRecord.Endpoint, secondRecord.Endpoint} {
			if _, found, loadErr := store.LoadChallenge(endpoint); loadErr != nil || found {
				t.Fatalf("challenge after LogoutAll: found=%v err=%v, want absent", found, loadErr)
			}
		}
		for _, clientRecord := range []ClientRecord{firstClient, secondClient} {
			if _, found, loadErr := store.LoadClient(clientRecord.Issuer, clientRecord.RedirectURI); loadErr != nil || found {
				t.Fatalf("client after LogoutAll: found=%v err=%v, want absent", found, loadErr)
			}
		}
		markers := []string{
			"all-access-token-marker",
			"all-refresh-token-marker",
			"second-access-token-marker",
			"second-refresh-token-marker",
			"all-client-secret-marker",
			"all-registration-token-marker",
			"second-client-secret-marker",
		}
		for _, path := range walkStoreFiles(t, root) {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read remaining store file %s: %v", path, err)
			}
			assertNoSecretMarkers(t, string(data), markers...)
		}
	})

	t.Run("LogoutAll reports revocation warnings and removes everything", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().handle("/revoke", oauthScriptResponse{
			Status: http.StatusInternalServerError,
			Body:   "all revocation secret-error-body-marker",
		})
		server := startTLSOAuthTestServer(t, script)
		store, _ := newStoreTestRoot(t)
		record := logoutTestTokenRecord(server.URL+"/token", server.URL+"/revoke", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveStoreTestToken(t, store, record)
		clientRecord := storeTestClientRecord(record.Issuer, tokenManagerTestRedirect)
		clientRecord.ClientSecret = "all-warning-client-secret-marker"
		if err := store.SaveClient(clientRecord); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		manager := NewTokenManager(store, ManagerOptions{HTTPClient: server.Client})
		result, err := manager.LogoutAll(context.Background())
		if err != nil {
			t.Fatalf("LogoutAll: %v", err)
		}
		if !result.Removed {
			t.Fatal("LogoutAll reported Removed=false")
		}
		if result.Warning == "" {
			t.Fatal("LogoutAll warning is empty after revocation failure")
		}
		assertNoSecretMarkers(t, result.Warning, "secret-access-token-marker", "secret-refresh-token-marker", "all revocation secret-error-body-marker", "all-warning-client-secret-marker")
		if requests := server.Requests(); len(requests) != 1 || requests[0].Path != "/revoke" {
			t.Fatalf("revocation requests = %+v, want one POST to /revoke", requests)
		}
		if _, found, err := store.LoadClient(clientRecord.Issuer, clientRecord.RedirectURI); err != nil || found {
			t.Fatalf("client after LogoutAll: found=%v err=%v, want absent", found, err)
		}
		if _, found, err := store.LoadToken(record.Issuer, record.Endpoint); err != nil || found {
			t.Fatalf("LoadToken after LogoutAll: found=%v, err=%v, want absent", found, err)
		}
	})

	t.Run("LogoutAllWithConfigLookup supplies configured client secret for matching records", func(t *testing.T) {
		t.Parallel()
		const (
			matchedSecret   = "lookup-matched-secret-marker"
			matchedRefresh  = "lookup-matched-refresh-marker"
			unmatchedSecret = "lookup-unmatched-refresh-marker"
		)
		script := newOAuthScript().handle("/revoke", oauthScriptResponse{Status: http.StatusOK})
		server := startTLSOAuthTestServer(t, script)
		store, _ := newStoreTestRoot(t)

		matched := logoutTestTokenRecord(server.URL+"/token", server.URL+"/revoke", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		matched.ClientID = "conf-matched"
		matched.ClientSource = ClientSourceConfig
		matched.RevocationAuthMethod = authMethodClientSecretBasic
		matched.RefreshToken = matchedRefresh
		saveStoreTestToken(t, store, matched)

		unmatched := logoutTestTokenRecord(server.URL+"/token", server.URL+"/revoke", tokenManagerTestIssuer, "https://other.example.test/mcp")
		unmatched.ClientID = "conf-unmatched"
		unmatched.ClientSource = ClientSourceConfig
		unmatched.RevocationAuthMethod = authMethodClientSecretBasic
		unmatched.RefreshToken = unmatchedSecret
		saveStoreTestToken(t, store, unmatched)

		manager := NewTokenManager(store, ManagerOptions{HTTPClient: server.Client})
		result, err := manager.LogoutAllWithConfigLookup(context.Background(), func(canonicalEndpoint, issuer, clientID string) Config {
			if canonicalEndpoint == matched.Endpoint && issuer == matched.Issuer && clientID == matched.ClientID {
				return Config{ClientID: clientID, ClientSecret: matchedSecret}
			}
			return Config{}
		})
		if err != nil {
			t.Fatalf("LogoutAllWithConfigLookup: %v", err)
		}
		if !result.Removed {
			t.Fatal("LogoutAllWithConfigLookup reported Removed=false")
		}
		if result.Warning == "" {
			t.Fatal("expected sanitized revocation warning for unmatched confidential record")
		}
		assertNoSecretMarkers(t, result.Warning, matchedSecret, matchedRefresh, unmatchedSecret)
		requests := server.Requests()
		if len(requests) != 1 || requests[0].Path != "/revoke" {
			t.Fatalf("revocation requests = %+v, want one POST to /revoke for matched record", requests)
		}
		req := &http.Request{Header: requests[0].Header}
		if gotID, gotSecret, ok := req.BasicAuth(); !ok || gotID != matched.ClientID || gotSecret != matchedSecret {
			t.Fatalf("revocation BasicAuth = (%q, %q, ok=%v), want (%q, %q, true)", gotID, gotSecret, ok, matched.ClientID, matchedSecret)
		}
		for _, record := range []TokenRecord{matched, unmatched} {
			if _, found, err := store.LoadToken(record.Issuer, record.Endpoint); err != nil || found {
				t.Fatalf("token after LogoutAllWithConfigLookup: found=%v err=%v, want absent", found, err)
			}
		}
	})

	t.Run("LogoutWithConfig removes valid records and deletes corrupt or loose-mode files", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().handle("/revoke", oauthScriptResponse{Status: http.StatusOK})
		server := startTLSOAuthTestServer(t, script)
		store, root := newStoreTestRoot(t)

		valid := logoutTestTokenRecord(server.URL+"/token", server.URL+"/revoke", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveStoreTestToken(t, store, valid)

		corruptPath := storeTestTokenPath(root, "https://corrupt.example.test", tokenManagerTestEndpoint)
		writeStoreTestRawBytes(t, corruptPath, []byte("{corrupt-json"))

		looseIssuer := "https://loose.example.test"
		loose := logoutTestTokenRecord(server.URL+"/token", server.URL+"/revoke", looseIssuer, tokenManagerTestEndpoint)
		saveStoreTestToken(t, store, loose)
		loosePath := store.tokenPath(looseIssuer, tokenManagerTestEndpoint)
		if err := os.Chmod(loosePath, 0o644); err != nil {
			t.Fatalf("chmod loose token: %v", err)
		}

		challengePath := storeTestChallengePath(root, tokenManagerTestEndpoint)
		writeStoreTestRawBytes(t, challengePath, []byte("{corrupt-challenge"))
		if err := os.Chmod(challengePath, 0o644); err != nil {
			t.Fatalf("chmod loose challenge: %v", err)
		}

		manager := NewTokenManager(store, ManagerOptions{HTTPClient: server.Client})
		result, err := manager.LogoutWithConfig(context.Background(), tokenManagerTestEndpoint, Config{})
		if err != nil {
			t.Fatalf("LogoutWithConfig with corrupt/loose files: %v", err)
		}
		if !result.Removed {
			t.Fatal("LogoutWithConfig reported Removed=false")
		}
		if requests := server.Requests(); len(requests) != 1 || requests[0].Path != "/revoke" {
			t.Fatalf("revocation requests = %+v, want one POST to /revoke for valid token", requests)
		}
		for _, path := range []string{store.tokenPath(valid.Issuer, valid.Endpoint), corruptPath, loosePath, challengePath} {
			if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("file %s still exists after LogoutWithConfig (err=%v)", path, statErr)
			}
		}
	})

	t.Run("LogoutAll removes valid records and deletes corrupt or loose-mode files", func(t *testing.T) {
		t.Parallel()
		script := newOAuthScript().handle("/revoke", oauthScriptResponse{Status: http.StatusOK})
		server := startTLSOAuthTestServer(t, script)
		store, root := newStoreTestRoot(t)

		valid := logoutTestTokenRecord(server.URL+"/token", server.URL+"/revoke", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveStoreTestToken(t, store, valid)
		corruptToken := storeTestTokenPath(root, "https://corrupt.example.test", "https://broken.example.test/mcp")
		writeStoreTestRawBytes(t, corruptToken, []byte("not-json"))
		looseToken := storeTestTokenPath(root, "https://loose.example.test", "https://loose.example.test/mcp")
		writeStoreTestRawBytes(t, looseToken, []byte(`{"version":1}`))
		if err := os.Chmod(looseToken, 0o644); err != nil {
			t.Fatalf("chmod loose token: %v", err)
		}

		if err := store.SaveChallenge(storeTestChallengeRecord(tokenManagerTestEndpoint)); err != nil {
			t.Fatalf("SaveChallenge: %v", err)
		}
		corruptChallenge := storeTestChallengePath(root, "https://broken.example.test/mcp")
		writeStoreTestRawBytes(t, corruptChallenge, []byte("{bad"))
		if err := os.Chmod(corruptChallenge, 0o644); err != nil {
			t.Fatalf("chmod loose challenge: %v", err)
		}

		if err := store.SaveClient(storeTestClientRecord(tokenManagerTestIssuer, tokenManagerTestRedirect)); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		corruptClient := storeTestClientPath(root, "https://corrupt.example.test", tokenManagerTestRedirect)
		writeStoreTestRawBytes(t, corruptClient, []byte("{bad-client"))
		if err := os.Chmod(corruptClient, 0o644); err != nil {
			t.Fatalf("chmod loose client: %v", err)
		}

		manager := NewTokenManager(store, ManagerOptions{HTTPClient: server.Client})
		result, err := manager.LogoutAll(context.Background())
		if err != nil {
			t.Fatalf("LogoutAll with corrupt/loose files: %v", err)
		}
		if !result.Removed {
			t.Fatal("LogoutAll reported Removed=false")
		}
		if requests := server.Requests(); len(requests) != 1 || requests[0].Path != "/revoke" {
			t.Fatalf("revocation requests = %+v, want one POST to /revoke for valid token", requests)
		}
		for _, dir := range []string{"tokens", "challenges", "clients"} {
			if files := walkStoreFiles(t, filepath.Join(root, dir)); len(files) != 0 {
				t.Fatalf("remaining files under %s after LogoutAll: %v", dir, files)
			}
		}
	})

	t.Run("LogoutAll continues cleaning healthy records when one token directory cannot unlink", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)
		blockedEndpoint := "https://blocked.example.test/mcp"
		healthyEndpoint := "https://healthy.example.test/mcp"

		blockedPath := storeTestTokenPath(root, tokenManagerTestIssuer, blockedEndpoint)
		writeStoreTestRawBytes(t, blockedPath, []byte("{corrupt"))
		blockedDir := filepath.Dir(blockedPath)
		if err := os.Chmod(blockedDir, 0o500); err != nil {
			t.Fatalf("chmod blocked token dir: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(blockedDir, 0o700) })

		healthy := tokenManagerTestRecord("https://issuer.example.test/token", tokenManagerTestIssuer, healthyEndpoint)
		saveStoreTestToken(t, store, healthy)
		if err := store.SaveChallenge(storeTestChallengeRecord(healthyEndpoint)); err != nil {
			t.Fatalf("SaveChallenge: %v", err)
		}
		if err := store.SaveClient(storeTestClientRecord(tokenManagerTestIssuer, tokenManagerTestRedirect)); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}

		manager := NewTokenManager(store, ManagerOptions{})
		result, err := manager.LogoutAll(context.Background())
		requireAuthErrorKind(t, err, ErrKindConfiguration)
		if strings.Contains(err.Error(), root) || strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("LogoutAll error exposed filesystem detail: %v", err)
		}
		if !result.Removed {
			t.Fatal("LogoutAll reported Removed=false despite cleaning healthy records")
		}
		if _, found, loadErr := store.LoadToken(healthy.Issuer, healthy.Endpoint); loadErr != nil || found {
			t.Fatalf("healthy token survived LogoutAll: found=%v err=%v", found, loadErr)
		}
		if _, found, loadErr := store.LoadChallenge(healthyEndpoint); loadErr != nil || found {
			t.Fatalf("healthy challenge survived LogoutAll: found=%v err=%v", found, loadErr)
		}
		if _, found, loadErr := store.LoadClient(tokenManagerTestIssuer, tokenManagerTestRedirect); loadErr != nil || found {
			t.Fatalf("client survived LogoutAll: found=%v err=%v", found, loadErr)
		}
	})
}

func requireMCPAuthUnwritableDirEnforced(t *testing.T) {
	t.Helper()
	probeDir := filepath.Join(t.TempDir(), "probe")
	if err := os.MkdirAll(probeDir, 0o700); err != nil {
		t.Fatalf("MkdirAll probe: %v", err)
	}
	if err := os.Chmod(probeDir, 0o500); err != nil {
		t.Fatalf("Chmod probe: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(probeDir, 0o700) })
	probeFile := filepath.Join(probeDir, "check")
	f, err := os.OpenFile(probeFile, os.O_CREATE|os.O_WRONLY, 0o600)
	if err == nil {
		_ = f.Close()
		_ = os.Remove(probeFile)
		t.Skipf("host allows writes into mode-0500 dir (euid=%d)", os.Geteuid())
	}
}

func TestTokenManager_LogoutPropagatesChallengeGenerationErrors(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		logoutAll bool
		symlink   bool
	}{
		{name: "Logout reports error when endpoint generation file write fails"},
		{name: "Logout reports error when endpoint generation file is unsafe symlink", symlink: true},
		{name: "LogoutAll reports error when endpoint generation file is unsafe symlink", logoutAll: true, symlink: true},
		{name: "LogoutAll reports error when endpoint and global generation writes fail", logoutAll: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if !tc.symlink {
				requireMCPAuthUnwritableDirEnforced(t)
			}
			store, root := newStoreTestRoot(t)
			if tc.logoutAll {
				if err := store.SaveChallenge(ChallengeRecord{
					Version:           recordVersion,
					Endpoint:          tokenManagerTestEndpoint,
					ConfigFingerprint: EndpointFingerprint(tokenManagerTestEndpoint, nil),
					ObservedAt:        tokenManagerTestNow,
				}); err != nil {
					t.Fatalf("SaveChallenge: %v", err)
				}
			}
			if tc.symlink {
				outside := filepath.Join(t.TempDir(), "outside.gen")
				if err := os.WriteFile(outside, []byte("1"), 0o600); err != nil {
					t.Fatalf("WriteFile outside: %v", err)
				}
				if err := os.Symlink(outside, store.challengeGenPathForKey(EndpointKey(tokenManagerTestEndpoint))); err != nil {
					t.Fatalf("Symlink genPath: %v", err)
				}
			} else {
				// Pre-create lock files so ChallengeLock acquisition succeeds on read-only locks/.
				lock, err := store.AcquireChallengeLock(context.Background(), tokenManagerTestEndpoint)
				if err != nil {
					t.Fatalf("AcquireChallengeLock: %v", err)
				}
				lock.Unlock()
				locksDir := filepath.Join(root, "locks")
				if err := os.Chmod(locksDir, 0o500); err != nil {
					t.Fatalf("Chmod locksDir 0500: %v", err)
				}
				t.Cleanup(func() { _ = os.Chmod(locksDir, 0o700) })
			}
			mgr := NewTokenManager(store, ManagerOptions{})
			var logoutErr error
			if tc.logoutAll {
				_, logoutErr = mgr.LogoutAll(context.Background())
			} else {
				_, logoutErr = mgr.Logout(context.Background(), tokenManagerTestEndpoint)
			}
			authErr := requireAuthErrorKind(t, logoutErr, ErrKindConfiguration)
			if tc.symlink && !isUnsafeStoreFileError(logoutErr) {
				t.Fatalf("unsafe gen err = %v, want wrapped unsafeStoreFileError", logoutErr)
			}
			if strings.Contains(authErr.Error(), root) {
				t.Fatalf("generation error leaked store root: %v", authErr)
			}
		})
	}
}

func TestTokenManager_LogoutGenerationErrPublishedTreatedAsLive(t *testing.T) {
	store, _ := newStoreTestRoot(t)
	var logBuf bytes.Buffer
	previousLog := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logBuf, nil)))
	t.Cleanup(func() { slog.SetDefault(previousLog) })

	store.syncDir = func(string) error { return errors.New("injected dir sync failure") }
	mgr := NewTokenManager(store, ManagerOptions{})
	if _, err := mgr.Logout(context.Background(), tokenManagerTestEndpoint); err != nil {
		t.Fatalf("Logout failed on fsatomic.ErrPublished generation write: %v", err)
	}
	epGen, err := store.challengeClearGenerationByKey(EndpointKey(tokenManagerTestEndpoint))
	if err != nil || epGen != 1 {
		t.Fatalf("endpoint gen after ErrPublished Logout = (%d, %v), want (1, nil)", epGen, err)
	}
	if _, err := mgr.LogoutAll(context.Background()); err != nil {
		t.Fatalf("LogoutAll failed on fsatomic.ErrPublished generation write: %v", err)
	}
	globalGen, err := store.globalChallengeClearGeneration()
	if err != nil || globalGen != 1 {
		t.Fatalf("global gen after ErrPublished LogoutAll = (%d, %v), want (1, nil)", globalGen, err)
	}
	if logBuf.Len() == 0 {
		t.Fatal("expected durability warning log for fsatomic.ErrPublished generation write")
	}
}

func TestTokenManager_LogoutWaitsForClientLockDuringSecretRotation(t *testing.T) {
	t.Parallel()

	t.Run("concurrent manual client secret rotation waits for client lock before revoking", func(t *testing.T) {
		t.Parallel()
		const (
			clientID    = "manual-logout-rotating-client"
			staleSecret = "stale-logout-secret-marker"
			newSecret   = "rotated-logout-secret-marker"
		)
		var (
			reqMu       sync.Mutex
			seenSecrets []string
		)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/revoke" {
				http.NotFound(w, r)
				return
			}
			id, secret, ok := r.BasicAuth()
			reqMu.Lock()
			seenSecrets = append(seenSecrets, secret)
			reqMu.Unlock()
			if !ok || id != clientID || secret != newSecret {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(srv.Close)

		store, _ := newStoreTestRoot(t)
		staleClient := ClientRecord{
			Version:                 recordVersion,
			Issuer:                  tokenManagerTestIssuer,
			Source:                  ClientSourceManual,
			ClientID:                clientID,
			ClientSecret:            staleSecret,
			RedirectURI:             tokenManagerTestRedirect,
			Endpoint:                tokenManagerTestEndpoint,
			TokenEndpointAuthMethod: authMethodClientSecretBasic,
			RevocationAuthMethod:    authMethodClientSecretBasic,
		}
		if err := store.SaveClient(staleClient); err != nil {
			t.Fatalf("SaveClient(stale): %v", err)
		}
		record := logoutTestTokenRecord(srv.URL+"/token", srv.URL+"/revoke", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		record.ClientID = clientID
		record.ClientSource = ClientSourceManual
		record.TokenEndpointAuthMethod = authMethodClientSecretBasic
		record.RevocationAuthMethod = authMethodClientSecretBasic
		saveStoreTestToken(t, store, record)

		holder, err := store.AcquireManualClientLock(context.Background(), tokenManagerTestIssuer, tokenManagerTestEndpoint, tokenManagerTestRedirect)
		if err != nil {
			t.Fatalf("AcquireClientLock: %v", err)
		}
		defer holder.Unlock()

		contended := make(chan struct{})
		var contendOnce sync.Once
		store.onLockContention = func() { contendOnce.Do(func() { close(contended) }) }

		manager := NewTokenManager(store, ManagerOptions{HTTPClient: srv.Client()})
		type logoutRes struct {
			res LogoutResult
			err error
		}
		done := make(chan logoutRes, 1)
		go func() {
			res, logoutErr := manager.Logout(context.Background(), tokenManagerTestEndpoint)
			done <- logoutRes{res: res, err: logoutErr}
		}()

		select {
		case <-contended:
		case out := <-done:
			t.Fatalf("Logout completed without contending on per-issuer client lock: res=%+v err=%v", out.res, out.err)
		case <-time.After(5 * time.Second):
			t.Fatal("Logout neither contended on per-issuer client lock nor returned")
		}

		rotatedClient := staleClient
		rotatedClient.ClientSecret = newSecret
		if err := holder.Save(rotatedClient); err != nil {
			t.Fatalf("holder.Save(rotated): %v", err)
		}
		holder.Unlock()

		out := <-done
		if out.err != nil {
			t.Fatalf("Logout after client secret rotation failed: %v", out.err)
		}
		if !out.res.Removed || out.res.Warning != "" {
			t.Fatalf("Logout result = %+v, want Removed=true and empty Warning", out.res)
		}
		reqMu.Lock()
		gotSecrets := slices.Clone(seenSecrets)
		reqMu.Unlock()
		if !slices.Equal(gotSecrets, []string{newSecret}) {
			t.Fatalf("revocation endpoint saw client secrets %v, want [%s]", gotSecrets, newSecret)
		}
	})

	t.Run("client lock wait timeout during logout removes local credential with sanitized warning", func(t *testing.T) {
		t.Parallel()
		server := startTLSOAuthTestServer(t, newOAuthScript().handle("/revoke", oauthScriptResponse{Status: http.StatusOK}))
		store, _ := newStoreTestRoot(t)
		clientRec := ClientRecord{
			Version:                 recordVersion,
			Issuer:                  tokenManagerTestIssuer,
			Source:                  ClientSourceManual,
			ClientID:                "manual-logout-timeout-client",
			ClientSecret:            "manual-logout-timeout-secret-marker",
			RedirectURI:             tokenManagerTestRedirect,
			Endpoint:                tokenManagerTestEndpoint,
			TokenEndpointAuthMethod: authMethodClientSecretBasic,
			RevocationAuthMethod:    authMethodClientSecretBasic,
		}
		if err := store.SaveClient(clientRec); err != nil {
			t.Fatalf("SaveClient: %v", err)
		}
		record := logoutTestTokenRecord(server.URL+"/token", server.URL+"/revoke", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		record.ClientID = clientRec.ClientID
		record.ClientSource = ClientSourceManual
		record.TokenEndpointAuthMethod = authMethodClientSecretBasic
		record.RevocationAuthMethod = authMethodClientSecretBasic
		saveStoreTestToken(t, store, record)

		holder, err := store.AcquireManualClientLock(context.Background(), tokenManagerTestIssuer, tokenManagerTestEndpoint, tokenManagerTestRedirect)
		if err != nil {
			t.Fatalf("AcquireClientLock: %v", err)
		}
		defer holder.Unlock()

		manager := NewTokenManager(store, ManagerOptions{
			HTTPClient:      server.Client,
			LockWaitTimeout: 50 * time.Millisecond,
		})
		res, err := manager.Logout(context.Background(), tokenManagerTestEndpoint)
		if err != nil {
			t.Fatalf("Logout on client lock timeout returned error: %v", err)
		}
		if !res.Removed || res.Warning == "" {
			t.Fatalf("Logout result = %+v, want Removed=true and sanitized non-empty Warning", res)
		}
		assertNoSecretMarkers(t, res.Warning, clientRec.ClientSecret, record.AccessToken, record.RefreshToken)
		if got := len(server.Requests()); got != 0 {
			t.Fatalf("revocation endpoint received %d requests on client lock timeout, want 0", got)
		}
		if _, found, loadErr := store.LoadToken(record.Issuer, record.Endpoint); loadErr != nil || found {
			t.Fatalf("LoadToken after logout = (found=%v, err=%v), want absent", found, loadErr)
		}
	})
}

func TestTokenManager_LogoutAllInvalidatesInFlightChallengeWritersWithoutExistingFile(t *testing.T) {
	t.Parallel()

	t.Run("in-flight cold 401 does not resurrect challenge after LogoutAll when no challenge file existed", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()

		asHeld := make(chan struct{})
		releaseAS := make(chan struct{})
		var heldOnce, releaseOnce sync.Once
		unblockAS := func() { releaseOnce.Do(func() { close(releaseAS) }) }
		t.Cleanup(unblockAS)

		var srvURL, endpoint string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/prm":
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srvURL))
			case "/.well-known/oauth-authorization-server":
				heldOnce.Do(func() { close(asHeld) })
				<-releaseAS
				_ = json.NewEncoder(w).Encode(oauthAuthServerMetadataAt(srvURL, srvURL))
			case "/mcp":
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="stale:logoutall"`, srvURL+"/prm"))
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"

		// No challenge file exists before LogoutAll runs.
		if _, found, err := store.LoadChallenge(endpoint); err != nil || found {
			t.Fatalf("unexpected pre-existing challenge: found=%v err=%v", found, err)
		}

		client := transportNewClient(t, store, srv.Client(), endpoint, cfg)
		errCh := make(chan error, 1)
		go func() {
			resp, callErr := client.Get(endpoint)
			if resp != nil {
				closeResponse(resp)
			}
			errCh <- callErr
		}()

		testwait.Receive(t, "the cold 401 to reach the AS metadata fetch", asHeld)

		mgr := NewTokenManager(store, ManagerOptions{HTTPClient: srv.Client()})
		if _, err := mgr.LogoutAll(context.Background()); err != nil {
			t.Fatalf("LogoutAll: %v", err)
		}
		unblockAS()

		requireAuthErrorKind(t, <-errCh, ErrKindNeedsAuth)
		if ch, found, err := store.LoadChallenge(endpoint); err != nil || found {
			t.Fatalf("cold 401 resurrected challenge after LogoutAll: ch=%+v found=%v err=%v", ch, found, err)
		}
	})

	t.Run("in-flight BeginLogin saveProbedChallenge does not resurrect challenge after LogoutAll when no challenge file existed", func(t *testing.T) {
		t.Parallel()
		store := newTestStore(t)
		cfg := transportTestConfig()

		prmHeld := make(chan struct{})
		releasePRM := make(chan struct{})
		var heldOnce, releaseOnce sync.Once
		unblockPRM := func() { releaseOnce.Do(func() { close(releasePRM) }) }
		t.Cleanup(unblockPRM)

		var srvURL, endpoint string
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/prm":
				heldOnce.Do(func() { close(prmHeld) })
				<-releasePRM
				_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpoint, []string{"files:read"}, srvURL))
			case "/.well-known/oauth-authorization-server":
				_ = json.NewEncoder(w).Encode(oauthAuthServerMetadataAt(srvURL, srvURL))
			case "/mcp":
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="probed:logoutall"`, srvURL+"/prm"))
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(srv.Close)
		srvURL = srv.URL
		endpoint = srvURL + "/mcp"

		if _, found, err := store.LoadChallenge(endpoint); err != nil || found {
			t.Fatalf("unexpected pre-existing challenge: found=%v err=%v", found, err)
		}

		service := NewService(store, srv.Client(), func(context.Context, string, string) (ResolvedServer, error) {
			return ResolvedServer{
				Name:        "srv",
				Transport:   "http",
				Endpoint:    endpoint,
				OAuth:       cfg,
				Fingerprint: EndpointFingerprint(endpoint, &cfg),
			}, nil
		})
		service.Now = func() time.Time { return transportTestNow }

		loginErrCh := make(chan error, 1)
		go func() {
			_, loginErr := service.BeginLogin(context.Background(), BeginLoginRequest{Name: "srv"})
			loginErrCh <- loginErr
		}()

		testwait.Receive(t, "BeginLogin to reach PRM discovery", prmHeld)

		mgr := NewTokenManager(store, ManagerOptions{HTTPClient: srv.Client()})
		if _, err := mgr.LogoutAll(context.Background()); err != nil {
			t.Fatalf("LogoutAll: %v", err)
		}
		unblockPRM()

		if loginErr := <-loginErrCh; loginErr != nil {
			t.Fatalf("BeginLogin: %v", loginErr)
		}
		if ch, found, err := store.LoadChallenge(endpoint); err != nil || found {
			t.Fatalf("BeginLogin resurrected challenge after LogoutAll: ch=%+v found=%v err=%v", ch, found, err)
		}
	})
}

func TestTokenManager_LogoutAllSerializesChallengeGenerationCapture(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := newTestStore(t)
	cfg := transportTestConfig()

	// Seed an unrelated endpoint A challenge so LogoutAll holds the global
	// challenge lock while waiting on endpoint A's per-key challenge lock.
	endpointA := "https://endpoint-a.example.test/mcp"
	if err := store.SaveChallenge(storeTestChallengeRecord(endpointA)); err != nil {
		t.Fatalf("SaveChallenge(endpointA): %v", err)
	}

	r1ASHeld := make(chan struct{})
	releaseR1AS := make(chan struct{})
	r2HitBeforeLogoutDone := make(chan struct{})
	r2MCPHeldAfterLogout := make(chan struct{})
	releaseR2MCP := make(chan struct{})
	var (
		r1HeldOnce, r1RelOnce  sync.Once
		r2BeforeOnce           sync.Once
		r2AfterOnce, r2RelOnce sync.Once
		logoutDone             atomic.Bool
		mcpReqs                atomic.Int32
		srvURL, endpointB      string
	)
	unblockR1 := func() { r1RelOnce.Do(func() { close(releaseR1AS) }) }
	unblockR2 := func() { r2RelOnce.Do(func() { close(releaseR2MCP) }) }
	t.Cleanup(unblockR1)
	t.Cleanup(unblockR2)

	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/prm":
			_ = json.NewEncoder(w).Encode(flowTestProtectedResource(endpointB, []string{"files:read"}, srvURL))
		case "/.well-known/oauth-authorization-server":
			if r.URL.Query().Get("stage") == "" && !logoutDone.Load() {
				r1HeldOnce.Do(func() { close(r1ASHeld) })
				<-releaseR1AS
			}
			_ = json.NewEncoder(w).Encode(oauthAuthServerMetadataAt(srvURL, srvURL))
		case "/mcp":
			if mcpReqs.Add(1) == 1 {
				// R1: pre-logout in-flight request.
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="pre:inflight"`, srvURL+"/prm"))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			// R2: request started while LogoutAll is active.
			if !logoutDone.Load() {
				r2BeforeOnce.Do(func() { close(r2HitBeforeLogoutDone) })
				w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="mid:stale"`, srvURL+"/prm"))
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			r2AfterOnce.Do(func() { close(r2MCPHeldAfterLogout) })
			<-releaseR2MCP
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer resource_metadata=%q, scope="post:fresh"`, srvURL+"/prm"))
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	srvURL = srv.URL
	endpointB = srvURL + "/mcp"

	// Endpoint B has no pre-existing challenge file before LogoutAll.
	if _, found, err := store.LoadChallenge(endpointB); err != nil || found {
		t.Fatalf("unexpected pre-existing challenge for endpointB: found=%v err=%v", found, err)
	}

	// R1 starts before LogoutAll and pauses in AS metadata discovery.
	client1 := transportNewClient(t, store, srv.Client(), endpointB, cfg)
	r1ErrCh := make(chan error, 1)
	go func() {
		resp, err := client1.Get(endpointB)
		if resp != nil {
			closeResponse(resp)
		}
		r1ErrCh <- err
	}()
	testwait.Receive(t, "R1 to reach AS discovery", r1ASHeld)

	// Hold endpoint A's per-key challenge lock so LogoutAll blocks inside
	// deleteAllChallengeFiles while holding the exclusive global challenge lock.
	releaseKeyA, err := store.acquireChallengeLockByKey(ctx, EndpointKey(endpointA))
	if err != nil {
		t.Fatalf("acquireChallengeLockByKey(endpointA): %v", err)
	}
	var keyAOnce sync.Once
	unlockKeyA := func() { keyAOnce.Do(releaseKeyA) }
	t.Cleanup(unlockKeyA)

	var contendMu sync.Mutex
	logoutContended := make(chan struct{})
	r2Contended := make(chan struct{})
	var logoutContendOnce, r2ContendOnce sync.Once
	onContend := func() { logoutContendOnce.Do(func() { close(logoutContended) }) }
	store.onLockContention = func() {
		contendMu.Lock()
		fn := onContend
		contendMu.Unlock()
		if fn != nil {
			fn()
		}
	}

	mgr := NewTokenManager(store, ManagerOptions{HTTPClient: srv.Client()})
	logoutErrCh := make(chan error, 1)
	go func() {
		_, lerr := mgr.LogoutAll(ctx)
		logoutErrCh <- lerr
	}()

	testwait.Receive(t, "LogoutAll to contend on the endpointA challenge lock", logoutContended)

	// Launch R2 while LogoutAll still holds globalChallengeLock and has not
	// finished deleting files. R2 must block on generation capture rather than
	// reading a post-logout generation pair mid-logout.
	contendMu.Lock()
	onContend = func() { r2ContendOnce.Do(func() { close(r2Contended) }) }
	contendMu.Unlock()

	client2 := transportNewClient(t, store, srv.Client(), endpointB, cfg)
	r2ErrCh := make(chan error, 1)
	go func() {
		resp, callErr := client2.Get(endpointB)
		if resp != nil {
			closeResponse(resp)
		}
		r2ErrCh <- callErr
	}()

	select {
	case <-r2Contended:
	case <-r2HitBeforeLogoutDone:
		unlockKeyA()
		unblockR1()
		unblockR2()
		<-logoutErrCh
		<-r1ErrCh
		<-r2ErrCh
		ch, found, _ := store.LoadChallenge(endpointB)
		t.Fatalf("R2 captured generation and reached /mcp mid-LogoutAll without serializing (persisted challenge found=%v ch=%+v)", found, ch)
	case <-time.After(5 * time.Second):
		t.Fatal("R2 neither blocked on global challenge lock nor reached /mcp")
	}

	if got, genErr := store.globalChallengeClearGeneration(); genErr != nil || got != 0 {
		t.Fatalf("global challenge clear generation = (%d, %v), want (0, nil) before LogoutAll finishes", got, genErr)
	}

	// Release endpoint A lock so LogoutAll deletes endpointA, bumps global gen,
	// and finishes. Mark logoutDone before R2's /mcp handler runs.
	logoutDone.Store(true)
	unlockKeyA()
	if lerr := <-logoutErrCh; lerr != nil {
		t.Fatalf("LogoutAll: %v", lerr)
	}
	if _, found, loadErr := store.LoadChallenge(endpointA); loadErr != nil || found {
		t.Fatalf("endpointA challenge survived LogoutAll: found=%v err=%v", found, loadErr)
	}

	// Let pre-logout in-flight R1 finish; it must NOT resurrect endpointB's challenge.
	unblockR1()
	requireAuthErrorKind(t, <-r1ErrCh, ErrKindNeedsAuth)
	if ch, found, loadErr := store.LoadChallenge(endpointB); loadErr != nil || found {
		t.Fatalf("pre-logout R1 resurrected challenge after LogoutAll: ch=%+v found=%v err=%v", ch, found, loadErr)
	}

	// Now let post-logout R2 finish; it must record the fresh post-logout challenge.
	testwait.Receive(t, "the post-logout R2 to reach /mcp after LogoutAll finishes", r2MCPHeldAfterLogout)
	unblockR2()
	requireAuthErrorKind(t, <-r2ErrCh, ErrKindNeedsAuth)
	ch, found, loadErr := store.LoadChallenge(endpointB)
	if loadErr != nil || !found {
		t.Fatalf("post-logout R2 failed to record new challenge: ch=%+v found=%v err=%v", ch, found, loadErr)
	}
	if !slices.Contains(ch.Scopes, "post:fresh") || slices.Contains(ch.Scopes, "pre:inflight") || slices.Contains(ch.Scopes, "mid:stale") {
		t.Fatalf("post-logout challenge scopes = %v, want only [post:fresh]", ch.Scopes)
	}
}

func TestTokenManager_LogoutLocksCorruptTokenBeforeDelete(t *testing.T) {
	t.Parallel()
	store, root := newStoreTestRoot(t)
	corruptPath := storeTestTokenPath(root, tokenManagerTestIssuer, tokenManagerTestEndpoint)
	writeStoreTestRawBytes(t, corruptPath, []byte(`{"version":1,"broken":`))

	holder, err := store.AcquireTokenLock(context.Background(), tokenManagerTestIssuer, tokenManagerTestEndpoint)
	if err != nil {
		t.Fatalf("AcquireTokenLock: %v", err)
	}
	contended := make(chan struct{})
	var contendOnce sync.Once
	store.onLockContention = func() { contendOnce.Do(func() { close(contended) }) }

	type logoutOutcome struct {
		res LogoutResult
		err error
	}
	done := make(chan logoutOutcome, 1)
	manager := NewTokenManager(store, ManagerOptions{})
	go func() {
		res, logoutErr := manager.Logout(context.Background(), tokenManagerTestEndpoint)
		done <- logoutOutcome{res: res, err: logoutErr}
	}()

	select {
	case <-contended:
	case out := <-done:
		holder.Unlock()
		t.Fatalf("Logout finished without taking token lock on corrupt token file: res=%+v err=%v", out.res, out.err)
	case <-time.After(3 * time.Second):
		holder.Unlock()
		t.Fatal("Logout neither contended on token lock nor returned")
	}

	// While the lock is held, the corrupt file must still exist on disk.
	if _, statErr := os.Stat(corruptPath); statErr != nil {
		holder.Unlock()
		t.Fatalf("corrupt token file disappeared before token lock was released: %v", statErr)
	}
	holder.Unlock()

	out := <-done
	if out.err != nil {
		t.Fatalf("Logout after unlock failed: %v", out.err)
	}
	if !out.res.Removed {
		t.Fatal("Logout reported Removed=false after deleting corrupt token file")
	}
	if _, statErr := os.Stat(corruptPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("corrupt token file survived Logout (stat err=%v)", statErr)
	}
}

func TestTokenManager_LogoutRemovesTempFiles(t *testing.T) {
	t.Parallel()

	t.Run("LogoutWithConfig removes leftover token and challenge temp files for endpoint", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)
		otherEndpoint := "https://other.example.test/mcp"

		tokenTmp := storeTestTokenPath(root, tokenManagerTestIssuer, tokenManagerTestEndpoint) + ".tmp-crash1"
		writeStoreTestRawBytes(t, tokenTmp, []byte(`{"access_token":"leaked-tmp-access"}`))
		challengeTmp := storeTestChallengePath(root, tokenManagerTestEndpoint) + ".tmp-crash2"
		writeStoreTestRawBytes(t, challengeTmp, []byte(`{"endpoint":"tmp"}`))
		otherChallengeTmp := storeTestChallengePath(root, otherEndpoint) + ".tmp-other"
		writeStoreTestRawBytes(t, otherChallengeTmp, []byte(`{"endpoint":"other"}`))
		clientTmp := storeTestClientPath(root, tokenManagerTestIssuer, tokenManagerTestRedirect) + ".tmp-client"
		writeStoreTestRawBytes(t, clientTmp, []byte(`{"client_secret":"kept-on-single-logout"}`))

		manager := NewTokenManager(store, ManagerOptions{})
		result, err := manager.LogoutWithConfig(context.Background(), tokenManagerTestEndpoint, Config{})
		if err != nil {
			t.Fatalf("LogoutWithConfig: %v", err)
		}
		if !result.Removed {
			t.Fatal("LogoutWithConfig reported Removed=false despite deleting leftover temp files")
		}
		for _, deleted := range []string{tokenTmp, challengeTmp} {
			if _, statErr := os.Stat(deleted); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("temp file %s survived LogoutWithConfig (err=%v)", deleted, statErr)
			}
		}
		for _, kept := range []string{otherChallengeTmp, clientTmp} {
			if _, statErr := os.Stat(kept); statErr != nil {
				t.Fatalf("unrelated temp file %s was removed by single-endpoint LogoutWithConfig (err=%v)", kept, statErr)
			}
		}
	})

	t.Run("LogoutAll removes leftover token, challenge, and client temp files", func(t *testing.T) {
		t.Parallel()
		store, root := newStoreTestRoot(t)

		tokenTmp := storeTestTokenPath(root, tokenManagerTestIssuer, tokenManagerTestEndpoint) + ".tmp-crash1"
		writeStoreTestRawBytes(t, tokenTmp, []byte(`{"access_token":"leaked-tmp-access"}`))
		challengeTmp := storeTestChallengePath(root, tokenManagerTestEndpoint) + ".tmp-crash2"
		writeStoreTestRawBytes(t, challengeTmp, []byte(`{"endpoint":"tmp"}`))
		clientTmp := storeTestClientPath(root, tokenManagerTestIssuer, tokenManagerTestRedirect) + ".tmp-crash3"
		writeStoreTestRawBytes(t, clientTmp, []byte(`{"client_secret":"leaked-tmp-client-secret"}`))

		manager := NewTokenManager(store, ManagerOptions{})
		result, err := manager.LogoutAll(context.Background())
		if err != nil {
			t.Fatalf("LogoutAll: %v", err)
		}
		if !result.Removed {
			t.Fatal("LogoutAll reported Removed=false despite deleting leftover temp files")
		}
		for _, dir := range []string{"tokens", "challenges", "clients"} {
			if files := walkStoreFiles(t, filepath.Join(root, dir)); len(files) != 0 {
				t.Fatalf("remaining files under %s after LogoutAll: %v", dir, files)
			}
		}
	})
}

func TestTokenManager_LogoutManualClientSecretLock(t *testing.T) {
	t.Parallel()

	const rotatedLogoutSecret = "rotated-logout-secret-marker"

	for _, tc := range []struct {
		name            string
		clientID        string
		clientSecret    string
		lockWaitTimeout time.Duration
		rotate          bool
	}{
		{
			name:         "concurrent manual client secret rotation waits for client lock before revoking",
			clientID:     "manual-logout-rotating-client",
			clientSecret: "stale-logout-secret-marker",
			rotate:       true,
		},
		{
			name:            "client lock wait timeout during logout removes local credential with sanitized warning",
			clientID:        "manual-logout-timeout-client",
			clientSecret:    "manual-logout-timeout-secret-marker",
			lockWaitTimeout: 50 * time.Millisecond,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			server, script := newTransportOAuthServer(t)
			script.handle("/revoke", oauthScriptResponse{
				Status: http.StatusOK,
				Before: func(w http.ResponseWriter, r *http.Request) bool {
					if !tc.rotate {
						return false
					}
					id, secret, ok := r.BasicAuth()
					if !ok || id != tc.clientID || secret != rotatedLogoutSecret {
						w.WriteHeader(http.StatusUnauthorized)
						return true
					}
					return false
				},
			})
			store, _ := newStoreTestRoot(t)
			clientRec := ClientRecord{
				Version:                 recordVersion,
				Issuer:                  tokenManagerTestIssuer,
				Source:                  ClientSourceManual,
				ClientID:                tc.clientID,
				ClientSecret:            tc.clientSecret,
				RedirectURI:             tokenManagerTestRedirect,
				Endpoint:                tokenManagerTestEndpoint,
				TokenEndpointAuthMethod: authMethodClientSecretBasic,
				RevocationAuthMethod:    authMethodClientSecretBasic,
			}
			if err := store.SaveClient(clientRec); err != nil {
				t.Fatalf("SaveClient: %v", err)
			}
			record := logoutTestTokenRecord(server.URL+"/token", server.URL+"/revoke", tokenManagerTestIssuer, tokenManagerTestEndpoint)
			record.ClientID = clientRec.ClientID
			record.ClientSource = ClientSourceManual
			record.TokenEndpointAuthMethod = authMethodClientSecretBasic
			record.RevocationAuthMethod = authMethodClientSecretBasic
			saveStoreTestToken(t, store, record)
			holder, err := store.AcquireManualClientLock(context.Background(), tokenManagerTestIssuer, tokenManagerTestEndpoint, tokenManagerTestRedirect)
			if err != nil {
				t.Fatalf("AcquireClientLock: %v", err)
			}
			defer holder.Unlock()
			manager := NewTokenManager(store, ManagerOptions{
				HTTPClient:      server.Client,
				LockWaitTimeout: tc.lockWaitTimeout,
			})

			if tc.rotate {
				contended := newOAuthGate(t)
				store.onLockContention = contended.Reach
				type logoutRes struct {
					res LogoutResult
					err error
				}
				done := make(chan logoutRes, 1)
				go func() {
					res, logoutErr := manager.Logout(context.Background(), tokenManagerTestEndpoint)
					done <- logoutRes{res: res, err: logoutErr}
				}()
				select {
				case <-contended.Reached():
				case out := <-done:
					t.Fatalf("Logout completed without contending on per-issuer client lock: res=%+v err=%v", out.res, out.err)
				case <-time.After(5 * time.Second):
					t.Fatal("Logout neither contended on per-issuer client lock nor returned")
				}
				rotatedClient := clientRec
				rotatedClient.ClientSecret = rotatedLogoutSecret
				if err := holder.Save(rotatedClient); err != nil {
					t.Fatalf("holder.Save(rotated): %v", err)
				}
				holder.Unlock()
				out := <-done
				if out.err != nil {
					t.Fatalf("Logout after client secret rotation failed: %v", out.err)
				}
				if !out.res.Removed || out.res.Warning != "" {
					t.Fatalf("Logout result = %+v, want Removed=true and empty Warning", out.res)
				}
				revokeRequests := server.RequestsAt("/revoke")
				if len(revokeRequests) != 1 {
					t.Fatalf("revocation endpoint received %d requests, want 1", len(revokeRequests))
				}
				id, secret := tokenTestBasicCredentials(t, revokeRequests[0].Header.Get("Authorization"))
				if id != clientRec.ClientID || secret != rotatedLogoutSecret {
					t.Fatalf("revocation endpoint saw client (%q, %q), want (%q, %q)", id, secret, clientRec.ClientID, rotatedLogoutSecret)
				}
				return
			}

			res, err := manager.Logout(context.Background(), tokenManagerTestEndpoint)
			if err != nil {
				t.Fatalf("Logout on client lock timeout returned error: %v", err)
			}
			if !res.Removed || res.Warning == "" {
				t.Fatalf("Logout result = %+v, want Removed=true and sanitized non-empty Warning", res)
			}
			assertNoSecretMarkers(t, res.Warning, clientRec.ClientSecret, record.AccessToken, record.RefreshToken)
			if got := len(server.Requests()); got != 0 {
				t.Fatalf("revocation endpoint received %d requests on client lock timeout, want 0", got)
			}
			if _, found, loadErr := store.LoadToken(record.Issuer, record.Endpoint); loadErr != nil || found {
				t.Fatalf("LoadToken after logout = (found=%v, err=%v), want absent", found, loadErr)
			}
		})
	}
}

func TestTokenManager_LogoutAllInvalidatesInFlightChallengeWriters(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		holdPath       string
		challengeScope string
		start          func(t *testing.T, store *Store, server *oauthTestServer, endpoint string, cfg Config) func() error
		verify         func(t *testing.T, err error)
	}{
		{
			name:           "in-flight cold 401 does not resurrect challenge after LogoutAll when no challenge file existed",
			holdPath:       "/.well-known/oauth-authorization-server",
			challengeScope: "stale:logoutall",
			start: func(t *testing.T, store *Store, server *oauthTestServer, endpoint string, cfg Config) func() error {
				client := transportNewClient(t, store, server.Client, endpoint, cfg)
				done := getAsync(client, endpoint)
				return func() error { return (<-done).err }
			},
			verify: func(t *testing.T, err error) {
				requireAuthErrorKind(t, err, ErrKindNeedsAuth)
			},
		},
		{
			name:           "in-flight BeginLogin saveProbedChallenge does not resurrect challenge after LogoutAll when no challenge file existed",
			holdPath:       "/prm",
			challengeScope: "probed:logoutall",
			start: func(t *testing.T, store *Store, server *oauthTestServer, endpoint string, cfg Config) func() error {
				service := NewService(store, server.Client, func(context.Context, string, string) (ResolvedServer, error) {
					return ResolvedServer{
						Name:        "srv",
						Transport:   "http",
						Endpoint:    endpoint,
						OAuth:       cfg,
						Fingerprint: EndpointFingerprint(endpoint, &cfg),
					}, nil
				})
				service.Now = func() time.Time { return transportTestNow }
				loginErrCh := make(chan error, 1)
				go func() {
					_, loginErr := service.BeginLogin(context.Background(), BeginLoginRequest{Name: "srv"})
					loginErrCh <- loginErr
				}()
				return func() error { return <-loginErrCh }
			},
			verify: func(t *testing.T, err error) {
				if err != nil {
					t.Fatalf("BeginLogin: %v", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			store := newTestStore(t)
			cfg := transportTestConfig()
			server, script := newTransportOAuthServer(t)
			endpoint := server.URL + "/mcp"
			gate := newOAuthGate(t)
			prmResponse := oauthScriptResponse{JSON: flowTestProtectedResource(endpoint, []string{"files:read"}, server.URL)}
			asResponse := oauthScriptResponse{JSON: oauthAuthServerMetadataAt(server.URL, server.URL)}
			if tc.holdPath == "/prm" {
				prmResponse.Before = func(_ http.ResponseWriter, _ *http.Request) bool {
					gate.Hold()
					return false
				}
			} else {
				asResponse.Before = func(_ http.ResponseWriter, _ *http.Request) bool {
					gate.Hold()
					return false
				}
			}
			script.handle("/prm", prmResponse)
			script.handle("/.well-known/oauth-authorization-server", asResponse)
			script.handle("/mcp", transportChallengeResponse(server.URL+"/prm", "", tc.challengeScope))

			if _, found, err := store.LoadChallenge(endpoint); err != nil || found {
				t.Fatalf("unexpected pre-existing challenge: found=%v err=%v", found, err)
			}
			await := tc.start(t, store, server, endpoint, cfg)
			testwait.Receive(t, "the in-flight challenge writer to reach "+tc.holdPath, gate.Reached())
			mgr := NewTokenManager(store, ManagerOptions{HTTPClient: server.Client})
			if _, err := mgr.LogoutAll(context.Background()); err != nil {
				t.Fatalf("LogoutAll: %v", err)
			}
			gate.Release()
			tc.verify(t, await())
			if ch, found, err := store.LoadChallenge(endpoint); err != nil || found {
				t.Fatalf("in-flight challenge writer resurrected challenge after LogoutAll: ch=%+v found=%v err=%v", ch, found, err)
			}
		})
	}
}
