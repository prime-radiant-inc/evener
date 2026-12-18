package acpdiag

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// FuzzConsumeLaunchFile checks that a launch file of any content either reads
// as no diagnostic or moves into the profile's history whole and leaves no
// file behind.
func FuzzConsumeLaunchFile(f *testing.F) {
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
		d, ok, err := ConsumeLaunchFile(root, path)
		if !ok {
			if err != nil {
				t.Fatalf("no diagnostic read but err = %v", err)
			}
			return
		}
		if err != nil {
			if _, statErr := os.Stat(path); statErr != nil {
				t.Fatalf("launch file lost after a failed record: %v", statErr)
			}
			return
		}
		if _, statErr := os.Stat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("launch file kept after it was recorded: %v", statErr)
		}
		got, found, err := Load(root, d.ID)
		if err != nil || !found {
			t.Fatalf("recorded diagnostic not loadable: found=%v err=%v", found, err)
		}
		want, _ := json.Marshal(d)
		have, _ := json.Marshal(got)
		if !bytes.Equal(want, have) {
			t.Fatalf("history changed the diagnostic:\n%s\n%s", want, have)
		}
	})
}
