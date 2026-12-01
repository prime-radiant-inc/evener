package acpprofile

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"
)

// FuzzRegistryDiscovery checks that discovery exposes only installed harnesses,
// with their configured identities, executables and ordered arguments intact.
func FuzzRegistryDiscovery(f *testing.F) {
	f.Add(uint16(0), "")
	f.Add(uint16(17), "--stdio\x00two words\x00\x00--stdio")
	f.Add(uint16(0xffff), "雪\x00\"quoted\"\\path\n\x00")

	f.Fuzz(func(t *testing.T, suffix uint16, rawArgs string) {
		id := fmt.Sprintf("custom-%x", suffix)
		missingID := id + "-missing"
		args := []string{}
		if rawArgs != "" {
			rawArgs = rawArgs[:min(len(rawArgs), 256)]
			args = strings.Split(strings.ToValidUTF8(rawArgs, "\uFFFD"), "\x00")
		}

		root, err := filepath.Abs(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		command := filepath.Join(root, "installed harness")
		if err := os.WriteFile(command, nil, 0o700); err != nil {
			t.Fatal(err)
		}
		registry, err := toml.Marshal(map[string][]map[string]any{
			"harness": {
				{"id": missingID, "command": filepath.Join(root, "absent")},
				{"id": id, "command": command, "args": args},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		writeRegistry(t, root, string(registry))

		checkProfile := func(p Profile) {
			t.Helper()
			if p.ID != id || p.Command != command || !slices.Equal(p.Args, args) {
				t.Fatalf("got (%q, %q, %q); want (%q, %q, %q)", p.ID, p.Command, p.Args, id, command, args)
			}
		}
		listed, err := Load(root)
		if err != nil || len(listed) != 1 {
			t.Fatalf("Load returned %d profiles, err=%v; want one installed profile", len(listed), err)
		}
		checkProfile(listed[0])
		found, err := Lookup(root, id)
		if err != nil {
			t.Fatal(err)
		}
		checkProfile(found)
		if _, err := Lookup(root, missingID); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Lookup(%q): got %v, want os.ErrNotExist", missingID, err)
		}
	})
}
