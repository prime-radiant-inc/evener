package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/agent/schema"
	"primeradiant.com/evener/execsupport/fsatomic"
	"primeradiant.com/evener/execsupport/shellquote"
	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/reviewmcp"
)

// piFullAdapter drives pi-acp through a per-session POSIX wrapper script via
// PI_ACP_PI_BIN that strips Pi's built-in tools, context files, skills, prompt
// templates, and user extensions while re-enabling only builtin:mcp filtered
// to mcp__evener__* and injecting Evener's frozen system prompt.
type piFullAdapter struct{}

func (piFullAdapter) prepareLaunch(cmd *exec.Cmd, profile acpprofile.Profile, sessionDir, sessionID, systemPrompt string, _ []reviewmcp.Tool) (acpFullLaunchSpec, error) {
	if cmd == nil {
		return acpFullLaunchSpec{}, errors.New("pi full-mode launch requires a command")
	}
	if strings.TrimSpace(sessionDir) == "" {
		return acpFullLaunchSpec{}, errors.New("pi full-mode launch requires a session directory")
	}
	if err := schema.ValidateSessionID(sessionID); err != nil {
		return acpFullLaunchSpec{}, fmt.Errorf("pi full-mode launch: %w", err)
	}
	if strings.TrimSpace(systemPrompt) == "" {
		return acpFullLaunchSpec{}, errors.New("pi full-mode launch requires a system prompt")
	}
	absSessionDir, err := filepath.Abs(sessionDir)
	if err != nil {
		return acpFullLaunchSpec{}, fmt.Errorf("resolve pi session directory: %w", err)
	}
	stageDir := filepath.Join(absSessionDir, "pi-stage")
	promptPath := filepath.Join(stageDir, "system-prompt.txt")
	shimPath := filepath.Join(stageDir, "pi-shim.sh")
	piBin, err := resolvePiFullExecutable(cmd.Env, profile, shimPath)
	if err != nil {
		return acpFullLaunchSpec{}, err
	}
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		return acpFullLaunchSpec{}, fmt.Errorf("create pi stage directory: %w", err)
	}
	rendered := renderPrefixedEvenerSystemPrompt(systemPrompt)
	if err := fsatomic.Write(promptPath, []byte(rendered), 0o600); err != nil {
		return acpFullLaunchSpec{}, fmt.Errorf("write pi system prompt: %w", err)
	}
	// Re-enable only builtin:mcp after --no-extensions so Pi connects to
	// Evener's stdio MCP server while keeping user extensions and built-in
	// tools disabled. Fail closed if system-prompt.txt cannot be read or is empty.
	shim := fmt.Sprintf(
		"#!/bin/sh\nset -eu\nprompt=$(cat -- %s)\ntest -n \"$prompt\"\nexec %s --no-builtin-tools --no-context-files --no-skills --no-prompt-templates --no-extensions -e builtin:mcp --tools %s --system-prompt \"$prompt\" \"$@\"\n",
		shellquote.Literal(promptPath),
		shellquote.Literal(piBin),
		shellquote.Literal(evenerMCPToolPrefix+"*"),
	)
	if err := fsatomic.Write(shimPath, []byte(shim), 0o700); err != nil {
		return acpFullLaunchSpec{}, fmt.Errorf("write pi launch shim: %w", err)
	}
	setEnvValue(&cmd.Env, "PI_ACP_PI_BIN", shimPath)
	setEnvValue(&cmd.Env, "PI_ACP_SUBAGENTS", "0")
	return acpFullLaunchSpec{EnableCompaction: true}, nil
}

func resolvePiFullExecutable(env []string, profile acpprofile.Profile, shimPath string) (string, error) {
	cleanShim := filepath.Clean(shimPath)
	validate := func(candidate, label string) (string, error) {
		candidate = strings.TrimSpace(candidate)
		if !filepath.IsAbs(candidate) {
			return "", fmt.Errorf("pi full-mode launch requires an absolute %s path, got %q", label, candidate)
		}
		if filepath.Clean(candidate) == cleanShim {
			return "", fmt.Errorf("pi full-mode launch refuses recursive %s pointing at its own shim", label)
		}
		resolved, err := exec.LookPath(candidate)
		if err != nil {
			return "", fmt.Errorf("pi full-mode launch %s is not executable: %w", label, err)
		}
		return resolved, nil
	}
	if raw, ok := lookupEnvValue(env, "PI_ACP_PI_BIN"); ok && strings.TrimSpace(raw) != "" {
		return validate(raw, "PI_ACP_PI_BIN")
	}
	if agentPath := strings.TrimSpace(profile.AgentPath()); agentPath != "" {
		return validate(agentPath, "pi executable")
	}
	if pathEnv, hasPath := lookupEnvValue(env, "PATH"); hasPath {
		for _, dir := range filepath.SplitList(pathEnv) {
			if !filepath.IsAbs(dir) {
				continue
			}
			candidate := filepath.Join(dir, "pi")
			if resolved, err := validate(candidate, "pi executable"); err == nil {
				return resolved, nil
			}
		}
		return "", errors.New("pi full-mode launch could not resolve the pi executable on command PATH")
	}
	if resolved, err := exec.LookPath("pi"); err == nil {
		return validate(resolved, "pi executable")
	}
	return "", errors.New("pi full-mode launch could not resolve the pi executable")
}

func (piFullAdapter) unwrapToolCall(name string, rawInput json.RawMessage) (string, json.RawMessage, bool) {
	return unwrapPrefixedEvenerToolCall(name, rawInput)
}

func (piFullAdapter) supportsCompaction() bool { return true }

// autoApprovePermission approves ACP permission requests targeting Evener's
// own mcp__evener__* tools so Evener's sandbox and escalation surfaces remain
// the single approval gate. Non-evener tool requests are never auto-approved.
func (piFullAdapter) autoApprovePermission(req acp.RequestPermissionRequest) (acp.PermissionOptionId, bool) {
	if !isEvenerMCPPermissionRequest(req) {
		return "", false
	}
	var fallback acp.PermissionOptionId
	for _, opt := range req.Options {
		if opt.OptionId == "" || opt.Name == "" {
			continue
		}
		switch opt.Kind {
		case acp.PermissionOptionKindAllowAlways:
			return opt.OptionId, true
		case acp.PermissionOptionKindAllowOnce:
			if fallback == "" {
				fallback = opt.OptionId
			}
		}
	}
	if fallback != "" {
		return fallback, true
	}
	return "", false
}

// isEvenerMCPPermissionRequest checks that the permission request strictly
// targets an mcp__evener__* tool. When ToolCall.Name is populated it is
// authoritative so a non-evener tool cannot spoof an mcp__evener__* title;
// when Name is absent (as pi-acp sends on session/request_permission),
// ToolCall.Title must strictly match mcp__evener__[A-Za-z0-9_-]+.
func isEvenerMCPPermissionRequest(req acp.RequestPermissionRequest) bool {
	if name, ok := req.ToolCall.Name.Value(); ok && strings.TrimSpace(name) != "" {
		return isEvenerPrefixedToolName(name)
	}
	if title, ok := req.ToolCall.Title.Value(); ok && strings.TrimSpace(title) != "" {
		return isEvenerPrefixedToolName(title)
	}
	return false
}
