package agent

import (
	"context"
	"fmt"

	"primeradiant.com/evener/agent/events"
	"primeradiant.com/evener/agent/internal/codemode"
	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

// completeSingleShot executes one clean, zero-tool, history-free single-shot
// completion routed through the session's active provider configuration and
// shared cheap-model refusal cache. It always records billed token usage on
// contextMgr (even when local schema validation fails) and never updates
// context-pressure input measurements (RecordInputTokensFor).
func (s *Session) completeSingleShot(ctx context.Context, req singlecall.Request) singlecall.Result {
	if s == nil {
		return singlecall.Result{Err: singlecall.ErrClientUnavailable}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = s.apiLogContext(ctx)

	var reserveAttempt singlecall.AttemptReserver
	if budget := s.effectiveRootCodeBudget(ctx); budget != nil {
		reserveAttempt = func(builtReq *llm.Request, explicitMaxTokens, isRepair bool) (func(llm.Usage), error) {
			promptEst := codemode.EstimateLLMRequestTokens(*builtReq)
			var maxComp int64
			if builtReq.MaxTokens != nil && *builtReq.MaxTokens > 0 {
				maxComp = int64(*builtReq.MaxTokens)
			}
			admittedComp, reconcile, err := budget.ReserveTokensCapped(promptEst, maxComp, !explicitMaxTokens, !isRepair)
			if err != nil {
				return nil, err
			}
			if !explicitMaxTokens && builtReq.MaxTokens != nil && admittedComp > 0 && admittedComp < maxComp {
				clamped := int(admittedComp)
				builtReq.MaxTokens = &clamped
			}
			return func(u llm.Usage) {
				reconcile(codemode.UsageBudgetTokens(u))
			}, nil
		}
	}

	caller := singlecall.New(singlecall.Config{
		Client:         s.client,
		Profile:        s.currentProfile,
		Cheap:          s.cheap,
		DefaultModel:   s.cfg.CodeLLMModel,
		ResolveRoute:   s.resolveSingleCallRoute,
		ReserveAttempt: reserveAttempt,
		AdapterTimeout: s.providerAdapterTimeout,
		ApplyMetadata:  s.applyModelRequestMetadata,
		Now:            s.sclock().Now,
	})
	res := caller.Query(ctx, req)
	if hasSingleCallUsage(res.Usage) {
		if s.contextMgr != nil {
			s.contextMgr.AddUsage(res.Usage)
		}
		outerCallID := req.ParentCallID
		if outerCallID == "" {
			if id, ok := ctx.Value(ctxToolCallID).(string); ok {
				outerCallID = id
			}
		}
		s.emit(events.SubLMUsageData{
			QueryID:        req.QueryID,
			AttemptGroupID: res.AttemptGroupID,
			CellID:         req.CellID,
			OuterCallID:    outerCallID,
			RequestedRoute: res.RequestedRoute,
			ActualRoute:    res.ActualRoute,
			Usage:          res.Usage,
			DurationMS:     res.DurationMS,
			Status:         singlecall.StatusForError(res.Err),
		})
	}
	return res
}

func (s *Session) resolveSingleCallRoute(ctx context.Context, base *provider.Profile, ref string) (*provider.Profile, error) {
	resolved, crossProvider, err := s.resolveProfileForRef(base, ref)
	if err != nil {
		return nil, fmt.Errorf("model override %q: %w", ref, err)
	}
	if crossProvider {
		resolved = resolved.WithCommunicateOverridesFrom(base)
	}
	resolved, _, _, err = resolveModelSwitchTargetContext(ctx, s.client, resolved, s.id, *s.providerAdapterTimeout(), "", nil)
	if err != nil {
		return nil, fmt.Errorf("model override %q: %w", ref, err)
	}
	return resolved, nil
}

// hasSingleCallUsage reports whether u carries any non-zero token counter so
// all-zero usage from failed or unbilled calls skips contextMgr.AddUsage as a no-op.
func hasSingleCallUsage(u llm.Usage) bool {
	return u.InputTokens != 0 ||
		u.OutputTokens != 0 ||
		u.TotalTokens != 0 ||
		u.ReasoningTokens != nil ||
		u.ReasoningTokensEstimated != nil ||
		u.CacheReadTokens != nil ||
		u.CacheWriteTokens != nil ||
		u.CacheWrite1hTokens != nil
}
