package main

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"

	acp "github.com/coder/acp-go-sdk"

	"primeradiant.com/evener/internal/acpprofile"
	"primeradiant.com/evener/internal/reviewmcp"
)

// claudeFullAdapter drives claude-agent-acp with ACP systemPrompt override and
// claudeCode session _meta options that strip all built-in Claude Code tools,
// Claude skills, hooks, auto-memory, CLAUDE.md files, project/local settings,
// synced claude.ai extensions, and external MCP servers while keeping
// user-level settings (~/.claude/settings.json) so operator authentication
// settings (env, apiKeyHelper, gateway/cloud auth) still resolve.
type claudeFullAdapter struct{}

func (claudeFullAdapter) prepareLaunch(_ context.Context, cmd *exec.Cmd, _ acpprofile.Profile, _, _, systemPrompt string, _ []reviewmcp.Tool) (acpFullLaunchSpec, error) {
	if cmd == nil {
		return acpFullLaunchSpec{}, errors.New("claude full-mode launch requires a command")
	}
	if strings.TrimSpace(systemPrompt) == "" {
		return acpFullLaunchSpec{}, errors.New("claude full-mode launch requires a system prompt")
	}
	// Suppress ~/.claude/CLAUDE.md, ~/.claude/rules, and Claude auto-memory
	// even though settingSources includes "user" for operator auth settings.
	setEnvValue(&cmd.Env, "CLAUDE_CODE_DISABLE_CLAUDE_MDS", "1")
	setEnvValue(&cmd.Env, "CLAUDE_CODE_DISABLE_AUTO_MEMORY", "1")

	rendered := renderPrefixedEvenerSystemPrompt(systemPrompt)
	claudeMeta, err := json.Marshal(map[string]any{
		"options": map[string]any{
			"tools":          []string{},
			"settingSources": []string{"user"},
			"skills":         []string{},
			"settings": map[string]any{
				"disableAllHooks":      true,
				"autoMemoryEnabled":    false,
				"disableBundledSkills": true,
				"syncClaudeAiSkills":   false,
				"syncClaudeAiPlugins":  false,
			},
			"allowedTools": []string{evenerMCPToolPrefix + "*"},
			"extraArgs": map[string]any{
				"strict-mcp-config": nil,
			},
		},
	})
	if err != nil {
		return acpFullLaunchSpec{}, err
	}
	return acpFullLaunchSpec{
		SystemPrompt: &acp.SystemPrompt{
			Mode:    acp.SystemPromptModeOverride,
			Content: []acp.ContentBlock{acp.TextBlock(rendered)},
		},
		SessionMeta: acp.Meta{
			"claudeCode": json.RawMessage(claudeMeta),
		},
		EnableCompaction: true,
	}, nil
}

func (claudeFullAdapter) unwrapToolCall(name string, rawInput json.RawMessage) (string, json.RawMessage, bool) {
	return unwrapPrefixedEvenerToolCall(name, rawInput)
}

func (claudeFullAdapter) supportsCompaction() bool { return true }

func (claudeFullAdapter) autoApprovePermission(acp.RequestPermissionRequest) (acp.PermissionOptionId, bool) {
	return "", false
}
