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
)

func sampleDiagnostic() Diagnostic {
	return Diagnostic{
		ID: "pi", Time: time.Date(2026, 12, 17, 14, 2, 0, 0, time.UTC), Launcher: LauncherSession, WorkingDir: "/work",
		Class: ClassHarnessError, Step: "session_new", ElapsedMS: 800,
		Exit:       Exit{Code: 1, Confirmed: true},
		Resolution: Resolution{Source: "path", Agent: "pi", AgentPath: "/usr/bin/pi"},
		PATH:       "/usr/bin", Account: "me", DeclaredEnv: []EnvName{{Name: "KEY", Set: true}},
		Peer: &PeerError{Code: -32000, Message: "peer"}, Stderr: "stderr",
		NextStep: "step", Error: "error",
	}
}

// TestOverlappingLaunchFilesEachReachHistory runs two failing launches of one
// profile at once: each writes its own launch file and each is recorded into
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
			d, ok, err := RecordLaunchFile(root, paths[i])
			if err != nil || !ok || d.WorkingDir != strconv.Itoa(i) {
				t.Errorf("record %d = %+v, %v, %v", i, d.WorkingDir, ok, err)
			}
		})
	}
	wg.Wait()
	got, found, err := Load(root, "pi")
	if err != nil || !found || (got.WorkingDir != "0" && got.WorkingDir != "1") {
		t.Fatalf("Load = %+v, %v, %v", got.WorkingDir, found, err)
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
	want.NextStep = NextStep(want)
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

func TestRecordLaunchFileRecordsAndLeavesTheFile(t *testing.T) {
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
	got, ok, err := RecordLaunchFile(root, path)
	if err != nil || !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("RecordLaunchFile = %+v, %v", got, ok)
	}
	if _, found, err := Load(root, "pi"); !found || err != nil {
		t.Fatalf("history Load = %v, %v", found, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("launch file not left in place: %v", err)
	}

	other := t.TempDir()
	missing := filepath.Join(t.TempDir(), "missing.json")
	if _, ok, err := RecordLaunchFile(other, missing); ok || err != nil {
		t.Fatal("RecordLaunchFile reported a missing file")
	}
	if _, err := os.Stat(filepath.Join(other, "harness-diagnostics")); !os.IsNotExist(err) {
		t.Fatalf("a missing launch file touched history: %v", err)
	}

	bad := want
	bad.ID = "../escape"
	badPath := filepath.Join(t.TempDir(), "bad.json")
	if err := WriteLaunchFile(badPath, bad); err != nil {
		t.Fatal(err)
	}
	failedRoot := t.TempDir()
	got, ok, err = RecordLaunchFile(failedRoot, badPath)
	if !ok || err == nil || got.ID != bad.ID {
		t.Fatalf("RecordLaunchFile = %+v, %v, %v; want the diagnostic read and a recording error", got, ok, err)
	}
	if _, err := os.Stat(badPath); err != nil {
		t.Fatalf("launch file not left in place after a failed record: %v", err)
	}
	if entries, _ := os.ReadDir(failedRoot); len(entries) != 0 {
		t.Fatalf("root holds %v", entries)
	}
}

// A launch the hub stopped for its startup deadline keeps what the worker
// saw, under the timed-out class and that class's next step.
func TestRecordTimedOutLaunchFileKeepsLaunchFacts(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(t.TempDir(), "launch.json")
	saved := sampleDiagnostic()
	saved.Class = ClassUnknown
	saved.NextStep = NextStep(saved)
	if err := WriteLaunchFile(path, saved); err != nil {
		t.Fatal(err)
	}
	got, ok, err := RecordTimedOutLaunchFile(root, path)
	if err != nil || !ok {
		t.Fatalf("RecordTimedOutLaunchFile = %+v, %v, %v", got, ok, err)
	}
	want := saved
	want.Class = ClassTimedOut
	want.NextStep = NextStep(want)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("diagnostic = %+v, want %+v", got, want)
	}
	recorded, found, err := Load(root, "pi")
	if err != nil || !found || !reflect.DeepEqual(recorded, want) {
		t.Fatalf("history = %+v, %v, %v", recorded, found, err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("launch file not left in place: %v", err)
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

// A record written by an earlier release decodes and re-encodes to the same
// bytes, so the types behind its exit and peer objects may move without
// changing the file format.
func TestRecordJSONIsStable(t *testing.T) {
	const golden = `{"id":"pi","time":"2026-12-17T14:02:00Z","launcher":"session","working_dir":"/work","class":"harness_error","next_step":"step","step":"session_new","elapsed_ms":800,` +
		`"exit":{"code":3,"signal":"killed","by_evener":true,"confirmed":true},` +
		`"resolution":{"source":"path","registry_path":"/reg.toml","connector":"/c","connector_version":"1","agent":"pi","agent_path":"/bin/pi","command":"/cmd",` +
		`"agent_real_path":"/real/pi","node":"/bin/node","missing":{"program":"pi","install":"npm i"},"launch_blocked":true,` +
		`"shadowed":[{"program":"pi","path":"/old/pi","state":"shadowed"}],"registry_error":"parse"},` +
		`"initialize_name":"peer","initialize_version":"1.2","agent_version":"9.9","path":"/bin","account":"me",` +
		`"declared_env":[{"name":"KEY","set":true}],"peer":{"code":-32000,"message":"peer","data":{"k":"v"}},"stderr":"e","error":"err"}`
	var d Diagnostic
	if err := json.Unmarshal([]byte(golden), &d); err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != golden {
		t.Fatalf("record re-encoded differently:\n got %s\nwant %s", got, golden)
	}
}

// A record written before the current next-step text keeps its stored text on
// disk; every reader gets the text derived from the diagnostic now.
func TestLoadDerivesNextStepFromTheDiagnostic(t *testing.T) {
	root := t.TempDir()
	stale := sampleDiagnostic()
	stale.NextStep = "stale text from an earlier release"
	if err := Record(root, stale); err != nil {
		t.Fatal(err)
	}
	got, found, err := Load(root, "pi")
	if err != nil || !found {
		t.Fatalf("Load = %v, %v", found, err)
	}
	if want := NextStep(got); got.NextStep != want {
		t.Fatalf("loaded NextStep = %q, want the derived %q", got.NextStep, want)
	}
	onDisk, err := read(filepath.Join(root, "harness-diagnostics", "pi.json"))
	if err != nil {
		t.Fatal(err)
	}
	if onDisk.NextStep != stale.NextStep {
		t.Fatalf("Load rewrote the stored next step to %q", onDisk.NextStep)
	}
}
