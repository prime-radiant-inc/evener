package hub

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/appwire"
	authopenai "primeradiant.com/evener/auth/openai"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/internal/credentials"
)

func dialProvisionBridge(t *testing.T, hub *httptest.Server) *appwire.Client {
	t.Helper()
	header := http.Header{}
	header.Set(bridgeOriginHeader, "1")
	transport, err := appwire.DialWebSocketWithHeaders(context.Background(),
		"ws"+strings.TrimPrefix(hub.URL, "http")+"/rpc", nil, header)
	if err != nil {
		t.Fatalf("dial bridge: %v", err)
	}
	client := appwire.NewClient(transport)
	t.Cleanup(func() { _ = client.Close() })
	client.Start(context.Background())
	mustInitializeHubClient(t, client)
	return client
}

func writeRelFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(p), err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func provisionTestConfig(t *testing.T, env map[string]string) (hubcore.WebConfig, *credentials.Store) {
	t.Helper()
	dir := t.TempDir()
	configRoot := filepath.Join(dir, "config")
	if err := os.MkdirAll(configRoot, 0o755); err != nil {
		t.Fatalf("mkdir config root: %v", err)
	}
	tomlPath := filepath.Join(dir, "providers.toml")
	writeAuthoredProvidersToml(t, tomlPath)
	writeProvisionUserFiles(t, configRoot)
	credsStore := newTestCredentialsStore(t)
	if err := credsStore.Set("personal", "sk-stored-secret"); err != nil {
		t.Fatalf("seed stored credential: %v", err)
	}
	record := authopenai.AuthRecord{
		Version: 1, Provider: "openai", Source: "oauth",
		ObtainedAt: time.Now().Add(-time.Hour), TokenType: "Bearer",
		AccessToken: "oauth-access-secret", RefreshToken: "PRIVATE_KEY_SENTINEL",
		Expiry: time.Now().Add(time.Hour),
	}
	if err := authopenai.SaveAuth(dir, "personal", record); err != nil {
		t.Fatalf("seed OAuth record: %v", err)
	}
	return hubcore.WebConfig{
		Past:                hubcore.NewPastIndex(""),
		Registry:            newTestRegistry(t, dir, tomlPath, credsStore, env),
		ProvidersConfigPath: tomlPath,
		HubStateRoot:        dir,
		LaunchConfigRoot:    configRoot,
		UserConfigRoot:      configRoot,
		CredsStore:          credsStore,
	}, credsStore
}

// writeUserFileSet seeds mcp.json, skills, and commands under root.
func writeUserFileSet(t *testing.T, root string) {
	t.Helper()
	writeRelFile(t, root, "mcp.json", `{"mcpServers":{"local":{"command":"run"}}}`)
	writeRelFile(t, root, filepath.Join("skills", "review", "SKILL.md"), "skill body\n")
	writeRelFile(t, root, filepath.Join("commands", "hello.md"), "command body\n")
}

// twoHubServiceAccountJSON builds a real service-account document: the
// credentialJson writer parses its key exactly the way Google's signer will, so
// the fixture's key must be a usable RSA key.
func twoHubServiceAccountJSON(t *testing.T) (doc, privateKeyPEM string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate RSA key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	privateKeyPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	body, err := json.Marshal(map[string]string{
		"type":           "service_account",
		"project_id":     "twohub-e2e",
		"private_key_id": twoHubGoogleKey,
		"private_key":    privateKeyPEM,
		"client_email":   twoHubGoogleMail,
		"client_id":      "109876543210987654321",
		"token_uri":      "https://oauth2.googleapis.com/token",
	})
	if err != nil {
		t.Fatalf("encode service account: %v", err)
	}
	return string(body), privateKeyPEM
}

// assertNoSecrets fails t when what carries any of the fixture's secrets.
func assertNoSecrets(t *testing.T, what, text string, secrets map[string]string) {
	t.Helper()
	for name, secret := range secrets {
		if strings.Contains(text, secret) {
			t.Fatalf("%s carries the %s", what, name)
		}
	}
}
