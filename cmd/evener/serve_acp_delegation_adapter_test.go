//go:build unix

package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"

	"primeradiant.com/evener/internal/acpclient"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/testfs"
)

// managedAdapterRows names the four Settings-managed adapters and the recipe
// command each one resolves on the host's own PATH.
var managedAdapterRows = []struct{ id, command string }{
	{"opencode", "opencode"},
	{"pi", "pi-acp"},
	{"claude", "claude-agent-acp"},
	{"codex", "codex-acp"},
}

// TestServeACPDelegationInstalledAdapterOpensSession qualifies every managed
// adapter this host actually has, at the same boundary the product's "Check
// connection" uses: the real adapter process runs ACP initialize and
// session/new and nothing else. No prompt is sent, so no provider is reached.
// A missing adapter skips with its own name; the default suite never substitutes
// a stand-in for a real installation.
func TestServeACPDelegationInstalledAdapterOpensSession(t *testing.T) {
	if os.Getenv("EVENER_LIVE_TESTS") != "1" {
		t.Skip("set EVENER_LIVE_TESTS=1 to qualify installed ACP adapters on this host")
	}
	const (
		grantName  = "EVENER_MCP_GRANT"
		grantValue = "adapter-qualification-grant-4c2b"
		tokenName  = "ADAPTER_QUALIFICATION_TOKEN"
		tokenValue = "adapter-qualification-secret-9e8d"
	)
	t.Setenv(grantName, grantValue)
	t.Setenv(tokenName, tokenValue)

	for _, row := range managedAdapterRows {
		t.Run(row.id, func(t *testing.T) {
			if _, err := exec.LookPath(row.command); err != nil {
				t.Skipf("%s adapter %q is not installed on this host: %v", row.id, row.command, err)
			}
			f := newACPMCPFixture(t)
			if err := acpprofile.Enable(f.root, row.id); err != nil {
				t.Fatalf("enable the installed %s adapter: %v", row.id, err)
			}
			profile, err := acpprofile.Lookup(f.root, row.id)
			if err != nil {
				t.Fatalf("resolve the installed %s adapter: %v", row.id, err)
			}
			cwd := testfs.CanonicalTempDir(t)
			cmd := profile.NewCommand(f.ctx, cwd)
			session, err := acpclient.Open(f.ctx, cmd, cwd, "", nil, nil)
			if err != nil {
				t.Fatalf("%s adapter did not open an ACP session without a prompt: %v", row.id, err)
			}
			if id := session.ID(); id == "" {
				_ = session.Close()
				t.Fatalf("%s adapter session/new answered no session id", row.id)
			}

			// The adapter process is still running, so its command line and
			// initial environment are inspectable.
			if pid, _, ok := session.ProcessIdentity(); ok {
				if argv, ok := readProcArgv(pid); ok {
					for i, arg := range argv {
						if strings.Contains(arg, grantValue) || strings.Contains(arg, tokenValue) {
							_ = session.Close()
							t.Fatalf("%s adapter argv element %d carries a secret", row.id, i)
						}
					}
				}
				if environ, ok := readProcEnv(pid); ok {
					for name, value := range environ {
						if strings.HasPrefix(name, "EVENER_") {
							_ = session.Close()
							t.Fatalf("%s adapter environment carries the Evener variable %q", row.id, name)
						}
						if strings.Contains(value, grantValue) || strings.Contains(value, tokenValue) {
							_ = session.Close()
							t.Fatalf("%s adapter environment value for %q carries a secret", row.id, name)
						}
					}
				}
			}
			if err := session.Close(); err != nil {
				t.Fatalf("close the %s adapter session: %v", row.id, err)
			}

			// Opening a session spends no provider call and writes no Evener
			// state: the only file the fixture's roots gained is the managed
			// registry this test enabled.
			for _, location := range []struct{ label, dir string }{
				{"state-dir", f.state},
				{"run-dir", f.run},
				{"registry-root", f.root},
			} {
				for _, needle := range []string{grantValue, tokenValue} {
					if hits := regularFileHits(t, location.dir, []byte(needle)); len(hits) != 0 {
						t.Fatalf("%s: the %s adapter left a secret in %d file(s): %v", location.label, row.id, len(hits), hits)
					}
				}
			}
		})
	}
}
