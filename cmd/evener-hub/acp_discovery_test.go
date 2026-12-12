package hub

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
)

func TestACPHarnessDiscoveryRecoversAfterRegistryRepair(t *testing.T) {
	dir := acpTestHost(t)
	registry := filepath.Join(os.Getenv("XDG_STATE_HOME"), "evener", "acp-harnesses.toml")
	healthy, err := os.ReadFile(registry)
	if err != nil {
		t.Fatal(err)
	}
	const marker = "private_registry_key"
	if err := os.WriteFile(registry, []byte(marker+"=1\n"+marker+"=2\n"), 0600); err != nil {
		t.Fatal(err)
	}
	log := captureHubDiagnostics(t)
	var got hubcore.SpawnRequest
	hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{
		RunDir: t.TempDir(), Spawner: memoryTestSpawner(&got, "th_registry"),
	}))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	list := func() []appwire.HarnessDescriptor {
		t.Helper()
		var result appwire.HarnessListResponse
		if err := client.Request(t.Context(), appwire.MethodEvenerHarnessesList, appwire.HarnessListParams{}, &result); err != nil {
			t.Fatal(err)
		}
		return result.Data
	}
	foreign := appwire.ThreadStartParams{Harness: "fixture", CWD: dir}
	_, err = appwiretest.ThreadStart(t.Context(), client, foreign)
	assertWireCode(t, err, appwire.CodeUnavailable)
	if got.WorkingDir != "" || strings.Contains(err.Error(), marker) {
		t.Error("refused profile reached the spawner or exposed registry content")
	}
	if entries := list(); len(entries) != 1 || entries[0].ID != "evener" || entries[0].Kind != "evener" || !entries[0].FileInput {
		t.Fatalf("usable harnesses: %+v", entries)
	}
	if lines := log.recorded(); len(lines) != 1 || strings.Contains(lines[0], marker) {
		t.Fatalf("expected one redacted owner diagnostic, got %d lines", len(lines))
	}
	const model = "openai/gpt-5"
	if _, err := appwiretest.ThreadStart(t.Context(), client, appwire.ThreadStartParams{Harness: "evener", CWD: dir, Model: model}); err != nil || got.ACPHarness != "" || got.Resolved.Effective.Model != model {
		t.Fatalf("native spawn: harness=%q model=%q err=%v", got.ACPHarness, got.Resolved.Effective.Model, err)
	}
	if err := os.WriteFile(registry, healthy, 0600); err != nil {
		t.Fatal(err)
	}
	if entries := list(); len(entries) != 2 || entries[0].ID != "evener" || entries[1].ID != foreign.Harness || entries[1].Kind != "acp" {
		t.Fatalf("repaired harnesses: %+v", entries)
	}
	if _, err := appwiretest.ThreadStart(t.Context(), client, foreign); err != nil || got.ACPHarness != foreign.Harness {
		t.Fatalf("ACP spawn: harness=%q err=%v", got.ACPHarness, err)
	}
}
