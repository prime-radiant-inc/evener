package acpdiag

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// FuzzRecordLaunchFile checks that a launch file of any content either reads
// as no diagnostic or is recorded into the profile's history whole, and that
// the file is left in place either way: the caller owns its removal.
func FuzzRecordLaunchFile(f *testing.F) {
	valid, err := json.Marshal(sampleDiagnostic())
	if err != nil {
		f.Fatal(err)
	}
	f.Add(valid)
	f.Add([]byte(`{"id":"../escape","elapsed_ms":"x"}`))
	f.Add([]byte(`{"id":"pi","exit":null,"peer":{"data":[1]}}`))
	f.Add([]byte(""))

	f.Fuzz(func(t *testing.T, data []byte) {
		root := t.TempDir()
		path := filepath.Join(t.TempDir(), "launch.json")
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		d, ok, err := RecordLaunchFile(root, path)
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("launch file not left in place: %v", statErr)
		}
		if !ok {
			if err != nil {
				t.Fatalf("no diagnostic read but err = %v", err)
			}
			return
		}
		if err != nil {
			return
		}
		got, found, err := Load(root, d.ID)
		if err != nil || !found {
			t.Fatalf("recorded diagnostic not loadable: found=%v err=%v", found, err)
		}
		d.NextStep = NextStep(d)
		want, _ := json.Marshal(d)
		have, _ := json.Marshal(got)
		if !bytes.Equal(want, have) {
			t.Fatalf("history changed the diagnostic:\n%s\n%s", want, have)
		}
	})
}
