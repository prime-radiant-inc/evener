package appwire

import (
	"encoding/json"
	"testing"
)

func TestSpawnSlashCatalogParamsMatchThreadStartSpelling(t *testing.T) {
	data, err := json.Marshal(SpawnSlashCatalogParams{
		CWD:             "/repo",
		Harness:         "evener",
		LaunchOverrides: &LaunchConfigLayer{},
	})
	if err != nil {
		t.Fatal(err)
	}
	var raw map[string]any
	if err := json.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"cwd", "harness", "launchOverrides"} {
		if _, ok := raw[key]; !ok {
			t.Fatalf("params JSON = %v, missing %q", raw, key)
		}
	}
}
