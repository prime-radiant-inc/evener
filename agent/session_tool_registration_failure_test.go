package agent

import (
	"errors"
	"testing"

	"primeradiant.com/evener/agent/internal/tool"
)

// registrarFailingFor registers normally except for the tool called name,
// which fails with sentinel.
func registrarFailingFor(name string, sentinel error) func(*tool.Registry, tool.RegisteredTool) error {
	return func(reg *tool.Registry, registered tool.RegisteredTool) error {
		if registered.Tool.Definition.Name == name {
			return sentinel
		}
		return reg.Register(registered)
	}
}

// Each case names a tool whose registration failure the register function
// must return to its caller.
func TestRegistrationFailuresAreReturned(t *testing.T) {
	sentinel := errors.New("registration failure")
	s := newSession(t)
	type registrar = func(*tool.Registry, tool.RegisteredTool) error
	fileTools := func(reg *tool.Registry, r registrar) error { return registerFileTools(reg, &toolDeps{registerTool: r}) }
	shellTools := func(reg *tool.Registry, r registrar) error {
		return registerShellTools(reg, nil, &toolDeps{registerTool: r})
	}
	minimalWorktreeTools := func(reg *tool.Registry, r registrar) error {
		s.cfg.testOnly.registerTool = r
		return registerMinimalWorktreeTools(reg, s)
	}
	coreTools := func(reg *tool.Registry, r registrar) error {
		s.cfg.testOnly.registerTool = r
		return registerCoreTools(reg, s)
	}
	for _, tc := range []struct {
		name     string
		register func(*tool.Registry, registrar) error
		failing  string
	}{
		{"file tools", fileTools, "read_file"},
		{"file tools", fileTools, "write_file"},
		{"shell tools", shellTools, "shell"},
		{"shell tools", shellTools, "grep"},
		{"shell tools", shellTools, "glob"},
		{"minimal worktree tools", minimalWorktreeTools, "read_file"},
		{"core tools", coreTools, "read_file"},
		{"core tools", coreTools, "shell"},
		{"core tools", coreTools, "job_status"},
		{"core tools", coreTools, "read_transcript"},
	} {
		t.Run(tc.name+"/"+tc.failing, func(t *testing.T) {
			if err := tc.register(tool.NewRegistry(), registrarFailingFor(tc.failing, sentinel)); !errors.Is(err, sentinel) {
				t.Fatalf("%s registration failure returned %v, want the registrar's error", tc.failing, err)
			}
		})
	}
}
