package agent

import (
	"context"
	"time"

	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/provenance"
	"primeradiant.com/evener/llm"
)

// SessionHubClient is the runtime-private transport used by hub-backed session
// tools.
type SessionHubClient = hubtool.Client

// SetHubClient installs only a runtime-private connection. Spawn and fork
// options carry no binding, authority or enabled state.
func (s *Session) SetHubClient(client SessionHubClient) {
	s.mu.Lock()
	s.hub.SetClientLocked(client)
	s.mu.Unlock()
}

// HubBindingChanged wakes suspended watches after the existing transport has
// installed a new binding. It does not grant authority or select another hub.
func (s *Session) HubBindingChanged() {
	s.mu.Lock()
	s.hub.SignalBindingLocked()
	s.mu.Unlock()
}

const hubClientBindingWait = hubtool.ClientBindingWait

// waitForHubClient returns the session's hub client, waiting up to budget for
// the binding to be installed. It stops early when the session has no hub tools
// to wait for or is closing, and returns nil at the deadline so callers keep
// their own refusal.
func (s *Session) waitForHubClient(ctx context.Context, budget time.Duration) SessionHubClient {
	return s.hub.WaitForClient(ctx, budget, sessionHubHost{s: s})
}

func (s *Session) composeHubToolsLocked() {
	managerOnly := s.hub.Compose(sessionHubHost{s: s}, hubtool.ComposeInput{
		Registry:             s.reg,
		CoreTools:            s.coreToolNames,
		ProfileDefs:          s.profile.ToolDefinitions(),
		ResultToolName:       s.resultToolName(),
		EventKindNames:       availableEventKindNames(),
		Policy:               s.hubToolPolicy(),
		DelegationAllowance:  s.delegationAllowance,
		ProjectManager:       s.cfg.ProjectManager,
		PeerMessagingEnabled: s.peerMessagingEnabled(),
		ApplyDelegateRoster: func(managerOnly map[string]bool, def *llm.ToolDefinition) {
			s.mcp.SetManagerOnlyTools(managerOnly)
			s.applyDelegateCapabilityRoster(def)
		},
	})
	s.mcp.SetManagerOnlyTools(managerOnly)
}

func (s *Session) hubToolPolicy() hubtool.ToolPolicy {
	return hubtool.ToolPolicy{
		DeniedList: s.cfg.spawn.deniedToolNames,
		Allowed:    s.cfg.spawn.allowedToolNames,
		Ceiling:    s.cfg.spawn.toolNameCeiling,
	}
}

func (s *Session) hubToolDenied(name string) bool {
	return s.hubToolPolicy().Denied(name)
}

// hubToolDeniedAgainst is hubToolDenied with an explicit ceiling, for callers
// that must judge against the ceiling the session is actually running with
// rather than the raw frozen list. The allowed and denied lists are unchanged:
// only the reachability half of the ceiling is ever re-admitted, and these two
// lists carry the role's authorization, which never widens.
func (s *Session) hubToolDeniedAgainst(ceiling []string, name string) bool {
	return s.hubToolPolicy().DeniedAgainst(ceiling, name)
}

// peerMessagingEnabled reports whether this session is offered the tools for
// its hub's other sessions. Delegates work through their parent. A top-level
// Manager messages a peer through the same send path, beside the input route
// it keeps for explicit Manager input. Every input is fixed when the session
// starts, so the advertised tools never change under a cached prompt.
func (s *Session) peerMessagingEnabled() bool {
	return s.cfg.PeerMessaging && !s.isSubagentSession()
}

// sessionHubHost adapts *Session to hubtool.Host without widening Session's
// method surface.
type sessionHubHost struct {
	s *Session
}

func (h sessionHubHost) ClientState() hubtool.ClientState {
	h.s.mu.Lock()
	defer h.s.mu.Unlock()
	hubEnabled := h.s.hub.Enabled()
	peerEnabled := h.s.peerMessagingEnabled()
	return hubtool.ClientState{
		Client:                 h.s.hub.Client(),
		HubEnabled:             hubEnabled,
		WaitEnabled:            hubEnabled || peerEnabled || h.s.cfg.SessionSpawning,
		PeerMessagingEnabled:   peerEnabled,
		SessionSpawningEnabled: h.s.cfg.SessionSpawning && !h.s.isSubagentSession(),
		Closing:                h.s.closing,
		WatchSignal:            h.s.hub.WatchSignal(),
		Policy:                 h.s.hubToolPolicy(),
	}
}
func (h sessionHubHost) InlineDelegate(ctx context.Context) bool {
	return ctx.Value(ctxInlineDelegateSpecKey{}) != nil
}
func (h sessionHubHost) ConfigureWatch(ctx context.Context, args map[string]any) (any, error) {
	return h.s.configureHubWatchRuntime(ctx, args)
}
func (h sessionHubHost) ActiveProvenance() *provenance.Causal {
	return h.s.activeCausalProvenance()
}
