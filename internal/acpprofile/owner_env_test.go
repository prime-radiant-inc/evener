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
	parent := Profile{ID: "codex", Label: "Codex", Command: "codex-acp", env: []string{"CODEX_HOME"}, binDir: codexBin}
	child := Profile{ID: "opencode", Label: "OpenCode", Command: "opencode", env: []string{"OPENCODE_TOKEN"}, binDir: opencodeBin}
	hostEnv := []string{
		"PATH=/host/bin:/usr/bin",
		"HOME=/home/user",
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
		t.Fatalf("owner environment injected Codex's private runtime: %v", ownerEnv)
	}
	if got, want := owner["HOME"], "/home/user"; got != want {
		t.Fatalf("owner HOME=%q, want %q", got, want)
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
	if got, want := parentEnv["PATH"], codexBin+":/host/bin:/usr/bin"; got != want {
		t.Fatalf("parent PATH=%q, want its own binDir ahead of host %q", got, want)
	}
	if got, want := parentEnv["CODEX_PATH"], codexBin+"/codex"; got != want {
		t.Fatalf("parent CODEX_PATH=%q, want %q", got, want)
	}

	childEnv := ownerEnvMap(child.Environment(ownerEnv))
	if got, want := childEnv["PATH"], opencodeBin+":/host/bin:/usr/bin"; got != want {
		t.Fatalf("child PATH=%q, want only its own binDir and host %q", got, want)
	}
	if _, ok := childEnv["CODEX_PATH"]; ok {
		t.Fatalf("child environment inherited Codex's private runtime: %v", childEnv)
	}
	if got, want := childEnv["OPENCODE_TOKEN"], "child-secret"; got != want {
		t.Fatalf("child OPENCODE_TOKEN=%q, want %q", got, want)
	}

	t.Setenv("PATH", "/host/bin:/usr/bin")
	cmd := parent.NewCommand(context.Background(), t.TempDir())
	cmdEnv := ownerEnvMap(cmd.Env)
	if got, want := cmdEnv["PATH"], codexBin+":/host/bin:/usr/bin"; got != want {
		t.Fatalf("parent command PATH=%q, want %q", got, want)
	}
	if got, want := cmdEnv["CODEX_PATH"], codexBin+"/codex"; got != want {
		t.Fatalf("parent command CODEX_PATH=%q, want %q", got, want)
	}
}
