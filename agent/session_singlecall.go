package agent

import (
	"context"
	"fmt"

	"primeradiant.com/evener/agent/internal/singlecall"
	"primeradiant.com/evener/agent/provider"
	"primeradiant.com/evener/llm"
)

// CompleteSingleShot executes one clean, zero-tool, history-free single-shot
// completion routed through the session's active provider configuration and
// shared cheap-model refusal cache. It always records billed token usage on
// contextMgr (even when local schema validation fails) and never updates
// context-pressure input measurements (RecordInputTokensFor).
func (s *Session) CompleteSingleShot(ctx context.Context, req singlecall.Request) singlecall.Result {
	if s == nil {
		return singlecall.Result{Err: singlecall.ErrClientUnavailable}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = s.apiLogContext(ctx)

	caller := singlecall.New(singlecall.Config{
		Client:         s.client,
		Profile:        s.currentProfile,
		Cheap:          s.cheap,
		ResolveRoute:   s.resolveSingleCallRoute,
		AdapterTimeout: s.providerAdapterTimeout,
		ApplyMetadata:  s.applyModelRequestMetadata,
		Now:            s.sclock().Now,
	})
	res := caller.Query(ctx, req)
	if s.contextMgr != nil && hasSingleCallUsage(res.Usage) {
		s.contextMgr.AddUsage(res.Usage)
	}
	return res
}

func (s *Session) resolveSingleCallRoute(_ context.Context, base *provider.Profile, ref string) (*provider.Profile, error) {
	resolved, crossProvider, err := s.resolveProfileForRef(base, ref)
	if err != nil {
		return nil, fmt.Errorf("model override %q: %w", ref, err)
	}
	if crossProvider {
		resolved = resolved.WithCommunicateOverridesFrom(base)
	}
	resolved, _, _, err = resolveModelSwitchTarget(s.client, resolved, s.id, *s.providerAdapterTimeout(), "", nil)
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
