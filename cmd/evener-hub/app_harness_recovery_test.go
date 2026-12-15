package hub

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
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

func managedOpenCode(t *testing.T) (*harnessAdmin, string, func() appwire.HarnessEntry) {
	t.Helper()
	acpTestHost(t)
	t.Setenv("PATH", t.TempDir())
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "harnesses", "opencode")
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pin := map[string]string{
		"darwin/amd64": "5f08d3f7d7555fdef8025f57aef89c5bc2448460827d4e225f815a308ce6976b",
		"darwin/arm64": "c0be3f34dde2fdcb31b25120f303c6ed5b69b828f16e5e0fbecff21a882adda1",
		"linux/amd64":  "8443113b3f3dfebf8b0fa91c4377e5519a62b9231732d9344a5df001e4a852b3",
		"linux/arm64":  "5b68c1f4c5e75b4134e664cc8f36d634d64208d4fcfe5bcf3b48bab699c2dbac",
	}[runtime.GOOS+"/"+runtime.GOARCH]
	if pin == "" {
		t.Skip("no managed OpenCode distribution")
	}
	receipt := map[string]string{"@opencode": pin}
	launcher := fmt.Sprintf("#!/bin/sh\nexport PROBE_TRACE=%q\nexec %q -test.run=^TestHarnessProbePeer$ -- harness-probe-peer\n", filepath.Join(root, "trace"), exe)
	for name, data := range map[string]string{"opencode": launcher, "companion": "dependency"} {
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
	if err := acpprofile.Enable(root, "opencode"); err != nil {
		t.Fatal(err)
	}
	h := new(harnessAdmin)
	h.cfg.LaunchConfigRoot = t.TempDir()
	row := harnessRow(t, h, "opencode")
	testwait.Until(t, "initial inspection", func() bool { return !row().Inspecting })
	if e := row(); !e.Installed || e.RepairRequired {
		t.Fatalf("fixture failed inspection: %+v", e)
	}
	return h, bin, row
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

func managedPi(t *testing.T) (root, bin string) {
	t.Helper()
	acpTestHost(t)
	t.Setenv("PATH", t.TempDir())
	root, err := userdirs.DefaultStateRoot()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "harnesses", "pi")
	entrypoint := filepath.Join(dir, "bin", piMain)
	if err := os.MkdirAll(filepath.Dir(entrypoint), 0700); err != nil {
		t.Fatal(err)
	}
	pins := map[string][2]string{
		"darwin/amd64": {"adb918b845625f184d8bea408d55eacaf21aa87238793c0f5b4f3b9737bce62b", "8a677b0219178efd6eb0e475457c4afb452b521a92f6e67845a73bd85727f2a8"},
		"darwin/arm64": {"d5f70e3c0cf7398eac239fd0261ee074d98b7ba7f6b43fe3617f052ed5b79d06", "23b25245dcfb9af7262f8ff142e9e2e0af025368117329e7a7458a51e5922f53"},
		"linux/amd64":  {"494e498f47d74d21f40b3386f6a5e921a3d49531a169cab55bbdaca0ea1fe25a", "1084aa36196bba4c3a5e69a1ee388a6e4ff729dad09445fbcd434b28fe3c24af"},
		"linux/arm64":  {"042d20ae885ee4f3b102815f3280b962c377b2e9fb44de4037908cc530eae4d4", "5ced2d48d1d7198739b7f86804de0171aefb6823b684b12341d3321afc3cb0b2"},
	}[runtime.GOOS+"/"+runtime.GOARCH]
	if pins[0] == "" {
		t.Skip("no managed Pi distribution")
	}
	receipt := map[string]string{"@pi-acp": "c80baacb62975ab906a92063246eddfcfaa15d7b6bf7fe235a1ec40c8f3f709e", "@pi": pins[0], "@node": pins[1]}
	for _, name := range []string{"pi-acp", "pi", "node", piMain} {
		if err := os.WriteFile(filepath.Join(dir, "bin", name), []byte(name), 0700); err != nil {
			t.Fatal(err)
		}
		receipt[name] = fmt.Sprintf("%x", sha256.Sum256([]byte(name)))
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
	entry := withSyntheticIdentity(localEntry(daemon.URL, sessionID))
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
	node := filepath.Join(bin, "node")
	if err := os.Remove(node); err != nil {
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
	if err := os.WriteFile(node, []byte("node"), 0700); err != nil {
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
	for _, fallback := range []bool{false, true} {
		t.Run(fmt.Sprintf("fallback=%t", fallback), func(t *testing.T) {
			h, bin, row := managedOpenCode(t)
			if fallback {
				if err := os.Symlink("/bin/sh", filepath.Join(os.Getenv("PATH"), "opencode")); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.Remove(filepath.Join(bin, "opencode")); err != nil {
				t.Fatal(err)
			}
			if _, err := h.action(t.Context(), appwire.HarnessActionParams{ID: "opencode", Action: "install"}); err == nil {
				t.Fatal("accepted install over a damaged publication")
			}
			testwait.Until(t, "missing executable inspection", func() bool { return !row().Inspecting })
			if e := row(); e.Installed != fallback || !e.RepairRequired || e.RepairComponent != "opencode" {
				t.Fatalf("missing executable: %+v", e)
			}
		})
	}
}

func TestHarnessFailedVerificationSupersedesOpenedConnection(t *testing.T) {
	h, bin, row := managedOpenCode(t)
	check := func() appwire.HarnessEntry {
		t.Helper()
		r, err := h.action(t.Context(), appwire.HarnessActionParams{ID: "opencode", Action: "check"})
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
	path := filepath.Join(root, "harnesses", "opencode", "bin")
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "launched")
	if err := os.WriteFile(filepath.Join(path, "opencode"), []byte("#!/bin/sh\n: >"+marker+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	h := new(harnessAdmin)
	row := harnessRow(t, h, "opencode")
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
		if _, err := h.action(t.Context(), appwire.HarnessActionParams{Action: action, ID: "opencode"}); err == nil {
			t.Fatalf("accepted %s of damaged harness", action)
		}
	}
	result, err := h.action(t.Context(), appwire.HarnessActionParams{Action: "check", ID: "opencode"})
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
