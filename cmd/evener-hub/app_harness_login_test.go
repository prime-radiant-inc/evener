package hub

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"primeradiant.com/evener/internal/acpprofile"
)

func TestHarnessLoginCommandRunsOnOwningHost(t *testing.T) {
	for _, tc := range []struct {
		id, adapter, cli, wantOutput string
		managed                      bool
	}{
		{"pi", "pi-acp", "pi", "0:", true},
		{"opencode", "opencode", "opencode", "2:auth|login", false},
		{"codex", "codex-acp", "codex", "1:login", true},
		{"antigravity", "agy", "agy", "2:acp|--login", false},
		{"claude", "claude-agent-acp", "claude", "2:auth|login", true},
	} {
		for _, source := range []string{"private", "external", "missing-cli", "override"} {
			if source == "missing-cli" && tc.cli == tc.adapter {
				continue
			}
			t.Run(tc.id+"/"+source, func(t *testing.T) {
				home := t.TempDir()
				root := filepath.Join(home, "owner's $(exit 17); $HOME")
				terminal := filepath.Join(home, "terminal")
				bin := filepath.Join(root, "service bin")
				companions := filepath.Join(root, "service companions")
				if source == "private" {
					bin = filepath.Join(root, "harnesses", tc.id, "bin")
					companions = bin
				}
				for _, dir := range []string{root, terminal, bin, companions} {
					if err := os.MkdirAll(dir, 0700); err != nil {
						t.Fatal(err)
					}
				}
				if source == "private" {
					t.Setenv("PATH", terminal)
				} else {
					t.Setenv("PATH", bin+":"+companions)
				}
				write := func(path, body string) {
					t.Helper()
					if err := os.WriteFile(path, []byte(body), 0700); err != nil {
						t.Fatal(err)
					}
				}
				write(filepath.Join(bin, tc.adapter), "#!/bin/sh\nexit 21\n")
				write(filepath.Join(terminal, tc.cli), "#!/bin/sh\nexec fixture-companion \"$@\"\n")
				if source != "missing-cli" {
					write(filepath.Join(bin, tc.cli), "#!/bin/sh\nexec fixture-companion \"$@\"\n")
				}
				// Report argc so a zero-argument invocation differs from no invocation.
				const companion = "#!/bin/sh\nIFS='|'\nprintf '%s:%s' \"$#\" \"$*\"\n"
				write(filepath.Join(companions, "fixture-companion"), companion)
				// A login command that resolves the agent on PATH finds its
				// companion on that same PATH.
				write(filepath.Join(terminal, "fixture-companion"), companion)
				if source == "override" {
					write(filepath.Join(root, "acp-harnesses.toml"), "[[harness]]\nid='"+tc.id+"'\ncommand='/bin/sh'\n")
				}
				rows, err := acpprofile.Inventory(root)
				if err != nil {
					t.Fatal(err)
				}
				for _, row := range rows {
					if row.ID != tc.id {
						continue
					}
					data, err := json.Marshal(harnessEntry(row))
					if err != nil {
						t.Fatal(err)
					}
					var entry map[string]json.RawMessage
					if err := json.Unmarshal(data, &entry); err != nil {
						t.Fatal(err)
					}
					var loginCommand string
					if raw, ok := entry["loginCommand"]; ok {
						if err := json.Unmarshal(raw, &loginCommand); err != nil {
							t.Fatal(err)
						}
					}
					if source == "override" || source == "missing-cli" || source == "external" && tc.managed {
						if loginCommand != "" {
							t.Fatalf("unexpected vendor command: %q", loginCommand)
						}
						return
					}
					cmd := exec.Command("/bin/sh", "-c", loginCommand)
					if source == "private" && tc.id == "pi" {
						// The terminal can have a different Pi and companions than the service.
						terminal = t.TempDir()
						write(filepath.Join(terminal, tc.cli), "#!/bin/sh\nexit 22\n")
						write(filepath.Join(terminal, "fixture-companion"), "#!/bin/sh\nexit 23\n")
					}
					cmd.Env = []string{"PATH=" + terminal, "HOME=" + home}
					cmd.Dir = home
					if out, err := cmd.CombinedOutput(); err != nil || string(out) != tc.wantOutput {
						t.Fatalf("inventory command %q: output %q, err %v", loginCommand, out, err)
					}
					return
				}
				t.Fatalf("missing inventory row %q", tc.id)
			})
		}
	}
}
