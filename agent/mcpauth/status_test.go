package mcpauth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

type tokenManagerStatusResult struct {
	status Status
	err    error
}

func awaitStatusResult(t *testing.T, results <-chan tokenManagerStatusResult) tokenManagerStatusResult {
	t.Helper()
	select {
	case result := <-results:
		return result
	case <-time.After(2 * time.Second):
		t.Fatal("Status blocked while probing refresh state")
		return tokenManagerStatusResult{}
	}
}

func assertStatusRecordFields(t *testing.T, status Status, record TokenRecord) {
	t.Helper()
	if status.Issuer != record.Issuer {
		t.Fatalf("status issuer = %q, want %q", status.Issuer, record.Issuer)
	}
	if !slices.Equal(status.GrantedScopes, record.GrantedScopes) {
		t.Fatalf("status granted scopes = %v, want %v", status.GrantedScopes, record.GrantedScopes)
	}
	if !slices.Equal(status.PendingRequiredScopes, record.PendingRequiredScopes) {
		t.Fatalf("status pending scopes = %v, want %v", status.PendingRequiredScopes, record.PendingRequiredScopes)
	}
	switch {
	case status.Expiry == nil && record.Expiry == nil:
	case status.Expiry == nil || record.Expiry == nil:
		t.Fatalf("status expiry = %v, want %v", status.Expiry, record.Expiry)
	case !status.Expiry.Equal(*record.Expiry):
		t.Fatalf("status expiry = %v, want %v", status.Expiry, record.Expiry)
	}
}

func TestTokenManager_StatusRefreshPending(t *testing.T) {
	t.Parallel()

	t.Run("unsigned when no credential exists", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		manager := NewTokenManager(store, ManagerOptions{})
		status, err := manager.Status(context.Background(), tokenManagerTestEndpoint)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if status.State != AuthStateUnsigned {
			t.Fatalf("status state = %q, want %q", status.State, AuthStateUnsigned)
		}
	})

	t.Run("active holder reports refreshing and rereads completed token", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord("https://issuer.example.test/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		record.PendingRequiredScopes = []string{"files:write"}
		saveTokenManagerRecord(t, store, record)

		lock, err := store.AcquireTokenLock(context.Background(), record.Issuer, record.Endpoint)
		if err != nil {
			t.Fatalf("AcquireTokenLock: %v", err)
		}
		pending := record
		pending.State = TokenStateRefreshPending
		if err := lock.Save(pending); err != nil {
			lock.Unlock()
			t.Fatalf("save pending record: %v", err)
		}
		manager := NewTokenManager(store, ManagerOptions{Now: func() time.Time { return tokenManagerTestNow }})

		results := make(chan tokenManagerStatusResult, 1)
		go func() {
			status, err := manager.Status(context.Background(), record.Endpoint)
			results <- tokenManagerStatusResult{status: status, err: err}
		}()
		active := awaitStatusResult(t, results)
		if active.err != nil {
			lock.Unlock()
			t.Fatalf("Status while refreshing: %v", active.err)
		}
		if active.status.State != AuthStateRefreshing {
			lock.Unlock()
			t.Fatalf("status state = %q, want %q", active.status.State, AuthStateRefreshing)
		}
		assertStatusRecordFields(t, active.status, pending)
		loaded, found, err := store.LoadToken(record.Issuer, record.Endpoint)
		if err != nil || !found {
			lock.Unlock()
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", loaded, found, err)
		}
		if loaded.State != TokenStateRefreshPending {
			lock.Unlock()
			t.Fatalf("on-disk state while lock held = %q, want %q", loaded.State, TokenStateRefreshPending)
		}
		ownerView, found, err := lock.Load()
		if err != nil || !found || ownerView.State != TokenStateRefreshPending {
			lock.Unlock()
			t.Fatalf("owner Load = %+v, found=%v, err=%v, want pending", ownerView, found, err)
		}

		completedExpiry := tokenManagerTestNow.Add(2 * time.Hour)
		completed := pending
		completed.State = TokenStateOK
		completed.AccessToken = "completed-access-token"
		completed.RefreshToken = "completed-refresh-token"
		completed.PendingRequiredScopes = nil
		completed.Expiry = &completedExpiry
		if err := lock.Save(completed); err != nil {
			lock.Unlock()
			t.Fatalf("save completed record: %v", err)
		}
		ownerView, found, err = lock.Load()
		if err != nil || !found || ownerView.State != TokenStateOK || ownerView.AccessToken != "completed-access-token" {
			lock.Unlock()
			t.Fatalf("owner reload = %+v, found=%v, err=%v, want completed ok record", ownerView, found, err)
		}
		status, err := manager.Status(context.Background(), record.Endpoint)
		lock.Unlock()
		if err != nil {
			t.Fatalf("Status after completion: %v", err)
		}
		if status.State != AuthStateSignedIn {
			t.Fatalf("status state = %q, want %q", status.State, AuthStateSignedIn)
		}
		assertStatusRecordFields(t, status, completed)
	})

	t.Run("crashed pending lock-free reports reauth_required and marks it", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord("https://issuer.example.test/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		record.PendingRequiredScopes = []string{"files:write"}
		saveTokenManagerRecord(t, store, record)
		crashed := record
		crashed.State = TokenStateRefreshPending
		saveTokenManagerRecord(t, store, crashed)
		manager := NewTokenManager(store, ManagerOptions{Now: func() time.Time { return tokenManagerTestNow }})

		status, err := manager.Status(context.Background(), record.Endpoint)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if status.State != AuthStateReauthRequired {
			t.Fatalf("status state = %q, want %q", status.State, AuthStateReauthRequired)
		}
		assertStatusRecordFields(t, status, crashed)
		marked, found, err := store.LoadToken(record.Issuer, record.Endpoint)
		if err != nil || !found {
			t.Fatalf("LoadToken = %+v, found=%v, err=%v", marked, found, err)
		}
		if marked.State != TokenStateReauthRequired {
			t.Fatalf("marked state = %q, want %q", marked.State, TokenStateReauthRequired)
		}
		lock, acquired, err := store.TryTokenLock(record.Issuer, record.Endpoint)
		if err != nil {
			t.Fatalf("TryTokenLock after Status: %v", err)
		}
		if !acquired {
			t.Fatal("Status left the token lock held")
		}
		lock.Unlock()
		again, err := manager.Status(context.Background(), record.Endpoint)
		if err != nil {
			t.Fatalf("second Status: %v", err)
		}
		if again.State != AuthStateReauthRequired {
			t.Fatalf("second status state = %q, want %q", again.State, AuthStateReauthRequired)
		}
	})

	t.Run("reauth_required record reports reauth_required", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord("https://issuer.example.test/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		record.State = TokenStateReauthRequired
		saveTokenManagerRecord(t, store, record)
		manager := NewTokenManager(store, ManagerOptions{})
		status, err := manager.Status(context.Background(), record.Endpoint)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if status.State != AuthStateReauthRequired {
			t.Fatalf("status state = %q, want %q", status.State, AuthStateReauthRequired)
		}
		assertStatusRecordFields(t, status, record)
	})

	t.Run("store read failure returns structured configuration error", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord("https://issuer.example.test/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		saveTokenManagerRecord(t, store, record)
		recordPath := store.tokenPath(record.Issuer, record.Endpoint)
		if err := os.Chmod(recordPath, 0o644); err != nil {
			t.Fatalf("chmod token record: %v", err)
		}
		manager := NewTokenManager(store, ManagerOptions{})
		_, err := manager.Status(context.Background(), record.Endpoint)
		if err == nil {
			t.Fatal("Status succeeded with a loose permission record")
		}
		authErr, ok := errors.AsType[*AuthError](err)
		if !ok {
			t.Fatalf("Status read error = %T %v, want *AuthError", err, err)
		}
		if authErr.Kind != ErrKindConfiguration {
			t.Fatalf("Status read error kind = %q, want %q", authErr.Kind, ErrKindConfiguration)
		}
		if strings.Contains(err.Error(), recordPath) || strings.Contains(err.Error(), store.root) {
			t.Fatalf("Status read error exposed filesystem path: %v", err)
		}
	})
}

func TestTokenManager_StatusForIssuer(t *testing.T) {
	t.Parallel()

	store, _ := newStoreTestRoot(t)
	const (
		issuerA = "https://issuer-a.example.test"
		issuerB = "https://issuer-b.example.test"
	)
	recA := tokenManagerTestRecord(issuerA+"/token", issuerA, tokenManagerTestEndpoint)
	recA.ClientID = "client-a"
	recA.SignInGeneration = 1
	recA.State = TokenStateReauthRequired
	recA.GrantedScopes = []string{"files:read"}
	recA.PendingRequiredScopes = []string{"files:write"}
	recA.DeniedScopeSets = [][]string{{"admin:all"}}
	saveTokenManagerRecord(t, store, recA)

	recB := tokenManagerTestRecord(issuerB+"/token", issuerB, tokenManagerTestEndpoint)
	recB.ClientID = "client-a"
	recB.SignInGeneration = 2
	recB.State = TokenStateOK
	saveTokenManagerRecord(t, store, recB)

	manager := NewTokenManager(store, ManagerOptions{Now: func() time.Time { return tokenManagerTestNow }})

	status, err := manager.StatusForIssuer(context.Background(), tokenManagerTestEndpoint, issuerA, Config{ClientID: "client-a"})
	if err != nil {
		t.Fatalf("StatusForIssuer(issuerA): %v", err)
	}
	if status.State != AuthStateReauthRequired || status.Issuer != issuerA ||
		!slices.Equal(status.GrantedScopes, []string{"files:read"}) ||
		!slices.Equal(status.PendingRequiredScopes, []string{"files:write"}) ||
		!slices.EqualFunc(status.DeniedScopeSets, [][]string{{"admin:all"}}, slices.Equal) {
		t.Fatalf("StatusForIssuer(issuerA) = %+v, want issuerA reauth_required with preserved scopes", status)
	}

	// Incompatible configured client returns unsigned.
	if mismatch, err := manager.StatusForIssuer(context.Background(), tokenManagerTestEndpoint, issuerA, Config{ClientID: "other-client"}); err != nil || mismatch.State != AuthStateUnsigned {
		t.Fatalf("StatusForIssuer(client mismatch) = (%+v, %v), want unsigned", mismatch, err)
	}
	// Missing or blank issuer returns unsigned.
	for _, missing := range []string{"", "https://missing.example.test"} {
		if got, err := manager.StatusForIssuer(context.Background(), tokenManagerTestEndpoint, missing, Config{}); err != nil || got.State != AuthStateUnsigned {
			t.Fatalf("StatusForIssuer(%q) = (%+v, %v), want unsigned", missing, got, err)
		}
	}
}

func TestTokenManager_StatusForConfig(t *testing.T) {
	t.Parallel()

	t.Run("filters records by configured client id and client metadata url", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		const (
			issuerA = "https://issuer-a.example.test"
			issuerB = "https://issuer-b.example.test"
			cimdURL = "https://client.example.test/metadata.json"
		)
		recA := tokenManagerTestRecord(issuerA+"/token", issuerA, tokenManagerTestEndpoint)
		recA.ClientID = "client-a"
		recA.SignInGeneration = 1
		recB := tokenManagerTestRecord(issuerB+"/token", issuerB, tokenManagerTestEndpoint)
		recB.ClientID = cimdURL
		recB.SignInGeneration = 2
		saveTokenManagerRecord(t, store, recA)
		saveTokenManagerRecord(t, store, recB)
		manager := NewTokenManager(store, ManagerOptions{Now: func() time.Time { return tokenManagerTestNow }})

		statusA, err := manager.StatusForConfig(context.Background(), tokenManagerTestEndpoint, Config{ClientID: "client-a"})
		if err != nil {
			t.Fatalf("StatusForConfig(client-a): %v", err)
		}
		if statusA.State != AuthStateSignedIn || statusA.Issuer != issuerA {
			t.Fatalf("statusA = %+v, want signed_in for %q", statusA, issuerA)
		}

		statusB, err := manager.StatusForConfig(context.Background(), tokenManagerTestEndpoint, Config{ClientMetadataURL: cimdURL})
		if err != nil {
			t.Fatalf("StatusForConfig(cimd): %v", err)
		}
		if statusB.State != AuthStateSignedIn || statusB.Issuer != issuerB {
			t.Fatalf("statusB = %+v, want signed_in for %q", statusB, issuerB)
		}

		unsigned, err := manager.StatusForConfig(context.Background(), tokenManagerTestEndpoint, Config{ClientID: "client-other"})
		if err != nil {
			t.Fatalf("StatusForConfig(client-other): %v", err)
		}
		if unsigned.State != AuthStateUnsigned || unsigned.Issuer != "" {
			t.Fatalf("unsigned status = %+v, want unsigned", unsigned)
		}

		zeroCfg, err := manager.Status(context.Background(), tokenManagerTestEndpoint)
		if err != nil {
			t.Fatalf("Status(zero config): %v", err)
		}
		if zeroCfg.State != AuthStateSignedIn || zeroCfg.Issuer != issuerB {
			t.Fatalf("zero-config status = %+v, want newest generation issuer %q", zeroCfg, issuerB)
		}
	})

	t.Run("selects deterministically by newest SignInGeneration then lexical issuer order", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)

		// Find two issuers whose SHA-256 credential filename order is opposite
		// their lexical order so filename-order selection fails this test.
		var earlierIssuer, laterIssuer string
		for i := 0; i < 1000 && earlierIssuer == ""; i++ {
			a := fmt.Sprintf("https://a-%d.example.test", i)
			b := fmt.Sprintf("https://z-%d.example.test", i)
			if CredentialKey(a, tokenManagerTestEndpoint) > CredentialKey(b, tokenManagerTestEndpoint) {
				earlierIssuer, laterIssuer = a, b
			}
		}
		if earlierIssuer == "" {
			t.Fatal("failed to construct issuers with inverted SHA-256 key order")
		}

		recEarly := tokenManagerTestRecord(earlierIssuer+"/token", earlierIssuer, tokenManagerTestEndpoint)
		recEarly.SignInGeneration = 2
		recLate := tokenManagerTestRecord(laterIssuer+"/token", laterIssuer, tokenManagerTestEndpoint)
		recLate.SignInGeneration = 2
		saveTokenManagerRecord(t, store, recEarly)
		saveTokenManagerRecord(t, store, recLate)
		manager := NewTokenManager(store, ManagerOptions{Now: func() time.Time { return tokenManagerTestNow }})

		status, err := manager.StatusForConfig(context.Background(), tokenManagerTestEndpoint, Config{})
		if err != nil {
			t.Fatalf("StatusForConfig(equal generation): %v", err)
		}
		if status.Issuer != earlierIssuer {
			t.Fatalf("equal generation selected %q (key %s), want lexically earlier %q (key %s)",
				status.Issuer, CredentialKey(status.Issuer, tokenManagerTestEndpoint),
				earlierIssuer, CredentialKey(earlierIssuer, tokenManagerTestEndpoint))
		}

		recLate.SignInGeneration = 5
		saveTokenManagerRecord(t, store, recLate)
		status, err = manager.StatusForConfig(context.Background(), tokenManagerTestEndpoint, Config{})
		if err != nil {
			t.Fatalf("StatusForConfig(newer generation): %v", err)
		}
		if status.Issuer != laterIssuer {
			t.Fatalf("newer generation selected %q, want %q (gen 5 > gen 2)", status.Issuer, laterIssuer)
		}
	})

	t.Run("surfaces persisted DeniedScopeSets cloned from record", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		record := tokenManagerTestRecord("https://issuer.example.test/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		record.PendingRequiredScopes = []string{"files:write"}
		record.DeniedScopeSets = [][]string{{"files:admin", "files:write"}}
		saveTokenManagerRecord(t, store, record)
		manager := NewTokenManager(store, ManagerOptions{Now: func() time.Time { return tokenManagerTestNow }})

		status, err := manager.StatusForConfig(context.Background(), tokenManagerTestEndpoint, Config{ClientID: record.ClientID})
		if err != nil {
			t.Fatalf("StatusForConfig: %v", err)
		}
		if len(status.DeniedScopeSets) != 1 || !slices.Equal(status.DeniedScopeSets[0], []string{"files:admin", "files:write"}) {
			t.Fatalf("DeniedScopeSets = %v, want [[files:admin files:write]]", status.DeniedScopeSets)
		}
		status.DeniedScopeSets[0][0] = "mutated"

		again, err := manager.StatusForConfig(context.Background(), tokenManagerTestEndpoint, Config{ClientID: record.ClientID})
		if err != nil {
			t.Fatalf("second StatusForConfig: %v", err)
		}
		if len(again.DeniedScopeSets) != 1 || !slices.Equal(again.DeniedScopeSets[0], []string{"files:admin", "files:write"}) {
			t.Fatalf("second DeniedScopeSets = %v, want unmutated [[files:admin files:write]]", again.DeniedScopeSets)
		}

		record.SignInGeneration++
		record.DeniedScopeSets = nil
		saveTokenManagerRecord(t, store, record)
		cleared, err := manager.StatusForConfig(context.Background(), tokenManagerTestEndpoint, Config{ClientID: record.ClientID})
		if err != nil {
			t.Fatalf("cleared StatusForConfig: %v", err)
		}
		if len(cleared.DeniedScopeSets) != 0 {
			t.Fatalf("cleared DeniedScopeSets = %v, want empty", cleared.DeniedScopeSets)
		}
	})

	t.Run("orders by newest SignInGeneration before state rank then lexical issuer", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		const (
			issuerOld = "https://a-old.example.test"
			issuerNew = "https://z-new.example.test"
		)
		oldOK := tokenManagerTestRecord(issuerOld+"/token", issuerOld, tokenManagerTestEndpoint)
		oldOK.SignInGeneration = 1
		oldOK.State = TokenStateOK
		newReauth := tokenManagerTestRecord(issuerNew+"/token", issuerNew, tokenManagerTestEndpoint)
		newReauth.SignInGeneration = 2
		newReauth.State = TokenStateReauthRequired
		saveTokenManagerRecord(t, store, oldOK)
		saveTokenManagerRecord(t, store, newReauth)

		manager := NewTokenManager(store, ManagerOptions{Now: func() time.Time { return tokenManagerTestNow }})
		status, err := manager.StatusForConfig(context.Background(), tokenManagerTestEndpoint, Config{})
		if err != nil {
			t.Fatalf("StatusForConfig: %v", err)
		}
		if status.Issuer != issuerNew || status.State != AuthStateReauthRequired {
			t.Fatalf("status = %+v, want newest generation %q (%s) over older ok record", status, issuerNew, AuthStateReauthRequired)
		}

		// Equal generation prefers healthier state (ok before reauth_required).
		oldOK.SignInGeneration = 2
		saveTokenManagerRecord(t, store, oldOK)
		status, err = manager.StatusForConfig(context.Background(), tokenManagerTestEndpoint, Config{})
		if err != nil {
			t.Fatalf("StatusForConfig(equal gen): %v", err)
		}
		if status.Issuer != issuerOld || status.State != AuthStateSignedIn {
			t.Fatalf("equal-gen status = %+v, want signed_in %q", status, issuerOld)
		}
	})

	t.Run("expired non-refreshable ok token reports reauth_required", func(t *testing.T) {
		t.Parallel()
		store, _ := newStoreTestRoot(t)
		past := tokenManagerTestNow.Add(-time.Minute)
		rec := tokenManagerTestRecord("https://issuer.example.test/token", tokenManagerTestIssuer, tokenManagerTestEndpoint)
		rec.State = TokenStateOK
		rec.RefreshToken = ""
		rec.Expiry = &past
		saveTokenManagerRecord(t, store, rec)

		manager := NewTokenManager(store, ManagerOptions{Now: func() time.Time { return tokenManagerTestNow }})
		status, err := manager.StatusForConfig(context.Background(), tokenManagerTestEndpoint, Config{})
		if err != nil {
			t.Fatalf("StatusForConfig(expired non-refreshable): %v", err)
		}
		if status.State != AuthStateReauthRequired {
			t.Fatalf("status state = %q, want %q for expired non-refreshable token", status.State, AuthStateReauthRequired)
		}

		// With a refresh token present, an expired ok token is still refreshable (signed_in).
		rec.RefreshToken = "valid-refresh"
		saveTokenManagerRecord(t, store, rec)
		status, err = manager.StatusForConfig(context.Background(), tokenManagerTestEndpoint, Config{})
		if err != nil {
			t.Fatalf("StatusForConfig(expired refreshable): %v", err)
		}
		if status.State != AuthStateSignedIn {
			t.Fatalf("status state = %q, want %q for expired refreshable token", status.State, AuthStateSignedIn)
		}
	})
}
