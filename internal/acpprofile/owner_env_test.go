package acpprofile

import (
	"context"
	"strings"
	"testing"
)

func ownerEnvMap(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, entry := range env {
		key, value, ok := strings.Cut(entry, "=")
		if ok {
			out[key] = value
		}
	}
	return out
}

func TestOwnerEnvironmentKeepsHarnessBinariesOutOfTheWorker(t *testing.T) {
	codexBin := "/managed/codex/bin"
	opencodeBin := "/managed/opencode/bin"
	parent := Profile{ID: "codex", Label: "Codex", Command: "codex-acp", env: []string{"CODEX_HOME"}, binDir: codexBin, agentPath: "/host/bin/codex"}
	child := Profile{ID: "opencode", Label: "OpenCode", Command: "opencode", env: []string{"OPENCODE_TOKEN"}, binDir: opencodeBin}
	hostEnv := []string{
		"PATH=/host/bin:/usr/bin",
		"HOME=/home/user",
		"USER=operator",
		"LOGNAME=operator",
		"CODEX_HOME=/home/user/.codex",
		"OPENCODE_TOKEN=child-secret",
		"EVENER_INTERNAL=hidden",
		"UNRELATED=other",
	}

	ownerEnv := OwnerEnvironment(hostEnv, parent, []Profile{child})
	owner := ownerEnvMap(ownerEnv)
	if got, want := owner["PATH"], "/host/bin:/usr/bin"; got != want {
		t.Fatalf("owner PATH=%q, want host PATH %q in %v", got, want, ownerEnv)
	}
	if _, ok := owner["CODEX_PATH"]; ok {
		t.Fatalf("owner environment injected Codex's runtime: %v", ownerEnv)
	}
	if got, want := owner["HOME"], "/home/user"; got != want {
		t.Fatalf("owner HOME=%q, want %q", got, want)
	}
	if got, want := owner["USER"], "operator"; got != want {
		t.Fatalf("owner USER=%q, want %q", got, want)
	}
	if got, want := owner["LOGNAME"], "operator"; got != want {
		t.Fatalf("owner LOGNAME=%q, want %q", got, want)
	}
	if got, want := owner["CODEX_HOME"], "/home/user/.codex"; got != want {
		t.Fatalf("owner CODEX_HOME=%q, want parent-declared %q", got, want)
	}
	if got, want := owner["OPENCODE_TOKEN"], "child-secret"; got != want {
		t.Fatalf("owner OPENCODE_TOKEN=%q, want child-declared %q", got, want)
	}
	if _, ok := owner["EVENER_INTERNAL"]; ok {
		t.Fatalf("owner environment leaked evener configuration: %v", ownerEnv)
	}
	if _, ok := owner["UNRELATED"]; ok {
		t.Fatalf("owner environment leaked an undeclared host key: %v", ownerEnv)
	}

	parentEnv := ownerEnvMap(parent.Environment(ownerEnv))
	if got, want := parentEnv["PATH"], "/host/bin:/usr/bin"; got != want {
		t.Fatalf("parent PATH=%q, want the operator PATH %q", got, want)
	}
	if got, want := parentEnv["USER"], "operator"; got != want {
		t.Fatalf("parent USER=%q, want %q", got, want)
	}
	if got, want := parentEnv["LOGNAME"], "operator"; got != want {
		t.Fatalf("parent LOGNAME=%q, want %q", got, want)
	}
	if got, want := parentEnv["CODEX_PATH"], "/host/bin/codex"; got != want {
		t.Fatalf("parent CODEX_PATH=%q, want the operator codex %q", got, want)
	}

	childEnv := ownerEnvMap(child.Environment(ownerEnv))
	if got, want := childEnv["PATH"], "/host/bin:/usr/bin"; got != want {
		t.Fatalf("child PATH=%q, want the operator PATH %q", got, want)
	}
	if got, want := childEnv["USER"], "operator"; got != want {
		t.Fatalf("child USER=%q, want %q", got, want)
	}
	if got, want := childEnv["LOGNAME"], "operator"; got != want {
		t.Fatalf("child LOGNAME=%q, want %q", got, want)
	}
	if _, ok := childEnv["CODEX_PATH"]; ok {
		t.Fatalf("child environment inherited Codex's runtime: %v", childEnv)
	}
	if got, want := childEnv["OPENCODE_TOKEN"], "child-secret"; got != want {
		t.Fatalf("child OPENCODE_TOKEN=%q, want %q", got, want)
	}

	t.Setenv("PATH", "/host/bin:/usr/bin")
	cmd := parent.NewCommand(context.Background(), t.TempDir())
	cmdEnv := ownerEnvMap(cmd.Env)
	if got, want := cmdEnv["PATH"], "/host/bin:/usr/bin"; got != want {
		t.Fatalf("parent command PATH=%q, want %q", got, want)
	}
	if got, want := cmdEnv["CODEX_PATH"], "/host/bin/codex"; got != want {
		t.Fatalf("parent command CODEX_PATH=%q, want %q", got, want)
	}
}

func TestOwnerEnvironmentGuardsManagedPiSettings(t *testing.T) {
	parent := Profile{ID: "pi", Label: "Pi", Command: "/managed/pi/bin/pi-acp", env: []string{"PI_ACP_SETTING"}, binDir: "/managed/pi/bin", agentPath: "/host/bin/pi"}
	child := Profile{ID: "opencode", Label: "OpenCode", Command: "opencode", env: []string{"OPENCODE_TOKEN"}}
	hostEnv := []string{
		"PATH=/host/bin:/usr/bin",
		"HOME=/home/user",
		"PI_ACP_SETTING=keep",
		"PI_ACP_PI_BIN=/wrong/pi",
		"PI_ACP_SUBAGENTS=1",
		"OPENCODE_TOKEN=child-secret",
	}

	ownerEnv := OwnerEnvironment(hostEnv, parent, []Profile{child})
	owner := ownerEnvMap(ownerEnv)
	if got, want := owner["PI_ACP_SETTING"], "keep"; got != want {
		t.Fatalf("owner PI_ACP_SETTING=%q, want parent-declared %q", got, want)
	}
	for _, key := range []string{"PI_ACP_PI_BIN", "PI_ACP_SUBAGENTS"} {
		if _, ok := owner[key]; ok {
			t.Fatalf("owner environment injected %s: %v", key, ownerEnv)
		}
	}

	parentEnv := ownerEnvMap(parent.Environment(ownerEnv))
	if got, want := parentEnv["PI_ACP_PI_BIN"], "/host/bin/pi"; got != want {
		t.Fatalf("parent PI_ACP_PI_BIN=%q, want the operator pi %q", got, want)
	}
	if got, want := parentEnv["PI_ACP_SUBAGENTS"], "0"; got != want {
		t.Fatalf("parent PI_ACP_SUBAGENTS=%q, want %q", got, want)
	}

	childEnv := ownerEnvMap(child.Environment(ownerEnv))
	for _, key := range []string{"PI_ACP_PI_BIN", "PI_ACP_SUBAGENTS"} {
		if _, ok := childEnv[key]; ok {
			t.Fatalf("child environment inherited %s: %v", key, childEnv)
		}
	}
}

func TestOwnerEnvironmentInjectsManagedClaudeExecutableOnlyForClaude(t *testing.T) {
	parent := Profile{ID: "claude", Label: "Claude", Command: "/managed/claude/bin/claude-agent-acp", binDir: "/managed/claude/bin", agentPath: "/host/bin/claude"}
	child := Profile{ID: "opencode", Label: "OpenCode", Command: "opencode"}
	hostEnv := []string{
		"PATH=/host/bin:/usr/bin",
		"HOME=/home/user",
		"CLAUDE_CODE_EXECUTABLE=/wrong/claude",
	}

	ownerEnv := OwnerEnvironment(hostEnv, parent, []Profile{child})
	owner := ownerEnvMap(ownerEnv)
	if _, ok := owner["CLAUDE_CODE_EXECUTABLE"]; ok {
		t.Fatalf("owner environment injected CLAUDE_CODE_EXECUTABLE: %v", ownerEnv)
	}

	parentEnv := ownerEnvMap(parent.Environment(ownerEnv))
	if got, want := parentEnv["CLAUDE_CODE_EXECUTABLE"], "/host/bin/claude"; got != want {
		t.Fatalf("parent CLAUDE_CODE_EXECUTABLE=%q, want operator claude %q", got, want)
	}

	childEnv := ownerEnvMap(child.Environment(ownerEnv))
	if _, ok := childEnv["CLAUDE_CODE_EXECUTABLE"]; ok {
		t.Fatalf("child environment inherited CLAUDE_CODE_EXECUTABLE: %v", childEnv)
	}

	// A manual Claude entry (empty binDir) keeps its own configured environment.
	manual := Profile{ID: "claude", Label: "Claude", Command: "/opt/claude-agent-acp", agentPath: "/host/bin/claude"}
	if got := ownerEnvMap(manual.Environment(hostEnv)); got["CLAUDE_CODE_EXECUTABLE"] != "" {
		t.Fatalf("manual claude unexpectedly injected CLAUDE_CODE_EXECUTABLE=%q", got["CLAUDE_CODE_EXECUTABLE"])
	}
	manualAllowlisted := Profile{ID: "claude", Label: "Claude", Command: "/opt/claude-agent-acp", env: []string{"CLAUDE_CODE_EXECUTABLE"}, agentPath: "/host/bin/claude"}
	if got := ownerEnvMap(manualAllowlisted.Environment(hostEnv)); got["CLAUDE_CODE_EXECUTABLE"] != "/wrong/claude" {
		t.Fatalf("manual allowlisted claude CLAUDE_CODE_EXECUTABLE=%q, want preserved host value /wrong/claude", got["CLAUDE_CODE_EXECUTABLE"])
	}

	// Delegated managed claude child keeps owner/parent clean while injecting
	// the operator binary only into the child's own launch environment.
	opencodeParent := Profile{ID: "opencode", Label: "OpenCode", Command: "opencode"}
	delegatedOwnerEnv := OwnerEnvironment(hostEnv, opencodeParent, []Profile{parent})
	if got := ownerEnvMap(delegatedOwnerEnv); got["CLAUDE_CODE_EXECUTABLE"] != "" {
		t.Fatalf("delegated owner env leaked CLAUDE_CODE_EXECUTABLE=%q", got["CLAUDE_CODE_EXECUTABLE"])
	}
	if got := ownerEnvMap(opencodeParent.Environment(delegatedOwnerEnv)); got["CLAUDE_CODE_EXECUTABLE"] != "" {
		t.Fatalf("opencode parent env leaked CLAUDE_CODE_EXECUTABLE=%q", got["CLAUDE_CODE_EXECUTABLE"])
	}
	if got := ownerEnvMap(parent.Environment(delegatedOwnerEnv)); got["CLAUDE_CODE_EXECUTABLE"] != "/host/bin/claude" {
		t.Fatalf("delegated claude child CLAUDE_CODE_EXECUTABLE=%q, want /host/bin/claude", got["CLAUDE_CODE_EXECUTABLE"])
	}
}
