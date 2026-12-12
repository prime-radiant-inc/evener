//go:build unix

package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/appwire"
)

// delegationRefusalAllowlist is the children allowlist every refusal fixture
// declares: a real recipe that may or may not resolve, the managed Pi row, and
// a manual harness the sandbox case admits.
const delegationRefusalAllowlist = `["opencode", "pi", "child-sandboxed"]`

// assertDelegationJournalEmpty pins that a refused start journaled nothing: no
// journal at all, or one carrying no events.
func assertDelegationJournalEmpty(t *testing.T, stateDir, sessionID string) {
	t.Helper()
	path := schema.SessionDelegateJournalPath(stateDir, sessionID)
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return
	}
	if events := readDelegationJournal(t, path); len(events) != 0 {
		t.Fatalf("a refused start journaled %d event(s): %v", len(events), events)
	}
}

// runDelegationStartRefusal boots a delegation root, calls delegate_start for
// one harness inside a live parent prompt, and pins the typed refusal code and
// the empty journal that must follow it.
func runDelegationStartRefusal(t *testing.T, extraHarness func(*acpMCPFixture) string, harness, wantCode string, prepare func(*acpMCPFixture)) {
	t.Helper()
	f := newACPMCPFixture(t)
	body := f.wireHarness("acp-wire-peer")
	if extraHarness != nil {
		body += extraHarness(f)
	}
	body +=
		fmt.Sprintf("\n[mcp.fixture]\nchildren = %s\n", delegationRefusalAllowlist)
	f.writeHarnesses(body)
	if prepare != nil {
		prepare(f)
	}
	client, entry, closeOwner := f.boot("--acp-harness", "fixture")
	defer closeOwner()
	held := f.startHeldTurn(client, entry)
	defer f.cancelHeldTurn(client, entry, held.Turn)

	stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
	session := launchMCPHelperAfterBinding(t, stdio)
	defer session.close()
	initializeMCPHelper(t, session)

	got := delegationToolErrorCode(t, session, 10, "delegate_start", map[string]any{
		"harness":    harness,
		"name":       "refused-child",
		"brief":      "this start must be refused before anything is journaled",
		"request_id": "req-refused-1",
	})
	if got != wantCode {
		t.Fatalf("delegate_start harness %q refusal code = %q, want %q", harness, got, wantCode)
	}
	assertDelegationJournalEmpty(t, f.state, entry.SessionID)
}

// seedDamagedManagedPi writes the managed Pi installation whose recorded
// entrypoint is gone: the executables still resolve, so the row is registered,
// installed and private, and its launch gate refuses it.
func seedDamagedManagedPi(t *testing.T, root string) {
	t.Helper()
	bin := filepath.Join(root, "harnesses", "pi", "bin")
	entry := filepath.Join(bin, "node_modules", "pi-acp", "dist", "index.js")
	if err := os.MkdirAll(filepath.Dir(entry), 0o700); err != nil {
		t.Fatal(err)
	}
	sum := func(data string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(data))) }
	receipt := map[string]string{"@pi-acp": "pin", "@pi": "pin", "@node": "pin"}
	for _, name := range []string{"pi-acp", "pi", "node", "node_modules/pi-acp/dist/index.js"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(name), 0o700); err != nil {
			t.Fatal(err)
		}
		receipt[name] = sum(name)
	}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "harnesses", "pi", "receipt.json"), encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "acp-harnesses-managed.toml"), []byte("enabled=['pi']\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(entry); err != nil {
		t.Fatal(err)
	}
}

// seedSandboxedLaunchConfig writes the user launch layer that asks for a native
// sandbox the ACP owner cannot enforce.
func seedSandboxedLaunchConfig(t *testing.T, configRoot string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(configRoot, "launch.toml"), []byte("sandbox = \"read-only\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestServeACPDelegationStartRefusalMatrix pins the typed refusals a start
// answers, each with its own exact code and nothing journaled.
func TestServeACPDelegationStartRefusalMatrix(t *testing.T) {
	t.Run("native harness refused", func(t *testing.T) {
		runDelegationStartRefusal(t, nil, "evener", "native_harness_refused", nil)
	})

	t.Run("not allowlisted", func(t *testing.T) {
		runDelegationStartRefusal(t, nil, "codex", "not_allowlisted", nil)
	})

	t.Run("not installed", func(t *testing.T) {
		runDelegationStartRefusal(t, nil, "opencode", "not_installed", func(f *acpMCPFixture) {
			// No PATH entry resolves the recipe's executable.
			t.Setenv("PATH", t.TempDir())
			if row := inventoryRow(t, f.root, "opencode"); row.Installed {
				t.Fatalf("fixture registry still resolves opencode from %+v", row)
			}
		})
	})

	t.Run("launch blocked", func(t *testing.T) {
		runDelegationStartRefusal(t, nil, "pi", "launch_blocked", func(f *acpMCPFixture) {
			seedDamagedManagedPi(t, f.root)
			row := inventoryRow(t, f.root, "pi")
			if !row.Registered || !row.Installed || !row.PrivateExecutable || !row.LaunchBlocked {
				t.Fatalf("fixture managed Pi row = %+v, want a blocked private install", row)
			}
		})
	})

	t.Run("admission refused", func(t *testing.T) {
		configRoot := t.TempDir()
		child := func(f *acpMCPFixture) string {
			return f.delegationChildHarness("child-sandboxed", t.TempDir(), "end-turn")
		}
		runDelegationStartRefusal(t, child, "child-sandboxed", "admission_refused", func(f *acpMCPFixture) {
			seedSandboxedLaunchConfig(t, configRoot)
			t.Setenv("EVENER_LAUNCH_CONFIG_ROOT", configRoot)
			if row := inventoryRow(t, f.root, "child-sandboxed"); !row.Installed {
				t.Fatalf("fixture manual sandboxed child is not installed: %+v", row)
			}
		})
	})
}

// TestServeACPDelegationSpawnFailureClosesChild pins the pre-vendor-session
// failure closure: the admitted run settles failed and the child loses
// resumability with the spawn_failed reason, landing closed.
func TestServeACPDelegationSpawnFailureClosesChild(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
	}{
		{"authentication refused", "auth-refused"},
		{"session never opens", "session-new-exit"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const harnessID = "child-doomed"
			f := newACPMCPFixture(t)
			f.writeHarnesses(f.wireHarness("acp-wire-peer") +
				f.delegationChildHarness(harnessID, t.TempDir(), tc.mode) +
				fmt.Sprintf("\n[mcp.fixture]\nchildren = [%q]\n", harnessID))
			client, entry, closeOwner := f.boot("--acp-harness", "fixture")
			defer closeOwner()
			held := f.startHeldTurn(client, entry)
			defer f.cancelHeldTurn(client, entry, held.Turn)

			stdio := requireEvenerStdio(t, f.recordedServers("session-new-mcp.json"))
			session := launchMCPHelperAfterBinding(t, stdio)
			defer session.close()
			initializeMCPHelper(t, session)

			start := startDelegation(t, session, 10, map[string]any{
				"harness":    harnessID,
				"name":       "doomed",
				"brief":      "fail before the vendor session opens",
				"request_id": "req-doomed-1",
			})
			settled := waitDelegationSettled(t, session, 20, start.Run)
			if settled.Outcome != string(appwire.DelegateOutcomeFailed) {
				t.Fatalf("spawn failure outcome = %q, want %q", settled.Outcome, appwire.DelegateOutcomeFailed)
			}
			if settled.Phase != string(appwire.DelegatePhaseClosed) {
				t.Fatalf("spawn failure phase = %q, want %q", settled.Phase, appwire.DelegatePhaseClosed)
			}
			if settled.Resumable {
				t.Fatalf("spawn failure reports resumable = true, want resumability closed")
			}

			events := readDelegationJournal(t, schema.SessionDelegateJournalPath(f.state, entry.SessionID))
			finished := journalEventsOfKind(events, start.ChildID, "delegate_run_finished")
			if len(finished) != 1 {
				t.Fatalf("spawn failure journaled %d run settlements, want exactly 1", len(finished))
			}
			runFinished := journalObject(t, finished[0], "run_finished")
			if got := journalString(t, journalObject(t, runFinished, "outcome"), "status"); got != string(appwire.DelegateOutcomeFailed) {
				t.Fatalf("spawn failure settlement status = %q, want %q", got, appwire.DelegateOutcomeFailed)
			}

			closed := journalEventsOfKind(events, start.ChildID, "delegate_resumability_closed")
			if len(closed) != 1 {
				t.Fatalf("spawn failure journaled %d resumability closures, want exactly 1", len(closed))
			}
			if got := journalString(t, journalObject(t, closed[0], "resumability_closed"), "reason"); got != "spawn_failed" {
				t.Fatalf("spawn failure closure reason = %q, want %q", got, "spawn_failed")
			}
		})
	}
}
