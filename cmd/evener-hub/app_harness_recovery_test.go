package hub

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/testwait"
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
	row := openCodeRow(t, h)
	testwait.Until(t, "initial inspection", func() bool { return !row().Inspecting })
	if e := row(); !e.Installed || e.RepairRequired {
		t.Fatalf("fixture failed inspection: %+v", e)
	}
	return h, bin, row
}

func openCodeRow(t *testing.T, h *harnessAdmin) func() appwire.HarnessEntry {
	return func() appwire.HarnessEntry {
		t.Helper()
		result, err := h.list(t.Context(), appwire.EmptyParams{})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range result.Entries {
			if e.ID == "opencode" {
				return e
			}
		}
		t.Fatal("missing built-in")
		return appwire.HarnessEntry{}
	}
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
	row := openCodeRow(t, h)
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
