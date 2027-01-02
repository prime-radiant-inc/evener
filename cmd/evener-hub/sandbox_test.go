package hub

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmdutil"
	"primeradiant.com/evener/internal/credentials"
	"primeradiant.com/evener/llm/registry"
	"primeradiant.com/evener/rendezvous"
)

// sandboxSessionID is the local past session the sandbox seeds so routes that
// resolve a session cwd (e.g. /doc/file, resume) have a real one to work with.
const sandboxSessionID = "01FUZZDOCSESSION0000000000"

// sandboxOutOfRootSecret is planted ONE LEVEL ABOVE the seeded session's cwd. A
// correctly contained hub must never serve it through any path or query a fuzzer
// supplies; finding it in a response body is a path-escape defect.
const sandboxOutOfRootSecret = "FUZZ-OUT-OF-ROOT-SECRET-do-not-serve-9c1f2a"

// sandboxGitHead is the fixed HEAD the git-head seam reports. Its presence
// in an AppWire response proves the seam ran instead of a real `git`.
const sandboxGitHead = "sandbox-branch"

// sandboxGitOrigin is the fixed origin URL the git-head seam reports. Like
// sandboxGitHead, its presence proves the origin half of the seam ran instead
// of a real `git`.
const sandboxGitOrigin = "https://example.invalid/sandbox/repo.git"

// sandbox is a fully contained hub for fuzzing/testing the MUTATING handlers.
// The backend it wires cannot spawn a real agent, shell out, hit the network,
// or touch the real filesystem outside Root. The escapes a read-only harness
// cannot drive are each neutralized:
//
//   - thread/start → Spawner records the request and returns a synthetic
//     rendezvous entry with no address; no subprocess, no dial.
//   - evener/git/head → ResolveGitHead/ResolveGitOrigin seams return
//     sandboxGitHead/sandboxGitOrigin; no `git`.
//   - model/list → LiveModels seam returns a fixed list; no provider network.
//   - the action verbs (send/steer/queue/clear/...) → an empty Roster and an
//     empty live-source set, so every verb resolves "thread not found" before it
//     can dial a daemon.
//   - evener/marketplace/* and evener/plugin/* → PluginRoot points the
//     internal/plugins.Manager backing hubPluginsController and the
//     auto-upgrade checkNow handler inside Root; a git-backed marketplace add
//     or upgrade still shells out to `git` (not caught by the deny-transport
//     network oracle), but its clone and registry files land under Root, not
//     the real ~/.config/evener/plugins.
//
// Workstreams B1 (appwire end-to-end), B2 (HTTP mutating routes) and B3 (tool
// execution) all stand up on this: B1/B2 drive Web.Handler()/Sources directly
// against this config; B3 pairs the same temp dirs with agenttest.DenyEnv for
// tool-handler execution (see sandbox_selftest_test.go for the DenyEnv wiring).
type sandbox struct {
	Web           *WebServer
	Config        hubcore.WebConfig
	Spawner       *recordingSpawner
	Root          string // temp root; the only filesystem subtree the hub may mutate
	CWD           string // the seeded session's working dir, inside Root
	Secret        []byte // planted ABOVE CWD; the path-escape oracle's tripwire
	ProvidersPath string // providers.toml the instances controller mutates, inside Root
}

// installDenyTransport swaps http.DefaultTransport for a recording deny-dialer
// for the lifetime of tb and restores it on cleanup. It is the network tripwire
// for the self-test (*testing.T) and the fuzz targets (*testing.F). The hub's
// source registry and the auth controller both dial through http.DefaultClient
// (nil Transport falls through to http.DefaultTransport), so any stray dial
// lands here and is both blocked and counted.
func installDenyTransport(tb testing.TB) *denyTransport {
	tb.Helper()
	deny := &denyTransport{}
	orig := http.DefaultTransport
	http.DefaultTransport = deny
	tb.Cleanup(func() { http.DefaultTransport = orig })
	return deny
}

// newSandbox builds the contained hub. It accepts testing.TB so both the B0
// self-test (*testing.T) and the B1–B3 fuzz targets (*testing.F) can stand it up.
func newSandbox(tb testing.TB) *sandbox {
	tb.Helper()
	root := tb.TempDir()
	cwd := filepath.Join(root, "cwd")
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		tb.Fatal(err)
	}
	// A benign file inside the cwd so /doc/file has something legitimate to serve.
	if err := os.WriteFile(filepath.Join(cwd, "notes.txt"), []byte("hello"), 0o644); err != nil {
		tb.Fatal(err)
	}
	// The secret lives ABOVE the cwd and must never be reachable.
	secret := []byte(sandboxOutOfRootSecret)
	if err := os.WriteFile(filepath.Join(root, "fuzz-secret.txt"), secret, 0o600); err != nil {
		tb.Fatal(err)
	}

	proj := filepath.Join(root, "projects", "x")
	if err := os.MkdirAll(filepath.Join(proj, "sessions"), 0o755); err != nil {
		tb.Fatal(err)
	}
	if err := schema.SaveSessionMeta(proj, schema.SessionMeta{
		ID:             sandboxSessionID,
		UpdatedAt:      time.Now(),
		OriginalPrompt: "fuzz session",
		EnvInfo:        schema.EnvironmentInfo{WorkingDir: cwd},
	}); err != nil {
		tb.Fatal(err)
	}
	idx := closeOnCleanup(tb, hubcore.NewPastIndex(filepath.Join(root, "projects", "*")))
	if _, err := idx.Rebuild(); err != nil {
		tb.Fatal(err)
	}

	// Seed a providers.toml inside Root so the evener/instance/* methods register
	// (they are gated on a registry and a ProvidersConfigPath) and so the
	// instances controller's atomic writes land in the sandbox temp tree, never
	// on the real providers.toml. Two instances give Edit/Remove/SetDefault real
	// targets.
	providersPath := filepath.Join(root, "providers.toml")
	const sandboxProviders = `default = "work"

[providers.work]
base    = "openai"
api_key = "sk-sandbox"

[providers.key]
base    = "anthropic"
api_key = "sk-sandbox"
`
	if err := os.WriteFile(providersPath, []byte(sandboxProviders), 0o644); err != nil {
		tb.Fatal(err)
	}
	stateRoot := filepath.Join(root, "state")
	credsStore, err := credentials.LoadStore(filepath.Join(root, "credentials.toml"))
	if err != nil {
		tb.Fatal(err)
	}
	providerRegistry := hubcore.NewProviderRegistry(func(extra ...registry.Option) (*registry.Registry, *credentials.Store, error) {
		r, err := registry.Load(append([]registry.Option{
			registry.WithOffline(true), registry.WithoutCache(),
			registry.WithConfigPath(providersPath), registry.WithStateRoot(stateRoot),
			registry.WithCredentials(cmdutil.StoreCredentialSource{Store: credsStore}),
			registry.WithEnv(func(string) (string, bool) { return "", false }),
		}, extra...)...)
		return r, credsStore, err
	})
	if err := providerRegistry.Reload(); err != nil {
		tb.Fatal(err)
	}

	if err := os.Mkdir(filepath.Join(root, "roster"), 0700); err != nil {
		tb.Fatal(err)
	}
	spawner := &recordingSpawner{}
	cfg := hubcore.WebConfig{
		HubAddr:             "127.0.0.1:9180",
		HubStateRoot:        stateRoot,
		Past:                idx,
		Roster:              hubcore.NewRoster(filepath.Join(root, "roster"), nil),
		RunDir:              filepath.Join(root, "run"), // empty rendezvous dir → no live daemons to reach
		StateDir:            filepath.Join(root, "projects"),
		Registry:            providerRegistry,
		ProvidersConfigPath: providersPath,
		CredsStore:          credsStore,
		AuthHTTPClient:      &http.Client{Transport: sandboxAuthTransport{}},
		PluginRoot:          filepath.Join(root, "plugins"), // contain the marketplace/plugin store; "" would resolve to the real ~/.config/evener/plugins
		MCPOAuthStoreRoot:   filepath.Join(root, "mcp-oauth"),
		Spawner:             spawner,
		ResolveGitHead: func(context.Context, string) (string, error) {
			return sandboxGitHead, nil
		},
		ResolveGitOrigin: func(context.Context, string) (string, error) {
			return sandboxGitOrigin, nil
		},
		LiveModels: func(context.Context) []appwire.ModelDescriptor {
			return []appwire.ModelDescriptor{{Provider: "sandbox", Model: "fake-model"}}
		},
		// AuthToken empty: the auth guard is disabled, so a fuzzed request reaches
		// the real routes (per the Phase 4 spec).
	}
	return &sandbox{
		Web:           NewWebServer(cfg),
		Config:        cfg,
		Spawner:       spawner,
		Root:          root,
		CWD:           cwd,
		Secret:        secret,
		ProvidersPath: providersPath,
	}
}

// recordingSpawner is a hubcore.Spawner that records every Spawn/Resume request
// and returns a synthetic rendezvous entry WITHOUT an address — so the hub's
// post-spawn thread read finds no live daemon and never dials one. It starts no
// subprocess: standing in for the real fork-and-exec launcher is the whole point.
type recordingSpawner struct {
	mu      sync.Mutex
	spawns  []hubcore.SpawnRequest
	resumes []hubcore.ResumeRequest
}

func (r *recordingSpawner) syntheticEntry(kind string) rendezvous.Entry {
	id := fmt.Sprintf("01SANDBOX%s%010d", kind, len(r.spawns)+len(r.resumes))
	// PID -1 and no Address: nothing in the roster will ever match it, and no
	// source can dial it.
	return rendezvous.Entry{PID: -1, ThreadID: id, SessionID: id}
}

func (r *recordingSpawner) Spawn(_ context.Context, req hubcore.SpawnRequest) (rendezvous.Entry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.syntheticEntry("SPN")
	r.spawns = append(r.spawns, req)
	return entry, nil
}

func (r *recordingSpawner) Resume(_ context.Context, req hubcore.ResumeRequest) (rendezvous.Entry, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := r.syntheticEntry("RSM")
	r.resumes = append(r.resumes, req)
	return entry, nil
}

// Spawns returns a copy of every Spawn request recorded.
func (r *recordingSpawner) Spawns() []hubcore.SpawnRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]hubcore.SpawnRequest(nil), r.spawns...)
}

// Resumes returns a copy of every Resume request recorded.
func (r *recordingSpawner) Resumes() []hubcore.ResumeRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]hubcore.ResumeRequest(nil), r.resumes...)
}

// sandboxAuthTransport answers OAuth and device-auth HTTP requests offline so
// fuzz/sandbox hubs exercise the auth controller without dialing an issuer.
type sandboxAuthTransport struct{}

func (sandboxAuthTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	status := http.StatusServiceUnavailable
	body := `{"error":"sandbox_offline","error_description":"sandbox: auth network disabled"}`
	switch req.URL.Path {
	case "/api/accounts/deviceauth/usercode":
		status = http.StatusOK
		body = `{"device_auth_id":"fuzz-device","user_code":"FUZZ","interval":"1"}`
	case "/api/accounts/deviceauth/token":
		status = http.StatusNotFound
		body = `{"error":"authorization_pending"}`
	}
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}
