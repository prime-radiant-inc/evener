package agent

import (
	"context"
	"errors"
	"slices"
	"strings"

	"primeradiant.com/evener/agent/execenv"
	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/supervision/delegatebox"
	"primeradiant.com/evener/agent/internal/supervision/watch"
	"primeradiant.com/evener/agent/internal/tool"
	"primeradiant.com/evener/agent/internal/toolcatalog"
	"primeradiant.com/evener/agent/internal/toolexec"
	"primeradiant.com/evener/agent/schema"
)

type delegateCreateResult struct {
	DelegateID     string                  `json:"delegate_id"`
	ChildSessionID string                  `json:"child_session_id"`
	Type           string                  `json:"type"`
	Status         string                  `json:"status"`
	Name           string                  `json:"name,omitempty"`
	AgentType      string                  `json:"agent_type,omitempty"`
	Tools          []string                `json:"tools,omitempty"`
	Reason         string                  `json:"reason,omitempty"`
	Resumable      *bool                   `json:"resumable,omitempty"`
	TranscriptRef  string                  `json:"transcript_ref"`
	Model          string                  `json:"model,omitempty"`
	Sandbox        *delegateSandboxReport  `json:"sandbox,omitempty"`
	Worktree       *delegateWorktreeReport `json:"worktree,omitempty"`
	Warnings       []string                `json:"warnings,omitempty"`
	StartError     string                  `json:"error,omitempty"`
	// ArtifactsDir names the delegation's durable per-delegation artifacts
	// directory so the controller can reference it in briefs and hand it to
	// later seats. It dies with the delegate's own session state.
	ArtifactsDir string `json:"artifacts_dir,omitempty"`
}

func registerDelegateTool(reg *tool.Registry, s *Session) error {
	reg.Remove("delegate")
	if err := reg.Register(tool.RegisteredTool{
		Definition:    s.delegateToolDefinition(),
		NormalizeArgs: normalizeDelegateArgs,
		PreValidate:   delegateSandboxPrevalidator(reg),
		Limit:         schema.ToolOutputLimit{MaxChars: jobToolResultDefaultMaxChar, Strategy: schema.TruncTail},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = env
			return delegateCreateTool(ctx, s, args, jobToolResultMaxChars(reg, "delegate"))
		},
	}); err != nil {
		return err
	}
	reg.Remove("delegate_send")
	definition := tool.DefDelegateSendNamed(s.resultToolName())
	if s.peerMessagingEnabled() {
		definition = tool.WithPeerRecipient(definition)
	}
	return reg.Register(tool.RegisteredTool{
		Definition: definition,
		Limit:      schema.ToolOutputLimit{MaxChars: delegateReportWholeMaxChars, Strategy: schema.TruncTail},
		Exec: func(ctx context.Context, env execenv.ExecutionEnvironment, args map[string]any) (any, error) {
			_ = env
			return delegateSendTool(ctx, s, args, jobToolResultMaxChars(reg, "delegate_send"))
		},
	})
}

// delegateSandboxPrevalidator rejects explicit sandbox controls that the live
// session delegate schema no longer advertises, so inline and nested delegate
// calls get the same actionable capability error as prepared outer calls.
func delegateSandboxPrevalidator(reg *tool.Registry) func(args map[string]any) error {
	return func(args map[string]any) error {
		if t := reg.Get("delegate"); t != nil {
			return delegatebox.RejectUnavailableControls("delegate", t.Definition.Parameters, args)
		}
		return nil
	}
}

func delegateSendTool(ctx context.Context, s *Session, args map[string]any, maxChars int) (any, error) {
	target := strings.TrimSpace(tool.StringArg(args, "to"))
	if target == watch.Caller {
		return nil, errors.New(`invalid_request: delegate_send reaches only your own delegates; to message your parent, call communicate with next="send_and_continue"`)
	}
	message := strings.TrimSpace(tool.StringArg(args, "content"))
	// Inline agents.send inside run_code supplies its send spec through
	// context and can unwrap StructuredResult with exact StructuredResultSource
	// fidelity.
	sendSpec, _ := ctx.Value(ctxInlineDelegateSendSpecKey{}).(*inlineDelegateSendSpec)
	if sendSpec == nil && hubtool.AddressesPeer(target, s.peerMessagingEnabled()) {
		return s.hub.SendToPeer(ctx, sessionHubHost{s: s}, args)
	}
	wait := 0
	if n, ok := tool.IntArg(args, "max_wait_ms"); ok {
		if n < 0 {
			return nil, errors.New("invalid_request: max_wait_ms must be non-negative")
		}
		wait = n
	}
	if wait > 0 {
		wait = int(clampJobBlockTimeout(wait).Milliseconds())
	}
	outcome := (delegateRuntime{owner: s}).send(ctx, target, message, wait)
	if sendSpec != nil {
		copied := outcome.result
		sendSpec.result = &copied
	}
	if outcome.result.Err != nil && outcome.result.DelegateID == "" {
		return nil, outcome.result.Err
	}
	if outcome.commit != nil {
		commits := append(slices.Clone(outcome.earlierCommits), outcome.commit)
		outerCallID, _ := ctx.Value(ctxOuterToolCallID).(string)
		if sendSpec == nil && outerCallID != "" {
			// A nested run_code tools.delegate_send call can filter, discard, or
			// truncate the delegate reply before the outer tool result persists,
			// and may send to the same delegate again in the same cell. Release
			// the inline receipt and replay the durable delivery through the
			// owner's normal notification path so reports and earlier updates are
			// acknowledged only once durably written onto the parent transcript.
			releaseNestedDelegateDeliveryCommits(s, commits)
		} else {
			callID, _ := ctx.Value(ctxToolCallID).(string)
			if sendSpec != nil && sendSpec.outerCallID != "" {
				callID = sendSpec.outerCallID
			}
			if callID == "" {
				for _, commit := range commits {
					_, _ = commit.Complete(false)
				}
				return nil, errors.New("delegate result cannot be committed outside a tool round")
			}
			for _, commit := range commits {
				s.queueDelegateDeliveryCommit(callID, commit)
			}
		}
	}
	if len(outcome.result.Tools) > 0 {
		outcome.result.Tools = toolcatalog.ProviderVisibleNames(outcome.result.Tools, s.currentToolNameMap())
	}
	return marshalDelegateSendResult(outcome.result, maxChars, s.currentToolNameMap())
}

func releaseNestedDelegateDeliveryCommits(s *Session, commits []*delegateToolResultCommit) {
	bindings := make([]delegateToolCallDeliveryCommit, 0, len(commits))
	for _, commit := range commits {
		bindings = append(bindings, delegateToolCallDeliveryCommit{commit: commit})
	}
	abortDelegateToolCallDeliveryCommits(bindings)
	s.requeueReplayableDelegateDeliveries(nil)
}

func delegateCreateTool(ctx context.Context, s *Session, args map[string]any, maxChars int) (string, error) {
	if _, exists := args["max_wait_ms"]; exists {
		return "", errors.New("invalid_request: delegate creation does not accept max_wait_ms")
	}
	decoded, err := decodeDelegateArgs(args)
	if err != nil {
		return "", err
	}
	if spec, ok := ctx.Value(ctxInlineDelegateSpecKey{}).(*inlineDelegateCreateSpec); ok && spec != nil && len(decoded.Tools) == 0 && len(spec.tools) > 0 {
		decoded.Tools = spec.tools
	}
	result := s.createDelegate(ctx, decoded)
	if result.Err != nil && result.DelegateID == "" {
		return "", result.Err
	}
	out := delegateCreateResult{
		DelegateID:     result.DelegateID,
		ChildSessionID: result.ChildSessionID,
		Type:           result.Type,
		Status:         string(result.Status),
		Name:           result.Name,
		AgentType:      result.AgentType,
		Tools:          toolcatalog.ProviderVisibleNames(result.Tools, s.currentToolNameMap()),
		Reason:         result.Reason,
		Resumable:      result.Resumable,
		TranscriptRef:  result.TranscriptRef,
		Model:          result.Model,
		Sandbox:        result.Sandbox,
		Worktree:       result.Worktree,
		ArtifactsDir:   result.ArtifactsDir,
		Warnings:       append([]string(nil), result.Warnings...),
	}
	if result.Err != nil {
		out.StartError = result.Err.Error()
	}
	return marshalDelegateCreateResult(out, maxChars)
}

func marshalDelegateCreateResult(out delegateCreateResult, maxChars int) (string, error) {
	if fit, ok, err := toolexec.MarshalBoundedJSONWithFit(out, maxChars); err != nil || ok {
		return fit, err
	}
	// Preserve the durable identity and outcome by dropping optional diagnostics
	// from least to most useful before falling back to the bounded core.
	// ArtifactsDir is the delegation's routing contract, so it is dropped only
	// after the large supplementary diagnostics (StartError, Warnings, Worktree)
	// and only when the core plus the path still cannot fit. It is dropped before
	// Model and Sandbox because the minimum-bound contract
	// (TestDelegateResourceCreate_RegisteredPostCommitFailureRetainsStableIdentityWithinMinimumLimit)
	// pins the model diagnostic as retained at the floor.
	out.StartError = ""
	if fit, ok, err := toolexec.MarshalBoundedJSONWithFit(out, maxChars); err != nil || ok {
		return fit, err
	}
	out.Warnings = nil
	if fit, ok, err := toolexec.MarshalBoundedJSONWithFit(out, maxChars); err != nil || ok {
		return fit, err
	}
	out.Worktree = nil
	if fit, ok, err := toolexec.MarshalBoundedJSONWithFit(out, maxChars); err != nil || ok {
		return fit, err
	}
	out.ArtifactsDir = ""
	if fit, ok, err := toolexec.MarshalBoundedJSONWithFit(out, maxChars); err != nil || ok {
		return fit, err
	}
	out.Model = ""
	if fit, ok, err := toolexec.MarshalBoundedJSONWithFit(out, maxChars); err != nil || ok {
		return fit, err
	}
	out.Sandbox = nil
	return toolexec.MarshalBoundedJSON(out, maxChars)
}
