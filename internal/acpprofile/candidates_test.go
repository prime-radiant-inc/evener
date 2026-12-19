package acpprofile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func stageConnector(t *testing.T, root, id, connector string) {
	t.Helper()
	installAdapter(t, filepath.Join(root, "harnesses", id, "bin"), connector)
	enableManaged(t, root, id)
}

func TestInventoryListsShadowedAgent(t *testing.T) {
	root, first, second := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PATH", first+string(os.PathListSeparator)+second)
	stageConnector(t, root, "pi", "pi-acp")
	chosen := installAdapter(t, first, "pi")
	later := installAdapter(t, second, "pi")
	installAdapter(t, first, "node")

	entry := inventoryByID(t, root, "pi")
	if entry.AgentPath != chosen {
		t.Fatalf("AgentPath = %q, want %q", entry.AgentPath, chosen)
	}
	want := []Candidate{{Program: "pi", Path: later, State: CandidateShadowed}}
	if len(entry.Shadowed) != 1 || entry.Shadowed[0] != want[0] {
		t.Fatalf("Shadowed = %+v, want %+v", entry.Shadowed, want)
	}
}

func TestInventoryListsShadowedNode(t *testing.T) {
	root, first, second := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PATH", first+string(os.PathListSeparator)+second)
	stageConnector(t, root, "pi", "pi-acp")
	installAdapter(t, first, "pi")
	chosen := installAdapter(t, first, "node")
	later := installAdapter(t, second, "node")

	entry := inventoryByID(t, root, "pi")
	if entry.Node != chosen {
		t.Fatalf("Node = %q, want %q", entry.Node, chosen)
	}
	want := Candidate{Program: "node", Path: later, State: CandidateShadowed}
	if len(entry.Shadowed) != 1 || entry.Shadowed[0] != want {
		t.Fatalf("Shadowed = %+v, want [%+v]", entry.Shadowed, want)
	}
}

func TestInventoryMarksNonExecutableAgentCopy(t *testing.T) {
	root, first, second := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PATH", first+string(os.PathListSeparator)+second)
	stageConnector(t, root, "pi", "pi-acp")
	broken := filepath.Join(first, "pi")
	if err := os.WriteFile(broken, []byte("not executable"), 0600); err != nil {
		t.Fatal(err)
	}
	chosen := installAdapter(t, second, "pi")
	installAdapter(t, second, "node")

	entry := inventoryByID(t, root, "pi")
	if entry.AgentPath != chosen {
		t.Fatalf("AgentPath = %q, want %q", entry.AgentPath, chosen)
	}
	want := Candidate{Program: "pi", Path: broken, State: CandidateNotExecutable}
	if len(entry.Shadowed) != 1 || entry.Shadowed[0] != want {
		t.Fatalf("Shadowed = %+v, want [%+v]", entry.Shadowed, want)
	}
}

func TestInventoryDanglingSymlinkIsNotExecutable(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	stageConnector(t, root, "pi", "pi-acp")
	link := filepath.Join(bin, "pi")
	if err := os.Symlink(filepath.Join(bin, "gone"), link); err != nil {
		t.Fatal(err)
	}

	entry := inventoryByID(t, root, "pi")
	if entry.Missing == nil || entry.Missing.Program != "pi" {
		t.Fatalf("Missing = %+v, want program pi", entry.Missing)
	}
	want := Candidate{Program: "pi", Path: link, State: CandidateNotExecutable}
	if len(entry.Shadowed) != 1 || entry.Shadowed[0] != want {
		t.Fatalf("Shadowed = %+v, want [%+v]", entry.Shadowed, want)
	}
}

func TestInventoryDuplicatePathEntryIsNotShadowed(t *testing.T) {
	root, a, b := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PATH", strings.Join([]string{a, b, a}, string(os.PathListSeparator)))
	stageConnector(t, root, "pi", "pi-acp")
	chosen := installAdapter(t, a, "pi")
	later := installAdapter(t, b, "pi")
	installAdapter(t, a, "node")

	entry := inventoryByID(t, root, "pi")
	want := Candidate{Program: "pi", Path: later, State: CandidateShadowed}
	if entry.AgentPath != chosen || len(entry.Shadowed) != 1 || entry.Shadowed[0] != want {
		t.Fatalf("AgentPath = %q, Shadowed = %+v, want one %+v", entry.AgentPath, entry.Shadowed, want)
	}
}

func TestInventoryAliasedPathDirectoryIsNotShadowed(t *testing.T) {
	root, target := t.TempDir(), t.TempDir()
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(target, alias); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", target+string(os.PathListSeparator)+alias)
	stageConnector(t, root, "pi", "pi-acp")
	installAdapter(t, target, "pi")
	installAdapter(t, target, "node")

	entry := inventoryByID(t, root, "pi")
	if len(entry.Shadowed) != 0 {
		t.Fatalf("Shadowed = %+v, want none", entry.Shadowed)
	}
}

func TestInventoryReportsNodePath(t *testing.T) {
	root, bin := t.TempDir(), t.TempDir()
	t.Setenv("PATH", bin)
	stageConnector(t, root, "pi", "pi-acp")
	installAdapter(t, filepath.Join(root, "harnesses", "claude", "bin"), "claude-agent-acp")
	installAdapter(t, bin, "pi")
	installAdapter(t, bin, "claude")
	node := installAdapter(t, bin, "node")

	if got := inventoryByID(t, root, "pi").Node; got != node {
		t.Fatalf("pi Node = %q, want %q", got, node)
	}
	if got := inventoryByID(t, root, "claude").Node; got != "" {
		t.Fatalf("claude Node = %q, want empty", got)
	}
}

func TestInventoryManualRowHasNoShadowed(t *testing.T) {
	root, first, second := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PATH", first+string(os.PathListSeparator)+second)
	command := installAdapter(t, first, "office")
	installAdapter(t, second, "office")
	writeRegistry(t, root, "[[harness]]\nid='office'\ncommand='"+command+"'\n")

	entry := inventoryByID(t, root, "office")
	if entry.Shadowed != nil || entry.Node != "" {
		t.Fatalf("manual row has Shadowed %+v Node %q", entry.Shadowed, entry.Node)
	}
}

func TestRegistryErrorNamesFile(t *testing.T) {
	const notTOML = "this is = = not toml"
	for _, tc := range []struct{ name, file, body, token string }{
		{"manual malformed", "acp-harnesses.toml", notTOML, ""},
		{"manual unknown key", "acp-harnesses.toml", "bogus_key = 1\n", "bogus_key"},
		{"manual invalid id", "acp-harnesses.toml", "[[harness]]\nid = \"Bad ID\"\ncommand = \"/bin/true\"\n", "Bad ID"},
		{"manual relative command", "acp-harnesses.toml", "[[harness]]\nid = \"office\"\ncommand = \"bin/office\"\n", "office"},
		{"manual no command", "acp-harnesses.toml", "[[harness]]\nid = \"office\"\n", "office"},
		{"managed malformed", managedFile, notTOML, ""},
		{"managed unknown key", managedFile, "bogus_key = 1\n", "bogus_key"},
		{"managed unknown id", managedFile, "enabled = [\"nope\"]\n", "nope"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, tc.file)
			if err := os.WriteFile(path, []byte(tc.body), 0600); err != nil {
				t.Fatal(err)
			}
			_, err := Inventory(root)
			if err == nil {
				t.Fatal("Inventory accepted the registry")
			}
			if n := strings.Count(err.Error(), path); n != 1 {
				t.Fatalf("error %q names %s %d times", err, path, n)
			}
			if tc.token != "" && !strings.Contains(err.Error(), tc.token) {
				t.Fatalf("error %q lost the reason's %q", err, tc.token)
			}
			if errors.Is(err, os.ErrNotExist) {
				t.Fatalf("error %v unwraps to os.ErrNotExist", err)
			}
		})
	}
}
