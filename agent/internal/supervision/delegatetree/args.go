package delegatetree

import (
	"errors"
	"fmt"
	"maps"
	"strings"

	"primeradiant.com/evener/agent/internal/tasktool"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/worktree"
	taskpkg "primeradiant.com/evener/agent/task"
	"primeradiant.com/evener/llm"
)

// Args holds decoded delegate-create parameters.
type Args struct {
	Task                string
	AgentType           string
	Model               string
	ReasoningEffort     string
	DelegationAllowance *int
	WatchParent         bool
	ForkContext         bool
	Isolation           string
	Name                string
	Sandbox             string
	SandboxNet          *bool
	ResultSchema        map[string]any
	TaskList            []taskpkg.TaskTemplate
	Tools               []string
}

// GrantedAllowance is the delegate's resolved allowance; createDelegate fills
// in the default before anything reads it.
func (a Args) GrantedAllowance() int {
	if a.DelegationAllowance == nil {
		return 0
	}
	return *a.DelegationAllowance
}

// GrantsDelegation reports whether the resolved allowance lets the delegate spawn children.
func (a Args) GrantsDelegation() bool { return a.GrantedAllowance() > 0 }

// ValidateLabel validates a delegate name with the same alphabet manage_worktree
// names use, wrapped in the invalid_request convention create and describe share.
// A blank name is valid (absent label).
func ValidateLabel(name string) error {
	if name == "" {
		return nil
	}
	if verr := worktree.ValidateName(name); verr != nil {
		return fmt.Errorf("invalid_request: name: %w", verr)
	}
	return nil
}

// DecodeArgs decodes the delegate tool's raw params into Args, returning an
// invalid_request error for a malformed wait, sandbox, or allowance value.
func DecodeArgs(args map[string]any) (Args, error) {
	if strings.TrimSpace(tool.StringArg(args, "prompt")) == "" {
		return Args{}, errors.New("invalid_request: prompt is required")
	}
	a := Args{
		Task:            tool.StringArg(args, "prompt"),
		AgentType:       tool.StringArg(args, "agent_type"),
		Model:           tool.StringArg(args, "model"),
		ReasoningEffort: tool.StringArg(args, "reasoning_effort"),
		WatchParent:     tool.BoolArg(args, "watch_parent"),
		Isolation:       strings.TrimSpace(tool.StringArg(args, "isolation")),
		Sandbox:         tool.StringArg(args, "sandbox"),
	}
	if raw, exists := args["fork_context"]; exists {
		var ok bool
		a.ForkContext, ok = raw.(bool)
		if !ok {
			return Args{}, errors.New("invalid_request: fork_context must be a JSON boolean")
		}
	}
	sandboxVal := strings.TrimSpace(a.Sandbox)
	if sandboxVal == "nonet" || strings.HasSuffix(sandboxVal, "+nonet") {
		mode := strings.TrimSuffix(sandboxVal, "+nonet")
		if mode == "nonet" {
			mode = ""
		}
		a.Sandbox = mode
		netFalse := false
		a.SandboxNet = &netFalse
	}
	if rawNet, exists := args["sandbox_net"]; exists {
		switch v := rawNet.(type) {
		case bool:
			a.SandboxNet = &v
		default:
			return Args{}, errors.New("invalid_request: sandbox_net must be a JSON boolean (true or false, not a quoted string)")
		}
	}
	if name := tool.StringArg(args, "name"); name != "" {
		if err := ValidateLabel(name); err != nil {
			return Args{}, err
		}
		a.Name = name
	}
	if n, ok := tool.IntArg(args, "delegation_allowance"); ok {
		if n < 0 {
			return Args{}, errors.New("invalid_request: delegation_allowance must be non-negative")
		}
		a.DelegationAllowance = &n
	}
	if resultSchema, ok := args["result_schema"].(map[string]any); ok {
		a.ResultSchema = resultSchema
	}
	taskList, err := delegateTaskListArg(args)
	if err != nil {
		return Args{}, err
	}
	a.TaskList = taskList
	return a, nil
}

// NormalizeArgs canonicalizes effort fields, aliases description to title, and
// strips depends_on inside task_list so schema validation matches handler semantics.
func NormalizeArgs(args map[string]any) (map[string]any, error) {
	var normalized map[string]any
	ensureClone := func() {
		if normalized == nil {
			normalized = maps.Clone(args)
		}
	}
	if raw, ok := args["reasoning_effort"].(string); ok {
		if effort := llm.NormalizeReasoningEffort(raw); rewriteEffort(raw, effort) {
			ensureClone()
			setEffort(normalized, "reasoning_effort", effort)
		}
	}
	if items, ok := args["task_list"].([]any); ok {
		var tasks []any
		for i, item := range items {
			fields, ok := item.(map[string]any)
			if !ok {
				continue
			}
			clean := maps.Clone(fields)
			modified := false

			desc, hasDesc := clean["description"]
			title, hasTitle := clean["title"]
			if hasDesc {
				if isBlankString(desc) {
					delete(clean, "description")
					modified = true
				} else if !hasTitle || isBlankString(title) {
					clean["title"] = desc
					delete(clean, "description")
					modified = true
				} else {
					delete(clean, "description")
					modified = true
				}
			}
			if _, hasDeps := clean["depends_on"]; hasDeps {
				delete(clean, "depends_on")
				modified = true
			}
			if raw, ok := clean["reasoning_effort"].(string); ok {
				effort := tasktool.NormalizeEffort(raw)
				if rewriteEffort(raw, effort) {
					setEffort(clean, "reasoning_effort", effort)
					modified = true
				}
			}
			if !modified {
				continue
			}
			if tasks == nil {
				tasks = append([]any(nil), items...)
			}
			tasks[i] = clean
		}
		if tasks != nil {
			ensureClone()
			normalized["task_list"] = tasks
		}
	}
	if normalized == nil {
		return args, nil
	}
	return normalized, nil
}

func isBlankString(v any) bool {
	if v == nil {
		return true
	}
	s, ok := v.(string)
	if !ok {
		return false
	}
	return strings.TrimSpace(s) == ""
}

func rewriteEffort(raw, effort string) bool { return effort != raw || effort == "" }

func setEffort(fields map[string]any, key, effort string) {
	if effort == "" {
		delete(fields, key)
		return
	}
	fields[key] = effort
}

func delegateTaskListArg(args map[string]any) ([]taskpkg.TaskTemplate, error) {
	raw, ok := args["task_list"]
	if !ok || raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, errors.New("invalid_request: task_list must be an array")
	}
	out := make([]taskpkg.TaskTemplate, 0, len(items))
	for i, item := range items {
		fields, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid_request: task_list[%d] must be an object", i)
		}
		title := strings.TrimSpace(tool.StringArg(fields, "title"))
		if title == "" {
			title = strings.TrimSpace(tool.StringArg(fields, "description"))
		}
		if title == "" {
			return nil, fmt.Errorf("invalid_request: task_list[%d].title is required", i)
		}
		prompt := strings.TrimSpace(tool.StringArg(fields, "prompt"))
		if prompt == "" {
			return nil, fmt.Errorf("invalid_request: task_list[%d].prompt is required", i)
		}
		effort, err := tasktool.ValidateEffort(tool.StringArg(fields, "reasoning_effort"))
		if err != nil {
			return nil, fmt.Errorf("invalid_request: task_list[%d].reasoning_effort: %w", i, err)
		}
		kind := strings.TrimSpace(tool.StringArg(fields, "type"))
		switch taskpkg.TaskType(kind) {
		case "", taskpkg.TaskTypeResearch, taskpkg.TaskTypeImplement, taskpkg.TaskTypeVerify, taskpkg.TaskTypeFix:
		default:
			return nil, fmt.Errorf("invalid_request: task_list[%d].type must be one of research, implement, verify, fix", i)
		}
		out = append(out, taskpkg.TaskTemplate{
			Title:           title,
			Prompt:          prompt,
			ReasoningEffort: effort,
			Type:            kind,
		})
	}
	return out, nil
}
