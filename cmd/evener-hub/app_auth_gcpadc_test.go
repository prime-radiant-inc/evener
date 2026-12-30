package hub

import (
	"errors"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/auth/openai/oaitest"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/llm/registry"
)

func TestAuth_CredentialJsonSet_StoresForGCPADCInstance(t *testing.T) {
	ctrl, dir := newVertexController(t)
	before, err := ctrl.Status(appwire.AuthStatusParams{Provider: "vertex"})
	if err != nil || before.SignedIn || before.ActiveSource != "none" {
		t.Fatalf("before = %+v err=%v; want unconfigured", before, err)
	}
	got, err := ctrl.CredentialJsonSet(appwire.AuthCredentialJsonSetParams{Provider: "vertex", Value: authorizedUserJSON})
	if err != nil {
		t.Fatalf("CredentialJsonSet: %v", err)
	}
	if got.Provider != "vertex" || !got.SignedIn || got.ActiveSource != "store" || !got.HasStoredFile {
		t.Fatalf("status = %+v; want signed in from the store", got)
	}
	if strings.Join(got.AuthModes, ",") != "adc,credentialJson" {
		t.Fatalf("authModes = %v", got.AuthModes)
	}
	if v, ok := loadStoredKey(t, dir, "vertex"); !ok || v != authorizedUserJSON {
		t.Fatalf("stored = %q ok=%v", v, ok)
	}
}

func TestAuth_CredentialJsonSet_RejectsMalformedJSON(t *testing.T) {
	ctrl, dir := newVertexController(t)
	_, err := ctrl.CredentialJsonSet(appwire.AuthCredentialJsonSetParams{Provider: "vertex", Value: `{"type":"authorized_user"`})
	if !errors.Is(err, registry.ErrCredentialJSONInvalid) {
		t.Fatalf("err = %v; want an invalid-params error naming the credential JSON", err)
	}
	assertCredentialJSONNotStored(t, dir, "vertex")
}

func TestAuth_CredentialJsonSet_RejectsCredentialWithoutKeyMaterial(t *testing.T) {
	ctrl, dir := newVertexController(t)
	_, err := ctrl.CredentialJsonSet(appwire.AuthCredentialJsonSetParams{Provider: "vertex", Value: `{"type":"service_account","client_email":"sa@example.iam.gserviceaccount.com"}`})
	if !errors.Is(err, registry.ErrCredentialFieldsMissing) {
		t.Fatalf("err = %v; want a refusal naming the missing key material", err)
	}
	assertCredentialJSONNotStored(t, dir, "vertex")
}

func TestAuth_CredentialJsonSet_RejectsUnusableKeyMaterial(t *testing.T) {
	ctrl, dir := newVertexController(t)
	_, err := ctrl.CredentialJsonSet(appwire.AuthCredentialJsonSetParams{Provider: "vertex", Value: `{"type":"service_account","client_email":"sa@example.iam.gserviceaccount.com","private_key":"not-a-real-key"}`})
	if !errors.Is(err, registry.ErrCredentialPrivateKeyUnusable) {
		t.Fatalf("err = %v; want a refusal naming the key material the signer cannot parse", err)
	}
	assertCredentialJSONNotStored(t, dir, "vertex")
}

func TestAuth_CredentialJsonSet_RejectsAForeignTokenEndpoint(t *testing.T) {
	// A credential naming its own token_uri would have the refresh token or
	// the signed assertion sent wherever it says; only Google's endpoint is
	// accepted.
	ctrl, dir := newVertexController(t)
	_, err := ctrl.CredentialJsonSet(appwire.AuthCredentialJsonSetParams{Provider: "vertex", Value: `{"type":"authorized_user","client_id":"cid","client_secret":"csecret","refresh_token":"rtoken","token_uri":"https://attacker.example/token"}`})
	if !errors.Is(err, registry.ErrCredentialTokenEndpoint) {
		t.Fatalf("err = %v; want an invalid-params error naming token_uri", err)
	}
	assertCredentialJSONNotStored(t, dir, "vertex")
}

func TestAuth_CredentialJsonSet_RefusesNonGCPADCInstance(t *testing.T) {
	oaitest.IsolateOpenAIAuth(t)
	dir := t.TempDir()
	ctrl := newTestAuthController(t, dir, t.TempDir(), writeProvidersToml(t, dir, bearerInstanceToml))
	_, err := ctrl.CredentialJsonSet(appwire.AuthCredentialJsonSetParams{Provider: "work-ant", Value: authorizedUserJSON})
	if !errors.Is(err, errNotGCPADCInstance) {
		t.Fatalf("err = %v; want a refusal pointing at apiKey/set", err)
	}
	assertCredentialJSONNotStored(t, dir, "work-ant")
}

func TestAuth_ApiKeySet_RefusesGCPADCInstance(t *testing.T) {
	ctrl, dir := newVertexController(t)
	_, err := ctrl.ApiKeySet(appwire.AuthApiKeySetParams{Provider: "vertex", Value: "AQ.not-a-json"})
	if !errors.Is(err, errAPIKeyForGCPADCInstance) {
		t.Fatalf("err = %v; want a refusal pointing at credentialJson/set", err)
	}
	if _, ok := loadStoredKey(t, dir, "vertex"); ok {
		t.Fatal("a refused key must not be stored")
	}
}

// TestAuth_CredentialJsonSetRechecksTheInstanceUnderTheCredentialLock: the
// paste is refused for anything but a gcp-adc instance, and a rename holding
// the credential lock can make the name stop being one between that refusal
// and the write it guards. The check that decides the write must be the one
// inside the lock.
func TestAuth_CredentialJsonSetRechecksTheInstanceUnderTheCredentialLock(t *testing.T) {
	ctrl, dir := newVertexController(t)
	tomlPath := ctrl.providersConfigPath

	ctrl.credMu.Lock()
	done := make(chan error, 1)
	go func() {
		_, err := ctrl.CredentialJsonSet(appwire.AuthCredentialJsonSetParams{Provider: "vertex", Value: authorizedUserJSON})
		done <- err
	}()
	// Only so a check made outside the lock has run by the time the rename
	// lands: what the test asserts does not depend on the wait.
	time.Sleep(100 * time.Millisecond)
	renameProvidersEntry(t, ctrl, tomlPath, strings.ReplaceAll(vertexInstanceToml, "providers.vertex", "providers.vertex2"))
	ctrl.credMu.Unlock()

	err := testwait.Receive(t, "the CredentialJsonSet return", done)
	if !errors.Is(err, errNotGCPADCInstance) {
		t.Fatalf("CredentialJsonSet = %v, want the refusal for the name the rename left behind", err)
	}
	if v, ok := loadStoredKey(t, dir, "vertex"); ok {
		t.Fatalf("the credential JSON landed under vertex (%q), which no longer names a gcp-adc instance", v)
	}
}

// vertexRemovedInstanceToml authors a gcp-adc instance under a name of its own,
// so the probe can remove it without depending on whether any curated provider
// happens to share the name.
const vertexRemovedInstanceToml = `[providers.vertex-removed]
base = "google-vertex"
[providers.vertex-removed.vars]
"GOOGLE_VERTEX_PROJECT" = "my-project"
"GOOGLE_VERTEX_LOCATION" = "global"
`

// TestAuth_CredentialJsonSet_RequiresGCPADCImpliesConnectable probes the claimed
// hole: that CredentialJsonSet skips the nameIsConnectable guard ApiKeySet
// enforces, so a credential-JSON write with an empty
// fingerprint assertion stores a secret under a name nothing reads after the
// instance was removed.
//
// The probe needs no guard fix to pass: CredentialJsonSet calls requiresGCPADC
// both before and inside the credential
// lock, and requiresGCPADC passes only when
// instanceUsesGCPADC is true, which requires
// instanceAuthScheme to find the name - exactly the lookup
// nameIsConnectable answers for. Both cases below therefore
// expect a refusal and an empty store; a store hit would make the finding real.
func TestAuth_CredentialJsonSet_RequiresGCPADCImpliesConnectable(t *testing.T) {
	t.Run("a name nothing owns", func(t *testing.T) {
		ctrl, dir := newVertexController(t)
		if ctrl.nameIsConnectable("ghost-provider") {
			t.Fatal("probe fixture: ghost-provider is connectable, so it cannot stand for a name nothing reads")
		}
		if ctrl.instanceUsesGCPADC("ghost-provider") {
			t.Fatal("probe fixture: ghost-provider uses gcp-adc, so requiresGCPADC would not refuse it")
		}
		_, err := ctrl.CredentialJsonSet(appwire.AuthCredentialJsonSetParams{
			Provider:                    "ghost-provider",
			Value:                       authorizedUserJSON,
			ExpectedEndpointFingerprint: "",
		})
		if err == nil {
			t.Fatal("CredentialJsonSet stored a credential JSON for a name nothing owns")
		}
		if !errors.Is(err, errNotGCPADCInstance) {
			t.Fatalf("err = %v; want the requiresGCPADC refusal", err)
		}
		assertCredentialJSONNotStored(t, dir, "ghost-provider")
	})

	t.Run("a gcp-adc instance removed since it was authored", func(t *testing.T) {
		oaitest.IsolateOpenAIAuth(t)
		dir := t.TempDir()
		tomlPath := writeProvidersToml(t, dir, vertexRemovedInstanceToml)
		ctrl := newTestAuthController(t, dir, t.TempDir(), tomlPath, map[string]string{"HOME": t.TempDir()})

		if !ctrl.instanceUsesGCPADC("vertex-removed") || !ctrl.nameIsConnectable("vertex-removed") {
			t.Fatal("probe fixture: vertex-removed should be a gcp-adc instance before removal")
		}
		// A removal rewrites providers.toml and reloads the registry; do the same.
		writeProvidersToml(t, dir, "")
		if err := ctrl.reloadRegistry(); err != nil {
			t.Fatalf("reload after removal: %v", err)
		}
		if ctrl.nameIsConnectable("vertex-removed") {
			t.Fatal("probe fixture: vertex-removed still connectable after removal")
		}
		if ctrl.instanceUsesGCPADC("vertex-removed") {
			t.Fatal("probe fixture: removal did not take; requiresGCPADC would still pass")
		}
		_, err := ctrl.CredentialJsonSet(appwire.AuthCredentialJsonSetParams{
			Provider:                    "vertex-removed",
			Value:                       authorizedUserJSON,
			ExpectedEndpointFingerprint: "",
		})
		if err == nil {
			t.Fatal("CredentialJsonSet stored a credential JSON for a removed instance with an empty fingerprint assertion")
		}
		assertCredentialJSONNotStored(t, dir, "vertex-removed")
	})
}

func assertCredentialJSONNotStored(t *testing.T, dir, name string) {
	t.Helper()
	if v, ok := loadStoredKey(t, dir, name); ok {
		t.Fatalf("a refused credential JSON landed under %q: %q", name, v)
	}
}
