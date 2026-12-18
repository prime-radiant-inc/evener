package hub

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/appwire/appwiretest"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubtest"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpinstall"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/testwait"
	"primeradiant.com/evener/rendezvous"
)

func managedCodex(t *testing.T) (*harnessAdmin, string, func() appwire.HarnessEntry) {
	t.Helper()
	acpTestHost(t)
	pathDir := t.TempDir()
	t.Setenv("PATH", pathDir)
	if err := os.WriteFile(filepath.Join(pathDir, "codex"), []byte("operator agent"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pathDir, "node"), []byte("operator runtime"), 0700); err != nil {
		t.Fatal(err)
	}
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "harnesses", "codex")
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	receipt := map[string]string{"@codex-acp": "eb0823ed12856193624dd1aeaf293f4fe63d4d44ef82666a35a4567923986cce"}
	launcher := fmt.Sprintf("#!/bin/sh\nexport PROBE_TRACE=%q\nexec %q -test.run=^TestHarnessProbePeer$ -- harness-probe-peer\n", filepath.Join(root, "trace"), exe)
	for name, data := range map[string]string{"codex-acp": launcher, "companion": "dependency"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(data), 0700); err != nil {
			t.Fatal(err)
		}
		receipt[name] = fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "receipt.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := acpprofile.Enable(root, "codex"); err != nil {
		t.Fatal(err)
	}
	h := new(harnessAdmin)
	h.cfg.LaunchConfigRoot = t.TempDir()
	row := harnessRow(t, h, "codex")
	testwait.Until(t, "initial inspection", func() bool { return !row().Inspecting })
	if e := row(); !e.Installed || e.RepairRequired {
		t.Fatalf("fixture failed inspection: %+v", e)
	}
	return h, bin, row
}

// stageManagedConnector writes the connector and receipt a complete Settings
// installation carries, so recovery sees a publication rather than a bare
// operator-provided executable.
func stageManagedConnector(t *testing.T, root, id, name, pin string, data []byte) string {
	t.Helper()
	dir := filepath.Join(root, "harnesses", id, "bin")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0700); err != nil {
		t.Fatal(err)
	}
	receipt := map[string]string{"@" + name: pin, name: fmt.Sprintf("%x", sha256.Sum256(data))}
	encoded, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "harnesses", id, "receipt.json"), encoded, 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func harnessRow(t *testing.T, h *harnessAdmin, id string) func() appwire.HarnessEntry {
	return func() appwire.HarnessEntry {
		t.Helper()
		result, err := h.list(t.Context(), appwire.EmptyParams{})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range result.Entries {
			if e.ID == id {
				return e
			}
		}
		t.Fatal("missing built-in")
		return appwire.HarnessEntry{}
	}
}

const piMain = "node_modules/pi-acp/dist/index.js"

// piLauncherFixture mirrors the launcher acpinstall publishes for the pinned
// adapter. Inspection compares the connector's bytes with that shape, so this
// fixture must match it.
const piLauncherFixture = "#!/bin/sh\nexec node \"${0%/*}/node_modules/pi-acp/dist/index.js\" \"$@\"\n"

func managedPi(t *testing.T) (root, bin string) {
	t.Helper()
	acpTestHost(t)
	pathDir := t.TempDir()
	t.Setenv("PATH", pathDir)
	if err := os.WriteFile(filepath.Join(pathDir, "pi"), []byte("operator agent"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pathDir, "node"), []byte("operator runtime"), 0700); err != nil {
		t.Fatal(err)
	}
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "harnesses", "pi")
	entrypoint := filepath.Join(dir, "bin", piMain)
	if err := os.MkdirAll(filepath.Dir(entrypoint), 0700); err != nil {
		t.Fatal(err)
	}
	receipt := map[string]string{"@pi-acp": "c80baacb62975ab906a92063246eddfcfaa15d7b6bf7fe235a1ec40c8f3f709e"}
	for name, body := range map[string]string{"pi-acp": piLauncherFixture, piMain: piMain} {
		if err := os.WriteFile(filepath.Join(dir, "bin", name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
		receipt[name] = fmt.Sprintf("%x", sha256.Sum256([]byte(body)))
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "receipt.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	return root, filepath.Join(dir, "bin")
}

func TestHarnessInventoryDetectsMissingAndRestoredPiRuntime(t *testing.T) {
	_, bin := managedPi(t)
	entrypoint := filepath.Join(bin, piMain)
	synctest.Test(t, func(t *testing.T) {
		row := harnessRow(t, new(harnessAdmin), "pi")
		settled := func() appwire.HarnessEntry {
			t.Helper()
			time.Sleep(10 * time.Second)
			row()
			synctest.Wait()
			return row()
		}
		if e := settled(); !e.Installed || e.RepairRequired {
			t.Fatalf("initial publication: %+v", e)
		}
		parent := filepath.Dir(entrypoint)
		st, err := os.Stat(parent)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(entrypoint); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(parent, st.ModTime(), st.ModTime()); err != nil {
			t.Fatal(err)
		}
		if e := settled(); !e.RepairRequired || e.RepairComponent != "pi-acp" {
			t.Fatalf("missing nested runtime: %+v", e)
		}
		if err := os.WriteFile(entrypoint, []byte(piMain), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(parent, st.ModTime(), st.ModTime()); err != nil {
			t.Fatal(err)
		}
		if e := settled(); !e.Installed || e.RepairRequired || e.RepairComponent != "" {
			t.Fatalf("repaired publication: %+v", e)
		}
	})
}

func TestHarnessInventoryDetectsInPlaceNestedDamage(t *testing.T) {
	_, bin := managedPi(t)
	entrypoint := filepath.Join(bin, piMain)
	synctest.Test(t, func(t *testing.T) {
		row := harnessRow(t, new(harnessAdmin), "pi")
		settled := func() appwire.HarnessEntry {
			t.Helper()
			time.Sleep(10 * time.Second)
			row()
			synctest.Wait()
			return row()
		}
		if e := settled(); !e.Installed || e.RepairRequired {
			t.Fatalf("initial publication: %+v", e)
		}
		// Overwritten in place: the recorded name survives, the publication
		// directory's own timestamps never move, and only the recorded
		// shape changed. Ambient polls must still schedule the byte walk.
		if err := os.WriteFile(entrypoint, []byte("tampered"), 0700); err != nil {
			t.Fatal(err)
		}
		if e := settled(); !e.RepairRequired || e.RepairComponent != "pi-acp" {
			t.Fatalf("in-place nested damage: %+v", e)
		}
		if err := os.WriteFile(entrypoint, []byte(piMain), 0700); err != nil {
			t.Fatal(err)
		}
		if e := settled(); !e.Installed || e.RepairRequired || e.RepairComponent != "" {
			t.Fatalf("repaired publication: %+v", e)
		}
	})
}

func TestManagedPiLaunchAdmissionRecoversWithoutSettingsRefresh(t *testing.T) {
	root, bin := managedPi(t)
	if err := acpprofile.Enable(root, "pi"); err != nil {
		t.Fatal(err)
	}
	sessionID := hubtest.SessionID(t)
	daemon, _ := startSkillInputHubDaemon(t, sessionID, appwire.ThreadCapabilities{Send: true}, nil)
	runDir := t.TempDir()
	entry := localEntry(daemon.URL, sessionID)
	var spawns atomic.Int32
	spawner := &fakeRPCSpawner{spawn: func(_ context.Context, req hubcore.SpawnRequest) (rendezvous.Entry, error) {
		spawns.Add(1)
		if req.ACPHarness != "pi" {
			return rendezvous.Entry{}, fmt.Errorf("spawned harness %q, want pi", req.ACPHarness)
		}
		writeRendezvous(t, runDir, entry)
		return entry, nil
	}}
	hub := newHubRPCTestServer(t, testWebConfig(t, hubcore.WebConfig{
		RunDir: runDir, LaunchConfigRoot: t.TempDir(), Spawner: spawner,
		Roster: hubcore.NewRoster(runDir, fakeProber{sessionID: sessionID, status: appwire.ThreadStatusActive}),
	}))
	defer hub.Close()
	client := dialHubRPCInitialized(t, hub)
	defer client.Close()
	catalog := func(want ...string) {
		t.Helper()
		var list appwire.HarnessListResponse
		if err := client.Request(t.Context(), appwire.MethodEvenerHarnessesList, appwire.HarnessListParams{}, &list); err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, h := range list.Data {
			ids = append(ids, h.ID)
		}
		if !slices.Equal(ids, want) {
			t.Errorf("catalog = %v, want %v", ids, want)
		}
	}
	catalog("evener", "fixture", "pi")
	entrypoint := filepath.Join(bin, piMain)
	if err := os.Remove(entrypoint); err != nil {
		t.Fatal(err)
	}
	catalog("evener", "fixture")
	if _, err := (&HubSpawner{EvenerBinary: "/bin/false", RunDir: runDir}).Resume(t.Context(), hubcore.ResumeRequest{ACPHarness: "pi", SessionID: sessionID, StateDir: root, WorkingDir: t.TempDir()}); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("resume owner admitted damaged Pi: %v", err)
	}
	params := appwire.ThreadStartParams{Harness: "pi", CWD: t.TempDir(), Input: []appwire.InputItem{{Type: "text", Text: "hello"}}}
	t.Run("damaged start", func(t *testing.T) {
		_, err := appwiretest.ThreadStart(t.Context(), client, params)
		wire, data := wireErrorData(t, err)
		if wire.Code != appwire.CodeUnavailable || data.MutationOutcome != appwire.MutationOutcomeNotAccepted || spawns.Load() != 0 {
			t.Fatalf("refusal = %+v, data = %+v, spawns = %d", wire, data, spawns.Load())
		}
	})
	testwait.Until(t, "Settings records repair without unregistering Pi", func() bool {
		var inv appwire.HarnessInventoryResponse
		if err := client.Request(t.Context(), appwire.MethodEvenerHarnessList, appwire.EmptyParams{}, &inv); err != nil {
			t.Fatal(err)
		}
		for _, e := range inv.Entries {
			if e.ID == "pi" && !e.Inspecting {
				if !e.Registered || !e.Installed || !e.LaunchBlocked || !e.RepairRequired {
					t.Fatalf("damaged Pi inventory: %+v", e)
				}
				return true
			}
		}
		return false
	})
	if err := os.WriteFile(entrypoint, []byte(piMain), 0700); err != nil {
		t.Fatal(err)
	}
	started, err := appwiretest.ThreadStart(t.Context(), client, params)
	if err != nil || started.Thread.ID != sessionID || spawns.Load() != 1 {
		t.Fatalf("restored start: thread=%q spawns=%d err=%v", started.Thread.ID, spawns.Load(), err)
	}
	catalog("evener", "fixture", "pi")
}

func BenchmarkManagedPiInventory(b *testing.B) {
	if os.Getenv("EVENER_ACP_INSTALL_E2E") != "1" {
		b.Skip("requires real release downloads")
	}
	b.Setenv("XDG_STATE_HOME", b.TempDir())
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		b.Fatal(err)
	}
	if err := acpinstall.Install(b.Context(), root, "pi"); err != nil {
		b.Fatal(err)
	}
	b.Run("background_presence", func(b *testing.B) {
		for b.Loop() {
			if acpinstall.RecordedFilesFingerprint(root, "pi") == "" {
				b.Fatal("incomplete installation")
			}
		}
	})
	h := new(harnessAdmin)
	poll := func() bool {
		rows, err := h.list(b.Context(), appwire.EmptyParams{})
		if err != nil {
			b.Fatal(err)
		}
		for _, row := range rows.Entries {
			if row.ID == "pi" {
				if !row.Installed || row.RepairRequired {
					b.Fatal("unhealthy installation")
				}
				return !row.Inspecting
			}
		}
		b.Fatal("missing Pi inventory")
		return false
	}
	testwait.Until(b, "initial Pi verification", poll)
	b.Run("settled_list", func(b *testing.B) {
		for b.Loop() {
			poll()
		}
	})
}

func TestHarnessMissingExecutableDisallowsInstall(t *testing.T) {
	h, bin, row := managedCodex(t)
	// An adapter on PATH cannot replace the managed connector: the built-in
	// connector resolves only from its managed directory.
	if err := os.Symlink("/bin/sh", filepath.Join(os.Getenv("PATH"), "codex-acp")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(bin, "codex-acp")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.action(t.Context(), appwire.HarnessActionParams{ID: "codex", Action: "install"}); err == nil {
		t.Fatal("accepted install over a damaged publication")
	}
	testwait.Until(t, "missing executable inspection", func() bool { return !row().Inspecting })
	if e := row(); e.Installed || !e.RepairRequired || e.RepairComponent != "codex-acp" {
		t.Fatalf("missing executable: %+v", e)
	}
}

func TestHarnessFailedVerificationSupersedesOpenedConnection(t *testing.T) {
	h, bin, row := managedCodex(t)
	check := func() appwire.HarnessEntry {
		t.Helper()
		r, err := h.action(t.Context(), appwire.HarnessActionParams{ID: "codex", Action: "check"})
		if err != nil {
			t.Fatal(err)
		}
		testwait.Until(t, "connection check", func() bool {
			op := row().Operation
			return op != nil && op.ID == r.Operation.ID && (op.Stage == "failed" || op.Stage == "complete")
		})
		return row()
	}
	if e := check(); e.Connection != "opened" {
		t.Fatalf("healthy connection: %+v", e)
	}
	if err := os.WriteFile(filepath.Join(bin, "companion"), []byte("damaged"), 0700); err != nil {
		t.Fatal(err)
	}
	if e := check(); !e.RepairRequired || e.Connection == "opened" || e.Operation.FailedStage != "checking" {
		t.Fatalf("damaged connection: %+v", e)
	}
}

func TestHarnessInspectionRecoversWithoutExecutingDamagedComponent(t *testing.T) {
	acpTestHost(t)
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "harnesses", "codex", "bin")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "launched")
	if err := os.WriteFile(filepath.Join(path, "codex-acp"), []byte("#!/bin/sh\n: >"+marker+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	h := new(harnessAdmin)
	row := harnessRow(t, h, "codex")
	h.hashMu.Lock()
	first := row()
	h.hashMu.Unlock()
	if !first.Inspecting || first.Registered {
		t.Fatalf("unverified inventory: %+v", first)
	}
	testwait.Until(t, "recovery inspection", func() bool { e := row(); return e.RepairRequired && !e.Inspecting })
	h.hashMu.Lock()
	next := row()
	h.hashMu.Unlock()
	if !next.RepairRequired || next.Inspecting {
		t.Fatalf("poll restarted unchanged inspection: %+v", next)
	}
	for _, action := range []string{"install", "enable"} {
		if _, err := h.action(t.Context(), appwire.HarnessActionParams{Action: action, ID: "codex"}); err == nil {
			t.Fatalf("accepted %s of damaged harness", action)
		}
	}
	result, err := h.action(t.Context(), appwire.HarnessActionParams{Action: "check", ID: "codex"})
	if err != nil {
		t.Fatal(err)
	}
	testwait.Until(t, "fresh repair result", func() bool {
		e := row()
		return e.RepairRequired && e.Operation != nil && e.Operation.ID == result.Operation.ID && e.Operation.FailedStage == "checking"
	})
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("ran an unverified component: %v", err)
	}
}
