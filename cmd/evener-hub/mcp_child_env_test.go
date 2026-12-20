package hub

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/cmd/evener-hub/internal/hubcore"
	"primeradiant.com/evener/identifier"
)

func tomlStringList(ids []string) string {
	quoted := make([]string, len(ids))
	for i, id := range ids {
		quoted[i] = strconv.Quote(id)
	}
	return strings.Join(quoted, ", ")
}

func childEnvHarnessRegistry(t *testing.T, parentID, parent string, children map[string]string, allowlist []string) string {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "[[harness]]\nid=%q\ncommand=%q\nargs=[]\n", parentID, parent)
	for id, key := range children {
		adapter := installHarnessAdapter(t, filepath.Dir(parent), id+"-acp")
		fmt.Fprintf(&b, "\n[[harness]]\nid=%q\ncommand=%q\nargs=[]\nenv=[%s]\n", id, adapter, strconv.Quote(key))
	}
	fmt.Fprintf(&b, "\n[mcp.%s]\nchildren=[%s]\n", parentID, tomlStringList(allowlist))
	return b.String()
}

// TestHubSpawnerSpawnForwardsAllowlistedChildEnv pins that a spawned parent
// session carries the env keys its allowlisted child harnesses declare, and
// carries nothing from a child the parent profile does not allowlist.
func TestHubSpawnerSpawnForwardsAllowlistedChildEnv(t *testing.T) {
	for _, parentID := range []string{"parent", "pi"} {
		t.Run(parentID, func(t *testing.T) {
			parent := installHarnessAdapter(t, t.TempDir(), parentID+"-acp")
			body := childEnvHarnessRegistry(t, parentID, parent, map[string]string{
				"child": "CHILD_VISIBLE_KEY",
				"other": "UNALLOWLISTED_KEY",
			}, []string{"child"})
			t.Setenv("CHILD_VISIBLE_KEY", "child-value")
			t.Setenv("UNALLOWLISTED_KEY", "unallowlisted-value")
			t.Setenv("AMBIENT_UNDECLARED_KEY", "ambient-value")

			r, envOut := envCaptureRuntime(t, body)
			if _, err := r.spawner.Spawn(t.Context(), hubcore.SpawnRequest{
				ACPHarness: parentID,
				WorkingDir: t.TempDir(),
				StateDir:   t.TempDir(),
			}); err != nil {
				t.Fatalf("Spawn: %v", err)
			}

			got, ok := envEntryValue(t, envOut, "CHILD_VISIBLE_KEY")
			if !ok || got != "child-value" {
				t.Fatalf("CHILD_VISIBLE_KEY present=%v value=%q, want %q from the allowlisted child profile", ok, got, "child-value")
			}
			if got, ok := envEntryValue(t, envOut, "UNALLOWLISTED_KEY"); ok {
				t.Fatalf("un-allowlisted child env leaked: UNALLOWLISTED_KEY=%q", got)
			}
			if got, ok := envEntryValue(t, envOut, "AMBIENT_UNDECLARED_KEY"); ok {
				t.Fatalf("undeclared host env leaked: AMBIENT_UNDECLARED_KEY=%q", got)
			}
		})
	}
}

// TestHubSpawnerResumeIntersectsChildEnvWithSessionMeta pins that a resumed
// session forwards a child's env only when the child is in both the session
// meta's enabled set and the current profile's children allowlist.
func TestHubSpawnerResumeIntersectsChildEnvWithSessionMeta(t *testing.T) {
	for _, tc := range []struct {
		name            string
		parentID        string
		metaChildren    []string
		profileChildren []string
		wantKey         string
		wantValue       string
		absentKey       string
	}{
		{
			name:            "session meta narrows the enabled set",
			parentID:        "parent",
			metaChildren:    []string{"child-a"},
			profileChildren: []string{"child-a", "child-b"},
			wantKey:         "CHILD_A_KEY",
			wantValue:       "a-value",
			absentKey:       "CHILD_B_KEY",
		},
		{
			name:            "current profile revocation drops the child",
			parentID:        "parent",
			metaChildren:    []string{"child-a", "child-b"},
			profileChildren: []string{"child-b"},
			wantKey:         "CHILD_B_KEY",
			wantValue:       "b-value",
			absentKey:       "CHILD_A_KEY",
		},
		{
			name:            "pi session meta narrows the enabled set",
			parentID:        "pi",
			metaChildren:    []string{"child-a"},
			profileChildren: []string{"child-a", "child-b"},
			wantKey:         "CHILD_A_KEY",
			wantValue:       "a-value",
			absentKey:       "CHILD_B_KEY",
		},
		{
			name:            "pi profile revocation drops the child",
			parentID:        "pi",
			metaChildren:    []string{"child-a", "child-b"},
			profileChildren: []string{"child-b"},
			wantKey:         "CHILD_B_KEY",
			wantValue:       "b-value",
			absentKey:       "CHILD_A_KEY",
		},
		{
			name:            "pi session with no recorded child grant",
			parentID:        "pi",
			profileChildren: []string{"child-a"},
			absentKey:       "CHILD_A_KEY",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := installHarnessAdapter(t, t.TempDir(), tc.parentID+"-acp")
			body := childEnvHarnessRegistry(t, tc.parentID, parent, map[string]string{
				"child-a": "CHILD_A_KEY",
				"child-b": "CHILD_B_KEY",
			}, tc.profileChildren)
			t.Setenv("CHILD_A_KEY", "a-value")
			t.Setenv("CHILD_B_KEY", "b-value")

			r, envOut := envCaptureRuntime(t, body)
			projectState := t.TempDir()
			workingDir := t.TempDir()
			sessionID := identifier.MustNewSessionID()
			if err := schema.SaveSessionMeta(projectState, schema.SessionMeta{
				ID:                 sessionID,
				ProfileID:          tc.parentID,
				ACPHarness:         tc.parentID,
				MCPChildrenEnabled: tc.metaChildren,
				EnvInfo:            schema.EnvironmentInfo{WorkingDir: workingDir},
			}); err != nil {
				t.Fatalf("SaveSessionMeta: %v", err)
			}
			sessionDir, err := schema.SessionDir(projectState, sessionID)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(sessionDir, 0o700); err != nil {
				t.Fatal(err)
			}
			journal := fmt.Sprintf(`{"thread_id":%q,"profile":%q,"cwd":%q,"receipts":{}}`, sessionID, tc.parentID, workingDir)
			if err := os.WriteFile(filepath.Join(sessionDir, "acp.json"), []byte(journal), 0o600); err != nil {
				t.Fatal(err)
			}

			req, err := savedACPResume(t.Context(), hubcore.WebConfig{StateDir: projectState}, sessionID)
			if err != nil {
				t.Fatalf("savedACPResume: %v", err)
			}
			if req.ACPHarness != tc.parentID {
				t.Fatalf("savedACPResume harness = %q, want %q", req.ACPHarness, tc.parentID)
			}

			previous := resumeRendezvousTimeout
			resumeRendezvousTimeout = 3 * time.Second
			t.Cleanup(func() { resumeRendezvousTimeout = previous })
			if _, err := r.spawner.Resume(t.Context(), req); err != nil {
				t.Fatalf("Resume: %v", err)
			}

			if tc.wantKey != "" {
				got, ok := envEntryValue(t, envOut, tc.wantKey)
				if !ok || got != tc.wantValue {
					t.Fatalf("%s present=%v value=%q, want %q", tc.wantKey, ok, got, tc.wantValue)
				}
			}
			if got, ok := envEntryValue(t, envOut, tc.absentKey); ok {
				t.Fatalf("%s forwarded though it is not in the meta/profile intersection: %q", tc.absentKey, got)
			}
		})
	}
}

// TestHubSpawnerSpawnSkipsUninstalledAllowlistedChild pins that an allowlisted
// child with no installed adapter contributes nothing and does not fail the
// parent spawn.
func TestHubSpawnerSpawnSkipsUninstalledAllowlistedChild(t *testing.T) {
	for _, parentID := range []string{"parent", "pi"} {
		t.Run(parentID, func(t *testing.T) {
			parent := installHarnessAdapter(t, t.TempDir(), parentID+"-acp")
			body := fmt.Sprintf("[[harness]]\nid=%q\ncommand=%q\nargs=[]\n\n[mcp.%s]\nchildren=[\"ghost\"]\n", parentID, parent, parentID)
			t.Setenv("GHOST_KEY", "ghost-value")

			r, envOut := envCaptureRuntime(t, body)
			if _, err := r.spawner.Spawn(t.Context(), hubcore.SpawnRequest{
				ACPHarness: parentID,
				WorkingDir: t.TempDir(),
				StateDir:   t.TempDir(),
			}); err != nil {
				t.Fatalf("Spawn failed on an uninstalled allowlisted child: %v", err)
			}
			if got, ok := envEntryValue(t, envOut, "GHOST_KEY"); ok {
				t.Fatalf("uninstalled child env forwarded: GHOST_KEY=%q", got)
			}
		})
	}
}

// TestHubSpawnerSpawnPiWithoutChildOptInForwardsNoChildEnv pins that a pi
// parent's child env rides the same opt-in rule: with no [mcp.pi] children
// allowlist, a host value declared by a child row stays out of the owner env.
func TestHubSpawnerSpawnPiWithoutChildOptInForwardsNoChildEnv(t *testing.T) {
	parent := installHarnessAdapter(t, t.TempDir(), "pi-acp")
	child := installHarnessAdapter(t, t.TempDir(), "child-acp")
	body := fmt.Sprintf(`
[[harness]]
id = "pi"
command = %q
args = []

[[harness]]
id = "child"
command = %q
args = []
env = ["CHILD_VISIBLE_KEY"]
`, parent, child)
	t.Setenv("CHILD_VISIBLE_KEY", "child-value")

	r, envOut := envCaptureRuntime(t, body)
	if _, err := r.spawner.Spawn(t.Context(), hubcore.SpawnRequest{
		ACPHarness: "pi",
		WorkingDir: t.TempDir(),
		StateDir:   t.TempDir(),
	}); err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if got, ok := envEntryValue(t, envOut, "CHILD_VISIBLE_KEY"); ok {
		t.Fatalf("pi forwarded child env without a children allowlist: CHILD_VISIBLE_KEY=%q", got)
	}
}
