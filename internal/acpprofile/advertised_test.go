package acpprofile

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	acp "github.com/coder/acp-go-sdk"
)

func sampleOptions() []AdvertisedOption {
	return []AdvertisedOption{{
		ID: "model", Name: "Model", Category: "model", CurrentValue: "default",
		Values: []AdvertisedValue{{Value: "default", Name: "Default"}, {Value: "opus", Name: "Opus"}},
	}}
}

func TestFromSessionConfigOptions(t *testing.T) {
	values := make(acp.SessionConfigSelectOptionsUngrouped, 0, 2)
	values = append(values,
		acp.SessionConfigSelectOption{Value: "default", Name: "Default"},
		acp.SessionConfigSelectOption{Value: "opus", Name: "Opus"},
	)
	category := acp.SessionConfigOptionCategory("model")
	selects := acp.SessionConfigSelectOptions{Ungrouped: &values}
	options := []acp.SessionConfigOption{
		{Select: &acp.SessionConfigOptionSelect{
			Id: "model", Name: "Model", Category: &category,
			CurrentValue: "default", Options: selects,
		}},
		// Boolean options have no New Session surface yet.
		{Boolean: &acp.SessionConfigOptionBoolean{Id: "fast", Name: "Fast"}},
	}
	want := []AdvertisedOption{{
		ID: "model", Name: "Model", Category: "model", CurrentValue: "default",
		Values: []AdvertisedValue{{Value: "default", Name: "Default"}, {Value: "opus", Name: "Opus"}},
	}}
	if got := FromSessionConfigOptions(options); !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected conversion: %+v", got)
	}
}

func TestAdvertisedOptionsRoundtrip(t *testing.T) {
	root := t.TempDir()
	if err := SaveAdvertisedOptions(root, "claude", "fp-1", sampleOptions()); err != nil {
		t.Fatal(err)
	}
	got := AdvertisedOptionsFor(root, "claude", "fp-1")
	if len(got) != 1 || !reflect.DeepEqual(got[0], sampleOptions()[0]) {
		t.Fatalf("unexpected roundtrip: %+v", got)
	}
	// Saving options must never create harnesses/<id>, which Settings treats as
	// a managed installation directory requiring receipt.json.
	if _, err := os.Stat(filepath.Join(root, "harnesses", "claude")); !os.IsNotExist(err) {
		t.Fatalf("SaveAdvertisedOptions created managed harness dir: err=%v", err)
	}
	// The cache carries the fingerprint it was pinned to outside harnesses/<id>.
	data, err := os.ReadFile(filepath.Join(root, "harness-options", "claude.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Fingerprint string            `json:"fingerprint"`
		Options     []json.RawMessage `json:"options"`
	}
	if json.Unmarshal(data, &file) != nil || file.Fingerprint != "fp-1" || len(file.Options) != 1 {
		t.Fatalf("unexpected cache file: %s", data)
	}
	info, err := os.Stat(filepath.Join(root, "harness-options", "claude.json"))
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("cache permissions: %v %v", info, err)
	}
}

func TestAdvertisedOptionsEmptySliceIsCacheHit(t *testing.T) {
	root := t.TempDir()
	empty := FromSessionConfigOptions(nil)
	if empty == nil {
		t.Fatal("FromSessionConfigOptions(nil) returned nil, want non-nil empty slice")
	}
	if err := SaveAdvertisedOptions(root, "opencode", "fp-empty", empty); err != nil {
		t.Fatal(err)
	}
	got := AdvertisedOptionsFor(root, "opencode", "fp-empty")
	if got == nil || len(got) != 0 {
		t.Fatalf("AdvertisedOptionsFor empty cache = %#v, want non-nil empty slice", got)
	}
}

func TestAdvertisedOptionsFingerprintGate(t *testing.T) {
	root := t.TempDir()
	if err := SaveAdvertisedOptions(root, "claude", "fp-1", sampleOptions()); err != nil {
		t.Fatal(err)
	}
	if got := AdvertisedOptionsFor(root, "claude", "fp-2"); got != nil {
		t.Fatalf("stale fingerprint served: %+v", got)
	}
	if got := AdvertisedOptionsFor(root, "codex", "fp-1"); got != nil {
		t.Fatalf("unknown profile served: %+v", got)
	}
}

func TestAdvertisedOptionsAbsentAndMalformed(t *testing.T) {
	root := t.TempDir()
	if got := AdvertisedOptionsFor(root, "claude", "fp-1"); got != nil {
		t.Fatalf("absent cache served: %+v", got)
	}
	dir := filepath.Join(root, "harness-options")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "claude.json"), []byte("not json"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := AdvertisedOptionsFor(root, "claude", "fp-1"); got != nil {
		t.Fatalf("malformed cache served: %+v", got)
	}
}
