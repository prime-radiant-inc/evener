package acpbridge

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/internal/acpdiag"
)

const harnessFailureTestSession = "sess-harness-failure"

func harnessFailureTestDiagnostic() acpdiag.Diagnostic {
	return acpdiag.Diagnostic{
		ID:     "claude",
		Time:   time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC),
		Class:  acpdiag.ClassTimedOut,
		Stderr: "boom",
		Error:  "exited",
	}
}

func harnessFailureFile(t *testing.T, stateDir string) string {
	t.Helper()
	dir, err := schema.SessionDir(stateDir, harnessFailureTestSession)
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "acp-harness-failure.json")
}

func TestHarnessFailureRoundTrip(t *testing.T) {
	stateDir := t.TempDir()
	saved := harnessFailureTestDiagnostic()
	saved.NextStep = "stale"
	if err := SaveHarnessFailure(stateDir, harnessFailureTestSession, saved); err != nil {
		t.Fatal(err)
	}
	got, found, err := LoadHarnessFailure(stateDir, harnessFailureTestSession)
	if err != nil || !found {
		t.Fatalf("load = found %v, err %v", found, err)
	}
	want := saved
	want.NextStep = acpdiag.NextStep(saved)
	if want.NextStep == saved.NextStep {
		t.Fatal("derived next step equals the stale value; the test proves nothing")
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("load = %+v, want %+v", got, want)
	}
	info, err := os.Stat(harnessFailureFile(t, stateDir))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
	if err := ClearHarnessFailure(stateDir, harnessFailureTestSession); err != nil {
		t.Fatal(err)
	}
	if _, found, err := LoadHarnessFailure(stateDir, harnessFailureTestSession); found || err != nil {
		t.Fatalf("load after clear = found %v, err %v", found, err)
	}
}

func TestClearMissingHarnessFailure(t *testing.T) {
	if err := ClearHarnessFailure(t.TempDir(), harnessFailureTestSession); err != nil {
		t.Fatal(err)
	}
}

func TestLoadUnreadableHarnessFailure(t *testing.T) {
	stateDir := t.TempDir()
	path := harnessFailureFile(t, stateDir)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"id":"cla`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, found, err := LoadHarnessFailure(stateDir, harnessFailureTestSession); found || err == nil {
		t.Fatalf("load = found %v, err %v; want not found and an error", found, err)
	}
}

func TestLoadSymlinkedHarnessFailure(t *testing.T) {
	stateDir := t.TempDir()
	path := harnessFailureFile(t, stateDir)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target.json")
	if err := os.WriteFile(target, []byte(`{"id":"claude"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if _, found, err := LoadHarnessFailure(stateDir, harnessFailureTestSession); found || err == nil {
		t.Fatalf("load = found %v, err %v; want not found and an error", found, err)
	}
}

func TestHarnessFailureRejectsBadSessionID(t *testing.T) {
	stateDir := t.TempDir()
	if err := SaveHarnessFailure(stateDir, "../escape", harnessFailureTestDiagnostic()); err == nil {
		t.Fatal("save accepted a bad session id")
	}
	if _, found, err := LoadHarnessFailure(stateDir, "../escape"); found || err == nil {
		t.Fatalf("load = found %v, err %v; want not found and an error", found, err)
	}
	if err := ClearHarnessFailure(stateDir, "../escape"); err == nil {
		t.Fatal("clear accepted a bad session id")
	}
	entries, err := os.ReadDir(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("state dir holds %d entries, want none", len(entries))
	}
}
