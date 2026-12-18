package acpdiag

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"sync"
	"testing"
	"time"

	"primeradiant.com/evener/internal/acpclient"
)

func sampleDiagnostic() Diagnostic {
	return Diagnostic{
		ID: "pi", Time: time.Date(2026, 12, 17, 14, 2, 0, 0, time.UTC), Launcher: LauncherSession, WorkingDir: "/work",
		Class: ClassHarnessError, Step: "session_new", Elapsed: 800 * time.Millisecond,
		Exit:       acpclient.Exit{Code: 1, Confirmed: true},
		Resolution: Resolution{Source: "path", Agent: "pi", AgentPath: "/usr/bin/pi"},
		PATH:       "/usr/bin", Account: "me", DeclaredEnv: []EnvName{{Name: "KEY", Set: true}},
		Peer: &acpclient.PeerError{Code: -32000, Message: "peer"}, Stderr: "stderr",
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
	info, err := os.Stat(Path(root, "pi"))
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

func TestLoadReportsUnreadableRecord(t *testing.T) {
	root := t.TempDir()
	if err := Record(root, sampleDiagnostic()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(Path(root, "pi"), []byte(`{"id":"on`), 0600); err != nil {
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
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := sampleDiagnostic()
			d.WorkingDir = strconv.Itoa(i)
			d.Stderr = string(make([]byte, 64<<10))
			if err := Record(root, d); err != nil {
				t.Error(err)
			}
		}()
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
	got, ok := ConsumeLaunchFile(root, path)
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("ConsumeLaunchFile = %+v, %v", got, ok)
	}
	if _, found, err := Load(root, "pi"); !found || err != nil {
		t.Fatalf("history Load = %v, %v", found, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("launch file still present: %v", err)
	}

	other := t.TempDir()
	if _, ok := ConsumeLaunchFile(other, path); ok {
		t.Fatal("ConsumeLaunchFile reported a missing file")
	}
	if _, err := os.Stat(filepath.Dir(Path(other, "pi"))); !os.IsNotExist(err) {
		t.Fatalf("a missing launch file touched history: %v", err)
	}
}
