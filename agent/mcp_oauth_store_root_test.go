package agent

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/sandbox"
	"primeradiant.com/evener/agent/sandbox/sandboxtest"
	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/llm"
)

func TestRestoreSessionAppliesMCPOAuthStoreRootFromRestorer(t *testing.T) {
	t.Parallel()
	c := llm.NewClient()
	c.Register(&fakeAdapter{name: "openai"})
	persisted := SessionConfig{MCPOAuthStoreRoot: "/snapshot/mcp-oauth"}.toSnapshot()
	root := filepath.Join(t.TempDir(), "restorer", "mcp-oauth")
	meta := schema.SessionMeta{ID: "mcp-oauth-restore", ProfileID: "openai", Model: "gpt-5.2", Config: persisted}
	restored, err := RestoreSessionFromMetaWithConfig(c, NewOpenAIProfile("gpt-5.2"), execenv.NewLocalExecutionEnvironment(t.TempDir()), meta, RestoreSessionConfig{
		MCPOAuthStoreRoot: root,
		testOnly:          testConfig{skipGitSnapshot: true, minimalSystemPrompt: true, noSyncJobStore: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if got := restored.cfg.MCPOAuthStoreRoot; got != root {
		t.Fatalf("restored MCPOAuthStoreRoot = %q, want the restorer's %q", got, root)
	}
}

func TestMCPOAuthAuthenticatorUsesSessionStoreRoot(t *testing.T) {
	// Not parallel: t.Setenv mutates process-wide environment state.
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	envRoot := filepath.Join(t.TempDir(), "carried", "mcp-oauth")
	t.Setenv("EVENER_MCP_OAUTH_STORE_ROOT", envRoot)
	root := filepath.Join(t.TempDir(), "session", "mcp-oauth")

	sess := &Session{cfg: SessionConfig{MCPOAuthStoreRoot: root}}
	auth, err := sess.mcpOAuthAuthenticator()
	if err != nil {
		t.Fatalf("mcpOAuthAuthenticator: %v", err)
	}
	if auth == nil {
		t.Fatal("mcpOAuthAuthenticator returned nil authenticator")
	}
	for _, sub := range []string{"tokens", "clients", "challenges", "locks"} {
		if _, err := os.Stat(filepath.Join(root, sub)); err != nil {
			t.Fatalf("mcpOAuthAuthenticator did not open the configured store at %q: %v", root, err)
		}
	}
	for _, other := range []string{envRoot, filepath.Join(stateHome, "evener", "mcp-oauth")} {
		if _, err := os.Stat(filepath.Join(other, "tokens")); !os.IsNotExist(err) {
			t.Fatalf("mcpOAuthAuthenticator opened fallback store %q instead of the session root: %v", other, err)
		}
	}
}

func TestSessionMCPOAuthHTTPClientBoundsDiscoveryTimeout(t *testing.T) {
	t.Parallel()
	injected := &http.Client{Timeout: 5 * time.Second}
	sess := &Session{httpClient: injected}
	client := sess.mcpOAuthHTTPClient()
	if client.Timeout != mcpOAuthDiscoveryTimeout {
		t.Fatalf("mcpOAuthHTTPClient Timeout = %v, want %v", client.Timeout, mcpOAuthDiscoveryTimeout)
	}
	if injected.Timeout != 5*time.Second {
		t.Fatalf("mcpOAuthHTTPClient mutated injected client Timeout to %v", injected.Timeout)
	}
}

func TestDelegateRestoreIdleCarriesMCPOAuthStoreRoot(t *testing.T) {
	fixture := newColdDelegateFixture(t, "")
	root, err := restoreDelegateResourceBootstrapSession(fixture.client, fixture.profile, fixture.workspace, fixture.meta, fixture.stateDir)
	if err != nil {
		t.Fatalf("restore root: %v", err)
	}
	defer root.Close()
	liveRoot := filepath.Join(t.TempDir(), "live", "mcp-oauth")
	root.cfg.MCPOAuthStoreRoot = liveRoot

	reservation, err := root.delegateController.ReserveStart(rootDelegateActor(root.id), fixture.delegateID)
	if err != nil {
		t.Fatalf("ReserveStart: %v", err)
	}
	started, err := root.delegateController.CommitStart(reservation)
	if err != nil {
		t.Fatalf("CommitStart: %v", err)
	}
	defer func() {
		_, _ = root.delegateController.FailCommittedRestart(started.lease, delegatePermanentStartFailure(errors.New("test complete"), "construction_failed"))
	}()
	sub, _, err := (delegateRuntime{owner: root}).restoreIdle(started)
	if err != nil {
		t.Fatalf("restoreIdle: %v", err)
	}
	defer sub.sess.discardRestoredCandidate()
	if got := sub.sess.cfg.MCPOAuthStoreRoot; got != liveRoot {
		t.Fatalf("restored delegate MCPOAuthStoreRoot = %q, want the live parent's %q", got, liveRoot)
	}
}

func TestSandboxHostFactsCarriesMCPOAuthStoreRoot(t *testing.T) {
	t.Parallel()
	root := filepath.Join(t.TempDir(), "session", "mcp-oauth")
	sess := &Session{cfg: SessionConfig{
		MCPOAuthStoreRoot: root,
		testOnly:          testConfig{sandboxProber: sandboxtest.FakeProber{Facts: sandbox.HostFacts{OS: "linux", Home: t.TempDir()}}},
	}}
	if got := sess.sandboxHostFacts().EvenerMCPOAuthStoreRoot; got != root {
		t.Fatalf("sandboxHostFacts EvenerMCPOAuthStoreRoot = %q, want session root %q", got, root)
	}

	probed := "/probed/mcp-oauth"
	sess = &Session{cfg: SessionConfig{
		MCPOAuthStoreRoot: root,
		testOnly:          testConfig{sandboxProber: sandboxtest.FakeProber{Facts: sandbox.HostFacts{OS: "linux", Home: t.TempDir(), EvenerMCPOAuthStoreRoot: probed}}},
	}}
	if got := sess.sandboxHostFacts().EvenerMCPOAuthStoreRoot; got != probed {
		t.Fatalf("sandboxHostFacts overwrote probed EvenerMCPOAuthStoreRoot %q with %q", probed, got)
	}

	sess = &Session{cfg: SessionConfig{
		MCPOAuthStoreRoot: root,
		testOnly:          testConfig{sandboxProber: sandboxtest.FakeProber{Facts: sandbox.HostFacts{OS: "linux", Home: t.TempDir(), EvenerMCPOAuthStoreRoot: "relative/mcp-oauth"}}},
	}}
	if got := sess.sandboxHostFacts().EvenerMCPOAuthStoreRoot; got != root {
		t.Fatalf("sandboxHostFacts did not replace relative probed EvenerMCPOAuthStoreRoot: got %q, want %q", got, root)
	}
}

func TestProvisionRestoredSandboxMasksSessionMCPOAuthStoreRoot(t *testing.T) {
	t.Parallel()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() {
		env.Cleanup()
		env.DisposeSandboxScratch()
	})
	net := true
	root := filepath.Join(t.TempDir(), "session", "mcp-oauth")
	facts := sbxUnconfirmedBwrapFacts(t.TempDir())
	facts.EvenerMCPOAuthStoreRoot = "relative/mcp-oauth"
	cfg := SessionConfig{
		Sandbox:           sandbox.ModeWorkspaceWrite.String(),
		SandboxNet:        &net,
		MCPOAuthStoreRoot: root,
		testOnly:          testConfig{sandboxProber: sandboxtest.FakeProber{Facts: facts}},
	}
	if err := provisionRestoredSandbox(cfg, env); err != nil {
		t.Fatalf("provisionRestoredSandbox: %v", err)
	}
	if env.Sandbox == nil || !env.Sandbox.Enforced() {
		t.Fatalf("restored sandbox not enforced: %+v", env.Sandbox)
	}
	record := filepath.Join(root, "tokens", "credential.json")
	if env.Sandbox.FileToolCanRead(record) || !env.Sandbox.Masks(record) || !env.Sandbox.MasksWrite(record) {
		t.Fatalf("restored sandbox does not mask session MCP OAuth store %q: read=%v masks=%v writeMasked=%v masked=%v",
			root, env.Sandbox.FileToolCanRead(record), env.Sandbox.Masks(record), env.Sandbox.MasksWrite(record), env.Sandbox.MaskedPaths)
	}
}

func TestSandboxHostFactsMasksSessionMCPOAuthStoreRootAlongsideEnvPath(t *testing.T) {
	t.Parallel()
	envRoot := filepath.Join(t.TempDir(), "env", "mcp-oauth")
	sessionRoot := filepath.Join(t.TempDir(), "session", "mcp-oauth")
	facts := sbxUnconfirmedBwrapFacts(t.TempDir())
	facts.EvenerMCPOAuthStoreRoot = envRoot
	sess := &Session{cfg: SessionConfig{
		MCPOAuthStoreRoot: sessionRoot,
		testOnly:          testConfig{sandboxProber: sandboxtest.FakeProber{Facts: facts}},
	}}
	net := true
	rp, err := sandbox.ResolveNamed(sandbox.ModeWorkspaceWrite.String(), &net, sess.sandboxHostFacts(), t.TempDir(), nil)
	if err != nil {
		t.Fatalf("ResolveNamed: %v", err)
	}
	for _, dir := range []string{envRoot, sessionRoot} {
		record := filepath.Join(dir, "tokens", "credential.json")
		if rp.FileToolCanRead(record) || !rp.Masks(record) || !rp.MasksWrite(record) {
			t.Fatalf("sandboxHostFacts failed to mask %q alongside env/session root: read=%v masks=%v writeMasked=%v masked=%v",
				dir, rp.FileToolCanRead(record), rp.Masks(record), rp.MasksWrite(record), rp.MaskedPaths)
		}
	}
}

func TestProvisionRestoredSandboxMasksSessionMCPOAuthStoreRootAlongsideEnvPath(t *testing.T) {
	t.Parallel()
	env := execenv.NewLocalExecutionEnvironment(t.TempDir())
	t.Cleanup(func() {
		env.Cleanup()
		env.DisposeSandboxScratch()
	})
	net := true
	envRoot := filepath.Join(t.TempDir(), "env", "mcp-oauth")
	sessionRoot := filepath.Join(t.TempDir(), "session", "mcp-oauth")
	facts := sbxUnconfirmedBwrapFacts(t.TempDir())
	facts.EvenerMCPOAuthStoreRoot = envRoot
	cfg := SessionConfig{
		Sandbox:           sandbox.ModeWorkspaceWrite.String(),
		SandboxNet:        &net,
		MCPOAuthStoreRoot: sessionRoot,
		testOnly:          testConfig{sandboxProber: sandboxtest.FakeProber{Facts: facts}},
	}
	if err := provisionRestoredSandbox(cfg, env); err != nil {
		t.Fatalf("provisionRestoredSandbox: %v", err)
	}
	for _, dir := range []string{envRoot, sessionRoot} {
		record := filepath.Join(dir, "tokens", "credential.json")
		if env.Sandbox == nil || env.Sandbox.FileToolCanRead(record) || !env.Sandbox.Masks(record) || !env.Sandbox.MasksWrite(record) {
			t.Fatalf("restored sandbox failed to mask %q alongside env/session root: sandbox=%+v", dir, env.Sandbox)
		}
	}
}
