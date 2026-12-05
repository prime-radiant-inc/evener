package hub

import (
	"os"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/envvars/userdirs"
	"primeradiant.com/evener/internal/testwait"
)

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
	row := func() appwire.HarnessEntry {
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
