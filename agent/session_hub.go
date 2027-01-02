package agent

import (
	"context"
	"primeradiant.com/evener/agent/internal/supervision/jobmgr"
	"time"

	"primeradiant.com/evener/agent/internal/hubtool"
	"primeradiant.com/evener/agent/internal/tool"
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

// sessionHubHost adapts *Session to hubtool.Host without widening Session's
// method surface.
type sessionHubHost struct {
	s *Session
}

func (h sessionHubHost) Lock()                       { h.s.mu.Lock() }
func (h sessionHubHost) Unlock()                     { h.s.mu.Unlock() }
func (h sessionHubHost) Closing() bool               { return h.s.closing }
func (h sessionHubHost) Registry() *tool.Registry    { return h.s.reg }
func (h sessionHubHost) IsCoreTool(name string) bool { return h.s.coreToolNames[name] }
func (h sessionHubHost) ProfileToolDefinitions() []llm.ToolDefinition {
	return h.s.profile.ToolDefinitions()
}
func (h sessionHubHost) ResultToolName() string            { return h.s.resultToolName() }
func (h sessionHubHost) AvailableEventKindNames() []string { return jobmgr.AvailableEventKindNames() }
func (h sessionHubHost) ToolPolicy() hubtool.ToolPolicy    { return h.s.hubToolPolicy() }
func (h sessionHubHost) DelegationAllowance() int          { return h.s.delegationAllowance }
func (h sessionHubHost) ApplyDelegateCapabilityRoster(def *llm.ToolDefinition) {
	h.s.applyDelegateCapabilityRoster(def)
}
func (h sessionHubHost) InlineDelegate(ctx context.Context) bool {
	return ctx.Value(ctxInlineDelegateSpecKey{}) != nil
}
func (h sessionHubHost) PeerMessagingEnabled() bool   { return h.s.peerMessagingEnabled() }
func (h sessionHubHost) SessionSpawningEnabled() bool { return h.s.cfg.SessionSpawning }
func (h sessionHubHost) AddressesPeer(ref string) bool {
	return h.s.addressesPeer(ref)
}
func (h sessionHubHost) SendToPeer(ctx context.Context, args map[string]any) (any, error) {
	return h.s.sendToPeer(ctx, args)
}
func (h sessionHubHost) ConfigureWatch(ctx context.Context, args map[string]any) (any, error) {
	return h.s.configureHubWatchRuntime(ctx, args)
}
func (h sessionHubHost) SetManagerOnlyTools(names map[string]bool) {
	h.s.setManagerOnlyTools(names)
}
