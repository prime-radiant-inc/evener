package acpdiag

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/internal/acpclient"
)

func sampleDiagnostic() Diagnostic {
	return Diagnostic{
		ID: "pi", Time: time.Date(2026, 12, 17, 14, 2, 0, 0, time.UTC), Launcher: LauncherSession, WorkingDir: "/work",
		Class: ClassHarnessError, Step: "session_new", ElapsedMS: 800,
		Exit:       acpclient.Exit{Code: 1, Confirmed: true},
		Resolution: Resolution{Source: "path", Agent: "pi", AgentPath: "/usr/bin/pi"},
		PATH:       "/usr/bin", Account: "me", DeclaredEnv: []EnvName{{Name: "KEY", Set: true}},
		Peer: &acpclient.PeerError{Code: -32000, Message: "peer"}, Stderr: "stderr",
		NextStep: "step", Error: "error",
	}
}

// TestOverlappingLaunchFilesEachReachHistory runs two failing launches of one
// profile at once: each writes its own launch file and each is consumed into
// the record without tearing it.
func TestOverlappingLaunchFilesEachReachHistory(t *testing.T) {
	root := t.TempDir()
	dir := t.TempDir()
	var wg sync.WaitGroup
	paths := make([]string, 2)
	for i := range paths {
		paths[i] = filepath.Join(dir, "launch-"+strconv.Itoa(i)+".json")
		d := sampleDiagnostic()
		d.WorkingDir = strconv.Itoa(i)
		d.Stderr = strings.Repeat("x", 64<<10)
		if err := WriteLaunchFile(paths[i], d); err != nil {
			t.Fatal(err)
		}
	}
	for i := range paths {
		wg.Go(func() {
			d, ok, err := ConsumeLaunchFile(root, paths[i])
			if err != nil || !ok || d.WorkingDir != strconv.Itoa(i) {
				t.Errorf("consume %d = %+v, %v, %v", i, d.WorkingDir, ok, err)
			}
		})
	}
	wg.Wait()
	got, found, err := Load(root, "pi")
	if err != nil || !found || (got.WorkingDir != "0" && got.WorkingDir != "1") {
		t.Fatalf("Load = %+v, %v, %v", got.WorkingDir, found, err)
	}
	for _, path := range paths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("launch file %s remains: %v", path, err)
		}
	}
}

func TestRecordStoresElapsedInMilliseconds(t *testing.T) {
	data, err := json.Marshal(sampleDiagnostic())
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(data, &keys); err != nil {
		t.Fatal(err)
	}
	if _, ok := keys["elapsed"]; ok || string(keys["elapsed_ms"]) != "800" {
		t.Fatalf("elapsed keys: %s", data)
	}
}

func TestRecordLoadClearRoundTrip(t *testing.T) {
	root := t.TempDir()
	want := sampleDiagnostic()
	if err := Record(root, want); err != nil {
		t.Fatal(err)
	}
	got, found, err := Load(root, "pi")
	if err != nil || !found {
		t.Fatalf("Load = %v, %v", found, err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip changed the diagnostic:\n got %+v\nwant %+v", got, want)
	}
	info, err := os.Stat(filepath.Join(root, "harness-diagnostics", "pi.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("record mode = %v, want 0600", info.Mode().Perm())
	}
	if err := Clear(root, "pi"); err != nil {
		t.Fatal(err)
	}
	if _, found, err := Load(root, "pi"); found || err != nil {
		t.Fatalf("Load after Clear = %v, %v", found, err)
	}
	if err := Clear(root, "pi"); err != nil {
		t.Fatalf("Clear of a missing record: %v", err)
	}
}

func TestClearOfMissingRecordCreatesNothing(t *testing.T) {
	root := t.TempDir()
	if err := Clear(root, "pi"); err != nil {
		t.Fatalf("Clear of a missing record: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "harness-diagnostics")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Clear created the record directory: %v", err)
	}
}

func TestLoadReportsUnreadableRecord(t *testing.T) {
	root := t.TempDir()
	if err := Record(root, sampleDiagnostic()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "harness-diagnostics", "pi.json"), []byte(`{"id":"on`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, found, err := Load(root, "pi"); found || err == nil {
		t.Fatalf("Load = found %v, err %v; want an error and not found", found, err)
	}
}

func TestConcurrentRecordsNeverTear(t *testing.T) {
	root := t.TempDir()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			d := sampleDiagnostic()
			d.WorkingDir = strconv.Itoa(i)
			d.Stderr = string(make([]byte, 64<<10))
			if err := Record(root, d); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if _, found, err := Load(root, "pi"); !found || err != nil {
		t.Fatalf("Load = %v, %v", found, err)
	}
}

func TestConsumeLaunchFileRecordsAndRemoves(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(t.TempDir(), "launch.json")
	want := sampleDiagnostic()
	if err := WriteLaunchFile(path, want); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("launch file stat = %v, %v", info, err)
	}
	got, ok, err := ConsumeLaunchFile(root, path)
	if err != nil || !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("ConsumeLaunchFile = %+v, %v", got, ok)
	}
	if _, found, err := Load(root, "pi"); !found || err != nil {
		t.Fatalf("history Load = %v, %v", found, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("launch file still present: %v", err)
	}

	other := t.TempDir()
	if _, ok, err := ConsumeLaunchFile(other, path); ok || err != nil {
		t.Fatal("ConsumeLaunchFile reported a missing file")
	}
	if _, err := os.Stat(filepath.Join(other, "harness-diagnostics")); !os.IsNotExist(err) {
		t.Fatalf("a missing launch file touched history: %v", err)
	}
}

// A launch the hub stopped for its startup deadline keeps what the worker
// saw, under the timed-out class and that class's next step.
func TestConsumeTimedOutLaunchFileKeepsLaunchFacts(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(t.TempDir(), "launch.json")
	saved := sampleDiagnostic()
	saved.Class = ClassUnknown
	saved.NextStep = nextStep(saved)
	if err := WriteLaunchFile(path, saved); err != nil {
		t.Fatal(err)
	}
	got, ok, err := ConsumeTimedOutLaunchFile(root, path)
	if err != nil || !ok {
		t.Fatalf("ConsumeTimedOutLaunchFile = %+v, %v, %v", got, ok, err)
	}
	want := saved
	want.Class = ClassTimedOut
	want.NextStep = nextStep(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("diagnostic = %+v, want %+v", got, want)
	}
	recorded, found, err := Load(root, "pi")
	if err != nil || !found || !reflect.DeepEqual(recorded, want) {
		t.Fatalf("history = %+v, %v, %v", recorded, found, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("launch file still present: %v", err)
	}
}

func TestInvalidIDsNeverReachTheFilesystem(t *testing.T) {
	for _, id := range []string{"../escape", "a/b", ""} {
		t.Run(id, func(t *testing.T) {
			root := t.TempDir()
			d := sampleDiagnostic()
			d.ID = id
			if err := Record(root, d); err == nil {
				t.Error("Record accepted the id")
			}
			if _, found, err := Load(root, id); found || err == nil {
				t.Errorf("Load = found %v, err %v", found, err)
			}
			if err := Clear(root, id); err == nil {
				t.Error("Clear accepted the id")
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 0 {
				t.Fatalf("root holds %v, %v; want nothing created", entries, err)
			}
		})
	}
}

func TestConsumeLaunchFileKeepsFileWhenRecordingFails(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(t.TempDir(), "launch.json")
	d := sampleDiagnostic()
	d.ID = "../escape"
	if err := WriteLaunchFile(path, d); err != nil {
		t.Fatal(err)
	}
	got, ok, err := ConsumeLaunchFile(root, path)
	if !ok || err == nil || got.ID != d.ID {
		t.Fatalf("ConsumeLaunchFile = %+v, %v, %v; want the diagnostic read and a recording error", got, ok, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("launch file not kept: %v", err)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Fatalf("root holds %v", entries)
	}
}
