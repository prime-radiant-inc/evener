//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/cmd/evener/internal/rvreg"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/testfs"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

// acpMCPFixture owns the isolated host state one ACP serve test boots from.
// The harness registry is rewritten between boots so a case can add the MCP
// overlay to a root that was already started.
type acpMCPFixture struct {
	t      *testing.T
	root   string
	exe    string
	wd     string
	state  string
	run    string
	ctx    context.Context
	cancel context.CancelFunc
	diag   *bytes.Buffer
	// depsHook rewrites the serve dependencies one boot runs with.
	depsHook func(serveDeps) serveDeps
}

func newACPMCPFixture(t *testing.T) *acpMCPFixture {
	t.Helper()
	xdg := t.TempDir()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", xdg)
	t.Setenv("EVENER_HUB_TOKEN", "")
	t.Setenv("EVENER_MODEL", "deliberately-invalid-native-model")
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), testwait.Budget(t))
	t.Cleanup(cancel)
	return &acpMCPFixture{
		t:      t,
		root:   root,
		exe:    exe,
		wd:     testfs.CanonicalTempDir(t),
		state:  t.TempDir(),
		run:    t.TempDir(),
		ctx:    ctx,
		cancel: cancel,
	}
}

// wireHarness is the manual fixture profile: the test binary itself, speaking
// the wire protocol in the peer mode it is handed as its last argument.
func (f *acpMCPFixture) wireHarness(mode string) string {
	return fmt.Sprintf("[[harness]]\nid=%q\ncommand=%q\nargs=[%q,%q,%q]\n", "fixture", f.exe, "-test.run=^TestServeACPWirePeer$", "--", mode)
}

func (f *acpMCPFixture) writeHarnesses(body string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.root, "acp-harnesses.toml"), []byte(body), 0600); err != nil {
		f.t.Fatal(err)
	}
}

// newOptedInFixture starts a fixture whose recorded harness has opted in to
// the MCP tool surface, so a spawned thread advertises and binds it.
func newOptedInFixture(t *testing.T) *acpMCPFixture {
	t.Helper()
	f := newACPMCPFixture(t)
	f.writeHarnesses(f.wireHarness("acp-wire-mcp-peer") + "\n[mcp.fixture]\ntools = true\n")
	return f
}

// installPiAdapter writes the Settings-managed "pi" adapter as a shell shim
// that runs the wire peer. Managed recipe rows carry no arguments of their
// own, so the shim supplies the peer mode.
func (f *acpMCPFixture) installPiAdapter(mode string) {
	f.t.Helper()
	bin := filepath.Join(f.root, "harnesses", "pi", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		f.t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nexec %q -test.run='^TestServeACPWirePeer$' -- '%s'\n", f.exe, mode)
	writeExecutable(f.t, filepath.Join(bin, "pi-acp"), script)
	f.installOperatorAgent("pi")
}

// installManagedPi publishes the Settings-managed pi adapter shim and enables
// the profile, the installation Settings writes for the managed connector.
func (f *acpMCPFixture) installManagedPi(mode string) {
	f.t.Helper()
	f.installPiAdapter(mode)
	if err := acpprofile.Enable(f.root, "pi"); err != nil {
		f.t.Fatalf("enable the installed pi adapter: %v", err)
	}
}

// A managed root needs no manual registry row: adding one would override it.
func (f *acpMCPFixture) rootHarness(id, mode string) string {
	f.t.Helper()
	if id == "pi" {
		f.installManagedPi(mode)
		return ""
	}
	return f.wireHarness(mode)
}

// installOperatorAgent stages an operator-owned agent on the fixture PATH: the
// managed directories never carry an agent. A node-based connector (pi, codex)
// also requires the operator's Node, so the same directory carries a node stub:
// the launchable contract is resolved without depending on the host's Node.
func (f *acpMCPFixture) installOperatorAgent(name string) {
	f.t.Helper()
	dir := f.t.TempDir()
	for _, program := range []string{name, "node"} {
		path := filepath.Join(dir, program)
		if err := os.WriteFile(path, []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
			f.t.Fatal(err)
		}
	}
	f.t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// serveDepsFor builds the serve deps every fixture boot shares and captures
// the worker's diagnostic lines on the fixture, so a test can scan them for a
// value that must never be logged.
func (f *acpMCPFixture) serveDepsFor(life context.Context, stop context.CancelFunc) serveDeps {
	deps := defaultServeDeps()
	f.diag = &bytes.Buffer{}
	deps.serveLogOut = f.diag
	deps.notifyContext = func(context.Context, ...os.Signal) (context.Context, context.CancelFunc) { return life, stop }
	deps.newFlagSet = func(name string, _ flag.ErrorHandling) *flag.FlagSet {
		fs := flag.NewFlagSet(name, flag.ContinueOnError)
		fs.SetOutput(io.Discard)
		return fs
	}
	if f.depsHook != nil {
		deps = f.depsHook(deps)
	}
	return deps
}

// boot starts the real serve process over the real wire and returns the
// registered entry plus a once-only owner close.
func (f *acpMCPFixture) boot(extra ...string) (*appwire.Client, rendezvous.Entry, func()) {
	t := f.t
	t.Helper()
	life, stop := context.WithCancel(t.Context())
	deps := f.serveDepsFor(life, stop)
	published := make(chan rendezvous.Entry, 1)
	register := deps.register
	deps.register = func(r *rvreg.Registration, dir string, entry rendezvous.Entry) error {
		if err := register(r, dir, entry); err != nil {
			return err
		}
		published <- entry
		return nil
	}
	done := make(chan error, 1)
	args := append([]string{"--addr", "127.0.0.1:0", "--dir", f.wd, "--state-dir", f.state, "--run-dir", f.run}, extra...)
	go func() { done <- runServeWithDeps(args, deps) }()
	var entry rendezvous.Entry
	select {
	case err := <-done:
		stop()
		t.Fatalf("serve exited before discovery: %v", err)
	case entry = <-published:
	case <-f.ctx.Done():
		stop()
		t.Fatal(f.ctx.Err())
	}
	transport, err := dialServeURL(f.ctx, entry.Endpoint, entry.HubToken)
	if err != nil {
		stop()
		t.Fatal(err)
	}
	client := appwire.NewClient(transport)
	// The serve process's stop context cancels on thread/shutdown; the client
	// connection must outlive it long enough to read the shutdown reply, while
	// keeping its own cancellation and the fixture's deadline.
	clientCtx, stopClient := context.WithCancel(f.ctx)
	client.Start(clientCtx)
	if _, err := client.Initialize(f.ctx, appwire.InitializeParams{ClientInfo: appwire.ClientInfo{Name: "mcp-wire-test", Version: "1"}}); err != nil {
		client.Close()
		stop()
		t.Fatal(err)
	}
	closeOwner := sync.OnceFunc(func() {
		stopClient()
		client.Close()
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("worker shutdown: %v", err)
			}
		case <-time.After(testwait.Budget(t)):
			t.Error("owner did not shut down")
		}
	})
	t.Cleanup(closeOwner)
	return client, entry, closeOwner
}

// recordedServers reads the descriptor list the peer saw on the wire.
func (f *acpMCPFixture) recordedServers(name string) []acp.McpServer {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.wd, name))
	if err != nil {
		f.t.Fatalf("peer did not record %s: %v", name, err)
	}
	var servers []acp.McpServer
	if err := json.Unmarshal(raw, &servers); err != nil {
		f.t.Fatalf("%s is not a server list: %v", name, err)
	}
	return servers
}

// completeTurn runs one ordinary prompt and waits for the peer's reply.
func (f *acpMCPFixture) completeTurn(client *appwire.Client, entry rendezvous.Entry, text string) {
	f.t.Helper()
	response, err := client.TurnStart(f.ctx, appwire.TurnStartParams{
		Ref:                entry.WorkspaceRef,
		ExpectedInstanceID: entry.SessionID,
		ClientMutationID:   "mcp-" + text,
		Input:              []appwire.InputItem{{Type: "text", Text: text}},
	})
	if err != nil {
		f.t.Fatalf("turn start: %v", err)
	}
	testwait.Until(f.t, "completed reply for "+text, func() bool {
		page, err := client.ThreadRead(f.ctx, appwire.ThreadReadParams{
			Ref:          entry.WorkspaceRef,
			IncludeTurns: true,
			ItemsView:    string(appwire.TurnItemsViewFull),
		})
		if err != nil {
			return false
		}
		for _, turn := range page.Thread.Turns {
			if turn.ID != response.Turn.ID || turn.Status != "completed" {
				continue
			}
			for _, item := range turn.Items {
				if item.Text == "echo:"+text {
					return true
				}
			}
		}
		return false
	})
}

// describeServers summarizes a recorded descriptor list without printing a
// command path, an environment name, or any environment value: test output is
// output, and the descriptor carries a per-binding grant.
func describeServers(servers []acp.McpServer) string {
	if len(servers) == 0 {
		return "0 server(s)"
	}
	parts := make([]string, 0, len(servers))
	for i, server := range servers {
		stdio := server.Stdio
		if stdio == nil {
			parts = append(parts, fmt.Sprintf("#%d non-stdio", i))
			continue
		}
		lengths := make([]int, 0, len(stdio.Env))
		namesNonEmpty, valuesNonEmpty := true, true
		for _, entry := range stdio.Env {
			lengths = append(lengths, len(entry.Value))
			if entry.Name == "" {
				namesNonEmpty = false
			}
			if entry.Value == "" {
				valuesNonEmpty = false
			}
		}
		parts = append(parts, fmt.Sprintf("#%d name=%q command-absolute=%t env-entry-count=%d env-value-lengths=%v names-non-empty=%t values-non-empty=%t",
			i, stdio.Name, filepath.IsAbs(stdio.Command), len(stdio.Env), lengths, namesNonEmpty, valuesNonEmpty))
	}
	return fmt.Sprintf("%d server(s): %s", len(servers), strings.Join(parts, "; "))
}

func assertSingleEvenerDescriptor(t *testing.T, servers []acp.McpServer) {
	t.Helper()
	if len(servers) != 1 {
		t.Fatalf("recorded MCP servers = %s, want exactly one server named evener", describeServers(servers))
	}
	stdio := servers[0].Stdio
	if stdio == nil {
		t.Fatalf("recorded MCP server is not stdio: %s", describeServers(servers))
	}
	if stdio.Name != "evener" {
		t.Fatalf("recorded MCP server name = %q, want evener", stdio.Name)
	}
	if !filepath.IsAbs(stdio.Command) {
		t.Fatalf("recorded MCP command absolute = %t, want an absolute path", filepath.IsAbs(stdio.Command))
	}
	if len(stdio.Env) == 0 {
		t.Fatalf("recorded MCP env entry count = %d, want at least one grant entry", len(stdio.Env))
	}
	for i, entry := range stdio.Env {
		if entry.Name == "" {
			t.Fatalf("recorded MCP env entry %d has an empty name (value length %d)", i, len(entry.Value))
		}
		if entry.Value == "" {
			t.Fatalf("recorded MCP env entry %d has an empty value (name %q)", i, entry.Name)
		}
	}
}

func assertNoDescriptor(t *testing.T, servers []acp.McpServer) {
	t.Helper()
	if len(servers) != 0 {
		t.Fatalf("recorded MCP servers = %s, want none", describeServers(servers))
	}
}

func TestServeACPMCPDescriptorEmittedOnOptIn(t *testing.T) {
	for _, harness := range []string{"fixture", "pi"} {
		t.Run(harness, func(t *testing.T) {
			f := newACPMCPFixture(t)
			overlay := "\n[mcp." + harness + "]\ntools = true\n"
			rootRow := f.rootHarness(harness, "acp-wire-peer")
			f.writeHarnesses(rootRow + overlay)
			_, _, closeOwner := f.boot("--acp-harness", harness)
			defer closeOwner()
			assertSingleEvenerDescriptor(t, f.recordedServers("session-new-mcp.json"))
		})
	}
}

func TestServeACPMCPDescriptorOnSupportedResume(t *testing.T) {
	for _, harness := range []string{"fixture", "pi"} {
		t.Run(harness, func(t *testing.T) {
			f := newACPMCPFixture(t)
			overlay := "\n[mcp." + harness + "]\ntools = true\n"
			rootRow := f.rootHarness(harness, "acp-wire-resumable-peer")
			f.writeHarnesses(rootRow + overlay)
			_, entry, closeOwner := f.boot("--acp-harness", harness)
			closeOwner()
			_, _, closeResumed := f.boot("--resume", entry.SessionID)
			defer closeResumed()
			assertSingleEvenerDescriptor(t, f.recordedServers("session-resume-mcp.json"))
		})
	}
}

func TestServeACPMCPOptInMarkerAndProjectPersisted(t *testing.T) {
	for _, tc := range []struct {
		name        string
		harness     string
		overlay     string
		wantOptedIn bool
	}{
		{name: "opted in", harness: "fixture", overlay: "\n[mcp.fixture]\ntools = true\n", wantOptedIn: true},
		{name: "plain start persists neither", harness: "fixture"},
		{name: "pi opted in", harness: "pi", overlay: "[mcp.pi]\ntools = true\n", wantOptedIn: true},
		{name: "pi plain start persists neither", harness: "pi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newACPMCPFixture(t)
			rootRow := f.rootHarness(tc.harness, "acp-wire-peer")
			f.writeHarnesses(rootRow + tc.overlay)
			client, entry, closeOwner := f.boot("--acp-harness", tc.harness)
			defer closeOwner()
			f.completeTurn(client, entry, "opt-in-marker")
			meta, err := schema.LoadSessionMeta(f.state, entry.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			if meta.MCPToolsEnabled != tc.wantOptedIn {
				t.Fatalf("session meta MCPToolsEnabled = %t, want %t", meta.MCPToolsEnabled, tc.wantOptedIn)
			}
			if tc.wantOptedIn && meta.Config.MemoryProjectID == "" {
				t.Fatalf("session meta MemoryProjectID is empty after an opted-in start")
			}
			if !tc.wantOptedIn && meta.Config.MemoryProjectID != "" {
				t.Fatalf("session meta MemoryProjectID = %q, want empty on a plain start", meta.Config.MemoryProjectID)
			}
		})
	}
}

func TestServeACPMCPDescriptorAbsentWithoutOptIn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		harness string
		overlay string
	}{
		{name: "fixture", harness: "fixture"},
		{name: "pi", harness: "pi"},
		{name: "pi tools disabled", harness: "pi", overlay: "[mcp.pi]\ntools = false\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newACPMCPFixture(t)
			rootRow := f.rootHarness(tc.harness, "acp-wire-peer")
			f.writeHarnesses(rootRow + tc.overlay)
			_, _, closeOwner := f.boot("--acp-harness", tc.harness)
			defer closeOwner()
			assertNoDescriptor(t, f.recordedServers("session-new-mcp.json"))
		})
	}
}

func TestServeACPMCPDescriptorAbsentOnMalformedOverlay(t *testing.T) {
	for _, harness := range []string{"fixture", "pi"} {
		t.Run(harness, func(t *testing.T) {
			f := newACPMCPFixture(t)
			overlay := "\n[mcp." + harness + "]\ntools = 'yes'\n"
			rootRow := f.rootHarness(harness, "acp-wire-peer")
			f.writeHarnesses(rootRow + overlay)
			client, entry, closeOwner := f.boot("--acp-harness", harness)
			defer closeOwner()
			f.completeTurn(client, entry, "malformed-overlay")
			assertNoDescriptor(t, f.recordedServers("session-new-mcp.json"))
		})
	}
}

func TestServeACPMCPDescriptorAbsentOnUngrantedRootResume(t *testing.T) {
	for _, harness := range []string{"fixture", "pi"} {
		t.Run(harness, func(t *testing.T) {
			f := newACPMCPFixture(t)
			rootRow := f.rootHarness(harness, "acp-wire-resumable-peer")
			f.writeHarnesses(rootRow)
			_, entry, closeOwner := f.boot("--acp-harness", harness)
			closeOwner()
			overlay := "\n[mcp." + harness + "]\ntools = true\n"
			f.writeHarnesses(rootRow + overlay)
			_, _, closeResumed := f.boot("--resume", entry.SessionID)
			defer closeResumed()
			assertNoDescriptor(t, f.recordedServers("session-resume-mcp.json"))
		})
	}
}

func TestServeACPMCPDescriptorStartCases(t *testing.T) {
	for _, tc := range []struct {
		name           string
		harness        string
		overlay        string
		completeTurn   bool
		wantDescriptor bool
	}{
		{name: "fixture opted in", harness: "fixture", overlay: "\n[mcp.fixture]\ntools = true\n", wantDescriptor: true},
		{name: "pi opted in", harness: "pi", overlay: "\n[mcp.pi]\ntools = true\n", wantDescriptor: true},
		{name: "fixture without opt-in", harness: "fixture"},
		{name: "pi without opt-in", harness: "pi"},
		{name: "pi tools disabled", harness: "pi", overlay: "[mcp.pi]\ntools = false\n"},
		{name: "fixture malformed overlay", harness: "fixture", overlay: "\n[mcp.fixture]\ntools = 'yes'\n", completeTurn: true},
		{name: "pi malformed overlay", harness: "pi", overlay: "\n[mcp.pi]\ntools = 'yes'\n", completeTurn: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newACPMCPFixture(t)
			rootRow := f.rootHarness(tc.harness, "acp-wire-peer")
			f.writeHarnesses(rootRow + tc.overlay)
			client, entry, closeOwner := f.boot("--acp-harness", tc.harness)
			defer closeOwner()
			if tc.completeTurn {
				f.completeTurn(client, entry, "malformed-overlay")
			}
			if tc.wantDescriptor {
				assertSingleEvenerDescriptor(t, f.recordedServers("session-new-mcp.json"))
			} else {
				assertNoDescriptor(t, f.recordedServers("session-new-mcp.json"))
			}
		})
	}
}

func TestServeACPMCPDescriptorResumeCases(t *testing.T) {
	for _, tc := range []struct {
		name           string
		harness        string
		grantedFirst   bool
		wantDescriptor bool
	}{
		{name: "fixture granted opt-in", harness: "fixture", grantedFirst: true, wantDescriptor: true},
		{name: "pi granted opt-in", harness: "pi", grantedFirst: true, wantDescriptor: true},
		{name: "fixture ungranted then opt-in", harness: "fixture"},
		{name: "pi ungranted then opt-in", harness: "pi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newACPMCPFixture(t)
			rootRow := f.rootHarness(tc.harness, "acp-wire-resumable-peer")
			overlay := "\n[mcp." + tc.harness + "]\ntools = true\n"
			if tc.grantedFirst {
				f.writeHarnesses(rootRow + overlay)
			} else {
				f.writeHarnesses(rootRow)
			}
			_, entry, closeOwner := f.boot("--acp-harness", tc.harness)
			closeOwner()
			if !tc.grantedFirst {
				f.writeHarnesses(rootRow + overlay)
			}
			_, _, closeResumed := f.boot("--resume", entry.SessionID)
			defer closeResumed()
			if tc.wantDescriptor {
				assertSingleEvenerDescriptor(t, f.recordedServers("session-resume-mcp.json"))
			} else {
				assertNoDescriptor(t, f.recordedServers("session-resume-mcp.json"))
			}
		})
	}
}
